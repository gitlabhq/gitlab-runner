---
stage: Verify
group: Runner Core
info: To determine the technical writer assigned to the Stage/Group associated with this page, see <https://handbook.gitlab.com/handbook/marketing/product-and-technical-marketing/technical-writing/#assignments>
title: GitLab Runner Autoscaling
---

{{< details >}}

- Tier: Free, Premium, Ultimate
- Offering: GitLab.com, GitLab Self-Managed, GitLab Dedicated

{{< /details >}}

Use GitLab Runner autoscaling to add and remove capacity for CI/CD jobs as demand changes.
Depending on the executor, jobs run on cloud instances, in Kubernetes pods, or in AWS Fargate tasks.

## Choose an autoscaling option

| Option | Where jobs run | Use it when |
|--------|----------------|-------------|
| [Docker Autoscaler executor](../executors/docker_autoscaler.md) | In containers on instances in an AWS Auto Scaling group, a Google Cloud instance group, or an Azure scale set. | Your jobs run in container images, and you want to scale on cloud instances. This executor replaces the Docker Machine executor. |
| [Instance executor](../executors/instance.md) | Directly on instances in an AWS Auto Scaling group, a Google Cloud instance group, or an Azure scale set. | Your jobs need full access to the instance. For example, jobs on macOS, jobs that use nested virtualization, or jobs that can't run in a container. |
| [Kubernetes executor](../executors/kubernetes/_index.md) | In pods on a Kubernetes cluster, such as Amazon EKS, Azure Kubernetes Service (AKS), Google Kubernetes Engine (GKE), Red Hat OpenShift, or an on-premises cluster. | You already run Kubernetes. The cluster provides the scaling. |
| [Docker Machine executor](../executors/docker_machine.md) | In containers on VMs that Docker Machine creates. | Existing configurations only. This executor is deprecated and will be removed in GitLab 20.0. Use the Docker Autoscaler executor instead. To migrate to the Docker Autoscaler executor, see [Migrate from Docker Machine](#migrate-from-docker-machine). |
| [AWS Fargate driver](../configuration/runner_autoscale_aws_fargate/_index.md) for the custom executor | In Amazon ECS tasks on AWS Fargate. | Existing Fargate configurations. The driver is community supported. For alternatives, see [migrate from AWS Fargate](#migrate-from-aws-fargate). |

The Docker Autoscaler and instance executors use the
[GitLab Runner instance group autoscaler](gitlab-runner-autoscaler.md).
Before you configure them, review the
[prerequisites and common pitfalls](gitlab-runner-autoscaler.md#prerequisites-and-common-pitfalls).

## Configure the runner manager

The runner manager is the runner that polls GitLab for jobs and requests the instances or pods
to run them. It doesn't run jobs itself.

- For the Docker Autoscaler and instance executors, see
  [configure the runner manager](gitlab-runner-autoscaler.md#configure-the-runner-manager).
- For the Kubernetes executor, see [GitLab Runner Helm chart](../install/kubernetes.md).
- For the Docker Machine executor on AWS, see
  [configure runner Docker Machine autoscaling on AWS EC2](../configuration/runner_autoscale_aws/_index.md).

## Implement a fault-tolerant design

Start with at least two runner managers that use the same runner tags to create a
fault-tolerant design and prevent runner manager host failures. With the Docker Autoscaler and
instance executors, give each runner manager its own
[dedicated autoscaling group](../executors/docker_autoscaler.md#dedicated-autoscaling-groups-for-each-runner-configuration).

For example, on GitLab.com, multiple runner managers are configured for
[hosted runners on Linux](https://docs.gitlab.com/ci/runners/hosted_runners/linux/).
Each runner manager has the tag `saas-linux-small-amd64`.

Use observability and runner fleet metrics when you adjust autoscaling parameters to balance
efficiency and performance for your organization's CI/CD workloads.

## Migrate from Docker Machine

The Docker Autoscaler executor replaces the Docker Machine executor. Both executors run jobs in
containers on cloud instances, so you can keep your `[runners.docker]` configuration.

The main differences are:

- Docker Machine creates and configures each VM. With the Docker Autoscaler executor, you create
  the autoscaling group and the instance image, and the runner changes only the size of the group.
- Docker Machine runs one job on each VM. The Docker Autoscaler executor can run more than one job
  on each instance. To keep one job on each instance, set `capacity_per_instance = 1`.

Prerequisites:

- The runner manager, autoscaling group, instance image, and network meet the
  [prerequisites](gitlab-runner-autoscaler.md#prerequisites-and-common-pitfalls) for the Docker Autoscaler executor.

To migrate:

1. Create an instance image with Docker Engine installed.
1. Create a dedicated autoscaling group that uses the image. For AWS, see
   [configure an AWS Auto Scaling group](../executors/docker_autoscaler.md#configure-an-aws-auto-scaling-group).
1. On the runner manager, [install the fleeting plugin](../fleet_scaling/fleeting.md#install-a-fleeting-plugin)
   for your cloud provider.
1. [Register a new runner](../register/_index.md) on the runner manager with the same scope
   (instance, group, or project) as the Docker Machine runner. You cannot change the scope of a runner
   after you create it.
   - If the Docker Machine runner is protected, select {{< ui text="Protected" >}} for the new runner too.
   - To keep your jobs on the Docker Machine runner while you test, give the new runner a test tag
     that your jobs do not use, and do not let it run untagged jobs.
1. In the `config.toml` file, in the new runner's `[[runners]]` entry, set `executor = "docker-autoscaler"`.
1. Replace the generated `[runners.docker]` and `[runners.cache]` sections with the sections from the
   Docker Machine runner. Also copy any other settings that you want to keep, such as `environment`.
   Keep the `id` and `token` of the new runner.
1. Add a [`[runners.autoscaler]`](../configuration/advanced-configuration.md#the-runnersautoscaler-section) section.
   Use the following table to map the settings from the `[runners.machine]` section.
1. In GitLab, change the new runner's settings to match the Docker Machine runner:
   - Add the tags your jobs use, and remove the test tag.
   - If the Docker Machine runner ran untagged jobs, select **Run untagged jobs**.
   - Set the same {{< ui text="Maximum job timeout" >}}.
   - For a project runner, assign it to the same projects.
1. [Unregister the Docker Machine runner](../commands/_index.md#gitlab-runner-unregister), and remove its
   `[[runners]]` entry from the `config.toml` file if it remains.
1. After the jobs that were running on the Docker Machine runner finish, remove the VMs that Docker Machine
   created on the runner manager. After you remove the
   `[[runners]]` entry, GitLab Runner no longer manages these VMs, and they keep running until you remove them.
   As the user that runs GitLab Runner, list the machines, then remove the ones that match
   your `MachineName` pattern:

   ```shell
   docker-machine ls
   docker-machine rm <machine_name> [<machine_name> ...]
   ```

| Docker Machine setting | Docker Autoscaler setting |
|------------------------|---------------------------|
| `MachineDriver` and `MachineOptions` | The autoscaling group and instance image, the `plugin` setting, and the [`[runners.autoscaler.plugin_config]`](../configuration/advanced-configuration.md#the-runnersautoscalerplugin_config-section) section. |
| `MaxBuilds` | `max_use_count` |
| `IdleCount` | `idle_count` in [`[[runners.autoscaler.policy]]`](../configuration/advanced-configuration.md#the-runnersautoscalerpolicy-sections). `idle_count` is the idle job capacity, not the number of idle instances. With `capacity_per_instance = 1`, the values are the same. |
| `IdleTime`, in seconds | `idle_time`, as a duration. For example, `"30m0s"`. |
| `IdleScaleFactor`, `IdleCountMin`, and `IdleCount` | `scale_factor`, `idle_count`, and `scale_factor_limit`. The calculation differs. Docker Machine keeps `IdleScaleFactor` times the number of machines in use idle, between `IdleCountMin` and `IdleCount`. The Docker Autoscaler executor keeps a total capacity, in use and idle, that is the larger of `scale_factor` times the capacity in use (capped at `scale_factor_limit`) and the capacity in use plus `idle_count`. |
| `Periods` and `Timezone` in [`[[runners.machine.autoscaling]]`](../configuration/advanced-configuration.md#the-runnersmachineautoscaling-sections) | `periods` and `timezone` in `[[runners.autoscaler.policy]]`. `periods` uses the five-field Unix cron format, not the seven-field format that Docker Machine uses. |
| `limit`, which also limits the number of VMs | `max_instances` limits the number of instances. `limit` limits only the number of jobs. |
| `MaxGrowthRate` | No direct equivalent. To limit how quickly instances are created, use [`[runners.autoscaler.scale_throttle]`](../configuration/advanced-configuration.md#the-runnersautoscalerscale_throttle-section). |

## Migrate from AWS Fargate

The AWS Fargate driver for the custom executor is community supported. To migrate to an option that
GitLab supports and that also runs jobs in containers, use one of the following:

- The [Docker Autoscaler executor](../executors/docker_autoscaler.md) with an AWS Auto Scaling group.
- The [Kubernetes executor](../executors/kubernetes/_index.md) on Amazon EKS.
