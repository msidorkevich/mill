![mill: a watermill whose wheel is a task graph, turning tasks into branches](docs/images/mill-hero.png)

# mill

A deterministic harness that turns a goal into a graph of tasks, runs a coding agent for each
task in isolation, checks the result with your project's gate and an independent verifier, and
delivers each task as its own branch for you to review and merge in your forge.

Status: **M6 (extensions) in progress**: the single-task pipeline, goals, review, publishing, `mill keep`, `mill tui`, the herdr host, forge hooks and CI status. See [docs/PROGRESS.md](docs/PROGRESS.md).

- Requirements: [docs/REQUIREMENTS.md](docs/REQUIREMENTS.md)
- Milestones: [docs/MILESTONES.md](docs/MILESTONES.md)

## Build and test

Needs Go 1.27+ and git 2.38+.

mill resolves git once per process. A git found on PATH is used as is. On macOS, when PATH
resolves to `/usr/bin/git` (Apple's `xcrun` shim), mill asks `xcrun --find git` and runs the real
binary directly, which is faster; if that fails, it keeps `/usr/bin/git`. `mill doctor` prints
the path of the git it uses.

When mill cancels a git command (for example on Ctrl-C), it sends SIGTERM first, so git removes its
lock files (`index.lock`, `HEAD.lock`, ref locks) before it exits. A git still running after a grace
period of about 2s is killed.

```sh
make check     # gofmt, go vet, go test (zero tokens, no network)
make build     # bin/mill
make install   # go install (only from a merged main)
```

`make check` shows live progress when [gotestsum](https://github.com/gotestyourself/gotestsum) is on
your PATH. Install it with `brew install gotestsum` or
`go install gotest.tools/gotestsum@v1.13.0`. Without it, `make check` falls back to plain
`go test`. `make check JUNITFILE=report.xml` also writes a JUnit XML report (only gotestsum can
write it). When `MILL_TEST_REPORT_DIR` is set (mill sets it for gate commands, see
[Test reports](#test-reports)), `make check` writes the `go test -json` stream there as
`go-test.json`. CI installs gotestsum and uploads the JUnit XML it writes as an artifact
(`.github/workflows/check.yml`).

**Linux.** mill runs on Linux and macOS. The herdr wrapper and the tests also work under dash
(Ubuntu's `/bin/sh`), which has no job control: the herdr host starts each worker's process group
through the hidden `mill __pgrun` command instead of relying on the shell. CI runs `make check` on
ubuntu-latest and macos-latest (`.github/workflows/check.yml`). The `flaky` CI job runs
`make flaky` (`go test -count=3 -race ./...`) on ubuntu-latest to repeat the tests under the race
detector and expose flaky tests; it is not part of `make check`.

## Use

```sh
cd your-repo
mill init      # creates .mill/ (config.toml, .gitignore, runs/) and opens the shared store
mill doctor    # checks git, repo, config, database, runner, host; --json for scripts
```

`mill init` prints these lines:

```
Initialized mill in <repo>/.mill
  config.toml  created|kept
  base branch  <branch>
  profile      go|gradle|none (...)     only when config.toml is created
  .gitignore   <state>
  store        <path> (schema vN)
  runs/        ready
```

then a `Next:` line. The `store` line shows the shared store file (see `MILL_DB` below) and its
schema version. If the current branch cannot be read, a note follows the `profile` line. `mill init`
never creates a database inside the repository: the database is the shared store described next.

**The shared store.** mill keeps one database per user, shared by every repository on the machine:
`$XDG_DATA_HOME/mill/mill.db`, or `~/.local/share/mill/mill.db` when `XDG_DATA_HOME` is unset. Set
`MILL_DB` to another path to use that file instead (an absolute path; a relative one is resolved
against the repository root). Each goal records the repository it belongs to, and goal and task IDs
are unique across the store, so `mill needs --all` and `mill tui` see every repository in it. Run
files stay in each repository's `.mill/runs/`. The run lock is per repository; claims and gate
slots are machine-wide, held in the shared store.

**First use and the legacy store.** Earlier mill versions kept a database in each repository,
`.mill/mill.db`. When a command opens the shared store for the first time and the repository has a
legacy `.mill/mill.db`, mill backs the legacy file up into `.mill/backups/`, copies the backup to the
shared store and assigns its goals and tasks to this repository. Then it moves the legacy file
(with its `-wal` and `-shm` files, if any) into `.mill/backups/` as `legacy-<timestamp>-mill.db`,
so the legacy store no longer sits in the repository. It prints
`Moved <legacy> to the shared store <path> (backup <copy>; legacy store moved to <path>)` on stderr.
If the shared store
already exists and a legacy `.mill/mill.db` is still there, mill prints one notice that the legacy
store is not in the shared store and suggests `mill import`. `mill doctor` shows the same as a
`legacy store` warning. Nothing is merged until you run `mill import`.

`mill doctor` shows the shared store in a `database` line (its path, schema version and journal
mode; a missing store fails with `run mill init`) and a `legacy store` line (`none`, or the warning
above). It warns (`sizes`) when a legacy `[sizes]` block is ignored because `[models]` is set;
delete the blocks it names (see [Models](#models)).

The database is migrated forward when mill opens it. Each migration is either additive (a new
table or column that older versions ignore) or not, and the database records the newest
non-additive one. An older mill opens a newer database when its own schema reaches that
migration; otherwise it refuses with `upgrade mill`.

**Backups.** Backups of the shared store are written to a `backups/` directory next to it
(`$XDG_DATA_HOME/mill/backups/`, or the directory of `MILL_DB`), by these commands:

- **Before a migration**, when a command opens a database whose schema is older than this mill's,
  mill copies the database to `backups/mill-v<old>-to-v<new>-<ts>.db` (`<ts>` is the UTC
  time, for example `20260104T120000Z`) and then migrates. It prints one line on stderr,
  `Backed up <database> to <copy> before migrating v<old> to v<new>`. A failed backup stops the
  migration: nothing is migrated, the database stays at its old version, and the command fails
  with the cause. Fix the backups directory or free disk space, then run the command again.
- **`mill backup`** copies the shared store to `backups/mill-manual-<ts>.db` and prints the
  copy's path on stdout.
- **`mill import`** backs up the shared store to `backups/mill-import-<ts>.db` next to it, then
  copies the current repository's legacy `.mill/mill.db` into it. Goals keep free IDs; a taken
  ID gets the next goal number, with its task IDs rewritten (branch names stay). If a goal under
  a taken ID is still in flight, nothing is imported: land, finish or drop it first. On success
  the legacy file is renamed to `.mill/mill.db.imported`.

Mill keeps the newest 5 `mill-*.db` backups in the shared store's `backups/` directory, all kinds
together, by the timestamp in their names. Each new backup removes the older ones. Files in that
directory whose names carry no timestamp are left alone.

**Restore a backup.** Stop every mill process first (`mill run`, `mill keep`, `mill watch`,
`mill sync` and any other, in every repository), so none has the shared store open. Then copy the
backup over the store and remove the WAL files left beside it. With the default location:

```sh
cp ~/.local/share/mill/backups/<backup>.db ~/.local/share/mill/mill.db
rm -f ~/.local/share/mill/mill.db-wal ~/.local/share/mill/mill.db-shm
```

A backup holds the database as it was when it was taken, so tasks and events recorded after that
are gone. A restored database that is older than this mill is migrated again when it is opened,
and that migration takes its own backup first.

Set `check_cmd` in `.mill/config.toml` (your project's gate, e.g. `make check`), then write a
task file outside the checkout:

```json
{
  "id": "add-reverse",
  "title": "Add Reverse to strutil",
  "kind": "implement",
  "spec": "Add func Reverse(s string) string to package strutil. Reverse by runes, not bytes.",
  "acceptance": ["Reverse(\"abc\") returns \"cba\"", "A table-driven test covers it"],
  "checks": ["go test ./strutil/"],
  "owns": ["strutil/reverse.go", "strutil/reverse_test.go"],
  "size": "S",
  "complexity": "medium",
  "complexity_reason": "one new function, no existing callers to change"
}
```

`complexity` (`low`, `medium` or `high`; default `medium`) says how hard the task is. Together with
`size` it picks the model (see [Models](#models)). `complexity_reason` is one line of at most 120
characters saying why; `mill plan show` and `mill task show` display it. An optional `model`
(no whitespace, at most 100 characters) overrides the mapping for this task's first attempt.

```sh
mill task run --file ../add-reverse.json            # implement → gate → verify → retry
mill task show add-reverse                          # status, complexity, model, attempts (with model, reason and time per attempt), spend, findings (--json)
mill task list                                      # current work first, then blocked and failed, then the 20 newest others (--all: every task, oldest first; --status S, --json)
mill task run --file ../add-reverse.json --retry    # after editing the spec or raising a budget
mill task edit <id> [--file spec.json]              # change a pending, blocked or failed task's spec
mill task rebase <id>                                # move a pending, blocked or failed task's own commits onto its base's current tip (after a fetch of origin/<base>)
mill task rebase --no-resolve <id>                   # the same, but a conflict aborts and lists the conflicting files instead of running the resolver
mill task drop <id> -m "<why>"                       # drop a blocked task, or a pending one that never ran, and remove its worktree and branch (see Dropping a task below)
mill goal add-task <goal> --file task.json           # add a task to an approved, running, done or blocked goal (see Adding a task to a goal below)
```

`mill task list` by default shows running and claimed tasks first, then blocked and failed tasks,
both oldest first, then the 20 newest of the others. A row that a mill command holds a claim on
shows the claim in its status, for example `claimed: approve: gate, held 2m`; the holder is
`mill <command>` when it gave no activity. A running task's claim by `mill run` is not shown,
because the status already says `running`; claims by other commands, and claims on tasks that are
not running, are shown. When more tasks exist, the last line says
`… N older task(s) not shown; use --all`. `--all` lists every task oldest first, and `--json`
lists every task oldest first too, with the claim of each claimed task.

`mill task edit` opens the task's current spec (id, title, kind, spec, acceptance, checks, owns,
depends_on, size, complexity, complexity_reason, model) in `$EDITOR`, or reads `--file`. `--file`
also accepts the output of `mill task show <id> --json`: the fields that show prints and edit
cannot change are ignored and named. Running and verified tasks are refused. The id
cannot change. Dependencies of a goal task can be added (same goal, no cycles; pending, blocked or
failed tasks only) but not removed or reordered, because published stacks and branches depend on
them. If the task already has a branch, its own commits are moved onto the new base: the new
dependency's branch when that is the deepest, otherwise the usual rule. If the new dependency is
not verified yet, run `mill task rebase <id>` later. A conflict blocks the task and lists the
conflicting files. `mill task show` lists the dependencies that were added. An invalid edit prints
the problems and keeps the file.

`mill task rebase <id>` moves a pending, blocked or failed task's own commits onto its base. It
replays only the task's own commits (from its recorded start) onto the base branch's current tip,
or, for a goal task with one dependency, onto that verified dependency's branch head. It does not
clear a block from a gate that also fails on the starting point: `mill run <goal> --retry-blocked`
syncs the base itself before it retries such a task (see **Retrying a base-failing block** in the
gate notes). For a task whose dependencies have all landed, or a task
with no dependencies, mill first fetches the remote and moves the task onto the current tip of
`origin/<base>`. A task with several dependencies is restacked: its branch
is reset to its deepest dependency's branch head (or to the remote base branch tip when that
dependency landed), the other dependencies that have not landed are merged again, and its own
commits (the non-merge commits after its recorded start) are replayed on top; the commit after
the merges becomes its new starting point. It prints the old and new starting points and the next
step (`mill task run --file <file> --retry`, or `mill run <goal> --retry-blocked`). It refuses
running and verified tasks, tasks without a branch, a worktree with uncommitted changes, and
dependencies that are not verified, published or landed. On a conflict it runs the resolver once,
as described under Conflicts with the base below. A branch that already contains the new tip (or
every dependency) is reported as up to date and left alone, unless the base has moved past the tip
its unlanded dependencies are on. Then the command does not say "already up to date": it refuses,
says that the base moved and that the dependencies are not on it yet, and names
`mill run <goal> --retry-blocked` to restack them onto the base and retry.

**Conflicts with the base.** `mill sync`, `mill keep`, `mill run <goal> --retry-blocked` and
`mill task rebase` all move a task's own commits onto its new base the same way. On a conflict
each runs the resolver agent once: role `resolve`, or `keep-resolve` under `mill keep`. Then the
gate and the verifier check the result, and the task gets its former status back: verified, or
published again with a re-publish. Only a resolver or verification failure blocks the task, with
the resolver's summary as the reason. A resolver run counts against the task's budget, and a
second conflict in the same move blocks the task. `mill task rebase --no-resolve <id>` does not
run the resolver: a conflict aborts, leaves the branch unchanged and lists the conflicting files,
as it always did.

**Dropping a task.** `mill task drop <id> -m "<why>"` gives up a task for good. `-m` is required
and says why; without it the command is a usage error (exit 2). It accepts two kinds of task:

- a **blocked** task (`mill task show` gives the reason), including one you rejected with
  `mill review reject`;
- a **pending** task that never ran an attempt.

It refuses the others and names the next step. A pending task that has run an attempt may be
queued to run again: wait until it is blocked, then drop it. A running task: stop it first. A
verified or published task: request changes on it or merge it instead. A failed task: retry it,
and drop it if it ends blocked. A landed task has nothing to drop, and a dropped task is already
dropped. A task with a dependent that is neither landed nor dropped is refused, and the message
names those dependents: drop or land them first, so drop the end of a chain before its start.

A dropped task's worktree is removed and its local branch deleted, and mill prints each removal
(`removed worktree <path>`, `deleted branch <name>`). A task that never ran has neither, and mill
prints `<id> never ran: no worktree or branch to remove`. The task's status becomes `dropped` and
the reason is kept. If removing the worktree or deleting the branch fails after the task is dropped,
mill prints the command that finishes the step (for example `git -C <root> worktree remove --force
<path>` or `git -C <root> branch -D <name>`) and exits 1; the task stays dropped.

`dropped` counts as finished (its mark in `mill goal graph` is `–`, see below): a dependent of a dropped task
no longer waits on its work, and `mill goal list` counts it among the finished tasks. `mill sync`
marks a goal landed when every one of its tasks is landed or dropped, so dropping the last
unfinished task lets `mill sync` land the goal.
After a drop of a goal task, mill prints `Next: mill sync`.

Example: goal `g38` had a rejected task, `g38/tests-write-executables-safely`, that the new goal
`g43` replaces. The rejected task stays blocked and, while it is not finished, the goal cannot
land. Drop it with the reason, check the goal, then sync:

```sh
mill review reject g38/tests-write-executables-safely -m "replaced by g43"   # block the rejected task (if it is not already)
mill task drop g38/tests-write-executables-safely -m "replaced by g43"      # remove its worktree and branch; it is dropped
mill goal show g38                                                           # the dropped task counts as finished in TASKS
mill sync                                                                    # every task is landed or dropped: g38 is marked landed
```

A verified task is a branch `mill/t/<id>` in a worktree outside your checkout; mill prints the
command to review its diff. mill pushes only `review/<task>` branches, on `mill review approve`, and never touches `main`.

### Test reports

Test results come from structured reports. The one exception is a fallback for commands that
wrote no report: triage still recognises `go test` failure lines in the command's log (see
**Triage** below); no other tool's text output is parsed. Every gate command gets the environment variable `MILL_TEST_REPORT_DIR`: the path of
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

- Triage (see **Triage** below) uses them to find the failed tests. The failing tests on
  the task's head are compared with those on its starting point. The failing tests of the re-runs
  are compared too: when the first run and the re-run of a command fail on different tests, a third
  run decides what is flaky. A test that fails in the third run and in one of the earlier two is a
  real failure; if the third run passes, or none of its failing tests failed before, the command is
  flaky.
- When the gate passes, mill uses them to name the skipped tests among the test skips the task added
  (see **Skipped tests** below). The names are stored in the `skipped-tests` event and appear in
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

mill's own `make check` already does this, with or without gotestsum (see
[Build and test](#build-and-test)).

### Toolchain profiles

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
| `verify_hint` | how the verifier should verify the project's changes | the verifier prompt |
| `broad_checks` | rules (`pattern`, optional `except` regexps) matching commands that check the whole project | `mill plan` and `mill plan show` warn about a task check that matches while `check_cmd` already covers it |
| `covering_checks` | rules (`pattern`, optional `except`) matching commands that cover a task's checks | the same plan warning: a `check_cmd` that matches covers the task checks |
| `rerun` | one table: `match` (a regexp with a named group `args`), optional `except`, and `cmd`, a template with `{tests}` and `{args}`; optional `test`, a per-test template with `{test}`, and `module`, a per-module template with `{module}` | the task gate's triage (re-run and base check), the publish, sync and keeper restack gates' re-run, and `mill keep`, to re-run only the failed tests of a command |
| `skip_patterns` | tables with `files` (git pathspec globs), `pattern`, `comments`, and optionally `declarations`, `not_methods`, `next_declaration` | the skipped-test check on the task's added lines |
| `gate_env` | `NAME=VALUE` entries | set for every gate command |
| `env_allow` | extra environment variable names | kept for workers and gate commands, on top of the built-in allowlist |
| `doctor_cmds` | commands | `mill doctor` runs each and shows the output; a failing command fails the check |
| `ignored_paths` | paths such as `build/` | `mill doctor` warns when git does not ignore them |
| `spare_processes` | regexps of process command lines | the leftover-process reaper after a gate command: a matching process (such as a build daemon) is neither killed nor reported |
| `agent_env` | `NAME=VALUE` entries, e.g. `["GOFLAGS=-p=2"]` | set for the implementer, verifier and fixer processes (not for gates; use `gate_env` for those). Empty means none |

`build_outputs` (not part of a profile, not written by `mill init`) lists git-ignored build output
paths that the owns check, gate reuse and the dirty and unchanged-worktree checks ignore.

**Built-in profiles.** `internal/profile` embeds two profiles, `go.toml` and `gradle.toml`. Each is
a plain list of top-level config keys:

- `go` sets `narrow_check` (`go test -run 'TestName' ./pkg/`), `verify_hint`, `broad_checks` and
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


### Plans and goals

A goal is a request broken into tasks with dependencies. Let the planner agent write the plan
from a goal text, or write it by hand (see `docs/examples/plan-todos.json`: a `goal`, optional
`assumptions`, and `tasks` that each have `id`, `title`, `kind`, `spec`, `acceptance`,
`checks`, `owns`, `depends_on` and `size`, plus `complexity`, `complexity_reason` and an optional
`model` override, as in a task file):

```sh
mill plan "add a --json flag to list"   # the planner writes a plan; creates draft goal g1, prints the planning cost
mill plan --file plan.json      # validate, create draft goal g1; prints every problem and creates nothing if invalid
mill plan show g1               # a Graph: task tree, then tasks in dependency order with complexity, model and estimated cost; checks are untrusted until approved (--json, --color)
mill plan edit g1               # edit in $EDITOR (default vi); or: mill plan edit g1 --file plan.json
mill plan approve g1            # create the goal's tasks; the plan can no longer be edited
mill goal add-task g1 --file task.json   # add one task to an approved goal; depends_on may name the goal's tasks
mill plan discard g1            # delete a draft goal you no longer want (only a draft without tasks)
mill goal list                  # ID, STATUS, TASKS (finished/total; dropped tasks count as finished), TOKENS, COST, TITLE (--json)
mill goal show g1               # tasks in plan order with status, dependencies, attempts, spend (--json)
mill goal graph g1              # the task graph as a tree, each task under the dependency it continues (--mermaid for a Mermaid flowchart, --color)
mill run                        # one scheduler: run every approved goal and queued single task
mill run g1                     # same scheduler, only goal g1's tasks, in dependency order
mill run g1 --retry-blocked     # after fixing the cause: blocked and failed tasks go back to pending
                                # (a running scheduler of g1 takes the retry up instead)
mill run g1 --wait-on-limit     # on a usage limit, wait for the reset (wall clock, polled every 30s) and continue instead of stopping
mill run g1 --no-watch          # exit after the summary; by default every mill run watches all unlanded goals with published or approved verified tasks until they land (watch_after_run)
mill watch [g1|g1/a]            # running attempts: task, attempt, role, elapsed, tokens, cost, latest action; tasks a command holds a claim on; redraws every 2s (--once, --interval 5s)
mill review                     # verified and published tasks, oldest first: ID, STATUS, ATTEMPTS, COST, TITLE, BRANCH, CI (--json)
mill review show g1/a           # spec, acceptance, last verdict and gate, attempts, cost, branch, CI, diff stat, skipped tests added (--diff, --json)
mill review changes g1/a -m "text"   # operator comments (blank line = one finding) for the next attempt; task goes pending (or --file)
mill review reject g1/a -m "why"     # block the task; its non-landed descendants go on hold
mill review approve g1/a        # publish: one squashed commit force-pushed (with lease) to review/g1/a on the remote
mill review approve --goal g1 [--no-combined] [--ci-probe]   # approve every verified task, parents first; children of unpublished parents are queued; tasks already published with no new changes are skipped with a note; --ci-probe publishes only when CI is green on the goal's tasks merged together (see Reviewing)
mill review waves [--goal g1] [--json]   # open review branches in merge rounds (round 1 merges now, later rounds after their parent) and approvals queued behind them (--json: mill/review-waves@1)
mill needs [--all] [--goal g1] [--json]   # what waits for you, one line each: goal, task, what to do, command (approve a plan or task, sent-back, blocked, failed or stuck tasks, merges to make on the forge, stale merge checks or no-watch goals, notes PRs); read-only (--all: every repository in the shared store; --json: mill/needs@1)
mill events [--follow] [--since <seq>] [--goal g1] [--task g1/a] [--all]   # the event log as mill/event@1 JSON lines, one per event; resume with --since <last seq>; read-only (--all: every repository in the shared store)
mill sync                       # after merges on the forge: mark landed, restack, re-gate and re-publish children (--json)
mill hook run g1/a [--event publish|update|status]   # re-run a published task's on_publish, on_update or status hook (default: publish until one succeeded, then update)
mill clean                      # remove worktrees and local branches of landed tasks (--remote, --dry-run)
mill stats models               # first-pass rate, avg attempts and avg $ by size, complexity and first-attempt model (--json)
mill stats goals                # implementer, verifier and keeper cost per goal, with restacks, combined checks, CI fixes and operator interventions (--json)
mill stats ops [--goal g1] [--json]   # operator interventions per goal by kind, or the interventions of one goal (--json: mill/stats-ops@1)
mill backup                     # copy the shared store to backups/mill-manual-<ts>.db next to it and print its path (keeps the newest 5)
mill import                     # back up the shared store, merge this repository's legacy .mill/mill.db into it, print each goal's ID (g3 -> g64), rename the legacy file to .mill/mill.db.imported (see below)
```

A command that has to migrate the database first backs it up; see **Backups** under Use for the
copy's name, retention and how to restore it.

**Discarding a draft.** `mill plan discard <goal>` deletes a draft goal you no longer want. It
accepts only a draft goal with no tasks; it prints `discarded draft goal <goal>`. A goal that has
been approved (`mill plan approve` creates its tasks) or that has tasks is refused: the message says
to drop its unfinished tasks instead, and to see its tasks with `mill goal show <goal>`. An unknown
goal fails and lists the existing goals with `mill goal list`. The goal's earlier events stay in the
event log.

**Adding a task to a goal.** An approved plan can no longer be edited, but
`mill goal add-task <goal> --file task.json` adds one task to it. It accepts a goal that is
`approved`, `running`, `done` or `blocked`. A `draft` goal is refused: change the draft with
`mill plan edit <goal>` instead. A `landed` goal is refused too: plan a new goal for more work.

The task file has the same format as for `mill task run --file` (unknown fields are errors, `size`
defaults to `S` and `complexity` to `medium`), plus `depends_on`: the ids of tasks in the same goal,
written without the goal prefix (`"depends_on": ["a"]` for `g1/a`). The id must not be used by
another task of the goal. Each dependency must be a task of the goal that is not dropped (a dropped
task never runs; remove it from `depends_on`); an unknown dependency, a dependency on the task
itself and a cycle are refused. A dependency that has already landed is no dependency for the
branch: the new task starts from the base branch, which contains its work. A refused add exits 1,
prints the reason on stderr and changes nothing.

The task is added as `pending` in the goal's plan (`mill plan show`, `mill goal show`,
`mill goal graph` list it), and its `checks` count as approved like those of the plan approved with
`mill plan approve`. A `done` goal goes back to `approved`, so the next `mill run <goal>` runs the
new task. mill prints:

```
added task g1/d: Write d.txt
depends on: g1/b
warning: tasks "a" and "d" own overlapping paths: a.txt
goal g1 moved from done back to approved
Next: `mill run g1`
```

`depends on: none` when the task has no dependencies. Each `warning:` line is a plan warning
(the same as `mill plan` prints) about the new task, for example `owns` that overlap with an
unfinished task or checks that do not cover the task; warnings never stop the add. The
`moved from done back to approved` line appears only for a done goal. The `Next:` line follows the
scheduler (see the scheduler scope under `mill run` below): with no scheduler running it is
`` Next: `mill run g1` ``; when a scheduler for this goal, or one for every goal (`mill run` without
a goal), holds the repository it says the running scheduler (with its pid) picks the task up and to
follow it with `mill watch`; when a scheduler for another goal or a single task holds it, it says
`` Next: `mill run g1` after that scheduler ends `` and names that scheduler's pid and goal or task.

`mill watch` also lists tasks that a mill command holds a claim on without running them (for
example `mill review approve` while it gates, or `mill task edit`), one line each: the task, the
command and pid holding it, what it says it is doing (`-` when it says nothing) and how long it
has held the claim, for example `g1/a  claimed by review approve (pid 4242): approve: gate  held 1m`.

`mill watch` shows each running attempt's stage. A task being run (`mill run`, `mill task run`)
that is waiting for a gate slot (see `max_parallel_gates` below) shows the stage
`waiting for gate` with no detail; once its gate starts, the stage is `gate` and the detail is
the newest gate log's last line. A task whose gate is holding back for the machine load shows the
stage `waiting for load` the same way (see **Machine load and memory** below).
Gates that `mill sync` and `mill keep` re-run after restacks
are not listed there. They run on the configured host (`host.kind`), as `mill keep`'s do, rather
than as plain hidden processes; so do the gates of `mill task rebase`'s restore.

`mill plan` and `mill plan show` warn when a task's `checks` match a `broad_checks` rule while
`check_cmd` matches a `covering_checks` rule (see [Toolchain profiles](#toolchain-profiles)): the
gate runs those tests anyway, so the task check should be narrow, as `narrow_check` shows. With the
`go` profile that is a whole-package `go test` without `-run` while `check_cmd` runs
`go test ./...` or `make check`. Without these keys there is no warning. The warning does not stop
the plan from being created.

`mill plan` and `mill plan show` also warn about parallel tasks that share a test package: for each
pair of tasks with no dependency path between them, when both own test files of the same Go package
(a `_test.go` glob) or the same Gradle module (a `src/test` glob), the warning reads
`tasks "<a>" and "<b>" can run in parallel and both own test files of package <pkg>; make one
depend on the other`. Their tests would be changed side by side and can break each other, so add
the dependency, or narrow `owns` so one task does not own the other's test files. This warning is
built in and needs no profile key.

When a plan has such broad-check warnings, `mill plan` sends them back to the planner once, asking
it to narrow only those checks. The revised plan is kept if it validates; otherwise the first plan
is kept. Planning cost counts both planner calls. `mill plan` prints `The plan was revised once for
broad task checks.` when the revised plan is kept, or `The planner's revision for broad task checks
was rejected; kept the first plan:` followed by the reasons when it is not, and then prints the
warnings that remain. No revision happens when the plan has no broad-check warnings, or when the
toolchain keys (`broad_checks` and `covering_checks`) are unset.

`mill plan` and `mill plan show` also warn when a task depends on another task and their `owns`
overlap only on test files, for example `b depends on a but they share only test files (...)`:
consider moving the shared test into its own task. The warning does not stop the plan. This check
is Go-specific and not driven by a profile: it counts an overlap as test files only when both
overlapping `owns` patterns end in `_test.go`, so it never fires for other languages.

`mill plan` and `mill plan show` also warn when an acceptance criterion asks to change a path that
another task owns (for example `Update internal/x.go` or `internal/x.go documents ...` when task b
owns `internal/x.go` and the criterion's task does not). Merely mentioning the path does not warn,
so a criterion that only reads a file or names it as a fixture is fine.

`mill plan show` prints a `Longest chain` line after the estimated cost: the dependency chain that
takes longest, with its task ids in order and its estimated duration. A task's estimate is the
median duration of past implementer attempts of the same size, complexity and model, plus the
median gate duration. When every task has an estimate, the chain with the longest estimated
duration is shown. When some task has none, the chain with the most tasks is shown, with an unknown
duration. `--json` carries it as `longest_chain` (`ids`, `estimate_ms`, `null` when unknown).

`mill goal graph g1` draws the task graph as a tree, one row per task: tree art, the status mark,
the task id and its status, then any `⇐ joins` or `+ waits for` note, and the counts by status
after the tree. The statuses are `pending`, `running`, `verified`, `published`, `landed`, `blocked`,
`failed` and `dropped`; a dropped task is one `mill task drop` gave up for good.

A running task shows its phase: `running (prepare)`, `running (implement)`, `running (gate)`,
`running (waiting for gate)` or `running (verify)`. The implement, gate and verify phases have
their own mark and colour (`●` implement, `◐` gate, `◑` verify), so phases differ without colour.
`mill plan show`, `mill goal graph` and the dashboard's task tree show the same labels; `--json` carries the phase as `phase`.

The tree is built from the dependencies as follows:

- **Transitive reduction.** A dependency that another dependency of the same task already implies
  is left out. If `c` depends on `a` and on `b`, and `b` depends on `a`, the edge from `c` to `a`
  is not drawn: `b` already implies it.
- **Primary parent.** Each task hangs under one of its remaining dependencies, its primary parent:
  the one with the longest chain of dependencies behind it (ties go to the earlier task in the
  plan). Following primary parents from a root down to the deepest task gives the goal's longest
  chain, the critical path, so the critical path runs straight down the tree.
- **Joins.** When all remaining dependencies of a task hang under the same task, the task is a
  join: it is drawn as a child of that task with `▶` in its connector (`├─▶`, `└─▶`), after its
  siblings, and `⇐ joins` names the dependencies it gathers.
- **Waits for.** Any other remaining dependency is listed after `+ waits for`, but only while it is
  not yet verified, published or landed. A dependency that is verified, published, landed or dropped
  is never listed, so a dropped task stays hidden too.

The mark and status are coloured by status, and the marks are:

| Mark | Status | Colour |
|------|--------|--------|
| `✔` | `landed` | green |
| `◆` | `published`, `verified` | blue |
| `●` | `running` | yellow |
| `○` | `pending` | grey |
| `✖` | `blocked`, `failed` | red |
| `–` | `dropped` | dim |

A `+ waits for` name that is blocked or failed is red as well.

Colour is used when stdout is a terminal. `--color` forces it when stdout is not a terminal (a pipe
or a file). `NO_COLOR` set to any non-empty value turns colour off, even with `--color`, and the
output is then plain text.

A diamond, where `d` depends on `b` and `c`, and both depend on `a` (`d` is a join under `a`):

```
✔ a      landed
├─ ◆ b   verified
├─ ● c   running
└─▶ ○ d  pending  ⇐ joins b, c
4 tasks: 1 landed, 1 verified, 1 running, 1 pending
```

A fan-in, where `restack-resolve-e2e` depends on `keep-uses-engine`, `rebase-reprepare-resolve` and
`restack-engine`. Its edge to `restack-engine` is implied by `keep-uses-engine`, so it is left out,
and its primary parent is `keep-uses-engine`. It waits for `rebase-reprepare-resolve`, which is still
pending. `restack-engine` has landed, so no task waits for it:

```
✔ restack-engine                landed
├─ ○ sync-uses-engine           pending
│  └─ ○ keep-uses-engine        pending
│     ├─ ○ restack-resolve-e2e  pending  + waits for rebase-reprepare-resolve
│     └─ ○ readme-resolve-path  pending  + waits for rebase-reprepare-resolve
└─ ○ rebase-reprepare-resolve   pending
6 tasks: 1 landed, 5 pending
```

`mill plan show g1` prints the same tree under a `Graph:` heading, indented by two spaces, before
the task list. It follows the same colour rules: `--color` forces colour, and `NO_COLOR` turns it off.

A task moves between statuses only along the allowed transitions below. Writing a task's current
status again is always allowed. Any other change is refused with an error that names the task and
both statuses, and the task is left unchanged.

| From | Allowed to |
|------|------------|
| `pending` | `running`, `blocked`, `dropped` |
| `running` | `pending`, `verified`, `failed`, `blocked` |
| `verified` | `running`, `published`, `landed`, `blocked`, `pending`, `failed` |
| `published` | `running`, `verified`, `landed`, `blocked`, `pending` |
| `blocked` | `pending`, `running`, `verified`, `published`, `failed`, `dropped`, `landed` |
| `failed` | `pending`, `running`, `blocked` |
| `landed` | none |
| `dropped` | none |

`mill goal graph g1 --mermaid` prints the same graph as a Mermaid flowchart, one node per task
coloured by status, which GitHub renders when pasted into a ` ```mermaid ` block:

```
flowchart TD
  a["a<br/>landed"]
  b["b<br/>verified"]
  c["c<br/>running"]
  d["d<br/>pending"]
  a --> b
  a --> c
  b --> d
  c --> d
  classDef landed fill:#2da44e,stroke:#1a7f37,color:#ffffff
  classDef verified fill:#1b998b,stroke:#137a6f,color:#ffffff
  classDef running fill:#f2cc60,stroke:#bf8700,color:#000000
  classDef pending fill:#d0d7de,stroke:#8c959f,color:#000000
  class a landed
  class b verified
  class c running
  class d pending
```

`mill sync` fetches the remote and marks each published task landed when its published commit
is in `<remote>/<base_branch>` (method `ancestor`), a commit there has the same patch (`patch`,
after a squash or rebase), or a commit there carries its `Mill-Task: <id>` trailer (`trailer`).
A verified or published single-dependency task whose parent landed is rebased onto
`<remote>/<base_branch>`; one whose parent got new commits is rebased onto the parent's new
head. The gate is re-run (not the verifier) and published tasks are re-published with the lease.
A conflict runs the resolver once (see Conflicts with the base). A failed resolution or a red gate
blocks the task with the summary or the failing commands, leaving its branch as it was. A fan-in task whose dependencies moved or landed is restacked like `mill task rebase` does
(onto its deepest dependency, or the remote base branch once that landed, with the other
dependencies that have not landed merged again); a conflict runs the resolver once, as described
under Conflicts with the base. A goal whose tasks have all landed becomes `landed`.

A task that changed after the sync decided its action (it landed, moved, or a dependency changed)
is left alone for that pass. The sync prints `<id>: skipped: <reason>` for it, and the next sync
decides it again. `mill sync --json` lists these tasks as `skipped`, each `{"task_id", "reason"}`
(an empty list when none). A task that lands (or is dropped) while the sync is already acting on it
may instead print `<id>: landed during the pass; skipped` (or `dropped`); it is not listed under
`skipped`.

`mill run` with no argument runs every approved goal and every queued single task under one
scheduler per repository; `mill run <goal>` does the same for one goal only. The scope matters
for new work: a scheduler started with `mill run <goal>` runs only that goal, and picks up tasks
added to it with `mill goal add-task` while it runs. A scheduler started with `mill run` without a
goal runs every approved goal, so it also picks up goals approved with `mill plan approve`, tasks
added to any goal with `mill goal add-task` and tasks queued with `mill task run` while it
runs; `mill task run` joins the scheduler and waits for its task's result (same exit codes as
before). If no scheduler is running, `mill task run` starts one for that task. The scheduler
starts a task once all its dependencies are verified, and never runs two tasks whose `owns`
overlap together; both limits apply across all goals. `max_parallel` (default `2`) counts agents
only: at most that many tasks run an agent at the same time, and a task in its gate holds no agent
slot, so another task can run its agent meanwhile. `max_in_flight` caps the tasks started and not
yet finished, whether they run an agent or sit in a gate. Unset, it is `max_parallel +
max_parallel_gates` (3 with the defaults); it must be at least `max_parallel`. Gates are limited
separately by `max_parallel_gates` (see gate slots below). Each task gets the branch
`mill/<goal>/<task>`, built on its dependencies' branches. When every task is verified the goal
is `done` (exit 0). When a task blocks or fails, the others continue; the goal then ends
`blocked` with a reason naming the stopped tasks and the ones waiting on them (exit 4). Ctrl-C
lets running tasks stop, returns them to pending and leaves the goal blocked; run `mill run g1`
again to continue. A task reopened during a run (by the merge check, or by `mill review changes`
on a verified task) goes back to pending and runs again in the same run; its dependents wait for
it and start from its re-verified head. A dependent that is already running on the reopened task's
old head is interrupted: its agent is stopped and mill logs `<task>: interrupted: dependency <dep>
was reopened; restarting it on its new head`. It is then requeued, not blocked: it goes back to
pending with the reason `requeued: dependency <dep> was reopened`, a `task-requeued` event is
recorded, and it logs `<task>: pending: requeued: dependency <dep> was reopened`. Its branch is
rebased onto the reopened task's new head, and it starts again once that dependency is verified.

Dependents that already ended on the old head are requeued and rebased onto the new head in the
same way. A dependent that ends blocked or failed after a dependency was reopened, or after its
head moved, is requeued instead of staying stopped (a run stopped by a rate limit or an expired
login is not). A verified dependent whose branch lacks the reopened task's new head goes back to
pending, and mill logs `<task>: dependency <dep> was reopened and its new head is not in <task>'s
branch`. Published and landed dependents are left alone.

`start_children_on` in `.mill/config.toml` accepts only
`"verified"`; any other value fails at load with `start_children_on = "published" is not supported
yet; use "verified"`.

`owns_policy` in `.mill/config.toml` sets what happens when an attempt changes files outside the
task's `owns` (a task with empty `owns` is never restricted):

- `"warn"` (default): mill records an `owns-outside` event and the verifier is given the list; it
  passes the task only if the spec or acceptance criteria require each file.
- `"enforce"`: each such file becomes a mill finding for the next attempt and the gate does not run
  for that attempt.
- `"off"`: no check.

**Files named in requests.** A file outside `owns` that a request names (see `mill review changes`
above) is exempt from the owns refusal under `warn` and `enforce`: it is recorded in the
`owns-outside` event, listed under `requested`, and the attempt is not refused for it.

**Gate-required files.** A change outside `owns` that the gate needs (the task's checks or `check_cmd`
fail without it) is not a send-back when it is the file's only problem. The verifier reports it with
`gate_required`, and the verdict passes with a note: mill records an `owns-gate-required` event (the
attempt, the files and the findings) and logs `<task> a<n> verdict   note: <files> changed outside
owns; the gate needs it`. The implementer must keep such a change minimal and explain it in its
summary, which mill uses as the commit message: name the file and say why the gate needs it. A file
that another unlanded task of the goal owns is not exempt; it stays a sibling-owned file (see below).

**Files owned by a dependency.** A task's dependencies and dependents, direct or transitive, do
not count as its siblings (below), so editing a file they own does not by itself fail the attempt.
This is an exemption from the sibling-owned-file rule only: the file is still outside the task's
`owns`. Under `warn` the edit is recorded in the `owns-outside` event and the verifier is given it.
Under `enforce` it fails like any other outside-owns file. A file that a sibling also owns is
still a sibling-owned file.

**Files owned by a sibling.** Under `warn` and `enforce`, a changed file outside the task's `owns`
that another unlanded task of the same goal owns (not a dependency or dependent) is treated as a
sibling-owned file. Under both `warn` and `enforce` the
attempt fails at once, without running the gate or the verifier, and each such file becomes a
finding for the next attempt. The finding names the owning task and the revert command, for example
`changed a file owned by task g1/b; revert it with git restore --source <sha> -- a.go (delete it
instead if the task created it), or edit the task to widen its owns`. A file owned by a task that
already landed, or by no task, is an ordinary outside-owns file. `mill review show g1/a` lists each
`owns-outside` file with its owner, as `owns-outside: a.go (owned by g1/b)`, so you can see which
task the change belongs to. Under `off` there is no check and no owner is shown.

**One gate engine.** Every gate goes through the same engine: the task gate (`mill run`,
`mill task run`), the merge check, the gates that publishing, `mill sync` and `mill keep` re-run
after a restack, the gates of `mill task rebase`'s restore, and the `mill keep` combined check.
The gates of `mill sync` and `mill task rebase`'s restore run on the configured host (`host.kind`),
as `mill keep`'s do, rather than as plain hidden processes. The engine's steps come in this order:
reuse (a tree that already passed is not run again), slot (wait for a `max_parallel_gates` slot), run,
leftovers (stop the processes the gate left behind), result (record the gate's result), pass record
(store a pass for later reuse) and triage of a failure. Each caller uses only the steps that apply
to it:

- The task gate uses all of them.
- The publish, sync and keeper restack gates re-run their failing commands once, narrowed by the
  `rerun` rule as in task triage, and record a `gate-flaky` event when a command passes on the
  re-run (`mill sync` also prints `<task> sync gate flaky (passed on a re-run): ...`). They do not
  check the starting point, so a failure that repeats counts against the restacked branch.
- The merge check only takes a slot, runs and handles leftovers, and acts on the outcome itself
  (see Merge check below): it never reuses a pass, records none and does not triage.
- The combined check never reuses or records a pass and does not triage; it has its own single
  re-run (see Combined check below).

**Gate order.** The task gate (`mill run`, `mill task run`) runs the task's own `checks` first and
`check_cmd` after them. When one of the task's checks fails, `check_cmd` does not run: the gate
result records it as skipped (its reason is `skipped: a task check failed`), and a skipped command
never counts as passed, so it is never reused (see gate reuse). Triage gives a skipped command its
run only when every failing task check passes on its re-run; then it runs in the same slot and is
triaged like any other command. A task with no `checks` runs `check_cmd` alone.

**Triage** applies to the task gate (`mill run`, `mill task run`) in full. When its commands fail,
mill triages them before handing them to the implementer (not when no checks are configured, and
not when the run was interrupted):

1. Re-run (`gate_rerun = true`, the default): only the failed commands run once more (logs under
   `.mill/runs/<task>/a<n>/rerun/`). If they all pass, the gate passes, mill records a
   `gate-flaky` event and the verifier is told which commands were flaky, so it fails the task if
   the change itself could make them nondeterministic. When the command matches the profile's
   `rerun` rule (see [Toolchain profiles](#toolchain-profiles)), only its failing tests run again.
   The rule is the `go` profile's for `go test` commands, the `gradle` profile's for Gradle test
   and check tasks, or any rule of your own, with the optional `test` and `module` templates for
   per-test and per-module runs. When the failures are not named tests (a package failed), or no
   rule matches, the whole command runs again.
2. Base check (`gate_check_base = true`, the default): the commands still failing run in a
   temporary detached worktree at the task's starting point, with the same environment and
   timeout (logs under `a<n>/base/`); the worktree is removed afterwards. The same `rerun` rule
   narrows that run to the failing tests, and falls back to the whole command as step 1 does.
   - Mill then compares each command's head and starting-point results. When each side has
     failing tests, taken from its [test reports](#test-reports) (any language: `go test -json`
     or JUnit XML) or, for a command that wrote no report, from `go test` failure lines in its
     log (a Go-specific fallback that is in mill's code, not in a profile), it compares the failing
     tests rather than the whole command: the task caused the failure only if some test fails on
     the task's head and not on the starting point. Otherwise it compares whole commands: the
     task caused the failure only if the command passes on the starting point.
   - If the task caused none of the failures, it is blocked in the gate phase with a reason
     naming the commands. That means every one of them also fails on the starting point and, when
     failing tests are known, no test fails only on the task's head. Mill records `gate-base-failing`
     and makes no further attempt; fix the commands on the base branch, then
     `mill run <goal> --retry-blocked` (`mill task run --file <file> --retry` for a task without a
     goal).
   - Otherwise the failures become findings and the attempt is retried. A command that passes on
     the starting point gets a finding saying the task's changes cause it. A command
     with tests failing only on the head gets a finding saying the task's changes cause those
     tests to fail; it also lists the tests failing on the starting point as not the task's
     fault. Any other command that also fails there gets a finding saying it is not caused by
     the task and should not be fixed.
   - If the base worktree cannot be created or the commands cannot run there, mill logs a warning
     and uses the plain gate findings.

Set either setting to `false` to skip that step.

**Retrying a base-failing block.** A task blocked with `gate-base-failing` is not retried until the
base is fixed, and the retry does not spend an implementer attempt to find out. `mill run <goal>
--retry-blocked` first syncs the base for that task: it lands the dependencies the forge reports
merged, restacks its unlanded dependencies onto the base branch (parents first), moves the task onto
them or onto the base tip as `mill task rebase` does, and then re-runs, in a temporary worktree, the
gate commands that failed on the task's starting point, on its new starting point. The log says
`<task>: gate passes on main at <sha>; retrying it` when they pass, and the task is retried with its
gate and attempts as usual. When they still fail, the task stays blocked without an attempt, with
the reason ``gate command(s) `go test ./...` still fail on main at 1a2b3c4d; fix it on main, then
mill run g1 --retry-blocked``. The same block names the next step when a restack cannot happen, for
example `dependency g1/a of g1/b is pending, so it cannot be restacked onto main; run it first, then
mill run g1 --retry-blocked`.

**Stacking on a sibling.** A task whose failure is caused by a sibling's work is stacked on that
sibling instead of failing. Two cases qualify: its gate fails only in tests that a single sibling
owns (every failing test is in a file that sibling owns), or its attempt is refused only for files
that a single sibling owns (see Files owned by a sibling above). The sibling becomes a dependency
of the task, the attempt is not counted, and mill records a `task-stacked` event (with the sibling,
the cause `gate` or `owns`, the tests or files, and the reason). The log line reads
`<task> a<n> stack     onto <sibling>: <reason>`, for example
`g1/b a2 stack     onto g1/a: the failing test(s) TestParse are in parse_test.go, which task g1/a owns`.
For an owns refusal, mill first restores the sibling's files on the task's branch to the starting
point and commits that, so the branch leaves them alone. The task then goes back to pending with
the status `stacked on g1/a: waiting for it to be verified` (or `stacked on g1/a: rebasing onto it`
when the sibling is already done). Once the sibling is verified, the scheduler logs
`g1/b: stacked on g1/a; rebasing onto it` and the task starts again on its rebased branch, with its
gate run again. If that rebase cannot happen in the run, the task is blocked with the reason
`stacked on g1/a but it could not be rebased onto g1/a: no rebase is available in this run; run mill task rebase g1/b`.
A task is never stacked on a sibling that depends on it, on a dropped task, on a task it already
depends on, or when another task of the goal (the task itself included) also owns the file.

**Loop blocks.** A task whose attempts repeat is blocked at once, instead of spending its remaining attempts. Each
failed attempt is recorded with its signature: the failing tests of a gate failure, or the refused
files of an owns refusal. Mill blocks the task in any of three cases:

- Repeat: the last two attempts have the same signature.
- Alternation: of the last two attempts, one is an owns refusal on a file F and the other is a gate
  failure whose failing tests all live in F's test file.
- Returning alternation: the last three signatures are A, B, A, where one of A and B is an owns
  refusal and the other is a gate failure. Any gate failure counts, even in unrelated tests.

Mill records a `task-loop` event and the log line `<task> a<n> loop      <reason>`, and the task is
blocked with that reason. For every loop the reason says what repeats and names both fixes: widen
`owns` with `mill task edit <id>`, or order the tasks by making the blocked task depend on the one
that owns the files. Signatures are kept across all of a task's runs, so
`mill run <goal> --retry-blocked` does not clear a loop block on its own: after a retry, the next
failed attempt that completes one of these cases blocks the task again.

**Gate niceness.** `gate_nice` in `.mill/config.toml` runs every gate command under
`nice -n <value>`, so gates yield the CPU to your editor and running agents. The default is `10`
on macOS and Linux and `0` elsewhere. Set `gate_nice = 0` to disable it; a negative value is
refused. `mill doctor` has a `gate_nice` check: it reports `without nice` when the value is 0,
and fails when the value is above 0 but `nice` is not on `PATH`, naming the fix (install `nice`
or set `gate_nice = 0`).

**Who runs check_cmd.** `implementer_runs_check` in `.mill/config.toml` (default `false`) says
whether the implementer, fixer and resolver agents run `check_cmd` themselves before they finish.
When it is `false`, they run the task's `checks` and the tests of the packages they changed, and
only the gate runs `check_cmd`. When it is `true`, they run `check_cmd` too.

**Gate start failures.** When the host cannot start a gate command, mill retries the start once on
the same host. If that fails too, on a host other than exec the command runs on the exec host
instead, and the gate's note says so (for example
`herdr could not start it (twice: ...); ran on exec`). If the exec host also fails, the gate fails
and reports both errors. On the exec host there is no fallback: the command fails after the retry.
A failed start never ran the command.

**Gate slots.** `max_parallel_gates` in `.mill/config.toml` (default `1`, at least `1`) sets the
size of a machine-wide pool of gate slots: at most that many gates run at the same time across all
mill processes on the machine, in every repository, because the slots are held in the shared store.
It is separate from `max_parallel`:
agents still run in parallel (up to `max_parallel`), while their gates take turns in the gate
slots. A task being run (`mill run`, `mill task run`) that is waiting for a slot is shown as
`waiting for gate` by `mill watch`. The same slots bound the gates that `mill keep` and
`mill sync` re-run after restacks; there a wait is not shown by `mill watch`, and the command
prints `<task>: waiting for a free gate slot (max_parallel_gates = N)` instead. Those gates, like
`mill keep`'s, run on the configured host (`host.kind`) rather than as plain hidden processes.

**Machine load and memory.** Gates and agents' test runs can overload a busy machine, so before a
gate command starts, mill checks the 1-minute load average against `gate_max_load` in
`.mill/config.toml`. Above it, the gate holds its slot and waits, polling the load every second, for
at most `gate_load_wait`. Then it starts anyway and logs that the load was still high. The defaults are:

```toml
gate_max_load  = 4     # example; the default is 2 x the CPU count, and 0 disables the load check
gate_load_wait = "5m"  # the default; 0 never waits
```

The environment variable `MILL_GATE_MAX_LOAD` overrides `gate_max_load` for the `mill` process
that has it set: a number >= 0, where 0 disables the load wait (`MILL_GATE_MAX_LOAD=0 mill run`).
Empty means unset, and any other value is a configuration error.

While a gate waits, `mill watch` and the dashboard show the task's stage as `waiting for load`
(the task tree and `mill goal graph` use the same label). The merge check and `mill keep`'s combined
check wait for the load the same way and print
`waiting for load (1m load <x> > gate_max_load <y>)`.

Each gate log starts with a line recording the load and memory at the start, for example
`mill: at start: load (1 min) <x> on <n> CPUs, swap used <bytes> / RAM <bytes> (<bytes> available)`.

`mill doctor` has a `memory` check that warns on heavy memory pressure: swap used above half the
RAM, or less than 5% of the RAM available. Parallel test runs cause this when each one starts as many
test binaries as there are CPUs. Its advice names the fix: limit test parallelism with
`gate_env = ["GOFLAGS=-p=N"]` and `agent_env = ["GOFLAGS=-p=N"]` (N is a quarter of the CPUs, at
least 1; `GOFLAGS` is the Go setting, and the Gradle equivalent is `GRADLE_OPTS=-Dorg.gradle.workers.max=N`),
or run fewer tasks at once. A probe that cannot read the memory state also warns, so the check never
passes undecided.

**Gate reuse.** Before the task gate or a publish, sync or keeper restack gate runs, mill checks
whether the same tree already passed the same `check_cmd` and the same task checks. If it did, the gate is not run
again and no slot is taken: mill prints `gate reused (tree <sha>)` and records the attempt's gate as reused. Only passing
gates are reused; a failure always runs again, and so does a gate that passed only after a triage
re-run. A change to `check_cmd` or to the task's checks changes the fingerprint, so the gate
runs again.

**Merge check.** `merge_check_cmd` in `.mill/config.toml` (default empty: off) is a gate command
that checks a verified task against the tasks it can clash with:

```toml
merge_check_cmd = "go vet ./..."
```

`merge_check_task_checks` (default `false`) also runs task checks in the merge check. When it is
`true`, the merge check runs the task checks of the newly verified task and of each merged sibling
after `merge_check_cmd`, deduplicated by their text, with the same gate and rerun rules as the
task's own gate. A failing check reopens the task with the failing command and its output as
findings, as a failing `merge_check_cmd` does. With `merge_check_task_checks` on, the merge check
also runs when `merge_check_cmd` is empty.

The check runs right after a task is verified. Its siblings are the other tasks of the same goal
that are verified or published, not landed yet, and whose changed files share a directory with the
task's changes. A task without such siblings is not checked. A sibling whose branch is already
contained in the task's head (for example one of its dependencies, whose commits the task builds
on) is skipped. A task without siblings left after that is not checked: no throwaway worktree is
created and no gate slot is taken. Otherwise mill merges the task's verified head with all its
remaining siblings in a throwaway worktree (removed afterwards) and runs the command there,
holding a gate slot (`max_parallel_gates`, see above) while it runs. When a merge conflicts or the
command fails, the task is not published: mill sends it back to pending with a `merge-check`
finding that names the sibling tasks, the conflicting files or the command and the tail of its
output. When several siblings are merged together and the clash needs all of them, the finding
names them together; otherwise it names each clashing sibling. Mill records a `merge-check-failed`
event (attempt, head, command, siblings and findings) and logs `merge check FAIL: clashes with ...`.
A passing check logs `merge check ok`. If the command cannot run, the check fails. The reopened task
runs again in the same run, and its dependents wait for it.

If an `$EDITOR` result is invalid, mill prints the problems and keeps the edited file; fix it and
run `mill plan edit g1 --file <path>`.

`mill plan "<goal>"` gives the planner agent a short survey of the repository (tracked files,
the head of README.md, build files, `check_cmd`) and read-only tools (Read, Glob, Grep). It uses
the `[roles]` `planner` model and the per-attempt budget of size M from `.mill/config.toml`, the same agent
environment as `mill run`, cannot touch `.mill/`, and logs under `.mill/runs/plans/<timestamp>/`.
The planner prefers parallel tasks: it chains tasks with `depends_on` only when one needs the
other's result, so independent tasks can run at the same time.
An invalid plan goes back to the planner once with its problems. If the second plan is invalid
too, mill prints the problems, saves the plan to `.mill/runs/plans/<timestamp>/plan.json`,
creates no goal and exits 1: fix the file and run `mill plan --file <that path>`.

### Models

Each task runs its implementer on a model chosen from its `size` and `complexity`. The default
mapping (`[models]` in `.mill/config.toml`):

| size | low | medium | high |
|---|---|---|---|
| S | haiku | sonnet | opus |
| M | sonnet | opus | opus |

```toml
model_tiers = ["haiku", "sonnet", "opus"]   # cheapest to strongest

[models]
S = { low = "haiku", medium = "sonnet", high = "opus" }
M = { low = "sonnet", medium = "opus", high = "opus" }

[roles]
planner = "opus"
verifier_min = "sonnet"
```

- **Override.** A task's own `model` field wins over the mapping.
- **`[sizes]` fallback.** A config with no `[models]` section but with legacy
  `[sizes.S] model = "..."` blocks maps every complexity of that size to the size's model. A file
  with `[models]` uses only its entries. A size and complexity with no model stops the task and
  names the entry to add.
- **`model_tiers`.** A model belongs to the first tier whose name it contains
  (`claude-opus-5-5` is `opus`). Escalation and the verifier floor move along this list.
- **Escalation on retry.** Every earlier implementer or fixer attempt that ended with findings moves
  the next attempt up one tier, capped at the top tier. The attempt's reason in `mill task show`
  reads `escalated after attempt N failed`. A model outside every tier is not escalated.
- **Verifier floor.** The verifier runs on the implementer's model or `verifier_min`, whichever
  tier is higher, so it never runs below the implementer.
- **Resolver.** The resolver agent that `mill keep` runs on merge conflicts uses the task's model
  from the mapping (or its override), without escalation.
- **Planner.** `mill plan "<goal>"` uses `roles.planner`.
- **Runners.** A role that runs on opencode uses its `runner.opencode.models` entry instead of
  this mapping, with no escalation. See [Runners](#runners).

A verifier on the same model family as the implementer can share its blind spots: it may miss the
mistakes the implementer would make. Per-role runners make a different provider for the verifier a
config choice: set `runner.roles.verifier` (or the runner kind for that role) to a runner on another
provider, so the verifier is independent of the implementer's model. See [Runners](#runners).

`mill task show` prints the model of the task's next implementer attempt, and in brackets where
it comes from: `task override` (the task's `model`), `mapping S/low` (the `[models]` entry),
`mapping S/low (sizes fallback)` (legacy `[sizes]`) or `escalated after attempt N failed`. When
the config maps no model for the size and complexity, it shows `(none)` and the entry to add.

`mill plan show` prints, for each task, a `complexity` line with its reason and a `model` line
with the chosen model, where it came from and an estimated cost range, then a total estimated
cost. The range's basis is shown after it: `(avg $X, from N past tasks)` when it comes from the
average cost of N past tasks of the same size, complexity and model, or `(from budget limits)`
when no past task qualifies and it comes from the task's budget limits. The total says how many
of the tasks came from each (`(2 from past tasks, 1 from budget limits)`). The estimate is unknown
when a model has no price (add `[prices.<model>]`). `mill task show`
prints the task's complexity and model and gives each attempt a `model` and a `reason` column,
and a `time` column: the duration the agent reports for its work when it reports one, otherwise
the wall time from start to end. `mill task show --json` carries both: `agent_ms` (the
agent-reported duration in milliseconds, `null` when unknown) and `started_at` and `ended_at`, so
the wall time is `ended_at` minus `started_at`.

**Skipped tests.** mill lists the test skips a task adds: lines added between the task's start and
its head, in files matching a `skip_patterns` rule's `files`, that match its `pattern` (see
[Toolchain profiles](#toolchain-profiles)). Without `skip_patterns` there is no skip detection. With
the `go` profile, for example, these are calls to `t.Skip`, `t.Skipf` or `t.SkipNow` in
`*_test.go` files. `mill review show` and
`mill task show` print a `Skipped tests added (N):` section with one line per skip:
`file:line  TestName  reason` when the test's name is known (from [test reports](#test-reports)),
otherwise `file:line  reason`. A task that silences a test is on record. mill stores them as a `skipped-tests` event.
Earlier versions wrote a `skipped_tests` event, which newer versions still read. `mill task show
--json` carries them as `skipped_tests`.

`mill stats models` reports first-pass rate, average attempts and average cost by size,
complexity and first-attempt model (`--json` for scripts), to help tune the mapping.

`mill stats goals [--json]` reports, per goal, what its attempts spent and how often the keeper
restacked, combined-checked and CI-fixed its tasks. Rows are ordered by goal id (g2 before g10)
and end with a `total` row. The table columns are:

- `IMPL TOK`, `IMPL $`: tokens and cost of implementer and fixer attempts started by `mill run`
  (origin `run`).
- `VERIFY TOK`, `VERIFY $`: tokens and cost of verifier attempts started by `mill run` (origin
  `run`).
- `KEEPER TOK`, `KEEPER $`: tokens and cost of every attempt with another origin (see below).
- `KEEPER %`: keeper cost as a share of the goal's total cost.
- `RESTACKS`: `task-restacked` events for the goal's tasks.
- `COMBINED`: `combined-checked` events naming a branch of one of the goal's tasks. Each event
  counts once per goal.
- `CI FIXES`: `ci-fix-started` events for the goal's tasks.
- `OPS`: the goal's operator interventions, counted by [`mill stats ops`](#operator-interventions-mill-stats-ops).
  A `*` after the count marks a goal created before interventions were recorded, so the count
  may be short.

Tokens are input, output, cache-write and cache-read tokens together. Costs are the recorded
`cost_usd` of the attempts.

Keeper cost is the attempts whose origin is not `run`:

- `keep-ci-fix`: the keeper's CI fixer.
- `keep-fix`: the fixer the keeper runs after a red gate on a restack.
- `keep-resolve`: the keeper's conflict resolver, and the verifier that checks its result.
- `resolve`: the conflict resolver that `mill run` runs.

Verifiers of these attempts are keeper cost too, so `KEEPER` includes them. The implementer and
verifier columns count only origin `run`.

`--json` prints one document with schema `mill/stats-goals@1`:

- `goals`: one object per goal, with `goal`, `implementer_tokens`, `implementer_usd`,
  `verifier_tokens`, `verifier_usd`, `keeper_tokens`, `keeper_usd`, `total_tokens`,
  `total_usd`, `keeper_share` (a fraction from 0 to 1, not a percentage), `restacks`,
  `combined_checks`, `ci_fixes`, `ops` (the number of operator interventions on the goal) and
  `ops_counts` (one count per intervention kind, `null` for a kind not recorded for the goal).
- `total`: the same fields, summed over all goals, with `goal` set to `"total"`.

Attempts recorded before the origin column existed (schema migration 19) are backfilled best
effort. Resolver attempts are marked `resolve`, and the first implementer or fixer attempt of a
task that starts at or after one of its `ci-fix-started` events is marked `keep-ci-fix`, with
its verifier. Older keeper fixer runs may therefore be counted as implementer cost, and older
keeper resolver runs are counted as `resolve`. Both are keeper cost, but the split between
implementer and keeper may be off for those older attempts.

### Operator interventions: `mill stats ops`

`mill stats ops [--goal <id>] [--json]` counts the operator interventions on each goal. An
intervention is an operator command that acts on a goal or one of its tasks. mill records each
one when it runs, with its origin. A failure to record it is printed on stderr, and the command
still runs.

The kinds, with their column headers in the table:

- `SYNC`: `mill sync`, for each goal it acts on (a goal with a published task, or a task that
  ended verified or blocked without landing).
- `RETRY`: `mill run --retry-blocked`, for each goal whose blocked or failed tasks it puts back to
  pending. A retry request made while another run holds the lock counts too.
- `EDIT`: `mill task edit` of a task in a goal.
- `PLAN`: `mill plan edit` of a goal's plan.
- `ADD`: `mill goal add-task`.
- `DROP`: `mill task drop`.
- `REBASE`: `mill task rebase`.
- `HOOK`: `mill hook run`, a re-run of a published task's hook.
- `BACK`: `mill review changes`, which sends a task back.
- `REJECT`: `mill review reject`.
- `RUN`: a `mill run` that starts work on a goal.
- `WATCH`: a `mill keep --watch` that starts on a goal.
- `KILLED`: a run or watch on a goal that a signal (SIGINT or SIGTERM) ends.

Origins name where the command came from: `cli` (the default, for a command typed in a terminal)
or `dashboard` (the dashboard ran it). Work that mill does on its own is not counted, and so is
never recorded as an intervention. That covers the auto watch that mill starts for a goal, and
the syncs that the keeper and the watch run themselves. A `mill sync` you type is counted.

The text table has one row per goal and a `total` row. A `-` in a kind's column means that kind
is not recorded for that goal, because the goal was created before interventions were recorded,
so its count of that kind is unknown. For such a goal, retries, edits, plan edits, added tasks
and drops are rebuilt from the events that older versions wrote (best effort, with origin
`not recorded`). A goal with any unknown count is also marked `*` in the `OPS` column of
`mill stats goals`. The table ends with the note `-: not recorded for goals from before
interventions were recorded` when any goal has one.

`--goal <id>` lists that goal's interventions, oldest first, one per line: the time, the kind,
the origin, the task (or the goal, when no task), and the detail when there is one. For a goal
created before interventions were recorded, the list ends with the same note.

`--json` prints one document with schema `mill/stats-ops@1`. Without `--goal`, it has `goals`
(one object per goal, with `goal`, `recorded`, `counts` and `total`) and `total`, the same
fields summed over all goals. `counts` has one entry per kind, and `null` for a kind not
recorded. With `--goal`, it has `goal`, `recorded` and `interventions`. Each intervention has
`at`, `action`, `origin`, `task` and `detail`, with `""` for an empty task or detail.

### Runners

`[runner]` in `.mill/config.toml` chooses the agent runner. `kind` is the runner of every role:
`claude` (the default), `opencode`, `codex`, or `fake` (scripted, zero tokens, for tests; needs
`fake_script`). `[runner.roles]` overrides the kind for single roles: `planner`, `implementer`,
`verifier`, `fixer` and `resolver`. A role not listed uses `kind`, so each role can run on its
own runner.

```toml
[runner]
kind = "claude"            # the runner of every role not listed in [runner.roles]
claude_bin = "claude"

[runner.roles]             # runner kind per role: "claude", "opencode", "codex" or "fake"
implementer = "opencode"
verifier = "opencode"

[runner.opencode]
bin = "opencode"           # opencode executable, looked up on PATH

[runner.opencode.models]   # required for every role that runs on opencode, as provider/model
implementer = "opencode/glm-5.3"
verifier = "opencode/kimi-k3.1-pro"

[runner.codex]             # used when a role runs on codex; see "The codex runner"
codex_bin = "codex"
sandbox = "workspace-write"

[runner.codex.models]      # required for every role that runs on codex, as listed by `codex debug models`
verifier = "gpt-6-luna"
```

mill checks the `[runner]` settings when it loads the config and reports every problem, naming the
key to fix:

- `runner.kind` and each `runner.roles` value must be `claude`, `opencode`, `codex` or `fake`; a key
  of `runner.roles` must be one of the five roles.
- Each key of `runner.opencode.models` must be a role, and each value must be `provider/model`
  with both parts non-empty.
- Every role that runs on opencode needs an entry in `runner.opencode.models`. The error reads
  `runner.opencode.models.<role> is required because the <role> runs on opencode`.
- Each key of `runner.codex.models` must be a role, and each value must be a non-empty model slug
  without whitespace.
- Every role that runs on codex needs an entry in `runner.codex.models`. The error reads
  `runner.codex.models.<role> is required because the <role> runs on codex`.
- `runner.codex.codex_bin` must not be empty when `codex` is used. `runner.codex.sandbox` must be
  `workspace-write` or `danger-full-access`. Each `runner.codex.add_dirs` entry must be an absolute
  path.
- `runner.fake_script` is required when `fake` is used. `runner.claude_bin` must not be empty when
  `claude` is used, `runner.opencode.bin` when `opencode` is used, and `runner.codex.codex_bin` when
  `codex` is used.

An opencode role always runs on its `runner.opencode.models` entry: the size and complexity
mapping, escalation and `task.model` do not apply to it. A claude verifier that checks an opencode
implementation runs on the verifier floor (`roles.verifier_min`).

#### The opencode runner

Supported versions are opencode 1.19.x and 2.4.x. Install one of them: mill reads opencode's JSON
event format for each. A run refuses any other version with
`opencode <version> is not supported: use 1.19.x or 2.4.x`. `mill doctor` reports the same message,
followed by the binary and `install opencode 1.19.x or 2.4.x or set runner.opencode.bin`. Then
log in with `opencode auth login`. Model ids are `provider/model`, as `opencode models` lists them,
for example `opencode/glm-5.3` or `opencode/kimi-k3.1-pro`.

Both versions are driven the same way, with these differences handled by mill:

- **Command line flags.** 2.4.x gets `--standalone --archived` on `opencode run` (flags that exist
  only in 2.4); 1.19.x does not. Both get `--format json --model <provider/model>`.
- **Tool names.** The shell tool is `shell` in 2.4.x and `bash` in 1.19.x. mill reads both names
  when it reports denied calls.

**Sharing a machine.** opencode 1.19.x refuses a data directory written by 2.x, so when both versions
run on one machine they need separate data directories. Set `runner.opencode.data_dir` in
`.mill/config.toml` to an absolute path:

```toml
[runner.opencode]
bin = "opencode"
data_dir = "/Users/you/.mill-opencode-2"   # absolute path; created when missing
```

With `data_dir` set, every opencode run and doctor's opencode checks get `XDG_DATA_HOME`,
`XDG_CONFIG_HOME`, `XDG_STATE_HOME` and `XDG_CACHE_HOME` pointing at `data/`, `config/`, `state/`
and `cache/` under that directory. mill creates the directory and its subdirectories when they are
missing. Each version needs its own login in its own data directory: run `opencode auth login` with
the four `XDG_*_HOME` variables pointing at those subdirectories (the same environment mill gives
its runs), once per version, before `mill run`. Without `data_dir`, opencode uses its usual XDG
locations.

- **No budget or schema flag.** opencode has neither, so mill enforces the limits itself: it kills
  the agent when a run crosses its attempt, task or goal budget. The output schema is added to the
  prompt, and mill checks that the agent's final answer is one JSON object matching it. An answer
  that does not match ends the attempt with an error.
- **Costs.** opencode does not always report a cost. When it does not, mill estimates it from the
  tokens with the `[prices]` entry of the full model id, and marks the cost as estimated:

  ```toml
  [prices."opencode/glm-5.3"]   # USD per million tokens; quote ids that contain a slash
  input = 1.5                   # example rates: use your provider's prices
  output = 6.0
  ```

  Without a matching entry the attempt says `cost could not be estimated: no [prices] entry for
  model "<id>"`.

**Role permissions.** Each opencode run gets its own `opencode.json` in its run directory, outside
the worktree, and opencode reads it through the `OPENCODE_CONFIG` environment variable. It sets:

- `edit`: denied for the verifier and the planner, which only read (`Read`, `Glob`, `Grep`);
  allowed for the implementer, fixer and resolver.
- `read`: reads of the run's protected paths (`.mill/`, as in `bash` below) are denied through
  opencode's read tool, so the agent cannot read mill's state through it.
- `bash`: allowed, except these patterns, each denied alone and with arguments: `git push`,
  `git commit`, `git reset`, `git checkout`, `git switch`, `git rebase`, `git merge`, `git branch`,
  `git worktree`, `git tag`, `git remote`, `git config`, `sudo`, `pkill`, `killall`, `pgrep` and
  `mill`. Any command that touches `.mill/` is denied too, and so is any command that contains a
  protected path of the run (the pattern `*<path>*`).
- `webfetch`: denied.

A denied call fails at once and is never held for approval, because the config sets no approval
option. mill reports each denied call as a warning in the attempt's log line, as `denied: <tool>:
<input>`.

**Run log.** Each attempt is one line in the run log, with the runner and model it ran on after
the role. A claude attempt names the model (`sonnet`); an opencode attempt names
`<runner>:<model>`, so the line shows the runner as well as the model:

```
add-reverse a1 implementer opencode:opencode/glm-5.3 ok 12.4k tok, ~$0.01 (41s)
```

The fields are the task, the attempt number, the role, the runner and model, the status, the usage
and the duration. `~` marks an estimated cost. `mill task show` gives the same model per attempt.

**Live test.** The opencode tests replay recorded event streams and cost nothing. To run the real
opencode once with a one-line prompt, set `MILL_OPENCODE_LIVE=1` and run `go test ./internal/runner
-run TestOpencodeLive -count=1`. It costs money and is skipped without the flag. `MILL_OPENCODE_MODEL`
picks the model (default `opencode/glm-5.3`). `MILL_OPENCODE_BIN` names the opencode executable
the live test runs (default `opencode` on `PATH`); use it to test 1.19.x or a binary outside `PATH`,
for example `MILL_OPENCODE_LIVE=1 MILL_OPENCODE_BIN=/path/to/opencode-1.19 go test ./internal/runner
-run TestOpencodeLive -count=1`.

#### Doctor checks for opencode

`mill doctor` checks opencode only when a role runs on it. It runs no model: only `--version`,
`auth list` (`--format json` for 2.4.x) and `models`. Each check is run against the version found:

| check | version | result | fix |
|---|---|---|---|
| `opencode` | any | fail: binary not found, or `--version` fails | install opencode, or set `runner.opencode.bin` |
| `opencode` | not 1.19.x or 2.4.x | fail: not supported | install opencode 1.19.x or 2.4.x, or set `runner.opencode.bin` |
| `opencode_auth` | 2.4.x | fail: no credential, from `opencode auth list --format json` | run `opencode auth login` |
| `opencode_auth` | 2.4.x | fail: `auth list --format json` fails or its output cannot be read | run `opencode auth list --format json` yourself |
| `opencode_auth` | 1.19.x | fail: no credential, from `opencode auth list` or the `auth.json` in the data directory | run `opencode auth login` |
| `opencode_auth` | 1.19.x | fail: `auth list` fails or its output cannot be read | run `opencode auth list` yourself |
| `opencode_models` | both | fail: `opencode models` itself fails | run `opencode models` yourself to see why |
| `opencode_model_<role>` | both | fail: the role's model is not listed by `opencode models` | set `runner.opencode.models.<role>` to a listed model, or log in to its provider with `opencode auth login` |

For 1.19.x the credential check reads `opencode auth list` and, when `auth list` lists no
credential, a non-empty `auth.json` in opencode's data directory (`runner.opencode.data_dir` when
set, else `$XDG_DATA_HOME`, else `~/.local/share`). `opencode_models` reports `ok` when every
configured role model is listed. `opencode_auth` and `opencode_models` report `skip`, and no role model is
checked, when the binary is not found, the `data_dir` directories cannot be created (the `opencode`
check fails with the reason), `--version` fails or the version is not supported.

#### The codex runner

A role that runs on codex runs `codex exec` headless. Install the codex CLI, then log in with
`codex login` before `mill run`. Settings live in `[runner.codex]`:

```toml
[runner.codex]
codex_bin = "codex"                # codex executable, looked up on PATH
sandbox = "workspace-write"        # or "danger-full-access"
add_dirs = ["/Users/you/go/pkg/mod"]   # extra writable directories, absolute paths; [] adds none

[runner.codex.models]              # required for every role that runs on codex
implementer = "gpt-6-luna"         # a slug from `codex debug models` with visibility "list"
verifier = "gpt-6-luna"
```

- **`codex_bin`** is the codex executable. Default `codex`.
- **`sandbox`** is codex's sandbox mode. `workspace-write` (the default) lets the agent write only in
  the worktree and the `add_dirs`. `danger-full-access` turns the sandbox off.
- **`add_dirs`** are passed as `--add-dir`. When unset, the default is the Go build and module
  caches: the output of `go env GOCACHE GOMODCACHE` when `go` is on `PATH`, else none. The default
  exists because `workspace-write` confined to the worktree breaks `go test`. An explicit `[]` means
  none. If `go env` fails, mill stops with an error that names `runner.codex.add_dirs`, so set the
  list yourself.
- **`models`** holds one slug per role that runs on codex. The slug must be listed by
  `codex debug models` with visibility `"list"`, for example `gpt-6-luna`. A codex role always runs
  on its `runner.codex.models` entry, as an opencode role does.

mill runs each codex attempt as:

```sh
codex exec --json --ephemeral --sandbox <mode> -C <worktree> [--add-dir <dir>...] -m <model> \
  [--output-schema <schema file>] -o <last message file> -
```

The prompt goes on stdin, and `--output-schema` is passed for roles that have a schema. mill reads
the JSON event stream for usage and the agent's final answer, and validates the answer against the
schema.

**Costs.** codex reports tokens but no USD cost. When the model has a `[prices]` entry, mill prices
the tokens with it and marks the cost as estimated, as for opencode. Without an entry, the attempt
records a cost of 0 and warns `cost not reported by codex and could not be estimated: no [prices]
entry for model "<id>"`. Token budgets apply to codex. USD budgets cannot be enforced for a model
without a price, because its cost stays 0.

**Rate limits.** When codex's output or stderr names a rate or usage limit (`rate limit`, `usage
limit`, `too many requests` or `429`), the attempt ends as `rate_limited`. Any other failure is an
error.

**No resume.** codex attempts are not resumed. An interrupted codex attempt starts fresh on the next
run rather than continuing the earlier session.

**Role permissions.** codex has no per-tool permission config, so mill writes no settings for it.
Role tool limits (a planner or verifier does not edit) and protected paths (`.mill/`) rely on the
sandbox alone. A codex planner or verifier can therefore write files in the worktree under
`workspace-write`, which the claude and opencode runners block.

**Doctor checks for codex.** `mill doctor` checks codex only when a role runs on it. It runs no
model: only `--version`, `login status` and `debug models`.

| check | result | fix |
|---|---|---|
| `codex` | fail: binary not found, or `--version` fails | install codex, or set `runner.codex.codex_bin` |
| `codex_auth` | fail: `codex login status` fails or reports no login | run `codex login` |
| `codex_models` | fail: `codex debug models` fails, or its output cannot be read | run `codex debug models` yourself to see why |
| `codex_models` | fail: a role's model is not listed with visibility `"list"` | set `runner.codex.models.<role>` to a slug from `codex debug models` |

`codex_auth` and `codex_models` report `skip` when the binary is not found or `--version` fails.
`codex_models` reports `ok` when every configured role model is listed.

An expired codex login is not detected as an auth pause (see below): the attempt fails with codex's
error, and `codex login` is the fix.

#### Expired login: the auth pause

When an agent reports that its runner's login has expired or its credentials were rejected (for
claude, a `Failed to authenticate` or 401 error; for opencode, a 401, `unauthorized`, an invalid
API key or an auth error), mill pauses the run instead of failing tasks:

- It starts no new agent. Each task that is not verified yet goes back to `pending`, not
  `blocked`, and the work of the attempt that hit the error is committed so the next run builds on
  it.
- The paused attempt is recorded with status `auth`, and it does not use up one of the task's
  `max_attempts`.
- The run prints the summary, then one line and exits with code 4, as for a usage limit. For
  example, with `runner.kind = "opencode"`:

  ```
  the opencode login expired: run `opencode auth login`, then `mill run g1`
  ```

  The line is printed once. During a run, the runner name and the login command follow
  `runner.kind`, not the runner of the role that failed. With the config example above
  (`kind = "claude"`, implementer and verifier on opencode), an expired opencode login still
  prints ``the claude login expired: run `claude auth login`, then `mill run g1` ``. In a mixed
  setup, log in to the runner that the failing role uses. A planner that hits the error names the
  planner's own runner, ends the line in "then run `mill plan` again", and creates no goal.

To resume, log in (`opencode auth login` for opencode, `claude auth login` for claude), then run
the goal again. No `--retry-blocked` is needed, because the paused tasks are pending:

```sh
opencode auth login
mill run g1
```

The run continues with each task's full `max_attempts`.

#### Previous-attempt notes

When an implementer attempt ends without a result (a timeout, a cancellation, an abandoned run, an
expired login, or an error with no output), the next implementer attempt gets the last text that
agent wrote, under `## Where the previous attempt got to`, with the instruction to continue from
there instead of starting over. mill passes the last 4096 bytes of that text. An attempt that
produced a result passes its findings instead, and an attempt with no text passes no notes.

### Goal workflow: from plan to verified branches

The commands are listed above; this is the order to use them in.

1. **Plan.** `mill plan "<goal>"` (or `mill plan --file plan.json` for a hand-written plan)
   creates a draft goal, say `g1`.
2. **Review.** `mill plan show g1` lists the tasks in dependency order. Read the `checks`: they
   are commands mill will run, and are untrusted until you approve.
3. **Edit.** `mill plan edit g1` changes the draft. Repeat show and edit until the plan is right.
4. **Approve.** `mill plan approve g1` creates the tasks and freezes the plan.
5. **Run.** `mill run g1` runs the tasks in dependency order. Check progress any time, from
   another terminal, with `mill goal show g1`, or watch the running agents live with
   `mill watch g1`: one line per running attempt with elapsed time, billable tokens, estimated
   cost and the agent's latest action. It redraws every `--interval` (default 2s) until Ctrl-C;
   with `--once`, or when stdout is not a terminal, it prints once and exits.
6. **Review the branches.** Each verified task is a branch `mill/g1/<task>`. Inspect it with git
   (for example `git log main..mill/g1/<task>` and `git diff main...mill/g1/<task>`), then merge
   it in your forge. mill never pushes and never touches `main`.

**Base branches.** A task with no dependency is based on the base branch. With one dependency it
is based on that dependency's branch. With several, it is based on the deepest dependency's
branch and the others are merged in. Either way the verifier reviews only the task's own work:
the diff from where the task started, after those merges.

When the dependencies conflict with each other while the task's branch is prepared, mill runs the
resolver agent on the conflicting files as an attempt with role `resolver`. If the resolver fails,
the task is blocked with the resolver's summary. The verifier prompt lists the files changed on the
base since the task started that the task owns or changed (`Changed on the base`), and
`mill review show` lists them too, with the hint `mill task rebase <id>` for an unpublished task and
`mill keep` for a published one. Other files changed on the base are not listed.

**Blocked tasks.** When a task blocks or fails, independent tasks still run and the goal ends
`blocked` (exit 4); `mill goal show g1` names the stopped tasks and the ones waiting on them.
Find the cause with `mill task show g1/<task>` (reason, attempts, last findings), fix it (for
example a budget or `check_cmd` in `.mill/config.toml`), then `mill run g1 --retry-blocked` puts
blocked and failed tasks back to pending and continues. To change a stopped goal task's spec, run
`mill task edit g1/<task>` (it updates the task and the stored plan; dependencies can be added
but not removed or reordered, see `mill task edit` above), then `mill run g1 --retry-blocked`.
Verified tasks are not run again. A task blocked for a loop (its attempts repeated or alternated,
see **Loop blocks** in the gate notes above) names the `mill task edit` fix in its reason, and that block
survives `--retry-blocked`.

**Retry while a scheduler runs.** When another `mill run` holds the repository's run lock (running
tasks, or only watching published goals until they land) and its scope covers the goal (it was
started for that goal, or for every goal), `mill run g1 --retry-blocked` does not fail: it records
a retry request and exits 0 with `retry requested: the running scheduler (pid N) puts the blocked
and failed tasks of g1 back to pending and runs them; follow it with mill watch`. Without a goal,
`mill run --retry-blocked` asks a scheduler of every goal to retry every goal it runs. The running
scheduler takes each request up once, on its next poll while tasks run or its next watch pass,
with the same retry as above (parents first, re-preparation, the base check), and starts the tasks
it put back to pending; a request whose goal has no blocked or failed task left is dropped with a
log line. A scheduler started for another goal or a single task does not retry the goal: the
command refuses and says to run it after that scheduler ends. With no scheduler running,
`--retry-blocked` runs in the command itself as before.

**Retry order.** `--retry-blocked` retries parents first. A child that it puts back to pending while
a dependency of its own is not finished stays pending, and is re-prepared only once that dependency
is verified again, right before the child starts. It is not blocked at once with `dependency … is
pending`.

**Re-preparation.** When `--retry-blocked` puts a task back to pending and its dependencies changed
since it was prepared, mill re-prepares the task before it runs: it rebases the task onto its
dependencies' current branch heads (or, for a task without dependencies, onto the base branch) and
logs `<task>: dependencies changed since preparation; rebased`. The dependencies count as changed
when the task's branch does not contain the current head of each dependency's branch (landed
dependencies are skipped) or, for a task without dependencies, the current tip of the base branch.
A task without a branch, or with a dependency that is not verified, published or landed yet, is
retried as before. A conflict runs the resolver once; the gate and the verifier check its
resolution. A task a restack blocked gets its former status back (a published one is
re-published) instead of running again. When the check cannot decide or the rebase fails (for
example when the resolver gives up), the task is blocked again with the reason, such as
`` dependencies changed since preparation and rebasing onto them failed: <cause> ``.
It never starts on a stale starting point.

**Usage limits.** When an agent run hits the account's usage limit (for example Claude's
`five_hour` or `seven_day` limit), mill does not burn attempts on it. The attempt is recorded as
`rate_limited` with the usage it reported, no findings are recorded and no further attempt is
made; the task is blocked with a reason such as `rate limited: the five_hour usage limit was
reached; resets at 12:50; run again after that` (local time; "the reset time is unknown" when the
agent did not say). Because the limit is account-wide, `mill run` then starts no new task, lets
the running ones finish, and ends the goal blocked (exit 4) with the reset time and the hint
`mill run g1 --retry-blocked`, which puts the rate-limited tasks back to pending. A rate-limited
verifier whose gate passed resumes at the verifier in the same attempt; a rate-limited implementer
is retried as a new attempt (see "Resuming an interrupted attempt" below). With
`mill run g1 --wait-on-limit` mill instead prints one line with the time it will resume, waits
until the reset time plus one minute (15 minutes when the reset time is unknown), puts the
rate-limited tasks back to pending and continues. The wait is measured on the wall clock and
checks it about every 30 seconds, so a run whose Mac slept through the reset resumes within a
poll of waking instead of late; Ctrl-C during the wait stops like any other
interruption. `mill task run` ends a rate-limited task blocked (exit 4) with the same reason, and
a rate-limited `mill plan "<goal>"` prints the limit and its reset time and creates no goal.

**API timeouts and transient errors.** `api_timeout` in the `[runner]` section of
`.mill/config.toml` (default `"15m"`, must be above 0) bounds one API request of a claude run: mill
passes it to claude as the environment variable `API_TIMEOUT_MS`. An agent run that ends on an API
timeout or an overload (HTTP 408, 500, 502, 503, 504 or 529, or a result saying the request timed
out, the API is overloaded or it hit an internal server error) is a transient agent error. It is
shown as an error in the log and recorded as an implementer or verifier attempt with status
`transient`. The pipeline retries it within `max_attempts`: the next attempt keeps the findings it
started with, and no finding is written for the transient error, so the task is not failed for it.
A transient verifier error reruns only the verifier, because the change and its gate stand. When
the last allowed attempt ends transient, the task is blocked with a reason such as
`` transient agent errors (API timeouts or overload) exhausted the 3 attempt(s); run again later with `mill run --retry-blocked` ``.
The planner retries a transient error once; if the second run fails the same way, `mill plan` fails
and asks you to wait a few minutes and run it again.

**Verifier budget.** `verifier_share` in the `[budget]` section of `.mill/config.toml` (default
`0.25`, must be above 0 and at most 1) is the share of a task size's attempt limits that mill
reserves for the verifier. Before the verifier runs, mill checks the task and goal budgets against
that share instead of a whole attempt, so a task whose budget covers the verifier but not another
attempt still gets its verdict. When the budget does not cover it, the task is blocked in verify
with a reason such as `task budget cannot cover the verifier: spent $0.90 of $1.00, the verifier
may use $0.25`.

**Resuming at the verifier.** A task blocked in verify (for example by the verifier budget above)
after its gate passed resumes there when you retry it: `mill run g1 --retry-blocked` or
`mill task run --file <file> --retry` logs `resuming at the verifier (gate passed at <sha>)` and
runs only the verifier, with no implementer attempt and no gate run. This applies only when the
task's branch head is still the head its gate passed at, and the worktree is clean. Otherwise the
retry starts a new implementer attempt as before.

**Interrupted or killed runs.** After Ctrl-C, a crash or `kill -9`, nothing is lost. The next
`mill run g1` recovers the half-finished tasks and continues where it stopped. Only the
scheduler runs crash recovery, so other commands never reset a task that is merely slow. Recovery
also leaves tasks claimed by live processes (for example a running `mill keep`) alone.

**Resuming an interrupted attempt.** When a role of the same attempt is interrupted (a usage limit,
an expired login, a cancel or a crashed process) and is started again, mill reuses that attempt's
row. The earlier run is recorded as abandoned and its spend still counts toward the task and goal
budgets. An attempt row that already finished is never overwritten.

The same attempt is started again mainly when mill resumes at the verifier (see "Resuming at the
verifier" above): for example, the verifier hit a usage limit or was cancelled after the gate
passed, the task's branch head and worktree are unchanged, and you run
`mill run g1 --retry-blocked`. A verifier stopped by an expired login resumes the same way when
you log in and run `mill run g1`. Otherwise the next run starts a new attempt with a new row. That
includes an interrupted implementer (a usage limit, an expired login, a cancel or crash recovery):
its old row stays, and its spend still counts toward the budgets. A verifier cut off by a crash of
mill itself also gets a new attempt, unless the task had earlier been blocked in verify.

**One scheduler per repository.** A second `mill run` does not start another scheduler: it is
refused (exit 1) with a message naming the running scheduler's pid and scope, for example
`` a scheduler is already running for this repository (pid 4242) for goal g1 only; goal g2 runs after it ends ``
(a scheduler for one goal), `for task <id> only` (one started by `mill task run`) or, for a
scheduler without a goal, that it picks up newly approved goals and queued tasks. Follow the
running scheduler with `mill watch`, and start the refused run once it ends. `mill review approve|changes|reject`, `mill sync`, `mill keep`,
`mill task rebase` and `mill clean` work during a run. They refuse or skip only a task that is
being worked on, and name it, for example:

```
task g1/a is busy: attempt 2 (implementer) running; retry when it finishes
```

`mill sync`, `mill keep` and `mill clean` leave such tasks alone and list them under
`Busy (being worked on; run ... again later)`. Run the command again once the task finishes.

If the busy error persists and no `mill run` is active (for example after a crash that left a task
looking busy), run `mill run <goal>` once to recover interrupted tasks; the scheduler's crash
recovery then clears the stale state.

### Reviewing, publishing and syncing

Once a goal's tasks are verified, mill publishes them for your forge, and you review and merge
them there.

**Publish mode (`publish`).** `publish` in `.mill/config.toml` is `"auto"` or `"manual"`; any
other value fails at load. The default is `"auto"`.

- `publish = "auto"`: `mill run` publishes each task as a draft PR as soon as it is verified
  (one squashed commit on `review/<task>`, and your `on_publish` hook opens the PR). Review
  happens in the draft PR, and the merge on the forge is your decision. No
  `mill review approve` is needed. A child whose parent is not published or landed yet is queued
  and published when its parent is: as the parent publishes during the run, and after you merge
  a parent and run `mill sync`. A failed auto-publish is logged with `run `mill sync` to publish
  it`; the task stays verified and queued.
- `publish = "manual"`: verified tasks wait as local drafts until you run
  `mill review approve`, as described below.

- `mill review` lists verified and published tasks. `mill review show g1/a` prints the spec,
  acceptance, last verdict and gate, attempts, cost, branch and diff stat (`--diff` for the full
  diff). It also lists the files changed on the base since the task started that the task owns or
  changed, under `Changed on the base since this task started:`, with the hint
  `mill task rebase <id>` (or `mill keep` for a published task). When there are no such files, the
  list and hint are omitted, even if the base has moved.
- `mill review approve g1/a` publishes the task (it is needed only with `publish = "manual"`;
  with `"auto"` it also works, to publish a task by hand). `mill review changes g1/a -m "text"` records
  your comments (a blank line separates findings) and sends the task back for another attempt.
  `mill review reject g1/a -m "why"` blocks the task and puts its non-landed descendants on hold.
  When the task's branch conflicts with its base, `approve` refuses and suggests the remedy, three
  steps run in order: first `mill review changes <id> -m "<why>"`, then `mill task rebase <id>`,
  then `mill run <goal>`. For a task without a goal, the last step is
  `mill task run --file <file> --retry`.
- A task whose squashed change is empty (nothing is left to publish) is landed when it is first
  published, by `mill review approve` or by a `mill keep` publishing a queued approval, with
  method `empty`. No review branch is pushed, so no pull request is opened, no `on_publish` hook
  runs, and its dependents proceed.
- Findings from `mill review changes -m` or `--file`, the merge check and the CI fixer are requests
  that stay in the task's scope until the task lands. The implementer and the verifier see them
  under `Requests made after planning` on every attempt, and the verifier fails a change that does
  not address one. Files a request names are exempt from the owns refusal: they are recorded as
  `owns-outside` notes rather than refused. The verifier findings of the latest failed verdict are
  also requests made after planning: they appear under `Requests made after planning` in the
  implementer and verifier prompts of the next attempt, their files are exempt from the owns
  refusal the same way, and the verifier treats changes and tests that address them as in scope.
  They stop counting once an attempt passes verification.
- A **CI request** (from `ci_fix`, see [Fixing CI failures](#ci-status)) names the commit CI tested,
  and the verifier is told that commit. It is retired when the task is restacked, rebased or
  re-published, because the commit it names no longer exists on the task's branch; a later restack
  may also have resolved the failure. A CI request that remains gives the implementer the failing
  log lines, not only the job URL.

When `mill review changes` sends a verified task back and it is verified again, mill restacks its
verified dependents (and any fan-in tasks stacked on it) onto the task's new head, so they build on
the reviewed code. A dependent that conflicts with the new head goes to the resolver agent.

**Stacked publish checks (finding 141).** Publish refuses to stack a task on an unlanded parent whose
review branch does not contain one of the task's landed dependencies, so the published commit would
lack it. Nothing is pushed. The refusal says the parent must be restacked onto the base branch first:
`mill sync` or `mill keep` restacks it, then the task publishes. Publish also never pushes a tree
that differs from the gated one: when the tree it would push differs from the gated head's tree in a
path that the parent's own unlanded change does not touch, nothing is pushed and the refusal says
that the tree "was never gated".

**The approval queue.** Approving a verified task whose parent is not published or landed yet
does not fail: mill records the approval and prints
`approved g1/b: queued; publishes when g1/a is published or lands` (exit 0). The text names what
the task waits for: `publishes when g1/a lands; run `mill sync` after merging it`, `publishes
when g1/a and g1/c land; run `mill sync` after merging them` (a fan-in task), or `publishes when
`mill sync` moves it onto <base>`. With `publish = "auto"`, `mill run` queues verified tasks the
same way. Other
refusals (red gate, conflict, wrong status) still fail and record nothing. `mill review` shows
a queued task with status `approved` and what it waits for (WAITING FOR, `waiting` in JSON);
`mill review show` prints when and at which attempt it was approved. Each `mill keep` pass
publishes queued tasks whose dependencies now allow it, and so does `mill sync` (see Syncing). An approval covers the code it was given
for, so it is cleared when the task changes: `mill review changes`, `mill review reject`, a task
put back to pending (`--retry-blocked`, crash recovery) or a new implementer or fixer attempt
(except a `mill keep` fixer that changed no file, see below). `mill keep` also clears an approval
whose attempt is older than the task's latest one (for example after the resolver agent changed
the code). Restacks keep the approval: a rebase that replays the same commits onto a moved base
is still the approved change.

**When the fixer keeps an approval.** This applies only to a task that is approved but not yet
published, when `mill keep` runs the fixer because its restacked gate turned red. If the fixer
changes no file and the gate passes on its re-run, the approval stands and mill logs that. If it
changes files, the approval is cleared with the reason "review it again", the task is listed under
**Needs approval** in the `mill keep` summary (and `keeper.needs_approval` in `--json`), and the
task is not published until you approve it again with `mill review approve <id>`. A fix to an
already published task, after a red restacked gate or a failing CI check (`ci_fix`), is
re-published without a new approval.

`mill review approve --goal g1` first runs the combined check over the verified branches it would
publish (the same check as `mill keep`, see below). Pairs that clash are held back and not
published: mill names each pair and its failed commands, and the rest are published. `--no-combined`
skips the check and publishes as before.

**CI probe before publishing (`--ci-probe`).** `mill review approve --goal g1 --ci-probe` checks
CI on the goal's tasks merged together before anything is published. It needs `--goal` and a
status hook (`status` set, see [CI status](#ci-status)); without one it refuses and publishes
nothing. It then:

1. fetches the remote, merges the goal's ready tasks (the verified or published ones that
   `--goal` would approve, dependencies first) onto the base branch in one commit, and pushes that
   commit to the probe branch `review/g1/ci-probe`;
2. prints `CI probe: pushed review/g1/ci-probe (...)  waiting for CI (at most 30m0s)` and asks the
   status hook for the probe branch every 30 seconds;
3. on `success`, prints `CI probe green` and approves the goal as it would without the flag (the
   combined check, then publishing);
4. on `failure`, prints `CI probe red`, the review URL and the failing checks, and exits 1; or
5. when CI is still `pending` or `none` at the deadline, prints `CI probe timed out` and exits 1.

In cases 4 and 5 nothing is published. Fix the failing checks and run the command again. In every
case mill deletes `review/g1/ci-probe` from the remote, but only while it still points at the
probed commit. If the delete fails, mill says so and prints the `git push ... --delete` command to
run by hand.

The deadline is the `ci_probe_timeout` key in `.mill/config.toml`, a duration such as `"45m"` or
`"1h"` that must be above 0. The default is `"30m"`.

```toml
ci_probe_timeout = "30m"   # how long --ci-probe waits for CI on review/<goal>/ci-probe
```

Two things must be set up on your side. The forge's CI must run on pushes to `review/*/ci-probe`:
mill's own `.github/workflows/check.yml` does, and a probe branch that CI never runs ends in
timeout. The status hook must report CI for the probe branch; it receives the `ci_probe` input
described under [Publish hooks](#publish-hooks).

With `--goal`, a task that is already published with no new changes is not an error: mill prints
`<id>: already published at <sha8>; skipped`, approves the rest, and exits 0. A published task
with new changes is re-published as usual. Naming an unchanged published task by id still fails.

The recommended loop for a stack: `mill review approve --goal g1` publishes what it can and
queues the rest, then `mill keep --watch` publishes each queued child as soon as you merge its
parent on the forge.

**Watch after run.** Every `mill run`, with or without a goal, watches all unlanded goals of the
repository with published tasks or approved verified tasks queued to publish (a goal whose only
verified tasks wait for review, `publish = "manual"`, is not watched), including goals approved
later. It does not exit after its work: it runs keeper passes every `watch_interval`, over every
watched goal, until the goal lands. It prints
`Watching <goals> until it lands (every <interval>); Ctrl-C to stop.` (or `until they land` for
several goals) and, when a goal lands, `Landed: <goal>`, so a merge on the forge is noticed, and
the next queued PRs are published, without another command. The watch exits when no such goal is
left, printing `Nothing left to watch: no goal of this repository is published and unlanded.`
Ctrl-C stops it and prints
``Stopped watching <goals>; <it has|they have> not landed yet. Run `mill run` or `mill keep --watch` to watch <it|them> again.``
`--no-watch` exits after the summary instead.

A goal argument (`mill run g1`) only limits whose pending tasks are started; the watch still covers
every unlanded goal, and goals approved later are picked up.

**Tasks added while watching.** A task added to a watched goal (for example with
`mill goal add-task`) is started: after each keeper pass, when a pending task's dependencies are
all done, the run prints `Goal <goal> has new tasks; running them.` (`Goals <goals> have new
tasks; running them.` for several), runs and publishes them as a run does, prints the `Watching
... until it lands` line again and goes back to watching. With a goal argument, only that goal's
pending tasks are started; without one, those of every approved goal. A goal that ends blocked
this way is reported with the usual `Blocked:` and `Next:` lines; the watch goes on, and the
command exits non-zero when it ends. An expired login stops the watch with a non-zero exit.

**Running a published goal.** `mill run <goal>` on a goal that is already published (every task
is published, landed, queued or dropped, and at least one is published, landed or queued) does not run anything:
it prints `Goal <goal> is published; watching it until it lands.` and watches the goal as above.
With `--no-watch`, or with `watch_after_run = false`, nothing is watched and nothing runs: the
command prints `Nothing to run: no approved goal or queued task is ready.` and exits. The keys in
`.mill/config.toml`:

```toml
watch_after_run = true    # default true: keep watching after mill run publishes the goal
watch_interval  = "1m"    # default 1m, at least 10s: the time between keeper passes
```

<a id="merge-detection-on-its-own-timer"></a>
**Merge detection on its own timer.** A watching `mill run` (unless `--no-watch` or
`watch_after_run = false`) checks for merges on its own timer from the moment it starts, not only
once the goal is published: every `merge_check_interval` it fetches the remote once and lands each
published task of every watched goal whose review reached the base branch, printing
`<task>: merged on the forge; landed`. The combined check of each keeper pass covers every watched
goal too. A PR you merge while other tasks are still running or in their gates is landed at once,
and its children are published, without
`mill sync`. A check that fails prints `merge check failed: <reason>; checking again in 1m` and
does not stop the run. Each check also refreshes the [notes PRs](#needs-you-mill-needs) listed in
Needs you, and records its time, which Needs you uses to flag merges not checked for more than
5 minutes. Each `mill keep` pass checks for merges the same way before it retries publish hooks.

```toml
merge_check_interval = "1m"   # default 1m, at least 10s: the time between merge checks; unrelated to merge_check_cmd
```

A failed keeper pass for one goal does not stop the watch: it is printed as
``mill run: <goal>: <error>; the watch goes on with the other goals; fix the cause or run `mill run <goal>` ``,
and the other goals are still checked and kept. Apart from Ctrl-C and having nothing left to watch,
the watch stops early, with a non-zero exit, in these cases:

- it cannot list the watched goals or their ready tasks:
  ``mill run: watching: <step>: <error>; fix the cause, then run `mill run` or `mill keep --watch` to watch again``;
- running newly added tasks fails:
  ``mill run: running the new tasks of <goal|the approved goals> failed: <error>; fix the cause, then run `mill run` ``
  (`mill run <goal>` when the run has a goal argument);
- the login has expired while running newly added tasks;
- a record of the watch cannot be written.

**Merge order: `mill review waves`.** It lists the open review branches (published, not yet
landed) in merge rounds, with each PR and the branch it merges into:

```
Round 1 (merge now, any order):
  g1/a  https://example.test/pr/1  into main
  g1/c  https://example.test/pr/3  into main
Round 2 (after round 1; GitHub retargets to main):
  g1/b  https://example.test/pr/2  into review/g1/a  waits for #1 (g1/a)
Queued approvals:
  g1/d: publishes after g1/b lands
```

- **Round 1** holds the tasks that do not wait for another open review branch. They can be merged
  now, in any order.
- **A later round** holds a stacked task that waits for an open parent. Its round is one more than
  the highest round of its unlanded parents, so it comes after them. Merge it after the earlier
  rounds: once its parent's PR has merged, GitHub retargets the child PR to the base branch (see
  [Publish hooks](#publish-hooks)). A child is listed `into` its parent's review branch until then.
- The rounds are computed over every goal. `--goal g1` only limits what is listed, and a round
  with nothing left to list is dropped, keeping the numbers of the rest.
- **Queued approvals** are approved tasks that wait for parents to land. They publish by themselves
  on a later `mill keep` pass, once those parents have landed (see **The approval queue** above).
- With nothing open, `mill review waves` prints `No open review branches.`

`mill review waves --json` prints one `mill/review-waves@1` document. `goal` is present only with
`--goal`. `rounds` lists `{round, tasks}`, and each task has `task_id`, `goal_id`, `pr_url` (empty
when no hook reported a URL), `review_branch`, `target_branch` and `wait_for` (its parents that
have not landed). `queued` lists `{task_id, goal_id, after}`, where `after` are the parents still
to land. Empty lists are `[]`.

After `mill review approve` or `mill keep` publishes a stacked PR (one that targets another task's
review branch), the text output ends with a hint, for example
``Stacked PRs published: see `mill review waves --goal g1` for the merge order.`` When the run
published for more than one goal, the hint reads ``see `mill review waves` for the merge order.``
Nothing is printed when no stacked PR was published, and `mill keep --json` never prints it.

**Merge-first items and draft PRs.** A stacked PR has to merge after its parent, so mill tells the
forge and the reviewer about it (the example hooks in `hooks/github` and `hooks/bitbucket`):

- The hook document (`mill/hook@1`) carries `merge_first`: the task's dependencies that are
  published or landed, in plan order (see the table under [Publish hooks](#publish-hooks)).
- On GitHub the PR body gets a **Merge first** checklist, one item per dependency
  (`- [ ] Merge #1 (g1/a) first`). An update of an open PR ticks the items whose dependency
  landed and leaves the rest of the body alone.
- On Bitbucket the PR gets one task per dependency that has not landed, `Merge #1 (g1/a) first`.
  An update creates the missing ones and resolves the tasks of dependencies that landed, so the
  merge dialog shows what is still open.
- Both forges get a `mill/merge-order` commit status on the PR's head commit: GitHub `pending`
  with the description `waits for #1` while the PR targets a dependency's review branch, then
  `success` once it targets the base branch. Bitbucket shows the same as `INPROGRESS`, then
  `SUCCESSFUL`. The status turns to success when mill runs the update hook after the parent
  lands (`mill sync` or `mill keep`), not when the forge retargets the PR by itself.

A stacked PR is opened as a **draft**, and mill never changes the draft flag afterwards: the
hook sets it only when it creates the PR (`MILL_GITHUB_DRAFT=0` or `MILL_BITBUCKET_DRAFT=0` creates
ready-for-review PRs instead). Forges refuse to merge drafts, so **marking a stacked PR ready for
review is your step**, taken once its merge-first items are ticked. Until then `mill sync` and
`mill keep` leave the draft alone.

**`waits for #N`.** A stacked PR that still waits for its parent is shown as waiting, not as a
merge:

- `mill needs` lists it as `g1/b #2 — waits for #1 (g1/a)` with the PR link under it; a PR that
  targets the base branch is `g1/a #1 — review and merge` (see [Needs you](#needs-you-mill-needs)).
- `mill review waves` puts it in a later round, as `into review/g1/a  waits for #1 (g1/a)`.
- The dashboard's task tree shows `+ waits for g1/a` under the pending task, and the merge order
  (`w`) shows the same waits. A long list wraps onto the next line instead of being cut off.

**What a published branch contains.** `review/g1/a` on the remote is one squashed commit with
the task's whole change, not its attempt history. The message holds a description (title,
spec, acceptance) and trailers: `Mill-Task: g1/a`, `Mill-Goal`, and for a stacked task
`Mill-Base` (the parent's published commit). The commit is stacked on its parent: the first
parent of `review/g1/b` is `review/g1/a`'s commit, so a forge shows only b's own change.
A task whose dependencies have not been published is not pushed (it is queued, see above), and
a fan-in task waits for its other dependencies to land. Approving again force-pushes with a lease.

**Syncing.** After you merge on the forge, `mill sync` fetches and detects what landed, by
`ancestor` (merge commit), `patch` (squash or rebase merge with the same patch) or `trailer`
(the `Mill-Task` trailer survived an edited merge). Children of a landed task are restacked
onto `<remote>/<base_branch>`, re-gated and re-published, so their review branches track main.
`mill sync` then drains the approval queue, as `mill keep` does: each queued task whose
dependencies now allow it is published, parents first, and the summary says so:

```
Published from the queue: g1/b as review/g1/b at 3f9a1c2d
Queued: g1/c — publishes when g1/b lands; run `mill sync` after merging it
```

`Published from the queue:` names a task that went out, and `Queued:` a task that still waits,
with the reason. `mill sync --json` carries them under `queue.published[]` (`task_id`, `ref`, `sha`)
and `queue.waiting[]` (`task_id`, `reason`). So with `publish = "auto"` the loop is: `mill run` publishes what it can,
you merge a PR on the forge, `mill sync` lands it and publishes the children that waited for it.
**Merged-parent guard.** Before `mill sync` re-publishes a child, it asks the remote
whether the review branch of each published parent is still open. This matters when someone merges
the parent's PR after the sync fetched. If the parent landed, the child is restacked onto the base
branch and published from there, and its hook sees the parent's branch as `previous_base`. If the
parent's branch was merged or deleted but its changes are not in the base branch, the child is
blocked, with the fix: open a pull request from the parent's review branch into the base branch,
merge it, then run `mill sync`. If the remote cannot be queried, nothing is published and the
command says to run `mill sync` again.

In a goal, `mill sync` pipelines these restacks: a child is restacked while its parent's gate is
still running, and the gates take turns in `max_parallel_gates` slots. With `gate_rerun` (the default), a restack gate that fails
re-runs only its failing tests once (see Triage above): a command that passes on the re-run counts
as flaky, is recorded as `gate-flaky` and the restack goes on; a command that fails again is red.
When every task of a goal has landed, the goal becomes `landed`.

**Cleaning on land.** At the end of each sync (so also during `mill keep`), after the children
of newly landed tasks were restacked, sync cleans up the tasks that landed in that pass, as
`clean_on_land` in `.mill/config.toml` says:

| `clean_on_land` | removes |
|---|---|
| `"all"` (default) | worktree, local `mill/*` branch and the remote `review/*` branch |
| `"local"` | worktree and local branch; the remote review branch stays |
| `"off"` | nothing |

It does what `mill clean` (with `--remote` for `"all"`) does for that task: a remote branch is
deleted only while it still points at the published commit. A worktree with uncommitted changes
is kept, together with its branch, and reported. A remote review branch that moved because the
reviews of other tasks of the same goal were merged into it (a child PR merged into its parent's
review branch) is also removed, once the task has landed: mill checks that every commit added
to the branch is a merge of a landed or re-published review branch of that goal, and leaves the
branch alone, naming the offending commit, otherwise. The sync summary lists what was cleaned up
("Cleaned up:") and what was not ("Not cleaned up"); `mill sync --json` and `mill keep --json`
carry them as `cleaned` and `not_cleaned`. Cleanup problems never fail the sync.

**Cleaning.** `mill clean` removes the worktree and local `mill/*` branch of every landed task,
clears its recorded worktree path and records a `task-cleaned` event; the branch row and history
stay. Tasks that are not landed are never touched. `--remote` also deletes the task's
`review/*` branch on the remote, but only when it still points at the published commit: a branch
the forge already deleted is skipped, and one that moved is left alone with a message.
`--dry-run` prints what would be removed and changes nothing. It ends with a summary (worktrees,
branches, remote branches, skipped with reasons). Running it again is harmless. Sync already
cleans up tasks as they land (see `clean_on_land`); `mill clean` remains for tasks that landed
before that, ones sync could not clean (a dirty worktree), or with `clean_on_land = "off"`.

### Publish hooks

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
- Hooks run **parents before children**. A child is published only once its parent is published
  or landed, so the parent's hook has already run; `mill review approve --goal` publishes parents
  first too.
- A hook that runs past `hook_timeout` is killed, with everything it started in its process group,
  and counts as timed out.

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
| `previous_base` | the base before an update changed it; absent when it did not change |
| `head_sha` | the published commit |
| `remote`, `remote_url` | the git remote mill pushes to and its URL |
| `parent_task_id`, `parent_review_branch` | the published parent of a stacked task; absent for a bottom task |
| `stack_position` | 1 for the bottom of a stack, 2 for the task stacked on it, and so on |
| `merge_first` | the task's dependencies that are published or landed, in plan order, as `{"task_id", "review_branch", "pr_url", "pr_number", "landed"}` objects (an empty list when none). `pr_url` is empty when no hook reported a URL, `pr_number` is 0 when it has none, and `landed` is true once the dependency landed. The GitHub and Bitbucket hooks use it for the merge-first items below |
| `verifier` | `{"verdict", "summary"}`: the task's latest verifier verdict |
| `gate` | `{"passed", "sha"}`: the task's latest gate result and the commit it ran at |
| `cost_usd` | what the task has cost so far |
| `skipped_tests` | the test skips the task added: a list of `{"file", "line", "reason"}`, plus `"test"` (the test's name) when [test reports](#test-reports) named it (an empty list when none) |
| `ci_probe` | `true` on a `status` event for a CI probe branch, otherwise `false`. Then `task_id` is empty, `goal_id` is the goal and `review_branch` is `review/<goal>/ci-probe` |

**The status event for a CI probe.** `mill review approve --goal g1 --ci-probe` runs the status
hook with `ci_probe` set to `true` for the probe branch `review/g1/ci-probe`, which holds the goal's
tasks merged together (see [Reviewing](#reviewing-publishing-and-syncing)). There is no task and no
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
be configured, and the task must be published.

**Retrying a failed publish hook.** When a publish hook fails and opens no PR, the task shows as
`PR not opened: <reason>` in [Needs you](#needs-you-mill-needs), with `mill hook run <task>` as its
command (key `H` in the dashboard). Each `mill keep` pass, including `mill keep --watch`, runs such a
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

**Checking hooks.** `mill doctor` checks `on_publish`, `on_update` and `status`. Each program must be on
`PATH` or an executable file (a relative path counts from the repository root). Then the command
runs once with `MILL_HOOK_CHECK=1` and no stdin, and must exit 0. A hook script should use that
variable to check its prerequisites and exit: the example scripts check that `curl`, `jq` and the
token are present, and that the forge API answers for this repository. Doctor reports `skip` for a
hook that is not configured. A hook check that finds a warning, such as the status-permission probe
in the GitHub and Bitbucket setup below, reports `warn`.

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

**Delete the branch when a PR merges.** Turn on the forge's setting that deletes a pull request's
source branch on merge, so that open child PRs are retargeted:

- GitHub: in the repository settings, under Pull Requests, enable **Automatically delete head
  branches**.
- Bitbucket: enable **Delete source branch after merging** for the repository.

**Merge a stack bottom-up, after all its PRs exist.** A PR cannot be opened against a parent
branch that is already gone. If you merge and delete a parent's branch before its child's PR
exists, the hook cannot open that child's PR. So first let every PR of the stack exist (run
`mill review approve --goal` or `mill keep --watch`), then merge from the bottom of the stack up.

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

<a id="the-forge-parent-check-on-publish"></a>
**The forge parent check on publish.** With a status hook that answers
[`pr-state`](#forge-queries-pr-state-and-pr-list), a publish by `mill run` (auto-publish) or by a
`mill keep` pass (including the watch after `mill run`) of a task stacked on `review/<parent>`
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

### Optional admin guards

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

### CI status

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
- `checks` lists the review's checks (such as CI jobs). Each has a `name` (required), a `state`
  (required), and optional `url`, `summary` and `log`. A `summary` longer than 2 KB (2048 bytes) is cut
  at a character boundary.
- `log` is optional: the failing log lines of the check, at most 4096 bytes. Only the last 4096
  bytes are kept, cut on a line boundary. The bundled GitHub and Bitbucket hooks fill it, so a CI
  fixer is given the lines that failed, not only the job URL.

mill reads the last JSON object that starts a line on stdout. Invalid output is a failed run: a
hook that exits non-zero, times out, prints no such object, or has a wrong `schema`, a state
other than the four above, or a check without a name, is reported on stderr like any failed hook,
and no CI status is recorded for that run. The last recorded status stays in place.

**When mill queries it.** Mill queries the status hook for published tasks in two places, and
both run after the pass has published, so a task that was just published or re-published is
queried at its new head:

- at the end of `mill sync`;
- at the end of each `mill keep` pass (including `mill keep --watch`).

A task is queried when nothing is recorded for its published head, the latest record is for an
older head, its state is not final (`pending` or `none`), or the last query is at least
`status_interval` old. `success` and `failure` are final; a final state is not queried again until
the interval has passed. Due tasks are queried one at a time, in publish order (the order in
which they were first published), so the CI lines and `CI:` entries from one query round follow
that order. `mill hook run <task> --event status` runs the hook once, on demand.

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
  [Needs you](#needs-you-mill-needs).

The example hooks `hooks/github/pr.sh` and `hooks/bitbucket/pr.sh` answer both. On GitHub a PR is
`merged` when `merged_at` is set, `closed` when it was closed unmerged, else `open`; on Bitbucket
`MERGED` is `merged`, `DECLINED` and `SUPERSEDED` are `closed`, and `OPEN` is `open`. Their
`pr-list` prints only open PRs whose source branch matches the pattern (`progress/*` matches
`progress/g66`, not `review/g1/a`). An API error makes either exit non-zero with a
`github hook: ...` or `bitbucket hook: ...` message on stderr.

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

**Where it shows.** `mill review` has a CI column: the state of the latest record when it is for
the published head, `-` when nothing is recorded, and `stale (<sha8>)` when it is for an older
head (the branch was published again and the forge has not reported on the new head yet).
`mill review show g1/a` and `mill task show g1/a` print a `CI:` block with the state, the head,
the URL, and the failing checks with their URLs. It is omitted when nothing is recorded. The
`--json` output carries the same fields under `ci`.

**Fixing CI failures (`ci_fix`).** With `ci_fix = true`, each `mill keep` pass looks for published
tasks whose latest status is `failure` at their current published head that no earlier pass has
acted on. For each one, mill runs the fixer: the failing checks become findings with the source
`ci`, and the fixer makes a new implement attempt on the task's branch. When the fixer's result
is verified (the gate and the verifier pass), mill publishes it again, which runs `on_update`,
and the next query checks the new head. Each failure is fixed once.

Before it runs the fixer, mill checks whether the failure can be the task's own. The fixer is told
the commit CI tested (the published SHA), so a failure it cannot reproduce at its head is not taken
as nothing to fix. Two cases do not run the fixer:

- **Stale base.** When the failing run's base is behind the task's restack target (the remote base
  tip when its dependencies have landed or it has none, otherwise its parent's head), the failure may
  come from the old base. mill restacks the task and re-publishes it, logs `<task>: CI failed at
  <sha> on a stale base; restacking onto <tip> and waiting for the new CI result`, and records a
  `ci-stale-base` event. The task stays published and waits for CI on the new head.
- **Tree differs.** When the tree of the commit CI tested differs from the tree a publish would build
  now from the gated head (the published commit was built on a parent that lacked something, or the
  parent moved), mill re-publishes the task instead of running the fixer, and records `ci-republished`.
  A publish refusal is reported by that re-publish; the fixer does not run.

**Nothing to change.** When the fixer commits nothing, the task is not blocked: it stays published,
mill logs `<task>: CI fixer found nothing to change; left published` and records `ci-fix-nothing`.
`mill needs` shows the note `CI fixer found nothing to change` on that task.

The fixer is an ordinary implement attempt, so `max_attempts` (default 3) caps it. When the fixer
does not get the task verified, or the failure cannot be recorded for it, the task is blocked, and
its reason says what happened, for example `keeper: CI failed at 1a2b3c4d: test; the fixer did not
get it verified: <reason>`. Fix the cause, then unblock the task as for any blocked task. `ci_fix`
does nothing without a status hook.

**Restack gate (`restack_gate`).** `restack_gate` in `.mill/config.toml` says what gates a published
task that `mill keep` restacked onto a moved base. Only the keeper's own restack step defers to
CI. Restacks done by sync still gate locally, whatever the value: those of `mill sync` and of the
sync that starts each `mill keep` pass (for example children of a landed parent).

```toml
restack_gate = "local"   # "local" (default) or "ci"
```

- `"local"`: mill rebases the child, runs the gate on the new head and then re-publishes it.
- `"ci"` with a status hook (`status` set): the keeper re-publishes the restacked child without a
  local gate run, and records a `gate-deferred-to-ci` event for it. The review's CI checks the new
  head: the CI status is the check, and a failure there starts the fixer with `ci_fix` (see above).
  A gate that already passed on the same tree is still reused, so no gate runs. Restacks that
  needed the resolver agent still gate locally, whatever the value.
- `"ci"` without a status hook: mill falls back to `"local"` and gates restacked tasks itself.
  `mill doctor` warns about this: `restack_gate = "ci" but no status hook is configured`. Set
  `status` (see CI status above), or set `restack_gate = "local"` to silence the warning.

Any other value is a configuration error and is refused when the config is read.

### Versioned JSON documents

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
| `mill/hook@1` | stdin of the [forge hooks](#publish-hooks) |
| `mill/status@1` | stdout of the [status hook](#ci-status) |

Within `@1`, fields are never removed, renamed or retyped. Any change to the field set of a document
needs a new `@2` schema. The field sets are pinned by the golden files
`internal/cli/testdata/json-documents.golden` and `internal/hook/testdata/json-documents.golden`,
which are regenerated only for an intentional change, with
`go test -run TestJSONDocumentFields -update`.

### Keeping branches mergeable: `mill keep`

```
mill keep [<goal>] [--watch] [--interval 5m] [--combined] [--json]
```

`mill keep` keeps verified and published branches mergeable while main moves. It works during
a run and leaves a task that is being worked on alone, naming it as busy. One pass does the following:

- **Fetches and syncs** like `mill sync`: detects merged reviews and marks them landed.
  Before a pass runs a fixer, a resolver or a re-publish, it checks whether the task has merged
  meanwhile: the base is fetched at most once a minute, and a merged task is landed instead of
  acted on. So a merge made during a pass is noticed without waiting for the next pass.
- **Rebases lazily.** Only branches that would conflict with their base are rebased; the others
  are left alone. Fan-in tasks are restacked onto their moved dependencies.
- **Pipelines restacks**, as `mill sync` does. In a goal, a child is restacked while its
  parent's gate is still running; the gates take turns in `max_parallel_gates` slots. A
  restacked tree that already passed the same gate is reused (see gate reuse above).
- **Reuses recorded resolutions (rerere).** Conflicts that were resolved before are replayed.
- **Asks the resolver agent** for the conflicts rerere does not know.
- **Fixes red gates.** When a restacked branch's gate turns red, the fixer agent runs. With
  `restack_gate = "ci"`, published tasks that the keeper's own restack step moved are checked by
  CI instead (see Restack gate above).
- **Re-publishes** published tasks whose branch changed, so `review/*` follows.
- **Publishes the approval queue** last, dependencies first: each approved task is published as
  `mill review approve` would. One still refused only because of a dependency stays queued and
  is listed under Waiting with the reason; any other refusal or error blocks the task with a
  reason naming the publish failure.
- **Runs the combined check** when at least two branches are ready (or with `--combined`): all
  ready branches are merged onto `<remote>/<base_branch>` in a throwaway worktree and the gate
  runs there. A red run is re-run once before it counts (see Combined check below). When it still
  fails, mill reports the culprit and its partner with the failed commands. Neither task is blocked.

**A task that lands during a pass is skipped.** When a merge on the forge lands a task while a keeper
pass runs, the pass re-reads the task's status before it restacks, fixes, re-publishes or publishes
it. A task that is no longer published or verified (it landed) is skipped and the pass goes on: a
task that landed during the pass is not an error, and the pass does not fail or stop `mill run`'s
watch because of it. A task skipped by this re-check prints `<id>: skipped: <reason>`, and
`mill keep --json` lists it under `skipped` as `{"task_id", "reason"}`. A task that lands (or is
dropped) while the pass is already acting on it may instead print
`<id>: landed during the pass; skipped` (or `dropped`); it is not listed under `skipped`. A skipped
task that merged is landed by the pass; any other is decided again on the next pass.

The summary lists Landed, Rebased, Resolved by rerere, Resolved by agent, Fixed, Republished,
Published from queue, Waiting (with the reason), Needs approval (approved tasks whose fixer changed
files, see Reviewing above), Blocked (with the reason; inspect with `mill task show <id>`) and
Combined check, or prints `Nothing to do.`. A pass that completes exits 0, even with blocked tasks.

A `Republished` line (in the `mill sync` and `mill keep` summaries alike) is `<task>  <ref> at <sha>`.
When the republish hook opened a new pull request, the line ends with `  new pull request <url> (was <old>)`:
`<url>` is the pull request the hook printed and `<old>` the one recorded before. The suffix is
left out when the hook printed no URL or the same URL as before. In `--json` output the same entry
carries `pr_url` (the new pull request) and `prev_pr_url` (the previous one), both omitted when
not set. They appear in `mill sync --json` under `republished[]`, and in `mill keep --json` under
`keeper.republished[]` and `keeper.sync.republished[]`.

**Combined check: logs.** Each combined check writes its gate logs to `.mill/runs/combined/combined-<id>`
(the name has no leading dot, so `ls` shows it). Its events are `combined-started`, when the check
begins, `combined-probe` for each probe, and `combined-stopped` when it ends without a verdict.
A finished check is also recorded as `combined-checked`.

**Combined check: one re-run before bisecting.** A combined gate run that fails is re-run once
before its failure counts, and before mill bisects a red merge order for the culprit. The re-run
covers only the failing commands: for a command that matches the `rerun` key it runs just the tests that failed
(with the `go` profile, `go test -run`), and any other command, or one whose failures cannot be
read, is re-run whole. If the re-run passes,
the failure is not a clash: mill records a `combined-flaky` event that names the commands and tests
that failed once, reports them, and does not hold the branches back. If the re-run still fails, or
cannot decide, the failure counts as before.

**Combined check: a branch merged during the check.** Before each probe after the first, mill
fetches the remote (at most once per merge-recheck interval, a minute by default) and checks whether
a ready branch has merged into the base meanwhile. If one has, the check stops without a verdict,
nothing is reported as red and no branch is blocked. Its log line is
`combined check: stopped, <ids> merged during the check; the next pass rechecks`, and the keep
summary reads `Combined check: stopped (<ids> merged during the check; the next pass rechecks).`
The check then releases the claims it holds on the ready branches. The next pass lands the merged
branches (as `mill sync` does) and rechecks the branches that are still ready.

**Combined check: how a failure is reported.** The branches are merged in order, and each branch
is probed with the ready branches it stacks on (its dependencies that are also ready, directly or
through other tasks), so a stacked branch is never judged without its ready parents. A red probe
does not steer the search when its re-run passes (`green on re-run`) or when every failing test it
reports also fails on the base alone (`fails on base too`); it counts as green. The base is probed
once, at the first red probe, and is listed as `[base]`. If the base itself is red and its failing
tests are unknown, the check fails with `mill keep: bisect: the base with no branches is red and its
failing tests are unknown; fix the base or report its failing tests`. That message ends with the last 20
lines of the output of the base's first failing command, so you can see why the base is red.

A red check prints `Combined check: failed.`, then `culprit: <task>` and one verdict line:

- `red on top of its dependencies with the base`: the culprit is red alone on top of its ready
  dependencies, and those dependencies are green without it.
- `partner: <task>`: the culprit is red only together with that one partner (each with its
  dependencies), and that set is green without the culprit. mill records a `combined-conflict` event
  and writes the pair into both tasks' reasons; neither task is blocked.
- `red only together with several of <tasks>, never with one alone`: the culprit is red only with
  a set of earlier branches, and none of them is red with it alone.

Then one line per probe, in the order they ran: `probe <n> [<tasks>]: red` or `green`, with
`(green on re-run)` or `(fails on base too)` when the probe did not count as red, and `[base]` for
the base alone. `failed: <what failed>` names the commands and tests of the probe that decided. When a
result is reused because nothing changed since the last check, the first line carries the note
`(cached: nothing changed since the last check)`, on a failed check as well as on a passed one:
`Combined check: failed (cached: nothing changed since the last check).` is followed by the same
culprit, verdict and probe lines, and `Combined check: passed (<n> branches merged: <branches>)
(cached: nothing changed since the last check).` stands alone.

Flags:

- `<goal>`: only keep this goal's tasks. An unknown goal fails and lists the existing goals.
- `--watch`: repeat the pass every `--interval` until interrupted (Ctrl-C), then exit 0. With a
  `<goal>`, it also exits 0 once the goal lands, after printing `Landed: <goal>`, and a failing
  pass ends the watch with a non-zero exit. Without a goal, the watch covers every unlanded goal
  with a published or verified task, including verified tasks still waiting for review (unlike
  `mill run`, which counts only approved ones), and a goal whose pass fails is
  printed as ``mill keep: <goal>: <error>; the watch goes on with the other goals; fix the cause or run `mill keep <goal>` ``
  without ending the watch. Without a goal but with `--combined` or `--json`, the watch is the
  single-scope one and a failing pass ends it. The lock is released between passes.
  Without a goal, when a live watch already covers the repository (a goal-less `mill keep --watch`,
  or a `mill run` watch), the command prints `already watched by mill <command> (pid <pid>)` and
  exits 0 without starting a second watch. The dashboard's auto-watch (see
  [the dashboard](#tui)) starts this same command; `auto_watch = false` turns that off.
- `--interval <duration>`: time between passes with `--watch` (default `5m`, at least `10s`).
- `--combined`: only fetch and run the combined check; nothing is rebased.
- `--json`: print one document per pass with `"schema": "mill/keep@1"`, holding the keeper
  result (`keeper`, null with `--combined`) and the `combined` result. Progress goes to stderr.
  `keeper.queue` holds `published` (`task_id`, `ref`, `sha`) and `waiting` (`task_id`,
  `reason`); both are empty arrays when nothing is queued.

**mill only ever pushes `review/*` branches.** It never pushes to `main` or any other branch;
merging stays with you and your forge.

**Lock files.** Concurrent `mill keep`, `mill sync` and `mill run` in one repository do not step on
each other through three lock files:

- `<git common dir>/mill-git.lock` (for example `.git/mill-git.lock`) serializes `git fetch`, `git
  push` and the delete of a review branch across mill processes, so two of them do not clash with
  `cannot lock ref`. It is held only around each fetch or push, not for the whole command. A
  process that finds it held waits for it, up to 10 minutes. If it is still held then, the command
  fails with `git lock <path> still held after 10m0s: another mill process may be stuck in git
  fetch/push; stop it and retry`. Ctrl-C during the wait ends the command with `wait for git lock
  ...`. Stop the stuck mill process, or wait for the one holding the lock, then run the command
  again.
- `<git common dir>/mill-worktrees.lock` (for example `.git/mill-worktrees.lock`) serializes
  `git worktree add`, `remove` and `prune` for the whole repository, one at a time.
- `.git/worktrees/<name>/mill-worktree.lock` holds one task worktree exclusively while mill
  rebases, merges or commits there. Another process that needs that worktree waits for it.

A crash can leave `index.lock` in a task worktree. When a restack finds one that is older than one
minute and no git process is running in that worktree, mill removes it and logs a line saying so.
A younger `index.lock`, or one while a git process may still be running there, is left alone.

Exit codes: 0 ok, 1 error, 2 usage error, 3 check failed, 4 task or goal not verified.

### TUI

```
mill tui
```

`mill tui` is a terminal UI for the whole workflow: one dashboard that you can watch without
switching screens. It lists the goals of every repository in the shared store. Start it in a
repository: that repository is used for items with no recorded repository, and each action runs in
the repository of the goal or task it acts on. Bare `mill` with no arguments opens the same
dashboard when stdin and stdout are both terminals; otherwise it prints the usage text to stderr
and exits with code 2. It has three panes, and the output panel that shows the result of actions:

- **Goals**: every goal, newest first, as `id`, status, a progress bar, `done/total`
  tasks, spend and title. The bar fills with tasks that are landed or verified; dropped tasks
  are not counted. A `!` after the spend means the goal has items in Needs you.
- **Tasks**: the task tree of the goal selected in Goals (the same tree as
  `mill goal graph`). Each row shows the attempt (`#2`, or `-` before the first attempt), the
  cost and the task's status colour. A running task also shows its current step and how long
  it has run, as `▸ <step> <duration>`. A claimed task shows its claim activity and the time spent
  in that activity (since the claim, before any activity is set), whichever process holds the claim:
  `▸ sync: gate 3m`, or `waiting for load` while a gate waits for the machine load. The combined
  check (see [Keeping branches mergeable](#keeping-branches-mergeable-mill-keep)) has a row of its
  own, in the Tasks pane of each goal whose branches it merges. While it runs, the row shows how
  many branches it merges and the current probe with its elapsed time
  (`combined check  3 branches  probe 2 4m`), or `starting` with the time since the check began,
  before the first probe. When it is done, the row shows `green`, `red:` with the culprit and its
  partner, or `stopped`. Its gate log opens with `g`. The footer counts the tasks by status.
  Above the task tree, the **keeper line** shows the goal's keeper watch (see
  [Keeping branches mergeable](#keeping-branches-mergeable-mill-keep)). It covers whichever process
  runs the watch: `mill run` after publishing, `mill keep --watch`, the dashboard's `k`, or the
  dashboard's auto-watch (below). Its forms:
  - `keeper: pass running 40s`: a keeper pass is working now, for how long;
  - `keeper: <what the last pass did> 2m ago, next pass in 4m`: the watch is live; what its last pass
    did, when that pass ended, and when the next one is due (or `next pass due`);
  - `keeper: watching, first pass starting`: the watch is live and no pass has ended yet;
  - `keeper: no watch running; press k to start one`, with `(last pass 3h ago)` when a watch ran
    before;
  - `⚠ keeper: last pass failed: <error>; press k to start a watch` (`press k to restart it` when a
    watch is live): the last pass failed and the watch stopped with it.

  The line is shown when a watch covers the goal or the goal has published tasks. The `⚠` warning
  (drawn in yellow) appears when the goal has published tasks but no watch is running, or when the
  last pass failed. The line is drawn from what the watching process records. The dashboard starts
  watches in two ways: on its own (see Auto-watch below), and with `k`, which runs
  `mill keep <goal> --watch`. Pressing `k` again stops that watch. `k` stops only a watch this
  dashboard started with `k`: it does not stop the detached auto-watch, or a watch run by
  `mill run` or from a terminal. While one of those runs, `k` still starts a watch of the goal
  beside it.
- **Needs you**: the items across all goals that wait for you, and nothing else. Each
  row reads `<task> #<PR> — <what>` (the goal id for a goal-level item) and in brackets the
  key that does it; the task's title is in its detail view. The pane says `nothing needs you`
  when it is empty. It scrolls when its items do not fit. See
  [`mill needs`](#needs-you-mill-needs).
- **Output**: the output of the last action (`mill sync`, `mill run` and the others), at the
  bottom of the dashboard.

**Auto-watch.** With `auto_watch = true` in `.mill/config.toml` (the default), the dashboard starts
`mill keep --watch` on its own for a repository when an unlanded goal of it has a published or
verified task and no live watch covers that goal. The watch is detached, runs in the repository
root and covers every unlanded goal of the repository, as `mill keep --watch` without a goal does.
Its output goes to `.mill/runs/keep-watch-<YYYYMMDD-HHMMSS>.log` (UTC time of the start). The status
line shows `started a watch for <repo> (pid <pid>)`, and the output panel notes
`started mill keep --watch in <repo> in the background; log <path>`.

An auto-started watch that fails is not started again at once. A failure is one that stops the
whole watch (such as a combined check that could not run, or a failure to read the goals), a watch
that exited without recording or stopping itself, or a start that did not work. A single goal's
failed pass is not one: the watch goes on with the other goals, and no backoff follows. The wait
after the 1st failure in a row is 1m, then 2m, 4m and so on, up to 15m. While it waits, the keeper
line reads
`⚠ keeper: the watch the dashboard started failed: <error>; next start in <wait> (k starts one now)`;
a start that did not work shows `auto watch <repo>: <error>; retrying in <wait>` in the status line.
When the wait is over, the next refresh starts a watch again. Once such a watch is live and its last
pass has ended without an error, the failures are cleared.

Set `auto_watch = false` in `.mill/config.toml` to turn auto-watch off. The dashboard then starts no
watch: a goal with published tasks and no watch shows `⚠ keeper: no watch running; press k to start
one`, and you start one with `k`.

**Frames.** Every pane is framed with box-drawing borders, and its title sits in the top border.
The focused pane's border is highlighted, so you can see which pane the keys act on.

**Dependency highlighting.** The selected task in Tasks is marked `>`. Every task it waits on,
directly or through others, is marked `↑` (the dependency path), and every task that waits on
it, directly or through others, is marked `↓` (its dependents). The footer explains the marks.

**Layout.** The panes are stacked in one column, each at the full width: Goals, Tasks, Needs you
and then the output panel. From 120 columns (wide terminals):

- Goals is sized to its rows, up to about 25% of the height (titles are capped at 40 characters,
  with `…` when cut);
- Tasks gets the remaining height, at least 6 lines;
- Needs you is sized to its items, up to 30% of the height, and it scrolls beyond that;
- the output panel is 8 lines. On short terminals it shrinks first, then Needs you, then Goals.

Narrower terminals keep the same order and divide the height in fixed shares.

**Pane navigation.** `tab` and `shift+tab` (also `→` and `←`) move the focus between Goals, Tasks and
Needs you, and the focused pane's border is highlighted.
`↑` and `↓` move the selection in the focused pane. `enter` opens the detail of the selected task
(spec, verdict, gate results, diff and log tail) and `esc` goes back. `v` opens the review queue
(verified and published tasks) and `esc` goes back. `w` opens the merge order of the selected goal
(the goal of the selected task or Needs you item in those panes) and `esc` goes back: the same
rounds as `mill review waves --goal <goal>`, each PR with its task, link, target branch, the
tasks it merges after and its CI state when known, then the queued approvals; a goal with
nothing published says `nothing to merge`. Merge items in Needs you show their round, such as
`(round 2)`. The view refreshes with the dashboard. `?` shows the key help and `q` quits.

**Action keys.** Actions act on the selection of the focused pane. The TUI never changes state
itself: each action runs the matching `mill` command as a subprocess, and its output appears in
the output panel, so locking and recovery behave exactly as on the command line.

| Key | Action (pane) |
| --- | --- |
| `A` or `enter` | approve the selected draft plan (Goals); `A` also approves the plan of the goal shown in Tasks or the selected "approve the plan" item in Needs you |
| `n` | plan a new goal, from a typed description (Goals) |
| `R` | run the selected goal (Goals, or a "run the goal" or stuck item in Needs you) in the background: `mill run <goal>` runs detached, in its own session, with its output appended to `.mill/runs/<goal>-run.log` (`tail -f` it, or watch the Tasks pane), and quitting or restarting the TUI never interrupts it |
| `k` | keep the goal mergeable (`mill keep --watch`); press again to stop (Goals, Tasks, or a no-watch item in Needs you) |
| `a` | approve the selected task for publishing (`mill review approve`): it must be verified or published |
| `c` | request changes: opens `$EDITOR` for the text (`mill review changes`) |
| `x` | reject the task, with a reason (`mill review reject`) |
| `r` | retry the task: blocked, failed or sent back (`mill run`); while a scheduler of its goal runs, the status line shows `retry requested: …` and that scheduler retries it |
| `H` | re-run the publish hook of a "PR not opened" item in Needs you (`mill hook run`) |
| `o` | open the task's worktree: a herdr pane inside herdr, else a tmux window when the host is tmux, else a shell |
| `l` | show the log of the task's latest attempt |
| `g` | open the gate log of the combined check (Tasks, on its row) |
| `p` | pause: interrupt the latest `mill run --retry-blocked` (`r`) or `mill keep` started from the TUI (not a run started with `R`, which runs in the background) |
| `m` | run `mill sync` (any pane). A refusal, for example a held lock, is printed by `mill sync` in the output panel, not on the status line |

**Refused actions.** An action the selection does not allow is refused: nothing runs, and the
status line says why and what to do instead. For example, `a` on a running task reads
`approve t1: task is running; wait for it to be verified`, and `r` on a pending task that has
not been sent back reads that it runs with the next run of its goal (`R` in Goals). `s` (skip)
is **not available**: mill has no skip operation, and the help says so.

**Refresh and locks.** The dashboard checks the store every second with one cheap read of the
store's change token. It re-reads the whole store only when that token moved (or a mill process
finished), so an idle dashboard does almost no work; it recomputes Needs when the store changed and
at least every 30 seconds otherwise. Those reads take no run lock and claim no task, so an idle
dashboard holds no locks. A mill command started by an action
takes the locks it needs, as it does on the command line.

### Needs you: `mill needs`

```
mill needs [--all] [--goal g1] [--json]
```

`--all` lists the items of every repository in the shared store, not only the current one. It
changes nothing, like the rest of `mill needs`.

`mill needs` lists what waits for you, one line per item, in the form
`<goal> <task> #<PR> — <what>  ->  <command>`: the goal, the task (the goal id for a goal-level item),
its PR number (`no PR yet` without one; a `PR not opened` item has neither), a
short imperative for what to do, the reason in brackets when there is one, and the command that
does it:

```
g3     g3 — merges last checked 12 minutes ago  ->  mill run g3
g3     g3/parse #514 — review and merge  ->  merge #514 on GitHub
       https://github.com/acme/app/pull/514
g3     g3/lex #515 — waits for #514 (g3/parse)  ->  merge #514 on GitHub first
       https://github.com/acme/app/pull/515
g4     g4/cli no PR yet — stuck: no run is working on it  ->  mill run g4
g4     g4 — 2 tasks wait for a run  ->  mill run g4
       notes PR #520 — merge when ready  ->  merge #520 on GitHub
       https://github.com/acme/app/pull/520
```

With `publish = "auto"` (the default) there is no approve item: a verified task is published at
once or queued. The example shows merge items (the PR to review and merge, in stack order), a goal
whose merges were not checked recently, a running task that no live run works on (`stuck`), a goal
with pending work and no live `mill run`, and an open notes PR.

**Where merges happen.** A merge item's command names the forge it merges on, from the host of the
remote's URL (`remote`): `github.com` is GitHub, `bitbucket.org` or any host containing
`bitbucket` is Bitbucket, and any other host (or a remote that is not set) says `on the forge`.
No `mill needs` item points at `mill sync`: `mill run` lands what you merged on its own (see
[merge detection](#merge-detection-on-its-own-timer)).

**Stuck tasks.** A task that is `running` while no live process claims it (the run that worked on
it died or was stopped) is listed as `stuck: no run is working on it`, with `mill run <goal>`,
which recovers the interrupted task.

**Stale merge checks.** Mill records when it last checked the forge for merges in the repository
(each check of `mill run`'s merge timer and of each `mill keep` pass). A goal with open PRs whose
merges were checked more than 5 minutes ago, or never, is listed as
`merges last checked N minutes ago` (or `merges never checked`), with `mill run <goal>`, which
checks again at once and then on its timer.

**Notes PRs.** Open PRs from branches that match `needs_branches` (default `["progress/*"]`, glob
patterns such as `progress/*`) that belong to no task, such as progress notes, are listed after
the goal items as `notes PR #N — merge when ready`, with the PR link under them. Mill reads them
with the status hook's [`pr-list` query](#forge-queries-pr-state-and-pr-list): on each merge check
of `mill run`, and in the dashboard when the stored list is older than `merge_check_interval`.
`mill needs` itself shows the stored list and asks the forge nothing. Without a status hook, or
with `needs_branches = []`, no notes PRs are listed.

```toml
needs_branches = ["progress/*"]   # the default; glob patterns (path.Match) of notes PR branches; [] lists none
```
 With
`publish = "manual"` a verified task that is not approved yet also lists
`g3     g3/parse no PR yet — approve for publishing  ->  mill review approve g3/parse`.

A merge item's PR link goes on its own line, indented, right under the item, so you can open the
PR to review and merge it. The title of the task is left out of the line; the task's detail view
shows it.

A stacked item names the PRs it waits for. When one of them is already merged but mill has not
landed its task, it reads `waits for #514 (merged; mill lands it)`. This is checked in
the local repository, so a merge shows once the base branch has been fetched. `mill needs --json`
items carry the task's PR number as `pr_number` when known.

`--goal g1` lists only that goal's items; an unknown goal is an error. The same items show in the
dashboard's Needs you pane, with their keys. A Needs you row reads `<task> #<PR> — <what>` followed by the
key in brackets, such as `g4 — run the goal [R]`; a goal-level row names the goal
in place of the task. The title of the task is shown in its detail view. The item kinds are:

| Kind | Waits for | Command | Key |
| --- | --- | --- | --- |
| `approve-plan` | a draft goal with a plan of tasks to approve | `mill plan approve <goal>` | `A` |
| `run-goal` | an approved goal with pending work and no live `mill run` for it | `mill run <goal>` | `R` |
| `approve-task` | a verified task that is not approved yet; only with `publish = "manual"` | `mill review approve <task>` | `a` |
| `stuck` | a running task that no live process claims: `stuck: no run is working on it` | `mill run <goal>` | `R` |
| `decide` | a task sent back by `mill review changes`, or a blocked or failed task (the reason is shown) | `mill run <goal>`, with `--retry-blocked` for blocked or failed tasks | `r` |
| `stale-merges` | a goal with open PRs whose merges were last checked more than 5 minutes ago, or never: `merges last checked N minutes ago` | `mill run <goal>` | `R` |
| `no-watch` | a goal with published tasks and no live keeper watch covering it: `no keeper watch: merges and CI are not checked`, or `keeper pass failed` with the error, and the minutes since the last pass when there was one; it replaces `stale-merges` for that goal, since no watch checks the merges | `mill keep <goal> --watch` | `k` |
| `merge` | an open review branch in a merge round: `review and merge`, or `waits for #M` (its PR link, CI status and the PRs it waits for) | `merge #N on GitHub` (or Bitbucket, or `the forge`); `merge #M on GitHub first` for a PR that waits for #M | none |
| `hook-failed` | a published task whose latest publish hook failed and opened no PR: `PR not opened: <reason>` (the reason is from the failed hook run, see [Publish hooks](#publish-hooks)) | `mill hook run <task>` | `H` |
| `notes-pr` | an open PR from a `needs_branches` branch: `notes PR #N — merge when ready`; listed after every goal's items, with no goal | `merge #N on GitHub` | none |

Items are listed by goal,
newest first; within a goal by kind (`approve-plan`, `decide`, `stuck`, `run-goal`,
`approve-task`, `stale-merges` and `no-watch`, then `merge` and `hook-failed`), then by merge round and task id;
notes PRs come last. A merge or notes PR item is done on the forge: its command says where. The
dashboard has no key for it, so the `m` shown in a merge item's brackets does nothing.

**Exclusions.** These states need nothing from you and are not listed: a running task; a pending
task that is ready or queued behind a dependency; a blocked or failed task whose reason is
`rate limited:` (the run paused at a usage limit) or `on hold:` (a dependency was rejected; the
decision is on that dependency); a verified task that is already approved and queued to publish, or any verified task with `publish = "auto"`;
a landed or dropped task; and a goal that is still being planned, which has no tasks to approve.

**`--json`** prints one document, schema `mill/needs@1`:

```json
{
  "schema": "mill/needs@1",
  "items": [
    {
      "kind": "merge",
      "goal_id": "g3",
      "task_id": "g3/parse",
      "title": "parse the header",
      "what": "review and merge",
      "command": "merge #514 on GitHub",
      "key": "m",
      "pr_url": "https://github.com/acme/app/pull/514",
      "pr_number": 514,
      "ci": "success",
      "round": 1,
      "mergeable": true
    },
    {
      "kind": "run-goal",
      "goal_id": "g4",
      "title": "add the exporter",
      "what": "2 tasks wait for a run",
      "command": "mill run g4",
      "key": "R"
    },
    {
      "kind": "notes-pr",
      "goal_id": "",
      "title": "Progress notes",
      "what": "merge when ready",
      "command": "merge #520 on GitHub",
      "key": "",
      "pr_url": "https://github.com/acme/app/pull/520",
      "pr_number": 520
    }
  ]
}
```

Each item has `kind`, `goal_id`, `what`, `command` and `key`. `what` is the short imperative without
the task id or title. `task_id` is omitted for goal-level items, `title` (the task's title, or the
goal's for an `approve-plan` item) and `reason` when empty, and `pr_url`, `ci` and `round` appear only
for merge items (`ci` is
`unknown` when no CI status is recorded); a `notes-pr` item has an empty `goal_id` and `key`, and
carries `pr_url` and `pr_number`. With nothing to do, `items` is an empty array and the
text output says `Nothing needs you.`. `mill needs` only reads the store (and the remote's URL from
git): it takes no run lock and claims no task.

### Event stream: `mill events`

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
Replaying these lines in `seq` order rebuilds every goal's and every task's status. The kinds, their
`scope` (goal, task or none), their status flag and their data fields are declared in
`internal/store/eventkinds.go` and pinned by `internal/store/testdata/event-kinds.golden`, which is
regenerated only for an intentional change.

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

### Hosts

A host starts the agent processes. `host.kind` in the config chooses it:

- `auto` (default in a new config): herdr when mill runs inside a herdr pane (`HERDR_ENV=1`)
  and `herdr` is on `PATH`; otherwise tmux when mill runs inside tmux (`TMUX` is set) and the
  tmux binary is found; otherwise exec.
- `exec`: plain child processes. This is the default behaviour everywhere, and everything
  works without herdr or tmux.
- `herdr`: always herdr. Outside herdr (no `HERDR_ENV=1`, or no `herdr` on `PATH`) this is an
  error that names the fix: set `host.kind = "auto"` or `"exec"`.
- `tmux`: always tmux. Without the tmux binary this is an error that names the fix: install
  tmux, point `host.tmux_bin` at it, or set `host.kind = "auto"` or `"exec"`.

```
mill task run <id> --host exec          # override host.kind for one command
mill run <goal> --host herdr
mill run <goal> --host tmux
```

`--host auto|exec|herdr|tmux` is accepted by `mill task run` and `mill run`. With the herdr host
each worker runs in its own new herdr tab in your workspace (`host.workspace`, or
`HERDR_WORKSPACE_ID` when that is unset), labelled `mill <task> <role>` (for example
`mill g12/docs a1 implementer`), so you can watch agents work. Each gate command gets a tab too. It
is labelled `mill <task> a<n> gate <i>` for a task gate, `mill <task> <phase> gate <i>` for a gate
re-run by publishing or restacking, and `mill combined check <i>` for the `mill keep` combined
check, where `<i>` counts the gate's commands from 1. The tab is never focused, so your focus stays
where it is, and it closes when the worker ends.
When mill is killed, its workers' tabs are left open. The next `mill run` or `mill task run` (the
one that runs crash recovery) closes the recorded tab of each killed worker and prints
`closed herdr tab <tab> of <task> attempt <n> <role>` for each tab it closed. A tab that is
already gone, or herdr not on `PATH`, prints nothing; a tab that cannot be closed fails the
recovery and names the tab to close by hand.
The tab's pane first prints `mill worker: <name>. Closing this tab stops the task.`: closing it
kills the worker, mill then records the attempt as failed with the reason that the herdr pane
was closed or killed and the attempt is lost, and a retry continues. mill still reads results
from files, never from the pane. `mill doctor` reports a `host` line with the choice
(`auto → exec`, `auto → herdr`, `exec`, `herdr`) or the error when `host.kind = herdr` cannot
be satisfied.

**`host.workspace`.** `host.workspace` names the herdr workspace, by label or by id, where every
agent and gate tab opens, whoever starts mill. Set it when mill is started from outside that
workspace, or from another one, and the tabs still land where you watch:

```toml
[host]
workspace = "mill"
```

When it is unset, tabs open in the workspace of the process that starts mill (`HERDR_WORKSPACE_ID`),
or in herdr's default workspace when that is not set either. A value is matched against the labels
in `herdr workspace list` first, then against the workspace ids. When no workspace matches, mill
warns and opens the tabs in the fallback workspace instead. mill does not create a workspace; the
warning names the value that matched nothing, so set `host.workspace` to a workspace listed by
`herdr workspace list`.
`mill doctor`'s `host` line shows the workspace id that tabs use and where it came from, for
example `workspace w8, from host.workspace "mill"` or `workspace w8, from HERDR_WORKSPACE_ID`. When
the name matches nothing, the line is a `warn` that names the fallback.

**The tmux host.** With `--host tmux` (or `host.kind = "tmux"`, or `auto` outside herdr inside
tmux) each worker runs in its own new detached tmux window, and each gate command gets one too.
`host.tmux_bin` names the tmux executable (default `tmux`, looked up on `PATH`).

- Session: inside tmux, mill opens the windows in the session of the pane it runs in. Outside
  tmux, it uses a detached session named `mill-<repo>` (the repository's directory name, with
  `.` and `:` replaced by `-`), creating it when missing. mill then prints once
  `mill: workers run in tmux session mill-<repo>; watch them with: tmux attach -t mill-<repo>`.
- Window names: a worker's window is labelled `mill <task> a<n> implementer` (or `reviewer`,
  and so on); a gate command's is `mill <task> a<n> gate <i>`, where `<i>` counts the gate's
  commands from 1.
- Focus: windows are opened detached, so the window that is current in your tmux client stays
  current. Use `tmux attach -t mill-<repo>` (or switch to the window by name) to watch workers.
- `mill doctor` reports a `host` line with the choice (`auto → tmux`, `tmux`, and so on), the
  tmux version (from `tmux -V`) and the session workers open in, for example
  `tmux (tmux 3.4, session mill-myrepo)`. Doctor creates no session: outside tmux it only reports
  the name `mill-<repo>`, without checking that the session exists. It reports an error that names
  the fix when `tmux -V` fails or prints nothing, or when it cannot find the current session inside
  tmux. A missing tmux binary is an error only with `host.kind = "tmux"`; under `auto` mill falls
  back to exec.
- Crash recovery: when mill is killed, its workers' windows are left open. The next
  `mill run` or `mill task run` (the one that runs crash recovery) closes the recorded window
  of each worker whose mill process is dead, and prints `closed tmux window <window> of <task>
  attempt <n> <role>` for each one it closed. Other windows left by a dead mill (a gate command's,
  or a failed worker's kept by `host.keep_failed`) print as `closed tmux window <window> of <run
  directory> (mill <pid> is gone)`. A window that is already gone prints nothing; one that cannot
  be closed fails the recovery and names the window to close by hand.
- The TUI's `o` opens the task's worktree in a new tmux window when the host is tmux. herdr takes
  precedence: inside herdr, `o` opens a herdr pane instead. Inside tmux the window opens in the
  current session; outside tmux it opens in the running tmux server (it fails if there is none),
  so mill prints the `tmux attach` hint to see it.

**`host.keep_failed`.** `host.keep_failed` (a duration such as `"5m"`, default `"0s"`) is how long
mill waits before it closes the tmux window (or herdr tab) of a failed worker, so you can read its
output. A worker fails when it exits non-zero or its attempt is lost. Successful and killed workers
close at once, and `0s` closes a failed worker at once too. A negative value is an error. The same
setting applies to herdr tabs.

With tmux, `keep_failed` has a visible effect only when tmux's `remain-on-exit` option is on:
otherwise tmux itself closes the window as soon as the worker ends, and mill does not change the
option. To enable it, add `set-option -wg remain-on-exit on` to `~/.tmux.conf`, or run
`tmux set-option -wg remain-on-exit on` against a running server. This applies to all your tmux
windows, not only mill's.

The delay runs in the mill process that started the worker, and mill does not wait for it before it
exits. If mill exits before the delay ends, whether normally (for example `mill task run` right
after a failure) or because it was killed, the window or tab stays open until the crash recovery of
a later `mill run` or `mill task run` closes it.

When the herdr host starts a process, it waits up to 30 seconds for the wrapper to write the
process's pid file. A start that does not get one in time fails. For gate commands the gate
start-failure rules above apply.

**Worker environment.** Each agent attempt gets its own `TMPDIR`, so workers never share or clean
up one another's temporary files. For a task it is `<worktree root>/.tmp/<task id>/a<n>-<role>`.
The worktree root is this repository's own directory, `<worktree_root>/<repo name>-<hash>`, where
`worktree_root` is set in `.mill/config.toml` (default `~/.cache/mill/worktrees`) and `<hash>` is
eight hex digits derived from the repository's path; for example
`~/.cache/mill/worktrees/myrepo-1a2b3c4d/.tmp/add-reverse/a1-implementer`. mill creates the
directory before the agent starts, removes it after a successful attempt, keeps it after a failed
one for inspection, and `mill clean` removes it together with the task's worktree.
Workers are denied `pkill`, `killall` and `pgrep`, because other agents share the machine, so
they may only wait on and stop processes they started themselves.

**Leftover processes.** Every worker and gate command mill starts gets the environment variable
`MILL_ATTEMPT`, and everything it starts inherits it. Its value identifies the attempt:
`<task id>/a<n>/<role>/<random>` for a worker (for example `add-reverse/a1/implementer/3f9c2b7e1d04a8c6`),
`gate/<label>/<i>/<random>` for a gate command, and `plan/<random>` for the planner. The random part
is drawn once per worker run, gate command and planner call, not per process; the processes each
one starts share its value.

When an attempt, a gate command or a planner run ends, on any outcome, mill finds the user's
processes whose environment carries that exact `MILL_ATTEMPT` value and stops them: it sends
SIGTERM, then SIGKILL to any process still running after about 2s. Crash recovery does the same for
attempts whose mill process is gone.

On macOS, Apple's own programs (for example `/usr/bin/yes`, `/bin/sleep` and `/bin/zsh`) do not
expose their environment, so the marker cannot find them. To catch those too, mill samples the
process groups used by the worker's descendants every second during an attempt or planner call.
When the run ends, mill kills the user's processes in those groups that started after the attempt
or planner call began, with the same SIGTERM, then SIGKILL after about 2s.

For an attempt, processes found this way are reported in the same line and `leftover_killed` event as
marker finds, and the event's `found` field says `marker` or `group`. The attempt's sampled groups
are stored, so crash recovery kills them too. The planner's sampled groups are not stored, so crash
recovery does not kill them, and what mill finds in them appears only in the planner's log line.

A process that moves itself into a new process group or session between two samples is not caught.

When an agent attempt or crash recovery has killed something, mill logs

```
<task> a<n>: killed <k> leftover process(es) started by the attempt: <names>
```

and records a `leftover_killed` event in the store. Gate commands and the planner report differently,
also only when something was killed:

- A gate command adds `mill: killed <k> leftover process(es) started by the gate command: <names>`
  to its gate log.
- Every gate run also logs and records its leftovers as a `leftover_killed` event. A gate run for a
  task names the task in both the line and the event: the task's own gate logs
  `<task> a<n>: killed <k> leftover process(es) started by the gate: <names>`, and a triage, merge
  check, keeper, publish or sync run logs the same line with its phase in place of `a<n>` (for
  example `<task> merge check:` or `<task> sync:`). The exception is a gate re-run inside a
  re-publish started by the keeper or by `mill sync`: it records the event and writes the gate log,
  but prints no progress line.
- The combined check's line starts `combined check: probe <n>:` and does not name the goal. Its
  event names the goal, or has the task id `combined` when there is no goal.
- The planner logs `planner: killed <k> leftover process(es) started by the planner: <names>` and
  records no event.

On macOS mill reads each process's environment with `ps -E`; on Linux it reads
`/proc/<pid>/environ`. A process whose environment cannot be read is left alone.

## License

mill is released under the [MIT License](LICENSE).
