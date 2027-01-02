# mill: requirements

*mill is a working name. Still open: language Go, the first target repo, the final name.*

## 1. Purpose

mill is a deterministic harness that turns a goal into a graph of tasks. It runs a coding agent
for each task in isolation, checks the result mechanically and with an independent reviewer
agent, and delivers each task as its own branch for a human to review and merge in their forge.
**Plain code controls the flow. Models only work inside tasks.**

## 2. Principles

- **P1. Deterministic control.** Scheduling, state changes, gates and git operations are code.
  No LLM decides what runs next.
- **P2. Minimal context.** Each agent gets only the inputs it needs. The verifier never sees the
  implementer's transcript.
- **P3. Evidence over claims.** A task passes only on a real gate run and a verifier verdict.
  A check that couldn't run counts as a failure.
- **P4. A human decides.** Verified tasks are published as draft PRs (with `publish = "manual"`,
  only after operator approval). mill never writes to `main`. Changes reach `main` only when a
  human merges the PR in GitHub, Bitbucket or another forge: the merge is the human decision.
- **P5. No forge dependency.** The core uses only plain `git`. Forges are reached only through
  optional hooks.
- **P6. No herdr dependency.** herdr is an optional way to display workers. Plain subprocesses
  are the default.
- **P7. Your checkout stays yours.** All work happens in mill-owned worktrees.
- **P8. Tests cost nothing.** A fake runner and a local bare remote let the full test suite run
  with zero tokens and no network.
- **P9. Small tasks.** mill prefers more, smaller tasks over fewer, bigger ones: a gate run costs
  CPU, a failed attempt of a big task costs model tokens, and tokens are the scarcer resource. The
  planner splits work until each task is one concern.

## 3. Functional requirements

### Planning (PL)

- **PL1.** `mill plan "<goal>"` calls a planner agent with a minimal repo survey: file tree,
  README, build files, check command.
- **PL2.** The planner returns JSON matching `plan.schema.json`
  (example: [examples/plan-todos.json](examples/plan-todos.json)).
  - Goal fields: `goal`, `assumptions[]`, `tasks[]`.
  - Task fields: `id`, `title`, `kind` (`implement` / `docs` / `test`), `spec`, `acceptance[]`,
    `checks[]`, `owns[]` (file globs), `depends_on[]`, `size` (`S` / `M` / `L`).
- **PL3.** Validation in code:
  - the output matches the schema, ids are unique slugs, and all dependencies exist;
  - no cycles;
  - every `implement` task has at least one acceptance item and at least one check;
  - acceptance items are checkable (vague ones are rejected);
  - no task is size `L` (it must be split);
  - at most K tasks per goal (the default is 20; configurable through the validation options);
  - overlapping `owns` between tasks with no dependency path between them is reported as a
    possible missing dependency. The planner adds `depends_on` when one task needs the other's
    change and otherwise leaves the overlap: it does not order the tasks (GR4).
- **PL4.** A failed validation goes back to the planner once, with the errors. A second failure
  goes to the operator.
- **PL4a.** A valid plan that has a task of size `M` and complexity `high`, or a task with more than
  6 acceptance items, goes back to the planner once to be split, with the broad-check and
  parallel-test-package warnings. A revised plan that still has such tasks is accepted, and
  `mill plan show` lists the remaining warnings before approval.
- **PL5.** The operator reviews, edits and approves the plan before anything runs. `checks`
  proposed by the planner are untrusted until approved.
- **PL6.** `size` decides the model and budget, e.g. S → smaller model with a small budget,
  M → stronger model with a larger budget. This mapping is configurable.

### Graph and scheduling (GR)

- **GR1.** The task dependency graph is stored in SQLite.
- **GR2.** A task is *ready* when all of its dependencies are verified
  (default `start_children_on: verified`, alternative `published`).
- **GR3.** Up to N tasks run in parallel (configurable).
- **GR4.** Only `depends_on` orders tasks. Tasks whose `owns` overlap and that have no dependency
  path between them run at the same time, each from its own base. When one lands, the other is
  restacked and its conflicts are resolved (KP6); the combined check tests them together (KP8).
  The goal a task belongs to makes no difference: a goal only groups tasks.
- **GR5.** Task statuses:
  `pending → running(implement|gate|verify) → verified → published → ci-green → mergeable →
  landed`, with side exits `blocked`, `failed` and `dropped`. A published task is `published`
  until CI reports on its head, then `ci-green` (the latest final CI result for its published
  head is a success) or `ci-red` (a failure). A `ci-green` task becomes `mergeable` when the
  keeper marks its PR ready for review (the `marked-ready` event): mill has nothing left to check,
  and the PR waits only for the operator's merge. So `ci-green` means that CI passed and mill
  still holds the PR (a combined check, the merge order, a parent that has not landed). `ci-green`,
  `ci-red` and `mergeable` are published statuses; a task in any of them that is restacked or
  re-published is `published` again, and a task lands from any of them when its PR merges. Only
  the harness changes status.
- **GR6.** Crash recovery: after a restart, interrupted attempts are re-queued, and nothing is
  pushed twice.
- **GR7.** Crash recovery runs under the run lock (one mill run per repository, held with a
  process-owned `fcntl` lock). The run lock stays per repository. Claims and gate slots are
  machine-wide: they live in the shared store (ST1), so every repository's mill processes
  compete for the same slots. Before tasks are re-queued, it kills workers a killed mill left
  running: a recorded worker whose live leader matches its recorded command, and leaderless
  members of its process group only when their working directory is inside the task's worktree.
- **GR8.** Recovery records the usage of abandoned attempts from their raw output files,
  estimating the cost when claude never reported one (BG7).

### Task pipeline (TP)

- **TP1. Prepare:** create a worktree and branch `mill/<goal>/<task>` from the task's base
  (see GT2).
- **TP2. Implement:** run the implementer agent in the worktree. Its output must match a JSON
  schema: `{summary, files_changed, notes}`.
- **TP3. Gate:** run the project `check_cmd` plus the task's `checks` in the worktree.
  A non-zero exit, a command that couldn't run, or no checks at all for an `implement` task all
  count as FAIL. Output is stored per run and never overwritten.
- **TP4. Verify:** a fresh verifier agent with read-only tools gets the spec, acceptance
  criteria, diff and gate output. Output schema:
  `{verdict: pass|fail, findings: [{file, line, issue}]}`. Findings must point at a file and line.
- **TP5. Retry:** a failed gate or verify starts a new implement attempt with the findings
  attached, up to `max_attempts` (e.g. 3). After that the task is `blocked`.
- **TP6.** Each attempt records its tokens, cost, duration, output and log path.
- **TP7. Owns check:** files changed since the task's start that match none of its `owns` globs
  are recorded. `owns_policy`: `warn` (default; the verifier is told and must judge whether the
  spec needed them), `enforce` (one finding per file, the gate is skipped), `off`.
  A change outside `owns` that the gate needs (the checks or `check_cmd` fail without it), and that
  is the file's only problem, passes with a note: an `owns-gate-required` event is recorded, and the
  implementer explains the change in its commit message. A file another unlanded task owns is not
  exempt.
- **TP8. Gate triage:** a failing gate command is re-run once; if it then passes it counts as flaky.
  At the task gate of an ordinary run a command that fails and then passes does not pass the gate:
  the task is blocked without using an attempt, and mill proposes the fix as a draft goal. A command that still fails is run on
  the task's starting point in a temporary worktree (`gate_check_base`): if it fails there too, the
  task is blocked as not caused by it (no further attempts); if it passes there, the finding says
  the task's changes cause it. A block of that kind is retried only after the base is fixed:
  `mill run <goal> --retry-blocked` first syncs the base for the task (lands merged dependencies,
  restacks unlanded ones, moves the task onto the new base tip) and re-runs the failed commands on
  the new starting point, without spending an implementer attempt. If they still fail, the task
  stays blocked and the reason says `fix it on <base>, then mill run <goal> --retry-blocked`.
- **TP9. Editing and rebasing tasks:** `mill task edit <id>` changes a pending, blocked or failed
  task's spec, also after approval (dependencies stay fixed). `mill task rebase <id>` moves a task's
  own commits onto its base's current tip (tasks with at most one dependency; fan-in needs the
  keeper). When the base has moved past the tip the task's unlanded dependencies are on, it reports
  that the base moved and refuses; it does not report "already up to date".
- **TP10. Loops:** a task whose last two failed attempts repeat (same failing tests, or the same
  refused files) or alternate (an owns refusal on a file F and a gate failure whose failing tests
  all live in F's test file) is blocked at once with a `task-loop` event. So is a task whose last
  three failed attempts go A, B, A, where one of A and B is an owns refusal and the other any gate
  failure, even in unrelated tests. For every loop the reason names both fixes:
  `mill task edit <id>` to widen `owns`, or ordering the tasks so the owning sibling runs first.
  The block survives `--retry-blocked`.

### Runners (RN)

- **RN1.** Runner interface: `Run(role, prompt, dir, schema, tools, budget) → Result`.
  `budget` carries the USD and token limits (BG1). The runner reports usage as it goes
  (tokens by kind, and cost), and `Result` includes the final usage.
- **RN2.** A `fake` runner (scripted, zero tokens) for tests. It reports scripted usage, so
  budget limits can be tested.
- **RN3.** A `claude` runner:
  `claude -p --output-format stream-json --json-schema … --max-budget-usd … --settings <role settings>`.
  mill reads usage from the stream as it arrives, which enables the token limit. Confirmed in M1:
  each `assistant` event carries `message.usage` (deduplicated per message id), the final
  `result` event carries the authoritative usage, `total_cost_usd` and `structured_output`, and
  `--json-schema` works with stream-json.
- **RN4.** A `codex` runner, so the verifier can use a different provider than the implementer:
  - `codex exec --json --ephemeral --sandbox <mode> -C <worktree> -m <model>`, with the prompt on
    stdin and `--output-schema` for roles with a schema; mill reads the JSON events for tokens.
  - Sandbox `workspace-write` (default) or `danger-full-access`; `add_dirs` default to the Go build
    and module caches when go is installed, so `go test` works under the sandbox.
  - Models are per role (`runner.codex.models`), slugs listed by `codex debug models`.
  - codex reports tokens but no USD cost: cost comes from `[prices]` when the model has an entry,
    else 0 with a warning, so USD budgets need a price. Token budgets apply.
  - No per-tool permissions: role tool limits and protected paths rely on the sandbox.
  - Rate limits are reported as `rate_limited` when the output names them. An interrupted attempt
    starts fresh; codex runs are not resumed.
  - `mill doctor` checks the codex binary, login (`codex login status`) and the configured models.
- **RN5.** An `opencode` runner, so any provider opencode supports can implement or verify:
  - `opencode run --format json --model <provider/model>`; mill reads the JSON events as they
    arrive for tokens and cost, so the token limit (BG1) works as with claude.
  - opencode has no JSON-schema flag: the prompt carries the schema, mill extracts the final
    answer's JSON and validates it; an invalid answer fails the run with the validation error.
  - No budget flag either: mill enforces the USD and token limits itself from the live usage and
    kills the worker. When the events carry no cost, it is estimated from token prices
    (`[prices]`) and marked as estimated.
  - Role permissions (SE1) become an opencode config (`permission` rules for edit, bash,
    webfetch) written to the attempt's run directory and passed through `OPENCODE_CONFIG`,
    never into the worktree. A run never waits for approval: a request the rules don't allow is
    denied and reported as a warning.
  - The runner is chosen per role (`[runner] kind` plus per-role overrides), and model names and
    tiers are per runner (e.g. `anthropic/claude-sonnet-5-5`, `openai/…`).
  - Provider usage limits are reported as `rate_limited` when the events identify them,
    otherwise as errors. `mill doctor` checks the opencode version (the event format changes
    between versions) and that the configured models exist (`opencode models`).
- **RN6. A `command` runner (M8),** so an agent CLI that mill does not know is a script outside
  the core, as a forge is a hook (P5):
  - **Request.** `[runner.command]` names an executable. For each run mill starts it in the
    task's worktree through the host (HO1) with one `mill/runner-request@1` document on stdin:
    role, prompt, working directory, the JSON schema of the answer, the role's allowed tools and
    protected paths (SE1), model, budget and the attempt's run directory.
  - **Answer.** Stdout is JSON lines: any number of usage records while it works (tokens by kind,
    cost when known) and one final `mill/runner-result@1` record with the status (`ok`, `error`,
    `transient`, `auth`, or `rate_limited` with the reset time when known), the answer and the
    final usage. The status comes only from this record: mill never guesses it from text. A run
    that ends without a valid final record is an error. mill validates the answer against the
    schema, as for opencode (RN5).
  - **Budgets.** mill enforces the USD and token limits itself from the usage records and kills
    the worker (BG1). Cost comes from the records, else from `[prices]`, else it is 0 with a
    warning, as for codex (RN4). Crash recovery reads the usage of an abandoned attempt from the
    stored records (GR8).
  - **Capabilities.** Run with `MILL_RUNNER_CHECK=1` and no stdin, the executable checks its own
    prerequisites (CLI installed, logged in) and prints a `mill/runner-info@1` document: its name,
    and whether it enforces the role's tool list and the protected paths. `mill doctor` runs this
    check. mill refuses to give the verifier or the planner to a command runner that does not
    enforce the tool list, unless the config says the operator accepts it
    (`runner.command.allow_unenforced = true`); the refusal names that key.
  - **Selection and models.** It is chosen per role like any runner (RN5). Model names are per
    role (`runner.command.models`) and passed through unchanged.
  - **Tests.** A script stands in for the executable, so the tests spend no tokens (P8).
  - It is the last built-in runner kind: with it, a new agent CLI needs no change to mill (§4).

### Hosts (HO)

- **HO1.** Host interface: `Start(ProcSpec) → Handle (Wait, Kill)`. Results are always read
  from files, never from the screen.
- **HO2.** An `exec` host (subprocess, the default).
- **HO3.** A `herdr` host: one pane per worker via `herdr pane split` + `herdr pane run`.
  Selected by `--host auto|exec|herdr|tmux`; `auto` picks herdr only when it's installed and
  mill runs inside a herdr pane.
- **HO4.** The system is fully functional without herdr or tmux.
- **HO5.** A `tmux` host, for operators who use plain tmux instead of herdr:
  - one tmux window per worker (gates included), named like herdr tabs
    (`mill <task> a<n> implementer`, `mill <task> a<n> gate <i>`), started detached
    (`tmux new-window -d`) so focus stays where the operator is;
  - inside tmux (`$TMUX` set) the windows open in the current session; outside it mill creates
    or reuses a detached session `mill-<repo>` and prints `tmux attach -t mill-<repo>`;
  - the same wrapper as the herdr host writes the pid, rc and exit files, so results are read
    from files, never from the screen (HO1); Kill stops the process group and closes the window;
    a finished worker's window closes, or stays open for a configurable time when it failed
    (`host.keep_failed`), so the operator can read it;
  - window ids are recorded next to the wrapper files with the pid of the mill process, and
    crash recovery closes the windows of mill processes that are gone, as for herdr tabs;
  - `auto` picks herdr inside a herdr pane, otherwise tmux inside a tmux session, otherwise
    exec; `mill doctor` shows the tmux version and the session it will use; the TUI's `o` opens
    the worktree in a new tmux window;
  - the wrapper and file protocol are shared with the herdr host, not copied; tests use a fake
    tmux like the fake herdr, and one real-tmux test runs only when tmux is installed.

### Test reports and project toolchains (TC)

mill is language-neutral. It has no per-language adapters: a project in any language works as long
as its gate writes structured test reports. Knowledge of a tool (Go, Gradle, pytest) is data: config
keys that a built-in profile can fill in, not built-in behaviour (TC3). Decided by the operator on 2026-12-04.

- **TC1. Test results come only from structured reports.**
  - The reports are `go test -json` event streams (`*.json`) and JUnit XML (`*.xml`).
  - They are read from two places: the directory in `MILL_TEST_REPORT_DIR` (set for every gate
    command) and the `test_reports` globs in `.mill/config.toml`.
  - Gate logs are shown to the operator and the verifier. mill parses no tool's text output, with
    one known exception: when a command wrote no reports, triage and integrate still read
    `go test` `--- FAIL` lines from its gate log to name the failing tests. This Go-specific
    fallback lives in mill's code, not in a profile; it is a known gap in this requirement.
  - Only report files modified since the gate command started count. Older files, left over from
    an earlier run, are ignored.
  - A JUnit test is named `Class.method`, without `()`. The same form is used for `--tests`
    filters and for the names in triage and skipped-test output.
  - A failing command that produces no reports (for example a compile error)
    is a whole-command failure. Triage names it by the failing command and its exit status, not by
    a test. It is never reported as a passing gate.
- **TC2. Build outputs are git-ignored.**
  - Build output directories must be ignored by git. The `ignored_paths` key lists them, and
    `mill doctor` warns when git does not ignore one (the Gradle profile lists `build/` and
    `.gradle/`).
  - The config key `build_outputs` lists the same paths for mill. Git-ignored build outputs are
    ignored by commits, the owns check, gate reuse and the dirty and unchanged-worktree checks.
    A task's build output never makes its branch look changed, and never stops a gate from being
    reused.
- **TC3. Toolchain profiles are data.**
  - **Keys.** Everything tool-specific is a generic key in `.mill/config.toml`: `test_reports`,
    `narrow_check`, `verify_hint`, `broad_checks`, `covering_checks`, `rerun`, `skip_patterns`,
    `gate_env`, `env_allow`, `doctor_cmds`, `ignored_paths` and `spare_processes`. Apart from two known
    exceptions, the keys are the only place a tool is named: the `go test` log fallback in triage
    and integrate (TC1), and the plan warning about owns that overlap only on `_test.go` files,
    which is hard-coded for Go. Without these keys mill gives no tool-specific advice, warnings,
    narrowing or skip detection.
  - **Built-in profiles.** `internal/profile` holds two profiles as embedded TOML files of
    top-level keys: `go.toml` and `gradle.toml`. The Gradle profile sets
    `check_cmd = "./gradlew check"` and `test_reports = ["**/build/test-results/**/TEST-*.xml"]`
    among its keys.
  - **Detection and init.** For a new config, `mill init` picks `go` when the repository has
    `go.mod`, else `gradle` when it has `gradlew` together with `settings.gradle(.kts)` or
    `build.gradle(.kts)`, else none. It writes the profile's keys under a comment naming the profile
    and says which profile it chose. It never rewrites an existing config. The operator reviews the
    keys.
  - **Narrow checks and skips.** Narrow task checks, the planner and verifier guidance, the plan
    warning about a broad check that repeats the gate, the re-run of failed tests and the skipped-test
    check all read the profile's keys. Test names follow TC1.
  - **Environment and daemons.** `env_allow` and `gate_env` carry the tool's environment (for Gradle:
    `JAVA_HOME`, `GRADLE_USER_HOME`, a short daemon idle timeout). `spare_processes` names processes
    a gate may leave running, such as a Gradle daemon; the gate neither kills nor reports them. mill
    never runs a tool's `--stop` command: that would also stop the operator's daemons.
  - **Doctor.** `mill doctor` runs each `doctor_cmds` command; a failing command fails the check and
    names what to fix. It warns about `ignored_paths` that git does not ignore (TC2).
- **TC4. Tests for the contract cost nothing (P8).**
  - Report parsing is tested with recorded JUnit XML and `go test -json` files. Profile keys are
    tested by loading the embedded profiles and by running init in temporary repos. Gate and planner
    behaviour for a tool is tested with fake commands and recorded output. No real toolchain, no
    network and no real agent run in these tests.
  - Each built-in profile loads, and its keys validate against the config schema.
  - An optional end-to-end test runs a tiny project through the gate with a profile's keys. It runs
    only when the tool and its dependencies are available offline. Otherwise it is skipped, and the
    skip message gives the reason.

### Git and branches (GT)

- **GT1.** Only plain git; requires git ≥ 2.40 for `merge-tree --write-tree --merge-base`.
- **GT2.** Branch base rules:
  - no dependencies → `main`;
  - one dependency → the parent's branch;
  - several (fan-in) → the deepest parent's branch, with the other parents merged in.
- **GT3.** Each task branch records `(base, base_sha)`. All rebases use
  `git rebase --onto <new base> <base_sha> <branch>`.
- **GT4.** A published branch is squashed to **one commit** with trailers `Mill-Task:`,
  `Mill-Goal:`, `Mill-Base:`.
- **GT5.** Pushes always use `--force-with-lease=<ref>:<expected sha>`.
- **GT6.** Merge detection after `git fetch`, in order:
  1. `git merge-base --is-ancestor` (merge commit or fast-forward);
  2. `git cherry` (same patch, so a rebase or squash);
  3. `git log --grep "Mill-Task: <id>"` (trailer survived).

### Review and publishing (RV)

- **RV1.** A verified task becomes a **draft**. With `publish = "auto"` (the default) mill
  publishes it at once as a draft PR, and the review happens in that PR. With `publish = "manual"`
  the draft stays a local, unpushed branch until the operator approves it.
- **RV2.** The operator sees the review material: the diff against `base_sha`, the verifier
  report, gate output, spec and acceptance criteria, cost and attempts.
- **RV3.** Operator actions:
  - **approve** → publish; needed only with `publish = "manual"`. With `publish = "auto"` the
    operator reviews the draft PR and merges it on the forge instead;
  - **request changes** → the operator's comments become findings for a new attempt (with
    `--comments`, also the unresolved review comments from the forge, HK6);
  - **reject** → the task is `blocked` and its children are put on hold.
- **RV4.** Publish means squash (GT4), then push to `<remote> review/<task>`.
- **RV5.** Publishing is allowed only if:
  - the gate is green at the current head;
  - the verifier passed;
  - there's no conflict with the base;
  - for a stacked task, the parent is already published. Right before the hook runs, the parent's
    review branch must still exist and be unmerged on the remote: if the parent landed, the task
    is restacked onto the base branch and published from there; if its review was merged without
    landing, the task is blocked, and `mill sync` says what to do (finding 125);
  - for a fan-in task, all parents other than the base parent have landed;
  - for a stacked task on an unlanded parent, the parent's review branch holds every landed
    dependency of the task (otherwise the publish is refused and the parent is restacked first),
    and the tree pushed equals the gated tree outside the parent's own unlanded change (otherwise
    nothing is pushed).

  A stacked PR is created as a draft and mill never changes its draft flag. Marking it ready for
  review is the operator's step, taken once its merge-first items are done (HK4).
- **RV6.** A generated description for each task branch: task, goal, position in the stack,
  acceptance checklist, gate result with sha, verifier summary, cost. It's used in the commit
  body and passed to hooks.
- **RV7. Landing is external.** A human merges the PR in the forge. After a fetch, mill detects
  the merge (GT6), marks the task `landed`, and restacks its children (KP2).

### Keeper (KP)

- **KP0.** The keeper is part of the reconcile pass of the command queue (CQ2): its fetches,
  landings, restacks, gates, fixers, resolvers, combined probes, publishes, CI polls and ready marks
  are commands, run by `mill run` under the same limits as the tasks' commands (CQ3). One
  repository has one scheduler: the `mill run` that holds the repository's run lock. It is the only
  long-running command; `mill keep --watch` is removed. Keeper gate work (the combined check's
  probes and the publish, keeper, sync and rebase gates) takes a freed `max_parallel_gates` slot
  before a task's first gate. `mill keep` runs one such pass without starting tasks.
- **KP1.** A reconcile loop over all open task branches. Desired state: the branch contains its
  base's tip, has no conflicts, and its gate is green.
- **KP2.** After a parent lands: rebase the children onto `main` via `base_sha`, update their
  base, re-run the gate, and push if published.
- **KP3.** After a parent gets a new attempt: restack its descendants top-down and re-run their
  gates. The verifier is not re-run after a clean restack.
- **KP4.** Stacked tasks (tasks with a dependency) are restacked eagerly when their parent's head
  moves, because publishing needs it anyway. Tasks without dependencies are rebased lazily: only
  on a real conflict or before publishing.
- **KP5.** Conflicts are detected with `git merge-tree --write-tree <base> <branch>`, with no
  checkout.
- **KP6.** Conflict handling:
  1. retry with `git rerere`;
  2. if that fails, a **resolver agent** gets only the conflicting hunks, both diffs and both
     task specs, followed by the gate and the verifier;
  3. if that fails, the task gets a fix attempt with the conflict as its finding.

  Every step that moves a branch goes through these steps: restacking, rebasing onto changed
  dependencies before preparing, restacking a fan-in task, and re-publishing. None of them blocks
  on a conflict before the resolver has run.
- **KP7.** A gate that turns red after a restack starts a **fixer agent** with the failure log.
  This counts toward the task's attempt cap.
- **KP7a. CI failures:** a CI failure on a stale base (the base is behind the task's restack target)
  restacks and re-publishes the task and waits for the new CI result, without a send-back. A failure
  whose tested tree differs from the tree the gated head publishes now is re-published, without a
  send-back. Any other failure sends the published task back to its implementer: it goes back to
  pending with its approval cleared, the reason `CI failed at <sha>: <checks>`, and the failing checks
  as findings. Each failure is sent back once. No fixer agent runs in the keeper for CI; the
  implementer's attempts are capped by `max_attempts`, and a task it does not get verified is blocked.
- **KP8. Combined check:** merge `main` plus all ready branches onto a throwaway worktree and
  run the gate. If it's red, bisect to find the conflicting pair and flag both tasks. Building
  each merge is a command, and each probe is a gate command on that merge (CQ6); the check holds
  no task's claim while its probes wait for a slot.
- **KP9.** An optional external CI signal comes only through the `status` hook.

### Command queue (CQ)

- **CQ1. One queue.** Everything mill does to a task or a repository is a command in one queue
  in the shared store (ST1): implement, verify, fix and resolve attempts; gates; fetch, landing,
  restack, publish, re-publish, marking a PR ready, CI polls and re-runs, reading PR comments,
  hook retries, and taking up a goal. A command has a kind, its task (or repository), a key that
  names its input (`gate <tree>`, `restack <task> onto <sha>`), a status (`queued`, `running`,
  `done`, `skipped`, `failed`), its holder process, and its result (an event, with large output
  under `.mill/runs/`, ST3).
- **CQ2. The pass decides; commands do.** The reconcile pass reads the store and enqueues, for
  each task and repository, the commands its state needs, unless a command with the same key is
  queued or running. It runs nothing itself, so it never waits for a command. It runs when a
  command finishes and at least every 5 seconds. A CI poll of a head is enqueued at most every
  `merge_check_interval`, as today.
- **CQ3. Only slots and inputs make a command wait.** A queued command starts as soon as its
  limits allow. Agent commands (implement, verify, fix, resolve) are limited by `max_parallel`,
  gate commands by `max_parallel_gates` (machine-wide, GR7), and the two together by
  `max_in_flight`. Every other command needs no slot. A command never waits for another
  command, except that a task runs one command at a time, in queue order, through its claim. A
  forge call that the forge rate-limits backs off rather than holding anything.
- **CQ4. Work near a merge goes first.** When a slot frees, a queued command of a task that is
  verified or published runs before a command of a task that is not verified yet; otherwise
  queue order.
- **CQ5. Inputs are checked at start.** A command checks its inputs when it starts, not when it
  was queued: a gate whose commit is no longer the task's head, a restack whose target moved, a
  publish of a head that is not the gated head. Such a command finishes as `skipped` with the
  reason, changes no state, and the next pass decides again.
- **CQ6. One gate command.** `gate <commit>` runs `check_cmd` on that commit in a worktree and
  records the result by tree. A task's gate, the gate after a restack and a combined-check
  probe are the same command, and a result is reused for any commit with the same tree while
  `check_cmd` is unchanged. What follows a result (the verifier, a fixer, a re-publish, a
  combined verdict) is the next pass's decision, not the gate's.
- **CQ7. Restart.** Queued commands survive a restart of `mill run`. A running command whose
  holder died goes back to `queued`, and its partial work is discarded as for an interrupted
  attempt (GR6).
- **CQ8. One executor per repository.** The holder of the run lock (`mill run`) runs the
  repository's commands. Other mill commands that act on a task (`mill task retry`,
  `mill review approve`, `mill sync`) enqueue commands, and run them themselves only when no run
  holds the lock.
- **CQ9. The queue shows what mill is doing.** `mill watch`, `mill needs` and the TUI show the
  running and queued commands: kind, task, holder, elapsed time, and for a queued command why it
  waits (its slot class is full, its task runs another command, or its input is not ready).
- **CQ10. A wait is data.** Every task or command that waits records what it waits on as a kind
  and a reference, not as free text: a command (its id), a CI run of a head, a PR merge, a slot
  class, a budget, a combined check with its tasks, a red base head, or the operator. One function
  derives the wait from the store; `mill watch`, `mill needs`, the TUI and the wait reasons all
  print it.
- **CQ11. No dead waits.** The pass decides from the stored state alone; no decision depends on
  something a process remembered between passes ("re-published when the gate ends"). A wait whose
  reference is gone (no such command queued or running, no CI run for that head, a merged PR) is
  a dead wait: the pass decides again and enqueues what the state needs, and the wait is recorded
  as an event. Only a wait on the operator or on a merge lasts until a person acts.
- **CQ12. Every block says what clears it.** A blocked task records one of two reasons:
  - *A condition:* something outside the task that mill can observe, such as a dependency or a
    goal landing, the base branch turning green at a new tip, a sibling task changing or landing,
    CI turning green on a head, the API or the host working again, or the machine waking. The pass
    checks it, and once it holds, mill retries the task without counting an attempt. The TUI and
    `mill needs` show "clears when <condition>" on the task; it is not a "Needs you" item.
  - *A decision:* only the operator can make it, and the block names the action that makes it,
    such as granting a task or goal more budget, adding files to a task's owns, or dropping the
    task. It is a "Needs you" item; one TUI key runs the action, and the same action is a `mill`
    command.

  A block with neither is a bug: the store refuses it, and a test over the code finds none. A
  task that fails for a cause outside its change (a red base, a test in a file another task owns)
  is held on a condition, never on a decision. A merge check or combined check that fails on a
  test sends the fix to the task that owns the test's file, and holds the other task until that
  one changes or lands. Attempts that keep failing for a cause inside the task end, at
  `max_attempts`, in a decision whose actions are another attempt with a note, a spec edit, or a
  drop.
- **CQ13. A red base has one fix goal.** The base is red when a gate or CI fails on the tip of the
  base branch itself, without the task's change. Mill then drafts one goal that fixes it, or
  reuses the open one, and starts it without waiting for the operator, since it only repairs the
  base. Every task whose gate fails the same way on that tip is held on the condition "goal gN
  lands" (CQ12). When the fix lands, the held tasks are restacked and retried without counting an
  attempt. A pass in a different tree, such as a combined check's merge, is not a pass on the same
  code, so such a failure is never taken for a flaky test.

### Core and effects (CO)

- **CO1. A pure core.** mill's decisions live in `internal/core/...`: given plain data (the
  state of goals, tasks, attempts, branches, PRs, CI, commands and the clock's current time),
  a core function returns values (the next state, the commands to run, a verdict, a message). A
  core function reads no file, starts no process, opens no database or network connection, reads
  no clock or environment, and starts no goroutine.
- **CO2. Effects at the edge.** Everything that touches the outside world lives in
  `internal/shell/...`: the store, git, the forge and its hooks, agents and other processes,
  the clock, the file system, configuration, the CLI and the TUI. Shell code turns what happened
  into events, asks the core what follows, and carries out the commands the core returns. It
  makes no decisions of its own.
- **CO3. The boundary is enforced.** `make check` fails when a package under `internal/core`
  imports, directly or through another package, anything outside the core and an allowlist of
  pure standard library packages, or calls an effectful function of an allowed package
  (`time.Now`, `time.Sleep`, `os.Getenv`, printing). The check runs in every gate and in CI, so
  no change can add an effect to the core.
- **CO4. Domain models are state machines.** Goal, task, attempt, review (PR), command and
  combined check each have an enumerated set of states and one pure transition function
  `(state, event) -> (state, commands, error)`. A transition the machine does not allow is an
  error, never a silent change.
- **CO5. The stored state is checked.** `mill doctor` checks every stored record against its
  machine and the invariants between machines (a published task has a PR; a landed task's
  commit is in its base; a running command has a live holder) and names each violation.
- **CO6. Every wait has a way out.** A test enumerates every non-terminal state of every machine
  and fails unless each has a transition that needs no person, except waiting for a merge and
  the states that name the operator as their reason.
- **CO7. Fixed values are types.** Every closed set of values (task, goal, command and review
  states, phases, wait kinds, command kinds, event kinds, block-clear kinds, CI results) is a
  named type with one constant per value, never a bare `string` field or an untyped constant.
  The store and the JSON decoders reject a value outside the set when they read it, and name the
  value and the set. The text shown to a person comes from a method of the type, so a label can
  change without changing stored data. `make check` fails on a `switch` over such a type that
  misses a value without a `default`, and on an untyped string constant group in a package
  under `internal/store`, `internal/core` or `internal/shell`.

### Hooks (HK)

- **HK1.** Optional scripts configured in `.mill/config.toml`: `on_publish`, `on_update`,
  `status` (and, from M8, `on_event` and `comments`: HK5, HK6). `on_publish` is the natural
  place to open a draft PR in the forge.
  - `on_publish` runs after a task's first publish.
  - `on_update` runs after every later push of a published task (restack, fixer, requested
    changes) and when its base changes, e.g. its parent landed and it now targets `main`.
  - Within one pass, hooks run parent first, so a child's hook can find its parent's PR.
- **HK2.** Hooks receive JSON on stdin (a versioned schema, like the `--json` outputs):
  - `event` (`publish` / `update`), goal and task ids, title, description;
  - the review branch, its base branch (the parent's review branch for a stacked task, otherwise
    `main`), the previous base on `update`, head sha, remote name and URL;
  - the parent task and its review branch, and the task's position in its stack;
  - `merge_first`: the task's published or landed dependencies, in plan order, each with its task
    id, review branch, PR URL and number, and whether it has landed (the merge-first items, HK4);
  - the verifier report, the gate result with its sha, cost, and the skipped tests the task
    added.
- **HK3.** A missing hook is skipped. A failing hook is reported but never changes task state.
  - Hooks must be idempotent: mill may run the same event again (after a crash, or when the
    operator re-runs it), and a second run must update what the first created, never duplicate
    it.
  - mill records each hook run (event, exit code, output tail) as an event, shown in
    `mill task show`, so a failed hook is visible and can be re-run.
  - `mill doctor` runs each configured hook with `MILL_HOOK_CHECK=1` and no stdin; the script
    checks its own prerequisites (CLI installed, logged in, repository reachable) and exits 0.
    The core never knows which forge it is.
- **HK4.** Example GitHub and Bitbucket hooks ship *outside* the core, as POSIX `sh` scripts
  that use only `git`, `curl` and `jq` and the forges' REST APIs (no forge CLI). Both handle
  stacks:
  - One PR per review branch. The script first looks for an open PR from the branch: if there is
    one it updates its base, title and body; otherwise it creates a draft PR.
  - The base is the parent's review branch for a stacked task, so each PR shows only its own
    commits. On `update` with a new base (the parent landed) the PR is retargeted to it.
  - The body carries the description and, for a stacked task, "Stacked on #N: merge that
    first", with the parent PR found by its branch.
  - All PRs of a stack exist before any of them can be merged: mill publishes a stack's tasks in
    one pass (HK1). A fan-in task publishes only after its other dependencies land, so its base
    is the one parent left or `main`.
  - Merge-first items: a PR whose task has unlanded dependencies (`merge_first`, HK2) says what
    must merge first. On GitHub the body has a "Merge first" checklist, `- [ ] Merge #N (<task>)
    first`, which an update ticks once that dependency landed. On Bitbucket each such dependency is
    a PR task, `Merge #N (<task>) first`, created on publish and resolved on update once it landed.
    Both forges get a `mill/merge-order` commit status on the head: pending ("waits for #N") while
    the PR targets a dependency's review branch, success once it targets the base branch.
  - Drafts: a PR is created as a draft. The keeper marks it ready for review once CI is green
    and nothing holds it (no unlanded parent, no combined check it waits for), and the task
    becomes `mergeable` (GR5).
  - One loop: `mill run` is one loop. Each tick (`merge_check_interval`) lands merged PRs and
    runs a keeper pass over every goal with unlanded verified or published work, while it starts
    tasks only for the run's goals. It exits when its work is done and no goal is published and
    unlanded (`watch_after_run = false` or `--no-watch`: when its own work is done, without merge checks or keeper passes). So a merge is
    noticed and the queued PRs publish without another command (RV7, KP2).
  - The README recommends the forge setting that deletes a branch when its PR merges (GitHub:
    "Automatically delete head branches"; Bitbucket: "Delete source branch after merging"), so
    the forge retargets open child PRs to `main`, and warns that a PR cannot be opened against
    a parent branch that is already gone.
  - The owner/workspace and repository come from the remote URL in the hook's JSON (HK2), in
    both the SSH and the HTTPS form.
  - GitHub REST: find the open PR with `GET /repos/{owner}/{repo}/pulls?head={owner}:{branch}`,
    create it with `POST /repos/{owner}/{repo}/pulls` (`draft: true`), update or retarget it
    with `PATCH /repos/{owner}/{repo}/pulls/{n}`. `status` reads the head sha's combined status
    and check runs.
  - Bitbucket Cloud REST 2.0: find it with
    `GET /2.0/repositories/{ws}/{repo}/pullrequests?q=source.branch.name="{branch}" AND state="OPEN"`,
    create it with `POST …/pullrequests` (draft when the workspace supports it), update or
    retarget it with `PUT …/pullrequests/{id}`. `status` reads the head sha's build statuses
    (Bitbucket Pipelines and others).
  - Credentials come from the environment, never from `.mill/config.toml`: a GitHub
    fine-grained token limited to the repository (pull requests read/write, commit statuses and
    checks read), or a Bitbucket API or repository access token. Hooks get the same
    allowlisted environment as workers (SE3) plus `hook_env` from the config, which names the
    token variables. A missing token fails the hook (and the doctor check) with what to set.
  - The API base URL can be overridden (`MILL_GITHUB_API`, `MILL_BITBUCKET_API`), for GitHub
    Enterprise and for tests: the scripts are tested by running them against a fake HTTP server
    in Go tests, so the suite stays offline (P8). The scripts pass `shellcheck` when it is
    installed.
- **HK5. Event hook (M8).** One optional script, `on_event`, for the state changes a person or a
  tool reacts to, so that nothing has to poll `mill needs --json`:
  - **Events.** `blocked`, `failed`, `verified` and `landed` (a task reached that status), and
    `needs_you` (an item of UI6 appeared).
  - **Input.** The HK2 document with `event` set to one of these, plus the task's status and
    reason. For `needs_you` it also carries the item's kind, its text and the command that
    resolves it; the task id is empty for an item that belongs to a goal (a plan to approve).
  - **When.** The command that made the change runs the hook after the change is stored. Each
    status change and each "Needs you" item is reported once; an item that clears and comes back
    is a new item. After a crash mill may repeat an event, so the script must be idempotent (HK3).
  - **Rules.** HK3 applies: a failing hook never changes state, every run is recorded and shown,
    `mill hook run <id> --event <event>` runs it again, and `mill doctor` checks the script with
    `MILL_HOOK_CHECK=1`.
  - **One key.** `on_event` is one key for all these events, not one key per event. `on_publish`
    and `on_update` keep their own keys: the forge scripts depend on their order (HK1) and their
    inputs.
- **HK6. Review comments (M8).** An optional script, `comments`, brings review comments from the
  forge to mill, so a human can review in the forge:
  - **Query.** The script gets the HK2 document with `event: comments` for a published task and
    prints one `mill/comments@1` document: the unresolved review comments, each with a stable id,
    author, text, URL, and file and line when the comment has them.
  - **When.** mill queries it where and as often as it queries `status` (KP9,
    `status_interval`). It stores each comment once, by id. A stored comment that the script no
    longer returns is resolved.
  - **Untrusted input.** Whoever can comment on the PR wrote the text. mill never starts an
    agent because of a comment. New comments are a "Needs you" item (UI6) and part of the review
    material (RV2).
  - **Sending back.** `mill review changes <id> --comments` sends the task back with its
    unresolved comments as findings (RV3), each naming its file, line and author. It can be
    combined with `-m` or `--file`.
  - **Rules.** HK3 applies. The example GitHub and Bitbucket scripts (HK4) implement the event;
    the README names any token permission it adds.
  - **A key of its own.** `comments` is not a new meaning of `status`: a status script that does
    not know the event must never be called with it.

### Budgets (BG)

- **BG1. Per-attempt limit, in USD, tokens, or both.** When both are set, whichever is reached
  first stops the attempt.
  - USD: passed to the runner (`--max-budget-usd` for claude) and also checked by mill.
  - Tokens: enforced by mill from the runner's live usage reports (RN3). When the limit is
    crossed, mill kills the worker process.
  - Which tokens count is configurable: `billable` (input + output + cache writes, the default)
    or `all` (also cache reads, which grow quickly in long agent sessions).
- **BG2. Per-task and per-goal limits, in USD, tokens, or both.** Enforced before an attempt
  starts: it starts only if the remaining task and goal budget, less what the other running
  attempts may still use, covers that attempt's limit.
- **BG3.** A hard cap on attempts per run, including resolver and fixer runs. A run is one
  `mill run`; each `--retry-blocked` and each keeper fix starts a new count. A CI send-back
  (`ci_fix`) runs no agent itself: the implementer attempts it leads to are made when a run takes
  the task up again, and are counted afresh like any such run. The cap is not per task.
- **BG4.** Spend is shown per attempt, task and goal, in both USD and tokens (broken down into
  input, output, cache write, cache read).
- **BG5. Reaching a limit.** The attempt ends as `budget_exceeded` and the task becomes `blocked`
  with the reason. There is no automatic retry, since the next attempt would most likely hit the
  same limit. The operator can raise the limit and retry.
- **BG6.** Limits are set in `.mill/config.toml` as defaults, per `size`, and can be overridden
  per goal or per task:

  ```toml
  [budget]
  count = "billable"            # or "all"

  [budget.attempt]              # defaults; per-size values below override them
  usd = 2.0
  tokens = 400_000

  [budget.size.S]
  attempt = { usd = 1.0, tokens = 200_000 }
  [budget.size.M]
  attempt = { usd = 3.0, tokens = 600_000 }

  [budget.task]
  usd = 8.0
  [budget.goal]
  tokens = 6_000_000
  ```
- **BG7. Cost estimates:** when a run ends without a result from claude (killed, crashed), its cost
  is estimated from tokens with a built-in price table (overridable with `[prices.<model>]` in
  config; cache writes priced at the 1-hour rate) and shown as `~$`.

### State and storage (ST)

- **ST1.** One shared store per user: SQLite in WAL mode at `$XDG_DATA_HOME/mill/mill.db`
  (`~/.local/share/mill/mill.db` when `XDG_DATA_HOME` is unset). `MILL_DB` overrides the path.
  Tables: `goals`, `tasks`, `deps`, `attempts`, `branches`, `events`. Each goal records the
  repository it belongs to. IDs (goals, tasks, attempts) are global across the store, so one
  store serves every repository on the machine.
- **ST2.** `events` is append-only, with an ordering sequence number for each event.
- **ST3.** Large outputs (logs, diffs, agent results) are files under the repository's own
  `.mill/runs/`, referenced from the DB. Run files never go into the shared store's directory.

### Security and permissions (SE)

- **SE1.** Permissions per role, in each runner's own format (a claude settings file, an opencode
  config):
  - the verifier gets no Edit or Write;
  - no role gets `git push` (only mill pushes);
  - no role gets access to `.mill/`.
- **SE2. Branch-push allowlist:** mill pushes only `review/*` branches. Any push to another ref,
  `main` included, is refused in code, not just by convention.
- **SE3.** Workers start with an allowlisted environment and run inside their worktree.
- **SE4.** This is documented as a guardrail against mistakes, not a security sandbox.
  Containers are a later option.

### CLI (CL)

- **CL1.** Commands: `init`, `doctor`, `plan`, `plan show|edit|approve`, `run`, `status`,
  `task show|retry|drop`, `review approve|changes|reject`, `keep`.
- **CL2.** A `--json` flag on read commands, and stable exit codes.
- **CL3. Event stream (M8).** `mill events [--follow] [--since <seq>] [--goal <g>] [--task <id>]`
  prints the event log (ST2) as JSON lines, one `mill/event@1` document per event: sequence
  number, time, kind, goal id, task id and the kind's data. A dashboard or a bot follows mill
  without reading SQLite.
  - **Complete.** Every status change of a goal or a task is an event that names the goal, the
    task and the new status, so a tool can rebuild the status of every task from the stream alone.
  - **Stable.** Event kinds and their data fields are declared in one place and pinned by tests,
    like the other `mill/<cmd>@1` documents. Within a schema version a field is added, never
    renamed or removed.
  - **Resumable.** `--follow` keeps printing new events until interrupted. `--since` continues
    after a sequence number, so a tool that restarts misses nothing.
  - **Read-only.** It takes no lock and no claim, and works while `mill run` and `mill keep` run.

### TUI (UI)

- **UI1.** A TUI (Bubble Tea or Ratatui) that runs in any terminal.
- **UI2.** Views:
  - plan/graph with statuses;
  - review queue (bottom-up);
  - task detail (diff, verifier, gate, spec, attempts, cost);
  - live log tail.
- **UI3.** Keys: `a` approve, `c` request changes (`$EDITOR`), `x` reject, `r` retry, `s` skip,
  `p` pause, `o` open worktree (a new herdr pane if available, otherwise a shell), `l` log.
- **UI4. One-screen dashboard (M7).** All panes on one screen, no tab switching needed to
  operate:
  - **Goals:** every goal, newest first, with status, a progress bar (tasks landed and verified
    out of all), spend, and a mark when it has items in "Needs you";
  - **Tasks:** the selected goal's tasks as a tree (UI5), each with status, attempt, cost, the
    PR number of a task that has a PR (`ci-green #1654`), the current step and its duration for
    a running task, and what a pending, approved verified or `ci-green` task waits on (CQ10),
    such as `waits for a combined check with <tasks>`;
  - **Needs you:** the items of UI6 across all goals. With `publish = "auto"` there are no
    approve items: a published task shows "review and merge PR #N" with its link, and an
    approved goal with pending work and no live run shows "run the goal" [R];
  - **Detail:** the selected task or item (reason, findings, fix command), shown in place of
    the tree or below it, as the terminal size allows.
  The layout adapts to the terminal: three columns when wide, stacked panes when narrow; it
  stays readable at 100×30. Today's views (review, agents, log, task detail) stay reachable from
  the dashboard by key.
- **UI5. Task tree.** A goal's dependency graph drawn as a tree that stays readable with
  fan-in:
  - transitive reduction first: an edge implied by a longer path is not drawn;
  - each task sits under its primary parent, the reduced dependency with the longest chain from
    a root (ties: plan order), so the critical path runs down the spine;
  - a task whose reduced dependencies are all children of one task is drawn as a join below
    those siblings (`└─▶ readme ⇐ joins a, b, c`);
  - any other reduced dependency is listed after the task (`+ waits for X`, red when X is blocked
    or failed), and only while it is not yet verified, published or landed: a verified, published,
    landed or dropped dependency is never listed;
  - roots with no dependents are grouped at the bottom;
  - selecting a task highlights its dependency path and the tasks that wait on it.
  The same renderer serves `mill goal graph` and `mill plan show` (with `--color` / `NO_COLOR`
  support); Mermaid output stays as it is.
- **UI6. "Needs you".** Only items that wait for an operator decision, each with what to do and
  the key or command that does it; informational states (running, queued behind a dependency,
  paused at a usage limit) are not listed:
  - a draft plan to approve;
  - verified tasks to approve for publishing (`review approve`), and tasks sent back that need a
    retry decision;
  - published tasks with an open PR to merge, in stack order ("merge #246 first"), with the CI
    state from the status hook (with a status hook, listed once any CI status has been recorded
    for the task, as `CI running` until CI reports a final result for the current head; without
    one, listed with no CI state);
  - published tasks with new review comments from the forge (HK6), with the command that sends
    them back (`review changes --comments`);
  - blocked or failed tasks, with the reason and the suggested fix (`task edit`,
    `run --retry-blocked`; `task rebase` only when the task's branch must move onto its base);
  - failed hooks to re-run (`mill hook run`).
  An item disappears as soon as its condition clears. The count is shown in the dashboard's
  title so it is visible from a glance.
- **UI7. Colours.** Status colours are consistent across panes and commands: done/landed green,
  running yellow, blocked/failed red, published/in review blue, `ci-green` (published, CI passed,
  mill still holds the PR) green, `ci-red` (published, CI failed) red, `mergeable` (PR ready for
  review, waits for the operator's merge) bold green, pending grey; `ci-green` and `ci-red` keep
  the ◆ mark of published tasks, and `mergeable` has its own ◈ mark. "Needs you" items are
  highlighted. Colour is never the only signal: every status keeps its mark (✔ ● ✖ ◆ ◈ ○). `NO_COLOR` and non-terminal output disable colours.
- **UI8. Actions from the dashboard.** The UI3 keys act on the selected task or "Needs you"
  item (approve, request changes, reject, retry, open worktree, log), so every item can be
  resolved without leaving the screen.

### Testing (TS)

- **TS1.** Unit tests use the fake runner, so they cost no tokens.
- **TS2.** Git scenarios run against a temporary repo plus a `git init --bare` remote, with a
  test script playing the forge:
  - merge commit, rebase and squash merges;
  - conflicts;
  - a semantic conflict that only the combined check catches.
- **TS3.** A crash/restart test that kills mill mid-run.
- **TS4. Tests cover behaviour.** A behaviour is tested in the package that owns the decision,
  as a unit test; a fixed bug gets a test of the corrected behaviour there, not a test named
  after the incident.
- **TS5. Three layers.** Unit tests of decisions (most tests); a few integration tests per
  adapter against the real thing (git, SQLite, a forge script), whose number follows the
  adapters, not the features; end-to-end tests only for happy paths across components.
- **TS6. Hang limit.** A hung test fails in minutes: each wait through `internal/testenv` fails after
  3 minutes or at the test binary's deadline when that is nearer; `MILL_TEST_HANG_LIMIT` overrides
  the 3 minutes (`0` disables it).

## 4. Non-goals for now

- Forge APIs in the core.
- Any push to or merge into `main` by mill.
- Clusters or multiple machines.
- A web UI.
- Signed releases and version pinning.
- Containers.
- Forges other than GitHub and Bitbucket (GitLab, Gitea, ...): forge support lives in hooks
  outside the core, so another forge is a hook script, not a feature of mill.
- Hosts other than `exec`, `herdr` and `tmux` (remote machines, Docker).
- Per-language toolchain adapters (npm, Python, Cargo, ...). Any language works through the
  test-report contract (TC1); a language-specific helper needs the same justification as a new
  config key.
- Built-in runners other than `claude`, `opencode`, `codex` and `command`. Another agent CLI is
  a script behind the `command` runner (RN6), not a feature of mill.
- Rebuilding state from git (formerly GT7): the database is the state, and git trailers only
  prove landing.

A proposal to add a forge, host, toolchain, runner or config key says which existing one it
replaces, or why the list has to grow; a config key ships only when every value it accepts
works, or the unsupported values are rejected at load with an accurate message.

## 5. Open decisions

1. **Language:** Go + Bubble Tea
2. **First test repo.**
3. **Name:** "hivemill" is already taken by another project.
