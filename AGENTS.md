# GitLab Runner — AI Agent Instructions

This file provides context for AI agents operating on this repository.
All agent reasoning, analysis, and action plans should be written to stdout.
Do not post comments to issues or merge requests during the fix process.

## Codebase overview

**Language:** Go | **Min version:** see `go.mod` | **Default branch:** `main`

| Package | Purpose |
|---|---|
| `executors/` | Executor implementations: `docker`, `kubernetes`, `shell`, `ssh`, `instance`, `custom` |
| `commands/` | CLI entry points: `run`, `register`, `exec`, `artifacts-downloader`, etc. |
| `network/` | GitLab API client: job polling, artifact upload, trace streaming |
| `helpers/` | Shared utilities, retry logic, process management, file operations |
| `shells/` | Shell script generation: Bash, PowerShell, CMD |
| `cache/` | Cache backends: S3, GCS, Azure |
| `common/` | Core types: `Config`, `Runner`, `Build`, `JobResponse`, `Network`, `Executor` |
| `referees/` | Metric collection during job execution |

## Deprecated features — do not invest in fixes

- **`gitlab-runner exec` command** — deprecated, scheduled for removal

When asked to fix a bug in these features: log the deprecation status and
migration path to stdout, then exit. Do not create branches or MRs.

## docker+machine executor — actively maintained

The docker+machine executor (`executors/docker/machine/`) is formally deprecated
(GitLab 17.5, removal GitLab 20.0) but runs all GitLab.com SaaS Linux runners
in production today. Treat it as a fully supported executor: fix bugs, improve
autoscaling and capacity behaviour, and open MRs for it like any other package.
The deprecation notice is not a reason to skip or deprioritise work on it.

## Coding standards

- Follow existing patterns in the file you are editing
- Error wrapping: `fmt.Errorf("context: %w", err)` not `errors.Wrap`
- Logging: use the structured logger (`logrus`) already imported in the file
- Tests: table-driven tests using `testify/require` and `testify/assert`
- Mocks: generated with `mockery` — check `//go:generate` directives before writing manual mocks
- Do not modify `go.mod` / `go.sum` unless the fix genuinely requires a new dependency
- Do not refactor code unrelated to the bug being fixed

### Fix the root cause, not a downstream symptom

Before writing any code, identify the specific function, call site, and ordering where the
invariant breaks. State it in your commit message. Do not patch a proxy or downstream layer
when the root cause is accessible — downstream patches leave the original bug in place and
create two code paths to maintain.

### Fix the general case, not just the reported input

When a bug is reported for one specific value (e.g. a variable name with a dash, or one
specific `GIT_STRATEGY`), examine the full input domain and fix the general case. Patching
only the reported example creates false confidence and deferred failures for inputs in the
same class. Your fix must be at least as broad as the problem domain.

### Reuse existing helpers — search before adding

Before writing a new helper function, search the package for an existing one:
`grep -rn "concept\|related_term" ./package/`. If a correct helper already exists, use it.
If you do introduce a new function, state in a comment why the existing helpers were
insufficient. Duplicating logic is a maintenance liability and a code smell.

### Match the nil-vs-zero-value return contract

In Go, `nil` and `&ZeroStruct{}` are semantically distinct. Before adding a return statement
to an existing function, audit every other return site and confirm the contract: does the
caller distinguish error from success via a nil check or by inspecting fields? Returning a
non-nil zero-value struct where callers expect nil on error can trigger downstream panics
(e.g. `if result.ID == 0 { logrus.Panicln(...) }`). When in doubt, return `nil` on failure.

## Verification

After making changes, always run these in order before pushing. All must pass:
- `make tools` — installs protoc, mage, gitlab-changelog and other dev tools; not needed for `make lint`
- `make development_setup` — clones the fixture repository that some integration tests use (idempotent, optional: see "Fixture repositories" in `docs/development/_index.md` for serving the fixtures locally)
- `go build ./...` — must compile clean
- `go vet ./...` — must pass clean
- `go test -race ./... -count=1 -timeout 30m` — fix any failures your changes introduced; `-race` adds ~10× overhead so the timeout must be generous
- `make lint` — runs golangci-lint from `PATH` (mise locally, the runner-linters image in CI and Duo sessions); `GOLANGLINT_VERSION` in `.gitlab/ci/_common.gitlab-ci.yml` sets the version and `mise.toml` must match
- `make lint-windows` — the same lint with `GOOS=windows`, for files that build only on Windows (`*_windows.go`). CI runs it as `go:lint windows`
- If you change the Go version, run `scripts/check-go-version-consistency`.
- For changes under `docs/`, run `make lint-docs`. It runs vale, markdownlint-cli2, rumdl, and lychee,
  with versions pinned in `mise.toml`. If a tool is not installed, the script skips it, prints
  `✔ Linting passed`, and exits `0`. Check the output for "is missing" lines and install those tools
  (for example, with `mise install`).

Do not log `CI_JOB_TOKEN`, API tokens, or any secret value to stdout. If you need to
diagnose an authentication failure, log the HTTP status code and response body only.

Some tests require a live Docker daemon, Kubernetes cluster, or real GitLab instance
and will fail in CI. These are expected — log them explicitly and continue.
Do not treat pre-existing infrastructure-dependent failures as blockers.

## Commit and branch conventions

- Branch name: `fix/issue-{IID}-short-kebab-description`
- Commit subject: a plain imperative sentence starting with a capital letter, with no
  type prefix such as `fix:`. Use the same rule for the MR title, which becomes the
  `CHANGELOG.md` entry. The entry's section comes from the MR's labels. Put
  `Closes <issue URL>` in the commit body, not the subject.
- Write the MR title for someone reading `CHANGELOG.md`. For a change users notice,
  say what changes for them, not how the code changes (for example, "Fix a case
  where masked variables appear unmasked in job logs", not "Use a KMP failure
  table in the masker"). For an internal change, such as tests, CI, or tooling,
  name what changed precisely, including the test, job, or tool, so the entry can
  be searched (for example, "Re-enable `TestKubernetesBuildPodResources`"). Don't
  invent an effect on users.
- In commit messages, reference issues and merge requests by full URL (for example,
  `https://gitlab.com/gitlab-org/gitlab-runner/-/issues/123`), never `#123`,
  `!123`, or `group/project#123`. Danger fails the merge request on short references.
- Wrap commit body lines at 72 characters. Danger warns on longer lines, and
  fixing them later needs a force-push.
- MR description must explain root cause and the fix, not just what changed

## Merge request conventions

- Templates are not applied automatically to MRs created through the API, so
  before creating any MR, read `.gitlab/merge_request_templates/` and use the
  matching template:
  - `Documentation.md` — only when every changed file is under `docs/`.
  - `Security Release.md` — only for MRs prepared as part of the security
    release process. Agents must not create these; security fixes require
    human review (see "Bug triage — when to stop").
  - `Default.md` — all other MRs.
- Fill in the template's sections and keep its quick actions (`/label`,
  `/assign`, etc.) intact at the end of the description.

## Bug triage — when to stop

Stop and log reasoning without creating an MR when:
- The bug affects a deprecated command (see above; this does not include docker+machine)
- The root cause cannot be determined from available context
- The fix would require changes across more than 5 files or touches core architecture
- The issue has a `security` label — these require human review
- The issue has a `customer` or `priority::1` / `priority::2` label — flag for @adebayo_a

## Focus discipline

**Do not fix unrelated CI pipeline failures.** If the repository's CI pipeline is
failing for a reason unrelated to the issue you were assigned, note it in the MR
description and continue with the assigned fix. Do not open branches to repair CI
unless the failing pipeline was explicitly introduced by your own changes.

## Patterns from past fixes

Use this section during research to recognise familiar bug classes before diving into code.

### Context handling
- Always return the deadline context error, not the parent context error.
  In retry/backoff loops, `ctx.Err()` on the wrong context is a recurring mistake.
- Replace `time.After` in loops with `time.NewTimer` + explicit `Stop()`. `time.After`
  leaks timers until they fire; in retry loops this causes unnecessary allocations
  and delayed cancellation. (MR !6064)

### Data races
- Shared state accessed from goroutines must be protected with a mutex or communicated
  via channels. The WebSocket tunnel and the runner fleet scheduler are known areas
  where races have occurred. Always run `go test -race` before pushing. (MR !6237)

### String encoding and filenames
- File names passed to archive headers (gzip, zip, tar) must be sanitised before use.
  Non-ASCII characters cause latin-1 encoding errors in gzip headers. Use the existing
  sanitisation helper in `helpers/` rather than passing raw paths. (MR !6487)

### Configuration changes
- New config fields that change existing behaviour must default to preserving the old
  behaviour. Never change the meaning of an existing field's zero value — that is a
  breaking change. (MR !6081)

### S3 / cache errors
- S3 403 errors often mean missing session token, not bad credentials. Check whether
  the credentials chain includes a session token and ensure it is forwarded. (MR !6376, !6472)

### Nil guards
- `filepath.Walk` can pass a nil `FileInfo` when it encounters a permission error.
  Always nil-check `FileInfo` before accessing its methods. (MR !6050)

### PowerShell variable name escaping
- When generating PowerShell variable references, any name containing characters
  outside `[a-zA-Z0-9_]` (dashes, dots, spaces, etc.) must use `${name}` syntax.
  Bare `$name` is invalid for such names — PowerShell parses `$MY-VAR` as
  `($MY) - (VAR)`, producing a syntax error or wrong value.
- Use a regex guard `[^a-zA-Z0-9_]` — not just `strings.Contains(name, "-")`.
  Dots, spaces, and other special characters trigger the same problem.

### Symlink traversal
- `filepath.Walk` does not follow directory symlinks. When walking artifact paths,
  glob results, or any user-specified path, check whether the walk root is a symlink
  and resolve it with `filepath.EvalSymlinks` before calling Walk.
- **Always include cycle detection**: use a `visited map[string]struct{}` keyed on
  real (resolved) paths. A circular symlink without detection causes an infinite loop.
  Failing to detect cycles is a correctness bug, not a performance concern.
- **Always add a cycle termination test**: name it `Test<Function>_CycleDoesNotHang`,
  construct an actual circular symlink in a temp dir, and assert the function returns
  within a reasonable deadline. An untested cycle path is a production denial-of-service
  risk in multi-tenant CI environments.

### Feature flags and git strategy completeness
- When a feature flag controls behaviour that runs in a switch over `GetGitStrategy()`,
  check that every strategy branch (`GitClone`, `GitFetch`, `GitEmpty`, `GitNone`)
  is handled. A branch that returns early or logs "skipping" without doing the work
  silently breaks the feature flag for that strategy.

### Error return semantics — nil beats zero-value struct
- When a network call fails or returns undecodable data, return `nil`, not a
  zero-value struct. Callers use nil checks to detect failure; a non-nil struct
  with all-zero fields (e.g. `ID: 0`) can be mistaken for success and trigger
  downstream panics in code that expects non-nil only on success.
- When adding a guard to a legacy fallback path (e.g. content-type checks before
  re-issuing a request), ensure the guarded-off path returns `nil`, not the fallback
  result.

### Runtime identity over compile-time config
- When guarding privileged shell operations (e.g. `chown`), prefer a runtime check
  (`[ "$(id -u)" = "0" ]`) over a compile-time check of Kubernetes security context
  fields. Security context fields may not reflect reality: pods can run as non-root
  via Docker `--user`, admission webhooks, or other mechanisms not captured in the
  runner config. The runtime check is always ground truth.

### Git config file ownership
- `git config --global` resolves to `$HOME/.gitconfig`. When jobs run as non-root
  users, `$HOME` is often `/root` (owned by root), causing "Permission denied".
  Before any `git config --global` call, export `GIT_CONFIG_GLOBAL` pointing to a
  writable temp file under the runner's temp directory. Clean it up in the job
  cleanup script alongside other temp files.

### Variable expansion in secrets and external paths
- CI/CD variable references (`$VAR_NAME`) in fields like Vault secret paths, clone
  paths, and external URLs must be expanded before the value is used. Search the
  call site for an existing `ExpandVariables` / `Expand` utility — do not inline
  string replacement. If the expansion happens inside a shared interface method,
  move it there so all callers benefit and the contract is enforced centrally.
- When a path read from an env file is used as a working directory or as the
  argument to `os.RemoveAll`, validate it with `filepath.Rel(rootDir, path)` and
  reject paths that escape the root (i.e. `strings.HasPrefix(rel, "..")`). This
  guards against path-traversal via a malicious or misconfigured pre-clone script.

### Scope of a typical fix
Most merged bug fixes change 1–3 files and under 30 lines net. If your proposed
fix is larger than this, re-examine whether you are solving the right problem or
inadvertently refactoring. Flag it in the log and stop if scope has grown beyond
a targeted fix.
