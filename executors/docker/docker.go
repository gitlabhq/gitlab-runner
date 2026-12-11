package docker

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/docker/cli/opts"
	"github.com/hashicorp/go-version"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"

	"gitlab.com/gitlab-org/gitlab-runner/commands/steps"
	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/buildlogger"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/executors"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/exec"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/labels"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/networks"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/prebuilt"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/pull"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/volumes"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/volumes/parser"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/volumes/permission"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/wait"
	autoscaler "gitlab.com/gitlab-org/gitlab-runner/executors/internal/autoscaler"
	"gitlab.com/gitlab-org/gitlab-runner/helpers"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/container/helperimage"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/docker"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/limitwriter"
	"gitlab.com/gitlab-org/gitlab-runner/log"
	"gitlab.com/gitlab-org/gitlab-runner/shells"
)

const (
	ExecutorStagePrepare common.ExecutorStage = "docker_prepare"
	ExecutorStageRun     common.ExecutorStage = "docker_run"
	ExecutorStageCleanup common.ExecutorStage = "docker_cleanup"

	ExecutorStageBootstrap            common.ExecutorStage = "docker_bootstrap"
	ExecutorStageCreatingBuildVolumes common.ExecutorStage = "docker_creating_build_volumes"
	ExecutorStageCreatingServices     common.ExecutorStage = "docker_creating_services"
	ExecutorStageCreatingUserVolumes  common.ExecutorStage = "docker_creating_user_volumes"
	ExecutorStagePullingImage         common.ExecutorStage = "docker_pulling_image"

	ServiceLogOutputLimit = 64 * 1024

	labelServiceType = "service"
	labelWaitType    = "wait"

	// internalFakeTunnelHostname is an internal hostname we provide the Docker client
	// when we provide a tunnelled dialer implementation. Because we're overriding
	// the dialer, this domain should never be used by the client, but we use the
	// reserved TLD ".invalid" for safety.
	internalFakeTunnelHostname = "http://internal.tunnel.invalid"

	// runnerJobVarsNames is the name used to identify the all the job variables names.
	// It is used to allow step-runner to filter these variables once the gRPC service is started
	runnerJobVarsNames = "RUNNER_JOB_VAR_NAMES"
)

var neverRestartPolicy = container.RestartPolicy{Name: "no"}

var (
	errVolumesManagerUndefined  = errors.New("volumesManager is undefined")
	errNetworksManagerUndefined = errors.New("networksManager is undefined")
)

type executor struct {
	executors.AbstractExecutor
	volumeParser              parser.Parser
	newVolumePermissionSetter func() (permission.Setter, error)
	info                      system.Info
	serverAPIVersion          *version.Version
	waiter                    wait.KillWaiter
	isPodman                  bool

	temporary        []string // IDs of containers that should be removed
	buildContainerID string
	suspended        bool // When true, Cleanup preserves containers/volumes/network on the VM
	releaseOnCleanup bool // When true, Cleanup runs label-based release instead of normal teardown

	// expiresAt is stamped on every docker object so resume checks the expiry
	// set when the environment was created, whatever TTL the checking manager has.
	expiresAt time.Time

	buildContainer  *container.InspectResponse
	helperContainer *container.InspectResponse

	services []*serviceInfo

	// links used to use docker 'links' feature, which tied containers together
	// so that their hosts would resolve.
	//
	// This feature is now deprecated, but we emulate it using ExtraHosts, and
	// therefore links is now an array of "<service name>:<service ip>" that
	// is provided to every container.
	links []string

	devices        []container.DeviceMapping
	deviceRequests []container.DeviceRequest

	helperImageInfo helperimage.Info

	volumesManager  volumes.Manager
	networksManager networks.Manager
	labeler         labels.Labeler
	pullManager     pull.Manager

	networkMode container.NetworkMode

	projectUniqRandomizedName string

	dockerConn      *dockerConnection
	dockerConnector dockerConnector

	logConfig container.LogConfig
}

type dockerConnector func(ctx context.Context, options common.ExecutorPrepareOptions, executor *executor) error

func (dc dockerConnector) Connect(ctx context.Context, options common.ExecutorPrepareOptions, executor *executor) error {
	if dc == nil {
		dc = connectDocker
	}
	return dc(ctx, options, executor)
}

type dockerTunnel struct {
	client executors.Client
	opts   []client.Opt
	creds  docker.Credentials
}

// newDockerTunnel returns a new dockerTunnel instance. IF the specified common.ExecutorData is of type executors.Environment,
// this indicates we will be connecting to a remote docker daemon instance and should tunnel docker commands though a
// executors.Client instance. In this case, the returned dockerTunnel will include a valid and initialized executors.Client
// instance, with corresponding []client.Opt and docker.Credentials to initialize a docker.Client.
//
// Otherwise the returned dockerTunnel will have a nil executor.Client and []client.Opt, and a default docker.Credentials.
func newDockerTunnel(
	ctx context.Context,
	options common.ExecutorPrepareOptions,
	build *common.Build,
	creds docker.Credentials,
	env common.ExecutorData,
	logger buildlogger.Logger,
) (*dockerTunnel, error) {
	if environment, ok := env.(executors.Environment); ok {
		tc, err := environment.Prepare(ctx, logger, options)
		if err != nil {
			return nil, fmt.Errorf("preparing environment: %w", err)
		}

		// We tunnel the docker connection for remote environments.
		opts, creds, err := tunnelOpts(ctx, tc, creds, build.IsFeatureFlagOn(featureflags.UseDockerAutoscalerDialStdio))
		if err != nil {
			_ = tc.Close()
			return nil, fmt.Errorf("creating env dialer: %w", err)
		}

		return &dockerTunnel{client: tc, opts: opts, creds: creds}, nil
	}

	return &dockerTunnel{client: nil, opts: nil, creds: creds}, nil
}

type dockerConnection struct {
	docker.Client
	tunnelClient executors.Client
	cancel       func()
}

func (dc *dockerConnection) Close() error {
	if dc == nil {
		return nil
	}
	var err error
	if dc.Client != nil {
		err = dc.Client.Close()
		dc.Client = nil
	}
	if dc.tunnelClient != nil {
		err = errors.Join(err, dc.tunnelClient.Close())
		dc.tunnelClient = nil
	}
	if dc.cancel != nil {
		dc.cancel()
		dc.cancel = nil
	}
	return err
}

// newDockerConnection returns a new dockerConnection instance using the executor.Client instance and connection info
// embedded in the dockerTunnel instance returned by the factory function. If we're connecting to the local docker
// daemon, the executor.Client instance will be nil (and that's OK).
func newDockerConnection(dockerTunnel *dockerTunnel, cancel func()) (*dockerConnection, error) {
	conn := &dockerConnection{tunnelClient: dockerTunnel.client, cancel: cancel}

	dockerClient, err := docker.New(dockerTunnel.creds, dockerTunnel.opts...)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("creating docker client: %w", err)
	}

	conn.Client = dockerClient
	return conn, nil
}

// createDockerConnection creates a connection to a potentially remote docker daemon. The connection is encapsulated in
// a dockerConnection object which includes a docker.Client instance and, if connecting to a remote docker daemon, an
// executors.Client instance.
//
// Note that in the case of a remote docker daemon, we want to maintain a long-lived connection for the duration of the
// job (including during the Cleanup stage). To achieve this, we don't want the context to be cancelled when the job is
// cancelled or times out, so we create a new context here with a timeout of job-timeout + dockerCleanupTimeout. This
// fixes https://gitlab.com/gitlab-org/gitlab-runner/-/issues/38725.
func createDockerConnection(ctx context.Context, opts common.ExecutorPrepareOptions, e *executor) (*dockerConnection, error) {
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(e.Build.GetBuildTimeout())
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline.Add(dockerCleanupTimeout))

	dockerTunnel, err := newDockerTunnel(
		ctx,
		opts,
		e.Build,
		e.Config.Docker.Credentials,
		e.Build.ExecutorData,
		e.BuildLogger)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("creating docker tunnel: %w", err)
	}

	return newDockerConnection(dockerTunnel, cancel)
}

var version1_44 = version.Must(version.NewVersion("1.44"))

// acquisitionKeyer is implemented by the autoscaler's acquisitionRef. It is
// asserted on Build.ExecutorData so docker need not import the autoscaler.
type acquisitionKeyer interface {
	AcquisitionKey() string
}

func acquisitionKey(b *common.Build) string {
	if keyer, ok := b.ExecutorData.(acquisitionKeyer); ok {
		return keyer.AcquisitionKey()
	}
	return ""
}

// acquisitionSlotter is implemented by the autoscaler's acquisitionRef. The
// slot is unique per instance and stable across jobs, unlike the build's
// fleet-wide project runner ID.
type acquisitionSlotter interface {
	AcquisitionSlot() int
}

// useAcquisitionSlot names volumes and the shared builds directory after the
// instance slot, so every job that runs in that slot uses the same ones.
func useAcquisitionSlot(b *common.Build) {
	slotter, ok := b.ExecutorData.(acquisitionSlotter)
	if !ok {
		return
	}

	if slot := slotter.AcquisitionSlot(); slot >= 0 {
		b.UseSlotForStorage(slot)
	}
}

func (e *executor) expandAndGetDockerImage(
	imageName string,
	allowedImages []string,
	dockerOptions spec.ImageDockerOptions,
	imagePullPolicies []common.DockerPullPolicy,
) (*image.InspectResponse, error) {
	imageName, err := e.expandImageName(imageName, allowedImages)
	if err != nil {
		return nil, err
	}

	dockerOptions = dockerOptions.Expand(e.Build.GetAllVariables())

	image, err := e.pullManager.GetDockerImage(imageName, dockerOptions, imagePullPolicies)
	if err != nil {
		return nil, err
	}

	return image, nil
}

func (e *executor) getHelperImage() (*image.InspectResponse, error) {
	if imageNameFromConfig := e.ExpandValue(e.Config.Docker.HelperImage); imageNameFromConfig != "" {
		// This early return makes an empty helperImageInfo.Tag safe: the configured image is always pulled directly.
		e.BuildLogger.Debugln(
			"Pull configured helper_image for predefined container instead of import bundled image",
			imageNameFromConfig,
			"...",
		)

		if e.helperImageInfo.Tag == "" {
			e.BuildLogger.Println("Using helper image: ", imageNameFromConfig, " (overridden; default could not be determined)")
		} else {
			e.BuildLogger.Println("Using helper image: ", imageNameFromConfig, " (overridden, default would be ", e.helperImageInfo, ")")
		}

		return e.pullManager.GetDockerImage(imageNameFromConfig, spec.ImageDockerOptions{}, nil)
	}

	e.BuildLogger.Debugln(fmt.Sprintf("Looking for prebuilt image %s...", e.helperImageInfo))
	image, _, err := e.dockerConn.ImageInspectWithRaw(e.Context, e.helperImageInfo.String())
	if err == nil {
		return &image, nil
	}

	// Try to load prebuilt image from local filesystem
	loadedImage := e.getLocalHelperImage()
	if loadedImage != nil {
		return loadedImage, nil
	}

	e.BuildLogger.Println("Using helper image: ", e.helperImageInfo.String())

	// Fall back to getting image from registry
	e.BuildLogger.Debugln(fmt.Sprintf("Loading image form registry: %s", e.helperImageInfo))
	return e.pullManager.GetDockerImage(e.helperImageInfo.String(), spec.ImageDockerOptions{}, nil)
}

func (e *executor) getLocalHelperImage() *image.InspectResponse {
	if e.helperImageInfo.Prebuilt == "" {
		return nil
	}

	image, err := prebuilt.Get(e.Context, e.dockerConn, e.helperImageInfo)
	if err != nil {
		e.BuildLogger.Debugln("Failed to load prebuilt:", err)
	}

	return image
}

func (e *executor) getBuildImage() (*image.InspectResponse, error) {
	imageName, err := e.expandImageName(e.Build.Image.Name, []string{})
	if err != nil {
		return nil, err
	}

	dockerOptions := e.Build.Image.ExecutorOptions.Docker.Expand(e.Build.GetAllVariables())
	imagePullPolicies := e.Build.Image.PullPolicies

	// Fetch image
	image, err := e.pullManager.GetDockerImage(imageName, dockerOptions, imagePullPolicies)
	if err != nil {
		return nil, err
	}

	return image, nil
}

func fakeContainer(id string, names ...string) *container.Summary {
	return &container.Summary{ID: id, Names: names}
}

func (e *executor) parseDeviceString(deviceString string) (device container.DeviceMapping, err error) {
	// Split the device string PathOnHost[:PathInContainer[:CgroupPermissions]]
	parts := strings.Split(deviceString, ":")

	if len(parts) > 3 {
		return device, fmt.Errorf("too many colons")
	}

	device.PathOnHost = parts[0]

	// Optional container path
	if len(parts) >= 2 {
		device.PathInContainer = parts[1]
	} else {
		// default: device at same path in container
		device.PathInContainer = device.PathOnHost
	}

	// Optional permissions
	if len(parts) >= 3 {
		device.CgroupPermissions = parts[2]
	} else {
		// default: rwm, just like 'docker run'
		device.CgroupPermissions = "rwm"
	}

	return device, err
}

func (e *executor) bindDevices() (err error) {
	e.devices, err = e.bindContainerDevices(e.Config.Docker.Devices)
	return err
}

func (e *executor) bindContainerDevices(devices []string) ([]container.DeviceMapping, error) {
	mapping := []container.DeviceMapping{}

	for _, deviceString := range devices {
		device, err := e.parseDeviceString(deviceString)
		if err != nil {
			return nil, fmt.Errorf("failed to parse device string %q: %w", deviceString, err)
		}

		mapping = append(mapping, device)
	}
	return mapping, nil
}

func (e *executor) bindDeviceRequests() (err error) {
	e.deviceRequests, err = e.bindContainerDeviceRequests(e.Config.Docker.Gpus)
	return err
}

func (e *executor) bindContainerDeviceRequests(gpus string) ([]container.DeviceRequest, error) {
	if strings.TrimSpace(gpus) == "" {
		return nil, nil
	}

	var gpuOpts opts.GpuOpts

	err := gpuOpts.Set(gpus)
	if err != nil {
		return nil, fmt.Errorf("parsing gpus string %q: %w", gpus, err)
	}

	return gpuOpts.Value(), nil
}

func isInAllowedPrivilegedImages(image string, allowedPrivilegedImages []string) bool {
	if len(allowedPrivilegedImages) == 0 {
		return true
	}
	for _, allowedImage := range allowedPrivilegedImages {
		ok, _ := doublestar.Match(allowedImage, image)
		if ok {
			return true
		}
	}
	return false
}

func (e *executor) isInPrivilegedServiceList(serviceDefinition spec.Image) bool {
	return isInAllowedPrivilegedImages(serviceDefinition.Name, e.Config.Docker.AllowedPrivilegedServices)
}

func (e *executor) createService(
	serviceIndex int,
	service, version, image string,
	definition spec.Image,
	linkNames []string,
) (*serviceInfo, error) {
	if service == "" {
		return nil, &common.BuildError{Inner: fmt.Errorf("invalid service image name: %s", definition.Name), FailureReason: common.ConfigurationError}
	}

	if e.volumesManager == nil {
		return nil, errVolumesManagerUndefined
	}

	var serviceName string
	if strings.HasPrefix(version, "@sha256") {
		serviceName = fmt.Sprintf("%s%s...", service, version) // service@digest
	} else {
		serviceName = fmt.Sprintf("%s:%s...", service, version) // service:version
	}

	dockerOptions := definition.ExecutorOptions.Docker.Expand(e.Build.GetAllVariables())

	// Unlike build containers, services never run as the runner's configured user, so only
	// an explicit allowed_users list restricts the user a job can choose for a service.
	if user := string(dockerOptions.User); len(e.Config.Docker.AllowedUsers) > 0 && !e.Config.Docker.IsUserAllowed(user) {
		return nil, &common.BuildError{
			Inner: fmt.Errorf("service %q: user %q is not an allowed user: %v",
				definition.Name, user, e.Config.Docker.AllowedUsers),
			FailureReason: common.ConfigurationError,
		}
	}

	e.BuildLogger.Println("Starting service", serviceName)
	serviceImage, err := e.pullManager.GetDockerImage(image, dockerOptions, definition.PullPolicies)
	if err != nil {
		return nil, err
	}

	serviceSlug := strings.ReplaceAll(service, "/", "__")
	containerName := e.makeContainerName(fmt.Sprintf("%s-%d", serviceSlug, serviceIndex))

	// this will fail potentially some builds if there's name collision
	_ = e.removeContainer(e.Context, containerName)

	config := e.createServiceContainerConfig(service, version, imageReferenceForCreate(serviceImage), definition)

	devices, err := e.getServicesDevices(image)
	if err != nil {
		return nil, err
	}

	deviceRequests, err := e.getServicesDeviceRequests()
	if err != nil {
		return nil, err
	}

	hostConfig, err := e.createHostConfigForService(e.isInPrivilegedServiceList(definition), devices, deviceRequests)
	if err != nil {
		return nil, err
	}

	platform := e.platformForImage(serviceImage, dockerOptions)
	networkConfig, err := e.networkConfig(linkNames, "")
	if err != nil {
		return nil, err
	}

	e.BuildLogger.Debugln("Creating service container", containerName, "...")
	resp, err := e.dockerConn.ContainerCreate(e.Context, config, hostConfig, networkConfig, platform, containerName)
	if err != nil {
		return nil, classifyContainerCreateError(err)
	}

	e.BuildLogger.Debugln(fmt.Sprintf("Starting service container %s (%s)...", containerName, resp.ID))
	err = e.dockerConn.ContainerStart(e.Context, resp.ID, client.ContainerStartOptions{})
	if err != nil {
		e.temporary = append(e.temporary, resp.ID)
		return nil, err
	}

	ip, ports, err := e.getContainerIPAndExposedPorts(resp.ID)
	if err != nil {
		return nil, fmt.Errorf("getting exposed ports: %w", err)
	}

	return &serviceInfo{
		ID:    resp.ID,
		Name:  containerName,
		IP:    ip,
		Ports: ports,
	}, nil
}

// dnsServerAddrs converts the configured DNS server strings into the
// []netip.Addr type expected by container.HostConfig.DNS.
func dnsServerAddrs(dns []string) ([]netip.Addr, error) {
	var addrs []netip.Addr
	for _, s := range dns {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("invalid DNS server address %q: %w", s, err)
		}
		addrs = append(addrs, addr)
	}
	return addrs, nil
}

// parseMACAddress converts a MAC address string into the network.HardwareAddr
// type expected by network.EndpointSettings. An empty value yields a nil
// address (no MAC set).
func parseMACAddress(mac string) (network.HardwareAddr, error) {
	if mac == "" {
		return nil, nil
	}

	hw, err := net.ParseMAC(mac)
	if err != nil {
		return nil, fmt.Errorf("invalid MAC address %q: %w", mac, err)
	}
	return network.HardwareAddr(hw), nil
}

// platformForImage returns the platform to pass to ContainerCreate, or nil if
// none was requested. It returns the requested platform itself rather than
// image's inspect data, since a tag can resolve to the wrong manifest (see
// https://gitlab.com/gitlab-org/gitlab-runner/-/issues/38514); a mismatch is
// logged as a warning. dockerOptions must already be expanded, as they were
// for the pull that returned image.
func (e *executor) platformForImage(image *image.InspectResponse, dockerOptions spec.ImageDockerOptions) *v1.Platform {
	if image == nil || dockerOptions.Platform == "" {
		return nil
	}

	// The pull manager already failed the job on an unparsable platform, and
	// warned about a normalized one.
	platform, err := pull.ParsePlatform(dockerOptions.Platform, nil)
	if err != nil {
		e.BuildLogger.Debugln(fmt.Sprintf("Ignoring unparsable platform %q: %v", dockerOptions.Platform, err))
		return nil
	}

	if pull.PlatformMatchesImage(platform, image) {
		have := pull.ImagePlatform(image)
		if platform.OSVersion == "" {
			platform.OSVersion = have.OSVersion
		}
		if platform.Variant == "" {
			platform.Variant = have.Variant
		}
	} else {
		e.BuildLogger.Warningln(fmt.Sprintf(
			"Requested platform %q does not match platform %s resolved from image inspection; "+
				"requesting %s explicitly when creating the container",
			dockerOptions.Platform, pull.FormatImagePlatform(image), platforms.FormatAll(*platform),
		))
	}

	return platform
}

// imageReferenceForCreate returns the reference to use as a container's
// Image field. When the same tag has been pulled locally for more than one
// platform, image.ID is the ID of that specific platform's manifest, which
// the daemon can't resolve on its own for container creation - only the
// image's repo digest (or its tag) can. Fall back to the ID when there's no
// repo digest (for example, a locally built image that was never pushed).
func imageReferenceForCreate(image *image.InspectResponse) string {
	if len(image.RepoDigests) > 0 {
		return image.RepoDigests[0]
	}

	return image.ID
}

// processSecurityOpt processes security options and converts seccomp profile paths to inline JSON
// if using Docker Engine (Podman uses the path directly).
func (e *executor) processSecurityOpt(securityOpts []string) ([]string, error) {
	if len(securityOpts) == 0 {
		return securityOpts, nil
	}

	processed := make([]string, 0, len(securityOpts))

	for _, opt := range securityOpts {
		key, value, ok := strings.Cut(opt, "=")

		// Check if this is a seccomp option with a file path
		if ok && key == "seccomp" && !strings.HasPrefix(value, "{") && value != "unconfined" && value != "builtin" {
			if e.isPodman {
				processed = append(processed, opt)
				e.BuildLogger.Debugln("Podman runtime detected, passing seccomp profile path through:", value)
				continue
			}

			// Read the seccomp profile from file
			profileJSON, err := os.ReadFile(value)
			if err != nil {
				return nil, fmt.Errorf("failed to read seccomp profile from %s: %w", value, err)
			}

			if !json.Valid(profileJSON) {
				return nil, fmt.Errorf("seccomp profile %s is not valid JSON", value)
			}

			// Create inline seccomp option with the file contents
			processed = append(processed, fmt.Sprintf("seccomp=%s", profileJSON))
			e.BuildLogger.Debugln("Loaded seccomp profile from", value)
		} else {
			// Pass through non-seccomp options or inline seccomp profiles as-is
			processed = append(processed, opt)
		}
	}

	return processed, nil
}

func (e *executor) createHostConfigForService(imageIsPrivileged bool, devices []container.DeviceMapping, deviceRequests []container.DeviceRequest) (*container.HostConfig, error) {
	nanoCPUs, err := e.Config.Docker.GetServiceNanoCPUs()
	if err != nil {
		return nil, &common.BuildError{Inner: fmt.Errorf("service nano cpus: %w", err), FailureReason: common.ConfigurationError}
	}

	privileged := e.Config.Docker.Privileged
	if e.Config.Docker.ServicesPrivileged != nil {
		privileged = *e.Config.Docker.ServicesPrivileged
	}
	privileged = privileged && imageIsPrivileged

	isolation := container.Isolation(e.Config.Docker.Isolation)
	if !isolation.IsValid() {
		return nil, &common.BuildError{
			Inner: fmt.Errorf("the isolation value %q is not valid. "+
				"the valid values are: 'process', 'hyperv', 'default' and an empty string", isolation),
			FailureReason: common.ConfigurationError,
		}
	}

	var useInit *bool
	if e.Build.IsFeatureFlagOn(featureflags.UseInitWithDockerExecutor) {
		yes := true
		useInit = &yes
	}

	// Process security options to handle seccomp profile paths
	servicesSecurityOpt, err := e.processSecurityOpt(e.Config.Docker.ServicesSecurityOpt)
	if err != nil {
		return nil, &common.BuildError{Inner: fmt.Errorf("processing services security options: %w", err), FailureReason: common.ConfigurationError}
	}

	dns, err := dnsServerAddrs(e.Config.Docker.DNS)
	if err != nil {
		return nil, &common.BuildError{Inner: err, FailureReason: common.ConfigurationError}
	}

	memory, err := memoryResources(
		e.Config.Docker.GetServiceMemory,
		e.Config.Docker.GetServiceMemorySwap,
		e.Config.Docker.GetServiceMemoryReservation,
	)
	if err != nil {
		return nil, err
	}

	return &container.HostConfig{
		Resources: container.Resources{
			Memory:            memory.Memory,
			MemorySwap:        memory.MemorySwap,
			MemoryReservation: memory.MemoryReservation,
			CgroupParent:      e.getServiceCgroupParent(),
			CpusetCpus:        e.Config.Docker.ServiceCPUSetCPUs,
			CPUShares:         e.Config.Docker.ServiceCPUShares,
			NanoCPUs:          nanoCPUs,
			Devices:           devices,
			DeviceRequests:    deviceRequests,
		},
		DNS:           dns,
		DNSSearch:     e.Config.Docker.DNSSearch,
		RestartPolicy: neverRestartPolicy,
		ExtraHosts:    e.Config.Docker.ExtraHosts,
		Isolation:     isolation,
		Privileged:    privileged,
		SecurityOpt:   servicesSecurityOpt,
		CapAdd:        e.Config.Docker.ServicesCapAdd,
		CapDrop:       e.Config.Docker.ServicesCapDrop,
		Runtime:       e.Config.Docker.Runtime,
		UsernsMode:    container.UsernsMode(e.Config.Docker.UsernsMode),
		NetworkMode:   e.networkMode,
		Binds:         e.volumesManager.Binds(),
		ShmSize:       e.Config.Docker.ShmSize,
		Tmpfs:         e.Config.Docker.ServicesTmpfs,
		LogConfig:     e.logConfig,
		Init:          useInit,
	}, nil
}

func (e *executor) createServiceContainerConfig(
	service, version, serviceImageID string,
	definition spec.Image,
) *container.Config {
	labels := e.prepareContainerLabels(map[string]string{
		"type":            labelServiceType,
		"service":         service,
		"service.version": version,
	})

	// NOTE: the follow is for backwards-compatibility.
	// See https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39048
	// It adds the labels from the configuration with the gitlab-runner prefix.
	// The SSoT for the dockerLabelPrefix is the labels package, but lets avoid
	// exporting it or providing helper functions to add it.
	// The code below is an EXCEPTION and should be removed asap.
	const dockerLabelPrefix = "com.gitlab.gitlab-runner"
	for k, v := range e.Config.Docker.ContainerLabels {
		labels[fmt.Sprintf("%s.%s", dockerLabelPrefix, k)] = e.Build.Variables.ExpandValue(v)
	}

	config := &container.Config{
		Image:  serviceImageID,
		Labels: labels,
		Env:    e.Build.GetServiceVariables(definition).StringList(),
	}

	if len(definition.Command) > 0 {
		config.Cmd = definition.Command
	}
	config.Entrypoint = e.overwriteEntrypoint(&definition)
	config.User = string(definition.ExecutorOptions.Docker.Expand(e.Build.GetAllVariables()).User)

	return config
}

func (e *executor) getServicesDevices(image string) ([]container.DeviceMapping, error) {
	var devices []container.DeviceMapping
	for imageGlob, deviceStrings := range e.Config.Docker.ServicesDevices {
		ok, err := doublestar.Match(imageGlob, image)
		if err != nil {
			return nil, fmt.Errorf("invalid service device image pattern: %s: %w", imageGlob, err)
		}

		if !ok {
			continue
		}

		dvs, err := e.bindContainerDevices(deviceStrings)
		if err != nil {
			return nil, err
		}
		devices = append(devices, dvs...)
	}

	return devices, nil
}

func (e *executor) getServicesDeviceRequests() ([]container.DeviceRequest, error) {
	return e.bindContainerDeviceRequests(e.Config.Docker.ServiceGpus)
}

func (e *executor) networkConfig(aliases []string, macAddress string) (*network.NetworkingConfig, error) {
	// setting a container's mac-address changed in API version 1.44
	if e.serverAPIVersion.LessThan(version1_44) {
		return e.networkConfigLegacy(aliases, macAddress), nil
	}

	mac, err := parseMACAddress(macAddress)
	if err != nil {
		return nil, &common.BuildError{Inner: err, FailureReason: common.ConfigurationError}
	}

	nm := string(e.networkMode)
	nc := network.NetworkingConfig{}

	if nm == "" {
		// docker defaults to using "bridge" network driver if none was specified.
		nc.EndpointsConfig = map[string]*network.EndpointSettings{
			network.NetworkDefault: {MacAddress: mac},
		}
		return &nc, nil
	}

	nc.EndpointsConfig = map[string]*network.EndpointSettings{
		nm: {MacAddress: mac},
	}

	if e.networkMode.IsUserDefined() {
		nc.EndpointsConfig[nm].Aliases = aliases
	}

	return &nc, nil
}

// Setting a container's mac-address changed in API version 1.44. This is the original/legacy/pre-1.44 way to set
// mac-address.
//
// There is no equivalent of the pre-1.44 top-level container.Config.MacAddress field in this API version, so a
// configured mac_address cannot be applied here and is silently unavailable unless we warn about it explicitly.
func (e *executor) networkConfigLegacy(aliases []string, macAddress string) *network.NetworkingConfig {
	if macAddress != "" {
		e.BuildLogger.Warningln(
			"mac_address is configured, but the Docker daemon's API version is older than 1.44; " +
				"it cannot be applied to this container")
	}

	if e.networkMode.UserDefined() == "" {
		return &network.NetworkingConfig{}
	}

	return &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			e.networkMode.UserDefined(): {Aliases: aliases},
		},
	}
}

func (e *executor) getProjectUniqRandomizedName() string {
	if e.projectUniqRandomizedName == "" {
		uuid, _ := helpers.GenerateRandomUUID(8)
		e.projectUniqRandomizedName = fmt.Sprintf("%s-%s", e.Build.ProjectUniqueName(), uuid)
	}

	return e.projectUniqRandomizedName
}

// Build and predefined container names are comprised of:
// - A runner project scoped ID (runner-<description>-project-<project_id>-concurrent-<concurrent>)
// - A unique randomized ID for each execution
// - The container's type (build, predefined, step-runner)
//
// For example: runner-linux-project-123-concurrent-2-0a1b2c3d-predefined
//
// A container of the same type is created _once_ per execution and re-used.
func (e *executor) makeContainerName(suffix string) string {
	return e.getProjectUniqRandomizedName() + "-" + suffix
}

func (e *executor) createBuildNetwork() error {
	if e.networksManager == nil {
		return errNetworksManagerUndefined
	}

	networkMode, err := e.networksManager.Create(e.Context, e.Config.Docker.NetworkMode, e.Config.Docker.EnableIPv6)
	if err != nil {
		return err
	}

	e.networkMode = networkMode

	return nil
}

func (e *executor) cleanupNetwork(ctx context.Context) error {
	if e.networkMode.UserDefined() == "" {
		return nil
	}

	if e.networksManager == nil {
		return errNetworksManagerUndefined
	}

	inspectResponse, err := e.networksManager.Inspect(ctx)
	if err != nil {
		e.BuildLogger.Errorln("network inspect returned error ", err)
		return nil
	}

	for id := range inspectResponse.Containers {
		e.BuildLogger.Debugln("Removing Container", id, "...")
		err = e.removeContainer(ctx, id)
		if err != nil {
			e.BuildLogger.Errorln("remove container returned error ", err)
		}
	}

	return e.networksManager.Cleanup(ctx)
}

func (e *executor) isInPrivilegedImageList(imageDefinition spec.Image) bool {
	return isInAllowedPrivilegedImages(imageDefinition.Name, e.Config.Docker.AllowedPrivilegedImages)
}

type containerConfigurator interface {
	ContainerConfig(image *image.InspectResponse) (*container.Config, error)
	HostConfig() (*container.HostConfig, error)
	NetworkConfig(aliases []string) (*network.NetworkingConfig, error)
}

type defaultContainerConfigurator struct {
	e                     *executor
	containerType         string
	imageDefinition       spec.Image
	cmd                   []string
	allowedInternalImages []string
}

var _ containerConfigurator = &defaultContainerConfigurator{}

func newDefaultContainerConfigurator(
	e *executor,
	containerType string,
	imageDefinition spec.Image,
	cmd,
	allowedInternalImages []string,
) *defaultContainerConfigurator {
	return &defaultContainerConfigurator{
		e:                     e,
		containerType:         containerType,
		imageDefinition:       imageDefinition,
		cmd:                   cmd,
		allowedInternalImages: allowedInternalImages,
	}
}

func (c *defaultContainerConfigurator) ContainerConfig(image *image.InspectResponse) (*container.Config, error) {
	hostname := c.e.Config.Docker.Hostname
	if hostname == "" {
		hostname = c.e.Build.ProjectUniqueName()
	}

	return c.e.createContainerConfig(
		c.containerType,
		c.imageDefinition,
		image,
		hostname,
		c.cmd,
	)
}

func (c *defaultContainerConfigurator) HostConfig() (*container.HostConfig, error) {
	return c.e.createHostConfig(
		c.containerType == buildContainerType,
		c.e.isInPrivilegedImageList(c.imageDefinition),
	)
}

func (c *defaultContainerConfigurator) NetworkConfig(aliases []string) (*network.NetworkingConfig, error) {
	return c.e.networkConfig(aliases, c.e.Config.Docker.MacAddress)
}

type userProbeContainerConfigurator struct {
	*defaultContainerConfigurator
}

var _ containerConfigurator = &userProbeContainerConfigurator{}

func newUserProbeContainerConfigurator(
	e *executor,
	imageDefinition spec.Image,
) *userProbeContainerConfigurator {
	return &userProbeContainerConfigurator{
		defaultContainerConfigurator: newDefaultContainerConfigurator(
			e,
			userProbeContainerType,
			imageDefinition,
			[]string{},
			[]string{},
		),
	}
}

func (c *userProbeContainerConfigurator) ContainerConfig(
	image *image.InspectResponse,
) (*container.Config, error) {
	config, err := c.defaultContainerConfigurator.ContainerConfig(image)
	if err != nil {
		return nil, err
	}

	configuredUser, err := c.e.getBuildContainerUser(c.imageDefinition)
	if err != nil {
		return nil, err
	}

	config.User = configuredUser
	config.Entrypoint = []string{"id"}
	config.Cmd = []string{}
	config.Env = nil

	return config, nil
}

func (e *executor) createContainer(
	containerType string,
	imageDefinition spec.Image,
	allowedInternalImages []string,
	cfgTor containerConfigurator,
) (*container.InspectResponse, error) {
	if e.volumesManager == nil {
		return nil, errVolumesManagerUndefined
	}

	image, err := e.expandAndGetDockerImage(
		imageDefinition.Name,
		allowedInternalImages,
		imageDefinition.ExecutorOptions.Docker,
		imageDefinition.PullPolicies,
	)
	if err != nil {
		return nil, err
	}

	containerName := e.makeContainerName(containerType)

	config, err := cfgTor.ContainerConfig(image)
	if err != nil {
		return nil, fmt.Errorf("failed to create container configuration: %w", err)
	}

	hostConfig, err := cfgTor.HostConfig()
	if err != nil {
		return nil, err
	}

	networkConfig, err := cfgTor.NetworkConfig([]string{"build", containerName})
	if err != nil {
		return nil, err
	}

	var platform *v1.Platform
	// predefined/helper container always uses native platform
	if containerType == buildContainerType || containerType == userProbeContainerType {
		dockerOptions := imageDefinition.ExecutorOptions.Docker.Expand(e.Build.GetAllVariables())
		platform = e.platformForImage(image, dockerOptions)
	}

	// this will fail potentially some builds if there's name collision
	_ = e.removeContainer(e.Context, containerName)

	e.BuildLogger.Debugln("Creating container", containerName, "...")
	resp, err := e.dockerConn.ContainerCreate(e.Context, config, hostConfig, networkConfig, platform, containerName)
	if resp.ID != "" {
		e.temporary = append(e.temporary, resp.ID)
		if containerType == buildContainerType {
			e.buildContainerID = resp.ID
		}
	}
	if err != nil {
		return nil, classifyContainerCreateError(err)
	}

	inspect, err := e.dockerConn.ContainerInspect(e.Context, resp.ID)
	return &inspect, err
}

// classifyContainerCreateError maps a container-create failure to a job failure
// reason. The daemon returns HTTP 400 (errdefs.InvalidArgument) when the create
// request is malformed — typically a user-configuration problem such as a
// malformed environment variable exported by the job's shell profile
// (`invalid environment variable: =/builds/...`). Report those as a
// configuration error so they are not counted as a runner system failure.
//
// Everything else (daemon 5xx, connectivity issues, etc.) is returned unchanged
// and keeps the default RunnerSystemFailure classification: unlike an opt-in
// external service, the Docker daemon is the runner's own execution substrate,
// so a daemon-side failure is a genuine system failure.
func classifyContainerCreateError(err error) error {
	if errdefs.IsInvalidArgument(err) {
		return &common.BuildError{Inner: err, FailureReason: common.ConfigurationError}
	}
	return err
}

func (e *executor) createContainerConfig(
	containerType string,
	imageDefinition spec.Image,
	image *image.InspectResponse,
	hostname string,
	cmd []string,
) (*container.Config, error) {
	labels := e.prepareContainerLabels(map[string]string{"type": containerType})
	jobVars, err := e.prepareContainerEnvVariables()
	if err != nil {
		return nil, fmt.Errorf("setting job variables: %w", err)
	}

	config := &container.Config{
		Image:        imageReferenceForCreate(image),
		Hostname:     hostname,
		Cmd:          cmd,
		Labels:       labels,
		Tty:          false,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		OpenStdin:    true,
		StdinOnce:    true,
		Entrypoint:   e.overwriteEntrypoint(&imageDefinition),
		Env:          jobVars.StringList(),
	}

	//nolint:nestif
	if containerType == buildContainerType {
		switch {
		case e.Build.UseNativeSteps():
			config.Cmd = append([]string{bootstrappedBinary, "steps", "serve"}, config.Cmd...)

			// Recovery for `sh -c` entrypoints that drop CMD[1:] as positional
			// params exec doesn't forward. See commands/steps.RecoveryEnvVar.
			recoveryArgv, err := steps.EncodeRecoveryArgv(config.Cmd[1:])
			if err != nil {
				return nil, fmt.Errorf("encoding native-steps recovery argv: %w", err)
			}

			// Job env vars are delivered by step-runner; the recovery var is
			// the only one we set here.
			config.Env = []string{steps.RecoveryEnvVar + "=" + recoveryArgv}

		case e.Config.IsProxyExec() && len(config.Cmd) > 1:
			// With proxy_exec, Cmd[0] is the bootstrapped helper and Cmd[1:]
			// is `proxy-exec <shell...>`. An `sh -c` style image entrypoint
			// drops Cmd[1:] exactly as above, leaving the helper with no
			// subcommand: it prints usage, exits 0, and the job passes without
			// running anything. Hand the helper its argv via the environment
			// so the image entrypoint can stay in place.
			recoveryArgv, err := steps.EncodeRecoveryArgv(config.Cmd[1:])
			if err != nil {
				return nil, fmt.Errorf("encoding proxy-exec recovery argv: %w", err)
			}

			config.Env = append(config.Env, steps.RecoveryEnvVar+"="+recoveryArgv)
		}

		// user config should only be set in build containers
		if user, err := e.getBuildContainerUser(imageDefinition); err != nil {
			return nil, err
		} else {
			config.User = user
		}
	}

	return config, nil
}

// prepareContainerEnvVariables prepares the environment variables for the build container.
// When native steps are enabled, it compresses the list of job variable names and adds them
// to the environment as RUNNER_JOB_VAR_NAMES. This allows step-runner to identify and filter
// out job variables from the OS environment, preventing environment variable size limit issues.
//
// The variable names are gzip-compressed to minimize the size of the RUNNER_JOB_VAR_NAMES
// environment variable itself, which is important on systems with strict environment limits
// (particularly Windows).
//
// For non-native step builds, the function returns the variables unchanged since step-runner
// filtering is not needed.
func (e *executor) prepareContainerEnvVariables() (spec.Variables, error) {
	vars := e.Build.GetAllVariables()

	if !e.Build.UseNativeSteps() {
		return vars, nil
	}

	names := vars.GetAllVariableNames()
	compressedVarNames, err := gzipString(names)
	if err != nil {
		return nil, fmt.Errorf("job variables names compression failed: %w", err)
	}

	v := append([]spec.Variable{}, vars...)
	v = append(v, spec.Variable{
		Key:   runnerJobVarsNames,
		Value: compressedVarNames,
	})

	return v, nil
}

// gzipString compresses a string and returns the compressed string.
func gzipString(src string) (string, error) {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	if _, err := gz.Write([]byte(src)); err != nil {
		return "", fmt.Errorf("writing to gzip writer: %w", err)
	}
	if err := gz.Close(); err != nil {
		return "", fmt.Errorf("closing gzip writer: %w", err)
	}

	return base64.StdEncoding.EncodeToString(b.Bytes()), nil
}

func (e *executor) getBuildContainerUser(imageDefinition spec.Image) (string, error) {
	// runner config takes precedence
	user := e.Config.Docker.User
	if user == "" {
		user = string(imageDefinition.ExecutorOptions.Docker.Expand(e.Build.GetAllVariables()).User)
	}

	if !e.Config.Docker.IsUserAllowed(user) {
		return "", &common.BuildError{
			Inner:         fmt.Errorf("user %q is not an allowed user: %v", user, e.Config.Docker.AllowedUsers),
			FailureReason: common.ConfigurationError,
		}
	}

	return user, nil
}

// getCgroupParent returns the cgroup parent for build containers
func (e *executor) getCgroupParent() string {
	if path := e.Config.GetSlotCgroupPath(e.Build.ExecutorData); path != "" {
		return path
	}
	return e.Config.Docker.CgroupParent
}

// getServiceCgroupParent returns the cgroup parent for service containers
func (e *executor) getServiceCgroupParent() string {
	if path := e.Config.GetServiceSlotCgroupPath(e.Build.ExecutorData); path != "" {
		return path
	}
	return e.Config.Docker.ServiceCgroupParent
}

// memoryResources parses a container's memory, memory_swap and memory_reservation
// settings. An invalid value is a configuration error that fails only the job.
func memoryResources(memory, swap, reservation func() (int64, error)) (container.Resources, error) {
	var (
		r   container.Resources
		err error
	)

	for _, f := range []struct {
		dst *int64
		get func() (int64, error)
	}{
		{&r.Memory, memory},
		{&r.MemorySwap, swap},
		{&r.MemoryReservation, reservation},
	} {
		if *f.dst, err = f.get(); err != nil {
			return container.Resources{}, &common.BuildError{Inner: err, FailureReason: common.ConfigurationError}
		}
	}

	return r, nil
}

func (e *executor) createHostConfig(isBuildContainer, imageIsPrivileged bool) (*container.HostConfig, error) {
	nanoCPUs, err := e.Config.Docker.GetNanoCPUs()
	if err != nil {
		return nil, &common.BuildError{Inner: err, FailureReason: common.ConfigurationError}
	}

	isolation := container.Isolation(e.Config.Docker.Isolation)
	if !isolation.IsValid() {
		return nil, &common.BuildError{
			Inner: fmt.Errorf("the isolation value %q is not valid. "+
				"the valid values are: 'process', 'hyperv', 'default' and an empty string", isolation),
			FailureReason: common.ConfigurationError,
		}
	}

	ulimits, err := e.Config.Docker.GetUlimits()
	if err != nil {
		return nil, &common.BuildError{Inner: err, FailureReason: common.ConfigurationError}
	}

	var (
		useInit *bool
		pidMode container.PidMode
	)
	if isBuildContainer {
		pidMode = container.PidMode(e.Config.Docker.PidMode)
		if e.Build.IsFeatureFlagOn(featureflags.UseInitWithDockerExecutor) {
			yes := true
			useInit = &yes
		}
	}

	// Process security options to handle seccomp profile paths
	securityOpt, err := e.processSecurityOpt(e.Config.Docker.SecurityOpt)
	if err != nil {
		return nil, &common.BuildError{Inner: fmt.Errorf("processing security options: %w", err), FailureReason: common.ConfigurationError}
	}

	dns, err := dnsServerAddrs(e.Config.Docker.DNS)
	if err != nil {
		return nil, &common.BuildError{Inner: err, FailureReason: common.ConfigurationError}
	}

	memory, err := memoryResources(
		e.Config.Docker.GetMemory,
		e.Config.Docker.GetMemorySwap,
		e.Config.Docker.GetMemoryReservation,
	)
	if err != nil {
		return nil, err
	}

	return &container.HostConfig{
		Resources: container.Resources{
			Memory:            memory.Memory,
			MemorySwap:        memory.MemorySwap,
			MemoryReservation: memory.MemoryReservation,
			CgroupParent:      e.getCgroupParent(),
			CpusetCpus:        e.Config.Docker.CPUSetCPUs,
			CpusetMems:        e.Config.Docker.CPUSetMems,
			CPUShares:         e.Config.Docker.CPUShares,
			NanoCPUs:          nanoCPUs,
			Devices:           e.devices,
			DeviceRequests:    e.deviceRequests,
			OomKillDisable:    e.Config.Docker.GetOomKillDisable(),
			DeviceCgroupRules: e.Config.Docker.DeviceCgroupRules,
			Ulimits:           ulimits,
		},
		DNS:           dns,
		DNSSearch:     e.Config.Docker.DNSSearch,
		Runtime:       e.Config.Docker.Runtime,
		Privileged:    e.Config.Docker.Privileged && imageIsPrivileged,
		GroupAdd:      e.Config.Docker.GroupAdd,
		UsernsMode:    container.UsernsMode(e.Config.Docker.UsernsMode),
		CapAdd:        e.Config.Docker.CapAdd,
		CapDrop:       e.Config.Docker.CapDrop,
		SecurityOpt:   securityOpt,
		RestartPolicy: neverRestartPolicy,
		ExtraHosts:    append(e.Config.Docker.ExtraHosts, e.links...),
		NetworkMode:   e.networkMode,
		PidMode:       pidMode,
		IpcMode:       container.IpcMode(e.Config.Docker.IpcMode),
		Links:         e.Config.Docker.Links,
		Binds:         e.volumesManager.Binds(),
		OomScoreAdj:   e.Config.Docker.OomScoreAdjust,
		ShmSize:       e.Config.Docker.ShmSize,
		Isolation:     isolation,
		VolumeDriver:  e.Config.Docker.VolumeDriver,
		VolumesFrom:   e.Config.Docker.VolumesFrom,
		LogConfig:     e.logConfig,
		Tmpfs:         e.Config.Docker.Tmpfs,
		Sysctls:       e.Config.Docker.SysCtls,
		Init:          useInit,
	}, nil
}

func (e *executor) startAndWatchContainer(ctx context.Context, id string, input io.Reader) error {
	dockerExec := exec.NewDocker(e.Context, e.dockerConn, e.waiter, e.Build.Log())

	stdout := e.BuildLogger.Stream(buildlogger.StreamWorkLevel, buildlogger.Stdout)
	defer stdout.Close()

	stderr := e.BuildLogger.Stream(buildlogger.StreamWorkLevel, buildlogger.Stderr)
	defer stderr.Close()

	streams := exec.IOStreams{
		Stdin:  input,
		Stdout: stdout,
		Stderr: stderr,
	}

	var gracefulExitFunc wait.GracefulExitFunc
	if id == e.buildContainerID && e.helperImageInfo.OSType != helperimage.OSTypeWindows &&
		!e.Build.IsFeatureFlagOn(featureflags.UseNativeContainerStop) {
		// Send SIGTERM to all processes in the build container. This is
		// necessary because most shells do not propagate signals to child
		// processes. When FF_USE_NATIVE_CONTAINER_STOP is enabled, we skip
		// this and rely on ContainerStop sending SIGTERM to PID 1, which
		// allows PID 1 to orchestrate its own graceful shutdown.
		gracefulExitFunc = e.sendSIGTERMToContainerProcs
	}

	err := dockerExec.Exec(ctx, id, streams, gracefulExitFunc)

	// if the context is canceled we attempt to remove the container,
	// as Exec making calls such as ContainerAttach that are canceled
	// can leave the container in a state that cannot easily be recovered
	// from.
	if ctx.Err() != nil {
		_ = e.removeContainer(e.Context, id)
	}

	return err
}

func (e *executor) removeContainer(ctx context.Context, id string) error {
	e.BuildLogger.Debugln("Removing container", id)

	e.disconnectNetwork(ctx, id)

	options := client.ContainerRemoveOptions{
		RemoveVolumes: !e.Config.Docker.VolumeKeep,
		Force:         true,
	}

	err := e.dockerConn.ContainerRemove(ctx, id, options)
	if docker.IsErrNotFound(err) {
		return nil
	}
	if err != nil {
		e.BuildLogger.Debugln("Removing container", id, "finished with error", err)
		return fmt.Errorf("removing container: %w", err)
	}

	e.BuildLogger.Debugln("Removed container", id)
	return nil
}

// shouldDisconnectContainer reports whether the container identified by id
// (either a container ID or a container name) should be explicitly
// disconnected from a network it is plugged into.
//
// Matching by container ID is Windows-only. The HNS backend does not release
// endpoints on container removal, so every container (which callers identify
// by ID) must be force-disconnected first (see
// https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/6872 and
// https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39382).
//
// On Linux the ID match is intentionally skipped. ContainerRemove with Force
// already tears networking down, and force-disconnecting a container that has
// exited but is not yet cleaned up triggers a Podman/netavark bug that drops
// the network from Podman's store without a teardown, orphaning the bridge,
// its route and its nftables chain
// (https://github.com/containers/podman/issues/30106). With
// FF_NETWORK_PER_BUILD this leaks one bridge per affected job. The name match
// is kept on all platforms: it only matches the name-based callers that remove
// a stale, same-named container, preserving the pre-19.2.0 behavior.
func (e *executor) shouldDisconnectContainer(id, containerID, pluggedName string) bool {
	if id == pluggedName {
		return true
	}
	return e.info.OSType == osTypeWindows && id == containerID
}

func (e *executor) disconnectNetwork(ctx context.Context, id string) {
	e.BuildLogger.Debugln("Disconnecting container", id, "from networks")

	netList, err := e.dockerConn.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		e.BuildLogger.Debugln("Can't get network list. ListNetworks exited with", err)
		return
	}

	for _, netSummary := range netList {
		// The attached container list is only available via NetworkInspect, so
		// inspect each network to find plugged containers.
		inspected, err := e.dockerConn.NetworkInspect(ctx, netSummary.ID)
		if err != nil {
			continue
		}

		for containerID, pluggedContainer := range inspected.Containers {
			if e.shouldDisconnectContainer(id, containerID, pluggedContainer.Name) {
				// Docker container names include a leading "/", strip it for cleaner logs
				containerName := strings.TrimPrefix(pluggedContainer.Name, "/")
				err = e.dockerConn.NetworkDisconnect(ctx, netSummary.ID, id, true)
				if err != nil {
					e.BuildLogger.Debugln(
						"Can't disconnect container",
						containerName,
						"from network",
						netSummary.Name,
						"->",
						err,
					)
				} else {
					e.BuildLogger.Debugln(
						"Container",
						containerName,
						"disconnected from network",
						netSummary.Name,
					)
				}
				break
			}
		}
	}
}

func (e *executor) verifyAllowedImage(image, optionName string, allowedImages, internalImages []string) error {
	options := common.VerifyAllowedImageOptions{
		Image:          image,
		OptionName:     optionName,
		AllowedImages:  allowedImages,
		InternalImages: internalImages,
	}
	return common.VerifyAllowedImage(options, e.BuildLogger)
}

func (e *executor) expandImageName(imageName string, allowedInternalImages []string) (string, error) {
	defaultDockerImage := e.ExpandValue(e.Config.Docker.Image)
	if imageName != "" {
		image := e.ExpandValue(imageName)
		allowedInternalImages = append(allowedInternalImages, defaultDockerImage)
		err := e.verifyAllowedImage(image, "images", e.Config.Docker.AllowedImages, allowedInternalImages)
		if err != nil {
			return "", err
		}
		return image, nil
	}

	if defaultDockerImage == "" {
		return "", errors.New("no Docker image specified to run the build in")
	}

	e.BuildLogger.
		WithFields(logrus.Fields{
			"executor": "docker",
			"image":    defaultDockerImage,
		}).
		Infoln("Using default image")

	return defaultDockerImage, nil
}

func (e *executor) overwriteEntrypoint(image *spec.Image) []string {
	if len(image.Entrypoint) > 0 {
		if !e.Config.Docker.DisableEntrypointOverwrite {
			return image.Entrypoint
		}

		e.BuildLogger.Warningln("Entrypoint override disabled")
	}

	return nil
}

func connectDocker(ctx context.Context, options common.ExecutorPrepareOptions, e *executor) (err error) {
	_ = e.dockerConn.Close()

	dockerConnection, err := createDockerConnection(ctx, options, e)
	if err != nil {
		return fmt.Errorf("creating docker connection: %w", err)
	}
	// the connection may wrap an SSH tunnel that would otherwise leak
	defer func() {
		if err != nil {
			_ = dockerConnection.Close()
		}
	}()

	info, err := dockerConnection.Info(ctx)
	if err != nil {
		return fmt.Errorf("getting docker info: %w", err)
	}

	serverVersion, err := dockerConnection.ServerVersion(ctx)
	if err != nil {
		return fmt.Errorf("getting server version info: %w", err)
	}

	serverAPIVersion, err := version.NewVersion(serverVersion.APIVersion)
	if err != nil {
		return fmt.Errorf("parsing server API version %q: %w", serverVersion.APIVersion, err)
	}

	if err := validateOSType(info); err != nil {
		return err
	}

	e.BuildLogger.Debugln(fmt.Sprintf(
		"Connected to docker daemon (client version: %s, server version: %s, api version: %s, kernel: %s, os: %s/%s)",
		dockerConnection.ClientVersion(),
		info.ServerVersion,
		serverVersion.APIVersion,
		info.KernelVersion,
		info.OSType,
		info.Architecture,
	))

	e.dockerConn = dockerConnection
	e.info = info
	e.serverAPIVersion = serverAPIVersion
	e.isPodman = isPodmanRuntime(serverVersion)
	e.waiter = wait.NewDockerKillWaiter(dockerConnection)

	return nil
}

// isPodmanRuntime reports whether we're connected to Podman's Docker-compatible API
// rather than Docker Engine.
func isPodmanRuntime(v client.ServerVersionResult) bool {
	if strings.Contains(strings.ToLower(v.Version), "podman") {
		return true
	}

	return slices.ContainsFunc(v.Components, func(c system.ComponentVersion) bool {
		return strings.Contains(strings.ToLower(c.Name), "podman")
	})
}

type contextDialerFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

func environmentDialContext(
	ctx context.Context,
	executorClient executors.Client,
	host string,
	useDockerAutoscalerDialStdio bool,
) (string, contextDialerFunc, error) {
	systemHost := host == ""
	if host == "" {
		host = os.Getenv("DOCKER_HOST")
	}
	if host == "" {
		host = client.DefaultDockerHost
	}

	u, err := client.ParseHostURL(host)
	if err != nil {
		return "", nil, fmt.Errorf("parsing docker host: %w", err)
	}

	if !useDockerAutoscalerDialStdio {
		return u.Scheme, func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := executorClient.Dial(u.Scheme, u.Host)
			if err != nil {
				return nil, fmt.Errorf("dialing environment connection: %w", err)
			}

			return conn, nil
		}, nil
	}

	return "dial-stdio", func(_ context.Context, network, addr string) (net.Conn, error) {
		// DialRun doesn't want just a context for dialing, but one for a long-lived connection, including cleanup.
		// We don't want this context to be cancelled when the job is cancelled or times out since that would prevent
		// cleanup.

		// if the host was explicit, we try to use this even with dial-stdio
		cmd := fmt.Sprintf("docker -H %s system dial-stdio", host)

		// rather than use this system's host, we use the remote system's default
		if systemHost {
			cmd = "docker system dial-stdio"
		}
		return executorClient.DialRun(ctx, cmd)
	}, nil
}

// validateOSType checks if the ExecutorOptions metadata matches with the docker
// info response.
func validateOSType(info system.Info) error {
	switch info.OSType {
	case osTypeLinux, osTypeWindows, osTypeFreeBSD:
		return nil
	}

	return fmt.Errorf("unsupported os type: %s", info.OSType)
}

func (e *executor) createDependencies() error {
	createDependenciesStrategy := []func() error{
		e.createLabeler,
		e.createNetworksManager,
		e.createBuildNetwork,
		e.createPullManager,
		e.bindDevices,
		e.bindDeviceRequests,
		e.createVolumesManager,
		e.createVolumes,
		e.createBuildVolume,
		e.bootstrap,
		e.createServices,
	}

	for _, setup := range createDependenciesStrategy {
		err := setup()
		if err != nil {
			return err
		}
	}

	return nil
}

func (e *executor) resumeDependencies() error {
	envKey, err := common.ParseRuntimeEnvironmentKey(e.Build.RuntimeEnvironmentKey())
	if err != nil {
		e.releaseOnCleanup = true
		return common.NewRuntimeEnvironmentUnavailableError(fmt.Errorf("parse runtime environment key: %w", err))
	}
	fields, err := parseEnvKeyFields(envKey.Fields)
	if err != nil {
		e.releaseOnCleanup = true
		return common.NewRuntimeEnvironmentUnavailableError(fmt.Errorf("parse environment key fields: %w", err))
	}

	// Verify every container before adopting or starting anything.
	acqKey := acquisitionKey(e.Build)

	buildInspect, err := e.dockerConn.ContainerInspect(e.Context, fields.buildContainerID)
	if err != nil {
		if docker.IsErrNotFound(err) {
			e.releaseOnCleanup = true
			return common.NewRuntimeEnvironmentUnavailableError(
				fmt.Errorf("build container %s not found: %w", fields.buildContainerID, err))
		}
		return fmt.Errorf("build container %s inspect: %w", fields.buildContainerID, err)
	}

	if err := e.verifyContainerOwnership(buildInspect, acqKey, "build container"); err != nil {
		e.releaseOnCleanup = true
		return err
	}

	helperInspect, err := e.dockerConn.ContainerInspect(e.Context, fields.helperContainerID)
	if err != nil {
		if docker.IsErrNotFound(err) {
			e.releaseOnCleanup = true
			return common.NewRuntimeEnvironmentUnavailableError(
				fmt.Errorf("helper container %s not found: %w", fields.helperContainerID, err))
		}
		return fmt.Errorf("helper container %s inspect: %w", fields.helperContainerID, err)
	}
	if err := e.verifyContainerOwnership(helperInspect, acqKey, "helper container"); err != nil {
		e.releaseOnCleanup = true
		return err
	}

	serviceInspects, err := e.inspectServiceContainers(fields.serviceContainerIDs, acqKey)
	if err != nil {
		// A transient daemon error must not destroy a healthy environment.
		if errors.Is(err, common.ErrRuntimeEnvironmentUnavailable) {
			e.releaseOnCleanup = true
		}
		return err
	}

	if err := e.verifyEnvironmentExpiry(buildInspect, fields.buildContainerID); err != nil {
		e.releaseOnCleanup = true
		return err
	}

	e.buildContainerID = buildInspect.ID
	e.buildContainer = &buildInspect
	e.helperContainer = &helperInspect

	if err := e.resumeSetupChain(buildInspect, fields, serviceInspects); err != nil {
		return err
	}

	// Register containers for cleanup only after all steps succeed.
	// On failure, the environment stays intact on the VM for retry.
	e.temporary = append(e.temporary, buildInspect.ID, fields.helperContainerID)

	return nil
}

// resumeSetupChain adopts the suspended environment's network, volumes and
// services.
func (e *executor) resumeSetupChain(
	buildInspect container.InspectResponse,
	fields envKeyFields,
	serviceInspects []container.InspectResponse,
) error {
	if err := e.createLabeler(); err != nil {
		return err
	}
	if err := e.createPullManager(); err != nil {
		return err
	}
	if err := e.bindDevices(); err != nil {
		return err
	}
	if err := e.bindDeviceRequests(); err != nil {
		return err
	}
	if err := e.createNetworksManager(); err != nil {
		return err
	}
	if buildInspect.HostConfig == nil {
		return fmt.Errorf("build container %s missing host config", fields.buildContainerID)
	}
	if err := e.networksManager.Adopt(e.Context, buildInspect.HostConfig.NetworkMode); err != nil {
		return err
	}
	e.networkMode = buildInspect.HostConfig.NetworkMode

	if err := e.createVolumesManager(); err != nil {
		return err
	}
	if err := e.volumesManager.Adopt(e.Context, buildInspect.Mounts); err != nil {
		return err
	}

	return e.resumeServices(serviceInspects)
}

// verifyContainerOwnership checks the acquisition key label, or the runner ID
// label when there is no acquisition key.
func (e *executor) verifyContainerOwnership(inspect container.InspectResponse, acqKey, role string) error {
	if inspect.Config == nil {
		return common.NewRuntimeEnvironmentUnavailableError(
			fmt.Errorf("%s %s has no config (label missing)", role, inspect.ID))
	}
	if acqKey == "" {
		got, want := inspect.Config.Labels[common.RuntimeEnvironmentRunnerIDLabel], strconv.FormatInt(e.Config.ID, 10)
		if got != want {
			return common.NewRuntimeEnvironmentUnavailableError(
				fmt.Errorf("%s %s runner ID mismatch: got %q, want %q", role, inspect.ID, got, want))
		}
		return nil
	}
	got := inspect.Config.Labels[labels.AcquisitionKeyLabel]
	if got != acqKey {
		return common.NewRuntimeEnvironmentUnavailableError(
			fmt.Errorf("%s %s acquisition key mismatch: got %q, want %q",
				role, inspect.ID, got, acqKey))
	}
	return nil
}

func (e *executor) inspectServiceContainers(serviceIDs []string, acqKey string) ([]container.InspectResponse, error) {
	inspects := make([]container.InspectResponse, 0, len(serviceIDs))
	for _, svcID := range serviceIDs {
		svcInspect, err := e.dockerConn.ContainerInspect(e.Context, svcID)
		if err != nil {
			if docker.IsErrNotFound(err) {
				return nil, common.NewRuntimeEnvironmentUnavailableError(
					fmt.Errorf("service container %s not found: %w", svcID, err))
			}
			return nil, fmt.Errorf("service container %s inspect: %w", svcID, err)
		}
		if err := e.verifyContainerOwnership(svcInspect, acqKey, "service container"); err != nil {
			return nil, err
		}
		inspects = append(inspects, svcInspect)
	}
	return inspects, nil
}

// verifyEnvironmentExpiry checks the expiry stamped on the build container,
// not the runner's current TTL.
func (e *executor) verifyEnvironmentExpiry(buildInspect container.InspectResponse, containerID string) error {
	if buildInspect.Config == nil {
		return common.NewRuntimeEnvironmentUnavailableError(
			fmt.Errorf("build container %s has no config", containerID))
	}
	stamp, ok := buildInspect.Config.Labels[common.RuntimeEnvironmentExpiresAtLabel]
	if !ok || stamp == "" {
		return common.NewRuntimeEnvironmentUnavailableError(
			fmt.Errorf("build container %s missing expiry stamp", containerID))
	}
	expiresAt, err := common.ParseRuntimeEnvironmentExpiry(stamp)
	if err != nil {
		return common.NewRuntimeEnvironmentUnavailableError(
			fmt.Errorf("build container %s invalid expiry stamp: %w", containerID, err))
	}
	// Keep the original expiry so objects created on resume carry it forward.
	e.expiresAt = expiresAt
	return common.CheckRuntimeEnvironmentExpiry(expiresAt, time.Now())
}

func (e *executor) createVolumes() error {
	e.SetCurrentStage(ExecutorStageCreatingUserVolumes)
	e.BuildLogger.Debugln("Creating user-defined volumes...")

	if e.volumesManager == nil {
		return errVolumesManagerUndefined
	}

	for _, volume := range e.Config.Docker.Volumes {
		err := e.volumesManager.Create(e.Context, volume)
		if err != nil {
			return err
		}
	}

	return nil
}

func (e *executor) createBuildVolume() error {
	e.SetCurrentStage(ExecutorStageCreatingBuildVolumes)
	e.BuildLogger.Debugln("Creating build volume...")

	if e.volumesManager == nil {
		return errVolumesManagerUndefined
	}

	jobsDir := e.Build.RootDir

	var err error

	if e.Build.GetGitStrategy() == common.GitFetch {
		err = e.volumesManager.Create(e.Context, jobsDir)
		if err == nil {
			return nil
		}
	} else {
		err = e.volumesManager.CreateTemporary(e.Context, jobsDir)
	}

	if err != nil {
		var volDefinedErr *volumes.VolumeAlreadyDefinedError
		if !errors.As(err, &volDefinedErr) {
			return err
		}
	}

	return nil
}

func (e *executor) Prepare(options common.ExecutorPrepareOptions) error {
	e.SetCurrentStage(ExecutorStagePrepare)

	if options.Config.Docker == nil {
		return &common.BuildError{
			Inner:         errors.New("missing docker configuration"),
			FailureReason: common.ConfigurationError,
		}
	}

	e.expiresAt = options.Config.RuntimeEnvironmentExpiresAt(time.Now())

	e.AbstractExecutor.PrepareConfiguration(options)

	useAcquisitionSlot(e.Build)

	var err error
	e.logConfig, err = options.Config.Docker.GetLogConfig()
	if err != nil {
		return &common.BuildError{
			Inner:         fmt.Errorf("creating docker log configuration: %w", err),
			FailureReason: common.ConfigurationError,
		}
	}

	if err := options.Config.Docker.ValidateMemory(); err != nil {
		return &common.BuildError{Inner: err, FailureReason: common.ConfigurationError}
	}

	// The guards read only the build and config, so they run before Connect:
	// a refused job neither dials the instance nor creates a docker object.
	// Each returns a BuildError, so prepare is not retried.
	if err := e.checkSuspendResumeGuards(options); err != nil {
		return err
	}

	err = e.dockerConnector.Connect(e.Context, options, e)
	if err != nil {
		return err
	}

	e.helperImageInfo, err = e.prepareHelperImage()
	if err != nil {
		return err
	}

	// setup default executor options based on OS type
	e.setupDefaultExecutorOptions(e.helperImageInfo.OSType)

	err = e.prepareBuildsDir(options)
	if err != nil {
		return err
	}

	err = e.AbstractExecutor.PrepareBuildAndShell()
	if err != nil {
		return err
	}

	if e.BuildShell.PassFile {
		return &common.BuildError{
			Inner:         errors.New("docker doesn't support shells that require script file"),
			FailureReason: common.ConfigurationError,
		}
	}

	imageName, err := e.expandImageName(e.Build.Image.Name, []string{})
	if err != nil {
		return err
	}

	if e.Build.RuntimeEnvironmentKey() != "" {
		e.BuildLogger.Println("Resuming Docker executor...")
		err = e.resumeDependencies()
	} else {
		e.BuildLogger.Println("Using Docker executor with image", imageName, "...")
		if e.Config.Docker.VolumeKeep {
			e.BuildLogger.Warningln("volume_keep is enabled: Docker volumes will not be removed after job completion and may accumulate on disk")
		}
		err = e.createDependencies()
	}

	return err
}

func (e *executor) setupDefaultExecutorOptions(os string) {
	switch os {
	case helperimage.OSTypeWindows:
		e.DefaultBuildsDir = `C:\builds`
		e.DefaultCacheDir = `C:\cache`

		e.ExecutorOptions.Shell.Shell = shells.SNPowershell
		e.ExecutorOptions.Shell.RunnerCommand = "gitlab-runner-helper"

		if e.volumeParser == nil {
			e.volumeParser = parser.NewWindowsParser(e.ExpandValue)
		}

		if e.newVolumePermissionSetter == nil {
			e.newVolumePermissionSetter = func() (permission.Setter, error) {
				return permission.NewDockerWindowsSetter(), nil
			}
		}

	default:
		e.DefaultBuildsDir = `/builds`
		e.DefaultCacheDir = `/cache`

		e.ExecutorOptions.Shell.Shell = "bash"
		e.ExecutorOptions.Shell.RunnerCommand = "/usr/bin/gitlab-runner-helper"

		if e.volumeParser == nil {
			e.volumeParser = parser.NewLinuxParser(e.ExpandValue)
		}

		if e.newVolumePermissionSetter == nil {
			e.newVolumePermissionSetter = func() (permission.Setter, error) {
				helperImage, err := e.getHelperImage()
				if err != nil {
					return nil, err
				}

				return permission.NewDockerLinuxSetter(e.dockerConn, e.Build.Log(), helperImage), nil
			}
		}
	}
}

func (e *executor) prepareHelperImage() (helperimage.Info, error) {
	cfg := helperimage.Config{
		OSType:                e.info.OSType,
		Architecture:          e.info.Architecture,
		KernelVersion:         e.info.KernelVersion,
		Shell:                 e.Config.Shell,
		Flavor:                e.ExpandValue(e.Config.Docker.HelperImageFlavor),
		ProxyExec:             e.Config.IsProxyExec(),
		Concrete:              e.Build.IsFeatureFlagOn(featureflags.UseConcrete),
		HelperImageOverridden: e.ExpandValue(e.Config.Docker.HelperImage) != "",
	}
	if warning := helperimage.FlavorWarning(cfg); warning != "" {
		e.BuildLogger.Warningln(warning)
	}

	info, err := helperimage.Get(common.AppVersion.Version, cfg)
	if err != nil {
		return info, err
	}
	if info.VersionFallback {
		e.logVersionFallback(info.Warnings)
		return info, nil
	}
	for _, w := range info.Warnings {
		e.BuildLogger.Warningln(w)
	}
	return info, nil
}

// logVersionFallback logs the note that an older helper image was chosen for an
// unknown Windows build. Windows runs older container images on newer hosts under
// Hyper-V isolation. Under process isolation it depends on the host: on Azure,
// Server 2025 ran the 21H2 image but not 1809, Server 2022 did not run 1809, and
// Windows 11 24H2 ran 21H2 but not 1809
// (https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39956).
// Microsoft publishes no rule we can compute, so we fall back and warn rather
// than block.
// https://learn.microsoft.com/en-us/virtualization/windowscontainers/deploy-containers/version-compatibility
func (e *executor) logVersionFallback(notes []string) {
	iso := container.Isolation(e.Config.Docker.Isolation)
	if iso.IsDefault() {
		iso = e.info.Isolation
	}
	if iso.IsHyperV() {
		for _, n := range notes {
			e.BuildLogger.Println(n)
		}
		return
	}
	for _, n := range notes {
		e.BuildLogger.Warningln(n)
	}
	e.BuildLogger.Warningln(
		"Process isolation may not run an older Windows container image on this host." +
			" If the helper container fails to start, set isolation = \"hyperv\"" +
			" or configure helper_image.",
	)
}

func (e *executor) prepareBuildsDir(options common.ExecutorPrepareOptions) error {
	if e.volumeParser == nil {
		return &common.BuildError{Inner: fmt.Errorf("missing volume parser"), FailureReason: common.RunnerSystemFailure}
	}

	isHostMounted, err := volumes.IsHostMountedVolume(e.volumeParser, e.RootDir(), options.Config.Docker.Volumes...)
	if err != nil {
		return &common.BuildError{Inner: err, FailureReason: common.ConfigurationError}
	}

	// We need to set proper value for e.SharedBuildsDir because
	// it's required to properly start the job, what is done inside of
	// e.AbstractExecutor.Prepare()
	// And a started job is required for Volumes Manager to work, so it's
	// done before the manager is even created.
	if isHostMounted {
		e.SharedBuildsDir = true
	}

	return nil
}

// checkSuspendResumeGuards refuses suspend/resume setups whose environments
// the cleanup can't reach.
func (e *executor) checkSuspendResumeGuards(options common.ExecutorPrepareOptions) error {
	build := options.Build
	cfg := options.Config

	rtKey := build.RuntimeEnvironmentKey()
	acqKey := acquisitionKey(build)
	willSuspend := build.WillSuspend()

	if (willSuspend || rtKey != "") && acqKey == "" {
		return &common.BuildError{
			Inner:         errors.New("docker TTL suspend/resume requires the docker-autoscaler executor"),
			FailureReason: common.ConfigurationError,
		}
	}

	if (willSuspend || rtKey != "") && cfg.Autoscaler != nil && cfg.Autoscaler.VMIsolation.Enabled {
		return &common.BuildError{
			Inner:         errors.New("docker TTL suspend/resume is not supported with vm_isolation"),
			FailureReason: common.ConfigurationError,
		}
	}

	// The two dial modes can reach different daemons (environmentDialContext).
	// Release only sees the runner config value, and a resume with a different
	// value would look for its containers on another daemon.
	if willSuspend || rtKey != "" {
		buildDialStdio := build.IsFeatureFlagOn(featureflags.UseDockerAutoscalerDialStdio)
		configDialStdio := cfg.IsFeatureFlagOn(featureflags.UseDockerAutoscalerDialStdio)
		if buildDialStdio != configDialStdio {
			return &common.BuildError{
				Inner:         errors.New("FF_USE_DOCKER_AUTOSCALER_DIAL_STDIO must be set at the runner level, not as a CI variable"),
				FailureReason: common.ConfigurationError,
			}
		}
	}

	if !willSuspend {
		return nil
	}

	// Must be enabled at the runner level. A CI variable alone would create
	// environments the shared sweep never visits (it gates on the runner-level FF).
	if !cfg.IsFeatureFlagOn(featureflags.SuspendableEnvironments) {
		return &common.BuildError{
			Inner:         errors.New("FF_SUSPENDABLE_ENVIRONMENTS must be enabled at the runner level"),
			FailureReason: common.ConfigurationError,
		}
	}

	// Release filters by the runner-id label. A zero ID would match the
	// environments of every runner with an unset ID.
	if cfg.ID <= 0 {
		return &common.BuildError{
			Inner:         errors.New("docker TTL suspend requires a positive runner registration ID"),
			FailureReason: common.ConfigurationError,
		}
	}

	return nil
}

func (e *executor) Cleanup() {
	if e.Config.Docker == nil {
		// if there's no Docker config, we got here because Prepare() failed
		// and there's nothing to cleanup.
		return
	}

	e.SetCurrentStage(ExecutorStageCleanup)

	defer func() {
		if err := e.dockerConn.Close(); err != nil {
			e.BuildLogger.WithFields(log.DeprecatedField("error", err)).Debugln("Failed to close the client")
		}
	}()

	// Release by label while the tunnel is still open: the defer above closes it
	// after this block returns.
	if e.releaseOnCleanup {
		e.performLabelRelease()
		e.AbstractExecutor.Cleanup()
		return
	}

	if e.suspended {
		e.BuildLogger.Debugln("Job suspended; preserving containers, volumes, and network")
		e.AbstractExecutor.Cleanup()
		return
	}

	var wg sync.WaitGroup

	// create a new context for cleanup in case the main context has expired or been cancelled.
	ctx, cancel := context.WithTimeout(context.Background(), dockerCleanupTimeout)
	defer cancel()

	remove := func(id string) {
		wg.Go(func() {
			if err := e.removeContainer(ctx, id); err != nil {
				e.BuildLogger.WithFields(log.DeprecatedField("error", err)).Errorln("Failed to remove container", id)
			}
		})
	}

	for _, temporaryID := range e.temporary {
		remove(temporaryID)
	}

	wg.Wait()

	if err := e.cleanupVolume(ctx); err != nil {
		e.BuildLogger.WithFields(log.DeprecatedField("error", err)).Errorln("Failed to cleanup volumes")
	}

	if err := e.cleanupNetwork(ctx); err != nil {
		networkFields := logrus.Fields{
			"network": e.networkMode.NetworkName(),
		}
		log.AddDeprecatedField(networkFields, "error", err)
		e.BuildLogger.WithFields(networkFields).Errorln("Failed to remove network for build")
	}

	e.AbstractExecutor.Cleanup()
}

// performLabelRelease runs label-based teardown for an expired or
// label-mismatched suspended environment.
func (e *executor) performLabelRelease() {
	acqKey := acquisitionKey(e.Build)
	if e.dockerConn == nil {
		e.BuildLogger.WithFields(logrus.Fields{"acquisition_key": acqKey}).
			Errorln("Environment unreachable during label-based release; containers left on instance")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), dockerCleanupTimeout)
	defer cancel()
	err := releaseByLabel(ctx, e.dockerConn, e.Config.ID, acqKey)
	switch {
	case err == nil:
	case errors.Is(err, autoscaler.ErrEnvironmentNotFound):
		// Expected when a resume found the environment's containers gone.
		e.BuildLogger.Debugln("Label-based release found no containers; the environment is already gone")
	default:
		releaseFields := logrus.Fields{"acquisition_key": acqKey}
		log.AddDeprecatedField(releaseFields, "error", err)
		e.BuildLogger.WithFields(releaseFields).
			Errorln("Label-based release failed; some resources may remain on instance")
	}
}

// sendSIGTERMToContainerProcs exec's into the specified container and executes the script
// shells.sendSIGTERMToContainerProcs, which (unsurprisingly) sends SIGTERM to all processes in the container. This
// Effectively gives the processes in the container a chance to exit gracefully (if they listen for SIGTERM).
func (e *executor) sendSIGTERMToContainerProcs(ctx context.Context, containerID string) error {
	e.BuildLogger.Debugln("Emitting SIGTERM to processes in container", containerID)
	return e.execScriptOnContainer(ctx, containerID, shells.ContainerSigTermScriptForLinux)
}

// isContainerNotRunning reports whether err is the daemon's "exec on a non-running
// container" error. Docker returns this as 409 Conflict (caught by errdefs.IsConflict),
// but Podman's docker-compat API returns 500, which doesn't map to any errdefs
// predicate — so we fall back to matching the message, which is stable across both.
func isContainerNotRunning(err error) bool {
	return err != nil && strings.Contains(err.Error(), "can only create exec sessions on running containers")
}

// Because docker error types are in fact interfaces with a unique identifying method, it's not possible to use
// errors.Is or errors.As on them. And because we wrap those errors as they are returned up the chain, we can't use
// errdefs directly. Do this instead.
func shouldIgnoreDockerError(err error, isFuncs ...func(error) bool) bool {
	if err == nil {
		return true
	}
	for e := err; e != nil; e = errors.Unwrap(e) {
		for _, is := range isFuncs {
			if is(e) {
				return true
			}
		}
	}
	return false
}

func (e *executor) execScriptOnContainer(ctx context.Context, containerID string, script ...string) (err error) {
	action := ""
	execConfig := client.ExecCreateOptions{
		TTY:          false,
		AttachStderr: true,
		AttachStdout: true,
		Cmd:          append([]string{"sh", "-c"}, script...),
	}

	defer func() {
		if !shouldIgnoreDockerError(err, errdefs.IsConflict, errdefs.IsNotFound, isContainerNotRunning) {
			e.Config.Log().WithFields(log.DeprecatedField("error", err)).Warningln(action, err)
		}
	}()

	exec, err := e.dockerConn.ContainerExecCreate(ctx, containerID, execConfig)
	if err != nil {
		action = "Failed to exec create to container:"
		return err
	}

	resp, err := e.dockerConn.ContainerExecAttach(ctx, exec.ID, client.ExecAttachOptions{})
	if err != nil {
		action = "Failed to exec attach to container:"
		return err
	}
	defer resp.Close()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		<-ctx.Done()
		resp.Close()
	}()

	// Copy any output generated by running the script (typically there will be none) to runner's stdout/stderr...
	_, err = stdcopy.StdCopy(os.Stdout, os.Stderr, resp.Reader)
	if err != nil {
		action = "Failed to read from attached container:"
		return err
	}

	return nil
}

func (e *executor) cleanupVolume(ctx context.Context) error {
	if e.volumesManager == nil {
		e.BuildLogger.Debugln("Volumes manager is empty, skipping volumes cleanup")
		return nil
	}

	err := e.volumesManager.RemoveTemporary(ctx)
	if err != nil {
		return fmt.Errorf("remove temporary volumes: %w", err)
	}

	return nil
}

func (e *executor) createHostConfigForServiceHealthCheck(service *serviceInfo) *container.HostConfig {
	var extraHosts []string

	// we only get a service IP from the default network, for other networks, Docker
	// already provides DNS entries
	for _, ip := range service.IP {
		extraHosts = append(extraHosts, service.ID[:min(12, len(service.ID))]+":"+ip)
	}

	return &container.HostConfig{
		RestartPolicy: neverRestartPolicy,
		ExtraHosts:    extraHosts,
		NetworkMode:   e.networkMode,
		LogConfig:     e.logConfig,
	}
}

// addServiceHealthCheckEnvironment returns environment variables mimicing
// the legacy container links networking feature of Docker, where environment
// variables are provided with the hostname and port of the linked service our
// health check is performed against.
//
// The hostname we provide is the container's short ID (the first 12 characters
// of a full container ID). The short ID, as opposed to the full ID, is
// internally resolved to the container's IP address by Docker's built-in DNS
// service.
//
// The legacy container links (https://docs.docker.com/network/links/) network
// feature is deprecated. When we remove support for links, the healthcheck
// system can be updated to no longer rely on environment variables
func (e *executor) addServiceHealthCheckEnvironment(service *serviceInfo) ([]string, error) {
	environment := []string{}

	if len(service.Ports) == 0 {
		return environment, fmt.Errorf("service %q has no exposed ports", service.Name)
	}

	environment = append(environment, "WAIT_FOR_SERVICE_TCP_ADDR="+service.ID[:12])
	for _, port := range service.Ports {
		environment = append(environment, fmt.Sprintf("WAIT_FOR_SERVICE_%d_TCP_PORT=%d", port, port))
	}

	return environment, nil
}

//nolint:gocognit
func (e *executor) getContainerIPAndExposedPorts(id string) ([]string, []int, error) {
	// We either wait for the user's provided timeout, or our default, whichever is larger.
	//
	// The reason we don't wait for the smaller timeout is because users often set WaitForServicesTimeout=-1,
	// or a low number, to indicate they want to skip the healthcheck. In this scenario, we're not using
	// it for the healthcheck, but the wait for the container to come up.
	timeout := max(e.Config.Docker.WaitForServicesTimeout, common.DefaultWaitForServicesTimeout)

	var inspect container.InspectResponse
	start := time.Now()
	for {
		if time.Since(start) > time.Duration(timeout)*time.Second {
			return nil, nil, fmt.Errorf("service failed to start after %v", time.Since(start))
		}

		var err error
		inspect, err = e.dockerConn.ContainerInspect(e.Context, id)
		if err != nil {
			return nil, nil, err
		}

		if inspect.State.Status != container.StateCreated {
			break
		}
		time.Sleep(time.Second)
	}

	// Per-network addresses live under NetworkSettings.Networks.
	var ip []string
	for _, netCfg := range inspect.NetworkSettings.Networks {
		if netCfg == nil {
			continue
		}
		if netCfg.IPAddress.IsValid() {
			ip = append(ip, netCfg.IPAddress.String())
		}
		if netCfg.GlobalIPv6Address.IsValid() {
			ip = append(ip, netCfg.GlobalIPv6Address.String())
		}
	}

	for _, env := range inspect.Config.Env {
		key, val, ok := strings.Cut(env, "=")
		if !ok {
			continue
		}

		if strings.EqualFold(key, "HEALTHCHECK_TCP_PORT") {
			port, err := strconv.ParseInt(val, 10, 32)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid health check tcp port: %v", val)
			}

			return ip, []int{int(port)}, nil
		}
	}

	// maxPortsCheck is the maximum number of ports that we'll check to see
	// if a service is running
	const maxPortsCheck = 20

	var ports []int
	for port := range inspect.Config.ExposedPorts {
		if port.Proto() == "tcp" {
			ports = append(ports, int(port.Num()))
		}
	}

	// Exposed ports are individual entries in an unordered map, so sort before
	// applying the cap to deterministically keep the lowest-numbered ports.
	sort.Ints(ports)
	if len(ports) > maxPortsCheck {
		ports = ports[:maxPortsCheck]
	}

	return ip, ports, nil
}

func (e *executor) readContainerLogs(containerID string) string {
	var buf bytes.Buffer

	options := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Timestamps: true,
	}

	hijacked, err := e.dockerConn.ContainerLogs(e.Context, containerID, options)
	if err != nil {
		return strings.TrimSpace(err.Error())
	}
	defer func() { _ = hijacked.Close() }()

	// limit how much data we read from the container log to
	// avoid memory exhaustion
	w := limitwriter.New(&buf, ServiceLogOutputLimit)

	_, _ = stdcopy.StdCopy(w, w, hijacked)
	return strings.TrimSpace(buf.String())
}

// prepareContainerLabels returns a map of the default labels combined with the passed otherLabels
// and the docker labels from the config.
func (e *executor) prepareContainerLabels(otherLabels map[string]string) map[string]string {
	l := e.labeler.Labels(otherLabels)

	for k, v := range e.Config.Docker.ContainerLabels {
		l[k] = e.Build.Variables.ExpandValue(v)
	}

	// The raw container_labels above can name an environment label, so the
	// environment labels are applied again on top.
	maps.Copy(l, e.labeler.EnvLabels())

	return l
}
