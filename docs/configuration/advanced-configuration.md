---
stage: Verify
group: Runner Core
info: To determine the technical writer assigned to the Stage/Group associated with this page, see <https://handbook.gitlab.com/handbook/marketing/product-and-technical-marketing/technical-writing/#assignments>
title: Advanced configuration
---

{{< details >}}

- Tier: Free, Premium, Ultimate
- Offering: GitLab.com, GitLab Self-Managed, GitLab Dedicated

{{< /details >}}

To change the behavior of GitLab Runner and individual registered runners, modify the `config.toml` file.

You can find the `config.toml` file in:

- `/etc/gitlab-runner/` on \*nix systems when GitLab Runner is executed as root. This directory is also the path for
  service configuration.
- `~/.gitlab-runner/` on \*nix systems when GitLab Runner is executed as non-root.
- `./` on other systems.

GitLab Runner does not require a restart when you change most options. This includes parameters
in the `[[runners]]` section and most parameters in the global section, except for `listen_address`.
If a runner was already registered, you don't need to register it again.

GitLab Runner checks for configuration modifications every 3 seconds and reloads if necessary.
GitLab Runner also reloads the configuration in response to the `SIGHUP` signal.

## Configuration validation

Configuration validation is a process that checks the structure of the `config.toml` file. The output from the configuration
validator provides only `info` level messages.

The configuration validation process is for informational purposes only. You can use the output to
identify potential issues with your runner configuration. The configuration validation might not catch all possible problems,
and the absence of messages does not guarantee that the `config.toml` file is flawless.

## The global section

These settings are global. They apply to all runners.

| Setting              | Description |
|----------------------|-------------|
| `concurrent`         | Limits how many jobs can run concurrently, across all registered runners. Each `[[runners]]` section can define its own limit, but this value sets a maximum for all of those values combined. For example, a value of `10` means no more than 10 jobs can run concurrently. `0` is forbidden. If you use this value, the runner process exits with a critical error. `concurrency` is also accepted as an alias for `concurrent`. If both are specified, `concurrent` takes precedence. View how this setting works with the [Docker Machine executor](autoscale.md#limit-the-number-of-vms-created-by-the-docker-machine-executor), [Instance executor](../executors/instance.md), [Docker Autoscaler executor](../executors/docker_autoscaler.md#example-aws-autoscaling-for-1-job-per-instance), and [`runners.custom_build_dir` configuration](#the-runnerscustom_build_dir-section). |
| `log_level`          | Defines the log level. Options are `debug`, `info`, `warn`, `error`, `fatal`, and `panic`. This setting has lower priority than the level set by the command-line arguments `--debug`, `-l`, or `--log-level`. |
| `log_format`         | Specifies the log format. Options are `runner`, `text`, and `json`. This setting has lower priority than the format set by command-line argument `--log-format`. The default value is `runner`, which contains ANSI escape codes for coloring. |
| `log_field_schema_version` | Sets the log field schema version. Fields standardized in this version or earlier use their standardized names. Fields standardized in a later version keep their legacy names. The default value is `0`, which keeps all legacy names. For the version of each field, see the [LabKit field table](https://gitlab.com/gitlab-org/labkit/-/blob/master/v2/fields/fields.go). |
| `log_field_dual_emit_target` | Emits both the legacy name and the standardized name for fields standardized in a version greater than `log_field_schema_version`, up to and including this version. Fields covered by `log_field_schema_version` emit only the standardized name. Must be greater than `log_field_schema_version`, or `0` to turn off dual emission. The default value is `0`. To migrate in stages, first set this value to the target version and leave `log_field_schema_version` unchanged. After all log consumers read the standardized names, set `log_field_schema_version` to the target version and return this value to `0`. |
| `check_interval`     | Defines the interval length, in seconds, between the runner checking for new jobs. The default value is `3`. If set to `0` or lower, the default value is used. |
| `sentry_dsn`         | Enables tracking of all system level errors to Sentry. If unset, the runner falls back to the `SENTRY_DSN` environment variable. The value in `config.toml` takes precedence over the environment variable. The environment variable is used as-is without expansion, so references like `$OTHER_VAR` are not interpolated. |
| `connection_max_age` | The maximum duration a TLS keepalive connection to the GitLab server should remain open before reconnecting. The default value is `15m` for 15 minutes. If set to `0` or lower, the connection persists as long as possible. |
| `listen_address`     | Defines an address (`<host>:<port>`) the Prometheus metrics HTTP server should listen on. |
| `shutdown_timeout`   | Number of seconds until the [forceful shutdown operation](../commands/_index.md#signals) times out and exits the process. The default value is `30`. If set to `0` or lower, the default value is used. |

### Configuration warnings

#### Long polling issues

GitLab Runner can experience long polling issues in several configuration scenarios when GitLab
long polling is turned on through GitLab Workhorse. These range from performance bottlenecks to severe processing delays, depending on the configuration. GitLab Runner workers can get stuck in long polling requests for up to the duration set in the GitLab Workhorse `-apiCiLongPollingDuration` configuration, preventing other jobs from being processed promptly.

This issue is related to GitLab CI/CD long polling feature, which is controlled by
the GitLab Workhorse `-apiCiLongPollingDuration` setting. When turned on, job requests
can block for up to the configured duration while they wait for jobs to become available.

Long polling is effectively turned off by default. The GitLab Workhorse default for
`-apiCiLongPollingDuration` is 50 nanoseconds, so job requests are effectively never held.
These issues apply only when an administrator sets a longer duration, such as `50s`.

The following are some configuration examples:

- Omnibus: `gitlab_workhorse['api_ci_long_polling_duration'] = "50s"` in `/etc/gitlab/gitlab.rb`
- Helm chart: Use the `gitlab.webservice.workhorse.extraArgs` setting
- CLI: `gitlab-workhorse -apiCiLongPollingDuration 50s`

For more information, see:

- [Long polling for runners](https://docs.gitlab.com/ci/runners/long_polling/)
- [Workhorse configuration](https://docs.gitlab.com/development/workhorse/configuration/)

Symptoms:

- Jobs from some projects experience delays before starting (duration matches your GitLab instance long polling timeout)
- Jobs from other projects run immediately
- Warning message in runner logs: `CONFIGURATION: Long polling issues detected`

Common problematic scenarios:

- Worker starvation bottleneck: The `concurrent` setting is less than the number of runners (severe bottleneck)
- Request bottleneck: Runners with `request_concurrency=1` cause job delays during long polling. This applies regardless of whether `FF_USE_ADAPTIVE_REQUEST_CONCURRENCY` is enabled, because the adaptive AIMD algorithm clamps effective concurrency to the configured `request_concurrency` ceiling. At `request_concurrency=1` the ceiling and floor are both 1, so the flag has no effect.
- Build limit bottleneck: Runners with low `limit` settings (≤2) combined with `request_concurrency=1`

GitLab Runner automatically detects the problem scenarios and provides tailored solutions in the
warning messages. Common solutions include:

- Increase the `concurrent` setting to exceed the number of runners.
- Set the `request_concurrency` value for high-volume runners to a value higher than 1 (default is 1).
  Consider turning on [runner monitoring](../monitoring/_index.md) to understand the state of your system and find the best
  value for the setting. Once `request_concurrency` is above 1, the `FF_USE_ADAPTIVE_REQUEST_CONCURRENCY`
  feature flag (on by default) tunes the effective concurrency within that ceiling using AIMD.
  Raising `request_concurrency` above 1 is the prerequisite; the flag cannot raise the ceiling on its own.
  If you turned the flag off, consider turning it back on.
  For information about adaptive concurrency, see the [feature flags documentation](feature-flags.md).
- Balance `limit` settings with expected job volume.

##### Example problematic configurations

Scenario 1: Worker starvation bottleneck:

```toml
concurrent = 2  # Only 2 concurrent workers

[[runners]]
  name = "runner-1"
[[runners]]
  name = "runner-2"
[[runners]]
  name = "runner-3"  # 3 runners, only 2 workers - severe bottleneck
```

Scenario 2: Request bottleneck:

```toml
concurrent = 4  # 4 workers available

[[runners]]
  name = "high-volume-runner"
  request_concurrency = 1  # Default: only 1 request at a time
  limit = 10               # Can handle 10 jobs, but only 1 request slot
```

Scenario 3: Build limit bottleneck:

```toml
concurrent = 4

[[runners]]
  name = "limited-runner"
  limit = 2                # Only 2 builds allowed
  request_concurrency = 1  # Only 1 request at a time
  # Creates severe bottleneck: builds at capacity + request slot blocked by long polling
```

##### Example corrected configuration

```toml
concurrent = 4  # Adequate worker capacity

[[runners]]
  name = "high-volume-runner"
  request_concurrency = 3  # Allow multiple simultaneous requests
  limit = 10

[[runners]]
  name = "balanced-runner"
  request_concurrency = 2
  limit = 5
```

Here's a configuration example:

```toml

# Example `config.toml` file

concurrent = 100 # A global setting for job concurrency that applies to all runner sections defined in this `config.toml` file
log_level = "warning"
log_format = "text"
check_interval = 3 # Value in seconds

[[runners]]
  name = "first"
  url = "Your Gitlab instance URL (for example, `https://gitlab.com`)"
  executor = "shell"
  (...)

[[runners]]
  name = "second"
  url = "Your Gitlab instance URL (for example, `https://gitlab.com`)"
  executor = "docker"
  (...)

[[runners]]
  name = "third"
  url = "Your Gitlab instance URL (for example, `https://gitlab.com`)"
  executor = "docker-autoscaler"
  (...)

```

### `log_format` examples (truncated)

#### `runner`

```shell
Runtime platform                                    arch=amd64 os=darwin pid=37300 revision=HEAD version=development version
Starting multi-runner from /etc/gitlab-runner/config.toml...  builds=0
WARNING: Running in user-mode.
WARNING: Use sudo for system-mode:
WARNING: $ sudo gitlab-runner...

Configuration loaded                                builds=0
listen_address not defined, metrics & debug endpoints disabled  builds=0
[session_server].listen_address not defined, session endpoints disabled  builds=0
```

#### `text`

```shell
INFO[0000] Runtime platform                              arch=amd64 os=darwin pid=37773 revision=HEAD version="development version"
INFO[0000] Starting multi-runner from /etc/gitlab-runner/config.toml...  builds=0
WARN[0000] Running in user-mode.
WARN[0000] Use sudo for system-mode:
WARN[0000] $ sudo gitlab-runner...
INFO[0000]
INFO[0000] Configuration loaded                          builds=0
INFO[0000] listen_address not defined, metrics & debug endpoints disabled  builds=0
INFO[0000] [session_server].listen_address not defined, session endpoints disabled  builds=0
```

#### `json`

```shell
{"arch":"amd64","level":"info","msg":"Runtime platform","os":"darwin","pid":38229,"revision":"HEAD","time":"2025-06-05T15:57:35+02:00","version":"development version"}
{"builds":0,"level":"info","msg":"Starting multi-runner from /etc/gitlab-runner/config.toml...","time":"2025-06-05T15:57:35+02:00"}
{"level":"warning","msg":"Running in user-mode.","time":"2025-06-05T15:57:35+02:00"}
{"level":"warning","msg":"Use sudo for system-mode:","time":"2025-06-05T15:57:35+02:00"}
{"level":"warning","msg":"$ sudo gitlab-runner...","time":"2025-06-05T15:57:35+02:00"}
{"level":"info","msg":"","time":"2025-06-05T15:57:35+02:00"}
{"builds":0,"level":"info","msg":"Configuration loaded","time":"2025-06-05T15:57:35+02:00"}
{"builds":0,"level":"info","msg":"listen_address not defined, metrics \u0026 debug endpoints disabled","time":"2025-06-05T15:57:35+02:00"}
{"builds":0,"level":"info","msg":"[session_server].listen_address not defined, session endpoints disabled","time":"2025-06-05T15:57:35+02:00"}
```

### How `check_interval` works

If `config.toml` has more than one `[[runners]]` section, GitLab Runner contains a loop that
constantly schedules job requests to the GitLab instance where GitLab Runner is configured.

The following example has `check_interval` of 10 seconds and two `[[runners]]` sections
(`runner-1` and `runner-2`). GitLab Runner sends a request every 10 seconds and sleeps for five seconds:

1. Get `check_interval` value (`10s`).
1. Get list of runners (`runner-1`, `runner-2`).
1. Calculate the sleep interval (`10s / 2 = 5s`).
1. Start an infinite loop:
   1. Request a job for `runner-1`.
   1. Sleep for `5s`.
   1. Request a job for `runner-2`.
   1. Sleep for `5s`.

By default, when a runner receives a job, it immediately re-polls for more jobs until no
jobs are available or the number of running jobs reaches `concurrent` or `limit`. To change
this behavior, set `strict_check_interval` to `true`. When enabled, the runner strictly
respects the check interval and sends one request every `check_interval` seconds (5 seconds
in this example), regardless of whether a job was received.
Turn on this setting to improve job distribution across a fleet of runners
and prevent one runner from handling most jobs while others remain idle.
However, jobs might wait longer in the queue.

Here's a `check_interval` configuration example:

```toml
# Example `config.toml` file

concurrent = 100 # A global setting for job concurrency that applies to all runner sections defined in this `config.toml` file.
log_level = "warning"
log_format = "json"
check_interval = 10 # Value in seconds

[[runners]]
  name = "runner-1"
  url = "Your Gitlab instance URL (for example, `https://gitlab.com`)"
  executor = "shell"
  (...)

[[runners]]
  name = "runner-2"
  url = "Your Gitlab instance URL (for example, `https://gitlab.com`)"
  executor = "docker"
  (...)
```

In this example, a job request from the runner's process is made every five seconds.
If `runner-1` and `runner-2` are connected to the same
GitLab instance, this GitLab instance also receives a new request from this runner
every five seconds.

Two sleep periods occur between the first and second requests for `runner-1`.
Each period takes five seconds, so it's approximately 10 seconds between subsequent requests for `runner-1`.
The same applies for `runner-2`.

If you define more runners, the sleep interval is smaller. However, a request for a runner is
repeated after all requests for the other runners and their sleep periods are called.

## The `[machine]` section

{{< history >}}

- Introduced in GitLab Runner 18.10.

{{< /history >}}

The `[machine]` section configures global settings for the `docker+machine` executor provider.
These settings apply to all runners that use the `docker+machine` executor.

| Parameter | Type | Description |
|-----------|------|-------------|
| `creation_duration_seconds_buckets` | array of floats | Histogram buckets for `gitlab_runner_autoscaling_machine_creation_duration_seconds`. Default: `[30, 37.5, 46.9, 58.6, 73.2, 91.6, 114.4, 143.1, 178.8, 223.5, 279.4, 349.2, 436.6, 545.7]`. |
| `creation_phase_duration_seconds_buckets` | array of floats | Histogram buckets for `gitlab_runner_autoscaling_machine_creation_phase_duration_seconds`. Default: `[1, 2, 5, 10, 20, 40, 80, 160, 320, 640]`. |
| `disable_creation_phase_metrics` | boolean | Do not record `gitlab_runner_autoscaling_machine_creation_phase_duration_seconds`. Phase durations are still logged. Default: `false`. |

`gitlab_runner_autoscaling_machine_creation_phase_duration_seconds` breaks machine creation down
by Docker Machine phase (`bootstrap`, `pre_create`, `driver_create`, `wait_running`, `wait_ssh`, `detect_os`,
`provision`, `docker_check`). It requires the `FF_DOCKER_MACHINE_JSON_OUTPUT` [feature flag](feature-flags.md)
and Docker Machine `0.16.2-gitlab.55` or later. With the flag enabled, the runner runs `docker-machine create`
with `--log-format=json`, logs Docker Machine's fields under `docker_machine`, and records the phase timings.
Without it, the runner logs Docker Machine output as plain text as before and the phase histogram has no
samples.

The `result` label is `success` or `failure` and reflects the outcome of the whole `docker-machine create`,
not of the individual phase. When a create times out waiting for SSH, the phases that completed before it
are recorded with `result="failure"` as well.

The histograms are built when the runner starts. Changes to these settings take effect after a restart,
not on configuration reload.

Example:

```toml
[machine]
  creation_duration_seconds_buckets = [10, 12.5, 15.6, 19.5, 24.4, 30.5, 38.1, 47.7, 59.6, 74.5, 93.1, 116.4, 145.5, 181.9, 227.4, 284.2, 355.3, 444.1, 555.1]
```

### The `[machine.shutdown_drain]` section

When the runner process shuts down, idle machines in the pool are typically left to run.
You must clean them up externally (for example, through a `systemd` post-stop hook).
The `shutdown_drain` section configures the runner to automatically remove idle machines during shutdown.

By default the drain runs after the last job has finished. With `early = true`, it
starts as soon as the runner stops requesting jobs. During a
[graceful shutdown](../commands/_index.md#signals), idle machines are removed while
the remaining jobs run, and machines released by finishing jobs are removed as well.
Machines still in use are removed after the last job finishes, within `shutdown_timeout`.

| Parameter       | Type     | Description |
|-----------------|----------|-------------|
| `enabled`       | boolean  | Turn on automatic removal of idle machines on shutdown. Default: `false`. |
| `early`         | boolean  | Start removing idle machines as soon as the runner stops requesting jobs, instead of after the last job finishes. Default: `false`. |
| `concurrency`   | integer  | Number of machines to remove concurrently. Default: `3`. |
| `max_retries`   | integer  | Maximum retry attempts per machine. Default: `3`. |
| `retry_backoff` | duration | Base backoff duration between retries (multiplied by attempt number). Default: `5s`. |

> [!note]
> The drain operation uses the global [`shutdown_timeout`](#the-global-section) setting.
> The default timeout of 30 seconds is usually too short for draining machines.
> When you turn on shutdown drain, increase `shutdown_timeout` to allow enough time
> for all machines to be removed. A minimum of 5 minutes is recommended, but larger
> pools may require longer timeouts. The runner logs a warning if the timeout is
> too short.

Example:

```toml
concurrent = 10
check_interval = 0
shutdown_timeout = 600  # 10 minutes - required for draining machines

[machine]
  [machine.shutdown_drain]
    enabled = true
    concurrency = 5
    max_retries = 3
    retry_backoff = "5s"

[[runners]]
  name = "my-runner"
  url = "https://gitlab.example.com/"
  token = "xxx"
  executor = "docker+machine"

  [runners.machine]
    IdleCount = 5
    IdleTime = 600
    MachineName = "auto-scale-%s"
    MachineDriver = "google"
    MachineOptions = ["google-project=my-project", "google-zone=us-central1-a"]
```

### The `[machine.heartbeat]` section

Configures the liveness label refreshes turned on by
[`HeartbeatInterval`](#the-runnersmachine-section). The concurrency bound is
global because label writes from all runners share the cloud provider's
API quota.

| Parameter     | Type    | Description |
|---------------|---------|-------------|
| `concurrency` | integer | Maximum concurrent label refreshes across all runners. Default: `5`. |

Example:

```toml
[machine]
  [machine.heartbeat]
    concurrency = 5
```

## The `[session_server]` section

To interact with jobs, specify the `[session_server]` section
at the root level, outside the `[[runners]]` section.
Configure this section once for all runners, not for each individual runner.

```toml
# Example `config.toml` file with session server configured

concurrent = 100 # A global setting for job concurrency that applies to all runner sections defined in this `config.toml` file
log_level = "warning"
log_format = "runner"
check_interval = 3 # Value in seconds

[session_server]
  listen_address = "[::]:8093" # Listen on all available interfaces on port `8093`
  advertise_address = "runner-host-name.tld:8093"
  session_timeout = 1800
```

When you configure the `[session_server]` section:

- For `listen_address` and `advertise_address`, use the format `host:port`, where `host`
  is the IP address (`127.0.0.1:8093`) or domain (`my-runner.example.com:8093`). The
  runner uses this information to create a TLS certificate for a secure connection.
- Ensure that GitLab can connect to the IP address and port defined in `listen_address` or `advertise_address`.
- Ensure that `advertise_address` is a public IP address, unless you have enabled the application setting, [`allow_local_requests_from_web_hooks_and_services`](https://docs.gitlab.com/api/settings/#available-settings).

| Setting             | Description |
|---------------------|-------------|
| `listen_address`    | An internal URL for the session server. |
| `advertise_address` | The URL to access the session server. GitLab Runner exposes it to GitLab. If not defined, `listen_address` is used. |
| `session_timeout`   | Number of seconds the session can stay active after the job completes. The timeout blocks the job from finishing. Default is `1800` (30 minutes). |

To disable the session server and terminal support, delete the `[session_server]` section.

> [!note]
> When your runner instance is already running, you might need to execute `gitlab-runner restart` for the changes in the `[session_server]` section to be take effect.

If you are using the GitLab Runner Docker image, you must expose port `8093` by
adding `-p 8093:8093` to your [`docker run` command](../install/docker.md).

## The `[[runners]]` section

Each `[[runners]]` section defines one runner.

| Setting                               | Description                                                                                                                                                                                                                                                                                                                                                                                                 |
| ------------------------------------- |-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `name`                                | The runner's description. Informational only.                                                                                                                                                                                                                                                                                                                                                               |
| `url`                                 | GitLab instance URL. Supports environment variable expansion (for example, `$GITLAB_URL` or `${GITLAB_URL}`).                                                                                                                                                                                                                                                                                               |
| `token`                               | The runner's authentication token, which is obtained during runner registration. [Not the same as the registration token](https://docs.gitlab.com/api/runners/#registration-and-authentication-tokens). Supports environment variable expansion (for example, `$RUNNER_TOKEN` or `${RUNNER_TOKEN}`).                                                                                                        |
| `tls-ca-file`                         | When using HTTPS, file that contains the certificates to verify the peer. See [Self-signed certificates or custom Certification Authorities documentation](tls-self-signed.md).                                                                                                                                                                                                                             |
| `tls-cert-file`                       | When using HTTPS, file that contains the certificate to authenticate with the peer.                                                                                                                                                                                                                                                                                                                         |
| `tls-key-file`                        | When using HTTPS, file that contains the private key to authenticate with the peer.                                                                                                                                                                                                                                                                                                                         |
| `allow_http2`                         | When using HTTPS, enable or disable HTTP/2 for GitLab API requests. Disabled by default (`false`). Set to `true` to use HTTP/2 transport.                                                                                                                                                                                                                                     |
| `limit`                               | Limit how many jobs can be handled concurrently by this registered runner. `0` (default) means do not limit. `concurrency` is also accepted as an alias for `limit`. If both are specified, `limit` takes precedence. View how this setting works with the [Docker Machine](autoscale.md#limit-the-number-of-vms-created-by-the-docker-machine-executor), [Instance](../executors/instance.md), and [Docker Autoscaler](../executors/docker_autoscaler.md#example-aws-autoscaling-for-1-job-per-instance) executors. |
| `executor`                            | The environment or command processor on the host operating system that the runner uses to run a CI/CD job. For more information, see [executors](../executors/_index.md).                                                                                                                                                                                                                                   |
| `shell`                               | Name of shell to generate the script. Default value is [platform dependent](../shells/_index.md).                                                                                                                                                                                                                                                                                                           |
| `builds_dir`                          | Absolute path to a directory where builds are stored in the context of the selected executor. For example, locally, Docker, or SSH.                                                                                                                                                                                                                                                                         |
| `cache_dir`                           | Absolute path to a directory where build caches are stored in context of selected executor. For example, locally, Docker, or SSH. If the `docker` executor is used, this directory needs to be included in its `volumes` parameter.                                                                                                                                                                         |
| `environment`                         | Append or overwrite environment variables.                                                                                                                                                                                                                                                                                                                                                                  |
| `allowed_docker_credential_helpers`   | Allowlist of Docker credential helpers that a job-supplied `DOCKER_AUTH_CONFIG` can execute on the runner host. Each helper maps to the registry glob patterns it can serve. By default, the runner runs no job-supplied helper. Applies to the Docker, Docker Autoscaler, Docker Machine, and Kubernetes executors. For more information, see [restrict Docker credential helpers](#restrict-docker-credential-helpers).                   |
| `request_concurrency`                 | Limit number of concurrent requests for new jobs from GitLab. Default is `1`. For more information about how `concurrency` , `limit`, and `request_concurrency` interact to control job flow, see the [KB article on GitLab Runner concurrency tuning](https://support.gitlab.com/hc/en-us/articles/21324350882076-GitLab-Runner-Concurrency-Tuning-Understanding-request-concurrency).                     |
| `strict_check_interval`               | Under normal operation, when a runner polls for jobs and receives a job, it immediately re-polls for jobs until the number of jobs being processed matches `concurrent` or `limit`, or until no jobs are available. When you turn on `strict_check_interval`, the runner disables this faster-than-`check_interval` re-polling loop and strictly respects `check_interval`. Default is `false`.             |
| `output_limit`                        | Maximum build log size in kilobytes. Default is `4096` (4 MB).                                                                                                                                                                                                                                                                                                                                              |
| `pre_get_sources_script`              | Commands to be executed on the runner before updating the Git repository and updating submodules. Use it to adjust the Git client configuration first, for example. To insert multiple commands, use a (triple-quoted) multi-line string or `\n` character.                                                                                                                                                 |
| `post_get_sources_script`             | Commands to be executed on the runner after updating the Git repository and updating submodules. To insert multiple commands, use a (triple-quoted) multi-line string or `\n` character.                                                                                                                                                                                                                    |
| `pre_build_script`                    | Commands to be executed on the runner before executing the job. Runs in the same shell context as `before_script`, `script`, and `post_build_script`. If `pre_build_script` fails, the remaining commands in that context are skipped, but `after_script` still runs. To insert multiple commands, use a (triple-quoted) multi-line string or `\n` character.                                               |
| `post_build_script`                   | Commands to be executed on the runner after executing the job. Runs in the same shell context as `pre_build_script`, `before_script`, and `script`. If any of those fail, `post_build_script` is skipped. `after_script` runs in a separate shell context and is not affected by `post_build_script`. To insert multiple commands, use a (triple-quoted) multi-line string or `\n` character.               |
| `clone_url`                           | Overwrite the URL for the GitLab instance. Used only if the runner can't connect to the GitLab URL.                                                                                                                                                                                                                                                                                                         |
| `api_url`                             | URL the runner manager uses for GitLab API requests (job requests, job updates, log patches, token verification). Defaults to `url`. Does not affect Git clones or artifact uploads and downloads in the job. Supports environment variable expansion.                                                                                                                                                      |
| `job_router_url`                      | (Experiment) URL of the Job Router (GitLab Relay) the runner manager requests jobs from when the `FF_USE_JOB_ROUTER` [feature flag](feature-flags.md) is enabled, for example, `grpcs://kas.example.com:8150`. The runner still asks GitLab whether the Job Router is enabled, but connects to this URL instead of the one GitLab advertises. Supports environment variable expansion.                       |
| `debug_trace_disabled`                | Disables [debug tracing](https://docs.gitlab.com/ci/variables/variables_troubleshooting/#enable-debug-logging). When set to `true`, the debug log (trace) remains disabled even if `CI_DEBUG_TRACE` is set to `true`.                                                                                                                                                                                                                 |
| `clean_git_config`                    | Cleans the Git configuration. For more information, see [Cleaning Git configuration](#cleaning-git-configuration).                                                                                                                                                                                                                                                                                          |
| `use_git_packfile_uris`               | When set to `true`, the Git `fetch.uriProtocols` configuration option is set to `https`, which allows the Git client to download packfiles that the server offers as URIs, offloading part of the fetch to object storage. Defaults to `false`. This setting is a default for jobs on the runner, not an enforced policy. Jobs can still override `fetch.uriProtocols`, for example with the `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_<n>`, and `GIT_CONFIG_VALUE_<n>` variables. Has no effect unless the GitLab instance serves packfile URIs and the client runs a Git version that supports them. If either condition is not met, Git falls back to a regular fetch. |
| `referees`                            | Extra job monitoring workers that pass their results as job artifacts to GitLab.                                                                                                                                                                                                                                                                                                                            |
| `unhealthy_requests_limit`            | The number of `unhealthy` responses to new job requests after which a runner worker is disabled.                                                                                                                                                                                                                                                                                                            |
| `unhealthy_interval`                  | Maximum duration that a runner worker is disabled after it exceeds the unhealthy requests limit. The first disable lasts 30 seconds and grows with jitter on each failed re-check, up to this value. `0` never disables the worker. Supports syntax like `3600 s` and `1 h 30 min`.                                                                                                                                                                                                                                                      |
| `job_status_final_update_retry_limit` | The maximum number of times GitLab Runner can retry to push the final job status to the GitLab instance. If GitLab Runner cannot send the job log, it sends the final job status in a separate retry round of the same size. In the worst case, the runner retries up to twice this limit.                                                                                                                                |
| `prepare_timeout`                     | Maximum duration allowed for the `prepare` stage (executor initialization and shell environment setup). Accepts a duration string such as `30s` or `1h30m`. If unset, zero, or greater than the job timeout, defaults to the job timeout. For more information, see [prepare stage timeout](#prepare-stage-timeout).                                                                                        |
| `get_sources_timeout`                 | Maximum duration allowed for the `get_sources` stage (cloning or fetching the project repository, including submodules). Accepts a duration string such as `30s` or `1h30m`. If unset, zero, or greater than the job timeout, defaults to the job timeout. For more information, see [get sources timeout](#get-sources-timeout).                                                                          |
| `runtime_environment_ttl`             | (Experiment) Maximum age of a suspended job environment, counted from when its first job was prepared. When the environment is created, the runner records its expiry on it. Suspends and resumes do not reset the expiry, and changing this value affects only environments created afterward. The runner refuses to resume an environment past its expiry, and a cleanup loop removes suspended environments a few minutes after they pass it. Accepts a duration string such as `72h`. If unset or zero, defaults to `168h` (7 days). Values above `720h` (30 days) prevent the runner from starting. Requires the `FF_SUSPENDABLE_ENVIRONMENTS` [feature flag](feature-flags.md) in the runner configuration. |

Example:

```toml
[[runners]]
  name = "example-runner"
  url = "http://gitlab.example.com/"
  token = "TOKEN"
  limit = 0
  executor = "docker"
  builds_dir = ""
  shell = ""
  environment = ["ENV=value", "LC_ALL=en_US.UTF-8"]
  clone_url = "http://gitlab.example.local"
```

### Use environment variables for sensitive values

You can use environment variables in the `token` and `url` fields to avoid
storing sensitive values directly in the configuration file. Both `$VAR` and
`${VAR}` syntax are supported.

```toml
[[runners]]
  name = "runner-1"
  url = "$GITLAB_URL"
  token = "${RUNNER_TOKEN_1}"
  executor = "docker"

[[runners]]
  name = "runner-2"
  url = "$GITLAB_URL"
  token = "${RUNNER_TOKEN_2}"
  executor = "docker"
```

This is useful for:

- Kubernetes deployments where tokens are mounted from secrets
- Docker deployments where tokens are passed as environment variables
- Avoiding secrets in version-controlled configuration files

### Legacy `/ci` URL suffix

{{< history >}}

- Deprecated in [GitLab Runner 1.0.0](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/289).
- Warning added in GitLab Runner 18.7.0.

{{< /history >}}

In versions of GitLab Runner before 1.0.0, the runner URL was configured with a `/ci` suffix,
such as `url = "https://gitlab.example.com/ci"`. This suffix is no longer required and should be removed
from your configuration.

If your `config.toml` contains a URL with the `/ci` suffix, GitLab Runner automatically strips it when
processing the configuration. However, you should update your configuration file to remove the suffix to
avoid potential issues.

#### Known issues

- Git submodule authentication failures: When `GIT_SUBMODULE_FORCE_HTTPS=true` is set, submodules might fail
  to clone with authentication errors like `fatal: could not read Username for 'https://gitlab.example.com': terminal prompts disabled`.
  This issue occurs because the `/ci` suffix interferes with Git URL rewriting rules. For more details, see
  [issue 581678](https://gitlab.com/gitlab-org/gitlab/-/work_items/581678#note_2934077238).

**Problematic configuration**:

```toml
[[runners]]
  name = "legacy-runner"
  url = "https://gitlab.example.com/ci"  # Remove the /ci suffix
  token = "TOKEN"
  executor = "docker"
```

**Corrected configuration**:

```toml
[[runners]]
  name = "legacy-runner"
  url = "https://gitlab.example.com"  # /ci suffix removed
  token = "TOKEN"
  executor = "docker"
```

When GitLab Runner starts with a URL containing the `/ci` suffix, it logs a warning message:

```plaintext
WARNING: The runner URL contains a legacy '/ci' suffix. This suffix is deprecated and should be
removed from the configuration. Git submodules may fail to clone with authentication errors if this
suffix is present. Please update the 'url' field in your config.toml to remove the '/ci' suffix.
See https://docs.gitlab.com/runner/configuration/advanced-configuration/#legacy-ci-url-suffix for more information.
```

To resolve this warning, edit your `config.toml` file and remove the `/ci` suffix from the `url` field.

### How `clone_url` works

When the GitLab instance is available at a URL that the runner can't use,
you can configure a `clone_url`.

For example, a firewall might prevent the runner from reaching the URL.
If the runner can reach the node on `192.168.1.23`, set the `clone_url` to `http://192.168.1.23`.

If the `clone_url` is set, the runner constructs a clone URL in the form
of `http://gitlab-ci-token:s3cr3tt0k3n@192.168.1.23/namespace/project.git`.

> [!note]
> `clone_url` does not affect Git LFS endpoints or artifact uploads or downloads.

The runner uses up to four URLs for a `[[runners]]` entry:

- `url`: the GitLab instance URL. Identifies the runner, and the job uses it for
  artifact uploads and downloads and as the fallback when `clone_url` is not set.
- `clone_url`: used by the job for Git clone and fetch.
- `api_url`: used by the runner manager for GitLab API requests, such as requesting jobs,
  updating job status, sending job logs, and uploading [referee](#the-runnersreferees-section) results. Defaults to `url`. Set `api_url` when the manager
  reaches the GitLab API through a different network path than the jobs, for example a private
  endpoint that should not handle Git or artifact traffic.
- `job_router_url`: used by the runner manager to request jobs through the Job Router (GitLab Relay)
  when the `FF_USE_JOB_ROUTER` [feature flag](feature-flags.md) is enabled. By default the manager
  connects to the address GitLab advertises. Set `job_router_url` when the manager should reach the
  Job Router through a different network path, for example a private endpoint. GitLab still decides
  whether the Job Router is enabled, and the job's certificate data is unaffected. The runner looks
  for certificates for the `job_router_url` host in the
  [certificate directory](tls-self-signed.md#supported-options-for-self-signed-certificates-targeting-the-gitlab-server),
  as it does for the advertised address; `tls-ca-file`, `tls-cert-file`, and `tls-key-file` take
  precedence when set. This setting is an experiment and might change or be removed in any release.

The `tls-ca-file`, `tls-cert-file`, and `tls-key-file` settings apply to `url`, `api_url`, and `job_router_url`.
When `api_url` is not set, the job receives the certificate chain of the server that answered
the job request in `CI_SERVER_TLS_CA_FILE`, as described in
[Git cloning](tls-self-signed.md#git-cloning). When `api_url` is set, that chain belongs to the
`api_url` host and is not passed to the job. The job instead receives, in this order:

- The contents of `tls-ca-file`, if configured. The file must then contain the certificate
  authorities for both `url` and `api_url`.
- The certificate for the `url` host from the [predefined certificate directory](tls-self-signed.md#supported-options-for-self-signed-certificates-targeting-the-gitlab-server),
  for example `/etc/gitlab-runner/certs/gitlab.example.com.crt`, if present. The certificate for
  the `api_url` host in the same directory is used by the runner manager only.
- Nothing. The job verifies `url` against its own system certificates.

#### Modify Git LFS endpoints

To modify [Git LFS](https://docs.gitlab.com/topics/git/lfs/) endpoints, set `pre_get_sources_script` in one of the following files:

- `config.toml`:

  ```toml
  pre_get_sources_script = "mkdir -p $RUNNER_TEMP_PROJECT_DIR/git-template; git config -f $RUNNER_TEMP_PROJECT_DIR/git-template/config lfs.url https://<alternative-endpoint>"
  ```

- `.gitlab-ci.yml`:

  ```yaml
  default:
    hooks:
      pre_get_sources_script:
        - mkdir -p $RUNNER_TEMP_PROJECT_DIR/git-template
        - git config -f $RUNNER_TEMP_PROJECT_DIR/git-template/config lfs.url https://localhost
  ```

### How `unhealthy_requests_limit` and `unhealthy_interval` works

When the GitLab instance rejects a job request with a `403` `unhealthy_requests_limit`
times in a row (for example, an expired token or authentication failing during a version
upgrade), the runner worker stops requesting jobs. Running jobs are not affected.
Connection errors do not count. The runner keeps requesting at `check_interval`
and resumes as soon as the instance is reachable.

The worker is disabled for 30 seconds, then sends one request. If that request
fails, the worker is disabled again for a random duration between 30 seconds and
twice the previous maximum, up to `unhealthy_interval`.
A successful request enables the worker and resets the backoff. After a short
failure the next request is 30 seconds away. After a long one the wait has grown
towards `unhealthy_interval`, so with the default of one hour the worker resumes
job processing at most one hour after the instance accepts requests again.
Set `unhealthy_interval` to `0` to never disable the worker.

While a worker is disabled, the `gitlab_runner_worker_healthy` metric is `0`.

To change the longest time a runner can stay idle, change the `unhealthy_interval` setting.

To change the number of failed requests before the worker is disabled, change the
`unhealthy_requests_limit` setting.
For more information, see [How `check_interval` works](#how-check_interval-works).

### Prepare stage timeout

{{< history >}}

- [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/work_items/26583) in GitLab Runner 19.0.0.

{{< /history >}}

The `prepare_timeout` setting limits how long the runner spends on execution environment preparation
before it runs your job scripts. The prepare stage covers two phases:

1. **Executor initialization** (`prepare_executor`): The runner sets up the execution environment,
   such as starting a Docker container, scheduling a Kubernetes pod, or connecting over SSH.
1. **Shell environment setup** (`prepare_script`): The runner generates and runs a script to
   initialize the shell environment (such as PATH, working directories, and shell functions)
   needed for subsequent job stages.

If the prepare stage exceeds `prepare_timeout`, the job fails immediately. Subsequent stages
(`get_sources`, `restore_cache`, `script`, and so on) are not bounded by `prepare_timeout`.
They use the overall job timeout instead.

**Default behavior**: If `prepare_timeout` is not set, is `0`, or exceeds
the job timeout, the runner uses the job timeout for the prepare stage.

#### When to set `prepare_timeout`

Set `prepare_timeout` when slow or unresponsive environment initialization might consume the
entire job timeout before any job work begins. Common scenarios include:

- **Docker image pulls**: If a container registry is slow or unreachable, image pulls can hang for
  the full job timeout. On busy runners, stalled pulls fill all available job slots and prevent new
  jobs from starting. `prepare_timeout` fails these jobs quickly to free runner capacity.
- **Custom or HPC executors**: When the executor must wait for an external resource scheduler to
  allocate capacity (like an HPC job queue), startup can be unpredictable and potentially
  very long. Without `prepare_timeout`, stalled jobs hold runner slots for the full job timeout.

#### Example configuration

```toml
[[runners]]
  name = "my-runner"
  url = "https://gitlab.example.com/"
  token = "TOKEN"
  executor = "docker"
  prepare_timeout = "5m"
```

For equivalent control over the source-fetching stage, see [`get_sources_timeout`](#get-sources-timeout).

### Get sources timeout

{{< history >}}

- [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/work_items/39426) in GitLab Runner 19.1.0.

{{< /history >}}

The `get_sources_timeout` setting limits how long the runner spends in the `get_sources` stage,
which clones or fetches the project repository (including submodules).

If the `get_sources` stage exceeds `get_sources_timeout`, the job fails immediately. Subsequent
stages (`restore_cache`, `download_artifacts`, `script`) are not bounded by
`get_sources_timeout`. They use the overall job timeout instead.

**Default behavior**: If `get_sources_timeout` is not set, is `0`, or exceeds
the job timeout, the runner uses the job timeout for the `get_sources` stage.

#### When to set `get_sources_timeout`

Set `get_sources_timeout` when slow or unresponsive network conditions might consume the entire
job timeout before the repository fetch completes. Common scenarios include:

- **Hung Git clones over flaky networks**: If a remote or its intermediate network becomes slow or
  unreachable during a clone or fetch, the operation can hang for the full job timeout. On busy
  runners, stalled jobs fill all available slots and prevent new jobs from starting.
  `get_sources_timeout` fails these jobs quickly to free runner capacity.
- **Hung submodule fetches**: Submodules often reference repositories on other hosts (different
  domains, third-party services). When one of those hosts is slow or unreachable, the
  `get_sources` stage stalls. A bounded timeout prevents a single bad submodule
  host from holding a runner slot for the full job timeout.

#### Example configuration

```toml
[[runners]]
  name = "my-runner"
  url = "https://gitlab.example.com/"
  token = "TOKEN"
  executor = "docker"
  get_sources_timeout = "5m"
```

For equivalent control over the executor preparation stage, see also [`prepare_timeout`](#prepare-stage-timeout).

### The `[runners.experimental.boot_verify]` section

{{< details >}}

- Status: Experiment

{{< /details >}}

The `boot_verify` section runs a synthetic job through the runner at process
startup, before the runner reports `/health/ready`. If the job fails, the runner
exits non-zero so the orchestrator restarts it. This behavior catches a runner that can
authenticate but cannot provision or dispatch work, which the default liveness
and readiness probes miss. The check runs once per process start and is not
re-run on config reload.

For `docker+machine` runners with [warm-up](#warm-up) enabled,
`/health/ready` also waits until the warm-up pool is built. The response body
says what the endpoint is waiting on (`boot-verify pending` or
`warm-up: booted 61/120 (<runner>)`). The endpoint reports ready when
`WarmupDuration` has passed even if the pool is short, so a startup probe does
not restart the container over a slow cloud provider. Once ready, the endpoint
does not go back to `503`.

| Parameter             | Type     | Description |
|-----------------------|----------|-------------|
| `enabled`             | boolean  | Run the startup canary for this runner. Default: `false`. |
| `timeout`             | duration | Deadline for the canary. Supports values like `5m` or `90s`. Default: `5m`. |
| `acquire_min_backoff` | duration | Minimum backoff between executor acquire retries. Default: `1s`. |
| `acquire_max_backoff` | duration | Maximum backoff between executor acquire retries. Default: `10s`. |
| `verify_auth`         | boolean  | Verify from the runner manager that the runner token authenticates against the GitLab server, before the synthetic job runs. Any failure fails the canary. Default: `false`. |
| `verify_server_url`   | boolean  | Probe the Git HTTP endpoint under the runner's `clone_url` (falling back to `url`) from the job environment. Any HTTP response passes. Connection and TLS failures fail the canary. Default: `false`. |
| `verify_server_url_insecure` | boolean | Skip TLS certificate verification in the server URL probe. Default: `false`. |
| `verify_cache`        | boolean  | Write a canary object to the configured cache and read it back from the job environment. Skipped when no cache is configured. Default: `false`. |
| `verify_commands`     | array    | Commands appended to the canary job's script, run in the job container with the runner's configured devices and volumes. The commands must be runnable on the runner's default image. The first failure fails the canary. Default: empty. |
| `verify_helper_version` | boolean | Check that the helper binary version from the job environment matches the runner's version. Fails the canary on a mismatch, or on helper images too old to carry the check. Default: `false`. |

> [!note]
> The synthetic job runs on the runner's default image, so the `docker` and
> `kubernetes` executors must have a default image configured.
>
> The probes run through the helper binary and need a helper image of the
> same version as the runner. The server URL probe verifies TLS against the
> runner's `tls-ca-file` chain when configured. Otherwise, it verifies against
> the system roots. The cache probe leaves one small object for each start under
> `boot-verify/<runner short token>/`. Expire these objects with the bucket's
> lifecycle policy.

Example:

```toml
[[runners]]
  name = "my-runner"
  url = "https://gitlab.example.com/"
  token = "TOKEN"
  executor = "kubernetes"

  [runners.experimental.boot_verify]
    enabled = true
    timeout = "5m"
    acquire_min_backoff = "1s"
    acquire_max_backoff = "10s"
    verify_auth = true
    verify_server_url = true
    verify_cache = true
    verify_commands = ["LD_LIBRARY_PATH=/usr/local/nvidia/lib64 /usr/local/nvidia/bin/nvidia-smi"]
    verify_helper_version = true
```

## The executors

The following executors are available.

| Executor            | Required configuration                                                  | Where jobs run |
|---------------------|-------------------------------------------------------------------------|----------------|
| `shell`             |                                                                         | Local shell. The default executor. |
| `docker`            | `[runners.docker]` and [Docker Engine](https://docs.docker.com/engine/) | A Docker container. |
| `docker-windows`    | `[runners.docker]` and [Docker Engine](https://docs.docker.com/engine/) | A Windows Docker container. |
| `ssh`               | `[runners.ssh]`                                                         | SSH, remotely. |
| `parallels`         | `[runners.parallels]` and `[runners.ssh]`                               | Parallels VM, but connect with SSH. |
| `virtualbox`        | `[runners.virtualbox]` and `[runners.ssh]`                              | VirtualBox VM, but connect with SSH. |
| `docker+machine`    | `[runners.docker]` and `[runners.machine]`                              | Like `docker`, but use [auto-scaled Docker machines](autoscale.md). |
| `kubernetes`        | `[runners.kubernetes]`                                                  | Kubernetes pods. |
| `docker-autoscaler` | `[docker-autoscaler]` and `[runners.autoscaler]`                        | Like `docker`, but uses autoscaled instances to run CI/CD jobs in containers. |
| `instance`          | `[docker-autoscaler]` and `[runners.autoscaler]`                        | Like `shell`, but uses autoscaled instances to run CI/CD jobs directly on the host instance. |

## The shells

CI/CD jobs run locally on the host machine when configured to use the shell executor. The supported operating system shells are:

| Shell        | Description |
|--------------|-------------|
| `bash`       | Generate Bash (Bourne-shell) script. All commands executed in Bash context. Default for all Unix systems. |
| `sh`         | Generate Sh (Bourne-shell) script. All commands executed in Sh context. The fallback for `bash` for all Unix systems. |
| `powershell` | Generate PowerShell script. All commands are executed in PowerShell Desktop context. Default shell for jobs on Windows with the `kubernetes` and `docker-windows` executors. |
| `pwsh`       | Generate PowerShell script. All commands are executed in PowerShell Core context. Default shell for new runner registration on Windows, and for jobs with the `shell` executor. |

When the `shell` option is set to `bash` or `sh`, Bash's [ANSI-C quoting](https://www.gnu.org/software/bash/manual/html_node/ANSI_002dC-Quoting.html) is used
to shell escape job scripts.

### Use a POSIX-compliant shell

In GitLab Runner 14.9 and later, [enable the feature flag](feature-flags.md) named
`FF_POSIXLY_CORRECT_ESCAPES` to use a POSIX-compliant shell (like `dash`).
When enabled, ["Double Quotes"](https://pubs.opengroup.org/onlinepubs/9699919799/utilities/V3_chap02.html#tag_18_02),
which is POSIX-compliant shell escaping mechanism, is used.

## The `[runners.docker]` section

The following settings define the Docker container parameters. These settings are applicable when the runner is configured to use the Docker executor.

[Docker-in-Docker](https://docs.gitlab.com/ci/docker/using_docker_build/#use-docker-in-docker) as a service, or any container runtime configured inside a job, does not inherit these parameters.

| Parameter                          | Example                                          | Description |
|------------------------------------|--------------------------------------------------|-------------|
| `allowed_images`                   | `["ruby:*", "python:*", "php:*"]`                | Wildcard list of images that can be specified in the `.gitlab-ci.yml` file. If not present, all images are allowed (equivalent to `["**"]`). Use with the [Docker](../executors/docker.md#restrict-docker-images-and-services) or [Kubernetes](../executors/kubernetes/_index.md#restrict-docker-images-and-services) executors. |
| `allowed_privileged_images`        |                                                  | Wildcard subset of `allowed_images` that runs in privileged mode when `privileged` is enabled. If not present, all images are allowed (equivalent to `["**"]`). Use with the [Docker](../executors/docker.md#restrict-docker-images-and-services) executors. |
| `allowed_pull_policies`            |                                                  | List of pull policies that can be specified in the `.gitlab-ci.yml` file or the `config.toml` file. If not specified, only the pull policies specified in `pull-policy` are allowed. Use with the [Docker](../executors/docker.md#allow-docker-pull-policies) executor. |
| `allowed_services`                 | `["postgres:9", "redis:*", "mysql:*"]`           | Wildcard list of services that can be specified in the `.gitlab-ci.yml` file. If not present, all images are allowed (equivalent to `["**"]`). Use with the [Docker](../executors/docker.md#restrict-docker-images-and-services) or [Kubernetes](../executors/kubernetes/_index.md#restrict-docker-images-and-services) executors. |
| `allowed_privileged_services`      |                                                  | Wildcard subset of `allowed_services` that is allowed to run in privileged mode, when `privileged` or `services_privileged` is enabled. If not present, all images are allowed (equivalent to `["**"]`). Use with the [Docker](../executors/docker.md#restrict-docker-images-and-services) executors. |
| `cache_dir`                        |                                                  | Directory where Docker caches should be stored. This path can be absolute or relative to current working directory. See `disable_cache` for more information. |
| `cap_add`                          | `["NET_ADMIN"]`                                  | Add additional Linux capabilities to the container. Has no effect when the container runs in privileged mode. See [capabilities in privileged mode](#capabilities-in-privileged-mode). |
| `services_cap_add`                 | `["NET_ADMIN"]`                                  | Add additional Linux capabilities to service containers. If unset (default), services use the Docker default capability set. Has no effect when a service runs in privileged mode. See [capabilities in privileged mode](#capabilities-in-privileged-mode). [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/7209) in GitLab Runner 19.4. |
| `cap_drop`                         | `["DAC_OVERRIDE"]`                               | Drop additional Linux capabilities from the container. Has no effect when the container runs in privileged mode. See [capabilities in privileged mode](#capabilities-in-privileged-mode). |
| `services_cap_drop`                | `["ALL"]`                                        | Drop Linux capabilities from service containers. If unset (default), services use the Docker default capability set. Has no effect when a service runs in privileged mode. See [capabilities in privileged mode](#capabilities-in-privileged-mode). [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/7209) in GitLab Runner 19.4. |
| `cpuset_cpus`                      | `"0,1"`                                          | The control group's `CpusetCpus`. A string. |
| `cpuset_mems`                      | `"0,1"`                                          | The control group's `CpusetMems`. A string. |
| `cpu_shares`                       |                                                  | Number of CPU shares used to set relative CPU usage. Default is `1024`. |
| `cpus`                             | `"2"`                                            | Number of CPUs (available in Docker 1.13 or later). A string. |
| `devices`                          | `["/dev/net/tun"]`                               | Share additional host devices with the container. |
| `device_cgroup_rules`              |                                                  | Custom device `cgroup` rules (available in Docker 1.28 or later). |
| `disable_cache`                    |                                                  | The Docker executor has two levels of caching: a global one (like any other executor) and a local cache based on Docker volumes. This configuration flag acts only on the local one which disables the use of automatically created (not mapped to a host directory) cache volumes. In other words, it only prevents creating a container that holds temporary files of builds, it does not disable the cache if the runner is configured in [distributed cache mode](speed_up_job_execution.md#use-a-distributed-cache). |
| `disable_entrypoint_overwrite`     |                                                  | Disable the image entrypoint overwriting. |
| `dns`                              | `["8.8.8.8"]`                                    | A list of DNS servers for the container to use. Must be valid IP addresses. Invalid values fail the job during the prepare stage. Validation [introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/6947) in GitLab 19.2.|
| `dns_search`                       |                                                  | A list of DNS search domains. |
| `extra_hosts`                      | `["other-host:127.0.0.1"]`                       | Hosts that should be defined in container environment. |
| `gpus`                             |                                                  | GPU devices for Docker container. Uses the same format as the `docker` CLI. View details in the [Docker documentation](https://docs.docker.com/engine/containers/resource_constraints/#gpu). Requires [configuration to enable GPUs](gpus.md#docker-executor). |
| `group_add`                        | `["docker"]`                                     | Add additional groups for the container process to run. |
| `helper_image`                     |                                                  | (Advanced) [The default helper image](#helper-image) used to clone repositories and upload artifacts. |
| `helper_image_flavor`              |                                                  | Sets the helper image flavor (`alpine`, `alpine-latest`, `ubi-fips` or `ubuntu`). Defaults to `alpine`. The `alpine` flavor uses the same version as `alpine-latest`. |
| `helper_image_autoset_arch_and_os` |                                                  | Uses the underlying OS to set the Helper Image architecture and OS. |
| `host`                             |                                                  | Custom Docker endpoint. Default is `DOCKER_HOST` environment or `unix:///var/run/docker.sock`. |
| `hostname`                         |                                                  | Custom hostname for the Docker container. |
| `image`                            | `"ruby:3.3"`                                     | The image to run jobs with. |
| `links`                            | `["mysql_container:mysql"]`                      | Containers that should be linked with container that runs the job. |
| `log_options`                      | `{"env": "GITLAB_CI_JOB_ID,GITLAB_CI_JOB_NAME", "labels": "com.gitlab.gitlab-runner.type"}` | Log driver options for Docker containers that use the `json-file` log driver. Only `env` and `labels` options are allowed. For more information, see [Docker log options](#docker-log-options). |
| `memory`                           | `"128m"`                                         | The memory limit. A string. |
| `memory_swap`                      | `"256m"`                                         | The total memory limit. A string. |
| `memory_reservation`               | `"64m"`                                          | The memory soft limit. A string. |
| `network_mode`                     |                                                  | Add container to a custom network. |
| `mac_address`                      | `92:d0:c6:0a:29:33`                              | Container MAC address. Must be a valid MAC address. An invalid value fails the job during the prepare stage. Validation [introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/6947) in GitLab 19.2. |
| `oom_kill_disable`                 |                                                  | If an out-of-memory (`OOM`) error occurs, do not terminate processes in a container. |
| `oom_score_adjust`                 |                                                  | `OOM` score adjustment. Positive means terminate the processes earlier. |
| `privileged`                       | `false`                                          | Make the container run in privileged mode. Insecure. |
| `services_privileged`              |                                                  | Allow services to run in privileged mode. If unset (default) `privileged` value is used instead. Use with the [Docker](../executors/docker.md#allow-docker-pull-policies) executor. Insecure. |
| `pull_policy`                      |                                                  | The image pull policy: `never`, `if-not-present` or `always` (default). View details in the [pull policies documentation](../executors/docker.md#configure-how-runners-pull-images). You can also add [multiple pull policies](../executors/docker.md#set-multiple-pull-policies), [retry a failed pull](../executors/docker.md#retry-a-failed-pull), or [restrict pull policies](../executors/docker.md#allow-docker-pull-policies). |
| `runtime`                          |                                                  | The runtime for the Docker container. |
| `isolation`                        |                                                  | Container isolation technology (`default`, `hyperv` and `process`). Windows only. |
| `security_opt`                     |                                                  | Security options (--security-opt in `docker run`). Takes a list of `:` separated key/values. `systempaths` specification is not supported. For more information, see [issue 36810](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/36810). |
| `shm_size`                         | `300000`                                         | Shared memory size for images (in bytes). |
| `sysctls`                          |                                                  | The `sysctl` options. |
| `tls_cert_path`                    | On macOS `/Users/<username>/.boot2docker/certs`. | A directory where `ca.pem`, `cert.pem` or `key.pem` are stored and used to make a secure TLS connection to Docker. Use this setting with `boot2docker`. |
| `tls_verify`                       |                                                  | Enable or disable TLS verification of connections to the Docker daemon. Disabled by default. By default, GitLab Runner connects to the Docker Unix socket over SSH. The Unix socket does not support RTLS and communicates over HTTP with SSH to provide encryption and authentication. Enabling `tls_verify` is not typically needed and requires additional configuration. To enable `tls_verify`, the daemon must listen on a port (rather than the default Unix socket) and the GitLab Runner Docker host must use the address the daemon is listening on. |
| `user`                             |                                                  | Run all commands in the container as the specified user. |
| `userns_mode`                      |                                                  | The user namespace mode for the container and Docker services when user namespace remapping option is enabled. Available in Docker 1.10 or later. For details, see [Docker documentation](https://docs.docker.com/engine/security/userns-remap/#disable-namespace-remapping-for-a-container). |
| `ulimit`                           |                                                  | Ulimit values that are passed to the container. Uses the same syntax as the Docker `--ulimit` flag. |
| `volume_keep`                      |                                                  | When `true`, Docker volumes are not deleted when the runner cleans up a container after a job. Volumes accumulate on disk. The operator is responsible for periodic cleanup (for example, `docker volume prune` in a cron job). Use this setting in high-concurrency environments where volume removal blocks the Docker daemon. Default is `false`. |
| `volumes`                          | `["/data", "/home/project/cache"]`               | Additional volumes that should be mounted. Same syntax as the Docker `-v` flag. |
| `volumes_from`                     | `["storage_container:ro"]`                       | A list of volumes to inherit from another container in the form `<container name>[:<access_level>]`. Access level defaults to read-write, but can be manually set to `ro` (read-only) or `rw` (read-write). |
| `volume_driver`                    |                                                  | The volume driver to use for the container. |
| `wait_for_services_timeout`        | `30`                                             | How long to wait for Docker services. Set to `-1` to disable. Default is `30`. |
| `container_labels`                 |                                                  | A set of labels to add to each container created by the runner. The label value can include environment variables for expansion. |
| `services_limit`                   |                                                  | Set the maximum allowed services per job. `-1` (default) means there is no limit. |
| `service_cpuset_cpus`              |                                                  | String value containing the `cgroups CpusetCpus` to use for a service. |
| `service_cpu_shares`               |                                                  | Number of CPU shares used to set a service's relative CPU usage (default: [`1024`](https://docs.docker.com/engine/containers/resource_constraints/#cpu)). |
| `service_cpus`                     |                                                  | String value of the number of CPUs for a service. Available in Docker 1.13 or later. |
| `service_gpus`                     |                                                  | GPU devices for Docker container. Uses the same format as the `docker` CLI. View details in the [Docker documentation](https://docs.docker.com/engine/containers/resource_constraints/#gpu). Requires [configuration to enable GPUs](gpus.md#docker-executor). |
| `service_memory`                   |                                                  | String value of the memory limit for a service. |
| `service_memory_swap`              |                                                  | String value of the total memory limit for a service. |
| `service_memory_reservation`       |                                                  | String value of the memory soft limit for a service. |

### Capabilities in privileged mode

Docker grants all Linux capabilities to a privileged container. The `cap_add`, `cap_drop`,
`services_cap_add`, and `services_cap_drop` settings do not change the capabilities of a container
that runs in privileged mode.

A build container runs in privileged mode when `privileged` is `true` and the image matches
`allowed_privileged_images`. A service container runs in privileged mode when the image matches
`allowed_privileged_services`, and either `services_privileged` is `true`, or `services_privileged`
is unset and `privileged` is `true`.

> [!note]
> To drop capabilities from a container, first make sure the container does not run in privileged
> mode. For example, `services_cap_drop = ["ALL"]` does not harden a service that still runs in
> privileged mode.

### The `[[runners.docker.services]]` section

Specify additional [services](https://docs.gitlab.com/ci/services/) to run with the job. For a list of available images, see the
[Docker Registry](https://hub.docker.com).
Each service runs in a separate container and is linked to the job.

| Parameter     | Example                            | Description |
|---------------|------------------------------------|-------------|
| `name`        | `"registry.example.com/svc1"`      | The name of the image to be run as a service. |
| `alias`       | `"svc1"`                           | Additional [alias name](https://docs.gitlab.com/ci/services/#available-settings-for-services) that can be used to access the service. |
| `entrypoint`  | `["entrypoint.sh"]`                | Command or script that should be executed as the container's entrypoint. The syntax is similar to the [Dockerfile ENTRYPOINT](https://docs.docker.com/reference/dockerfile/#entrypoint) directive, where each shell token is a separate string in the array. Introduced in [GitLab Runner 13.6](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/27173). |
| `command`     | `["executable","param1","param2"]` | Command or script that should be used as the container's command. The syntax is similar to the [Dockerfile CMD](https://docs.docker.com/reference/dockerfile/#cmd) directive, where each shell token is a separate string in the array. Introduced in [GitLab Runner 13.6](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/27173). |
| `environment` | `["ENV1=value1", "ENV2=value2"]`   | Append or overwrite environment variables for the service container. |

Example:

```toml
[runners.docker]
  host = ""
  hostname = ""
  tls_cert_path = "/Users/ayufan/.boot2docker/certs"
  image = "ruby:3.3"
  memory = "128m"
  memory_swap = "256m"
  memory_reservation = "64m"
  oom_kill_disable = false
  cpuset_cpus = "0,1"
  cpuset_mems = "0,1"
  cpus = "2"
  dns = ["8.8.8.8"]
  dns_search = [""]
  service_memory = "128m"
  service_memory_swap = "256m"
  service_memory_reservation = "64m"
  service_cpuset_cpus = "0,1"
  service_cpus = "2"
  services_limit = 5
  privileged = false
  group_add = ["docker"]
  cap_add = ["NET_ADMIN"]
  cap_drop = ["DAC_OVERRIDE"]
  devices = ["/dev/net/tun"]
  disable_cache = false
  wait_for_services_timeout = 30
  cache_dir = ""
  volumes = ["/data", "/home/project/cache"]
  extra_hosts = ["other-host:127.0.0.1"]
  shm_size = 300000
  volumes_from = ["storage_container:ro"]
  links = ["mysql_container:mysql"]
  allowed_images = ["ruby:*", "python:*", "php:*"]
  allowed_services = ["postgres:9", "redis:*", "mysql:*"]
  log_options = { env = "GITLAB_CI_JOB_ID,GITLAB_CI_JOB_NAME", labels = "com.gitlab.gitlab-runner.type" }
  [runners.docker.ulimit]
    "rtprio" = "99"
  [[runners.docker.services]]
    name = "registry.example.com/svc1"
    alias = "svc1"
    entrypoint = ["entrypoint.sh"]
    command = ["executable","param1","param2"]
    environment = ["ENV1=value1", "ENV2=value2"]
  [[runners.docker.services]]
    name = "redis:2.8"
    alias = "cache"
  [[runners.docker.services]]
    name = "postgres:9"
    alias = "postgres-db"
  [runners.docker.sysctls]
    "net.ipv4.ip_forward" = "1"
```

### Volumes in the `[runners.docker]` section

For more information about volumes, see the [Docker documentation](https://docs.docker.com/engine/storage/volumes/).

The following examples show how to specify volumes in the `[runners.docker]` section.

#### Example 1: Add a data volume

A data volume is a specially-designated directory in one or more containers
that bypasses the Union File System. Data volumes are designed to persist data,
independent of the container's lifecycle.

```toml
[runners.docker]
  host = ""
  hostname = ""
  tls_cert_path = "/Users/ayufan/.boot2docker/certs"
  image = "ruby:3.3"
  privileged = false
  disable_cache = true
  volumes = ["/path/to/volume/in/container"]
```

This example creates a new volume in the container at `/path/to/volume/in/container`.

#### Example 2: Mount a host directory as a data volume

When you want to store directories outside the container, you can mount
a directory from your Docker daemon's host into a container:

```toml
[runners.docker]
  host = ""
  hostname = ""
  tls_cert_path = "/Users/ayufan/.boot2docker/certs"
  image = "ruby:3.3"
  privileged = false
  disable_cache = true
  volumes = ["/path/to/bind/from/host:/path/to/bind/in/container:rw"]
```

This example uses `/path/to/bind/from/host` of the CI/CD host in the container at
`/path/to/bind/in/container`.

GitLab Runner 11.11 and later [mount the host directory](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/1261)
for the defined [services](https://docs.gitlab.com/ci/services/) as
well.

### Docker log options

The `log_options` parameter allows you to configure Docker container log options for the `json-file` log driver.
For security and compatibility reasons, only the `env` and `labels` options are supported.

#### Supported log options

- `env`: Comma-separated list of environment variable names to include in log entries
- `labels`: Comma-separated list of container label names to include in log entries

#### Configuration examples

The following are some configuration examples:

```toml
[[runners]]
  [runners.docker]
    # Include specific environment variables in logs
    log_options = { env = "GITLAB_CI_JOB_ID,GITLAB_CI_JOB_NAME,CI_PIPELINE_ID" }
```

```toml
[[runners]]
  [runners.docker]
    # Include container labels in logs
    log_options = { labels = "com.gitlab.gitlab-runner.type" }
```

```toml
[[runners]]
  [runners.docker]
    # Include both environment variables and labels
    log_options = { env = "GITLAB_CI_JOB_ID,GITLAB_CI_JOB_NAME", labels = "com.gitlab.gitlab-runner.type" }
```

#### Validation and error handling

GitLab Runner validates log options during executor preparation. If you specify unsupported options
such as `max-size`, `max-file`, or `compress`, the job fails immediately with a configuration error.

The log options apply to the main job container and any service containers defined in your CI/CD configuration.

For more information about Docker logging, see the [Docker `json-file` log driver documentation](https://docs.docker.com/engine/logging/drivers/json-file/).

### Use a private container registry

To use private registries as a source of images for your jobs, configure authorization
with the [CI/CD variable](https://docs.gitlab.com/ci/variables/) `DOCKER_AUTH_CONFIG`. You can set the variable in one of the following:

- The CI/CD settings of the project as the [`file` type](https://docs.gitlab.com/ci/variables/#use-file-type-cicd-variables)
- The `config.toml` file

Using private registries with the `if-not-present` pull policy may introduce
[security implications](../security/_index.md#usage-of-private-docker-images-with-if-not-present-pull-policy).
For more information about how pull policies work, see [Configure how runners pull images](../executors/docker.md#configure-how-runners-pull-images).

For more information about using private container registries, see:

- [Access an image from a private container registry](https://docs.gitlab.com/ci/docker/using_docker_images/#access-an-image-from-a-private-container-registry)
- [`.gitlab-ci.yml` keyword reference](https://docs.gitlab.com/ci/yaml/#image)

The steps performed by the runner can be summed up as:

1. The registry name is found from the image name.
1. If the value is not empty, the executor searches for the authentication
   configuration for this registry.
1. Finally, if an authentication corresponding to the specified registry is
   found, subsequent pulls makes use of it.

#### Support for GitLab integrated registry

GitLab sends credentials for its integrated
registry along with the job's data. These credentials are automatically
added to the registry's authorization parameters list.

After this step, authorization against the registry proceeds similarly to
configuration added with the `DOCKER_AUTH_CONFIG` variable.

In your jobs, you can use any image from your GitLab integrated
registry, even if the image is private or protected. For information on the images jobs have access to, read the
[CI/CD job token documentation](https://docs.gitlab.com/ci/jobs/ci_job_token/) documentation.

#### Precedence of Docker authorization resolving

As described earlier, GitLab Runner can authorize Docker against a registry by
using credentials sent in different way. To find a proper registry, the following
precedence is taken into account:

1. Credentials configured with `DOCKER_AUTH_CONFIG`.
1. Credentials configured locally on the GitLab Runner host with `~/.docker/config.json`
   or `~/.dockercfg` files (for example, by running `docker login` on the host).
1. Credentials sent by default with a job's payload (for example, credentials for the integrated
   registry described earlier).

The first credentials found for the registry are used. So for example,
if you add credentials for the integrated registry with the
`DOCKER_AUTH_CONFIG` variable, then the default credentials are overridden.

#### Restrict Docker credential helpers

{{< history >}}

- Introduced in GitLab Runner 19.4 and backported to GitLab Runner 19.3.2, 19.2.4, and 19.1.3.

{{< /history >}}

A `DOCKER_AUTH_CONFIG` value can reference
[Docker credential helpers](https://docs.gitlab.com/ci/docker/using_docker_images/#use-credential-helpers)
with the `credHelpers` and `credsStore` keys. Configure `allowed_docker_credential_helpers` in the
`[[runners]]` section. The setting applies to the Docker, Docker Autoscaler, Docker Machine,
and Kubernetes executors.

> [!warning]
> Credential helpers execute as binaries on the host where the runner manager runs, not in the
> job environment. The credentials they return come from that host's identity, for example, a
> cloud instance profile. A job that could execute any `docker-credential-*` binary on the runner
> manager for any registry could pull images with that identity. On shared runners, every job
> the runner executes would gain that access.

By default, GitLab Runner does not execute any credential helper referenced by a job-supplied
`DOCKER_AUTH_CONFIG`. Use the `allowed_docker_credential_helpers` setting to permit specific
helpers for specific registries:

```toml
[[runners]]
  [runners.allowed_docker_credential_helpers]
    "ecr-login" = ["<aws_account_id>.dkr.ecr.*.amazonaws.com"]
    "/usr/local/bin/docker-credential-gcloud" = ["europe-docker.pkg.dev/**"]
    "desktop" = ["docker.io"]
```

- Each key is a helper name as referenced in `credHelpers` or `credsStore`, or an absolute
  path to the helper binary. A bare name like `ecr-login` permits the
  `docker-credential-ecr-login` binary, resolved from the runner host's `PATH`. An absolute
  path pins the exact binary to execute instead of resolving it from `PATH`. The pinned file
  name must keep the `docker-credential-` prefix. Jobs reference a pinned helper by the name
  without the prefix and without any `.exe` extension, for example `ecr-login` for a pinned
  `docker-credential-ecr-login.exe`.
- Each value is a list of registry patterns the helper may provide credentials for, and must
  contain at least one pattern. Patterns use
  [`doublestar` glob syntax](https://github.com/bmatcuk/doublestar#patterns). The runner matches
  them against the registry key the job specifies in `credHelpers`, or the server URL a
  `credsStore` lists, not against the image name. Before matching, the runner normalizes that name:

  - For a name with an `http://` or `https://` scheme, the runner keeps only the host and port, in
    lowercase. The runner maps the Docker Hub host `index.docker.io` to `docker.io`. For example,
    `https://index.docker.io/v1/` becomes `docker.io`, and `https://registry.example.com:5000/v1/`
    becomes `registry.example.com:5000`.
  - Otherwise, the runner removes a trailing `/` and any image tag, and converts the hostname to
    lowercase. The path keeps its case. For example, `Registry.Example.com:5000/My/Repository:v1`
    becomes `registry.example.com:5000/My/Repository`.

  The runner converts only the hostname of a pattern to lowercase and matches the rest as written.
  Write patterns in the normalized form without a scheme or trailing `/`. For Docker Hub, use
  `docker.io`. A path-scoped pattern like `europe-docker.pkg.dev/<your_project>/**` matches only
  when the job's `credHelpers` key includes that path. The bare hostname key that
  `gcloud auth configure-docker` writes needs `europe-docker.pkg.dev` or `europe-docker.pkg.dev/**`.
  Use `"**"` to match any registry. When the runner skips a helper, the warning in the job log
  shows the normalized name to add.

  To match a registry that is an IPv6 literal, escape the square brackets. The glob syntax reads
  `[` and `]` as a character class, so an unescaped IPv6 address matches no registry. Use a TOML
  literal string, because a TOML basic string rejects the `\[` escape. For example, use
  `'\[2001:db8::1\]:5000'`, not `"[2001:db8::1]:5000"`.

If a `DOCKER_AUTH_CONFIG` references a credential helper that is not listed, the runner skips
that entry and logs a warning in the job log. The same applies to a listed helper used for a
registry that matches none of the helper's patterns. If an unlisted helper's binary is not
installed on the runner host, the skip is logged only at debug level. Other credentials in the
same `DOCKER_AUTH_CONFIG`, such as statically defined `auths` or permitted helpers, are still
used. A job fails only if an image it pulls requires a credential that was skipped.

For a `credsStore`, the helper must be listed. The runner asks the helper to list the registries it
holds, then requests the secret only for registries that match the helper's patterns. Secrets
for other registries are never retrieved.

This setting does not affect credential helpers referenced by the runner host's own
`~/.docker/config.json` or `~/.dockercfg` files. GitLab Runner treats those files as
operator-owned host configuration.

## The `[runners.parallels]` section

The following parameters are for Parallels.

| Parameter           | Description |
|---------------------|-------------|
| `base_name`         | Name of Parallels VM that is cloned. |
| `template_name`     | Custom name of Parallels VM linked template. Optional. |
| `disable_snapshots` | If disabled, the VMs are destroyed when the jobs are done. |
| `allowed_images`    | List of allowed `image`/`base_name` values, represented as regular expressions. See the [Overriding the base VM image](#overriding-the-base-vm-image) section for more details. |

Example:

```toml
[runners.parallels]
  base_name = "my-parallels-image"
  template_name = ""
  disable_snapshots = false
```

## The `[runners.virtualbox]` section

The following parameters are for VirtualBox. This executor relies on the
`vboxmanage` executable to control VirtualBox machines, so you have to adjust
your `PATH` environment variable on Windows hosts:
`PATH=%PATH%;C:\Program Files\Oracle\VirtualBox`.

| Parameter           | Explanation |
|---------------------|-------------|
| `base_name`         | Name of the VirtualBox VM that is cloned. |
| `base_snapshot`     | Name or UUID of a specific snapshot of the VM to create a linked clone from. If this value is empty or omitted, the current snapshot is used. If no current snapshot exists, one is created. Unless `disable_snapshots` is true, in which case a full clone of the base VM is made. |
| `base_folder`       | Folder to save the new VM in. If this value is empty or omitted, the default VM folder is used. |
| `disable_snapshots` | If disabled, the VMs are destroyed when the jobs are done. |
| `allowed_images`    | List of allowed `image`/`base_name` values, represented as regular expressions. See the [Overriding the base VM image](#overriding-the-base-vm-image) section for more details. |
| `start_type`        | Graphical front-end type when starting the VM. |

Example:

```toml
[runners.virtualbox]
  base_name = "my-virtualbox-image"
  base_snapshot = "my-image-snapshot"
  disable_snapshots = false
  start_type = "headless"
```

The `start_type` parameter determines the graphical front end used when starting the virtual image. Valid values are `headless` (default), `gui` or `separate` as supported by the host and guest combination.

## Overriding the base VM image

For both the Parallels and VirtualBox executors, you can override the base VM name specified by `base_name`.
To do this, use the [image](https://docs.gitlab.com/ci/yaml/#image) parameter in the `.gitlab-ci.yml` file.

For backward compatibility, you cannot override this value by default. Only the image specified by `base_name` is allowed.

To allow users to select a VM image by using the `.gitlab-ci.yml` [image](https://docs.gitlab.com/ci/yaml/#image) parameter:

```toml
[runners.virtualbox]
  ...
  allowed_images = [".*"]
```

In the example, any existing VM image can be used.

The `allowed_images` parameter is a list of regular expressions. Configuration can be as precise as required.
For instance, if you want to allow only certain VM images, you can use regex like:

```toml
[runners.virtualbox]
  ...
  allowed_images = ["^allowed_vm[1-2]$"]
```

In this example, only `allowed_vm1` and `allowed_vm2` are allowed. Any other attempts result in an error.

## The `[runners.ssh]` section

The following parameters define the SSH connection.

| Parameter                          | Description |
|------------------------------------|-------------|
| `host`                             | Where to connect. |
| `port`                             | Port. Default is `22`. |
| `user`                             | Username.   |
| `password`                         | Password.   |
| `identity_file`                    | File path to SSH private key (`id_rsa`, `id_ecdsa`, or `id_ed25519`). DSA keys (`id_dsa`) and SSH servers that offer only an `ssh-dss` host key are no longer supported. The file must be stored unencrypted. |
| `disable_strict_host_key_checking` | If `true`, the runner does not check the host key of the remote server. Default is `false`. For more information, see [configure strict host key checking](../executors/ssh.md#configure-strict-host-key-checking). |
| `known_hosts_file`                 | Path to the `known_hosts` file that the runner uses to check the host key of the remote server. Default is `.ssh/known_hosts` in the home directory of the user that runs GitLab Runner. |

Example:

```toml
[runners.ssh]
  host = "my-production-server"
  port = "22"
  user = "root"
  password = "production-server-password"
  identity_file = ""
```

## The `[runners.machine]` section

The following parameters define the Docker Machine-based autoscaling feature. For more information, see [Docker Machine Executor autoscale configuration](autoscale.md).

| Parameter                         | Description |
|-----------------------------------|-------------|
| `MaxGrowthRate`                   | The maximum number of machines that can be added to the runner in parallel. Default is `0` (no limit). |
| `IdleCount`                       | Number of machines that need to be created and waiting in _Idle_ state. |
| `IdleScaleFactor`                 | The number of _Idle_ machines as a factor of the number of machines in use. Must be in float number format. See [the autoscale documentation](autoscale.md#the-idlescalefactor-strategy) for more details. Defaults to `0.0`. |
| `IdleCountMin`                    | Minimal number of machines that need to be created and waiting in _Idle_ state when the `IdleScaleFactor` is in use. Default is 1. |
| `IdleTime`                        | Time (in seconds) for machine to be in _Idle_ state before it is removed. |
| `[[runners.machine.autoscaling]]` | Multiple sections, each containing overrides for autoscaling configuration. The last section with an expression that matches the current time is selected. |
| `OffPeakPeriods`                  | Deprecated: Time periods when the scheduler is in the OffPeak mode. An array of cron-style patterns (described [below](#periods-syntax)). |
| `OffPeakTimezone`                 | Deprecated: Time zone for the times given in OffPeakPeriods. A time zone string like `Europe/Berlin`. Defaults to the locale system setting of the host if omitted or empty. GitLab Runner attempts to locate the time zone database in the directory or uncompressed zip file named by the `ZONEINFO` environment variable, then looks in known installation locations on Unix systems, and finally looks in `$GOROOT/lib/time/zoneinfo.zip`. |
| `OffPeakIdleCount`                | Deprecated: Like `IdleCount`, but for _Off Peak_ time periods. |
| `OffPeakIdleTime`                 | Deprecated: Like `IdleTime`, but for _Off Peak_ time periods. |
| `MaxBuilds`                       | Maximum job (build) count before machine is removed. |
| `HeartbeatInterval`               | How often to refresh a provider-side liveness label (`runner_manager_heartbeat`) on each tracked machine (duration, for example `"30m"`), so external cleanup can tell tracked machines from orphaned ones. Requires a Docker Machine driver that supports label updates (currently `google`). Default is `0` (disabled). |
| `WarmupIdleFraction`              | Experiment. Fraction of `IdleCount` to build as the idle target during warm-up, regardless of how many machines are in use. Follows the active `[[runners.machine.autoscaling]]` period. Must be a float between `0` and `1`. Default is `0.0` (warm-up disabled). See [warm-up](#warm-up). |
| `WarmupDuration`                  | Experiment. How long warm-up lasts from the runner's first machine acquisition (duration, for example, `"10m"`). Default is `10m`. You should not need to set this. |
| `WarmupReadyFraction`             | Experiment. Fraction of the warm-up idle target (`WarmupIdleFraction × IdleCount`), not of `IdleCount`, that must be booted before `/health/ready` reports ready. Must be a float between `0` and `1`. Default is `0.8`, which `0` also selects. You should not need to set this. |
| `RemoveWithoutStop`               | Experiment. When `true`, GitLab Runner removes machines with `docker-machine rm` without running `docker-machine stop` first. On providers whose delete operation already shuts down the instance, like Google Compute Engine, this saves one API write request for each removal. Default is `false`. |
| `MachineName`                     | Name of the machine. It **must** contain `%s`, which is replaced with a unique machine identifier. |
| `MachineDriver`                   | Docker Machine `driver`. View details in the [Cloud Providers Section in the Docker Machine configuration](autoscale.md#supported-cloud-providers). |
| `MachineOptions`                  | Docker Machine options for the MachineDriver. For more information, see [Supported Cloud Providers](autoscale.md#supported-cloud-providers). For more information about all options for AWS, see the [AWS](https://gitlab.com/gitlab-org/ci-cd/docker-machine/-/blob/main/docs/drivers/aws.md) and [GCP](https://gitlab.com/gitlab-org/ci-cd/docker-machine/-/blob/main/docs/drivers/gce.md) projects in the Docker Machine repository. |

### The `[[runners.machine.autoscaling]]` sections

The following parameters define the configuration available when using the [Docker Machine](../executors/docker_machine.md) executor.
For the [Instance](../executors/instance.md) and [Docker Autoscaler](../executors/docker_autoscaler.md) executors, use the
[`[[runners.autoscaler.policy]]` sections](#the-runnersautoscalerpolicy-sections) instead.

| Parameter         | Description |
|-------------------|-------------|
| `Periods`         | Time periods during which this schedule is active. An array of cron-style patterns (described [below](#periods-syntax)). |
| `IdleCount`       | Number of machines that need to be created and waiting in _Idle_ state. |
| `IdleScaleFactor` | (Experiment) The number of _Idle_ machines as a factor of the number of machines in use. Must be in float number format. See [the autoscale documentation](autoscale.md#the-idlescalefactor-strategy) for more details. Defaults to `0.0`. |
| `IdleCountMin`    | Minimal number of machines that need to be created and waiting in _Idle_ state when the `IdleScaleFactor` is in use. Default is 1. |
| `IdleTime`        | Time (in seconds) for a machine to be in _Idle_ state before it is removed. |
| `Timezone`        | Time zone for the times given in `Periods`. A time zone string like `Europe/Berlin`. Defaults to the locale system setting of the host if omitted or empty. GitLab Runner attempts to locate the time zone database in the directory or uncompressed zip file named by the `ZONEINFO` environment variable, then looks in known installation locations on Unix systems, and finally looks in `$GOROOT/lib/time/zoneinfo.zip`. |

Example:

```toml
[runners.machine]
  IdleCount = 5
  IdleTime = 600
  MaxBuilds = 100
  MachineName = "auto-scale-%s"
  MachineDriver = "google" # Refer to Docker Machine docs on how to authenticate: https://docs.docker.com/machine/drivers/gce/#credentials
  MachineOptions = [
      # Additional machine options can be added using the Google Compute Engine driver.
      # If you experience problems with an unreachable host (ex. "Waiting for SSH"),
      # you should remove optional parameters to help with debugging.
      # https://docs.docker.com/machine/drivers/gce/
      "google-project=GOOGLE-PROJECT-ID",
      "google-zone=GOOGLE-ZONE", # e.g. 'us-central1-a', full list in https://cloud.google.com/compute/docs/regions-zones/
  ]
  [[runners.machine.autoscaling]]
    Periods = ["* * 9-17 * * mon-fri *"]
    IdleCount = 50
    IdleCountMin = 5
    IdleScaleFactor = 1.5 # Means that current number of Idle machines will be 1.5*in-use machines,
                          # no more than 50 (the value of IdleCount) and no less than 5 (the value of IdleCountMin)
    IdleTime = 3600
    Timezone = "UTC"
  [[runners.machine.autoscaling]]
    Periods = ["* * * * * sat,sun *"]
    IdleCount = 5
    IdleTime = 60
    Timezone = "UTC"
```

### Warm-up

{{< details >}}

- Status: Experiment

{{< /details >}}

With `IdleScaleFactor`, a freshly started runner manager has no machines in
use, so its idle target is `IdleCountMin`. It only asks for more machines as
jobs arrive. When many runner managers restart at once, for example, on a
rolling restart of a Kubernetes deployment, all of them scale up one
`IdleScaleFactor` step at a time while the previous pool is already gone.

`WarmupIdleFraction` makes the runner manager build a fraction of `IdleCount`
first. For `WarmupDuration` (default 10 minutes) after the runner's first
machine acquisition:

- The idle target is at least `WarmupIdleFraction * IdleCount`, using the
  `IdleCount` of the active `[[runners.machine.autoscaling]]` period.
- Machines are created with an in-flight cap of the warm-up target instead of
  `MaxGrowthRate`, so the target arrives in one or two boots. The first
  creation error during warm-up drops the cap back to `MaxGrowthRate` for
  the rest of it. `Limit` still caps the total.
- `/health/ready` reports ready only when `WarmupReadyFraction` (default 80%)
  of the warm-up target is booted, whether idle or running a job, or when
  `WarmupDuration` has passed.

Ready and the idle target are separate. The runner manager reports ready as
soon as enough machines are booted, but keeps the warm-up idle target until
`WarmupDuration` has passed. Reaching the target or receiving the first job
does not end warm-up. During a rolling restart, the previous runner managers
keep taking jobs for some minutes after the new one is ready, so the new one
has almost nothing in use. If the target dropped back to the `IdleScaleFactor`
value at that point, it would be `IdleCountMin`, and `IdleTime` would remove
the machines just built before the jobs arrive. After `WarmupDuration`, the
`IdleScaleFactor` target applies again and `IdleTime` removes the surplus.

Warm-up happens once per process start. A runner whose first machine
acquisition comes more than `WarmupDuration` after the process started, for
example one added by a configuration reload, does not warm up.

```toml
[runners.machine]
  IdleCount = 200
  IdleCountMin = 16
  IdleScaleFactor = 0.9
  MaxGrowthRate = 90
  WarmupIdleFraction = 0.75   # build 150 machines, ready once 80% of them are booted
```

### The `[runners.machine.creation_breaker]` section

`MaxGrowthRate` limits how many machines are being created at once. It limits
how many are created per second only through the time a creation takes. A
provider that provisions a machine in a minute is called `MaxGrowthRate` times
per minute. A provider that rejects the request in a second is called
`MaxGrowthRate` times per second. The rejected requests still count against
API quotas, so a provider outage turns into a quota outage.

With `enabled = true`, the runner manager stops creating machines for a runner
when most of its recent creations failed. It waits, then lets a few probe
creations through to find out whether the provider recovered.

| Parameter       | Description |
|-----------------|-------------|
| `enabled`       | Stop creating machines for a while when most recent creations fail. Default is `false`. |
| `failure_rate`  | Fraction of the counted creations that must have failed before creation stops. Must be a float between `0` and `1`. Default is `0.5`. |
| `window`        | How far back creations are counted (duration, for example `"1m"`). Default is `1m`. |
| `settle`        | Creations younger than this value are not counted yet (duration, for example `"5s"`). Must be shorter than `window`. Default is `5s`. |
| `min_creations` | Creation does not stop before this many creations are counted. Default is `20`. |
| `open_initial`  | How long creation stops the first time (duration, for example `"5s"`). Doubles each time the probes that follow all fail. Default is `5s`. |
| `open_max`      | Longest time creation stops (duration, for example `"1m"`). Default is `1m`. |
| `probes`        | Number of creations allowed at once after a stop. Default is `MaxGrowthRate / 10`, at least `1`. |

Creations are counted by when they started, not by when they finished. A
failed creation returns in a second while a successful one takes a minute, so
counting them as they finish would see the failures first. Creations
younger than `settle` are not counted. Creations older than `settle` are
counted as failed if they failed, and as not failed otherwise, whether they
succeeded or are still running. Creation stops once at least `min_creations`
are counted and at least `failure_rate` of them failed.

A slow creation is not a failure. If the provider accepts requests but takes
minutes to complete them, creation does not stop, and `MaxGrowthRate` limits
the load as before.

Creation stops for `open_initial`, shortened by up to half as jitter. Then
`probes` creations are allowed. If one succeeds, creation resumes. If all of
them fail, creation stops for twice as long, up to `open_max`. Creations that
were running when creation stopped do not count toward resuming or stopping
again, whatever their outcome.

Jobs that need a machine wait while creation is stopped, the same way they
wait while `MaxGrowthRate` is exhausted. The state is exported as a metric and
each change is logged. Disabling the breaker or changing its settings in a
configuration reload releases the creations waiting on it and starts over
with creation allowed.

```toml
[runners.machine]
  IdleCount = 200
  MaxGrowthRate = 90
  [runners.machine.creation_breaker]
    enabled = true   # stop after half of a minute's creations fail, 9 probes after 5s to 1m
```

### Environment variables in machine options

{{< history >}}

- [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/7185) in GitLab Runner 19.4.

{{< /history >}}

When the `FF_MACHINE_OPTIONS_EXPAND_ENV` [feature flag](feature-flags.md) is enabled,
GitLab Runner replaces `$VAR` and `${VAR}` references in `MachineOptions` and
`MachineOptionsWithName` with values from the runner's environment when it creates
a machine. Use this expansion to label machines with values that are only
known at runtime, such as the name of the runner manager that created them. For
example, in Kubernetes `HOSTNAME` is the pod name:

```toml
[[runners]]
  executor = "docker+machine"
  [runners.machine]
    MachineDriver = "google"
    MachineName = "runner-%s"
    MachineOptions = [
      "google-project=GOOGLE-PROJECT-ID",
      "google-label=runner_manager_name:${HOSTNAME}",
    ]
  [runners.feature_flags]
    FF_MACHINE_OPTIONS_EXPAND_ENV = true
```

One variable is not read from the environment: `${GITLAB_RUNNER_MACHINE_NAME}` is
the name of the machine being created. This replaces `MachineOptionsWithName`.

```toml
    MachineOptions = [
      "google-label=runner_instance_name:${GITLAB_RUNNER_MACHINE_NAME}",
    ]
```

Use this for metadata, not credentials. The Docker Machine drivers read their
credentials from their own environment variables, which the runner passes
through, so there is no need to put them in `MachineOptions`.

### Periods syntax

The `Periods` setting contains an array of string patterns of
time periods represented in a cron-style format. The line contains
following fields:

```plaintext
[second] [minute] [hour] [day of month] [month] [day of week] [year]
```

Like in the standard cron configuration file, the fields can contain single
values, ranges, lists, and asterisks. View [a detailed description of the syntax](https://github.com/gorhill/cronexpr#implementation).

## The `[runners.instance]` section

| Parameter        | Type   | Description |
|------------------|--------|-------------|
| `allowed_images` | string | When VM Isolation is enabled, `allowed_images` controls which images a job is allowed to specify. |

## The `[runners.autoscaler]` section

{{< history >}}

- Introduced in GitLab Runner v15.10.0.

{{< /history >}}

The following parameters configure the autoscaler feature. You can only use these parameters with the
[Instance](../executors/instance.md) and [Docker Autoscaler](../executors/docker_autoscaler.md) executors.

| Parameter                        | Description |
|----------------------------------|-------------|
| `capacity_per_instance`          | The number of jobs that can be executed concurrently by a single instance. |
| `max_use_count`                  | The maximum number of times an instance can be used before it is scheduled for removal. |
| `max_instances`                  | The maximum number of instances that are allowed, this is regardless of the instance state (pending, running, deleting). Default: `0` (unlimited). |
| `plugin`                         | The [fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting) plugin to use. For more information about how to install and reference a plugin, see [Install the fleeting plugin](../fleet_scaling/fleeting.md#install-a-fleeting-plugin). |
| `delete_instances_on_shutdown`   | Specifies if all provision instances are deleted when GitLab Runner is shutting down. Default: `false`. Introduced in [GitLab Runner 15.11](https://gitlab.com/gitlab-org/fleeting/taskscaler/-/merge_requests/24) |
| `instance_ready_command`         | Executes this command on each instance provisioned by the autoscaler to ensure that it is ready for use. A failure results in the instance being removed. Introduced in [GitLab Runner 16.11](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/37473). |
| `instance_acquire_timeout`       | The maximum duration the runner waits to acquire an instance before it times out. Default: `15m` (15 minutes). You can adjust this value to better suit your environment. Introduced in [GitLab Runner 18.1](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/5563). |
| `update_interval`                | The interval to check with the fleeting plugin for instance updates. Default: `1m` (1 minute). Introduced in [GitLab Runner 16.11](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/4722). |
| `update_interval_when_expecting` | The interval to check with the fleeting plugin for instance updates when expecting a state change. For example, when an instance has provisioned an instance and the runner is waiting to transition from `pending` to `running`. Default: `2s` (2 seconds). Introduced in [GitLab Runner 16.11](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/4722). |
| `deletion_retry_interval` | The interval that the fleeting plugin waits before it retries deletion when a previous deletion attempt had no effect. Default: `1m` (1 minute). Introduced in [GitLab Runner 18.4](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/5777). |
| `shutdown_deletion_interval`| The interval used by the fleeting plugin between removing instances and checking their status during shutdown. Default: `10s` (10 seconds). Introduced in [GitLab Runner 18.4](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/5777). |
| `shutdown_deletion_retries` | The maximum number of attempts made by the fleeting plugin to ensure that the instances finish deletion before shutdown. Default: `3`. Introduced in [GitLab Runner 18.4](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/5777). |
| `failure_threshold` | The maximum number of consecutive health failures before the fleeting plugin replaces an instance. See also the heartbeat feature. Default: `3`. Introduced in [GitLab Runner 18.4](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/5777). |
| `log_internal_ip`                | Specifies whether the CI/CD output logs the internal IP address of the VM. Default: `false`. Introduced in [GitLab Runner 18.1](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/5519). |
| `log_external_ip`                | Specifies whether the CI/CD output logs the external IP address of the VM. Default: `false`. Introduced in [GitLab Runner 18.1](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/5519). |

If the `instance_ready_command` frequently fails with idle scaling policies, instances might be removed and created
faster than the runner accepts jobs. To support scale throttling, an exponential backoff was added in
[GitLab 17.0](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/37497).

> [!note]
> Autoscaler configuration options don't reload with configuration changes. However, in
> GitLab 17.5.0 or later, `[[runners.autoscaler.policy]]` entries reload when configurations change.

## The `[runners.autoscaler.plugin_config]` section

This hash table is re-encoded to JSON and passed directly to the configured plugin.

[fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting) plugins typically have accompanying documentation on
the supported configuration.

## The `[runners.autoscaler.scale_throttle]` section

{{< history >}}

- Introduced in GitLab Runner v17.0.0.

{{< /history >}}

| Parameter | Description |
|-----------|-------------|
| `limit`   | The rate limit of new instances per second that can provisioned. `-1` is infinite. The default (`0`), sets the limit to `100`. |
| `burst`   | The burst limit of new instances. Defaults to `max_instances` or `limit` when `max_instances` is not set. If `limit` is infinite, `burst` is ignored. |

### Relationship between `limit` and `burst`

The scale throttle uses a token quota system to create instances. This system is defined by two values:

- `burst`: The maximum size of the quota.
- `limit`: The rate at which the quota refreshes per second.

The number of instances you can create at once depends on your remaining quota.
If you have sufficient quota, you can create instances up to that amount.
If the quota is depleted, you can create `limit` instances per second.
When instance creation stops, the quota increases by `limit` per second
until it reaches the `burst` value.

For example, if `limit` is `1` and `burst` is `60`:

- You can create 60 instances instantly, but you're throttled.
- If you wait 60 seconds, you can instantly create another 60 instances.
- If you do not wait, you can create 1 instance every second.

## The `[runners.autoscaler.connector_config]` section

[fleeting](https://gitlab.com/gitlab-org/fleeting/fleeting) plugins typically have accompanying documentation on
the supported connection options.

Plugins automatically update the connector configuration. You can use the `[runners.autoscaler.connector_config]`
to override automatic update of the connector configuration, or to fill in
the empty values that the plugin cannot determine.

| Parameter                | Description |
|--------------------------|-------------|
| `os`                     | The operating system of the instance. |
| `arch`                   | The architecture of the instance. |
| `protocol`               | `ssh`, `winrm`, or `winrm+https`. `winrm` is used by default if Windows is detected. |
| `protocol_port`          | The port used to establish connection based on the specified protocol. Defaults to `ssh:22`, `winrm+http:5985`, `winrm+https:5986`. |
| `username`               | The username used to connect with. |
| `password`               | The password used to connect with. |
| `key_path`               | The path to a private key file. The key is used to connect to instances over SSH, or by the plugin to dynamically provision credentials, such as to decrypt the AWS Windows password. |
| `use_static_credentials` | Disables automatic credential provisioning. Default: `false`. |
| `keepalive`              | The connection keepalive duration. |
| `timeout`                | The connection timeout duration. |
| `use_external_addr`      | Whether to use the external address provided by the plugin. If the plugin only returns an internal address, it is used regardless of this setting. Default: `false`. |

### Connection credentials for each plugin

When `use_static_credentials` is `false`, which is the default, the plugin provides the credentials
for each instance. The official plugins do this in different ways:

| Plugin | SSH (Linux and macOS) | WinRM (Windows) |
|--------|-----------------------|-----------------|
| [AWS](https://gitlab.com/gitlab-org/fleeting/plugins/aws) | Sends an SSH public key to the instance through EC2 Instance Connect. Uses the key in `key_path`, or generates a key. The default username is `ec2-user`. Requires the `ec2-instance-connect:SendSSHPublicKey` permission. | Gets the password that AWS provisions, and decrypts it with the key in `key_path`. Set `key_path` to the RSA private key of the EC2 key pair that the instances launch with, for example, in the launch template. Requires the `ec2:GetPasswordData` permission. |
| [Google Cloud](https://gitlab.com/gitlab-org/fleeting/plugins/googlecloud) | Adds an SSH public key to the `ssh-keys` metadata of the instance. Uses the key in `key_path`, or generates a key. The default username is `fleeting`. Requires the `compute.instances.setMetadata` permission. | Generates a key, adds it to the `windows-keys` metadata of the instance, and reads the encrypted password that Google Cloud writes to the serial port. The plugin does not use `key_path` and has no default username, so set `username`, for example, to `Administrator`. For `winrm+https`, the plugin provides no password, so set `password` and `use_static_credentials = true`. Requires the `compute.instances.setMetadata` and `compute.instances.getSerialPortOutput` permissions. |
| [Azure](https://gitlab.com/gitlab-org/fleeting/plugins/azure) | Does not provide SSH keys. Set `key_path` and `use_static_credentials = true`, and add the matching public key to the instances, for example, in the scale set OS profile. | Provides no password, because Azure does not return the scale set admin password. Set `password` and `use_static_credentials = true`. |

When `use_static_credentials` is `true`, the plugin does not provide credentials.
Set `username`, and set `password` or `key_path`, in `[runners.autoscaler.connector_config]`.

## The `[runners.autoscaler.state_storage]` section

{{< details >}}

- Status: Beta

{{< /details >}}

{{< history >}}

- Introduced in GitLab Runner 17.5.0.

{{< /history >}}

If GitLab Runner starts when state storage is disabled (default), the existing fleeting instances
are removed immediately for safety reasons. For example, when `max_use_count` is set to `1`,
we might inadvertently assign a job to an instance that's already been used if we don't
know its usage status.

Enabling the state storage feature allows an instance's state to persist on the local disk.
In this case, if an instance exists when GitLab Runner starts, it is not deleted. Its
cached connection details, use count, and other configurations are restored.

Consider the following information when enabling the state storage feature:

- The authentication details for an instance (username, password, keys)
  remain in the disk.
- If an instance is restored when it is actively running a job, GitLab Runner removes it by
  default. This behavior ensures safety, as GitLab Runner cannot resume jobs. To keep the
  instance, set `keep_instance_with_acquisitions` to `true`.

  Setting `keep_instance_with_acquisitions` to `true` helps when you're not concerned about ongoing jobs
  on the instance. You can also use the `instance_ready_command`
  configuration option to clean the environment to keep the instance. This might involve stopping all
  executing commands or forcefully removing Docker containers.

| Parameter                         | Description |
|-----------------------------------|-------------|
| `enabled`                         | Whether state storage is enabled. Default: `false`. |
| `dir`                             | The state store directory. Each runner configuration entry has a subdirectory here. Default: `.taskscaler` in the GitLab Runner configuration file directory. |
| `keep_instance_with_acquisitions` | Whether instances with active jobs are removed. Default: `false`. |

## The `[[runners.autoscaler.policy]]` sections

> [!note]
> In this context, `idle_count` is the number of jobs, not the number of autoscaled machines as in
> the legacy autoscaling method. For example, with `capacity_per_instance = 4` and `idle_count = 4`,
> the runner keeps capacity for at least four more jobs. This capacity fits on one instance,
> so the runner does not keep four idle instances.

| Parameter            | Description |
|----------------------|-------------|
| `periods`            | An array of unix-cron formatted strings to denote the period this policy is enabled for. Default: `* * * * *` |
| `timezone`           | The time zone used when evaluating the unix-cron period. Default: The system's local time zone. |
| `idle_count`         | The target idle capacity we want to be immediately available for jobs. |
| `idle_time`          | The amount of time that an instance can be idle before it is terminated. |
| `scale_factor`       | The target idle capacity we want to be immediately available for jobs, on top of the `idle_count`, as a factor of the current in use capacity. Defaults to `0.0`. |
| `scale_factor_limit` | The maximum capacity the `scale_factor` calculation can yield. |
| `preemptive_mode`    | When turned on, the runner requests jobs only when idle capacity is available. Takes effect only when `idle_count` is greater than `0`. Default: `true` when `idle_count` is greater than `0`, otherwise `false`. For more information, see [preemptive mode](#preemptive-mode). |

To decide whether to remove an idle instance, the taskscaler compares `idle_time` against the instance's idle duration.
The idle period of each instance is calculated from the time the instance:

- Last completed a job (if the instance is previously used).
- Is provisioned (if never used).

This check occurs during scaling events. Instances that exceed the configured `idle_time` are removed, unless needed to maintain the required `idle_count` job capacity.

When `scale_factor` is set, `idle_count` becomes the minimum `idle` capacity and the `scaler_factor_limit` the maximum `idle` capacity.

You can define multiple policies. The last matching policy is the one used.

In the following example, the idle count `1` is used between 08:00 and 15:59, Monday through Friday. Otherwise, the idle count is 0.

```toml
[[runners.autoscaler.policy]]
  idle_count        = 0
  idle_time         = "0s"
  periods           = ["* * * * *"]

[[runners.autoscaler.policy]]
  idle_count        = 1
  idle_time         = "30m0s"
  periods           = ["* 8-15 * * mon-fri"]
```

### Preemptive mode

Preemptive mode controls when the runner requests jobs from GitLab:

- When preemptive mode is turned on, the runner requests a job only when idle capacity is already available.
  Jobs start almost immediately. When all idle capacity is in use, the runner stops requesting jobs
  until new instances are ready. During this time, jobs stay pending in GitLab unless another runner picks them up.
- When preemptive mode is turned off, the runner requests jobs while `max_instances` and `capacity_per_instance` allow more capacity.
  If no idle capacity is available, the runner creates an instance for the job, and the job waits for it to start.
  If the instance is not ready within the `instance_acquire_timeout` period (default: `15m`), the runner logs a
  `Preparation failed: unable to acquire instance` message and tries again. Each new attempt waits another full
  `instance_acquire_timeout` period. The runner makes up to three attempts, so with the default settings the job fails after about 45 minutes.
  If [`prepare_timeout`](#prepare-stage-timeout) or the job timeout is shorter, the job fails when that timeout is reached instead.

The active policy's `idle_count` and `preemptive_mode` settings decide whether preemptive mode is turned on:

| `idle_count`     | `preemptive_mode`  | Description |
|------------------|--------------------|-------------|
| `0`              | Any value          | Turned off. The runner requests jobs without waiting for idle capacity. If no idle capacity is available, jobs wait for an instance to start. |
| Greater than `0` | Not set, or `true` | Turned on. |
| Greater than `0` | `false`            | Turned off. |

### Periods syntax

The `periods` setting contains an array of unix-cron formatted strings to denote the period a policy is enabled for. The
cron format consists of 5 fields:

```plaintext
 ┌────────── minute (0 - 59)
 │ ┌──────── hour (0 - 23)
 │ │ ┌────── day of month (1 - 31)
 │ │ │ ┌──── month (1 - 12)
 │ │ │ │ ┌── day of week (1 - 7 or MON-SUN, 0 is an alias for Sunday)
 * * * * *
```

- `-` can be used between two numbers to specify a range.
- `*` can be used to represent the whole range of valid values for that field.
- `/` followed by a number or can be used after a range to skip that number through the range. For example, 0-12/2 for the hour field would activate the period every 2 hours between the hours of 00:00 and 00:12.
- `,` can be used to separate a list of valid numbers or ranges for the field. For example, `1,2,6-9`.

It's worth keeping in mind that this cron job represents a range in time. For example:

| Period               | Affect |
|----------------------|--------|
| `1 * * * * *`        | Rule enabled for the period of 1 minute every hour (unlikely to be very effective) |
| `* 0-12 * * *`       | Rule enabled for the period of 12 hours at the beginning of each day |
| `0-30 13,16 * * SUN` | Rule enabled for the period of each Sunday for 30 minutes at 1pm and 30 minutes at 4pm. |

## The `[runners.autoscaler.vm_isolation]` section

VM Isolation uses [`nesting`](../executors/instance.md#nested-virtualization), which is only supported on macOS.

| Parameter        | Description |
|------------------|-------------|
| `enabled`        | Specifies if VM Isolation is enabled or not. Default: `false`. |
| `nesting_host`   | The `nesting` daemon host. |
| `nesting_config` | The `nesting` configuration, which is serialized to JSON and sent to the `nesting` daemon. |
| `image`          | The default image used by the nesting daemon if no job image is specified. |

## The `[runners.autoscaler.vm_isolation.connector_config]` section

The parameters for the `[runners.autoscaler.vm_isolation.connector_config]` section are identical to the
[`[runners.autoscaler.connector_config]`](#the-runnersautoscalerconnector_config-section) section,
but are used to connect to the `nesting` provisioned virtual machine, rather than the autoscaled instance.

## The `[runners.custom]` section

The following parameters define configuration for the [custom executor](../executors/custom.md).

| Parameter               | Type         | Description |
|-------------------------|--------------|-------------|
| `config_exec`           | string       | Path to an executable, so a user can override some configuration settings before the job starts. These values override the ones set in the [`[[runners]]`](#the-runners-section) section. [The custom executor documentation](../executors/custom.md#config) has the full list. |
| `config_args`           | string array | First set of arguments passed to the `config_exec` executable. |
| `config_exec_timeout`   | integer      | Timeout, in seconds, for `config_exec` to finish execution. Default is 3600 seconds (1 hour). |
| `prepare_exec`          | string       | Path to an executable to prepare the environment. |
| `prepare_args`          | string array | First set of arguments passed to the `prepare_exec` executable. |
| `prepare_exec_timeout`  | integer      | Timeout, in seconds, for `prepare_exec` to finish execution. Default is 3600 seconds (1 hour). |
| `run_exec`              | string       | **Required**. Path to an executable to run scripts in the environments. For example, the clone and build script. |
| `run_args`              | string array | First set of arguments passed to the `run_exec` executable. |
| `cleanup_exec`          | string       | Path to an executable to clean up the environment. |
| `cleanup_args`          | string array | First set of arguments passed to the `cleanup_exec` executable. |
| `cleanup_exec_timeout`  | integer      | Timeout, in seconds, for `cleanup_exec` to finish execution. Default is 3600 seconds (1 hour). |
| `graceful_kill_timeout` | integer      | Time to wait, in seconds, for `prepare_exec` and `cleanup_exec` if they are terminated (for example, during job cancellation). After this timeout, the process is killed. Default is 600 seconds (10 minutes). |
| `force_kill_timeout`    | integer      | Time to wait, in seconds, after the kill signal is sent to the script. Default is 600 seconds (10 minutes). |

## The `[runners.cache]` section

The following parameters define the distributed cache feature. For more information,
see [use a distributed cache](speed_up_job_execution.md#use-a-distributed-cache).

| Parameter                | Type    | Description |
|--------------------------|---------|-------------|
| `Type`                   | string  | One of: `s3`, `gcs`, `azure`. |
| `Path`                   | string  | Name of the path to prepend to the cache URL. |
| `Shared`                 | boolean | Enables cache sharing between runners. Default is `false`. |
| `MaxUploadedArchiveSize` | int64   | Limit, in bytes, of the cache archive being uploaded to cloud storage. A malicious actor can work around this limit so the GCS adapter enforces it through the X-Goog-Content-Length-Range header in the signed URL. You should also set the limit on your cloud storage provider. |

You can use the following environment variables to configure cache compression:

| Variable                   | Description                           | Default   | Values                                          |
|----------------------------|---------------------------------------|-----------|-------------------------------------------------|
| `CACHE_COMPRESSION_FORMAT` | Compression format for cache archives | `zip`     | `zip`, `tarzstd`, `zipzstd`                     |
| `CACHE_COMPRESSION_LEVEL`  | Compression level for cache archives  | `default` | `fastest`, `fast`, `default`, `slow`, `slowest` |

The `tarzstd` format uses TAR with Zstandard compression, which provides better compression ratios than `zip`.

The `zipzstd` format uses ZIP with Zstandard compression on each file. It compresses files in parallel, so it
is faster to create on multi-core runners than `tarzstd`. Archives are slightly larger because each file is
compressed independently. `zipzstd` caches are extracted in parallel by default. If you disable the
`FF_USE_FASTZIP` feature flag, extraction is single-threaded. The `FF_USE_FASTZIP` feature flag is deprecated and
is removed in GitLab Runner 19.9, after which extraction is always parallel.
The compression levels range from `fastest` (minimal compression for maximum speed) to `slowest` (maximum compression for smallest file size).
The `default` level provides a balanced trade-off between compression ratio and speed.

Example:

```yaml
job:
  variables:
    CACHE_COMPRESSION_FORMAT: tarzstd
    CACHE_COMPRESSION_LEVEL: fast
```

### Parallel cache object storage transfers

By default, cache downloads use a single HTTP GET or GoCloud read stream, and cache uploads
that use the GoCloud path (for example S3 with `RoleARN`) use one concurrent multipart part at a time.

You can enable higher throughput on fast links to object storage with the
`FF_USE_PARALLEL_CACHE_TRANSFER` [feature flag](feature-flags.md). When it is enabled:

- **Downloads** may use multiple concurrent range GETs (presigned URL; a small initial Range request is used
  instead of HEAD, which often fails for GET-only presigned URLs such as S3) or concurrent GoCloud range reads,
  when the backend supports ranges and the cache object is larger than one chunk.
- **Uploads** on the GoCloud path use multipart uploads with concurrent parts.

When the feature flag is off, behavior is unchanged regardless of the variables below.
You can tune parallelism with these job environment variables (they are read by the `cache-extractor` and `cache-archiver` helpers):

| Variable                     | Description                                                                 | Default |
|------------------------------|-----------------------------------------------------------------------------|---------|
| `CACHE_CHUNK_SIZE`           | Chunk size in bytes for parallel range downloads and multipart part size for GoCloud uploads | `16777216` (16 MiB) |
| `CACHE_CONCURRENCY`          | Number of concurrent range downloads or concurrent upload parts (GoCloud). Use `0` or `1` for sequential downloads. | `16` |
| `CACHE_TRANSFER_BUFFER_SIZE` | Buffer size in bytes when streaming to or from the archive file           | `4194304` (4 MiB) |

Example:

```yaml
job:
  variables:
    FF_USE_PARALLEL_CACHE_TRANSFER: "true"
    CACHE_CONCURRENCY: "8"
    CACHE_CHUNK_SIZE: "16777216"
```

### Parallel artifact downloads (direct download)

By default, when GitLab [redirects an artifact download](https://docs.gitlab.com/ci/jobs/job_artifacts/#download-job-artifacts)
to object storage, the runner downloads artifacts with a single HTTP GET stream.

Enable the `FF_USE_PARALLEL_ARTIFACT_TRANSFER` [feature flag](feature-flags.md) to allow parallel HTTP Range GETs when the
object storage backend supports `206 Partial Content` with a `Content-Range` total. Chunk size and concurrency are fixed
in the runner (not `CACHE_*` variables). This flag is independent of `FF_USE_PARALLEL_CACHE_TRANSFER`.

Example:

```yaml
job:
  variables:
    FF_USE_PARALLEL_ARTIFACT_TRANSFER: "true"
```

The cache mechanism uses pre-signed URLs to upload and download cache. URLs are signed by GitLab Runner on its own instance.
It does not matter if the job's script (including the cache upload/download script) are executed on local or external
machines. For example, `shell` or `docker` executors run their scripts on the same
machine where the GitLab Runner process is running. At the same time, `virtualbox` or `docker+machine`
connects to a separate VM to execute the script. This process is for security reasons:
minimizing the possibility of leaking the cache adapter's credentials.

If the [S3 cache adapter](#the-runnerscaches3-section) is configured to use
an IAM instance profile, the adapter uses the profile attached to the GitLab Runner machine.
Similarly for [GCS cache adapter](#the-runnerscachegcs-section), if configured to
use the `CredentialsFile`. The file needs to be present on the GitLab Runner machine.

This table lists `config.toml`, CLI options, and environment variables
for `register`. When you define these environment variables, the values
are saved in `config.toml` after you register a new GitLab Runner.

If you want to omit S3 credentials from `config.toml` and load static
credentials from the environment, you can define `AWS_ACCESS_KEY_ID` and
`AWS_SECRET_ACCESS_KEY`. For more information, see
[AWS SDK default credential chain section](#aws-sdk-default-credential-chain).

| Setting                        | TOML field                                        | CLI option for `register`                  | Environment variable for `register` |
|--------------------------------|---------------------------------------------------|--------------------------------------------|-------------------------------------|
| `Type`                         | `[runners.cache] -> Type`                         | `--cache-type`                             | `$CACHE_TYPE`                       |
| `Path`                         | `[runners.cache] -> Path`                         | `--cache-path`                             | `$CACHE_PATH`                       |
| `Shared`                       | `[runners.cache] -> Shared`                       | `--cache-shared`                           | `$CACHE_SHARED`                     |
| `S3.ServerAddress`             | `[runners.cache.s3] -> ServerAddress`             | `--cache-s3-server-address`                | `$CACHE_S3_SERVER_ADDRESS`          |
| `S3.AccessKey`                 | `[runners.cache.s3] -> AccessKey`                 | `--cache-s3-access-key`                    | `$CACHE_S3_ACCESS_KEY`              |
| `S3.SecretKey`                 | `[runners.cache.s3] -> SecretKey`                 | `--cache-s3-secret-key`                    | `$CACHE_S3_SECRET_KEY`              |
| `S3.SessionToken`              | `[runners.cache.s3] -> SessionToken`              | `--cache-s3-session-token`                 | `$CACHE_S3_SESSION_TOKEN`           |
| `S3.BucketName`                | `[runners.cache.s3] -> BucketName`                | `--cache-s3-bucket-name`                   | `$CACHE_S3_BUCKET_NAME`             |
| `S3.BucketLocation`            | `[runners.cache.s3] -> BucketLocation`            | `--cache-s3-bucket-location`               | `$CACHE_S3_BUCKET_LOCATION`         |
| `S3.Insecure`                  | `[runners.cache.s3] -> Insecure`                  | `--cache-s3-insecure`                      | `$CACHE_S3_INSECURE`                |
| `S3.AuthenticationType`        | `[runners.cache.s3] -> AuthenticationType`        | `--cache-s3-authentication_type`           | `$CACHE_S3_AUTHENTICATION_TYPE`     |
| `S3.ServerSideEncryption`      | `[runners.cache.s3] -> ServerSideEncryption`      | `--cache-s3-server-side-encryption`        | `$CACHE_S3_SERVER_SIDE_ENCRYPTION`  |
| `S3.ServerSideEncryptionKeyID` | `[runners.cache.s3] -> ServerSideEncryptionKeyID` | `--cache-s3-server-side-encryption-key-id` | `$CACHE_S3_SERVER_SIDE_ENCRYPTION_KEY_ID` |
| `S3.DualStack`                 | `[runners.cache.s3] -> DualStack`                 | `--cache-s3-dual-stack`                    | `$CACHE_S3_DUAL_STACK`              |
| `S3.Accelerate`                | `[runners.cache.s3] -> Accelerate`                | `--cache-s3-accelerate`                    | `$CACHE_S3_ACCELERATE`              |
| `S3.PathStyle`                 | `[runners.cache.s3] -> PathStyle`                 | `--cache-s3-path-style`                    | `$CACHE_S3_PATH_STYLE`              |
| `S3.RoleARN`                   | `[runners.cache.s3] -> RoleARN`                   | `--cache-s3-role-arn`                      | `$CACHE_S3_ROLE_ARN`                |
| `S3.UploadRoleARN`             | `[runners.cache.s3] -> UploadRoleARN`             | `--cache-s3-upload-role-arn`               | `$CACHE_S3_UPLOAD_ROLE_ARN`         |
| `S3.AssumeRoleMaxConcurrency`  | `[runners.cache.s3] -> AssumeRoleMaxConcurrency`  | `--cache-s3-assume-role-max-concurrency`   | `$CACHE_S3_ASSUME_ROLE_MAX_CONCURRENCY` |
| `GCS.AccessID`                 | `[runners.cache.gcs] -> AccessID`                 | `--cache-gcs-access-id`                    | `$CACHE_GCS_ACCESS_ID`              |
| `GCS.PrivateKey`               | `[runners.cache.gcs] -> PrivateKey`               | `--cache-gcs-private-key`                  | `$CACHE_GCS_PRIVATE_KEY`            |
| `GCS.CredentialsFile`          | `[runners.cache.gcs] -> CredentialsFile`          | `--cache-gcs-credentials-file`             | `$GOOGLE_APPLICATION_CREDENTIALS`   |
| `GCS.BucketName`               | `[runners.cache.gcs] -> BucketName`               | `--cache-gcs-bucket-name`                  | `$CACHE_GCS_BUCKET_NAME`            |
| `Azure.AccountName`            | `[runners.cache.azure] -> AccountName`            | `--cache-azure-account-name`               | `$CACHE_AZURE_ACCOUNT_NAME`         |
| `Azure.AccountKey`             | `[runners.cache.azure] -> AccountKey`             | `--cache-azure-account-key`                | `$CACHE_AZURE_ACCOUNT_KEY`          |
| `Azure.ContainerName`          | `[runners.cache.azure] -> ContainerName`          | `--cache-azure-container-name`             | `$CACHE_AZURE_CONTAINER_NAME`       |
| `Azure.StorageDomain`          | `[runners.cache.azure] -> StorageDomain`          | `--cache-azure-storage-domain`             | `$CACHE_AZURE_STORAGE_DOMAIN`       |

### Cache key handling

{{< history >}}

- [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/5751) in GitLab Runner 18.4.0.
- Object path in distributed caches [changed](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/6628) in GitLab Runner 19.0 to include a shard prefix when `FF_HASH_CACHE_KEYS` is enabled.
- `FF_HASH_CACHE_KEYS` [enabled by default](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39561) in GitLab Runner 19.7.

{{< /history >}}

In GitLab Runner 19.7 and later, GitLab Runner hashes cache keys by default.
You can control this with the `FF_HASH_CACHE_KEYS` [feature flag](feature-flags.md).

When `FF_HASH_CACHE_KEYS` is turned off, GitLab Runner sanitizes the
cache key before using it to build the path for both the local cache file and
the object in the storage bucket. If the sanitization changes the cache key,
GitLab Runner logs this change. If GitLab Runner cannot sanitize the cache key,
it also logs this, and does not use this specific cache.

When this feature flag is turned on, GitLab Runner hashes the cache key (SHA-256)
before using it to build the path for the local cache artifact and the object in
the remote storage bucket. GitLab Runner does not sanitize the cache key. To help
you understand which cache key created a specific cache artifact, GitLab Runner
attaches metadata to it:

- For local cache artifacts, GitLab Runner places a `metadata.json` file next to
  the cache artifact `cache.zip`, with the following content:

  ```json
  {"cachekey": "the human readable cache key"}
  ```

- For cache artifacts on distributed caches, GitLab Runner attaches the metadata directly to the storage object blob,
  with the key `cachekey`. You can query it using the cloud provider's mechanisms. For an example, see the
  [user-defined object metadata](https://docs.aws.amazon.com/AmazonS3/latest/userguide/UsingMetadata.html#UserMetadata)
  for AWS S3.

#### Distributed cache object path with `FF_HASH_CACHE_KEYS`

In GitLab Runner 19.0 and later, when `FF_HASH_CACHE_KEYS` is enabled,
GitLab Runner inserts the first two hexadecimal characters of the SHA-256 hash
as a shard prefix in the distributed cache object path:

```plaintext
[path/][runner/<token>/]project/<project_id>/<shard>/<hash>/cache.zip
```

For example:

```plaintext
runner/abc123/project/42/d0/d03a852ba491ba611e907b1ef60ad5c4516a05b8f3aae6abb77f42bc60325aed/cache.zip
```

This distributes cache objects across 256 distinct object prefixes per project,
which prevents [Amazon S3 503 (Slow Down) responses](https://docs.aws.amazon.com/AmazonS3/latest/userguide/optimizing-performance.html)
when many parallel jobs access the cache at high request rates.

> [!warning]
> Upgrading to GitLab Runner 19.0 is a breaking change if you use `FF_HASH_CACHE_KEYS`.
> If you already have `FF_HASH_CACHE_KEYS` enabled and upgrade to GitLab Runner 19.0
> or later, the shard prefix changes the object path for all cache artifacts in
> distributed storage. Existing objects stored at the old path
> (`.../<hash>/cache.zip`) become unreachable. Expect cache misses and cache
> artifacts rebuild on the first job run after upgrade.

#### Cache key handling behavior summary

When you change `FF_HASH_CACHE_KEYS`, the name and location of each cache artifact change,
because GitLab Runner builds the path from either the hashed or the original cache key.
This change applies in both directions, from `FF_HASH_CACHE_KEYS=true` to
`FF_HASH_CACHE_KEYS=false` and vice versa.

GitLab Runner continues to use the cache artifacts stored at the previous location:

- Distributed caches: In GitLab Runner 19.0 and later, GitLab Runner checks both locations
  when it extracts a cache, and uses the newer cache artifact. It uploads the cache artifact
  to the location for the current setting.
- Local caches: In GitLab Runner 18.11 and later, GitLab Runner moves the cache artifact to
  the location for the current setting when a job saves the cache. Until a job saves the cache,
  jobs that extract it, such as jobs with `policy: pull`, have a cache miss.

The helper image extracts and saves caches, so these versions refer to the helper image version.
By default, the helper image version matches the GitLab Runner version.

If you do not set `FF_HASH_CACHE_KEYS`, GitLab Runner 19.7 and later turns it on by default.
To keep the previous behavior, set `FF_HASH_CACHE_KEYS` to `false` in the
[`[runners.feature_flags]` section](feature-flags.md#enable-feature-flag-in-runner-configuration).

Runners that share a distributed cache share cache artifacts when their `FF_HASH_CACHE_KEYS`
settings differ, if all of them run GitLab Runner 19.0 or later.
Runners earlier than 19.0 use only the location for their own setting.

If sanitization changes a cache key, runners with `FF_HASH_CACHE_KEYS` turned off do not find
the cache that runners with the flag turned on saved. The same applies when you turn off the flag.
For example, sanitization changes keys that contain `\`, `%2F`, or a `..` path segment,
such as `a/../b`.

Tools outside GitLab Runner that find cache artifacts by their path, such as cleanup scripts
or storage lifecycle rules for a cache key prefix, do not match the new path.
Update these tools before you upgrade to GitLab Runner 19.7 or change `FF_HASH_CACHE_KEYS`.

Therefore, best practice is:

- Upgrade all runners that share a distributed cache to GitLab Runner 19.0 or later before
  any of them runs GitLab Runner 19.7 or later, or before you change `FF_HASH_CACHE_KEYS`.
- Expect a cache miss for each local cache until a job saves the cache after you upgrade to
  GitLab Runner 19.7 or change `FF_HASH_CACHE_KEYS`.
- Expect additional network requests during the transition period while
  GitLab Runner checks both the primary and alternate cache locations.

> [!warning]
> If `FF_HASH_CACHE_KEYS` is turned on and you run an older version of the helper binary
> (for example, because you pinned the helper image to an older version), hashing the
> cache key and uploading or downloading caches still works. However, GitLab Runner
> does not maintain the metadata of cache artifacts.

### The `[runners.cache.s3]` section

The following parameters define S3 storage for cache.

| Parameter                   | Type    | Description |
|-----------------------------|---------|-------------|
| `ServerAddress`             | string  | A `host:port` for the S3-compatible server. If you are using a server other than AWS, consult the storage product documentation to determine the correct address. For DigitalOcean, the address must be in the format `spacename.region.digitaloceanspaces.com`. |
| `AccessKey`                 | string  | The access key specified for your S3 instance. |
| `SecretKey`                 | string  | The secret key specified for your S3 instance. |
| `SessionToken`              | string  | The session token specified for your S3 instance when temporary credentials are used. |
| `BucketName`                | string  | Name of the storage bucket where cache is stored. |
| `BucketLocation`            | string  | Name of S3 region. |
| `Insecure`                  | boolean | Set to `true` if the S3 service is available by `HTTP`. Default is `false`. |
| `AuthenticationType`        | string  | Optional. Set to `iam` or `access-key`. Values are case-insensitive. Default is `access-key` if `ServerAddress`, `AccessKey`, and `SecretKey` are all provided. Defaults to `iam` if `ServerAddress`, `AccessKey`, or `SecretKey` are missing. |
| `ServerSideEncryption`      | string  | The server-side encryption type to use with S3. In GitLab 15.3 and later, available types are `S3`, or `KMS`. In GitLab 17.5 and later, [`DSSE-KMS`](https://docs.aws.amazon.com/AmazonS3/latest/userguide/UsingDSSEncryption.html) is supported. |
| `ServerSideEncryptionKeyID` | string  | The alias, ID, or ARN of a KMS key used for encryption when you use KMS. If you use an alias, prefix it with `alias/`. Use ARN format for cross-account scenarios. Available in GitLab 15.3 and later. |
| `DualStack`                 | boolean | Enables IPv4 and IPv6 endpoints. Default is `true`. Disable this setting if you are using AWS S3 Express. GitLab ignores this setting if you set `ServerAddress`. Available in GitLab 17.5 and later. |
| `Accelerate`                | boolean | Enables AWS S3 Transfer Acceleration. GitLab sets this to `true` automatically if `ServerAddress` is configured as an Accelerated endpoint. Available in GitLab 17.5 and later. |
| `PathStyle`                 | boolean | Enables path-style access. By default, GitLab automatically detects this setting based on the `ServerAddress` value. Available in GitLab 17.5 and later. |
| `UploadRoleARN`             | string  | Deprecated. Use `RoleARN` instead. Specifies an AWS role ARN that can be used with `AssumeRole` to generate time-limited `PutObject` S3 requests. Enables S3 multipart uploads. Available in GitLab 17.5 and later. |
| `RoleARN`                   | string  | Specifies an AWS role ARN that can be used with `AssumeRole` to generate time-limited `GetObject` and `PutObject` S3 requests. Enables S3 multipart transfers. Available in GitLab 17.8 and later. |
| `AssumeRoleMaxConcurrency`  | integer | Maximum concurrent `AssumeRole` requests to AWS STS when `RoleARN` is set. Defaults to `5`. Set to `-1` to remove the limit. |

Example:

```toml
[runners.cache]
  Type = "s3"
  Path = "path/to/prefix"
  Shared = false
  [runners.cache.s3]
    ServerAddress = "s3.amazonaws.com"
    AccessKey = "AWS_S3_ACCESS_KEY"
    SecretKey = "AWS_S3_SECRET_KEY"
    BucketName = "runners-cache"
    BucketLocation = "eu-west-1"
    Insecure = false
    ServerSideEncryption = "KMS"
    ServerSideEncryptionKeyID = "alias/my-key"
```

## Authentication

GitLab Runner uses different authentication methods for S3 based on
your configuration.

### Static credentials

The runner uses static access key authentication when:

- `ServerAddress`, `AccessKey`, and `SecretKey` parameters are specified but `AuthenticationType` is not provided.
- `AuthenticationType = "access-key"` is explicitly set.

### AWS SDK default credential chain

The runner uses the [AWS SDK default credential chain](https://docs.aws.amazon.com/sdk-for-go/v1/developer-guide/configuring-sdk.html#specifying-credentials) when:

- Any of `ServerAddress`, `AccessKey`, or `SecretKey` are omitted and `AuthenticationType` is not provided.
- `AuthenticationType = "iam"` is explicitly set.

The credential chain attempts authentication in the following order:

1. Environment variables (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`)
1. Shared credentials file (`~/.aws/credentials`)
1. IAM instance profile (for EC2 instances)
1. Other AWS credential sources supported by the SDK

If `RoleARN` is not specified, the default credential chain is executed
by the runner manager, which is often not necessarily on the same
machine where the build runs. For example, in an
[autoscale](autoscale.md) configuration, the job runs on a different
machine. Similarly, with the Kubernetes executor, the build pod can also
run on a different node than the runner manager. This behavior makes it possible
to grant bucket-level access only to the runner manager.

If `RoleARN` is specified, the runner manager still resolves the default credential chain.
It uses those credentials to assume the role, and passes only the temporary role credentials,
limited to the cache object, to the job. The job environment does not need its own AWS identity
for the cache. For more information, see
[RoleARN](#enable-multipart-transfers-with-rolearn).

When you use Helm charts to install GitLab Runner, and `rbac.create` is set to `true`
in the `values.yaml` file, a service account is created. The service account's annotations are retrieved from the
`rbac.serviceAccountAnnotations` section.

For runners on Amazon EKS, you can specify an IAM role to
assign to the service account. The specific annotation needed is:
`eks.amazonaws.com/role-arn: arn:aws:iam::<ACCOUNT_ID>:role/<IAM_ROLE_NAME>`.

The IAM policy for this role must have permissions to do the following actions for the specified bucket:

- `s3:PutObject`
- `s3:GetObjectVersion`
- `s3:GetObject`
- `s3:DeleteObject`
- `s3:ListBucket`

If you use `ServerSideEncryption` of type `KMS`, this role must also have permission to do the following actions for the specified AWS KMS Key:

- `kms:Encrypt`
- `kms:Decrypt`
- `kms:ReEncrypt*`
- `kms:GenerateDataKey*`
- `kms:DescribeKey`

`ServerSideEncryption` of type `SSE-C` is not supported.
`SSE-C` requires that the headers, which contain the user-supplied key, are provided for the download request, in addition to the pre-signed URL.
This would mean passing the key material to the job, where the key can't be kept safe. This does have the potential to leak the decryption key.
A discussion about this issue is in [this merge request](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/3295).

> [!note]
> The maximum size of a single file that can be uploaded to AWS S3 cache is 5 GB.
> A discussion about potential workarounds for this behavior is in [this issue](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/26921).

#### Use KMS key encryption in S3 bucket for runner cache

The `GenerateDataKey` API uses the KMS symmetric key to create a data key for client-side encryption (<https://docs.aws.amazon.com/kms/latest/APIReference/API_GenerateDataKey.html>). KMS key configuration must be as follows:

| Attribute | Description |
|-----------|-------------|
| Key Type  | Symmetric   |
| Origin    | `AWS_KMS`   |
| Key Spec  | `SYMMETRIC_DEFAULT` |
| Key Usage | Encrypt and decrypt |

The IAM policy for the role assigned to the ServiceAccount defined in `rbac.serviceAccountName` must have permissions to do the following actions for the KMS Key:

- `kms:GetPublicKey`
- `kms:Decrypt`
- `kms:Encrypt`
- `kms:DescribeKey`
- `kms:GenerateDataKey`

#### Enable multipart transfers with `RoleARN`

To limit access to the cache, the runner manager generates
timed-limited, [pre-signed URLs](https://docs.aws.amazon.com/AmazonS3/latest/userguide/using-presigned-url.html) for jobs to download from and upload to
the cache. However, AWS S3 limits a [single PUT request to 5 GB](https://docs.aws.amazon.com/AmazonS3/latest/userguide/upload-objects.html).
For files larger than 5 GB, you must use the multipart upload API.

Multipart transfers are only supported with AWS S3 and not for other S3
providers. Because the runner manager handles jobs for different
projects, the runner manager cannot pass around S3 credentials that have
bucket-wide permissions. Instead, the runner manager uses time-limited
pre-signed URLs and narrowly-scoped credentials to restrict access to one
specific object.

To use S3 multipart transfers with AWS, specify an IAM role in
`RoleARN` in the `arn:aws:iam:::<ACCOUNT ID>:<YOUR ROLE NAME>`
format. This role generates time-limited AWS credentials that are
narrowly scoped to write to a specific blob in the bucket. Ensure that
your original S3 credentials can access `AssumeRole` for the
specified `RoleARN`.

The IAM role specified in `RoleARN` must have the following
permissions:

- `s3:GetObject` access to the bucket specified in `BucketName`.
- `s3:PutObject` access to the bucket specified in `BucketName`.
- `s3:ListBucket` access to the bucket specified in `BucketName`.
- `kms:Decrypt` and `kms:GenerateDataKey` if server side encryption with KMS or DSSE-KMS is enabled.

For example, suppose you have an IAM role called `my-instance-role`
attached to an EC2 instance with the ARN `arn:aws:iam::1234567890123:role/my-instance-role`.

You can create a new role `arn:aws:iam::1234567890123:role/my-upload-role`
that only has `s3:PutObject` permissions for `BucketName`. In the AWS settings for `my-instance-role`,
the `Trust relationships` might look similar to this:

```json
{
    "Version": "2012-10-17",
    "Statement": [
        {
            "Effect": "Allow",
            "Principal": {
                "AWS": "arn:aws:iam::1234567890123:role/my-upload-role"
            },
            "Action": "sts:AssumeRole"
        }
    ]
}
```

You can also reuse `my-instance-role` as the `RoleARN` and avoid
creating a new role. Make sure that `my-instance-role` has the
`AssumeRole` permission. For example, an IAM profile associated with an
EC2 instance might have the following `Trust relationships`:

```json
{
    "Version": "2012-10-17",
    "Statement": [
        {
            "Effect": "Allow",
            "Principal": {
                "Service": "ec2.amazonaws.com",
                "AWS": "arn:aws:iam::1234567890123:role/my-instance-role"
            },
            "Action": "sts:AssumeRole"
        }
    ]
}
```

You can use the AWS command-line interface to verify that your instance has the
`AssumeRole` permission. For example:

```shell
aws sts assume-role --role-arn arn:aws:iam::1234567890123:role/my-upload-role --role-session-name gitlab-runner-test1
```

##### How uploads work with `RoleARN`

If `RoleARN` is present, every time the runner uploads to the cache:

1. The runner manager retrieves the original S3 credentials (specified through `AuthenticationType`, `AccessKey`, and `SecretKey`).
1. With the S3 credentials, the runner manager sends a request to the Amazon Security Token Service (STS) for [`AssumeRole`](https://docs.aws.amazon.com/STS/latest/APIReference/API_AssumeRole.html) with `RoleARN`.
   The policy request looks similar to this:

   ```json
   {
       "Version": "2012-10-17",
       "Statement": [
           {
               "Effect": "Allow",
               "Action": ["s3:PutObject"],
               "Resource": "arn:aws:s3:::<YOUR-BUCKET-NAME>/<CACHE-FILENAME>"
           }
       ]
   }
   ```

1. If the request is successful, the runner manager obtains temporary AWS credentials with a restricted session.
1. The runner manager passes these credentials and URL in the `s3://<bucket name>/<filename>` format to
   the cache archiver, which then uploads the file.

##### AssumeRole Prometheus metrics

When `RoleARN` is set, GitLab Runner exposes the following Prometheus metrics for monitoring STS
request behavior:

| Metric | Type | Description |
|--------|------|-------------|
| `gitlab_runner_cache_s3_assume_role_requests_in_flight` | Gauge | Number of `AssumeRole` requests to AWS STS in progress. |
| `gitlab_runner_cache_s3_assume_role_wait_seconds` | Histogram | Wait time to acquire a concurrency slot before issuing an `AssumeRole` request. |
| `gitlab_runner_cache_s3_assume_role_duration_seconds` | Histogram | Duration of `AssumeRole` API calls to AWS STS. |
| `gitlab_runner_cache_s3_assume_role_cache_hits_total` | Counter | Number of `AssumeRole` credential cache hits (STS call avoided). |
| `gitlab_runner_cache_s3_assume_role_cache_misses_total` | Counter | Number of `AssumeRole` credential cache misses (STS call made). |
| `gitlab_runner_cache_s3_assume_role_cached_credentials` | Gauge | Number of `AssumeRole` credentials held in the in-memory LRU cache. |
| `gitlab_runner_cache_s3_assume_role_failures_total` | Counter | Number of failed `AssumeRole` requests. |

#### Enable IAM roles for Kubernetes ServiceAccount resources

To use IAM roles for service accounts, an IAM OIDC provider [must exist for your cluster](https://docs.aws.amazon.com/eks/latest/userguide/enable-iam-roles-for-service-accounts.html). After an IAM OIDC provider is associated with your cluster, you can create an IAM role to associate to the service account of the runner.

1. On the **Create Role** window, under **Select type of trusted entity**, select **Web Identity**.
1. On the **Trusted Relationships tab** of the role:

   - The **Trusted entities** section must have the format:
     `arn:aws:iam::<ACCOUNT_ID>:oidc-provider/oidc.eks.<AWS_REGION>.amazonaws.com/id/<OIDC_ID>`.
     The **OIDC ID** can be found on EKS cluster's **Configuration** tab.

   - The **Condition** section must have the GitLab Runner service account
     defined in `rbac.serviceAccountName` or the default service account
     created if `rbac.create` is set to `true`:

     | Condition      | Key                                                    | Value |
     |----------------|--------------------------------------------------------|-------|
     | `StringEquals` | `oidc.eks.<AWS_REGION>.amazonaws.com/id/<OIDC_ID>:sub` | `system:serviceaccount:<GITLAB_RUNNER_NAMESPACE>:<GITLAB_RUNNER_SERVICE_ACCOUNT>` |

#### Use S3 Express One Zone buckets

{{< history >}}

- Introduced in GitLab Runner 17.5.0.

{{< /history >}}

> [!note]
> [S3 Express One Zone directory buckets do not work with `RoleARN`](https://gitlab.com/gitlab-org/gitlab-runner/-/work_items/38484#note_2313111840) because the runner manager cannot restrict access to one specific object.

1. Set up an S3 Express One Zone bucket by following the [Amazon tutorial](https://docs.aws.amazon.com/AmazonS3/latest/userguide/s3-express-getting-started.html).
1. Configure `config.toml` with `BucketName` and `BucketLocation`.
1. Set `DualStack` to `false` as S3 Express does not support dual-stack endpoints.

Example `config.toml`:

```toml
[runners.cache]
  Type = "s3"
  [runners.cache.s3]
    BucketName = "example-express--usw2-az1--x-s3"
    BucketLocation = "us-west-2"
    DualStack = false
```

### The `[runners.cache.gcs]` section

The following parameters define native support for Google Cloud Storage. For more information
about these values, see the
[Google Cloud Storage (GCS) authentication documentation](https://docs.cloud.google.com/storage/docs/authentication).

| Parameter         | Type   | Description |
|-------------------|--------|-------------|
| `CredentialsFile` | string | Path to the Google JSON key file. Only the `service_account` type is supported. If configured, this value takes precedence over the `AccessID` and `PrivateKey` configured directly in `config.toml`. |
| `AccessID`        | string | ID of GCP Service Account used to access the storage. |
| `PrivateKey`      | string | Private key used to sign GCS requests. |
| `BucketName`      | string | Name of the storage bucket where cache is stored. |
| `UniverseDomain`  | string | Universe domain for GCS requests (optional). For public Google Cloud, use `googleapis.com`. For Google Cloud Dedicated or other custom universe domains, specify the appropriate domain (for example, `custom.universe.com`). If you don't specify a domain, the default is `googleapis.com`. |

Examples:

**Credentials configured directly in `config.toml` file**:

```toml
[runners.cache]
  Type = "gcs"
  Path = "path/to/prefix"
  Shared = false
  [runners.cache.gcs]
    AccessID = "cache-access-account@test-project-123456.iam.gserviceaccount.com"
    PrivateKey = "-----BEGIN PRIVATE KEY-----\nXXXXXX\n-----END PRIVATE KEY-----\n"
    BucketName = "runners-cache"
    UniverseDomain = "googleapis.com"  # Optional
```

**Credentials in JSON file downloaded from GCP**:

```toml
[runners.cache]
  Type = "gcs"
  Path = "path/to/prefix"
  Shared = false
  [runners.cache.gcs]
    CredentialsFile = "/etc/gitlab-runner/service-account.json"
    BucketName = "runners-cache"
    UniverseDomain = "googleapis.com"  # Optional
```

**Application Default Credentials (ADC) from the metadata server in GCP**:

When you use GitLab Runner with Google Cloud ADC, you typically use the default service account. Then you don't need to supply credentials for the instance:

```toml
[runners.cache]
  Type = "gcs"
  Path = "path/to/prefix"
  Shared = false
  [runners.cache.gcs]
    BucketName = "runners-cache"
    UniverseDomain = "googleapis.com"  # Optional
```

If you use ADC, be sure that the service account that you use has the `iam.serviceAccounts.signBlob` permission. Typically this is done by granting the [Service Account Token Creator role](https://docs.cloud.google.com/iam/docs/service-account-permissions#token-creator-role) to the service account.

#### Workload Identity Federation for GKE

Workload Identity Federation for GKE is supported with application default credentials (ADC).
If you have issues getting workload identities to work:

- Check the runner pod logs (not the build log) for the message `ERROR: generating signed URL`.
  This error might indicate a permission issue, such as:

  ```plaintext
  IAM returned 403 Forbidden: Permission 'iam.serviceAccounts.getAccessToken' denied on resource (or it may not exist).
  ```

- Try the following `curl` commands from within the runner pod:

  ```shell
  curl -H "Metadata-Flavor: Google" http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/email
  ```

   This command should return the correct Kubernetes service account. Next, try to obtain an access token:

  ```shell
  curl -H "Metadata-Flavor: Google" http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/token?scopes=https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcloud-platform
  ```

   If the command succeeds, the result returns a JSON payload with an access token. If it fails, check the service account permissions.

### The `[runners.cache.azure]` section

The following parameters define native support for Azure Blob Storage. To learn more, view the
[Azure Blob Storage documentation](https://learn.microsoft.com/en-us/azure/storage/blobs/storage-blobs-introduction).
While S3 and GCS use the word `bucket` for a collection of objects, Azure uses the word
`container` to denote a collection of blobs.

| Parameter       | Type   | Description |
|-----------------|--------|-------------|
| `AccountName`   | string | Name of the Azure Blob Storage account used to access the storage. |
| `AccountKey`    | string | Storage account access key used to access the container. To omit `AccountKey` from the configuration, use [Azure workload or managed identities](#azure-workload-and-managed-identities). |
| `ContainerName` | string | Name of the [storage container](https://learn.microsoft.com/en-us/azure/storage/blobs/storage-blobs-introduction#containers) to save cache data in. |
| `StorageDomain` | string | Domain name [used to service Azure storage endpoints](https://learn.microsoft.com/en-us/azure/china/resources-developer-guide#check-endpoints-in-azure) (optional). Default is `blob.core.windows.net`. |

Example:

```toml
[runners.cache]
  Type = "azure"
  Path = "path/to/prefix"
  Shared = false
  [runners.cache.azure]
    AccountName = "<AZURE STORAGE ACCOUNT NAME>"
    AccountKey = "<AZURE STORAGE ACCOUNT KEY>"
    ContainerName = "runners-cache"
    StorageDomain = "blob.core.windows.net"
```

#### Azure workload and managed identities

{{< history >}}

- [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/27303) in GitLab Runner v17.5.0.

{{< /history >}}

To use Azure workload or managed identities, omit `AccountKey` from the
configuration. When `AccountKey` is blank, the runner attempts to:

1. Obtain temporary credentials by using [`DefaultAzureCredential`](https://github.com/Azure/azure-sdk-for-go/blob/main/sdk/azidentity/README.md#defaultazurecredential).
1. Get a [User Delegation Key](https://learn.microsoft.com/en-us/rest/api/storageservices/get-user-delegation-key).
1. Generate a SAS token with that key to access a Storage Account blob.

Ensure that the instance has the `Storage Blob Data Contributor`
role assigned to it. If the instance does not have access
to perform the actions above, GitLab Runner reports an
`AuthorizationPermissionMismatch` error.

To use Azure workload identities, add the `service_account` associated
with the identity and the pod label `azure.workload.identity/use` in the
`runner.kubernetes` section. For example, if `service_account` is
`gitlab-runner`:

```toml
  [runners.kubernetes]
    service_account = "gitlab-runner"
    [runners.kubernetes.pod_labels]
      "azure.workload.identity/use" = "true"
```

Ensure that the `service_account` has the `azure.workload.identity/client-id` annotation associated with it:

```yaml
serviceAccount:
  annotations:
    azure.workload.identity/client-id: <YOUR CLIENT ID HERE>
```

For GitLab 17.7 and later, this configuration is sufficient to set up workload identities.

However, for GitLab Runner 17.5 and 17.6, you must also configure the runner manager with:

- The `azure.workload.identity/use` pod label
- A service account to use with the workload identity

For example, with the GitLab Runner Helm chart:

```yaml
serviceAccount:
  name: "gitlab-runner"
podLabels:
  azure.workload.identity/use: "true"
```

The label is needed because the credentials are retrieved from different sources.
For cache downloads, the credentials are retrieved from the runner manager.
For cache uploads, credentials are retrieved from the pod that runs the [helper image](#helper-image).

For more details, see [issue 38330](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/38330).

## The `[runners.artifact]` section

{{< history >}}

- [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/5900) in GitLab Runner 18.10.
- `direct_download` [introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/7816) in GitLab Runner 19.6.

{{< /history >}}

The following parameters control how the runner uploads and downloads job artifacts.

The timeouts apply to artifact uploads.
In environments with slow networks, large artifacts, or high-latency storage backends,
the default 1-hour upload timeout may be insufficient. You might want to reduce it to fail faster.

Set `upload_timeout` to a value appropriate for your largest expected artifact size and available bandwidth.

| Parameter                 | Type     | Description |
|---------------------------|----------|-------------|
| `upload_timeout`          | duration | Optional. Maximum time for the entire artifact upload operation. Default: `1h`. |
| `response_header_timeout` | duration | Optional. Maximum time to wait for server response headers after the upload body is sent. Default: `10m`. |
| `direct_download`         | boolean  | Optional. When `true`, the runner asks GitLab to redirect artifact downloads to object storage on the first attempt. Set to `false` to always download artifacts through GitLab, for example when the runner can't reach object storage. If neither this parameter nor `FF_USE_DIRECT_DOWNLOAD` in `[runners.feature_flags]` is set, jobs can use the `ARTIFACT_DIRECT_DOWNLOAD` CI/CD variable. Replaces the deprecated `FF_USE_DIRECT_DOWNLOAD` [feature flag](feature-flags.md). Default: `true`. |

Example:

```toml
[runners.artifact]
  upload_timeout = "2h"
  response_header_timeout = "15m"
```

## The `[runners.kubernetes]` section

The following table lists configuration parameters available for the Kubernetes executor.
For more parameters, see the [documentation for the Kubernetes executor](../executors/kubernetes/_index.md).

| Parameter                    | Type    | Description |
|------------------------------|---------|-------------|
| `host`                       | string  | Optional. Kubernetes host URL. If not specified, the runner attempts to auto-discovery it. |
| `cert_file`                  | string  | Optional. Kubernetes auth certificate. |
| `key_file`                   | string  | Optional. Kubernetes auth private key. |
| `ca_file`                    | string  | Optional. Kubernetes auth ca certificate. |
| `image`                      | string  | Default container image to use for jobs when none is specified. |
| `allowed_images`             | array   | Wildcard list of container images that are allowed in `.gitlab-ci.yml`. If not present all images are allowed (equivalent to `["**"]`). Use with the [Docker](../executors/docker.md#restrict-docker-images-and-services) or [Kubernetes](../executors/kubernetes/_index.md#restrict-docker-images-and-services) executors. |
| `allowed_services`           | array   | Wildcard list of services that are allowed in `.gitlab-ci.yml`. If not present all images are allowed (equivalent to `["**"]`). Use with the [Docker](../executors/docker.md#restrict-docker-images-and-services) or [Kubernetes](../executors/kubernetes/_index.md#restrict-docker-images-and-services) executors. |
| `namespace`                  | string  | Namespace to run Kubernetes jobs in. |
| `privileged`                 | boolean | Run all containers with the privileged flag enabled. |
| `allow_privilege_escalation` | boolean | Optional. Runs all containers with the `allowPrivilegeEscalation` flag enabled. |
| `node_selector`              | table   | A `table` of `key=value` pairs of `string=string`. Limits the creation of pods to Kubernetes nodes that match all the `key=value` pairs. |
| `image_pull_secrets`         | array   | An array of items containing the Kubernetes `docker-registry` secret names used to authenticate container images pulling from private registries. |
| `logs_base_dir`              | string  | Base directory to be prepended to the generated path to store build logs. [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/37760) in GitLab Runner 17.2. |
| `scripts_base_dir`           | string  | Base directory to be prepended to the generated path to store build scripts. [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/37760) in GitLab Runner 17.2. |
| `service_account`            | string  | Default service account that job/executor pods use to communicate with the Kubernetes API. |

Example:

```toml
[runners.kubernetes]
  host = "https://45.67.34.123:4892"
  cert_file = "/etc/ssl/kubernetes/api.crt"
  key_file = "/etc/ssl/kubernetes/api.key"
  ca_file = "/etc/ssl/kubernetes/ca.crt"
  image = "golang:1.8"
  privileged = true
  allow_privilege_escalation = true
  image_pull_secrets = ["docker-registry-credentials", "optional-additional-credentials"]
  allowed_images = ["ruby:*", "python:*", "php:*"]
  allowed_services = ["postgres:9.4", "postgres:latest"]
  logs_base_dir = "/tmp"
  scripts_base_dir = "/tmp"
  [runners.kubernetes.node_selector]
    gitlab = "true"
```

## Helper image

When you use `docker`, `docker+machine`, or `kubernetes` executors, GitLab Runner uses a specific container
to handle Git, artifacts, and cache operations. This container is created from an image named `helper image`.

The helper image is available for amd64, arm, arm64, s390x, ppc64le, and riscv64 architectures. It contains
a `gitlab-runner-helper` binary, which is a special compilation of GitLab Runner binary. It contains only a subset
of available commands, and Git, Git LFS, and SSL certificates store.

The helper image has these flavors: `alpine`, `alpine-latest`, `ubi-fips` and `ubuntu`.
The `alpine` image is the default due to its small footprint.
Using `helper_image_flavor = "ubuntu"` selects the `ubuntu` flavor of the helper image.

In GitLab Runner 16.1 to 17.1, the `alpine` flavor is an alias for `alpine3.18`. In GitLab Runner 17.2 to 17.6, it's an alias for `alpine3.19`. In GitLab Runner 17.7 and later, it's an alias for `alpine3.21`.
In GitLab Runner 18.4 and later, it's an alias for `alpine-latest`.

The `alpine-latest` flavor is built on the Alpine Linux release in the base image of each GitLab Runner release.
The Alpine version changes only in a new GitLab Runner release, including a patch release.
A tag that includes the GitLab Runner version, for example, `alpine-latest-x86_64-v19.7.0`,
keeps the Alpine version it was built with.
Even though the tag says `alpine-latest`, it means `alpine-latest` at the time of the build.
The Alpine image is pinned at the point in time of the release.
A tag with `latest` in place of the version, for example, `x86_64-latest`, points to the newest GitLab Runner release.
A patch release for an older version does not change what this tag points to.
To keep using the same helper image, including its Alpine version,
[pin the helper image](#pin-the-helper-image).

GitLab Runner 19.7 and later do not publish `alpine3.21` images, because Alpine 3.21 reached end of life on November 1, 2026.
If you set `helper_image_flavor = "alpine3.21"`, jobs fail because the helper image does not exist, and the job log shows a warning. Set `helper_image_flavor` to `alpine-latest` instead.

When GitLab Runner is installed from the `DEB` or `RPM` packages, images for the supported architectures are installed on the host.
If Docker Engine can't find the specified image version, the runner automatically downloads it before running the job. Both the
`docker` and `docker+machine` executors work this way.

For the `alpine` flavors, only the default `alpine` flavor image is included in the package. All other flavors are downloaded from the registry.

The `kubernetes` executor and manual installations of GitLab Runner work differently.

- For manual installations, the `gitlab-runner-helper` binary is not included.
- For the `kubernetes` executor, the Kubernetes API doesn't allow the `gitlab-runner-helper` image to be loaded from a local archive.

In both cases, GitLab Runner [downloads the helper image](#helper-image-registry).
The GitLab Runner revision and architecture define which tag to download.

### Helper image configuration for Kubernetes on Arm

By default, the correct [helper image for your architecture](../executors/kubernetes/_index.md#operating-system-architecture-and-windows-kernel-version)
is selected. If you need to set a custom `helper_image` path to use the `arm64` helper image on `arm64` Kubernetes clusters, set the following values
in your [configuration file](../executors/kubernetes/_index.md#configuration-settings):

```toml
[runners.kubernetes]
  helper_image = "my.registry.local/gitlab/gitlab-runner-helper:arm64-v${CI_RUNNER_VERSION}"
```

### Windows helper image selection

On Windows, GitLab Runner automatically selects the helper image that matches the host's Windows
version and CPU architecture (`x86_64` or `arm64`).

> [!note]
> ARM64 helper images are currently only available on Windows Server 2025 (24H2).

For the list of available images, see [Windows helper images](../executors/docker.md#windows-helper-images).

### Runner images that use an old version of Alpine Linux

{{< history >}}

- [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/3122) in GitLab Runner 14.5.

{{< /history >}}

The `alpine` images use the latest Alpine Linux version.

For the helper image, change the `helper_image_flavor` or read the [Helper image](#helper-image) section.

For the GitLab Runner image, use `alpine` as a prefix in the image tag, before the version:

```shell
docker pull gitlab/gitlab-runner:alpine-v19.7.0
```

GitLab Runner 19.7 and later do not publish `alpine3.21` runner images, so the `gitlab/gitlab-runner:alpine3.21`
tag no longer gets updates. If you use that tag, use `gitlab/gitlab-runner:alpine` instead.

### Alpine `pwsh` images

In GitLab Runner 17.8 and later, the `alpine-latest` flavor has a `pwsh` variant.
This image installs the PowerShell `linux-musl` build on top of the Alpine base image.

Example:

```shell
docker pull registry.gitlab.com/gitlab-org/gitlab-runner/gitlab-runner-helper:alpine-latest-x86_64-v19.7.0-pwsh
```

### Helper image registry

In GitLab 15.0 and earlier, you configure helper images to use images from Docker Hub.

In GitLab 15.1 and later, the helper image is pulled from the GitLab Container Registry on GitLab.com at `registry.gitlab.com/gitlab-org/gitlab-runner/gitlab-runner-helper:x86_64-v${CI_RUNNER_VERSION}`.
GitLab Self-Managed instances also pull the helper image from the GitLab Container Registry on GitLab.com by default.
To check the status of the GitLab Container Registry on GitLab.com, see [GitLab System Status](https://status.gitlab.com/).

### Override the helper image

In some cases, you might need to override the helper image for the following reasons:

1. **Speed up jobs execution**: In environments with slower internet connection, downloading the
   same image multiple times can increase the time it takes to execute a job. Downloading the helper image from
   a local registry, where the exact copy of `registry.gitlab.com/gitlab-org/gitlab-runner/gitlab-runner-helper:XYZ` is stored, can speed things up.
1. **Security concerns**: You may not want to download external dependencies that were not checked before. There
   might be a business rule to use only dependencies that were reviewed and stored in local repositories.
1. **Build environments without internet access**: If you have [Kubernetes clusters installed in an offline environment](../install/operator.md#install-gitlab-runner-operator-on-kubernetes-clusters-in-offline-environments), you can use a local image registry or package repository to pull images used in CI/CD jobs.
1. **Additional software**: You may want to install some additional software to the helper image, like
   `openssh` to support submodules accessible with `git+ssh` instead of `git+http`.

In these cases, you can configure a custom image by using the `helper_image` configuration field,
which is available for the `docker`, `docker+machine`, and `kubernetes` executors:

```toml
[[runners]]
  (...)
  executor = "docker"
  [runners.docker]
    (...)
    helper_image = "my.registry.local/gitlab/gitlab-runner-helper:tag"
```

The version of the helper image should be considered to be strictly coupled with the version of GitLab Runner.
One of the main reasons for providing these images is that GitLab Runner is using the
`gitlab-runner-helper` binary. This binary is compiled from part of the GitLab Runner source. This binary uses an internal
API that is expected to be the same in both binaries.

By default, GitLab Runner references a `registry.gitlab.com/gitlab-org/gitlab-runner/gitlab-runner-helper:XYZ` image, where `XYZ` is based
on the GitLab Runner architecture and Git revision. You can define the
image version by using one of the
[version variables](https://gitlab.com/gitlab-org/gitlab-runner/blob/main/common/version.go#L60-61):

```toml
[[runners]]
  (...)
  executor = "docker"
  [runners.docker]
    (...)
    helper_image = "my.registry.local/gitlab/gitlab-runner-helper:x86_64-v${CI_RUNNER_VERSION}"
```

With this configuration, GitLab Runner instructs the executor to use the image in version `x86_64-v${CI_RUNNER_VERSION}`,
which is based on its compilation data. After updating GitLab Runner to a new version, GitLab
Runner tries to download the proper image. The image should be uploaded to the registry
before upgrading GitLab Runner, otherwise the jobs start failing with a "No such image" error.

The helper image is tagged by `$CI_RUNNER_VERSION` in addition to `$CI_RUNNER_REVISION`. Both tags are
valid and point to the same image.

```toml
[[runners]]
  (...)
  executor = "docker"
  [runners.docker]
    (...)
    helper_image = "my.registry.local/gitlab/gitlab-runner-helper:x86_64-v${CI_RUNNER_VERSION}"
```

On Windows, the `v${CI_RUNNER_VERSION}` and `v${CI_RUNNER_VERSION}-pwsh` tags include only one
Windows version. On an older Windows host, use a tag with an explicit Windows version, such as
`v${CI_RUNNER_VERSION}-servercore21H2`. For more information, see
[Windows helper images](../executors/docker.md#windows-helper-images).

#### When using PowerShell Core

An additional version of the helper image for Linux,
which contains PowerShell Core, is published with the `registry.gitlab.com/gitlab-org/gitlab-runner/gitlab-runner-helper:XYZ-pwsh` tag.

### Pin the helper image

When you set `helper_image`, the Docker executor pulls that image.
It does not use the helper image that is packaged with GitLab Runner.

The GitLab Runner release process does not replace or re-release a tag that includes a GitLab Runner version,
for example, `x86_64-v19.7.0`. A registry does technically allow a tag to be overwritten. Using a pinned digest provides a client-side guarantee that the image never changes.

> [!warning]
> A pinned image does not receive security fixes and does not change when you upgrade GitLab Runner.
> To get the fixes, upgrade GitLab Runner and change the tag and digest to the helper image of the same release.

To pin the helper image:

1. Find the digest of the helper image. Run this command and use the top-level value of `Digest`:

   ```shell
   docker buildx imagetools inspect registry.gitlab.com/gitlab-org/gitlab-runner/gitlab-runner-helper:x86_64-v19.7.0
   ```

1. In the `config.toml` file, add the image tag and digest to `helper_image`:

   ```toml
   [[runners]]
     (...)
     executor = "docker"
     [runners.docker]
       (...)
       helper_image = "registry.gitlab.com/gitlab-org/gitlab-runner/gitlab-runner-helper:x86_64-v19.7.0@sha256:<digest>"
   ```

   For the Kubernetes executor, set `helper_image` in the `[runners.kubernetes]` section.

The container runtime pulls the image by digest and ignores the tag. When you pin the image:

- Match the GitLab Runner version in the tag to the GitLab Runner version that you use.
- Use the tag and digest for the architecture of your host. Each architecture has its own tag and digest.
  For example, use `arm64-v19.7.0` on an `arm64` host. The `x86_64` tag does not run on `arm64` hosts.
- To use one digest for all architectures, use a multi-architecture tag, for example, `alpine-latest-v19.7.0`.
  Run the command in step 1 with this tag, not an architecture tag. Its digest is the digest of the image index,
  and the container runtime picks the image for the host architecture.
- Use the digest from the registry that you pull the image from. If you copy the image to your own
  registry, the digest can be different.

If you do not have `buildx`, use `crane digest` instead. The `docker manifest inspect` command does not
print the top-level digest.

To find the Alpine Linux version of an image, run:

```shell
docker run --rm --entrypoint cat registry.gitlab.com/gitlab-org/gitlab-runner/gitlab-runner-helper:x86_64-v19.7.0 /etc/alpine-release
```

## The `[runners.custom_build_dir]` section

{{< history >}}

- [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/1267) in GitLab Runner 11.10.

{{< /history >}}

This section defines [custom build directories](https://docs.gitlab.com/ci/runners/configure_runners/#custom-build-directories) parameters.

This feature, if not configured explicitly, is
enabled by default for `kubernetes`, `docker`, `docker+machine`, `docker autoscaler`, and `instance`
executors. For all other executors, it is disabled by default.

This feature requires that `GIT_CLONE_PATH` is in a path defined
in `runners.builds_dir`. To use the `builds_dir`, use the
`$CI_BUILDS_DIR` variable.

By default, this feature is enabled only for `docker` and `kubernetes` executors,
because they provide a good way to separate resources. This feature can be
explicitly enabled for any executor, but use caution when you use it
with executors that share `builds_dir` and have `concurrent > 1`.

| Parameter | Type    | Description |
|-----------|---------|-------------|
| `enabled` | boolean | Allow user to define a custom build directory for a job. |

Example:

```toml
[runners.custom_build_dir]
  enabled = true
```

### Default Build Directory

GitLab Runner clones the repository to a path that exists under a
base path better known as the _Builds Directory_. The default location
of this base directory depends on the executor. For:

- [Kubernetes](../executors/kubernetes/_index.md),
  [Docker](../executors/docker.md) and [Docker Machine](../executors/docker_machine.md) executors, it is
  `/builds` inside of the container.
- [Instance](../executors/instance.md), it is
  `~/builds` in the home directory of the user configured to handle the
  SSH or WinRM connection to the target machine.
- [Docker Autoscaler](../executors/docker_autoscaler.md), it is
  `/builds` inside of the container.
- [Shell](../executors/shell.md) executor, it is `$PWD/builds`.
- [SSH](../executors/ssh.md), [VirtualBox](../executors/virtualbox.md)
  and [Parallels](../executors/parallels.md) executors, it is
  `~/builds` in the home directory of the user configured to handle the
  SSH connection to the target machine.
- [Custom](../executors/custom.md) executors, no default is provided and
  it must be explicitly configured, otherwise, the job fails.

The used _Builds Directory_ may be defined explicitly by the user with the
[`builds_dir`](#the-runners-section)
setting.

> [!note]
> You can also specify
> [`GIT_CLONE_PATH`](https://docs.gitlab.com/ci/runners/configure_runners/#custom-build-directories)
> if you want to clone to a custom directory, and the guideline below
> doesn't apply.

GitLab Runner uses the _Builds Directory_ for all the jobs that it
runs, but nests them using a specific pattern
`{builds_dir}/$RUNNER_TOKEN_KEY/$CONCURRENT_PROJECT_ID/$NAMESPACE/$PROJECT_NAME`.
For example: `/builds/2mn-ncv-/0/user/playground`.

GitLab Runner does not stop you from storing things inside of the
_Builds Directory_. For example, you can store tools inside of
`/builds/tools` that can be used during CI execution. We **HIGHLY**
discourage this, you should never store anything inside of the _Builds
Directory_. GitLab Runner should have total control over it and does not
provide stability in such cases. If you have dependencies that are
required for your CI, you must install them in some other
place.

## Cleaning Git configuration

{{< history >}}

- [Introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/5438) in GitLab Runner 17.10.

{{< /history >}}

At the beginning and end of every build, GitLab Runner removes the following
files from the repository and its submodules:

- Git lock files (every `*.lock` file under `.git`)
- Post-checkout hooks (`hooks/post-checkout`)

If you enable `clean_git_config`, the following additional files or directories
are removed from the repository, its submodules, and the Git template directory:

- `.git/config` file
- `.git/hooks` directory

This cleanup prevents custom, ephemeral, or potentially malicious Git configuration
from caching between jobs.

Before GitLab Runner 17.10, cleanups behaved differently:

- Git lock files and Post-checkout hooks cleanup only occurred at the
  beginning of a job and not at the end.
- Other Git configurations (now controlled by `clean_git_config`) were not removed unless
  `FF_ENABLE_JOB_CLEANUP` was set. When you set this flag, only the main repository's
  `.git/config` was deleted but not submodule configurations.

The `clean_git_config` setting defaults to `true`. But, it defaults to `false` when:

- [Shell executor](../executors/shell.md) is used.
- [Git strategy](https://docs.gitlab.com/ci/runners/configure_runners/#git-strategy)
  is set to `none`.

Explicit `clean_git_config` configuration takes precedence over the default
setting.

## The `[runners.referees]` section

Use GitLab Runner referees to pass extra job monitoring data to GitLab. Referees are workers in the runner manager that query and collect additional data related to a job. The results
are uploaded to GitLab as job artifacts.

### Use the Metrics Runner referee

If the machine or container running the job exposes [Prometheus](https://prometheus.io) metrics, GitLab Runner can query the Prometheus server for the entirety of the job duration. After the metrics are received, they are uploaded as a job artifact that can be used for analysis later.

Only the [`docker-machine` executor](../executors/docker_machine.md) supports the referee.

### Configure the Metrics Runner Referee for GitLab Runner

Define `[runner.referees]` and `[runner.referees.metrics]` in your `config.toml` file in a `[[runner]]` section and add the following fields:

| Setting              | Description |
|----------------------|-------------|
| `prometheus_address` | The server that collects metrics from GitLab Runner instances. It must be accessible by the runner manager when the job finishes. |
| `query_interval`     | The frequency the Prometheus instance associated with a job is queried for time series data, defined as an interval (in seconds). |
| `queries`            | An array of [PromQL](https://prometheus.io/docs/prometheus/latest/querying/basics/) queries that are executed for each interval. |

Here is a complete configuration example for `node_exporter` metrics:

```toml
[[runners]]
  [runners.referees]
    [runners.referees.metrics]
      prometheus_address = "http://localhost:9090"
      query_interval = 10
      metric_queries = [
        "arp_entries:rate(node_arp_entries{{selector}}[{interval}])",
        "context_switches:rate(node_context_switches_total{{selector}}[{interval}])",
        "cpu_seconds:rate(node_cpu_seconds_total{{selector}}[{interval}])",
        "disk_read_bytes:rate(node_disk_read_bytes_total{{selector}}[{interval}])",
        "disk_written_bytes:rate(node_disk_written_bytes_total{{selector}}[{interval}])",
        "memory_bytes:rate(node_memory_MemTotal_bytes{{selector}}[{interval}])",
        "memory_swap_bytes:rate(node_memory_SwapTotal_bytes{{selector}}[{interval}])",
        "network_tcp_active_opens:rate(node_netstat_Tcp_ActiveOpens{{selector}}[{interval}])",
        "network_tcp_passive_opens:rate(node_netstat_Tcp_PassiveOpens{{selector}}[{interval}])",
        "network_receive_bytes:rate(node_network_receive_bytes_total{{selector}}[{interval}])",
        "network_receive_drops:rate(node_network_receive_drop_total{{selector}}[{interval}])",
        "network_receive_errors:rate(node_network_receive_errs_total{{selector}}[{interval}])",
        "network_receive_packets:rate(node_network_receive_packets_total{{selector}}[{interval}])",
        "network_transmit_bytes:rate(node_network_transmit_bytes_total{{selector}}[{interval}])",
        "network_transmit_drops:rate(node_network_transmit_drop_total{{selector}}[{interval}])",
        "network_transmit_errors:rate(node_network_transmit_errs_total{{selector}}[{interval}])",
        "network_transmit_packets:rate(node_network_transmit_packets_total{{selector}}[{interval}])"
      ]
```

Metrics queries are in `canonical_name:query_string` format. The query string supports two variables that are replaced during execution:

| Setting      | Description |
|--------------|-------------|
| `{selector}` | Replaced with a `label_name=label_value` pair that selects metrics generated in Prometheus by a specific GitLab Runner instance. |
| `{interval}` | Replaced with the `query_interval` parameter from the `[runners.referees.metrics]` configuration for this referee. |

For example, a shared GitLab Runner environment that uses the `docker-machine` executor would have a `{selector}` similar to `node=shared-runner-123`.
