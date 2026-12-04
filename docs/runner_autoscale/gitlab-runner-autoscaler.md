---
stage: Verify
group: Runner Core
info: To determine the technical writer assigned to the Stage/Group associated with this page, see <https://handbook.gitlab.com/handbook/marketing/product-and-technical-marketing/technical-writing/#assignments>
title: GitLab Runner instance group autoscaler
---

{{< details >}}

- Tier: Free, Premium, Ultimate
- Offering: GitLab.com, GitLab Self-Managed, GitLab Dedicated

{{< /details >}}

GitLab Runner instance group autoscaler is the successor to the autoscaling technology based on Docker Machine. The components of the GitLab Runner instance group autoscaling solution are:

- Taskscaler: Manages the autoscaling logic, bookkeeping, and creates fleets for runner instances that use cloud provider autoscaling groups of instances.
- [Fleeting](../fleet_scaling/fleeting.md): An abstraction for cloud provider virtual machines.
- Cloud provider plugin: Handles the API calls to the target cloud platform and is implemented using a plugin development framework.

Instance group autoscaling in GitLab Runner works as follows:

1. The runner manager continuously polls GitLab jobs.
1. In response, GitLab sends job payloads to the runner manager.
1. The runner manager interacts with the public cloud infrastructure to create a new instance to execute jobs.
1. The runner manager distributes these jobs to the available runners in the autoscaling pool.

![Overview of GitLab Next Runner Autoscaling](img/next-runner-autoscaling-overview.png)

## Configure the runner manager

You must [configure the runner manager](_index.md#configure-the-runner-manager) to use the GitLab Runner instance group autoscaler.

1. Create an instance to host the runner manager. This **must not** be a spot instance (AWS), or spot virtual machine (GCP or Azure).
1. [Install GitLab Runner](../install/linux-repository.md) on the instance.
1. Add the cloud provider credentials to the runner manager host machine.

   > [!note]
   > For GitLab.com [hosted runners](https://docs.gitlab.com/ci/runners/), the runner manager is hosted in a Kubernetes pod.
   >
   > To run the runner manager in a container instead, see [run the runner manager in a container](#run-the-runner-manager-in-a-container).

### Run the runner manager in a container

You can run the runner manager in a container, including in a Kubernetes pod.
When the runner manager runs in a container, check these settings:

- State storage: When the runner manager starts, it removes every existing instance
  that it has no saved state for. With state storage turned off, which is the default,
  that is every instance. The runner manager does not delete instances when it stops, unless
  `delete_instances_on_shutdown` is `true`. To keep instances across restarts, turn on
  [state storage](../configuration/advanced-configuration.md#the-runnersautoscalerstate_storage-section),
  which is in beta, and store its `dir` on a persistent volume.
  - The state files contain the credentials for each instance, such as an SSH private key or a
    password. Protect the volume like your other runner secrets.
  - The GitLab Runner Helm chart mounts an in-memory `emptyDir` at
    `/home/gitlab-runner/.gitlab-runner`, which contains the default `dir`. With the default
    `dir`, state survives a container restart but not a pod replacement. To keep state across
    pod replacements, mount a persistent volume with the chart's `volumes` and `volumeMounts`
    values, and set `dir` to a path on that volume.
  - Jobs that are running when the manager restarts are not resumed. If you set
    `keep_instance_with_acquisitions = true`, the runner keeps the instance but releases
    the job's slot. Cancel the job in GitLab, and use `instance_ready_command` to clean up
    leftover containers or processes.
- Kubernetes deployment strategy: Use `replicas: 1` and `strategy: Recreate`. In the GitLab Runner
  Helm chart, set `replicas: 1` and `strategy: {type: Recreate}`, and do not set `hpa`, because
  the chart omits `replicas` when `hpa` is set. With the default `RollingUpdate`, the new pod
  starts before the old one stops. Two runner managers then briefly use the same instance group,
  and a `ReadWriteOnce` volume can fail to attach if the new pod is scheduled on a different node.
- Fleeting plugin: `gitlab-runner fleeting install` installs plugins to `~/.config/fleeting/plugins`,
  or to the path in `FLEETING_PLUGIN_PATH`. Install the plugin in the container image, set
  `FLEETING_PLUGIN_PATH` to a persistent volume, or run `gitlab-runner fleeting install`
  each time the container starts. For more information, see
  [install a fleeting plugin](../fleet_scaling/fleeting.md#install-a-fleeting-plugin).
- Network access: The runner manager connects to each instance over SSH or WinRM.
  Make sure the container has network connectivity to the instances. This includes
  routing, firewall rules, and security groups that allow traffic on the connector port.
  If the container runs outside the instances' network, for example in a different VPC,
  you might also need to set `use_external_addr` in
  [`[runners.autoscaler.connector_config]`](../configuration/advanced-configuration.md#the-runnersautoscalerconnector_config-section).

### Example credentials configuration for GitLab Runner instance group autoscaler

You can use an [AWS Identity and Access Management](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_roles_use_switch-role-ec2_instance-profiles.html)
(IAM) instance profile for the runner manager in the AWS environment.
If you do not want to host the runner manager in AWS, you can use a credentials file.

For example:

``` toml
## credentials_file

[default]
aws_access_key_id=__REDACTED__
aws_secret_access_key=__REDACTED__
```

The credentials file is optional.

## Supported public cloud instances

The following autoscaling options are supported for public cloud compute instances:

- Amazon Web Services EC2 instances
- Google Compute Engine
- Microsoft Azure Virtual Machines

These cloud instances are supported by the GitLab Runner Docker Machine autoscaler as well.

## Supported platforms

| Executor                   | Linux                                | macOS                                | Windows                              |
|----------------------------|--------------------------------------|--------------------------------------|--------------------------------------|
| Instance executor          | {{< icon name="check-circle" >}} Yes | {{< icon name="check-circle" >}} Yes | {{< icon name="check-circle" >}} Yes |
| Docker Autoscaler executor | {{< icon name="check-circle" >}} Yes | {{< icon name="dotted-circle" >}} No | {{< icon name="check-circle" >}} Yes |

Docker on macOS runs Linux containers in a Linux virtual machine. Docker Autoscaler jobs on
macOS instances can't use macOS tools such as Xcode. To build macOS apps, use the instance executor.
To run Linux containers, use Linux instances.
