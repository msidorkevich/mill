# mill guide

How to operate mill: setting it up, the shared store, plans and goals, the goal workflow,
reviewing, publishing and syncing, keeping branches mergeable, the dashboard, hosts, models and
runners. The quick start is in the [README](../README.md); the contracts mill keeps with your
tools (test reports, toolchain profiles, publish hooks, CI status, JSON documents, the event
stream) are in [REFERENCE.md](REFERENCE.md); every `.mill/config.toml` key, its default and its
accepted values are in [CONFIG.md](CONFIG.md).

## Build and test

Needs Go 1.27+ and git 2.40+.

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

`make check` is the gate: gofmt, `go vet`, a darwin vet, the workflow lint and `go test`, in that order.
In the gate (with `MILL_GATE_CHANGED_FILES` set) it runs only the steps and packages the change can
affect. Run by hand, without the variable, it runs every step on every package. Each step prints its
duration, for example `vet: 41s`, or a `<step> skipped: <reason>` line when the gate skips it. The
darwin vet (`vet-darwin`) runs `GOOS=darwin go vet` and the same with `-tags e2e`, so a change that
breaks the macOS build is caught on any host, not only on master. `make check` runs the end-to-end
tests tagged `e2e` too, for the packages it tests, so the gate runs the same tests as CI for them and
finds a broken end-to-end test before the PR is published. `make ci` runs every step on everything, and every test with `-tags e2e` as well; CI runs
`make ci`. The Gradle end-to-end test (`TestGradleE2EFailedJUnitTestIsFoundInTheReport`) runs only with
`MILL_GRADLE_E2E=1 go test -run GradleE2E ./internal/gate/`. It needs `java`, `gradle` on PATH and a JUnit 5.10.2
already in the Gradle cache (`caches/modules-2` under `GRADLE_USER_HOME`, or `~/.gradle`); without the cache it skips
and names the path it looked at. A new end-to-end test of `internal/cli` goes in a `*_e2e_test.go` file that starts with
`//go:build e2e`.

**The workflow lint.** `make check` lints every `*.yml` and `*.yaml` file of `.github/workflows` with
[actionlint](https://github.com/rhysd/actionlint) (`make lint-workflows`, which runs
`scripts/lint-workflows.sh`) only when the change touches `.github/workflows/`, `scripts/lint-workflows.sh`
or the `Makefile`. Otherwise it prints `lint-workflows skipped: no change to .github/workflows/,
scripts/lint-workflows.sh or the Makefile`. `make ci` always lints. The version is pinned in the `Makefile` (`ACTIONLINT_VERSION`), and
actionlint runs through `go run`, so nothing is installed and `go.mod` does not change. The first run
fetches it into the Go module cache, which needs the network once; later runs use the cache and need no
network. Invalid YAML or a workflow syntax error fails the lint and prints the file, line and column. When
`shellcheck` is on your PATH, actionlint also checks the `run:` scripts with it; when it is not, the lint
prints `shellcheck is not on PATH; the shellcheck pass of run: scripts was skipped` and still runs. A
directory without workflow files fails the lint, and so does an actionlint that go cannot build or fetch:
the lint never reports success without linting.

**Workflow files in a task.** The forge token must have the Workflows permission to push a change to
`.github/workflows/**` (a fine-grained GitHub token needs it). A task whose `owns` matches that path is
a workflow owner. Unless `forge_workflow_push` is `"yes"` in the config (see [CONFIG.md](CONFIG.md)),
`mill plan approve` and `mill plan show` print a plan warning for the task, and `mill doctor` reports a
`workflow_push` warning when the repository tracks workflow files. The warnings do not stop anything. When
the token lacks the permission, the publish is refused and the task is blocked with a reason that names
the permission (see [Block reasons](REFERENCE.md#block-reasons)). The approval is kept. Continue in one of
two ways, then run `mill task retry <id>`:

1. Grant the token Workflows: Read and write on the repository. Then run `mill task retry <id>`, which
   publishes the same change again.
2. Put the change on the base branch yourself: the reason gives the `git fetch`, `git cherry-pick` and
   `git push` commands. Then run `mill task retry <id>`; the task lands as empty once the change is on the base.

**Gates run only what changed.** A task's gate names its changed files in `MILL_GATE_CHANGED_FILES`
(see [Changed files of a task](REFERENCE.md#changed-files-of-a-task)), and `make test` (so `make check`)
then runs only the packages holding those files and the module's packages that import one of them, test
imports included (`scripts/gate-pkgs.sh` finds the importers with `go list`). Packages further up the
import chain are not added. A change that can affect any package runs every package (`./...`): a change
to `go.mod`, `go.sum`, the `Makefile`, `scripts/` or `.github/`, a missing or empty list, and a `go list`
that fails. A task retried after a block by a sync, rebase, keeper or publish gate runs its attempt gate
on the full suite. The task's own checks, from its spec, run in its gate as well. A scoped gate
always runs the cheap contract tests as well, in whatever package they live: the JSON documents, the
output schemas and the doc links, listed in `scripts/contract-tests.txt` (see
[Contract tests](REFERENCE.md#contract-tests)). It also runs every repository-wide scan of
`internal/repotest`, the tests that walk or read the whole repository (for example the event-kind and
write-file scans), each on the `./internal/repotest` line of that file. `TestScopedGateRunsEveryRepositoryScan`
fails when a scan is not listed there and names it, so a new scan that a scoped gate would skip fails
the gate of the change that adds it, until its line is added. A change that breaks a contract in a
package it did not touch therefore fails its own gate. Packages that only reach the changed code through a longer import
chain are left to CI, which runs `make ci` (every package, with `-tags e2e`) on every PR and catches what
a task gate does not. Run by hand, without `MILL_GATE_CHANGED_FILES`, `make check` runs every package as before.

**Which steps a change runs.** The rules live in `scripts/gate-steps.sh`, which decides fmt, vet and
lint-workflows. When every changed path is docs-only (`docs/*`, `README.md`, `CLAUDE.md`, `AUDIT.md` or
`.mill/*`, but not a `docs/*.go` file), the gate skips fmt, `vet` and `vet-darwin` (each prints a
`skipped` line): no Go file changed. Its tests are then only the ones `scripts/gate-pkgs.sh` selects for
docs, `./internal/repotest` and the contract tests. Any other change runs fmt and vet. `vet` and
`vet-darwin` vet the packages `scripts/gate-pkgs.sh` selects, the same ones `make test` tests, or `./...`
when the script prints `./...`. A missing or empty list, and a decision the script cannot make, run the
step.

`make check` shows live progress when [gotestsum](https://github.com/gotestyourself/gotestsum) is on
your PATH. Install it with `brew install gotestsum` or
`go install gotest.tools/gotestsum@v1.13.0`. Without it, `make check` falls back to plain
`go test`. `make check JUNITFILE=report.xml` also writes a JUnit XML report (only gotestsum can
write it). When `MILL_TEST_REPORT_DIR` is set (mill sets it for gate commands, see
[Test reports](REFERENCE.md#test-reports)), `make check` writes the `go test -json` stream there as
`go-test.json`. CI installs gotestsum and uploads the JUnit XML it writes as an artifact
(`.github/workflows/check.yml`).

`make stress` finds tests whose outcome depends on the speed of the machine. It starts busy loops,
runs `go test -count=$COUNT -timeout=20m` next to them, stops them and exits with the status of
`go test`. It makes the whole machine slow while it runs, and `make check` does not run it. Set
these as make variables or environment variables:

| Variable | Meaning | Default |
| --- | --- | --- |
| `TESTS` | `go test -run` regexp; the run fails when no test in `PKGS` matches | all tests |
| `PKGS` | space-separated packages | `./...` |
| `COUNT` | how often each test runs | `3` |
| `BURNERS` | number of busy loops | 4 per CPU (`getconf _NPROCESSORS_ONLN`), or none under the load and battery guard |

```sh
make stress TESTS='^(TestA|TestB)$' PKGS=./internal/gate
```

**The load and battery guard.** Unless `BURNERS` is set, `make stress` starts no busy loops when the
one-minute load average is at least twice the CPU count, or when the machine runs on battery. It
prints why (for example `stress: the machine runs on battery, so no busy loops start; set BURNERS to
the number of busy loops for the full stress`) and still runs `go test` the same number of times. Set
`BURNERS` to start the loops anyway: that skips both checks. When the load or the power state cannot be
read, the run fails and asks for `BURNERS`, so a stress run never guesses.

**The per-test hang limit.** A wait through `internal/testenv` (`Eventually`, `Receive`, their `Until`
forms, `HangContext`, or `HangLimit` used as a timeout) fails after 3 minutes, measured from when the
wait starts, or shortly before the test binary's deadline (`go test -timeout`) when that is nearer.
`MILL_TEST_HANG_LIMIT` replaces the 3 minutes with a Go duration such as `10m`; `0` means no per-test
limit, only the deadline, and an invalid value fails the tests that read it. Raise the limit on a slow
host or during a heavily loaded `make stress` run, for example `MILL_TEST_HANG_LIMIT=10m make check`.
A gate command sees the variable only when `env_allow` in `.mill/config.toml` lists it (see
[CONFIG.md](CONFIG.md)).

**Linux.** mill runs on Linux and macOS. The herdr wrapper and the tests also work under dash
(Ubuntu's `/bin/sh`), which has no job control: the herdr host starts each worker's process group
through the hidden `mill __pgrun` command instead of relying on the shell. CI runs `make ci` on
ubuntu-latest and macos-latest (`.github/workflows/check.yml`). Pushes to master, the nightly run and
manual runs check both systems. A pull request always runs Linux, and runs macOS only when a changed
path is macOS-specific: it lies under `internal/host/` or `internal/awake/`, ends in `_darwin.go`, or
matches `internal/cli/run_awake*.go` (paths only, file text is not searched). A small `scope` job on Linux
decides this first, so a pull request that needs no macOS has no macOS leg and never waits for a macOS
runner. Pushes to `review/*/ci-probe` run on Linux only. A new push cancels the older run of a pull request,
but never a master run that has started, so master reports a result even during a burst of merges. A pull request that changes only
`docs/**/*.md` runs just the doc tests (`internal/repotest`) under the same `check` job, so a docs-only
change does not run the full suite. The job keeps its name, `check`, in that case too. Pushes to master,
the nightly run and manual runs always run everything. The `flaky` CI job runs
`make flaky` (`go test -count=3 -race ./...`) on ubuntu-latest to repeat the tests under the race
detector and expose flaky tests; it is not part of `make check`.

`make cache-check` runs `scripts/cachecheck.sh`, which checks that `go test` results are reused. It
runs the whole suite in the checkout to warm the test cache, then runs the same `go test ./...` in a
temporary worktree of HEAD. Every package that reruns there reads something outside the cache key
(its own path, a file's modification time, an environment variable); the script prints the reason
for each. A package may rerun only if it is listed in `scripts/cachecheck-allowed.txt` (one import
path per line); any other rerun fails the check. The worktree holds HEAD, not your working tree, so
commit first: uncommitted changes are not tested, and the script warns about them. `TOUCH=1` gives
every tracked file of the worktree an old modification time before the run, which finds tests that
depend on file times: `make cache-check TOUCH=1` and `TOUCH=1 make cache-check` both pass it on. The
check runs the whole suite at least once, so it is slow. It is not part of `make check`.

New tests follow two rules so that they reuse the cache. A test that needs a fixture embeds it with
`go:embed` instead of reading it from the repository. A test that reads other repository files
belongs in `internal/repotest`, the one package on the allowed list: it always reruns.

## Setup and tasks

```sh
cd your-repo
mill init      # creates .mill/ (config.toml, .gitignore, runs/) and opens the shared store
mill doctor    # checks git, repo, config, hook_env, database, runner, host; --json for scripts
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

**The hook_env check.** `mill doctor` lists the variables named in `hook_env` (see [CONFIG.md](CONFIG.md#hooks-and-ci))
and checks that each is set in the shell that runs doctor. It fails when one is not, naming the variables and
the fix: export it before running mill, or remove it from `hook_env`. Hooks started by `mill tui` inherit that
shell's environment, so restart the dashboard from a shell where they are set (see **The hook_env header
warning** under [the TUI](#tui)). When all are set it reads `hook_env: <n> variable(s) set`, and `hook_env is
empty` when none are named. It is skipped when the config is not valid.

**The claude check.** When the default runner kind or any role runs on claude, `mill doctor` checks the
claude executable named by `runner.claude_bin`, the same one mill starts for each such role, and not a
`claude` it finds by itself. It runs `<runner.claude_bin> --version` only. When it passes, the line names the
version, the path it found and the roles that use it (`claude <version> at <path> for <roles>`). A missing
executable fails with `runner.claude_bin "<name>" not found (used by <roles>)`; a failing `--version` fails
with its error. Both name the fix: install claude or set `runner.claude_bin` in `.mill/config.toml`. The
check spends no tokens, so it does not check the login.

**Probe timeouts.** Each runner probe that `mill doctor` runs (the version, login and model listings of
claude, opencode and codex) is bounded by one minute. A probe that does not answer in time, for example a
CLI that waits on a credential helper, is stopped with everything it started, and its check fails with
`<command> did not answer within 1m0s; check its login or credential helper`. The doctor command
(`doctor_cmds`) has its own bound of 3 minutes per command.

**The power check.** `mill doctor` reports a `power` line with the power state that the battery limits act
on (see [Battery](#battery)). With `battery_mode = false` it reads `battery limits off` and reads nothing. With
the default `battery_mode = true` it reads `on power`, `on battery at <n>%` or `on battery` when the charge is
unknown. When mill cannot read the power state, the check fails and names the file or command that failed,
with `battery limits are off until it can be read`. mill does not guess a state it cannot read: no battery
limit applies, and the failed check stays in `mill doctor` until the state can be read.

**The shared store.** mill keeps one database per user, shared by every repository on the machine:
`$XDG_DATA_HOME/mill/mill.db`, or `~/.local/share/mill/mill.db` when `XDG_DATA_HOME` is unset. Set
`MILL_DB` to another path to use that file instead (an absolute path; a relative one is resolved
against the repository root). Each goal records the repository it belongs to, and goal and task IDs
are unique across the store, so `mill needs --all` and `mill tui` see every repository in it. A goal or
task command run in one repository refuses a goal or task of another with `<kind> <id> belongs to
repository <root>; run this command in that repository`, and changes nothing (see
[Repository scope](REFERENCE.md#repository-scope-and-migrations)). Run files stay in each repository's
`.mill/runs/`. The run lock is per repository; claims and gate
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
migration; otherwise it stops with `the mill database was migrated by a newer mill (schema N, this
binary knows M): restart onto the new binary` and exits 5. A running `mill run` and the dashboard
stop with that message instead of retrying: restart them on the new binary.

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
mill task retry <id>                                 # put one blocked or failed task back to pending; the rest of its goal stays as it is (a rejected or held task: use mill review reopen)
mill task republish <id>                             # push a published task again as a new commit of the same tree, so CI runs on it (a PR with no CI run since its push)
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

A `ci-green` task that waits for another PR to merge first shows `ci-green, waits for #N (merge order)`
in `mill task list` and `mill goal show`, where `#N` is the PR it waits for. A task that has not been
restacked onto its parent yet, because the parent has not moved, shows `waiting to restack (parent <p>)`,
with `<p>` the parent task. The reason is the task's `restack_wait` field (see
[the versioned JSON documents](REFERENCE.md#versioned-json-documents)). Neither text is a failure:
`mill sync` and `mill keep` do not fail because a task waits to restack (see
[Keeping branches mergeable](#keeping-branches-mergeable-mill-keep)).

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
running and verified tasks, tasks without a branch, and dependencies that are not verified, published
or landed. A worktree with uncommitted changes is not refused: its changes are saved as a patch and the
worktree is reset to the branch head first (see [Saved uncommitted changes](#saved-uncommitted-changes)). On a conflict it runs the resolver once,
as described under Conflicts with the base below. A branch that already contains the new tip (or
every dependency) is reported as up to date and left alone, unless the base has moved past the tip
its unlanded dependencies are on. Then the command does not say "already up to date": it refuses,
says that the base moved and that the dependencies are not on it yet, and names
`mill run <goal> --retry-blocked` to restack them onto the base and retry.

**Conflicts with the base.** `mill sync`, `mill keep`, `mill run <goal> --retry-blocked` and
`mill task rebase` all move a task's own commits onto its new base the same way. The moves at prepare
time (a task moved onto its changed dependencies, and a fan-in task restacked onto its deepest
dependency) and a keeper re-publish that conflicts with the base do the same. Each conflict goes
through three steps in order: rerere reuses a recorded resolution where it can, then the resolver
agent runs once (role `resolve`, or `keep-resolve` under `mill keep`), and only when the resolver
fails does the operator act: the task blocks with the resolver's summary as the reason, and
`mill task rebase <id>` or `mill run <goal> --retry-blocked` retries it. Then the gate and the
verifier check the result, and the task gets its former status back: verified, or published again
with a re-publish. A gate failure blocks the task with its failing commands. A verifier that rejects
the result of a move (`mill task rebase`, or a keeper restack) does not block the task: the branch
stays at its old head and the task goes back to its implementer, pending, with the verifier's
findings as the reason (`the verifier rejected the rebase onto <base>: <summary>`). A resolver run
counts against the task's budget, and a second conflict in the same move blocks the task. `mill task rebase --no-resolve <id>` does not
run the resolver: a conflict aborts, leaves the branch unchanged and lists the conflicting files,
as it always did.

`mill task republish <id>` pushes a published, `ci-green` or `ci-red` task again without changing its
tree: it creates a new commit with the same tree as the published one, so the new commit id is new and
the tree is unchanged, and pushes it to the task's review branch the way a publish does. Use it when a
PR never got a CI run since its push, for example after a push made while the workflow file was invalid.
A PR without a CI run is listed in Needs you as `no CI run since the push at <sha> (<age>)` with the
command `mill task republish <id>` (see **No CI run since the push** below). The command prints
`<task>: pushed again at <sha> on <remote>/<ref>; CI starts on the new commit`, then the report of the
publish hook. The publish hook runs as `update`, as for any later push of a published task. It refuses a
task that is not published, naming its status, and pushes nothing; a failed push also pushes nothing and
says to run it again. The dashboard key is `U` on the item (see the dashboard keys below).

**No CI run since the push.** A published task whose published commit has had no CI run past
`ci_start_grace` (10 minutes by default, see [CONFIG](CONFIG.md)), and no CI status is recorded for it, is
not waiting for CI: the push most likely started no CI at all. It is listed in Needs you as a `no-ci` item
and the keeper logs one line for it, once per published commit. Such a task is not shown as
`waiting: CI running` in the merge items.

A task whose change is already on its base branch (for example merged by hand) has no net change. It lands
as empty without a review branch and without a gate run, because there is no code to gate. A fan-in task
is marked ready for review once its net change is published on the current base, after its dependency
lands, when its CI is green.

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
After a drop of a goal task, mill says what happens to the goal. When the goal still has unlanded
work, it prints `Next: mill sync  (lands goal <goal> without <task>)`. When the drop left the goal with
nothing to land, it prints `goal <goal> is dropped (every task was dropped)` (the goal's status is
`dropped`, see **Dropping a goal** below); it prints `goal <goal> is done` when the goal is
already `done`, and otherwise `goal <goal> is <status>`.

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

## Plans and goals

A goal is a request broken into tasks with dependencies. Let the planner agent write the plan
from a goal text, or write it by hand (see `docs/examples/plan-todos.json`: a `goal`, optional
`assumptions`, and `tasks` that each have `id`, `title`, `kind`, `spec`, `acceptance`,
`checks`, `owns`, `depends_on` and `size`, plus `complexity`, `complexity_reason` and an optional
`model` override, as in a task file):

```sh
mill plan "add a --json flag to list"   # the planner writes a plan; creates draft goal g1, prints the planning cost
mill plan --file plan.json      # validate, create draft goal g1; prints every problem and creates nothing if invalid
mill plan show g1               # (of an approved goal: reads the task and dependency rows, so tasks and dependencies added later show) a Graph: task tree, then tasks in dependency order with complexity, model and estimated cost; checks are untrusted until approved (--json, --color)
mill plan edit g1               # edit in $EDITOR (default vi); or: mill plan edit g1 --file plan.json
mill plan approve g1            # create the goal's tasks; the plan can no longer be edited; starts mill run in the background when no run holds the run lock (log .mill/runs/run-approve-<UTC time>.log)
mill goal add-task g1 --file task.json   # add one task to an approved goal; depends_on may name the goal's tasks
mill plan discard g1            # delete a draft goal you no longer want (only a draft without tasks)
mill goal list                  # ID, STATUS, TASKS (finished/total; dropped tasks count as finished), TOKENS, COST, TITLE (--json); landed and dropped goals are hidden
mill goal list --all            # the same, with the landed and dropped goals too
mill goal drop g1 -m "<why>"    # drop a goal with no unlanded work: its pending and blocked tasks are dropped, the goal becomes dropped (see Dropping a goal)
mill goal show g1               # tasks in plan order with status, dependencies, attempts, spend; text also lists the PRs waiting on the forge and recent keeper actions (--json)
                                # below the table, `<task>: <reason>` for each approved, verified task waiting to publish, e.g. `b: publishes when g1/a lands; run mill sync after merging it` (not in --json)
mill goal graph g1              # the task graph as a tree, each task under the dependency it continues (--mermaid for a Mermaid flowchart, --color)
mill run                        # one scheduler: run every approved goal and queued single task
mill run g1                     # same scheduler, only goal g1's tasks, in dependency order
mill run g1 --retry-blocked     # after fixing the cause: blocked and failed tasks go back to pending
                                # (a running scheduler of g1 takes the retry up instead)
mill run g1 --wait-on-limit     # on a usage limit, wait for the reset (wall clock, polled every 30s) and continue instead of stopping
mill run g1 --no-watch          # exit when the run's own work is done, even if published goals have not landed; by default the run's loop goes on, with a full keeper pass over every goal with unlanded work on each merge check, until they land (watch_after_run)
mill watch [g1|g1/a]            # running attempts: task, attempt, role, elapsed, tokens, cost, latest action; tasks a command holds a claim on; redraws every 2s (--once, --interval 5s)
mill review                     # verified, published, ci-green and ci-red tasks, oldest first: ID, STATUS, ATTEMPTS, COST, TITLE, BRANCH, CI (--json)
mill review show g1/a           # spec, acceptance, last verdict and gate, attempts, cost, branch, CI, diff stat, skipped tests added (--diff, --json)
mill review changes g1/a -m "text"   # operator comments (blank line = one finding) for the next attempt; task goes pending (or --file)
mill review reject g1/a -m "why"     # block the task; its non-landed descendants go on hold (those running in a live pipeline are listed and left alone)
mill review reopen g1/a              # undo a rejection: the task goes back to pending (branch kept, next run starts a new attempt) and the tasks it held are released
mill review approve g1/a        # publish: one squashed commit force-pushed (with lease) to review/g1/a on the remote
mill review approve --goal g1 [--no-combined] [--ci-probe]   # approve every verified task, parents first; children of unpublished parents are queued; tasks already published with no new changes are skipped with a note; --ci-probe publishes only when CI is green on the goal's tasks merged together (see Reviewing)
mill review waves [--goal g1] [--json]   # open review branches in merge rounds (round 1 merges now, later rounds after their parent) and approvals queued behind them (--json: mill/review-waves@1)
mill needs [--all] [--goal g1] [--json]   # what waits for you, one line each: goal, task, what to do, command (approve a plan or task, sent-back, blocked, failed or stuck tasks, merges to make on the forge, stale merge checks or no-watch goals, goals with unfinished work that no live run covers, notes PRs, and informational lines such as a failing host; see Blocks and what clears them); read-only (--all: every repository in the shared store; --json: mill/needs@1)
mill events [--follow] [--since <seq>] [--goal g1] [--task g1/a] [--all]   # the event log as mill/event@1 JSON lines, one per event; resume with --since <last seq>; read-only (--all: every repository in the shared store)
mill sync                       # after merges on the forge: mark landed, restack, re-gate and re-publish children (--json)
mill hook run g1/a [--event publish|update|status]   # re-run a published task's on_publish, on_update or status hook (default: publish until one succeeded, then update)
mill hook run g1/a --event blocked|failed|verified|landed   # run on_event for a task in any status (see Notifications)
mill clean                      # remove worktrees and local branches of landed tasks (--remote, --dry-run)
mill gc [--older-than 14d] [--dry-run] [--json]   # remove old run logs under .mill/runs and old stored gate results (see Disk use; --json: mill/gc@1)
mill stats models               # first-pass rate, avg attempts and avg $ by size, complexity and first-attempt model (--json)
mill stats goals                # implementer, verifier and keeper cost per goal, with restacks, combined checks, CI fixes and operator interventions (--json)
mill stats ops [--goal g1] [--json]   # operator interventions per goal by kind, or the interventions of one goal (--json: mill/stats-ops@1)
mill backup                     # copy the shared store to backups/mill-manual-<ts>.db next to it and print its path (keeps the newest 5)
mill import                     # back up the shared store, merge this repository's legacy .mill/mill.db into it, print each goal's ID (g3 -> g64), rename the legacy file to .mill/mill.db.imported (see below)
```

A command that has to migrate the database first backs it up; see **Backups** under Use for the
copy's name, retention and how to restore it.

**Planned tasks.** A draft goal has no task rows yet, so `mill goal show <goal>` lists its planned tasks
from the plan instead, under ``Planned tasks (not created until `mill plan approve <goal>`):``: one row per
task with its ID, SIZE, MODEL, DEPENDS ON, EST. COST and TITLE, then `Estimated cost:` for the goal. Each
row is a plan entry, not a task: nothing is created until `mill plan approve`. An approved goal shows its
task rows as before, with no planned section. The dashboard shows the same planned tasks in the Tasks pane
of a selected draft, under `planned (not created until approved): press A to approve`, one row each with
ID, size, model, dependencies, estimate and `planned`, and the total estimate below them. Enter opens the
planned task's detail: its spec, owns, checks and acceptance criteria, marked `planned (not created)` with
its model, estimate, kind, size and complexity. Keys that act on a task refuse a planned one and say it is
only planned: approve the plan with `A`. A draft whose plan cannot be read shows the read error in the pane.

**Goal status.** `mill goal list` and `mill goal show` (and the dashboard's Goals pane) give a goal a
derived status, which is `approved`, `running`, `blocked`, `done`, `landed`, `dropped` or `draft`. A goal
is `running` while a live run works on any of its tasks or serves it: a live claim on one of its tasks
shows `running`, and so does a run lock of a live `mill run` that serves the goal, even while that run is
between agent attempts (for example gating, re-checking or combining its tasks after `--retry-blocked`).
A goal is `blocked` only while one of its tasks waits for the operator (a blocked task, with the reason
of that task as `reason` in `--json`). When the blocking task lands or is cleared (`mill task retry`, a
`--retry-blocked` that takes it back to pending), the goal shows `approved` again, unless a run serves it
and so shows `running`. A goal whose only blocked task was dropped is not `blocked`. `mill goal show`
prints `status` and, for a blocked goal, `reason`.

**Discarding a draft.** `mill plan discard <goal>` deletes a draft goal you no longer want. It
accepts only a draft goal with no tasks; it prints `discarded draft goal <goal>`. A goal that has
been approved (`mill plan approve` creates its tasks) or that has tasks is refused: the message says
to drop its unfinished tasks instead, and to see its tasks with `mill goal show <goal>`. An unknown
goal fails and lists the existing goals with `mill goal list`. The goal's earlier events stay in the
event log. A draft of another repository is refused, not deleted: the message names that repository
and says to run the command there.

**Dropping a goal.** `mill goal drop <goal> -m "<why>"` closes a goal that has no unlanded work left,
such as a goal whose only task was dropped or blocked and gave up. It drops each pending and blocked
task of the goal (a `task-dropped` event each, and its approval is cleared), records the reason, and
gives the goal the status `dropped`. A dropped goal is closed: `mill goal list` and the dashboard
hide it unless asked (`mill goal list --all`, `mill tui --all`). `-m` is required and says why; without it the command exits 2. It refuses, and changes nothing, when the
goal is a draft or already closed, or when any task is verified, published, `ci-green`, `ci-red`, running
or failed, because that work is unlanded: the message names the task, and you handle it first (land it,
request changes, or drop it with `mill task drop`). It prints `dropped goal <goal>: <why>`, then
`dropped <task>` for each task it dropped (or `no tasks to drop`), then `goal <goal> is dropped`.

```sh
mill goal list                                         # g146 (blocked, one task) is listed
mill goal drop g146 -m "superseded by g151"            # drops its blocked task g146/fix-flaky-test; the goal becomes dropped
mill goal list                                         # g146 is hidden now
mill goal list --all                                   # g146 is listed with status dropped
mill tui --all                                         # the dashboard's Goals pane lists it too
```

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

`mill watch` shows the same rows as the TUI's [Running now](#running-now) pane: every running and queued
command, the running agent attempts and the command-line operations, each queued row with its reason,
and the waits of each task.

`mill watch` also lists tasks that a mill command holds a claim on without running them (for
example `mill review approve` while it gates, or `mill task edit`), one line each: the task, the
command and pid holding it, what it says it is doing (`-` when it says nothing) and how long it
has held the claim, for example `g1/a  claimed by review approve (pid 4242): approve: gate  held 1m`.
The command is the mill subcommand the holding process runs, and the claim stays alive as long as
that process runs it. Keeper, merge-check and sync work done inside `mill run` is therefore held by
`mill run`, and its activity starts with what does the work, for example
`g1/a  claimed by run (pid 4242): keep: combined check  held 3m`. Another command that tries to
take such a task reports it busy with the same holder and activity.

`mill watch` shows each running attempt's stage. A task being run (`mill run`, `mill task run`)
that is waiting for a gate slot (see `max_parallel_gates` below) shows the stage
`waiting for gate` with no detail; once its gate starts, the stage is `gate` and the detail is
the newest gate log's last line. A task whose gate is holding back for the machine load shows the
stage `waiting for load` the same way (see **Machine load and memory** below).
Gates that `mill sync` and `mill keep` re-run after restacks
are not listed there. They run on the configured host (`host.kind`), as `mill keep`'s do, rather
than as plain hidden processes; so do the gates of `mill task rebase`'s restore.

`mill plan` and `mill plan show` warn when a task's `checks` match a `broad_checks` rule while
`check_cmd` matches a `covering_checks` rule (see [Toolchain profiles](REFERENCE.md#toolchain-profiles)): the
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

It also warns when a task owns a golden file (a `.golden` file, or a path under `testdata/`) that
pins the output of a package while it depends on a task that changes that package. The golden
belongs with the task that changes the output, because the dependency's change would break the
golden before its owner runs. The warning reads `task "<owner>" owns <glob>, which pins the output
of package <pkg>, but depends on task "<dep>" that changes <pkg>; give <glob> to "<dep>"`. Move the
golden glob into the `owns` of the task that changes the package. Like the others it is built in,
needs no profile key, and is sent back to the planner once together with the other warnings (see
below).

`mill plan` and `mill goal add-task` also warn when a task's check selects a test that lives in a file the
task does not own: a `go test -run` pattern and package that select a test defined in a file outside the
task's `owns`. The warning is `selected-test-owner`, it names the test and the file, and it refuses nothing:
the plan is still created and the task still added. Give the test's file to the task that owns it, or narrow
the check's `-run` pattern. A check whose pattern is invalid, or whose test file cannot be read, also gets
the warning, because mill cannot decide it.

When a plan has such warnings, `mill plan` sends them back to the planner once, in a single revision
call. The warnings that trigger it are the broad task checks, parallel tasks that share a test
package, too-big tasks, misplaced golden owners and a `deep-chain` warning. The planner is asked to
narrow the broad checks, to split the parallel and too-big tasks, to move the golden glob, and to fix
a deep chain. The revised plan is kept if it validates; otherwise the first plan is kept. Planning
cost counts both planner calls. `mill plan` prints `The plan was revised once for broad task checks.`
when the revised plan is kept, or `The planner's revision for broad task checks was rejected; kept the
first plan:` followed by the reasons when it is not, and then prints the warnings that remain. No
revision happens when the plan has none of these warnings, or when the toolchain keys (`broad_checks`
and `covering_checks`) are unset for a broad-check warning.

For a deep chain, the planner is asked to merge the tasks that would own the same files into one
task, or to give each task its own files (with a small first task that adds the shared types), and to
drop the dependencies a task does not need for its code. A valid revised plan is kept even if it is
still deep. A `deep-chain` warning left after the revision is printed as before. The planner's rules
say that tasks owning the same files run one after another, and that `owns` lists exact files, not
package-wide globs.

**Small tasks.** The planner prefers tasks of size `S` with one concern each, and a plan has at most
20 tasks by default. Small tasks are cheaper: a gate run costs CPU, and a failed big attempt costs
tokens, because the whole attempt is thrown away and redone. A task of size `M` with complexity
`high`, or with more than 6 acceptance items, is sent back to the planner once to be split. If a
task is still that big after the revision, `mill plan` and `mill plan show` print a line like
`warning: task "x" is too big (size M with complexity high): split it into smaller tasks of one
concern each`, and `mill plan show --json` lists its text in `warnings` (see
[Plan warnings and limits](REFERENCE.md#versioned-json-documents)). The warning does not stop the plan.
Before you approve, split the task yourself or lower its size, complexity or acceptance items with
`mill plan edit <goal>`; approving as it is runs the task as planned.

**Wide plans.** The planner prefers wide graphs: a task depends on another only when it needs that task's
code, so independent tasks run side by side instead of in a chain. When the longest dependency chain is
at least two levels longer than it would be without the dependencies a task does not need (a test task on
a test task, or a task on one whose files it neither shares nor names), `mill plan` and `mill plan show`
print one `deep-chain` warning that names the chain, for example
`warning: the longest dependency chain has 6 levels where 4 would do: a -> b -> c -> d -> e -> f; unneeded
dependencies on it: "c" on "b" (...); depend only on tasks whose code a task needs`. The chain runs from
the first dependency to the last task, and each unneeded dependency on it is listed with its reason. The
warning does not stop the plan: remove the dependencies it names, with `mill plan edit <goal>`, to shorten
the chain. A `deep-chain` warning is one of those that get the single planner revision described above.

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
after the tree. The statuses are `pending`, `running`, `verified`, `published`, `ci-green`, `ci-red`,
`landed`, `blocked`, `failed` and `dropped`; a dropped task is one `mill task drop` gave up for good.
`published`, `ci-green` and `ci-red` are all published tasks: `ci-green` means the latest final CI
result for the published head is a success, `ci-red` that it is a failure, and `published` that no
final result is recorded for it yet (or that CI runs again on a new head).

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
| `◆` | `ci-green` | green |
| `◆` | `ci-red` | red |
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
| `pending` | `running`, `blocked`, `dropped`, `landed` |
| `running` | `pending`, `verified`, `failed`, `blocked`, `landed` |
| `verified` | `running`, `published`, `landed`, `blocked`, `pending` |
| `published` | `running`, `verified`, `landed`, `blocked`, `pending`, `ci-green`, `ci-red` |
| `ci-green` | `running`, `verified`, `landed`, `blocked`, `pending`, `ci-red`, `published` |
| `ci-red` | `running`, `verified`, `landed`, `blocked`, `pending`, `ci-green`, `published` |
| `blocked` | `pending`, `running`, `verified`, `published`, `failed`, `dropped`, `landed`, `ci-green`, `ci-red` |
| `failed` | `pending`, `running`, `blocked`, `landed` |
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

`mill sync` (and every `mill keep` pass) fetches the remote; a failed fetch is retried 3 times in
all, with a short backoff (2 s, then 4 s). When it still fails, the pass reports `could not reach
remote <remote> after 3 attempts: <error>; the next pass retries` and changes nothing, and the next
pass tries again.

`mill sync` marks each published task landed when its published commit
is in `<remote>/<base_branch>` (method `ancestor`), a commit there has the same patch (`patch`,
after a squash or rebase), or a commit there carries its `Mill-Task: <id>` trailer (`trailer`).
A verified or published single-dependency task whose parent landed is rebased onto
`<remote>/<base_branch>`; one whose parent got new commits is rebased onto the parent's new
head. The gate is re-run (not the verifier) and published tasks are re-published with the lease.
`ci-green` and `ci-red` tasks are published tasks too: one that lands is marked landed, and one that is
restacked is re-published as a published task (status `published`) until CI reports its new head.
A conflict runs the resolver once (see Conflicts with the base). A failed resolution or a red gate
blocks the task with the summary or the failing commands, leaving its branch as it was. A fan-in task whose dependencies moved or landed is restacked like `mill task rebase` does
(onto its deepest dependency, or the remote base branch once that landed, with the other
dependencies that have not landed merged again); a conflict runs the resolver once, as described
under Conflicts with the base. A goal whose tasks have all landed becomes `landed`.

A fan-in task whose dependencies have all landed is kept on the base branch like a task without
dependencies: `mill keep` restacks it onto `<remote>/<base_branch>` with the resolver when it
conflicts with the base, then gates, verifies and re-publishes it.

A published task that conflicts with the base branch but has no restack planned is not left
silent. `mill sync` prints `Conflicts with the base branch (no restack planned):` followed by one
line per task, `<task>  conflicts with <base> in <files>: run `<command>``, where the command is
`mill task rebase <id>` for a task that can be rebased and `mill keep` otherwise. `mill keep`
prints the same list, and `mill needs` shows the conflict on the task's merge item
(`conflicts with <base> in <files>; rebase it`). The JSON documents carry it as `conflicting`.

A task that changed after the sync decided its action (it landed, moved, or a dependency changed)
is left alone for that pass. The sync prints `<id>: skipped: <reason>` for it, and the next sync
decides it again. `mill sync --json` lists these tasks as `skipped`, each `{"task_id", "reason"}`
(an empty list when none). A task that lands (or is dropped) while the sync is already acting on it
may instead print `<id>: landed during the pass; skipped` (or `dropped`); it is not listed under
`skipped`.

**A parent's merge missing from master.** The forge may report a parent's review merged while the
base fetched by the sync does not have it yet. The sync then fetches the base again and decides
once more. If the review is still missing, mill skips the task for this pass (`<id>: skipped: ...`,
listed under `skipped`) and records a `sync-merge-missing` event (see
[REFERENCE.md](REFERENCE.md#event-stream-mill-events)). A merge that reaches master on the next
pass lands the parent, and nothing is blocked. Only when the next sync finds the same mismatch
again, with no publish, restack or rebase of the task in between, is the task blocked: the reason
says the review of the parent was merged on the forge but is not in the base, and that `mill sync`
runs again once you have found out what happened to the review.

`mill run` with no argument runs every approved goal and every queued single task under one
scheduler per repository; `mill run <goal>` does the same for one goal only. The scope matters
for new work: a scheduler started with `mill run <goal>` runs only that goal, and picks up tasks
added to it with `mill goal add-task` while it runs. A scheduler started with `mill run` without a
goal runs every approved goal, so it also picks up goals approved with `mill plan approve`, tasks
added to any goal with `mill goal add-task` and tasks queued with `mill task run` while it
runs; `mill task run` joins the scheduler and waits for its task's result (same exit codes as
before). If no scheduler is running, `mill task run` runs only its own task and starts a gate executor for that task's gate. The scheduler
starts a task once all its dependencies are verified, and never runs two tasks whose `owns`
overlap together; both limits apply across all goals. When several tasks are ready, the one with the
longest remaining chain of unfinished dependents starts first (the critical path, the same chain
`mill plan show` prints as its longest chain); a queued task gate is served in that order too, so the
critical path never waits behind work with slack. The tasks of a flaky-fix goal that other tasks are
held for (a task blocked by a flaky gate waits for the fix goal, see **Blocked by a flaky test**) come
first, ahead of every other ready task, so a hold ends sooner; within each group the critical path
order applies. `max_parallel` (default `2`) counts agents
only: at most that many tasks run an agent at the same time, and a task in its gate holds no agent
slot, so another task can run its agent meanwhile. `max_in_flight` caps the tasks started and not
yet finished that hold an agent slot or keeper work; a task waiting for a gate slot or for the
machine load does not count against it, so agents keep working while the gates queue. Unset, it is `max_parallel +
max_parallel_gates` (3 with the defaults); it must be at least `max_parallel`.

**CI fixes go first.** A CI fix (a queued `ci-fix` keeper item, see **Queued keeper work** under `mill
keep`) runs an agent, so it takes the next free agent slot before any task starts. While a CI fix waits for
a slot, no task takes one, also not a slot released later in the same poll. The tasks held back show
`waiting: CI fix of <task> takes the next agent slot`. A claimed CI fix that finds no slot shows, on its
keeper work row, `waiting for an agent slot: <what holds the slots>` (the held runners when one is logged out
or rate limited, otherwise the tasks and keeper items holding them).

Gates are limited separately by `max_parallel_gates` (see gate slots below). Each task gets the branch
`mill/<goal>/<task>`, built on its dependencies' branches. When every task is verified the goal
is `done` (exit 0). When a task blocks or fails, the others continue; the goal then ends
`blocked` with a reason naming the stopped tasks and the ones waiting on them (exit 4). Ctrl-C
lets running tasks stop, returns them to pending and leaves the goal blocked; run `mill run g1`
again to continue. A task reopened during a run (by the merge check, or by `mill review changes`
on a verified task) goes back to pending and runs again in the same run; its dependents wait for
it and start from its re-verified head. No attempt is interrupted by that: a dependent that is running
on the old head finishes its attempt, and mill then follows the new head (below).

**Following a parent's new head.** A verified dependent whose parent got a new head (a CI fix, a
retry, a merge check) is not implemented again. mill follows the new head in three steps:

1. **Move.** mill moves the dependent's own commits, those after its starting point, onto the
   parent's new head, and the parent's older commits drop out of its branch. The resolver runs only
   when the move conflicts.
2. **Gate.** The gate runs at the moved head, with no implementer attempt.
3. **Verify.** The verifier checks the moved head.

The implementer runs only when the move, the gate or the verifier fails. Then it is a normal attempt
that receives the failure as its findings; a conflict the resolver cannot resolve counts as a failed
move in the same way. A move that succeeds records a `task-followed` event (see
[REFERENCE.md](REFERENCE.md#event-stream-mill-events)) and logs `<task>: followed its dependency from
<old> to <new>`.

**Approval.** A dependent that is approved keeps its approval when its own change is unchanged by the
move, that is, when its patch is the same before and after. The approval is cleared, with its reason,
when the patch differs.

A dependent that ends blocked or failed after its parent was reopened, or after the parent's head
moved, is requeued onto the new head instead of staying stopped (a run stopped by a rate limit or an
expired login is not). Published and landed dependents are left alone.

A dependent task always starts once its parents are verified.

**A child of a parent that is redone.** When a parent is sent back (by `mill review changes`, for
example) and is being redone, its children are not blocked by it. A pending child of a parent that was
done before and is not done now records the wait reason `waiting for <parent> to be published again`
(see [Wait reasons](REFERENCE.md#wait-reasons-wait_reason)) and starts once the parent is done again.
A step before a child starts, such as its re-preparation or its base check, can also fail while a parent
or a more distant ancestor is pending or running again. Then the child is not blocked: the child stays
pending and is held, with the wait reason naming that task. Nothing needs to be done for it: once that
task is done again, the child's step runs again and the child continues by itself, with no
`--retry-blocked`.

`owns_policy` ([CONFIG.md](CONFIG.md#scheduling-and-tasks)) sets what happens when an attempt changes files outside the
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
fail without it) is not a send-back when it is the file's only problem. The verifier either passes it
or reports it with `gate_required` true and `blocking` false, which makes it a follow-up, recorded in a
`verifier-follow-up` event. When such a finding is marked blocking instead (or has no mark in a `fail`
verdict), it still does not fail the attempt by itself: mill records an `owns-gate-required` event (the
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

**Checks before the gate.** After the owns check and before the gate, an attempt fails at once,
without running the gate or the verifier, when it commits a leftover file or adds conflict markers.
A leftover is a `-e` file beside a tracked file of the same name (BSD `sed -i -e`), or a `.orig`,
`.rej` or `~` file. A file that already held conflict markers at the starting point does not count,
and neither does a new file named in the spec or `owns`. Each file becomes a finding naming it. The
implementer prompt of a goal task also lists the id and files of the goal's other unfinished tasks
(dependents included) and says that documentation another task owns is written by that task.

**Rebase before the gate.** Before the gate of an attempt, mill moves the task's own commits onto the
current tip of its base when that tip has moved, so the gate checks the change together with what is on
the base now, as CI will. A branch that already holds the tip is left alone, and so is one whose
dependency is being redone (the scheduler moves it later). The move is recorded in the branch and as a
`task-rebased` event (see [REFERENCE.md](REFERENCE.md#event-stream-mill-events)). The resolver runs only
when the move conflicts. A conflict it cannot settle leaves the branch at its old head, does not run the
gate, and fails the attempt: the conflict becomes a `mill` finding for the implementer, which says what
conflicts, that the branch was left where it was, and that the task's change must be made compatible with
what is on its base.

**One gate engine.** Every gate goes through the same engine: the task gate (`mill run`,
`mill task run`), the merge check, the gates that publishing, `mill sync` and `mill keep` re-run
after a restack, the gates of `mill task rebase`'s restore, and the `mill keep` combined check. Four
of them are queued as gate commands: the task gate, the keeper's re-gate, the publish gate and the combined
probe under `mill run` (see **Gate commands** under Queued keeper work). The others run the same engine in-process.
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
  A flaky publish, sync or keep gate holds the task: it is blocked, but it keeps its approval, its
  published commit and its pull request. Only `mill task rebase` and the keeper's fixers still
  pass the gate on a flake.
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

1. Re-run (always): only the failed commands run once more (logs under
   `.mill/runs/<task>/a<n>/rerun/`). If they all pass, they are flaky and mill records a
   `gate-flaky` event. A flaky command does not pass the gate of an ordinary run: the task is
   blocked without using an attempt, and mill proposes the fix as a draft goal (see
   **Blocked by a flaky test** below). When the command matches the profile's
   `rerun` rule (see [Toolchain profiles](REFERENCE.md#toolchain-profiles)), only its failing tests run again.
   The rule is the `go` profile's for `go test` commands, the `gradle` profile's for Gradle test
   and check tasks, or any rule of your own, with the optional `test` and `module` templates for
   per-test and per-module runs. When the failures are not named tests (a package failed), or no
   rule matches, the whole command runs again.
   A command that passes on the re-run is not flaky but failed under load when its first run
   timed out or was killed by a signal without naming a failing test, or when every failure of
   it is in a package whose go test binary ran past its `-timeout` (`panic: test timed out
   after ...` before the package's `FAIL` line in its log, or in that package's output in a
   go test JSON report): the tests of that package failed because the binary's deadline came,
   not on their own. Such a command passes the gate. When tests of another package failed too,
   or a failure's package is not known, the command is flaky, and its flaky tests are those
   outside the packages that ran out of time.
2. Base check (always): the commands still failing run in a
   temporary detached worktree at the task's starting point, with the same environment and
   timeout (logs under `a<n>/base/`); the worktree is removed afterwards. The same `rerun` rule
   narrows that run to the failing tests, and falls back to the whole command as step 1 does.
   - Mill then compares each command's head and starting-point results. When each side has
     failing tests, taken from its [test reports](REFERENCE.md#test-reports) (any language: `go test -json`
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

**Blocked by a flaky test.** A command that fails and then passes on the same code is flaky. The
task is blocked in the gate phase and no attempt is used. mill proposes a draft goal that fixes
the flaky test (or the command, when its tests are not known), records a `gate-flaky-blocked`
event and names the goal in the task's reason. One goal is proposed per test; a later block of the
same test reuses the open goal.

**A second flaky failure with the same cause.** When another flaky failure has the same cause as an open
flaky-fix goal, mill adds it to that goal's task instead of drafting a second goal. The same cause means the
failure is in the same package and call path as the goal's failures, or in the same test file. mill records a
`flaky-fix-folded` event (see [Event stream](REFERENCE.md#event-stream-mill-events)) and prints
`added to <goal> (same cause: <package and call path, or test file>)`. The goal's spec then covers the new
failure too. A failure with another cause still drafts its own goal.

The fix goal has one task, which checks the flaky tests alone, narrowed by the `rerun` rule. When
the rule also sets `stress` (the `rerun.stress` key, see [CONFIG.md](CONFIG.md)), the task gets a second check that runs
the same tests with that command, on an overloaded machine, and its spec and acceptance say that
the tests must pass under it however slow the machine is. A flaky command whose tests are not
known gets no stress check.

Two cases are no block. The gate fails like any gate, so the implementer gets a finding, when the
task added the flaky test itself, and when the task is a fix goal's own task. A gate run for a
keeper fixer or `mill task rebase` passes on a flake.

To release the task:

1. Approve the fix goal (`mill plan approve <goal>`), run it and merge it.
2. Nothing more: mill retries the task by itself once the fix goals have landed.

**A timeout with no failing test is load, not flakiness.** A gate command that timed out (`gate_timeout`),
was killed by a signal, or whose go test binary ran out of its `-timeout`, and that names no failing test,
says nothing about the code. When its re-run passes, mill records it as load: the gate passes, with no
`gate-flaky` event and no flaky-fix draft. A re-run that fails again fails the gate as any failure does.
A timed-out command whose report names failing tests is still flaky for those tests.

**Approved by mill.** With `auto_approve_flaky_fix` (default `true`, see [CONFIG.md](CONFIG.md)), mill
approves the draft it made itself when it is still unedited, it names at least one failing test, every
task of it is size `S`, and its
estimated cost fits the budget of one `S` task. The goal gets a `flaky-fix-auto-approved` event, and
no approval is needed: a `mill run` whose scope covers the blocked task's goal takes the approved fix
goal into the same run, so its fix task runs beside the other work (a run limited to one task does not
take it). Any other draft still waits for `mill plan approve`, as in step 1.

**Automatic retry.** The run's merge check, `mill sync` and `mill keep` look for flaky-held tasks
whose fix goals have all landed. They move such a task onto the base, which now has the fix, and
run a gate-only attempt: the gate runs again, with no implementer. The retry is recorded as a
`retry` operator action with the origin `auto`, which `mill stats ops` does not count as an
intervention. You need not press `r` or run `mill run <goal> --retry-blocked`. You may still retry
earlier, before the fix has landed: the gate then runs on the old base, and the task blocks again
if the test is still flaky.

A verified or published task whose publish, sync or keep gate was flaky is held, not blocked. It
keeps its status, approval, published commit and pull request, and the same automatic retry gives
it its status back after the gate passes. A sync or keep pass tries the gate again when the task's
base has moved.

**A sync or keeper gate failure covered by a fix goal.** When a sync or keeper gate fails on tests, or
on a make step, that an open flaky-fix goal covers, mill does not fail the gate: it holds the task for
that goal (the hold is recorded as `gate-flaky-blocked` with `phase` `sync` or `keeper`, see
[REFERENCE](REFERENCE.md#event-stream-mill-events)). The task keeps its status, its approval and its
published commit, and its reason names the goal: `the <phase> gate failed on what open goal <goal>
fixes (<tests>); mill retries this task when <goal> lands`. When the goal lands, the automatic retry
described above gives the task its status back, with no action from you. A failure that no open goal
covers still fails the gate as any failure does, and a publish gate is never held this way. A failure mill
cannot match to a goal is an error, never a pass.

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
example when a dependency further back in the stack is itself `blocked` or `failed`: `dependency g1/a
of g1/c is blocked, so it cannot be restacked onto main; run it first, then mill run g1
--retry-blocked`. A dependency that is pending or running again does not block the task: the task stays
pending with the wait reason `waiting for g1/a to be published again`, and the check runs again by
itself once that dependency is done (see [A child of a parent that is redone](#plans-and-goals)).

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

For an owns refusal, a task is stacked on the sibling that owns the files it changed only when a
test merge (`git merge-tree`) of the two branches conflicts. A clean overlap, or a sibling with no
commits yet, is noted in the owns-outside event (`stack`: `conflict` | `clean` | `sibling-not-started`)
and left to the keeper's restack, the rebase resolver and the combined check.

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

**Loop dependency.** When a loop blocks a task, mill looks for the dependency that would end it: the
task that owns the files the loop repeats on, when that task is in the same goal, is verified or
published, and the new dependency would not create a cycle. If there is one, mill adds it (the
`loop-dependency-added` event; the `task-loop` event names it as `dependency`), sets the task back to
pending, moves its branch onto the dependency's head and retries it once. The log says
`<task>: loop: added dependency <dep>, moving onto it and retrying once`. It does this once per task.
When the retry blocks again, or a refusal applies (the dependency was added before, a cycle, or the
dependency is not verified or published), the task stays blocked, the log says
`loop: not retrying with dependency <dep>`, and the reason still names both fixes.

**Earlier findings.** An implementer retry gets the findings of every earlier attempt of the task, not only
the previous one, so a later attempt cannot quietly undo an earlier fix. They go in a section headed
`## Findings from earlier attempts (do not reintroduce these mistakes)`, one line per finding labelled by
its attempt (`- (attempt 2) <finding>`), newest attempt first. A finding that several attempts reported is
listed once, under the newest of them, and a finding the attempt already gets as its own findings or
requests is left out. The section asks the implementer to check each change against every caller of a
function it changes. It is omitted when no earlier attempt had findings.

**Blocking and follow-up findings.** The verifier marks each finding `blocking`: true when an acceptance
criterion is not met or the change has a bug, false for anything else worth doing later. Only blocking
findings fail a verdict and an attempt, so a verdict with only non-blocking findings passes. Each
non-blocking finding is a follow-up of the task. mill records the follow-ups of a verdict in a
`verifier-follow-up` event, with the attempt that reported them (see [REFERENCE.md](REFERENCE.md#event-stream-mill-events)).
They are not requests: the implementer does not get them, and they neither block nor fail the task. A
follow-up that several attempts report is listed once. `mill goal show` lists the goal's follow-ups under
`Follow-ups (non-blocking verifier findings)`, one line per finding with its task, file and line, and
`mill goal show --json` gives them as `follow_ups`. Wherever a verdict's findings are printed, such as
`mill review show`, a follow-up is marked `(non-blocking)`. The pass line of the log says how many there
are (`a1 verdict   pass with 2 follow-up(s): <summary>`).

**Uncounted attempts.** A failing verdict does not always use up one of the task's `max_attempts`.
An attempt is not counted when every blocking finding of its verdict is a verifier finding and none of them
repeats a verifier finding of an earlier attempt. The first failing verdict of a task has no earlier
findings, so it always counts. Otherwise the repeat rule decides, as `internal/findingrepeat`
documents it: a finding repeats an earlier one when both come from the verifier, both name the same
file after `filepath.Clean` (or both name no file), and the words of their texts are similar. The
words of a text are its letters and digits, lowercased, with the words shorter than 3 characters
dropped; the texts are similar when the Jaccard index of the two word sets (the size of the
intersection divided by the size of the union) is at least 0.5. Two empty word sets are similar. Gate,
mill, ci and operator findings are ignored on both sides. A verdict with any blocking non-verifier finding
always counts.

A verdict counts as soon as one of its findings repeats an earlier one, so the task is blocked as
before when the verifier keeps naming the same gap. An uncounted attempt is an ordinary attempt: its
findings go to the next one like any other. At most `max_attempts` attempts go uncounted per
run; after that the next failing verdict counts. The task budget still applies: an uncounted attempt
spends from it like any other, and when the budget does not cover another attempt the task is blocked
with the usual reason. Mill records an `attempt-uncounted` event (see [Event stream](REFERENCE.md#event-stream-mill-events))
and logs `<task> a<n> verdict   not counted toward max_attempts: <reason>`, where the reason reads
`all <k> verifier finding(s) are new; none repeats a finding of attempts 1-<n-1>`. A verdict that counts
because a finding repeats logs `<task> a<n> verdict   counted toward max_attempts: repeats an earlier
finding: <issue>`. `mill task show` lists each uncounted attempt as
`attempt <n> not counted toward max_attempts: <reason>` among the attempt notes.

**Attempt timeouts.** An implementer attempt that runs past `runner.attempt_timeout` (see [CONFIG.md](CONFIG.md))
is retried once with twice that timeout. The timed-out attempt does not count toward `max_attempts`, and the
retry starts with the findings the timed-out attempt started with. Mill records an `attempt-timeout-retry`
event (see [Event stream](REFERENCE.md#event-stream-mill-events)) and logs `<task> a<n> implementer timed out
after <timeout>; retrying once with <retry>`. Only the first timeout of a run is retried: when the retry times
out too, the task is blocked with `implementer timed out after <timeout> in attempt <n>; it was already retried
once with twice the timeout`. Verifiers and resolvers are not retried.

**Gate niceness.** `gate_nice` in `.mill/config.toml` runs every gate command under
`nice -n <value>`, so gates yield the CPU to your editor and running agents. The default is `10`
on macOS and Linux and `0` elsewhere. Set `gate_nice = 0` to disable it; a negative value is
refused. `mill doctor` has a `gate_nice` check: it reports `without nice` when the value is 0,
and fails when the value is above 0 but `nice` is not on `PATH`, naming the fix (install `nice`
or set `gate_nice = 0`).

**Who runs check_cmd.** `implementer_runs_check` says whether the implementer, fixer and resolver
agents run `check_cmd` themselves; see [CONFIG.md](CONFIG.md#gate).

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
at most 60 minutes. Then it starts anyway and logs that the load was still high. While any gate
waits for the load, the scheduler starts no agent, so agents do not add to the load: it prints
`waiting for load: a gate waits for the machine load; starting no agent` when the hold begins and
`load wait over: no gate waits for the machine load; starting agents again` when it ends. Running
agents and gates are not stopped. `gate_max_load`
defaults to 2 x the CPU count, and 0 disables the load check (see [CONFIG.md](CONFIG.md#gate)).

The environment variable `MILL_GATE_MAX_LOAD` overrides `gate_max_load` for the `mill` process
that has it set: a number >= 0, where 0 disables the load wait (`MILL_GATE_MAX_LOAD=0 mill run`).
Empty means unset, and any other value is a configuration error.

While a gate waits, `mill watch` and the dashboard show the task's stage as `waiting for load`
(the task tree and `mill goal graph` use the same label). The merge check and `mill keep`'s combined
check wait for the load the same way and print
`waiting for load (1m load <x> > gate_max_load <y>)`.

**Changing the config during a run.** A running `mill run` reloads `.mill/config.toml` when its
modification time or size changed, and applies the new values to the attempts, gates and keeper
passes that start afterwards; running attempts keep the values they started with. It prints
`config reloaded: <keys> apply to attempts started from now`. You can raise `[budget.task]` or
`max_parallel` without stopping the run. A few settings (the store location, `base_branch`,
`remote`, `host`, and the runner kinds and binaries) need a restart: the run prints
`config: <keys> change only after mill restarts; keeping the old values`. A file that fails to
load is ignored with a warning, and the run keeps the previous config. See
[CONFIG.md](CONFIG.md#live-and-restart-only-settings).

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
re-run. The reuse key is the tree plus `check_cmd`, the task's checks, `gate_env` and
`test_reports`; a change to any of them means the gate runs again. A pass older than 7 days is not
reused, so a toolchain upgrade is picked up within a week.

When a gate command fails and `gate_rerun` is on, the re-run is narrowed to the failed tests as the
test reports name them (see `test_reports`), through the `rerun` rule when one is set; a command
whose failures cannot be read from a report or the Go test output is re-run whole.

**Commit message and PR description.** `commit_message` and `pr_description` in
`.mill/config.toml` are Go `text/template`s (see [CONFIG.md](CONFIG.md)). The fields are `.Title`,
`.TaskID`, `.GoalID`, `.GoalTitle`, `.Stacked`, `.Acceptance` (list), `.GatePassed`, `.GateSHA`,
`.GateCommands`, `.Verdict`, `.Summary`, `.SummaryCut`, `.CostUSD` and `.Attempts`. A template that
leaves out `.CostUSD` leaves the cost out of the public history:

```toml
commit_message = "{{.Title}}\n\nTask: {{.TaskID}}\n{{range .Acceptance}}- {{.}}\n{{end}}"
```

mill always appends the `Mill-Task`, `Mill-Goal`, `Mill-Repo` and `Mill-Base` trailers after the
rendered message, so landing detection works with any template. The first line must not render
empty. `pr_description` shapes the description the publish hooks get; it has no trailers.

**Merge check.** `merge_check_cmd` in `.mill/config.toml` (default empty: off) is a gate command
that checks a task that passed the gate and the verifier against the tasks it can clash with:

```toml
merge_check_cmd = "go vet ./..."
```

`merge_check_task_checks` (default `false`) also runs task checks in the merge check. When it is
`true`, the merge check runs the task checks of the task being checked and of each merged sibling
after `merge_check_cmd`, deduplicated by their text, with the same gate and rerun rules as the
task's own gate. A failing check reopens the task with the failing command and its output as
findings, as a failing `merge_check_cmd` does. With `merge_check_task_checks` on, the merge check
also runs when `merge_check_cmd` is empty.

The check runs after the gate and the verifier pass, while the task is still `running` in the phase
`merge-check`; the task becomes `verified` only after the check passes, so dependents and
`mill review approve` never see it earlier. Ctrl-C during the check blocks the task `interrupted`
in that phase, and `mill run g1 --retry-blocked` (or the next `mill run`) repeats only the check.
Its siblings are the other tasks of the same goal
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

The files that a failed merge check names as conflicting join the task's scope files (source
`merge-check`, see [REFERENCE.md](REFERENCE.md#merge-check-scope-files)). The owns check counts them
as in scope, so the task's next attempt may change them.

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

## Models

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

**CPU time.** `mill task show` also gives each attempt a `cpu` column: the CPU time the attempt used,
for agent runs and gates alike, as `1m12s CPU`, or `-` when none was recorded. A `cpu` line with the
total of the task's runs comes with the attempts. It says `partial: N of M runs have no recorded CPU
time` when some runs are unknown, and the total is then a lower bound. `mill task show --json` carries
`cpu_ms` on each attempt and at the top level, with `cpu_partial` (see
[REFERENCE.md](REFERENCE.md#versioned-json-documents)).

**Skipped tests.** mill lists the test skips a task adds: lines added between the task's start and
its head, in files matching a `skip_patterns` rule's `files`, that match its `pattern` (see
[Toolchain profiles](REFERENCE.md#toolchain-profiles)). Without `skip_patterns` there is no skip detection. With
the `go` profile, for example, these are calls to `t.Skip`, `t.Skipf` or `t.SkipNow` in
`*_test.go` files. `mill review show` and
`mill task show` print a `Skipped tests added (N):` section with one line per skip:
`file:line  TestName  reason` when the test's name is known (from [test reports](REFERENCE.md#test-reports)),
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
- `CI FIXES`: `ci-fix-started` events for the goal's tasks, one per red CI result that mill sent back
  to its implementer (see [Fixing CI failures](REFERENCE.md#ci-status)).
- `OPS`: the goal's operator interventions, counted by [`mill stats ops`](#operator-interventions-mill-stats-ops).
  A `*` after the count marks a goal created before interventions were recorded, so the count
  may be short.

Tokens are input, output, cache-write and cache-read tokens together. Costs are the recorded
`cost_usd` of the attempts.

Keeper cost is the attempts whose origin is not `run`:

- `keep-ci-fix`: the keeper's CI fixer of older versions, and its verifier. A CI send-back no longer
  runs a fixer in the keeper: its implementer attempt is an ordinary `run` attempt, so it counts as
  implementer cost.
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

## Operator interventions: `mill stats ops`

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
- `WATCH`: a watch that starts on a goal (`mill run` with a goal, or the dashboard's `k`).
- `KILLED`: a run or watch on a goal that a signal (SIGINT or SIGTERM) ends.

Origins name where the command came from: `cli` (the default, for a command typed in a terminal)
or `dashboard` (the dashboard ran it). The origin `forge` marks a `BACK` (send-back) of pull request
comments that the forge itself confirmed, when no operator origin applies (see
[PR comments](#pr-comments-mill-review-comments)). It is recorded and counted like any other
`BACK`: the `BACK` column includes it, and `mill stats ops --goal <id>` lists it with the origin
`forge`.
Other work that mill does on its own is not counted, and so is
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

## Runners

`[runner]` in `.mill/config.toml` chooses the agent runner. `kind` is the runner of every role:
`claude` (the default), `opencode`, `codex`, or `fake` (scripted, zero tokens, for tests; needs
`fake_script`). `[runner.roles]` overrides the kind for single roles: `planner`, `implementer`,
`verifier`, `fixer` and `resolver`. A role not listed uses `kind`, so each role can run on its
own runner.

The verifier and the planner are read-only on every runner: codex runs them with
`--sandbox read-only`, opencode denies `edit` and `bash`. After the gate, mill cleans `build_outputs`
and `ignored_paths` from the worktree and fails the gate on any other change; after the verifier,
HEAD and the worktree must be unchanged. See
[Role limits and worktree checks](REFERENCE.md#role-limits-and-worktree-checks).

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

### The opencode runner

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
  `git worktree`, `git tag`, `git remote`, `git config`, `git stash`, `git cherry-pick`,
  `git revert`, `git am`, `git pull`, `git clean`, `sudo`, `pkill`, `killall`, `pgrep`, `sqlite3`
  and `mill`. Any command that touches `.mill/` is denied too, and so is any command that contains a
  protected path of the run (the pattern `*<path>*`).
- `webfetch`: denied.

The list is a guard rail against mistakes, not a security boundary: a wrapper script or another
spelling of a command passes it.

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

### Doctor checks for opencode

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

### The codex runner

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
limit`, `too many requests`, or a 429 status), the attempt ends as `rate_limited`. Any other failure is an
error. How mill classifies runner errors is in
[REFERENCE.md](REFERENCE.md#runner-errors-holds-and-attempt-runners).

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

### Expired login: the auth pause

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

  The line is printed once. The runner name and the login command are those of the runner of the
  role that failed, not `runner.kind`. With the config example above (`kind = "claude"`,
  implementer and verifier on opencode), an expired opencode login prints the opencode line
  above, and an expired claude login on the planner or reviewer prints ``the claude login expired:
  run `claude auth login`, then `mill run g1` ``. Only the tasks whose next role runs on the
  logged-out runner are held; tasks on other runners keep going until nothing else can start. A planner that hits the error names the
  planner's own runner, ends the line in "then run `mill plan` again", and creates no goal.

To resume, log in (`opencode auth login` for opencode, `claude auth login` for claude), then run
the goal again. No `--retry-blocked` is needed, because the paused tasks are pending:

```sh
opencode auth login
mill run g1
```

The run continues with each task's full `max_attempts`.

### Previous-attempt notes

When an implementer attempt ends without a result (a timeout, a cancellation, an abandoned run, an
expired login, or an error with no output), the next implementer attempt gets the last text that
agent wrote, under `## Where the previous attempt got to`, with the instruction to continue from
there instead of starting over. mill passes the last 4096 bytes of that text. An attempt that
produced a result passes its findings instead, and an attempt with no text passes no notes.

### Saved uncommitted changes

The worktree of a task belongs to mill, and the next attempt starts from the branch head. So when an
attempt ends without committing, mill does not leave its changes in the worktree, where they would
block the next prepare or restack. The attempt ends without committing when it is interrupted, times
out, runs over budget, or leaves a merge halfway; a prepare or a restack (`mill task rebase`, a sync,
a keep pass or a run's restack) that finds a dirty worktree does the same. mill then:

- writes the uncommitted and untracked changes (gitignored files aside) as a patch to
  `.mill/runs/<task>/a<N>/uncommitted-<k>.patch`, where `<N>` is the task's highest attempt number and
  `<k>` counts from 1 for each attempt. A merge or rebase left halfway is aborted first, and the patch
  holds the changes it had;
- resets the worktree to the branch head and removes its untracked files;
- records a `worktree-saved` event (see [Event stream](REFERENCE.md#event-stream-mill-events)) and
  logs `<task> a<n> saved uncommitted changes to <patch> (<k> file(s)); worktree reset to <sha>`, or
  `<task>: saved uncommitted changes to <patch> ...` for a prepare.

A clean worktree with no operation halfway is left alone and nothing is saved. Nothing needs committing
or discarding first: the changes are kept in the patch. To look at them, run
`mill task show <task>`, which lists each saved patch as `attempt <n> ended with uncommitted changes,
saved to <patch> (<k> file(s))`. Apply a patch by hand with `git apply <patch>` only if you want that
work back on the branch.

The next implementer attempt of the task gets the newest saved patch in its prompt, under
`## Uncommitted work from attempt <n>`: the attempt number, the files of the patch and its diff (cut
to 64 KiB, with a note when it is cut). The agent is told that the patch may be reused if it still
fits the spec, or ignored. A patch is offered to that one attempt only, and only while its file
exists.

## Goal workflow: from plan to verified branches

The commands are listed above; this is the order to use them in.

1. **Plan.** `mill plan "<goal>"` (or `mill plan --file plan.json` for a hand-written plan)
   creates a draft goal, say `g1`.
2. **Review.** `mill plan show g1` lists the tasks in dependency order. Read the `checks`: they
   are commands mill will run, and are untrusted until you approve.
3. **Edit.** `mill plan edit g1` changes the draft. Repeat show and edit until the plan is right.
4. **Approve.** `mill plan approve g1` creates the tasks and freezes the plan. When no run holds the run
   lock, it also starts `mill run` in the background, with its output in
   `.mill/runs/run-approve-<UTC time>.log` (the UTC time of the start). With a run running, that run
   picks the goal up.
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

**Forge waits in `mill goal show`.** The text output of `mill goal show <goal>` has two sections after the
task list. `Waiting on the forge` has one line per open published PR of the goal that waits on the forge,
`#<N> waiting: <reason>` (the task id in place of `#<N>` when the PR has no number). The reasons are the
`waiting:` texts of the **Needs you** table under [Needs you](#needs-you-mill-needs), such as `waiting: CI
running at <sha>` or `waiting: still a draft`. The section is omitted when no PR waits. `Recent keeper actions
(newest first)` lists the last five actions the keeper recorded for the goal, each with its time, kind, task
and detail.

**Exit code of `mill run`.** `mill run` exits 0 when every goal it ran has landed or is done, even when a
task blocked earlier in the same run: the earlier block does not decide the exit. It exits 4 when a goal
ends blocked and not done.

**Blocked tasks.** When a task blocks or fails, independent tasks still run and the goal ends
`blocked` (exit 4); `mill goal show g1` names the stopped tasks and the ones waiting on them.
Find the cause with `mill task show g1/<task>` (reason, attempts, last findings), fix it (for
example a budget or `check_cmd` in `.mill/config.toml`), then `mill run g1 --retry-blocked` puts
blocked and failed tasks back to pending and continues; `mill task retry g1/<task>` puts back only
that one task. Neither revives a rejected task or a task held by one: `mill review reopen <id>`
does, and mill names it wherever it suggests a next step for a rejected task. To change a stopped goal task's spec, run
`mill task edit g1/<task>` (it updates the task row only; dependencies can be added
but not removed or reordered, see `mill task edit` above), then `mill run g1 --retry-blocked`.
Verified tasks are not run again. The new attempt is given the failure that blocked the task: the gate
command, the failing tests and the log tail, so the implementer knows what to fix. A task blocked for a
loop (its attempts repeated or alternated, see **Loop blocks** in the gate notes above) names the `mill task edit` fix in its reason, and that block
survives `--retry-blocked`.

**What `mill task retry` does.** `mill task retry <id>` (and `mill task grant <id>`, which retries
the task after the grant) never runs a gate, hook or move itself; the run does:

- A plain blocked or failed task goes back to pending, as does a task its verifier rejected (below).
- A task held for a flaky gate, or blocked by a failed publish, stays as it is: mill records a retry
  request for that task, and the run of its goal applies it (moves the task onto its base, gates it
  and publishes it, with no new attempt).

mill then checks the run lock. When a running `mill run` covers the task's goal, a held or
publish-blocked task's line says it was handed to that run: `Retrying <task> without a new attempt:
handed to the running mill run (pid <pid>), which gates and publishes it.`, and a pending task's line
says `Retrying <task>: back to pending; the running mill run (pid <pid>) picks it up.` When no run
holds the lock, or the run that holds it does not cover the goal, the line says the task is ready:
``Retrying <task> without a new attempt: it is ready; start (or join with) `mill run <goal>`, which
gates and publishes it.`` or ``Retrying <task>: back to pending and ready; start (or join with) `mill
run <goal>`.``. A held or publish-blocked task without a goal has no run to take its retry: `mill task
retry` refuses it, naming `mill task rebase <id>`.

**A retry after a failed verifier verdict.** A task whose verifier rejected its last head is never given its
verified status back by a retry. `mill task retry`, `mill run g1 --retry-blocked` and the retry the TUI's `r`
key starts put it back to pending instead. `mill task retry` prints `Retrying <task>: its verifier rejected its
last head, so it is back to pending and will be implemented and verified again with the verifier's findings.
Next: <command>`. `mill run g1 --retry-blocked` prints `<task>: its verifier rejected its last head: back to
pending, to be implemented and verified again. Next: <command>`. The next attempt is implemented again with
the verifier's findings, and the new head is verified again before the task can be approved or published.

**Retry while a scheduler runs.** When another `mill run` holds the repository's run lock (running
tasks, or only keeping published goals until they land) and its scope covers the goal (it was
started for that goal, or for every goal), `mill run g1 --retry-blocked` does not fail: it records
a retry request and exits 0 with `retry requested: the running scheduler (pid N) puts the blocked
and failed tasks of g1 back to pending and runs them; follow it with mill watch`. Without a goal,
`mill run --retry-blocked` asks a scheduler of every goal to retry every goal it runs. The running
scheduler takes each request up once, on its next poll while tasks run or after its next keeper pass,
with the same retry as above (parents first, re-preparation, the base check), and starts the tasks
it put back to pending; a request whose goal has no blocked or failed task left is dropped with a
log line. A scheduler started for another goal or a single task does not retry the goal: the
command refuses and says to run it after that scheduler ends. With no scheduler running for the goal,
`mill run <goal> --retry-blocked` starts the run detached, as the dashboard does: it prints
`Started a detached run of <goal> (pid N); log: <path>. Follow it with mill watch <goal> or mill tui.`
and exits 0. The detached run applies the retry in its own session, so it outlives the shell that typed
the command. If the run cannot be started, the command fails and says to run `mill run <goal>` in the
foreground instead.

**A retry changes task states only.** A retry request, whether it goes to a running scheduler or is
made by `--retry-blocked` itself, only changes task states and queues work. A task that keeps its
approval (verified or published: blocked by a failed publish, or held for a flaky gate) is not moved
onto the base or published inside the request, and does not go back to pending: it stays blocked, with
its approval, until its keeper work runs. The other blocked and failed tasks go back to pending. For an
approval-keeping task mill queues a `retry-held` keeper work item, at once or, when its dependencies are
not finished, only once they are. That item's move, gate and publish run as keeper work beside the
pending tasks, like the queued gates and CI fixers, so the run goes on starting agents meanwhile.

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
agent did not say). The limit belongs to the runner that reported it: `mill run` then starts no
new task whose next role runs on that runner, lets the running ones finish, keeps working on tasks
whose next role runs on another runner, and ends the goal blocked (exit 4) with the reset time and the hint
`mill run g1 --retry-blocked`, which puts the rate-limited tasks back to pending. A rate-limited
verifier whose gate passed resumes at the verifier in the same attempt; a rate-limited implementer
is retried as a new attempt (see "Resuming an interrupted attempt" below). With
`mill run g1 --wait-on-limit` mill instead prints one line with the time it will resume, waits
for the reset of the limited runner (the reset time plus one minute, or 15 minutes when the reset
time is unknown), puts the tasks that runner blocked back to pending and continues; other runners
keep working meanwhile. The wait is measured on the wall clock and
checks it about every 30 seconds, so a run whose Mac slept through the reset resumes within a
poll of waking instead of late; Ctrl-C during the wait stops like any other
interruption. `mill task run` ends a rate-limited task blocked (exit 4) with the same reason, and
a rate-limited `mill plan "<goal>"` prints the limit and its reset time and creates no goal.

**API timeouts and transient errors.** One API request of a claude run is bounded by 15 minutes:
mill passes that bound to claude as the environment variable `API_TIMEOUT_MS`. An agent run that ends on an API
timeout or an overload (HTTP 408, 500, 502, 503, 504 or 529, or a result saying the request timed
out, the API is overloaded or it hit an internal server error) is a transient agent error. It is
shown as an error in the log and recorded as an implementer or verifier attempt with status
`transient`. The pipeline retries it within `max_attempts`: the next attempt keeps the findings it
started with, and no finding is written for the transient error, so the task is not failed for it.
A verifier run that gives no verdict (an agent error, a transient error or an unusable answer)
reruns only the verifier, because the change and its gate stand: up to 2 more times, and then the
task is blocked in verify with a reason naming the error. The implementer is never started
for it. When
the last allowed attempt ends transient, the task is blocked with a reason such as
`` transient agent errors (API timeouts or overload) exhausted the 3 attempt(s); run again later with `mill run --retry-blocked` ``.
The planner retries a transient error once; if the second run fails the same way, `mill plan` fails
and asks you to wait a few minutes and run it again.

**Unreachable API or origin.** When an agent run cannot reach the API (no network, a DNS failure, a
Mac that slept mid-response), mill spends no attempt on it. The run is recorded with the attempt
status `unreachable`, which does not count toward `max_attempts`, and the task is blocked with a
reason that starts with `unreachable:`. When a publish cannot reach the git origin, mill records no
attempt and does not block the task: it stays verified, approved and queued for publishing. Either
case makes the run hold: it starts no agent, no keeper work and no publish until the API and origin
can be reached again. A pending task waits with the reason `waiting for the API and origin to be
reachable`. mill probes both again and, once they answer, resumes by itself: an agent run's blocked
task goes back to pending, and a queued publish is published, so no `--retry-blocked` is needed. While the hold lasts, `mill needs` shows it as an informational
`unreachable` item, and the TUI status bar shows the same text in place of the battery line (see
[Needs you](#needs-you-mill-needs) and [TUI](#tui)).

**Blocks and what clears them.** Every block records what clears it. Some blocks wait for you; the
others clear by themselves, and the running `mill run` (or the next `mill run <goal> --retry-blocked`,
`mill keep` pass or `mill sync`) puts the task back to pending once the condition holds, with no
`--retry-blocked` from you. `mill task show` and `mill needs` say which kind a block is. The kinds:

| Kind | Clears when | Waits for |
|---|---|---|
| `task-lands` | the task it names has landed | mill |
| `goal-lands` | the goal it names has landed (for a flaky gate, the proposed fix goal) | mill, once you merge the fix |
| `reachable` | the API and the git origin can be reached again | mill |
| `base-moved` | the base branch has moved past the commit the block recorded | mill |
| `host-works` | the host workers run on works again | mill |
| `slept` | the machine is awake again (the block came from a run cut off by sleep) | mill |
| `ci-green` | CI reports success at the head the block recorded (a `CI failed twice` block) | mill |
| `budget` | the task or goal it names gets more budget (a task grant, or a higher `[budget.goal]`) | you |
| `operator` | you act: fix the cause, then `mill task retry` or `mill run <goal> --retry-blocked` | you |

A block with no recorded condition is an `operator` block, unless the task's data tells the
condition (a flaky hold names its fix goal; an `unreachable:` reason is `reachable`; a publish blocked
by a moved base is `base-moved`). A condition that mill cannot decide (a probe fails) is never treated
as met: the task stays blocked and the failure is printed. The retry of a block marked free costs no
attempt. Only an `operator` or `budget` block ends a run's wait: while every block a covered goal has clears by
itself, `mill run` stays up and applies the clearing.

A task that CI failed twice at the same head (`CI failed twice at <sha>: ...`) is blocked with the
condition `ci-green`. The run keeps reading CI for it, and when CI at that head passes, the task goes
back to pending by itself. You need not re-run CI or retry the task. If the failure is the task's
own, `mill review changes <id>` sends it back to its implementer instead.

**The host hold.** A failure of the machine or host that runs workers (the herdr server is
unreachable, `herdr tab create` fails, a worker's pane was closed from outside, a user or keychain
lookup fails, git cannot run on the machine) is not the agent's failure. It is no attempt: the task
is blocked with a `host-works` condition and its attempt count goes back. The run then checks the
host. When it works, the task goes back to pending at once. When it does not, the run holds: no task
and no keeper work starts, pending tasks wait with `waiting for the host to work`, and the repository
records a run hold of kind `host` that `mill needs` shows as an informational `host` item. The run
probes the host again and, once it works, resumes by itself and sets the host-blocked tasks back to
pending.

The same failures hold, instead of blocking, when a keeper pass or `mill sync` meets them. A keeper
pass of a running `mill run` (its merge check) that fails with one holds the run as above. A sync
restack or republish that fails with one does not block its task: `mill sync` returns the host error
and the task keeps its status. The text that marks a host failure includes git's `No user exists for
uid 501` (a user lookup that fails on the machine, not in the agent), `getpwuid`, and keychain or
credential-helper failures.

**A hung herdr or tmux.** A herdr or tmux server that accepts the connection and never answers is a host
failure too. Each herdr or tmux call is bounded by 2 minutes and its process group is killed at the
timeout, so the call cannot hold the task's claim or the run lock. The message names the command and the
fix: `herdr host: <command> did not answer within 2m0s; check the herdr server` (`tmux host:` for tmux). It
stops the task like the other host failures above. **Ctrl-C during a host start** stops the start as well:
the start is cancelled, and a herdr tab or tmux window it had already created is closed, so no worker is
left running in it.

**Stopping a run.** SIGTERM and SIGHUP stop `mill run`, as Ctrl-C (SIGINT) does. The run prints
`run stopped by SIGTERM; interrupted attempts start again on the next run, uncounted` (with the name of
the signal that arrived) and exits. An attempt that was running is interrupted, and the next `mill run`
starts it again without counting it against `max_attempts`. Its uncommitted changes are saved to a patch
and the worktree is reset first (see [Saved uncommitted changes](#saved-uncommitted-changes)).

**Sleep.** While `mill run` has an agent, a gate or a keeper step in flight it holds a macOS sleep
assertion (`caffeinate -i`, tied to the run's process), so an idle Mac does not sleep mid-task. The
assertion ends when the last piece of work ends and when the run exits, however it exits. On Linux
nothing is held and nothing about the assertion is printed. On macOS, when `caffeinate` is not
found, nothing is held and the run says why once. If the machine sleeps
anyway (the wall clock moved on by more than the monotonic clock, by over 30 seconds), the attempt
that ran across the sleep is no attempt: a transient agent run cut off by sleep is repeated at once
without counting, and a block decided by such an attempt gets a `slept` condition, so it is retried
for free. `mill doctor` warns (`sleep`) when the AC power profile lets the Mac sleep; `sudo pmset -c
sleep 0` turns that off.

**Restarting at login.** With `restart_at_login = true` (macOS; see
[CONFIG.md](CONFIG.md)) `mill run` installs a launchd agent that runs `mill run <goal>
--retry-blocked` at login (or `mill run --retry-blocked` when several goals are unfinished). It
covers every goal of the repository with unfinished work, not only the run's. A logout, restart or
crash then does not leave the work stopped. Once no goal of the repository has unfinished work, the
run unloads the agent and deletes its plist file.

**What `mill needs` shows for this.** A blocked or failed task's item carries what clears it:
`mill needs` prints the phrase (for example `clears when g143 lands`, or `waits for the operator`)
and `mill needs --json` adds `clear_kind` and `clears`. The `run-stopped` item is the one an interrupted run
leaves: `run of <goal> was interrupted at <time UTC> (pid <pid>)`, with `; N tasks wait for a run` when
tasks are pending. The dashboard's Needs you pane shows it with the key `R`, which starts the goal's run
in the background, and `mill run <goal>` is the same command typed in a terminal. The reason is the last
lines of the run's log. An attempt the stop interrupted starts again on that run, uncounted (see
**Stopping a run** above). Two further kinds belong here:
`uncovered` is a goal with unfinished work (a pending, running or published task, or a blocked task
whose block clears by itself) that no live `mill run` covers; its command is
`mill run <goal> --retry-blocked`. `host` is the informational item of the host hold above; it has no
command, because mill resumes by itself.

**Verifier budget.** `verifier_share` in the `[budget]` section of `.mill/config.toml` (default
`0.25`, must be above 0 and at most 1) is the share of a task size's attempt limits that mill
reserves for the verifier. Before the verifier runs, mill checks the task and goal budgets against
that share instead of a whole attempt, so a task whose budget covers the verifier but not another
attempt still gets its verdict. When the budget does not cover it, the task is blocked in verify
with a reason such as `task budget cannot cover the verifier: spent $0.90 of $1.00, the verifier
may use $0.25`.

**Reservations.** Running attempts reserve what is left of their limit: each reserves the limits it
started with, less what it has used so far, and a new attempt starts only when the task and goal
budgets cover it on top of what is spent and what the others reserve. The check and the start are
one step in the database, so attempts that begin at once cannot together pass a limit. When only
others' reservations stand in the way, the task gives up its agent slot and waits, shown in the
phase `budget-wait` with a reason such as `waiting for the goal budget: spent $3.10 of $5.00,
running attempts may use $1.50`, until it fits or none of them runs. When nothing else is running
and the budget still does not cover it, the task is blocked. The reason begins with what failed
in the last attempt and ends with the key that raises the limit, for example `the gate failed
attempt 2; task budget cannot cover another attempt: spent $0.90 of $1.00, an attempt may use
$0.50; run `mill task grant g1/a` or press b on it in the dashboard to grant one more attempt`.
The goal budget's reason ends with `raise [budget.goal] in .mill/config.toml (a task grant does not
raise the goal budget)`. The first part is `the gate`, `the verifier` or `the owns check` followed by `failed attempt <n>`, and
is left out when the last attempt failed otherwise.

**Granting one more attempt.** `mill task grant <goal/task>` gives a task its task budget blocks
one more attempt of its size and retries it, so you need not edit `[budget.task]`. A running `mill run`
that waits on the goal picks the granted task up, without a restart or `--retry-blocked`. In the
dashboard, press `b` on the task. A task the goal budget blocks is refused: raise `[budget.goal]`
instead. See [REFERENCE.md](REFERENCE.md#mill-task-grant).

**Resuming at the verifier.** A task blocked in verify (for example by the verifier budget above)
after its gate passed resumes there when you retry it: `mill run g1 --retry-blocked` or
`mill task run --file <file> --retry` logs `resuming at the verifier (gate passed at <sha>)` and
runs only the verifier, with no implementer attempt and no gate run. This applies only when the
task's branch head is still the head its gate passed at, and the worktree is clean. Otherwise the
retry starts a new implementer attempt as before.

**Nothing to run.** `mill run <goal>` (without `--retry-blocked`) and `R` in the dashboard start
nothing when the goal's only unfinished tasks are blocked or failed, and say which task stops it:
``nothing to run: g1/a is blocked (<first line of its reason>); retry it with `mill task retry g1/a` ``.
The dashboard shows `...; press r on it to retry` as its notice and starts no run. A rejected task
or one on hold is named with ``reopen it with `mill review reopen <id>` `` instead. A retry that a
running scheduler is about to take up, or a published task that a watch will restack, is no
reason for the message. When mill cannot tell, `mill run` fails with the cause, and `R` says so and
does not start a run.

**A push that was not recorded.** If mill dies after it pushed `review/<task>` and before it
recorded the commit, the next publish finds the remote branch at a commit it does not know, and
the lease fails. When that commit carries this task's `Mill-Task` and this repository's `Mill-Repo`
trailers, mill adopts it: it keeps the commit when it is the same change, or pushes the new one
over it with the lease on it when mill published it after the recorded one, and prints
`<task>: adopted mill's own unrecorded push of <sha> to <remote>/<ref>; <what it did>`. A commit
that is anyone else's, or older than the recorded one, still fails the publish with the push error.

**Interrupted or killed runs.** After Ctrl-C, a crash or `kill -9`, nothing is lost. The next
`mill run g1` recovers the half-finished tasks and continues where it stopped. Only the
scheduler runs crash recovery, so other commands never reset a task that is merely slow. Recovery
also leaves tasks claimed by live processes (for example a running `mill keep`) alone.
Recovery keeps the spend recorded while an interrupted attempt ran: it reads the attempt's raw
log with the parser of the runner that wrote it (claude, codex or opencode; attempts recorded
before mill stored the runner are read as claude logs) and records the recovered usage only where
it is higher than what was already recorded. An attempt a killed run left with uncommitted changes gets
them saved to a patch and its worktree reset when the next run prepares the task (see
[Saved uncommitted changes](#saved-uncommitted-changes)).

**Stopped runs.** A `mill run` that is stopped (Ctrl-C or a termination signal) leaves
the task it was working on blocked with the reason `interrupted` in its phase. The stop uses no
attempt, so `mill run <goal>` resumes the task at that phase without spending one. The uncommitted
changes of the interrupted attempt are saved to `.mill/runs/<task>/a<N>/uncommitted-<k>.patch` and the
worktree is reset to the branch head; the next implementer attempt gets the patch in its prompt (see
[Saved uncommitted changes](#saved-uncommitted-changes)).

**Dead runs.** A run that dies without releasing its lock (a crash, `kill -9`, a machine that went
down) is reported, not silently replaced. The next `mill run` prints `mill run: the previous run of
<goals> (pid <pid>) stopped at <time> without releasing its lock; starting a new run`, so the new run
says it replaced the dead one. The dashboard's start notice says the same as `the previous run (pid
<pid>) stopped at <time>`. For each goal the dead run worked on, the on_event hook gets a `run_died` event once per dead run
and goal. Needs you shows a `run-stopped` item with the stop time and the last lines of the run's log
for each such goal that still has pending work (see [Event stream](REFERENCE.md#event-stream-mill-events) and the
[on_event hook](REFERENCE.md#the-on_event-hook)).

**Stale runs.** A running `mill run` checks once a minute whether the mill binary it runs has been
replaced by a newer build, and whether `.mill/config.toml` has keys this mill does not know. On the
first finding it logs one line, for example `mill run: this run uses an older mill binary than <exe>
(<why>); restart it`, or `mill run: .mill/config.toml has keys this mill does not know (<keys>);
restart it with a newer mill`, and marks its lock `stale` (see the lock file in
[REFERENCE.md](REFERENCE.md#mill-run-goal-while-the-run-lock-is-held)). It then shows as a `run-stale`
item in Needs you and in the dashboard. The run does not restart itself: it keeps the code it started
with until you stop it and run `mill run <goal>` again.

**Stall line.** A run that has printed nothing for 30 minutes says what it waits on:
`mill run: no progress for <duration>; waiting on: <what>`. `<what>` names the tasks the run claims,
with status and phase, the keeper watch steps and the keeper work in flight, or `nothing claimed`.
The line repeats every 30 minutes while the run stays quiet. It is not output: it does not reset the
quiet time.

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
`` a scheduler is already running for this repository (pid 4242) for goal g1 only ``
(a scheduler for one goal; `mill run g2` joins it instead, see below), `for task <id> only` (one started by `mill task run`) or, for a
scheduler without a goal, that it picks up newly approved goals and queued tasks. Follow the
running scheduler with `mill watch`, and start the refused run once it ends. A `mill run <goal>` of
another goal is not refused while a goal-limited run holds the lock: it joins that run (see
"Running several goals at once"). `mill review approve|changes|reject`, `mill sync`, `mill keep`,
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

## Reviewing, publishing and syncing

Once a goal's tasks are verified, mill publishes them for your forge, and you review and merge
them there.

**Publish mode (`publish`).** `publish` in `.mill/config.toml` is `"auto"` or `"manual"`; any
other value fails at load. The default is `"auto"`.

- `publish = "auto"`: `mill run` publishes each task as a draft PR as soon as it is verified
  (one squashed commit on `review/<task>`, and your `on_publish` hook opens the PR). Review
  happens in the draft PR, and the merge on the forge is your decision. No
  `mill review approve` is needed. A child of an unlanded parent stays queued, as
  `publishes when <parent> lands; run `mill sync` after merging it`, and is published once, onto the
  base branch, after all its dependencies have landed. `mill run`, `mill sync` and `mill keep` publish
  it at that point, after you merge the parent and the sync marks it landed. A failed auto-publish is
  logged with `run `mill sync` to publish it`; the task stays verified and queued.
- **Stacked publishing (`publish_stacked`).** Set `publish_stacked = true` in `.mill/config.toml`
  (see [publish_stacked](CONFIG.md#scheduling-and-tasks)) to restore early stacked publishing: a
  child of a published parent is then published at once, stacked on the parent's review branch,
  instead of waiting for the parent to land. The default is `false`. A child that was already
  published stacked keeps its stacked review and is still restacked when its parent moves, whatever
  the setting says.
- `publish = "manual"`: verified tasks wait as local drafts until you run
  `mill review approve`, as described below.

- `mill review` lists `verified`, `published`, `ci-green` and `ci-red` tasks. `mill review show g1/a` prints the spec,
  acceptance, last verdict and gate, attempts, cost, branch and diff stat (`--diff` for the full
  diff). It also lists the files changed on the base since the task started that the task owns or
  changed, under `Changed on the base since this task started:`, with the hint
  `mill task rebase <id>` (or `mill keep` for a published task). When there are no such files, the
  list and hint are omitted, even if the base has moved.
- `mill review approve g1/a` publishes the task (it is needed only with `publish = "manual"`;
  with `"auto"` it also works, to publish a task by hand). `mill review changes g1/a -m "text"` records
  your comments (a blank line separates findings) and sends the task back for another attempt. It
  accepts a blocked task too, as well as a verified, published, `ci-green` or `ci-red` one; the task
  goes back to pending with your findings.
  When a `mill run` of every goal, of the task's goal or of that task is running, that scheduler
  takes the task up on its existing branch and the command says so (with its pid); otherwise it
  prints the `mill run <goal>` to run next (after a task-limited scheduler ends; a goal-limited one takes the goal when you run it).
  `mill review reject g1/a -m "why"` blocks the task and puts its non-landed descendants on hold.
  A descendant another mill process is running is left alone. The output lists the tasks put on
  hold under `Put on hold:` and the skipped ones under `Not put on hold: they were running in a
  live pipeline; reject them, or run `mill review reject <id>` again after they end:`. The
  rejection and the holds are state, not only a reason text: the rejected task and each held
  descendant record who holds them. `mill review reopen g1/a` undoes the rejection: the task goes
  back to pending (its branch is kept and the next run starts a new attempt) and every task it
  held goes back to the status it had (pending, verified, published, ci-green or ci-red).
  `mill task retry <id>` puts one blocked or failed task back to pending.
  `mill run <goal> --retry-blocked` does not retry a rejected task or a task on hold.
  When the task's branch conflicts with its base, `approve` does not send it back: it queues the
  approval, and the drain moves the task onto the base, resolves the conflict and publishes it, as
  described under **A publish that conflicts with the base** below.
- A task whose squashed change is empty (nothing is left to publish) is landed when it is first
  published, by `mill review approve` or by a `mill keep` publishing a queued approval, with
  method `empty`. No review branch is pushed, so no pull request is opened, no `on_publish` hook
  runs, and its dependents proceed. An empty task lands only when all its dependencies have
  landed; until then it stays `verified` and approved, and `mill review approve` or the keeper
  says `<task> has no net change against <branch>; it lands when <parent> lands`. A task that
  depends on it is published on the review branch of the nearest ancestor that is not empty, so
  its pull request still contains the parent's commits, and it is restacked onto the base only
  after that ancestor has landed. When the parent changes so that the task is no longer empty,
  the task is published and its children go on its review branch.
- Findings from `mill review changes -m` or `--file`, the merge check and a red CI are requests
  that stay in the task's scope until the task lands. The implementer and the verifier see them
  under `Requests made after planning` on every attempt, and the verifier fails a change that does
  not address one. Files a request names are exempt from the owns refusal: they are recorded as
  `owns-outside` notes rather than refused. The blocking verifier findings of the latest failed verdict
  are also requests made after planning (follow-ups are not): they appear under `Requests made after planning` in the
  implementer and verifier prompts of the next attempt, their files are exempt from the owns
  refusal the same way, and the verifier treats changes and tests that address them as in scope.
  They stop counting once an attempt passes verification.
- A **CI request** (the send-back of a red CI with `ci_fix`, see [Fixing CI failures](REFERENCE.md#ci-status))
  names the commit CI tested, and the verifier is told that commit. Its reason is `CI failed at <sha8>:
  <failing checks>`. It is retired when the task is restacked, rebased or re-published, because the
  commit it names no longer exists on the task's branch; a later restack may also have resolved the
  failure. A CI request that remains gives the implementer the failing log lines, not only the job URL.

When `mill review changes` sends a verified task back and it is verified again, mill restacks its
verified dependents (and any fan-in tasks stacked on it) onto the task's new head, so they build on
the reviewed code. A dependent that conflicts with the new head goes to the resolver agent.

**Stacked publish checks (finding 141).** Publish refuses to stack a task on an unlanded parent whose
review branch does not contain one of the task's landed dependencies, so the published commit would
lack it. The check runs only for a stacked publish, that is with `publish_stacked = true` or for a PR
already published stacked; a child of an unlanded parent is otherwise queued (see Publish mode). Nothing is pushed. The refusal says the parent must be restacked onto the base branch first:
`mill sync` or `mill keep` restacks it, then the task publishes. Publish also never pushes a tree
that differs from the gated one: when the tree it would push differs from the gated head's tree in a
path that the parent's own unlanded change does not touch, nothing is pushed and the refusal says
that the tree "was never gated".

**Why a task waits.** Each reason a task waits is shown where its status is:

- *A pending task whose dependencies are not done yet* records no reason: it is not ready. The task
  tree shows `+ waits for <dep>`. A dependency is done when it is verified, published or landed. The
  exception is a dependency that was done before and is being redone: the task records
  `waiting for <dep> to be published again`.
- *A ready pending task that does not start in this poll* records its reason in `wait_reason`, which
  the dashboard's Tasks pane and `mill goal show` show (`mill watch` shows the same wait as `until ...`,
  see [Running now](#running-now)):
  - `waiting: shares <glob> with <task> (running)`: its `owns` globs overlap a running task's.
  - `waiting: max_in_flight = N tasks started`: the run already started `max_in_flight` tasks.
  - `waiting for a free agent slot (max_parallel = N)`: every agent slot is taken. A gate that waits
    for the machine load does not record this reason: it holds the agents back instead (see
    **Machine load and memory** below).
  The reason is cleared when the task starts or its status changes. A task whose next agent runs on
  a runner held by a usage limit or an expired login records no reason; the runner's hold is the
  reason (see [Runner errors, holds and attempt runners](REFERENCE.md#runner-errors-holds-and-attempt-runners)).
- *An approved, verified task in the approval queue* waits for the reason the queue recorded. Those
  are the texts in the **Approval queue** paragraph below and `waiting for a free agent slot` for a
  conflict with the base (see **A publish that conflicts with the base**). `mill review` shows them as
  `waiting`.

The full list of these texts, with the JSON fields that carry them, is in
[REFERENCE.md](REFERENCE.md#block-wait-and-move-reasons).

**What a waiting reason shows.** When a publish is refused, the reason is recorded with the tasks it
names. It stays until the task is restacked or gated, or a named task is published or lands. Then
`mill review`, `mill review show` and `mill goal show` show a derived reason: `publishes after its
restacked branch is re-checked` until the gate has passed at the task's head, then `publishes when
a keeper pass or `mill sync` next reaches it`. Approved tasks publish at the end of a keeper pass,
so a ready task still waits for the gates of its restacked siblings. A publish that conflicts is
refused as `refused (must not conflict with the base): ...`; a branch not based on its publish
target is checked by its own change, so a parent landed as another commit causes no false conflict.

**A publish that conflicts with the base.** A verified task whose branch conflicts with its base
is refused by the publish rule `must not conflict with the base`. Nothing is sent back: the
approval is queued and the drain (the same one `mill run`, `mill keep`, `mill sync` and `mill review
approve` run for the approval queue) moves the task, as `mill task rebase` does:

1. **Move.** The task's own commits are replayed onto the base branch's current tip. A conflict runs
   the resolver agent once (role `resolve`, or `keep-resolve` under `mill keep`). While the move
   runs, the task's claim shows its move phase (see [Move phases](REFERENCE.md#move-phases)).
2. **Gate.** The publish gate runs at the new head. A red gate blocks the task.
3. **Verify.** The verifier checks the resolution. A verifier that rejects it blocks the task.
4. **Publish.** The task is published again, with its approval kept at its latest attempt. A move
   that leaves no net change lands the task without a pull request, as an empty publish does.

**Waiting for an agent slot.** The resolver needs a free agent slot (`max_parallel`). When none is
free, the task is left unchanged and stays approved in the queue, with the reason `conflicts with the
base branch and waits for a free agent slot (max_parallel) to resolve it`. The next drain (each `mill
run` merge tick, `mill keep` pass or `mill sync`) tries again. Nothing else holds the task meanwhile.

**What blocks it, and how to continue.** A failed resolution, a red gate at the new head or a
rejecting verifier blocks the task, and its reason names the step that failed. `publish_blocked` tells
a publish block apart: the task keeps its approval. A conflict that still exists after the move blocks it with
``... also after it was moved onto the base branch once; run `mill task rebase <id>` to move it
again``. A publish block starts no new attempt.

**A publish refused after the base moved.** When the base branch moved under a task's parent, the
published commit of the task can change files the task does not own, and mill refuses to publish a tree
that was never gated. The block then says it was refused because the base moved, and names the retry
command. Once every dependency of the task has landed, the keeper retries it by itself: the run's merge
check, `mill sync` and `mill keep` queue a retry that moves the task onto its base, gates it and publishes
it, with no new attempt. Nothing is needed from you unless the retry is refused again. To retry it at
once, use the command the block names.

To continue after any other publish block, fix what the reason names, then run
`mill task retry <id>` or `mill run <goal> --retry-blocked`: the run moves the task onto the base again
and publishes it (`mill task retry` records the request and hands the task to the run, see **What
`mill task retry` does**). `mill task rebase <id>` does the same and prints what became of it (see
[`mill task rebase`](REFERENCE.md#mill-task-rebase-and-the-retry-of-a-publish-block)). A blocked task
cannot be sent back with `mill review changes`, which takes verified or published tasks only.

**A push the forge refuses.** A publish push that the forge refuses for a reason it caused and a retry
can fix is tried again: a 5xx (an internal server error, `HTTP 503`, `unavailable`), a timeout, a
dropped connection, an early EOF or an `RPC failed`. mill makes up to 4 pushes in all, waiting 5 s, 10 s
and 20 s before the second, third and fourth, and prints `<task>: push to <remote>/<ref> refused by the
forge (<reason>); retrying in <wait> (try <n> of 4)` before each wait. A refusal a retry cannot fix is
blocked at once, with no further push: a protected branch, a non-fast-forward or stale lease, a 403 or
`permission denied`, a workflow file the token may not change (`refusing to allow ... workflow`), and
any text mill does not recognise. The block reads `push refused by the forge after <n> tries: <reason>`
and the task keeps its verified head. Retrying it publishes that same head again, without a new attempt: `mill task retry <id>`, `mill run <goal> --retry-blocked`, or
`r` on the task in the dashboard, which runs the goal and publishes it. Fix the cause first (the
token's scope, the branch protection), because a retry that is refused again blocks again.

**The approval queue.** Approving a verified task whose parent is not published or landed yet
does not fail: mill records the approval and prints
`approved g1/b: queued; publishes when g1/a lands; run `mill sync` after merging it` (exit 0) when
the parent is published but not landed, the default `publish_stacked = false` (see Publish mode). The
text names what the task waits for: `publishes when g1/a lands; run `mill sync` after merging it`, `publishes
when g1/a and g1/c land; run `mill sync` after merging them` (a fan-in task), or `publishes when
`mill sync` moves it onto <base>`. With `publish = "auto"`, `mill run` queues verified tasks the
same way. A verified task that conflicts with the base is approved too, and moved onto it (see
**A publish that conflicts with the base** above). Other refusals (red gate, wrong status, an
already published task that conflicts with the base, which a restack moves) still fail and record
nothing. `mill review` shows a queued task with status `approved` and what it waits for (WAITING
FOR, `waiting` in JSON);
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
already published task, after a red restacked gate, is re-published without a new approval. A failing
CI check (`ci_fix`) is a send-back instead: the task goes back to pending with its approval cleared,
its implementer fixes it, and it is published again once verified (with `publish = "auto"`, the
default) or after you approve it again.

`mill review approve --goal g1` first runs the combined check over the verified branches it would
publish (the same check as `mill keep`, see below). Pairs that clash are held back and not
published: mill names each pair and its failed commands, and the rest are published. `--no-combined`
skips the check and publishes as before.

**CI probe before publishing (`--ci-probe`).** `mill review approve --goal g1 --ci-probe` checks
CI on the goal's tasks merged together before anything is published. It needs `--goal` and a
status hook (`status` set, see [CI status](REFERENCE.md#ci-status)); without one it refuses and publishes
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
described under [Publish hooks](REFERENCE.md#publish-hooks).

With `--goal`, a task that is already published with no new changes is not an error: mill prints
`<id>: already published at <sha8>; skipped`, approves the rest, and exits 0. A published task
with new changes is re-published as usual. Naming an unchanged published task by id still fails.

**A verified task whose tree is unchanged.** When mill publishes an approved task whose tree equals
the commit it is already published at (its last attempt changed nothing), the task is published again
at that commit with no new changes: mill prints `<id>: already published at <sha8> with no new changes;
published again`, and the task's status is `published`, with its CI read as for any published task. The
task does not stay `verified`, so the tasks stacked on it can publish. An unchanged task that is already
`published` is skipped as above.

The recommended loop for a stack: `mill review approve --goal g1` publishes what it can and
queues the rest, then a `mill run` (started with the goal, or left running) publishes each queued child as
soon as you merge its parent on the forge.

**One loop: `mill run`.** `mill run`, with or without a goal, is one loop, not a run followed by a
watch. It starts tasks and keeps the repository's goals in the same process, from its start until
nothing is left to do. Every tick (a merge check, every `merge_check_interval`, one minute by
default) does the following:

- fetches the remote once and lands each published task of every goal whose review reached the base
  branch (`<task>: merged on the forge; landed`), and each goal whose tasks have all landed;
- runs a full keeper pass over every goal of the repository with unlanded verified or published
  work (the same pass as `mill keep`: restacks, resolver, fixers, CI, hook retries, re-publish, the
  approval queue and the combined check), including goals the run was not started for and goals
  approved later;
- runs the work the passes queued: the CI fixers (keeper work) and the gate commands (the re-gates of
  restacked tasks and the combined check's probes), so a slow gate or fixer does not hold up the pass;
  see **Queued keeper work** under `mill keep`;
- starts the pending tasks whose dependencies are done, but only those of the run's goals: with a
  goal argument (`mill run g1`) that goal and the goals joined to it, without one every approved
  goal. A CI send-back that put a task back to pending in a goal the run only watches is retried by
  the run too, as if the goal were its own: it is not left for `mill run <goal>`.

The run's agents (task attempts, resolver and fixers of the keeper pass) share the one
`max_parallel` limit, and gates share `max_parallel_gates`. A keeper pass that finds no free agent
slot leaves the task as it was and lists it as skipped with the reason, for example
`no agent slot free (max_parallel); tried again at the next pass`; the next pass tries again.

The run prints `Watching <goals> until it lands (every <interval>); Ctrl-C to stop.` (or `until
they land` for several goals) once a goal has published work, and `Landed: <goal>` when it lands.
With `watch_after_run` on, a run also stays up while a goal it covers is blocked on the operator. It
prints once `Goal <goal> is blocked; waiting for the operator: run mill run <goal> --retry-blocked to
retry.`, then idles (no agent or gate runs). The waiting run needs no restart and no `--retry-blocked`
for a retry or a grant of its tasks. After `mill task retry <id>` or `mill task grant <id>`, a plain blocked
or failed task is back to pending, and the waiting run picks the task up and runs it. A task held for a
flaky gate, or blocked by a failed publish, keeps its status and is handed to the run as a retry request
(see **What `mill task retry` does**). The printed line names `--retry-blocked`,
but that is one way to wake it. `mill run <goal> --retry-blocked` from another shell also reaches the run
that is waiting, as a retry request, and the retry starts in it. A live run applies the retry requests for its goals for as long as it runs, also
once every task of a goal is verified, so a request is never left unread. When no covered goal waits
for the operator any more, the run goes on or exits as described below.

The run exits when its work is done and no goal of the repository has published or queued work left,
printing `Nothing left to watch: no goal of this repository is published and unlanded.` (a goal whose only
verified tasks wait for review, `publish = "manual"`, does not keep it going). Ctrl-C stops it and prints
``Stopped watching <goals>; <it has|they have> not landed yet. Run `mill run` to watch <it|them> again.``
With `--no-watch`, or with `watch_after_run = false`, the run exits when its own work is done, even
if goals are published and not landed yet. Such a run does no merge checks and no keeper passes:
keep the published goals with `mill keep` (one pass) or with a `mill run` that keeps them.

**`mill keep`, `mill run` and the removed `mill keep --watch`.**

| Command | What it does |
| --- | --- |
| `mill keep` | one keeper pass over verified and published work, then exits; starts no tasks |
| `mill run` | the repository's only scheduler and watcher: starts tasks and runs the keeper pass of every goal with unlanded work on every merge check, in one loop, until nothing is left or Ctrl-C |
| `mill keep --watch` | removed: exits with code 2 and says to use `mill run` |

Use `mill run` to do the work and to keep the goals until they land, also when nothing has to run, for
example while you review and merge published PRs. Only one `mill run` covers a repository: the
dashboard starts or adopts that run (see Auto-watch under the TUI section), and `k` starts `mill run <goal>`.

**Tasks added while the run is going.** A task added to a goal of the run (for example with
`mill goal add-task`) is started when its dependencies are all done; the run prints `Goal <goal>
has new tasks; running them.` (`Goals <goals> have new tasks; running them.` for several) and
runs and publishes them as usual. A goal that ends blocked this way is reported with the usual
`Blocked:` and `Next:` lines, and the command exits non-zero when it ends. An expired login stops
the run with a non-zero exit.

**Running a published goal.** `mill run <goal>` on a goal that is already published (every task
is published, landed, queued or dropped, and at least one is published, landed or queued) runs no
task: it prints the usual `Watching <goal> until it lands (every 1m0s); Ctrl-C to stop.` line (which
lists every published goal of the repository) and keeps the goal until it lands. With `--no-watch`,
or with `watch_after_run = false`, nothing runs: the command fails with
`goal <goal> is already done: all its tasks are verified` and exits with code 1.
`watch_after_run` and `merge_check_interval` are in [CONFIG.md](CONFIG.md#keeper).

<a id="merge-detection-on-its-own-timer"></a>
**Merge detection on its own timer.** A `mill run` that keeps its goals (not `--no-watch` or
`watch_after_run = false`) checks for merges on its own timer from the moment it starts, not only
once the goal is published: every `merge_check_interval` it fetches the remote once and lands each
published task of every goal whose review reached the base branch, printing
`<task>: merged on the forge; landed`. Each check also lands every goal whose tasks have
all landed (or been dropped), printing `<goal>: every task landed; goal landed`, including a goal
an interrupted earlier check left unlanded. A PR you merge while other tasks are still running or in
their gates is landed at once, and its children are published, without
`mill sync`. A check whose landing step fails prints `merge check failed: <reason>; checking again in 1m` and
does not stop the run. Each check also refreshes the [notes PRs](#needs-you-mill-needs) listed in
Needs you, and records its time, which Needs you uses to flag merges not checked for more than
5 minutes. Each `mill keep` pass checks for merges the same way before it retries publish hooks.
The timer is independent of the keeper pass: the pass a check starts runs on a goroutine of its own
and returns at once, so a pass still running never delays the next check or its landing.

**CI polls on their own timer.** `mill run` also polls CI on a timer of its own, every
`merge_check_interval` (one minute): the CI part of the keeper pass (the CI status of each published
head, the `ready` event for green PRs and the queued CI fixers) runs on a goroutine of its own, starting at
once. It shares no lock with the merge checks and keeper passes, so a long combined check or gate wait never
delays it. While the
repository's run hold is `unreachable` (the API or origin cannot be reached) a CI poll round does not run;
the next round tries again.

**The keeper pass of each tick.** After the merges are landed, each tick runs the full keeper pass
over every goal with unlanded verified or published work, while tasks are running and after. A
task the scheduler is working on is skipped (`<task>: busy (<what it does>); left unchanged`)
and looked at again on the next tick. The gates and agents the pass starts stay within `max_parallel_gates`
and `max_parallel`. A pass that fails prints
`keeper pass after merge check failed: <reason>; checking again in <interval>` (the interval is
`merge_check_interval`), and the next tick tries again. A line the previous pass printed is not
printed again.

A failed keeper pass for one goal does not stop the run: it is printed as
``mill run: <goal>: <error>; the watch goes on with the other goals; fix the cause or run `mill run <goal>` ``,
and the other goals are still kept. Apart from Ctrl-C and having nothing left to do,
the run stops early, with a non-zero exit, in these cases:

- it cannot list its goals or their ready tasks:
  ``mill run: watching: <step>: <error>; fix the cause, then run `mill run` to watch again``;
- running newly added tasks fails:
  ``mill run: running the new tasks of <goal|the approved goals> failed: <error>; fix the cause, then run `mill run` ``
  (`mill run <goal>` when the run has a goal argument);
- the login has expired while running newly added tasks;
- a record of the run cannot be written.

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
  [Publish hooks](REFERENCE.md#publish-hooks)). A child is listed `into` its parent's review branch until then.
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
forge and the reviewer about it (the example hooks in `hooks/github`, `hooks/bitbucket` and
`hooks/forgejo`):

- The hook document (`mill/hook@1`) carries `merge_first`: the task's dependencies that are
  published or landed, in plan order (see the table under [Publish hooks](REFERENCE.md#publish-hooks)).
- On GitHub the PR body gets a **Merge first** checklist, one item per dependency
  (`- [ ] Merge #1 (g1/a) first`). An update of an open PR ticks the items whose dependency
  landed and leaves the rest of the body alone.
- On Bitbucket the PR gets one task per dependency that has not landed, `Merge #1 (g1/a) first`.
  An update creates the missing ones and resolves the tasks of dependencies that landed, so the
  merge dialog shows what is still open.
- On Forgejo the PR body starts with `Stacked on #1: merge that first`, naming the open PR of the
  parent review branch.
- Each forge gets a `mill/merge-order` commit status on the PR's head commit: GitHub and Forgejo
  `pending` with the description `waits for #1` while the PR targets a dependency's review branch,
  then `success` once it targets the base branch. Bitbucket shows the same as `INPROGRESS`, then
  `SUCCESSFUL`. The status turns to success when mill runs the update hook after the parent
  lands (`mill sync` or `mill keep`), not when the forge retargets the PR by itself.
- A child whose parent has landed, and that was not re-published onto the base, is **stale**: mill
  sets its `mill/merge-order` status to failure at its head (`stale base: wait for mill to re-publish`)
  until the update hook runs. See the `stale` event in [CI status](REFERENCE.md#ci-status).

A stacked PR is opened as a **draft**: the hook sets the draft flag only when it creates the PR
(`MILL_GITHUB_DRAFT=0`, `MILL_BITBUCKET_DRAFT=0` or `MILL_FORGEJO_DRAFT=0` creates ready-for-review PRs
instead; Forgejo marks a draft with the title prefix `WIP: `). Forges refuse
to merge drafts, so **mill marks a PR ready for review itself** once its dependencies have all landed,
it targets the base branch, it is re-published so that its published head is its current head, and its
CI is green at that head. The keeper pass that sees this sends the status hook the `ready` event, and
the hook marks the PR ready. Each head is marked once; a failed attempt is sent again on the next pass.
You can still mark a PR ready on the forge yourself. See the `ready` event in
[CI status](REFERENCE.md#ci-status).

**`waits for #N`.** A stacked PR that still waits for its parent is shown as waiting, not as a
merge:

- `mill needs` lists it as `g1/b #2 — waiting: parent g1/a (#1) to land` with the PR link under it; a PR that
  targets the base branch is `g1/a #1 — review and merge` (see [Needs you](#needs-you-mill-needs)).
- `mill review waves` puts it in a later round, as `into review/g1/a  waits for #1 (g1/a)`.
- The dashboard's task tree shows `+ waits for g1/a` under the pending task, and the merge order
  (`w`) shows the same waits. A long list wraps onto the next line instead of being cut off.

**What a published branch contains.** `review/g1/a` on the remote is one squashed commit with
the task's whole change, not its attempt history. The message holds a description (title,
spec, acceptance) and trailers: `Mill-Task: g1/a`, `Mill-Goal`, and for a stacked task
`Mill-Base` (the parent's published commit). A child published stacked (with `publish_stacked = true`, or
one already published stacked) is stacked on its parent: the first parent of `review/g1/b` is
`review/g1/a`'s commit, so a forge shows only b's own change. A child published after its parent landed
is based on the base branch instead.
A task whose dependencies have not been published is not pushed (it is queued, see above), and
a fan-in task waits for its other dependencies to land. Approving again force-pushes with a lease.

**Syncing.** After you merge on the forge, `mill sync` fetches and detects what landed, by
`ancestor` (merge commit), `patch` (squash or rebase merge with the same patch) or `trailer`
(the `Mill-Task` trailer survived an edited merge; searched only after the published commit, and
only commits with this repository's `Mill-Repo` line or none count, see
[REFERENCE.md](REFERENCE.md#published-commit-and-landing)). Children of a landed task are restacked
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
still running, and the gates take turns in `max_parallel_gates` slots. As in the task gate, a restack gate that fails
re-runs only its failing tests once (see Triage above): a command that passes on the re-run counts
as flaky and is recorded as `gate-flaky`. The task is then held (see **Blocked by a flaky test**
above) and the restack of the others goes on; a command that fails again is red.
When every task of a goal has landed, the goal becomes `landed`.

**Cleaning on land.** At the end of each sync (so also during `mill keep`), after the children
of newly landed tasks were restacked, sync cleans up the tasks that landed in that pass, as
`clean_on_land` in `.mill/config.toml` says:

| `clean_on_land` | removes |
|---|---|
| `"all"` (default) | worktree, local `mill/*` branch and the remote `review/*` branch |
| `"local"` | worktree and local branch; the remote review branch stays |
| `"off"` | nothing |

A task that landed by `trailer` only is the exception: sync keeps its worktree, local branch and
remote review branch, whatever `clean_on_land` says, because a trailer is weak proof. It reports
the task as not cleaned up with the hint ``remove them with `mill clean <id>` after checking``.
Check that the work is really in the base branch, then run `mill clean <id>` (add `--remote` for
the review branch).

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

**Disk use.** Agent logs pile up under `.mill/runs/`, and `mill doctor` warns once that
directory passes 1 GB. Run `mill gc` (try `--dry-run` first) to remove what is older than
`gc_retention_days` (14 days by default; `--older-than 3d` or `--older-than 36h` overrides it for
one run). It removes the run directories of tasks that landed or were dropped before that, a
goal's directory once all its task directories are gone (listed once, in place of them), the plan logs of goals landed, done or
deleted before that, old `combined/combined-<n>` check directories (the latest always stays) and
stored gate results that passed before that (a later gate on the same tree just runs again). It
keeps the directories of every task that is not landed or dropped, of a task a live claim holds,
of the goal or task a running `mill run` was started for, any plan log it cannot tie to a goal,
and never follows or removes a symlink. It ends with `freed <size>: <n> run directories, <m> gate
results`; a removal that fails is reported with its path and makes gc exit non-zero.

## PR comments: `mill review comments`

Reviewers comment on the pull request of a published task. mill reads those comments through the
status hook's `pr-comments` query (the contract, and the `+1` and `/mill fix` markers, are in
[REFERENCE.md](REFERENCE.md#forge-query-pr-comments)), stores them, and lists the new ones in Needs
you. Nothing is sent to the agent until you choose it. With the Forgejo hook the token needs the
`read:user` scope for this (the hook asks `GET /user` whose `/mill fix` comments count);
`mill doctor` checks it.

1. **See what is new.** A published task with new comments is listed in Needs you as `N new PR
   comments` (or `1 new PR comment`), with its PR. `mill needs` prints that item with the count
   only, so run `mill review comments <task>` to read the comments. The dashboard's `enter` on the
   item opens the same list.
2. **Read them.** `mill review comments <task>` prints one line per comment: `ID`, `STATE`
   (`new`, `confirmed`, `sent` or `ignored`), `AUTHOR`, `WHERE` (`path:line`, the path, or
   `(whole PR)`), `COMMENT` and `URL`. `--json` prints `mill/pr-comments-list@1` with the same fields
   (`comment_id`, `state`, `confirm_origin`, `path`, `line`, `body` and so on).
3. **Send back what should change.** A confirmed comment (a `+1` or a `/mill fix` reply on the
   forge, `confirm_origin` `forge`) is the one to act on. `mill review changes <task> --comments
   <id,id>` sends the named comments back, with every other confirmed comment, as findings for the
   next attempt. Add `-m "text"` or `--file <path>` to send your own findings with them. The task
   goes back to pending, as with any `mill review changes`.
4. **Ignore what needs no change.** `mill review comments <task> --ignore <id,id>` marks the named
   comments ignored. They are not sent and no longer appear in Needs you.

In the dashboard's comment list (the TUI opened from the Needs you item), the keys are:

| Key | Action |
| --- | --- |
| `↑` `↓` | select a comment |
| `space` | tick or untick the selected comment |
| `c` | send the ticked comments back (`mill review changes <task> --comments`) |
| `x` | ignore the ticked comments (`mill review comments <task> --ignore`) |
| `esc` | go back to the dashboard |

Here `c` and `x` mean these comment actions, not the request-changes and reject keys of the task
list. With nothing ticked, `c` and `x` run nothing, and the output panel says to tick comments first.
The list is read again after each action.

A comment that the forge confirmed is stored with the origin `forge`. Sending comments back
records one `send_back` operator action, which `mill stats ops` counts under `BACK`. Its origin is
the one you ran the command from (`cli` or `dashboard`), so your own `review changes --comments`
is counted like any other `review changes`. When no operator origin applies and the forge
confirmed every comment sent, the origin is `forge`; if you confirmed some of them, it is the
origin of the most recent one you confirmed. A `forge` send-back is a `BACK` in the table, and
`mill stats ops --goal <id>` (and `--json`, in `interventions[].origin`) shows it with the origin
`forge`.

## Keeping branches mergeable: `mill keep`

```
mill keep [<goal>] [--combined] [--json]
```

`mill keep` is a one-shot pass: it keeps verified and published branches mergeable while main moves,
then exits. It works during a run and leaves a task that is being worked on alone, naming it as busy.
It does not watch. `mill run` is the repository's only scheduler and watcher: it starts tasks and runs
the keeper passes, the merge checks and the CI polls until its goals land (see **One loop: `mill run`**
below). `mill keep --watch` is removed: it exits with code 2 and says to use `mill run`. One pass does the following:

- **Fetches and syncs** like `mill sync`: detects merged reviews and marks them landed.
  Before a pass runs a fixer, a resolver or a re-publish, it checks whether the task has merged
  meanwhile: the base is fetched at most once a minute, and a merged task is landed instead of
  acted on. So a merge made during a pass is noticed without waiting for the next pass.
- **Rebases lazily.** Only branches that would conflict with their base are rebased; the others
  are left alone. Fan-in tasks are restacked onto their moved dependencies.
  A fan-in task whose dependencies have all landed is kept on the base branch like a task without
  dependencies: it is restacked with the resolver when it conflicts with the base, then gated,
  verified and re-published. A published task that conflicts with the base and has no restack
  planned is printed under `Conflicts with the base branch (no restack planned):` with
  `mill task rebase <id>` (or `mill keep`).
- **Pipelines restacks**, as `mill sync` does. In a goal, a child is restacked while its
  parent's gate is still running; the gates take turns in `max_parallel_gates` slots. A
  restacked tree that already passed the same gate is reused (see gate reuse above).
- **Reuses recorded resolutions (rerere).** Conflicts that were resolved before are replayed.
- **Asks the resolver agent** for the conflicts rerere does not know.
- **Fixes red gates.** When a restacked branch's gate turns red, the fixer agent runs. With
  `restack_gate = "ci"`, published tasks and approved verified tasks that the keeper's own restack
  step moved are checked by CI instead (see Restack gate above).
- **Sends back red CI** (with `ci_fix`). A published task whose published head fails CI is sent back to
  its implementer with the failing checks as findings, unless the failure is on a stale base or its
  tree differs from the one it publishes now (then it is restacked or re-published instead). Each
  failure is sent back once. A CI fix may change files that
  another task of the goal owns when the CI failure needs it. See [Fixing CI failures](REFERENCE.md#ci-status).
- **Re-publishes** published tasks whose branch changed, so `review/*` follows.
- **Publishes the approval queue** last, dependencies first: each approved task is published as
  `mill review approve` would. One still refused only because of a dependency stays queued and
  is listed under Waiting with the reason; any other refusal or error blocks the task with a
  reason naming the publish failure.
- **Runs the combined check** when at least two branches are ready (or with `--combined`): all
  ready branches are merged onto `<remote>/<base_branch>` in a throwaway worktree and the gate
  runs there. A branch is ready when its gate passed at its head, or its gate was deferred to CI and
  CI is green at a published commit that has the head's tree (see **Combined check: which branches
  count** below). A red run is re-run once before it counts (see Combined check below). When it still
  fails, mill reports the culprit and its partner with the failed commands. Neither task is blocked.
- **Reads the base branch's CI** after the pass's landings and merges, and again at each pass while it is
  red (see Base branch CI below).

**Base branch CI.** With a `status` hook, the keeper watches the CI of the remote base branch's head. It
asks the status hook for that head with the `base-status` event (see [the base-status event](REFERENCE.md#the-base-status-event))
and records what it answers: red with the failing checks and their failing tests, green, or pending. Only
the checks that gate a PR count toward the base state: scheduled and manually dispatched workflow runs
(for example the nightly `flaky` workflow) do not make the base red or hold tasks, while a check that the
GitHub hook cannot match to a workflow run still counts. A green head is not read again; red and pending
are read at every pass. The first red read of a head records
a `base-red` event, and a change from red to green records `base-green`. Without a `status` hook nothing is
watched, and no task is held for the base. When the hook cannot answer, mill prints
`base CI of <branch> at <sha> not read: ...` once per head and keeps the stored state.

**Re-running the red base's CI.** Once per red head, the keeper asks the status hook to re-run the failed
jobs of the base branch (the `base-rerun` event, see [the CI status hook](REFERENCE.md#ci-status)). It logs
`base branch <branch> at <sha>: CI failed on <tests>; asked the status hook to re-run it`. The re-run has
finished when a failing check has a URL that the first run did not have. If a test fails in both runs,
mill drafts one fix goal for those tests (or reuses an open one) and records `base-rerun-failed`; the log
line reads `CI failed again on <tests>; drafted goal <goal> to fix it`, followed by `(approved by mill)`
or `` ; approve it with `mill plan approve <goal>` ``. When no test fails in both runs, no goal is drafted and
the line reads `no fix goal drafted: no test is named as failing in both runs (first run: <checks>; re-run:
<checks>)`. After `base-rerun-failed` nothing more happens at that head. The tasks stay held while the
re-run is pending, as described below. A hook that fails records nothing and logs `base branch <branch> at
<sha>: the failed CI was not re-run: <error>; it is tried again in the next pass` once per head; the next
pass asks again. Without a `status` hook nothing is re-run.

**The hold on a red base.** While the base is red, `mill run` does not start a ready pending task that the
failure reaches. For each such task mill asks what its `owns` reach at the red head, with `ci_reach_cmd`
(see [CONFIG.md](CONFIG.md)). The task is held when that reach includes a package named by a failing test.
It is held as well when the reach is unknown, which is the case when there is no `ci_reach_cmd`, when the
command fails, times out or prints nothing, when it prints `./...`, and when a failing check names no test or
package. In that case every failing test of the base counts, so the task waits for the base to turn green.
A docs task, and a task whose `owns` are only `.md` files or files under `docs/`, is never held. Neither is a
task of a flaky-fix goal (a goal with a `flaky_fixes` row, see **Blocked by a flaky test**), whatever its `owns`
reach: those goals are not held for a red base. A task that is already running is not held. The held task shows the wait reason `base branch red: <branch> at <sha> fails
<tests>; starts when it is green` (see [Wait reasons](REFERENCE.md#wait-reasons-wait_reason)). When the base is
green, or no longer red, the reasons are cleared and the tasks start on the next poll. The red base is also a
Needs-you item (see Needs you below).

**Refreshing the base state during a run.** The hold reads the stored base CI state, and a keeper pass
refreshes it only when the pass watches the base. A run that holds tasks for a red base, or that has an
approved goal, therefore refreshes the base CI state at each merge check when no keeper pass did: it fetches
the remote and asks the status hook for the current base head. The hold ends at the first merge check after
the base head is no longer red, whatever goals the run watches, so a run whose tasks are all pending no
longer waits on a base that has turned green. Without a `status` hook nothing is read and nothing is held.
A failed fetch fails the merge check and is printed; retry the run once the remote is reachable.

**Queued keeper work.** Under `mill run`, the keeper does not run the work that can be slow inside the
pass. The CI fixer of a task whose CI failed is recorded as keeper work, queued, and the pass returns. The
gate of a restacked task (`restack_gate = "local"`, or the sync's re-gate) is a gate command, queued with
priority 1, and the combined check's probes are gate commands too (see **Gate commands** below). The
scheduler of `mill run` claims each queued item and command and runs it, so one slow gate or fixer does not
hold up the rest of the pass. A queued gate command gets a free `max_parallel_gates` slot before a task's
first gate (see [REFERENCE.md](REFERENCE.md#gate-commands-gate-slots-and-the-combined-check)). `mill needs` and
the dashboard show that work while it is queued or running (see [Needs you](#needs-you-mill-needs)).

**Gate commands.** A gate is a command of kind `gate` in the command queue, keyed `gate <commit>`. Four
things queue one: the task gate (`mill run` and `mill task run`, priority 0), the re-gate of a restacked task (priority
1, queued by the keeper's pass, including the sync step it runs under `mill run`), the gate a task needs at its head to be published (priority 1,
under `mill run`; it waits for a re-gate of the same head instead of queueing a second one), and a combined-check probe (priority 1, on the merge kept alive by
`refs/mill/combined/<n>`). `mill run` runs the queued gate commands through its scheduler's executor. A
stand-alone `mill task run` starts its own gate executor around its attempt and runs its task's gate
through it; when a scheduler runs, the scheduler's executor does. The task gate's result is still the `task-gate`
event. There is no separate keeper-gate kind: a store that still holds one has its queued or running
keeper-gate commands ended as skipped by the migration, and the next pass queues them again (see
[REFERENCE.md](REFERENCE.md#gate-commands-gate-slots-and-the-combined-check)).

A queued CI fix takes the next free agent slot before any task starts (see **CI fixes go first** under
Scheduling). A claimed CI fix that has no slot yet is shown as waiting, not as running: `mill needs` lists it
as `waiting: CI fixer for <task>`, with the reason in parentheses, and the dashboard shows
`keeper work: ci-fix <task>, waiting for an agent slot: ...` with the time it has waited. Its start is recorded
only when the worker begins it. The fields are listed in [REFERENCE.md](REFERENCE.md#keeper-work-kinds).

**Re-running failed CI.** Before mill sends a red published head back to its implementer, the keeper
triages the failure and may re-run it once instead. The triage is the same in both keeper paths: when
the keeper queues the CI fix (under `mill run`) and when it fixes the CI inside
the pass.

- **Failing tests.** mill names the failing tests from the check logs: the `--- FAIL:` lines of `go test`,
  the `=== FAIL:` lines of gotestsum, and the `running tests:` block of a timeout panic. A failed check
  whose log names no test is sent back as before.
- **Reach.** The change reaches the packages it changed and the packages of the module that import them
  directly. This is what `ci_reach_cmd` prints (`scripts/gate-pkgs.sh` for a Go project, see
  [CONFIG.md](CONFIG.md)). A change to `go.mod` reaches everything (`./...`). A docs-only change, one that
  touches only `.md` files and files under `docs/`, reaches nothing. Without a `ci_reach_cmd` for a code
  change, mill cannot tell what it reaches, so every failing test counts as reachable.
- **Known flaky.** A test is known flaky when the repository's history has it as flaky: a `gate-flaky`
  event, a `ci-flaky` event, or a `flaky_fixes` row of kind test. Subtests count as their top-level test.

A failure is re-run once when no failing test is reachable (reason `unreachable`), or when every reachable
failing test is known flaky (reason `known-flaky`). Any other failure is sent back as before: a check
whose tests cannot be named, a reach that cannot be computed, or a reachable test that is not known flaky.

The re-run is the status hook's `rerun` event (see [CI status](REFERENCE.md#ci-status)): the hook re-runs the
failed jobs of that head. The same re-run is made for a head that an older version's CI fixer found nothing
to change for (`ci-fix-nothing`). Each head is re-run once, and the keeper records a `ci-rerun` event with
the failing tests and the reason. A hook that fails leaves nothing recorded, and the next pass tries again.

What happens after the one re-run:

- **The re-run passes** at that head. The keeper records a `ci-flaky` event with the tests that failed in the
  first run and drafts a flaky-fix goal for them, once per head (see **Blocked by a flaky test** in the gate
  notes). The task is not sent back.
- **The re-run fails again** at that head. The keeper triages the second run's failing tests the same way.
  - When an open goal fixes those tests, the task is held, not blocked: it keeps its approval and its
    published head and PR, and stays held until that fix goal lands. The hold reason reads `CI failed again at
    <sha> on <tests>, which <task>'s change cannot reach: the failure is not caused by this task; held until
    fix goal <goal> lands (mill goal show <goal>)`.
  - Otherwise the task is blocked, with no send-back: `CI failed twice at <sha>: first run: <tests>; re-run:
    <tests>; fix them with mill review changes <task> or re-run CI by hand`.

**CI jobs cancelled before a runner started.** A published head whose CI jobs were cancelled before
any runner picked them up is not a failure of the change. The keeper sees such a cancellation even
while the head's overall CI state stays pending, because a change of a check's cancelled mark is
recorded as a new CI status (see [CI status](REFERENCE.md#ci-status)). The keeper re-runs those jobs itself, up to 3
times per head, and logs `<task>: CI jobs <names> were cancelled before getting a runner at <sha>:
re-running CI`. Each re-run is a status hook `rerun` of the same kind as above, and it never counts as a
CI failure: the CI fixer does not start and the task is not sent back. Once the 3 re-runs of a head are
used up, the keeper logs `CI jobs <names> got no runner at <sha> again after 3 re-runs; not re-running them
again` and does nothing more for that head. A new head starts the count again. It needs a `status` hook
(see [CI status](REFERENCE.md#ci-status)); without one there is no re-run.

**Cancelled CI runs.** A workflow run of the head that was cancelled, for example by a force-push that
starts the workflow twice and cancels one of the two runs, is re-run by the keeper once per published
head, through the status hook's `rerun` event. Until the run has been re-run and its checks have passed,
the PR stays a draft, so a cancelled run never lets a PR be marked ready. The keeper records a `ci-rerun`
event with the reason `cancelled`. A second cancellation at the same head is only logged, and the re-run
is not a flaky re-run.

**Children of a landed parent.** When a parent lands, each child that was published onto the parent's
review branch is moved onto the base branch and pushed in the same keeper pass, so the child does not
wait for `mill sync`. An approved child that is verified but not published yet is moved the same way.
`restack_gate` decides what checks the moved child before the push. With `local` the gate runs first;
when the keeper queues it, the gate and the push are the queued work. With `ci` the child is pushed at
once and the review's CI checks the new head, for a published child and for a verified one alike. A
verified child whose move needed conflict resolution is gated locally first: the resolver agent or a
recorded resolution (rerere) that it replayed. See [CONFIG.md](CONFIG.md#scheduling-and-tasks) for
`restack_gate`.

**Every keeper skip is listed with its reason**, for fan-in tasks too (a fan-in task that waits for
a dependency, or whose dependencies moved, names that as the reason; see below for tasks that
land during a pass).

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
A task that waits to restack (`waiting to restack (parent <p>)`) does not fail `mill sync` or `mill keep`
either: the pass reports it as `waiting to restack: <task> (<reason>)` and exits 0 as for any other wait.
`mill needs` lists it as an informational item, `waiting to restack: parent <p> has not moved onto its new
base yet`; it needs nothing from you, and the next pass after the parent moves restacks it.

A `Republished` line (in the `mill sync` and `mill keep` summaries alike) is `<task>  <ref> at <sha>`.
When the republish hook opened a new pull request, the line ends with `  new pull request <url> (was <old>)`:
`<url>` is the pull request the hook printed and `<old>` the one recorded before. The suffix is
left out when the hook printed no URL or the same URL as before. In `--json` output the same entry
carries `pr_url` (the new pull request) and `prev_pr_url` (the previous one), both omitted when
not set. They appear in `mill sync --json` under `republished[]`, and in `mill keep --json` under
`keeper.republished[]` and `keeper.sync.republished[]`.

**Combined check: which branches count.** A branch is ready when its task is verified or published and the
branch is gated at its head. Gated at its head means its gate ran at that head, or its gate was deferred to
CI (a restack under `restack_gate = "ci"`): the task is `ci-green`, and its published commit has the tree of
the head. A branch that is not gated at its head is left out of the check without a line of its own, and it
counts again once its gate passes at its head or CI is green on a published commit with that tree.

**Combined check: branches left out.** A ready branch whose parent task has landed, but which is not yet
moved onto the base tip, is left out of the combined check instead of being merged with its parent's
older commits. The check prints `Combined check: <task> left out: its parent landed; waiting to be
moved onto <base>.` for it, and the branch is checked once the keeper has moved it. A branch whose
parents have not landed stays in the check.

**Combined check: other goals.** A ready branch that changes the same paths as a branch of another open goal
(the overlap is a shared changed path) is combined-checked with that branch, too. `mill review approve --goal`
runs the check over the goal's verified tasks and those overlapping branches before it publishes any task, so a
red pair is held back before any of it is published. The other goal's branches join the check but approve never
publishes them. The combined check records its `heads`, the head of each checked task, in its
`combined-checked` event. A task that is green but overlaps another goal's branch does not get its `ready`
mark until a green combined check covers it at its current head. Until then the keeper pass skips it with the
reason `waits for a combined check with <tasks> (both change <path>)`.

**Combined check: deferred.** A combined check does not start while the repository's run hold is
`unreachable` (the API or origin cannot be reached), and not on the first check after the machine slept (a
dark wake: the Mac woke only for a moment and may sleep again mid-check). It prints `combined check deferred:
<reason>` once for each hold, with `unreachable: <what>` or `the machine slept since the last check (dark
wake); the next check runs once it stays awake`, and the next pass checks again once the hold has cleared.
The CI polls are not held by a deferred check (see **CI polls on their own timer** above).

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
The check also watches for merges while a probe's gate runs, every merge check interval (1 minute),
and cancels the running gate when a ready branch merged.

**Combined check: the stopped probe.** When the check stops because a ready branch merged or moved (changed
during a probe), it stops its probe: a queued probe is cancelled, and a running probe's gate is stopped. No
second probe starts beside it, so the next pass rechecks the branches that are still ready.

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
- `--watch`: removed. `mill keep --watch` exits with code 2 and prints that `mill run` keeps the
  repository's goals (and that `mill run <goal>` keeps one goal until it lands). Nothing is started.
- `--interval`: removed with `--watch`. The pace of `mill run`'s merge checks and CI polls is
  `merge_check_interval` (see [CONFIG.md](CONFIG.md#keeper)).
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

Exit codes: 0 ok, 1 error, 2 usage error, 3 check failed, 4 task or goal not verified, 5 database migrated by a newer mill (restart onto the new binary).

## TUI

```
mill tui
mill tui --all     # the same, with the landed and dropped goals in the Goals pane
```

`mill tui` is a terminal UI for the whole workflow: one dashboard that you can watch without
switching screens. It lists the goals of every repository in the shared store. Start it in a
repository: that repository is used for items with no recorded repository, and each action runs in
the repository of the goal or task it acts on. Bare `mill` with no arguments opens the same
dashboard when stdin and stdout are both terminals; otherwise it prints the usage text to stderr
and exits with code 2. It has three panes, and the output panel that shows the result of actions:

- **Goals**: every open goal, newest first, as `id`, status, a progress bar, `done/total`
  tasks, spend and title. Landed and dropped goals are hidden unless you start with `--all`, as
  `mill goal list` hides them. The bar fills with tasks that are landed or verified; dropped tasks
  are not counted. A `!` after the spend means the goal has items in Needs you.
  While the first read has not finished, an empty pane says `loading goals…`; the actions on a goal
  not listed yet say `the dashboard is still loading`. With no open goal, the pane says
  `no goals yet: press n to plan one`, or, when closed goals exist and are hidden,
  ``no open goals: <n> closed goals are hidden; `mill tui --all` shows them; press n to plan one``.
  A planning run in progress is listed at the top of the pane, above the goals or the empty-pane text,
  wherever it was started, as
  `planning: "<goal text>" (pid <pid>, started <age> ago)`. A run that has stopped is not listed; a
  failure to read the planning runs shows as `✗ reading planning runs failed: <error>`.
- **Tasks**: the task tree of the goal selected in Goals (the same tree as
  `mill goal graph`). Each row shows the attempt (`#2`, or `-` before the first attempt), the
  cost and the task's status colour. A running task also shows its current step and how long
  it has run, as `▸ <step> <duration>`. A claimed task shows its claim activity and the time spent
  in that activity (since the claim, before any activity is set), whichever process holds the claim:
  `▸ sync: gate 3m`, or `waiting for load` while a gate waits for the machine load. An approved, verified
  task that waits in the approval queue shows why after its status, as
  `verified · publishes when keeper-pr-comments-poll lands`: the reason up to its first `;` (the
  `mill sync` hint is left out; `mill goal show` prints it in full), with the goal's own task ids
  shortened, cut to the pane width with `…`. A failure to read the reasons shows like other store
  read errors. The combined
  check (see [Keeping branches mergeable](#keeping-branches-mergeable-mill-keep)) has a row of its
  own, in the Tasks pane of each goal whose branches it merges. While it runs, the row shows how
  many branches it merges and the current probe with its elapsed time
  (`combined check  3 branches  probe 2 4m`), or `starting` with the time since the check began,
  before the first probe. When it is done, the row shows `green`, `red:` with the culprit and its
  partner, or `stopped`. Its gate log opens with `g`. The footer counts the tasks by status.
  Above the task tree, the **keeper line** shows the goal's keeper watch (see
  [Keeping branches mergeable](#keeping-branches-mergeable-mill-keep)). It covers whichever process
  keeps the goal: a live `mill run` (which keeps every goal of its repository), the one scheduler and
  watcher of the repository. Its forms:
  - `keeper: mill run (pid N) is watching; last check 3m ago, next check in 2m` (or `next check due`):
    a `mill run` is live in the repository. This form replaces all the others while it runs, and
    has no times before the first check. A live `mill run` counts as watching even when its watch row
    was stopped (for example while the goal was blocked) or replaced by a new watch: the line does not
    show `no watch running` while the run is alive and its keeper passes go on;
  - `keeper: pass running 40s`: a keeper pass is working now, for how long;
  - `keeper: <what the last pass did> 2m ago, next pass in 4m`: the watch is live; what its last pass
    did, when that pass ended, and when the next one is due (or `next pass due`);
  - `keeper: watching, first pass starting`: the watch is live and no pass has ended yet;
  - `keeper: no watch running; press k to start one`, with `(last pass 3h ago)` when a watch ran
    before;
  - `⚠ keeper: last pass failed: <error>; press k to start a watch` (`press k to restart it` when a
    watch is live): the last pass failed and the watch stopped with it.

  The line is shown when a watch covers the goal or the goal has published tasks. The `⚠` warning
  (drawn in yellow) appears when no `mill run` is live and either the goal has published tasks but no
  watch is running, or the last pass failed. The line is drawn from what the watching process
  records. The dashboard starts the repository's scheduler in two ways: on its own (see Auto-watch below),
  and with `k`, which starts `mill run <goal>` in the background, as `R` does. While a `mill run` is in
  progress in the repository, `k` starts nothing, and the status line says that the run already runs the
  goal. Pressing `k` again interrupts a `mill run <goal>` that this dashboard started (see **Waits and the keeper line** below).
- **Running now**: the queue of mill's commands, every running and queued one, with the reason a
  queued one waits and the waits of each task. Its rows and layout are under
  [Running now](#running-now) below.
- **Needs you**: the items across all goals that wait for you, and nothing else. Each
  row reads `<task> #<PR> — <what>` (the goal id for a goal-level item) and in brackets the
  key that does it; the task's title is in its detail view. The pane says `nothing needs you`
  when it is empty. It scrolls when its items do not fit. See
  [`mill needs`](#needs-you-mill-needs).
- **Output**: the output of the last action (`mill sync`, `mill run` and the others), at the
  bottom of the dashboard.

**Auto-watch.** With `auto_watch = true` in `.mill/config.toml` (the default), the dashboard starts
`mill run` (every goal of the repository) on its own when an unlanded goal of it has a published or
verified task and no `mill run` is live there. The run is detached and runs in the repository root.
Once the run holds the run lock, the dashboard adopts it. A live `mill run` is the repository's one
scheduler, so the dashboard never starts a second one.
Its output goes to `.mill/runs/run-auto-<YYYYMMDD-HHMMSS>.log` (UTC time of the start). The status
line shows `started mill run for <repo> (pid <pid>)`, and the output panel notes
`started mill run in <repo> in the background; log <path>`.

An auto-started run that fails is not started again at once. A failure is a run that exits without
taking the run lock, or that releases it while goals are unlanded, or a start that did not work. The wait
after the 1st failure in a row is 1m, then 2m, 4m and so on, up to 15m. While it waits, the keeper
line reads
`⚠ keeper: the mill run the dashboard started failed: <error>; next start in <wait> (k starts one now)`;
a start that did not work shows `auto start <repo>: <error>; retrying in <wait>` in the status line.
When the wait is over, the next refresh starts a run again. Once such a run is live and holds the run
lock, the failures are cleared.

Set `auto_watch = false` in `.mill/config.toml` to turn auto-watch off. The dashboard then starts no
run: a goal with published tasks and no live run shows `⚠ keeper: no watch running; press k to start
one`, and you start `mill run <goal>` with `k`.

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

Narrower terminals keep the same order and divide the height in fixed shares. The Running now pane is
the exception: it sits beside Tasks, as described under [Running now](#running-now).

### Running now

The Running now pane lists the commands mill is running or has queued, across every goal of the
repository. It is the queue that `mill run` works through, so it shows what mill is doing and why
something waits.

**Placement.** On a wide terminal, Running now sits to the right of Tasks. The width is split by content:
when both panes fit, each gets its natural width (the width of its rows) and the spare columns go to
Tasks. Otherwise each pane gets at least 30 columns and the rest is split in proportion to how wide
the rows are, so a short or empty Running now takes little room. The split is recomputed on each
redraw and moves only in small steps. On a narrow terminal it sits below Tasks instead.

**Rows.** Each row is one command or operation, with its kind, task, holder, elapsed time and, for a
queued row, why it waits. There are four kinds of row, for example:

- a running command, such as a gate: `gate g1/a  running 3m  holder: run (pid 4242)`;
- a queued command: `gate g1/b  queued 40s  waits: gate slot (max_parallel_gates = 2)`;
- a running agent attempt (implement, verify, fix or resolve): `implement g1/c  #2  running 5m`;
- an operation started from the command line, such as `mill task rebase`, with the step it is in:
  `rebase g1/d  step: restack  held 1m`.

A combined-check probe is a gate, and its row names the branches it merges: `combined check g1/a, g2/b  running 2m`.
A probe with no branches shows as `combined check repo`.

The examples show the kind of information each row carries; the pane shows the exact wording.

**Why a queued command waits.** A queued row gives one of these reasons:

- the slot class is full: every slot of the command's class is taken (for example all gate slots, see
  `max_parallel_gates` below);
- the task runs another command: the task already has a command running, and this one waits for it;
- the input is not ready: the command needs something that is not there yet;
- the task is claimed: another mill command holds the task's claim (see `mill watch` below).

**Waits of a task.** Each task that waits gets one line that says what ends the wait, as `until ...`, or,
when only you can end it or go on before it ends, what to do:

- a parent: `g1/b  until g1/a lands`, or `until g1/a is published`;
- a combined check, with the named tasks it merges and the path they share:
  `until a combined check with g1/b passes (both change a.go)`;
- a red base, the base branch's CI is red at its head:
  `until the base branch master is green (at abcdef0 it fails TestX)`;
- a gate slot, the task is waiting for a free one: `until a gate slot is free`;
- its budget, a goal or task budget does not cover its next attempt (see the budget limits in
  [CONFIG.md](CONFIG.md#budget)): `grant budget: mill task grant g1/a`, or for a goal's budget
  `raise [budget.goal] of g1 in .mill/config.toml, then run: mill task retry g1/a`;
- a block that clears by itself: what clears it, such as `clears when g1/x lands` or `clears when the
  API and origin are reachable`. You need to do nothing (see
  [Wait reasons](REFERENCE.md#wait-reasons-wait_reason)), but the line also says how to go on earlier:
  `blocked, clears when g1/x lands; to go on before that: mill task retry g1/a`;
- the operator, with the reason of the block (`the operator: <reason>`): shown only when you must act,
  because nothing else clears the block. The line reads
  `blocked: <reason>; resolve it, then run: mill task retry g1/a`.

While something still runs on a blocked task, its line ends with `something runs on it now: act when that
ends` instead of a command, as the command would be refused.

A green draft that waits for a combined check has that wait recorded too, and its row shows it. Before
this, mill only logged the wait.

**One wait per task.** The line of a waiting task comes from one wait, derived from the task's stored
state. A wait names its kind and its references: a command and its commit, the CI run of a commit, the
merge of a PR, a slot class, a budget, a combined check, a red base, a parent's publish or landing, a
running task, a held run, a block, mill's next pass or the operator. The same wait has another text in
`wait_reason`, in `mill goal show` and on the Tasks rows: where Running now says `until g1/a lands`,
those say ``publishes when g1/a lands; run `mill sync` after merging it``. The kinds and these texts are
listed in [Wait objects](REFERENCE.md#wait-objects-wait). A dead wait reads the same in Running now,
`mill goal show` and the Tasks rows.

**Dead waits.** A wait is dead when nothing will end it any more: the gate it waits for is no longer
queued, or the parent it waits for has landed. Its line then says what it waits for and why that cannot
happen, for example:

- `waits for a re-gate, but no gate is queued`;
- `waits for g202/cli-test-templates to publish, but it landed`.

Mill only shows a dead wait for now: it does not act on the task and writes a `dead-wait` event once for
each task and wait (see [the dead-wait event](REFERENCE.md#event-stream-mill-events)). The row is listed
under Needs you in Running now. Its line names no command, so start with `mill task show <id>`, which gives the task's
state, and then make mill look at the task again:

- after a parent landed, run `mill sync`, which lands merged tasks and restacks the ones stacked on them;
- for a missing gate or other command of a published task, run `mill keep`, one keeper pass;
- for a CI run that never started, check on the forge why CI did not run for the commit and start it
  there, then run `mill sync`;
- for a task that has not been published, start `mill run <goal>` if no run covers its goal;
- for a task that is blocked, run `mill task retry <id>`.

These steps do not clear every dead wait. If the line stays, it points to a fault in mill or in the
task's stored state: report it with the `dead-wait` event (`mill events`).

**Approved and published tasks.** An approved task waiting in the approval queue has a row, with the
reason its approval waits. The CI run, the merge and the landing of the parent of a published PR are
merge items of `mill needs` and the Needs you pane while they are live; they appear in Running now only
when they are dead.

**The re-run of failed tests.** When a gate's failed tests are re-run, the re-run is its own row, right
below the row of its gate. It says how many failing tests it re-runs (or how many commands, when mill
cannot tell the tests) and for how long it has run. For example:

`re-run of 22 failed tests g1/a  running 2m00s`

**Groups.** The rows are listed under four headers, in this order, each with its count:

- **Running**: the commands running now and the agent attempts, oldest first;
- **Queued for a slot**: queued commands whose slot class is full, in start order and numbered; the
  header names each full class, for example `gates 2 of 2 in use`;
- **Blocked, clears by itself**: waits that end without a person;
- **Needs you**: dead waits, and waits that you can act on. Its lines say what to do.

A queued command is in Queued for a slot when its slot class is full; any other queued command (it waits
for another command of its task, for a claim, or for mill's next look) is in the third group. A wait's
group follows from its kind: a parent's publish or landing, a task, a combined check, a red base, a hold,
mill's next pass, a command, a slot and a CI run are in the third group while they are live. A dead wait
is always in Needs you. The other kinds, a merge, a budget, a block and the operator, are in Needs you: a
block that clears by itself is there too, as its line offers a retry before that. A
kind mill does not know is in Needs you, as nothing shows that it ends by itself.

**Enter.** `enter` on a row opens the task, the same detail view as `enter` in Tasks.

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

**PR comments.** `enter` on a "new PR comments" item in Needs you opens the task's comment list
(read with `mill review comments <task> --json`): each comment with its state, location
(`path:line`, the path, or `(whole PR)`), author, id and body. `space` ticks or unticks the selected
comment; `c` sends the ticked comments back (`mill review changes <task> --comments <id,id>`) and `x`
ignores them (`mill review comments <task> --ignore <id,id>`). With nothing ticked, `c` and `x` run
nothing and the output panel says to tick comments first. The list is read again after each action;
`esc` returns to the dashboard.

**Action keys.** Actions act on the selection of the focused pane. The TUI never changes state
itself: each action runs the matching `mill` command as a subprocess, and its output appears in
the output panel, so locking and recovery behave exactly as on the command line.

| Key | Action (pane) |
| --- | --- |
| `A` or `enter` | approve the selected draft plan (Goals); `A` also approves the plan of the goal shown in Tasks or the selected "approve the plan" item in Needs you. As `mill plan approve` does, it starts `mill run` in the background when no run holds the run lock, with its log in `.mill/runs/run-approve-<UTC time>.log`; with a run running, that run picks the goal up |
| `n` | plan a new goal, from a typed description (Goals) |
| `R` | run the selected goal (Goals, or a "run the goal" or stuck item in Needs you) in the background; while a goal-limited run holds the run lock it adds the goal to that run instead (see "Running several goals at once" below): `mill run <goal>` runs detached, in its own session, with its output appended to `.mill/runs/<goal>-run.log` (`tail -f` it, or watch the Tasks pane), and quitting or restarting the TUI never interrupts it |
| `S` | run every goal of the selection's repository (`mill run` without a goal) in the background, with its output appended to `.mill/runs/run.log`; see "Running several goals at once" below |
| `k` | keep the goal mergeable: starts `mill run <goal>` in the background (Goals, Tasks, or a no-watch item in Needs you) with its log in `.mill/runs/<goal>-run.log`, and the notice reads `started mill run <goal>; press k again to interrupt it; log <path>`. `k` again interrupts a `mill run <goal>` that this dashboard started. It starts nothing while a `mill run` that covers the goal is live |
| `a` | approve the selected task for publishing (`mill review approve`): it must be verified or published |
| `c` | request changes: opens `$EDITOR` for the text (`mill review changes`) |
| `x` | reject the task, with a reason (`mill review reject`) |
| `r` | retry the task: a blocked or failed goal task runs `mill task retry <id>` (only that task goes back to pending; a rejected task is refused naming `mill review reopen <id>`), then it starts `mill run <goal>` in the background with its log in `.mill/runs/<goal>-run.log`, the way `R` does. It starts nothing when a run that covers the goal already runs (the notice says that run picks the task up) or when a task-limited run holds the run lock (the notice says what holds it), or when the retry fails. For a flaky-held or publish-blocked task the run it starts (or the one already running) gates and publishes the task. A task without a goal works as before; a sent-back task runs `mill run <goal> --retry-blocked`, and while a scheduler of its goal runs, the status line shows `retry requested: …` and that scheduler retries it |
| `H` | re-run the publish hook of a "PR not opened" item in Needs you (`mill hook run`) |
| `U` | push the task of a "no CI run since the push" item in Needs you again (`mill task republish`), so CI runs on the new commit; it does nothing on other items |
| `o` | open the task's worktree: a herdr pane inside herdr, else a tmux window when the host is tmux, else a shell |
| `l` | show the log of the task's latest attempt |
| `g` | open the gate log of the combined check (Tasks, on its row) |
| `p` | pause: interrupt the latest `mill run --retry-blocked` (`r`) or `mill keep` started from the TUI (not a run started with `R`, which runs in the background) |
| `m` | run `mill sync` (any pane). A refusal, for example a held lock, is printed by `mill sync` in the output panel, not on the status line |

**Which run serves which goals.** The dashboard shows each live `mill run` of the repository on a
`run:` line: `run: pid <pid> serves g159 (started 15:04)` for a run of one goal, `run: pid <pid> serves g159, g160`
when a goal was added to it (a goal requested while the run held the lock, as below), and
`run: pid <pid> serves every goal of <repo>` for a `mill run` without a goal. A run whose
lock is stale carries a suffix, `[stale: <reason>]`. A run started for a single
task (`mill task run`) serves no goals and is not listed as serving any. A lock that cannot be read shows
an error line instead of the run. A goal that a live run serves is `running` (see **Goal status**). `R` on a goal
that a live run already serves is taken up by that run, as described below.

**Running several goals at once.** A repository has one run lock, so one `mill run` at a time, but
a goal-limited run takes more goals. While `mill run g1` holds the lock, `R` on another goal, or
`mill run g2`, adds `g2` to that run: it prints `goal g2 requested: the running mill run g1 (pid
<pid>) takes it up and runs it with its own goals; follow it with mill watch` and exits 0. The
running process takes the goal up; the goals share its `max_parallel`, its gate slots, and its
owns and dependency checks. The run ends when all its goals have ended. There is no need to kill
anything. To run every goal with one scheduler instead, run `mill run` without a goal: it works on
all approved goals of the repository, in dependency order. In the dashboard, `S` starts `mill run`
without a goal in the background in the repository of the selected goal or task (or the only
repository of the listed goals; with goals in several repositories and nothing selected, it asks
you to select one). Its log is `.mill/runs/run.log`. `S` still refuses while a goal-limited run
holds the lock.

A goal still waits in these cases:

- A task-limited run (`mill task run <task>`) holds the lock. `mill run <goal>` is refused (exit
  1) and `R` names the holder; start the goal once that run ends.
- The goal cannot run now (not approved, or nothing to run); the refusal says why and exits 1.
- The running run is finishing. It takes no more goals: `mill run <goal>` exits 1 and `R` says
  `the running mill run g1 (pid <pid>) is finishing and takes no more goals; run mill run <goal>
  (or press R) again once it has exited`. Press `R` again once it has exited.

**A run that exits.** A run the dashboard started (`R`, `S`, or `r` on a task) is waited for by the dashboard
until its process ends, and the dashboard then reports how it ended. A run started from another shell reports nothing here:

- Exit 0 only marks the run's entry in the output panel as finished. The status line and Needs you do not change.
- A non-zero exit, or a failure to wait for the process (`waiting for it failed: <error>`), is reported in three
  places. The status line and the output panel's entry read `mill run g1 exited with code 1: <last non-empty
  line of the log>; log .mill/runs/g1-run.log` (`mill run exited with code ...` and `.mill/runs/run.log` for `S`).
  Needs you gets a dashboard-local `run-exited` item for the goal. Its row is the same line followed by
  `; fix the cause and press R` (`S` for every goal), and its reason is the last log line.
- The item is kept by this dashboard only. It is not in `mill needs`, and it goes when the goal's run is
  started again from the dashboard, or when the dashboard quits.

`R` and `r` read the holder of the run lock before they start a run:

- A run that covers the goal (`mill run <goal>` of that goal, or `mill run` of every goal) already
  runs it. `R` shows `mill run (pid <pid>) already runs <goal>`, and `r` shows
  `retried <task>; the running mill run picks it up`. `S` shows the same line with `every goal`
  when a run of every goal holds the lock.
- A goal-limited run of another goal holds the lock: `R` asks it to take the goal up and shows
  the `goal <goal> requested: ...` line above.
- `mill task run <task>` holds the lock and does not pick the goal up. `R` shows `<command> (pid
  <pid>) holds the run lock and runs only <what>: <goal> starts when it ends`, where `<command>`
  is `mill task run g2/a`, and `r` shows the same after `retried <task>; `. `S` shows
  `<command> (pid <pid>) holds the run lock: wait for it to end, then press S to run every goal`.
- When mill cannot read the holder, the status line says so and nothing starts: `...; nothing was
  started: press R to try again` (or `S`).

**Waits and the keeper line.** A pending task with a `wait_reason` shows `waiting: <reason>` under
its row and in the detail pane. A task being moved shows its move phase as its current step, and the
detail pane prints it as `now: <phase>`.

The Tasks pane has one keeper line per goal, which says who keeps the goal:

- **A live `mill run` keeps every goal of its repository.** Its merge tick runs the keeper passes, so
  the line reads `keeper: mill run (pid N) is watching; last check 3m ago, next check in 2m` for each
  goal of the repository, not `no watch running`. `k` does not start a second keeper: it says that
  the run keeps the goal, for example `mill run (pid N) already runs g1: no second run was started`.
- **Passes.** The line shows `keeper: pass running 40s` while a keeper pass works, and
  `keeper: <what the last pass did> 4m ago, next pass in 10m` between passes.
- **No watch, with published tasks.** The line is a `⚠` warning: `keeper: no watch running (last
  pass 3h ago); press k to start one`.

**Stale binary header.** When `bin/mill` in the repository is newer than the mill that runs the dashboard,
the dashboard shows a header line: ``this dashboard runs an older mill than bin/mill; restart `mill tui` ``.
The dashboard keeps running the old binary until you quit it and start `mill tui` again.

**Stale and dead runs.** A live `mill run` that has marked itself stale (its binary was replaced, or
`.mill/config.toml` has keys this mill does not know) shows a `run-stale` item in Needs you, with the
restart command `kill <pid>, then mill run <goals>`; the dashboard does not restart it. A dead run
shows as a `run-stopped` item for its goal, with its stop time and log tail. A run the dashboard starts
while the lock is dead says so in its notice: `started <run> (pid <pid>); the previous run (pid <pid>)
stopped at <time>` (see "Dead runs" above).

**The hook_env header warning.** A hook run from the dashboard inherits the environment of the shell that
started `mill tui`. When a name in the repository's `hook_env` (see [CONFIG.md](CONFIG.md#hooks-and-ci)) is not
set in that environment, the header shows ``hook_env names <names> (<repo>), which this dashboard's environment
does not set: runs started from this dashboard will fail; restart mill tui from a shell where it is set``. One
line is shown per repository. The environment is fixed when the dashboard starts, so the fix is to export the
names in a shell, start `mill tui` from that shell, and quit the old dashboard. Removing the name from
`hook_env` in `.mill/config.toml` also clears the warning. [`mill doctor`](#setup-and-tasks) reports the same
names (see **The hook_env check** under [Setup and tasks](#setup-and-tasks)).

**Keeper history.** Under the keeper line, the Tasks pane shows a `Keeper` block with the goal's recent
keeper actions: up to eight lines, newest first, each `HH:MM <what the keeper did>`, for example
`restacked 2 onto 1a2b3c4d` or `re-published g1/b`. Actions of the same kind in the same minute make one
line. A failed read shows `✗ reading keeper actions failed: <error>`, and a goal without actions shows no
block. Under the block come one `keeper work: <kind> <task>, <state>` row for each queued or running keeper
work item of the goal's tasks. A claimed item that has not started shows its waiting note in place of the
state, for example `keeper work: ci-fix g1/a, waiting for an agent slot: ... for 3m`, with the time since its
claim; a started item shows `running for <time>`. `mill goal show` lists the same actions as `Recent keeper
actions` (see **Forge waits in `mill goal show`** in [the goal workflow](#goal-workflow-from-plan-to-verified-branches)).

**Red CI in the keeper history.** The keeper records four actions for red CI, and each is one line of the
history above, newest first:

- `CI red at <sha>: <test>` (kind `ci-red`): the latest final CI result for a published head is a failure;
  `<test>` names the failing tests. With more than one task the line says `CI red at <sha> for <tasks>: ...`.
- `CI red on <tests>, not reachable from this change: re-running CI` or `CI red on <tests>, known flaky:
  re-running CI` (kind `ci-rerun`): the keeper asked the status hook to re-run the failed CI once (see
  **Re-running failed CI**). `re-running CI after the fixer found nothing` is the same action for a head an
  older version's CI fixer found nothing to change for.
- `re-testing <task> on the new master (<target>)` (kind `ci-stale-base`): the failure came from a stale
  base, so mill restacked the task onto `<target>` and re-published it to test on the new master (see
  [the CI status contract](REFERENCE.md#ci-status)).
- `CI fix failed for <task>: <reason>` (kind `ci-fix-failed`): the CI fixer of the task failed.

The same actions are in `mill goal show` under `Recent keeper actions`.

After `k` on a goal with no live run, the dashboard starts `mill run <goal>` in the goal's repository,
the way `R` does. The output panel gets no per-pass `keep <goal>: ...` lines: the output of the run is
logged to `.mill/runs/<goal>-run.log`, and the notice names that log. Pressing `k` again interrupts the
run when this dashboard started it.

**Refused actions.** An action the selection does not allow is refused: nothing runs, and the
status line says why and what to do instead. For example, `a` on a running task reads
`approve t1: task is running; wait for it to be verified`, and `r` on a pending task that has
not been sent back reads that it runs with the next run of its goal (`R` in Goals). `s` (skip)
is **not available**: mill has no skip operation, and the help says so. An action key pressed
before the dashboard has read the selected goal shows `the dashboard is still loading; try again in a moment`, because the Needs you pane only lists items of goals shown in Goals.

**Refresh and locks.** The dashboard checks the store every second with one cheap read of the
store's change token. It re-reads the whole store only when that token moved (or a mill process
finished), so an idle dashboard does almost no work; it recomputes Needs when the store changed and
at least every 30 seconds otherwise. Those reads take no run lock and claim no task, so an idle
dashboard holds no locks. A mill command started by an action
takes the locks it needs, as it does on the command line.

## Notifications

The `on_event` hook tells you when a task is blocked, failed, verified or landed, and when
something new needs you. The example `hooks/examples/notify.sh` prints one line per event and
sends it to a Slack-compatible webhook or appends it to a file. It needs `jq`, and `curl` for a
webhook. Copy it into your repository and set:

```toml
on_event = "hooks/examples/notify.sh"
hook_env = ["MILL_NOTIFY_URL"]    # or "MILL_NOTIFY_FILE"; hooks see only the names listed here
```

- `MILL_NOTIFY_URL`: the webhook URL; the line is POSTed as `{"text": line}`.
- `MILL_NOTIFY_FILE`: a file to append the line to, used when `MILL_NOTIFY_URL` is not set.

Export the variable in the shell that runs mill. The lines look like
`mill: blocked g1/a: Add retries (blocked: gate failed)` and
`mill: needs you: Approve plan g1 -> mill plan approve g1`.

Mill delivers events at the end of each state-changing command, after each `mill keep` pass, and after a
keeper pass of `mill run`'s loop, once a minute (while the run's
tasks are working, the events wait until they end). Delivery is at least once, so a script must be idempotent, and
setting `on_event` later does not replay earlier events. To try the hook on a task, run
`mill hook run g1/a --event blocked` (also `failed`, `verified`, `landed`). `mill doctor` runs the
hook with `MILL_HOOK_CHECK=1`. The contract is in
[REFERENCE.md](REFERENCE.md#the-on_event-hook).

`mill doctor` also warns when the program that `check_cmd` starts with is not on the `PATH` mill
runs with, for example a tool that only an interactive shell puts on `PATH`: ``the program check_cmd
runs is not on PATH``. A gate command that cannot run a program for that reason blocks the task
with `the gate environment cannot run <cmd>: <program> is not on PATH (PATH seen by the gate: ...)`
and a retry command. Mill does not re-run the command on the starting point and sends the
implementer no finding. Fix `PATH` (for example in `~/.zshenv`), then run the retry command: the
gate runs again before any new attempt.

## Needs you: `mill needs`

```
mill needs [--all] [--goal g1] [--json]
```

`--all` lists the items of every repository in the shared store, not only the current one. It
changes nothing, like the rest of `mill needs`.

The text output of `mill needs` shows the same rows as the TUI's [Running now](#running-now) pane
and `mill watch`: the running and queued commands with their reasons, and the waits of each task.

`mill needs` lists what waits for you, one line per item, in the form
`<goal> <task> #<PR> — <what>  ->  <command>`: the goal, the task (the goal id for a goal-level item),
its PR number (`no PR yet` without one; a `PR not opened` item has neither), a
short imperative for what to do, the reason in brackets when there is one, and the command that
does it:

```
g3     g3 — merges last checked 12 minutes ago  ->  mill run g3
g3     g3/parse #514 — review and merge  ->  merge #514 on GitHub
       https://github.com/acme/app/pull/514
g3     g3/lex #515 — waiting: parent g3/parse (#514) to land
       https://github.com/acme/app/pull/515
g4     g4/cli no PR yet — stuck: no run is working on it  ->  mill run g4
g4     g4 — 2 tasks wait for a run  ->  mill run g4
       notes PR #520 — merge when ready  ->  merge #520 on GitHub
       https://github.com/acme/app/pull/520
```

With `publish = "auto"` (the default) there is no approve item: a verified task is published at
once or queued. The example shows merge items (the PR to review and merge, in stack order), a goal
whose merges were not checked recently, a running task that no live run works on (`stuck`), a goal
with pending work and no live `mill run`, and an open notes PR. Every item that a scheduler would work
off suggests `mill run <goal>` (never `mill keep --watch`, which is removed): one `mill run` per
repository is the scheduler and the watcher.

**The keeper's step.** When a keeper watch covers a goal, `mill needs` adds one informational `keeper`
line for it, which asks nothing of you. `keeper: <step>, waiting on <what> since <hh:mm>` names the
step the watch is in and what it waits on, for example
`keeper: combined check, waiting on load (109.0 > 16) since 14:05`. After it come one line per queued or running keeper work or gate command of the goal's tasks, such as
`queued: CI fixer for g1/a`. The dashboard's Tasks pane shows the same watch
line with the time the step has run (`keeper: <step>, waiting on <what> for 4m`), and one
`keeper work: <kind> <task>, <state>` row for each queued or running item. `mill needs --json` carries
the same as `keeper_step`, `keeper_waits_on`, `keeper_step_since` and `keeper_work` (see
[REFERENCE.md](REFERENCE.md#versioned-json-documents)).

**Base branch red.** While the base branch's CI is red at its head, `mill needs` lists one item for it, with
no command, because nothing in mill fixes the base: the item names the branch, the short head, each failing
check with its failing tests, and the CI run's link. When tasks are held for the red base, the reason in
brackets lists them (`holds 2 tasks: g1/a, g2/b`). The item has the key `base-red:<head sha>`, so a new red
head is a new item. A `needs_you` on_event is sent for it once per key, with `item.kind` `base-red` (see
[the base-red item](REFERENCE.md#the-base-red-item-of-mill-needs)). The held tasks also show `base branch
red: ...` in `mill goal show` and `until the base branch <branch> is green ...` in `mill watch`. The item goes when the base turns green.

**Where merges happen.** A merge item's command names the forge it merges on, from the host of the
remote's URL (`remote`): `github.com` is GitHub, `bitbucket.org` or any host containing
`bitbucket` is Bitbucket, and any other host (or a remote that is not set) says `on the forge`.
No `mill needs` item points at `mill sync`: `mill run` lands what you merged on its own (see
[merge detection](#merge-detection-on-its-own-timer)).

**CI on merge items.** A merge item carries the CI state of its published head, printed as a label
before the dash: `ci-green` when the task is `ci-green`, `ci-red` when it is `ci-red`, and
`CI running` otherwise (CI has not reported a final result for that head yet, or the record is for an
older head). The JSON item carries the CI state as `ci`: the recorded state (`success`, `failure`,
`pending` or `none`), `pending` for a record of an older head, and `unknown` when no status is
recorded. With a status hook (`status` set), the merge item of a published task is left out only
while no CI status at all has been recorded for it. Once any status is recorded, the task is
listed, also when that status is `pending` or `none`, or is for an older head after a restack or a
re-publish: the item then says `CI running` until CI reports a final result for the current head.
Without a status hook no CI status is ever recorded: every open review branch has `ci` set to
`unknown` and no CI label, and it waits with `waiting: CI running at <sha>` (see below). `CI fixer found nothing to change` is added to the item only
for a task whose CI fixer of an older version left nothing to change.

**When a merge is listed.** A PR is listed as `review and merge` (a merge item with the forge command)
only when mill finds merging it safe: it targets the base branch, every dependency of its task has
landed, CI is green at the published head and the task is `ci-green`, the PR is not a draft, and the
forge reports it mergeable. A PR that fails one of these is not dropped: it stays in the list as an
informational item with no command, whose text is the first rule that fails, checked in this order.
A published task with no CI run since its push, past `ci_start_grace`, is not in this list at all: it is
the `no-ci` item of Needs you, whose command is `mill task republish <task>`.

| waiting text | when |
|---|---|
| `waiting: PR targets <branch>, not <base>` | the PR targets a branch other than the base |
| `waiting: parent <task> (#<N>) to land` | a dependency has not landed; `(#N)` is its PR, when it has one (`waiting: parent <task> to land` without one) |
| `waiting: CI fixer` | the keeper's CI fixer is queued or running for the task |
| `waiting: CI failed at <sha>; the keeper's CI fixer takes it` | the published head failed CI |
| `waiting: CI running at <sha>` | CI has no final success for the published head yet: pending, a result for an older head, or the task is not `ci-green` |
| `waiting: draft state unknown` | the forge did not report whether the PR is a draft |
| `waiting: still a draft` | the PR is a draft |
| `waiting: forge reports conflicting` | the forge reports that the PR conflicts |
| `waiting: forge has not reported mergeable` | the forge has not reported mergeability yet |

**Marked ready.** A PR that mill marked ready for review is not a draft for this rule. When the keeper's
`ready` event succeeded for the PR's published head and the mark was recorded after the PR's latest CI
status record, `waiting: still a draft` does not apply, even while the forge's last report still says draft.
A mark counts only for the head it was recorded for: a new head needs its own mark. The forge decides the
draft flag again on its next report, so the PR is listed as a draft only when the forge reports it as one
later than the mark. See [the draft rule](REFERENCE.md#ci-status) for the contract.

`<sha>` is the first 8 characters of the published head. A safe PR whose branch conflicts with the
base is not a wait: it is listed as `conflicts with <base> in <files>; rebase it` (see below).

The waiting items print like the other items, with the CI label before the dash when there is one and
no command:

```
g3     g3/parse #514 CI running — waiting: CI running at 3f9c2a1e
       https://github.com/acme/app/pull/514
g1     g1/b #2 ci-red — waiting: CI fixer
       https://github.com/acme/app/pull/2
g1     g1/c #3 ci-green — waiting: still a draft
       https://github.com/acme/app/pull/3
```

**CI red texts.** The waiting item of a task whose published head failed CI starts with
`waiting: CI red at <sha>: <test>`: CI failed at `<sha>` (the first 8 characters), and `<test>` names the
failing tests. After a `;` it says what happens next:

- `re-testing on the new master (<target>) at <sha>`: the failure came from a stale base, so mill restacked
  the task onto the new master tip `<target>` and re-published it at `<sha>`; CI runs again there (the
  base branch name is the goal's, `master` here).
- `CI fix running for <test>`: the keeper's CI fixer is working on those tests.
- `CI fix failed: <reason>`: the CI fixer failed, and `<reason>` says why. This one is in the Needs list,
  since you decide what to do with the red head; inspect the task with `mill task show <task>`.
- `the keeper's CI fixer takes it`: nothing runs yet; the next keeper pass starts the fixer.

While the keeper re-runs a red head's failed CI once (see **Re-running failed CI**), the item has no
`waiting:` prefix and reads `CI red on <checks>, not reachable from this change: re-running CI`, or
`CI red on <checks>, known flaky: re-running CI` when the failing tests are known flaky. A re-run that
fails again is no longer shown this way: the task's reason then says what the keeper did (see the hold
and `CI failed twice` reasons above).

**On the dashboard.** The waiting items are not in the Needs list. The Tasks pane shows the text of
the task's waiting item on its row, in place of the merge hint, as ` · waiting: CI running at 3f9c2a1e`.
The text is cut at its first `;` (so the row reads `waiting: CI failed at <sha>`), and the goal's task ids in it are shortened. The merge
key `m` on that task shows the same text instead of starting a merge.

**Publish and the keeper's re-publish.** A publish fetches the remote before it chooses the stack, so
the base it stacks on is the remote's current tip and not the one fetched last. If the fetch fails, the
publish stops with that error and pushes nothing: check the remote and the network, then publish again.
The keeper re-publishes a green PR whose published tree differs from its head: a `ci-green` task whose PR
targets the base, whose dependencies have all landed, whose published commit has another tree than its
head and is not up to date with the base, is published again in the same pass instead of being marked
ready for review, and the next CI result is awaited at the new head. The keeper waits for a re-gate of
the head only while one is queued or running at that head, or while the head is not gated yet and either
the latest ended gate command is a keeper re-gate at it, or, with `restack_gate = "local"`, the head moved
past its last gate. A head that is already gated does not wait for a re-gate that was never queued. A CI failure on a published commit whose tree differs from the one publish would build now
is re-published the same way, not sent back to the implementer.

**Stuck tasks.** A task that is `running` while no live process claims it (the run that worked on
it died or was stopped) is listed as `stuck: no run is working on it`, with `mill run <goal>`,
which recovers the interrupted task.

**Informational items.** Two kinds of item need nothing from you, so they have `info: true` in the
JSON and no command or key: `moving`, a claimed task that mill is moving right now (its text is the
move phase, for example `rebasing onto master`), and `run-covers`, a goal with pending tasks that a
live `mill run` covers (`2 tasks wait; the running mill run (pid 4242) covers this goal`). They are
listed so that a task being moved is not taken for a stuck one; the merge and decide items of that
task are left out while it moves.

**The unreachable hold.** While a run holds because the API or origin cannot be reached (see
**Unreachable API or origin** in the runner notes above), `mill needs` lists one informational
`unreachable` item with no command. Its text says since when they cannot be reached, what failed,
and that no agent starts or publishes until they can. The TUI status bar shows that text in place of
the battery line. The item goes when the hold ends.

**Conflicts with the base.** A merge item whose published branch conflicts with the base branch
says `conflicts with <base> in <files>; rebase it` and names the command that restacks it
(`mill keep`, or `mill task rebase <id>`), instead of `merge on <forge>`.

**Stale merge checks.** Mill records when it last checked the forge for merges in the repository
(each check of `mill run`'s merge timer and of each `mill keep` pass). A goal with open PRs whose
merges were checked more than 5 minutes ago, or never, is listed as
`merges last checked N minutes ago` (or `merges never checked`), with `mill run <goal>`, which
checks again at once and then on its timer.

**Notes PRs.** Open PRs from branches that match `needs_branches` (default `["progress/*"]`, glob
patterns such as `progress/*`) that belong to no task, such as progress notes, are listed after
the goal items as `notes PR #N — merge when ready`, with the PR link under them. Mill reads them
with the status hook's [`pr-list` query](REFERENCE.md#forge-queries-pr-state-and-pr-list): on each merge check
of `mill run`, and in the dashboard when the stored list is older than a minute.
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

A stacked item names the parent it waits for, as `waiting: parent <task> (#<N>) to land`. A parent
whose PR is already merged on the forge still holds the child until mill has landed its task, which
`mill run` does on its own timer (see [merge detection](#merge-detection-on-its-own-timer)). This is checked in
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
| `decide` | a task sent back by `mill review changes`, or a blocked or failed task (the reason is shown) | `mill run <goal>`, with `--retry-blocked` for blocked or failed tasks; `mill review reopen <id>` (no key) for a rejected task | `r` |
| `run-stopped` | a goal with pending work whose last `mill run` was interrupted without releasing its lock (a signal, a crash): `run of <goal> was interrupted at <time UTC> (pid <pid>); N tasks wait for a run`, with the last lines of its log as the reason | `mill run <goal>` | `R` |
| `run-stale` | a live `mill run` that uses an older mill binary or config than the installed one: `the run of <goals> uses an older mill binary (started <time>): restart it`, with the reason (the newer binary or the unknown config keys) | `kill <pid>, then mill run <goals>` | none |
| `stale-merges` | a goal with open PRs whose merges were last checked more than 5 minutes ago, or never: `merges last checked N minutes ago` | `mill run <goal>` | `R` |
| `no-watch` | a goal with published tasks and no live keeper watch covering it: `no keeper watch: merges and CI are not checked`, or `keeper pass failed` with the error, and the minutes since the last pass when there was one; it replaces `stale-merges` for that goal, since no watch checks the merges | `mill run <goal>` | `k` |
| `merge` | an open review branch in a merge round: `review and merge`, or `waits for #M` (its PR link, CI status and the PRs it waits for) | `merge #N on GitHub` (or Bitbucket, or `the forge`); `merge #M on GitHub first` for a PR that waits for #M | none |
| `hook-failed` | a published task whose latest publish hook failed and opened no PR: `PR not opened: <reason>` (the reason is from the failed hook run, see [Publish hooks](REFERENCE.md#publish-hooks)) | `mill hook run <task>` | `H` |
| `no-ci` | a published task whose published commit has had no CI run since its push, past `ci_start_grace` (10 minutes by default): `no CI run since the push at <sha> (<age>)`; see **No CI run since the push** above | `mill task republish <task>` | `U` |
| `out-of-scope` | a verified task, not yet approved, whose verifier found a problem in a file that another task owns: `verifier-out-of-scope: <finding> (owned by <tasks>)`, one item per finding | `mill review show <task>`, then `mill review approve <task>` | `a` |
| `notes-pr` | an open PR from a `needs_branches` branch: `notes PR #N — merge when ready`; listed after every goal's items, with no goal | `merge #N on GitHub` | none |

Items are listed by goal,
newest first; within a goal by kind (`approve-plan`, `decide`, `stuck`, `run-goal`,
`approve-task`, `stale-merges` and `no-watch`, then `merge`, `hook-failed` and `no-ci`), then by merge round and task id;
notes PRs come last. A merge or notes PR item is done on the forge: its command says where. The
dashboard has no key for it, so the `m` shown in a merge item's brackets does nothing.

An `out-of-scope` item shows while the task is `verified` and not approved and at least one task
that owns the finding's file has not landed (or no owner is recorded). It clears when the task is
approved, when every owner of the finding has landed, or when a later verification of the task
records no out-of-scope finding. The task itself goes on to the gate and publish as any verified
task.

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

## Battery

On battery power mill works more gently, and the limits apply live. The two keys are `battery_mode`
and `battery_min_level` (see [CONFIG.md](CONFIG.md#battery)).

- **One at a time.** With `battery_mode = true` (the default) and the machine on battery, at most one
  agent and one gate run at a time. A second agent or gate waits for the first to finish.
- **Held below the floor.** When the charge is known and below `battery_min_level` (default 20), no
  new agent or gate starts. Running ones finish. A `mill run` starts no new task and no next agent
  phase, and a gate that waits shows `waiting: <reason>` in its phase.
- **Live.** Before it starts an agent or a gate, mill reads the power source and the two keys. A
  `mill run` that is already going applies a changed key, or a plug-in, to the next start. It does not
  stop a running agent or gate. Plugging in lifts the limits at the next start.
- **Wait reason.** A pending task that the one-agent limit keeps from starting, while the run is at that
  limit, shows `waiting: on battery, one agent at a time` (or `waiting: on battery, <n> agents at a time`
  when the limit is higher). That replaces the `max_in_flight` text the task would otherwise show. It shows
  in `mill goal show`, the dashboard's Tasks row and the JSON as `wait_reason` (the Running now row reads
  `until a running agent ends (on battery, 1 at a time)`), and goes when the task starts or
  the limit lifts (see [Wait reasons](REFERENCE.md#wait-reasons-wait_reason)).
- **Unknown state.** mill reads the power source from `pmset` on macOS and from the power supplies in
  `/sys/class/power_supply` on Linux. When it cannot read the state (a `pmset` that fails, or a supply file
  that cannot be read), no battery limit applies and `mill doctor` fails its `power` check, naming the
  file or command, so the gap is visible and not taken for power.

**What you see.** When the battery caps or holds work, `mill needs` lists a `battery` item first. It is
informational and asks nothing of you, and it says what applies and how to lift it:

- on battery above the floor: `on battery at 64%: one agent and one gate at a time`, or
  `on battery: one agent and one gate at a time` when the charge is unknown. It is lifted by plugging
  in, or by `battery_mode = false`;
- below the floor: `battery at 12% is below battery_min_level 20: no agent or gate starts`. It is lifted
  by plugging in, by `battery_mode = false`, or by a lower `battery_min_level`.

On power, with `battery_mode = false`, or with an unknown state, there is no battery item. The
[TUI](#tui) shows the same text on its status line, the line above the help footer, when that line has
no error or notice to show.

## Hosts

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
or planner call began, with the same SIGTERM, then SIGKILL after about 2s. Mill kills only the processes
of those groups that carry the attempt's marker, or whose parent chain reaches a marked process or the
attempt's worker process; a process with a readable environment and no marker is never killed (its group
id may have been recycled by an unrelated process).

For an attempt, processes found this way are reported in the same line and `leftover_killed` event as
marker finds, and the event's `found` field says `marker` or `parent` (see
[REFERENCE.md](REFERENCE.md#event-stream-mill-events)). The attempt's sampled groups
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

## Keep mill run running

`mill run` stops when you log out, when the machine reboots, or when it crashes, and then nothing
starts the unfinished work again until you run it. On Linux a systemd user unit restarts it. Write the
unit to `~/.config/systemd/user/mill-run.service`, with the absolute path of your `mill` binary (systemd
does not read your shell's `PATH`) and the repository's directory:

```ini
[Unit]
Description=mill run for my repository

[Service]
ExecStart=/home/you/.local/bin/mill run
WorkingDirectory=/home/you/src/myrepo
Restart=on-failure
RestartSec=30

[Install]
WantedBy=default.target
```

`Restart=on-failure` restarts the run after a crash or a failure exit, `RestartSec=30` waits 30 seconds
first, and `WantedBy=default.target` starts it with your user session. Then load and start it:

```sh
systemctl --user daemon-reload
systemctl --user enable --now mill-run.service
loginctl enable-linger $USER
```

`daemon-reload` reads the new unit. `enable --now` starts the unit at each login and starts it now.
`enable-linger` keeps your user services running while you are logged out; without it the run stops at
logout. The unit runs `mill run` with no goal, so it covers every goal of the repository with unfinished
work. A run that exits with status 0 is not restarted by `Restart=on-failure`.

`mill doctor` has a `supervisor` check. It reads the unit files and the linger state without calling
`systemctl`, and it is OK with `<unit> installed and enabled; linger on`. It warns when no unit in
`~/.config/systemd/user` runs `mill run` (its hint points to this section), when the unit is installed but
not enabled (`run systemctl --user enable --now <unit>`), or when linger is off (`run loginctl enable-linger
<user>`). The check runs on Linux only. On macOS, `restart_at_login = true` in `.mill/config.toml` installs
a launchd agent instead (see [CONFIG.md](CONFIG.md)).

## Git in the operator's repository

- mill's `git fetch --prune` removes the remote-tracking refs of branches deleted on the remote in
  your repository (for example `origin/review/...` after a merge).
- Git hooks do not run in mill's worktrees: mill switches them off for every git command it runs.
  The exception is `pre-push`, which runs on mill's push, so Git LFS uploads its objects as usual.
