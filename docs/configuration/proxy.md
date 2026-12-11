---
stage: Verify
group: Runner Core
info: To determine the technical writer assigned to the Stage/Group associated with this page, see <https://handbook.gitlab.com/handbook/marketing/product-and-technical-marketing/technical-writing/#assignments>
title: Running GitLab Runner behind a proxy
---

{{< details >}}

- Tier: Free, Premium, Ultimate
- Offering: GitLab.com, GitLab Self-Managed, GitLab Dedicated

{{< /details >}}

Use this information to run GitLab Runner with the Docker executor behind a proxy,
and to check the [network requirements](#network-requirements-between-gitlab-runner-and-gitlab)
for proxies, firewalls, and other devices between GitLab Runner and GitLab.

Before you configure the Docker executor behind a proxy, ensure that you've already
[installed Docker](https://docs.docker.com/get-docker/) and
[GitLab Runner](../install/_index.md) on the same machine.

## Configuring `cntlm`

> [!note]
> If you already use a proxy without authentication, this section is optional and
> you can skip straight to [configuring Docker](#configuring-docker-for-downloading-images).
> Configuring `cntlm` is only needed if you are behind a proxy with authentication,
> but it's recommended to use in any case.

[`cntlm`](https://github.com/versat/cntlm) is a Linux proxy which can be used
as a local proxy and has 2 major advantages compared to adding the proxy details
everywhere manually:

- One single source where you need to change your credentials
- The credentials can not be accessed from the Docker runners

Assuming you [have installed `cntlm`](https://www.howtoforge.com/linux-ntlm-authentication-proxy-isa-server-with-cntlm),
you need to first configure it.

### Make `cntlm` listen to the `docker0` interface

For added security and protection from the internet, bind `cntlm` to listen on
`docker0` interface, which has an IP address that containers can reach.
If you tell `cntlm` on the Docker host to bind only
to this address, Docker containers can reach it, but the outside
world can't.

1. Find the IP that Docker is using:

   ```shell
   ip -4 -oneline addr show dev docker0
   ```

   The IP address is usually `172.17.0.1`, let's call it `docker0_interface_ip`.

1. Open the configuration file for `cntlm` (`/etc/cntlm.conf`). Enter your username,
   password, domain and proxy hosts, and configure the `Listen` IP address
   which you found from the previous step. It should look like this:

   ```plaintext
   Username     testuser
   Domain       corp-uk
   Password     password
   Proxy        10.0.0.41:8080
   Proxy        10.0.0.42:8080
   Listen       172.17.0.1:3128 # Change to your docker0 interface IP
   ```

1. Save the changes and restart its service:

   ```shell
   sudo systemctl restart cntlm
   ```

## Configuring Docker for downloading images

> [!note]
> The following apply to OSes with systemd support.

For information about how to use proxy, see [Docker documentation](https://docs.docker.com/engine/daemon/proxy/).

The service file should look like this:

```ini
[Service]
Environment="HTTP_PROXY=http://docker0_interface_ip:3128/"
Environment="HTTPS_PROXY=http://docker0_interface_ip:3128/"
```

## Adding Proxy variables to the GitLab Runner configuration

The proxy variables need to also be added to the GitLab Runner configuration, so that it can
connect to GitLab.com from behind the proxy.

This action is the same as adding the proxy to the Docker service above:

1. Create a systemd drop-in directory for the `gitlab-runner` service:

   ```shell
   mkdir /etc/systemd/system/gitlab-runner.service.d
   ```

1. Create a file called `/etc/systemd/system/gitlab-runner.service.d/http-proxy.conf`
   that adds the `HTTP_PROXY` environment variables:

   ```ini
   [Service]
   Environment="HTTP_PROXY=http://docker0_interface_ip:3128/"
   Environment="HTTPS_PROXY=http://docker0_interface_ip:3128/"
   ```

   To connect GitLab Runner to any internal URLs, like a GitLab Self-Managed instance,
   set a value for the `NO_PROXY` environment variable.

   ```ini
   [Service]
   Environment="HTTP_PROXY=http://docker0_interface_ip:3128/"
   Environment="HTTPS_PROXY=http://docker0_interface_ip:3128/"
   Environment="NO_PROXY=gitlab.example.com"
   ```

1. Save the file and flush changes:

   ```shell
   systemctl daemon-reload
   ```

1. Restart GitLab Runner:

   ```shell
   sudo systemctl restart gitlab-runner
   ```

1. Verify that the configuration has been loaded:

   ```shell
   systemctl show --property=Environment gitlab-runner
   ```

   You should see:

   ```ini
   Environment=HTTP_PROXY=http://docker0_interface_ip:3128/ HTTPS_PROXY=http://docker0_interface_ip:3128/
   ```

## Adding the Proxy to the Docker containers

After you [register your runner](../register/_index.md), you may want to
propagate your proxy settings to the Docker containers (for example, for `git clone`).

To do this, you need to edit `/etc/gitlab-runner/config.toml` and add the
following to the `[[runners]]` section:

```toml
pre_get_sources_script = "git config --global http.proxy $HTTP_PROXY; git config --global https.proxy $HTTPS_PROXY"
environment = ["https_proxy=http://docker0_interface_ip:3128", "http_proxy=http://docker0_interface_ip:3128", "HTTPS_PROXY=docker0_interface_ip:3128", "HTTP_PROXY=docker0_interface_ip:3128"]
```

Where `docker0_interface_ip` is the IP address of the `docker0` interface.

> [!note]
> In our examples, we are setting both lower case and upper case variables
> because certain programs expect `HTTP_PROXY` and others `http_proxy`.
> Unfortunately, there is no
> [standard](https://unix.stackexchange.com/questions/212894/whats-the-right-format-for-the-http-proxy-environment-variable-caps-or-no-ca#212972)
> on these kinds of environment variables.

## Proxy settings when using `dind` service

When using the [Docker-in-Docker executor](https://docs.gitlab.com/ci/docker/using_docker_build/#use-docker-in-docker) (`dind`),
it may be necessary to specify `docker:2375,docker:2376` in the `NO_PROXY` environment variable. The ports are required, otherwise `docker push` is blocked.

Communication between `dockerd` from `dind` and the local `docker` client (as described here: <https://hub.docker.com/_/docker/>)
uses proxy variables held in root's Docker configuration.

To configure this, you need to edit `/root/.docker/config.json` to include your complete proxy configuration, for example:

```json
{
    "proxies": {
        "default": {
            "httpProxy": "http://proxy:8080",
            "httpsProxy": "http://proxy:8080",
            "noProxy": "docker:2375,docker:2376"
        }
    }
}
```

To pass on the settings to the container of the Docker executor, a `$HOME/.docker/config.json` also needs to be created inside the container. This may be scripted as a `before_script` in the `.gitlab-ci.yml`, for example:

```yaml
before_script:
  - mkdir -p $HOME/.docker/
  - 'echo "{ \"proxies\": { \"default\": { \"httpProxy\": \"$HTTP_PROXY\", \"httpsProxy\": \"$HTTPS_PROXY\", \"noProxy\": \"$NO_PROXY\" } } }" > $HOME/.docker/config.json'
```

Or alternatively, in the configuration of the `gitlab-runner` (`/etc/gitlab-runner/config.toml`) that is affected:

```toml
[[runners]]
  pre_build_script = "mkdir -p $HOME/.docker/ && echo \"{ \\\"proxies\\\": { \\\"default\\\": { \\\"httpProxy\\\": \\\"$HTTP_PROXY\\\", \\\"httpsProxy\\\": \\\"$HTTPS_PROXY\\\", \\\"noProxy\\\": \\\"$NO_PROXY\\\" } } }\" > $HOME/.docker/config.json"
```

> [!note]
> An additional level of escaping `"` is required because this creates a
> JSON file with a shell specified as a single string inside a TOML file.
> Because this is not YAML, do not escape the `:`.

If the `NO_PROXY` list needs to be extended, wildcards `*` only work for suffixes,
but not for prefixes or CIDR notation.
For more information, see
<https://github.com/moby/moby/issues/9145>
and
<https://unix.stackexchange.com/questions/23452/set-a-network-range-in-the-no-proxy-environment-variable>.

## Handling rate limited requests

A GitLab instance may be behind a reverse proxy that has rate-limiting on API requests
to prevent abuse. GitLab Runner sends multiple requests to the API and could go over these
rate limits.

As a result, GitLab Runner handles rate limited scenarios by using the following [retry logic](#retry-logic):

### Retry logic

When GitLab Runner receives a `429 Too Many Requests` response, it follows this retry sequence:

1. The runner checks the response headers for a `RateLimit-ResetTime` header.
   - The `RateLimit-ResetTime` header should have a value which is a valid HTTP date (RFC1123), like `Wed, 21 Oct 2015 07:28:00 GMT`.
   - If the header is present and has a valid value, the runner waits until the specified time and issues another request.
1. If the `RateLimit-ResetTime` header is invalid or missing, the runner checks the response headers for a `Retry-After` header.
   - The `Retry-After` header should have a value in seconds format, like `Retry-After: 30`.
   - If the header format is present and has a valid value, the runner waits until the specified time and issues another request.
1. If both headers are missing or invalid, the runner waits for the default interval and issues another request.

The runner retries failed requests up to 5 times. If all retries fail, the runner logs the error from the final response.

Each retried response is logged with the `status`, `attempt`, `max_attempts`, `correlation_id`, `retry_after`,
and `ratelimit_reset_time` fields. Use `correlation_id` to find the matching request in the GitLab API logs.
Every attempt, including retried ones, is counted in the `gitlab_runner_api_request_attempts_total` metric
with its HTTP status. Rate limiting is visible as `gitlab_runner_api_request_attempts_total{status="429"}`
even when the final attempt succeeds.

Job requests (`POST /api/v4/jobs/request`) are the exception. A `429` response to a job request is not retried.
The runner logs `Checking for jobs... rate limited` at the `warning` level, releases the `request_concurrency` slot,
and polls again after the usual `check_interval`. Waiting for the `Retry-After` period while holding the slot
would reduce the job pickup rate of the whole runner manager for the duration of the rate limit.

The same applies when the runner requests jobs through the Job Router (`FF_USE_JOB_ROUTER`).
GitLab Relay (KAS) returns a rate limited job request to the runner immediately, together with the `Retry-After` value,
and the runner logs the same `Checking for jobs... rate limited` line. The request is counted in
`gitlab_runner_job_router_get_job_requests_total` with `code="ResourceExhausted"`.

### Supported header formats

| Header                | Format              | Example                         |
|-----------------------|---------------------|---------------------------------|
| `RateLimit-ResetTime` | HTTP Date (RFC1123) | `Wed, 21 Oct 2015 07:28:00 GMT` |
| `Retry-After`         | Seconds             | `30`                            |

> [!note]
> The header `RateLimit-ResetTime` is case-insensitive because all header keys are run
> through the [`http.CanonicalHeaderKey`](https://pkg.go.dev/net/http#CanonicalHeaderKey) function.

## Network requirements between GitLab Runner and GitLab

GitLab Runner communicates with GitLab through the runner API, under the `/api/v4/jobs`
and `/api/v4/runners` paths.
Any proxy, firewall, load balancer, or TLS inspection device between GitLab Runner and GitLab
must be transparent for this traffic at the HTTP level:

- Every request and every response must be delivered complete, with its status code,
  headers, and body unchanged.
- The device must not drop, rewrite, or truncate requests or responses, or strip headers from them.
- Idle and read timeouts on the device must be longer than the GitLab Workhorse
  `apiCiLongPollingDuration` setting, which sets how long GitLab holds a job request open.
  For more information, see [long polling issues](advanced-configuration.md#long-polling-issues).
- The device can re-terminate TLS only if GitLab Runner trusts the certificate authority that
  signs the certificate the device presents.
  For more information, see
  [self-signed certificates or custom certificate authorities](tls-self-signed.md).

The following requests are the most sensitive to interference.
This list is not exhaustive.

| Request                                 | Why it is sensitive |
|-----------------------------------------|---------------------|
| `POST /api/v4/jobs/request`             | Long-polling request. GitLab can hold the request open until a job is available. |
| `PATCH /api/v4/jobs/:id/trace`          | Sends the job log incrementally. Uses range headers that strict HTTP anomaly profiles might classify as malformed. |
| `PUT /api/v4/jobs/:id`                  | Sends the final job status. If GitLab does not receive it, the job does not finish in GitLab. |
| `/api/v4/jobs/:id/artifacts`            | Artifact uploads and downloads, with large request and response bodies. |

Cache traffic and the artifact downloads GitLab redirects to object storage go directly
to the object storage provider, not through GitLab.
Artifact uploads always go through GitLab.
The same requirements apply to any device between your runners and the object storage provider.

> [!warning]
> The runner API is internal and can change in any GitLab or GitLab Runner release.
> Don't base inspection rules on observed traffic.

### Exempt runner traffic from TLS inspection

Even when GitLab Runner trusts the certificate authority, inspection can drop or change responses.
If you use TLS inspection, for example, TLS decryption on a firewall or secure web gateway,
exempt runner traffic from it.

Exempted or excluded traffic is no longer fully inspected.
This traffic includes job logs and artifacts CI/CD jobs produce.
Evaluate the exemption against your organization's data loss prevention and monitoring requirements.

To exempt runner traffic from TLS inspection:

1. From the runner manager hosts, exempt traffic to the `api_url` host if you set it, otherwise to the `url` host.
1. From the hosts or pods where jobs run, exempt traffic to the `url` host,
   because jobs upload and download artifacts.
1. If you turn on the `FF_USE_JOB_ROUTER` feature flag, also exempt traffic from the runner manager hosts
   to the GitLab Relay (KAS) host that serves the Job Router. The host is the address GitLab advertises,
   which GitLab Runner logs as `Using job router at <address>`, or the `job_router_url` value if you set it.

For more information about these settings, see [how `clone_url` works](advanced-configuration.md#how-clone_url-works).

To verify the exemption, check that the certificate issuer that GitLab Runner receives
is the issuer your GitLab instance serves. For more information, see
[jobs stay in the `running` state after they finish on the runner](#jobs-stay-in-the-running-state-after-they-finish-on-the-runner).

Many devices select traffic for decryption by hostname, before the HTTP path is visible.
On these devices, you cannot exempt only the runner API paths.
If you cannot exempt these hosts from decryption, at minimum exclude the `/api/v4/jobs` and `/api/v4/runners` paths
from HTTP protocol anomaly, protocol constraint, and intrusion prevention system profiles.
With the `FF_USE_JOB_ROUTER` feature flag, GitLab Runner requests jobs from the Job Router over gRPC.
Also exclude the Job Router traffic from these profiles:

- For a `ws` or `wss` Job Router address, the gRPC traffic runs inside a WebSocket connection.
  Exclude the path of the address, and allow the WebSocket upgrade on it.
- For a `grpc` or `grpcs` Job Router address, the gRPC traffic uses HTTP/2 to the host and port of the address.
  If the address has no port, the port is `80` for `grpc` and `443` for `grpcs`.
  Exclude this host and port. A device that decrypts this traffic must support HTTP/2.
  If the address is on the GitLab host, for example `grpcs://gitlab.example.com`, excluding it
  also excludes all other GitLab traffic on that port.
  To avoid this, set `job_router_url` to the WebSocket address,
  for example `wss://gitlab.example.com/-/kubernetes-agent/`, and exclude its path.

For the default Job Router address of your installation, see
[GitLab Relay (KAS)](https://docs.gitlab.com/administration/clusters/kas/).

GitLab Runner still uses the `/api/v4/jobs` and `/api/v4/runners` paths for other requests,
like job logs and job status.

## Troubleshooting

### Jobs stay in the `running` state after they finish on the runner

A device between GitLab Runner and GitLab might drop the responses to job log requests.
Jobs then stay in the `running` state, even though they finished on the runner.
In GitLab Runner 19.6 and earlier, they stay in this state until GitLab fails them as stuck or timed out,
for example, with the `no_updates_running` or `server_timeout_running` failure reason.
In GitLab Runner 19.7 and later, GitLab Runner sends the final job status even if it cannot send the complete job log,
so this state is less likely.
For more information, see [issue 40158](https://gitlab.com/gitlab-org/gitlab-runner/-/issues/40158).
The job log might be missing or truncated.

You might see the following symptoms:

- In the GitLab Runner logs:
  - `Appending trace to coordinator... error` with an `EOF` or connection reset error for
    `Patch "https://<gitlab-host>/api/v4/jobs/<id>/trace..."`,
    where `<gitlab-host>` is the `api_url` host if you set it, otherwise the `url` host.
    The error repeats at every update interval while the job runs,
    and with increasing delay for several minutes after the job finishes.
    In GitLab Runner 19.7 and later, the errors can continue for longer if the final job status requests also fail.
  - `Appending trace to coordinator... failed`, or `Appending trace to coordinator... not-found` for a `404`,
    if the device replaces the response with its own error response.
  - In GitLab Runner 19.6 and earlier, `Removed job from processing list` for the job directly after the last
    `Appending trace to coordinator...` lines, with no `Submitting job to coordinator...` line in between.
  - `Checking for jobs... GitLab instance currently unavailable` (`503`) or other error responses the
    intermediate device might have generated.
    If the `correlation_id` on the line is a fallback ID that GitLab Runner generated,
    the response most likely did not come from GitLab Workhorse.
- In the GitLab logs:
  - `202` responses for `PATCH /api/v4/jobs/:id/trace`, followed by many `416` responses
    from the same runners.
  - In GitLab Runner 19.6 and earlier, no final `PUT /api/v4/jobs/:id` request for the job.

This issue occurs because:

1. GitLab Runner sends a part of the job log.
   GitLab stores it and responds with `202`.
1. The intermediate device drops the response.
   GitLab Runner receives an `EOF` error and sends the job log again from the same offset.
1. GitLab already has this part, so it responds with `416 Range Not Satisfiable` and a `Range` header
   that tells GitLab Runner where to continue.
   The device drops this response too.
1. When the job finishes, GitLab Runner retries sending the rest of the job log up to the number of times set in
   [`job_status_final_update_retry_limit`](advanced-configuration.md#the-runners-section).
   In GitLab Runner 19.6 and earlier, it then stops.
   In GitLab Runner 19.7 and later, it then retries the same number of times to send the final job status.

In this case, `416` responses on the job log endpoint are a symptom of lost responses,
not a storage problem.
A `2xx` status in the GitLab logs does not prove that GitLab Runner received the response.

In GitLab Runner 19.7 and later, GitLab Runner logs
`Could not confirm the complete job trace was sent, sending final job status; the trace may be incomplete`
and still attempts to send the final job status.
If the final status requests do not reach GitLab, the job still stays in the `running` state.

To identify the cause:

1. Check which certificate authority issued the certificate GitLab Runner receives.
   On the runner manager host, check the `api_url` host if you set it, otherwise the `url` host.
   On a host or pod where jobs run, check the `url` host.
   Run the following command, and replace `<gitlab-host>` with the host to check:

   ```shell
   openssl s_client -connect <gitlab-host>:443 -servername <gitlab-host> </dev/null 2>/dev/null | openssl x509 -noout -issuer
   ```

   If GitLab Runner connects through an explicit proxy, add `-proxy <proxy-host>:<port>` to the
   `openssl s_client` command.

   Compare the issuer with the certificate your GitLab instance serves, for example, by running
   the same command from a host whose traffic is not inspected.
   If the issuer is your organization's or the firewall's certificate authority,
   and your GitLab instance does not use that certificate authority, a device is intercepting TLS.
1. Compare runners that reach GitLab through different network paths.
   If only runners behind a specific proxy or firewall are affected,
   check the inspection and protocol anomaly settings on that device.
1. Match the failing requests in the GitLab Runner and GitLab logs.
   In GitLab Runner 19.6 and later, the `Appending trace to coordinator... error` log line includes
   the `job` field and the `sent-log` field, which has the range of the job log that was sent.
   Search the GitLab logs for requests to the same job at the same time, for example, in
   [`api_json.log`](https://docs.gitlab.com/administration/logs/#api_jsonlog) on GitLab Self-Managed.
   On GitLab.com and GitLab Dedicated, contact GitLab Support for these logs.
   If GitLab logged these requests with a successful or `416` status,
   the responses were lost between GitLab and GitLab Runner.

   The line also includes a `correlation_id` field.
   GitLab Runner generated this ID itself because it did not receive a response,
   so the ID might not match the ID in the GitLab logs.
   For more information, see [correlation IDs in GitLab Runner logs](../faq/_index.md#correlation-ids-in-gitlab-runner-logs).
1. Send a test job log request from a running job, and compare the response with the GitLab logs.
   The request has an empty body, so GitLab does not add anything to the job log.
   Run the test job on a runner whose job logs reach GitLab. Otherwise, the curl output
   might not appear in the job log.
   In the `script` section of a job that uses a Bash shell and an image with `curl`, run:

   ```shell
   curl --verbose --request PATCH \
     --header "JOB-TOKEN: ${CI_JOB_TOKEN}" \
     --header "Content-Range: 0-0" \
     --header "Content-Type: text/plain" \
     --data-binary "" \
     "${CI_API_V4_URL}/jobs/${CI_JOB_ID}/trace"
   ```

   The request tests the network path from where jobs run to the host in `CI_API_V4_URL`.
   GitLab sets this variable from its external URL, which might differ from the `url` host.
   To test the `url` host, replace `${CI_API_V4_URL}` with `https://<url-host>/api/v4`.
   The runner manager might reach GitLab through a different path.
   GitLab Runner masks the job token in the job log.

   If the response reaches the job, curl shows one of these responses:

   - `416 Range Not Satisfiable` with a `Range` header, if GitLab has already stored part of the job log.
   - `202 Accepted` with `Job-Status` and `Range` headers, if the job log is still empty.
   - `403 Forbidden`, if the job token expired, or `429 Too Many Requests`, if the job reached the
     job log rate limit. Run the test again in a new job.

   If a device drops or replaces the response, curl shows an empty reply, an `EOF`, or a connection reset error.
   A status or error page that does not match the `api_json.log` entry for the request
   also means that a device changed the response.
1. On GitLab Self-Managed, also check the access log of the reverse proxy in front of GitLab.
   For example, check [NGINX logs](https://docs.gitlab.com/administration/logs/#nginx-logs)
   on Linux package installations, or the access log of a proxy like Envoy.
   For the job log requests, check the response status and whether the proxy sent the full response.
   For example, check the `$status` and `$body_bytes_sent` fields in NGINX,
   or the `DC` (downstream connection termination) response flag in Envoy.
   If the proxy sent the full response, the response was lost between the proxy and GitLab Runner.

To resolve this issue, configure the intermediate device to meet the
[network requirements between GitLab Runner and GitLab](#network-requirements-between-gitlab-runner-and-gitlab).
