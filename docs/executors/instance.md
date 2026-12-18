---
stage: Verify
group: Runner Core
info: To determine the technical writer assigned to the Stage/Group associated with this page, see <https://handbook.gitlab.com/handbook/marketing/product-and-technical-marketing/technical-writing/#assignments>
title: Instance executor
---

{{< history >}}

- Introduced in GitLab Runner 15.11.0 as an [experiment](https://docs.gitlab.com/policy/development_stages_support/#experiment).
- [Changed](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/29404) to [beta](https://docs.gitlab.com/policy/development_stages_support/#beta) in GitLab Runner 16.6.
- [Generally available](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/29221) in GitLab Runner 17.1.

{{< /history >}}

The instance executor is an autoscale-enabled executor that creates instances on demand to accommodate
the expected volume of jobs that the runner manager processes.

You can use the instance executor when jobs need full access to the host instance, operating system, and
attached devices. The instance executor can also be configured to accommodate single-tenant and multi-tenant jobs
with various levels of isolation and security.

## Nested virtualization

The instance executor supports nested virtualization with the GitLab-developed
[nesting daemon](https://gitlab.com/gitlab-org/fleeting/nesting). The nesting daemon enables creation
and deletion of pre-configured virtual machines on host systems used for isolated and short-lived workloads, like jobs.
Nesting is only supported on Apple Silicon instances.

## Prepare the environment for autoscaling

Before you start, review the
[prerequisites and common pitfalls](../runner_autoscale/gitlab-runner-autoscaler.md#prerequisites-and-common-pitfalls).

To prepare the environment for autoscaling:

1. [Install a fleeting plugin](../fleet_scaling/fleeting.md#install-a-fleeting-plugin) for your target platform
   where the runner manager is installed and configured.
1. Create a VM image for the platform you're using. The image must include:
   - Git
   - GitLab Runner binary

     To process job artifacts and cache, install the GitLab Runner binary on the virtual machine and keep the
     runner executable in the default path.

   - Dependencies required by the jobs you plan to run

   > [!note]
   > The VM image does not require GitLab Runner to run. The instances launched using the VM image must not register
   > themselves as runners in GitLab.

### GitLab Runner binary for native steps

On instance executors, jobs with the `run` keyword run as [native steps](https://docs.gitlab.com/ci/functions/)
automatically and do require the `gitlab-runner` binary. Unlike the
[Docker executor](docker.md#native-step-runner-integration), no feature flag is needed.
Native steps are not supported on Windows instances.

If you plan to use native steps:

- The `gitlab-runner` binary must be on the instance `PATH`.
- Keep the binary at the same version as the runner manager (a mismatch logs a warning but does not fail the job).

**SSH session limits:**

Each `native-steps` job opens two concurrent SSH sessions to the instance (one for the `step-runner` server and one
for the proxy connection). If you set `capacity_per_instance` greater than 1, set `MaxSessions` in `sshd_config` to
at least `2 * capacity_per_instance`. Otherwise, jobs can fail with an opaque connection error when OpenSSH default
limit (10) is reached.

## Configure the executor to autoscale

Prerequisites:

- You must be an administrator.

To configure the instance executor for autoscaling, update the following sections in the `config.toml`:

- [`[runners.autoscaler]`](../configuration/advanced-configuration.md#the-runnersautoscaler-section)
- [`[runners.instance]`](../configuration/advanced-configuration.md#the-runnersinstance-section)

### Dedicated autoscaling groups for each runner configuration

Each instance executor configuration must have its own dedicated autoscaling resource:

- For AWS, a dedicated Auto Scaling group
- For GCP, a dedicated instance group
- For Azure, a dedicated scale set

Do not share these autoscaling resources across:

- Multiple runner managers (separate GitLab Runner installations)
- Multiple `[[runners]]` entries in the same runner manager's `config.toml`

The instance executor keeps track of the instance state that must be synchronized with the cloud
provider's autoscaling resource. When multiple systems attempt to manage the same autoscaling
resource, they might issue conflicting scaling commands, resulting in unpredictable behavior, job
failures, and potentially higher costs.

### Configure an AWS Auto Scaling group

The instance executor manages all scaling for an AWS Auto Scaling group.
Configure the group with these settings:

| Setting | Value | Reason |
|---------|-------|-------------|
| Desired capacity and minimum capacity | `0` | The runner sets the desired capacity. A minimum above `0` keeps instances running that the runner can't remove. |
| Maximum capacity | `max_instances` in `[runners.autoscaler]`, or higher | The group must allow as many instances as the runner can request. |
| Scaling policy | None | A scaling policy changes the desired capacity that the runner sets. When this happens, the AWS fleeting plugin logs an `out-of-sync capacity` error. |
| Instance scale-in protection | Turned on | Without scale-in protection, AWS can terminate any instance when the desired capacity is lowered, including an instance that is running a job. The job then fails with a [`remote command exited without exit status or exit signal` error](#remote-command-exited-without-exit-status-or-exit-signal). |
| `AZRebalance` process | Suspended | AWS can terminate instances to even out the number of instances across Availability Zones. The runner does not request these terminations, and jobs can fail with an [`unable to acquire instance: context deadline exceeded` error](docker_autoscaler.md#error-preparation-failed-unable-to-acquire-instance-context-deadline-exceeded). |

If scale-in protection is turned off, the AWS fleeting plugin logs the error
`new instances are not protected from scale in and should be` when it starts.

The runner manager also needs an IAM policy with the
[recommended permissions](https://gitlab.com/gitlab-org/fleeting/plugins/aws#recommended-iam-policy).
When `use_static_credentials` in `[runners.autoscaler.connector_config]` is `false`, which is the default:

- For Linux and macOS instances, the plugin uses `ec2-instance-connect:SendSSHPublicKey`
  to send an SSH public key to each instance through EC2 Instance Connect.
- For Windows instances, the plugin uses `ec2:GetPasswordData` to get the password that AWS provisions.
  You must also set `key_path` in `[runners.autoscaler.connector_config]` to the RSA private key
  of the EC2 key pair that the instances use. The plugin uses this key to decrypt the password.

## Preemptive mode

Preemptive mode controls whether the runner requests jobs only when idle capacity is available.
Preemptive mode is turned on by default when `idle_count` is greater than `0`. For more information,
see [preemptive mode](../configuration/advanced-configuration.md#preemptive-mode).

## AWS autoscaling group configuration examples

### One job per instance

Prerequisites:

- An AMI with at least `git` and GitLab Runner installed.
- An AWS Auto Scaling group. For the required settings, see [configure an AWS Auto Scaling group](#configure-an-aws-auto-scaling-group).
- An IAM Policy with the [correct permissions](https://gitlab.com/gitlab-org/fleeting/plugins/aws#recommended-iam-policy).

This configuration supports:

- A capacity of `1` for each instance.
- A use count of `1`.
- An idle count of `5`.
- An idle time of 20 minutes.
- A maximum instance count of `10`.

When the capacity and use count are set to `1`, each job is given a secure ephemeral instance that cannot be
affected by other jobs. When the job completes, the instance it was executed on is deleted immediately.

When the capacity for each instance is `1`, and the idle count is `5`, the runner keeps 5 whole instances
available for future demand. These instances remain for at least 20 minutes.

The runner `concurrent` field is set to 10 (maximum number of instances * capacity per instance).

```toml
concurrent = 10

[[runners]]
  name = "instance autoscaler example"
  url = "https://gitlab.com"
  token = "<token>"
  shell = "sh"

  executor = "instance"

  # Autoscaler config
  [runners.autoscaler]
    plugin = "aws" # run `gitlab-runner fleeting install` to install the plugin

    capacity_per_instance = 1
    max_use_count = 1
    max_instances = 10

    [runners.autoscaler.plugin_config] # plugin specific configuration (see plugin documentation)
      name             = "my-linux-asg"                # AWS Autoscaling Group name
      profile          = "default"                     # optional, default is 'default'
      config_file      = "/home/user/.aws/config"      # optional, default is '~/.aws/config'
      credentials_file = "/home/user/.aws/credentials" # optional, default is '~/.aws/credentials'

    [runners.autoscaler.connector_config]
      username          = "ec2-user"
      use_external_addr = true

    [[runners.autoscaler.policy]]
      idle_count = 5
      idle_time = "20m0s"
```

### Five jobs per instance with unlimited uses

Prerequisites:

- An AMI with at least `git` and GitLab Runner installed.
- An AWS Auto Scaling group. For the required settings, see [configure an AWS Auto Scaling group](#configure-an-aws-auto-scaling-group).
- An IAM Policy with the [correct permissions](https://gitlab.com/gitlab-org/fleeting/plugins/aws#recommended-iam-policy).

This configuration supports:

- A capacity of `5` for each instance.
- An unlimited use count.
- An idle count of `5`.
- An idle time of 20 minutes.
- A maximum instance count of `10`.

When you set the capacity per instance to `5` with unlimited use count, each instance concurrently
executes five jobs throughout the instance lifetime.

When the idle count is `5` and the capacity for each instance is `5`, a new instance is created
whenever the idle capacity falls below five. Idle instances remain for at least 20 minutes.

Jobs executed in these environments should be **trusted** as there is little isolation between
them and each job can affect the performance of another.

The runner `concurrent` field is set to 50 (maximum number instances * capacity per instance).

```toml
concurrent = 50

[[runners]]
  name = "instance autoscaler example"
  url = "https://gitlab.com"
  token = "<token>"
  shell = "sh"

  executor = "instance"

  # Autoscaler config
  [runners.autoscaler]
    plugin = "aws" # run `gitlab-runner fleeting install` to install the plugin

    capacity_per_instance = 5
    max_use_count = 0
    max_instances = 10

    [runners.autoscaler.plugin_config] # plugin specific configuration (see plugin documentation)
      name             = "my-windows-asg"              # AWS Autoscaling Group name
      profile          = "default"                     # optional, default is 'default'
      config_file      = "/home/user/.aws/config"      # optional, default is '~/.aws/config'
      credentials_file = "/home/user/.aws/credentials" # optional, default is '~/.aws/credentials'

    [runners.autoscaler.connector_config]
      username          = "Administrator"
      timeout           = "5m0s"
      use_external_addr = true

    [[runners.autoscaler.policy]]
      idle_count = 5
      idle_time = "20m0s"
```

### Two jobs per instance, unlimited uses, nested virtualization on EC2 Mac instances

Prerequisites:

- An Apple Silicon AMI with [nesting](https://gitlab.com/gitlab-org/fleeting/nesting)
  and [Tart](https://github.com/openai/tart) installed.
- The Tart VM images that the runner uses. The VM images are specified by the `image` keyword
  of the job. The VM images should have at least `git` and GitLab Runner installed.
- An AWS Auto Scaling group. For the required settings, see [configure an AWS Auto Scaling group](#configure-an-aws-auto-scaling-group).
  For information about how to set up an Auto Scaling group for macOS, see [Implementing autoscaling for EC2 Mac instances](https://aws.amazon.com/blogs/compute/implementing-autoscaling-for-ec2-mac-instances/).
- An IAM policy with the [correct permissions](https://gitlab.com/gitlab-org/fleeting/plugins/aws#recommended-iam-policy).

This configuration supports:

- A capacity of `2` for each instance.
- An unlimited use count.
- Nested virtualization to support isolated jobs. Nested virtualization is only available
  for Apple silicon instances with [nesting](https://gitlab.com/gitlab-org/fleeting/nesting) installed.
- An idle count of `2`.
- An idle time of 24 hours.
- A maximum instance count of `4`.

When the capacity for each instance is `2` and the use count is unlimited, each instance concurrently
executes 2 jobs for the lifetime of the instance.

When the idle count is `2`, a new instance is created whenever the idle capacity falls below `2`.
Idle instances remain for at
least 24 hours. This time frame is due to the 24 hour minimal allocation period of AWS MacOS instance hosts.

Jobs executed in this environment do not need to be trusted because
[nesting](https://gitlab.com/gitlab-org/fleeting/nesting) is used for nested virtualization of each job. This
only works on Apple silicon instances.

The runner `concurrent` field is set to 8 (maximum number instances * capacity per instance).

```toml
concurrent = 8

[[runners]]
  name = "macos applesilicon autoscaler example"
  url = "https://gitlab.com"
  token = "<token>"
  executor = "instance"

  [runners.instance]
    allowed_images = ["*"] # allow any nesting image

  [runners.autoscaler]
    capacity_per_instance = 2 # AppleSilicon can only support 2 VMs per host
    max_use_count = 0
    max_instances = 4

    plugin = "aws" # run `gitlab-runner fleeting install` to install the plugin

    [[runners.autoscaler.policy]]
      idle_count = 2
      idle_time  = "24h" # AWS's MacOS instances

    [runners.autoscaler.connector_config]
      username = "ec2-user"
      key_path = "macos-key.pem"
      timeout  = "1h" # connecting to a MacOS instance can take some time, as they can be slow to provision

    [runners.autoscaler.plugin_config]
      name = "mac2metal"
      region = "us-west-2"

    [runners.autoscaler.vm_isolation]
      enabled = true
      nesting_host = "unix:///Users/ec2-user/Library/Application Support/nesting.sock"

    [runners.autoscaler.vm_isolation.connector_config]
      username = "nested-vm-username"
      password = "nested-vm-password"
      timeout  = "20m"
```

## Google Cloud instance group configuration examples

### One job per instance using a Google Cloud instance group

Prerequisites:

- A custom image with at least `git` and GitLab Runner installed.
- A Google Cloud instance group where the autoscaling mode is set to `do not autoscale`. The runner handles the scaling.
- An IAM policy with the [correct permissions](https://gitlab.com/gitlab-org/fleeting/plugins/googlecloud#required-permissions).
  If you're deploying your runner in a GKE cluster, you can add an IAM binding
  between the Kubernetes service account and the GCP service account.
  You can add this binding with the `iam.workloadIdentityUser` role to authenticate
  to GCP instead of using a key file with `credentials_file`.

This configuration supports:

- A capacity per instance of 1
- A use count of 1
- An idle count of 5
- An idle time of 20 minutes
- A maximum instance count of 10

When the capacity and use count are both set to `1`, each job is given a secure ephemeral instance that cannot be
affected by other jobs. When the job completes, the instance it was executed on is immediately deleted.

When the idle count is set to `5`, the runner keeps 5 instances available for future demand (because the capacity per instance is 1).
These instances stay for at least 20 minutes.

The runner `concurrent` field is set to 10 (maximum number instances * capacity per instance).

```toml
concurrent = 10

[[runners]]
  name = "instance autoscaler example"
  url = "https://gitlab.com"
  token = "<token>"
  shell = "sh"

  executor = "instance"

  # Autoscaler config
  [runners.autoscaler]
    plugin = "googlecloud" # run `gitlab-runner fleeting install` to install the plugin

    capacity_per_instance = 1
    max_use_count = 1
    max_instances = 10

    [runners.autoscaler.plugin_config] # plugin specific configuration (see plugin documentation)
      name             = "my-linux-instance-group" # Google Cloud Instance Group name
      project          = "my-gcp-project"
      zone             = "europe-west1-c"
      credentials_file = "/home/user/.config/gcloud/application_default_credentials.json" # optional, default is '~/.config/gcloud/application_default_credentials.json'

    [runners.autoscaler.connector_config]
      username          = "runner"
      use_external_addr = true

    [[runners.autoscaler.policy]]
      idle_count = 5
      idle_time = "20m0s"
```

### Five jobs per instance, unlimited uses, using Google Cloud Instance group

Prerequisites:

- A custom image with at least `git` and GitLab Runner installed.
- An Instance group. For the "Autoscaling mode" select "do not autoscale", as Runner handles the scaling.
- An IAM Policy with the [correct permissions](https://gitlab.com/gitlab-org/fleeting/plugins/googlecloud#required-permissions).

This configuration supports:

- A capacity per instance of 5
- An unlimited use count
- An idle count of 5
- An idle time of 20 minutes
- A maximum instance count of 10

When the capacity is set `5` and the use count is unlimited, each instance concurrently
executes 5 jobs for the lifetime of the instance.

Jobs executed in these environments should be **trusted** as there is little isolation between them and each job
can affect the performance of another.

When the idle count is `5`, a new instance is created whenever the idle capacity falls below `5`.
Idle instances stay for at least 20 minutes.

The runner `concurrent` field is set to 50 (maximum number instances * capacity per instance).

```toml
concurrent = 50

[[runners]]
  name = "instance autoscaler example"
  url = "https://gitlab.com"
  token = "<token>"
  shell = "sh"

  executor = "instance"

  # Autoscaler config
  [runners.autoscaler]
    plugin = "googlecloud" # run `gitlab-runner fleeting install` to install the plugin

    capacity_per_instance = 5
    max_use_count = 0
    max_instances = 10

    [runners.autoscaler.plugin_config] # plugin specific configuration (see plugin documentation)
      name             = "my-windows-instance-group" # Google Cloud Instance Group name
      project          = "my-gcp-project"
      zone             = "europe-west1-c"
      credentials_file = "/home/user/.config/gcloud/application_default_credentials.json" # optional, default is '~/.config/gcloud/application_default_credentials.json'

    [runners.autoscaler.connector_config]
      username          = "Administrator"
      timeout           = "5m0s"
      use_external_addr = true

    [[runners.autoscaler.policy]]
      idle_count = 5
      idle_time = "20m0s"
```

## Azure scale set configuration examples

### One job per instance using an Azure scale set

Prerequisites:

- A custom image with at least `git` and GitLab Runner installed.
- An Azure scale set where the autoscaling mode is set to `manual` and overprovisioning is turned off. The runner handles the scaling.

This configuration supports:

- A capacity per instance of 1
- A use count of 1
- An idle count of 5
- An idle time of 20 minutes
- A maximum instance count of 10

When the capacity and use count are both set to `1`, each job is given a secure ephemeral instance that cannot be
affected by other jobs. When the job completes, the instance it was executed on is immediately deleted.

When the idle count is set to `5`, the runner keeps 5 instances available for future demand (because the capacity per instance is 1).
These instances stay for at least 20 minutes.

The runner `concurrent` field is set to 10 (maximum number instances * capacity per instance).

```toml
concurrent = 10

[[runners]]
  name = "instance autoscaler example"
  url = "https://gitlab.com"
  token = "<token>"
  shell = "sh"

  executor = "instance"

  # Autoscaler config
  [runners.autoscaler]
    plugin = "azure" # run `gitlab-runner fleeting install` to install the plugin

    capacity_per_instance = 1
    max_use_count = 1
    max_instances = 10

    [runners.autoscaler.plugin_config] # plugin specific configuration (see plugin documentation)
      name                = "my-linux-scale-set" # Azure scale set name
      subscription_id     = "9b3c4602-cde2-4089-bed8-889e5a3e7102"
      resource_group_name = "my-resource-group"

    [runners.autoscaler.connector_config]
      username               = "runner"
      password               = "my-scale-set-static-password"
      use_static_credentials = true
      timeout                = "10m"
      use_external_addr      = true

    [[runners.autoscaler.policy]]
      idle_count = 5
      idle_time  = "20m0s"
```

### Five jobs per instance, unlimited uses, using an Azure scale set

Prerequisites:

- A custom image with at least `git` and GitLab Runner installed.
- An Azure scale set where the autoscaling mode is set to `manual` and overprovisioning is turned off. The runner handles the scaling.

This configuration supports:

- A capacity per instance of 5
- An unlimited use count
- An idle count of 5
- An idle time of 20 minutes
- A maximum instance count of 10

When the capacity is set `5` and the use count is unlimited, each instance concurrently
executes 5 jobs for the lifetime of the instance.

Jobs executed in these environments should be **trusted** as there is little isolation between them and each job
can affect the performance of another.

When the idle count is `5`, a new instance is created whenever the idle capacity falls below `5`.
Idle instances stay for at least 20 minutes.

The runner `concurrent` field is set to 50 (maximum number instances * capacity per instance).

```toml
concurrent = 50

[[runners]]
  name = "instance autoscaler example"
  url = "https://gitlab.com"
  token = "<token>"
  shell = "sh"

  executor = "instance"

  # Autoscaler config
  [runners.autoscaler]
    plugin = "azure" # run `gitlab-runner fleeting install` to install the plugin

    capacity_per_instance = 5
    max_use_count = 0
    max_instances = 10

    [runners.autoscaler.plugin_config] # plugin specific configuration (see plugin documentation)
      name                = "my-windows-scale-set" # Azure scale set name
      subscription_id     = "9b3c4602-cde2-4089-bed8-889e5a3e7102"
      resource_group_name = "my-resource-group"

    [runners.autoscaler.connector_config]
      username               = "Administrator"
      password               = "my-scale-set-static-password"
      use_static_credentials = true
      timeout                = "10m"
      use_external_addr      = true

    [[runners.autoscaler.policy]]
      idle_count = 5
      idle_time = "20m0s"
```

## Suspend and resume job environments

{{< details >}}

- Status: Experiment

{{< /details >}}

{{< history >}}

- Introduced as an [experiment](https://docs.gitlab.com/policy/development_stages_support/#experiment)
  with a flag named `FF_SUSPENDABLE_ENVIRONMENTS` in GitLab Runner 19.4.
- Expiry of suspended environments [introduced](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/39468) in GitLab Runner 19.6.

{{< /history >}}

> [!flag]
> The availability of this feature is controlled by a feature flag.
> For more information, see the history.
> This feature is available for testing, but not ready for production use.

With the `FF_SUSPENDABLE_ENVIRONMENTS` [feature flag](../configuration/feature-flags.md),
a job can suspend its environment instead of releasing it, and a later job can resume it.
The instance executor suspends the whole instance. The instance stops with its disk
intact, and starts again on resume.

A job that asks to suspend fails at job start with a configuration error unless:

- `FF_SUSPENDABLE_ENVIRONMENTS` is enabled in the runner configuration, not only as a CI/CD variable.
- The runner has a registration ID.
- [`[runners.autoscaler.state_storage]`](../configuration/advanced-configuration.md#the-runnersautoscalerstate_storage-section) is enabled.
- `capacity_per_instance` is `1`.
- `max_use_count` is `1`.
- `[runners.instance]` sets `use_common_build_dir = true`.
- `vm_isolation` is disabled.

Changing `capacity_per_instance` or `max_use_count` takes effect only after a runner restart.

The following example shows only the settings for suspend and resume:

```toml
[[runners]]
  id = <your_runner_id>
  executor = "instance"
  [runners.feature_flags]
    FF_SUSPENDABLE_ENVIRONMENTS = true
  [runners.instance]
    use_common_build_dir = true
  [runners.autoscaler]
    capacity_per_instance = 1
    max_use_count = 1
    [runners.autoscaler.state_storage]
      enabled = true
```

A suspended environment expires after [`runtime_environment_ttl`](../configuration/advanced-configuration.md#the-runners-section).
A job that tries to resume an expired environment fails with `runtime_environment_unavailable`.
Shortly after the TTL, the runner deletes the instance and its disk.

Environments suspended by an earlier runner version have no expiry.
The runner does not delete their instances after the TTL.
To reclaim their capacity, delete the instances.

For the same feature on other executors, see the [Docker Autoscaler executor](docker_autoscaler.md#suspend-and-resume-job-environments)
and the [Kubernetes executor](kubernetes/_index.md#suspend-and-resume-job-environments).

## Use a distributed cache

When an instance is removed, the local cache on it is removed with it. To keep the cache for jobs
that run on other instances, [use a distributed cache](../configuration/speed_up_job_execution.md#use-a-distributed-cache).

The instances upload and download the cache with the GitLab Runner binary in the VM image, not the
runner manager. For more information, see
[how the distributed cache works with autoscaling](../configuration/speed_up_job_execution.md#how-the-distributed-cache-works-with-autoscaling).

## Slot-based cgroup support

The Instance executor supports slot-based cgroups for improved resource isolation between concurrent jobs. When enabled, the `GITLAB_RUNNER_SLOT_CGROUP` environment variable is automatically provided to jobs, allowing you to run processes under slot-specific cgroups.

For detailed information about slot-based cgroups, including benefits, prerequisites, configuration, and setup instructions,
see [slot-based cgroup support](../configuration/slot_based_cgroups.md).

### Using the GitLab Runner slot cgroup environment variable

The Instance executor provides the `GITLAB_RUNNER_SLOT_CGROUP` environment variable to your jobs.
Use this variable with tools like `systemd-run` or `cgexec` to run processes under the slot-specific cgroup.

For usage examples and troubleshooting, see the [Instance executor section](../configuration/slot_based_cgroups.md#instance-executor) in the slot-based cgroup documentation.

## Troubleshooting

When working with the Instance executor, you might encounter the following issues:

### `sh: 1: eval: Running on ip-x.x.x.x via runner-host...n: not found`

This error typically occurs when the `eval` command in the preparation step fails. To resolve this error, switch to `bash` shell.

### `remote command exited without exit status or exit signal`

When instances are removed by an external source (for example, an autoscaling group or automated script),
jobs fail with the following error:

```plaintext
ERROR: Job failed: run exit (exit code: 0): wait: remote command exited without exit status or exit signal
```

The GitLab Runner logs also show an `instance unexpectedly removed` error for the instance ID assigned to the job:

```plaintext
ERROR: instance unexpectedly removed    instance=<instance_id> max-use-count=9999 runner=XYZ slots=map[] subsystem=taskscaler used=45
```

To resolve this error, check the events related to the instance on your cloud provider platform.
For example, on AWS, check the CloudTrail event history for the event source `ec2.amazonaws.com`.
If the instance was terminated by a scale-in event, turn on
[instance scale-in protection](https://docs.aws.amazon.com/autoscaling/ec2/userguide/ec2-auto-scaling-instance-protection.html)
for the Auto Scaling group.
