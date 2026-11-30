---
stage: Verify
group: Runner Core
info: To determine the technical writer assigned to the Stage/Group associated with this page, see <https://handbook.gitlab.com/handbook/marketing/product-and-technical-marketing/technical-writing/#assignments>
title: GitLab Runner feature flags
---

> [!warning]
> Data corruption, stability degradation, performance degradation, and security issues may occur if you enable a feature that's disabled by default. Before you enable feature flags, you should be aware of the risks involved. For more information, see [Risks when enabling features still in development](https://docs.gitlab.com/administration/feature_flags/#risks-when-enabling-features-still-in-development).

Feature flags are toggles that allow you to enable or disable specific features. These flags are typically used:

- For beta features that are made available for volunteers to test, but that are not ready to be enabled for all users.

  Beta features are sometimes incomplete or need further testing. A user who wants to use a beta feature
  can choose to accept the risk and explicitly enable the feature with a feature flag. Other users who
  do not need the feature or who are not willing to accept the risk on their system have the
  feature disabled by default and are not impacted by possible bugs and regressions.

- For breaking changes that result in functionality deprecation or feature removal in the near future.

  As the product evolves, features are sometimes changed or removed entirely. Known bugs are often fixed,
  but in some cases, users have already found a workaround for a bug that affected them; forcing users
  to adopt the standardized bug fix might cause other problems with their customized configurations.

  In such cases, the feature flag is used to switch from the old behavior to the new one on demand. This
  allows users to adopt new versions of the product while giving them time to plan for a smooth, permanent
  transition from the old behavior to the new behavior.

Feature flags are toggled using environment variables. To:

- Activate a feature flag, set the corresponding environment variable to `"true"` or `1`.
- Deactivate a feature flag, set the corresponding environment variable to `"false"` or `0`.

## Available feature flags

<!--
The list of feature flags is created automatically.
If you need to update it, call `make update_feature_flags_docs` in the
root directory of this project.
The flags are defined in `./helpers/featureflags/flags.go` file.
-->

<!-- feature_flags_list_start -->

| Feature flag | Default value | Deprecated | To be removed with | Description |
|--------------|---------------|------------|--------------------|-------------|
| `FF_NETWORK_PER_BUILD` | `false` | {{< icon name="dotted-circle" >}} No |  | Enables creation of a Docker [network per build](../executors/docker.md#network-configurations) with the `docker` executor. Use the `CI_BUILD_NETWORK_NAME` variable to get the network name. |
| `FF_USE_LEGACY_KUBERNETES_EXECUTION_STRATEGY` | `false` | {{< icon name="check-circle" >}} Yes | 19.10 | When set to `false`, disables execution of remote Kubernetes commands through `exec` in favor of `attach` to solve problems like [issue 4119](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/4119). This feature flag requires the service account to have specific permissions. For more information, see [configure runner API permissions](../executors/kubernetes/_index.md#configure-runner-api-permissions). Deprecated: The legacy `exec` execution strategy and this flag are removed in GitLab Runner 19.10, after which the `attach` strategy is always used. See [job execution](../executors/kubernetes/_index.md#job-execution). |
| `FF_USE_DIRECT_DOWNLOAD` | `true` | {{< icon name="check-circle" >}} Yes | 19.9 | When set to `true`, runner sends `direct_download=true` and `download_mode=direct` on the first artifact download attempt. This action asks GitLab to redirect artifact downloads to object storage, such as AWS S3, instead of proxying the artifact bytes through GitLab. GitLab honors direct mode only when the administrator allows it. Otherwise, GitLab uses the configured `proxy_download` mode. On retries, runner omits both parameters and uses the configured download mode. If a network error causes a retry, GitLab can proxy the retry when `proxy_download` is enabled. HTTP `401` and `403` responses are not retried. Direct downloads might fail if runner cannot validate the Object Storage TLS certificate. See [allow client override for proxy download](https://docs.gitlab.com/administration/object_storage/#allow-client-override-for-proxy-download) and [self-signed certificates or custom Certification Authorities](tls-self-signed.md). Deprecated. Use [`direct_download`](advanced-configuration.md#the-runnersartifact-section) in `[runners.artifact]` or the `ARTIFACT_DIRECT_DOWNLOAD` CI/CD variable instead. This flag was deprecated in GitLab Runner 19.6 and is planned for removal in GitLab Runner 19.9. |
| `FF_USE_FASTZIP` | `true` | {{< icon name="check-circle" >}} Yes | 19.9 | Fastzip is a performant archiver for cache/artifact archiving and extraction. Enabled by default. Set to `false` to use the legacy zip implementation. Deprecated: The legacy zip implementation and this flag are removed in GitLab Runner 19.9, after which fastzip is always used. |
| `FF_DISABLE_UMASK_FOR_DOCKER_EXECUTOR` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, removes the usage of `umask 0000` call for jobs executed with `docker` executor. Instead, the runner discovers the UID and GID of the user configured for the build container image. The runner then changes the ownership of the build directory and its files by running the `chmod` command in the predefined container (after updating sources, restoring cache and downloading artifacts). When the build directory is on a mounted volume (potentially shared), only the ownership of the checkout and temporary files is changed. The POSIX utility `id` must be installed and operational in the build image. The runner runs `id` with the `-u` and `-g` options to retrieve the UID and GID. |
| `FF_ENABLE_BASH_EXIT_CODE_CHECK` | `false` | {{< icon name="dotted-circle" >}} No |  | If enabled, bash scripts don't rely solely on `set -e`, but check for a non-zero exit code after each script command is executed. |
| `FF_USE_WINDOWS_LEGACY_PROCESS_STRATEGY` | `false` | {{< icon name="check-circle" >}} Yes | 19.8 | In GitLab Runner 16.10 and later, the default is `false`. In GitLab Runner 16.9 and earlier, the default is `true`. When disabled, processes that Runner creates on Windows (shell and custom executor) will be created with additional setup that should improve process termination. When set to `true`, legacy process setup is used. To successfully and gracefully drain a Windows Runner, this feature flag should be set to `false`. Deprecated: The legacy process setup and this flag are removed in GitLab Runner 19.8, after which the current process setup is always used. |
| `FF_USE_LEGACY_BASH_EVAL` | `false` | {{< icon name="dotted-circle" >}} No |  | When set to `true`, the Bash `eval` call uses the legacy pipeline invocation form. The default (`false`) wraps `eval` in a trapped subshell to prevent the script-body leaks on cancellation in Bash versions before 4.4 and Bash 5.3 and later. For more information, see [issue 39005](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39005). Use this flag if the default behavior causes issues. |
| `FF_USE_POWERSHELL_PATH_RESOLVER` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, PowerShell resolves pathnames rather than Runner using OS-specific filepath functions that are specific to where Runner is hosted. |
| `FF_USE_DYNAMIC_TRACE_FORCE_SEND_INTERVAL` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the trace force send interval for logs is dynamically adjusted based on the trace update interval. |
| `FF_SCRIPT_SECTIONS` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, multi-line script commands appear as collapsible sections in the job log, while single-line commands are printed directly with a `$` prefix. This is a known issue. For more information, see [issue 39294](https://gitlab.com/gitlab-org/gitlab-runner/-/work_items/39294). |
| `FF_COLLAPSE_BUILD_SECTIONS` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, GitLab Runner collapses its own setup and cleanup sections in job logs by default. The `step_script`, `after_script`, `step_*`, and `concrete` sections stay expanded. With `FF_CONCRETE` enabled, the sections inside the `concrete` section are not collapsed. Failed setup and cleanup sections also stay collapsed. |
| `FF_ENABLE_JOB_CLEANUP` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the project directory will be cleaned up at the end of the build. If `GIT_CLONE` is used, the whole project directory will be deleted. If `GIT_FETCH` is used, a series of Git `clean` commands will be issued. |
| `FF_KUBERNETES_HONOR_ENTRYPOINT` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the Docker entrypoint of an image will be honored if `FF_USE_LEGACY_KUBERNETES_EXECUTION_STRATEGY` is not set to true. This feature flag requires the service account to have specific permissions. For more information, see [configure runner API permissions](../executors/kubernetes/_index.md#configure-runner-api-permissions). |
| `FF_POSIXLY_CORRECT_ESCAPES` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, [POSIX shell escapes](https://pubs.opengroup.org/onlinepubs/9699919799/utilities/V3_chap02.html#tag_18_02) are used rather than [`bash`-style ANSI-C quoting](https://www.gnu.org/software/bash/manual/html_node/Quoting.html). This should be enabled if the job environment uses a POSIX-compliant shell. |
| `FF_RESOLVE_FULL_TLS_CHAIN` | `false` | {{< icon name="check-circle" >}} Yes | 20.0 | In GitLab Runner 16.4 and later, the default is `false`. In GitLab Runner 16.3 and earlier, the default is `true`. When enabled, the runner resolves a full TLS chain all the way down to a self-signed root certificate for `CI_SERVER_TLS_CA_FILE`. This was previously [required to make Git HTTPS clones work](tls-self-signed.md#git-cloning) for a Git client built with libcurl prior to v7.68.0 and OpenSSL. However, the process to resolve certificates might fail on some operating systems, such as macOS, that reject root certificates signed with older signature algorithms. If certificate resolution fails, you might need to disable this feature. This feature flag can only be disabled in the [`[runners.feature_flags]` configuration](#enable-feature-flag-in-runner-configuration). Deprecated: Full TLS chain resolution and this flag will be removed in GitLab Runner 20.0. Clients that need the resolved chain must supply it through `CI_SERVER_TLS_CA_FILE` directly. |
| `FF_DISABLE_POWERSHELL_STDIN` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, PowerShell scripts for shell and custom executors are passed by file, rather than passed and executed via stdin. This is required for jobs' `allow_failure:exit_codes` keywords to work correctly. |
| `FF_USE_POD_ACTIVE_DEADLINE_SECONDS` | `true` | {{< icon name="dotted-circle" >}} No |  | When enabled, the [pod `activeDeadlineSeconds`](https://kubernetes.io/docs/reference/kubernetes-api/workload-resources/pod-v1/#lifecycle) is set to the CI/CD job timeout. This flag affects the [pod's lifecycle](../executors/kubernetes/_index.md#pod-lifecycle). |
| `FF_USE_ADVANCED_POD_SPEC_CONFIGURATION` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the user can set an entire whole pod specification in the `config.toml` file. For more information, see [Overwrite generated pod specifications (Experiment)](../executors/kubernetes/_index.md#overwrite-generated-pod-specifications). |
| `FF_SECRET_RESOLVING_FAILS_IF_MISSING` | `true` | {{< icon name="dotted-circle" >}} No |  | When enabled, secret resolving fails if the value cannot be found. |
| `FF_PRINT_POD_EVENTS` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, all events associated with the build pod will be printed until it's started. |
| `FF_USE_GIT_BUNDLE_URIS` | `true` | {{< icon name="dotted-circle" >}} No |  | When enabled, the Git `transfer.bundleURI` configuration option is set to `true`. This FF is enabled by default. Set to `false` to disable Git bundle support. |
| `FF_USE_GIT_NATIVE_CLONE` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled and `GIT_STRATEGY=clone`, the `git-clone(1)` command is used instead of `git-init(1)` + `git-fetch(1)` to clone the project. This requires Git version 2.49 and later, and falls back to `init` + `fetch` if not available. |
| `FF_USE_DUMB_INIT_WITH_KUBERNETES_EXECUTOR` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, `dumb-init` is used to execute all the scripts. This allows `dumb-init` to run as the first process in the helper and build container. |
| `FF_USE_INIT_WITH_DOCKER_EXECUTOR` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the Docker executor starts the service and build containers with the `--init` option, which runs `tini-init` as PID 1. |
| `FF_LOG_IMAGES_CONFIGURED_FOR_JOB` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the runner logs names of the image and service images defined for each received job. |
| `FF_USE_DOCKER_AUTOSCALER_DIAL_STDIO` | `true` | {{< icon name="dotted-circle" >}} No |  | When enabled (the default), `docker system stdio` is used to tunnel to the remote Docker daemon. When disabled, for SSH connections a native SSH tunnel is used, and for WinRM connections a 'fleeting-proxy' helper binary is first deployed. |
| `FF_CLEAN_UP_FAILED_CACHE_EXTRACT` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, commands are inserted into build scripts to detect a failed cache extraction and clean up partial cache contents left behind. |
| `FF_USE_WINDOWS_JOB_OBJECT` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, a job object is created for each process that the runner creates on Windows with the shell and custom executors. To force-kill the processes, the runner closes the job object. This should improve the termination of difficult-to-kill processes. |
| `FF_TIMESTAMPS` | `true` | {{< icon name="dotted-circle" >}} No |  | When disabled timestamps are not added to the beginning of each log trace line. |
| `FF_DISABLE_AUTOMATIC_TOKEN_ROTATION` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, it restricts automatic token rotation and logs a warning when the token is about to expire. |
| `FF_USE_LEGACY_GCS_CACHE_ADAPTER` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the legacy GCS Cache adapter is used. When disabled (default), a newer GCS Cache adapter is used which uses Google Cloud Storage's SDK for authentication. This should resolve authentication problems in environments that the legacy adapter struggled with, such as workload identity configurations in GKE. |
| `FF_DISABLE_UMASK_FOR_KUBERNETES_EXECUTOR` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, removes the `umask 0000` call for jobs executed with the Kubernetes executor. Instead, the runner tries to discover the user ID (UID) and group ID (GID) of the user the build container runs as. The runner also changes the ownership of the working directory and files by running the `chown` command in the predefined container (after updating sources, restoring cache, and downloading artifacts). |
| `FF_USE_LEGACY_S3_CACHE_ADAPTER` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the legacy S3 Cache adapter is used. When disabled (default), a newer S3 Cache adapter is used which uses Amazon's S3 SDK for authentication. This should resolve authentication problems in environments that the legacy adapter struggled with, such as custom STS endpoints. |
| `FF_GIT_URLS_WITHOUT_TOKENS` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, GitLab Runner doesn't embed the job token anywhere during Git configuration or command execution. Instead, it sets up a Git credential helper that uses the environment variable to obtain the job token. This approach limits token storage and reduces the risk of token leaks. |
| `FF_WAIT_FOR_POD_TO_BE_REACHABLE` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the runner waits for the Pod status to be 'Running', and for the Pod to be ready with its certificates attached. For more information, see [configure runner API permissions](../executors/kubernetes/_index.md#configure-runner-api-permissions). |
| `FF_MASK_ALL_DEFAULT_TOKENS` | `true` | {{< icon name="dotted-circle" >}} No |  | When enabled, GitLab Runner automatically masks all default tokens patterns. |
| `FF_EXPORT_HIGH_CARDINALITY_METRICS` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the runner exports the metrics with high cardinality. Special care should be taken when enabling this feature flag to avoid ingesting large amounts of data. For more information, see [Fleet scaling](../fleet_scaling/_index.md). |
| `FF_USE_FLEETING_ACQUIRE_HEARTBEATS` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, fleeting instance connectivity is checked before a job is assigned to an instance. |
| `FF_USE_EXPONENTIAL_BACKOFF_STAGE_RETRY` | `true` | {{< icon name="dotted-circle" >}} No |  | When enabled, the retries for `GET_SOURCES_ATTEMPTS`, `ARTIFACT_DOWNLOAD_ATTEMPTS`, `RESTORE_CACHE_ATTEMPTS`, `EXECUTOR_JOB_SECTION_ATTEMPTS`, and `SECRETS_RETRIEVAL_ATTEMPTS` use exponential backoff (5 sec - 5 min). |
| `FF_USE_ADAPTIVE_REQUEST_CONCURRENCY` | `true` | {{< icon name="dotted-circle" >}} No |  | When enabled, the `request_concurrency` setting becomes the maximum concurrency value, and the number of concurrent requests adjusts based on the rate of successful job requests. |
| `FF_USE_GITALY_CORRELATION_ID` | `true` | {{< icon name="dotted-circle" >}} No |  | When enabled, the `X-Gitaly-Correlation-ID` header is added to all Git HTTP requests. When disabled, the Git operations execute without Gitaly Correlation ID headers. |
| `FF_USE_GIT_PROACTIVE_AUTH` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the runner passes the `http.proactiveAuth=basic` Git configuration option to `git clone` and `git fetch` commands. As a result, Git sends credentials proactively instead of waiting for a `401` response. This behavior ensures the username is propagated to Gitaly for public projects. |
| `FF_HASH_CACHE_KEYS` | `false` | {{< icon name="dotted-circle" >}} No |  | When GitLab Runner creates or extracts caches, it hashes the cache keys (SHA256) before using them, both for local and distributed caches (for example, S3). For more information, see [cache key handling](advanced-configuration.md#cache-key-handling). |
| `FF_ENABLE_JOB_INPUTS_INTERPOLATION` | `true` | {{< icon name="dotted-circle" >}} No |  | When enabled, job inputs are interpolated. For more information, see [&17833](https://gitlab.com/groups/gitlab-org/-/work_items/17833). All job input expressions in one job can render at most 8 MiB in total. A job that goes over this limit fails with an `output too large` error. |
| `FF_USE_JOB_ROUTER` | `false` | {{< icon name="dotted-circle" >}} No |  | Makes GitLab Runner fetch jobs by connecting to Job Router rather than GitLab directly. |
| `FF_SCRIPT_TO_STEP_MIGRATION` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, user scripts are migrated to steps and executed with the step-runner. |
| `FF_USE_PARALLEL_CACHE_TRANSFER` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, cache uploads and downloads use parallel object storage transfers: GoCloud writes use multipart with concurrent parts; downloads use concurrent HTTP Range or GoCloud range reads. When disabled, uploads use a single concurrent part stream and downloads use one stream. Improves throughput on high-bandwidth links when enabled. Tune with `CACHE_CONCURRENCY` and `CACHE_CHUNK_SIZE`. |
| `FF_USE_PARALLEL_ARTIFACT_TRANSFER` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, artifact downloads that use `direct_download` and receive a redirect to object storage may use parallel HTTP Range GETs when the backend supports `206 Partial Content` with a `Content-Range` total. When disabled, a single download stream is used. Chunk size and concurrency are fixed in the runner (not `CACHE_*` variables). |
| `FF_CONCRETE` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, traditional script execution is migrated to and executed with the step-runner. |
| `FF_SUSPENDABLE_ENVIRONMENTS` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, you can suspend or resume job environments. |
| `FF_USE_NATIVE_CONTAINER_STOP` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the container engine's native shutdown mechanism is used to terminate the build container on job cancellation. SIGTERM is delivered to PID 1 only. PID 1 must gracefully and correctly terminate the rest of the process tree. Enable this flag only whenPID 1 is known to handle SIGTERM and propagate shutdown to its descendants (like an init process that forwards signals or an application designed to coordinate its own teardown). When disabled (the default), the runner applies its own graceful termination mechanism,which signals descendant processes directly. Direct signaling is necessary when the processtree contains shells or other processes that do not propagate SIGTERM to their children. |
| `FF_MACHINE_OPTIONS_EXPAND_ENV` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, `$VAR` and `${VAR}` references in `MachineOptions` and `MachineOptionsWithName` of the `[runners.machine]` section are replaced with values from the runner's environment when a machine is created. `${GITLAB_RUNNER_MACHINE_NAME}` is the name of the machine being created, which replaces `MachineOptionsWithName`. |
| `FF_DOCKER_MACHINE_JSON_OUTPUT` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, `docker-machine create` runs with `--log-format=json` (requires Docker Machine `0.16.2-gitlab.55` or later). The runner logs Docker Machine's fields as structured fields under `docker_machine` and records creation timings for each phase in `gitlab_runner_autoscaling_machine_creation_phase_duration_seconds`. |
| `FF_KUBERNETES_HEALTH_CHECK_INSPECT_IMAGES` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the Kubernetes executor waits for a service without `HEALTHCHECK_TCP_PORT` until one of the TCP ports exposed by its image accepts a connection, like the Docker executor. The helper container reads the exposed ports from the registry on every job, which counts as a pull on Docker Hub. It authenticates with the job's own credentials. Private images that need `image_pull_secrets` also need `image_pull_secrets_readable_by_jobs`. The wait ends after 30 seconds with a warning. The helper image must be the same version as the runner. Not supported for native steps jobs. |
| `FF_KUBERNETES_ANCHOR_OVERWRITE_ALLOWED` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the Kubernetes executor matches each `*_overwrite_allowed` regular expression against the whole value, as if it started with `^` and ended with `$`. When disabled, an expression matches any part of the value unless it is anchored. For more information, see [regular expressions in overwrite settings](../executors/kubernetes/_index.md#regular-expressions-in-overwrite-settings). To turn it on for every job, set it in the [`[runners.feature_flags]` configuration](#enable-feature-flag-in-runner-configuration), which a job cannot override. Where that configuration does not set it, a job can turn it on for itself with a CI/CD variable. |
| `FF_USE_FASTZIP_STABLE_FILE_ORDER` | `false` | {{< icon name="dotted-circle" >}} No |  | When enabled, the fastzip archiver writes entries in sorted order instead of the order in which their compression finishes, so archiving unchanged files again produces an identical archive. A retried artifact upload then has the same checksum as the stored artifact, and GitLab accepts it instead of failing the job. Peak archiver memory can double, and archiving many small files can be slower. |

<!-- feature_flags_list_end -->

## Enable feature flag in pipeline configuration

You can use [CI/CD variables](https://docs.gitlab.com/ci/variables/) to
enable feature flags:

- For all jobs in the pipeline (globally):

  ```yaml
  variables:
    FEATURE_FLAG_NAME: 1
  ```

- For a single job:

  ```yaml
  job:
    stage: test
    variables:
      FEATURE_FLAG_NAME: 1
    script:
    - echo "Hello"
  ```

## Enable feature flag in runner environment variables

To enable the feature for every job a Runner runs, specify the feature
flag as an
[`environment`](advanced-configuration.md#the-runners-section) variable
in the [Runner configuration](advanced-configuration.md):

```toml
[[runners]]
  name = "example-runner"
  url = "https://gitlab.com/"
  token = "TOKEN"
  limit = 0
  executor = "docker"
  builds_dir = ""
  shell = ""
  environment = ["FEATURE_FLAG_NAME=1"]
```

## Enable feature flag in runner configuration

You can enable feature flags by specifying them under `[runners.feature_flags]`. This
setting prevents any job from overriding the feature flag values.

Some feature flags are also only usable when you configure this setting, because
they don't deal with how the job is executed.

```toml
[[runners]]
  name = "example-runner"
  url = "https://gitlab.com/"
  token = "TOKEN"
  executor = "docker"
  [runners.feature_flags]
    FF_USE_DIRECT_DOWNLOAD = true
```

## Feature flag precedence

For a feature flag that changes how a job runs, GitLab Runner checks these
places for the value, in this order, and uses the first value found. If that
value is empty or not a boolean, GitLab Runner uses the default value:

1. The `[runners.feature_flags]` section of the runner configuration.
1. A secret defined with the `secrets` keyword in the job.
1. A CI/CD variable, for example one defined in the pipeline configuration.
1. The `environment` setting of the runner configuration.
1. The default value of the feature flag.

A feature flag that is only usable in `[runners.feature_flags]` takes its
value from that section, or its default value.
