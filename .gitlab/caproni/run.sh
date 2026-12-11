#!/usr/bin/env bash
# Runs the runner in Caproni edit mode. The pod registers the runner when it
# starts, but the paused copy doesn't, so this script registers it instead.

set -euo pipefail

cd "$(dirname "$0")/../.."

bin="$PWD/.tmp/caproni/gitlab-runner"
export CONFIG_FILE="$PWD/.tmp/caproni/config.toml"

# Each start registers a new runner, so remove the one from the last start.
if [[ -f "$CONFIG_FILE" ]]; then
  "$bin" unregister --all-runners || true
  if grep -q '^\[\[runners\]\]' "$CONFIG_FILE"; then
    echo "warning: the previous runner was not unregistered; remove it in GitLab by hand" >&2
  fi
fi

cat /configmaps/config.toml >"$CONFIG_FILE"

# A local build's version has no released helper image, so use the latest one.
# Released tags use x86_64 instead of amd64.
helper_tag="$(go env GOARCH | sed 's/^amd64$/x86_64/')-latest"

# Register with the chart's own script. In the pod, the runner is /entrypoint.
export RUNNER_BIN="$bin"
# shellcheck disable=SC2016 # sh expands $RUNNER_BIN, so a space in the path is fine.
sed 's#/entrypoint#"$RUNNER_BIN"#' /configmaps/register-the-runner |
  REGISTRATION_TOKEN="$(cat /secrets/runner-registration-token)" \
    CI_SERVER_TOKEN="$(cat /secrets/runner-token 2>/dev/null)" \
    KUBERNETES_HELPER_IMAGE="registry.gitlab.com/gitlab-org/gitlab-runner/gitlab-runner-helper:$helper_tag" \
    sh

exec "$bin" run
