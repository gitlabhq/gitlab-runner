package common

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"sigs.k8s.io/yaml"

	"github.com/BurntSushi/toml"
	"github.com/docker/go-units"
	"github.com/moby/moby/api/types/container"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"

	api "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"gitlab.com/gitlab-org/gitlab-runner/cache/cacheconfig"
	"gitlab.com/gitlab-org/gitlab-runner/common/config/runner"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/helpers"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/docker"
	dockerauth "gitlab.com/gitlab-org/gitlab-runner/helpers/docker/auth"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/process"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/timeperiod"
	"gitlab.com/gitlab-org/gitlab-runner/referees"
)

type (
	DockerPullPolicy = spec.PullPolicy
	DockerSysCtls    map[string]string
)

type KubernetesHookHandlerType string

const (
	PullPolicyAlways       = "always"
	PullPolicyNever        = "never"
	PullPolicyIfNotPresent = "if-not-present"

	DNSPolicyNone                    KubernetesDNSPolicy = "none"
	DNSPolicyDefault                 KubernetesDNSPolicy = "default"
	DNSPolicyClusterFirst            KubernetesDNSPolicy = "cluster-first"
	DNSPolicyClusterFirstWithHostNet KubernetesDNSPolicy = "cluster-first-with-host-net"

	GenerateArtifactsMetadataVariable = "RUNNER_GENERATE_ARTIFACTS_METADATA"

	UnknownSystemID = "unknown"

	DefaultConnectionMaxAge = 15 * time.Minute
)

const mask = "[MASKED]"

var (
	errPatchConversion = errors.New("converting patch to json")
	errPatchAmbiguous  = errors.New("ambiguous patch: both patch path and patch provided")
	errPatchFileFail   = errors.New("loading patch file")
)

// InvalidTimePeriodsError represents that the time period specified is not valid.
type InvalidTimePeriodsError struct {
	periods []string
	cause   error
}

func NewInvalidTimePeriodsError(periods []string, cause error) *InvalidTimePeriodsError {
	return &InvalidTimePeriodsError{periods: periods, cause: cause}
}

func (e *InvalidTimePeriodsError) Error() string {
	return fmt.Sprintf("invalid time periods %v, caused by: %v", e.periods, e.cause)
}

func (e *InvalidTimePeriodsError) Is(err error) bool {
	_, ok := err.(*InvalidTimePeriodsError)

	return ok
}

func (e *InvalidTimePeriodsError) Unwrap() error {
	return e.cause
}

// GetPullPolicies returns a validated list of pull policies, falling back to a predefined value if empty,
// or returns an error if the list is not valid
func (c DockerConfig) GetPullPolicies() ([]DockerPullPolicy, error) {
	// Default policy is always
	if len(c.PullPolicy) == 0 {
		return []DockerPullPolicy{PullPolicyAlways}, nil
	}

	// Verify pull policies
	policies := make([]DockerPullPolicy, len(c.PullPolicy))
	for idx, p := range c.PullPolicy {
		switch p {
		case PullPolicyAlways, PullPolicyIfNotPresent, PullPolicyNever:
			policies[idx] = DockerPullPolicy(p)
		default:
			return []DockerPullPolicy{}, fmt.Errorf("unsupported pull_policy config: %q", p)
		}
	}

	return policies, nil
}

// GetAllowedPullPolicies returns a validated list of allowed pull policies,
// falling back to a predefined value if empty, or returns an error if the list is not valid
func (c DockerConfig) GetAllowedPullPolicies() ([]DockerPullPolicy, error) {
	if len(c.AllowedPullPolicies) == 0 {
		return c.GetPullPolicies()
	}

	// Verify allowed pull policies
	policies := make([]DockerPullPolicy, len(c.AllowedPullPolicies))
	for idx, p := range c.AllowedPullPolicies {
		switch p {
		case PullPolicyAlways, PullPolicyIfNotPresent, PullPolicyNever:
			policies[idx] = p
		default:
			return []DockerPullPolicy{}, fmt.Errorf("unsupported allowed_pull_policies config: %q", p)
		}
	}

	return policies, nil
}

func (c DockerConfig) IsUserAllowed(user string) bool {
	// default image user is allowed.
	if user == "" {
		return true
	}

	// if neither a user nor allowed-users have been specified in the runner config, any user is allowed.
	if len(c.AllowedUsers) == 0 && c.User == "" {
		return true
	}

	// if allowed-users was not configured, it defaults to the single user configured in the runner.
	allowedUsers := c.AllowedUsers
	if len(allowedUsers) == 0 {
		allowedUsers = []string{c.User}
	}

	return slices.Contains(allowedUsers, user)
}

func (c KubernetesConfig) GetAllowedPullPolicies() ([]api.PullPolicy, error) {
	if len(c.AllowedPullPolicies) == 0 {
		return c.GetPullPolicies()
	}

	// Verify allowed pull policies
	pullPolicies, err := c.ConvertFromDockerPullPolicy(c.AllowedPullPolicies)
	if err != nil {
		return nil, fmt.Errorf("allowed_pull_policies config: %w", err)
	}

	return pullPolicies, nil
}

type allowListKind string

const (
	allowListKindUser  allowListKind = "user"
	allowListKindGroup allowListKind = "group"
)

// parseID parses a numeric UID/GID string into an int64.
func parseID(s string) (int64, error) {
	return strconv.ParseInt(s, 10, 64)
}

// allowListContainsID reports whether any entry in allowedList parses to the given id.
// Non-numeric entries are logged as a warning and skipped.
func allowListContainsID(id int64, kind allowListKind, allowedList []string) bool {
	for _, entry := range allowedList {
		entryID, err := parseID(entry)
		if err != nil {
			logrus.Warningf("ignoring non-numeric %s allowlist entry %q", kind, entry)
			continue
		}
		if entryID == id {
			return true
		}
	}
	return false
}

func (c KubernetesConfig) isUserOrGroupAllowed(idStr string, kind allowListKind, allowedList []string) error {
	// default image user is allowed.
	if idStr == "" {
		return nil
	}

	id, err := parseID(idStr)
	if err != nil {
		return fmt.Errorf("%s %q is invalid: %w", kind, idStr, err)
	}

	// Root requires explicit permission in allowlist, even if allowlist is empty.
	// Compare numerically so that "00", "000", etc. are all treated as UID/GID 0.
	if id == 0 {
		if allowListContainsID(0, kind, allowedList) {
			return nil
		}
		return fmt.Errorf("%s %q is not in the allowed list: %v", kind, idStr, allowedList)
	}

	// if no allowed-users/groups have been specified in the runner config, any non-root user is allowed.
	if len(allowedList) == 0 {
		return nil
	}

	if allowListContainsID(id, kind, allowedList) {
		return nil
	}
	return fmt.Errorf("%s %q is not in the allowed list: %v", kind, idStr, allowedList)
}

func (c KubernetesConfig) IsUserAllowed(user string) error {
	return c.isUserOrGroupAllowed(user, allowListKindUser, c.AllowedUsers)
}

func (c KubernetesConfig) IsGroupAllowed(group string) error {
	return c.isUserOrGroupAllowed(group, allowListKindGroup, c.AllowedGroups)
}

// StringOrArray implements UnmarshalTOML to unmarshal either a string or array of strings.
type StringOrArray []string

func (p *StringOrArray) UnmarshalTOML(data any) error {
	switch v := data.(type) {
	case string:
		*p = StringOrArray{v}
	case []any:
		for _, vv := range v {
			switch item := vv.(type) {
			case string:
				*p = append(*p, item)
			default:
				return fmt.Errorf(
					"cannot load value of type %s into a StringOrArray",
					reflect.TypeOf(item).String(),
				)
			}
		}
	default:
		return fmt.Errorf("cannot load value of type %s into a StringOrArray", reflect.TypeOf(v).String())
	}

	return nil
}

// UnmarshalFlag appends the comma-separated items of a command line flag or
// environment variable value to the list, so a repeated flag accumulates like
// the other list flags and "always,if-not-present" gives the same list as
// "always" and "if-not-present" passed separately. An empty value clears the
// list.
func (p *StringOrArray) UnmarshalFlag(value string) error {
	if value == "" {
		*p = StringOrArray{}
		return nil
	}
	for item := range strings.SplitSeq(value, ",") {
		*p = append(*p, strings.TrimSpace(item))
	}
	return nil
}

type DockerConfig struct {
	docker.Credentials
	Hostname                   string              `toml:"hostname,omitempty" json:"hostname" long:"hostname" env:"DOCKER_HOSTNAME" description:"Custom container hostname"`
	Image                      string              `toml:"image" json:"image" long:"image" env:"DOCKER_IMAGE" description:"Docker image to be used"`
	Runtime                    string              `toml:"runtime,omitempty" json:"runtime" long:"runtime" env:"DOCKER_RUNTIME" description:"Docker runtime to be used"`
	Memory                     string              `toml:"memory,omitempty" json:"memory" long:"memory" env:"DOCKER_MEMORY" description:"Memory limit (format: <number>[<unit>]). Unit can be one of b, k, m, or g. Minimum is 4M."`
	MemorySwap                 string              `toml:"memory_swap,omitempty" json:"memory_swap" long:"memory-swap" env:"DOCKER_MEMORY_SWAP" description:"Total memory limit (memory + swap, format: <number>[<unit>]). Unit can be one of b, k, m, or g."`
	MemoryReservation          string              `toml:"memory_reservation,omitempty" json:"memory_reservation" long:"memory-reservation" env:"DOCKER_MEMORY_RESERVATION" description:"Memory soft limit (format: <number>[<unit>]). Unit can be one of b, k, m, or g."`
	CgroupParent               string              `toml:"cgroup_parent,omitempty" json:"cgroup_parent" long:"cgroup-parent" env:"DOCKER_CGROUP_PARENT" description:"String value containing the cgroup parent to use"`
	CPUSetCPUs                 string              `toml:"cpuset_cpus,omitempty" json:"cpuset_cpus" long:"cpuset-cpus" env:"DOCKER_CPUSET_CPUS" description:"String value containing the cgroups CpusetCpus to use"`
	CPUSetMems                 string              `toml:"cpuset_mems,omitempty" json:"cpuset_mems" long:"cpuset-mems" env:"DOCKER_CPUSET_MEMS" description:"String value containing the cgroups CpusetMems to use"`
	CPUS                       string              `toml:"cpus,omitempty" json:"cpus" long:"cpus" env:"DOCKER_CPUS" description:"Number of CPUs"`
	CPUShares                  int64               `toml:"cpu_shares,omitzero" json:"cpu_shares" long:"cpu-shares" env:"DOCKER_CPU_SHARES" description:"Number of CPU shares"`
	DNS                        []string            `toml:"dns,omitempty" json:"dns,omitempty" long:"dns" env:"DOCKER_DNS" description:"A list of DNS servers for the container to use"`
	DNSSearch                  []string            `toml:"dns_search,omitempty" json:"dns_search,omitempty" long:"dns-search" env:"DOCKER_DNS_SEARCH" description:"A list of DNS search domains"`
	Privileged                 bool                `toml:"privileged,omitzero" json:"privileged" long:"privileged" env:"DOCKER_PRIVILEGED" description:"Give extended privileges to container"`
	ServicesPrivileged         *bool               `toml:"services_privileged,omitempty" json:"services_privileged,omitempty" long:"services_privileged" env:"DOCKER_SERVICES_PRIVILEGED" description:"When set this will give or remove extended privileges to container services"`
	DisableEntrypointOverwrite bool                `toml:"disable_entrypoint_overwrite,omitzero" json:"disable_entrypoint_overwrite" long:"disable-entrypoint-overwrite" env:"DOCKER_DISABLE_ENTRYPOINT_OVERWRITE" description:"Disable the possibility for a container to overwrite the default image entrypoint"`
	User                       string              `toml:"user,omitempty" json:"user" long:"user" env:"DOCKER_USER" description:"Run all commands in the container as the specified user."`
	AllowedUsers               []string            `toml:"allowed_users,omitempty" json:"allowed_users,omitempty" long:"allowed_users" env:"DOCKER_ALLOWED_USERS" description:"List of allowed users under which to run commands in the build container."`
	GroupAdd                   []string            `toml:"group_add" json:"group_add,omitempty" long:"group-add" env:"DOCKER_GROUP_ADD" description:"Add additional groups to join"`
	UsernsMode                 string              `toml:"userns_mode,omitempty" json:"userns_mode" long:"userns" env:"DOCKER_USERNS_MODE" description:"User namespace to use"`
	CapAdd                     []string            `toml:"cap_add" json:"cap_add,omitempty" long:"cap-add" env:"DOCKER_CAP_ADD" description:"Add Linux capabilities"`
	ServicesCapAdd             []string            `toml:"services_cap_add" json:"services_cap_add,omitempty" long:"services-cap-add" env:"DOCKER_SERVICES_CAP_ADD" description:"Add Linux capabilities to container services"`
	CapDrop                    []string            `toml:"cap_drop" json:"cap_drop,omitempty" long:"cap-drop" env:"DOCKER_CAP_DROP" description:"Drop Linux capabilities"`
	ServicesCapDrop            []string            `toml:"services_cap_drop" json:"services_cap_drop,omitempty" long:"services-cap-drop" env:"DOCKER_SERVICES_CAP_DROP" description:"Drop Linux capabilities from container services"`
	OomKillDisable             bool                `toml:"oom_kill_disable,omitzero" json:"oom_kill_disable" long:"oom-kill-disable" env:"DOCKER_OOM_KILL_DISABLE" description:"Do not kill processes in a container if an out-of-memory (OOM) error occurs"`
	OomScoreAdjust             int                 `toml:"oom_score_adjust,omitzero" json:"oom_score_adjust" long:"oom-score-adjust" env:"DOCKER_OOM_SCORE_ADJUST" description:"Adjust OOM score"`
	SecurityOpt                []string            `toml:"security_opt" json:"security_opt,omitempty" long:"security-opt" env:"DOCKER_SECURITY_OPT" description:"Security Options"`
	ServicesSecurityOpt        []string            `toml:"services_security_opt" json:"services_security_opt,omitempty" long:"services-security-opt" env:"DOCKER_SERVICES_SECURITY_OPT" description:"Security Options for container services"`
	Devices                    []string            `toml:"devices" json:"devices,omitempty" long:"devices" env:"DOCKER_DEVICES" description:"Add a host device to the container"`
	DeviceCgroupRules          []string            `toml:"device_cgroup_rules,omitempty" json:"device_cgroup_rules,omitempty" long:"device-cgroup-rules" env:"DOCKER_DEVICE_CGROUP_RULES" description:"Add a device cgroup rule to the container"`
	Gpus                       string              `toml:"gpus,omitempty" json:"gpus" long:"gpus" env:"DOCKER_GPUS" description:"Request GPUs to be used by Docker"`
	ServicesDevices            map[string][]string `toml:"services_devices,omitempty" json:"services_devices,omitempty" long:"services_devices" env:"DOCKER_SERVICES_DEVICES" description:"A toml table/json object with the format key=values. Expose host devices to services based on image name."`
	DisableCache               bool                `toml:"disable_cache,omitzero" json:"disable_cache" long:"disable-cache" env:"DOCKER_DISABLE_CACHE" description:"Disable all container caching"`
	Volumes                    []string            `toml:"volumes,omitempty" json:"volumes,omitempty" long:"volumes" env:"DOCKER_VOLUMES" description:"Bind-mount a volume and create it if it doesn't exist prior to mounting. Can be specified multiple times once per mountpoint, e.g. --docker-volumes 'test0:/test0' --docker-volumes 'test1:/test1'"`
	VolumeKeep                 bool                `toml:"volume_keep,omitzero" json:"volume_keep" long:"volume-keep" env:"DOCKER_VOLUME_KEEP" description:"Do not delete volumes on container removal. Enabling can lead to increase in storage"`
	VolumeDriver               string              `toml:"volume_driver,omitempty" json:"volume_driver" long:"volume-driver" env:"DOCKER_VOLUME_DRIVER" description:"Volume driver to be used"`
	VolumeDriverOps            map[string]string   `toml:"volume_driver_ops,omitempty" json:"volume_driver_ops,omitempty" long:"volume-driver-ops" env:"DOCKER_VOLUME_DRIVER_OPS" description:"A toml table/json object with the format key=values. Volume driver ops to be specified"`
	CacheDir                   string              `toml:"cache_dir,omitempty" json:"cache_dir" long:"cache-dir" env:"DOCKER_CACHE_DIR" description:"Directory where to store caches"`
	ExtraHosts                 []string            `toml:"extra_hosts,omitempty" json:"extra_hosts,omitempty" long:"extra-hosts" env:"DOCKER_EXTRA_HOSTS" description:"Add a custom host-to-IP mapping"`
	VolumesFrom                []string            `toml:"volumes_from,omitempty" json:"volumes_from,omitempty" long:"volumes-from" env:"DOCKER_VOLUMES_FROM" description:"A list of volumes to inherit from another container"`
	NetworkMode                string              `toml:"network_mode,omitempty" json:"network_mode" long:"network-mode" env:"DOCKER_NETWORK_MODE" description:"Add container to a custom network"`
	PidMode                    string              `toml:"pid_mode,omitempty" json:"pid_mode" long:"pid-mode" env:"DOCKER_PID_MODE" description:"Run the container in a specific PID space"`
	IpcMode                    string              `toml:"ipcmode,omitempty" json:"ipcmode" long:"ipcmode" env:"DOCKER_IPC_MODE" description:"Select IPC mode for container"`
	MacAddress                 string              `toml:"mac_address,omitempty" json:"mac_address" long:"mac-address" env:"DOCKER_MAC_ADDRESS" description:"Container MAC address (e.g., 92:d0:c6:0a:29:33)"`
	Links                      []string            `toml:"links,omitempty" json:"links,omitempty" long:"links" env:"DOCKER_LINKS" description:"Add link to another container"`
	Services                   []Service           `toml:"services,omitempty" json:"services,omitempty" description:"Add service that is started with container"`
	ServicesLimit              *int                `toml:"services_limit,omitempty" json:"services_limit,omitempty" long:"services-limit" env:"DOCKER_SERVICES_LIMIT" description:"The maximum amount of services allowed"`
	ServiceMemory              string              `toml:"service_memory,omitempty" json:"service_memory" long:"service-memory" env:"DOCKER_SERVICE_MEMORY" description:"Service memory limit (format: <number>[<unit>]). Unit can be one of b (if omitted), k, m, or g. Minimum is 4M."`
	ServiceMemorySwap          string              `toml:"service_memory_swap,omitempty" json:"service_memory_swap" long:"service-memory-swap" env:"DOCKER_SERVICE_MEMORY_SWAP" description:"Service total memory limit (memory + swap, format: <number>[<unit>]). Unit can be one of b (if omitted), k, m, or g."`
	ServiceMemoryReservation   string              `toml:"service_memory_reservation,omitempty" json:"service_memory_reservation" long:"service-memory-reservation" env:"DOCKER_SERVICE_MEMORY_RESERVATION" description:"Service memory soft limit (format: <number>[<unit>]). Unit can be one of b (if omitted), k, m, or g."`
	ServiceCgroupParent        string              `toml:"service_cgroup_parent,omitempty" json:"service_cgroup_parent" long:"service-cgroup-parent" env:"DOCKER_SERVICE_CGROUP_PARENT" description:"String value containing the cgroup parent to use for service"`
	ServiceSlotCgroupTemplate  string              `toml:"service_slot_cgroup_template,omitempty" json:"service_slot_cgroup_template" long:"service-slot-cgroup-template" env:"DOCKER_SERVICE_SLOT_CGROUP_TEMPLATE" description:"Template for service slot-derived cgroup names (use ${slot} placeholder)"`
	ServiceCPUSetCPUs          string              `toml:"service_cpuset_cpus,omitempty" json:"service_cpuset_cpus" long:"service-cpuset-cpus" env:"DOCKER_SERVICE_CPUSET_CPUS" description:"String value containing the cgroups CpusetCpus to use for service"`
	ServiceCPUS                string              `toml:"service_cpus,omitempty" json:"service_cpus" long:"service-cpus" env:"DOCKER_SERVICE_CPUS" description:"Number of CPUs for service"`
	ServiceCPUShares           int64               `toml:"service_cpu_shares,omitzero" json:"service_cpu_shares" long:"service-cpu-shares" env:"DOCKER_SERVICE_CPU_SHARES" description:"Number of CPU shares for service"`
	ServiceGpus                string              `toml:"service_gpus,omitempty" json:"service_gpus" long:"service_gpus" env:"DOCKER_SERVICE_GPUS" description:"Request GPUs to be used by Docker for services"`
	WaitForServicesTimeout     int                 `toml:"wait_for_services_timeout,omitzero" json:"wait_for_services_timeout" long:"wait-for-services-timeout" env:"DOCKER_WAIT_FOR_SERVICES_TIMEOUT" description:"How long to wait for service startup"`
	AllowedImages              []string            `toml:"allowed_images,omitempty" json:"allowed_images,omitempty" long:"allowed-images" env:"DOCKER_ALLOWED_IMAGES" description:"Image allowlist"`
	AllowedPrivilegedImages    []string            `toml:"allowed_privileged_images,omitempty" json:"allowed_privileged_images,omitempty" long:"allowed-privileged-images" env:"DOCKER_ALLOWED_PRIVILEGED_IMAGES" description:"Privileged image allowlist"`
	AllowedPrivilegedServices  []string            `toml:"allowed_privileged_services,omitempty" json:"allowed_privileged_services,omitempty" long:"allowed-privileged-services" env:"DOCKER_ALLOWED_PRIVILEGED_SERVICES" description:"Privileged Service allowlist"`
	AllowedPullPolicies        []DockerPullPolicy  `toml:"allowed_pull_policies,omitempty" json:"allowed_pull_policies,omitempty" long:"allowed-pull-policies" env:"DOCKER_ALLOWED_PULL_POLICIES" description:"Pull policy allowlist"`
	AllowedServices            []string            `toml:"allowed_services,omitempty" json:"allowed_services,omitempty" long:"allowed-services" env:"DOCKER_ALLOWED_SERVICES" description:"Service allowlist"`
	PullPolicy                 StringOrArray       `toml:"pull_policy,omitempty" json:"pull_policy,omitempty" long:"pull-policy" env:"DOCKER_PULL_POLICY" description:"Image pull policy: never, if-not-present, always"`
	Isolation                  string              `toml:"isolation,omitempty" json:"isolation" long:"isolation" env:"DOCKER_ISOLATION" description:"Container isolation technology. Windows only"`
	ShmSize                    int64               `toml:"shm_size,omitempty" json:"shm_size" long:"shm-size" env:"DOCKER_SHM_SIZE" description:"Shared memory size for docker images (in bytes)"`
	Tmpfs                      map[string]string   `toml:"tmpfs,omitempty" json:"tmpfs,omitempty" long:"tmpfs" env:"DOCKER_TMPFS" description:"A toml table/json object with the format key=values. When set this will mount the specified path in the key as a tmpfs volume in the main container, using the options specified as key. For the supported options, see the documentation for the unix 'mount' command"`
	ServicesTmpfs              map[string]string   `toml:"services_tmpfs,omitempty" json:"services_tmpfs,omitempty" long:"services-tmpfs" env:"DOCKER_SERVICES_TMPFS" description:"A toml table/json object with the format key=values. When set this will mount the specified path in the key as a tmpfs volume in all the service containers, using the options specified as key. For the supported options, see the documentation for the unix 'mount' command"`
	SysCtls                    DockerSysCtls       `toml:"sysctls,omitempty" json:"sysctls,omitempty" long:"sysctls" env:"DOCKER_SYSCTLS" description:"Sysctl options, a toml table/json object of key=value. Value is expected to be a string."`
	HelperImage                string              `toml:"helper_image,omitempty" json:"helper_image" long:"helper-image" env:"DOCKER_HELPER_IMAGE" description:"[ADVANCED] Override the default helper image used to clone repos and upload artifacts"`
	HelperImageFlavor          string              `toml:"helper_image_flavor,omitempty" json:"helper_image_flavor" long:"helper-image-flavor" env:"DOCKER_HELPER_IMAGE_FLAVOR" description:"Set helper image flavor (alpine, ubuntu), defaults to alpine"`
	ContainerLabels            map[string]string   `toml:"container_labels,omitempty" json:"container_labels,omitempty" long:"container-labels" description:"A toml table/json object of key-value. Value is expected to be a string. When set, this will create containers with the given container labels. Environment variables will be substituted for values here."`
	EnableIPv6                 bool                `toml:"enable_ipv6,omitempty" json:"enable_ipv6" long:"enable-ipv6" description:"Enable IPv6 for automatically created networks. This is only takes affect when the feature flag FF_NETWORK_PER_BUILD is enabled."`
	Ulimit                     map[string]string   `toml:"ulimit,omitempty" json:"ulimit,omitempty" long:"ulimit" env:"DOCKER_ULIMIT" description:"Ulimit options for container"`
	NetworkMTU                 int                 `toml:"network_mtu,omitempty" json:"network_mtu" long:"network-mtu" description:"MTU of the Docker network created for the job IFF the FF_NETWORK_PER_BUILD feature-flag was specified."`
	LogOptions                 map[string]string   `toml:"log_options,omitempty" json:"log_options,omitempty" long:"log-options" env:"DOCKER_LOG_OPTIONS" description:"Log driver options for json-file logging"`
}

type InstanceConfig struct {
	AllowedImages     []string `toml:"allowed_images,omitempty" json:",omitempty" description:"When VM Isolation is enabled, allowed images controls which images a job is allowed to specify"`
	UseCommonBuildDir bool     `toml:"use_common_build_dir,omitempty" json:"use_common_build_dir,omitempty" description:"When use common build dir is enabled, all jobs will use the same build directory. This can only be enabled when VM isolation is enabled or a max use count is 1."`
}

type AutoscalerConfig struct {
	CapacityPerInstance int                      `toml:"capacity_per_instance,omitempty"`
	MaxUseCount         int                      `toml:"max_use_count,omitempty"`
	MaxInstances        int                      `toml:"max_instances,omitempty"`
	Plugin              string                   `toml:"plugin,omitempty"`
	PluginConfig        AutoscalerSettingsMap    `toml:"plugin_config,omitempty" json:"plugin_config,omitempty"`
	ConnectorConfig     ConnectorConfig          `toml:"connector_config,omitempty"`
	Policy              []AutoscalerPolicyConfig `toml:"policy,omitempty" json:",omitempty"`

	InstanceReadyCommand        string                  `toml:"instance_ready_command,omitempty" json:",omitempty"`
	InstanceAcquireTimeout      time.Duration           `toml:"instance_acquire_timeout,omitempty" json:",omitempty"`
	UpdateInterval              time.Duration           `toml:"update_interval,omitempty" json:",omitempty"`
	UpdateIntervalWhenExpecting time.Duration           `toml:"update_interval_when_expecting,omitempty" json:",omitempty"`
	DeletionRetryInterval       time.Duration           `toml:"deletion_retry_interval,omitempty" json:",omitempty"`
	ShutdownDeletionInterval    time.Duration           `toml:"shutdown_deletion_interval,omitempty" json:",omitempty"`
	ShutdownDeletionRetries     int                     `toml:"shutdown_deletion_retries,omitempty" json:",omitempty"`
	FailureThreshold            int                     `toml:"failure_threshold,omitempty" json:",omitempty"`
	ScaleThrottle               AutoscalerScaleThrottle `toml:"scale_throttle,omitempty"`
	ReservationThrottling       *bool                   `toml:"reservation_throttling,omitempty" json:",omitempty"`

	LogInternalIP bool `toml:"log_internal_ip,omitempty" json:",omitempty"`
	LogExternalIP bool `toml:"log_external_ip,omitempty" json:",omitempty"`

	DeleteInstancesOnShutdown bool `toml:"delete_instances_on_shutdown,omitempty" json:",omitempty"`

	VMIsolation VMIsolation `toml:"vm_isolation,omitempty"`

	StateStorage AutoscalerStateStorage `toml:"state_storage,omitempty"`

	// instance_operation_time_buckets was introduced some time ago, so we can't just delete it.
	// Someone can already depend on that setting.
	// Instead, it's now used as a way to define "default" buckets for the different operation
	// types, and more specific settings can be used to adjust what's needed to be adjusted.
	InstanceOperationTimeBuckets []float64 `toml:"instance_operation_time_buckets,omitempty" json:",omitempty"`

	InstanceCreationTimeBuckets  []float64 `toml:"instance_creation_time_buckets,omitempty" json:",omitempty"`
	InstanceIsRunningTimeBuckets []float64 `toml:"instance_is_running_time_buckets,omitempty" json:",omitempty"`
	InstanceDeletionTimeBuckets  []float64 `toml:"instance_deletion_time_buckets,omitempty" json:",omitempty"`
	InstanceReadinessTimeBuckets []float64 `toml:"instance_readiness_time_buckets,omitempty" json:",omitempty"`

	InstanceLifeDurationBuckets []float64 `toml:"instance_life_duration_buckets,omitempty" json:",omitempty"`
}

type AutoscalerStateStorage struct {
	Enabled bool   `toml:"enabled,omitempty" json:",omitempty"`
	Dir     string `toml:"dir,omitempty" json:",omitempty"`

	KeepInstanceWithAcquisitions bool `toml:"keep_instance_with_acquisitions,omitempty" json:",omitempty"`
}

type AutoscalerScaleThrottle struct {
	Limit int `toml:"limit,omitempty" json:",omitempty"`
	Burst int `toml:"burst,omitempty" json:",omitempty"`
}

func (c AutoscalerConfig) GetInstanceCreationTimeBuckets() []float64 {
	if len(c.InstanceCreationTimeBuckets) > 0 {
		return c.InstanceCreationTimeBuckets
	}
	return c.InstanceOperationTimeBuckets
}

func (c AutoscalerConfig) GetInstanceIsRunningTimeBuckets() []float64 {
	if len(c.InstanceIsRunningTimeBuckets) > 0 {
		return c.InstanceIsRunningTimeBuckets
	}
	return c.InstanceOperationTimeBuckets
}

func (c AutoscalerConfig) GetInstanceDeletionTimeBuckets() []float64 {
	if len(c.InstanceDeletionTimeBuckets) > 0 {
		return c.InstanceDeletionTimeBuckets
	}
	return c.InstanceOperationTimeBuckets
}

func (c AutoscalerConfig) GetInstanceReadinessTimeBuckets() []float64 {
	if len(c.InstanceReadinessTimeBuckets) > 0 {
		return c.InstanceReadinessTimeBuckets
	}
	return c.InstanceOperationTimeBuckets
}

type VMIsolation struct {
	Enabled         bool                  `toml:"enabled,omitempty"`
	NestingHost     string                `toml:"nesting_host,omitempty"`
	NestingConfig   AutoscalerSettingsMap `toml:"nesting_config,omitempty" json:",omitempty"`
	Image           string                `toml:"image,omitempty"`
	ConnectorConfig ConnectorConfig       `toml:"connector_config,omitempty"`
}

type ConnectorConfig struct {
	OS                   string        `toml:"os,omitempty"`
	Arch                 string        `toml:"arch,omitempty"`
	Protocol             string        `toml:"protocol,omitempty"`
	ProtocolPort         int           `toml:"protocol_port,omitempty"`
	Username             string        `toml:"username,omitempty"`
	Password             string        `toml:"password,omitempty"`
	KeyPathname          string        `toml:"key_path,omitempty"`
	UseStaticCredentials bool          `toml:"use_static_credentials,omitempty"`
	Keepalive            time.Duration `toml:"keepalive,omitempty"`
	Timeout              time.Duration `toml:"timeout,omitempty"`
	UseExternalAddr      bool          `toml:"use_external_addr,omitempty"`
}

type AutoscalerSettingsMap map[string]any

func (settings AutoscalerSettingsMap) JSON() ([]byte, error) {
	return json.Marshal(settings)
}

type AutoscalerPolicyConfig struct {
	Periods          []string      `toml:"periods,omitempty" json:",omitempty"`
	Timezone         string        `toml:"timezone,omitempty"`
	IdleCount        int           `toml:"idle_count,omitempty"`
	IdleTime         time.Duration `toml:"idle_time,omitempty" json:",omitempty" jsonschema:"minimum=1000000000"`
	ScaleFactor      float64       `toml:"scale_factor,omitempty"`
	ScaleFactorLimit int           `toml:"scale_factor_limit,omitempty"`
	PreemptiveMode   *bool         `toml:"preemptive_mode,omitempty" json:"preemptive_mode,omitempty"`
}

func (policy *AutoscalerPolicyConfig) PreemptiveModeEnabled() bool {
	if policy.PreemptiveMode == nil {
		return policy.IdleCount > 0
	}
	return *policy.PreemptiveMode
}

type DockerMachine struct {
	MaxGrowthRate int `toml:"MaxGrowthRate,omitzero" long:"max-growth-rate" env:"MACHINE_MAX_GROWTH_RATE" description:"Maximum machines being provisioned concurrently, set to 0 for unlimited"`

	IdleCount       int      `long:"idle-nodes" env:"MACHINE_IDLE_COUNT" description:"Maximum idle machines"`
	IdleScaleFactor float64  `long:"idle-scale-factor" env:"MACHINE_IDLE_SCALE_FACTOR" description:"(Experimental) Defines what factor of in-use machines should be used as current idle value, but never more then defined IdleCount. 0.0 means use IdleCount as a static number (defaults to 0.0). Must be defined as float number."`
	IdleCountMin    int      `long:"idle-count-min" env:"MACHINE_IDLE_COUNT_MIN" description:"Minimal number of idle machines when IdleScaleFactor is in use. Defaults to 1."`
	IdleTime        int      `toml:"IdleTime,omitzero" long:"idle-time" env:"MACHINE_IDLE_TIME" description:"Minimum time after node can be destroyed"`
	MaxBuilds       int      `toml:"MaxBuilds,omitzero" long:"max-builds" env:"MACHINE_MAX_BUILDS" description:"Maximum number of builds processed by machine"`
	MachineDriver   string   `long:"machine-driver" env:"MACHINE_DRIVER" description:"The driver to use when creating machine"`
	MachineName     string   `long:"machine-name" env:"MACHINE_NAME" description:"The template for machine name (needs to include %s)"`
	MachineOptions  []string `long:"machine-options" json:",omitempty" env:"MACHINE_OPTIONS" description:"Additional machine creation options"`

	MachineOptionsWithName []string `long:"machine-options-with-name" json:",omitempty" env:"MACHINE_OPTIONS_WITH_NAME" description:"Template for additional options that may reference the machine name (need to include %s)"`

	MaxRemovalAttempts int `toml:"MaxRemovalAttempts,omitzero" long:"max-removal-attempts" env:"MACHINE_MAX_REMOVAL_ATTEMPTS" description:"Maximum attempts at removing a machine before giving up (defaults to 30)"`

	RemoveWithoutStop bool `toml:"RemoveWithoutStop,omitzero" long:"remove-without-stop" env:"MACHINE_REMOVE_WITHOUT_STOP" description:"(Experimental) Remove machines without running 'docker-machine stop' first (default: false)"`

	HeartbeatInterval time.Duration `toml:"HeartbeatInterval,omitzero" long:"heartbeat-interval" env:"MACHINE_HEARTBEAT_INTERVAL" description:"How often to refresh a provider-side liveness label on each tracked machine (e.g. '30m'), so external cleanup can tell tracked machines from orphaned ones. 0 disables it (default)"`

	WarmupIdleFraction  float64       `toml:"WarmupIdleFraction,omitzero" long:"warmup-idle-fraction" env:"MACHINE_WARMUP_IDLE_FRACTION" description:"(Experimental) Fraction of IdleCount to build as the idle target during warm-up, regardless of IdleScaleFactor. Between 0 and 1; 0 disables warm-up (default)"`
	WarmupDuration      time.Duration `toml:"WarmupDuration,omitzero" long:"warmup-duration" env:"MACHINE_WARMUP_DURATION" description:"(Experimental) How long warm-up lasts from the runner's first machine acquisition (defaults to 10m)"`
	WarmupReadyFraction float64       `toml:"WarmupReadyFraction,omitzero" long:"warmup-ready-fraction" env:"MACHINE_WARMUP_READY_FRACTION" description:"(Experimental) Fraction of the warm-up idle target (WarmupIdleFraction x IdleCount), not of IdleCount, that must be booted before /health/ready reports ready. Between 0 and 1; 0 selects the default 0.8"`

	CreationBreaker *DockerMachineCreationBreaker `toml:"creation_breaker,omitempty" json:",omitempty" namespace:"creation-breaker" description:"(Experimental) Stop creating machines for a while when most recent creations fail"`

	OffPeakPeriods   []string `toml:"OffPeakPeriods,omitempty" json:",omitempty" description:"Time periods when the scheduler is in the OffPeak mode. DEPRECATED"`              // DEPRECATED
	OffPeakTimezone  string   `toml:"OffPeakTimezone,omitempty" description:"Timezone for the OffPeak periods (defaults to Local). DEPRECATED"`                                 // DEPRECATED
	OffPeakIdleCount int      `toml:"OffPeakIdleCount,omitzero" description:"Maximum idle machines when the scheduler is in the OffPeak mode. DEPRECATED"`                      // DEPRECATED
	OffPeakIdleTime  int      `toml:"OffPeakIdleTime,omitzero" description:"Minimum time after machine can be destroyed when the scheduler is in the OffPeak mode. DEPRECATED"` // DEPRECATED

	AutoscalingConfigs []*DockerMachineAutoscaling `toml:"autoscaling" json:",omitempty" description:"Ordered list of configurations for autoscaling periods (last match wins)"`
}

type DockerMachineCreationBreaker struct {
	Enabled      bool          `toml:"enabled,omitempty" json:"enabled,omitempty" long:"enabled" env:"MACHINE_CREATION_BREAKER_ENABLED" description:"Stop creating machines for a while when most recent creations fail, instead of retrying at the rate the failures allow (default: false)"`
	FailureRate  float64       `toml:"failure_rate,omitempty" json:"failure_rate,omitempty" long:"failure-rate" env:"MACHINE_CREATION_BREAKER_FAILURE_RATE" description:"Fraction of the creations started within the window that must have failed to stop creation (default: 0.5)"`
	Window       time.Duration `toml:"window,omitempty" json:"window,omitempty" long:"window" env:"MACHINE_CREATION_BREAKER_WINDOW" description:"How far back creations are counted (default: 1m)"`
	Settle       time.Duration `toml:"settle,omitempty" json:"settle,omitempty" long:"settle" env:"MACHINE_CREATION_BREAKER_SETTLE" description:"Creations younger than this are not counted yet, so fast failures are not judged before the successes started with them can return (default: 5s)"`
	MinCreations int           `toml:"min_creations,omitempty" json:"min_creations,omitempty" long:"min-creations" env:"MACHINE_CREATION_BREAKER_MIN_CREATIONS" description:"Creation does not stop before this many counted creations (default: 20)"`
	OpenInitial  time.Duration `toml:"open_initial,omitempty" json:"open_initial,omitempty" long:"open-initial" env:"MACHINE_CREATION_BREAKER_OPEN_INITIAL" description:"How long creation stays stopped the first time; doubles each time the probes that follow all fail (default: 5s)"`
	OpenMax      time.Duration `toml:"open_max,omitempty" json:"open_max,omitempty" long:"open-max" env:"MACHINE_CREATION_BREAKER_OPEN_MAX" description:"Longest time creation stays stopped (default: 1m)"`
	Probes       int           `toml:"probes,omitempty" json:"probes,omitempty" long:"probes" env:"MACHINE_CREATION_BREAKER_PROBES" description:"Creations allowed at once after a stop, to find out whether the provider recovered (default: MaxGrowthRate/10, at least 1)"`
}

type DockerMachineShutdownDrain struct {
	Enabled      bool          `toml:"enabled,omitempty" json:"enabled,omitempty" description:"Enable draining idle machines on shutdown (default: false)"`
	Early        bool          `toml:"early,omitempty" json:"early,omitempty" description:"Start removing idle machines as soon as the runner stops requesting jobs, instead of after the last job finishes (default: false)"`
	Concurrency  int           `toml:"concurrency,omitempty" json:"concurrency,omitempty" description:"Number of concurrent machines to remove during shutdown drain (default: 3)"`
	MaxRetries   int           `toml:"max_retries,omitempty" json:"max_retries,omitempty" description:"Maximum number of retries for removing a machine during drain (default: 3)"`
	RetryBackoff time.Duration `toml:"retry_backoff,omitempty" json:"retry_backoff,omitempty" description:"Base backoff duration between retries during drain (default: 5s)"`
}

type DockerMachineAutoscaling struct {
	Periods         []string `long:"periods" json:",omitempty" description:"List of crontab expressions for this autoscaling configuration"`
	Timezone        string   `long:"timezone" description:"Timezone for the periods (defaults to Local)"`
	IdleCount       int      `long:"idle-count" description:"Maximum idle machines when this configuration is active"`
	IdleScaleFactor float64  `long:"idle-scale-factor" description:"(Experimental) Defines what factor of in-use machines should be used as current idle value, but never more then defined IdleCount. 0.0 means use IdleCount as a static number (defaults to 0.0). Must be defined as float number."`
	IdleCountMin    int      `long:"idle-count-min" description:"Minimal number of idle machines when IdleScaleFactor is in use. Defaults to 1."`
	IdleTime        int      `long:"idle-time" description:"Minimum time after which and idle machine can be destroyed when this configuration is active"`
	compiledPeriods *timeperiod.TimePeriod
}

type ParallelsConfig struct {
	BaseName         string   `toml:"base_name" json:"base_name" long:"base-name" env:"PARALLELS_BASE_NAME" description:"VM name to be used"`
	TemplateName     string   `toml:"template_name,omitempty" json:"template_name" long:"template-name" env:"PARALLELS_TEMPLATE_NAME" description:"VM template to be created"`
	DisableSnapshots bool     `toml:"disable_snapshots,omitzero" json:"disable_snapshots" long:"disable-snapshots" env:"PARALLELS_DISABLE_SNAPSHOTS" description:"Disable snapshotting to speedup VM creation"`
	TimeServer       string   `toml:"time_server,omitempty" json:"time_server" long:"time-server" env:"PARALLELS_TIME_SERVER" description:"Timeserver to sync the guests time from. Defaults to time.apple.com"`
	AllowedImages    []string `toml:"allowed_images,omitempty" json:"allowed_images,omitempty" long:"allowed-images" env:"PARALLELS_ALLOWED_IMAGES" description:"Image (base_name) allowlist"`
}

type VirtualBoxConfig struct {
	BaseName         string   `toml:"base_name" json:"base_name" long:"base-name" env:"VIRTUALBOX_BASE_NAME" description:"VM name to be used"`
	BaseSnapshot     string   `toml:"base_snapshot,omitempty" json:"base_snapshot" long:"base-snapshot" env:"VIRTUALBOX_BASE_SNAPSHOT" description:"Name or UUID of a specific VM snapshot to clone"`
	BaseFolder       string   `toml:"base_folder" json:"base_folder" long:"base-folder" env:"VIRTUALBOX_BASE_FOLDER" description:"Folder in which to save the new VM. If empty, uses VirtualBox default"`
	DisableSnapshots bool     `toml:"disable_snapshots,omitzero" json:"disable_snapshots" long:"disable-snapshots" env:"VIRTUALBOX_DISABLE_SNAPSHOTS" description:"Disable snapshotting to speedup VM creation"`
	AllowedImages    []string `toml:"allowed_images,omitempty" json:"allowed_images,omitempty" long:"allowed-images" env:"VIRTUALBOX_ALLOWED_IMAGES" description:"Image allowlist"`
	StartType        string   `toml:"start_type" json:"start_type" long:"start-type" env:"VIRTUALBOX_START_TYPE" description:"Graphical front-end type"`
}

type CustomConfig struct {
	ConfigExec        string   `toml:"config_exec,omitempty" json:"config_exec" long:"config-exec" env:"CUSTOM_CONFIG_EXEC" description:"Executable that allows to inject configuration values to the executor"`
	ConfigArgs        []string `toml:"config_args,omitempty" json:"config_args,omitempty" long:"config-args" description:"Arguments for the config executable"`
	ConfigExecTimeout *int     `toml:"config_exec_timeout,omitempty" json:"config_exec_timeout,omitempty" long:"config-exec-timeout" env:"CUSTOM_CONFIG_EXEC_TIMEOUT" description:"Timeout for the config executable (in seconds)"`

	PrepareExec        string   `toml:"prepare_exec,omitempty" json:"prepare_exec" long:"prepare-exec" env:"CUSTOM_PREPARE_EXEC" description:"Executable that prepares executor"`
	PrepareArgs        []string `toml:"prepare_args,omitempty" json:"prepare_args,omitempty" long:"prepare-args" description:"Arguments for the prepare executable"`
	PrepareExecTimeout *int     `toml:"prepare_exec_timeout,omitempty" json:"prepare_exec_timeout,omitempty" long:"prepare-exec-timeout" env:"CUSTOM_PREPARE_EXEC_TIMEOUT" description:"Timeout for the prepare executable (in seconds)"`

	RunExec string   `toml:"run_exec" json:"run_exec" long:"run-exec" env:"CUSTOM_RUN_EXEC" description:"Executable that runs the job script in executor"`
	RunArgs []string `toml:"run_args,omitempty" json:"run_args,omitempty" long:"run-args" description:"Arguments for the run executable"`

	CleanupExec        string   `toml:"cleanup_exec,omitempty" json:"cleanup_exec" long:"cleanup-exec" env:"CUSTOM_CLEANUP_EXEC" description:"Executable that cleanups after executor run"`
	CleanupArgs        []string `toml:"cleanup_args,omitempty" json:"cleanup_args,omitempty" long:"cleanup-args" description:"Arguments for the cleanup executable"`
	CleanupExecTimeout *int     `toml:"cleanup_exec_timeout,omitempty" json:"cleanup_exec_timeout,omitempty" long:"cleanup-exec-timeout" env:"CUSTOM_CLEANUP_EXEC_TIMEOUT" description:"Timeout for the cleanup executable (in seconds)"`

	GracefulKillTimeout *int `toml:"graceful_kill_timeout,omitempty" json:"graceful_kill_timeout,omitempty" long:"graceful-kill-timeout" env:"CUSTOM_GRACEFUL_KILL_TIMEOUT" description:"Graceful timeout for scripts execution after SIGTERM is sent to the process (in seconds). This limits the time given for scripts to perform the cleanup before exiting"`
	ForceKillTimeout    *int `toml:"force_kill_timeout,omitempty" json:"force_kill_timeout,omitempty" long:"force-kill-timeout" env:"CUSTOM_FORCE_KILL_TIMEOUT" description:"Force timeout for scripts execution (in seconds). Counted from the force kill call; if process will be not terminated, Runner will abandon process termination and log an error"`
}

// GetPullPolicies returns a validated list of pull policies, falling back to a predefined value if empty,
// or returns an error if the list is not valid
func (c KubernetesConfig) GetPullPolicies() ([]api.PullPolicy, error) {
	// Default to cluster pull policy
	if len(c.PullPolicy) == 0 {
		return []api.PullPolicy{""}, nil
	}

	// Verify pull policies
	policies := make([]DockerPullPolicy, len(c.PullPolicy))
	for idx, policy := range c.PullPolicy {
		policies[idx] = DockerPullPolicy(policy)
	}

	pullPolicies, err := c.ConvertFromDockerPullPolicy(policies)
	if err != nil {
		return nil, fmt.Errorf("pull_policy config: %w", err)
	}

	return pullPolicies, nil
}

// ConvertFromDockerPullPolicy converts an array of DockerPullPolicy to an api.PullPolicy array
// or returns an error if the list contains invalid pull policies.
func (c KubernetesConfig) ConvertFromDockerPullPolicy(dockerPullPolicies []DockerPullPolicy) ([]api.PullPolicy, error) {
	policies := make([]api.PullPolicy, len(dockerPullPolicies))

	for idx, policy := range dockerPullPolicies {
		switch policy {
		case "":
			policies[idx] = ""
		case PullPolicyAlways:
			policies[idx] = api.PullAlways
		case PullPolicyNever:
			policies[idx] = api.PullNever
		case PullPolicyIfNotPresent:
			policies[idx] = api.PullIfNotPresent
		default:
			return []api.PullPolicy{""}, fmt.Errorf("unsupported pull policy: %q", policy)
		}
	}

	return policies, nil
}

func (c *DockerConfig) GetUlimits() ([]*units.Ulimit, error) {
	ulimits := make([]*units.Ulimit, 0, len(c.Ulimit))

	for tp, limits := range c.Ulimit {
		ulimit := units.Ulimit{
			Name: tp,
		}

		before, after, ok := strings.Cut(limits, ":")

		var err error
		ulimit.Soft, err = strconv.ParseInt(before, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid soft limit value: %w", err)
		}

		ulimit.Hard = ulimit.Soft
		if ok {
			ulimit.Hard, err = strconv.ParseInt(after, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid soft limit value: %w", err)
			}
		}

		ulimits = append(ulimits, &ulimit)
	}
	return ulimits, nil
}

type KubernetesDNSPolicy string

// Get returns one of the predefined values in kubernetes notation or an error if the value is not matched.
// If the DNSPolicy is a blank string, returns the k8s default ("ClusterFirst")
func (p KubernetesDNSPolicy) Get() (api.DNSPolicy, error) {
	const defaultPolicy = api.DNSClusterFirst

	switch p {
	case "":
		logrus.Debugf("DNSPolicy string is blank, using %q as default", defaultPolicy)
		return defaultPolicy, nil
	case DNSPolicyNone:
		return api.DNSNone, nil
	case DNSPolicyDefault:
		return api.DNSDefault, nil
	case DNSPolicyClusterFirst:
		return api.DNSClusterFirst, nil
	case DNSPolicyClusterFirstWithHostNet:
		return api.DNSClusterFirstWithHostNet, nil
	}

	return "", fmt.Errorf("unsupported kubernetes-dns-policy: %q", p)
}

type KubernetesHostAliasesFlag []KubernetesHostAliases

func (h *KubernetesHostAliasesFlag) UnmarshalFlag(value string) error {
	return json.Unmarshal([]byte(value), h)
}

type KubernetesConfig struct {
	Host                                              string                             `toml:"host" json:"host" long:"host" env:"KUBERNETES_HOST" description:"Optional Kubernetes master host URL (auto-discovery attempted if not specified)"`
	Context                                           string                             `toml:"context,omitempty" json:"context" long:"context" env:"KUBECTL_CONTEXT" description:"Optional Kubernetes context name to use if host is not specified (kubectl config get-contexts)."`
	CertFile                                          string                             `toml:"cert_file,omitempty" json:"cert_file" long:"cert-file" env:"KUBERNETES_CERT_FILE" description:"Optional Kubernetes master auth certificate"`
	KeyFile                                           string                             `toml:"key_file,omitempty" json:"key_file" long:"key-file" env:"KUBERNETES_KEY_FILE" description:"Optional Kubernetes master auth private key"`
	CAFile                                            string                             `toml:"ca_file,omitempty" json:"ca_file" long:"ca-file" env:"KUBERNETES_CA_FILE" description:"Optional Kubernetes master auth ca certificate"`
	BearerTokenOverwriteAllowed                       bool                               `toml:"bearer_token_overwrite_allowed" json:"bearer_token_overwrite_allowed" long:"bearer_token_overwrite_allowed" env:"KUBERNETES_BEARER_TOKEN_OVERWRITE_ALLOWED" description:"Bool to authorize builds to specify their own bearer token for creation."`
	BearerToken                                       string                             `toml:"bearer_token,omitempty" json:"bearer_token" long:"bearer_token" env:"KUBERNETES_BEARER_TOKEN" description:"Optional Kubernetes service account token used to start build pods."`
	Image                                             string                             `toml:"image" json:"image" long:"image" env:"KUBERNETES_IMAGE" description:"Default docker image to use for builds when none is specified"`
	Namespace                                         string                             `toml:"namespace" json:"namespace" long:"namespace" env:"KUBERNETES_NAMESPACE" description:"Namespace to run Kubernetes jobs in"`
	NamespaceOverwriteAllowed                         string                             `toml:"namespace_overwrite_allowed" json:"namespace_overwrite_allowed" long:"namespace_overwrite_allowed" env:"KUBERNETES_NAMESPACE_OVERWRITE_ALLOWED" description:"Regex that the 'KUBERNETES_NAMESPACE_OVERWRITE' value must match. It matches anywhere in the value unless anchored with ^ and $, or unless the FF_KUBERNETES_ANCHOR_OVERWRITE_ALLOWED feature flag is on"`
	NamespacePerJob                                   bool                               `toml:"namespace_per_job" json:"namespace_per_job" long:"namespace_per_job" env:"KUBERNETES_NAMESPACE_PER_JOB" description:"Use separate namespace for each job. If set, 'KUBERNETES_NAMESPACE' and 'KUBERNETES_NAMESPACE_OVERWRITE_ALLOWED' are ignored."`
	Privileged                                        *bool                              `toml:"privileged,omitzero" json:"privileged,omitempty" long:"privileged" env:"KUBERNETES_PRIVILEGED" description:"Run all containers with the privileged flag enabled"`
	HostUsersOverwriteAllowed                         bool                               `toml:"host_users_overwrite_allowed" json:"host_users_overwrite_allowed" long:"host-users-overwrite-allowed" env:"KUBERNETES_HOST_USERS_OVERWRITE_ALLOWED" description:"Bool to authorize builds to overwrite runner 'host_users' configuration. Used with the 'KUBERNETES_HOST_USERS' variable in the build."`
	HostUsers                                         *bool                              `toml:"host_users,omitzero" json:"host_users,omitempty" long:"host-users" env:"KUBERNETES_HOST_USERS" description:"true uses the host's user namespace, false isolates the pod. Unset keeps the cluster default."`
	RuntimeClassName                                  *string                            `toml:"runtime_class_name,omitempty" json:"runtime_class_name,omitempty" long:"runtime-class-name" env:"KUBERNETES_RUNTIME_CLASS_NAME" description:"A Runtime Class to use for all created pods, errors if the feature is unsupported by the cluster"`
	AllowPrivilegeEscalation                          *bool                              `toml:"allow_privilege_escalation,omitzero" json:"allow_privilege_escalation,omitempty" long:"allow-privilege-escalation" env:"KUBERNETES_ALLOW_PRIVILEGE_ESCALATION" description:"Run all containers with the security context allowPrivilegeEscalation flag enabled. When empty, it does not define the allowPrivilegeEscalation flag in the container SecurityContext and allows Kubernetes to use the default privilege escalation behavior."`
	CPULimit                                          string                             `toml:"cpu_limit,omitempty" json:"cpu_limit" long:"cpu-limit" env:"KUBERNETES_CPU_LIMIT" description:"The CPU allocation given to build containers"`
	CPULimitOverwriteMaxAllowed                       string                             `toml:"cpu_limit_overwrite_max_allowed,omitempty" json:"cpu_limit_overwrite_max_allowed" long:"cpu-limit-overwrite-max-allowed" env:"KUBERNETES_CPU_LIMIT_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the cpu limit can be set to. Used with the KUBERNETES_CPU_LIMIT variable in the build."`
	CPURequest                                        string                             `toml:"cpu_request,omitempty" json:"cpu_request" long:"cpu-request" env:"KUBERNETES_CPU_REQUEST" description:"The CPU allocation requested for build containers"`
	CPURequestOverwriteMaxAllowed                     string                             `toml:"cpu_request_overwrite_max_allowed,omitempty" json:"cpu_request_overwrite_max_allowed" long:"cpu-request-overwrite-max-allowed" env:"KUBERNETES_CPU_REQUEST_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the cpu request can be set to. Used with the KUBERNETES_CPU_REQUEST variable in the build."`
	MemoryLimit                                       string                             `toml:"memory_limit,omitempty" json:"memory_limit" long:"memory-limit" env:"KUBERNETES_MEMORY_LIMIT" description:"The amount of memory allocated to build containers"`
	MemoryLimitOverwriteMaxAllowed                    string                             `toml:"memory_limit_overwrite_max_allowed,omitempty" json:"memory_limit_overwrite_max_allowed" long:"memory-limit-overwrite-max-allowed" env:"KUBERNETES_MEMORY_LIMIT_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the memory limit can be set to. Used with the KUBERNETES_MEMORY_LIMIT variable in the build."`
	MemoryRequest                                     string                             `toml:"memory_request,omitempty" json:"memory_request" long:"memory-request" env:"KUBERNETES_MEMORY_REQUEST" description:"The amount of memory requested from build containers"`
	MemoryRequestOverwriteMaxAllowed                  string                             `toml:"memory_request_overwrite_max_allowed,omitempty" json:"memory_request_overwrite_max_allowed" long:"memory-request-overwrite-max-allowed" env:"KUBERNETES_MEMORY_REQUEST_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the memory request can be set to. Used with the KUBERNETES_MEMORY_REQUEST variable in the build."`
	EphemeralStorageLimit                             string                             `toml:"ephemeral_storage_limit,omitempty" json:"ephemeral_storage_limit" long:"ephemeral-storage-limit" env:"KUBERNETES_EPHEMERAL_STORAGE_LIMIT" description:"The amount of ephemeral storage allocated to build containers"`
	EphemeralStorageLimitOverwriteMaxAllowed          string                             `toml:"ephemeral_storage_limit_overwrite_max_allowed,omitempty" json:"ephemeral_storage_limit_overwrite_max_allowed" long:"ephemeral-storage-limit-overwrite-max-allowed" env:"KUBERNETES_EPHEMERAL_STORAGE_LIMIT_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the ephemeral limit can be set to. Used with the KUBERNETES_EPHEMERAL_STORAGE_LIMIT variable in the build."`
	EphemeralStorageRequest                           string                             `toml:"ephemeral_storage_request,omitempty" json:"ephemeral_storage_request" long:"ephemeral-storage-request" env:"KUBERNETES_EPHEMERAL_STORAGE_REQUEST" description:"The amount of ephemeral storage requested from build containers"`
	EphemeralStorageRequestOverwriteMaxAllowed        string                             `toml:"ephemeral_storage_request_overwrite_max_allowed,omitempty" json:"ephemeral_storage_request_overwrite_max_allowed" long:"ephemeral-storage-request-overwrite-max-allowed" env:"KUBERNETES_EPHEMERAL_STORAGE_REQUEST_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the ephemeral storage request can be set to. Used with the KUBERNETES_EPHEMERAL_STORAGE_REQUEST variable in the build."`
	ServiceCPULimit                                   string                             `toml:"service_cpu_limit,omitempty" json:"service_cpu_limit" long:"service-cpu-limit" env:"KUBERNETES_SERVICE_CPU_LIMIT" description:"The CPU allocation given to build service containers"`
	ServiceCPULimitOverwriteMaxAllowed                string                             `toml:"service_cpu_limit_overwrite_max_allowed,omitempty" json:"service_cpu_limit_overwrite_max_allowed" long:"service-cpu-limit-overwrite-max-allowed" env:"KUBERNETES_SERVICE_CPU_LIMIT_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the service cpu limit can be set to. Used with the KUBERNETES_SERVICE_CPU_LIMIT variable in the build."`
	ServiceCPURequest                                 string                             `toml:"service_cpu_request,omitempty" json:"service_cpu_request" long:"service-cpu-request" env:"KUBERNETES_SERVICE_CPU_REQUEST" description:"The CPU allocation requested for build service containers"`
	ServiceCPURequestOverwriteMaxAllowed              string                             `toml:"service_cpu_request_overwrite_max_allowed,omitempty" json:"service_cpu_request_overwrite_max_allowed" long:"service-cpu-request-overwrite-max-allowed" env:"KUBERNETES_SERVICE_CPU_REQUEST_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the service cpu request can be set to. Used with the KUBERNETES_SERVICE_CPU_REQUEST variable in the build."`
	ServiceMemoryLimit                                string                             `toml:"service_memory_limit,omitempty" json:"service_memory_limit" long:"service-memory-limit" env:"KUBERNETES_SERVICE_MEMORY_LIMIT" description:"The amount of memory allocated to build service containers"`
	ServiceMemoryLimitOverwriteMaxAllowed             string                             `toml:"service_memory_limit_overwrite_max_allowed,omitempty" json:"service_memory_limit_overwrite_max_allowed" long:"service-memory-limit-overwrite-max-allowed" env:"KUBERNETES_SERVICE_MEMORY_LIMIT_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the service memory limit can be set to. Used with the KUBERNETES_SERVICE_MEMORY_LIMIT variable in the build."`
	ServiceMemoryRequest                              string                             `toml:"service_memory_request,omitempty" json:"service_memory_request" long:"service-memory-request" env:"KUBERNETES_SERVICE_MEMORY_REQUEST" description:"The amount of memory requested for build service containers"`
	ServiceMemoryRequestOverwriteMaxAllowed           string                             `toml:"service_memory_request_overwrite_max_allowed,omitempty" json:"service_memory_request_overwrite_max_allowed" long:"service-memory-request-overwrite-max-allowed" env:"KUBERNETES_SERVICE_MEMORY_REQUEST_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the service memory request can be set to. Used with the KUBERNETES_SERVICE_MEMORY_REQUEST variable in the build."`
	ServiceEphemeralStorageLimit                      string                             `toml:"service_ephemeral_storage_limit,omitempty" json:"service_ephemeral_storage_limit" long:"service-ephemeral_storage-limit" env:"KUBERNETES_SERVICE_EPHEMERAL_STORAGE_LIMIT" description:"The amount of ephemeral storage allocated to build service containers"`
	ServiceEphemeralStorageLimitOverwriteMaxAllowed   string                             `toml:"service_ephemeral_storage_limit_overwrite_max_allowed,omitempty" json:"service_ephemeral_storage_limit_overwrite_max_allowed" long:"service-ephemeral_storage-limit-overwrite-max-allowed" env:"KUBERNETES_SERVICE_EPHEMERAL_STORAGE_LIMIT_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the service ephemeral storage limit can be set to. Used with the KUBERNETES_SERVICE_EPHEMERAL_STORAGE_LIMIT variable in the build."`
	ServiceEphemeralStorageRequest                    string                             `toml:"service_ephemeral_storage_request,omitempty" json:"service_ephemeral_storage_request" long:"service-ephemeral_storage-request" env:"KUBERNETES_SERVICE_EPHEMERAL_STORAGE_REQUEST" description:"The amount of ephemeral storage requested for build service containers"`
	ServiceEphemeralStorageRequestOverwriteMaxAllowed string                             `toml:"service_ephemeral_storage_request_overwrite_max_allowed,omitempty" json:"service_ephemeral_storage_request_overwrite_max_allowed" long:"service-ephemeral_storage-request-overwrite-max-allowed" env:"KUBERNETES_SERVICE_EPHEMERAL_STORAGE_REQUEST_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the service ephemeral storage request can be set to. Used with the KUBERNETES_SERVICE_EPHEMERAL_STORAGE_REQUEST variable in the build."`
	HelperCPULimit                                    string                             `toml:"helper_cpu_limit,omitempty" json:"helper_cpu_limit" long:"helper-cpu-limit" env:"KUBERNETES_HELPER_CPU_LIMIT" description:"The CPU allocation given to build helper containers"`
	HelperCPULimitOverwriteMaxAllowed                 string                             `toml:"helper_cpu_limit_overwrite_max_allowed,omitempty" json:"helper_cpu_limit_overwrite_max_allowed" long:"helper-cpu-limit-overwrite-max-allowed" env:"KUBERNETES_HELPER_CPU_LIMIT_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the helper cpu limit can be set to. Used with the KUBERNETES_HELPER_CPU_LIMIT variable in the build."`
	HelperCPURequest                                  string                             `toml:"helper_cpu_request,omitempty" json:"helper_cpu_request" long:"helper-cpu-request" env:"KUBERNETES_HELPER_CPU_REQUEST" description:"The CPU allocation requested for build helper containers"`
	HelperCPURequestOverwriteMaxAllowed               string                             `toml:"helper_cpu_request_overwrite_max_allowed,omitempty" json:"helper_cpu_request_overwrite_max_allowed" long:"helper-cpu-request-overwrite-max-allowed" env:"KUBERNETES_HELPER_CPU_REQUEST_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the helper cpu request can be set to. Used with the KUBERNETES_HELPER_CPU_REQUEST variable in the build."`
	HelperMemoryLimit                                 string                             `toml:"helper_memory_limit,omitempty" json:"helper_memory_limit" long:"helper-memory-limit" env:"KUBERNETES_HELPER_MEMORY_LIMIT" description:"The amount of memory allocated to build helper containers"`
	HelperMemoryLimitOverwriteMaxAllowed              string                             `toml:"helper_memory_limit_overwrite_max_allowed,omitempty" json:"helper_memory_limit_overwrite_max_allowed" long:"helper-memory-limit-overwrite-max-allowed" env:"KUBERNETES_HELPER_MEMORY_LIMIT_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the helper memory limit can be set to. Used with the KUBERNETES_HELPER_MEMORY_LIMIT variable in the build."`
	HelperMemoryRequest                               string                             `toml:"helper_memory_request,omitempty" json:"helper_memory_request" long:"helper-memory-request" env:"KUBERNETES_HELPER_MEMORY_REQUEST" description:"The amount of memory requested for build helper containers"`
	HelperMemoryRequestOverwriteMaxAllowed            string                             `toml:"helper_memory_request_overwrite_max_allowed,omitempty" json:"helper_memory_request_overwrite_max_allowed" long:"helper-memory-request-overwrite-max-allowed" env:"KUBERNETES_HELPER_MEMORY_REQUEST_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the helper memory request can be set to. Used with the KUBERNETES_HELPER_MEMORY_REQUEST variable in the build."`
	HelperEphemeralStorageLimit                       string                             `toml:"helper_ephemeral_storage_limit,omitempty" json:"helper_ephemeral_storage_limit" long:"helper-ephemeral_storage-limit" env:"KUBERNETES_HELPER_EPHEMERAL_STORAGE_LIMIT" description:"The amount of ephemeral storage allocated to build helper containers"`
	HelperEphemeralStorageLimitOverwriteMaxAllowed    string                             `toml:"helper_ephemeral_storage_limit_overwrite_max_allowed,omitempty" json:"helper_ephemeral_storage_limit_overwrite_max_allowed" long:"helper-ephemeral_storage-limit-overwrite-max-allowed" env:"KUBERNETES_HELPER_EPHEMERAL_STORAGE_LIMIT_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the helper ephemeral storage limit can be set to. Used with the KUBERNETES_HELPER_EPHEMERAL_STORAGE_LIMIT variable in the build."`
	HelperEphemeralStorageRequest                     string                             `toml:"helper_ephemeral_storage_request,omitempty" json:"helper_ephemeral_storage_request" long:"helper-ephemeral_storage-request" env:"KUBERNETES_HELPER_EPHEMERAL_STORAGE_REQUEST" description:"The amount of ephemeral storage requested for build helper containers"`
	HelperEphemeralStorageRequestOverwriteMaxAllowed  string                             `toml:"helper_ephemeral_storage_request_overwrite_max_allowed,omitempty" json:"helper_ephemeral_storage_request_overwrite_max_allowed" long:"helper-ephemeral_storage-request-overwrite-max-allowed" env:"KUBERNETES_HELPER_EPHEMERAL_STORAGE_REQUEST_OVERWRITE_MAX_ALLOWED" description:"If set, the max amount the helper ephemeral storage request can be set to. Used with the KUBERNETES_HELPER_EPHEMERAL_STORAGE_REQUEST variable in the build."`
	PodCPULimit                                       string                             `toml:"pod_cpu_limit,omitempty" json:"pod_cpu_limit" long:"pod-cpu-limit" env:"KUBERNETES_POD_CPU_LIMIT" description:"The CPU allocation given to the build pod"`
	PodCPULimitOverwriteMaxAllowed                    string                             `toml:"pod_cpu_limit_overwrite_max_allowed,omitempty" json:"pod_cpu_limit_overwrite_max_allowed" long:"pod-cpu-limit-overwrite-max-allowed" env:"KUBERNETES_POD_CPU_LIMIT_OVERWRITE_MAX_ALLOWED" description:"If set, the maximum amount the pod CPU limit can be set to. Used with the KUBERNETES_POD_CPU_LIMIT variable in the build."`
	PodCPURequest                                     string                             `toml:"pod_cpu_request,omitempty" json:"pod_cpu_request" long:"pod-cpu-request" env:"KUBERNETES_POD_CPU_REQUEST" description:"The CPU allocation requested for the build pod"`
	PodCPURequestOverwriteMaxAllowed                  string                             `toml:"pod_cpu_request_overwrite_max_allowed,omitempty" json:"pod_cpu_request_overwrite_max_allowed" long:"pod-cpu-request-overwrite-max-allowed" env:"KUBERNETES_POD_CPU_REQUEST_OVERWRITE_MAX_ALLOWED" description:"If set, the maximum amount the pod CPU request can be set to. Used with the KUBERNETES_POD_CPU_REQUEST variable in the build."`
	PodMemoryLimit                                    string                             `toml:"pod_memory_limit,omitempty" json:"pod_memory_limit" long:"pod-memory-limit" env:"KUBERNETES_POD_MEMORY_LIMIT" description:"The amount of memory allocated to the build pod"`
	PodMemoryLimitOverwriteMaxAllowed                 string                             `toml:"pod_memory_limit_overwrite_max_allowed,omitempty" json:"pod_memory_limit_overwrite_max_allowed" long:"pod-memory-limit-overwrite-max-allowed" env:"KUBERNETES_POD_MEMORY_LIMIT_OVERWRITE_MAX_ALLOWED" description:"If set, the maximum amount the pod memory limit can be set to. Used with the KUBERNETES_POD_MEMORY_LIMIT variable in the build."`
	PodMemoryRequest                                  string                             `toml:"pod_memory_request,omitempty" json:"pod_memory_request" long:"pod-memory-request" env:"KUBERNETES_POD_MEMORY_REQUEST" description:"The amount of memory requested from the build pod"`
	PodMemoryRequestOverwriteMaxAllowed               string                             `toml:"pod_memory_request_overwrite_max_allowed,omitempty" json:"pod_memory_request_overwrite_max_allowed" long:"pod-memory-request-overwrite-max-allowed" env:"KUBERNETES_POD_MEMORY_REQUEST_OVERWRITE_MAX_ALLOWED" description:"If set, the maximum amount the pod memory request can be set to. Used with the KUBERNETES_POD_MEMORY_REQUEST variable in the build."`
	AllowedImages                                     []string                           `toml:"allowed_images,omitempty" json:"allowed_images,omitempty" long:"allowed-images" env:"KUBERNETES_ALLOWED_IMAGES" description:"Image allowlist"`
	AllowedPullPolicies                               []DockerPullPolicy                 `toml:"allowed_pull_policies,omitempty" json:"allowed_pull_policies,omitempty" long:"allowed-pull-policies" env:"KUBERNETES_ALLOWED_PULL_POLICIES" description:"Pull policy allowlist"`
	AllowedServices                                   []string                           `toml:"allowed_services,omitempty" json:"allowed_services,omitempty" long:"allowed-services" env:"KUBERNETES_ALLOWED_SERVICES" description:"Service allowlist"`
	AllowedUsers                                      []string                           `toml:"allowed_users,omitempty" json:"allowed_users,omitempty" long:"allowed-users" env:"KUBERNETES_ALLOWED_USERS" description:"User allowlist"`
	AllowedGroups                                     []string                           `toml:"allowed_groups,omitempty" json:"allowed_groups,omitempty" long:"allowed-groups" env:"KUBERNETES_ALLOWED_GROUPS" description:"Group allowlist"`
	PullPolicy                                        StringOrArray                      `toml:"pull_policy,omitempty" json:"pull_policy,omitempty" long:"pull-policy" env:"KUBERNETES_PULL_POLICY" description:"Policy for if/when to pull a container image (never, if-not-present, always). The cluster default will be used if not set"`
	NodeSelector                                      map[string]string                  `toml:"node_selector,omitempty" json:"node_selector,omitempty" long:"node-selector" env:"KUBERNETES_NODE_SELECTOR" description:"A toml table/json object of key:value. Value is expected to be a string. When set this will create pods on k8s nodes that match all the key:value pairs. Only one selector is supported through environment variable configuration."`
	NodeSelectorOverwriteAllowed                      string                             `toml:"node_selector_overwrite_allowed" json:"node_selector_overwrite_allowed" long:"node_selector_overwrite_allowed" env:"KUBERNETES_NODE_SELECTOR_OVERWRITE_ALLOWED" description:"Regex that each 'KUBERNETES_NODE_SELECTOR_*' value, the whole key=value, must match. It matches anywhere in the value unless anchored with ^ and $, or unless the FF_KUBERNETES_ANCHOR_OVERWRITE_ALLOWED feature flag is on"`
	NodeTolerations                                   map[string]string                  `toml:"node_tolerations,omitempty" json:"node_tolerations,omitempty" long:"node-tolerations" env:"KUBERNETES_NODE_TOLERATIONS" description:"A toml table/json object of key=value:effect. Value and effect are expected to be strings. When set, pods will tolerate the given taints. Only one toleration is supported through environment variable configuration."`
	NodeTolerationsOverwriteAllowed                   string                             `toml:"node_tolerations_overwrite_allowed" json:"node_tolerations_overwrite_allowed" long:"node_tolerations_overwrite_allowed" env:"KUBERNETES_NODE_TOLERATIONS_OVERWRITE_ALLOWED" description:"Regex that each 'KUBERNETES_NODE_TOLERATIONS_*' value, the whole key=value:effect, must match. It matches anywhere in the value unless anchored with ^ and $, or unless the FF_KUBERNETES_ANCHOR_OVERWRITE_ALLOWED feature flag is on"`
	Affinity                                          KubernetesAffinity                 `toml:"affinity,omitempty" json:"affinity" long:"affinity" description:"Kubernetes Affinity setting that is used to select the node that spawns a pod"`
	ImagePullSecrets                                  []string                           `toml:"image_pull_secrets,omitempty" json:"image_pull_secrets,omitempty" long:"image-pull-secrets" env:"KUBERNETES_IMAGE_PULL_SECRETS" description:"A list of image pull secrets that are used for pulling docker image"`
	UseServiceAccountImagePullSecrets                 bool                               `toml:"use_service_account_image_pull_secrets,omitempty" json:"use_service_account_image_pull_secrets" long:"use-service-account-image-pull-secrets" env:"KUBERNETES_USE_SERVICE_ACCOUNT_IMAGE_PULL_SECRETS" description:"Do not provide any image pull secrets to the Pod created, so the secrets from the ServiceAccount can be used"`
	ImagePullSecretsReadableByJobs                    bool                               `toml:"image_pull_secrets_readable_by_jobs,omitempty" json:"image_pull_secrets_readable_by_jobs" long:"image-pull-secrets-readable-by-jobs" env:"KUBERNETES_IMAGE_PULL_SECRETS_READABLE_BY_JOBS" description:"Mount image_pull_secrets and the runner host's Docker credentials into the helper container, where FF_KUBERNETES_HEALTH_CHECK_INSPECT_IMAGES uses them to inspect private service images. Job hooks run in the helper container and can read them"`
	HelperImage                                       string                             `toml:"helper_image,omitempty" json:"helper_image" long:"helper-image" env:"KUBERNETES_HELPER_IMAGE" description:"[ADVANCED] Override the default helper image used to clone repos and upload artifacts"`
	HelperImageFlavor                                 string                             `toml:"helper_image_flavor,omitempty" json:"helper_image_flavor" long:"helper-image-flavor" env:"KUBERNETES_HELPER_IMAGE_FLAVOR" description:"Set helper image flavor (alpine, ubuntu), defaults to alpine"`
	HelperImageAutosetArchAndOS                       bool                               `toml:"helper_image_autoset_arch_and_os,omitempty" json:"helper_image_autoset_arch_and_os" long:"helper-image-autoset-arch-and-os" env:"KUBERNETES_HELPER_IMAGE_AUTOSET_ARCH_AND_OS" description:"When set, it uses the underlying OS to set the Helper Image ARCH and OS"`
	PodTerminationGracePeriodSeconds                  *int64                             `toml:"pod_termination_grace_period_seconds,omitzero" json:"pod_termination_grace_period_seconds,omitempty" long:"pod_termination_grace_period_seconds" env:"KUBERNETES_POD_TERMINATION_GRACE_PERIOD_SECONDS" description:"Pod-level setting which determines the duration in seconds which the pod has to terminate gracefully. After this, the processes are forcibly halted with a kill signal. Ignored if KUBERNETES_TERMINATIONGRACEPERIODSECONDS is specified."`
	CleanupGracePeriodSeconds                         *int64                             `toml:"cleanup_grace_period_seconds" json:"cleanup_grace_period_seconds,omitempty" long:"cleanup_grace_period_seconds" env:"KUBERNETES_CLEANUP_GRACE_PERIOD_SECONDS" description:"When cleaning up a pod on completion of a job, the duration in seconds which the pod has to terminate gracefully. After this, the processes are forcibly halted with a kill signal. Ignored if KUBERNETES_TERMINATIONGRACEPERIODSECONDS is specified."`
	CleanupResourcesTimeout                           *time.Duration                     `toml:"cleanup_resources_timeout,omitzero" json:"cleanup_resources_timeout,omitempty" long:"cleanup_resources_timeout" env:"KUBERNETES_CLEANUP_RESOURCES_TIMEOUT" description:"The total amount of time for Kubernetes resources to be cleaned up after the job completes. Supported syntax: '1h30m', '300s', '10m'. Default is 5 minutes ('5m')."`
	PollInterval                                      int                                `toml:"poll_interval,omitzero" json:"poll_interval" long:"poll-interval" env:"KUBERNETES_POLL_INTERVAL" description:"How frequently, in seconds, the runner will poll the Kubernetes pod it has just created to check its status"`
	PollTimeout                                       int                                `toml:"poll_timeout,omitzero" json:"poll_timeout" long:"poll-timeout" env:"KUBERNETES_POLL_TIMEOUT" description:"The total amount of time, in seconds, that needs to pass before the runner will timeout attempting to connect to the pod it has just created (useful for queueing more builds that the cluster can handle at a time)"`
	ResourceAvailabilityCheckMaxAttempts              int                                `toml:"resource_availability_check_max_attempts,omitzero" json:"resource_availability_check_max_attempts" long:"resource-availability-check-max-attempts" env:"KUBERNETES_RESOURCE_AVAILABILITY_CHECK_MAX_ATTEMPTS" default:"5" description:"The maximum number of attempts to check if a resource (service account and/or pull secret) set is available before giving up. There is 5 seconds interval between each attempt"`
	RequestRetryLimit                                 RequestRetryLimit                  `toml:"retry_limit,omitzero" json:"retry_limit" long:"retry-limit" env:"KUBERNETES_REQUEST_RETRY_LIMIT" default:"5" description:"The maximum number of attempts to communicate with Kubernetes API. The retry interval between each attempt is based on a backoff algorithm starting at 500 ms"`
	RequestRetryBackoffMax                            RequestRetryBackoffMax             `toml:"retry_backoff_max,omitzero" json:"retry_backoff_max" long:"retry-backoff-max" env:"KUBERNETES_REQUEST_RETRY_BACKOFF_MAX" default:"2000" description:"The max backoff interval value in milliseconds that can be reached for retry attempts to communicate with Kubernetes API"`
	RequestRetryLimits                                RequestRetryLimits                 `toml:"retry_limits" json:"retry_limits,omitempty" long:"retry-limits" env:"KUBERNETES_RETRY_LIMITS" description:"How many times each request error is to be retried"`
	PodLabels                                         map[string]string                  `toml:"pod_labels,omitempty" json:"pod_labels,omitempty" long:"pod-labels" description:"A toml table/json object of key-value. Value is expected to be a string. When set, this will create pods with the given pod labels. Environment variables will be substituted for values here."`
	PodLabelsOverwriteAllowed                         string                             `toml:"pod_labels_overwrite_allowed" json:"pod_labels_overwrite_allowed" long:"pod_labels_overwrite_allowed" env:"KUBERNETES_POD_LABELS_OVERWRITE_ALLOWED" description:"Regex that each 'KUBERNETES_POD_LABELS_*' value, the whole key=value, must match. It matches anywhere in the value unless anchored with ^ and $, or unless the FF_KUBERNETES_ANCHOR_OVERWRITE_ALLOWED feature flag is on"`
	SchedulerName                                     string                             `toml:"scheduler_name,omitempty" json:"scheduler_name" long:"scheduler-name" env:"KUBERNETES_SCHEDULER_NAME" description:"Pods will be scheduled using this scheduler, if it exists"`
	ServiceAccount                                    string                             `toml:"service_account,omitempty" json:"service_account" long:"service-account" env:"KUBERNETES_SERVICE_ACCOUNT" description:"Executor pods will use this Service Account to talk to kubernetes API"`
	ServiceAccountOverwriteAllowed                    string                             `toml:"service_account_overwrite_allowed" json:"service_account_overwrite_allowed" long:"service_account_overwrite_allowed" env:"KUBERNETES_SERVICE_ACCOUNT_OVERWRITE_ALLOWED" description:"Regex that the 'KUBERNETES_SERVICE_ACCOUNT_OVERWRITE' value must match. It matches anywhere in the value unless anchored with ^ and $, or unless the FF_KUBERNETES_ANCHOR_OVERWRITE_ALLOWED feature flag is on"`
	AutomountServiceAccountToken                      *bool                              `toml:"automount_service_account_token,omitzero" json:"automount_service_account_token,omitempty" long:"automount-service-account-token" env:"KUBERNETES_AUTOMOUNT_SERVICE_ACCOUNT_TOKEN" description:"Boolean to control the automount of the service account token in the build pod."`
	EnableServiceLinks                                *bool                              `toml:"enable_service_links,omitzero" json:"enable_service_links,omitempty" long:"enable-service-links" env:"KUBERNETES_ENABLE_SERVICE_LINKS" description:"Injects service-related environment variables into the build pod, using Docker-links syntax. Kubernetes defaults this to true. Set to false to avoid polluting the build environment with unwanted variables."`
	PodAnnotations                                    map[string]string                  `toml:"pod_annotations,omitempty" json:"pod_annotations,omitempty" long:"pod-annotations" description:"A toml table/json object of key-value. Value is expected to be a string. When set, this will create pods with the given annotations. Can be overwritten in build with KUBERNETES_POD_ANNOTATIONS_* variables"`
	PodAnnotationsOverwriteAllowed                    string                             `toml:"pod_annotations_overwrite_allowed" json:"pod_annotations_overwrite_allowed" long:"pod_annotations_overwrite_allowed" env:"KUBERNETES_POD_ANNOTATIONS_OVERWRITE_ALLOWED" description:"Regex that each 'KUBERNETES_POD_ANNOTATIONS_*' value, the whole key=value, must match. It matches anywhere in the value unless anchored with ^ and $, or unless the FF_KUBERNETES_ANCHOR_OVERWRITE_ALLOWED feature flag is on"`
	PodSecurityContext                                KubernetesPodSecurityContext       `toml:"pod_security_context,omitempty" namespace:"pod-security-context" description:"A security context attached to each build pod"`
	InitPermissionsContainerSecurityContext           KubernetesContainerSecurityContext `toml:"init_permissions_container_security_context,omitempty" namespace:"init_permissions_container_security_context" description:"A security context attached to the init-permissions container inside the build pod"`
	BuildContainerSecurityContext                     KubernetesContainerSecurityContext `toml:"build_container_security_context,omitempty" namespace:"build_container_security_context" description:"A security context attached to the build container inside the build pod"`
	HelperContainerSecurityContext                    KubernetesContainerSecurityContext `toml:"helper_container_security_context,omitempty" namespace:"helper_container_security_context" description:"A security context attached to the helper container inside the build pod"`
	ServiceContainerSecurityContext                   KubernetesContainerSecurityContext `toml:"service_container_security_context,omitempty" namespace:"service_container_security_context" description:"A security context attached to the service containers inside the build pod"`
	Volumes                                           KubernetesVolumes                  `toml:"volumes"`
	HostAliases                                       KubernetesHostAliasesFlag          `toml:"host_aliases,omitempty" json:"host_aliases,omitempty" long:"host_aliases" description:"Add a custom host-to-IP mapping"`
	Services                                          []Service                          `toml:"services,omitempty" json:"services,omitempty" description:"Add service that is started with container"`
	CapAdd                                            []string                           `toml:"cap_add" json:"cap_add,omitempty" long:"cap-add" env:"KUBERNETES_CAP_ADD" description:"Add Linux capabilities"`
	CapDrop                                           []string                           `toml:"cap_drop" json:"cap_drop,omitempty" long:"cap-drop" env:"KUBERNETES_CAP_DROP" description:"Drop Linux capabilities"`
	SuspendPVCSize                                    string                             `toml:"suspend_pvc_size,omitempty" json:"suspend_pvc_size,omitempty" long:"suspend-pvc-size" env:"KUBERNETES_SUSPEND_PVC_SIZE" description:"Size of the single PVC created for suspendable job environments; covers both the overlay upper layer and the builds directory (default: 20Gi)"`
	SuspendPVCStorageClass                            string                             `toml:"suspend_pvc_storage_class,omitempty" json:"suspend_pvc_storage_class,omitempty" long:"suspend-pvc-storage-class" env:"KUBERNETES_SUSPEND_PVC_STORAGE_CLASS" description:"StorageClass for suspend PVCs; empty uses the cluster default"`
	DNSPolicy                                         KubernetesDNSPolicy                `toml:"dns_policy,omitempty" json:"dns_policy" long:"dns-policy" env:"KUBERNETES_DNS_POLICY" description:"How Kubernetes should try to resolve DNS from the created pods. If unset, Kubernetes will use the default 'ClusterFirst'. Valid values are: none, default, cluster-first, cluster-first-with-host-net"`
	DNSConfig                                         KubernetesDNSConfig                `toml:"dns_config" json:"dns_config" description:"Pod DNS config"`
	ContainerLifecycle                                KubernetesContainerLifecyle        `toml:"container_lifecycle,omitempty" json:"container_lifecycle" description:"Actions that the management system should take in response to container lifecycle events"`
	PriorityClassName                                 string                             `toml:"priority_class_name,omitempty" json:"priority_class_name" long:"priority_class_name" env:"KUBERNETES_PRIORITY_CLASS_NAME" description:"If set, the Kubernetes Priority Class to be set to the Pods"`
	PodSpec                                           []KubernetesPodSpec                `toml:"pod_spec" json:",omitempty"`
	LogsBaseDir                                       string                             `toml:"logs_base_dir,omitempty" json:"logs_base_dir" long:"logs-base-dir" env:"KUBERNETES_LOGS_BASE_DIR" description:"Base directory for the path where build logs are stored. This directory is prepended to the final generated path. For example, <logs_base_dir>/logs-<project_id>-<job_id>."`
	ScriptsBaseDir                                    string                             `toml:"scripts_base_dir,omitempty" json:"scripts_base_dir" long:"scripts-base-dir" env:"KUBERNETES_SCRIPTS_BASE_DIR" description:"Base directory for the path where build scripts are stored. This directory is prepended to the final generated path. For example, <scripts_base_dir>/scripts-<project_id>-<job_id>."`
	PrintPodWarningEvents                             *bool                              `toml:"print_pod_warning_events,omitempty" json:"print_pod_warning_events,omitempty" long:"print-pod-warning-events" env:"KUBERNETES_PRINT_POD_WARNING_EVENTS" description:"When enabled, all warning events associated with the pod are retrieved when the job fails, and pod warning conditions are printed while waiting for the pod to start. Enabled by default."`
	PodDisruptionBudget                               *bool                              `toml:"pod_disruption_budget,omitzero" json:"pod_disruption_budget,omitempty" long:"pod-disruption-budget" env:"KUBERNETES_POD_DISRUPTION_BUDGET" description:"When enabled, a PodDisruptionBudget is created for each job pod to prevent eviction during node drains. Disabled by default."`
	Autoscaler                                        *KubernetesAutoscalerConfig        `toml:"autoscaler,omitempty" json:"autoscaler,omitempty" description:"Autoscaler configuration for pause pods"`
}

// KubernetesAutoscalerConfig defines autoscaling configuration for pause pods in the Kubernetes executor.
type KubernetesAutoscalerConfig struct {
	// MaxPausePods is the maximum number of pause pods that can be created. 0 means unlimited.
	MaxPausePods int `toml:"max_pause_pods,omitempty" json:"max_pause_pods,omitempty" description:"Maximum number of pause pods to create. 0 means unlimited."`
	// PausePodImage is the image to use for pause pods. Defaults to registry.k8s.io/pause:3.10.
	PausePodImage string `toml:"pause_pod_image,omitempty" json:"pause_pod_image,omitempty" description:"Image to use for pause pods. Defaults to registry.k8s.io/pause:3.10."`
	// PausePodPriorityClassName is the priority class for pause pods. Should be lower than job pods.
	PausePodPriorityClassName string `toml:"pause_pod_priority_class_name,omitempty" json:"pause_pod_priority_class_name,omitempty" description:"Priority class for pause pods. Should be lower priority than job pods to enable preemption."`
	// Policy defines the scaling policies for pause pods.
	Policy []AutoscalerPolicyConfig `toml:"policy,omitempty" json:"policy,omitempty" description:"Scaling policies for pause pods"`

	PausePodImagePullSecrets []string `toml:"pause_pod_image_pull_secrets,omitempty" json:"pause_pod_image_pull_secrets,omitempty" long:"pause-pod-image-pull-secrets" env:"KUBERNETES_AUTOSCALER_PAUSE_POD_IMAGE_PULL_SECRETS" description:"A list of image pull secrets for pause pod images"`

	// PausePodLabels are additional labels for pause pods. Labels in the runner.gitlab.com namespace are ignored.
	PausePodLabels map[string]string `toml:"pause_pod_labels,omitempty" json:"pause_pod_labels,omitempty" long:"pause-pod-labels" description:"A toml table/json object of key-value. Value is expected to be a string. When set, pause pods are created with the given labels. Labels in the runner.gitlab.com namespace are ignored."`
	// PausePodAnnotations are annotations for pause pods.
	PausePodAnnotations map[string]string `toml:"pause_pod_annotations,omitempty" json:"pause_pod_annotations,omitempty" long:"pause-pod-annotations" description:"A toml table/json object of key-value. Value is expected to be a string. When set, pause pods are created with the given annotations."`
}

type RequestRetryLimit int

func (r RequestRetryLimit) Get() int {
	if r > 0 {
		return int(r)
	}

	return DefaultRequestRetryLimit
}

type RequestRetryLimits map[string]int

type RequestRetryBackoffMax int

func (r RequestRetryBackoffMax) Get() time.Duration {
	switch {
	case r <= 0:
		return DefaultRequestRetryBackoffMax
	case time.Duration(r)*time.Millisecond <= RequestRetryBackoffMin:
		return RequestRetryBackoffMin
	default:
		return time.Duration(r) * time.Millisecond
	}
}

type KubernetesPodSpec struct {
	Name      string                     `toml:"name"`
	PatchPath string                     `toml:"patch_path"`
	Patch     string                     `toml:"patch"`
	PatchType KubernetesPodSpecPatchType `toml:"patch_type"`
}

// PodSpecPatch returns the patch data (JSON encoded) and type
func (s *KubernetesPodSpec) PodSpecPatch() ([]byte, KubernetesPodSpecPatchType, error) {
	patchBytes := []byte(s.Patch)
	patchType := s.PatchType
	if patchType == "" {
		patchType = PatchTypeStrategicMergePatchType
	}

	if s.PatchPath != "" {
		if s.Patch != "" {
			return nil, "", fmt.Errorf("%w (%s)", errPatchAmbiguous, s.Name)
		}

		var err error
		patchBytes, err = os.ReadFile(s.PatchPath)
		if err != nil {
			return nil, "", fmt.Errorf("%w (%s): %w", errPatchFileFail, s.Name, err)
		}
	}

	patchBytes, err := yaml.YAMLToJSON(patchBytes)
	if err != nil {
		return nil, "", fmt.Errorf("%w (%s): %w", errPatchConversion, s.Name, err)
	}

	return patchBytes, patchType, nil
}

type KubernetesPodSpecPatchType string

const (
	PatchTypeJSONPatchType           = KubernetesPodSpecPatchType("json")
	PatchTypeMergePatchType          = KubernetesPodSpecPatchType("merge")
	PatchTypeStrategicMergePatchType = KubernetesPodSpecPatchType("strategic")
)

type KubernetesDNSConfig struct {
	Nameservers []string                    `toml:"nameservers" json:",omitempty" description:"A list of IP addresses that will be used as DNS servers for the Pod."`
	Options     []KubernetesDNSConfigOption `toml:"options" json:",omitempty" description:"An optional list of objects where each object may have a name property (required) and a value property (optional)."`
	Searches    []string                    `toml:"searches" json:",omitempty" description:"A list of DNS search domains for hostname lookup in the Pod."`
}

type KubernetesDNSConfigOption struct {
	Name  string  `toml:"name"`
	Value *string `toml:"value,omitempty" json:"value,omitempty"`
}

type KubernetesVolumes struct {
	HostPaths  []KubernetesHostPath  `toml:"host_path" json:",omitempty" description:"The host paths which will be mounted"`
	PVCs       []KubernetesPVC       `toml:"pvc" json:",omitempty" description:"The persistent volume claims that will be mounted"`
	ConfigMaps []KubernetesConfigMap `toml:"config_map" json:",omitempty" description:"The config maps which will be mounted as volumes"`
	Secrets    []KubernetesSecret    `toml:"secret" json:",omitempty" description:"The secret maps which will be mounted"`
	EmptyDirs  []KubernetesEmptyDir  `toml:"empty_dir" json:",omitempty" description:"The empty dirs which will be mounted"`
	CSIs       []KubernetesCSI       `toml:"csi" json:",omitempty" description:"The CSI volumes which will be mounted"`
	NFSVolumes []KubernetesNFS       `toml:"nfs" json:",omitempty" description:"The NSF volumes which will be mounted"`
}

type KubernetesConfigMap struct {
	Name      string            `toml:"name" json:"name" description:"The name of the volume and ConfigMap to use"`
	MountPath string            `toml:"mount_path" description:"Path where volume should be mounted inside of container"`
	SubPath   string            `toml:"sub_path,omitempty" description:"The sub-path of the volume to mount (defaults to volume root)"`
	ReadOnly  bool              `toml:"read_only,omitempty" description:"If this volume should be mounted read only"`
	Items     map[string]string `toml:"items,omitempty" json:",omitempty" description:"Key-to-path mapping for keys from the config map that should be used."`
}

type KubernetesHostPath struct {
	Name             string  `toml:"name" json:"name" description:"The name of the volume"`
	MountPath        string  `toml:"mount_path" description:"Path where volume should be mounted inside of container"`
	SubPath          string  `toml:"sub_path,omitempty" description:"The sub-path of the volume to mount (defaults to volume root)"`
	ReadOnly         bool    `toml:"read_only,omitempty" description:"If this volume should be mounted read only"`
	HostPath         string  `toml:"host_path,omitempty" description:"Path from the host that should be mounted as a volume"`
	MountPropagation *string `toml:"mount_propagation,omitempty" json:"mount_propagation,omitempty" description:"Mount propagation mode for the volume"`
}

type KubernetesPVC struct {
	Name             string  `toml:"name" json:"name" description:"The name of the volume and PVC to use"`
	MountPath        string  `toml:"mount_path" description:"Path where volume should be mounted inside of container"`
	SubPath          string  `toml:"sub_path,omitempty" description:"The sub-path of the volume to mount (defaults to volume root)"`
	ReadOnly         bool    `toml:"read_only,omitempty" description:"If this volume should be mounted read only"`
	MountPropagation *string `toml:"mount_propagation,omitempty" json:"mount_propagation,omitempty" description:"Mount propagation mode for the volume"`
}

type KubernetesSecret struct {
	Name      string            `toml:"name" json:"name" description:"The name of the volume and Secret to use"`
	MountPath string            `toml:"mount_path" description:"Path where volume should be mounted inside of container"`
	SubPath   string            `toml:"sub_path,omitempty" description:"The sub-path of the volume to mount (defaults to volume root)"`
	ReadOnly  bool              `toml:"read_only,omitempty" description:"If this volume should be mounted read only"`
	Items     map[string]string `toml:"items,omitempty" json:",omitempty" description:"Key-to-path mapping for keys from the secret that should be used."`
}

type KubernetesEmptyDir struct {
	Name             string  `toml:"name" json:"name" description:"The name of the volume and EmptyDir to use"`
	MountPath        string  `toml:"mount_path" description:"Path where volume should be mounted inside of container"`
	SubPath          string  `toml:"sub_path,omitempty" description:"The sub-path of the volume to mount (defaults to volume root)"`
	Medium           string  `toml:"medium,omitempty" description:"Set to 'Memory' to have a tmpfs"`
	SizeLimit        string  `toml:"size_limit,omitempty" description:"Total amount of local storage required."`
	MountPropagation *string `toml:"mount_propagation,omitempty" json:"mount_propagation,omitempty" description:"Mount propagation mode for the volume"`
}

type KubernetesCSI struct {
	Name             string            `toml:"name" json:"name" description:"The name of the CSI volume and volumeMount to use"`
	MountPath        string            `toml:"mount_path" description:"Path where volume should be mounted inside of container"`
	SubPath          string            `toml:"sub_path,omitempty" description:"The sub-path of the volume to mount (defaults to volume root)"`
	Driver           string            `toml:"driver" description:"A string value that specifies the name of the volume driver to use."`
	FSType           string            `toml:"fs_type" description:"Filesystem type to mount. If not provided, the empty value is passed to the associated CSI driver which will determine the default filesystem to apply."`
	ReadOnly         bool              `toml:"read_only,omitempty" description:"If this volume should be mounted read only"`
	VolumeAttributes map[string]string `toml:"volume_attributes,omitempty" json:",omitempty" description:"Key-value pair mapping for attributes of the CSI volume."`
}

type KubernetesNFS struct {
	Name      string `toml:"name" json:"name" description:"The name of the NFS volume and volumeMount to use"`
	MountPath string `toml:"mount_path" description:"Path where volume should be mounted inside of container"`
	SubPath   string `toml:"sub_path,omitempty" description:"The sub-path of the volume to mount (defaults to volume root)"`
	Server    string `toml:"server" description:"The NFS server that should be mounted"`
	Path      string `toml:"path" description:"The path of the NFS share to mount"`
	ReadOnly  bool   `toml:"read_only,omitempty" description:"If this volume should be mounted read only"`
}

func (n *KubernetesNFS) UnmarshalTOML(data any) error {
	m, ok := data.(map[string]any)
	if !ok {
		return fmt.Errorf("nfs volume: expected a table, got %T", data)
	}

	if v, ok := m["name"].(string); ok {
		n.Name = v
	}
	if v, ok := m["mount_path"].(string); ok {
		n.MountPath = v
	}
	if v, ok := m["sub_path"].(string); ok {
		n.SubPath = v
	}
	if v, ok := m["server"].(string); ok {
		n.Server = v
	}
	if v, ok := m["path"].(string); ok {
		n.Path = v
	}
	if v, ok := m["read_only"].(bool); ok {
		n.ReadOnly = v
	}

	var missing []string
	if n.Name == "" {
		missing = append(missing, "name")
	}
	if n.MountPath == "" {
		missing = append(missing, "mount_path")
	}
	if n.Server == "" {
		missing = append(missing, "server")
	}
	if n.Path == "" {
		missing = append(missing, "path")
	}
	if len(missing) > 0 {
		return fmt.Errorf("nfs volume: missing required fields: %s", strings.Join(missing, ", "))
	}
	return nil
}

type KubernetesSeccompProfile struct {
	Type             string `toml:"type,omitempty" json:",omitempty" long:"type" env:"@TYPE" description:"The seccomp profile type. Valid values: RuntimeDefault, Localhost, Unconfined"`
	LocalhostProfile string `toml:"localhost_profile,omitempty" json:",omitempty" long:"localhost-profile" env:"@LOCALHOST_PROFILE" description:"The path to a seccomp profile on the node. Required when type is Localhost"`
}

type KubernetesAppArmorProfile struct {
	Type             string `toml:"type,omitempty" json:",omitempty" long:"type" env:"@TYPE" description:"The AppArmor profile type. Valid values: RuntimeDefault, Localhost, Unconfined. Requires Kubernetes >= 1.30"`
	LocalhostProfile string `toml:"localhost_profile,omitempty" json:",omitempty" long:"localhost-profile" env:"@LOCALHOST_PROFILE" description:"The name of an AppArmor profile on the node. Required when type is Localhost"`
}

type KubernetesPodSecurityContext struct {
	FSGroup            *int64                     `toml:"fs_group,omitempty" json:",omitempty" long:"fs-group" env:"KUBERNETES_POD_SECURITY_CONTEXT_FS_GROUP" description:"A special supplemental group that applies to all containers in a pod"`
	RunAsGroup         *int64                     `toml:"run_as_group,omitempty" json:",omitempty" long:"run-as-group" env:"KUBERNETES_POD_SECURITY_CONTEXT_RUN_AS_GROUP" description:"The GID to run the entrypoint of the container process"`
	RunAsNonRoot       *bool                      `toml:"run_as_non_root,omitempty" json:",omitempty" long:"run-as-non-root" env:"KUBERNETES_POD_SECURITY_CONTEXT_RUN_AS_NON_ROOT" description:"Indicates that the container must run as a non-root user"`
	RunAsUser          *int64                     `toml:"run_as_user,omitempty" json:",omitempty" long:"run-as-user" env:"KUBERNETES_POD_SECURITY_CONTEXT_RUN_AS_USER" description:"The UID to run the entrypoint of the container process"`
	SupplementalGroups []int64                    `toml:"supplemental_groups,omitempty" json:",omitempty" long:"supplemental-groups" description:"A list of groups applied to the first process run in each container, in addition to the container's primary GID"`
	SELinuxType        string                     `toml:"selinux_type,omitempty" long:"selinux-type" description:"The SELinux type label that applies to all containers in a pod"`
	SeccompProfile     *KubernetesSeccompProfile  `toml:"seccomp_profile,omitempty" json:",omitempty" namespace:"seccomp_profile" description:"The seccomp profile for all containers in a pod"`
	AppArmorProfile    *KubernetesAppArmorProfile `toml:"app_armor_profile,omitempty" json:",omitempty" namespace:"app_armor_profile" description:"The AppArmor profile for all containers in a pod. Requires Kubernetes >= 1.30"`
}

type KubernetesContainerCapabilities struct {
	Add  []api.Capability `toml:"add" json:",omitempty" long:"add" env:"@ADD" description:"List of capabilities to add to the build container"`
	Drop []api.Capability `toml:"drop" json:",omitempty" long:"drop" env:"@DROP" description:"List of capabilities to drop from the build container"`
}

type KubernetesContainerSecurityContext struct {
	Capabilities             *KubernetesContainerCapabilities `toml:"capabilities,omitempty" json:",omitempty" namespace:"capabilities" description:"The capabilities to add/drop when running the container"`
	Privileged               *bool                            `toml:"privileged" json:",omitempty" long:"privileged" env:"@PRIVILEGED" description:"Run container in privileged mode"`
	RunAsUser                *int64                           `toml:"run_as_user,omitempty" json:",omitempty" long:"run-as-user" env:"@RUN_AS_USER" description:"The UID to run the entrypoint of the container process" `
	RunAsGroup               *int64                           `toml:"run_as_group,omitempty" json:",omitempty" long:"run-as-group" env:"@RUN_AS_GROUP" description:"The GID to run the entrypoint of the container process" `
	RunAsNonRoot             *bool                            `toml:"run_as_non_root,omitempty" json:",omitempty" long:"run-as-non-root" env:"@RUN_AS_NON_ROOT" description:"Indicates that the container must run as a non-root user"`
	ReadOnlyRootFilesystem   *bool                            `toml:"read_only_root_filesystem" json:",omitempty" long:"read-only-root-filesystem" env:"@READ_ONLY_ROOT_FILESYSTEM" description:" Whether this container has a read-only root filesystem."`
	AllowPrivilegeEscalation *bool                            `toml:"allow_privilege_escalation" json:",omitempty" long:"allow-privilege-escalation" env:"@ALLOW_PRIVILEGE_ESCALATION" description:"AllowPrivilegeEscalation controls whether a process can gain more privileges than its parent process"`
	SELinuxType              string                           `toml:"selinux_type,omitempty" long:"selinux-type" description:"The SELinux type label that is associated with the container process"`
	ProcMount                api.ProcMountType                `toml:"proc_mount,omitempty" long:"proc-mount" env:"@PROC_MOUNT" description:"Denotes the type of proc mount to use for the container. Valid values: default | unmasked. Set to unmasked if this container will be used to build OCI images."`
	SeccompProfile           *KubernetesSeccompProfile        `toml:"seccomp_profile,omitempty" json:",omitempty" namespace:"seccomp_profile" description:"The seccomp profile for the container"`
	AppArmorProfile          *KubernetesAppArmorProfile       `toml:"app_armor_profile,omitempty" json:",omitempty" namespace:"app_armor_profile" description:"The AppArmor profile for the container. Requires Kubernetes >= 1.30"`
}

func (c *KubernetesConfig) getCapabilities(defaultCapDrop []string) *api.Capabilities {
	enabled := make(map[string]bool)

	for _, v := range defaultCapDrop {
		enabled[v] = false
	}

	for _, v := range c.CapAdd {
		enabled[v] = true
	}

	for _, v := range c.CapDrop {
		enabled[v] = false
	}

	if len(enabled) < 1 {
		return nil
	}

	return buildCapabilities(enabled)
}

// Return true if any container configures ProcMount as Unmasked
func (c *KubernetesConfig) UsesProcMountUnmasked() bool {
	if v := c.BuildContainerSecurityContext.getProcMount(); v != nil && *v == api.UnmaskedProcMount {
		return true
	}

	if v := c.ServiceContainerSecurityContext.getProcMount(); v != nil && *v == api.UnmaskedProcMount {
		return true
	}

	if v := c.HelperContainerSecurityContext.getProcMount(); v != nil && *v == api.UnmaskedProcMount {
		return true
	}

	if v := c.InitPermissionsContainerSecurityContext.getProcMount(); v != nil && *v == api.UnmaskedProcMount {
		return true
	}

	return false
}

func buildCapabilities(enabled map[string]bool) *api.Capabilities {
	capabilities := new(api.Capabilities)

	for c, add := range enabled {
		if add {
			capabilities.Add = append(capabilities.Add, api.Capability(c))
			continue
		}
		capabilities.Drop = append(capabilities.Drop, api.Capability(c))
	}

	return capabilities
}

func (c *KubernetesContainerSecurityContext) getProcMount() *api.ProcMountType {
	caser := cases.Title(language.English)
	pm := api.ProcMountType(caser.String(strings.TrimSpace(string(c.ProcMount))))

	switch pm {
	case api.DefaultProcMount, api.UnmaskedProcMount:
		return &pm
	case "":
		logrus.Debugf("proc-mount not set")
		return nil
	default:
		logrus.Errorf("invalid proc-mount value: %s", c.ProcMount)
		return nil
	}
}

func validateProfileType[T ~string](kind string, typ T, valid []T) bool {
	if !slices.Contains(valid, typ) {
		logrus.Errorf("invalid %s profile type value: %s", kind, typ)
		return false
	}
	return true
}

func requireLocalhostProfile(kind, localhostProfile string) *string {
	if localhostProfile == "" {
		logrus.Errorf("%s profile type is Localhost but localhost_profile is not set", kind)
		return nil
	}
	return &localhostProfile
}

var validSeccompProfileTypes = []api.SeccompProfileType{
	api.SeccompProfileTypeRuntimeDefault,
	api.SeccompProfileTypeUnconfined,
	api.SeccompProfileTypeLocalhost,
}

var validAppArmorProfileTypes = []api.AppArmorProfileType{
	api.AppArmorProfileTypeRuntimeDefault,
	api.AppArmorProfileTypeUnconfined,
	api.AppArmorProfileTypeLocalhost,
}

func (p *KubernetesSeccompProfile) toAPI() *api.SeccompProfile {
	if p == nil || p.Type == "" {
		return nil
	}

	typ := api.SeccompProfileType(p.Type)
	if !validateProfileType("seccomp", typ, validSeccompProfileTypes) {
		return nil
	}

	profile := &api.SeccompProfile{Type: typ}
	if typ == api.SeccompProfileTypeLocalhost {
		profile.LocalhostProfile = requireLocalhostProfile("seccomp", p.LocalhostProfile)
		if profile.LocalhostProfile == nil {
			return nil
		}
	}

	return profile
}

func (p *KubernetesAppArmorProfile) toAPI() *api.AppArmorProfile {
	if p == nil || p.Type == "" {
		return nil
	}

	typ := api.AppArmorProfileType(p.Type)
	if !validateProfileType("apparmor", typ, validAppArmorProfileTypes) {
		return nil
	}

	profile := &api.AppArmorProfile{Type: typ}
	if typ == api.AppArmorProfileTypeLocalhost {
		profile.LocalhostProfile = requireLocalhostProfile("apparmor", p.LocalhostProfile)
		if profile.LocalhostProfile == nil {
			return nil
		}
	}

	return profile
}

func (c *KubernetesConfig) GetContainerSecurityContext(
	securityContext KubernetesContainerSecurityContext,
	defaultCapDrop ...string,
) *api.SecurityContext {
	var seLinuxOptions *api.SELinuxOptions
	if securityContext.SELinuxType != "" {
		seLinuxOptions = &api.SELinuxOptions{Type: securityContext.SELinuxType}
	}

	return &api.SecurityContext{
		Capabilities: mergeCapabilitiesAddDrop(
			c.getCapabilities(defaultCapDrop),
			securityContext.getCapabilities(),
		),
		Privileged: getContainerSecurityContextEffectiveFlagValue(securityContext.Privileged, c.Privileged),
		AllowPrivilegeEscalation: getContainerSecurityContextEffectiveFlagValue(
			securityContext.AllowPrivilegeEscalation,
			c.AllowPrivilegeEscalation,
		),
		RunAsGroup:             securityContext.RunAsGroup,
		RunAsNonRoot:           securityContext.RunAsNonRoot,
		RunAsUser:              securityContext.RunAsUser,
		ReadOnlyRootFilesystem: securityContext.ReadOnlyRootFilesystem,
		ProcMount:              securityContext.getProcMount(),
		SELinuxOptions:         seLinuxOptions,
		SeccompProfile:         securityContext.SeccompProfile.toAPI(),
		AppArmorProfile:        securityContext.AppArmorProfile.toAPI(),
	}
}

func mergeCapabilitiesAddDrop(capabilities ...*api.Capabilities) *api.Capabilities {
	merged := &api.Capabilities{}
	for _, c := range capabilities {
		if c == nil {
			continue
		}

		if c.Add != nil {
			merged.Add = c.Add
		}

		if c.Drop != nil {
			merged.Drop = c.Drop
		}
	}

	if merged.Add == nil && merged.Drop == nil {
		return nil
	}

	return merged
}

func getContainerSecurityContextEffectiveFlagValue(containerValue, fallbackValue *bool) *bool {
	if containerValue == nil {
		return fallbackValue
	}

	return containerValue
}

func (c *KubernetesContainerSecurityContext) getCapabilities() *api.Capabilities {
	capabilities := c.Capabilities
	if capabilities == nil {
		return nil
	}

	return &api.Capabilities{
		Add:  capabilities.Add,
		Drop: capabilities.Drop,
	}
}

type KubernetesAffinity struct {
	NodeAffinity    *KubernetesNodeAffinity    `toml:"node_affinity,omitempty" json:"node_affinity,omitempty" long:"node-affinity" description:"Node affinity is conceptually similar to nodeSelector -- it allows you to constrain which nodes your pod is eligible to be scheduled on, based on labels on the node."`
	PodAffinity     *KubernetesPodAffinity     `toml:"pod_affinity,omitempty" json:"pod_affinity,omitempty" description:"Pod affinity allows to constrain which nodes your pod is eligible to be scheduled on based on the labels on other pods."`
	PodAntiAffinity *KubernetesPodAntiAffinity `toml:"pod_anti_affinity,omitempty" json:"pod_anti_affinity,omitempty" description:"Pod anti-affinity allows to constrain which nodes your pod is eligible to be scheduled on based on the labels on other pods."`
}

type KubernetesNodeAffinity struct {
	RequiredDuringSchedulingIgnoredDuringExecution  *NodeSelector             `toml:"required_during_scheduling_ignored_during_execution,omitempty" json:"required_during_scheduling_ignored_during_execution,omitempty"`
	PreferredDuringSchedulingIgnoredDuringExecution []PreferredSchedulingTerm `toml:"preferred_during_scheduling_ignored_during_execution,omitempty" json:"preferred_during_scheduling_ignored_during_execution,omitempty"`
}

type KubernetesPodAffinity struct {
	RequiredDuringSchedulingIgnoredDuringExecution  []PodAffinityTerm         `toml:"required_during_scheduling_ignored_during_execution,omitempty" json:"required_during_scheduling_ignored_during_execution,omitempty"`
	PreferredDuringSchedulingIgnoredDuringExecution []WeightedPodAffinityTerm `toml:"preferred_during_scheduling_ignored_during_execution,omitempty" json:"preferred_during_scheduling_ignored_during_execution,omitempty"`
}

type KubernetesPodAntiAffinity struct {
	RequiredDuringSchedulingIgnoredDuringExecution  []PodAffinityTerm         `toml:"required_during_scheduling_ignored_during_execution,omitempty" json:"required_during_scheduling_ignored_during_execution,omitempty"`
	PreferredDuringSchedulingIgnoredDuringExecution []WeightedPodAffinityTerm `toml:"preferred_during_scheduling_ignored_during_execution,omitempty" json:"preferred_during_scheduling_ignored_during_execution,omitempty"`
}

type KubernetesHostAliases struct {
	IP        string   `toml:"ip" json:"ip" long:"ip" description:"The IP address you want to attach hosts to"`
	Hostnames []string `toml:"hostnames" json:"hostnames,omitempty" long:"hostnames" description:"A list of hostnames that will be attached to the IP"`
}

// https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.21/#lifecycle-v1-core
type KubernetesContainerLifecyle struct {
	PostStart *KubernetesLifecycleHandler `toml:"post_start,omitempty" json:"post_start,omitempty" description:"PostStart is called immediately after a container is created. If the handler fails, the container is terminated and restarted according to its restart policy. Other management of the container blocks until the hook completes"`
	PreStop   *KubernetesLifecycleHandler `toml:"pre_stop,omitempty" json:"pre_stop,omitempty" description:"PreStop is called immediately before a container is terminated due to an API request or management event such as liveness/startup probe failure, preemption, resource contention, etc. The handler is not called if the container crashes or exits. The reason for termination is passed to the handler. The Pod's termination grace period countdown begins before the PreStop hooked is executed. Regardless of the outcome of the handler, the container will eventually terminate within the Pod's termination grace period. Other management of the container blocks until the hook completes or until the termination grace period is reached"`
}

type KubernetesLifecycleHandler struct {
	Exec      *KubernetesLifecycleExecAction `toml:"exec"  json:"exec,omitempty" description:"Exec specifies the action to take"`
	HTTPGet   *KubernetesLifecycleHTTPGet    `toml:"http_get"  json:"http_get,omitempty" description:"HTTPGet specifies the http request to perform."`
	TCPSocket *KubernetesLifecycleTCPSocket  `toml:"tcp_socket"  json:"tcp_socket,omitempty" description:"TCPSocket specifies an action involving a TCP port"`
}

type KubernetesLifecycleExecAction struct {
	Command []string `toml:"command" json:"command,omitempty" description:"Command is the command line to execute inside the container, the working directory for the command  is root ('/') in the container's filesystem. The command is simply exec'd, it is not run inside a shell, so traditional shell instructions ('|', etc) won't work. To use a shell, you need to explicitly call out to that shell. Exit status of 0 is treated as live/healthy and non-zero is unhealthy"`
}

type KubernetesLifecycleHTTPGet struct {
	Host        string                             `toml:"host" json:"host" description:"Host name to connect to, defaults to the pod IP. You probably want to set \"Host\" in httpHeaders instead"`
	HTTPHeaders []KubernetesLifecycleHTTPGetHeader `toml:"http_headers" json:"http_headers,omitempty" description:"Custom headers to set in the request. HTTP allows repeated headers"`
	Path        string                             `toml:"path" json:"path" description:"Path to access on the HTTP server"`
	Port        int                                `toml:"port" json:"port" description:"Number of the port to access on the container. Number must be in the range 1 to 65535"`
	Scheme      string                             `toml:"scheme" json:"scheme" description:"Scheme to use for connecting to the host. Defaults to HTTP"`
}

type KubernetesLifecycleHTTPGetHeader struct {
	Name  string `toml:"name" json:"name" description:"The header field name"`
	Value string `toml:"value" json:"value" description:"The header field value"`
}

type KubernetesLifecycleTCPSocket struct {
	Host string `toml:"host" json:"host" description:"Host name to connect to, defaults to the pod IP. You probably want to set \"Host\" in httpHeaders instead"`
	Port int    `toml:"port" json:"port" description:"Number of the port to access on the container. Number must be in the range 1 to 65535"`
}

// ToKubernetesLifecycleHandler converts our lifecycle structs to the ones from the Kubernetes API.
// We can't use them directly since they don't support TOML.
func (h *KubernetesLifecycleHandler) ToKubernetesLifecycleHandler() *api.LifecycleHandler {
	kubeHandler := &api.LifecycleHandler{}

	if h.Exec != nil {
		kubeHandler.Exec = &api.ExecAction{
			Command: h.Exec.Command,
		}
	}
	if h.HTTPGet != nil {
		httpHeaders := []api.HTTPHeader{}

		for _, e := range h.HTTPGet.HTTPHeaders {
			httpHeaders = append(httpHeaders, api.HTTPHeader{
				Name:  e.Name,
				Value: e.Value,
			})
		}

		kubeHandler.HTTPGet = &api.HTTPGetAction{
			Host:        h.HTTPGet.Host,
			Port:        intstr.FromInt32(int32(h.HTTPGet.Port)),
			Path:        h.HTTPGet.Path,
			Scheme:      api.URIScheme(h.HTTPGet.Scheme),
			HTTPHeaders: httpHeaders,
		}
	}
	if h.TCPSocket != nil {
		kubeHandler.TCPSocket = &api.TCPSocketAction{
			Host: h.TCPSocket.Host,
			Port: intstr.FromInt32(int32(h.TCPSocket.Port)),
		}
	}

	return kubeHandler
}

type NodeSelector struct {
	NodeSelectorTerms []NodeSelectorTerm `toml:"node_selector_terms" json:"node_selector_terms,omitempty"`
}

type PreferredSchedulingTerm struct {
	Weight     int32            `toml:"weight" json:"weight"`
	Preference NodeSelectorTerm `toml:"preference" json:"preference"`
}

type WeightedPodAffinityTerm struct {
	Weight          int32           `toml:"weight" json:"weight"`
	PodAffinityTerm PodAffinityTerm `toml:"pod_affinity_term" json:"pod_affinity_term"`
}

type NodeSelectorTerm struct {
	MatchExpressions []NodeSelectorRequirement `toml:"match_expressions,omitempty" json:"match_expressions,omitempty"`
	MatchFields      []NodeSelectorRequirement `toml:"match_fields,omitempty" json:"match_fields,omitempty"`
}

type NodeSelectorRequirement struct {
	Key      string   `toml:"key,omitempty" json:"key"`
	Operator string   `toml:"operator,omitempty" json:"operator"`
	Values   []string `toml:"values,omitempty" json:"values,omitempty"`
}

type PodAffinityTerm struct {
	LabelSelector     *LabelSelector `toml:"label_selector,omitempty" json:"label_selector,omitempty"`
	Namespaces        []string       `toml:"namespaces,omitempty" json:"namespaces,omitempty"`
	TopologyKey       string         `toml:"topology_key,omitempty" json:"topology_key"`
	NamespaceSelector *LabelSelector `toml:"namespace_selector,omitempty" json:"namespace_selector,omitempty"`
	MatchLabelKeys    []string       `toml:"match_label_keys,omitempty" json:"match_label_keys,omitempty"`
	MismatchLabelKeys []string       `toml:"mismatch_label_keys,omitempty" json:"mismatch_label_keys,omitempty"`
}

type LabelSelector struct {
	MatchLabels      map[string]string         `toml:"match_labels,omitempty" json:"match_labels,omitempty"`
	MatchExpressions []NodeSelectorRequirement `toml:"match_expressions,omitempty" json:"match_expressions,omitempty"`
}

type Service struct {
	Name            string   `toml:"name" long:"name" description:"The image path for the service"`
	Alias           string   `toml:"alias,omitempty" long:"alias" description:"Space or comma-separated aliases of the service."`
	Command         []string `toml:"command" json:",omitempty" long:"command" description:"Command or script that should be used as the container’s command. Syntax is similar to https://docs.docker.com/engine/reference/builder/#cmd"`
	Entrypoint      []string `toml:"entrypoint" json:",omitempty" long:"entrypoint" description:"Command or script that should be executed as the container’s entrypoint. syntax is similar to https://docs.docker.com/engine/reference/builder/#entrypoint"`
	Environment     []string `toml:"environment,omitempty" json:"environment,omitempty" long:"env" description:"Custom environment variables injected to service environment"`
	SuspendDataPath string   `toml:"suspend_data_path,omitempty" json:"suspend_data_path,omitempty" long:"suspend-data-path" description:"Path inside the service container where persistent data is written (e.g. /data for Redis). When set on a suspendable Kubernetes job, this path is mounted from the suspend PVC so the service data survives suspend and resume cycles. This field is only required and used when command and entrypoint are not specified."`
}

func (s *Service) Aliases() []string { return strings.Fields(strings.ReplaceAll(s.Alias, ",", " ")) }

func (s *Service) ToImageDefinition() spec.Image {
	image := spec.Image{
		Name:       s.Name,
		Alias:      s.Alias,
		Command:    s.Command,
		Entrypoint: s.Entrypoint,
	}

	for _, environment := range s.Environment {
		if variable, err := parseVariable(environment); err == nil {
			variable.Internal = true
			image.Variables = append(image.Variables, variable)
		}
	}

	return image
}

type RunnerCredentials struct {
	URL             string    `toml:"url" json:"url" short:"u" long:"url" env:"CI_SERVER_URL" required:"true" description:"GitLab instance URL" jsonschema:"minLength=1"`
	APIURL          string    `toml:"api_url,omitempty" json:"api_url,omitempty" long:"api-url" env:"CI_SERVER_API_URL" description:"URL the runner manager uses for GitLab API requests. Defaults to url"`
	JobRouterURL    string    `toml:"job_router_url,omitempty" json:"job_router_url,omitempty" long:"job-router-url" env:"CI_SERVER_JOB_ROUTER_URL" description:"(Experimental) URL of the Job Router (GitLab Relay) to request jobs from instead of the one GitLab advertises, for example grpcs://kas.example.com:8150. Requires FF_USE_JOB_ROUTER"`
	ID              int64     `toml:"id" json:"id" description:"Runner ID"`
	Token           string    `toml:"token" json:"token" short:"t" long:"token" env:"CI_SERVER_TOKEN" required:"true" description:"Runner token" jsonschema:"minLength=1"`
	TokenObtainedAt time.Time `toml:"token_obtained_at" json:"token_obtained_at" description:"When the runner authentication token was obtained"`
	TokenExpiresAt  time.Time `toml:"token_expires_at" json:"token_expires_at" description:"Runner token expiration time"`
	TLSCAFile       string    `toml:"tls-ca-file,omitempty" json:"tls-ca-file" long:"tls-ca-file" env:"CI_SERVER_TLS_CA_FILE" description:"File containing the certificates to verify the peer when using HTTPS"`
	TLSCertFile     string    `toml:"tls-cert-file,omitempty" json:"tls-cert-file" long:"tls-cert-file" env:"CI_SERVER_TLS_CERT_FILE" description:"File containing certificate for TLS client auth when using HTTPS"`
	TLSKeyFile      string    `toml:"tls-key-file,omitempty" json:"tls-key-file" long:"tls-key-file" env:"CI_SERVER_TLS_KEY_FILE" description:"File containing private key for TLS client auth when using HTTPS"`
	AllowHTTP2      *bool     `toml:"allow_http2,omitzero" json:"allow_http2,omitempty" long:"allow-http2" env:"RUNNER_ALLOW_HTTP2" description:"Enable or disable HTTP/2 for GitLab API requests. Disabled by default."`

	Logger logrus.FieldLogger `toml:"-" json:",omitempty"`
}

type ArtifactConfig struct {
	UploadTimeout         *time.Duration `toml:"upload_timeout,omitempty" json:"upload_timeout,omitempty"`
	ResponseHeaderTimeout *time.Duration `toml:"response_header_timeout,omitempty" json:"response_header_timeout,omitempty"`
	// DirectDownload is nil when unset, so FF_USE_DIRECT_DOWNLOAD and
	// ARTIFACT_DIRECT_DOWNLOAD still apply. See Build.resolveArtifactDirectDownload.
	DirectDownload *bool `toml:"direct_download,omitempty" json:"direct_download,omitempty"`
}

func (a ArtifactConfig) GetUploadTimeout() time.Duration {
	if a.UploadTimeout == nil {
		return DefaultArtifactUploadTimeout
	}

	return *a.UploadTimeout
}

func (a ArtifactConfig) GetResponseHeaderTimeout() time.Duration {
	if a.ResponseHeaderTimeout == nil {
		return DefaultArtifactResponseHeaderTimeout
	}

	return *a.ResponseHeaderTimeout
}

// RunnerSettings contains the configuration fields for a runner worker.
type RunnerSettings struct {
	Labels Labels `toml:"labels,omitempty" json:"labels,omitempty" description:"Custom labels for the runner worker. Duplicate keys will override any global defaults in this scope."`

	Executor  string `toml:"executor" json:"executor" long:"executor" env:"RUNNER_EXECUTOR" required:"true" description:"Select executor, eg. shell, docker, etc."`
	BuildsDir string `toml:"builds_dir,omitempty" json:"builds_dir" long:"builds-dir" env:"RUNNER_BUILDS_DIR" description:"Directory where builds are stored"`
	CacheDir  string `toml:"cache_dir,omitempty" json:"cache_dir" long:"cache-dir" env:"RUNNER_CACHE_DIR" description:"Directory where build cache is stored"`
	CloneURL  string `toml:"clone_url,omitempty" json:"clone_url" long:"clone-url" env:"CLONE_URL" description:"Overwrite the default URL used to clone or fetch the git ref"`

	Environment []string `toml:"environment,omitempty" json:"environment,omitempty" long:"env" env:"RUNNER_ENV" description:"Custom environment variables injected to build environment"`

	AllowedDockerCredentialHelpers map[string][]string `toml:"allowed_docker_credential_helpers,omitempty" json:"allowed_docker_credential_helpers,omitempty" description:"Allowlist of docker credential helpers that a job-supplied DOCKER_AUTH_CONFIG can execute on the runner host. Maps a helper name (e.g. ecr-login for docker-credential-ecr-login) or an absolute path to the helper binary to the registry glob patterns it may serve. When unset, jobs cannot execute any credential helper referenced by DOCKER_AUTH_CONFIG. Helpers referenced by the runner host's own docker configuration files are not affected."`

	ProxyExec *bool `toml:"proxy_exec,omitempty" json:"proxy_exec,omitempty" long:"proxy-exec" env:"RUNNER_PROXY_EXEC" description:"(Experimental) Proxy execution via helper binary"`

	PreGetSourcesScript  string `toml:"pre_get_sources_script,omitempty" json:"pre_get_sources_script" long:"pre-get-sources-script" env:"RUNNER_PRE_GET_SOURCES_SCRIPT" description:"Runner-specific commands to be executed on the runner before updating the Git repository and updating submodules."`
	PostGetSourcesScript string `toml:"post_get_sources_script,omitempty" json:"post_get_sources_script" long:"post-get-sources-script" env:"RUNNER_POST_GET_SOURCES_SCRIPT" description:"Runner-specific commands to be executed on the runner after updating the Git repository and updating submodules."`

	PreBuildScript  string `toml:"pre_build_script,omitempty" json:"pre_build_script" long:"pre-build-script" env:"RUNNER_PRE_BUILD_SCRIPT" description:"Runner-specific command script executed just before build executes"`
	PostBuildScript string `toml:"post_build_script,omitempty" json:"post_build_script" long:"post-build-script" env:"RUNNER_POST_BUILD_SCRIPT" description:"Runner-specific command script executed just after build executes"`

	PrepareTimeout     *time.Duration `toml:"prepare_timeout,omitempty" json:"prepare_timeout,omitempty" long:"prepare-timeout" env:"RUNNER_PREPARE_TIMEOUT" description:"Timeout for the prepare stage of a job. Accepts duration strings like \"30s\" and \"1h30m\". If unset, zero, or greater than the job timeout, defaults to the job timeout."`
	GetSourcesTimeout  *time.Duration `toml:"get_sources_timeout,omitempty" json:"get_sources_timeout,omitempty" long:"get-sources-timeout" env:"RUNNER_GET_SOURCES_TIMEOUT" description:"Timeout for the get_sources stage of a job. Accepts duration strings like \"30s\" and \"1h30m\". If unset, zero, or greater than the job timeout, defaults to the job timeout."`
	DebugTraceDisabled bool           `toml:"debug_trace_disabled,omitempty" json:"debug_trace_disabled" long:"debug-trace-disabled" env:"RUNNER_DEBUG_TRACE_DISABLED" description:"When set to true Runner will disable the possibility of using the CI_DEBUG_TRACE feature"`

	RuntimeEnvironmentTTL *time.Duration `toml:"runtime_environment_ttl,omitempty" json:"runtime_environment_ttl,omitempty" long:"runtime-environment-ttl" env:"RUNNER_RUNTIME_ENVIRONMENT_TTL" description:"How long a suspended environment may live, counted from when its first job was prepared. The expiry is stamped on the environment when it is created, so changing this value affects only new environments. Resumes past the expiry are refused, and the cleanup loop removes suspended environments past it. Accepts duration strings like \"72h\". If unset or zero, defaults to 168h (7 days). Must not exceed 720h (30 days)."`

	SafeDirectoryCheckout *bool `toml:"safe_directory_checkout,omitempty" json:"safe_directory_checkout,omitempty" long:"safe-directory-checkout" env:"RUNNER_SAFE_DIRECTORY_CHECKOUT" description:"When set to true, Git global configuration will get a safe.directory directive pointing the job's working directory'"`
	UseGitPackfileURIs    *bool `toml:"use_git_packfile_uris,omitempty" json:"use_git_packfile_uris,omitempty" long:"use-git-packfile-uris" env:"RUNNER_USE_GIT_PACKFILE_URIS" description:"When set to true, Git fetch.uriProtocols is set to https, allowing the Git client to download packfiles the server offers as URIs. Defaults to false"`
	CleanGitConfig        *bool `toml:"clean_git_config,omitempty" json:"clean_git_config,omitempty" long:"clean-git-config" env:"RUNNER_CLEAN_GIT_CONFIG" description:"Clean git configuration before and after the build. Defaults to true, except the shell executor is used or the git strategy is \"none\""`

	Shell          string              `toml:"shell,omitempty" json:"shell" long:"shell" env:"RUNNER_SHELL" description:"Select bash, sh, cmd, pwsh or powershell" jsonschema:"enum=bash,enum=sh,enum=cmd,enum=pwsh,enum=powershell,enum="`
	CustomBuildDir CustomBuildDir      `toml:"custom_build_dir,omitempty" json:"custom_build_dir" group:"custom build dir configuration" namespace:"custom_build_dir"`
	Referees       *referees.Config    `toml:"referees,omitempty" json:"referees,omitempty" group:"referees configuration" namespace:"referees"`
	Cache          *cacheconfig.Config `toml:"cache,omitempty" json:"cache,omitempty" group:"cache configuration" namespace:"cache"`
	Artifact       ArtifactConfig      `toml:"artifact,omitempty" json:"artifact"`

	// GracefulKillTimeout and ForceKillTimeout aren't exposed to the users yet
	// because not every executor supports it. We also have to keep in mind that
	// the CustomConfig has its configuration fields for termination so when
	// every executor supports graceful termination we should expose this single
	// configuration for all executors.
	GracefulKillTimeout *int `toml:"-" json:",omitempty"`
	ForceKillTimeout    *int `toml:"-" json:",omitempty"`

	FeatureFlags map[string]bool `toml:"feature_flags" json:"feature_flags,omitempty" long:"feature-flags" env:"FEATURE_FLAGS" description:"Enable/Disable feature flags https://docs.gitlab.com/runner/configuration/feature-flags/"`

	Monitoring *runner.Monitoring `toml:"monitoring,omitempty" json:"monitoring,omitempty" long:"runner-monitoring" description:"(Experimental) Monitoring configuration specific to this runner"`

	// Slot-based cgroup configuration
	UseSlotCgroups     bool   `toml:"use_slot_cgroups,omitempty" json:"use_slot_cgroups" long:"use-slot-cgroups" env:"RUNNER_USE_SLOT_CGROUPS" description:"Use slot-derived cgroup names for resource isolation"`
	SlotCgroupTemplate string `toml:"slot_cgroup_template,omitempty" json:"slot_cgroup_template" long:"slot-cgroup-template" env:"RUNNER_SLOT_CGROUP_TEMPLATE" description:"Template for slot-derived cgroup names (use ${slot} placeholder)"`

	Instance   *InstanceConfig   `toml:"instance,omitempty" json:"instance,omitempty"`
	SSH        *SshConfig        `toml:"ssh,omitempty" json:"ssh,omitempty" group:"ssh executor" namespace:"ssh"`
	Docker     *DockerConfig     `toml:"docker,omitempty" json:"docker,omitempty" group:"docker executor" namespace:"docker"`
	Parallels  *ParallelsConfig  `toml:"parallels,omitempty" json:"parallels,omitempty" group:"parallels executor" namespace:"parallels"`
	VirtualBox *VirtualBoxConfig `toml:"virtualbox,omitempty" json:"virtualbox,omitempty" group:"virtualbox executor" namespace:"virtualbox"`
	Machine    *DockerMachine    `toml:"machine,omitempty" json:"machine,omitempty" group:"docker machine provider" namespace:"machine"`
	Kubernetes *KubernetesConfig `toml:"kubernetes,omitempty" json:"kubernetes,omitempty" group:"kubernetes executor" namespace:"kubernetes"`
	Custom     *CustomConfig     `toml:"custom,omitempty" json:"custom,omitempty" group:"custom executor" namespace:"custom"`

	Autoscaler *AutoscalerConfig `toml:"autoscaler,omitempty" json:",omitempty"`

	// Deprecated: This setting has had no effect since 18.6.
	// TODO: Remove in 20.0. See https://gitlab.com/gitlab-org/gitlab-runner/-/work_items/40831
	StepRunnerImage string `toml:"step_runner_image,omitempty" json:"step_runner_image" long:"step-runner-image" env:"STEP_RUNNER_IMAGE" description:"Deprecated: this setting has no effect."`

	// this is the combined labels from global defaults and this specific runner's labels
	labels Labels
}

// RunnerConfig is the complete runtime representation of a runner worker,
// loaded from one [[runners]] entry in config.toml.
type RunnerConfig struct {
	Name                string `toml:"name" json:"name" short:"name" long:"description" env:"RUNNER_NAME" description:"Runner name"`
	Limit               int    `toml:"limit,omitzero" json:"limit" long:"limit" env:"RUNNER_LIMIT" description:"Maximum number of builds processed by this runner"`
	Concurrency         int    `toml:"concurrency,omitzero" json:"concurrency,omitempty" description:"Alias for limit"`
	OutputLimit         int    `toml:"output_limit,omitzero" long:"output-limit" env:"RUNNER_OUTPUT_LIMIT" description:"Maximum build trace size in kilobytes"`
	RequestConcurrency  int    `toml:"request_concurrency,omitzero" long:"request-concurrency" env:"RUNNER_REQUEST_CONCURRENCY" description:"Maximum concurrency for job requests" jsonschema:"min=1"`
	StrictCheckInterval *bool  `toml:"strict_check_interval,omitzero" json:",omitempty" long:"strict-check-interval" env:"RUNNER_STRICT_CHECK_INTERVAL" description:"When you set StrictCheckInterval to true, the runner disables the faster-than-check_interval re-polling loop that occurs when a runner receives a job. Instead, the runner waits <check_interval> seconds before it polls again, even if additional jobs are available."`

	UnhealthyRequestsLimit         int            `toml:"unhealthy_requests_limit,omitzero" long:"unhealthy-requests-limit" env:"RUNNER_UNHEALTHY_REQUESTS_LIMIT" description:"The number of unhealthy responses to new job requests after which a runner worker is turned off."`
	UnhealthyInterval              *time.Duration `toml:"unhealthy_interval,omitzero" json:",omitempty" long:"unhealthy-interval" ENV:"RUNNER_UNHEALTHY_INTERVAL" description:"Duration that the runner worker is turned off after it exceeds the unhealthy requests limit. Supports syntax like '3600s' and '1h30min'."`
	JobStatusFinalUpdateRetryLimit int            `toml:"job_status_final_update_retry_limit,omitzero" json:"job_status_final_update_retry_limit,omitzero" long:"job-status-final-update-retry-limit" env:"RUNNER_job_status_final_update_retry_limit" description:"The maximum number of times GitLab Runner can retry to push the final job status to the GitLab instance."`

	Experimental *RunnerExperimental `toml:"experimental,omitempty" json:"experimental,omitempty" description:"Experimental per-runner features. These settings carry no compatibility guarantee and may change or be removed in any release."`

	SystemID       string    `toml:"-" json:",omitempty"`
	ConfigLoadedAt time.Time `toml:"-"`
	ConfigDir      string    `toml:"-" json:",omitempty"`

	GlobalMachineConfig *MachineConfig `toml:"-" json:"-"`

	RunnerCredentials
	RunnerSettings
}

// RunnerExperimental holds per-runner features that carry no compatibility
// guarantee: they may change or be removed in any release. Features graduate
// out of this section once they stabilize.
type RunnerExperimental struct {
	BootVerify *BootVerify `toml:"boot_verify,omitempty" json:"boot_verify,omitempty" description:"(Experimental) Startup canary configuration. When enabled, the runner runs a synthetic job at process startup and gates /health/ready on it. The docker and kubernetes executors use the runner's default image, which must be configured."`
}

// GetBootVerify returns the runner's boot-verify configuration, or nil when
// the experimental section or the boot_verify subsection is absent. The
// BootVerify accessors are nil-safe, so the result can be used directly.
func (c *RunnerConfig) GetBootVerify() *BootVerify {
	if c.Experimental == nil {
		return nil
	}
	return c.Experimental.BootVerify
}

const (
	defaultBootVerifyTimeout           = 5 * time.Minute
	defaultBootVerifyAcquireMinBackoff = time.Second
	defaultBootVerifyAcquireMaxBackoff = 10 * time.Second
)

// BootVerify configures the startup canary. With enabled set, the runner runs
// one synthetic job before reporting /health/ready and exits non-zero on failure.
type BootVerify struct {
	Enabled                 bool          `toml:"enabled,omitempty" json:"enabled,omitempty" description:"(Experimental) Run the startup canary for this runner."`
	VerifyAuth              bool          `toml:"verify_auth,omitempty" json:"verify_auth,omitempty" description:"(Experimental) During the canary, verify from the runner manager that the runner token authenticates against the GitLab server. Any failure fails the canary."`
	VerifyServerURL         bool          `toml:"verify_server_url,omitempty" json:"verify_server_url,omitempty" description:"(Experimental) During the canary, probe the runner's clone_url (falling back to url) from the job environment. Any HTTP response passes; connection and TLS verification failures fail the canary."`
	VerifyServerURLInsecure bool          `toml:"verify_server_url_insecure,omitempty" json:"verify_server_url_insecure,omitempty" description:"(Experimental) Skip TLS certificate verification in the server URL probe."`
	VerifyCache             bool          `toml:"verify_cache,omitempty" json:"verify_cache,omitempty" description:"(Experimental) During the canary, write and read back a canary object in the configured cache from the job environment. Skipped when no cache is configured."`
	VerifyCommands          []string      `toml:"verify_commands,omitempty" json:"verify_commands,omitempty" description:"(Experimental) Commands appended to the canary job's script, run in the job container. The first failure fails the canary."`
	VerifyHelperVersion     bool          `toml:"verify_helper_version,omitempty" json:"verify_helper_version,omitempty" description:"(Experimental) During the canary, check that the helper binary version matches the runner's."`
	Timeout                 time.Duration `toml:"timeout,omitempty" json:"timeout,omitempty" description:"(Experimental) Deadline for the canary. Supports values like '5m' or '90s'. Default: 5m."`
	AcquireMinBackoff       time.Duration `toml:"acquire_min_backoff,omitempty" json:"acquire_min_backoff,omitempty" description:"(Experimental) Minimum backoff between acquire retries. Default: 1s."`
	AcquireMaxBackoff       time.Duration `toml:"acquire_max_backoff,omitempty" json:"acquire_max_backoff,omitempty" description:"(Experimental) Maximum backoff between acquire retries. Default: 10s."`
}

func (b *BootVerify) Checks() []string {
	if b == nil {
		return nil
	}

	checks := []string{}
	for _, c := range []struct {
		name    string
		enabled bool
	}{
		{"auth", b.VerifyAuth},
		{"helper_version", b.VerifyHelperVersion},
		{"server_url", b.VerifyServerURL},
		{"cache", b.VerifyCache},
		{"commands", len(b.VerifyCommands) > 0},
	} {
		if c.enabled {
			checks = append(checks, c.name)
		}
	}
	return checks
}

func (b *BootVerify) GetTimeout() time.Duration {
	if b == nil || b.Timeout <= 0 {
		return defaultBootVerifyTimeout
	}
	return b.Timeout
}

func (b *BootVerify) GetAcquireMinBackoff() time.Duration {
	if b == nil || b.AcquireMinBackoff <= 0 {
		return defaultBootVerifyAcquireMinBackoff
	}
	return b.AcquireMinBackoff
}

func (b *BootVerify) GetAcquireMaxBackoff() time.Duration {
	if b == nil || b.AcquireMaxBackoff <= 0 {
		return defaultBootVerifyAcquireMaxBackoff
	}
	return b.AcquireMaxBackoff
}

type SessionServer struct {
	ListenAddress    string `toml:"listen_address,omitempty" json:"listen_address" description:"Address that the runner will communicate directly with"`
	AdvertiseAddress string `toml:"advertise_address,omitempty" json:"advertise_address" description:"Address the runner will expose to the world to connect to the session server"`
	SessionTimeout   int    `toml:"session_timeout,omitempty" json:"session_timeout" description:"How long a terminal session can be active after a build completes, in seconds"`
}

type Config struct {
	ListenAddress string        `toml:"listen_address,omitempty" json:"listen_address"`
	SessionServer SessionServer `toml:"session_server,omitempty" json:"session_server"`

	Labels Labels `toml:"labels,omitempty" json:"labels,omitempty" description:"Default custom labels for all runners."`

	Concurrent             int             `toml:"concurrent" json:"concurrent"`
	Concurrency            int             `toml:"concurrency,omitzero" json:"concurrency,omitempty" description:"Alias for concurrent"`
	CheckInterval          int             `toml:"check_interval" json:"check_interval" description:"Define active checking interval of jobs"`
	LogLevel               *string         `toml:"log_level" json:"log_level,omitempty" description:"Define log level (one of: panic, fatal, error, warning, info, debug)"`
	LogFormat              *string         `toml:"log_format" json:"log_format,omitempty" description:"Define log format (one of: runner, text, json)"`
	LogFieldSchemaVersion  *int            `toml:"log_field_schema_version,omitempty" json:"log_field_schema_version,omitempty" description:"Logging field schema version (0 = legacy names)"`
	LogFieldDualEmitTarget *int            `toml:"log_field_dual_emit_target,omitempty" json:"log_field_dual_emit_target,omitempty" description:"When > schema version, emit both legacy and standard field names"`
	User                   string          `toml:"user,omitempty" json:"user"`
	Runners                []*RunnerConfig `toml:"runners" json:"runners,omitempty"`
	SentryDSN              *string         `toml:"sentry_dsn" json:",omitempty"`
	ConnectionMaxAge       *time.Duration  `toml:"connection_max_age,omitempty" json:"connection_max_age,omitempty"`
	ModTime                time.Time       `toml:"-"`
	Loaded                 bool            `toml:"-"`

	Machine *MachineConfig `toml:"machine,omitempty" json:"machine,omitempty"`

	Experimental *Experimental `toml:"experimental" json:"experimental,omitempty"`

	ShutdownTimeout int `toml:"shutdown_timeout,omitempty" json:"shutdown_timeout" description:"Number of seconds until the forceful shutdown operation times out and exits the process"`

	ConfigSaver ConfigSaver `toml:"-"`
}

// MachineConfig contains global configuration for the docker+machine executor provider.
type MachineConfig struct {
	ShutdownDrain *DockerMachineShutdownDrain `toml:"shutdown_drain,omitempty" json:"shutdown_drain,omitempty" description:"Configuration for draining idle machines on shutdown"`
	Heartbeat     *MachineHeartbeat           `toml:"heartbeat,omitempty" json:"heartbeat,omitempty" description:"Configuration for machine heartbeat labels"`

	CreationDurationSecondsBuckets      []float64 `toml:"creation_duration_seconds_buckets,omitempty" json:"creation_duration_seconds_buckets,omitempty" description:"Histogram buckets for gitlab_runner_autoscaling_machine_creation_duration_seconds"`
	CreationPhaseDurationSecondsBuckets []float64 `toml:"creation_phase_duration_seconds_buckets,omitempty" json:"creation_phase_duration_seconds_buckets,omitempty" description:"Histogram buckets for gitlab_runner_autoscaling_machine_creation_phase_duration_seconds"`
	DisableCreationPhaseMetrics         bool      `toml:"disable_creation_phase_metrics,omitempty" json:"disable_creation_phase_metrics,omitempty" description:"Do not record gitlab_runner_autoscaling_machine_creation_phase_duration_seconds"`
}

func (c *MachineConfig) GetCreationDurationSecondsBuckets() []float64 {
	if c != nil && len(c.CreationDurationSecondsBuckets) > 0 {
		return c.CreationDurationSecondsBuckets
	}
	return prometheus.ExponentialBuckets(30, 1.25, 14)
}

func (c *MachineConfig) GetCreationPhaseDurationSecondsBuckets() []float64 {
	if c != nil && len(c.CreationPhaseDurationSecondsBuckets) > 0 {
		return c.CreationPhaseDurationSecondsBuckets
	}
	return []float64{1, 2, 5, 10, 20, 40, 80, 160, 320, 640}
}

func (c *MachineConfig) CreationPhaseMetricsEnabled() bool {
	return c == nil || !c.DisableCreationPhaseMetrics
}

// Prometheus only checks bucket order when a histogram vec's first label set
// is used, which for these happens in the machine creation goroutine.
func (c *MachineConfig) validate() error {
	if c == nil {
		return nil
	}
	for name, buckets := range map[string][]float64{
		"creation_duration_seconds_buckets":       c.CreationDurationSecondsBuckets,
		"creation_phase_duration_seconds_buckets": c.CreationPhaseDurationSecondsBuckets,
	} {
		for i := 1; i < len(buckets); i++ {
			if buckets[i] <= buckets[i-1] {
				return fmt.Errorf("%s must be strictly increasing, got %v", name, buckets)
			}
		}
	}
	return nil
}

type MachineHeartbeat struct {
	Concurrency int `toml:"concurrency,omitempty" json:"concurrency,omitempty" description:"Maximum concurrent label refreshes across all runners (default: 5)"`
}

func (c *MachineConfig) GetHeartbeatConcurrency() int {
	if c == nil || c.Heartbeat == nil || c.Heartbeat.Concurrency <= 0 {
		return defaultHeartbeatConcurrency
	}

	return c.Heartbeat.Concurrency
}

type Experimental struct {
	UsageLogger UsageLogger `toml:"usage_logger" json:"usage_logger"`
}

type UsageLogger struct {
	Enabled   bool            `toml:"enabled" json:"enabled"`
	Writers   []string        `toml:"writers,omitempty" json:"writers,omitempty"` // logrotate, snowplow_billing
	Logrotate LogrotateConfig `toml:"logrotate,omitempty" json:"logrotate"`
	Snowplow  SnowplowConfig  `toml:"snowplow_billing,omitempty" json:"snowplow_billing"`

	// Deprecated: Use Logrotate.LogDir instead
	LogDir string `toml:"log_dir,omitempty" json:"log_dir,omitempty"`
	// Deprecated: Use Logrotate.MaxBackupFiles instead
	MaxBackupFiles *int64 `toml:"max_backup_files,omitempty" json:"max_backup_files,omitempty"`
	// Deprecated: Use Logrotate.MaxRotationAge instead
	MaxRotationAge *time.Duration `toml:"max_rotation_age,omitempty" json:"max_rotation_age,omitempty"`
	// Deprecated: Use Logrotate.Labels instead
	Labels map[string]string `toml:"labels,omitempty" json:"labels,omitempty"`
}

// GetWriters returns the list of configured writers.
// Defaults to ["logrotate"] when none are specified.
func (ul UsageLogger) GetWriters() []string {
	if len(ul.Writers) > 0 {
		return ul.Writers
	}
	return []string{"logrotate"}
}

type LogrotateConfig struct {
	LogDir         string            `toml:"log_dir,omitempty" json:"log_dir,omitempty"`
	MaxBackupFiles *int64            `toml:"max_backup_files,omitempty" json:"max_backup_files,omitempty"`
	MaxRotationAge *time.Duration    `toml:"max_rotation_age,omitempty" json:"max_rotation_age,omitempty"`
	Labels         map[string]string `toml:"labels,omitempty" json:"labels,omitempty"`
}

type SnowplowConfig struct {
	CollectorURI   string            `toml:"collector_uri,omitempty" json:"collector_uri,omitempty"`
	AppID          string            `toml:"app_id,omitempty" json:"app_id,omitempty"`
	Category       string            `toml:"category,omitempty" json:"category,omitempty"`
	Realm          string            `toml:"realm,omitempty" json:"realm,omitempty"`                     // SaaS, Dedicated, or SM
	DeploymentType string            `toml:"deployment_type,omitempty" json:"deployment_type,omitempty"` // dedicated, .com, or self-managed
	Metadata       map[string]string `toml:"metadata,omitempty" json:"metadata,omitempty"`
	EnableOIDC     bool              `toml:"enable_oidc,omitempty" json:"enable_oidc,omitempty"`

	BatchDeliveryDurationBuckets []float64 `toml:"batch_delivery_duration_buckets,omitempty" json:"batch_delivery_duration_buckets,omitempty"`

	// SkipOIDCIfUnsupportedCloud allows the emitter to run even when not
	// on a supported cloud provider (AWS/GCP). The OIDC token source will
	// silently skip auth header injection instead of failing.
	SkipOIDCIfUnsupportedCloud *bool `toml:"skip_oidc_if_unsupported_cloud,omitempty" json:"skip_oidc_if_unsupported_cloud,omitempty"`

	// SkipRunnerSystemFailure controls whether jobs that failed due to a
	// runner system failure are emitted to the billing platform.
	//
	// Defaults to true: runner_system_failure jobs are not billable, so the
	// runner filters them out before sending. Once the billing platform
	// implements equivalent filtering this can be set to false to forward
	// every job and let the consumer decide.
	SkipRunnerSystemFailure *bool `toml:"skip_runner_system_failure,omitempty" json:"skip_runner_system_failure,omitempty"`
}

type ConfigSaver interface {
	Save(filePath string, data []byte) error
}

type defaultConfigSaver struct{}

func (s *defaultConfigSaver) Save(filePath string, data []byte) error {
	// create directory to store configuration
	err := os.MkdirAll(filepath.Dir(filePath), 0700)
	if err != nil {
		return fmt.Errorf("creating directory: %w", err)
	}

	// write config file
	err = os.WriteFile(filePath, data, 0o600)
	if err != nil {
		return fmt.Errorf("saving the file: %w", err)
	}

	return nil
}

type CustomBuildDir struct {
	Enabled *bool `toml:"enabled,omitempty" json:"enabled,omitempty" long:"enabled" env:"CUSTOM_BUILD_DIR_ENABLED" description:"Enable job specific build directories"`
}

func (r *RunnerSettings) ComputeLabels(globalDefaults Labels) {
	r.labels = make(Labels)

	maps.Copy(r.labels, globalDefaults)

	maps.Copy(r.labels, r.Labels)
}

func (r *RunnerSettings) ComputedLabels() Labels {
	return r.labels
}

func (r *RunnerSettings) GetGracefulKillTimeout() time.Duration {
	return getDuration(r.GracefulKillTimeout, process.GracefulTimeout)
}

func (r *RunnerSettings) GetForceKillTimeout() time.Duration {
	return getDuration(r.ForceKillTimeout, process.KillTimeout)
}

// IsFeatureFlagOn check if the specified feature flag is on. If the feature
// flag is not configured it will return the default value.
func (r *RunnerSettings) IsFeatureFlagOn(name string) bool {
	if r.IsFeatureFlagDefined(name) {
		return r.FeatureFlags[name]
	}

	for _, ff := range featureflags.GetAll() {
		if ff.Name == name {
			return ff.DefaultValue
		}
	}

	return false
}

// IsFeatureFlagDefined checks if the feature flag is defined in the runner
// configuration.
func (r *RunnerSettings) IsFeatureFlagDefined(name string) bool {
	_, ok := r.FeatureFlags[name]

	return ok
}

func getDuration(source *int, defaultValue time.Duration) time.Duration {
	if source == nil {
		return defaultValue
	}

	timeout := *source
	if timeout <= 0 {
		return defaultValue
	}

	return time.Duration(timeout) * time.Second
}

func (c *SessionServer) GetSessionTimeout() time.Duration {
	if c.SessionTimeout > 0 {
		return time.Duration(c.SessionTimeout) * time.Second
	}

	return DefaultSessionTimeout
}

type SshConfig struct {
	User                         string `toml:"user,omitempty" json:"user,omitempty" long:"user" env:"SSH_USER" description:"User name"`
	Password                     string `toml:"password,omitempty" json:"password,omitempty" long:"password" env:"SSH_PASSWORD" description:"User password"`
	Host                         string `toml:"host,omitempty" json:"host,omitempty" long:"host" env:"SSH_HOST" description:"Remote host"`
	Port                         string `toml:"port,omitempty" json:"port,omitempty" long:"port" env:"SSH_PORT" description:"Remote host port"`
	IdentityFile                 string `toml:"identity_file,omitempty" json:"identity_file,omitempty" long:"identity-file" env:"SSH_IDENTITY_FILE" description:"Identity file to be used"`
	DisableStrictHostKeyChecking *bool  `toml:"disable_strict_host_key_checking,omitempty" json:"disable_strict_host_key_checking,omitempty" long:"disable-strict-host-key-checking" env:"DISABLE_STRICT_HOST_KEY_CHECKING" description:"Disable SSH strict host key checking"`
	KnownHostsFile               string `toml:"known_hosts_file,omitempty" json:"known_hosts_file,omitempty" long:"known-hosts-file" env:"KNOWN_HOSTS_FILE" description:"Location of known_hosts file. Defaults to ~/.ssh/known_hosts"`
}

func (c *SshConfig) ShouldDisableStrictHostKeyChecking() bool {
	return c.DisableStrictHostKeyChecking != nil && *c.DisableStrictHostKeyChecking
}

func (c *DockerConfig) computeNanoCPUs(value string) (int64, error) {
	if value == "" {
		return 0, nil
	}

	cpu, ok := new(big.Rat).SetString(value)
	if !ok {
		return 0, fmt.Errorf("failed to parse %s as a rational number", value)
	}

	nano, _ := cpu.Mul(cpu, big.NewRat(1e9, 1)).Float64()

	return int64(nano), nil
}

func (c *DockerConfig) GetNanoCPUs() (int64, error) {
	return c.computeNanoCPUs(c.CPUS)
}

func (c *DockerConfig) GetServiceNanoCPUs() (int64, error) {
	return c.computeNanoCPUs(c.ServiceCPUS)
}

func (c *DockerConfig) getMemoryBytes(size string, fieldName string) (int64, error) {
	if size == "" {
		return 0, nil
	}

	bytes, err := units.RAMInBytes(size)
	if err != nil {
		return 0, fmt.Errorf("parsing docker %s: %w", fieldName, err)
	}

	// RAMInBytes doesn't detect overflow: it wraps negative on amd64 and saturates on arm64.
	if bytes < 0 || bytes == math.MaxInt64 {
		return 0, fmt.Errorf("parsing docker %s: size %q is too large", fieldName, size)
	}

	return bytes, nil
}

func (c *DockerConfig) getMemorySwapBytes(size string, fieldName string) (int64, error) {
	// Docker treats -1 as unlimited swap.
	if size == "-1" {
		return -1, nil
	}

	return c.getMemoryBytes(size, fieldName)
}

func (c *DockerConfig) GetMemory() (int64, error) {
	return c.getMemoryBytes(c.Memory, "memory")
}

func (c *DockerConfig) GetMemorySwap() (int64, error) {
	return c.getMemorySwapBytes(c.MemorySwap, "memory_swap")
}

func (c *DockerConfig) GetMemoryReservation() (int64, error) {
	return c.getMemoryBytes(c.MemoryReservation, "memory_reservation")
}

func (c *DockerConfig) GetServiceMemory() (int64, error) {
	return c.getMemoryBytes(c.ServiceMemory, "service_memory")
}

func (c *DockerConfig) GetServiceMemorySwap() (int64, error) {
	return c.getMemorySwapBytes(c.ServiceMemorySwap, "service_memory_swap")
}

func (c *DockerConfig) GetServiceMemoryReservation() (int64, error) {
	return c.getMemoryBytes(c.ServiceMemoryReservation, "service_memory_reservation")
}

// ValidateMemory parses all memory settings so an invalid value is reported
// before any container is created.
func (c *DockerConfig) ValidateMemory() error {
	for _, get := range []func() (int64, error){
		c.GetMemory,
		c.GetMemorySwap,
		c.GetMemoryReservation,
		c.GetServiceMemory,
		c.GetServiceMemorySwap,
		c.GetServiceMemoryReservation,
	} {
		if _, err := get(); err != nil {
			return err
		}
	}

	return nil
}

func (c *DockerConfig) GetOomKillDisable() *bool {
	return &c.OomKillDisable
}

func getExpandedServices(services []Service, vars spec.Variables) []Service {
	result := []Service{}
	for _, s := range services {
		s.Name = vars.ExpandValue(s.Name)
		s.Alias = vars.ExpandValue(s.Alias)
		result = append(result, s)
	}
	return result
}

// GetExpandedServices returns the executor-configured services, with the values expanded. This is necessary because
// some of the values in service definition can point to job variables, so the final value is job-dependant.
// See: https://gitlab.com/gitlab-org/gitlab-runner/-/issues/29499
func (c *DockerConfig) GetExpandedServices(vars spec.Variables) []Service {
	return getExpandedServices(c.Services, vars)
}

func (c *DockerConfig) GetServicesLimit() int {
	if c.ServicesLimit == nil {
		return -1
	}

	return *c.ServicesLimit
}

// GetLogConfig returns the LogConfig for build containers
func (c *DockerConfig) GetLogConfig() (container.LogConfig, error) {
	logConfig := container.LogConfig{
		Type: "json-file",
	}

	if c == nil || len(c.LogOptions) == 0 {
		return logConfig, nil
	}

	var invalidKeys []string
	var allowedKeys = []string{"env", "labels"}

	for key := range c.LogOptions {
		if !slices.Contains(allowedKeys, key) {
			invalidKeys = append(invalidKeys, key)
		}
	}

	slices.Sort(invalidKeys) // to get stable error outputs

	if len(invalidKeys) > 0 {
		return logConfig, fmt.Errorf("invalid log options: only %q are allowed, but found: %q", allowedKeys, invalidKeys)
	}

	logConfig.Config = c.LogOptions

	return logConfig, nil
}

func (c *KubernetesConfig) GetPollTimeout() int {
	if c.PollTimeout <= 0 {
		c.PollTimeout = KubernetesPollTimeout
	}
	return c.PollTimeout
}

func (c *KubernetesConfig) GetPollInterval() int {
	if c.PollInterval <= 0 {
		c.PollInterval = KubernetesPollInterval
	}
	return c.PollInterval
}

func (c *KubernetesConfig) GetPollAttempts() int {
	return c.GetPollTimeout() / c.GetPollInterval()
}

func (c *KubernetesConfig) GetCleanupResourcesTimeout() time.Duration {
	if c.CleanupResourcesTimeout == nil || c.CleanupResourcesTimeout.Seconds() <= 0 {
		return KubernetesCleanupResourcesTimeout
	}

	return *c.CleanupResourcesTimeout
}

func (c *KubernetesConfig) GetResourceAvailabilityCheckMaxAttempts() int {
	if c.ResourceAvailabilityCheckMaxAttempts < 0 {
		c.ResourceAvailabilityCheckMaxAttempts = KubernetesResourceAvailabilityCheckMaxAttempts
	}

	return c.ResourceAvailabilityCheckMaxAttempts
}

func (c *KubernetesConfig) GetNodeTolerations() []api.Toleration {
	var tolerations []api.Toleration

	for toleration, effect := range c.NodeTolerations {
		newToleration := api.Toleration{
			Effect: api.TaintEffect(effect),
		}

		if strings.Contains(toleration, "=") {
			parts := strings.Split(toleration, "=")
			newToleration.Key = parts[0]
			if len(parts) > 1 {
				newToleration.Value = parts[1]
			}
			newToleration.Operator = api.TolerationOpEqual
		} else {
			newToleration.Key = toleration
			newToleration.Operator = api.TolerationOpExists
		}

		tolerations = append(tolerations, newToleration)
	}

	return tolerations
}

func (c *KubernetesConfig) GetPodSecurityContext() *api.PodSecurityContext {
	podSecurityContext := c.PodSecurityContext

	if podSecurityContext.FSGroup == nil &&
		podSecurityContext.RunAsGroup == nil &&
		podSecurityContext.RunAsNonRoot == nil &&
		podSecurityContext.RunAsUser == nil &&
		len(podSecurityContext.SupplementalGroups) == 0 &&
		podSecurityContext.SELinuxType == "" &&
		podSecurityContext.SeccompProfile == nil &&
		podSecurityContext.AppArmorProfile == nil {
		return nil
	}

	var seLinuxOptions *api.SELinuxOptions
	if podSecurityContext.SELinuxType != "" {
		seLinuxOptions = &api.SELinuxOptions{Type: podSecurityContext.SELinuxType}
	}

	return &api.PodSecurityContext{
		FSGroup:            podSecurityContext.FSGroup,
		RunAsGroup:         podSecurityContext.RunAsGroup,
		RunAsNonRoot:       podSecurityContext.RunAsNonRoot,
		RunAsUser:          podSecurityContext.RunAsUser,
		SupplementalGroups: podSecurityContext.SupplementalGroups,
		SELinuxOptions:     seLinuxOptions,
		SeccompProfile:     podSecurityContext.SeccompProfile.toAPI(),
		AppArmorProfile:    podSecurityContext.AppArmorProfile.toAPI(),
	}
}

func (c *KubernetesConfig) GetAffinity() *api.Affinity {
	var affinity api.Affinity

	if c.Affinity.NodeAffinity != nil {
		affinity.NodeAffinity = c.GetNodeAffinity()
	}

	if c.Affinity.PodAffinity != nil {
		affinity.PodAffinity = c.GetPodAffinity()
	}

	if c.Affinity.PodAntiAffinity != nil {
		affinity.PodAntiAffinity = c.GetPodAntiAffinity()
	}

	return &affinity
}

func (c *KubernetesConfig) GetDNSConfig() *api.PodDNSConfig {
	if len(c.DNSConfig.Nameservers) == 0 && len(c.DNSConfig.Searches) == 0 && len(c.DNSConfig.Options) == 0 {
		return nil
	}

	var config api.PodDNSConfig

	config.Nameservers = c.DNSConfig.Nameservers
	config.Searches = c.DNSConfig.Searches

	for _, opt := range c.DNSConfig.Options {
		config.Options = append(config.Options, api.PodDNSConfigOption{
			Name:  opt.Name,
			Value: opt.Value,
		})
	}

	return &config
}

func (c *KubernetesConfig) GetNodeAffinity() *api.NodeAffinity {
	var nodeAffinity api.NodeAffinity

	if c.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		nodeSelector := c.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.GetNodeSelector()
		nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = nodeSelector
	}

	for _, preferred := range c.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution {
		nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution = append(
			nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
			preferred.GetPreferredSchedulingTerm(),
		)
	}
	return &nodeAffinity
}

// GetContainerLifecycle returns the container lifecycle configuration
func (c *KubernetesConfig) GetContainerLifecycle() KubernetesContainerLifecyle {
	return c.ContainerLifecycle
}

func (c *NodeSelector) GetNodeSelector() *api.NodeSelector {
	var nodeSelector api.NodeSelector
	for _, selector := range c.NodeSelectorTerms {
		nodeSelector.NodeSelectorTerms = append(nodeSelector.NodeSelectorTerms, selector.GetNodeSelectorTerm())
	}
	return &nodeSelector
}

func (c *NodeSelectorRequirement) GetNodeSelectorRequirement() api.NodeSelectorRequirement {
	return api.NodeSelectorRequirement{
		Key:      c.Key,
		Operator: api.NodeSelectorOperator(c.Operator),
		Values:   c.Values,
	}
}

func (c *LabelSelector) GetLabelSelectorMatchExpressions() []metav1.LabelSelectorRequirement {
	var labelSelectorRequirement []metav1.LabelSelectorRequirement

	for _, label := range c.MatchExpressions {
		expression := metav1.LabelSelectorRequirement{
			Key:      label.Key,
			Operator: metav1.LabelSelectorOperator(label.Operator),
			Values:   label.Values,
		}
		labelSelectorRequirement = append(labelSelectorRequirement, expression)
	}

	return labelSelectorRequirement
}

func (c *KubernetesConfig) GetPodAffinity() *api.PodAffinity {
	var podAffinity api.PodAffinity

	for _, required := range c.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
		podAffinity.RequiredDuringSchedulingIgnoredDuringExecution = append(
			podAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
			required.GetPodAffinityTerm(),
		)
	}

	for _, preferred := range c.Affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution {
		podAffinity.PreferredDuringSchedulingIgnoredDuringExecution = append(
			podAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
			preferred.GetWeightedPodAffinityTerm(),
		)
	}

	return &podAffinity
}

func (c *KubernetesConfig) GetPodAntiAffinity() *api.PodAntiAffinity {
	var podAntiAffinity api.PodAntiAffinity

	for _, required := range c.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
		podAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution = append(
			podAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
			required.GetPodAffinityTerm(),
		)
	}

	for _, preferred := range c.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution {
		podAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution = append(
			podAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
			preferred.GetWeightedPodAffinityTerm(),
		)
	}

	return &podAntiAffinity
}

func (c *PodAffinityTerm) GetPodAffinityTerm() api.PodAffinityTerm {
	return api.PodAffinityTerm{
		LabelSelector:     c.GetLabelSelector(),
		Namespaces:        c.Namespaces,
		TopologyKey:       c.TopologyKey,
		NamespaceSelector: c.GetNamespaceSelector(),
		MatchLabelKeys:    c.MatchLabelKeys,
		MismatchLabelKeys: c.MismatchLabelKeys,
	}
}

func (c *WeightedPodAffinityTerm) GetWeightedPodAffinityTerm() api.WeightedPodAffinityTerm {
	return api.WeightedPodAffinityTerm{
		Weight:          c.Weight,
		PodAffinityTerm: c.PodAffinityTerm.GetPodAffinityTerm(),
	}
}

func (c *NodeSelectorTerm) GetNodeSelectorTerm() api.NodeSelectorTerm {
	nodeSelectorTerm := api.NodeSelectorTerm{}
	for _, expression := range c.MatchExpressions {
		nodeSelectorTerm.MatchExpressions = append(
			nodeSelectorTerm.MatchExpressions,
			expression.GetNodeSelectorRequirement(),
		)
	}
	for _, fields := range c.MatchFields {
		nodeSelectorTerm.MatchFields = append(
			nodeSelectorTerm.MatchFields,
			fields.GetNodeSelectorRequirement(),
		)
	}

	return nodeSelectorTerm
}

func (c *PreferredSchedulingTerm) GetPreferredSchedulingTerm() api.PreferredSchedulingTerm {
	return api.PreferredSchedulingTerm{
		Weight:     c.Weight,
		Preference: c.Preference.GetNodeSelectorTerm(),
	}
}

func (c *PodAffinityTerm) GetLabelSelector() *metav1.LabelSelector {
	if c.LabelSelector == nil {
		return nil
	}

	return &metav1.LabelSelector{
		MatchLabels:      c.LabelSelector.MatchLabels,
		MatchExpressions: c.LabelSelector.GetLabelSelectorMatchExpressions(),
	}
}

func (c *PodAffinityTerm) GetNamespaceSelector() *metav1.LabelSelector {
	if c.NamespaceSelector == nil {
		return nil
	}

	return &metav1.LabelSelector{
		MatchLabels:      c.NamespaceSelector.MatchLabels,
		MatchExpressions: c.NamespaceSelector.GetLabelSelectorMatchExpressions(),
	}
}

func (c *KubernetesConfig) GetHostAliases() []api.HostAlias {
	var hostAliases []api.HostAlias

	for _, hostAlias := range c.HostAliases {
		hostAliases = append(
			hostAliases,
			api.HostAlias{
				IP:        hostAlias.IP,
				Hostnames: hostAlias.Hostnames,
			},
		)
	}

	return hostAliases
}

// GetExpandedServices returns the executor-configured services, with the values expanded. This is necessary because
// some of the values in service definition can point to job variables, so the final value is job-dependant.
// See: https://gitlab.com/gitlab-org/gitlab-runner/-/issues/29499
func (c *KubernetesConfig) GetExpandedServices(vars spec.Variables) []Service {
	return getExpandedServices(c.Services, vars)
}

func (c *KubernetesConfig) GetPrintPodWarningEvents() bool {
	if c.PrintPodWarningEvents == nil {
		return true
	}

	return *c.PrintPodWarningEvents
}

func (c *KubernetesConfig) GetPodDisruptionBudget() bool {
	if c.PodDisruptionBudget == nil {
		return false
	}

	return *c.PodDisruptionBudget
}

func (c *DockerMachine) GetHeartbeatInterval() time.Duration {
	return c.HeartbeatInterval
}

func (c *DockerMachine) GetIdleCount() int {
	autoscaling := c.getActiveAutoscalingConfig()
	if autoscaling != nil {
		return autoscaling.IdleCount
	}

	return c.IdleCount
}

func (c *DockerMachine) GetIdleCountMin() int {
	autoscaling := c.getActiveAutoscalingConfig()
	if autoscaling != nil {
		return autoscaling.IdleCountMin
	}

	return c.IdleCountMin
}

func (c *DockerMachine) GetIdleScaleFactor() float64 {
	autoscaling := c.getActiveAutoscalingConfig()
	if autoscaling != nil {
		return autoscaling.IdleScaleFactor
	}

	return c.IdleScaleFactor
}

func (c *DockerMachine) GetIdleTime() int {
	autoscaling := c.getActiveAutoscalingConfig()
	if autoscaling != nil {
		return autoscaling.IdleTime
	}

	return c.IdleTime
}

const (
	defaultMachineWarmupDuration      = 10 * time.Minute
	defaultMachineWarmupReadyFraction = 0.8

	defaultMachineCreationBreakerFailureRate  = 0.5
	defaultMachineCreationBreakerWindow       = time.Minute
	defaultMachineCreationBreakerSettle       = 5 * time.Second
	defaultMachineCreationBreakerMinCreations = 20
	defaultMachineCreationBreakerOpenInitial  = 5 * time.Second
	defaultMachineCreationBreakerOpenMax      = time.Minute
)

func (c *DockerMachine) CreationBreakerEnabled() bool {
	return c.CreationBreaker != nil && c.CreationBreaker.Enabled
}

func (c *DockerMachineCreationBreaker) GetFailureRate() float64 {
	if c.FailureRate <= 0 || c.FailureRate > 1 {
		return defaultMachineCreationBreakerFailureRate
	}
	return c.FailureRate
}

func (c *DockerMachineCreationBreaker) GetWindow() time.Duration {
	if c.Window <= 0 {
		return defaultMachineCreationBreakerWindow
	}
	return c.Window
}

func (c *DockerMachineCreationBreaker) GetSettle() time.Duration {
	if c.Settle <= 0 {
		return defaultMachineCreationBreakerSettle
	}
	return c.Settle
}

func (c *DockerMachineCreationBreaker) GetMinCreations() int {
	if c.MinCreations <= 0 {
		return defaultMachineCreationBreakerMinCreations
	}
	return c.MinCreations
}

func (c *DockerMachineCreationBreaker) GetOpenInitial() time.Duration {
	if c.OpenInitial <= 0 {
		return defaultMachineCreationBreakerOpenInitial
	}
	return c.OpenInitial
}

func (c *DockerMachineCreationBreaker) GetOpenMax() time.Duration {
	maxOpen := c.OpenMax
	if maxOpen <= 0 {
		maxOpen = defaultMachineCreationBreakerOpenMax
	}
	return max(maxOpen, c.GetOpenInitial())
}

func (c *DockerMachineCreationBreaker) GetProbes(maxGrowthRate int) int {
	if c.Probes > 0 {
		return c.Probes
	}
	return max(1, maxGrowthRate/10)
}

func (c *DockerMachine) WarmupEnabled() bool {
	return c.WarmupIdleFraction > 0
}

func (c *DockerMachine) GetWarmupIdleTarget() int {
	idleCount := c.GetIdleCount()
	return min(int(math.Round(c.WarmupIdleFraction*float64(idleCount))), idleCount)
}

func (c *DockerMachine) GetWarmupDuration() time.Duration {
	if c.WarmupDuration <= 0 {
		return defaultMachineWarmupDuration
	}
	return c.WarmupDuration
}

// GetWarmupReadyMachines is the number of booted machines /health/ready waits for.
func (c *DockerMachine) GetWarmupReadyMachines() int {
	fraction := c.WarmupReadyFraction
	if fraction <= 0 {
		fraction = defaultMachineWarmupReadyFraction
	}
	return int(math.Ceil(fraction * float64(c.GetWarmupIdleTarget())))
}

// getActiveAutoscalingConfig returns the autoscaling config matching the current time.
// It goes through the [[docker.machine.autoscaling]] entries and returns the last one to match.
// Returns nil on no matching entries.
func (c *DockerMachine) getActiveAutoscalingConfig() *DockerMachineAutoscaling {
	var activeConf *DockerMachineAutoscaling
	for _, conf := range c.AutoscalingConfigs {
		if conf.compiledPeriods.InPeriod() {
			activeConf = conf
		}
	}

	return activeConf
}

func (c *DockerMachine) CompilePeriods() error {
	var err error

	for _, a := range c.AutoscalingConfigs {
		err = a.compilePeriods()
		if err != nil {
			return err
		}
	}

	return nil
}

var periodTimer = time.Now

func (a *DockerMachineAutoscaling) compilePeriods() error {
	periods, err := timeperiod.TimePeriodsWithTimer(a.Periods, a.Timezone, periodTimer)
	if err != nil {
		return NewInvalidTimePeriodsError(a.Periods, err)
	}

	a.compiledPeriods = periods

	return nil
}

func (c *DockerMachine) logDeprecationWarning() {
	if len(c.OffPeakPeriods) != 0 {
		logrus.Warning("OffPeak docker machine configuration is deprecated and has been removed since 14.0. " +
			"Please convert the setting into a [[docker.machine.autoscaling]] configuration instead: " +
			"https://docs.gitlab.com/runner/configuration/autoscale/#off-peak-time-mode-configuration-deprecated")
	}
}

const (
	defaultHeartbeatConcurrency      = 5
	defaultShutdownDrainConcurrency  = 3
	defaultShutdownDrainMaxRetries   = 3
	defaultShutdownDrainRetryBackoff = 5 * time.Second
)

func (c DockerMachineShutdownDrain) IsEnabled() bool {
	return c.Enabled
}

func (c DockerMachineShutdownDrain) GetConcurrency() int {
	if c.Concurrency <= 0 {
		return defaultShutdownDrainConcurrency
	}
	return c.Concurrency
}

func (c DockerMachineShutdownDrain) GetMaxRetries() int {
	if c.MaxRetries <= 0 {
		return defaultShutdownDrainMaxRetries
	}
	return c.MaxRetries
}

func (c DockerMachineShutdownDrain) GetRetryBackoff() time.Duration {
	if c.RetryBackoff <= 0 {
		return defaultShutdownDrainRetryBackoff
	}
	return c.RetryBackoff
}

func (c *RunnerCredentials) GetURL() string {
	return c.URL
}

func (c *RunnerCredentials) GetAPIURL() string {
	if c.APIURL != "" {
		return c.APIURL
	}

	return c.URL
}

func (c *RunnerCredentials) GetTLSCAFile() string {
	return c.TLSCAFile
}

func (c *RunnerCredentials) GetTLSCertFile() string {
	return c.TLSCertFile
}

func (c *RunnerCredentials) GetTLSKeyFile() string {
	return c.TLSKeyFile
}

func (c *RunnerCredentials) GetAllowHTTP2() *bool {
	return c.AllowHTTP2
}

func (c *RunnerCredentials) GetToken() string {
	return c.Token
}

func (c *RunnerCredentials) ShortDescription() string {
	return helpers.ShortenToken(c.Token)
}

// HasToken reports whether the runner has a usable token, i.e. one that is not
// empty or whitespace-only.
func (c *RunnerCredentials) HasToken() bool {
	return strings.TrimSpace(c.Token) != ""
}

func (c *RunnerCredentials) UniqueID() string {
	// Shorten the token to ensure that it won't be exposed in logged messages.
	token := helpers.ShortenToken(c.Token)
	return c.URL + token
}

func (c *RunnerCredentials) SameAs(other *RunnerCredentials) bool {
	if c.Token != other.Token {
		return false
	}
	if wildcardURL(c.URL) || wildcardURL(other.URL) {
		return true
	}
	return c.URL == other.URL
}

func (c RunnerConfig) String() string {
	return fmt.Sprintf("%v url=%v token=%v executor=%v", c.Name, c.URL, helpers.ShortenToken(c.Token), c.Executor)
}

func (c RunnerConfig) GoString() string {
	return c.String()
}

func validateJobRouterURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	switch u.Scheme {
	case JobRouterSchemeGRPC, JobRouterSchemeGRPCS, JobRouterSchemeWS, JobRouterSchemeWSS:
	default:
		return fmt.Errorf("unsupported scheme %q in %q; use grpc, grpcs, ws or wss", u.Scheme, raw)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("missing host in %q", raw)
	}
	return nil
}

func (c *RunnerConfig) WarnOnLegacyCIURL() {
	if strings.HasSuffix(strings.TrimRight(c.URL, "/"), "/ci") {
		c.Log().Warning("The runner URL contains a legacy '/ci' suffix.\n" +
			"  This suffix is deprecated and should be removed from the configuration.\n" +
			"  Git submodules may fail to clone with authentication errors if this suffix is present.\n" +
			"  Please update the 'url' field in your config.toml to remove the '/ci' suffix.\n" +
			"  See https://docs.gitlab.com/runner/configuration/advanced-configuration/#legacy-ci-url-suffix")
	}
}

func (c *RunnerConfig) GetSystemID() string {
	if c.SystemID == "" {
		return UnknownSystemID
	}

	return c.SystemID
}

func (c *RunnerConfig) GetUnhealthyRequestsLimit() int {
	if c.UnhealthyRequestsLimit < 1 {
		return DefaultUnhealthyRequestsLimit
	}

	return c.UnhealthyRequestsLimit
}

func (c *RunnerConfig) GetJobStatusFinalUpdateRetryLimit() int {
	if c.JobStatusFinalUpdateRetryLimit < 1 {
		return DefaultFinalUpdateRetryLimit
	}

	return c.JobStatusFinalUpdateRetryLimit
}

func (c *RunnerConfig) GetUnhealthyInterval() time.Duration {
	if c.UnhealthyInterval == nil {
		return DefaultUnhealthyInterval
	}

	return *c.UnhealthyInterval
}

func (c *RunnerConfig) GetRequestConcurrency() int {
	return max(1, c.RequestConcurrency)
}

func (c *RunnerConfig) GetStrictCheckInterval() bool {
	if c.StrictCheckInterval == nil {
		return false
	}

	return *c.StrictCheckInterval
}

func (c *RunnerConfig) GetVariables() spec.Variables {
	variables := spec.Variables{
		{Key: "CI_RUNNER_SHORT_TOKEN", Value: c.ShortDescription(), Public: true, Internal: true, File: false},
	}

	for _, environment := range c.Environment {
		if variable, err := parseVariable(environment); err == nil {
			variable.Internal = true
			variables = append(variables, variable)
		}
	}

	return variables
}

func (c *RunnerConfig) IsProxyExec() bool {
	if c.ProxyExec != nil {
		return *c.ProxyExec
	}

	return false
}

func (c *RunnerConfig) IsGitPackfileURIsEnabled() bool {
	if c.UseGitPackfileURIs != nil {
		return *c.UseGitPackfileURIs
	}

	return false
}

func (c *RunnerConfig) Log() *logrus.Entry {
	logger := c.Logger
	if logger == nil {
		logger = logrus.StandardLogger()
	}

	entry := logger.WithFields(logrus.Fields{})

	if c.ShortDescription() != "" {
		entry = entry.WithField("runner", c.ShortDescription())
	}
	if c.Name != "" {
		entry = entry.WithField("runner_name", c.Name)
	}

	return entry
}

// DeepCopy attempts to make a deep clone of the object
func (c *RunnerConfig) DeepCopy() (*RunnerConfig, error) {
	var r RunnerConfig

	bytes, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("serialization of runner config failed: %w", err)
	}

	err = json.Unmarshal(bytes, &r)
	if err != nil {
		return nil, fmt.Errorf("deserialization of runner config failed: %w", err)
	}

	r.SystemID = c.SystemID
	r.ConfigLoadedAt = c.ConfigLoadedAt
	r.ConfigDir = c.ConfigDir
	r.GlobalMachineConfig = c.GlobalMachineConfig

	if r.Monitoring != nil {
		err = r.Monitoring.Compile()
		if err != nil {
			return nil, fmt.Errorf("compiling monitoring sections: %w", err)
		}
	}

	return &r, err
}

// mask masks all sensitive fields on a Runner.
// This should only run against a deep copy of a RunnerConfig.
func (r *RunnerConfig) mask() {
	if r == nil {
		return
	}

	maskField(&r.Token)
	if k8s := r.Kubernetes; k8s != nil {
		maskField(&k8s.BearerToken)
	}
	if cache := r.Cache; cache != nil {
		if s3 := cache.S3; s3 != nil {
			maskField(&s3.AccessKey)
			maskField(&s3.SecretKey)
			maskField(&s3.SessionToken)
		}
		if gcs := cache.GCS; gcs != nil {
			maskField(&gcs.PrivateKey)
		}
		if azure := cache.Azure; azure != nil {
			maskField(&azure.AccountKey)
		}
	}
}

func NewConfigWithSaver(s ConfigSaver) *Config {
	c := NewConfig()
	c.ConfigSaver = s

	return c
}

func NewConfig() *Config {
	return &Config{
		Concurrent: 1,
		SessionServer: SessionServer{
			SessionTimeout: int(DefaultSessionTimeout.Seconds()),
		},
	}
}

// DeepCopy returns a deep clone of the config struct.
func (c *Config) DeepCopy() (*Config, error) {
	var d Config
	b, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("serialize config: %w", err)
	}
	if err = json.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("deserialize config: %w", err)
	}
	return &d, nil
}

// Masked returns a copy of the config struct with sensitive fields masked.
func (c *Config) Masked() (*Config, error) {
	m, err := c.DeepCopy()
	if err != nil {
		return nil, fmt.Errorf("deep copy config: %w", err)
	}

	for _, r := range m.Runners {
		r.mask()
	}
	return m, nil
}

func (c *Config) StatConfig(configFile string) error {
	_, err := os.Stat(configFile)
	if err != nil {
		return err
	}
	return nil
}

type runnerMeta struct {
	hasLimit       bool
	hasConcurrency bool
}

func parseRunnerMeta(data []byte) []runnerMeta {
	var shadow struct {
		Runners []struct {
			Limit       *int `toml:"limit"`
			Concurrency *int `toml:"concurrency"`
		} `toml:"runners"`
	}
	if _, err := toml.Decode(string(data), &shadow); err != nil {
		return nil
	}

	runnerMetas := make([]runnerMeta, len(shadow.Runners))
	for i, r := range shadow.Runners {
		runnerMetas[i] = runnerMeta{hasLimit: r.Limit != nil, hasConcurrency: r.Concurrency != nil}
	}
	return runnerMetas
}

func (c *Config) applyGlobalConcurrencyAlias(meta toml.MetaData) {
	if meta.IsDefined("concurrent") && meta.IsDefined("concurrency") {
		logrus.Warning("Both 'concurrent' and 'concurrency' are defined in config.toml; 'concurrent' takes precedence")
	} else if !meta.IsDefined("concurrent") && meta.IsDefined("concurrency") {
		c.Concurrent = c.Concurrency
	}
	c.Concurrency = 0
}

func (c *Config) loadRunners(runnerMetas []runnerMeta) error {
	if len(runnerMetas) != len(c.Runners) {
		runnerMetas = nil
	}

	for i, r := range c.Runners {
		var hasLimit, hasConcurrency bool
		if i < len(runnerMetas) {
			hasLimit = runnerMetas[i].hasLimit
			hasConcurrency = runnerMetas[i].hasConcurrency
		}
		if err := r.loadConfig(c, hasLimit, hasConcurrency); err != nil {
			return fmt.Errorf("loading configuration for %s runner: %w", r.Name, err)
		}
	}
	return nil
}

func (c *Config) LoadConfig(configFile string) error {
	info, err := os.Stat(configFile)

	// permission denied is soft error
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}

	data, err := os.ReadFile(configFile)
	if err != nil {
		return fmt.Errorf("reading configuration file: %w", err)
	}

	var meta toml.MetaData
	if meta, err = toml.Decode(string(data), c); err != nil {
		return fmt.Errorf("decoding configuration file: %w", err)
	}

	c.applyGlobalConcurrencyAlias(meta)

	// Fall back to the SENTRY_DSN environment variable when sentry_dsn is not
	// set in the config file. The config file value takes precedence.
	if c.SentryDSN == nil {
		if dsn, ok := os.LookupEnv("SENTRY_DSN"); ok {
			c.SentryDSN = &dsn
		}
	}

	if err := c.loadRunners(parseRunnerMeta(data)); err != nil {
		return err
	}

	// config built-in validation is blocking when doesn't pass
	err = c.Validate()
	if err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}

	c.ModTime = info.ModTime()

	if c.ConnectionMaxAge == nil {
		defaultValue := DefaultConnectionMaxAge
		c.ConnectionMaxAge = &defaultValue
	}

	c.Loaded = true

	return nil
}

func (c *RunnerConfig) applyConcurrencyAlias(hasLimit, hasConcurrency bool) {
	limitSet := hasLimit || c.Limit > 0
	concurrencySet := hasConcurrency || c.Concurrency > 0

	if limitSet && concurrencySet {
		c.Log().Warning("Both 'limit' and 'concurrency' are defined for runner; 'limit' takes precedence")
	} else if !limitSet && concurrencySet {
		c.Limit = c.Concurrency
	}
	c.Concurrency = 0
}

// WarnOnDeprecatedStepRunnerImage also serves commands that get their runner
// settings from flags or environment variables instead of a configuration file.
func (c *RunnerConfig) WarnOnDeprecatedStepRunnerImage() {
	if c.StepRunnerImage != "" {
		c.Log().Warning("The step_runner_image setting is deprecated and has no effect. Remove it from your runner configuration.")
	}
}

func (c *RunnerConfig) loadConfig(globalCfg *Config, hasLimit, hasConcurrency bool) error {
	// Expand environment variables in credentials
	c.Token = os.ExpandEnv(c.Token)
	c.URL = os.ExpandEnv(c.URL)
	if err := c.expandEndpointURLs(); err != nil {
		return err
	}

	c.applyConcurrencyAlias(hasLimit, hasConcurrency)
	c.WarnOnDeprecatedStepRunnerImage()

	if c.Machine != nil {
		err := c.Machine.CompilePeriods()
		if err != nil {
			return fmt.Errorf("compiling docker machine autoscaling periods: %w", err)
		}
		c.Machine.logDeprecationWarning()
	}

	if c.Monitoring != nil {
		err := c.Monitoring.Compile()
		if err != nil {
			return fmt.Errorf("compiling monitoring sections: %w", err)
		}
	}

	c.RunnerSettings.ComputeLabels(globalCfg.Labels)

	return nil
}

func (c *RunnerConfig) expandEndpointURLs() error {
	if c.APIURL != "" {
		c.APIURL = os.ExpandEnv(c.APIURL)
		if c.APIURL == "" {
			c.Log().Warning("api_url expanded to an empty string; falling back to url for API requests")
		}
	}
	if c.JobRouterURL != "" {
		c.JobRouterURL = os.ExpandEnv(c.JobRouterURL)
		if c.JobRouterURL == "" {
			c.Log().Warning("job_router_url expanded to an empty string; using the Job Router URL GitLab advertises")
		} else {
			if err := validateJobRouterURL(c.JobRouterURL); err != nil {
				return fmt.Errorf("job_router_url: %w", err)
			}
			c.Log().WithField("job_router_url", c.JobRouterURL).
				Info("job_router_url is set; connecting to it instead of the Job Router address GitLab advertises")
		}
	}

	return nil
}

func (c *Config) SaveConfig(configFile string) error {
	var newConfig bytes.Buffer
	newBuffer := bufio.NewWriter(&newConfig)

	if err := toml.NewEncoder(newBuffer).Encode(c); err != nil {
		logrus.Fatalf("Error encoding TOML: %s", err)
		return err
	}

	if err := newBuffer.Flush(); err != nil {
		return err
	}

	if c.ConfigSaver == nil {
		c.ConfigSaver = new(defaultConfigSaver)
	}

	if err := c.ConfigSaver.Save(configFile, newConfig.Bytes()); err != nil {
		return err
	}

	c.ModTime = time.Now()
	c.Loaded = true

	return nil
}

func (c *Config) GetCheckInterval() time.Duration {
	if c.CheckInterval > 0 {
		return time.Duration(c.CheckInterval) * time.Second
	}
	return CheckInterval
}

func (c *Config) GetShutdownTimeout() time.Duration {
	if c.ShutdownTimeout > 0 {
		return time.Duration(c.ShutdownTimeout) * time.Second
	}

	return DefaultShutdownTimeout
}

// maskField masks the content of a string field
// if it is not empty.
func maskField(field *string) {
	if field != nil && *field != "" {
		*field = mask
	}
}

func (c *Config) RunnerByName(name string) (*RunnerConfig, error) {
	for _, runner := range c.Runners {
		if runner.Name == name {
			return runner, nil
		}
	}

	return nil, fmt.Errorf("could not find a runner with the name '%s'", name)
}

func (c *Config) RunnerByToken(token string) (*RunnerConfig, error) {
	for _, runner := range c.Runners {
		if runner.Token == token {
			return runner, nil
		}
	}

	return nil, fmt.Errorf("could not find a runner with the token '%s'", helpers.ShortenToken(token))
}

func (c *Config) RunnerByURLAndID(url string, id int64) (*RunnerConfig, error) {
	for _, runner := range c.Runners {
		if runner.URL == url && runner.ID == id {
			return runner, nil
		}
	}

	return nil, fmt.Errorf("could not find a runner with the URL %q and ID %d", url, id)
}

func (c *Config) RunnerByNameAndToken(name string, token string) (*RunnerConfig, error) {
	for _, runner := range c.Runners {
		if runner.Name == name && runner.Token == token {
			return runner, nil
		}
	}

	return nil, fmt.Errorf("could not find a runner with the Name '%s' and Token '%s'", name, helpers.ShortenToken(token))
}

func (c *Config) Validate() error {
	for vn, v := range map[string]func() error{
		"global labels":      c.validateLabels,
		"log field settings": c.validateLogFieldSettings,
		"machine settings":   c.Machine.validate,
	} {
		err := v()
		if err != nil {
			return fmt.Errorf("validating %s: %w", vn, err)
		}
	}

	for _, r := range c.Runners {
		err := r.Validate()
		if err != nil {
			return fmt.Errorf("validating runner %s: %w", r.Name, err)
		}
	}

	return nil
}

func (c *Config) validateLabels() error {
	return c.Labels.validatePatterns()
}

// ResolvedLogFieldMapping returns the log field schema version and dual emit
// target, defaulting both to 0 when unset.
func (c *Config) ResolvedLogFieldMapping() (schemaVersion, dualEmitTarget int) {
	if c.LogFieldSchemaVersion != nil {
		schemaVersion = *c.LogFieldSchemaVersion
	}
	if c.LogFieldDualEmitTarget != nil {
		dualEmitTarget = *c.LogFieldDualEmitTarget
	}

	return schemaVersion, dualEmitTarget
}

func (c *Config) validateLogFieldSettings() error {
	schemaVersion, dualEmitTarget := c.ResolvedLogFieldMapping()

	if schemaVersion < 0 {
		return fmt.Errorf("log_field_schema_version must be >= 0, got %d", schemaVersion)
	}
	if dualEmitTarget < 0 {
		return fmt.Errorf("log_field_dual_emit_target must be >= 0, got %d", dualEmitTarget)
	}
	if dualEmitTarget > 0 && dualEmitTarget <= schemaVersion {
		return fmt.Errorf(
			"log_field_dual_emit_target (%d) must be strictly greater than log_field_schema_version (%d)",
			dualEmitTarget, schemaVersion,
		)
	}
	return nil
}

func (c *RunnerConfig) Validate() error {
	for vn, v := range map[string]func() error{
		"labels":                            c.validateLabels,
		"computed labels":                   c.validateComputedLabels,
		"slot cgroups":                      c.validateSlotCgroups,
		"machine options with name":         c.validateMachineOptionsWithName,
		"machine warm-up":                   c.validateMachineWarmup,
		"machine creation breaker":          c.validateMachineCreationBreaker,
		"allowed_docker_credential_helpers": c.validateAllowedDockerCredentialHelpers,
		"runtime_environment_ttl":           c.validateRuntimeEnvironmentTTL,
		"docker memory":                     c.validateDockerMemory,
	} {
		err := v()
		if err != nil {
			return fmt.Errorf("validating %s: %w", vn, err)
		}
	}

	return nil
}

func (c *RunnerConfig) validateLabels() error {
	return c.Labels.validatePatterns()
}

func (c *RunnerConfig) validateDockerMemory() error {
	if c.Docker == nil {
		return nil
	}

	return c.Docker.ValidateMemory()
}

func (c *RunnerConfig) validateAllowedDockerCredentialHelpers() error {
	return dockerauth.ValidateAllowedHelpers(c.AllowedDockerCredentialHelpers)
}

func (c *RunnerConfig) validateComputedLabels() error {
	return c.labels.validateCount()
}

func (c *RunnerConfig) validateSlotCgroups() error {
	if !c.UseSlotCgroups {
		return nil
	}

	// Validate main slot cgroup template
	template := c.SlotCgroupTemplate
	if template == "" {
		template = DefaultSlotCgroupTemplate
	}
	validateSlotCgroupTemplate(template, "slot_cgroup_template")

	// Validate service slot cgroup template if configured
	if c.Docker != nil && c.Docker.ServiceSlotCgroupTemplate != "" {
		validateSlotCgroupTemplate(c.Docker.ServiceSlotCgroupTemplate, "service_slot_cgroup_template")
	}

	return nil
}

func (c *RunnerConfig) validateMachineWarmup() error {
	if c.Machine == nil {
		return nil
	}
	idle := c.Machine.WarmupIdleFraction
	if math.IsNaN(idle) || idle < 0 || idle > 1 {
		return fmt.Errorf("WarmupIdleFraction %v must be between 0 and 1", idle)
	}
	// 0 is "unset" for the ready fraction (omitzero), so it cannot mean "any machine".
	ready := c.Machine.WarmupReadyFraction
	if math.IsNaN(ready) || ready < 0 || ready > 1 {
		return fmt.Errorf("WarmupReadyFraction %v must be between 0 (unset) and 1", ready)
	}
	return nil
}

func (c *RunnerConfig) validateMachineCreationBreaker() error {
	if c.Machine == nil || !c.Machine.CreationBreakerEnabled() {
		return nil
	}
	cb := c.Machine.CreationBreaker
	if cb.GetSettle() >= cb.GetWindow() {
		return fmt.Errorf("settle %v must be shorter than window %v", cb.GetSettle(), cb.GetWindow())
	}
	return nil
}

func (c *RunnerConfig) validateMachineOptionsWithName() error {
	if c.Machine == nil {
		return nil
	}

	for _, opt := range c.Machine.MachineOptionsWithName {
		if !strings.Contains(opt, "%s") {
			return fmt.Errorf("machine option with name %q must contain %%s placeholder", opt)
		}
	}
	return nil
}

const DefaultSlotCgroupTemplate = "gitlab-runner/slot-${slot}"

// GetSlot extracts the slot number from ExecutorData if available, otherwise returns -1
func GetSlot(data ExecutorData) int {
	if s, ok := data.(interface{ AcquisitionSlot() int }); ok {
		return s.AcquisitionSlot()
	}
	logrus.WithField("data_type", fmt.Sprintf("%T", data)).
		Debug("ExecutorData does not implement AcquisitionSlot() interface")
	return -1
}

// GetSlotCgroupPath returns the cgroup path for the given slot and ExecutorData
func (c *RunnerConfig) GetSlotCgroupPath(data ExecutorData) string {
	if !c.UseSlotCgroups {
		return ""
	}

	slot := GetSlot(data)
	if slot < 0 {
		return ""
	}

	template := c.SlotCgroupTemplate
	if template == "" {
		template = DefaultSlotCgroupTemplate
	}

	return expandSlotTemplate(template, slot)
}

// GetServiceSlotCgroupPath returns the cgroup path for service containers
func (c *RunnerConfig) GetServiceSlotCgroupPath(data ExecutorData) string {
	if !c.UseSlotCgroups {
		return ""
	}

	slot := GetSlot(data)
	if slot < 0 {
		return ""
	}

	var template string
	if c.Docker != nil && c.Docker.ServiceSlotCgroupTemplate != "" {
		template = c.Docker.ServiceSlotCgroupTemplate
	} else {
		template = c.SlotCgroupTemplate
		if template == "" {
			template = DefaultSlotCgroupTemplate
		}
	}

	return expandSlotTemplate(template, slot)
}

// validateSlotCgroupTemplate checks if the template contains the ${slot} placeholder and logs a warning if not
func validateSlotCgroupTemplate(template string, configName string) {
	if !strings.Contains(template, "${slot}") && !strings.Contains(template, "$slot") {
		logrus.WithFields(logrus.Fields{
			"template":    template,
			"config_name": configName,
		}).Warning("Slot cgroup template does not contain ${slot} placeholder. " +
			"All jobs will use the same cgroup, defeating the purpose of slot-based isolation. " +
			"Consider using a template like 'gitlab-runner/slot-${slot}'")
	}
}

// expandSlotTemplate replaces ${slot} placeholder with actual slot number using os.Expand
func expandSlotTemplate(template string, slot int) string {
	slotStr := strconv.Itoa(slot)
	return os.Expand(template, func(name string) string {
		if name == "slot" {
			return slotStr
		}
		return ""
	})
}

func parseVariable(text string) (variable spec.Variable, err error) {
	keyValue := strings.SplitN(text, "=", 2)
	if len(keyValue) != 2 {
		err = errors.New("missing =")
		return
	}
	variable = spec.Variable{
		Key:   keyValue[0],
		Value: keyValue[1],
	}
	return
}

// wildcardURL checks if the URL is a wildcard URL
func wildcardURL(url string) bool {
	switch url {
	case "", "*":
		return true
	default:
		return false
	}
}
