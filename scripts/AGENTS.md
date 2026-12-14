# scripts — change guide

## Whole-tree Go formatting uses immutable inputs

`check-go-format.sh` checks every declared Go source with gofumpt and
goimports, retaining their import insertion and deletion behavior. It runs
goimports with the local x/tools patch's `-readonly-siblings` option only
because the Bazel source inputs do not change during the check. That option
reuses sibling syntax trees within an invocation and rejects `-w`; do not
use it in a formatter that writes source files. Keep goimports batches large
enough to reuse this cache. `go_format_contract_test` compares ordinary and
cached import repairs and covers the script's inventory and failure behavior.

## Workladder property coverage survives scheduling changes

The three ladder invariant simulations cover the same fixed seed space through
eight top-level test partitions each. Keep `sequenceParts`, their wrappers,
`heavy_tests.txt` and the Bazel shard layout together: every partition must run
exactly once in the unit target. The workladder scheduling guards check those
bindings and keep heavy tests apart. Its CPU reservation must also match the
simulation worker ceiling, so local compilation and other shards do not share
CPUs the simulation already uses. Preserve the seed counts, assertions and
300-second timeout when changing this layout.

## Codex setup must accept the builtin arguments

The Codex setup pin is tested at 0.174.0. Keep it compatible with the builtin
profile's `--no-daemon` launch, generated resume and exec forms. Setup runs
auth-free parser checks for all three after installation and for a binary
already on PATH, including version overrides. Preserve the check before an
existing-binary early return; accepting an incompatible CLI breaks every worker
start. An incompatible install is reported with an explicit upgrade command,
rather than silently removing the lifetime-protection flag.

## Hermetic Git test config is mirrored

`Makefile`'s `TEST_ENV` and the nested `env -i` wrappers in
`scripts/test-local-parallel`, `scripts/test-go-test-shard`, and
`scripts/test-integration-shard` must all pin `GIT_CONFIG_NOSYSTEM=1` and
`GIT_CONFIG_GLOBAL=/dev/null`. Updating only the Makefile is insufficient
because each nested runner rebuilds the environment and would otherwise
restore user Git configuration through the preserved `HOME`.

## Test-env pane shell is pinned

The same four allowlists pin `SHELL=/bin/sh` and never forward the caller's
`SHELL`. A test that opens a tmux or herdr pane runs that shell in it, and the
invoking user's zsh under a fresh `HOME` (a release gate, CI) opens its new-user
wizard, which swallows the typed text and fails the test by timeout (ga-1wilql,
ga-sux0ij). Change all four together: `TestRunnerTestEnvsPinPaneShell` in
`scripts/git_test_env_test.go` fails when one drifts.
`test/acceptance/helpers/env.go` builds its own environment and still forwards
`SHELL`: its panes start with an explicit command, which tmux runs as
`$SHELL -c`, so they never reach the wizard.

## Git hooks chain to beads

Each `.githooks` hook forwards to `.githooks/lib/beads-chain.sh`. Adding a
hook that beads manages means adding its `.githooks` counterpart too —
`TestGitHooksCoverEveryBeadsManagedHook` in `scripts/` fails otherwise. Hook
ownership is explained in `CONTRIBUTING.md` ("Git hook ownership").

The pre-push Go-change scan must consume the complete diff and fail if the
comparison cannot be read. An early-exiting `grep -q` under `pipefail` can make
a large diff look empty when Git receives SIGPIPE, silently skipping the suite.
A remote tip missing from the local object store is refused first with a
`git fetch <remote> <ref>` remedy: Git still runs the hook for a non-forced push
over an unfetched tip and prints its own "fetch first" hint only if the hook
passes. A forced push over an unfetched tip is refused too, until that fetch.
The remedy names the ref because a plain `git fetch <remote>` can skip the tip
(a single-branch clone, a URL push, a moved tag), and it strips credentials
from a push URL. `githooks_pre_push_stdin_test.go` covers large diffs,
unfetched remote tips, credentialed push URLs and unreadable comparisons.

## Make targets run Bazel; `-go` twins are the escape hatch

`make test`, `check`, `check-all`, `check-docs`, `test-acceptance` and
`test-integration` run the `bazel test` commands `bazel.yml`'s lanes run.
Each has a plain-`go test` twin named `<target>-go`. A workflow that runs a
Go-native suite calls the `-go` name explicitly (`TestWorkflowsNameTheirTestEngine`
in `scripts/` fails on a workflow calling a bazel-backed primary name). A new
test runner gets a Bazel target first; a `go test` recipe is an extra, never
the only route. `TestMakePrimaryTargetsRunBazel` in `scripts/` pins this.

`.githooks/lib/push-suite.sh` runs `bazel test //...` at push time. Its
`make test-fast-parallel` fallback prints a banner with the reason, because
that suite is not what CI enforces; `GC_PREPUSH_SUITE=go` opts in explicitly.
`auto` also falls back when a loader probe says the host cannot resolve the
ICU runtime `MODULE.bazel`'s sysroot pins, or cannot say. The docs side of
`.githooks/pre-commit` makes the same choice between `make check-docs` and
`make check-docs-go` (`GC_PRECOMMIT_DOCS=auto|bazel|go`), again behind a
banner. One shared decision, `.githooks/lib/local-runtime.sh`, serves both
hooks; it derives the soname list from a single ICU-major constant, and
`TestBazelLocalRuntimePinMatchesProbe` fails when that constant, the
`MODULE.bazel` pin and `engdocs/bazel-quickstart.md` disagree. Only `auto`
probes: an explicit mode is never replaced.
Both engines, including the go suite `auto` picks after that probe, run
through `run_suite`, never `exec`: a 141 (SIGPIPE) fails the push with a
named error, because it says a writer hit a closed pipe, not whether the
tests passed (`TestPrePushSuiteFailsClosedOnSIGPIPE`).

## Worker pin skips apply only to remote execution

In `bazel.yml`, a moved worker-env pin skips lane setup and tests only in
`remote`, `fork-ro` and `fork-rw` modes, where pool workers cannot serve it.
`local` and `cache` modes execute on the runner and must set up Bazel and run
their suites even when the pin moves. The same mode/pin rule applies to the
opt-in `review-formulas.yml` suite; preserve its explicit shard selection.
Keep the preflight before setup:
remote runs with a stale base, or an unchanged pin with an open drift issue,
still fail there.
`rbe_worker_env_drift_test.go` evaluates the mode/pin conditions and runs the
preflight and suite shell against fixtures, including required-suite failures
and propagation of a selected review-formulas suite failure to its finalizer.

## The tmux test inventory is derived, never counted

The `internal/runtime/tmux` integration inventory is `scripts/runtime-tmux-tests.manifest`
(every test name, in discovery order) plus `scripts/runtime-tmux-integration-files.manifest`
(the `_test.go` files that compile only with `-tags integration`, one basename
per line, ascending). Both are admin-gated through CODEOWNERS `/scripts/`.
`scripts/runtime_tmux_manifest_test.go` and `scripts/runtime_tmux_lane_test.go`
derive their expectations from the source tree, so never type an inventory
count (total, default-lane, integration-only, or per-shard) into a test: two
PRs that each add a test would conflict on it. Adding a test costs manifest
lines only; a new integration-only test file costs one sorted record line.
The shard rule is `i % shard_total == shard_index - 1` in
`scripts/test-go-test-shard` (`TestRuntimeTmuxIntegrationShardUsesCheckedManifestOnLinux`
restates it and runs each shard through the real script).

## Fork CI runner routing

`CI_RUNNER` opts a fork into its own Linux build runners. The canonical owner
ID keeps upstream routing unchanged. External pull requests and explicit dispatch
sources stay on standard hosted runners under the configured workflow. Linux
hosted fallbacks use `ubuntu-24.04` to match the pinned LLVM/libxml2/ICU runtime;
never use the moving `ubuntu-latest` image for those fork paths. Opted-in fork
policy runs inline without checking out or executing PR-controlled files. Workflow YAML itself
is mutable, so this routing is not a security boundary: shared build runners need
verified infrastructure isolation or trusted-workflow restrictions before use by
public forks. Never route build jobs through a release runner variable
or grant a release runner group to a fork. Native Windows and macOS checks keep
separate optional runner variables and standard hosted fallbacks. Preserve every
required gate and its failure behavior when changing routing or concurrency.
The event-based workflow tests in `scripts/` and `ci_runner_policy_test` cover
these boundaries. Inherited upstream maintenance is gated out of opted-in forks.
Fork feature-branch push and manual verification stays enabled with `CI_RUNNER`.
Non-PR Bazel builds retain unique run groups so a third arrival cannot cancel a
pending build; only superseded PR runs cancel. Fork lane concurrency is bounded
separately from workflow concurrency.
