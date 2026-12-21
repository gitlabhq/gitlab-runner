package networks

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/moby/moby/api/types/container"
	network "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/internal/labels"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/docker"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
)

const (
	osTypeWindows = "windows"

	defaultRetryBackoff = 500 * time.Millisecond
)

var errBuildNetworkExists = errors.New("build network is not empty")

type Manager interface {
	Create(ctx context.Context, networkMode string, enableIPv6 bool) (container.NetworkMode, error)
	Inspect(ctx context.Context) (network.Inspect, error)
	Cleanup(ctx context.Context) error
	// Adopt takes ownership of an existing network from a previously suspended
	// build. User-defined networks are inspected to verify they still exist;
	// built-in modes (bridge, none, default, etc.) are recorded as-is.
	Adopt(ctx context.Context, networkMode container.NetworkMode) error
}

type manager struct {
	logger  debugLogger
	client  docker.Client
	build   *common.Build
	labeler labels.Labeler

	networkMode  container.NetworkMode
	buildNetwork network.Inspect
	perBuild     bool

	// daemonOSType is the OS type reported by the Docker daemon. It is not the
	// OS of the runner manager, which may differ when the daemon is remote.
	daemonOSType string
	// retryBackoff is the base delay between network creation attempts; the
	// delay before attempt N is (N-1)*retryBackoff.
	retryBackoff time.Duration
}

// Option configures a manager.
type Option func(*manager)

// WithDaemonOSType sets the OS type reported by the Docker daemon (for example
// "windows" or "linux"). Network creation is retried only for Windows daemons.
func WithDaemonOSType(osType string) Option {
	return func(m *manager) {
		m.daemonOSType = osType
	}
}

func NewManager(
	logger debugLogger,
	dockerClient docker.Client,
	build *common.Build,
	labeler labels.Labeler,
	opts ...Option,
) Manager {
	m := &manager{
		logger:       logger,
		client:       dockerClient,
		build:        build,
		labeler:      labeler,
		retryBackoff: defaultRetryBackoff,
	}

	for _, opt := range opts {
		opt(m)
	}

	return m
}

func (m *manager) Create(ctx context.Context, networkMode string, enableIPv6 bool) (container.NetworkMode, error) {
	m.networkMode = container.NetworkMode(networkMode)
	m.perBuild = false

	if networkMode != "" {
		return m.networkMode, nil
	}

	if !m.build.IsFeatureFlagOn(featureflags.NetworkPerBuild) {
		return m.networkMode, nil
	}

	if m.buildNetwork.ID != "" {
		return "", errBuildNetworkExists
	}

	networkName := m.build.GetNetworkName()

	m.logger.Debugln("Creating build network ", networkName)

	networkResponse, err := m.createNetwork(ctx, networkName, enableIPv6)
	if err != nil {
		return "", err
	}

	// Inspect the created network to save its details
	m.buildNetwork, err = m.client.NetworkInspect(ctx, networkResponse.ID)
	if err != nil {
		return "", err
	}

	m.networkMode = container.NetworkMode(networkName)
	m.perBuild = true

	return m.networkMode, nil
}

// createNetwork creates the build network. On Windows Docker daemons, HNS can
// fail intermittently when networks are created concurrently, so creation is
// attempted up to WINDOWS_NETWORK_ATTACH_ATTEMPTS times. Other daemons always
// make exactly one attempt. The daemon OS is used rather than the runner
// manager OS because the daemon may be remote.
//
// The error of the last failed attempt is returned unchanged.
func (m *manager) createNetwork(
	ctx context.Context,
	networkName string,
	enableIPv6 bool,
) (client.NetworkCreateResult, error) {
	maxAttempts := 1
	if m.daemonOSType == osTypeWindows {
		maxAttempts = max(1, m.build.Settings().WindowsNetworkAttachAttempts)
	}

	var (
		result client.NetworkCreateResult
		err    error
	)

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			m.logger.Debugln("Retrying build network creation:", fmt.Sprintf("attempt %d of %d", attempt, maxAttempts))

			// Wait for the backoff or context cancellation.
			timer := time.NewTimer(time.Duration(attempt-1) * m.retryBackoff)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return client.NetworkCreateResult{}, ctx.Err()
			}
		}

		result, err = m.client.NetworkCreate(
			ctx,
			networkName,
			client.NetworkCreateOptions{
				Labels:     m.labeler.Labels(map[string]string{}),
				EnableIPv6: &enableIPv6,
				Options:    networkOptionsFromConfig(m.build.Runner.Docker),
			},
		)
		if err == nil {
			return result, nil
		}

		m.logger.Debugln(
			"Build network creation failed:",
			fmt.Sprintf("attempt %d of %d: %v", attempt, maxAttempts, err),
		)
	}

	return result, err
}

func networkOptionsFromConfig(config *common.DockerConfig) map[string]string {
	networkOptions := make(map[string]string)
	if config != nil && config.NetworkMTU != 0 {
		networkOptions["com.docker.network.driver.mtu"] = strconv.Itoa(config.NetworkMTU)
	}

	return networkOptions
}

func (m *manager) Inspect(ctx context.Context) (network.Inspect, error) {
	if !m.perBuild {
		return network.Inspect{}, nil
	}

	m.logger.Debugln("Inspect docker network: ", m.buildNetwork.ID)

	return m.client.NetworkInspect(ctx, m.buildNetwork.ID)
}

func (m *manager) Cleanup(ctx context.Context) error {
	if !m.build.IsFeatureFlagOn(featureflags.NetworkPerBuild) {
		return nil
	}

	if !m.perBuild {
		return nil
	}

	m.logger.Debugln("Removing network: ", m.buildNetwork.ID)

	err := m.client.NetworkRemove(ctx, m.buildNetwork.ID)
	if err != nil {
		return fmt.Errorf("docker remove network %s: %w", m.buildNetwork.ID, err)
	}

	return nil
}

// Adopt records an existing network as the build's network. If mode is a
// user-defined network it is inspected to verify it still exists; otherwise
// the mode is recorded as-is. Used by the suspend/resume flow to attach to a
// network created by a prior job. The network is treated as per-build, and so
// removed on Cleanup, only if the runner created it for this environment: a
// shared network_mode network is never torn down by a resumed job.
func (m *manager) Adopt(ctx context.Context, mode container.NetworkMode) error {
	// On Windows, IsHost() always returns false and IsUserDefined() does
	// not exclude "host". In practice, Windows containers cannot use host networking.
	if !mode.IsUserDefined() {
		m.networkMode = mode
		m.perBuild = false
		return nil
	}

	inspect, err := m.client.NetworkInspect(ctx, string(mode))
	if err != nil {
		return fmt.Errorf("build network %s not found: %w", mode, err)
	}
	m.buildNetwork = inspect
	m.networkMode = mode
	m.perBuild = m.ownsNetwork(inspect.Labels)
	return nil
}

// ownsNetwork reports whether the runner created the network for this
// environment: it carries this runner's ID and, under docker-autoscaler, this
// environment's acquisition key.
func (m *manager) ownsNetwork(networkLabels map[string]string) bool {
	env := m.labeler.EnvLabels()
	runnerID := env[common.RuntimeEnvironmentRunnerIDLabel]
	if runnerID == "" || networkLabels[common.RuntimeEnvironmentRunnerIDLabel] != runnerID {
		return false
	}
	key := env[labels.AcquisitionKeyLabel]
	return key == "" || networkLabels[labels.AcquisitionKeyLabel] == key
}
