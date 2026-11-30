package featureflags

import (
	"os"
	"strconv"

	"github.com/sirupsen/logrus"
)

const (
	NetworkPerBuild                      string = "FF_NETWORK_PER_BUILD"
	UseLegacyKubernetesExecutionStrategy string = "FF_USE_LEGACY_KUBERNETES_EXECUTION_STRATEGY"
	UseDirectDownload                    string = "FF_USE_DIRECT_DOWNLOAD"
	UseFastzip                           string = "FF_USE_FASTZIP"
	DisableUmaskForDockerExecutor        string = "FF_DISABLE_UMASK_FOR_DOCKER_EXECUTOR"
	EnableBashExitCodeCheck              string = "FF_ENABLE_BASH_EXIT_CODE_CHECK"
	UseWindowsLegacyProcessStrategy      string = "FF_USE_WINDOWS_LEGACY_PROCESS_STRATEGY"
	UseLegacyBashEval                    string = "FF_USE_LEGACY_BASH_EVAL"
	UsePowershellPathResolver            string = "FF_USE_POWERSHELL_PATH_RESOLVER"
	UseDynamicTraceForceSendInterval     string = "FF_USE_DYNAMIC_TRACE_FORCE_SEND_INTERVAL"
	ScriptSections                       string = "FF_SCRIPT_SECTIONS"
	CollapseBuildSections                string = "FF_COLLAPSE_BUILD_SECTIONS"
	EnableJobCleanup                     string = "FF_ENABLE_JOB_CLEANUP"
	KubernetesHonorEntrypoint            string = "FF_KUBERNETES_HONOR_ENTRYPOINT"
	PosixlyCorrectEscapes                string = "FF_POSIXLY_CORRECT_ESCAPES"
	ResolveFullTLSChain                  string = "FF_RESOLVE_FULL_TLS_CHAIN"
	DisablePowershellStdin               string = "FF_DISABLE_POWERSHELL_STDIN"
	UsePodActiveDeadlineSeconds          string = "FF_USE_POD_ACTIVE_DEADLINE_SECONDS"
	UseAdvancedPodSpecConfiguration      string = "FF_USE_ADVANCED_POD_SPEC_CONFIGURATION"
	EnableSecretResolvingFailsIfMissing  string = "FF_SECRET_RESOLVING_FAILS_IF_MISSING"
	PrintPodEvents                       string = "FF_PRINT_POD_EVENTS"
	UseGitBundleURIs                     string = "FF_USE_GIT_BUNDLE_URIS"
	UseGitNativeClone                    string = "FF_USE_GIT_NATIVE_CLONE"
	UseDumbInitWithKubernetesExecutor    string = "FF_USE_DUMB_INIT_WITH_KUBERNETES_EXECUTOR"
	UseInitWithDockerExecutor            string = "FF_USE_INIT_WITH_DOCKER_EXECUTOR"
	LogImagesConfiguredForJob            string = "FF_LOG_IMAGES_CONFIGURED_FOR_JOB"
	UseDockerAutoscalerDialStdio         string = "FF_USE_DOCKER_AUTOSCALER_DIAL_STDIO"
	CleanUpFailedCacheExtract            string = "FF_CLEAN_UP_FAILED_CACHE_EXTRACT"
	UseWindowsJobObject                  string = "FF_USE_WINDOWS_JOB_OBJECT"
	UseTimestamps                        string = "FF_TIMESTAMPS"
	DisableAutomaticTokenRotation        string = "FF_DISABLE_AUTOMATIC_TOKEN_ROTATION"
	UseLegacyGCSCacheAdapter             string = "FF_USE_LEGACY_GCS_CACHE_ADAPTER"
	DisableUmaskForKubernetesExecutor    string = "FF_DISABLE_UMASK_FOR_KUBERNETES_EXECUTOR"
	UseLegacyS3CacheAdapter              string = "FF_USE_LEGACY_S3_CACHE_ADAPTER"
	GitURLsWithoutTokens                 string = "FF_GIT_URLS_WITHOUT_TOKENS"
	WaitForPodReachable                  string = "FF_WAIT_FOR_POD_TO_BE_REACHABLE"
	MaskAllDefaultTokens                 string = "FF_MASK_ALL_DEFAULT_TOKENS"
	ExportHighCardinalityMetrics         string = "FF_EXPORT_HIGH_CARDINALITY_METRICS"
	UseFleetingAcquireHeartbeats         string = "FF_USE_FLEETING_ACQUIRE_HEARTBEATS"
	UseExponentialBackoffStageRetry      string = "FF_USE_EXPONENTIAL_BACKOFF_STAGE_RETRY"
	UseAdaptiveRequestConcurrency        string = "FF_USE_ADAPTIVE_REQUEST_CONCURRENCY"
	UseGitalyCorrelationId               string = "FF_USE_GITALY_CORRELATION_ID"
	UseGitProactiveAuth                  string = "FF_USE_GIT_PROACTIVE_AUTH"
	HashCacheKeys                        string = "FF_HASH_CACHE_KEYS"
	EnableJobInputsInterpolation         string = "FF_ENABLE_JOB_INPUTS_INTERPOLATION"
	UseJobRouter                         string = "FF_USE_JOB_ROUTER"
	UseScriptToStepMigration             string = "FF_SCRIPT_TO_STEP_MIGRATION"
	UseParallelCacheTransfer             string = "FF_USE_PARALLEL_CACHE_TRANSFER"
	UseParallelArtifactTransfer          string = "FF_USE_PARALLEL_ARTIFACT_TRANSFER"
	UseConcrete                          string = "FF_CONCRETE"
	SuspendableEnvironments              string = "FF_SUSPENDABLE_ENVIRONMENTS"
	UseNativeContainerStop               string = "FF_USE_NATIVE_CONTAINER_STOP"
	MachineOptionsExpandEnv              string = "FF_MACHINE_OPTIONS_EXPAND_ENV"
	DockerMachineJSONOutput              string = "FF_DOCKER_MACHINE_JSON_OUTPUT"
	KubernetesHealthCheckInspectImages   string = "FF_KUBERNETES_HEALTH_CHECK_INSPECT_IMAGES"
	KubernetesAnchorOverwriteAllowed     string = "FF_KUBERNETES_ANCHOR_OVERWRITE_ALLOWED"
	UseFastzipStableFileOrder            string = "FF_USE_FASTZIP_STABLE_FILE_ORDER"
)

type FeatureFlag struct {
	Name            string
	DefaultValue    bool
	Deprecated      bool
	ToBeRemovedWith string
	Description     string
}

// REMEMBER to update the documentation after adding or removing a feature flag
//
// Please use `make update_feature_flags_docs` to make the update automatic and
// properly formatted. It will replace the existing table with the new one, computed
// basing on the values below
var flags = []FeatureFlag{
	{
		Name:         "FF_TEST_FEATURE",
		DefaultValue: false,
		Deprecated:   true,
		Description:  "FF_TEST_FEATURE is a feature flag that is used to test the feature flag functionality in tests.",
	},
	{
		Name:            NetworkPerBuild,
		DefaultValue:    false,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "Enables creation of a Docker [network per build](../executors/docker.md#network-configurations) " +
			"with the `docker` executor. Use the " +
			"`CI_BUILD_NETWORK_NAME` variable to get the network name.",
	},
	{
		Name:            UseLegacyKubernetesExecutionStrategy,
		DefaultValue:    false,
		Deprecated:      true,
		ToBeRemovedWith: "19.10",
		Description: "When set to `false`, disables execution of remote Kubernetes commands through `exec` in " +
			"favor of `attach` to solve problems like " +
			"[issue 4119](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/4119). " +
			"This feature flag requires the service account to have specific permissions. " +
			"For more information, see [configure runner API permissions](../executors/kubernetes/_index.md#configure-runner-api-permissions). " +
			"Deprecated: The legacy `exec` execution strategy and this flag are removed in GitLab Runner 19.10, " +
			"after which the `attach` strategy is always used. " +
			"See [job execution](../executors/kubernetes/_index.md#job-execution).",
	},
	{
		Name:            UseDirectDownload,
		DefaultValue:    true,
		Deprecated:      true,
		ToBeRemovedWith: "19.9",
		Description: "When set to `true`, runner sends `direct_download=true` and `download_mode=direct` on the first artifact download attempt. " +
			"This action asks GitLab to redirect artifact downloads to object storage, such as AWS S3, instead of proxying the artifact bytes through GitLab. " +
			"GitLab honors direct mode only when the administrator allows it. Otherwise, GitLab uses the configured `proxy_download` mode. " +
			"On retries, runner omits both parameters and uses the configured download mode. " +
			"If a network error causes a retry, GitLab can proxy the retry when `proxy_download` is enabled. " +
			"HTTP `401` and `403` responses are not retried. " +
			"Direct downloads might fail if runner cannot validate the Object Storage TLS certificate. " +
			"See [allow client override for proxy download](https://docs.gitlab.com/administration/object_storage/#allow-client-override-for-proxy-download) " +
			"and [self-signed certificates or custom Certification Authorities](tls-self-signed.md). " +
			"Deprecated. Use [`direct_download`](advanced-configuration.md#the-runnersartifact-section) in `[runners.artifact]` " +
			"or the `ARTIFACT_DIRECT_DOWNLOAD` CI/CD variable instead. " +
			"This flag was deprecated in GitLab Runner 19.6 and is planned for removal in GitLab Runner 19.9.",
	},
	{
		Name:            UseFastzip,
		DefaultValue:    true,
		Deprecated:      true,
		ToBeRemovedWith: "19.9",
		Description: "Fastzip is a performant archiver for cache/artifact archiving and extraction. " +
			"Enabled by default. Set to `false` to use the legacy zip implementation. " +
			"Deprecated: The legacy zip implementation and this flag are removed in GitLab Runner 19.9, " +
			"after which fastzip is always used.",
	},
	{
		Name:            DisableUmaskForDockerExecutor,
		DefaultValue:    false,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "When enabled, removes the usage of `umask 0000` call for jobs executed with `docker` executor. " +
			"Instead, the runner discovers the UID and GID of the user configured for the build container image. " +
			"The runner then changes the ownership of the build directory and its files by running the `chmod` " +
			"command in the predefined container (after updating sources, restoring cache and downloading artifacts). " +
			"When the build directory is on a mounted volume (potentially shared), only the ownership of the checkout " +
			"and temporary files is changed. The POSIX utility `id` must be installed and operational in the build " +
			"image. The runner runs `id` with the `-u` and `-g` options to retrieve the UID and GID.",
	},
	{
		Name:            EnableBashExitCodeCheck,
		DefaultValue:    false,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "If enabled, bash scripts don't rely solely on `set -e`, but check for a non-zero exit code " +
			"after each script command is executed.",
	},
	{
		Name:            UseWindowsLegacyProcessStrategy,
		DefaultValue:    false,
		Deprecated:      true,
		ToBeRemovedWith: "19.8",
		Description: "In GitLab Runner 16.10 and later, the default is `false`. In GitLab Runner 16.9 and earlier, the default is `true`. " +
			"When disabled, processes that Runner creates on Windows (shell and custom executor) will be " +
			"created with additional setup that should improve process termination. When set to `true`, legacy " +
			"process setup is used. To successfully and gracefully drain a Windows Runner, this feature flag should " +
			"be set to `false`. " +
			"Deprecated: The legacy process setup and this flag are removed in GitLab Runner 19.8, " +
			"after which the current process setup is always used.",
	},
	{
		Name:            UseLegacyBashEval,
		DefaultValue:    false,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "When set to `true`, the Bash `eval` call uses the legacy pipeline invocation form. " +
			"The default (`false`) wraps `eval` in a trapped subshell to prevent the script-body leaks on " +
			"cancellation in Bash versions before 4.4 and Bash 5.3 and later. For more information, see " +
			"[issue 39005](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39005). " +
			"Use this flag if the default behavior causes issues.",
	},
	{
		Name:            UsePowershellPathResolver,
		DefaultValue:    false,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "When enabled, PowerShell resolves pathnames rather than Runner using OS-specific filepath " +
			"functions that are specific to where Runner is hosted.",
	},
	{
		Name:            UseDynamicTraceForceSendInterval,
		DefaultValue:    false,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "When enabled, the trace force send interval for logs is dynamically adjusted based on the " +
			"trace update interval.",
	},
	{
		Name:            ScriptSections,
		DefaultValue:    false,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "When enabled, multi-line script commands appear as collapsible sections in the job log, " +
			"while single-line commands are printed directly with a `$` prefix. This is a known issue. " +
			"For more information, see [issue 39294](https://gitlab.com/gitlab-org/gitlab-runner/-/work_items/39294).",
	},
	{
		Name:         CollapseBuildSections,
		DefaultValue: false,
		Description: "When enabled, GitLab Runner collapses its own setup and cleanup sections in job logs by default. " +
			"The `step_script`, `after_script`, `step_*`, and `concrete` sections stay expanded. " +
			"With `FF_CONCRETE` enabled, the sections inside the `concrete` section are not collapsed. " +
			"Failed setup and cleanup sections also stay collapsed.",
	},
	{
		Name:            EnableJobCleanup,
		DefaultValue:    false,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "When enabled, the project directory will be cleaned up at the end of the build. " +
			"If `GIT_CLONE` is used, the whole project directory will be deleted. If `GIT_FETCH` is used, " +
			"a series of Git `clean` commands will be issued.",
	},
	{
		Name:            KubernetesHonorEntrypoint,
		DefaultValue:    false,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "When enabled, the Docker entrypoint of an image will be honored if " +
			"`FF_USE_LEGACY_KUBERNETES_EXECUTION_STRATEGY` is not set to true. " +
			"This feature flag requires the service account to have specific permissions. " +
			"For more information, see [configure runner API permissions](../executors/kubernetes/_index.md#configure-runner-api-permissions).",
	},
	{
		Name:            PosixlyCorrectEscapes,
		DefaultValue:    false,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "When enabled, [POSIX shell escapes](https://pubs.opengroup.org/onlinepubs/9699919799/utilities/V3_chap02.html#tag_18_02) " +
			"are used rather than [`bash`-style ANSI-C quoting](https://www.gnu.org/software/bash/manual/html_node/Quoting.html). " +
			"This should be enabled if the job environment uses a POSIX-compliant shell.",
	},
	{
		Name:            ResolveFullTLSChain,
		DefaultValue:    false,
		Deprecated:      true,
		ToBeRemovedWith: "20.0",
		Description: "In GitLab Runner 16.4 and later, the default is `false`. In GitLab Runner 16.3 and earlier, the default is `true`. " +
			"When enabled, the runner resolves a full TLS " +
			"chain all the way down to a self-signed root certificate " +
			"for `CI_SERVER_TLS_CA_FILE`. This was previously " +
			"[required to make Git HTTPS clones work](tls-self-signed.md#git-cloning) " +
			"for a Git client built with libcurl prior to v7.68.0 and OpenSSL. " +
			"However, the process to resolve certificates might fail on " +
			"some operating systems, such as macOS, that reject root certificates " +
			"signed with older signature algorithms. " +
			"If certificate resolution fails, you might need to disable this feature. " +
			"This feature flag can only be disabled in the " +
			"[`[runners.feature_flags]` configuration](#enable-feature-flag-in-runner-configuration). " +
			"Deprecated: Full TLS chain resolution and this flag will be removed in GitLab Runner 20.0. " +
			"Clients that need the resolved chain must supply it through `CI_SERVER_TLS_CA_FILE` directly.",
	},
	{
		Name:         DisablePowershellStdin,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, PowerShell scripts for shell and custom executors are passed by " +
			"file, rather than passed and executed via stdin. This is required for jobs' " +
			"`allow_failure:exit_codes` keywords to work correctly.",
	},
	{
		Name:            UsePodActiveDeadlineSeconds,
		DefaultValue:    true,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "When enabled, the [pod `activeDeadlineSeconds`]" +
			"(https://kubernetes.io/docs/reference/kubernetes-api/workload-resources/pod-v1/#lifecycle)" +
			" is set to the CI/CD job timeout. This flag affects the " +
			"[pod's lifecycle](../executors/kubernetes/_index.md#pod-lifecycle).",
	},
	{
		Name:            UseAdvancedPodSpecConfiguration,
		DefaultValue:    false,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "When enabled, the user can set an entire whole pod specification in the `config.toml` file. " +
			"For more information, see [Overwrite generated pod specifications (Experiment)]" +
			"(../executors/kubernetes/_index.md#overwrite-generated-pod-specifications).",
	},
	{
		Name:         EnableSecretResolvingFailsIfMissing,
		DefaultValue: true,
		Deprecated:   false,
		Description:  "When enabled, secret resolving fails if the value cannot be found.",
	},
	{
		Name:         PrintPodEvents,
		DefaultValue: false,
		Deprecated:   false,
		Description:  "When enabled, all events associated with the build pod will be printed until it's started.",
	},
	{
		Name:         UseGitBundleURIs,
		DefaultValue: true,
		Deprecated:   false,
		Description: "When enabled, the Git `transfer.bundleURI` configuration option is set to `true`. This FF is enabled by default. " +
			"Set to `false` to disable Git bundle support.",
	},
	{
		Name:         UseGitNativeClone,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled and `GIT_STRATEGY=clone`, the `git-clone(1)` command is used instead of `git-init(1)` + `git-fetch(1)` to clone the project. " +
			"This requires Git version 2.49 and later, and falls back to `init` + `fetch` if not available.",
	},

	{
		Name:         UseDumbInitWithKubernetesExecutor,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, `dumb-init` is used to execute all the scripts. " +
			"This allows `dumb-init` to run as the first process in the helper and build container.",
	},
	{
		Name:         UseInitWithDockerExecutor,
		DefaultValue: false,
		Deprecated:   false,
		Description:  "When enabled, the Docker executor starts the service and build containers with the `--init` option, which runs `tini-init` as PID 1.",
	},
	{
		Name:         LogImagesConfiguredForJob,
		DefaultValue: false,
		Deprecated:   false,
		Description:  "When enabled, the runner logs names of the image and service images defined for each received job.",
	},
	{
		Name:         UseDockerAutoscalerDialStdio,
		DefaultValue: true,
		Deprecated:   false,
		Description: "When enabled (the default), `docker system stdio` is used to tunnel to the remote Docker daemon. When disabled, for SSH connections " +
			"a native SSH tunnel is used, and for WinRM connections a 'fleeting-proxy' helper binary is first deployed.",
	},
	{
		Name:         CleanUpFailedCacheExtract,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, commands are inserted into build scripts to detect a failed cache extraction " +
			"and clean up partial cache contents left behind.",
	},
	{
		Name:         UseWindowsJobObject,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, a job object is created for each process that the runner creates on Windows " +
			"with the shell and custom executors. To force-kill the processes, the runner closes " +
			"the job object. This should improve the termination of difficult-to-kill processes.",
	},
	{
		Name:         UseTimestamps,
		DefaultValue: true,
		Deprecated:   false,
		Description:  "When disabled timestamps are not added to the beginning of each log trace line.",
	},
	{
		Name:         DisableAutomaticTokenRotation,
		DefaultValue: false,
		Deprecated:   false,
		Description:  "When enabled, it restricts automatic token rotation and logs a warning when the token is about to expire.",
	},
	{
		Name:         UseLegacyGCSCacheAdapter,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, the legacy GCS Cache adapter is used. When disabled (default), a newer GCS Cache adapter is used which uses Google Cloud Storage's SDK " +
			"for authentication. This should resolve authentication problems in environments that the legacy adapter struggled with, such as workload identity " +
			"configurations in GKE.",
	},
	{
		Name:            DisableUmaskForKubernetesExecutor,
		DefaultValue:    false,
		Deprecated:      false,
		ToBeRemovedWith: "",
		Description: "When enabled, removes the `umask 0000` call for jobs executed with the Kubernetes " +
			"executor. Instead, the runner tries to discover the user ID (UID) and group ID (GID) of the user the build container runs as. " +
			"The runner also changes the ownership of the working directory and files by running the `chown` " +
			"command in the predefined container (after updating sources, restoring cache, and downloading artifacts).",
	},
	{
		Name:         UseLegacyS3CacheAdapter,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, the legacy S3 Cache adapter is used. When disabled (default), a newer S3 Cache adapter is used which uses Amazon's S3 SDK " +
			"for authentication. This should resolve authentication problems in environments that the legacy adapter struggled with, such as custom STS endpoints.",
	},
	{
		Name:         GitURLsWithoutTokens,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, GitLab Runner doesn't embed the job token anywhere during Git configuration or command " +
			"execution. Instead, it sets up a Git credential helper that uses the environment variable to obtain the job token. " +
			"This approach limits token storage and reduces the risk of token leaks.",
	},
	{
		Name:         WaitForPodReachable,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, the runner waits for the Pod status to be 'Running', and for the Pod to be ready with its certificates attached. " +
			"For more information, see [configure runner API permissions](../executors/kubernetes/_index.md#configure-runner-api-permissions).",
	},
	{
		Name:         MaskAllDefaultTokens,
		DefaultValue: true,
		Deprecated:   false,
		Description:  "When enabled, GitLab Runner automatically masks all default tokens patterns.",
	},
	{
		Name:         ExportHighCardinalityMetrics,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, the runner exports the metrics with high cardinality. Special care should be " +
			"taken when enabling this feature flag to avoid ingesting large amounts of data. For more information, see [Fleet scaling](../fleet_scaling/_index.md).",
	},
	{
		Name:         UseFleetingAcquireHeartbeats,
		DefaultValue: false,
		Deprecated:   false,
		Description:  "When enabled, fleeting instance connectivity is checked before a job is assigned to an instance.",
	},
	{
		Name:         UseExponentialBackoffStageRetry,
		DefaultValue: true,
		Deprecated:   false,
		Description: "When enabled, the retries for `GET_SOURCES_ATTEMPTS`, `ARTIFACT_DOWNLOAD_ATTEMPTS`, `RESTORE_CACHE_ATTEMPTS`, `EXECUTOR_JOB_SECTION_ATTEMPTS`, and `SECRETS_RETRIEVAL_ATTEMPTS` " +
			"use exponential backoff (5 sec - 5 min).",
	},
	{
		Name:         UseAdaptiveRequestConcurrency,
		DefaultValue: true,
		Deprecated:   false,
		Description: "When enabled, the `request_concurrency` setting becomes the maximum concurrency value, and the number of concurrent requests adjusts based on the " +
			"rate of successful job requests.",
	},
	{
		Name:         UseGitalyCorrelationId,
		DefaultValue: true,
		Deprecated:   false,
		Description: "When enabled, the `X-Gitaly-Correlation-ID` header is added to all Git HTTP requests. " +
			"When disabled, the Git operations execute without Gitaly Correlation ID headers.",
	},
	{
		Name:         UseGitProactiveAuth,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, the runner passes the `http.proactiveAuth=basic` Git configuration option to " +
			"`git clone` and `git fetch` commands. As a result, Git sends credentials proactively instead of " +
			"waiting for a `401` response. This behavior ensures the username is propagated to Gitaly for public projects.",
	},
	{
		Name:         HashCacheKeys,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When GitLab Runner creates or extracts caches, it hashes the cache keys (SHA256) before using them, both for local " +
			"and distributed caches (for example, S3). For more information, see [cache key handling](advanced-configuration.md#cache-key-handling).",
	},
	{
		Name:         EnableJobInputsInterpolation,
		DefaultValue: true,
		Deprecated:   false,
		Description:  "When enabled, job inputs are interpolated. For more information, see [&17833](https://gitlab.com/groups/gitlab-org/-/work_items/17833). All job input expressions in one job can render at most 8 MiB in total. A job that goes over this limit fails with an `output too large` error.",
	},
	{
		Name:         UseJobRouter,
		DefaultValue: false,
		Deprecated:   false,
		Description:  "Makes GitLab Runner fetch jobs by connecting to Job Router rather than GitLab directly.",
	},
	{
		Name:         UseScriptToStepMigration,
		DefaultValue: false,
		Deprecated:   false,
		Description:  "When enabled, user scripts are migrated to steps and executed with the step-runner.",
	},
	{
		Name:         UseParallelCacheTransfer,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, cache uploads and downloads use parallel object storage transfers: GoCloud writes use multipart with concurrent parts; downloads use concurrent HTTP Range or GoCloud range reads. " +
			"When disabled, uploads use a single concurrent part stream and downloads use one stream. Improves throughput on high-bandwidth links when enabled. " +
			"Tune with `CACHE_CONCURRENCY` and `CACHE_CHUNK_SIZE`.",
	},
	{
		Name:         UseParallelArtifactTransfer,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, artifact downloads that use `direct_download` and receive a redirect to object storage may use parallel HTTP Range GETs when the backend supports `206 Partial Content` with a `Content-Range` total. " +
			"When disabled, a single download stream is used. Chunk size and concurrency are fixed in the runner (not `CACHE_*` variables).",
	},
	{
		Name:         UseConcrete,
		DefaultValue: false,
		Deprecated:   false,
		Description:  "When enabled, traditional script execution is migrated to and executed with the step-runner.",
	},
	{
		Name:         SuspendableEnvironments,
		DefaultValue: false,
		Description:  "When enabled, you can suspend or resume job environments.",
	},
	{
		Name:         UseNativeContainerStop,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, the container engine's native shutdown mechanism is used to terminate " +
			"the build container on job cancellation. SIGTERM is delivered to PID 1 only. PID 1 must " +
			"gracefully and correctly terminate the rest of the process tree. Enable this flag only when" +
			"PID 1 is known to handle SIGTERM and propagate shutdown to its descendants (like an init " +
			"process that forwards signals or an application designed to coordinate its own teardown). " +
			"When disabled (the default), the runner applies its own graceful termination mechanism," +
			"which signals descendant processes directly. Direct signaling is necessary when the process" +
			"tree contains shells or other processes that do not propagate SIGTERM to their children.",
	},
	{
		Name:         MachineOptionsExpandEnv,
		DefaultValue: false,
		Description: "When enabled, `$VAR` and `${VAR}` references in `MachineOptions` and `MachineOptionsWithName` " +
			"of the `[runners.machine]` section are replaced with values from the runner's environment " +
			"when a machine is created. `${GITLAB_RUNNER_MACHINE_NAME}` is the name of the machine being " +
			"created, which replaces `MachineOptionsWithName`.",
	},
	{
		Name:         DockerMachineJSONOutput,
		DefaultValue: false,
		Description: "When enabled, `docker-machine create` runs with `--log-format=json` (requires Docker Machine " +
			"`0.16.2-gitlab.55` or later). The runner logs Docker Machine's fields as structured fields under " +
			"`docker_machine` and records creation timings for each phase in " +
			"`gitlab_runner_autoscaling_machine_creation_phase_duration_seconds`.",
	},
	{
		Name:         KubernetesHealthCheckInspectImages,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, the Kubernetes executor waits for a service without `HEALTHCHECK_TCP_PORT` " +
			"until one of the TCP ports exposed by its image accepts a connection, like the Docker executor. " +
			"The helper container reads the exposed ports from the registry on every job, which counts as a pull " +
			"on Docker Hub. It authenticates with the job's own credentials. Private images that need " +
			"`image_pull_secrets` also need `image_pull_secrets_readable_by_jobs`. The wait ends after 30 seconds " +
			"with a warning. The helper image must be the same version as the runner. Not supported for native steps jobs.",
	},
	{
		Name:         KubernetesAnchorOverwriteAllowed,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, the Kubernetes executor matches each `*_overwrite_allowed` regular expression " +
			"against the whole value, as if it started with `^` and ended with `$`. " +
			"When disabled, an expression matches any part of the value unless it is anchored. " +
			"For more information, see [regular expressions in overwrite settings](../executors/kubernetes/_index.md#regular-expressions-in-overwrite-settings). " +
			"To turn it on for every job, set it in the " +
			"[`[runners.feature_flags]` configuration](#enable-feature-flag-in-runner-configuration), " +
			"which a job cannot override. Where that configuration does not set it, " +
			"a job can turn it on for itself with a CI/CD variable.",
	},
	{
		Name:         UseFastzipStableFileOrder,
		DefaultValue: false,
		Deprecated:   false,
		Description: "When enabled, the fastzip archiver writes entries in sorted order instead of the order " +
			"in which their compression finishes, so archiving unchanged files again produces an identical archive. " +
			"A retried artifact upload then has the same checksum as the stored artifact, and GitLab accepts it " +
			"instead of failing the job. Peak archiver memory can double, and archiving many small files can be slower.",
	},
}

func GetAll() []FeatureFlag {
	return flags
}

// Structured log keys for feature flag resolution (snake_case). These describe
// the runner's feature flags, so they are not defined in labkit/fields.
const (
	logFieldFeatureFlag        = "feature_flag"
	logFieldFeatureFlagDefault = "feature_flag_default"
)

func IsOn(logger logrus.FieldLogger, value string) bool {
	if value == "" {
		return false
	}

	on, err := strconv.ParseBool(value)
	if err != nil {
		logger.WithError(err).
			WithField("value", value).
			Error("Error while parsing the value of feature flag")

		return false
	}

	return on
}

// IsOnFromEnv returns whether the named feature flag is enabled, reading the
// value from the environment. When the environment variable is unset, empty,
// or set to a value that cannot be parsed as a bool, the flag's declared
// default value is used instead (an unparseable value is also logged as an
// error).
func IsOnFromEnv(logger logrus.FieldLogger, name string) bool {
	defaultValue := false
	for _, ff := range flags {
		if ff.Name == name {
			defaultValue = ff.DefaultValue
			break
		}
	}

	value := os.Getenv(name)
	if value == "" {
		return defaultValue
	}

	on, err := strconv.ParseBool(value)
	if err != nil {
		logger.WithError(err).
			WithField("value", value).
			WithField(logFieldFeatureFlag, name).
			WithField(logFieldFeatureFlagDefault, defaultValue).
			Error("Error while parsing the value of feature flag, using declared default")

		return defaultValue
	}

	return on
}
