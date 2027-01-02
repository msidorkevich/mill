# mill reference

The contracts between mill and your tools: test reports, toolchain profiles, publish hooks, the CI
status hook, versioned JSON documents and the event stream. How to operate mill is in
[GUIDE.md](GUIDE.md); every `.mill/config.toml` key is in [CONFIG.md](CONFIG.md).


## Test reports

Test results come from structured reports. The one exception is a fallback for commands that
wrote no report: triage still recognises `go test` failure lines in the command's log (see
**Triage** in [GUIDE.md](GUIDE.md#plans-and-goals)); no other tool's text output is parsed. Every gate command gets the environment variable `MILL_TEST_REPORT_DIR`: the path of
an empty directory, created beside the command's gate log (`gate-<i>.reports`, next to
`gate-<i>.log`, in the gate's log directory; a task gate's logs are under `.mill/runs/<task>/a<n>/`).
A check command may write any number of test reports there, and mill also reads the files that
match the `test_reports` globs in `.mill/config.toml` (paths relative to the worktree, `**` allowed).
It reads and merges every one of them:

- `*.json`: `go test -json` event streams, for example
  `gotestsum --jsonfile "$MILL_TEST_REPORT_DIR/go-test.json" -- ./...`, or
  `go test -json ./... > "$MILL_TEST_REPORT_DIR/go-test.json"`.
- `*.xml`: JUnit XML, for example `gotestsum --junitfile "$MILL_TEST_REPORT_DIR/junit.xml" -- ./...`
  (gotestsum), a Gradle `TEST-*.xml` file (see [Toolchain profiles](#toolchain-profiles)), or
  `pytest --junitxml="$MILL_TEST_REPORT_DIR/junit.xml"`. A JUnit test is named `Class.method`, without
  `()`.

```toml
test_reports = ["**/build/test-results/**/TEST-*.xml"]   # globs, relative to the worktree
build_outputs = ["build/", ".gradle/"]                    # git-ignored build output paths (see Toolchain profiles)
```

Only report files modified since the gate command started count; older files are ignored. Other
files and subdirectories are ignored. A command that fails without writing any report (for example
a compile error) is a whole-command failure: mill names the command and its exit status, not a test.
Mill reads the reports after the command exits and uses them in two ways:

- Triage (see **Triage** in [GUIDE.md](GUIDE.md#plans-and-goals)) uses them to find the failed tests. The failing tests on
  the task's head are compared with those on its starting point. The failing tests of the re-runs
  are compared too: when the first run and the re-run of a command fail on different tests, a third
  run decides what is flaky. A test that fails in the third run and in one of the earlier two is a
  real failure; if the third run passes, or none of its failing tests failed before, the command is
  flaky. At the task gate of an ordinary run, flaky tests block the task and a draft goal is
  proposed to fix them (see `gate-flaky-blocked` under [Event stream](#event-stream-mill-events)).
  A draft that names no failing test is never approved by mill itself (see `auto_approve_flaky_fix` in
  [CONFIG.md](CONFIG.md)); it waits for `mill plan approve`.
- A timed-out command (`gate_timeout`), a command killed by a signal, or a go test binary that ran out of
  its `-timeout`, which names no failing test, is load, not flakiness. When its re-run passes, it goes to
  the gate's load list (the gate passes, with no `gate-flaky` event and no draft); when the re-run fails
  too, the command fails as any failure does. A timed-out command whose report names failing tests is
  flaky for those tests. A package timeout counts as naming its tests when the log names the test that
  was running: a package-level `=== FAIL:` line next to a named failing test, or `panic: test timed out`
  followed by `running tests:` and the test's name. Such a timeout is flaky for those tests, not load.
- When the gate passes, mill uses them to name the skipped tests among the test skips the task added
  (see **Skipped tests** in [GUIDE.md](GUIDE.md#plans-and-goals)). The names are stored in the `skipped-tests` event and appear in
  the `test` field of each entry of `skipped_tests` in `mill task show --json` and in the
  `skipped_tests` field of the [publish hook](#publish-hooks) document. `mill review show` and
  `mill task show` list the skips by `file:line` and reason, with the test name between them when
  it is known.

A report that is empty, or that cannot be read or parsed, is skipped and noted; it is never an
error.

Example `check_cmd` values:

```toml
# Go: gotestsum writes the JSON stream; plain go test works the same way
check_cmd = "gotestsum --jsonfile \"$MILL_TEST_REPORT_DIR/go-test.json\" -- ./..."

# pytest: JUnit XML
check_cmd = "pytest --junitxml=\"$MILL_TEST_REPORT_DIR/junit.xml\""

# Gradle: see "Toolchain profiles" below for the profile values
check_cmd = "./gradlew check"
```

mill's own `make check` already does this, with or without gotestsum: its vet and test steps cover only the
packages the changed paths need, and its fmt, vet and workflow lint steps are skipped when the change cannot
affect them (see [Build and test](GUIDE.md#build-and-test)).

## Changed files of a task

In the gate of a task attempt, every command also gets the environment variable
`MILL_GATE_CHANGED_FILES`: the absolute path of `changed-files.txt` in the gate's log directory.
The file lists the paths the task changed, one per line, each ending with a newline, sorted. It is
empty when the task changed no file. A `check_cmd` may use it to run only the checks those paths
need. The repository's `make test` does so: `scripts/gate-pkgs.sh` prints the packages holding those
paths and the module's packages that import one of them (test imports included, found with `go list`).
It prints every package when the list is missing or empty, when a changed path is `go.mod`, `go.sum`,
`Makefile`, under `scripts/` or under `.github/`, or when `go list` fails. The gate's `vet` and `vet-darwin`
steps vet the same packages. `make ci` runs every package and every step, whatever the list says.

The variable is set only for a task attempt's gate. In every other gate it is absent, even when the
environment mill itself runs in has it. A `check_cmd` that ignores it runs everything, and a script
that reads it should run everything when it is unset.

## Merge-check scope files

When a merge check fails on a conflict, the files the conflicts name (`mergeConflictFiles`) are
recorded as scope files of the task with the source `merge-check` (`task_scope_files` in the store).
The owns check reads them with the task's `owns`, so the task's next attempt may change those files
without the attempt counting as a change outside its scope. A file already recorded keeps its first
source. The merge check failure itself is unchanged: the task goes back to pending with a
`merge-check` finding and a `merge-check-failed` event (see [Task phases](#task-phases)).

## Contract tests

`scripts/contract-tests.txt` lists the cheap tests that pin a contract across packages (JSON documents,
output schemas, doc links). One test per line: a package, whitespace, and the `go test -run`
regular expression, for example `./internal/hook ^TestJSONDocumentFields$`. When a gate scopes `make
test` to the packages of the changed files (`MILL_GATE_CHANGED_FILES`, see
[Changed files of a task](#changed-files-of-a-task)), `make test` first runs each listed test in its
package with `go test -run`, whether or not that package changed. A failing line fails the gate. A
run of every package has them already and does not repeat them. The file must exist: when it is
missing, a scoped `make test` fails. Add a line to the file when a new test guards a contract that
other packages can break.

The `./internal/repotest` line is the list of the repository-wide scans of that package: the tests
that walk, glob or read the whole repository, such as `TestEveryWrittenEventKindIsDeclared` and
`TestNoTestWritesExecutablesWithOsWriteFile`. A scoped gate runs every test on that line.
`TestScopedGateRunsEveryRepositoryScan` finds each scan of `internal/repotest` and fails, naming it,
when the scan is not on the line, so a new scan is added to the line in the change that adds it.

## Toolchain profiles

mill is language-neutral: what it knows about a toolchain is data in `.mill/config.toml`, in the
keys below. Two Go-specific behaviours are still in mill's code rather than in a profile: triage's
`go test` log fallback for commands without reports ([Test reports](#test-reports)) and the plan
warning about owns that overlap only on `_test.go` files. Without these keys mill gives no
tool-specific advice, warnings, narrowing or skip detection; the gate still runs `check_cmd` and
reads whatever [test reports](#test-reports) it finds. Every key is optional, and an empty value
means off.

| Key | What it holds | What reads it |
| --- | --- | --- |
| `test_reports` | globs of report files, relative to the worktree (`**` allowed) | the gate, after each gate command ([Test reports](#test-reports)) |
| `narrow_check` | the command agents run to check only what they changed | the planner and implementer prompts |
| `verify_hint` | how the implementer should verify the project's changes | the implementer, fixer and resolver prompts (the "Run these before you finish" section) |
| `broad_checks` | rules (`pattern`, optional `except` regexps) matching commands that check the whole project | `mill plan` and `mill plan show` warn about a task check that matches while `check_cmd` already covers it |
| `covering_checks` | rules (`pattern`, optional `except`) matching commands that cover a task's checks | the same plan warning: a `check_cmd` that matches covers the task checks |
| `rerun` | one table: `match` (a regexp with a named group `args`), optional `except`, and `cmd`, a template with `{tests}` and `{args}`; optional `test`, a per-test template with `{test}`, and `module`, a per-module template with `{module}`; optional `stress`, a template with `{tests}` that runs the named tests while the machine is overloaded (gate re-runs do not use it) | the task gate's triage (re-run and base check), the publish, sync and keeper restack gates' re-run, and `mill keep`, to re-run only the failed tests of a command; `stress` runs the named tests under load |
| `skip_patterns` | tables with `files` (git pathspec globs), `pattern`, `comments`, and optionally `declarations`, `not_methods`, `next_declaration` | the skipped-test check on the task's added lines |
| `gate_env` | `NAME=VALUE` entries | set for every gate command |
| `env_allow` | extra environment variable names | kept for workers and gate commands, on top of the built-in allowlist |
| `doctor_cmds` | commands | `mill doctor` runs each and shows the output; a failing command fails the check. Each runs in its own process group, killed at its 3-minute timeout or when doctor is cancelled (see [Publish hooks](#publish-hooks)) |
| `ignored_paths` | paths such as `build/` | `mill doctor` warns when git does not ignore them |
| `spare_processes` | regexps of process command lines | the leftover-process reaper after a gate command: a matching process (such as a build daemon) is neither killed nor reported |
| `agent_env` | `NAME=VALUE` entries, e.g. `["GOFLAGS=-p=2"]` | set for the implementer, verifier and fixer processes (not for gates; use `gate_env` for those). Empty means none |

`build_outputs` (not part of a profile, not written by `mill init`) lists git-ignored build output
paths that the owns check, gate reuse and the dirty and unchanged-worktree checks ignore.

**Built-in profiles.** `internal/profile` embeds two profiles, `go.toml` and `gradle.toml`. Each is
a plain list of top-level config keys:

- `go` sets `narrow_check` (`go test -run 'TestName' ./pkg/`), `verify_hint` (build, vet and test the
  changed packages, and run `go test` without `-count=1` so unchanged packages come from the test
  cache; `-count` is for checking whether a test is flaky), `broad_checks` and
  `covering_checks` (a whole `go test`, `go test ./...` or `make check`), `rerun` (re-run a
  `go test` command with `-run` over the failed tests) and `skip_patterns` (`t.Skip`, `t.Skipf`,
  `t.SkipNow` in `*_test.go`), and `agent_env` (`GOFLAGS=-p=2`, which caps how many packages
  `go` builds and tests at once in each agent process).
- `gradle` sets `check_cmd = "./gradlew check"`, `test_reports =
  ["**/build/test-results/**/TEST-*.xml"]`, `narrow_check` (`./gradlew :<module>:test --tests
  '<pkg.Class>'`), `verify_hint`, `broad_checks` and `covering_checks` (a `test` or `check` task
  without `--tests`), `rerun` (`./gradlew {args} {tests}`: one `--tests '<Class.method>'` per failed
  test, and `{args}` becomes one `:<module>:test` per module when every failure's report is under a
  module, so a `check` task reruns only its failing tests), `skip_patterns` (`@Disabled`, `@Ignore`, `Assumptions.assume*` and
  `Assume.assume*` in Java and Kotlin under `src/test/`), `gate_env`
  (`GRADLE_OPTS=-Dorg.gradle.daemon.idletimeout=60000`), `spare_processes` (the Gradle daemon),
  `env_allow` (`JAVA_HOME`, `GRADLE_USER_HOME`), `doctor_cmds` (`./gradlew --version`) and
  `ignored_paths` (`build/`, `.gradle/`). It also sets `agent_env` (`GRADLE_OPTS=-Dorg.gradle.workers.max=2`,
  which caps Gradle's worker processes in each agent process).

**What `mill init` does.** For a new `.mill/config.toml`, `mill init` chooses a profile: `go` when
the repository has a `go.mod`, else `gradle` when it has a `gradlew` wrapper and
`settings.gradle(.kts)` or `build.gradle(.kts)`, else none. It writes the profile's keys before the
first table header, under the comment `# Toolchain profile: <name> (built-in; edit or delete these
keys)`, and prints a `profile` line naming the profile and what it was detected from (or that none
was chosen and no toolchain keys were written). A key that the default config also sets is set once,
by the profile. `mill init` never rewrites an existing config: it keeps the file and claims no
profile. To switch tools, edit or delete the keys by hand.

**`agent_env` profile defaults.** Both profiles set `agent_env` to cap test parallelism in the
agent processes (not in gates): `GOFLAGS=-p=2` for `go`, `GRADLE_OPTS=-Dorg.gradle.workers.max=2`
for `gradle`. Only `mill init` writes them, into a new config. To add one to a config that already
exists, put the line before its first table header, or add the entry to the existing
`agent_env` list if the key is already there (a key may be set only once):

```toml
agent_env = ["GOFLAGS=-p=2"]                          # go
agent_env = ["GRADLE_OPTS=-Dorg.gradle.workers.max=2"] # gradle
```

After it writes, `mill init` ends with a `Next:` line. When the profile, or an existing config, sets
`check_cmd`, the line reads ``Next: review check_cmd in .mill/config.toml, commit .mill/config.toml and
.mill/.gitignore, then run `mill doctor`.``; otherwise it reads ``Next: set check_cmd in .mill/config.toml,
commit .mill/config.toml and .mill/.gitignore, then run `mill doctor`.``

**Another tool.** Keys for pytest with JUnit XML:

```toml
check_cmd = "pytest --junitxml=\"$MILL_TEST_REPORT_DIR/junit.xml\""
narrow_check = "pytest tests/test_x.py::test_name"
verify_hint = "Run `pytest <path>::<test>` for the tests you changed."
broad_checks = [{ pattern = '(?:^|\s)pytest(?:\s|$)', except = '::' }]
skip_patterns = [{ files = ["test_*.py", "*/test_*.py"], pattern = '@pytest\.mark\.skip|pytest\.skip\(', comments = ["#"] }]
ignored_paths = [".pytest_cache/", "__pycache__/"]
doctor_cmds = ["pytest --version"]
```

**Gradle notes.** These stay true with the `gradle` profile:

- **Build outputs must be git-ignored.** Add `build/` and `.gradle/` to the repository's
  `.gitignore`. `mill doctor` warns through `ignored_paths` when git does not ignore them.
- **Daemon idle timeout.** Gradle daemons are allowed. `gate_env` starts them from gate commands with
  a 60-second idle timeout, so a daemon started for a worktree exits on its own, and
  `spare_processes` keeps the leftover-process reaper from killing or reporting it. mill never runs
  `./gradlew --stop`, because that would also stop your own daemons.
- **Shared Gradle home.** `env_allow` keeps `JAVA_HOME` and `GRADLE_USER_HOME`, so every worktree
  uses the same Gradle user home and dependencies are downloaded once.
- **Test names.** A JUnit test is named `Class.method`, without `()`; use that form in `--tests`.


## Publish hooks

Hooks are optional shell commands that run after mill publishes a task. The usual use is to open
or update a pull request (or merge request) on your forge. With no hook configured, nothing runs.

Four keys in `.mill/config.toml` set them up:

```toml
on_publish   = "hooks/github/pr.sh"   # run with "sh -c" from the repository root
on_update    = "hooks/github/pr.sh"
hook_env     = ["GITHUB_TOKEN"]       # extra environment variables for hooks (see below)
hook_timeout = "60s"                  # per hook command; the default is 60s, must be above 0
```

- `on_publish` runs after a task's **first** publish: `mill review approve`, `mill review approve
  --goal`, or a queued task that `mill keep` publishes later.
- `on_update` runs after a **later** push of a published task (for example a new attempt that
  you approve again) or when its base changes (for example a restack after its parent landed).
- Hooks run **parents before children**. A child is published only once its parent has landed (or, with
  `publish_stacked = true`, once its parent is published), so the parent's hook has already run; `mill review approve --goal` publishes parents
  first too.
- A hook that runs past `hook_timeout` is killed, with everything it started in its process group,
  and counts as timed out.
- **Process groups of shell commands.** A hook, a `doctor_cmds` command and `ci_reach_cmd` each run with
  `sh -c` in their own process group. A timeout or a cancelled context kills the whole group, and so does
  the end of the command: a background child (`tool &`) does not outlive the command it was started by. A
  group that cannot be killed is a failure that names the pids to stop by hand.

**The environment.** A hook gets the input document on stdin and the variable `MILL_HOOK_EVENT`
(`publish` or `update`). It does not inherit your whole environment: it gets the same
allowlist as workers (`PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `TMPDIR`, `TERM`, `LANG`,
`LC_ALL`, `LC_CTYPE`) plus the names in `hook_env`. A token in your shell is invisible to a hook
until you list its name there.

**Preflight.** `mill run`, `mill sync` and `mill keep` check `hook_env` before they start any work.
A name that is unset or empty in your shell stops the command with one line per name, for example
`mill run: hook_env names GITHUB_TOKEN, which is not set in this shell; export GITHUB_TOKEN=... before
running mill, or remove it from hook_env in .mill/config.toml`. Export the variable, or remove the
name from `hook_env`, then run the command again.

**Assignments in hook commands.** A hook command may start with `NAME=value` assignments, or with
`env NAME=value ...`, for example `on_publish = "MILL_GITHUB_DRAFT=0 hooks/github/pr.sh"` or
`on_publish = "env MILL_GITHUB_DRAFT=0 hooks/github/pr.sh"`. `mill doctor` finds the program
after the assignments, so the check runs the same program the hook runs.

**The mill/hook@1 document.** One JSON object on stdin, `"schema": "mill/hook@1"`:

| field | meaning |
|---|---|
| `event` | `publish` or `update` |
| `goal_id`, `task_id`, `title` | the goal, the task (for example `g1/a`) and its title |
| `description` | the body of the published commit: the task's spec and acceptance |
| `review_branch` | the branch the task is published to, `review/g1/a` |
| `base_branch` | the branch its pull request should target: the parent's review branch for a stacked task, otherwise the configured `base_branch` |
| `repo_base_branch` | the configured `base_branch`; present only when it differs from `base_branch` (a stacked task), absent otherwise |
| `previous_base` | the base before an update changed it; absent when it did not change |
| `head_sha` | the published commit |
| `remote`, `remote_url` | the git remote mill pushes to and its URL |
| `parent_task_id`, `parent_review_branch` | the published parent of a stacked task; absent for a bottom task |
| `stack_position` | 1 for the bottom of a stack, 2 for the task stacked on it, and so on |
| `merge_first` | the task's dependencies that are published or landed, in plan order, as `{"task_id", "review_branch", "pr_url", "pr_number", "landed"}` objects (an empty list when none). `pr_url` is empty when no hook reported a URL, `pr_number` is 0 when it has none, and `landed` is true once the dependency landed. The GitHub, Bitbucket and Forgejo hooks use it for the merge-first items below |
| `verifier` | `{"verdict", "summary"}`: the task's latest verifier verdict |
| `gate` | `{"passed", "sha"}`: the task's latest gate result and the commit it ran at |
| `cost_usd` | what the task has cost so far |
| `skipped_tests` | the test skips the task added: a list of `{"file", "line", "reason"}`, plus `"test"` (the test's name) when [test reports](#test-reports) named it (an empty list when none) |
| `ci_probe` | `true` on a `status` event for a CI probe branch, otherwise `false`. Then `task_id` is empty, `goal_id` is the goal and `review_branch` is `review/<goal>/ci-probe` |

**The status event for a CI probe.** `mill review approve --goal g1 --ci-probe` runs the status
hook with `ci_probe` set to `true` for the probe branch `review/g1/ci-probe`, which holds the goal's
tasks merged together (see [Reviewing](GUIDE.md#reviewing-publishing-and-syncing)). There is no task and no
pull request for it, so the hook must not look up or create a PR. It reports the checks of
`head_sha` and prints its `mill/status@1` object as for any status run. `ci_probe_timeout` bounds
how long mill waits for that state.

**When a hook fails.** A hook that exits non-zero or times out is reported on stderr, naming the
event, the task, the failure and the last lines of its output, then the re-run command: for
example ``hook on_publish for g1/a failed (exit 3): <last lines of output>; re-run it with `mill
hook run g1/a` ``. The publish, approve, sync or keep command that ran the hook keeps its exit
code. A failed hook never changes a task's state: the branch is already pushed and recorded. Fix
the cause, then re-run the hook with `mill hook run`. Only `mill hook run` itself exits 1 when
the hook fails, because the re-run is what you asked for. Mill keeps the last 20 lines (at most
4 KB) of each run's output.

**When a hook succeeds with output.** The last non-empty line of its output is printed as
`hook on_<event> for <task>: <last line>`, for example `hook on_publish for g1/a: https://example.test/pr/1`
or `hook on_update for g1/a: ...`. `mill review approve`, `mill keep` and `mill sync` print it for
each hook they run that exits 0 without timing out; a hook with no output prints nothing. The
report line always follows the command's own `Published` (or `Republished`) line, so the hook's
output is read after the push it describes: `mill review approve` prints the `Published` line,
then the hook line, then `Next:`.

The `Next:` hint is `Next: open a pull request from <ref> into <onto>.` It is printed only when no
`on_publish` or `on_update` hook reported a pull request link. When a hook did report one, the
hint is left out.

**Seeing hook runs.** Each run is recorded. `mill task show` and `mill review show` print the
latest run of each event after the other details, one line per event:

```
  hook publish: ok (1.2s, 2026-11-27 10:00)
  hook update: exit 2 (300ms, 2026-11-27 11:30): lint failed
```

`mill task show --json` carries the same runs under `hooks`, keyed by event (`exit_code`,
`duration_ms`, `timed_out`, `output_tail`, `at`).

**Re-running a hook.** `mill hook run <task> [--event publish|update|status]` runs the hook again with a
fresh document for a published task and prints the output tail when it succeeds (exit 0). With no
`--event` it runs `publish` until a publish hook has succeeded, then `update`. `--event status`
runs the status hook once and prints what it reported (see [CI status](#ci-status)). The hook must
be configured, and the task must be published. `mill hook run <id> --event blocked|failed|verified|landed`
runs `on_event` instead (see [The on_event hook](#the-on_event-hook)); the task may be in any status.

### The on_event hook

`on_event` is a hook that reports what happened to a task, or what waits for you, so that you can
send a notification. Set it in `.mill/config.toml`; it runs with the same shell, timeout
(`hook_timeout`), environment (`hook_env`) and `MILL_HOOK_CHECK=1` check as the publish hooks:

```toml
on_event = "hooks/examples/notify.sh"
```

**Events.** `MILL_HOOK_EVENT` and the document's `event` are one of:

| event | when |
|---|---|
| `blocked` | a task became blocked |
| `failed` | a task failed |
| `verified` | a task passed the gate, the verifier and the merge check |
| `landed` | a task's branch landed on the base branch |
| `needs_you` | a new item appeared in [Needs you](GUIDE.md#needs-you-mill-needs) |
| `run_died` | a `mill run` stopped without finishing: its pid is gone and its lock was left behind. Sent once per dead run and goal (the `run-died` event of [Event stream](#event-stream-mill-events)) |

**The document.** The `mill/hook@1` document of an `on_event` run has the fields above that apply
to a task (`goal_id`, `task_id`, `title`, and so on) plus:

| field | meaning |
|---|---|
| `status` | the task's status when the event was recorded (for example `blocked`, or `ci-red` for a published task whose CI failed, see [CI task statuses](#task-status-from-ci)) |
| `reason` | why: the blocked or failed reason; empty when there is none |
| `item` | for `needs_you` only: `{"kind", "text", "command", "key", "pr_url"}`: the kind of Needs-you item, its one-line text, the command that resolves it, its stable key and the pull request URL when it has one |

For an item that belongs to a goal rather than a task (for example a plan to approve), `task_id`
is empty and `goal_id` is set.

For `run_died` the document has `goal_id` set and `task_id` empty. Its `reason` is `the run (pid
<pid>) stopped at <YYYY-MM-DD HH:MM UTC>`, followed on the next lines by the last lines of the run's
log (`log_tail`); the `status` is empty.

**Delivery.** Mill keeps a cursor per repository: the last event it delivered. Delivery runs once
at the end of every state-changing command, after each `mill keep` pass, and after a
keeper pass of `mill run`'s loop, once every `watch_interval` (one minute). While the run's tasks
are working, the merge checks' keeper passes deliver nothing: the events wait until the tasks end.
The hook does not poll and is not a daemon: it is started once per new event, in event
order. Read-only commands (`mill doctor`, `needs`, `events`, `stats`, `task show` and the other
`show` and `list` forms) deliver nothing. A failing hook is recorded and reported on stderr with the command that
re-runs it; it does not stop delivery of the later events.

**At-least-once.** The cursor moves after the hook returns. If mill is killed between the hook's
exit and the cursor update, the same event is delivered again on the next run. A script must be
idempotent: a repeated line or message is harmless, a repeated charge is not.

**No replay.** Setting `on_event` later does not replay history. While `on_event` is unset mill clears its delivery state, and the first delivery after you set it
starts after the events and Needs-you items already recorded; only later ones reach the hook.

**Re-running.** `mill hook run <id> --event <event>` runs `on_event` once with a fresh document and
the task's current status and reason, whatever the task's status, and records the run. It fails
with `hook on_event is not configured; set on_event in .mill/config.toml` when the key is unset. It
does not touch the cursor.

**Retrying a failed publish hook.** When a publish hook fails and opens no PR, the task shows as
`PR not opened: <reason>` in [Needs you](GUIDE.md#needs-you-mill-needs), with `mill hook run <task>` as its
command (key `H` in the dashboard). Each `mill keep` pass, and each keeper pass of `mill run`, runs such a
hook again once, for each published task whose latest publish hook failed, and prints
`retried publish hook for <task>: PR opened`, or `... still failing: <reason>` with the same
`mill hook run` advice. A retry that fails again does not fail the pass. A task that this pass
published or re-published is not retried, because its hook has just run.

**Retry backoff.** A hook that keeps failing the same way is retried less often: after the 2nd
failure in a row with the same reason the next retry waits 1m, after the 3rd 5m, and after the 4th
and each later one 15m, counted from the last failure. A retry that is not due yet does not run;
the pass prints `<task>: publish hook failed N times with the same error; next retry after
HH:MM:SS`. A success or a failure with a different reason starts the count again. Hook retries
never block landing: each pass checks for merges first, so a task whose PR was merged on the forge
is landed and its hook is not retried. `mill hook run <task>` runs the hook at once regardless.

**Checking hooks.** `mill doctor` checks `on_publish`, `on_update`, `status` and `on_event`. Each program must be on
`PATH` or an executable file (a relative path counts from the repository root). Then the command
runs once with `MILL_HOOK_CHECK=1` and no stdin, and must exit 0. A hook script should use that
variable to check its prerequisites and exit: the example scripts check that `curl`, `jq` and the
token are present, and that the forge API answers for this repository. Doctor reports `skip` for a
hook that is not configured. A hook check that finds a warning, such as the status-permission probe
in the GitHub, Bitbucket and Forgejo setup below, reports `warn`.

**GitHub.** The example `hooks/github/pr.sh` opens or updates a draft pull request for each review
branch. It needs `curl` and `jq`. To set it up:

1. Create a fine-grained token: repository access **Only select repositories**, with only this
   repository selected, and permission **Pull requests: Read and write**. Metadata read is granted
   with it. For the `status` event (see [CI status](#ci-status)) add **Commit statuses: Read** and
   **Checks: Read** on a private repository. Without them the status event fails.
2. Copy `hooks/github/pr.sh` from the mill repository into your repository at
   `hooks/github/pr.sh`, and make it executable.
3. In `.mill/config.toml`:

   ```toml
   on_publish = "hooks/github/pr.sh"
   on_update  = "hooks/github/pr.sh"
   status     = "hooks/github/pr.sh"   # optional: reports CI, see CI status
   hook_env   = ["GITHUB_TOKEN"]
   ```

4. Export the token in the shell that runs mill: `export GITHUB_TOKEN=<token>`.

New pull requests are opened as drafts. To open them ready for review instead, set
`MILL_GITHUB_DRAFT=0` for the hook command, for example
`on_publish = "MILL_GITHUB_DRAFT=0 hooks/github/pr.sh"` (and the same for `on_update`). Existing
pull requests are not changed.

On `update` with no open pull request for the review branch, the script looks up the newest one in
any state. When it was merged into `repo_base_branch` (or `base_branch` when that is absent), it
creates no new pull request, prints a message and exits 0: the branch was re-pushed while the
operator merged it, and mill records the hook as successful and keeps the recorded PR URL. When it
was merged into another branch, was closed unmerged, or there is none, it opens a new one. On
`publish` the lookup does not happen. A failed lookup fails the hook.

`mill doctor` runs the script in check mode, which includes a write-access check: the script asks
GitHub to create a pull request from a branch that does not exist. GitHub answers 422 only when
the token may create pull requests, so nothing is created. Any other answer fails the check: 403
or 404 names the missing permission (Pull requests: Read and write), and other answers fail with
the HTTP status. The `status` event is checked for commit status read access too. `mill doctor` also
probes the token's status permission, without creating a status, and shows `warn` when the probe
is refused.

The `mill/merge-order` status needs **Commit statuses: Read and write**. When GitHub refuses it,
the hook prints a warning that names that permission, the PR is still recorded, and the hook exits
0.

For GitHub Enterprise, set `MILL_GITHUB_API` (for example `https://ghe.example.com/api/v3`) in
your shell and add it to `hook_env`: `hook_env = ["GITHUB_TOKEN", "MILL_GITHUB_API"]`. The
default is `https://api.github.com`.

**Bitbucket.** The example `hooks/bitbucket/pr.sh` opens or updates a draft pull request for
each review branch on Bitbucket Cloud. It needs `curl` and `jq`.

1. Create a repository access token (or a workspace access token) with **Repositories: Read**
   and **Pull requests: Read and write**. The script sends it as a Bearer token. Alternatively,
   use basic auth with an Atlassian account email as `BITBUCKET_USER` and an API token as
   `BITBUCKET_TOKEN`; the script uses basic auth whenever `BITBUCKET_USER` is set. For the
   `status` event (see [CI status](#ci-status)) also grant **Pipelines: Read**.
2. Copy `hooks/bitbucket/pr.sh` from the mill repository into your repository at
   `hooks/bitbucket/pr.sh`, and make it executable.
3. In `.mill/config.toml`, for a Bearer token:

   ```toml
   on_publish = "hooks/bitbucket/pr.sh"
   on_update  = "hooks/bitbucket/pr.sh"
   status     = "hooks/bitbucket/pr.sh"   # optional: reports CI, see CI status
   hook_env   = ["BITBUCKET_TOKEN"]
   ```

   For basic auth, use `hook_env = ["BITBUCKET_USER", "BITBUCKET_TOKEN"]`.
4. Export the variables in the shell that runs mill.

New pull requests are opened as drafts. To open them ready for review instead, set
`MILL_BITBUCKET_DRAFT=0` for the hook command, for example
`on_publish = "MILL_BITBUCKET_DRAFT=0 hooks/bitbucket/pr.sh"` (and the same for `on_update`).

On `update` with no open pull request, the Bitbucket script behaves as the GitHub one does: when the
newest pull request was merged into `repo_base_branch` (or `base_branch`), it creates none, prints
a message and exits 0; otherwise it creates a new one.

`mill doctor` runs the script in check mode, which includes a write-access check: the script
asks Bitbucket to create an empty pull request, which Bitbucket rejects with 400 (missing fields) only when
the token may create pull requests, so nothing is created. 401 or 403 fails the check and names
the permission to add.

`mill doctor` also probes the token's status permission, without creating a build status, and shows
`warn` when the probe is refused.

When Bitbucket refuses the `mill/merge-order` build status, the hook prints a warning that names
**Repositories: Write**. When it refuses a PR task (the `Merge #1 (g1/a) first` items), the warning
names **Pull requests: Write** instead. In both cases the PR is still recorded and the hook exits 0.

To point at another API base, set `MILL_BITBUCKET_API` in your shell and add it to `hook_env`
as for GitHub. The default is `https://api.bitbucket.org/2.0`.

**Forgejo (and Gitea).** The example `hooks/forgejo/pr.sh` opens or updates a pull request for each
review branch on a self-hosted Forgejo (or Gitea) server. It needs `curl` and `jq`, and talks to the
server's `/api/v1`.

1. Create an access token for the account that owns the pull requests, with the **repository**
   scope: `read:repository` to read (the status, pr-state, pr-list and pr-comments queries) and
   `write:repository` to open and update pull requests and to post the `mill/merge-order` status.
   Add `read:user` (the **user** scope) for the `pr-comments` query, which asks `GET /user` whose
   token it is. Add the **issue** scopes too: `read:issue` for the `pr-comments` query (a PR's conversation
   comments are issue comments) and `write:issue` when the token is also to write them. The script
   sends it as `Authorization: token ...`.
2. Copy `hooks/forgejo/pr.sh` from the mill repository into your repository at
   `hooks/forgejo/pr.sh`, and make it executable: `chmod +x hooks/forgejo/pr.sh`.
3. In `.mill/config.toml`, with absolute paths to the script:

   ```toml
   on_publish = "/home/me/app/hooks/forgejo/pr.sh"
   on_update  = "/home/me/app/hooks/forgejo/pr.sh"
   status     = "/home/me/app/hooks/forgejo/pr.sh"   # optional: reports CI, see CI status
   hook_env   = ["FORGEJO_TOKEN"]
   ```

   Replace `/home/me/app` with the absolute path of your repository.
4. Export the token in the shell that runs mill: `export FORGEJO_TOKEN=<token>`.

The API base is derived from the URL of the remote that mill reads (`origin` unless `MILL_REMOTE`
names another). The owner and repository always come from that URL; the host and scheme give the
base:

- `https://host/owner/repo` (with or without `.git`) gives `https://host/api/v1`. A port in the URL
  stays: `https://host:3000/owner/repo` gives `https://host:3000/api/v1`.
- `git@host:owner/repo.git` gives `https://host/api/v1`.
- `ssh://git@host:222/owner/repo.git` gives `https://host/api/v1`. The SSH port is dropped, because the
  API is served over HTTPS on its own port.

When the derived base is wrong (for example the web and API are served on different hosts), set
`MILL_FORGEJO_API` in your shell and add it to `hook_env`:
`hook_env = ["FORGEJO_TOKEN", "MILL_FORGEJO_API"]`, with the full base such as
`https://forge.example.com/api/v1`.

New pull requests are opened as drafts. Forgejo has no draft flag in its API: a draft is a pull
request whose title starts with `WIP: `. The hook adds that prefix when it opens a PR and keeps it on
update for as long as the PR still has it. To open new PRs ready for review instead, set
`MILL_FORGEJO_DRAFT=0` for the hook command, for example
`on_publish = "MILL_FORGEJO_DRAFT=0 /home/me/app/hooks/forgejo/pr.sh"` (and the same for `on_update`).
Existing pull requests are not changed. The `ready` event removes the `WIP: ` prefix from the title of
the PR, which marks it ready for review; a PR without the prefix is left alone.

On `update` with no open pull request for the review branch, the script looks up the newest one in
any state, as the GitHub hook does: when it was merged into `repo_base_branch` (or `base_branch`
when that is absent), it creates no new pull request, prints a message and exits 0. When it was
merged into another branch, was closed unmerged, or there is none, it opens a new one.

`mill doctor` runs the script in check mode: it needs `curl`, `jq` and `FORGEJO_TOKEN`, and reads
`/repos/{owner}/{repo}` and `GET /user` (the `read:user` scope `pr-comments` needs; a 401 or 403
there fails the check and names it). A token without the read scope, or one that cannot see the repository, fails
the check and names the scope to add (`read:repository`, with `write:repository` to open pull
requests). With the `status` event configured, the check also probes whether the token can write
commit statuses, on the all-zero SHA, so nothing is created: a refusal only warns.

The `mill/merge-order` status is a commit status on the PR's head commit. When the PR has
dependencies (`merge_first`), it is `pending` with the description `waits for #N` while the PR targets
a dependency's review branch, and `success` once it targets the base branch. Its context is
`mill/merge-order`, so the PR can be made to wait for it with a required status check. The `stale`
event sets it to `failure` (`stale base: wait for mill to re-publish`) until the update hook
re-publishes the task. When Forgejo refuses the status (HTTP 403 or 404), the hook prints
`forgejo hook: warning: ...` naming the `write:repository` scope, the PR is still published, and the
hook exits 0.

**CI status on Forgejo.** The `status` event reads the combined commit status of the head commit
(every page of it). Forgejo's API has no check-run list, so each context of the combined status is one
check. The statuses mill posts itself (context `mill/...`) are left out, as on the other forges, so a
head with only those reports `none`. A `failure` or `error` context is a failed check, `pending` is
pending, and any other state is success. The PR's URL, draft flag and mergeable state come from the
open PR of the review branch.

Forgejo's API serves no Actions job log, so a failing check is reported without its `log`, and the
hook prints `forgejo hook: warning: the Forgejo API serves no job log for check <name>` on stderr. The
`summary` of the check is still reported, and a red CI still goes to the implementer with its job URL.

**Re-running failed CI on Forgejo.** The `rerun` event lists the Actions runs of the head SHA and asks
the server to re-run each one through the Actions rerun endpoint
(`POST /repos/{owner}/{repo}/actions/runs/{run}/rerun`). The token needs the same repository scope
as above, and Actions must be enabled on the repository. A server whose Actions run listing answers
HTTP 404 or 405 (one without the Actions rerun endpoint) fails the event with
`re-running CI is not supported by this server`; the failure is printed as a re-run failure and
tried again in the next pass, as for any failed `rerun`. When the head has no Actions run, that is
an error too.

**Delete the branch when a PR merges.** Turn on the forge's setting that deletes a pull request's
source branch on merge, so that open child PRs are retargeted:

- GitHub: in the repository settings, under Pull Requests, enable **Automatically delete head
  branches**.
- Bitbucket: enable **Delete source branch after merging** for the repository.

**Merge a stack bottom-up, after all its PRs exist.** A PR cannot be opened against a parent
branch that is already gone. If you merge and delete a parent's branch before its child's PR
exists, the hook cannot open that child's PR. So first let every PR of the stack exist (run
`mill review approve --goal` or keep `mill run` going), then merge from the bottom of the stack up.

**Refresh a child PR after its parent merges.** When you merge a parent PR, GitHub retargets its
open child PR to the base branch. A merge clicked while that switch is still running fails with
`Validation failed`. Refresh the child PR page, check that its base is now the base branch, and
then merge it.

**Bitbucket does not retarget a stacked PR.** When a parent PR is merged, Bitbucket leaves its
child PR aimed at the parent's review branch (GitHub retargets it). Merge one PR at a time, bottom
of the stack first, and run `mill sync` in between: it lands the merged task, restacks and
re-publishes the child onto the base branch (and, with `publish = "auto"`, publishes children that
waited), and the hook retargets the child's PR. Merge the next PR only after that.

**Merge a child only after its PR targets the base branch.** A child PR is opened against its
parent's review branch. Merge it only once its PR targets the base branch. Mill retargets the
child on the next `mill sync` or `mill keep`, so wait for that retarget before you merge the child.

**Run and keep contract: the keeper pass of each merge check.** `mill run` is one loop. Every
merge check of its timer (every `merge_check_interval`, from the run's start to its end) lands the
merged reviews and then runs a full keeper pass, the pass of `mill keep`, over every goal of the
repository with unlanded verified or published work. The pass restacks and publishes the tasks a
landing unblocked (verified approved tasks queued behind a landed parent, published tasks whose
parent landed). It also runs the resolver and the gate fixer, sends red CI back to the implementer
(`ci_fix`), and does hook retries and CI polls. A
verified task refused by auto-publish only because it is still based on a landed parent is moved
onto the base and published in the same pass. Task starts are limited to the run's goals (its goal
and goals joined to it, or every approved goal for `mill run` without a goal); the keeper pass is
not. `mill keep` runs the same pass once and starts no task; `mill keep --watch` is removed (exit 2). With `--no-watch` or
`watch_after_run = false` the run does no merge checks and no keeper passes, and exits when its own
work is done. Limits:

- A task the scheduler is working on, or another live process claims, is skipped and reported once.
- The keeper pass shares the run's `max_parallel` agent slots with the tasks; its gates take
  `max_parallel_gates` slots. A pass that finds no free agent slot leaves the task as it was and
  lists it as skipped with the reason `no agent slot free (max_parallel); tried again at the next
  pass`; the next pass tries again.

Output lines (stdout), besides the `<task>: merged on the forge; landed` of the check itself and
the lines of the keeper pass:

- `<task>: busy (<what it does>); left unchanged`: the task was skipped; the next pass looks at it
  again.
- `<task>: skipped: no agent slot free (max_parallel); tried again at the next pass`: a fixer or
  resolver found no free agent slot. When the restack after a landing needs the resolver, the reason
  is `no agent slot is free (max_parallel) to resolve the restack conflict; it is moved at the next
  check`.
- `merge check failed: <reason>; checking again in <interval>`: the check could not fetch or land
  merges; the run goes on and the next check tries again.
- `keeper pass after merge check failed: <reason>; checking again in <interval>`: the keeper pass
  of the check failed (this replaces the earlier `restack after merge check failed` line); the run
  goes on and the next check tries again.

A line the previous pass printed is not printed again.

<a id="the-forge-parent-check-on-publish"></a>
**The forge parent check on publish.** With a status hook that answers
[`pr-state`](#forge-queries-pr-state-and-pr-list), a publish by `mill run` (auto-publish) or by a
`mill keep` pass (including the passes of `mill run`) of a task stacked on `review/<parent>`
first asks the forge for the state of the parent's PR:

- Merged: mill lands the parent the way `mill sync` does (it fetches the remote and lands the
  parent under its claim) and publishes the child into the base branch instead, reporting
  `retargeted to <base>: review/<parent> was merged`. A parent another live process claims is not
  landed, and the child is not published into it. When the forge says merged but the fetched base
  branch does not contain the parent, the publish fails and names `mill sync`.
- Open: the child is published into `review/<parent>` as before.
- When the publish into `review/<parent>` ran a hook that failed, and the forge reports the parent
  merged or closed, or its branch is gone from the remote, mill lands the parent and publishes the
  child again into the base branch in the same call, so the child's latest hook run is the one
  on the base branch.

A `pr-state` query that fails stops the publish: nothing is pushed; publish again once the hook
answers. Without a status hook the publish works as before.

**A child merged into a landed parent's review branch is blocked.** If you merged a child into
`review/<parent>` after the parent had already landed, its changes are not in the base branch.
Mill does not re-publish such a child. It blocks the child with the reason:

```
the review of <task> was merged into review/<parent>, which had already landed, so its changes are not in <base>; open a pull request from review/<parent> into <base>, merge it, then run `mill sync`
```

Re-publishing a child whose review branch was deleted also fails. Mill reports that the remote
branch was deleted (probably because its review was merged) and does not re-publish the child.

**Recover a blocked child.** Open a pull request from `review/<parent>` into the base branch, and
merge it. Then run `mill sync`. Mill marks the child landed, and its dependents proceed.

## Optional admin guards

The merge-first items and the `mill/merge-order` status only inform. The forge still lets anyone
merge a stacked PR before its parent unless a rule stops it. mill works without these rules. They
are for teams whose admins can set them, and they need no change in mill:

- **GitHub: required status check.** In a branch protection rule (or ruleset) for `review/**`, the
  branches stacked PRs target, require the status check `mill/merge-order`. A PR whose parent is
  still open stays pending, so it cannot be merged. Do not require the check on `main`: mill posts
  it only on PRs that have merge-first items, so an unstacked PR into `main` would wait for a status
  that never comes.
- **Bitbucket Premium: required builds.** In the branch restrictions for `review/**`, require the
  build `mill/merge-order` to pass. Same caveat: it covers only the stacked PRs.
- **Bitbucket, any plan: branch permission.** Add a branch permission on `review/**` that allows no
  one to merge via pull request. No PR can then merge into a parent's review branch, so a stacked PR
  merges only after the parent has landed and it targets `main`. This blocks wrong-order merges on
  every plan.

The status turns to success only after mill's update hook runs for the PR, which happens on
`mill sync` or `mill keep` once the parent has landed. So after a parent merges, run `mill sync`
before merging its child.

**The stale base failure.** A child whose parent has landed, and that is still published onto the
parent's review branch, is stale. The keeper sends it the `stale` event (see [CI status](#ci-status)),
and the hook sets its `mill/merge-order` status to failure at the published head, described as
`stale base: wait for mill to re-publish`. The status is failure until the update hook re-publishes the
child onto the base branch, which sets it to success. Until then the PR fails the status check, so a
required `mill/merge-order` check (see above) stops its merge.

## CI status

A status hook reads the review status (CI checks) of each published task from your forge. It is
optional: with no `status` set, mill queries nothing and the CI column shows `-`.

```toml
status          = "hooks/github/pr.sh"   # shell command, run with "sh -c" from the repository root; empty = no status hook
status_interval = "2m"                   # how often the status hook runs for a published task; default 2m, must be above 0
ci_fix          = false                  # act on failing checks the status hook reports; default false
```

**The status hook.** It gets the `mill/hook@1` document on stdin with the event `status`
(`MILL_HOOK_EVENT=status`), and must print one `mill/status@1` JSON object on stdout:

```json
{"schema": "mill/status@1", "state": "failure", "url": "https://example.test/pr/1",
 "checks": [{"name": "test", "state": "failure", "url": "https://example.test/ci/9", "summary": "3 tests failed"}]}
```

- `schema` must be `mill/status@1`.
- `state` is the state of the review: `success`, `failure`, `pending` or `none`. Each check has the
  same states.
- `url` is optional: a link to the review.
- `draft` is optional: `true` when the forge shows the review as a draft, `false` when it does not.
  A document without it leaves the draft flag unknown.
- `mergeable` is optional: whether the forge can merge the review, one of `mergeable`, `conflicting`
  or `unknown`. Any other value makes the document invalid (the error names `mergeable`, the value
  and the allowed values). A document without it counts as `unknown`. An older hook that leaves out
  `draft` and `mergeable` keeps its merges out of Needs you, because mill cannot tell they are safe.
- `checks` lists the review's checks (such as CI jobs). Each has a `name` (required), a `state`
  (required), and optional `url`, `summary` and `log`. A `summary` longer than 2 KB (2048 bytes) is cut
  at a character boundary. The bundled GitHub, Bitbucket and Forgejo hooks leave out the statuses mill posts
  itself (`mill/merge-order`): they say nothing about CI, and right after a push they are the only
  ones, so counting them would report `success` before CI has started. A head with only mill's
  statuses has the state `none`.
- `cancelled` is optional on a check, with two allowed values: `no-runner`, meaning the check's CI job was
  cancelled before any runner picked it up, and `run`, meaning a CI workflow run of the head was cancelled
  and can be re-run. Any other non-empty value makes the document invalid (the error names the check and
  the allowed values). A check with `cancelled` must have the state `pending`, as `no-runner` does; with
  any other state the document is invalid (the error names the check and `pending`). A document without
  the field parses as before.
- `log` is optional: the failing log lines of the check, at most 4096 bytes. From a longer `log` mill
  keeps only the last 4096 bytes, cut on a line boundary. The bundled GitHub and Bitbucket hooks fill
  it, so the implementer that a red CI sends the task back to (`ci_fix`) is given the lines that
  failed, not only the job URL. For each failing test they keep its whole block: with gotestsum
  its `=== FAIL: <pkg> <Test>` block, up to the next `=== ` line or summary line; with plain
  `go test -v` the lines from the test's first `<file>_test.go:N:` line (after `=== RUN <Test>`)
  through its `--- FAIL: <Test>` line. Other failures that name no test block (a line that
  contains `--- FAIL`, `panic:`, `FAIL` followed by a tab, or `##[error]`) keep the 15 lines before
  it and the 5 after. Parts are joined in log order, overlapping parts are merged, and a line `...`
  stands where lines are left out. The hooks cut the result to 4096 bytes themselves, on a line
  boundary. When the blocks do not all fit, each block keeps its start (the `_test.go:N:` line and
  the want/got after it) before any later lines of any block, and later blocks are cut before
  earlier ones. The naming line of every failing test (`--- FAIL: <Test>` or `=== FAIL: <pkg> <Test>`)
  is always kept within the 4096 bytes, even when the rest of its block is cut; `...` stands where
  lines of a block were dropped. The bundled GitHub hook removes ANSI colour escapes (SGR) from the
  log before it selects lines. When no line matches, they send the last 60 lines of the log, cut to
  the last 4096 bytes.

**Which runs count.** The bundled GitHub hook counts only the newest run of each check name: the
run with the latest `started_at`, then the highest id, then the last in the list. A run that failed
and was re-run therefore no longer reports `failure`. A run that was cancelled (for example superseded
by a newer push) is `pending`, not `failure`: it says nothing about the code, so it never sends a task
back to the implementer, and when it is the newest run the check stays pending until a run finishes.
On the base-status event and on CI probe branches, a cancelled run that the hook can show was replaced
is dropped instead, as described next. On a PR's `status` event it is not dropped (see **Cancelled
workflow runs of a PR** above).

On the base-status event and on CI probe branches, a cancelled run is dropped from `checks` and from the
overall `state` (so it does not keep the branch pending) when its check suite belongs to a workflow run
that a newer run of the same workflow has superseded for `head_sha` (the newer run is ordered by
`created_at`, then id), or when completed runs named `<name> (...)` exist for its name (a matrix job
cancelled before it expanded, whose legs ran instead). These rules apply only to a cancelled run without
a `no-runner` or `run` mark. No-runner cancels are unchanged: they are still reported as `pending` with
`cancelled: "no-runner"`, as below, even when one of the rules above also matches.

A cancelled check whose job never got a runner is the exception that carries a field. When the newest
run of a check is cancelled, the hook reads that run's annotations (`GET .../check-runs/<id>/annotations`).
An annotation that says `not acquired by Runner` (GitHub's hosted runners, for example when macOS capacity
is short) gives the check `"cancelled": "no-runner"`, and the check stays `pending`. Every other cancelled
run has no `cancelled` field. The keeper reads that field and re-runs the CI of the head (see
[The rerun event](#the-ready-and-stale-events) and the `ci-rerun` event below).

**Cancelled workflow runs of a PR.** On a PR's `status` event the bundled GitHub hook does not drop a
cancelled workflow run. It reports each cancelled workflow run of the head as one `pending` check named by
the workflow path (for example `.github/workflows/check.yml`). The check gets `"cancelled": "run"` only
when every workflow run of the head is completed: then the cancelled run can be re-run, and the keeper
re-runs it (see [The rerun event](#the-ready-and-stale-events)). While another run of the head is still
running, the check stays `pending` without the mark. A PR's cancelled run is therefore never dropped from
`checks` or from the overall `state`, so the PR stays a draft until every check has passed.

**When a CI status is recorded.** mill stores a new `ci-status` record when the head, the overall
`state`, `mergeable`, `draft`, or the checks change. A check changes when the set of check names
changes, when any check's `state` changes, or when any check's `cancelled` mark changes. A change of
only a `url`, a `summary` or a `log` is not recorded. Because a change of the `cancelled` mark is
recorded, a no-runner cancellation is seen even while the overall state stays `pending`.

mill reads the last JSON object that starts a line on stdout. Invalid output is a failed run: a
hook that exits non-zero, times out, prints no such object, or has a wrong `schema`, a state
other than the four above, or a check without a name, is reported on stderr like any failed hook,
and no CI status is recorded for that run. The last recorded status stays in place.

**A workflow run without jobs.** A workflow file that GitHub cannot load (invalid YAML or a workflow
syntax error) gives a run that fails with no job. The bundled GitHub hook reports a completed run of the
head that failed (or `startup_failure`) with an empty jobs list as a failed check named after the
workflow file, for example `.github/workflows/check.yml`. Its `url` is the run's page, and its `summary`
is `the workflow run failed without any job: <path> likely has a workflow file issue (invalid YAML or
workflow syntax); run actionlint on it`. The review's state is then `failure`, so a broken workflow file
shows as failed CI and not as pending CI. A run that failed with jobs is reported through those jobs, as
before. The workflow lint of `make check` catches such a file before it is pushed, when the change touches
`.github/workflows/` (the gate skips the lint for any other change; see
[the workflow lint](GUIDE.md#build-and-test)). CI runs `make ci`, which always lints.

**When mill queries it.** Mill queries the status hook for published tasks in two places, and
both run after the pass has published, so a task that was just published or re-published is
queried at its new head:

- at the end of `mill sync`;
- at the end of each `mill keep` pass and each keeper pass of `mill run`.

A task is queried when nothing is recorded for its published head, the latest record is for an
older head, its state is not final (`pending` or `none`), or the last query is at least
`status_interval` old. `success` and `failure` are final; a final state is not queried again until
the interval has passed. Due tasks are queried one at a time, in publish order (the order in
which they were first published), so the CI lines and `CI:` entries from one query round follow
that order. `mill hook run <task> --event status` runs the hook once, on demand. A task whose
query or recording fails does not end the round: the next tasks are queried, and the pass prints
one `CI status query: <error>` line per failed task on stderr and goes on. A cancelled run ends the
round at once.

<a id="the-ready-and-stale-events"></a>
**The ready and stale events.** The keeper sends the status hook two more events, with the
`mill/hook@1` document on stdin and `MILL_HOOK_EVENT` set to the event. Only the exit status counts:
mill reads no output from them. Neither is sent without a `status` hook.

- `ready`: sent for a published task whose dependencies have all landed (so its PR targets the base
  branch), whose published head is its current head, whose CI status is `ci-green` at that head, and
  that has no `marked-ready` event for that head yet, and that a combined check does not hold (see
  `combined-checked` below). The hook marks the task's PR ready for review;
  the bundled GitHub, Bitbucket and Forgejo hooks mark a draft and leave a PR that is already ready alone. On
  success mill records a `marked-ready` event for the head and does not send `ready` for it again.
  On failure mill prints `<task>: the PR was not marked ready for review: <reason>; it is sent again
  in the next pass`, and the next pass tries again.
  **The draft rule for Needs you:** the forge's draft flag of a PR is overridden by a `marked-ready`
  event for its published head that is recorded after the PR's latest CI status record. Needs you then
  reads the PR as not a draft, so no `waiting: still a draft` item is listed for it, even while the
  forge's last report says draft. The rule holds for that head only; a later forge report of a draft,
  recorded after the mark, takes precedence again.
- `stale`: sent for a published task that is still published onto the review branch of a dependency
  that has landed, with no publish or update since. The hook sets the PR's `mill/merge-order` status at
  the published head to failure, so the PR cannot pass the status check until it is re-published. The
  bundled hooks post `failure` with the description `stale base: wait for mill to re-publish`. The
  update hook that runs when the task is re-published sets the status back to success. On success mill
  prints `<task>: its base landed; merge-order status set to failure at <sha> until it is re-published`;
  on failure `<task>: the stale merge-order status was not set: <reason>; it is sent again in the next pass`.

**The rerun event.** The keeper sends the status hook `rerun` to re-run the failed CI of a published
head. `MILL_HOOK_EVENT` is `rerun`, and the stdin is a `mill/hook@1` document whose `event` is `rerun`,
with `head_sha` (the published head) and `review_branch` set. The keeper sends it only for a failed
head whose failing tests the logs name and that the change does not reach (or reaches only through known
flaky tests), or for a head with a `ci-fix-nothing` event, and only once per head (see **Re-running failed
CI** in the GUIDE's keeper notes). It also sends it for a published head with a check that is `pending`
with `cancelled: "no-runner"` (the job was cancelled before any runner picked it up). That re-run is
not a CI failure: no fixer starts and the task is not sent back. It is sent at most three times per
published head (`ci-rerun` with reason `no-runner`, below); after the third, the keeper logs once per
head that the jobs got no runner again and does not re-run them. It also sends it for a published head
with a check that is `pending` with `cancelled: "run"` (a cancelled CI workflow run that can be re-run).
The keeper sends that re-run once per published head, and only when no other check of the head is
`pending` without the mark. It records a `ci-rerun` event with the reason `cancelled`. A second
cancellation at the same head is only logged. This re-run is not a CI failure: no fixer starts and the
task is not sent back, and it does not count as a flaky re-run. Only the exit
status counts; mill reads no output. Exit 0 is success: mill records a `ci-rerun` event (see
[Event stream](#event-stream-mill-events)). A non-zero exit or a timeout is a
failure, printed as `<task>: the failed CI of <sha> was not re-run: <reason>; it is tried again in the next pass`,
and nothing is recorded. Without a `status` hook no re-run is attempted, and the failure is sent back
as before.

The bundled GitHub hook (`hooks/github/pr.sh`) answers `rerun` by listing the workflow runs of
`head_sha` and asking GitHub to re-run each one: a cancelled run is re-run whole (`POST .../actions/runs/<run>/rerun`),
so that a job cancelled before it got a runner (the `no-runner` check above) or a cancelled run (the `run`
mark) is started again, and a failed run has its failed jobs re-run (`POST .../actions/runs/<run>/rerun-failed-jobs`). **Permission:** its token needs **Actions: Read and
write** on the repository, in addition to the pull requests and commit statuses permissions; list it
in `hook_env`. A 403 fails with `re-running CI failed: give the token Actions: Read and write on <repo>`,
and without that permission every pass retries and fails the same way. Having neither a failed nor a cancelled run of `head_sha` is
an error.

**The rerun event for the base branch.** `rerun` is also sent to re-run the failed CI of the base
branch's head. The document then has the fields of [the base-status event](#the-base-status-event) with
`event` `rerun`: `head_sha` is the base head, `base_branch` and `repo_base_branch` are the configured
`base_branch`, `remote` and `remote_url` are set, and `review_branch`, `goal_id` and `task_id` are empty.
A hook that finds the CI runs by `head_sha`, as the bundled GitHub hook does, needs no change.

- **When it is sent:** at the first reading of a base head that is red and has no pending check. A head is
  re-run at most once after a successful request; a new base head starts over. Without a `status` hook it
  is not sent.
- **Exit status:** as above, only the exit status counts. Exit 0 records a `base-rerun` event with the failing
  checks and their URLs. A failure records nothing, is printed once per head as `base branch <branch> at
  <sha>: the failed CI was not re-run: <reason>; it is tried again in the next pass`, and is tried again at
  the next reading.
- **When the re-run has finished:** the `url` of a failing check in the `base-status` answer tells. A re-run
  check must have a new URL (on GitHub the new job has one). While every failing check has a URL that the
  `base-rerun` event recorded, or none, the reading may still be the first failure and mill waits. Once no
  check is pending and a failing check has a URL that is not among the recorded ones, the re-run has failed.
  A hook that reports the same URL for every run of a check, or no `url`, never gets past this step.
- **What follows:** mill compares the tests (package and name) that the checks with a new URL name with those
  of the first run. For the tests in both it drafts one fix goal, or reuses the open goal that fixes them
  already; when none is in both it drafts nothing and prints why. Either way it records one
  `base-rerun-failed` event, and nothing more happens at that head. The `flaky-fix-drafted` and
  `flaky-fix-auto-approved` events of such a goal have an empty `for_task`, because no task is blocked.

<a id="the-base-status-event"></a>
**The base-status event.** The keeper's base watch (see [Base branch CI](GUIDE.md#keeping-branches-mergeable-mill-keep) in the GUIDE) asks the status hook for the CI of the remote base branch's head. Only the status hook answers it, so without a `status` hook the base is not watched. `MILL_HOOK_EVENT` is `base-status`, and the stdin is a `mill/hook@1` document with these fields:

| field | value |
|---|---|
| `event` | `base-status` |
| `head_sha` | the remote base branch's head, as the pass fetched it |
| `base_branch`, `repo_base_branch` | the configured `base_branch` |
| `remote`, `remote_url` | the git remote and its URL |
| `stack_position` | `1` |
| `goal_id`, `task_id`, `review_branch`, `title`, `description` | empty: the event belongs to no task |
| `merge_first`, `skipped_tests` | empty lists |

The hook prints one `mill/status@1` JSON object on stdout for `head_sha`:

- `state`: `success`, `failure`, `pending` or `none`. mill records `success` and `none` as green, `failure` as red and `pending` as pending. `none` means the head has no CI checks.
- `checks`: the CI checks of the head, with the same rules as the `status` event: the newest result per check name, the statuses mill posts itself (`mill/...`) left out, and a failing Actions job's `log` filled. Only the checks that gate a PR count toward the base state. The bundled GitHub hook leaves out the check runs of workflow runs triggered by `schedule` or `workflow_dispatch` (for example the nightly `flaky` workflow), so their failures do not make the base red or hold tasks. A check that the hook cannot match to a workflow run still counts.
- `url`: the workflow run of the first failing check, else of any check; `""` when there is no check. `draft` and `mergeable` are left out, because there is no pull request.

As for `status`, the exit status and the last JSON object on stdout are what count. A non-zero exit, a timeout, no such object, or a state other than the four above is a failed read.

**Which hooks implement it.** `hooks/github/pr.sh` answers `base-status`. The Forgejo hook (`hooks/forgejo/pr.sh`) and the Bitbucket hook (`hooks/bitbucket/pr.sh`) do not. To add it, a hook answers `base-status` the way it answers `status`, but for `head_sha` with no pull request lookup, and sets `url` to the run; the GitHub hook's base-status branch is the model. A hook that implements it reports only the required checks, the ones that gate a PR, so that the base state counts the same checks that a PR does.

**What mill does when a hook does not support it.** The read fails, and nothing is recorded. The Forgejo hook exits non-zero for an event it does not handle (`unknown event "base-status": this hook does not handle it`). The Bitbucket hook has no base-status answer, so it prints no status object. mill prints on stderr, once per head, `base CI of <branch> at <sha> not read: <reason>; the stored base CI state is unchanged, fix the status hook and the next pass reads it again`. It records no `base-red` event, holds no task and lists no Needs-you item, and it reads the base again at the next pass.

<a id="forge-queries-pr-state-and-pr-list"></a>
**Forge queries: `pr-state` and `pr-list`.** The status hook also answers two questions about pull
requests, with the event in `MILL_HOOK_EVENT` and a `mill/forge-query@1` document on stdin:
`schema`, `event`, `remote`, `remote_url`, `base_branch`, and `branch` (pr-state) or
`branch_pattern` (pr-list). As for `status`, mill reads the last JSON object that starts a line on
stdout; a non-zero exit or a wrong document is a failed query.

- `pr-state` asks for the newest PR, in any state, from `branch`. The hook prints one
  `mill/pr-state@1` object, `state` being `open`, `merged`, `closed` or `none` (no PR, number 0):

  ```json
  {"schema": "mill/pr-state@1", "number": 514, "state": "merged", "target": "main", "url": "https://github.com/acme/app/pull/514"}
  ```

  Mill asks it before publishing a stacked task (see
  [the forge parent check](#the-forge-parent-check-on-publish)).
- `pr-list` asks for the open PRs whose source branch matches `branch_pattern`, a glob such as
  `progress/*`. The hook prints one `mill/pr-list@1` object:

  ```json
  {"schema": "mill/pr-list@1", "prs": [{"number": 520, "branch": "progress/g66", "target": "main", "url": "https://github.com/acme/app/pull/520", "title": "Progress notes"}]}
  ```

  Mill asks it for each `needs_branches` pattern to list the notes PRs in
  [Needs you](GUIDE.md#needs-you-mill-needs).

The example hooks `hooks/github/pr.sh`, `hooks/bitbucket/pr.sh` and `hooks/forgejo/pr.sh` answer both.
On GitHub a PR is `merged` when `merged_at` is set, `closed` when it was closed unmerged, else `open`;
on Bitbucket `MERGED` is `merged`, `DECLINED` and `SUPERSEDED` are `closed`, and `OPEN` is `open`; on
Forgejo a PR is `merged` when it is closed and merged (its `merged` flag or `merged_at`), `closed` when
it was closed unmerged, else `open`. Their `pr-list` prints only open PRs whose source branch matches
the pattern (`progress/*` matches `progress/g66`, not `review/g1/a`). An API error makes any of them
exit non-zero with a `github hook: ...`, `bitbucket hook: ...` or `forgejo hook: ...` message on stderr.

<a id="forge-query-pr-comments"></a>
**Forge query: `pr-comments`.** The status hook also lists the comments on the pull request of a
published task. The event is `pr-comments` in `MILL_HOOK_EVENT`, and the stdin document is a
`mill/forge-query@1` object: `schema`, `event`, `remote`, `remote_url`, `base_branch`, `branch` (the
task's review branch) and `pr`, the PR number when mill knows it (left out otherwise). With a `pr`
the hook reads that PR; without one it reads the open PR of `branch`, and with no PR it prints an
empty list. The hook prints one `mill/pr-comments@1` object, its `comments` oldest first:

```json
{"schema": "mill/pr-comments@1", "comments": [{"id": "review-901", "author": "ada", "created_at": "2026-12-08T10:12:00Z", "url": "https://github.com/acme/app/pull/514#discussion_r901", "path": "internal/lex/lex.go", "line": 42, "body": "Handle the empty input here.", "confirmed": false}, {"id": "issue-902", "author": "ada", "created_at": "2026-12-08T10:20:00Z", "url": "https://github.com/acme/app/pull/514#issuecomment-902", "body": "Please add a test.", "confirmed": true}]}
```

Each comment has these fields:

- `id`: a non-empty string, unique within the PR. mill refuses a document with an empty or repeated
  id, and stores the comment under it.
- `author`, `created_at` (RFC 3339), `url` and `body`: the author's login or name, when the comment
  was made, a link to it, and its text. `body` must not be empty.
- `path` and `line`: only on a comment on a line of code (a review comment). Other comments leave
  both out.
- `confirmed`: `true` when the forge marks the comment confirmed, as described below. mill stores a
  comment confirmed on its first sight with origin `forge`.

Confirmation is the operator's marker on the forge, set by the account the hook's token belongs
to. A `/mill fix` comment is one whose body, with leading whitespace removed, starts with `/mill
fix` followed by whitespace or the end of the text. The markers are:

- **GitHub** (`hooks/github/pr.sh`): the token's user gives the comment a `+1` reaction; or, for a
  review comment, a reply by that user to it (`in_reply_to_id`) is a `/mill fix` comment; or, for a
  conversation comment, a later comment by that user is a `/mill fix` comment that links the
  comment's `html_url`, quotes its whole body, or whose first line is `/mill fix <id>` or
  `/mill fix issue-<id>`. The token's own `/mill fix` comments are not listed, and the other comments
  of the token's user are listed like any other.
- **Bitbucket** (`hooks/bitbucket/pr.sh`): a reply by the token's account whose text starts with
  `/mill fix` confirms the comment it replies to. Bitbucket has no `+1` marker, and a `/mill fix`
  reply by anyone else confirms nothing.
- **Forgejo** (`hooks/forgejo/pr.sh`): Forgejo reactions are not read, so a `+1` does not confirm. A
  review comment is confirmed by a later `/mill fix` review comment of the token's account on the same
  path and line (its thread), or by one whose `in_reply_to_id` names it. A conversation comment is
  confirmed by a later conversation comment of the token's account that is a `/mill fix` comment and
  either links the comment's URL, quotes its whole body, or whose first line is exactly `/mill fix <id>`
  or `/mill fix issue-<id>`. The token's own marker-only `/mill fix` comments are not listed; its other
  comments are listed like any other.

A hook that does not answer `pr-comments` exits 64, or exits 0 without printing a
`mill/pr-comments@1` object. mill then reports that the status hook does not support `pr-comments`,
and the query fails with that message. Any other failure (a non-zero exit, a timeout, a wrong
document) fails the query too, and names the event and the task's branch. Each query is a read: it
changes nothing on the forge, and mill keeps the comments it has seen. The workflow that uses them is
in [PR comments](GUIDE.md#pr-comments-mill-review-comments).

**The CI line.** When a query changes a task's CI state or published head, `mill sync` and
`mill keep` print one line for the change as it happens:

```text
<task>: CI <state> at <sha8>[: <failing check names>][ <url>]
g1/a: CI failure at 1a2b3c4d: test https://example.test/pr/1
```

`<sha8>` is the first 8 characters of the head. Failing check names are separated by commas, and
they and the URL are left out when there are none. With `--json`, `mill keep` prints these lines
on stderr and `mill sync` does not print them.

Without `--json`, the command's closing summary also has a `CI:` block with one line per change,
the task, its state and the head:

```text
CI:
  g1/a  failure at 1a2b3c4d
```

<a id="task-status-from-ci"></a>
**The task status.** A published task has one of three statuses, and all three count as published
(the task lands, restacks and is published again the same way in each):

| status | meaning |
|---|---|
| `published` | no final CI result has set the status since the task was last published |
| `ci-green` | the latest final CI result for the current published head is `success` |
| `ci-red` | the latest final CI result for the current published head is `failure` |

Recording a `success` or `failure` for the current published head sets the status and writes a
`task-status` event; the approval is kept. `pending`, `none` and a result for an older head do not
change the status. Publishing the task again sets it back to `published`. Each `mill keep` pass also
applies results recorded earlier for the published head, without running the status hook, and prints
`<task>: <status> (CI result recorded earlier)` for each task it changes.

**Where it shows.** `mill review` has a CI column: the state of the latest record when it is for
the published head, `-` when nothing is recorded, and `stale (<sha8>)` when it is for an older
head (the branch was published again and the forge has not reported on the new head yet).
`mill review show g1/a` and `mill task show g1/a` print a `CI:` block with the state, the head,
the URL, and the failing checks with their URLs. It is omitted when nothing is recorded. The
`--json` output carries the same fields under `ci`.

**Fixing CI failures (`ci_fix`).** With `ci_fix = true`, each `mill keep` pass looks for published
tasks whose latest status is `failure` at their current published head that no earlier pass has
acted on. For each one, mill sends the task back to its implementer: the task goes back to
`pending`, its approval is cleared, and the failing checks become findings with the source `ci`
for the implementer's next implement attempt on the task's branch. When that attempt's result is
verified (the gate and the verifier pass), mill publishes it again, which runs `on_update`, and the
next query checks the new head. Each failure is sent back once: the `ci-fix-started` event that
records it is written in the same transaction as the send-back.

Before it sends the task back, mill checks whether the failure can be the task's own. The
implementer is told the commit CI tested (the published SHA), so a failure it cannot reproduce at its
head is not taken as nothing to fix. Two cases do not send it back:

- **Stale base.** When the failing run's base is behind the task's restack target (the remote base
  tip when its dependencies have landed or it has none, otherwise its parent's head), the failure may
  come from the old base. mill restacks the task and re-publishes it, logs `<task>: CI failed at
  <sha> on a stale base; restacking onto <tip> and waiting for the new CI result`, and records a
  `ci-stale-base` event. The task stays published and waits for CI on the new head. The fetch of the base that precedes
  the restack is retried 3 times with a short backoff; when the remote stays unreachable the pass
  reports `could not reach remote <remote> ...; the next pass retries`, and the CI failure is
  handled again by the next pass.
- **Tree differs.** When the tree of the commit CI tested differs from the tree a publish would build
  now from the gated head (the published commit was built on a parent that lacked something, or the
  parent moved), mill re-publishes the task instead of sending it back, and records `ci-republished`.
  A publish refusal is reported by that re-publish; the send-back does not happen.

**The send-back.** Any other failure sends the task back to its implementer. The task's status
becomes `pending` with the reason `CI failed at <sha8>: <failing checks>` (for example
`CI failed at 1a2b3c4d: test`; `no failing check reported` when the hook names none), its approval
is cleared, and the failing checks are findings, one per check, with the source `ci`. The first
finding says which commit CI tested and that its tree is the one the gated head publishes now, so
the implementer knows a failure it cannot reproduce at its own head may still be the task's. The
log is `<task>: CI failed at <sha8> (<checks>); sent back to the implementer`, and the event
`ci-fix-started` records the send-back with the status-event sequence (`seq`) and commit (`sha`) it
acted on.

A CI fix may change files that another task of the goal owns when the CI failure needs it.

The implementer's attempt is an ordinary `run` attempt, so `max_attempts` (default 3) caps it. When
the implementer does not get the task verified, the task is blocked with the usual reason for that
outcome (its last verdict, the gate failure, or the attempts used up). Fix the cause, then unblock the
task as for any blocked task. `ci_fix` does nothing without a status hook.

`ci-fix-nothing` and `CI fixer found nothing to change` are from older versions, whose CI fixer ran in
the keeper and could commit nothing: such a task stayed published. Nothing writes them any more, and
`mill needs` still shows the note for a task whose latest CI result an older fixer left alone.

**Restack gate (`restack_gate`).** `restack_gate` in `.mill/config.toml` says what gates a published
task that `mill keep` restacked onto a moved base, and an approved verified task that it moved off a
landed parent. Only the keeper's own restack step defers to CI. Restacks done by sync still gate
locally, whatever the value: those of `mill sync` and of the sync that starts each `mill keep` pass.
With `local`, the children of a landed parent are such restacks; with `ci` the keeper moves them.

```toml
restack_gate = "local"   # "local" (default) or "ci"
```

- `"local"`: mill rebases the child, runs the gate on the new head and then re-publishes it.
- `"ci"` with a status hook (`status` set): the keeper re-publishes the restacked child without a
  local gate run, and records a `gate-deferred-to-ci` event for it. This covers a published child
  and an approved verified child moved off its landed parent; the verified one is published at
  once. The review's CI checks the new head: the CI status is the check, and a failure there sends
  the task back to its implementer with `ci_fix` (see above).
  A gate that already passed on the same tree is still reused, so no gate runs. Restacks that
  needed the resolver agent still gate locally, whatever the value. So does a verified child whose
  move replayed a recorded resolution (rerere): it is gated first. A published child whose move
  replayed rerere is still deferred to CI.
- `"ci"` without a status hook: mill falls back to `"local"` and gates restacked tasks itself.
  `mill doctor` warns about this: `restack_gate = "ci" but no status hook is configured`. Set
  `status` (see CI status above), or set `restack_gate = "local"` to silence the warning.

Any other value is a configuration error and is refused when the config is read.

## Published commit and landing

A published branch (`review/<task>`) is one squashed commit. Its message holds a description
(title, spec, acceptance) and these lines at the end:

| Line | Meaning |
|---|---|
| `Mill-Task: <id>` | the task that produced the commit |
| `Mill-Goal: <id>` | the goal of that task |
| `Mill-Repo: <8 hex>` | the id of this repository's mill database, created at `mill init` (or at the first publish of an older database) and stored in it. Task ids such as `g1/a` restart in every new database, so the id tells commits of this database from those of another clone, developer or machine. `mill doctor` shows it as `repository id: <id>` and `mill doctor --json` as `repo_id` (`""` until one exists) |
| `Mill-Base: <sha>` | only for a stacked task: the parent's published commit |

The description above the trailers comes from the `commit_message` template (default: the task
title, then goal, acceptance, gate, verdict, summary, cost and attempts). mill always appends the
four `Mill-*` trailers itself, whatever the template says. A template that does not use
`.CostUSD` drops the cost line, for example
`commit_message = "{{.Title}}\n\nTask: {{.TaskID}}\n{{range .Acceptance}}- {{.}}\n{{end}}"`. The
`pr_description` template (fields as in [CONFIG.md](CONFIG.md)) sets the `description` of the
publish hook documents; it has no trailers.

`mill sync` marks a published task landed by the first of three methods that finds proof in
`<remote>/<base_branch>`. The method is in the `task-landed` event (`method`) and the sync result:

| Method | Proof | `clean_on_land` deletes |
|---|---|---|
| `ancestor` | the published commit is an ancestor of the base branch | what `clean_on_land` says: `all` the worktree, local branch and remote review branch; `local` the worktree and local branch; `off` nothing |
| `patch` | a commit on the base branch has the same patch (`git cherry`), as after a squash or rebase merge | the same as `ancestor` |
| `trailer` | a commit on the base branch has the line `Mill-Task: <id>` | nothing, whatever `clean_on_land` is |

A task with no net change against its parent is landed by `mill review approve`, `mill sync` or
`mill keep` with the method `empty`, which is not a proof found in the base branch: the
`task-landed` event has `method` `empty`, `commit` (the parent's published commit) and `onto`
(the branch it was measured against). Nothing is pushed and no hook runs. It lands only when all
its dependencies have landed; until then it stays `verified` and approved, and publishing it is
refused with `<task> has no net change against <onto>; it lands when <parent> lands`. A task
that depends on it is published on the review branch of the nearest published ancestor that is not
empty, with that ancestor's published commit as its parent, and the `on_publish` and `on_update`
documents name that branch as the parent branch (`merge_first` lists that task).

The trailer search covers only `<published>..<upstream>`, the commits of the base branch that the
published commit does not already contain, never the whole history. A commit counts only when its
`Mill-Repo` line is this repository's id or it has none (a commit from before `Mill-Repo`). A
commit with another repository's id never counts.

A trailer landing is weak proof, so mill keeps the worktree, the local branch and the remote
review branch. The `task-landed` event then carries a `note` field with the hint, for example
``landed by trailer only; branches kept, remove them with `mill clean g1/t` after checking``.
The same text is shown as the task's `Not cleaned up` reason and in `mill sync --json` as
`landed[].note` and `not_cleaned[]`. `note` is absent for the other two methods.

## Git environment

mill's own git commands inherit the operator's environment, minus the variables that choose which
repository, worktree, index or object store git uses: `GIT_DIR`, `GIT_WORK_TREE`, `GIT_INDEX_FILE`,
`GIT_OBJECT_DIRECTORY`, `GIT_ALTERNATE_OBJECT_DIRECTORIES`, `GIT_NAMESPACE`, `GIT_PREFIX`,
`GIT_COMMON_DIR`, `GIT_CEILING_DIRECTORIES`, `GIT_DISCOVERY_ACROSS_FILESYSTEM` and
`GIT_QUARANTINE_PATH`. Every other variable passes through, among them `GIT_SSH_COMMAND`,
`GIT_ASKPASS`, `GIT_CONFIG_GLOBAL` and `GIT_CONFIG_COUNT`/`GIT_CONFIG_KEY_n`/`GIT_CONFIG_VALUE_n`.
mill sets `GIT_TERMINAL_PROMPT=0` and runs every git command as
`git -c gc.auto=0 -c maintenance.auto=false <subcommand> ...`, so git never starts a background gc
or maintenance run.

Every git command that talks to a remote (`fetch`, `push`, `ls-remote`) runs under a 5-minute
deadline. When it passes, mill kills git and its ssh child and the command fails with an error that
names the command, the remote and the timeout. Without it, a stalled ssh connection (a laptop that
slept) would hang `mill run` for hours, stop landing detection and hold the repository's fetch
lock.

## Gate reuse and narrowed reruns

A passing gate is reused for the same tree when the key matches: `check_cmd`, the task checks,
`gate_env` and `test_reports`. A pass older than 7 days is not reused. A failing gate is never
reused. When a command fails and `gate_rerun` is on, the rerun is narrowed to the tests named as
failed in the test reports (Go test output when no report exists); a command that cannot be
narrowed runs whole.

## Gate commands, gate slots and the combined check

A gate is a command of kind `gate` in the command queue, keyed `gate <commit>`: it runs `check_cmd`
(and the task's `checks`) on that commit in a worktree and records the result by tree. Four kinds of
caller queue one:

- the task gate, queued for a task's attempt by `mill run` and `mill task run` with priority 0 (a task that
  is verified or published gets the top slot priority of a gate, as described below);
- the re-gate of a restacked task, queued with priority 1 by the keeper's pass (including the sync step it runs under
  `mill run`) when a restack needs its gate run again;
- the gate at a task's head before it is published, or after a move (label `<task> <phase> gate`, e.g.
  `g1/a publish gate`), queued with priority 1 under `mill run`, also for a held task the run retries
  once its flaky fix landed. When a gate command of the same tree and
  commands is already queued or running, such as the re-gate above, it waits for that one and queues none.
  If the wait is interrupted the command stays in the queue. Gates that the scheduler needs on its own loop
  (moving a retried task before it starts, publishing once the origin is reachable again) and those of
  commands with no gate executor (`mill sync`, `mill review approve`, `mill keep`) run in-process;
- a combined-check probe, queued with priority 1: the probe is the gate of one merge of the ready branches,
  and the merge is kept alive by the ref `refs/mill/combined/<n>` for the check `<n>` while the probe runs.
  The probe's gate command has a `branches` field: the task ids (for example `g1/a`) of the branches it merges.

A re-gate, publish gate or probe that fails re-runs its failing commands once, and the command is `done`
when they all pass then. When the two runs fail on different tests, a third run decides which are flaky
(see [Test reports](#test-reports)); the command still ends `failed`. The result file's `triage` object holds what the re-runs
found, and the gate before a publish acts on it, also when it waited for a re-gate queued by the keeper:
a flaky gate holds the task, as the same gate run in-process does.

The scheduler's executor, which `mill run` runs, runs the queued gate commands. A stand-alone
`mill task run` starts its own gate executor around its attempt and waits for its task's result there;
it does not start a scheduler.

The gate slots (`max_parallel_gates`) are shared by all gates on the machine. A queued gate holds a
priority, and a freed slot goes to the waiter with the highest priority, then to the one that waited
first. A gate command of priority 1 (a re-gate, a publish gate or a combined probe) takes a freed slot before a gate
of a task that is not verified yet, and starts also while `max_in_flight` is reached: work in flight may wait for it. A gate of a task that is verified or published has the same top slot
priority, so a freed slot goes to such a gate before a new task's first gate. A slot that a running gate
holds is not taken away.

The task gate's result is still recorded as the `task-gate` event, unchanged. The re-gate and the probe
record their results by tree as any gate command does; what follows a result (a fix, a re-publish, the
combined verdict) is the next pass's decision.

**Migration.** Earlier stores held a keeper-gate kind for a re-gate or a probe. That kind is removed: the
migration to the command queue ends every queued or running `keeper-gate` command as `skipped`, with the
outcome `replaced by the gate command; the next pass queues it again`. The next pass queues the gate
command again, so no gate is lost, and an older mill can still read the result.

The combined check claims the tasks of a probe's branches only once the probe holds its gate slot, and
releases them when the probe ends. It holds no claim while it waits for a slot, so the branches stay open
to the scheduler and the other keeper steps between probes. A busy branch (one that another live process
claims when the check starts) is still left out, as before.

The combined wait (`combinedWait` in `internal/keeper/ready.go`) does not count a ready branch that the
combined check leaves out, so that branch holds back no green draft that overlaps it. A branch is left out
when its parent has landed and it is not yet moved onto the base branch (its reason reads `its parent landed;
waiting to be moved onto <base>`). Once it has moved onto the base it is counted again.

## Out-of-scope item in Needs you

The `out-of-scope` item of `mill needs --json` (`kind` `out-of-scope`) shows for a task that is
`verified`, not approved, with a verifier finding in a file another task owns, one item per
finding, while an owner has not landed. It clears on approval, when all owners have landed, or when
a later verification records no such finding. See [Needs you](GUIDE.md#needs-you-mill-needs).

## No-CI item in Needs you

The `no-ci` item of `mill needs --json` (`kind` `no-ci`) shows for a published task whose published commit
has had no CI run since its push for longer than `ci_start_grace` (`10m` by default, see
[CONFIG](CONFIG.md)), while no CI status is recorded for that commit. Its `what` reads
`no CI run since the push at <sha> (<age>)`: `<sha>` is the short published commit and `<age>` is the time
since the push, rounded to the minute. Its `command` is `mill task republish <task>`. It is not an
informational item: `info` is omitted. The item clears when CI reports a status for the published commit,
and a republish starts the grace again for the new commit. The dashboard shows the item with the key `U`
(see [Needs you](GUIDE.md#needs-you-mill-needs)).

The keeper logs one line per published commit, once and not on every pass, when it finds the task:

```
<task>: no CI run since the push at <sha> (<age>); push it again with `mill task republish <task>`
```

The keeper keeps polling the status hook for the task, so a CI result that arrives later is recorded and
applied as usual.

## `mill task republish`

```
mill task republish <id>
```

It pushes a published task again: a new commit with the same tree as the published one, so the commit id
is new and the tree is unchanged. It is for a PR that has had no CI run since its push, so that CI runs on
the new commit. It applies to a task whose status is `published`, `ci-green` or `ci-red`; any other status
is refused, naming the status, and nothing is pushed.

Its contract:

- **Push.** The commit goes to the task's review branch on the configured remote, as a publish pushes it. A
  failed push pushes nothing and says to run the command again.
- **Events.** The push writes one `task-published` event for the task, exactly as a publish writes it: its
  `data.sha` is the new commit, and `data.parent`, `data.remote`, `data.ref` and `data.onto` are set as for
  any publish (see [Event stream](#event-stream-mill-events)).
- **Hook.** A republish is an update, not a first publish: it runs the `on_update` hook (event `update`
  in the hook document), and never `on_publish`. With `on_update` unset, no hook runs. The hook's report is
  printed as for any publish (see [Publish hooks](#publish-hooks)).
- **Output.** On success it prints `<task>: pushed again at <sha> on <remote>/<ref>; CI starts on the new
  commit`, then the hook report.

## Role limits and worktree checks

The verifier and the planner are read-only on every runner:

| Runner | What the verifier and planner may do |
|---|---|
| claude | The role's tool list (`Read`, `Glob`, `Grep`) and the deny list apply. |
| codex | `codex exec` runs with `--sandbox read-only`. `runner.codex.sandbox` applies only to roles that may edit or run commands (the implementer). |
| opencode | The generated config denies `edit` and `bash`. |

Two checks catch what the limits miss; they apply to every runner.

- **After the gate.** Mill removes the paths matched by `build_outputs` and `ignored_paths` from the
  worktree. Any other uncommitted change fails the gate with a finding that lists the files (add a
  generated path to `build_outputs`, or stop the gate from writing it) and mill resets the worktree.
- **After the verifier.** HEAD and the worktree must be as before the run. If not, mill resets the
  worktree, discards the run as one without a verdict, re-runs the verifier alone, and blocks the
  task in `verify` if the re-run changes the worktree too.

## Runner errors, holds and attempt runners

**Classification.** When an agent run fails, mill decides whether it ended on a usage limit
(`rate_limited`), an expired login (`auth`), a transient API error (`transient`, claude only: the
run is retried) or an ordinary error. Only a failed run is classified (a non-zero exit, a signal or
an error event); a successful run never is. The decision uses the structured fields first and falls
back to text only when they do not decide:

1. **Structured fields.** The exit status of the process, then the HTTP status and the error type
   or code of the JSON error event or of the JSON object embedded in the error text. Status 429 or a
   code such as `rate_limit_error`, `rate_limit_exceeded`, `usage_limit_reached` or
   `too_many_requests` is a usage limit. Status 401 or a code such as `authentication_error`,
   `invalid_api_key`, `unauthorized` or `ProviderAuthError` is an expired login. For claude, status
   408, 500, 502, 503, 504 or 529 and a code such as `overloaded_error`, `api_error` or
   `timeout_error` is transient.
2. **Exact whole-word phrases.** A phrase matches only when no letter or digit touches either side
   (an underscore counts as a boundary), so `429` does not match `4290ms` or `worker.go:1429` and
   `auth` does not match `author`. Matching is case-insensitive.
   - Rate limit: `rate limit`, `rate limited`, `rate limits`, `rate_limit`, `rate_limited`,
     `usage limit`, `usage limits`, `too many requests`, `429 too many requests`, and `429` only
     right after `http`, `status`, `code` or `error`.
   - Login: `unauthorized`, `invalid api key`, `authentication failed`, `failed to authenticate`,
     `authentication_error`, and `401` only right after `http`, `status`, `code` or `error`.
   - Claude transient: `request timed out`, `overloaded`, `internal server error`. The bare word
     `timeout` is not one.

A run that neither step decides is an ordinary error: it never counts as a limit or a login pause.

**Unreachable API.** A failed run whose output names a network failure that stops the call before the
API answers (`ENOTFOUND`, `ECONNREFUSED`, `ECONNRESET`, `EAI_AGAIN`, `Can't reach the API server`,
`fetch failed`, `socket hang up`, `network is unreachable` and similar) ends with the attempt status
`unreachable`. That attempt is not counted toward `max_attempts`, and the task is blocked with a reason
that starts with `unreachable:`. The run then holds: no agent, keeper work or publish starts until mill
can reach the API and the git origin again, and then the held tasks go back to pending by themselves.
While the hold is recorded, `mill needs` shows the `unreachable` item (see
[Informational items](#informational-items-of-mill-needs)).

**Per-runner holds.** A usage limit or an expired login belongs to the runner that reported it, not
to the whole run. The scheduler records the limited or logged-out runner by name and holds only the
tasks whose next role runs on that runner; tasks whose next role runs on another runner keep going.
A hold whose runner is unknown holds every task. The run ends (exit 4) once nothing else can start
and the running tasks have finished. With `--wait-on-limit` the run waits for the reset of the
limited runner and puts only the tasks that runner blocked back to `pending`; a task that is no
longer blocked by the limit (for example one dropped meanwhile) is left as it is. The login message
names the runner of the role that failed, not `runner.kind`.

**The runner of an attempt.** Each attempt row records the name of the runner that ran it (`claude`,
`codex` or `opencode`); attempts recorded before that column existed count as `claude`. Crash
recovery of an interrupted attempt parses the attempt's raw log with the parser of that runner, and
never lowers recorded spend: it writes the recovered usage only where it is higher than what
`UpdateAttemptUsage` already recorded, and an attempt whose log is missing, empty or unparseable
keeps its recorded cost and tokens.

## Exit codes of run, sync and keep

- `mill run` exits 0 when every goal it ran has landed or is done, even when a task blocked earlier in
  the same run. It exits 4 when a goal ends blocked and not done.
- `mill sync` and `mill keep` exit 0 when the pass completes, even with blocked tasks, and also while a
  task waits to restack (`restack_wait`). A pass that fails exits 1.
- `mill keep --watch` is removed: it exits 2 (usage error) and says to use `mill run`, the repository's
  one scheduler and watcher.
- The other codes are the general ones: 0 ok, 1 error, 2 usage error, 3 check failed, 4 task or goal not
  verified (see the GUIDE's [Goal workflow](GUIDE.md#goal-workflow-from-plan-to-verified-branches)), and
  5 the database was migrated by a newer mill. `mill run` and the dashboard stop with that exit (or
  message) instead of retrying a query; restart them onto the new binary.

**The signal line of a run log.** When a signal ends `mill run` (SIGINT, SIGTERM or SIGHUP), the run's
output, which is its log, ends with the line `run stopped by <signal>; interrupted attempts start again
on the next run, uncounted`, where `<signal>` is the name of the signal (`SIGINT`, `SIGTERM`, `SIGHUP`, or
the signal's own text for any other). The line is printed once, when the run ends, and only when the signal
cancelled it. The interrupted attempts keep the `interrupted` reason and use no attempt.

## Goal statuses

A goal's `status` is one of `draft`, `approved`, `running`, `done`, `blocked`, `landed` or `dropped`
(`store.GoalStatuses`). A goal is closed when it is `landed` or `dropped`: `mill goal list`, `mill tui`
and the dashboard leave closed goals out unless they get `--all`.

| status | meaning |
|---|---|
| `draft` | a planned goal whose tasks do not exist yet; `mill plan approve` creates them |
| `approved` | its tasks exist and wait to run |
| `running` | a scheduler is working on it |
| `done` | every task is verified |
| `blocked` | a task is blocked or failed; the goal's reason names it |
| `landed` | closed: its work is on the base branch |
| `dropped` | closed: `mill goal drop` (or dropping its last unfinished task) gave up its unlanded work; the reason is the drop's `-m` text, or `every task was dropped: <task reasons>` |

`mill goal drop` writes a `goal-dropped` event (see [Event stream](#event-stream-mill-events)). A
drop of a goal's last unfinished task sets the same status with the same event.

## Task phases

A task that is `running` or `blocked` carries a phase: what it was doing. The phases are
`prepare`, `implement`, `budget-wait`, `waiting for gate`, `waiting for load`, `gate`, `verify` and
`merge-check`.
`mill status --json` and `mill goal graph` show it. A blocked task resumes at its phase when you
retry it.

- **`budget-wait`.** A task that cannot start an agent only because other running attempts have
  reserved the budget waits in this phase, without an agent slot, and keeps its status (a blocked
  task keeps its own phase and reason). The reason reads `waiting for the task budget: spent $0.40
  of $1.00, running attempts may use $0.50` (`goal` for the goal budget; only the units the budget
  limits are shown). The task goes on in its earlier phase when the attempt fits or none of the
  other attempts runs; in the second case it is blocked, as without a wait.
- **`merge-check`.** The [merge check](GUIDE.md#plans-and-goals) runs while the task is `running` in
  this phase. The task becomes `verified` only after the check passes, so a scheduler, `mill review
  approve` or a dependent never sees a task as verified before its merge check. A failing check
  reopens the task (back to `pending`) with the findings. An interrupt (Ctrl-C) during the check
  blocks the task with the reason `interrupted` in phase `merge-check`; `mill run --retry-blocked`
  or the next `mill run` resumes at the merge check alone, with no implementer attempt, no gate run
  and no verifier run.
- **`verify`.** A verifier run that gives no verdict (an agent error, a transient error or an
  answer mill cannot use) re-runs the verifier alone, up to 2 more times, on the same change. If
  the third run also gives no verdict, the task is blocked in phase `verify` with a reason naming
  the last error. It is never sent back to the implementer for it. Retrying the blocked task
  resumes at the verifier.

There is no transition from `verified` to `failed`.

**Retry findings.** A retry that puts a blocked task back to pending (`mill run <goal> --retry-blocked`,
`mill task retry`) gives its new attempt the failure that blocked the task: the gate command, the failing
tests and the log tail, as findings for the implementer.

**Earlier-findings section.** An implementer attempt after a failed one also gets the findings of every earlier
attempt of the task. They are written under the heading `## Findings from earlier attempts (do not reintroduce
these mistakes)`, one `- (attempt <n>) <finding>` line each, newest attempt first. A finding several attempts
reported is listed once, under the newest of them, and a finding already among the attempt's own findings or
requests is left out. The section is followed by the line `Check each change against every caller of a function
you change, so a fix does not undo an earlier one.` It is omitted when no earlier attempt had findings.

## Block, wait and move reasons

Each reason below is the text the code writes, with the parts in `<...>` filled in.

### Block reasons

A blocked task keeps its `reason` (`mill task show`, `mill/task@1`) and its `blocked_phase`. The
reasons that mill writes most often:

| Reason, as printed | Written when | How to continue |
|---|---|---|
| `interrupted` | a run stopped or was cancelled during the task; the stop uses no attempt | `mill run <goal>` resumes it at its phase |
| `rate limited: <...>` | a runner reported a usage limit (a run paused at the limit) | wait for the reset, or `mill run <goal> --wait-on-limit` |
| `publishing the approved task failed: <cause>` | publishing an approved task was refused or failed. With `publish_blocked` set it is a publish block (the approval is kept); a red gate at the head is a plain block | `mill task retry <id>` or `mill run <goal> --retry-blocked` |
| `publishing the approved task failed: it conflicts with the base branch and moving it failed: <error>` | the drain could not move a task that conflicts with the base | `mill task retry <id>` |
| ``publishing the approved task failed: <what>, also after it was moved onto the base branch once; run `mill task rebase <id>` to move it again`` | the task was moved onto the base once and still conflicts; `<what>` names the branch, the base and the files | `mill task rebase <id>` |
| `rebasing it to publish it failed: <error>` | a retry's move of a publish block failed | `mill task retry <id>` |
| ``stacked on <sib> but it could not be rebased onto <sib>: no rebase is available in this run; run `mill task rebase <id>` `` | a stacked task was about to start in a run that cannot rebase | `mill task rebase <id>` |
| `the resolver run failed: <error>` or `the resolver's answer was unusable: <error>` | the resolver agent failed or answered with nothing usable | `mill run <goal> --retry-blocked` |
| `the verifier gave no verdict in <n> run(s), the last: <error>` | the verifier gave no usable verdict in its retries | `mill run <goal> --retry-blocked` |
| `the verifier changed the worktree in 2 runs ...` | the verifier's checks left files behind | fix the checks, or name their outputs in `build_outputs`, then `--retry-blocked` |
| `merge check failed against sibling task(s) <ids>` | the merge check with the verified siblings failed | `mill run <goal> --retry-blocked` |
| `changed <files>, which task <id> owns` | the task changed files that another task owns | edit the task's `owns`, or leave the change to its owner |
| `the verifier rejected the rebase onto <base>: <summary>` | the verifier rejected the result of a move (`mill task rebase`, or a keeper restack) onto the base. Not a block: the task is `pending`, its branch is at its old head, and the verifier's findings (source `verifier`) are the implementer's next attempt's findings | nothing: a run of its goal (or one that watches the goal) starts the implementer with the findings; `mill review show` lists the reason |
| `gate interrupted` | a gate was cancelled | retry the task |
| `publishing the approved task failed: the forge token cannot push workflow files (<paths>): it lacks the Workflows permission; the push of <ref> to <remote> was refused. Way 1: ... Way 2: ...` | the forge refused the push of a change to `.github/workflows/**`: the token lacks the Workflows permission. A publish block: the approval is kept, and retrying the push cannot help until the token or the base changes | grant the token Workflows: Read and write, then `mill task retry <id>`; or put the change on the base branch yourself (the reason gives the commands), then `mill task retry <id>` (see [Build and test](GUIDE.md#build-and-test)) |
| `keeper: push refused by the forge after <n> tries: <error>` (`sync:` in place of `keeper:` when `mill sync` made the push) | the forge refused the push of the verified head. A refusal the forge caused and a retry can fix (a 5xx, a timeout, a `fatal error in ...` from the forge) is pushed again with a backoff of 5, 10 and 20 seconds, up to 4 tries; a refusal it cannot fix (a protected branch, a 403, a non-fast-forward, a missing workflow scope) is tried once. A task with an approved attempt gets a publish block, which keeps its approval; a task with none is blocked plainly. The reason says `1 try` for a single push | `mill task retry <id>` or `mill run <goal> --retry-blocked`: publishes the verified head again with no new attempt |

A failed gate blocks the task with its own failure text. The `reason` of a rejected task (`rejected:
...`) and of a task on hold (`on hold: dependency ... was rejected`) is for display only; see
[`mill review reopen`](GUIDE.md#reviewing-publishing-and-syncing).

**The publish block cause `base-moved`.** A publish block also records its cause in the store (the
`publish_block_cause` column; the JSON documents do not print it). The cause is `base-moved` when the
publish was refused by the own-paths rule: the published tree of the task would differ from its gated
head in files its parent's unlanded change does not touch, because the base branch moved under the
parent. Its reason names the retry (`mill run <goal> --retry-blocked`, or `mill task retry <id>`). Any
other publish refusal records no cause. The cause clears with the publish block, and a re-block replaces it.

### Keeper pass actions

A keeper pass (the run's merge check, `mill sync`, `mill keep`) decides one action per task of the goals
it covers. The action `retry-publish` covers a task whose publish block has
the cause `base-moved` (above) once every one of its dependencies has landed, or when it has none. The
pass then queues one `retry-held` keeper work item for the task (reason `retry: publish refused after
the base moved`; see [Keeper work kinds](#keeper-work-kinds)), so at most one is queued even across
passes. The item moves the task onto its base, gates it and publishes it, with no new attempt. The pass
prints `<task>: its publish was refused after the base moved, and every dependency has landed; queued
its retry`, or `<task>: retry already queued (keeper work <n>)` when one is queued. When the action runs,
the pass rechecks the task: if it is no longer blocked by a base-moved publish, the pass skips it with
`no longer blocked by a publish refused after the base moved` and queues nothing. A publish block with
another cause gets no `retry-publish` action; it waits for the command its reason names.

### Keeper history action kinds

The keeper records each action it takes for a goal, and `mill goal show` and the dashboard's Keeper block
list them (see the GUIDE's [TUI](GUIDE.md#tui) and `mill goal show`). The CI actions have these kinds:

- `ci-red`: the latest final CI result for the published head is a failure. Its detail is the red
  commit; its history line is `CI red at <sha>: <test>`, naming the failing tests.
- `ci-rerun`: the keeper asked the status hook to re-run the failed CI of the head once (the `ci-rerun`
  event of [Event stream](#event-stream-mill-events)). Its detail is the red commit, its checks are the
  failing tests and its reason is `unreachable`, `known-flaky`, `fix-nothing` or `cancelled`; its history line is `CI red on <tests>, not reachable from this change:
  re-running CI` for `unreachable`, `CI red on <tests>, known flaky: re-running CI` for `known-flaky`, and
  `re-running CI after the fixer found nothing` for `fix-nothing`.
- `ci-stale-base`: the CI failure came from a stale base. mill restacked the task, re-published it and
  waits for the CI result on the new head (the `ci-stale-base` event of [CI status](#ci-status)). Its
  detail is the new base tip; its history line is `re-testing <task> on the new master (<target>)`.
- `ci-fix-failed`: the CI fixer of the task failed. Its detail is the reason; its history line is
  `CI fix failed for <task>: <reason>`.

### Wait reasons (`wait_reason`)

`wait_reason` is set on a pending task that a scheduler poll looked at and did not start: a ready
task (all its dependencies are done: verified, published or landed), or a task waiting for a dependency
that is being redone. The scheduler clears it when the task starts or its status changes. The texts are:

- `waiting: shares <glob> with <task> (running)`: the task's `owns` overlap a running task's files.
- `waiting: CI fix of <task> takes the next agent slot`: a queued or claimed `ci-fix` keeper item for
  `<task>` takes the next free agent slot before any task starts (see [Keeper work kinds](#keeper-work-kinds)).
- `waiting: max_in_flight = <n> tasks started`: the run has started `max_in_flight` tasks. On battery,
  with battery mode capping the agents, this bound reads instead `waiting: on battery, one agent at a time`
  (or `waiting: on battery, <n> agents at a time` when the cap is higher than one). The battery texts are
  the battery wait reason; the GUIDE's Battery section describes the cap.
- `waiting for a free agent slot (max_parallel = <n>)`: every agent slot is taken.
- `base branch red: <branch> at <sha> fails <tests>; starts when it is green`: the CI of the base branch
  is red at `<sha>`, and the task's owns reach one of the failing packages, or mill cannot tell what they
  reach. `<tests>` names up to five failing tests as `<pkg> <Test>` (`and <n> more` for the rest), or
  `its checks` when no test is named. Unlike the other texts it is stored without the `waiting: ` prefix,
  so `mill goal show` shows `<task>: base branch red: ...`. The scheduler clears it when the base is no
  longer red. The hold rule is in the GUIDE, under Base branch CI.

- `waiting for <goal/task> to be published again` (for example `waiting for g1/a to be published again`):
  a dependency of the pending task was done before and is being redone, such as a parent sent back by
  `mill review changes`. `<goal/task>` is that dependency. The task starts once it is done again.
  The same text is recorded when a step before the task's start failed while a parent or a more distant
  ancestor was pending or running again; `<goal/task>` is then that task. The step is held, not blocked:
  the task stays pending and its step runs again once that task is done again, with no `--retry-blocked`.
  The Guide describes it in the paragraph "A child of a parent that is redone", under the stacked tasks.

A pending task whose dependencies are not done records no reason, unless one of them was done before
(see `waiting for <goal/task> to be published again` above): the task tree shows `+ waits for
<dep>`. A task whose next agent runs on a runner held by a usage limit or an expired login records no
reason either. While a gate waits for the machine load the scheduler starts no agent and records no
reason; the gate's phase is `waiting for load` (see [Gate load wait](#gate-load-wait)).

A blocked task is listed among the Running now rows of `mill watch` and `mill needs` too. When the block
clears by itself (its `block_clear` kind is `task-lands`, `goal-lands`, `reachable`, `base-moved`,
`host-works`, `slept` or `ci-green`), the row reads `<task>  blocked, <what clears it>; to go on before
that: mill task retry <task>`, for example with `clears when g1/x lands`, `clears when the API and origin
are reachable` or `clears when CI at <sha8> passes`. Only a block the operator clears reads `blocked:
<reason>; resolve it, then run: mill task retry <task>`, and a block of the task budget reads `grant
budget: mill task grant <task>`. These replace the earlier rows `waiting: clears when g1/x lands`,
`waiting: the operator: <reason>` and `waiting: its budget`.

`wait_reason` is shown by `mill goal show` (`<task>: <reason>`, or the reason of its approval when the
task is approved), by the dashboard's Tasks row (`<reason>`) and detail (`waiting: <reason>`), and in the
JSON as `wait_reason`. The Running now rows of `mill watch`, `mill needs` and the dashboard show the same
wait in other words: `<task>  until <what ends it>`, or what to do (see the GUIDE's
[Running now](GUIDE.md#running-now)).

### Wait objects (`wait`)

A waiting task has one wait, as data. Mill derives it from the task's stored state: it is the wait recorded
on the task (the `wait` object of the JSON) or, without one, what the task's block, approval, dependencies
or published PR waits for. The texts below are those of `wait_reason`, which is rendered from the wait, of
`mill goal show` and of the Tasks rows; the live rows of Running now say `until ...` or what to do instead.

A dead wait is one that meets its kind's condition below. All displayed lines and the `dead-wait` event then
say `waits for <what>, but <why>`, for example `waits for a re-gate, but no gate is queued`; `wait_reason`
in the JSON keeps the live text. In the conditions, tasks are gone when all of them landed or one of them
was dropped.

The object's fields are `kind`, `ref`, `tasks`, `head`, `base`, `for`, `detail` and `limit`: the kind and the
references identify the wait and make its key (the `key` of [dead-wait](#event-stream-mill-events));
`detail` and `limit` only explain it. Each kind:

- `command`: a mill command; `for` is its kind, `head` the commit, `ref` the command id when known. Text:
  `waits for its <for> command at <sha8>`, or `waits for its <for> command` without `head`. A gate of a
  commit reads `its head <sha8> is re-gated; it is re-published when the gate ends`, and a gate of an approved task's restacked branch reads
  `publishes after its restacked branch is re-checked`. Dead when no command of that kind is queued or
  running for the task (for a gate, none for `head`), and the task has no claim; the text is then
  `waits for a re-gate, but no gate is queued` or `waits for its <for> command, but no <for> command is
  queued`.
- `ci-run`: the CI run of `head`. Text: `CI running at <sha8>`. Dead when no run started for the commit
  within the grace after its push: `waits for the CI of <sha8>, but no run started since its push`.
- `pr-merge`: the merge of the PR of `tasks`. Text: `waits for <tasks> to land`. Dead when `tasks` are
  gone, for example `waits for the PR of g1/a to merge, but it landed`.
- `slot`: a free slot of the class `ref` (`agents`, `gates` or `in-flight`); `limit` is the slots in all and
  `for`, part of the reference and the key, is `resolve` when the slot is for the agent that resolves a
  conflict with the base branch. Never dead. Text by class:
  - `agents`: `waiting for a free agent slot (max_parallel = <n>)`; with `for` `resolve`, which has no
    `limit`, `conflicts with the base branch and waits for a free agent slot (max_parallel) to resolve it`;
  - `gates`: `a gate slot`;
  - `in-flight`: `waiting: max_in_flight = <n> tasks started`; with `detail` `battery`, `waiting: on
    battery, one agent at a time` for a limit of one and `waiting: on battery, <n> agents at a time` for a
    higher one.
- `budget`: `ref` is the task or goal whose budget it is. Text: `its budget`. Never dead.
- `combined`: a combined check of the task at `head` with `tasks` on the base tip `base`; `detail` is the path
  they share. Text: `waits for a combined check with <tasks> (both change <path>)`. Never dead while a
  combined check runs. Otherwise dead when a next check cannot take one of its tasks, or when the last
  check of their heads did not cover them green (an unchanged check is not repeated): `waits for a combined
  check with <tasks>, but <why>`, where `<why>` is `<task> landed`, `<task> is <status>`, `<task> is not
  gated at its head and no gate is queued` or `the last check of these heads was not green`.
- `base-red`: a green CI of the base branch `ref`, red at `head`; `detail` lists the failing tests. Text:
  `base branch red: <branch> at <sha7> fails <tests>; starts when it is green`, with `its checks` for
  `<tests>` when `detail` is empty. Dead when the base CI is
  not red at `head`: `waits for a green CI of <branch>, but its CI is not red at <sha7>`.
- `parent`: what `for` names happens to `tasks`. By `for`:
  - `land`: ``publishes when <task> lands; run `mill sync` after merging it``, for several tasks ``publishes
    when <tasks> land; run `mill sync` after merging them``, and without `tasks` ``publishes when its other
    dependencies land; run `mill sync` after merging them``. With `detail` `no net change`: `lands when
    <task> lands: it has no net change`. Dead when `tasks` are gone: `waits for <tasks> to land, but it was
    dropped`.
  - `publish`: `publishes when <tasks> is published`. Dead when `tasks` are gone: `waits for
    g202/cli-test-templates to publish, but it landed`.
  - `publish-changes`: `publishes when <tasks> publishes its new changes`. Dead when `tasks` are gone:
    `waits for <tasks> to publish its new changes, but it landed`.
  - `restack` with `base`: ``publishes when `mill sync` moves it onto <base>``. Never dead.
  - `restack` with `ref`: ``publishes after <ref> is restacked onto the base branch and published again
    (`mill sync` or `mill keep` restack it): <ref> lacks a landed dependency``. Dead when `ref` is gone:
    `waits for <ref> to be restacked, but it landed`.
  - `restack` with neither: ``publishes after `mill sync` or `mill keep` restacks it onto <tasks>``. Dead
    when `tasks` are gone: `waits for a restack onto <tasks>, but it landed`.
  - `redo`: `waiting for <tasks> to be published again`. Dead when `tasks` are gone: `waits for <tasks> to be
    published again, but it landed`.
  - empty, for a publish or a landing, whichever comes first: `publishes when <tasks> is published or
    lands`, or, without `tasks`, `publishes when its dependencies are published or landed`. Never dead.
- `task`: the running task `tasks[0]`, which shares the glob `detail`; with `for` `ci-fix`, the CI fix of
  that task. Text: `waiting: shares <glob> with <task> (running)`, or `waiting: CI fix of <task> takes the
  next agent slot`. Dead for the CI fix when no CI fix command is queued or running for
  the task: `waits for the CI fix of <task>, but no ci-fix command is queued`; otherwise when the
  task is no longer running: `waits for <task> to finish, but it is no longer running`.
- `hold`: the run is held until `ref` works (`host` or `reachable`). Text: `waiting for the host to work`
  or `waiting for the API and origin to be reachable`. Never dead.
- `block`: what clears the task's block: `for` is the clear kind and `ref` its reference (the
  [block reasons](#block-wait-and-move-reasons)). Never dead. Text by clear kind:
  `clears when <ref> lands` (`task-lands`, `goal-lands`), `clears when the API and origin are reachable`
  (`reachable`), `clears when the base branch moves past <ref>` (`base-moved`; without `ref`, `clears when
  the base branch moves`), `clears when CI at <sha8> passes` (`ci-green`), `clears when the host works
  again` (`host-works`), `clears once the machine is awake` (`slept`) or `waits for the operator`
  (`operator`).
- `pass`: mill's next pass; `detail` `restacked` says the gate of the restacked branch comes first. Text:
  `publishes after its restacked branch is re-checked` or ``publishes when a keeper pass or `mill sync`
  next reaches it``. Never dead.
- `operator`: the operator; `detail` is the reason, `for` `remote` when a git remote must be configured.
  Text: `the operator: <reason>`, or ``publishes when a remote is configured; run `mill sync` then``. Never
  dead.

A kind that this mill does not know, written by a newer one, has the text `waiting: <key>` and is never dead.

### Queue waits (`waiting`)

**When a task is published stacked.** With the default `publish_stacked = false` (see
[publish_stacked](CONFIG.md#scheduling-and-tasks)), a verified, approved child whose parent is published
but not landed is not published stacked. It stays queued until all its dependencies have landed, then
is published once, onto the base branch. `mill run`, `mill sync` and `mill keep` publish it at that point.
With `publish_stacked = true` it is published stacked on the parent's review branch at once, as before.
A child already published stacked keeps its stacked review and is still restacked when its parent moves,
whatever the setting. A publish that would stack a child on an unlanded parent is refused with
`task <id> is stacked on <parent>, which is published; it publishes once <parent> has landed`. The
queue then shows the task as waiting for the first text in the list below.

An approved, verified task that a publish did not publish waits for one of these texts. The queue
stores it with the task (`mill review` shows it as `waiting`, `mill review show` with the attempt it was
approved at):

- ``publishes when <parent> lands; run `mill sync` after merging it``: a child of a published, unlanded
  parent, under the default `publish_stacked = false`
- ``publishes when <dep> lands; run `mill sync` after merging it``
- ``publishes when <dep>, <dep> land; run `mill sync` after merging them`` (a fan-in task)
- ``publishes when `mill sync` moves it onto <base>``: its only wait is a landed dependency's branch
  that is still its base (`move_onto` is set)
- `publishes when <parent> is published`, `publishes when <parent> is published or lands`,
  `publishes when <parent> publishes its new changes`
- `publishes after <parent> is restacked onto the base branch and published again (...)`
- ``publishes after `mill sync` or `mill keep` restacks it onto <parent>``
- `lands when <parent> lands: it has no net change`
- ``publishes when a remote is configured; run `mill sync` then``
- `conflicts with the base branch and waits for a free agent slot (max_parallel) to resolve it`: the
  drain found no agent slot for the resolver of a conflict with the base; the next drain tries again
- ``publishes when its other dependencies land; run `mill sync` after merging them``: a fan-in task
  was refused and the refusal names no dependency ids
- `publishes when its dependencies are published or landed`: the fallback when the refusal is not
  recognised

Two more texts are derived when the task is read. They replace the stored reason once a task that it
names is published or landed, or once the approved task was restacked or its gate ran, until a publish
refuses it again, its approval changes or its status changes:

- `publishes after its restacked branch is re-checked`: the gate has not passed at the branch's
  current head
- ``publishes when a keeper pass or `mill sync` next reaches it``: the gate has passed at the head

`mill review`, `mill review show` and `mill goal show` print them.

The JSON carries the same text, derived ones included, as `waiting` in `mill/review-list@1`
(`tasks[]`) and `mill/review@1`. The reason a publish was refused with is also the `reason` in
`queue.waiting[]` of `mill/sync@1`, and in `keeper.queue.waiting[]` and `keeper.sync.queue.waiting[]` of
`mill/keep@1` (with `task_id` and, when set, `move_onto`).

### Move phases

While mill moves a claimed task (a sync or keep restack, a run's merge tick, the approval drain, `mill
task rebase`, a retry of a publish block), the claim carries the move phase. It is cleared when the move
ends, whatever its outcome. The phases, as printed:

- `rebasing onto <base>`: the task's commits are replayed onto the base or a dependency's branch.
- `resolving conflicts in <file>, <file>`: the resolver agent works on the conflicting files.
- `waiting for a free gate slot`: the move's gate waits for a gate slot (`max_parallel_gates`).
- `gating after rebase`: the gate runs at the new head. `mill watch` adds the gate's log line.
- `verifying after rebase`: the verifier checks the moved or resolved task.
- `re-publishing`: the task is published again on its review branch.

They are shown by `mill watch` (the claim's step of the task row; while a command of the task stands
in its place and the table does not list the task yet, `now: <phase>` on that command's line), by `mill needs` (the informational
`moving` item, see below), by `mill goal show` (the task's row), and by the dashboard (the task's current
step, `now: <phase>` in the detail pane, and the agents pane).

### Informational items of `mill needs`

`mill needs --json` (`mill/needs@1`) lists five kinds that need nothing from you. Their `info` field is
`true`, and their `command` and `key` are empty strings:

- `moving`: a claimed task that mill is moving. Its `what` is the move phase above.
- `run-covers`: a goal with pending tasks that a live `mill run` covers. Its `what` reads `<n> tasks wait;
  the running mill run (pid <pid>) covers this goal`.
- `keeper`: a goal that a keeper watch covers in a step, or that has queued or running keeper work on its
  tasks. Its `what` is `the keeper is working`; the step, what it waits on and the work are in the
  `keeper_*` fields of [the versioned JSON documents](#versioned-json-documents).
- `unreachable`: the run holds because the API or the origin cannot be reached (the attempt status
  `unreachable` above). Its `what` says since when they cannot be reached, the failure, and that no
  agent, keeper work or publish starts until they can. It is listed only while the hold is recorded
  (the repository's run hold of kind `unreachable`).
- `host`: the run holds because the host workers run on does not work. Its `what` reads
  `host does not work: <failure>; task starts held since <time>` (RFC 3339). No task and no keeper
  work starts until the host works. It is listed only while the repository's run hold has the kind
  `host`.

Every other item has `info` omitted, and its `command` and `key` name what to do.

**Clear fields and kinds.** The item of a blocked or failed task has two more fields, omitted on other
items: `clear_kind` is the kind of the condition that clears the block (`task-lands`, `goal-lands`,
`reachable`, `base-moved`, `host-works`, `slept`, `ci-green`, `budget` or `operator`, as in `block_clear.kind` of
`mill/task@1`) and `clears` is its phrase, such as `clears when g143 lands` or `waits for the
operator`.

<a id="the-ci-green-clear-condition"></a>
**The `ci-green` clear condition.** A task blocked with `CI failed twice at <sha>` (see the CI status
section, [CI task statuses](#task-status-from-ci)) has `block_clear` `{"kind": "ci-green", "ref": "<sha>"}`,
where `ref` is the full published head whose CI failed twice. It is listed as `clears when CI at <sha8>
passes`. It holds when the latest recorded final CI result for that head is `success`; the check reads
what is recorded and makes no network call, and the keeper keeps reading CI for the task until then. A
block the probe cannot decide stays blocked, with the failure printed. When it holds, the block clears
and the task goes back to pending with no `--retry-blocked`. The kind `uncovered` (not informational) is a goal with unfinished work that no live
`mill run` covers: its `what` is `unfinished work and no live mill run covers this goal` and its
`command` is `mill run <goal> --retry-blocked`. A goal that already has an item offering `mill run
<goal>` gets no `uncovered` item.

**Run hold kinds.** The repository's run hold (what makes runs wait) has the kind `unreachable` (the API
or origin cannot be reached) or `host` (the host workers run on does not work). A `host` hold is set
when a task ends with a host failure and the host check fails; it ends when the check passes, and the
tasks that were blocked by the host failure go back to pending with the reason `host works again`.
A pending task waits with the wait reason `waiting for the host to work` while it lasts.

**A hung herdr or tmux.** A herdr or tmux call that does not answer is a host failure. Each call is bounded
by 2 minutes; at the timeout its process group is killed and the call returns an error that reads
`herdr host: <command> did not answer within 2m0s; check the herdr server` (`tmux host:` and `check the tmux
server` for tmux), wrapping `context.DeadlineExceeded`. A cancelled start (Ctrl-C) returns an error wrapping
the context's error and closes the herdr tab or tmux window it created. The message is a host failure, so
the task ends and the `host` hold applies as above.

### The run-stopped item of `mill needs`

When a `mill run` stopped without finishing (its pid is gone and it left its lock behind, for example
after a reboot or a kill), a goal it covered that no live `mill run` covers gets one `run-stopped` item
in place of its run-goal and uncovered items. Its `what` is `run of <goal> was interrupted at <YYYY-MM-DD
HH:MM UTC> (pid <pid>)`, followed by `; 1 task waits for a run` or `; <n> tasks wait for a run` when
tasks are pending. Its `reason` is the last lines of the run's log, or `no run log recorded` when the
run left none. Its `command` is `mill run <goal>` and its key is `R`; `mill run <goal>` resumes the
interrupted attempts at their phase. Nothing restarts a run by itself: see the `supervisor` doctor check
below for keeping one running.

### The base-red item of `mill needs`

While the base branch's recorded CI state is red (see [The base-status event](#the-base-status-event)),
`mill needs` lists one item of kind `base-red`. It belongs to no goal or task, so `goal_id` and `task_id`
are empty and `command` is empty too: the item names no command, and its link is the CI run.

- `key`: `base-red:<head sha>`, the full head. A new red head is a new item. The item is listed only while
  the stored base CI state is red, so it goes when the base is green (or pending) and comes back with a new red read.
- `what`: `base branch <branch> is red at <short sha>`, then `; failing check <name>` for each failing check
  with `: <pkg Test>, ...` for its named tests (or `: no test named`), then `; run <url>` when the run has a URL.
- `reason`: `holds <n> task` (or `tasks`): `<ids>` for the pending tasks the scheduler holds for the red base
  (their wait reason is `base branch red: ...`); empty when it holds none.
- An `on_event` `needs_you` (see [The on_event hook](#the-on_event-hook)) is sent for it once per key, with
  `item.kind` `base-red` and `item.key` set to the key above.

### Keeper work kinds

Keeper work is the work the keeper queues for a worker to run (see the GUIDE's queued keeper work).
Gates are not keeper work: a re-gate or a combined probe is a gate command (see
[Gate commands](#gate-commands-gate-slots-and-the-combined-check)), and it has no item here.
Each item has the fields `id`, `kind`, `task_id`, `reason`, `state` (`queued`, `running`,
`done` or `failed`), `owner` (the worker that claimed it), `queued_at`, `claimed_at`, `started_at` and
`ended_at` (zero until the item is claimed, starts and ends), `outcome` and `waiting`. `claimed_at` is
set when a worker claims the item; `started_at` is set when its run begins. So a claimed item that has
not started has `state` `running`, a set `claimed_at` and a zero `started_at`: it waits, and `waiting`
(empty when nothing) says what it waits on, such as `waiting for an agent slot: <what holds the slots>`
for a CI fix. A `running` item with `started_at` set is running. The kinds are:

- `ci-fix`: fix the failing CI of a task's pull request (the CI fixer).
- `retry-held`: re-prepare a task that keeps its approval (verified or published): move it onto its
  base, gate it and publish it. `mill run` queues one for each such task a retry request covers,
  with the reason `retry: move and publish`; the task stays blocked, with its approval, until the
  item runs. A task whose dependencies are not finished gets its item only once they are.

### `mill task rebase` and the retry of a publish block

`mill task rebase <id>` prints these lines. A task with several dependencies prints `Restacked`
instead of `Rebased`.

- Moved: `Rebased <id> onto <base>.`, then `  starting point  <old> -> <new>` and `  head  <old> -> <new>`
  with short commits. When the resolver ran: `The resolver resolved the conflicts; the gate and the
  verifier passed.` Then `Next: mill run <goal> --retry-blocked`, or `Next: mill task run --file <file>
  --retry` for a task without a goal. Exit 0. A task blocked by a restack conflict, and a publish
  block, print no `Next:` line (see below).
- Restacked (several dependencies): `Restacked <id> onto <base> and merged <deps>.` (`none` when no
  dependency was merged), then the same starting point and head lines. A goal task then gets `Next:
  mill run <goal> --retry-blocked`; a restacked task without a goal gets no `Next:` line, and neither
  does a task blocked by a restack conflict or a publish block (see below).
- Already on the base: `<id> is already up to date: <branch> already contains <base> (<sha>). Nothing
  changed.` Exit 0. A task with several dependencies prints `<id> is already up to date: <branch>
  already contains its dependencies. Nothing changed.` For a publish block both lines end without
  `Nothing changed.`, and the publish outcome follows (see below).
- Already up to date, but the base moved: when the branch already contains what it is stacked on, some
  dependencies have not landed and the base tip is not on the branch, the command fails on stderr with
  ``mill task rebase: <id> contains its dependencies, but <base> moved to <sha> and its unlanded
  dependencies <deps> are not on it yet; run `mill run <goal> --retry-blocked` to restack them onto
  <base> and retry``. Exit 1. A publish-blocked task keeps its block, with this text in its reason.
- A task blocked by a restack conflict: after a move, a restack or an already-up-to-date result, the
  command restores the status the task had (`verified`, `published`, `ci-green` or `ci-red`, see
  [CI task statuses](#task-status-from-ci)) as a sync does after a restack (the gate runs again and a
  published task is published again). It then prints `<id> is <status>
  again; it was blocked only because a restack conflicted.` and no `Next:` line. Exit 0. When the
  restore fails, it exits 1 with one of these on stderr, after `mill task rebase: `:
  - ``<id> was rebased but its status <status> could not be restored: <error>; fix the host config
    ([host] in the project config), then run `mill task rebase <id>` again``
  - ``<id> was rebased but restoring its status <status> failed: <error>; run `mill task rebase <id>`
    again``
  - `<id> was rebased but is blocked again: <reason>`
- A publish block (`publish_blocked`): the task is moved and published at once, and the command prints
  one of `<id> is published as <ref>.`, `<id> landed without a pull request: no net change (empty).`,
  or `<id> is verified and approved, queued: <reason>`. Exit 0. The same follows when the branch was
  already up to date: the first line is then `<id> is already up to date: <branch> already contains <base>
  (<sha>).`, or `... already contains its dependencies.` for several dependencies.
  When the publish fails, the lines about the move are already on stdout and the command exits 1 with
  one of these on stderr, after `mill task rebase: `:
  - `<id> is blocked: <reason>`: the publish was refused or failed, for example because the gate is red or
    the branch conflicts with the base again after the move (it is not moved a second time). The task
    stays publish-blocked with this reason. A task held because its gate was flaky prints the same
    line, but is held as a restack block instead.
  - ``<id> cannot be published: <error>; fix the host config ([host] in the project config), then run
    `mill task rebase <id>` again``: no host could be selected. The task stays publish-blocked.
  - ``publishing <id> failed: <error>; it is <status>, run `mill sync` to publish it``: the approval
    drain stopped with an error. `<status>` is the task's status now, normally `verified` with its
    approval kept.
- A conflict with `--no-resolve`: on stderr, `mill task rebase: rebasing <id> onto <base> (<sha>)
  conflicts; the rebase was aborted and the branch is unchanged.`, then `Conflicting files:` and one
  indented line per file, then ``Run `mill task rebase <id>` without --no-resolve to let the resolver try,
  or edit the task and run it again from scratch.`` Exit 1. A restack that conflicts prints `restacking
  ... conflicts at <step>` and `Edit the task and run it again from scratch.` instead.
- Blocked by the move: on stderr, `mill task rebase: <id> is blocked: <reason>`. Exit 1. A publish block
  stays one, with this reason.
- A status other than pending, blocked or failed: `task <id> is <status>: only a pending, blocked or
  failed task can be rebased`. Exit 1, nothing changed.

A retry of a publish-blocked task does not start a new attempt. `mill task retry <id>` and `mill run
<goal> --retry-blocked` move it onto its base and drain the approval queue for it. The move prints
`<id>: moved onto <base> (<sha>) to publish it` when it moved the branch, and the publish prints one of
the outcomes listed above. `mill task retry` then prints `Retried <id> without a new attempt: it is
<status>.`, where a verified task reads `verified and approved, queued to publish`. When the move fails,
the task stays publish-blocked with the new reason and the command exits 1 with ``moving <id> to publish it
failed: <error>; run `mill task retry <id>` to try again``. When the publish after the move fails, the
command exits 1 with the same publish failure texts as `mill task rebase` above.

A task is publish-blocked when its `publish_blocked` is set: the number of its approved attempt. The
field is omitted when it is 0. Any other status change clears it.

## Scope requests

A scope request is a finding that asks for work after planning: an `operator` request (`mill review
changes`), a `merge-check` finding and a `ci` finding. mill sends the requests recorded since the
task's last landing, oldest first, to every later implementer and verifier of the task, followed by
the blocking verifier findings of the most recent failed verdict (follow-ups are not sent). The rules
for when a request stops being sent:

- **Addressed.** An operator or merge-check request is no longer sent once a verdict that passed is
  recorded for an attempt that started after the request was recorded: that attempt ran with the
  request in its prompt. A request recorded later (during that attempt, or after it) is not
  addressed by the verdict and is sent. When the start of the attempt cannot be found, nothing is
  marked addressed.
- **CI findings** are not retired by a passing verdict. A restack, a rebase or a publish of the task
  retires them, because CI tested a commit the task has since moved on from.
- **History.** The store keeps every request and every event. "Addressed" and "retired" only decide
  what is sent.

## Versioned JSON documents

Every `--json` output and every hook document is one JSON object whose top-level `"schema"` field
names its version as `mill/<cmd>@1`. Scripts can check that field before they read anything else.

| schema | produced by |
|---|---|
| `mill/task@1` | `mill task show --json` |
| `mill/task-list@1` | `mill task list --json` |
| `mill/plan@1` | `mill plan show <goal> --json` |
| `mill/goal-list@1` | `mill goal list --json` |
| `mill/goal@1` | `mill goal show <goal> --json` |
| `mill/sync@1` | `mill sync --json` |
| `mill/review-list@1` | `mill review --json` |
| `mill/review@1` | `mill review show <task> --json` |
| `mill/review-waves@1` | `mill review waves --json` |
| `mill/needs@1` | `mill needs --json` |
| `mill/event@1` | each line of [`mill events`](#event-stream-mill-events) |
| `mill/doctor@1` | `mill doctor --json` |
| `mill/stats-models@1` | `mill stats models --json` |
| `mill/stats-goals@1` | `mill stats goals --json` |
| `mill/stats-ops@1` | `mill stats ops --json` and `mill stats ops --goal <id> --json` |
| `mill/keep@1` | `mill keep --json` |
| `mill/gc@1` | [`mill gc --json`](#disk-use-mill-gc) |
| `mill/hook@1` | stdin of the [forge hooks](#publish-hooks) |
| `mill/status@1` | stdout of the [status hook](#ci-status) |

**Wait, block and info fields.** These fields are added to the documents above; the golden files pin
them:

- `wait_reason` (string, omitted when empty) on a task object of `mill/task@1`, `mill/task-list@1`
  (`tasks[]`), `mill/goal@1` (`tasks[]`), `mill/review-list@1` (`tasks[]`) and `mill/review@1`: the
  [wait reason](#block-wait-and-move-reasons) of a ready pending task, or what a green published task
  waits for. When `wait` is present, `wait_reason` is its text.
- `wait` (object, omitted when none is recorded) on the same task objects, next to `wait_reason`: what the
  task waits on, as data, `{"kind", "ref", "tasks", "head", "base", "for", "detail", "limit"}`. Every
  field but `kind` is omitted when empty; any status change clears the object. `detail` and `limit` only
  explain the wait, the other fields identify it. The kinds are:
  - `command`: a mill command; `for` is its kind (such as `gate`), `head` the commit it is for, `ref` the
    command id when known.
  - `ci-run`: the CI run of the commit `head`.
  - `pr-merge`: the merge of the pull request of `tasks[0]`.
  - `slot`: a free slot of the class `ref` (`agents`, `gates` or `in-flight`), `limit` of them in all.
    `detail` is `battery` when battery mode sets the limit, `for` is `resolve` when the slot is for the
    agent that resolves a conflict with the base.
  - `budget`: the budget of the task or goal `ref`.
  - `combined`: a combined check of the task at `head` with `tasks` on the base tip `base`; `detail` is the
    path they share.
  - `base-red`: a green base branch `ref`, which is red at `head`; `detail` lists the failing tests.
  - `parent`: the dependencies `tasks`, which are to `for`: `land`, `publish`, `publish-changes`, `restack`
    or `redo` (`for` is omitted when a publish or a landing ends the wait). A `restack` with `base` moves
    the task onto that branch, and one with `ref` restacks that parent onto the base branch.
  - `task`: the running task `tasks[0]`, which shares the glob `detail`, or its CI fix when `for` is
    `ci-fix`.
  - `hold`: the run is held until the `host` works or the API and origin are `reachable` (`ref`).
  - `block`: what clears the task's block: `for` is the kind and `ref` the reference, as in `block_clear`.
  - `pass`: mill's next pass.
  - `operator`: you; `detail` is the reason, and `for` is `remote` when a git remote must be configured.
- `block_clear` (object, omitted when none is recorded) on the task object of `mill/task@1` and
  `mill/review@1`: what clears the task's block, `{"kind", "ref", "free"}`. `kind` is one of
  `task-lands` (`ref` is the task id), `goal-lands` (`ref` is the goal id), `reachable`, `base-moved`
  (`ref` is the base commit the block recorded), `host-works` (`ref` names the host), `slept`,
  `ci-green` (`ref` is the head commit whose CI failed), `budget` (`ref` is the id of the task or goal
  that needs more budget) and `operator`. All but `budget` and `operator` clear without you. `ref` is omitted when empty; `free` (omitted
  when false) is `true` when the retry costs no attempt. See the GUIDE's
  [blocks and what clears them](GUIDE.md#goal-workflow-from-plan-to-verified-branches).
- `restack_wait` (string, omitted when empty) on the task object of `mill/task@1` and `mill/review@1`:
  why the task waits to be restacked (for example onto a parent that has not moved yet). Only a task
  that is not landed, dropped or blocked carries one; a status change, a restack block and a recorded
  restack (`task-restacked`) clear it. The task lists and `mill goal show` show it as
  `waiting to restack (parent <p>)`; it is not a failure, and `mill sync` and `mill keep` still exit 0
  (see [the exit codes of run, sync and keep](#exit-codes-of-run-sync-and-keep)).
- `publish_blocked` (number, omitted when 0) on the task object of `mill/task@1` and `mill/review@1`: the
  approved attempt of a [publish block](#mill-task-rebase-and-the-retry-of-a-publish-block).
- `cpu_ms` (number or null) on each `attempts[]` of `mill/task@1` (`mill task show --json`): the CPU
  time the attempt used, in milliseconds, for agent runs and gates alike; `null` when it was not
  recorded. The top level of the document has `cpu_ms` too, the sum over the attempts that have one
  (`null` when none has), and `cpu_partial` (boolean): `true` when some attempt has no CPU time, so
  `cpu_ms` is a lower bound. `mill task show` prints the same as a `cpu` column (`1m12s CPU`, or `-`)
  and a `cpu` total line that says `partial` when some runs are unknown.
- `waiting` (string, omitted when empty) on each `tasks[]` of `mill/review-list@1` and at the top level of
  `mill/review@1`: why an approved task waits in the queue.
- `move_onto` (string, omitted when empty) on each `queue.waiting[]` of `mill/sync@1`, and on each
  `keeper.queue.waiting[]` and `keeper.sync.queue.waiting[]` of `mill/keep@1`: the base to move the task onto.
- `info` (boolean, omitted when false) on `mill/needs@1` `items[]`: `true` for the informational `moving`,
  `run-covers` and `keeper` items, whose `command` and `key` are then empty strings.
- `keeper_step`, `keeper_waits_on`, `keeper_step_since` and `keeper_work` (each omitted when empty) on the
  `keeper` item of a goal in `mill/needs@1` `items[]`: the step of the keeper watch that covers the goal
  (for example `combined check`), what that step waits on, when the step started (RFC 3339), and the
  queued or running keeper work on the goal's tasks as strings (`queued: CI fixer for g1/a`,
  `running: gate g1/b`). A claimed CI fix that has not started is `waiting: CI fixer for g1/a`, with its
  waiting note in parentheses when it has one. A `keeper` item with a step has `keeper_step` set; one with only queued or
  running work has `keeper_work` alone.

**Verifier findings.** The verifier's output gives each finding `blocking` (a required boolean): true when an
acceptance criterion is not met or the change has a bug, false for anything else worth doing later. Only a
blocking finding fails a verdict. A finding with `blocking: false` is a follow-up, and mill's stored copy
of it carries `non_blocking: true` (omitted when false) on each `findings[]` of `mill/task@1` and on each
`verdict.findings[]` of `mill/review@1`. `mill/goal@1` has `follow_ups`, never null: the follow-ups of the
goal's tasks in task order (oldest first within a task), each `{task_id, attempt, file, line, issue, at}`. `attempt` is the latest
attempt that reported the finding, `at` is the time of that attempt's `verifier-follow-up` event (RFC 3339),
and `file` and `line` are omitted when empty or 0. A finding that several attempts reported is listed once.
The field sets are pinned by `internal/cli/testdata/json-documents.golden`.

**Base conflicts.** `mill sync --json` carries `conflicting` and `mill keep --json` carries it as
`keeper.sync.conflicting`: a list, omitted when empty, of the published tasks that conflict with
the base branch with no restack planned. Each is `{"task_id", "base", "files", "command"}`: the
task, the base branch it conflicts with, the conflicting files, and the command that restacks it
(`mill task rebase <id>`, or `mill keep`).

**Plan and rows.** Before approval a goal's plan is the draft in `goals.plan`. After approval the
task and dependency rows are the truth: `goals.plan` stays the approved plan, as it was
approved, and is not rewritten when a task is added, edited or dropped. `mill plan show` of a
non-draft goal (and `mill/plan@1`) shows the rows, including tasks and dependencies added later.

**Plan warnings and limits.** `mill plan show` prints each plan warning as a `warning:` line, and
`mill/plan@1` lists their texts in `warnings`, an array of strings. A warning never stops a plan
from being created or approved. The kinds are `owns-overlap`, `test-file-overlap`, `broad-check`,
`acceptance`, `parallel-test-package`, `golden-owner`, `broken-test-owner`, `selected-test-owner`, `too-big-task` and `deep-chain`. `selected-test-owner` fires when a check's `go test -run` pattern and package select a test defined in a file outside the task's `owns`, or when the check cannot be decided (an invalid pattern, or an unreadable file). `deep-chain` fires once when the longest
`depends_on` chain is at least 2 levels longer than it would be without the dependencies a task
does not need (a test task on a test task, or a task on one whose files it neither shares nor
names); its text gives both lengths, the chain as `a -> b -> c` and each such dependency with its
reason. The text is `the longest dependency chain has <n> levels where <m> would do: <a -> b -> c>; unneeded
dependencies on it: "<task>" on "<dep>" (<reason>), ...; depend only on tasks whose code a task needs`, where
`<n>` counts the full chain and `<m>` the chain without the unneeded dependencies. `mill plan show` prints it as
a `warning:` line. `deep-chain` is one of the warnings sent back to the planner once (see
[Plans and goals](GUIDE.md#plans-and-goals)). `broken-test-owner` fires when a task's spec or
acceptance names a `_test.go` file, or a Go test function, that only another task owns: keep the change and
the update of the test it breaks in one task. `too-big-task` fires for a task that is
size `M` with complexity `high`, or that has more than 6 acceptance items (exactly 6 is fine; size
`S` with complexity `high` does not fire). Its text is
`task "<id>" is too big (<reason>): split it into smaller tasks of one concern each`, where
`<reason>` is `size M with complexity high`, `<n> acceptance items, more than 6`, or both joined by
`; ` (`size M with complexity high; 8 acceptance items, more than 6`). The planner is sent such a
plan back once to split it (see [GUIDE.md](GUIDE.md#plans-and-goals)); the warning stays when the
revised plan is still too big. A plan has at most 20 tasks by default; a plan with more is refused.

The task object of `mill/task@1` and `mill/review@1` carries the hold state of a rejection:
`held_by` is the rejected task that holds it (its own id when the task itself was rejected, the
rejected dependency's id when it is on hold) and `return_status` is the status (`verified`,
`published`, `ci-green` or `ci-red`, see [CI task statuses](#task-status-from-ci)) a held task goes back to
when the rejection is undone. Both are omitted when empty.
A running task also carries `return_status` while the keeper's fixer works on it: the
status it had when the fixer started. The field is cleared when the fixer ends. If the fixer's
process is killed, recovery puts the task back to that status with its approval and published
commit kept. A running task without it recovers to `pending`.
Merge detection (`mill sync`, `mill keep`) checks every task that has a published commit,
whatever its status: a published task that a fixer is working on, or one that was blocked, is
marked landed when its pull request merges. The store keeps both fields as the `held_by` and
`return_status` columns of the `tasks` table.
Other state that used to be read back from events is stored as columns too. Task JSON is
unchanged: none of these fields appears in `mill/task@1` or `mill/review@1`.

- `tasks.restack_from` is the status (`verified`, `published`, `ci-green` or `ci-red`, see
  [CI task statuses](#task-status-from-ci)) a task blocked by a restack goes back to when a restack retry
  succeeds; empty means the block is not a restack block. It is a
  column of its own and does not reuse `return_status`: a held task is blocked with
  `return_status` set (the status its release restores), so a blocked task with `return_status`
  could not tell a hold from a restack block, and the hold and fixer paths write and clear
  `return_status` by their own rules.
- `tasks.blocked_phase` is the phase of the task's latest block. It survives a reset to pending
  (what `--retry-blocked` resumes from) and is cleared when the task reaches `verified`,
  `published`, `ci-green`, `ci-red` (see [CI task statuses](#task-status-from-ci)), `landed` or `dropped`.
- `tasks.sent_back` is 1 while a task that `mill review changes` sent back is pending. It is set by
  that command and cleared by every other status change.
- `branches.published_onto` is the base the branch was last published onto (empty before one was
  recorded). It is written in the same transaction as the `task-published` event.
- `branches.pr_url` is the pull request URL. A successful publish or update hook run that prints
  a URL writes it in the same transaction; a run that prints none keeps the stored URL.
- `deleted_goals` (`id`, `deleted_at`) holds the ids of deleted draft goals so an id is never
  reused.
- `flaky_fixes` (`repo_root`, `name`, `kind`, `goal_id`, `first_task`, `created_at`) holds the goals
  proposed to fix a flaky test or command. `name` is a test name without its subtest part (`kind`
  is `test`) or a gate command (`kind` is `command`). `goal_id` is no foreign key: a deleted draft
  goal keeps its rows, which then no longer count as open. A name may have several rows over time.
  A new block reuses the open goal of a name instead of proposing another.
- `branches.flaky_sha` is the branch head whose publish, sync or keep gate was flaky, empty when
  none was. While the head is unchanged the task is held and its gate is not run again on every pass.

The migrations backfill all of them from existing events.
The task's `reason` ("rejected: …", "on hold: dependency … was rejected") is for display only.

Within `@1`, fields are never removed, renamed or retyped. Any change to the field set of a document
needs a new `@2` schema. The field sets are pinned by the golden files
`internal/cli/testdata/json-documents.golden` and `internal/hook/testdata/json-documents.golden`,
which are regenerated only for an intentional change, with
`go test -run TestJSONDocumentFields -update`.

## `mill task grant`

`mill task grant <goal/task>` gives a task that its task budget blocks one more attempt and retries
it, as `mill task retry` does. The grant is the attempt budget of the task's size
(`[budget.attempt]`): the budget check adds it to the task budget for that task alone, and
`mill task show` lists the grants (`usd`, `tokens`, `granted_by`, `origin`, `at`). It records a
`grant` operator action. The command refuses, changing nothing, when:

- the task is not blocked, or is blocked but not by its budget (the message names
  `mill task retry`);
- the goal budget blocks it: a grant does not raise `[budget.goal]`; the message says to raise it in
  `.mill/config.toml`;
- the attempt budget of the task's size is unlimited, so there is nothing to grant.

On success it prints `Granted <task> <limits> (one more <size> attempt); ...` followed by what the
retry did (for example `retrying: back to pending. Next: ...`) and exits 0. A running `mill run` that waits on the goal for the operator picks the granted task up, with
no restart and no `--retry-blocked`. When the grant was
recorded but the retry failed, the error says so and to run `mill task retry <task>`.

The dashboard key `b` runs it (origin `dashboard`) for the selected task, or in the task detail.
Its key help reads `b  grant the selected task one more attempt when its task budget blocks it
(mill task grant), and retry it`. On any other task the notice says only a task its task budget
blocks can be granted budget.

## Config reload during `mill run`

A running `mill run` (including its keeper passes) checks `.mill/config.toml` when a task attempt,
gate or keeper pass starts. When the file's modification time or size changed, it loads the file
again; the new values apply to the attempts and gates that start afterwards, and a running attempt
keeps its values. A reload prints `config reloaded: <keys> apply to attempts started from now`.

- Live: budgets (`budget.*`), `max_parallel`, `max_attempts`, gate settings, models and
  `attempt_timeout` of the runners, and the other settings not listed below.
- Restart only: `worktree_root` (the store location), `base_branch`, `remote`, `host`, and the
  runner kinds and how runners start (`runner.kind`, `runner.roles`, `runner.fake_script`,
  `runner.claude_bin`, `runner.opencode.bin`, `runner.opencode.data_dir`, `runner.codex.codex_bin`,
  `runner.codex.sandbox`, `runner.codex.add_dirs`). A change prints
  `config: <keys> change only after mill restarts; keeping the old values` and the old values stay.
- A file that fails to read or parse prints
  `config: .mill/config.toml failed to load, keeping the previous config: <error>` once per change,
  and the run keeps the previous config.

## Gate load wait

Before a gate command starts, mill waits for the 1-minute load to fall to `gate_max_load` or below,
polling every second, for at most 60 minutes; then it starts the gate and logs that the load was
still high. While any gate waits, the scheduler starts no agent and prints
`waiting for load: a gate waits for the machine load; starting no agent`; when no gate waits it
prints `load wait over: no gate waits for the machine load; starting agents again`. If the hold
cannot be checked, it prints `load hold: <error>; starting no agent until it can be checked`.
The task's phase is `waiting for load` and its status text is `waiting for load (L > gate_max_load M)`,
for example `waiting for load (5.20 > gate_max_load 4)`.

## Dashboard run keys

| Key | Command it starts | Log |
| --- | --- | --- |
| `S` | `mill run` (every goal of the repository of the selection) | `.mill/runs/run.log` |
| `R` | `mill run <goal>` | `.mill/runs/<goal>-run.log` |
| `r` | `mill task retry <id>`, then `mill run <goal>` | `.mill/runs/<goal>-run.log` |
| `b` | `mill task grant <id>` (a task its task budget blocks) | none: the output shows in the output panel |

`S` starts nothing while any run holds the run lock (`.mill/run.lock`). `R` while a goal-limited run
of another goal holds it asks that run to take the goal up, as `mill run <goal>` does (below). `R`
and `r` start nothing when a run that covers the goal holds it (`mill run <goal>`, or `mill run` of
every goal): the notice is `mill run (pid <pid>) already runs <goal>` for `R`, and `retried <task>;
the running mill run picks it up` for `r`. When `mill task run <task>` holds it, the notice is
`<command> (pid <pid>) holds the run lock and runs only <what>: <goal> starts when it ends`. When
the run is finishing, `R` says it takes no more goals and to press `R` again once it has exited.
See the Guide, "Running several goals at once".

### `mill run <goal>` while the run lock is held

The lock file `.mill/run.lock` holds one line per field, in this order:

| line | meaning |
| --- | --- |
| `<pid>` | the first line: the pid of the run that holds the lock |
| `goal=<id>` | the goal the run was started for (absent for a run of every goal or of a task) |
| `task=<id>` | the task of a `mill task run` (absent otherwise) |
| `run=<run id>` | the run's id, `<pid>-<unix nanos>`; the `run-died` event carries it |
| `started=<RFC 3339 UTC>` | when the lock was taken, in whole seconds |
| `log=<path>` | the run's log file (absent when unknown) |
| `joined=<goal>` | one line per goal taken into the run after it started, in join order |
| `stale=<reason>` | present once the run has marked itself stale (see below); the reason says what is older |

The file is only the record of a holder: the fcntl lock on it is what decides whether a run is alive.
A file that has content while no process holds the lock is a dead run, which `mill run` and the
dashboard report and the on_event hook sends as `run_died` (see the
[Guide](GUIDE.md), "Interrupted or killed runs").

A running `mill run` checks once a minute whether the mill binary it runs was replaced by a newer
build, or whether `.mill/config.toml` has keys this mill does not know. On the first finding it
prints one line asking for a restart, writes `stale=<reason>` to the lock file and stops checking.
It never restarts itself; the run keeps going with the code it started with until you restart it.
Needs you shows a `run-stale` item for it.

`mill run <goal>` reads the lock file and acts by the holder:

| Holder | Result | Exit |
| --- | --- | --- |
| none | takes the lock and runs the goal | as a run |
| goal-limited run of another goal | a request for the holder's run ID is recorded; prints `goal <goal> requested: the running mill run <holder goals> (pid <pid>) takes it up and runs it with its own goals; follow it with mill watch` | 0 |
| run that covers the goal (same goal, a joined goal, or every goal) | refused, naming the holder | 1 |
| `mill task run <task>` | refused, naming the holder | 1 |
| goal-limited run that is finishing | nothing recorded; `the running mill run <goal> (pid <pid>) is finishing and takes no more goals; run mill run <goal> (or press R) again once it has exited` | 1 |
| any goal-limited run, goal not runnable (not approved, nothing to run) | refused with the reason; nothing recorded | 1 |

The holder takes the request up, adds the goal to its run and rereads `joined=` into the lock
file. Joined goals share the run's `max_parallel`, gate slots, owns and dependency checks. The run
ends when all its goals have ended. A request for a run that ended before taking it is dropped,
and the run logs `goal <goal>: requested, but this run ended before taking it; run mill run
<goal>`.

## Disk use: `mill gc`

`mill gc` removes old run logs under `.mill/runs/` and old stored gate results. The cutoff is now
minus the retention: `gc_retention_days` (default 14), or `--older-than <duration>` for one run
(a Go duration such as `36h`, or `<n>d` for days; it must be positive).

| flag | effect |
|---|---|
| `--older-than <duration>` | overrides `gc_retention_days` for this run |
| `--dry-run` | lists what would be removed and how much; removes and deletes nothing |
| `--json` | prints a `mill/gc@1` document instead of the plain lines |

What goes:

- the run directory `.mill/runs/<goal>/<task>/` (or `.mill/runs/<task>/` for a goal-less task) of
  every task that landed or was dropped before the cutoff and that no live claim holds;
- a goal directory `.mill/runs/<goal>/` once every entry in it was removed. It is then listed
  once, whole, in place of its task directories: entries never nest, and no byte is counted
  twice;
- a plan log directory `.mill/runs/plans/<timestamp>/` tied to a goal that is landed, done or
  deleted and reached that status before the cutoff. The store records no plan directory, so gc
  ties one by time: it belongs to the first goal created at or after its timestamp, and only
  the latest directory before that goal's creation is tied. Any other plan directory is kept,
  and so is the plan log of a deleted draft goal (its creation time is not kept);
- `.mill/runs/combined/combined-<n>/` directories whose modification time is before the cutoff,
  except the one with the highest `<n>`;
- `gate_results` rows that passed before the cutoff. The table is shared by every repository
  of the store, so this covers all of them.

Safety: a directory of a task that is not landed or dropped, or that a live claim holds, is never
removed; neither is a directory of the goal or task a running `mill run` holds the run lock for.
Every candidate is checked with `lstat` from `.mill/runs` down: a symlink is skipped (reported
on stderr) and never followed, and a path that leaves `.mill/runs` after cleaning is refused.
Sizes are measured without following links; a link inside a removed directory is removed as a
link, its target is left alone. A removal that fails is reported with its path and a next step,
the others still go, and gc exits 1.

Plain output lists each directory as `removed <path> (<size>)` (`would remove` on `--dry-run`)
and ends with `freed <size>: <n> run directories, <m> gate results` (`would free …` on
`--dry-run`). Sizes read like `2.1 GB` (units of 1024).

`mill/gc@1`:

```json
{"schema":"mill/gc@1","dry_run":false,"older_than":"336h0m0s",
 "removed":[{"path":".mill/runs/g1/a","bytes":2048}],
 "gate_results_deleted":3,"bytes_freed":2300}
```

`older_than` is the retention as a Go duration, `path` is relative to the repository root, and
`bytes_freed` is the bytes of the removed directories plus the stored bytes of the deleted gate
results. On `--dry-run` the counts are what the run would remove.

**Doctor check `runs size`.** `mill doctor` (and `mill doctor --json`) reports the size of
`.mill/runs` as the `runs size` check: `ok` with the size, or `warn` above 1 GB with the hint
`run mill gc to remove old run logs`. It is skipped before `mill init`.

**Doctor check `supervisor`.** On Linux, `mill doctor` (and `mill doctor --json`) reports the `supervisor`
check: whether a systemd user unit runs `mill run`, so that a run which stops (a crash, a reboot) is started
again. It reads the unit directory `$XDG_CONFIG_HOME/systemd/user`, or `~/.config/systemd/user` when that is
unset, and passes (`ok`) when a unit whose `ExecStart` runs `mill run` is enabled (a symlink in a `*.wants`
directory) and linger is on for the user, so the unit survives logout. Otherwise it warns and names what is
missing: no such unit, a unit that is not enabled, or linger off. A directory it cannot read, or a home
directory that is not set, warns too, because the check cannot decide. The check reads files only and never
runs `systemctl`; it is not shown off Linux.

**Doctor check `power`.** `mill doctor` (and `mill doctor --json`) reports the `power` check, the power state
the battery limits act on. Its JSON check name is `power`. With `battery_mode = false` it is `ok` with the detail
`battery limits off`, and no state is read. With `battery_mode = true` it is `ok` with `on power`, `on battery at
<n>%` or `on battery` (the charge unknown). A power state that cannot be read is `fail`: the detail names the
file or command that failed and says `battery limits are off until it can be read`. The check is skipped when the
config is not valid.

**Doctor check `claude`.** The `claude` check (JSON name `claude`) checks the executable named by
`runner.claude_bin`, for the default runner kind or any role whose kind is `claude`. It runs `--version` only
and is `ok` with the version, the path and the roles, or `fail` naming `runner.claude_bin` and the fix. Each
doctor probe (the version, login and model listings) is bounded by 1 minute; a probe that does not answer is
`fail` with `did not answer within 1m0s`.

## Repository scope and migrations

**Repository scope (`OtherRepoError`).** The shared store holds goals and tasks of several repositories.
Each goal and task row records its repository (`repo_root`, `repo_remote`). A store opened for one repository
refuses a row of another with `*store.OtherRepoError`, whose fields are `Kind` (`goal` or `task`), `ID`,
`Root` and `Remote`. Its message is `<kind> <id> belongs to repository <root> (<remote>); run this command in
that repository`, and the remote part is omitted when there is none. The refused call changes nothing, and
`errors.As` finds the error. A store opened without a repository accepts every row, and a row with no
repository belongs to every store.

Every mutation and every read by id that the scoped store performs refuses a row of another repository. The
methods the review of finding 329 named are these:

| Method | Kind | Refuses |
| --- | --- | --- |
| `DeleteDraftGoal` | `goal` | a draft of another repository, before anything is deleted |
| `SetGoalStatus` | `goal` | a goal's status change |
| `UpdateGoalPlan` | `goal` | a plan edit |
| `ApproveGoal` | `goal` | an approval |
| `UpdateTaskSpec` | `task` | a task spec edit |
| `UpdateGoalTaskSpec` | `task` | a goal task's spec edit |
| `GoalOpsList` | `goal` | the reads of `mill stats ops --goal <id>` and its `--json` document |

The other goal and task mutations (`DropGoal`, `DropTask`, and the block, claim, wait and status transitions)
check the repository the same way. `internal/store/repo_mutation_scope_test.go` runs each method of the table
against a row of another repository, an empty repository, an unscoped store and an unknown id.

**Migration lock and backup.** Opening the shared store migrates an outdated database forward, and that
is serialized across processes. The migrating process takes an exclusive `flock` on `<database>-migrate.lock`
beside the database, waiting for it while it is held. A process that waits is cancelled by its command's
context: it fails with `wait for the migration lock ...` and changes nothing. A lock held for ten minutes fails
with `still held after 10m0s`; stop the process that holds it and retry.

Once it holds the lock, the process reads the schema version again. If another process already migrated the
database to the current version, it takes no backup and migrates nothing. Otherwise it takes exactly one backup,
`backups/mill-v<old>-to-v<new>-<ts>.db` (see **Backups** under Use in the guide), and then applies the
remaining migrations, each in its own transaction. A new database (schema version 0) has nothing to back up. A
failed backup stops the migration and leaves the database at its old version. Two commands that open an outdated
database together therefore make one backup and run each migration once. The second does not fail with a
duplicate column.

## Event stream: `mill events`

```
mill events [--follow] [--since <seq>] [--goal g1] [--task g1/a] [--all] [--json]
```

`mill events` prints the event log of the current repository, one JSON object per line, oldest
first. Each line is a `mill/event@1` document:

| field | meaning |
|---|---|
| `schema` | always `mill/event@1` |
| `seq` | the event's sequence number: it grows with every event in the store and is the ordering and resume key |
| `at` | when the event was written, an RFC 3339 timestamp |
| `kind` | what happened, such as `task-status` or `goal-created` |
| `goal_id` | the goal the event belongs to, or `""` |
| `task_id` | the task the event belongs to, or `""` |
| `data` | the event's data object, as stored; `{}` for a kind written without data |

`seq` is the ordering key and the resume key. A tool that reads the stream keeps the `seq` of the
last line it handled and asks for what came after it with `--since <last seq>`, which prints the
events with a larger `seq`. Nothing is lost between two reads, and a repeated read repeats no
event.

The status kinds carry the new status in `data.status`: `goal-created`, `goal-status`,
`goal-deleted`, `task-created`, `task-added`, `task-status`, `task-dropped` and `task-recovered`.
A task's `data.status` can be `ci-green` or `ci-red` (see [CI task statuses](#task-status-from-ci)).
Replaying these lines in `seq` order rebuilds every goal's and every task's status. The kinds, their
`scope` (goal, task or none), their status flag and their data fields are declared in
`internal/store/eventkinds.go` and pinned by `internal/store/testdata/event-kinds.golden`, which is
regenerated only for an intentional change.
A `task-status` event that `mill review changes` writes when it sends a task back carries
`data.sent_back: true`; other status changes omit the field.

**`mill task retry` and the goal status.** Retrying a task of a `blocked` goal puts the goal back to
`approved` with an empty reason and writes a `goal-status` event with `data.status` `approved`.
Goals in other statuses are unchanged. The scheduler sets `running` or `blocked` again when it
runs.

Three kinds describe the goal and task changes of the follow and sync rules (see the goal workflow
and sync sections of the guide):

- `goal-dropped` (scope `goal`) is written by `mill goal drop`, with the goal's status `dropped`. Its
  data: `reason` (the `-m` text) and `tasks`, the ids of the tasks the drop dropped.
- `task-followed` (scope `task`) is written when a verified task is moved onto its dependency's new
  head. Its data: `old_parent_head` and `new_parent_head` (the dependency's head before and after),
  `old_head` and `new_head` (the task's branch head before and after the move), and `resolved`, true when
  the resolver resolved a conflict of the move.
- `sync-merge-missing` (scope `task`) is written by `mill sync` when the forge reports the review of the
  task's parent merged but the base it fetched does not have it: the task is skipped for that pass, and
  blocked when the next sync finds the same. Its data: `parent` (the parent task), `parent_ref` (the
  parent's published review branch), `base` (the base branch) and `base_sha` (the tip of the fetched base).

Two more kinds describe verifier findings and rebases:

- `verifier-follow-up` (scope `task`) is written when a verdict has non-blocking findings (see
  [Versioned JSON documents](#versioned-json-documents)), after its `task-verdict` event. Its data:
  `attempt` (the attempt that reported them) and `findings` (the non-blocking findings, each with
  `non_blocking: true`). A task's follow-ups are the `verifier-follow-up` events of the task.
- `task-rebased` (scope `task`) is also written when the branch is moved onto the current tip of its base
  before its gate (the paragraph "Rebase before the gate" in the Guide's Goal workflow).
  Its data: `old_start` and `new_start` (the branch's starting point before and after the move) and `onto`
  (the base moved onto).

`run-died` (scope `goal`) is written when a `mill run` is found dead: its pid is gone but its lock
was left behind. It is written once per dead run and goal; a later check of the same run writes
nothing. Its data: `run_id` (the run's id from the lock file), `pid`, `goals` (the goals the run
worked on), `stopped_at` (RFC 3339, when the run stopped), `log` (its log file, empty when unknown)
and `log_tail` (the last lines of that log). The on_event hook sends it as `run_died` (see
[The on_event hook](#the-on_event-hook)).

Two kinds record a flaky gate (a command that failed and then passed). Both have the scope `task`:

- `gate-flaky` says a command was flaky. Its data: `attempt` (the task gate's attempt, omitted
  for the other gates), `phase` (`publish`, `sync` or `keeper`, omitted for the task gate),
  `commands` (the flaky commands), `tests` (a map from a command to the names of its flaky tests,
  omitted when none are known) and `runs` (the first, failed run of each flaky command, each with
  `command`, `log` and `tail`, the end of its output).
- `gate-flaky-blocked` says a flaky gate blocked or held the task. Its data: `attempt`, `commands`,
  `tests` (as in `gate-flaky`), `goals` (the draft goals that fix them; empty when mill could not
  propose the fix), `landed` (the landed goals that already fix all of them and that the branch
  lacks: the task is moved onto its base instead of waiting for `goals`; omitted when none), and
  `phase` and `head` (the gate that held a verified or published task and the branch head, omitted
  for a task gate).
  - A sync or keeper gate failure covered by an open flaky-fix goal holds the task the same way, with
    `phase` `sync` or `keeper`, `head` the branch head, `goals` the one covering goal, `tests` (per command,
    the failing tests the goal covers) and `commands` (the failing commands), and `attempt` the latest attempt.
    `landed` is omitted. The task is held, not blocked: its reason is `the <phase> gate failed on what open goal
    <goal> fixes (<tests, or "its flaky failures">); mill retries this task when <goal> lands`. The task keeps its
    status, approval and published commit, and the branch head is marked flaky (`branches.flaky_sha`), so the gate
    is not run again at that head. When the goal lands, the automatic retry gives the task its status back. A
    failure no open goal covers is a failed gate, and a publish gate is never held this way.

The kind `marked-ready` (scope `task`) records that the keeper's `ready` event succeeded for a head:
`data.head` is the published commit. A head with this event is not sent `ready` again (see
[CI status](#ci-status)), and Needs you reads its PR as not a draft (the draft rule there).

The kind `task-approval-waiting` (scope `task`) records why an approved task is not published yet:
`attempt` (the approved attempt), `reason` (one of the [queue waits](#queue-waits-waiting)), `waits_for`
(the tasks the reason names, omitted when none) and `wait` (the same wait as data, omitted when it was
not recorded: the [wait object](#wait-objects-wait), with the same kinds and references as the `wait` of
[the versioned JSON documents](#versioned-json-documents)).

The kind `dead-wait` (scope `task`) records a wait that nothing will end (see [Wait objects](#wait-objects-wait)).
It is written once per task and reference: the first time the keeper sees the dead wait, and never again for
that task and the same key. It has `wait` (the wait as data), `key` (the kind and references that identify
it, such as `command head="<sha>" for="gate"`), `text` (the sentence shown for it, such as `waits for a re-gate,
but no gate is queued`) and `why` (why nothing will end it, such as `no gate is queued`). Mill only shows the
dead wait for now: it takes no action on the task.

The kind `leftover_killed` (scope `task`) records the leftover processes that mill killed after an
attempt or a gate command, one event for each run that killed any. For an attempt, the event has `n`,
`role`, `pids` and `commands` (the process names) and `found`, one value per process:

- `marker`: the process carries the attempt's marker in its environment.
- `parent`: the process's environment is hidden, and its parent chain reaches a marked process or the
  attempt's root, the worker process the attempt started.

The attempt's process groups are sampled during the attempt, and a process in them is killed only in
these two cases. A process whose environment is readable and carries no marker is never killed, since
its group id may have been recycled by an unrelated process, and a hidden-environment process whose
parent chain reaches neither is left alone. A gate command's event has no `found`: it has `cmd`,
`commands`, and `phase` (for a run outside the task gate) or `n` (for the task gate's attempt).

The kind `operator-action` records what the operator (or mill) did to a goal or task. Its data:
`action`, `origin` (`cli`, `dashboard` or `forge`), `task` and `detail`. The action `grant` is
recorded by `mill task grant` (and the dashboard key `b`); its `detail` is the granted limits. The
origin `auto` appears only on the action `retry`: mill retried a task held for a flaky gate once
its fix goals landed (by the run's merge check, `mill sync` or `mill keep`). Such an event is not
counted as an intervention by `mill stats ops`.

The CI re-run, the loop dependency and the flaky-fix goals write these kinds (the data fields are
those of `internal/store/eventkinds.go`):

- `ci-status` (scope `task`): the CI state of a published head, recorded when its sha, `state`,
  `draft` or `mergeable` changed. Its data: `sha`, `state`, `url`, `checks`, `draft` (the forge's
  draft flag, `true` or `false`; omitted when the hook did not report it) and `mergeable` (`mergeable`,
  `conflicting` or `unknown`; `unknown` when the hook did not report it). An event recorded before
  these fields existed reads as draft unknown and mergeable `unknown`.
- `ci-rerun` (scope `task`): the keeper asked the status hook to re-run the failed CI of a published
  head. Its data: `seq` (the `ci-status` event it acted on), `sha` (the published head) and `failed`
  (the failing tests the first run named, or the failing check names) and `reason` (omitted when
  not given): `unreachable` (every failing test is in a package the change cannot reach, or the
  change is docs only), `known-flaky` (every failing test is unreachable or known flaky),
  `fix-nothing` (the `ci-fix-nothing` path), `no-runner` (the check's CI job was cancelled before any
  runner picked it up; `failed` names those checks) or `cancelled` (a CI workflow run of the head was
  cancelled and can be re-run: the `run` mark; `failed` names those checks). A `no-runner` re-run is
  limited to three per published head: the keeper counts the `ci-rerun` events of that head with this
  reason, and the limit is logged once per head as `CI jobs [...] got no runner at <sha> again after 3
  re-runs; not re-running them again`. A `cancelled` re-run happens once per published head; a second
  cancellation at that head is only logged, and the re-run is not a flaky re-run.
- `ci-flaky` (scope `task`): the CI of the head passed on the re-run. Its data: `sha` and `tests`
  (the tests that failed in the first run; `[]` when none were named).
  - A re-run that fails again at the same head records no event of its own. When an open goal fixes the
    second run's tests, the task is held, with the reason `CI failed again at <sha> on <tests>, which <task>'s
    change cannot reach: the failure is not caused by this task; held until fix goal <goal> lands (mill goal
    show <goal>)`, and the hold records a `gate-flaky-blocked` event with `phase` `ci` and the `head` (see
    `gate-flaky-blocked` below). The task keeps its approval and its published head. Otherwise the task is
    blocked with the reason `CI failed twice at <sha>: first run: <tests>; re-run: <tests>; it clears by itself
    once CI at <sha> passes (re-run it), or send it back with mill review changes <task>`. Its `block_clear` is
    `ci-green` at `<sha>` (see [the ci-green clear condition](#the-ci-green-clear-condition)).
- `loop-dependency-added` (scope `task`): mill made a looping task depend on the task that owns its
  files, once per task. Its data: `dependency` (the task id) and `files` (the failing files it owns).
- `flaky-fix-drafted` (scope `goal`): mill drafted the goal that fixes the flaky tests of a task. Its
  data: `for_task` (the blocked task; empty when the goal fixes a failure of the base branch's CI) and
  `plan_sha256` (the hash of the stored plan).
- `flaky-fix-auto-approved` (scope `goal`): mill approved that draft itself (see
  `auto_approve_flaky_fix` in [CONFIG.md](CONFIG.md)). Its data: `for_task` (empty for a base
  branch failure, as above).
- `flaky-fix-folded` (scope `goal`): a later flaky failure with the same cause (the same package and call path,
  or the same test file, as the open fix goal's tasks) was added to that open goal instead of drafting another.
  Its data: `task` (the goal's task it was added to), `test`, `package`, `test_file`, `call_path` and `log` (the
  last 20 lines of its output). mill prints `added to <goal> (same cause: <why>)`.

The base CI watch and the combined check write these kinds (the data fields are those of
`internal/store/eventkinds.go`):

- `base-red` (scope `none`): the base branch's CI is red at a head. Recorded once per repository root and head,
  when the watch reads it red. Its data: `branch`, `head_sha`, `checks` (the failing checks, each with `name`,
  `url`, `named` and its `tests` as `{pkg, name}` objects), `run_url` and `root`.
- `base-green` (scope `none`): the base branch's CI went from red to green. Its data: `branch`, `head_sha`
  and `root`.
- `base-rerun` (scope `none`): a re-run of the failing CI of the base branch was requested at a head. Its data: `root`, `branch`, `head_sha`, `checks` (the failing checks, each
  with `name`, `url`, `named` and its `tests` as `{pkg, name}` objects; `[]` when none) and `run_url` (the CI run
  that failed).
- `base-rerun-failed` (scope `none`): the base branch's CI failed again at a head after a re-run. Its data:
  `root`, `branch`, `head_sha`, `tests` (the tests that failed in both runs, each as a `{pkg, name}` object;
  `[]` when none) and `goals` (the fix goals drafted for them, by name; `[]` when none).
- `combined-checked` (scope `none`): a combined check finished with a result. Its data: `fingerprint`, `base`,
  `branches`, `heads`, `result` (`green` or `red`), `verdict`, `culprit`, `partner`, `with`, `failed`, `probes`,
  `log_dir` and `started_at`. `heads` maps each checked task id to the head SHA of its branch in that check
  (for example `{"g1/a": "<sha>"}`). A green event covers a task only while the task's head and the base are
  the ones it recorded. A red event covers the tasks of a green probe too: a green probe in a red combined
  check covers every task it merged at the heads and base it recorded, even when the combined check is red
  because of another branch, so a draft held for that task is no longer held by the red check.

The `task-loop` event (scope `task`) has the fields `attempt`, `kind`, `signatures` and `reason`, and
two new ones: `owners`, a map from each file of the loop to the tasks that own it (omitted when none),
and `dependency`, the task the loop waits on when one was found (omitted otherwise).

Two kinds record the uncommitted work of a task's worktree and the attempts that do not count toward
`max_attempts`. Both have the scope `task` (see [Saved uncommitted changes](GUIDE.md#saved-uncommitted-changes)
and the uncounted attempts paragraph of the Guide's plans and goals section):

- `worktree-saved` says the task's worktree had uncommitted or untracked changes, or a merge or rebase
  left halfway, when mill saved them to a patch and reset the worktree. It is written by an attempt that
  ended without committing (interrupted, timed out, over budget, a merge left halfway), and by a prepare
  or a restack that found a dirty worktree. A clean worktree writes no event. Its data: `attempt` (the
  task's highest attempt number, which names the run directory `.mill/runs/<task>/a<attempt>/`), `reason`
  (why it was saved, for example `interrupted` or `prepare found uncommitted changes`), `patch` (the
  absolute path of the patch, `.../uncommitted-<k>.patch`), `files` (the changed and untracked paths in the
  patch), `head` (the branch head the worktree was reset to) and `aborted` (`merge` or `rebase` when an
  operation left halfway was aborted first; omitted otherwise). The next implementer attempt gets the newest
  saved patch in its prompt (see the implementer prompt in the Guide).
- `attempt-uncounted` says an attempt does not count toward `max_attempts`. It is written after a failing
  verdict whose blocking verifier findings are all new (none repeats a verifier finding of an earlier attempt, by the
  repeat rule in the Guide), at most `max_attempts` times per run. Its data: `attempt` (the attempt number)
  and `reason` (for example `all 2 verifier finding(s) are new; none repeats a finding of attempts 1-2`).
- `attempt-timeout-retry` (scope `task`) says an attempt timed out and the task is retried. Its data: `attempt`
  (the attempt number that timed out), `timeout` (the time limit that attempt ran under, as a duration such as
  `1h0m0s`) and `retry_timeout` (the time limit of the retry, as a duration such as `1h0m0s`).

Flags:

- `--since <seq>` prints only the events with `seq` greater than the value (default 0, all events).
  A negative value is a usage error.
- `--goal <g>` prints the goal's events and those of its tasks. `--task <id>` prints one task's
  events.
- `--follow` keeps printing events as they are appended, until interrupted. It polls the store about
  once a second.
- `--all` prints the events of every repository in the shared store. Without it, only the events of
  the current repository are printed: those of its goals and their tasks. Events with no goal or
  task (for example `init` or the combined check) appear only with `--all`.
- `--json` is accepted for symmetry with the other commands; the output is always JSON lines.

The command is read-only. It takes no run lock and claims no task, so it is safe while `mill run`
and `mill keep` run.

To follow the events from a point, pass the last `seq` you handled:

```sh
mill events --since 0                  # every event of this repository so far
mill events --since 412                # only the events after seq 412, then exit
mill events --follow --since 412       # the same, then keep printing new events as they come
```

A tool that stops and restarts resumes the same way: it reads its last handled `seq` from its own
state and runs `mill events --since <seq>` again.
