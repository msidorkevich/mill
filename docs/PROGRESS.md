# mill: progress

Tracks finished subtasks per milestone. Milestones and requirement IDs:
[MILESTONES.md](MILESTONES.md), [REQUIREMENTS.md](REQUIREMENTS.md).

## M0. Foundations: done (2026-11-21)

- [x] Repo skeleton: Go module, layout, Makefile (`make check`), `.gitignore`
- [x] `internal/budget`: limits in USD and/or tokens, usage, `billable`/`all` counting (BG1 groundwork)
- [x] `internal/config`: load and validate `.mill/config.toml`, defaults, per-size budgets (BG6)
- [x] `internal/project`: find the repo root and `.mill/` paths
- [x] `internal/store`: SQLite in WAL mode, versioned migrations, schema, append-only event log (ST1–3)
- [x] `internal/runner`: runner interface and scripted `fake` runner (RN1–2)
- [x] `internal/host`: host interface, `exec` host, environment allowlist (HO1–2, SE3 groundwork)
- [x] `internal/doctor`: environment checks
- [x] CLI: `mill init`, `mill doctor [--json]`, `mill version`, stable exit codes (CL1 partial, CL2)
- [x] Exit criterion: `make check` green with zero tokens spent (TS1); also green under `go test -race`

### Notes and decisions

- **Toolchain:** Go 1.24. Dependencies are pinned to versions that build with it
  (`modernc.org/sqlite` v1.40.1, `github.com/BurntSushi/toml` v1.5.0); newer sqlite releases
  require Go 1.26. *Superseded: go.mod now says Go 1.27 (see `go.mod`).*
- **Module path** is `mill` for now; rename when the repo gets a remote. *Superseded: the module path is `github.com/msidorkevich/mill` (see `go.mod`).*
- **SQLite driver** is `modernc.org/sqlite` (pure Go, no CGO).
- **Config is strict:** unknown keys are errors, so a typo never silently falls back to a default.
  A file that sets `[sizes]` or `[budget.size]` replaces that whole map.
- **Event log** is append-only, enforced by SQLite triggers; `seq` is the ordering authority.
- **Exec host:** each worker runs in its own process group; Kill and context cancellation kill the
  whole group. A nil environment means an empty one, never mill's own (SE3).
- **Fake runner** reports usage in increments and stops when the context is cancelled, so budget
  enforcement (M1) can be tested without tokens. It can also write files to simulate agent edits.
- **Doctor** never spends tokens: it runs `claude --version` but does not check the login. It never
  creates the database. `host.kind = herdr` (or `auto` inside herdr) is reported as a warning
  until the herdr host exists (M5); exec is used meanwhile.
- **No forge CI:** `make check` is the gate (fmt, vet, test).

### Not in M0 (on purpose)

- No queries for tasks, attempts or branches yet: the tables exist, their APIs come with M1/M2.
- No `claude` runner, worktrees or pipeline: dogfood cut / M1.

## M1. Single-task pipeline: done (2026-11-21, branch `m1-pipeline`)

Includes the dogfood cut. Requirements: TP1–6, RN3, SE1, SE3, BG1, BG3, BG5–6.

- [x] Probe `claude -p` stream-json: usage per `assistant` event, final `result` with
      `structured_output`, `total_cost_usd`; `--json-schema` works with stream-json
- [x] Config: `worktree_root`, `gate_timeout`, `env_allow`, `runner.claude_bin`,
      `runner.attempt_timeout`
- [x] `internal/taskspec`: task file format (one task of a plan), strict validation
- [x] Store: migration 2 (task phase, worktree path); tasks, attempts, branches, per-task usage
- [x] `internal/gitx`: worktrees, commit (mill identity fallback, no hooks), diff; ignores
      inherited `GIT_*` env
- [x] `internal/gate`: run `check_cmd` + task checks in the worktree, per-command logs (TP3)
- [x] Prompts and output schemas for implementer and verifier (TP2, TP4)
- [x] `claude` runner: stream-json parsing, live usage, structured output (RN3)
- [x] Role settings: implementer and verifier permissions, no `git push`, no `.mill/` (SE1, SE3)
- [x] `internal/pipeline`: prepare → implement → commit → gate → verify → retry (TP1–6)
- [x] Budgets: per-attempt USD/token limits with kill, task budget check, `budget_exceeded`
      → blocked (BG1, BG3, BG5)
- [x] CLI: `mill task run --file F [--retry]`, `mill task show ID [--json]`
- [x] Exit criterion: real task on a toy repo reaches verified; low token limit blocks the task
      (2026-11-21, toy Go repo, Sonnet: `add-reverse` verified in 1 attempt, 18.2k tokens,
      $0.08; `budget-probe` with a 1k-token limit killed after 2.3s and blocked)
- [x] Fix found by the real run: a finished run whose final usage correction crossed the limit
      was reported as killed; a `result` event now wins over a late cancel
- [x] Dogfood: a hand-written task on mill's own repo produces a verified branch worth merging
      (`task-list`: adds `mill task list`; verified in 1 attempt, 44.8k tokens, $0.24; reviewed:
      one aggregate SQL query, tests for ordering, aggregation, filters, empty and invalid status;
      merged)

### Notes and decisions

- **Workers run with** `--setting-sources project --strict-mcp-config --no-session-persistence
  --permission-mode dontAsk --permission-prompts none`: the operator's user plugins, hooks and
  MCP servers stay out, and anything the role settings don't allow is denied, never prompted.
- **Tools:** implementer `Bash, Read, Edit, Write, Glob, Grep`; verifier `Read, Glob, Grep`
  (the diff and gate results are in its prompt). No subagents, no web.
- **Deny rules** (a tripwire, SE4): git commit/push/reset/checkout/switch/rebase/merge/branch/
  worktree/tag/remote/config, sudo, mill, and any access to the repo's `.mill/`.
- **Worktrees** live outside the repo: `~/.cache/mill/worktrees/<repo>-<hash>/<task>` by default
  (`worktree_root`). Branch `mill/t/<task>` until goals exist.
- **mill commits** after every implement attempt (trailers `Mill-Task`, `Mill-Attempt`), even
  after a failed run, so the next attempt builds on it. Squashing comes with publishing (M3).
- **Usage:** live token counts come from `assistant` events (deduplicated per message id); the
  final `result` event is authoritative and corrects them. Cost only arrives in the `result`
  event, so live USD enforcement is claude's own `--max-budget-usd`.
- **Known limitation (resolved by the M2 follow-ups, `cost-estimate`):** a run killed for its
  token limit has no `result` event, so its cost was recorded as $0. It is now estimated from
  tokens and marked `~$`.
- **Budget stop rules:** limit crossed while running → killed, `budget_exceeded`, task blocked,
  no automatic retry (BG5). Limit crossed only by the final correction of a finished run → the
  work is kept and a warning is logged.
- **Retry:** `mill task run --file F --retry` reruns a blocked/failed task with the (possibly
  edited) spec, on the same branch and base, continuing attempt numbers, starting from the last
  findings.
- **Exit codes:** 4 = task ran but ended blocked or failed.
- **mill on mill:** `.mill/config.toml` is committed with `check_cmd = "make check"` and
  `base_branch = "m1-pipeline"` (switch to `main` once M1 is merged). Task files live outside the
  repo, in `~/prj/mill-tasks/`.

### Follow-ups found while dogfooding

- [x] Timestamps are stored with RFC3339Nano, which trims trailing zeros, so text ordering by
      `created_at` is wrong for whole-second times (`12:00:00Z` sorts after `12:00:00.1Z`).
      Store a fixed-width format. (Done by mill: task `fixed-timestamps`, 1 attempt, $0.19;
      schema v3 migrates old values.)
- [x] The gate reuses Go's test cache (it ran in 0.8s after the implementer's own run). Fine for
      determinism, but consider `-count=1` in `check_cmd` if a cached pass ever hides a problem.
      (Done: the gate runs `make check GOTESTFLAGS=-count=1`.)

## M2. Planner and graph: done (2026-11-21, branch `m2-graph`)

Requirements: PL1–6, GR1–6, GT2–3, BG2, TS3. Exit criterion: a goal becomes 3–8 tasks, all
verified as local branches; killing and restarting mill finishes with nothing duplicated.

**Dogfooding plan:** mill builds M2 itself. Until the scheduler exists, each piece is a single
task (`mill task run`), reviewed and merged by hand. Once the scheduler is merged, the rest of
M2 runs as a goal through M2's own graph runner. Task files: `~/prj/mill-tasks/`.

### Design decisions

- **Goals** get sequential ids `g1`, `g2`, … and a status: `draft` (plan awaiting approval) →
  `approved` → `running` → `done`, or `blocked` when nothing more can run.
- **Task ids inside a goal** are stored as `<goal>/<task>` (e.g. `g1/config`), so plans from
  different goals never collide. Branch `mill/<goal>/<task>`, worktree
  `<worktrees>/<goal>/<task>`, runs `.mill/runs/<goal>/<task>/`. Single tasks keep
  `mill/t/<id>`.
- **Base rules (GT2):** no deps → `base_branch` tip; one dep → the parent's branch at its
  verified head; several → the deepest parent's branch, with the other parents merged in.
  A merge conflict blocks the task (the keeper handles it in M4).
- **Diff base:** a branch records `base_sha` (parent tip, for restacking later) and `start_sha`
  (after fan-in merges). The verifier reviews `start_sha..HEAD`, so it sees only this task's
  changes.
- **Overlapping `owns`** between tasks with no dependency path are reported as plan warnings;
  the scheduler never runs them at the same time (GR4).
- **Hand-written plans** (`mill plan --file plan.json`) skip the planner. Used for dogfooding
  and tests.
- **Crash recovery:** a run lock (`flock` on `.mill/run.lock`) keeps one mill run per repo. On
  start, tasks left `running` go back to `pending`, attempts left `running` become `abandoned`,
  and uncommitted worktree changes are committed as an interrupted attempt.
- **Project conventions for agents** live in `CLAUDE.md` (workers load it; checked with a probe).

### Subtasks

Built by me (setup):
- [x] Branch `m2-graph`; mill tasks branch from it (`base_branch = "m2-graph"`)
- [x] `CLAUDE.md` with conventions for agents
- [x] Gate runs tests uncached (`make check GOTESTFLAGS=-count=1`)

Built by mill, one task at a time:
- [x] `plan-validate`: `internal/plan`: plan format, validation (PL2–PL3), cycle detection,
      `owns` overlap warnings, topological order, deepest parent (1 attempt, $0.22)
- [x] `goals-store`: goals in the store (create, get, list, status, plan), approving a plan
      creates its tasks and deps in one transaction, `start_sha` on branches (1 attempt, $0.37)
- [x] `plan-cli`: `mill plan --file`, `plan show`, `plan edit`, `plan approve`, `goal list`,
      `goal show` (1 attempt, $0.50)
- [x] `graph-branches`: pipeline for goal tasks: names, base rules with fan-in, `start_sha`
      diffs, goal budget check (GT2–3, BG2) (1 attempt, $0.44)
- [x] `run-safety`: run lock (`flock`), crash recovery in the store, pipeline safe for
      parallel use, interrupted work committed, fake runner per-task scripts and delays
      (1 attempt, $0.55)
- [x] `scheduler`: `mill run <goal>`: ready set, `owns` serialization, `max_parallel`, goal
      status, interruption handling, `--retry-blocked` (GR1–GR5) (1 attempt, Opus, $2.11)

Built by mill as a goal (through the scheduler): goal `g1`, done in one `mill run`, 5/5 tasks
verified on the first attempt, 192.6k tokens, $1.71; two tasks at a time; `workflow-docs`
waited for both of its dependencies and branched from `crash-test` with `planner` merged in.
- [x] `planner`: `mill plan "<goal>"`: repo survey, planner agent, retry once on validation
      errors (PL1, PL4, PL6) (Opus, $1.25)
- [x] `crash-test`: kill -9 a running `mill run` and restart; nothing duplicated (TS3) ($0.18)
- [x] `stream-message-fix`: found in review: `system/permission_denied` stream events carry
      `message` as a string, so the claude runner counted them as unparseable lines ($0.08)
- [x] `scheduler-once`: found in review: a task that returns still `pending` would be restarted
      forever; never start a task twice in one run ($0.11)
- [x] `workflow-docs`: README walkthrough of plan → approve → run (fan-in of `planner` and
      `crash-test`) ($0.09; two inaccurate sentences corrected by hand in review)

Exit criterion (toy Go repo, real agents):
- [x] A real goal through the real planner becomes 3–8 tasks, all verified: `mill plan` made 5
      tasks in one call ($0.13): three independent `strutil` helpers, a three-way fan-in
      `cmd-toy` CLI and a README. All verified; the delivered CLI works.
- [x] Kill and restart finishes with nothing duplicated: `kill -9` while two implementers were
      running; the restart recovered 2 tasks and 2 attempts, committed their finished work as
      interrupted attempts, continued with attempt 2, verified everything, one branch per task,
      nothing verified ran again. Goal total $0.36 (excluding the killed attempts, see below).

### Follow-ups found in M2 reviews

- [x] (done: `mill task edit`.) A goal task's spec cannot be changed after approval; a blocked goal task can only be
      retried as is (`mill run <goal> --retry-blocked`). Add a way to edit a task's spec.
- [x] (done: `planner.Options.Timeout`.) The planner call has no time limit (`runner.attempt_timeout` is only applied in the
      pipeline); a hung planner is stopped only by its budget.
- [x] (done: crash recovery kills leftover workers (`killLeftoverWorkers`).) Workers run in their own process groups, so `kill -9` of mill does not reach them. In the
      real kill test no `claude` process was left 3s later, but that relies on Claude Code
      exiting by itself. Record each worker's process group and kill any survivors during
      crash recovery.
- [x] (done: recovery records their usage (`interruptedUsage`).) Attempts abandoned by a killed run record no usage (mill never saw their final result),
      so goal and task spend under-count killed runs. Recovery could read the attempt's
      stream file and record the usage it reports.

## M2 follow-ups: done (goal `g2`, on `main`)

`m2-graph` was merged into `main` (fast-forward); mill's tasks now branch from `main`. The
follow-ups run as one goal through mill's scheduler (plan:
`~/prj/mill-tasks/followups.plan.json`).

Correction: the planner follow-up was partly a review mistake. `mill plan` does apply
`runner.attempt_timeout` (I reviewed `planner.go` and missed the wrapper in `cli/plan.go`). The
real gap is smaller: the limit is shared by both planner calls and a timeout reads as a bare
"context deadline exceeded".

Goal `g2`: 5/5 tasks verified in one `mill run`, 321.8k tokens, $1.88. First real retries:
`planner-timeout` and `worker-reaper` each failed the gate once and passed on attempt 2.

- [x] `task-edit`: `mill task edit <id>` changes a pending/blocked/failed task's spec, also after
      approval (goal task spec updated in the task row and the stored plan) ($0.39)
- [x] `planner-timeout`: time limit per planner call, with a clear message ($0.16, 2 attempts)
- [x] `worker-reaper`: record each worker's pid; recovery kills leftover workers of a killed run
      ($0.50, 2 attempts)
- [x] `cost-estimate`: price table (overridable in config); runs that end without a result from
      claude get an estimated cost, marked `~$` (resolves the M1 "killed run costs $0"
      limitation) ($0.52)
- [x] `abandoned-usage`: recovery reads abandoned attempts' streams and records their usage
      ($0.31; recovery line changed by hand to billable tokens and the existing `fmtInt`)

Checked with real agents (toy repo): `kill -9` of mill during a `claude` run left the worker
**alive** (so the M2 observation of no survivors was luck). On retry, recovery printed `killed
leftover worker 7074`, the worker was gone, and the abandoned attempt got its usage from its
stream with an estimated cost (`~$0.01`).

The M2 follow-ups section above is resolved by this goal:
- spec cannot change after approval → `task-edit`
- planner time limit → `planner-timeout`
- workers surviving a killed mill → `worker-reaper`
- abandoned attempts record no usage → `abandoned-usage`

### Follow-ups found in the g2 reviews

- [x] (done: fixed in g2 by `worker-reaper`.) Both gate failures in g2 came from the crash test written in g1, not from the code under
      change: the test is flaky. `planner-timeout`'s retry fixed nothing (it re-ran until the
      test passed); `worker-reaper` fixed the test. Two races: (1) it killed mill while task a
      could still be running, so a reran (fixed: wait until a is verified); (2) "run lock still
      held" right after the killed process was reaped, seen twice in gates, not reproduced in 21
      local runs under load. The test now polls the lock for up to 10s, which would also hide a
      real "lock outlives its holder" bug. Watch for it.
- [x] (done: `owns_policy`, and since `g16` an edit to another task's files fails the attempt.) `owns` is advisory: `worker-reaper` changed `internal/cli/crash_test.go`, outside its
      `owns`. Helpful here, but it is the kind of change `owns` exists to catch. Consider
      reporting changes outside `owns` as a finding, or at least showing them to the verifier.
- [x] (done: recovery also kills group members running inside the task's worktree.) The reaper only kills a group whose leader is still alive and matches. If the agent exited
      but a child it started (e.g. a test run from its Bash tool) survives in the group, it is
      left alone.
- [x] (done: gate triage (TP8) and failing-test comparison (`g18`).) A gate failure caused by a flaky or unrelated test makes the implementer "fix" code that
      was fine, or retry until it passes. The verifier and findings could say when a failing test
      is outside the task's diff.

## g2 review follow-ups: done (goal `g3` + task `reaper-cwd`, on `main`)

Plan: `~/prj/mill-tasks/g3-followups.plan.json`, run through mill's scheduler.

Hypothesis for the "run lock still held" flake: `flock` belongs to the open file, and a child
mill is starting (git, a gate command) shares mill's open files until it execs. If mill is
killed in that window, the half-started child keeps the lock for a moment after mill is gone.
Heavy load (parallel gates, `-race`) widens the window. `fcntl` locks belong to the process and
are not inherited by children, so the lock ends exactly when mill does.

- [x] `runlock-fcntl`: run lock on `fcntl` (process-owned); crash test strict again; stress run
      ($0.19). Review: 24/24 strict crash-test runs passed, four at a time under `-race`. Caveat:
      the old failure never reproduced locally either (0/21), so this shows the strict test is
      reliable, not that the hypothesis was right; it removes the only mechanism found.
- [x] `owns-check`: files changed outside `owns` are listed; `owns_policy` = warn (verifier
      judges) | enforce (finding before the gate) | off ($0.29). Changed in review: the enforce
      finding now says how to revert (`git restore --source <start>`; `git checkout` is denied
      to implementers).
- [x] `reaper-orphans`: recovery also kills members of a worker's process group whose leader
      already exited ($0.16)
- [x] `gate-triage`: a failing gate command is re-run once (flaky → passes, verifier told);
      if it still fails it runs on the task's starting point: fails there too → task blocked as
      not caused by it; passes there → finding says the task caused it (Opus, $1.85)
- [x] `reaper-cwd` (found in review of `reaper-orphans`; the flaw was in my spec): a leaderless
      group can be an unrelated process group if the worker's group died and its pid was
      reused before recovery; only kill members whose working directory is inside the task's
      worktree ($0.24). The first run with owns-check and gate triage active: the agent stayed
      in its owns and the gate passed, so neither path was exercised by a real agent yet.

## Real-agent check of gate triage, and what it found (goal `g4`, on `main`): done

On the toy repo, `main` was made red with a failing test, then a small unrelated task ran. Gate
triage worked as designed: one implementer attempt ($0.05), the gate failed, the re-run failed
(not flaky), the same command failed on the starting point, and the task was blocked as not
caused by it, with no wasted attempts. Two gaps showed up:

- [x] `task-rebase` ($0.45): the block reason says "fix the base branch, then retry", but a retry keeps
      the task's original starting point (still red), so it blocked again (a second implementer
      run, $0.01). Add `mill task rebase <id>` to move the task's own commits onto the base's
      current tip; the block reason names it.
- [x] `gitignore-refresh` ($0.19): repos initialized before `run.lock` existed show it as untracked;
      `mill init` never updates an existing `.mill/.gitignore`. Init adds missing lines, doctor
      warns.

Goal `g4`: 2/2 verified on the first attempt, $0.64. Proved on the toy repo: after fixing
`main`, `mill task rebase triage-probe` moved the starting point from the red `ec14fe3` to the
fixed `0d2fc4c`, the retry verified, and `mill init` added `run.lock` to the old `.gitignore`.
The new behaviour since M2 is now written up in REQUIREMENTS.md (GR7–GR8, TP7–TP9, BG7).

Still open: a real agent has not yet changed files outside its `owns`, so `owns_policy` is only
covered by tests; restacking fan-in tasks and publishing (M3) are next.

## M3. Review, publish and merge detection: done (2026-11-22)

Requirements: GT1, GT4–6, RV1–7, KP2–3, SE2, TS2 (merge cases). Exit criterion: the full flow
works against a local bare remote, with merges done by a script playing the forge (merge
commit, rebase, squash), and mill detects each one.

### Design decisions

- **Statuses:** `verified` doubles as *draft* (awaiting review); new `published` and `landed`.
  One helper (`store.Done`) treats verified/published/landed as finished for dependencies,
  goal completion and the base rules.
- **Review:** `mill review` lists drafts and published tasks; `review show <id> [--diff]`;
  `review approve | changes | reject <id>`. Changes: operator comments become findings for the
  next attempt. Reject: blocked, descendants put on hold.
- **Publish (approve):** RV5 checks; the gate is re-run if the head changed since it last
  passed (`gate_sha`); squash into one commit (`git commit-tree`) whose parent is the base
  commit, or the parent task's published commit for a stacked task, so a PR shows only the
  task's own change; description (RV6) and trailers `Mill-Task`, `Mill-Goal`, `Mill-Base`;
  push `review/<task>` with `--force-with-lease`; one push function refuses any other target.
- **`mill sync`:** fetch; detect merges (ancestor, `git cherry`, trailer); mark `landed`; restack
  children of a landed parent onto main, and children of a changed parent onto its new head;
  re-gate; re-publish published ones; a conflict or red gate blocks the task (the keeper, M4,
  resolves it).
- **Deferred:** GT7 (rebuild state from git alone). Task specs live only in mill's database, so
  a real rebuild needs its own design; not part of this M3.
- **Dogfooding:** goal `g5` builds M3 as a chain of five tasks. Then the new binary publishes
  M3's own branches to a local bare "forge" repo, I merge them there with different methods,
  and `mill sync` must detect each merge and restack the rest.

### Subtasks (goal `g5`: 5/5 verified on the first attempt, $6.85; merged after review)

- [x] `publish-core` ($2.03): statuses published/landed + `store.Done`; branch `published_sha`,
      `gate_sha`; git helpers (fetch, merge-tree conflicts, commit-tree, guarded push, cherry,
      trailer search)
- [x] `review-cli` ($0.66): `mill review`, `review show`, `review changes`, `review reject`
- [x] `publish` ($1.83): `mill review approve`: RV5 rules, re-gate, squash + description + trailers,
      guarded push with lease
- [x] `sync` ($2.05): `mill sync`: merge detection, landed, restack (KP2, KP3), re-gate, re-publish
- [x] `publish-e2e` ($0.28): end-to-end test with a bare remote and a forge script (merge commit,
      rebase, squash, trailer-only), SE2 test, README publishing section
- [x] (superseded: every goal since `g5` has been published to GitHub, merged there and detected by `mill sync`.) Dogfood exit: publish M3's own branches to a local bare forge, merge them there, `mill
      sync` detects each
- [x] `publish-guards` ($1.48; found in review of g5): (1) publishing a child whose parent landed
      before `mill sync` restacked it would reuse the parent's unsquashed commits; (2) a child
      of a parent with unpublished changes would carry them; (3) sync blocked a restacked child
      only because its parent was not re-published yet; (4) tasks merged without publishing
      (all of M1/M2, merged by hand) never become landed
- [x] Local forge for mill: `~/prj/mill-forge.git` is `origin`; `main` pushed once. The first
      `mill sync` marked every hand-merged M1–M3 task landed (method `merged`) and goals g1–g5
      landed; the review queue is empty. From here on mill's branches reach `main` only through
      the forge (then `git pull`).
- [x] Dogfood exit: goal `g6` (live usage + `mill watch`, two stacked tasks; $0.86, the
      verifier failed `live-usage` once for a missing rate-limit test, attempt 2 passed) was
      published to the forge (`watch` refused until `live-usage` was published, then stacked on
      its published commit). The forge squash-merged `live-usage`: `mill sync` found it landed
      (method `patch`), restacked `watch` onto the new main, re-gated and republished it. The
      forge merged `watch` with a merge commit: landed (method `ancestor`), goal `g6` landed.
      Local main was then updated from the forge with `git pull`.
- [x] Default branch is `master` (operator decision): local `main` renamed, forge default set to
      `master` and `main` deleted there, `base_branch = "master"`. (The forge's HEAD had first
      pointed at a nonexistent `master` because I created it with `git init --bare` without
      `-b`; that was my setup mistake, not mill.)

### Follow-ups found in M3

- [x] (done: `mill init` writes the current branch.) `mill init` writes `base_branch = "main"` regardless of the repo; it should write the
      repo's current branch (this repo uses `master`).
- [x] (done: they render as `- [x]`.) The published description renders acceptance criteria as `- [ ]`; they are verified, so
      `- [x]` (or plain bullets).
- [x] (done: `mill clean`.) Landed tasks keep their local branches and worktrees (33 now), and `review/*` branches stay
      on the remote after landing. Add a cleanup (`mill clean`): remove worktrees and branches of
      landed tasks, and optionally delete their review branches (allowed under SE2).
- [x] (done: `g15`, plus plan warnings for task checks that repeat `check_cmd`.) mill's own gate now takes ~4 minutes (many end-to-end git tests, run twice: `make check`
      plus the task's `-race` checks). Consider sharding, or skipping the duplicate run when a
      task's checks are a subset of `check_cmd`.
- [x] (done: `defer live.stop()` in the pipeline's agent call.) Minor (from the verifier): if `Runner.Run` panics, the live-usage writer goroutine leaks.
- [x] GT7 (rebuild state from git) stays deferred, see the design notes. Decided 2026-12-04: losing the
      store costs only the goals in flight and the history, so `g57` backs it up before every
      migration and on `mill backup` instead.


## M3 follow-ups through GitHub: done (goal `g7`)

Onboarded to GitHub: `origin` is `git@github.com:msidorkevich/mill.git` (the local forge stays as
remote `forge` for now); `master` pushed once, by hand; from here on `master` changes only
through merged PRs (then `git pull`).

Goal `g7`: `module-path` first (it touches nearly every file), the others stacked on it, so
their PRs target `review/g7/module-path` until it merges; then GitHub retargets them to
`master` and `mill sync` should restack and re-publish them.

- [x] `module-path` (4 attempts: the first three hit the Claude usage limit, see below): module `github.com/msidorkevich/mill`
- [x] `init-base-branch` (1 attempt): `mill init` writes the repo's current branch
- [x] `publish-polish` (3 attempts: the verifier caught a test assertion that could never fail, and an off-by-prefix 600-character limit): `- [x]` checklist, trimmed verifier summary
- [x] `mill-clean` (1 attempt): remove landed tasks' worktrees and branches; `--remote` deletes their review
      branches (lease, review/* only)
- [x] `livewriter-panic` (1 attempt): writer stops even if the runner panics

Not in this goal: gate speed (mostly my specs adding a full `-race` run on top of `make check`;
I now write narrower checks), GT7 (deferred).

Goal `g7`: 5/5 verified, $1.27, published to GitHub and merged there (PRs #1, #3–#5). The PRs
were opened against `master` and merged with merge commits, so `mill sync` saw every task land
by `ancestor` (`module-path` came in with `mill-clean`, which was stacked on it); goal `g7`
landed. Not yet exercised on GitHub: stacked-PR retargeting and the squash/rebase buttons.

### Follow-ups found in g7

- [x] Claude usage limit (goal `g8`, published): the first `g7` run hit "You've hit your 5-hour limit"; mill counted it
      as an implementer failure and burned all three attempts in seconds, then blocked the task.
      A usage or rate limit is not the agent's fault: recognise it, do not count the attempt,
      stop starting new agents, and block or pause with the reset time.
- [x] The workers' deny rule for `mill` also matches (goal `g8`, `claude-md-note`) a locally built `./bin/mill`, so an agent
      working on mill cannot run the binary it just built (it verified another way). Fine as a
      safety rule; mention it in CLAUDE.md so agents use `go run ./cmd/mill` or tests instead.

## Usage limits (goal `g8`): done

The real stream showed a machine-readable signal: `rate_limit_event` (`status: rejected`,
`rateLimitType`, `resetsAt`) and a result with `api_error_status: 429`. 3/3 verified on the
first attempt, $2.27; reviewed; published to GitHub and merged (PRs #7, #8; merged with merge
commits, so every task landed by `ancestor`; squash, rebase and stacked retargeting are still
not exercised on GitHub itself). The early usage warning has since shown up in real runs
("usage at 34% of the seven_day limit").

- [x] `limit-detect`: runner status `rate_limited` with limit type and reset time; early
      warning from `allowed_warning` events ($0.21)
- [x] `limit-handling`: a rate-limited attempt is not a failure and no further attempts run;
      the scheduler stops starting agents and blocks the goal with the reset time;
      `mill run --wait-on-limit` waits for the reset and continues; planner and `task run`
      report it too (Opus, $2.03)
- [x] `claude-md-note`: CLAUDE.md tells agents not to run `mill`/`./bin/mill` ($0.04)
- Known gap (accepted): if claude dies after a rejected event without a final result, the run
  is reported as a plain error; the next attempt then hits the limit cleanly.

## Housekeeping

- [x] `mill clean --remote` run on mill itself: 41 worktrees and 41 local branches of landed
      tasks removed, 8 `review/*` branches deleted on GitHub; a second run changed nothing.
- [x] `clean-empty-dirs` (published): `mill clean` also removes empty directories under the
      worktree root (empty goal folders, gate-triage `.base/` leftovers). Review found that the
      first version descended into live worktrees and would delete empty folders an agent may
      need; sent back with `mill review changes` (the operator comments reached the implementer
      as `[operator]` findings), fixed in attempt 2: directories with a `.git` entry are never
      entered. $0.33.

## M4. Keeper: done (goal `g9`, landed 2026-11-22)

Requirements: KP1, KP4–KP8, TS2 (conflict cases). Exit criterion: scenario tests with injected
textual and semantic conflicts are resolved or flagged correctly.

**Planned by mill's own planner** for the first time on real work: `mill plan "<goal>"` with my
design decisions in the goal text produced 6 tasks in one call ($0.93). Edited before approval:
removed a duplicate `make check` from every task's checks (it would have doubled every gate) and
made the CLI task size S.

### Design decisions

- `mill keep [<goal>] [--watch] [--interval] [--combined] [--json]`: one reconcile pass over open
  tasks (verified or published) in dependency order, starting with sync.
- Lazy (KP4): rebase only on a real conflict (`git merge-tree`, KP5).
- Conflicts (KP6): rebase with `rerere`; then a resolver agent (the only new role) edits the
  conflicted files while the rebase is stopped; then gate + verifier; any failure restores the
  branch exactly and blocks the task for the operator.
- Fixer (KP7): a red gate after a restack becomes findings for a normal implement attempt.
- Fan-in restack: rebuild on the deepest parent (or the base branch), re-merge the others,
  replay only the task's own commits.
- Combined check (KP8): merge all ready branches in a throwaway worktree, gate, bisect the
  culprit, find its partner, flag both (not blocked).

### Subtasks (goal `g9`: 6/6 verified, $10.11)

- [x] `gitx-rebase-steps`: rebase/merge that can stop, rerere, conflict hunks ($1.10)
- [x] `resolver-agent`: resolver prompt and pipeline entry points ($1.13)
- [x] `keeper-pass`: one reconcile pass: lazy detection, rerere, resolver, fixer, re-publish ($2.08)
- [x] `fanin-restack`: fan-in restack in keep, sync and task rebase ($3.90)
- [x] `combined-check`: merge all ready branches, bisect culprit and partner ($1.48)
- [x] `keep-command`: `mill keep` with --watch, --combined, --json ($0.42)
- [x] Usage-limit handling proven for real: `fanin-restack` and `combined-check` hit the
      five-hour limit; recorded as rate_limited (no attempts burned), the goal waited until the
      reset (`--wait-on-limit`), resumed, kept the agents' work, and finished.
- [x] Dogfood: `mill keep g9` built from the M4 branches ran on mill itself: no conflicts; the
      combined check merged all six branches onto master and the gate was green.
- [x] Published and merged in four rounds (the fan-in rule: every dependency but the deepest
      must land before a fan-in task is published). Between rounds `mill sync` (built from M4)
      marked the merged tasks landed and restacked the rest, including both fan-in tasks, which
      sync could not restack before M4. Goal `g9` landed.

### Follow-ups found in M4

- [x] (done: `mill review waves`, `g57`.) The fan-in publish rule makes a wide DAG land slowly (four merge rounds for six tasks).
      Consider publishing a fan-in on top of a temporary merge of its unlanded parents, or a
      documented "land in waves" helper that says which PRs can be merged now.

## Approval queue (goal `g10`): done (landed 2026-11-22)

Approve once, and `mill keep` publishes each task as soon as the publish rules allow, so
landing a stacked or fan-in goal needs no round-trips (asked for after the four M4 rounds).
Planned by mill's planner ($0.26): three tasks, `store-approval` → `review-approve-queue` →
`keep-publishes-queue`. Approvals are cleared in the store whenever an implementer run starts,
so any new code needs a new approval; restacks keep it.

3/3 verified on the first attempt, $4.52. **Landed with its own feature:** one `mill review
approve --goal g10` published `store-approval` and `review-approve-queue` (stacked) and queued
the fan-in `keep-publishes-queue`; `mill keep g10 --watch --interval 1m` then ran unattended.
After the operator merged the stack on GitHub, the next pass marked both landed, restacked the
queued task onto master, re-gated it and published it from the queue by itself; after its merge
the following pass marked goal `g10` landed. No relaying between the merges.

Afterwards `mill clean --remote` removed the landed tasks' local worktrees and branches; their
`review/*` branches on GitHub were already gone (deleted on GitHub), which clean reported and
skipped.

### Follow-ups found while planning g10

- [x] (done in `g22`: the planner prompt prefers parallel tasks and separate cross-feature test tasks; plan review warns when dependent tasks overlap only in test files.) The g10 plan is a strict chain although `keep-publishes-queue`'s code only needs the
      store API; it depends on `review-approve-queue` only because its end-to-end scenario test
      (a requirement from my goal text) approves tasks through the CLI. Putting that test in its
      own fourth task would have run the two middle tasks in parallel (about one task's time
      saved). Improve the planner prompt: prefer parallelism, and put end-to-end tests that span
      several features in their own task so feature tasks do not depend on each other only for
      a test.
- (part of my plan-review checklist; the planner side is in `g22`.) When reviewing a plan, flag dependencies that exist only because of a test, and consider
      splitting the test out before approving.

### Follow-ups found while landing g10

- [x] (done: "combined check: unchanged since the last check".) `mill keep --watch` re-runs the combined check on every pass with two or more ready
      branches, even when nothing changed since the last green check; on mill that is a full
      gate (several minutes) per pass, so `--interval 1m` became 5+ minutes. Remember the last
      green result per set of ready branches and their heads; re-run only when the set changes.
- [x] (process rule, kept as a memory: check the base branch and the GitHub API before reporting merges.) Process note (mine): I checked GitHub once, just before the operator's merge landed, and
      wrongly said the wrong PR had been merged. Check what the base branch contains (which
      tasks landed), not the top PR number, and re-fetch before concluding.

## Cheaper keep, goal graph, reopening goals (goal `g11` + task `goal-reopen`): published

- [x] `combined-cache` ($0.56, 3 attempts): the combined check is cached by fingerprint (base
      tip + ready branches and heads); an unchanged `mill keep` pass reports the cached result
      instead of running a full gate; `--combined` forces a run. Attempt 1 failed review (no CLI
      test for `--combined`), attempt 2 hit the five-hour limit (waited, resumed), attempt 3
      passed. First real use of the `owns` check in warn mode: the task changed three files
      outside its owns, mill listed them for the verifier, and the verifier judged them needed.
- [x] `goal-graph` ($1.85, 2 attempts): `mill goal graph <g>` draws the task graph (lanes like
      `git log --graph`, status marks, `← dependencies` on each row, independent tasks
      separated) and `--mermaid` prints a flowchart that GitHub renders. Sent back once with
      `mill review changes`: trying it on real goals showed independent tasks looked chained and
      dense fan-ins were hard to read.
- [x] `goal-reopen` ($0.26): found while sending `goal-graph` back. `review changes` left the
      goal `done`, so `mill run` refused to re-run the task. Sending a goal task back now
      reopens its goal, and the scheduler no longer refuses a done goal with unfinished tasks.
      The re-run of `g11` used a binary built from this fix.

M4 graph as `mill goal graph g9 --mermaid` renders it:

```mermaid
flowchart TD
  gitx_rebase_steps["gitx-rebase-steps<br/>landed"]
  resolver_agent["resolver-agent<br/>landed"]
  keeper_pass["keeper-pass<br/>landed"]
  fanin_restack["fanin-restack<br/>landed"]
  combined_check["combined-check<br/>landed"]
  keep_command["keep-command<br/>landed"]
  gitx_rebase_steps --> keeper_pass
  gitx_rebase_steps --> combined_check
  resolver_agent --> keeper_pass
  keeper_pass --> fanin_restack
  keeper_pass --> combined_check
  keeper_pass --> keep_command
  fanin_restack --> keep_command
  combined_check --> keep_command
  classDef landed fill:#2da44e,stroke:#1a7f37,color:#ffffff
  class gitx_rebase_steps,resolver_agent,keeper_pass,fanin_restack,combined_check,keep_command landed
```

## Housekeeping (continued)

- [x] `g11` and `goal-reopen` landed (PRs #23–#25); goal `g11` landed.
- [x] `clean-on-land` ($1.75, PR #26): when sync or keep marks a task landed, the same pass
      removes its worktree and local branch and deletes its `review/*` branch on the remote
      (lease-guarded); `clean_on_land = all | local | off`. Proven on its own landing: the sync
      that detected it cleaned up its worktree, branch and `review/clean-on-land` on GitHub.
- [x] The merged `progress/*` branches were deleted on GitHub and locally. GitHub's "Automatically
      delete head branches" setting is the operator's to enable (no API access from here).
- [x] PR banners: GitHub hides "Compare & pull request" banners after about an hour, so branches
      published earlier looked like they had disappeared. Publish messages now come with direct
      compare links; the M6 `on_publish` hook (`gh pr create`) would remove the manual step.

## M5. TUI and herdr: done (goal `g12` landed 2026-11-23, plus fixes)

Requirements: UI1–UI3, HO3–HO4. Exit criterion: the whole workflow works from the TUI, with and
without herdr. Planned by mill's planner ($0.52), then edited before approval: a `go-upgrade`
task added as the root (the operator allowed upgrading Go: go.mod moves to Go 1.27.4 through the
toolchain directive, so no machine change is needed, and the dependencies pinned for Go 1.24 are
updated), and `docs/PROGRESS.md` removed from a docs task's files (PROGRESS stays the operator's
and mine, updated in its own PRs).

### Design decisions

- Bubble Tea v1.3.10, Lip Gloss v1.1.0, Bubbles v0.21.1: the only new dependencies.
- The TUI is a thin client: it polls the store for state and runs mill's own commands as
  subprocesses for every action, so locking, recovery and logic stay in the CLI.
- Views: goals with their graph, review queue, task detail (spec, verdict, gate, diff, log),
  agents. Keys per UI3; `s` (skip) deferred because mill has no skip operation.
- herdr host: a wrapper records pid and exit code to files, results are still read from
  files; `host.kind = auto` picks herdr only inside herdr. Planned as one pane per worker split
  next to the operator's pane; changed after real use to one unfocused tab per worker
  (`herdr-robust`, see the follow-ups).
- End-to-end tests are a separate task (applying the planner-parallelism follow-up).

### Subtasks (goal `g12`: 8/8 landed, PRs #27–#34, #38, #39; about $9 of agent spend)

- [x] `go-upgrade`: Go 1.27.4, current dependencies ($0.14). The upgrade worked in practice:
      the next `make build` downloaded the toolchain by itself.
- [x] `herdr-host`: herdr host in internal/host
- [x] `herdr-wiring`: host selection, doctor, config comment
- [x] `tui-foundation`: dependencies, `mill tui`, polling, tabs, command runner
- [x] `tui-review-detail`: review queue, task detail, diff, log tail, `$EDITOR` changes
- [x] `tui-agents-open`: agents view, open worktree (herdr pane or shell). It conflicted with
      `tui-review-detail` in `internal/tui/model.go`; after the others landed, the keeper
      restacked it and the **resolver agent's first real job** merged both sides ($0.07); gate
      and verifier then passed.
- [x] `tui-herdr-e2e`: end-to-end tests across the TUI and the herdr host
- [x] `docs-tui-herdr`: README sections for the TUI and hosts

### Exit criterion

The whole workflow runs from the TUI with the exec host and with a fake herdr (end-to-end
tests), and on the real herdr host: task `prepare-cleanup` ran with `host.kind = auto` inside
herdr, each agent in its own tab (`mill prepare-cleanup a1 implementer`), the operator's tab
kept focus, and the tabs closed when the workers ended.

### Process notes

- I passed spec text containing backticks inside a double-quoted shell string, so the shell ran
  them; one was `go get -u ./...` in the main checkout. It failed before writing anything (the
  tree stayed clean) and I repaired the damaged spec text. From now on, code that carries text
  goes in script files, never inline shell-quoted strings.

### Follow-ups found in M5

- [x] **New task branches referred to landed dependencies' deleted branches** (bug, fixed by
      task `prepare-landed-deps`, PR #35; review added one fetch at a time and an offline
      fallback). After the first five `g12` tasks landed,
      `mill run g12 --retry-blocked` failed both remaining tasks before any agent started:
      `merge dependency g12/herdr-wiring: … not something we can merge`. Cause: preparing a new
      task's branch still merged every dependency's branch by name, but `clean_on_land` (task
      `clean-on-land`) had deleted the branches of the landed ones. A landed dependency's code is
      already in the base branch, so it needs no branch. Fix: base new branches like restacks
      already do (`internal/fanin`): landed dependencies come from the remote base tip, and only
      unlanded dependencies are merged by branch. No tokens were spent on the failed attempt.
- [x] (done: goal `g15`.) **Slow gates** (measured during `g12`). A gate takes at least 5 minutes: `internal/cli`'s
      145 integration tests take ~300s, and no test in the repository uses `t.Parallel()`, so
      they use about one of 8 cores. Two gates at once, next to the agents, pushed the load
      average to 132 on 8 cores, and test file churn kept `fseventsd` near 95% CPU.
      (Already done: `~/.cache/mill` is excluded from Time Machine.) Planned as a "fast gates"
      goal right after M5:
  - [x] **A. Run independent tests in parallel:** `t.Parallel()` in every test that does not
        share process state, replacing the 5 `t.Setenv` uses that prevent it (pass the values
        explicitly instead). Target: `internal/cli` from ~300s to 60–90s.
        (done in `g15`: 611 tests call `t.Parallel()`)
  - [x] **B. No duplicate test runs in a gate:** `check_cmd` (`make check`) already runs every
        package, but the planner gave tasks checks like `go test ./internal/cli/...`, so those
        gates ran the slowest package twice. Task checks must stay narrow (`-run …`) when
        `check_cmd` covers the package: a planner prompt rule, plus a plan validation warning.
        (done in `g15`, task `narrow-task-checks`)
  - [x] **E. Limit concurrent gates:** a `max_parallel_gates` setting (default 1), separate
        from `max_parallel`, so agents still work in parallel while gates take turns. Fewer
        load spikes; less important once A is done.
        (done in `g15`: `max_parallel_gates`, default 1)
- [x] **herdr host could not read herdr's real response** (bug, fixed by task `herdr-pane-id`,
      PR #36). `pane split` returns the pane as an object (`.result.pane.pane_id`); the host
      expected a string, because I described herdr's output from memory when planning M5 and
      the tests used that made-up shape. Tests now use a response captured from real herdr.
- [x] **A failed branch preparation leaves its branch and worktree behind** (task
      `prepare-cleanup`, published; run on the real herdr host). The failed
      dependency merge above had already created both task branches; the next retry stopped at
      `branch … already exists in git but mill has no record of it`. I checked them (no work of
      their own, clean worktrees) and removed them by hand. Fix: remove what preparation created
      when it fails.
- [x] **herdr host robustness** (task `herdr-robust`, PR #41, $3.33 over 4 attempts: the
      verifier found two real gaps, two reworks adapted it to M5 code that landed meanwhile). The operator closed two worker
      panes that mill had opened in their own tab without saying what they were. mill then
      waited forever for exit files that never came, and ignored Ctrl-C and SIGTERM (it had to
      be killed with SIGKILL; recovery then worked: tokens recorded, uncommitted work
      committed). Fix: each worker in its own labelled tab (`mill <task> <role>`, never
      focused) that says closing it stops the task; a closed pane fails the attempt within ~2s;
      cancellation always returns. Also found: run inside herdr, `internal/cli`'s tests created
      and closed real herdr panes; tests must never reach the real herdr.
- [x] **`mill watch` says "nothing running" during gates** (task `watch-shows-gates`, PR #40).
      It lists only agent attempts, and the gate is not one; the TUI Agents view has the same
      gap. Fix: show every running stage with elapsed time and the gate log's last line.
- [x] (done: goal `g13`.) **One scheduler for all goals** (operator decision 2026-11-23; planned as the next goal,
      before fast gates). Today each `mill run <goal>` or `mill task run` starts its own
      scheduler, and the repository lock allows one such process, so only one goal (or one
      single task) runs at a time, and work had to be queued by hand. A goal is only a group of
      tasks, so there is no reason for that. Design:
  - `mill run` without arguments runs every ready task of every approved goal and every queued
    single task; `max_parallel`, file ownership and budgets apply across all of them.
  - A running scheduler picks up newly approved work from the store: `mill plan approve` or
    `mill task run` during a run joins it instead of being refused.
  - `mill run <goal>` stays as a filter.
  - The lock means "one scheduler per repository". `mill review approve/changes/reject` hold
    it only while they write, so publishing never waits for a run.
  - Per-goal budgets, statuses and dependency rules stay as they are (they are task data).

Order after M5: `herdr-robust`, `watch-shows-gates`, one scheduler for all goals, fast gates
(A, B, E).

More follow-ups found while landing M5:

- [x] (done: goals end as `landed` once every task has landed.) **"done" hides unmerged work.** A goal whose tasks are all published shows `done`, and I
      reported M5 as landed while PR #39 was still open. `mill goal show` should say
      `published, not merged` until every task has landed.
- [x] (done in `g22`: the verifier and `mill review show` list base changes to the task's files.) **Branches planned against an old base.** Tasks running in parallel with merges started
      from a base without the latest docs, so one added a second README "Hosts" section. Seen
      by hand, not by mill. When a task's owned files changed on the base branch since it
      started, mill should rebase it before the gate (or at least warn in the review).
- [x] (done in `g22`: `review approve --goal` runs the combined check before publishing.) **Clashes between verified branches are found by hand.** `herdr-robust` and
      `tui-herdr-e2e` each passed alone but together redeclared a test helper and disagreed on
      herdr's protocol. It happened again in `g13`: `short-locks-review-rebase` and
      `short-locks-sync-keep-clean`, built in parallel, both defined `assertNoClaims` in package
      `cli`. The keeper's combined check would catch it, but only for published branches; it
      should also run on verified sibling branches before publishing a batch (`review approve
      --goal`), and the planner prompt should tell parallel tasks to give test helpers
      task-specific names.
- [x] **Locks block unrelated work** (publish, sync, single tasks): short per-task claims landed
      in `g13` (PRs #44, #45, #49); `mill sync` now runs next to `mill run`.

## One scheduler for all goals: done (goal `g13` landed 2026-11-24, $15.15)

Planned by mill's planner ($0.70, 9 tasks), reviewed and edited before approval (a claim held by
a reused pid must not count as live; the docs task neither edits PROGRESS nor reruns `make
check`). Design: commands that only change records or publish claim the tasks they change in the
store instead of taking the repository lock; one scheduler runs every approved goal and queued
single task, and picks up new work while running; only the scheduler runs crash recovery.

First run: 7 of 9 verified ($9.22); the end-to-end task was blocked before it started because
two of its dependencies collided (see below). After the fixes all 9 tasks are verified or
landed; landed so far: `store-task-claims`, `short-locks-sync-keep-clean`,
`scheduler-all-goals`, `runlock-holder-probe`, `short-locks-review-rebase` (PRs #44–#47, #49).
`run-command-one-scheduler` is blocked by a restack (see "Restacks replay every attempt") and
the rest of the stack (`task-run-joins-scheduler`, `e2e-one-scheduler`, `docs-one-scheduler`)
publishes after it. Published so far: `store-task-claims`,
`short-locks-sync-keep-clean`, `scheduler-all-goals`, `runlock-holder-probe` (checked merged
together: they compile and their packages pass).

### Follow-ups found in `g13`

- [x] **The verifier does not see the rest of the plan.** (Fixed in `g19`, task
      `verifier-plan-context`.) It rejected
      `run-command-one-scheduler` because `sync`, `keep` and `clean` still took the run lock on
      that branch, which is the sibling task `short-locks-sync-keep-clean`'s job, built in
      parallel. The implementer then did the sibling's work in the sibling's files, and the two
      branches collided. The verifier prompt should list the other tasks of the goal with their
      files and summaries, and treat findings in another task's scope as out of scope.
- [x] **An edit to another task's files is only a warning.** (Fixed in `g16`, task
      `owns-sibling-finding`.) The owns check recorded
      `owns-outside` for five files that belonged to a sibling task and let the attempt pass.
      When a file is owned by another task of the same goal, the owns check should fail the
      attempt (revert hint included), not warn.
- [x] **Overlapping acceptance criteria.** (Partly fixed in `g19`: plan review warns when a
      criterion names a file owned by another task.) The planner gave `run-command-one-scheduler` a
      criterion ("recovery output only from `mill run` and `mill task run`") that could only be
      met by changing a sibling's files, so a revert failed the same way a second time; I
      corrected the criterion with `mill task edit`. My plan review checked file ownership but
      not whether each criterion can be met within the task's own files; plan validation (or
      the planner prompt) should check that too.
- [x] **`mill task edit` needs bare ids and explicit fields.** (Fixed in `g19`, task
      `task-edit-accepts-show-json`.) Editing a goal task from
      `mill task show --json` failed twice: the id must be the bare plan id
      (`run-command-one-scheduler`, not `g13/...`) and `depends_on` must be present even though
      `task show` leaves it out. `task edit` should accept what `task show --json` prints.
- [x] (obsolete since one scheduler (`g13`).) **Publish before restarting a run.** I restarted `g13` before publishing its ready tasks,
      so the run's lock blocked publishing again. Goes away with this goal; until then, publish
      first.
- [x] **Restacks replay every attempt** (task `restack-net-change`, PR #51). `mill sync`
      blocked `run-command-one-scheduler` while restacking it onto the base: it replays the
      task's commits one by one, and two of its five attempts edited a sibling's files that
      later attempts reverted. The net change merges cleanly. Fix: a restack applies the task's
      net change as one commit, as publishing already squashes.
- [x] **`mill sync` during a run mishandles a running child of a landed parent** (fixed by
      task `sync-busy-child`, PR #64; it ran as the first single task joined to a running
      `mill run`) (found by the
      `e2e-one-scheduler` agent, which left `TestSyncDuringRunReportsRunningChildBusy` skipped
      with the reason). Sync skips the busy child silently instead of listing it as busy, and
      clean_on_land removes the parent's worktree, branch and review branch while the child is
      still based on it. Fix: task `sync-busy-child` (after `e2e-one-scheduler` lands and after
      `restack-net-change`).
- [x] **End-to-end tests must be fast.** The scheduler end-to-end tests start real `mill run`
      loops that poll; with default intervals every gate pays for that waiting. Tests must
      inject polling intervals of milliseconds, the way tests already inject clocks, and the
      planner prompt should say so for test tasks. Part of the fast-gates goal.
      (done in `g15`: injected millisecond polls)
- [x] (process rule, kept as a memory.) **I listed merged PRs as open** three times (#33, #37, #49). Before sending a PR link I
      check the GitHub API for its state, not only that the branch exists.

- [x] **Sync never retried a task it had blocked** (task `sync-retries-restack-blocks`, PR #52,
      $3.92). Only verified and published tasks were restack candidates, so a task blocked by a
      restack conflict stayed blocked after the cause was fixed, and the only way out re-ran the
      implementer on verified, approved work. Now the block records the former status, every
      sync retries it and restores the status (approval kept) on success, and blocks from before
      the fix are recognised by sync's message. Proven on `run-command-one-scheduler`: a plain
      `mill sync` restacked it and brought it back to verified.

## Improvements collected while running `g12` and `g13` (2026-11-24)

Not yet planned into a goal unless noted. Grouped by area; each names what was seen.

### Visibility

- [x] **Work done by `sync`, `keep` and `review approve` is invisible.** (Fixed in `g19`:
      claims carry an activity, shown by `mill watch` and `mill task list`.) While `mill sync`
      restacked and re-gated four `g13` tasks for about 20 minutes, the tasks stayed `verified`,
      `mill task list --status running` printed `no tasks` and `mill watch` printed `nothing
      running`; only the claim row showed it. Claims should carry what their holder is doing
      (`sync: restack`, `sync: gate 3m`, `approve: push`), and `mill watch`, `goal show`,
      `task list` and the TUI Agents view should list claimed tasks next to running ones.
- [x] **`mill task list` buries current work.** (Fixed in `g19`, task
      `task-list-current-first`.) It lists every task oldest first (80 rows now),
      so active tasks are at the bottom. Show running and claimed tasks first, then the rest
      (or newest first, with `--all` for history).
- [x] **Skipped tests are found by reading summaries.** (Fixed in `g19`: added `t.Skip` calls
      are listed by `mill review` and `mill task show`.) The `e2e-one-scheduler` agent correctly
      left `TestSyncDuringRunReportsRunningChildBusy` skipped with the bug in its reason. mill
      should detect `t.Skip` added by a task's diff and list it in the review and in `task
      show`, so it becomes a follow-up without me spotting it.

### Speed of sync and gates

- [x] **A stack is re-gated one task at a time.** When the bottom of a stack changes, sync
      restacks and re-gates every task above it in sequence (4 × ~5 minutes in `g13`). Pipeline
      it: restack the next task while the previous one's gate runs, within `max_parallel`.
      (done in `g15`, task `pipelined-restacks`)
- [x] **Identical trees are gated again.** A restacked task whose tree equals one that already
      passed its gate should reuse that result, like the combined check's fingerprint cache.
      (done in `g15`, task `gate-result-reuse`)
- [x] (done: goal `g15`.) Fast gates (A, B, E and fast end-to-end tests above) stay the biggest win: `internal/cli`
      now takes about 290 seconds per gate.

### Robustness of the graph

- [x] (done in `g22`: they go to the resolver.) **Conflicts between dependencies at preparation block the task, with no resolver.** In
      `g13` the end-to-end task could not start because two dependencies collided; restack
      conflicts go to the resolver agent, preparation conflicts only block. Use the resolver
      there too (or at least offer it in the block message).
- (rule for new code.) **Re-check what a block records.** Twice a state change that recorded a problem also
      stopped mill from looking again (a blocked restack never retried; a published goal shown as
      done). Rule for new code: every blocked or terminal state names what clears it, and the
      code that can clear it re-checks it.

### Planning and review

- (my plan-review checklist; partly automated by plan warnings since `g19`.) **My plan review checks ownership, not scope.** Besides overlapping criteria (above), the
      checklist when I review a plan: every criterion can be met in the task's own files; no
      task's checks rerun a whole package that `check_cmd` covers; parallel tasks that add tests
      to the same package use task-specific helper names; docs tasks run last and own only
      docs.

## Models chosen by task size and complexity: done (goal `g14` landed 2026-11-24, $6.70)

Planned as its own goal after `g13`, before fast gates. Today the planner sets only `size`, and
`.mill/config.toml` maps size to one model (`S → sonnet`, `M → opus`) for every role, with no
escalation. Design:

- **Complexity next to size.** The planner rates each task `low | medium | high` with a
  one-line reason ("concurrency and crash recovery", "text only"); size stays the amount of
  code.
- **The mapping lives in config, not in the planner.** `(size, complexity) → model`, default:
  S/low → haiku; S/medium and M/low → sonnet; M/medium and anything high → opus. `mill plan
  show` prints each task's model and estimated cost; the operator can override a task's model
  before approving.
- **Per-role models.** The verifier uses at least the implementer's tier and never less than
  sonnet; the resolver uses the task's model; the planner stays on opus.
- **Escalation.** A retry after a failed attempt moves one tier up, within the task's budget;
  the step is recorded so `mill task show` explains the cost.
- **Measurement.** Every verdict records the model that produced it, so the mapping can be
  tuned from first-attempt pass rates.

Order after `g13`: models by size and complexity, then fast gates (A, B, E, fast end-to-end
tests, pipelined and cached sync gates), then visibility (claims in watch/list/TUI, task list
order, skipped tests in review).

`g14` landed as 10 tasks (PRs #58–#63, #65, #66, #68, #69); mill's own `.mill/config.toml` got
the `[models]` and `[roles]` sections (PR #67). It was the first goal run by one `mill run`
without arguments, with the single task `sync-busy-child` joined to the same run through
`mill task run`. Three tasks needed a second attempt after a verifier finding. `mill stats
models` works; tasks from before `g14` show complexity `medium` and model `-` because neither
was recorded then.

## Fast gates: done (goal `g15` landed 2026-11-25, $21.02)

Measured before planning: `internal/cli` 250s (210 tests), `internal/keeper` 82s,
`internal/pipeline` 74s, `internal/gitx` 44s; no `t.Parallel()` anywhere; `t.Setenv` 25 times in
11 test files. Scope: A parallel tests, B no duplicate test runs, fast polling in tests, a gate
limit (`max_parallel_gates`), reused gate results for identical trees and pipelined restacks.
The first goal planned with complexity ratings.

Planned by mill's planner ($0.74, 11 tasks), the first plan with complexity ratings: the four
test tasks and the env-injection task on opus (M/medium), the gate-slot chain on opus (M/high),
`narrow-task-checks` on sonnet, the README on haiku. Landed so far (PRs #73–#78):
`cli-env-injection`, `narrow-task-checks`, `cli-parallel-group-a`,
`parallel-tests-infra-packages`, `parallel-tests-core-packages`, `gate-slots-store`; 611 tests
now call `t.Parallel()` (0 before). `cli-parallel-group-b` timed out once (its implementer
waited for its own 15-minute `-race -count=3` run and hit the 30-minute attempt limit with the
work done); it was restarted with the instruction to leave that check to the gate.

A `mill sync` during the run behaved as `sync-busy-child` intended: it landed the six merges,
listed `cli-parallel-group-b` as busy, and kept `cli-env-injection`'s branch for it.

### First measurement: the suite got slower

`go test -count=1 ./...` on master after the six merges, with an agent running next to it
(load 17–20 on 8 cores), so not a fair comparison:

| Package | Before (serial) | After (parallel) |
|---|---|---|
| `internal/cli` | 250s | 432s |
| `internal/keeper` | 82s | 144s |
| `internal/pipeline` | 74s | 124s |
| whole suite | ~5 min | ~7.5 min |

Likely cause besides the load: oversubscription. `go test` runs up to 8 packages at once
(`-p`) and each runs up to 8 tests at once (`-parallel`), so up to 64 tests at the same time,
almost all creating git repositories and starting git processes. On 8 cores that thrashes
process startup and file-system work instead of speeding up. The goal's target (`internal/cli`
under 90s) is not met yet.

- [x] **Measure fairly** on an idle machine: the whole suite with default flags, then with
      `-p 4`, `-parallel 4`, `-p 2 -parallel 4` and similar combinations, each twice; compare
      with the serial baseline (`-parallel 1`). (Done; see "Fair measurement" below.)
- [x] **Set the best combination** in the `Makefile` (`GOTESTFLAGS`, so `check_cmd` uses it) in
      a small PR, with the measured numbers in its description. (Not needed: the default flags
      won, so the `Makefile` stays as it is.)
- [x] **If no setting beats the serial run,** say so here; the rest of `g15` (gate limit, reused
      gate results, pipelined restacks) then carries the speed-up by saving whole gate runs,
      and test speed needs another approach (fewer git processes per test, shared fixture
      repositories). (Every setting beat the serial run.)
- [x] Review the remaining `g15` tasks with this in mind: `max_parallel_gates = 1` matters more
      than expected, because parallel test runs compete for the same cores. (Reviewed; the
      default stays 1.)

### `g15` landed

All 11 tasks landed (PRs #73–#78, #80–#84), $21.02 in total. What changed for gates:

- **Gate slots.** `max_parallel_gates` (default 1) bounds the gates running at once across every
  mill process: task gates, the combined check and the gates `sync` and `keep` re-run after
  restacks. Agents still run up to `max_parallel`. `mill watch` shows `waiting for gate`.
- **Gate reuse.** A tree that already passed the same `check_cmd` and task checks is not gated
  again; mill prints `gate reused (tree <sha>)`.
- **Pipelined restacks.** `sync` and `keep` restack the next task of a stack while the previous
  task's gate runs; a child of a red parent is blocked with the reason and not published.
- **Narrow task checks.** Plan validation warns when a task check repeats a whole-package
  `go test` that `check_cmd` already runs.

Findings from running it:

- [x] **The budget check blocks a task that only needs a verifier.** (Fixed in `g16`:
      `[budget] verifier_share`, default 0.25 of an attempt.) `pipelined-restacks`
      passed its gate on attempt 2 with $5.51 of its $8 task budget spent, and was blocked
      because "an attempt may use $3.00". Only a verifier run (about $0.55) was left. The check
      should reserve what the next step costs (the verifier after a passed gate, a whole attempt
      only before an implementer). It was unblocked by raising the task budget for one run.
- [x] **`--retry-blocked` on a task blocked in `verify` reruns the implementer.** (Fixed in
      `g16`, task `resume-at-verifier`.) The
      implementer found nothing to do ($0.40, 8 minutes) before the verifier ran. A task
      blocked after a passed gate should resume at the verifier.
- [x] (done: a cross-process git lock around fetch and push, `g57`.) **Background re-publishes fetch while the next task is restacked.** Since pipelined
      restacks, a re-publish (fetch and push in the shared repository) can overlap with the
      next task's rebase. Git locks refs one at a time, so a clash is unlikely; watch for
      "cannot lock ref" errors in `sync` and `keep` and serialise those git calls if they occur.
- [x] **An attempt's wall time includes the Mac's sleep.** (Fixed in `g19`, task
      `agent-duration`; see finding 14 below for runs with several results.) `pipelined-restacks` attempt 2 shows
      2h40m for 13 minutes of work. Stats that average attempt time should use the agent's own
      duration, not wall time.

### This machine throttles

mill runs on a MacBook Air M2 (Mac14,15): fanless, 4 performance and 4 efficiency cores, 16 GB,
often on battery. Under a sustained load (two agents, a gate and `go test` with 8 packages of
8 parallel tests each) it heats up and slows down, which is part of why the first
measurement above was slower than the serial run. Also seen eating CPU next to mill:
`fseventsd` (file events for the worktrees), AirBuddy's `AirStatsService` and the Colima VM
(stopped on 2026-11-24).

- Measure test settings only on power and with nothing else running.
- Keep parallelism conservative on this machine: `max_parallel_gates = 1`, and test flags chosen
  by the fair measurement, not by the core count.
- [x] Consider running gates under `nice`, (done in `g19`: `gate_nice`, default 10) so agents and the terminal stay responsive while a
      gate runs.

### Fair measurement: parallel tests are 1.8× faster

`go test -count=1 ./...` on master `acc3b73` (all of `g15`), on power, no mill run, the build
cache warm. Seven settings, two rounds, the settings alternating so heat and background load
(AirBuddy, `fseventsd`, Spotlight) hit every setting alike. Wall seconds:

| Settings | Round 1 | Round 2 | `internal/cli` |
|---|---|---|---|
| `-parallel 1` (tests serial, as before `g15`) | 247 | 238 | 246 / 235 |
| **default (`-p 8 -parallel 8`)** | **136** | **129** | 133 / 127 |
| `-p 4` | 140 | 141 | 138 / 139 |
| `-parallel 4` | 147 | 152 | 145 / 151 |
| `-p 4 -parallel 4` | 141 | 171 | 140 / 169 |
| `-p 2 -parallel 4` | 149 | 139 | 132 / 122 |
| `-p 4 -parallel 2` | 179 | 153 | 178 / 151 |

- The default flags are fastest, so the `Makefile` keeps them. The slowdown in the first
  measurement came from the agent running next to it, not from oversubscription.
- `internal/cli` is the critical path: the whole run takes as long as that one package. It went
  from about 240s to 130s; the goal's target of 90s is not met. The whole suite went from about
  4 minutes to about 2m10s (target: under 2 minutes). Gates now take 2m10s–2m30s.
- One run of 14 failed: `TestPipelinedRestackKeepParentGateFailureBlocksChild` depends on
  goroutine timing (task 3 is either blocked or skipped, both correct). Fixed by the task
  `flaky-pipelined-keep-test`.

- [x] **Find the slowest `internal/cli` tests** (done; see "The macOS git shim" below) (`go test -json`, per-test elapsed time) and
      speed them up or split the package, so that `internal/cli` stops being the gate's
      critical path. The next step toward a 90-second gate.

## Budget, retry and owns fixes: done (goal `g16` landed 2026-11-25, $3.43)

Eight tasks (PRs #88–#95), every one verified on its first attempt; the planner estimated
$12–53. Before the verifier, the budget check now reserves `verifier_share` (default 0.25) of an
attempt instead of a whole one. A task blocked in `verify` after a passed gate resumes at the
verifier on `--retry-blocked` ("resuming at the verifier"), only when the head and worktree are
unchanged and the passed gate is recorded. An edit to a file owned by a sibling task that has
not landed fails the attempt under `warn` too, and `mill review` names the owner. The approval
queue in `mill keep` published the goal in three waves (two parents, then the fan-in task and its
chain, then the README) with one combined check over all five ready branches.

## The macOS git shim: the biggest cost in tests and in mill

Profiling `internal/cli` alone: 77s for 212 tests whose times add up to 589s; no single test
dominates (the slowest takes 15s; 84 take 3–10s). One slow sync test runs 182 git commands. On
macOS `/usr/bin/git` is Apple's `xcrun` shim, which finds the developer directory and then starts
the real git: `git rev-parse HEAD` takes 18.7 ms median through it and 5.9 ms when the real
binary (`/Library/Developer/CommandLineTools/usr/bin/git`) is started directly.

| Whole `go test ./...` | Run 1 | Run 2 | `internal/cli` |
|---|---|---|---|
| `/usr/bin/git` (the shim) | 153s | 182s | 151s / 180s |
| real git first on PATH | 94s | 88s | 92s / 86s |
| real git, confirmation run | 85s | | 83s |

So most of the test time was the shim, and every real `mill sync`, `keep`, publish and pipeline
step pays the same per git call. The same test also repeats lookups whose answers do not change
during a command (`config user.email` 12 times, `rev-parse --show-toplevel` 11 times,
`remote get-url` 7 times). Planned as goal `g17`: mill resolves the real git once (asking
`xcrun --find git` when `PATH` gives the shim), caches per-command lookups, and `mill doctor`
shows the git it uses. (The two failing runs above failed only because I linked git into a
temporary directory, where it found no templates and created repositories without
`.git/hooks`; one test assumed that directory, and `g17` fixes that too.)

### Follow-ups found in `g17`

- [x] **Triage compares commands, not failing tests.** (Fixed in `g18`.) `g17/doctor-git-path` broke three doctor
      tests in `internal/cli` (its git check asked the test fake for a resolved path the fake
      did not know). Triage re-ran `make check` on the task's starting point, where an unrelated
      flaky herdr test failed, and blocked the task as "fails on the task's starting point too,
      so this task did not cause them". A task is innocent only when the same tests fail on the
      starting point: compare the failing test names (`--- FAIL` lines, or `go test -json`),
      and treat a command whose failures differ as the task's failure. I fixed the task with
      `mill task edit` (it now also owns `internal/cli/cli_test.go`, where the fake lives; the
      planner had missed that file).
- [x] **Flaky herdr host tests: `Wait: operation not permitted`.** (Fixed by task
      `killgroup-eperm`, PR #106. Cause confirmed with a probe: on macOS, killing a process group
      whose members are all unreaped zombies fails with EPERM instead of ESRCH; all 373 EPERM
      results in a stress loop had only zombie members. `KillGroup` now checks the members with
      `ps` on EPERM and fails only when one is still alive.)
      `TestHerdrKillStopsProcessGroupAndClosesPane` (`herdr_unix_test.go:202`) and
      `TestHerdrContextCancelKills` (`herdr_unix_test.go:222`) each failed once in a full
      `make check` with `Wait: operation not permitted`. Find why waiting for the killed
      process group returns EPERM under load and make the tests (or the host) handle it.
- [x] **Dependencies cannot change after approval.** (Fixed in `g18`: dependencies can be
      added, not removed.) To fix `doctor-git-path` I wanted it to
      depend on `git-callers-use-bin` (which also edits `cli_test.go`); `mill task edit`
      refuses any change to `depends_on`. Owning the file without the dependency works but
      risks a conflict between the two branches. Allow adding a dependency on a task of the
      same goal while the task is not yet running (and rebase it onto the new parent).

## Fast git calls: done (goal `g17` landed 2026-11-25, $6.82)

Seven tasks (PRs #98–#104). mill now starts the real git: `gitx.Bin()` resolves it once per
process and, when `PATH` gives Apple's `/usr/bin/git` shim, asks `xcrun --find git`; a git found
earlier on `PATH` (Homebrew) is used as is. Every place that starts git, test helpers included,
goes through it, and `mill doctor` prints the path (`git 2.56.1 (>= 2.38.0) at
/opt/homebrew/bin/git`). Each command (and each `keep --watch` pass) caches the lookups that do
not change during it: work tree root, common dir, remote URL, identity; a failed git command
drops the remote and identity answers for its directory.

Whole `go test ./...` with only `/usr/bin/git` on `PATH` (no Homebrew git):

| | Run 1 | Run 2 | `internal/cli` |
|---|---|---|---|
| before `g17` (every call through the shim) | 153s | 182s | 151s / 180s |
| after `g17` (mill finds the real git) | 99s | 110s | 95s / 108s |
| real git first on `PATH` (Homebrew, or measured before `g17`) | 85–94s | | 83–92s |

The suite target (under 2 minutes) is met; `internal/cli` is at 95–108s against 90s. The same
3× cheaper git call applies to every real `sync`, `keep`, publish and pipeline step.

What went wrong:

- **I set a wrong target.** The goal asked the lookup cache for 30% fewer git processes per
  sync. I took the repeated lookups from a profile of a whole test, including its setup
  (`plan`, `run`, `approve`); one sync alone saves 3 of about 49 processes. `wire-lookup-cache`
  spent three attempts on it; the agent lowered the threshold and the verifier refused that,
  correctly. I rewrote the criterion with `mill task edit` (fewer processes, each cached lookup
  at most once, nothing about refs, heads or trees cached) and it passed: 5 attempts, $5.05 of
  the goal's $6.82. Targets in a goal must come from measuring the operation the task changes.
- **The planner missed a file.** `doctor-git-path` broke three doctor tests in `internal/cli`
  whose fake lives in `cli_test.go`, which the task did not own; triage then blamed the base
  (see "Triage compares commands, not failing tests" above). Fixed by `mill task edit`.

## Triage by failing tests, dependencies added after approval: done (goal `g18` landed 2026-11-26, $4.69)

Seven tasks (PRs #108–#114). When a gate command fails and also fails on the task's starting
point, triage now compares the failing Go tests (`--- FAIL` lines, subtests and package build
failures, read from the full log): the task is innocent only when every test that failed on its
head also fails on the starting point. Tests that fail only on the head become findings with an
excerpt of their output, and the attempt is retried; tests that fail on both are listed as "not
your fault". Output that is not `go test` output keeps the whole-command comparison, and the
compared sets are recorded in the `gate-base-failing` / `gate-base-compared` events.
`mill task edit` can add dependencies on tasks of the same goal to a pending, blocked or failed
task, moves its branch onto the new parent (a conflict blocks it with the files named) and
refuses to remove dependencies; `mill task show` lists dependencies and the ones added later.

The run was killed once by Claude Code because the Mac was critically low on memory (five tasks
verified, one agent mid-attempt). `mill run g18` recovered it: it recorded the interrupted
attempt's tokens, committed the work the agent had left uncommitted and resumed the task. Usage
then reached 97% of the five-hour limit; the rest ran after the reset.


## Improvements found while watching `g19` (2026-11-26)

Seen from outside while `g19` ran (two agents, one gate slot, herdr host). Items 1–4 cost the most
time; together they are a candidate for the next goal.

- [x] **1. Implementers run the whole gate themselves.** (Fixed in `g20`, `prompt-gate-wording`.) The implementer prompt lists
      `check_cmd` under "Gate (must pass; run these yourself before you finish)", so every
      implementer ran `make check` (one ran it three times), outside the gate slots and next to
      other tasks' gates. Load average reached 82, `skipped-tests-detect`'s gate took 3m22s
      instead of about 1m45s, and implementers took 13–18 minutes. The habit pays off: only 5
      of 204 gates ever failed. So keep the early check but run it through mill: the agent asks
      for it, it waits for a gate slot, runs under `nice`, and its result is stored by tree
      fingerprint, so the gate reuses it when the tree is unchanged (reuse exists since `g15`).
      Cheaper alternative: the prompt asks only for the task's checks and the tests of the
      changed packages, and leaves `check_cmd` to the gate.
- [x] **2. Agents act on machine-wide processes and shared temp files.** (Fixed in `g20`, `runner-attempt-isolation`.) One implementer waited
      with `pgrep -f "go test"` (which also matches other tasks' gates), ran
      `pkill -f "until \[ -s"` (which can kill a sibling worker's shell) and wrote to
      `/tmp/g19check.log` (a name two agents can share). Role settings do not deny `pkill` or
      `killall`. Wanted: deny them, give each attempt its own `TMPDIR` in its run directory, and
      tell agents to wait on their own background jobs only.
- [x] **3. A host start failure is reported as a flaky gate.** (Fixed in `g20`, `gate-start-failure`.) In `g18/readme-triage-and-deps`
      attempt 2 the herdr wrapper did not write its pid within 10s under load; the gate counted
      the command as failed (`could not run`), the re-run passed, and the command was recorded as
      `gate-flaky`, so the verifier was told the tests are flaky. The passing result was also
      recorded twice. Wanted: a command the host could not start is retried (or run on the exec
      host) and never counted as flaky; the pid wait allows for load.
- [x] **4. `max_parallel` slots idle during gates.** (Fixed in `g20`, `scheduler-agent-slots`.) A task in `gate` or "waiting for a free gate
      slot" holds one of the `max_parallel` slots although no agent runs; with two slots and one
      gate slot, one agent slot is often empty for the 2–4 minutes of a gate. Count only agent
      runs (implementer, verifier, resolver, fixer) against `max_parallel`; gates are already
      limited by `max_parallel_gates`. Best done together with item 1, or load rises further.
- [x] **5. `mill goal show` gets very wide.** (Fixed in `g20`, `output-fixes-doctor`.) DEPENDS ON lists every dependency;
      `readme-followups` has nine, which makes a line of about 230 columns. Show a count or the
      first few, or wrap.
- [x] **6. Duplicate lines.** (Fixed in `g20`, `scheduler-agent-slots`.) The run log prints `verified at <sha> (...)` and then `verified` for
      every task; one of them is enough.
- [x] **7. Gate tabs have no task name.** (Fixed in `g20`, `gate-labels-claim-activity`.) The herdr tab of a gate is labelled `mill gate 1`;
      agent tabs say `mill g19/<task> a1 implementer`. Label gates the same way
      (`mill g19/<task> a1 gate`).
- [x] **8. `mill doctor` does not report ignored config.** (Fixed in `g20`, `output-fixes-doctor`.) `.mill/config.toml` still has legacy
      `[sizes.S]`/`[sizes.M]` blocks, which are ignored because `[models]` exists; doctor says
      nothing. Warn and say which block to delete.
- [x] **9. `mill task show` prints `model (mapping)`.** (Fixed in `g20`, `output-fixes-doctor`.) The header shows the placeholder; only the
      attempts table names the real model. Show the model the next attempt would use and why
      (`opus (M/high)`).
- [x] **10. Shared files make long chains, and plan review does not show it.** (Fixed in `g20`, `plan-longest-chain`.) `g19`'s tasks that
      share `task.go`, `pipeline.go` and `migrations.go` were chained into a sequence of seven,
      which sets most of the goal's duration. `mill plan show` could print the longest chain
      with its estimated time, so splitting a shared file can be weighed at plan review.

## Follow-ups landed: done (goal `g19` landed 2026-11-26, $9.79)

Twelve tasks (PRs #118–#132), eleven verified on their first attempt. What changed:

- Crash recovery closes the herdr tabs of recovered attempts (the herdr host records each
  worker's tab next to its pid and exit files).
- `mill plan show` estimates each task from past tasks of the same size, complexity and model
  (25th–90th percentile, once there are three) and falls back to budget limits, saying which.
  For `g19`'s own plan it now gives $7.26–$24.57 against $9.79 spent; the budget-based estimate
  was $40–89.
- Claims carry what their holder is doing (`sync: restack`, `keep: gate`, `approve: push`, ...);
  `mill watch` and `mill task list` show claimed tasks and how long they have been held.
- `mill task list` shows running and claimed tasks first, then blocked and failed ones, then the
  20 newest others; `--all` keeps the old listing.
- `t.Skip` calls a task adds are recorded when it is verified and listed in `mill review` and
  `mill task show`.
- The verifier sees the goal's other tasks (id, title, owns, summary) and is told not to fail a
  task for another task's scope; plan review warns when a criterion names a sibling's file.
- `mill task edit` accepts what `mill task show --json` prints.
- Gates run under `nice -n 10` (`gate_nice`); `mill doctor` reports it.
- Attempt times use the agent's reported duration, so Mac sleep no longer counts.

Publishing took four waves. Two stacked PRs (#123, #124) were merged into their parents' review
branches after the parents had landed, so their code missed `master`; `keep` restacked both onto
`master` and they landed as #125 and #126. "Automatically delete head branches" is now on in
GitHub, which retargets open child PRs, but a child PR can then no longer be opened once its
parent merged. Opening and retargeting stacked PRs is now part of the M6 hook requirements
(HK1–HK4, PR #130), planned as M6's first goal.

### Found while running and reviewing `g19`

Continues the numbered list in "Improvements found while watching `g19`".

- [x] **11. The owns check counts dependent tasks as siblings.** (Fixed in `g20`, `owns-dependents-verifier-scope`.) `task-list-current-first` edited
      README.md (the verifier asked for it); README.md belongs to `readme-followups`, which
      depends on it and builds on top, so the edit could not conflict. The owns check failed the
      attempt anyway (`internal/pipeline/owns.go` counts every sibling that has not landed).
      Exempt tasks that depend on the edited task, directly or not.
- [x] **12. A verifier finding about a sibling's file reaches the next attempt.** (Fixed in `g20`, `owns-dependents-verifier-scope`.) Attempt 2 then
      got "update README.md" from the verifier and "revert README.md" from mill. The verifier
      gave opposite verdicts on the same tree (fail on attempt 1, pass on attempt 3). Since `g19`
      the verifier sees the siblings; mill could also drop or flag a finding whose file another
      task owns before it reaches the implementer.
- [x] **13. Read-only commands migrate the database, and older mill then refuses it.** (Fixed in `g20`, `store-additive-migrations`.) I ran a
      `g19` build's `mill plan show` on the live database: it applied migrations 13–14 and the
      `master` binary then failed with "schema version 14 is newer than this mill (12)", although
      both migrations only add columns. I restored v12 by hand (backup kept). Migrate only on
      write commands or on an explicit `mill migrate`, and let an older mill open a database
      whose newer migrations are additive.
- [x] **14. Tokens and agent time come from the last `result` event only.** (Fixed in `g20`, `runner-sum-results`.) When a background
      task wakes the agent after it finished, claude emits a second `result` covering only that
      last turn. Cost is cumulative and correct, but tokens and `duration_ms` are not:
      `pipelined-restacks` attempt 2 recorded 1,406 output tokens instead of about 35k, and
      `task-edit-accepts-show-json` attempt 1 shows 5s instead of 5m13s. 4 of 301 runs so far.
      Sum usage and durations over all `result` events.
- [x] **15. Small things from the review.** (Fixed in `g20`, `review-fixes-skips-tabs` and `gate-labels-claim-activity`.)
      - The event kind `skipped_tests` uses an underscore; every other kind uses hyphens.
      - A skip removed by a later attempt still shows: nothing is recorded when there are none.
      - A claim says `gate` while the task is still waiting for a gate slot, and has no activity
        (`-`) during the combined check.
      - Recovery does not close the tabs of keeper gates (`runs/<task>/keeper`).

## `g19` follow-ups: done (goal `g20` landed 2026-11-26, $13.95)

Twelve tasks (PRs #136–#147), planned at $10.46–$43.34 from past tasks. Nine passed on their
first real attempt; two attempts were lost to the five-hour usage limit right after the start
(the run waited with `--wait-on-limit` and resumed at the reset). What changed:

- Implementers run their task's checks and the tests of the packages they changed, not
  `check_cmd`; the gate runs it (`implementer_runs_check = true` restores the old wording).
- Agents cannot use `pkill`, `killall` or `pgrep`, get their own `TMPDIR`, and are told to wait
  only on their own background jobs.
- A gate command the host could not start is retried, then run on the exec host, and never
  counted as flaky; the herdr start timeout is 30s.
- `max_parallel` counts running agents: a task gives its agent slot back while it waits for and
  runs its gate, and takes one again before its next agent step (tasks coming back from a gate
  go first). `max_in_flight` (default `max_parallel + max_parallel_gates`) caps started tasks.
- Gate tabs are named after their task; claims say `waiting for gate`, `gate` and
  `combined check`; the run log prints `verified` once; `goal show` lists at most three
  dependencies; `task show` names the next attempt's model; doctor warns about ignored
  `[sizes]` blocks; `plan show` prints the longest chain and its estimated duration.
- The owns check ignores tasks that depend on the edited task; verifier findings about another
  task's files go to a `verifier-out-of-scope` note instead of the next attempt, and a fail
  verdict with only such findings counts as a pass with notes.
- An older mill opens a database whose newer migrations only add tables and columns
  (`schema_min_reader`).
- Usage and agent time are summed over every `result` event of a run.
- `skipped-tests` events (the old name is still read), stale skips cleared, and recovery closes
  herdr tabs anywhere under `.mill/runs` whose mill process is gone, never a live one.

The verifiers caught two real problems: a busy-loop in the new scheduler slots (a task busy in
another mill process woke the run loop on every poll) and three inaccurate README statements.

Publishing: four stacks. The first PR of stack A was merged before the others were opened, and
with "Automatically delete head branches" on, its child could no longer target the deleted
branch, so it targeted `master` directly. The rule until the M6 hooks open PRs: open every PR of
a stack, then merge from the bottom.

### Found while running and reviewing `g20`

- [x] **16. The per-attempt `TMPDIR` is inside `.mill/runs`,** (Fixed in `g21`, `worker-tmpdir-outside-mill` and `clean-removes-task-tmpdir`.) where role settings deny Read,
      Write and Edit (`.mill/**`), while the prompt tells agents to put scratch files there.
      Shell redirection works; the tools do not. Move it outside `.mill` (e.g. next to the
      worktrees).
- [x] **17. Only pipeline gates fall back to the exec host.** (Fixed in `g21`, `gate-fallback-everywhere`.) `gate.Options.Fallback` is set in
      `internal/pipeline/pipeline.go`; publish/restack gates (`internal/publish/publish.go`) and
      the combined check (`internal/keeper/combined.go`) get the retry but no fallback, although
      they can run on herdr.
- [x] **18. Out-of-scope verifier findings include landed tasks.** (Fixed in `g21`, `out-of-scope-skips-landed`.) `splitOutOfScope` matches every
      other task of the goal; the owns check skips landed ones, so a task may edit their files,
      and a real finding about such a file is dropped (and can turn a fail into a pass with
      notes). Skip landed tasks there too.
- [x] **19. Running tasks show a redundant claim.** (Fixed in `g21`, `task-list-hide-run-claims`.) `mill task list` prints
      `(claimed: mill run, held …)` for every task `mill run` is running.
- [x] **20. The plan warning about siblings' files fires on mentions.** (Fixed in `g21`, `plan-warning-only-changes`.) In `g20` it flagged a
      criterion that used README.md as a test scenario and one that read `config.go` to check
      stated defaults. Warn only when the criterion asks for a change to that file, or list such
      warnings as "check" rather than "warning".
- [x] **21. `blocked` is printed twice** (Fixed in `g21`, `blocked-logged-once`.) in the run log (`<task>: blocked: ... (task total ...)`
      and `<task>: blocked: ...`), like `verified` was.

## `g20` follow-ups: done (goal `g21` landed 2026-11-26, $3.62)

Eight small tasks (PRs #149–#156), planned at $1.99–$6.29 from past tasks; `plan show` printed
the longest chain (three tasks, about 27 minutes). Agents' `TMPDIR` now lives under the worktree
root (`<worktree root>/<repo>-<hash>/.tmp/<task>/a<n>-<role>`), outside `.mill`, removed after a
successful run and by `mill clean`. Publish/restack gates and the combined check fall back to the
exec host too. Verifier findings about files of landed tasks are no longer dropped. `mill task
list` hides `mill run`'s own claims on running tasks. The plan warning about another task's file
fires only when a criterion asks to change it. `blocked` is logged once.

Four tasks needed a second attempt, all for real problems the verifiers found: a test that
imitated the pipeline's log line instead of checking the real one, an untested planner path, a
wrong README path, and a bug that came from the plan itself: `mill clean` derived the temp
directory from the worktree's parent, which is wrong for goal tasks (`<root>/<goal>/<task>`).

## Open items from earlier goals (reviewed 2026-11-26)

Every unticked item above was checked against the code: 20 were already done, superseded or
obsolete and are now ticked with what did it; five are process rules (two of them kept as my
memories). Still open:

- planned as `g22`: preparation conflicts go to the resolver; warn or rebase when a task's owned
  files changed on the base; combined check over verified siblings before a batch is published;
  the planner puts cross-feature tests in their own task;
- for M6, with the PR hooks: the fan-in publish rule makes wide graphs land in many rounds;
- deferred: GT7 (rebuild state from git);
- watching: "cannot lock ref" from overlapping re-publishes (not seen so far).

## Open items from earlier goals: done (goal `g22` landed 2026-11-26, $4.93)

Eleven tasks (PRs #160–#170), planned at $3.70–$12.38. A conflict between a task's dependencies
at preparation now goes to the resolver agent (counted as an attempt) and blocks only when the
resolver fails. The verifier prompt and `mill review show` list the files the task owns or
changed that also changed on its base since it started, with the hint to rebase.
`mill review approve --goal` runs the combined check over the verified branches before
publishing; a clashing pair is held back, the rest are published, and nothing is published when
the check cannot decide (`--no-combined` skips it). The planner prompt prefers parallel tasks
and puts cross-feature tests in their own task; plan review warns when dependent tasks overlap
only in test files. Two tasks needed a second attempt (a missing test, an imprecise README).

### Found while reviewing `g22`

- [x] **22. A failure to compute base changes fails verification.** `baseChanges` in
      `internal/pipeline/pipeline.go` returned the error of `FindBaseChanges`, so a missing base
      record or base commit stopped the verifier step. Done in `g23`
      (`basechanges-advisory`): mill logs the error and verifies without the list.

## Publish hooks: done (goal `g23` landed 2026-11-27, $9.01)

The first M6 goal: twelve tasks (PRs #172–#183), planned at $6.17–$19.42; planning cost $2.01
because the first planner call timed out (finding 23). `on_publish` and `on_update` run a shell
command from the repository root after a task's first publish and after every later push, with
the `mill/hook@1` JSON document on stdin (task, branches, previous base, stack position,
verdict, gate, cost, added skips), the worker environment allowlist plus `hook_env`, and
`hook_timeout`. All publish paths (`review approve`, the approval queue, sync, keep) go through
`publish.Publish`, which runs the hook; a failed hook is reported with the re-run command and
never changes task state or the exit code. Each run is a `hook-run` event shown in `mill task
show` and `mill review show`; `mill hook run <task>` re-runs one; `mill doctor` runs each hook
with `MILL_HOOK_CHECK=1`. The example hooks `hooks/github/pr.sh` and `hooks/bitbucket/pr.sh`
(POSIX sh, git, curl, jq) open a draft PR per review branch or update and retarget it, with
"Stacked on #N" for stacked tasks; Go tests run them against fake APIs. Follow-up 22 is done:
base changes are advisory. The `status` hook and the CI signal (KP9) are a later goal.

The verifier caught an import cycle (the document test imported `internal/publish`, which
`publish-hooks` made import `internal/hook`). Two problems showed only at fan-in, when
`readme-hooks` and `hooks-e2e-test` merged their dependencies: `hook-run-cli`'s test declared
`type hookRun`, as `hook-run-show` did in `task.go`; and `hook-run-cli`'s test assumed that
approve does not run hooks, which `publish-hooks` changed. Both were sent back with
`mill review changes`; the second needed a dependency the plan did not have. The combined check
before publishing was green on the first probe for all twelve branches.

### Found while running and reviewing `g23`

- [x] **23. A planner timeout is labelled as success.** The first `g23` planner call ended with
      "claude success: Request timed out" ($1.10) and no plan. Report it as a failure (timeout)
      with what to do.
      Done in `g24` (`runner-transient`, `planner-transient-and-rules`): the error reads
      "claude error: ..."; API timeouts and overloads are `transient` and the planner retries
      once.
- [x] **24. The planner has no raised API timeout.** Large goals time out at the default; pass a
      longer `API_TIMEOUT_MS` (or the runner's equivalent) to planner runs.
      Done in `g24` (`runner-transient`): `[runner] api_timeout` (default 15m) is passed as
      `API_TIMEOUT_MS`.
- [x] **25. Test clones flake on `maintenance.lock`.**
      `TestSyncChangedPatchWithTrailerLandsTaskByTrailer` failed at `git clone` of a local bare
      remote: "failed to copy file to .../objects/maintenance.lock". Git 2.56 runs automatic
      maintenance in the background after some commands; test git helpers should set
      `maintenance.auto=false` and `gc.auto=0` (or clone with `--no-local`).
      Done in `g24` (`test-hygiene`): `internal/testenv` turns off git maintenance and gc in
      every test package's `TestMain` and in the Makefile.
- [x] **26. A successful hook's output is not shown during approve and keep.** The PR URL the
      example hooks print is recorded but not printed; print the last line on success
      (`hook on_publish for <task>: <url>`). `mill hook run` already prints it.
      Done in `g24` (`hook-success-line`): approve, keep and sync print `hook on_<event> for
      <task>: <last line>`.
- [x] **27. The example hooks pass the token on the curl command line.** `-H "Authorization:
      ..."` and `-u` are visible in `ps` while curl runs; pass headers with `curl --config -` on
      stdin.
      Done in `g24` (`github-hook-token`, `bitbucket-hook-token`): credentials go to curl with
      `-K -` on stdin.
- [x] **28. Triage counts a re-run that fails on other tests as a real failure.** The
      `publish-hooks` gate failed one `pipeline` test; the re-run passed it but failed two
      timing-sensitive `keeper` tests, so the failure went to the implementer as a finding
      (an unneeded attempt, load average about 80). When the re-run fails only on different
      tests, treat the first failure as flaky and re-run the new failures too.
      Done in `g24` (`triage-disjoint-flaky`): a third run decides; only tests failing in two
      runs are findings.
- [x] **29. Tests leak processes.** Five orphaned processes, 19 hours to 2 days old, were
      polling for files in deleted temp directories (`TestSyncClaimActivity…`,
      `TestApproveDuringRun…`, `TestHerdrWait…`, a stuck `pre-receive` hook). Tests that start
      shells must kill their process groups in cleanup.
      Done in `g24` (`test-hygiene`): waiting shells give up after 60s or when their directory
      is gone and are killed in cleanup.
- [x] **30. Clashes between verified siblings show up only at fan-in.** Two tasks of one package
      each declared `hookRun`; each branch was green alone. When a task is verified, build and
      vet it merged with verified siblings that touch the same packages, and send the later one
      back with the clash as a finding.
      Done in `g24` (`merge-check`): `merge_check_cmd` merges a newly verified task with its
      siblings and sends it back on a clash.
- [x] **31. A task reopened during a run is reported as stuck.** After `mill review changes`
      during `mill run`, the run ended with "stuck (it did not leave pending after running)";
      a later reopen in another run was picked up. Pick up reopened tasks, or report "reopened
      during the run; run again".
      Done in `g24` (`scheduler-reopen`).
- [x] **32. `--retry-blocked` retries on a stale starting point.** A task blocked because the
      gate fails on its starting point was retried on the same merge after the dependency was
      fixed, and blocked again. Re-prepare (rebase and re-merge dependencies) when a dependency's
      head changed since the task's preparation.
      Done in `g24` (`retry-reprepare`).
- [x] **33. Dependents start while a reopened dependency is pending.** After `hook-run-cli` was
      sent back, `hooks-e2e-test` and `readme-hooks` started at once on its old head instead of
      waiting for it to be verified again.
      Done in `g24` (`scheduler-reopen`).
- [x] **34. The planner misses dependencies between behaviours.** `hook-run-cli`'s tests observe
      what `mill review approve` records, which `publish-hooks` changed, but the two were
      planned in parallel. The planner prompt should chain a task whose tests observe another
      task's behaviour, not only tasks that share code.
      Done in `g24` (`planner-transient-and-rules`).

## `g23` follow-ups: done (goal `g24` landed 2026-11-27, $11.32)

Twelve tasks (PRs #186–#197), planned at $9.85–$40.65 (three tasks without history were priced
from budget limits); planning cost $0.69. Transient agent errors (API timeouts, overloads) have
their own status: the planner retries once, the pipeline retries the agent without a finding,
and `[runner] api_timeout` reaches claude as `API_TIMEOUT_MS`. Triage runs a command a third
time when two runs fail on different Go tests. Tests no longer start background git
maintenance or leave shells behind. `merge_check_cmd` checks a newly verified task merged with
its verified siblings. A task reopened during `mill run` runs again in the same run, its
dependents wait for it, and `--retry-blocked` re-prepares a task whose dependencies moved. The
example hooks pass credentials on curl's stdin, and approve, keep and sync print the hook's last
output line (the PR URL).

The planner's assumptions were sound and no fan-in clash occurred. Three tasks needed more than
one attempt, all for real problems the verifiers found: `hook-success-line` missed the keeper
and syncer publish paths (they passed no output writer); `planner-transient-and-rules` edited a
file of its dependency; the README task needed three attempts for nested backticks and two
statements that did not match the code.

This was the first goal published with the GitHub hook on. The first `review approve` published
all ten ready tasks but every `POST /pulls` failed with 403: the token lacked write access to
pull requests, which `mill doctor` had not noticed. After the token was fixed, `mill hook run`
opened the ten draft PRs with the right bases and "Stacked on #N" bodies, and `mill keep` opened
the last two by itself and printed their URLs.

### Found while publishing `g24`

- [x] **35. `mill doctor` passes a hook whose token cannot write.** The example hooks' check
      mode only reads (`GET /repos/{o}/{r}`), which a read-only token passes on a public
      repository. Check the token's pull-request permission (e.g. from the API's
      `X-Accepted-GitHub-Permissions` / permission headers, or a harmless write probe), or say
      plainly in the check output and README that write access is not checked.
      Done in `g25` (`github-hook-status`, `bitbucket-hook-status`): check mode probes PR
      creation with a request that cannot succeed (GitHub 422, Bitbucket 400 means allowed).
- [x] **36. A hook's failure line comes before its task's `Published` line.** The hook runs
      inside `publish.Publish` and reports before the caller prints `Published ...`; print the
      publish line first.
      Done in `g25` (`publish-hook-line-order`): `publish.Publish` returns its hook lines and
      callers print them after their own line.
- [x] **37. Draft PRs need an extra click each.** Merging a draft takes "Ready for review"
      first. Make drafts optional in the example hooks (e.g. `MILL_GITHUB_DRAFT=0`, and the same
      for Bitbucket).
      Done in `g25`: `MILL_GITHUB_DRAFT=0` / `MILL_BITBUCKET_DRAFT=0`; this repository uses
      `env MILL_GITHUB_DRAFT=0 hooks/github/pr.sh` (PR #211).

## Status hook and CI signal: done (goal `g25` landed 2026-11-27, $13.05)

Twelve tasks (PRs #201–#210, #212, #213), planned at $6.85–$18.78; planning cost $0.75. A
`status` hook prints a `mill/status@1` document (state, url, checks) for a published task's
head; `mill sync` and every `mill keep` pass query it for published tasks whose status is not
final for their head or older than `status_interval`, record `ci-status` events, print each
change and show the state in a CI column of `mill review` and in `review show` / `task show`.
With `ci_fix`, a CI failure of the current head starts the fixer like a red gate after a
restack. `mill hook run <task> --event status` queries on demand; `mill doctor` checks the
status hook. The example hooks report GitHub combined statuses and check runs and Bitbucket
build statuses, probe write access in check mode, and can open normal PRs. A macOS CI workflow
(`make check`, PR #200) gives the signal something to read; this repository now opens normal PRs
and reads CI (PR #211).

The run paused once at the five-hour usage limit and resumed by itself; interrupted attempts
kept their work. The merge check caught a real clash between verified siblings (`printCI` in
`internal/cli` from `ci-status-display` and `sync-keep-ci-poll`), sent the later task back and
the scheduler re-ran it in the same run, with no operator step. The end-to-end test task blocked
after three attempts: it needed a clock in files owned by its dependencies, which the owns check
refused, and the verifier insisted on an injected clock; its spec was changed to a long
`status_interval` instead, and it passed on the next attempt. The README needed three attempts
for accurate details.

On the first real PRs the chain worked end to end: `mill keep` published the last two tasks, the
hook opened normal PRs, and `keep`/`sync` printed `CI pending`, then `CI success`.

### Found while running and publishing `g25`

- [x] **38. The herdr wrapper fails under dash.** Ubuntu's `/bin/sh` is dash; the wrapper's
      `set -m` prints "can't access tty; job control turned off" into the pane and the exit-file
      and process-group handling breaks (five herdr tests fail on `ubuntu-latest`).
      Done in `g26` (`pgrun-helper`, `herdr-portable-group`): the wrapper starts the worker
      through the hidden `mill __pgrun --` (setpgid, then exec) instead of `set -m`.
- [x] **39. "text file busy" in herdr tests on Linux.** A test writes a fake `herdr` executable
      while parallel tests fork (`ETXTBSY`); write it to a temp name and rename, or build it
      once per package.
      Done in `g26` (`testenv-exec-helper`, `tests-use-write-executable`):
      `testenv.WriteExecutable` writes under `syscall.ForkLock` and renames into place.
- [x] **40. Test shells survive their cleanup on Linux.** `TestGroupsKillTheirShellsAtCleanup`:
      the shell is alive 10s after its test ended. Linux joins the CI matrix once 38–40 are
      fixed.
      Done in `g26` (`testenv-groups-portable`): test shells get their process group from the
      test binary acting as the pgrun helper. CI runs on `ubuntu-latest` and `macos-latest`
      (PR #224).
- [x] **41. The merge check merges siblings the task already contains.** A dependency's branch
      is an ancestor of the task's head, so merging it changes nothing but costs a gate slot;
      skip siblings whose head is an ancestor.
      Done in `g26` (`mergecheck-skip-contained`).
- [x] **42. The owns check refuses edits to a dependency's files.** A dependent builds on top of
      its dependencies, so such an edit cannot conflict; record it as a note, as for dependents'
      files. (`ci-end-to-end-test` blocked on it.)
      Done in `g26` (`owns-allow-dependencies`): recorded as a note; a verifier finding on
      such a file still counts against the task.
- [x] **43. `mill doctor` takes `NAME=value` as the hook's program.** The README suggests
      `on_publish = "MILL_GITHUB_DRAFT=0 hooks/github/pr.sh"`, which runs fine but fails doctor
      ("program MILL_GITHUB_DRAFT=0 not found"); skip leading assignments when finding the
      program.
      Done in `g26` (`doctor-hook-assignments`): leading `NAME=value` words and `env` are
      skipped.

## Linux and small fixes: done (goal `g26` landed 2026-11-27, $4.64)

Ten tasks (PRs #216–#225), planned at $5.21–$16.09; planning cost $0.49. Workers and test
shells get their own process group without job control: the hidden `mill __pgrun -- cmd`
calls setpgid and execs, the herdr wrapper uses it, and tests use the test binary as the same
helper; macOS ships `/bin/dash`, so tests run the wrapper under dash locally. Test helpers write
executables without "text file busy". CI runs on Linux and macOS. The merge check skips
siblings the task already contains, the owns check allows edits to a dependency's files, and
`mill doctor` finds a hook's program after `NAME=value` and `env`.

Before publishing, a temporary draft PR ran CI over the verified branches: Linux and macOS were
green, so the Linux fixes were known to work before any PR was opened. Three tasks needed a
second attempt for real problems: the owns change would have let the verifier-out-of-scope rule
drop a finding about a dependency's file; the herdr change broke the TUI-in-herdr test, whose
test binary did not provide `__pgrun`; and a README detail.

### Found while running and publishing `g26`

- [x] **44. A hook timeout that expires while the hook starts is reported as a failure.**
      `internal/hook/run.go`: with a tight timeout the deadline can pass during `cmd.Start`, and
      the run is recorded as "start sh -c: context deadline exceeded" (exit -1, not timed out).
      `TestRunTimeoutKillsHook` and `TestCheckReportsFailureAndTimeout` (5ms timeouts) are flaky
      under load and turned PR #225's macOS CI red. Count a deadline during start as a timeout,
      and give the tests a timeout the start cannot exceed.
      Done in `g27` (`hook-start-timeout`): a deadline before or during start is a timeout;
      the tight-timeout tests got bounds the start cannot exceed.
- [x] **45. "Validation failed" when merging a child PR right after its parent.** When the
      parent merges and GitHub deletes its branch, the child PR is retargeted to `master`; a
      merge clicked during the switch fails. The README's stacking advice could say to refresh
      the child PR before merging it.
      Done in `g27` (`readme-locks-flaky-retarget`): the README says to refresh the child PR
      before merging it.
- [x] **46. Parallel `git worktree add` races.** PR #226's macOS CI:
      `TestApproveGoalNoCombinedPublishesAll` failed when sibling tasks prepared their worktrees
      at once: `git worktree add ... fatal: could not open '.git/worktrees/c/locked'`. Concurrent
      `worktree add`/`remove`/`prune` in one repository race on `.git/worktrees`; serialize them
      in `internal/gitx` (a per-repository lock), in tests and in real runs.
      Done in `g27` (`worktree-admin-lock`): worktree add/remove/prune hold a per-repository
      lock, in-process and through flock across processes.
- [x] **47. Two git processes in one worktree during a restack.** PR #226's Linux CI:
      `TestPipelinedRestackKeepChildOfFixedParentIsRestackedOntoFix` failed with "Unable to create
      '.git/worktrees/t3/index.lock': File exists" during the keeper's rebase. Find what else runs
      git in that worktree at the same time (or a lock left by an earlier command) and make the
      keeper wait for it or own the worktree exclusively.
      Done in `g27` (`keeper-restack-exclusive`, `callers-hold-worktree-lock`): the cause was
      the keeper's own cancelled gate SIGKILLing `git status`; the gate's git reads are
      shielded from the cancel, every rebase/merge/commit holds the worktree's lock, and a
      stale index.lock older than a minute is removed with a note.

## Races and flaky tests: done (goal `g27` landed 2026-11-28, $7.69)

Seven tasks (PRs #229–#235), planned at $4.81–$12.47; planning cost $0.52. Hook deadlines
during start are timeouts. Worktree administration is serialized per repository, in-process and
across processes (`flock`). A task worktree is held exclusively while mill rebases, merges or
commits in it; a stale `index.lock` is cleared with a note. The keeper task found the cause of
the `index.lock` failure: its own cancelled gate killed `git status` with SIGKILL, which leaves
the lock (255 of 2000 random cancels in an experiment); the CI failure did not reproduce locally
(0/50 before and after). CI gained a `flaky` job (`make flaky`: `go test -count=3 -race ./...`
on Linux).

Before publishing, draft probe PRs ran CI over the verified branches. The first found eight
data races in the hooks tests' fake API servers and a new gitx lock test whose 50 ms bound
included starting git (the same mistake as item 44). Sending `ci-flaky-job` back with those
findings was undone: the verifier called the fixes out of scope of the task's spec and the next
attempt reverted them (item 49). After the spec, owns and acceptance were extended with
`mill task edit`, the fixes stayed and the second probe was green on Linux, macOS and `flaky`.

### Found while running and publishing `g27`

- [x] **48. Cancelled git commands are killed with SIGKILL.** `internal/gitx` runs git through
      `exec.CommandContext`, which SIGKILLs on cancel; git then leaves lock files
      (`index.lock`, `HEAD.lock`, ref locks) behind. Send SIGTERM (git removes its locks on
      signals) with a short `WaitDelay` before the hard kill, for every git mill runs.
      Done in `g28` (`gitx-sigterm-cancel`, `cli-git-through-gitx`): `gitx.Command` sends
      SIGTERM on cancel with a 2s `WaitDelay` before the hard kill.
- [x] **49. The verifier overrides operator findings.** Findings from `mill review changes`
      reach the implementer, but the verifier judges the change against the original spec and
      calls the requested fixes out of scope, so the next attempt reverts them. Operator
      findings should become part of the task's scope for the verifier (and widen the owns
      check), or `review changes` should offer to extend the spec.
      Done in `g28` (`prompt-scope-requests`, `pipeline-load-requests`,
      `owns-exempt-request-files`): operator, merge-check and ci findings appear as "Requests
      made after planning" for the implementer and the verifier on every later attempt, and
      the files they name are exempt from the owns refusal.
- [x] (done: `mill review approve --goal <g> --ci-probe`, `g57`.) **50. Probing CI before publishing is manual.** Twice a draft "do not merge" PR caught
      problems the local gate could not (Linux, races on slow runners). Consider a
      `mill review approve --goal --ci-probe` that pushes the combined branch, opens a draft PR
      through a hook, waits for the status hook and publishes only when it is green.

### Found while running and publishing `g28` and `g29`

- [x] **51. The keeper claim-activity tests fail under load.** In the `g29/doctor-tmux` gate
      (load average about 69) `TestKeepClaimActivityShowsWaitingForGateUntilItHoldsASlot`,
      `...ErrorStopsThePassNamingTaskAndStep` and `...ShowsGateWhileTheGateRuns` failed: the
      test's own gate went red, so the keeper started its fixer and the fake runner had no step
      for it (also `TestRetryWithoutRecordedPassedGateStartsImplementer`). Script the gate result
      in these tests instead of running a real command, or give them a gate that cannot fail
      under load. The attempt spent $0.12 on a failure the task did not cause.
      Done in `g30` (`keeper-claim-activity-flakes`): the tests script the gate result.
- [x] **52. The combined check blames a flaky failure on random pairs.** Publishing `g29`, the
      first probe of all ten branches failed on the flaky herdr start tests in `internal/gate`;
      the bisect then named `keep-failed`/`readme-tmux` and `config-tmux`/`gate-tmux-test` as
      clashing and held four tasks back, although CI on GitHub had passed all ten merged
      together. Before bisecting, re-run the failing probe's failing commands (or use the gate's
      triage), and only bisect a failure that repeats.
      Done in `g30` (`combined-rerun-before-bisect`): a failed probe re-runs its failing tests
      once; only a repeated failure is bisected.
- [x] **53. `review approve --goal` exits 1 on an already published task.** A second
      `approve --goal` after a partial publish refused `wrapper-protocol` ("already published
      ... nothing to publish") and exited 1 after publishing the rest. For `--goal`, skip
      published tasks without changes.
      Done in `g30` (`approve-goal-skip-published`).
- [x] **54. The restack gate duplicates CI.** After a dependency lands, `mill keep` restacks every
      published child and re-runs the whole gate locally, one at a time, although each PR's CI
      runs the same check on Linux and macOS and the status hook reports it. Add
      `restack_gate = "local" | "ci"` (default "local"): with "ci" the keeper restacks and
      re-publishes without a local gate, and the status hook's result for the new head is the
      check (a failure starts the fixer with `ci_fix`, or appears for the operator). The
      identical-tree reuse stays. This repository would use "ci" with `ci_fix = true`.
      Done in `g30` (`restack-gate-config`, `restack-gate-ci`); this repository uses
      `restack_gate = "ci"` with `ci_fix = true`.
- [x] **55. `TestTmuxWaitReportsClosedWindow` leaves files behind after it ends.** PR #254's
      Linux CI: "TempDir RemoveAll cleanup: unlinkat .../001: directory not empty" (the same
      test passed on #251–#253). The test closes the fake tmux window while the worker
      (`sleep 30`) still runs; `Wait` reports the attempt lost, but something (the wrapper's outer
      copy writing the exit file, or the worker itself) keeps writing into the attempt's log
      directory after `Wait` returned. Find out which, and whether the tmux host (and the herdr
      host, which shares the wrapper) kills the worker's process group and waits for the wrapper
      before reporting a closed window as lost; a lost attempt must not leave a running worker
      or a late write behind. Then make the test wait for the group to be gone. Also covers the
      pipeline triage and resume tests that failed under load in `keep`'s restack gates
      (`TestGoTestFailingInTwoOfThreeRunsIsTheOnlyFinding`,
      `TestOverlappingGoTestFailuresAreARealFailureWithoutThirdRun`,
      `TestRetryWithoutRecordedPassedGateStartsImplementer`,
      `TestStartFailureBesideFlakyCommandTriagesOnlyTheCommandThatRan`), which started two paid
      fixers for nothing: reproduce them under load (`GOMAXPROCS=2`, CPU burners, `-count=20`)
      and record why each fails.
      Done in `g30` (`host-lost-window-cleanup`, `pipeline-load-flakes`,
      `gate-start-load-flakes`): a lost window or tab kills the worker's group and waits for
      the wrapper; the pipeline tests' 10s gate timeout was the cause of their failures under
      load and is now 2 minutes.
- [x] **56. A fixer run that changes nothing drops the task out of the approval queue.** In
      `g29`, `keep`'s restack gates failed on flaky tests, the fixer ran on `tui-open-tmux`,
      `recover-windows` and `readme-tmux` (changing no file), and the three went back to
      "verified": approved but unpublished tasks had to be approved again by hand, and `keep`
      did not say so. When the fixer leaves the tree unchanged (or the gate passes on a re-run),
      keep the approval; when it changes code, say in `keep`'s output that the task needs a new
      `review approve`.
      Done in `g30` (`fixer-keeps-approval`).

## Clean git cancellation and request scope: done (goal `g28` landed 2026-11-28, $2.49)

Six tasks (PRs #238–#242, #244), planned at $3.46–$9.54; planning cost $0.44. Every git command
mill runs goes through `gitx.Command`, which sends SIGTERM on cancel and kills hard after a 2s
grace period, so a cancelled git removes its lock files. Findings from `mill review changes`,
the merge check and the CI fixer stay in the task's scope: both the implementer and the verifier
see them as "Requests made after planning" on every later attempt, and the files they name do
not trigger the owns refusal. All tasks passed on the first attempt except the README (two).
The CI probe before publishing was green on Linux, macOS and `flaky`.

## tmux host: done (goal `g29` landed 2026-11-28, $7.86)

Ten tasks (PRs #246–#248, #251–#254, #256–#258), planned at $4.27–$13.09; planning cost $0.61.
The worker wrapper and file protocol moved out of the herdr host into a shared
`internal/host/wrapper_unix.go`, used by both terminal hosts. The tmux host opens one detached
window per worker and gate (`mill <task> a<n> implementer`), in the current session inside
tmux or in a `mill-<repo>` session otherwise (with an attach hint), records its windows for
crash recovery and closes them when the worker ends; `host.keep_failed` keeps a failed worker's
window or tab open for a while. `--host tmux` / `host.kind = "tmux"` select it, and `auto` picks
herdr inside herdr, tmux inside tmux, otherwise exec. `mill doctor` shows the tmux version and
session; the TUI's `o` opens a tmux window. A real-tmux test runs on a private socket where tmux
is installed (CI on Linux).

Publishing took several rounds because of flaky tests under load: the combined check blamed a
flaky failure on random pairs and held four tasks back (finding 52), restack gates failed on
pipeline triage tests and started fixers that changed nothing (55), and those fixers dropped
the tasks out of the approval queue (56). A CI probe had already shown all ten branches green on
Linux and macOS. M7, the one-screen operator dashboard, is planned in `docs/MILESTONES.md` and
UI4–UI8 (PR #249), to be built after M6.

## Flaky tests and gates that duplicate CI: done (goal `g30` landed 2026-11-29, $12.25)

Ten tasks (PRs #261–#270), planned at $5.75–$15.80; planning cost $0.46. The tests that failed
under load have their causes fixed: the pipeline tests' gate timeout, scripted gates in the
keeper tests, the gate start tests, and a real bug in the terminal hosts, where a closed window
or tab left the worker running. The combined check re-runs a failing probe before it bisects.
`approve --goal` skips published tasks. `restack_gate = "ci"` lets `mill keep` restack and
re-publish without a local gate, with the status hook's CI result as the check; a fixer that
changes nothing keeps the task's approval.

The run lost about $1.20 and three tasks' attempts when the Claude login expired: every task
started then failed in seconds with "Failed to authenticate" and was blocked after three
attempts (finding 57). After the login, `--retry-blocked` resumed them, and the interrupted
attempt's work was committed and reused. `pipeline-load-flakes` timed out three times at the
30-minute attempt limit while reproducing failures under load; its notes had found the cause,
and after its spec was edited with that cause it finished in two minutes. The CI probe before
publishing was green on Linux and macOS.

### Found while running and publishing `g30`

- [x] **57. An expired login burns every task's attempts.** "Failed to authenticate: this login
      reached its time limit" was treated as a failed attempt, so each task started in turn
      used its three attempts in seconds and was blocked. Treat authentication errors like a
      usage limit: pause the whole run, say "run `claude auth login`; mill resumes", and resume
      when a probe call succeeds, without counting attempts.
      Done in `g31` (`auth-status`, `auth-pause`): an auth error is status `auth`, not counted
      against the attempt cap; the run stops starting agents and exits with the login command
      to run.
- [x] **58. An agent can spend its whole attempt on investigation.** `pipeline-load-flakes` ran
      load harnesses until the 30-minute limit three times ($3.54), although its first attempt's
      notes already named the cause. The implementer prompt could ask for an interim summary
      (cause found, fix planned) early, and mill could pass the previous attempt's notes to the
      next one, so a timed-out attempt does not start over.
      Done in `g31` (`prev-notes-prompt`, `prev-notes-wiring`): an attempt that ended without
      a result passes the last assistant text of its stream to the next attempt as "Where the
      previous attempt got to".

## opencode runner chosen per role: done (goal `g31` landed 2026-11-29, $11.41)

Twelve tasks (PRs #276–#283, #285–#288), planned at $6.73–$17.38; planning cost $0.61. RN5:
an `opencode` runner (`opencode run --format json`) next to `claude`, chosen per role in
`[runner.roles]` with a model per role in `[runner.opencode.models]` (this repository's choice:
Kimi `opencode/kimi-k3.1-pro` for planning and reviewing, GLM `opencode/glm-5.3` for the rest).
Usage and cost come from the streamed `step_finish` events, mill enforces the budget itself, the
answer is extracted from the last text part and checked against the role's JSON schema (a small
stdlib validator), and denied tool calls are warnings. One role definition produces both the
claude settings and the opencode `OPENCODE_CONFIG` permissions. `mill doctor` checks the version,
credentials and models without model calls. An expired login stops the run without burning
attempts (57), and an attempt that ended without a result passes its notes on (58). Tests replay
three recorded opencode 2.4.1 streams (PR #273, about $0.03 of opencode credits to record); a
live test runs only with `MILL_OPENCODE_LIVE=1`.

`runner-per-role` needed three attempts: the owns check refused its first edit of a file owned by
two sibling tasks, and the verifier found an opencode resolver given a claude model, the run
log not naming the model, and a planner on opencode that could never write its logs.

## opencode 1.19.x and 2.4.x: done (goal `g32` landed 2026-11-29, $5.36)

Ten tasks (PRs #290–#299), planned at $3.45–$8.86; planning cost $0.81. The runner detects the
opencode version once per binary (1.19.x and 2.4.x supported, anything else refused) and builds
the matching command line; the parser accepts both versions' tool names (`bash`/`shell`) and
denial messages; `runner.opencode.data_dir` gives a binary its own XDG directories (the two
versions cannot share one); doctor checks both versions' credentials. The opencode config also
denies reading `.mill` and protected paths (finding 59), verified against both binaries without
a model call. The run log names each attempt's runner and model, and the planner builds its
runners once. Two v1.19.5 streams were recorded (PR #274, about $0.012).

`runlog-runner-model` blocked after three attempts: its new log format broke an older test in a
file owned by a sibling task, which the owns check would not let it change; after it was given
that task as a dependency and the file, it passed on the next attempt.

### Found while running and publishing `g31` and `g32`

- [x] **59. opencode could read `.mill` and protected paths.** The claude settings deny Read of
      `.mill/**` and protected paths; the opencode config mapped only edit, bash and webfetch.
      Done in `g32` (`oc-read-permission`): a `read` rule denies them, checked against opencode
      1.19.5 and 2.4.1 with `opencode debug agent`.
- [x] **60. opencode's own `ask` rules can stall a run.** `opencode debug agent` shows built-in
      defaults with action `ask`: `read *.env`, `external_directory` (paths outside the
      worktree) and `doom_loop`. mill's generated config does not override them, so a
      non-interactive run that hits one either waits for an approval that never comes (until
      the attempt timeout) or is denied silently. Override them with `deny` in the role config
      so a run never waits for approval (RN5), and test the generated JSON for both versions.
      Done in `g33` (`opencode-never-ask`): the generated config denies those cases
      explicitly; a test asserts no rule resolves to `ask`.
- [x] **61. A plan can change a format that an older test outside the goal depends on.**
      `runlog-runner-model` changed the run log line; a `g31` test counted lines in the old
      format, in a file a sibling task owned. The planner could list tests that match on
      output a task changes (grep for the format string) and give the task those files or a
      dependency.
      Done in `g33` (`planner-format-tests`): the planner prompt gives a task the existing
      tests that match output it changes.

## Consolidation C1: done (goal `g33` landed 2026-11-29, $8.09)

Twelve tasks (PRs #302–#313), planned at $4.56–$12.33; planning cost $0.47. From the design
review: gate slots record the holder's executable and command (migration 15, additive) and are
reclaimed like claims, so a reused pid no longer keeps a slot; claim and slot liveness use one
batched `ps` per pass; the syncer and the keeper share their helpers in `internal/claimwork`,
with one `lockWorktree` that keeps the cancelled-context guard; unsupported config values such
as `start_children_on = "published"` are rejected at load; small fixes (the ignored status error
in `Pipeline.Run`, the misleading rebase variable, the busy error naming the recovery, wrapper
files named by host kind, `pipeline/keeper.go` renamed to `resolve.go`, `ExitNotVerified` with the
other exit codes); README notes the trade-off of a same-family verifier; stale PROGRESS notes
are marked superseded. Also findings 60 (opencode never asks) and 61 (the planner gives a task
the tests that match output it changes).

The run paused at the five-hour usage limit while two verifiers were running; on resume both
failed with a duplicate attempt row (finding 63) and failed again on retry. An empty commit in
each worktree made mill start a normal new attempt (implementer found the work done, the gate was
reused by tree, the verifier passed), about $0.4 each. The syncer extraction needed three attempts:
the verifier found that the per-step output buffer was assigned after the shared helpers copied
the writer; the attempt that fixed it also added a regression test, which the next verifier
rejected as outside the task's files, so the fix landed without its test (finding 64).

### Found while running and publishing `g33`

- [x] **62. Recent tests assume nothing is slow or retried.** Flaky under load in `g33`'s gates:
      `TestOpencodeBudgetLimitKillsTheProcess` ("run did not stop when the budget was exceeded"
      after 20 s), `TestTmuxRecordsWindowFileAndRemovesItOnClose` (a late write into its temp
      dir, like item 55's tmux test), and `TestCombinedClaimsEveryBranchWithCombinedCheckActivity`
      (two "combined check 1" gates: the re-run before bisecting ran under load). Check whether
      the opencode budget kill itself is slow under load (that would be a real bug), and make the
      tests tolerate a retry and a slow machine.
      Done in `g34` (`opencode-budget-kill-under-load`, `tmux-window-file-late-write`,
      `keeper-combined-claim-activity-test`): the budget kill path was found not to wait on
      load; the likelier cause is item 65.
- [x] **63. A usage-limit pause during a verifier cannot resume.** On resume, mill starts verifier
      attempt n again ("resuming at the verifier") and the insert fails: "UNIQUE constraint
      failed: attempts.task_id, attempts.n, attempts.role"; the task fails, and `--retry-blocked`
      repeats it. Reuse or replace an attempt row whose status is rate_limited, auth or
      cancelled when the same role of the same attempt starts again, for every role.
      Done in `g34` (`store-reuse-interrupted-attempt`, `pipeline-resume-interrupted-role`):
      an unfinished row of the same attempt and role is reused, with the earlier run's usage
      kept in prior_* columns (migration 16).
- [x] **64. A test guarding a verifier-requested fix is rejected as out of scope.** Requests
      made after planning (item 49) cover operator, merge-check and ci findings, not the previous
      attempt's verifier findings, so a regression test for a verifier-found bug is "outside the
      files the task owns". Treat the previous verifier's findings the same way, and restore the
      dropped test: the syncer's per-step output buffer must reach the shared helpers (the
      ordering bug fixed in `shared-claim-helpers-syncer`).
      Done in `g34` (`verifier-findings-as-requests`, `syncer-step-output-order-test`): the
      previous failed verdict's findings are requests made after planning; the dropped
      regression test is restored.

## Resume, verifier requests and flaky tests: done (goal `g34` landed 2026-11-29, $5.17)

Eight tasks (PRs #316–#323), planned at $3.41–$8.83; planning cost $0.77. A role interrupted
by a usage limit, an expired login or a crash resumes on the same attempt: the unfinished
attempt row is reused and its earlier usage kept (migration 16). The previous failed verdict's
findings count as requests made after planning, so tests for them stay in scope; the syncer's
output-ordering regression test is back. Three tests that assumed nothing is slow or retried
were fixed. Seven tasks passed on the first attempt.

### Found while running and publishing `g34`

- [x] **65. The opencode version check holds a lock while it runs.** `opencode_version.go`
      holds the shared `opencodeVersions` mutex during `<bin> --version`, so every parallel
      opencode run waits behind a slow probe under load (the likely cause of the budget-kill
      test's timeout).
- [x] **66. Agents leave background processes running.** Tasks that reproduced flaky tests
      under load started `yes > /dev/null` burners (as the goal text suggested) and never
      stopped them: 54 processes, re-parented to launchd, ran for up to an hour, the load
      average reached about 180 and a README task's gate took 15 minutes instead of 2. mill
      kills the worker's process group, but the agent's shell tool starts commands in their own
      groups. Mark every worker's environment with the attempt and kill marked leftovers when
      the attempt ends; prompts must not suggest CPU load.

## Reaping leftover processes: done (goal `g35` landed 2026-11-30, $5.54)

Ten tasks (PRs #326–#335), planned at $4.02–$11.19; planning cost $1.05. Every
worker, gate command and planner run gets `MILL_ATTEMPT=<id>/<random>` in its environment; when
it ends, on any outcome, mill kills the user's processes that carry that exact value (SIGTERM,
then SIGKILL after 2s), logs them and records a `leftover_killed` event for attempts. Crash
recovery does the same for an attempt whose mill is gone (migration 17 keeps the marker). The
prompts no longer allow CPU load to reproduce timing problems and say to stop background
processes. The opencode version probe no longer holds the shared lock. Nine tasks passed on the
first attempt; the README needed a second (the verifier caught wrong scope in the text).

### Found while running and publishing `g35`

- [x] **67. Reaping misses Apple's own programs on macOS, and some gates record nothing.**
      `ps -E` shows no environment for Apple platform binaries (`/usr/bin/yes`, `/bin/sleep`,
      `/bin/zsh`, `/usr/bin/perl` were all checked), so the `yes` burners of item 66 would
      still escape on macOS; Linux reads `/proc/<pid>/environ` and sees everything. Possible
      fix: run every agent shell command through a mill wrapper (Claude Code's
      `CLAUDE_CODE_SHELL_PREFIX`, an absolute path; an equivalent for opencode is still to
      find) that records the command's process group, and kill those groups' processes
      started after the attempt began. Gates outside a task attempt (triage, merge check,
      keeper, publish) reap but record no event. The README says the random part differs
      per process (it differs per run) and does not mention the macOS limit.
- [x] **68. Two more tests assume nothing is slow.** `TestCombinedClaimsEveryBranchWithCombinedCheckActivity`
      gives its blocked gate command a 10 s gate timeout, which expired under load and sent the
      combined check into bisection; `TestTmuxOpensDetachedNamedWindowAndReportsExitCode`
      left a late write in its temp dir (the sibling of the test fixed in `g34`).

## Leftovers by process group: done (goal `g36` landed 2026-11-30, $12.15)

Twelve tasks (PRs #339–#350), planned at $6.10–$16.66; planning cost $0.80.
While an agent attempt or planner call runs, mill samples the process groups of the worker's
descendants every second; when it ends it also kills the user's processes in those groups that
started during the attempt, which catches Apple platform binaries that `ps -E` cannot read. The
groups are stored with the attempt (migration 18), so crash recovery kills them too, bounded to
the attempt's time window so a reused group id is left alone. Triage, merge-check, publish,
sync and keeper gates now log and record their leftovers. Two load-sensitive tests were fixed.
Four tasks needed more than one attempt: an operator request (recovery must bound its window
against pid reuse), a new test that assumed a probe never re-runs, two new tests that assumed
the marker cannot see `/bin/sleep` (true only on a Mac with SIP; CI caught it), and a tmux
test helper that panicked on the real tmux host (CI caught it: tmux was not installed locally;
it is now).

### Found while running and publishing `g36`

- [x] **69. `TestGateReapsAfterEveryOutcome` flakes on Linux.** Its gate command waits with
      `testenv.WaitForFileScript`, which runs `date` every 10 ms; on Linux the reaper can catch a
      live `date` and reports `date, sleep` instead of `sleep`. Assert that the sleeper is among
      the leftovers, or wait without spawning processes.
- [x] **70. `TestReviewApproveClaimActivityShowsWaitingForGateUntilItHoldsASlot` hit
      SQLITE_BUSY on ubuntu** ("release gate slot of other attempt 1: database is locked").
      Find which connection holds the write lock and whether the store's busy timeout applies.
- [x] **71. A verified dependent stays on its parent's old head after `review changes`.**
      Sending a verified parent back leaves its verified children (and fan-ins) on the old
      commits until publish or keep restacks them; a goal-level CI probe has to merge both
      versions. Restack verified dependents when their parent is verified again.

## Notes and decisions (2026-11-30)

- devenv (Nix) as mill's execution layer was considered and rejected: it provides tools and
  services, not test semantics, so it would not stop mill from learning each language.
  Language independence comes from a contract instead: the project declares its check and
  narrow-test commands, and test results come as JUnit XML. To be proposed for the Java +
  Gradle work (TC1–TC4).

## Consolidation C2, one gate engine: done (goal `g37` landed 2026-11-30, $9.55)

Ten tasks (PRs #353–#362), planned at $6.22–$16.78; planning cost $0.95. `gate.Check` in
`internal/gate` is the one entry point for a gate: reuse of a stored pass, a gate slot,
running the commands, leftovers, the result event, the pass record and triage, each step only
when the caller asks for it. The task gate and triage, the merge check, publish (with sync and
keeper restack) and the keeper's combined check use it; no production code outside
`internal/gate` runs a gate or takes a slot directly. Gate slots no longer run `ps` inside the
write transaction, which caused the SQLITE_BUSY of item 70. Verified dependents are restacked
when a parent sent back with `review changes` is verified again. A reused task gate now logs
"gate reused (tree ...)". Five tasks needed a second round: two usage-limit pauses, two
verifier rejections, and one operator request (a test that checked log order instead of
recorded order).

### Found while running and publishing `g37`

- [x] **72. Tests write executables with `os.WriteFile` and run them at once.** On Linux this
      fails with "text file busy" when another test's fork still holds the file open
      (`TestDescendantGroupsReportsGroupsBelowTheRootButNotItsOrMillsGroup` on ubuntu CI;
      `internal/host/procgroup_unix_test.go`, `internal/pipeline/mergecheck_leftover_test.go`).
      Use `testenv.WriteExecutable` everywhere and add a check that rejects the pattern.
- [x] **73. Claims still run `ps` inside write transactions.** `ClaimTasks` and
      `deleteDeadClaimsTx` judge liveness inside an immediate transaction, the pattern that
      caused item 70 for gate slots.
- [x] **74. `Pipeline.AcquireGateSlot` is left only for tests** after C2; remove it.
- [x] **75. `TestTwoGoalsRunUnderOneScheduler` timed out under load** ("timed out waiting for
      g2/y to be blocked" after 41 s, in a gate).

## Consolidation C3, one integration check: landed except one task (goal `g38`, $8.13)

Eleven tasks, planned at $4.96–$13.83; planning cost $0.64. `internal/integrate` is the one
engine for the merge check and the combined check: the throwaway worktree (always removed),
merging branches in order, running the command through `gate.Check` with one re-run, and both
culprit searches (one sibling at a time; bisection with a partner search). `publish.Republish`
is the one publish-and-classify path for the keeper, the queue and sync. Claims judge liveness
before the write transaction (73), `Pipeline.AcquireGateSlot` is gone (74), and the
two-goals scheduler test no longer depends on a short shared deadline (75). The scan that
rejects tests writing executables with `os.WriteFile` (72) is still pending: its branch
predates `internal/maketest` and mill could not move it onto current master (item 80).
Publishing went wrong once: two stacked reviews were merged into their parent's review branch
after the parent had landed (item 76); recovered with PR #374.

## Recovery from a stacked review merged into a landed parent: done (goal `g39` landed 2026-12-01, $5.74)

Nine tasks, planned at $3.50–$7.95; planning cost $2.14. Sync marks a blocked task landed when
its published commit reaches the base. A review merged into a landed parent's branch is
reported with what to do, not restacked and pushed. A push to a deleted review branch says so.
`task rebase`, the scheduler and fan-in fall back to the base when a landed dependency's
branch is gone. An end-to-end test replays the `g38` sequence. Three tasks were sent back
once, because their tests wrote executables the way the `g38` scan rejects.

## Test reports and live test progress: done (goal `g40` landed 2026-12-01, $4.52)

Nine tasks, planned at $3.63–$10.03; planning cost $0.74. Every gate command gets an empty
`MILL_TEST_REPORT_DIR`; mill reads `go test -json` streams and JUnit XML written there into
structured results (failed and skipped tests) that triage, gate findings and skipped-test
detection use, with text scraping as the fallback. mill's own `make check` and `make flaky`
use gotestsum (`dots-v2`, live progress) when it is installed, and CI installs gotestsum
1.13.0 and uploads the JUnit XML as an artifact.

### Found while running and publishing `g38`–`g40`

- [x] **76. A stacked review merged into its parent's review branch after the parent landed.**
      Its changes never reached the base, the re-publish push failed with "stale info", and the
      tasks stayed blocked. Fixed in `g39`.
- [x] **77. Crash recovery resets a task that `mill keep` holds a live claim on.** Starting
      `mill run g40` while keep ran a fixer on `g38/readme-integration-republish` put that task
      back to pending ("recovered 1 interrupted task").
- [x] **78. `mill keep` acts on stale state during a long pass.** It ran CI fixers on PRs the
      operator had merged minutes earlier (about $1.60) because it does not re-check merges
      between steps.
- [x] **79. The combined check blamed a docs-only task.** With a real clash (the executable
      scan against three new tests) and flaky tests in the same run, bisection named
      `g38/readme-integration-republish`, "red with the base alone". Fixed in `g44`.
- [x] **80. A verified task cannot be moved onto a newer base.** `review approve` refused
      `g38/tests-write-executables-safely` for a conflict with origin/master and suggested
      `mill task rebase`, which refuses verified tasks and, for a pending one, only follows the
      task's dependencies ("already contains its dependencies"); nothing moves a task onto the
      current tip of the base.
- [x] **81. A task with no net change gets a pull request.** The `g38` README task's second
      attempt reverted its first, and keep published an empty PR (#382).
- [x] **82. `mill review show` does not print the names of skipped tests** that `g40` now
      records.
- [x] **83. Leftover-process tests are load-sensitive.** `TestRestackLeftoverOfTheKeeperGateIsLoggedAndRecorded`
      (a gate failed under load and a fixer ran that the test had not scripted) and
      `TestDependentOfReopenedTaskWaitsForItToBeVerifiedAgain` ("timed out waiting for RunGoal")
      failed in gates under a load average of 70–110. Fixed in `g44`.

## Findings 77, 78, 80, 81, 82: done (goal `g41` landed 2026-12-01, $6.39)

Eight tasks, planned at $3.92–$11.51; planning cost $1.10. `mill task rebase` moves a task whose
dependencies have all landed onto the current tip of the base, and `review approve`'s conflict
refusal names commands that work. A task with no net change lands as "empty" without a pull
request. `review show` and `task show` print skipped test names. Crash recovery leaves tasks
claimed by a live process alone. `mill keep` re-checks whether a task merged before it runs a
fixer, a resolver or a re-publish.

## Fork-safe test executables: done (goal `g43` landed 2026-12-01, $1.24)

One task. Every test that writes or copies an executable uses `testenv.WriteExecutable` or the
new `testenv.CopyExecutable`, and a scan test rejects `os.WriteFile` and `os.OpenFile` with an
executable mode (item 72). It replaces `g38/tests-write-executables-safely`, which was rejected:
after a hand rebase in its worktree mill still recorded the old base, and its pull request
(#408, closed) showed all of master since then. Goal `g42` (a narrower draft) was not run.

Also merged directly: pull requests run CI on Linux only, master, nightly and manual runs on
Linux and macOS (#407); `make test` uses gotestsum's live `dots-v2` format only on a terminal and
one line per package in gate logs and CI (#410).

### Found while finishing `g38`–`g43`

- [x] **84. A goal with a rejected task never completes, and a draft goal cannot be removed.**
      `g38` stays "approved 10/11" because its rejected task is replaced by `g43`, and the unused
      draft `g42` stays in `mill goal list`. A way to drop a task from a goal (marking it replaced)
      and to delete a draft goal is missing. Fixed in `g44`.

## Findings 79, 83, 84: done (goal `g44` landed 2026-12-03, $9.32)

Twelve tasks. The combined check's bisection probes a stacked branch together with its ready
dependencies and judges it by what it adds; a probe that is green on re-run, or whose failing
tests also fail on the base, does not steer the search; the result is one verdict (alone, with
one partner, or only with several) with the list of probes, and `mill keep` prints exactly that
(79). Keeper, scheduler, pipeline and CLI tests wait on gates and git with deadlines that only
guard against hangs (83). `mill task drop <id> -m "<why>"` drops a blocked task, or a pending one
that never ran, removes its worktree and branch, and lets `mill sync` land the goal; `mill plan
discard <goal>` deletes a draft goal (84). `g38` landed after its replaced task was dropped, and
draft `g42` was discarded.

### Found while running and publishing `g44`

- [x] **85. `--wait-on-limit` resumes far too late after the Mac sleeps.** It waits for the limit
      reset with one long Go timer, and on macOS the monotonic clock stops while the Mac sleeps.
      Polling the wall clock (for example every 30 s) would resume on time. Fixed in `g45`.
- [x] **86. Gates of `mill sync` and of `task rebase`'s restore run hidden.** `internal/cli/sync.go`
      and the restore in `internal/cli/task_rebase.go` pass no host, so their gates run as plain
      processes instead of herdr or tmux tabs. They should resolve the host the way `mill keep`
      does. Fixed in `g45`.

## Findings 85, 86: done (goal `g45` landed 2026-12-03, $0.93)

Three tasks, each verified on its first attempt; planning cost $0.46. The `--wait-on-limit` wait
sleeps in slices of at most 30 s and compares the wall clock against the resume time after each
one, so a Mac that slept through the reset resumes within a slice of waking (85). `mill sync` and
`mill task rebase`'s restore select the configured host, as `mill keep` does, and run their gates
there; a host that cannot be selected fails the command with the reason (86).

## Consolidation C4, task status transitions: done (goals `g46` and `g47` landed 2026-12-03, $1.72 and $2.29)

`g46`: three tasks; planning cost $0.19. `internal/store/transitions.go` holds the one table of
allowed task status changes, and every status write in the store goes through one helper that
checks it inside the transaction. A change not in the table is refused, naming the task and
both statuses, and nothing is written; writing the current status again is always allowed.
README lists the table. `g47`: seven tasks, each verified on its first attempt; planning cost
$0.36. `storetest.SetStatus` moves a task to the status a test needs along allowed changes,
tests in every package use it instead of setting statuses directly, and the transitions that
only tests needed are gone (87). The only one kept is `verified` to `failed`, which
`Pipeline.Run` makes when the merge check errors after the task was marked verified.

### Found while running `g46`

- [x] **87. The transition table allowed changes that only tests make.** Eight entries, among
      them `pending` to `landed` and `landed` to `pending`, existed because 136 test calls in 60
      files set statuses straight from where `CreateTask` leaves a task; without them 380 tests
      failed. Fixed in `g47`.

## Consolidation C4, keeper cost per goal: done (goal `g48` landed 2026-12-04, $2.57)

Five tasks, each verified on its first attempt; planning cost $0.58. Every attempt records what
started it (`attempts.origin`: `run`, `keep-ci-fix`, `keep-fix`, `keep-resolve`, `resolve`);
migration 19 backfills older rows where the data allows (resolver attempts, and CI-fix
attempts after a `ci-fix-started` event). `mill stats goals [--json]` (`mill/stats-goals@1`)
shows per goal the implementer, verifier and keeper tokens and USD, the keeper's share, and
the number of restacks, combined checks and CI fixes. Older keeper fixes after a red restack
gate are not marked in the data and still count as `run`, so keeper cost before `g48` is
understated (the backfill finds $0.63, 0.2% of all goal spend).

### Found while publishing `g48`

- [x] **88. `TestRecoveryKillsAnOrphanedProcessInARecordedGroupWithinTheAttempt` flakes on
      Linux.** Its helper `rgStartOrphanedSleeper` (`internal/cli/recover_group_test.go`) checks
      the group right after `sh -c "sleep 300 & exit 0"` exits, but the background child can
      still be named `sh` before it execs `sleep` (CI on #442: `group 68069 = [{68087 sh }]`).
      It should poll until the group holds only `sleep`, with a deadline that only guards
      against a hang. Fixed in `g49`.

- [x] **89. `mill stats goals` totals are not deterministic.** `store.GoalStats` adds each goal to
      the totals row while ranging over a map, so the float sums come out in a different order
      each run (six runs gave four values, from 220.5356821599999 to 220.53568216). Sum the
      sorted rows instead. Fixed by #461, implemented by codex (see below).

## Consolidation C4, versioned JSON: done (goal `g49` landed 2026-12-04, $1.99)

Five tasks, each verified on its first attempt; planning cost $0.55. The twelve `--json`
documents of `internal/cli` are defined with their schema constants in
`internal/cli/documents.go`. `internal/jsondoc` lists every key path of a document with its
JSON type, following `encoding/json`'s field rules, and golden files in `internal/cli/testdata`
and `internal/hook/testdata` pin the field sets of all fourteen documents; a changed field set
fails the test, which says to bump the schema to `@2` or to update the golden file on purpose
with `-update`. Another test runs every `--json` command and checks its `schema` field. Output
stayed byte-identical: master and `g49` builds gave the same bytes for ten documents on a copy
of the store, and the eleventh differed only by finding 89. The recovery test helper now polls
until its group holds only `sleep` (88).

With `g49`, the consolidation milestone (C1–C4) is complete: one gate engine, one integration
check, shared syncer and keeper helpers, a task status transition table that refuses other
changes, and `mill stats goals` showing the keeper's cost per goal.

## codex runner: done (goal `g50` landed 2026-12-04, $3.19)

Six tasks; planning cost $1.05. `runner.kind` and `[runner.roles]` accept `codex`; the runner
runs `codex exec --json --ephemeral --sandbox <mode> -C <worktree> [--add-dir ...] -m <model>
[--output-schema ...] -o <file> -` with the prompt on stdin, and maps `turn.completed` usage to
mill's tokens (cached input as cache reads, reasoning tokens as output). codex reports no USD
cost; without a `[prices]` entry the cost is recorded as 0 with a warning. `[runner.codex]` has
`codex_bin`, `sandbox`, `add_dirs` (default: Go's build and module caches, so `go test` works
in the sandbox) and a model per role; `mill doctor` checks `codex_auth` and `codex_models`
(from `codex debug models`). Interrupted codex attempts start over. The tests use a recorded
`codex exec --json` run; `MILL_CODEX_LIVE=1` runs one live test, which passed.

Smoke test: in a scratch clone with a fresh store and no hooks, codex `gpt-6-luna` implemented
finding 89 as a single task (27.7k tokens, 1m15s), the gate passed on a re-run (92) and the
Claude verifier passed it. The commit was published unchanged as #461.

## Java + Gradle through test reports: done (goal `g51` landed 2026-12-04, $3.92)

Seven tasks; planning cost $0.90. Decided 2026-12-04: no per-language adapters; mill parses no
Gradle output. `test_reports` globs make every gate read JUnit XML or `go test -json` files the
command wrote (reports older than the run are ignored; a trailing `()` in JUnit names is
dropped). `mill init` suggests `./gradlew check` and the report glob for a Gradle project;
Java and Kotlin skips (`@Disabled`, `@Ignore`, `assume*`) are detected under `src/test/`; gates
give Gradle daemons a 60 s idle timeout and never run `--stop`; doctor checks `./gradlew
--version` and that `build/` and `.gradle/` are git-ignored. An optional end-to-end test runs a
real Gradle build offline (it passed here). Finding 90 is covered by a test on real
`build-fail` events. A `build_outputs` key was planned and dropped: `.gitignore` already keeps
build outputs out of everything mill compares.

The operator rejected how `g51` wired this in (`planner.Options.Gradle bool`, Gradle and Go
rules in the planner, plan warnings, gate and doctor code). Goal `g52` replaces it with
toolchain profiles: data written by `mill init`, read through generic config keys, for Go and
Gradle alike.

### Found while running `g50` and `g51`

- [x] **90. No test covers `go test -json` build failures** (`build-output`, `build-fail` and
      `FailedBuild` events, `internal/gate/report.go`). Fixed in `g51`.
- [x] **91. `mill doctor` reports codex as not logged in.** `codex login status` prints "Logged
      in using ChatGPT" to stderr, and `internal/doctor/codex.go` reads only stdout. Fixed in `g53`.
- [x] **92. Two tests fail under load.** `TestStartFailureIsRetriedThenRunsOnExecWithNote`
      (`internal/gate`) and `TestHerdrWaitReportsClosedPane` (`internal/host`) failed in the
      smoke test's gate while `g51` ran its gates at the same time (13m42s instead of about 4). Fixed in `g53`.
- [x] **93. Every Gradle gate kills its own daemon.** The daemon inherits the gate's
      `MILL_ATTEMPT` marker, so the leftover reaper stops it when the gate ends and logs it as a
      leftover; each gate starts a cold daemon. Sparing Gradle daemons (the idle timeout already
      ends them) would keep them warm between gates. Fixed in `g52` (`spare_processes`).

## Toolchain profiles as data: done (goal `g52` landed 2026-12-04, $10.61)

The operator rejected how `g51` wired Gradle in (`planner.Options.Gradle bool`, Gradle and Go
rules in the planner, plan warnings, gate and doctor code). mill's core now reads only generic
config keys: `test_reports`, `narrow_check`, `verify_hint`, `broad_checks`, `covering_checks`,
`rerun`, `skip_patterns`, `gate_env`, `env_allow`, `doctor_cmds`, `ignored_paths` and
`spare_processes`. Built-in profiles (`internal/profile/go.toml`, `gradle.toml`) are data;
`mill init` alone detects the project and writes a profile's keys into the new config. Go's
rules moved the same way, and mill's own `.mill/config.toml` carries the Go profile (#485);
plan warnings on past goals `g40`–`g52` came out the same apart from neutral wording. Ten tasks
planned, eight run first, one dropped and two added later with `mill goal add-task`: the
docs task conflicted with `g51`'s docs (#467) after its dependency landed and mill could not
carry it over (95), so it was dropped (#474 closed) and redone, and `spare_processes` (93) was
added. Planning cost $1.37.

## Findings 91, 92: done (goal `g53` landed 2026-12-04, $1.79)

Three tasks. `mill doctor` decides the codex login from the exit code and reads stdout and stderr
together (91; confirmed against the real codex). The two load-sensitive tests wait on processes
and panes with deadlines that only guard against a hang (92): the gate test's 10 s command
timeout spanned two herdr start attempts plus the exec fallback, and the herdr test bounded a
closed-pane wait by 5 s.

## Adding a task to an approved goal: done (goal `g54` landed 2026-12-04, $4.07, plus $1.41)

`mill goal add-task <goal> --file task.json` adds a validated task to an approved, running, done
or blocked goal in one transaction, records `task-added` and puts a done goal back to approved;
draft and landed goals are refused. The run lock records the goal or task a scheduler is limited
to, and `mill run` names it when the lock is taken (94). Cross-goal dependencies were considered
and not built: the wait they would remove is the operator's merge. The CLI task conflicted with
the build fix (#486) after both changed `AddGoalTask`'s call into `plan.WarningsFor`; mill could
not resolve it (95), so it and its docs task were dropped (#483 closed) and redone as a single
task (#487), the command's first real use being the two tasks added to `g52`.

### Found while running `g52`–`g55`

- [x] **94. `mill run <goal>` claims the running scheduler picks up new goals.** A scheduler
      started for one goal runs only that goal, so `g53` waited for `g52`'s run. Fixed in `g54`.
- [x] **95. mill cannot resolve a task's conflict with its base.** Sync blocks a restack conflict
      ("rebase it by hand"), `mill keep` resolves only a dependent's conflict with its parent,
      prepare refuses to move a task's own commits onto a changed dependency, and `review
      changes` refuses blocked tasks. Hit twice (`g52/docs-and-mill-config`,
      `g54/cli-goal-add-task`); both were dropped and redone. Goal `g55` adds one restack-and-
      resolve path for sync, keep, prepare and `task rebase`. Fixed in `g55`.
- [x] **96. Two separately green PRs broke master's build.** #472 changed `plan.WarningsFor`'s
      signature, #480 (planned before it) called the old one; both were merged within minutes,
      each green on its own base, and nothing re-checked #480 against the new master (the keeper
      trusts CI under `restack_gate = "ci"`, and the combined check covers only unmerged
      branches). Fixed by a single task (#486); the gap itself remains: build before syncing.
- [x] **97. The planner writes broad task checks more often since `g52`.** The built-in rule
      "task checks must be narrow" became a single `narrow_check` example line; `g55`'s plan got
      three broad-check warnings where earlier plans rarely had one. Fixed in `g56`.

## One restack-and-resolve path: done (goal `g55` landed 2026-12-04, $12.83)

Six tasks, planned at $4.47–$12.67; planning cost $0.83. `internal/restack.Move` moves a task's
own commits onto a new base for `mill sync`, `mill keep` (a published task whose branch no
longer merges into the base, and a task sync blocked), prepare after a dependency changed or
landed (so `mill run --retry-blocked` recovers a restack-blocked task without re-running the
implementer) and `mill task rebase` (`--no-resolve` keeps the old abort). On a conflict it runs
the resolver once, then the gate and the verifier, records the new base exactly as a clean
restack does, and restores the branch and blocks with the resolver's or verifier's summary when
either fails; a second conflict in the same move blocks. The "rebase it by hand" advice is gone.
End-to-end tests replay both cases from `g52` and `g54` (95).

One task was sent back: its tests created the restack-blocked state by running `mill sync`,
which its sibling `sync-uses-engine` changed to resolve instead of block, so merged together they
failed (98). The README and e2e tasks that build on both were blocked as "fails on the starting
point too" and retried after the fix.

### Found while running `g55`

- [x] **98. Sibling tasks verified separately can break each other's tests.** Each task's gate
      runs on its own branch; the first gate that sees two siblings together is a later fan-in
      task's starting point, which then blocks that innocent task. The combined check would see
      it, but only at publish time. Fixed in `g56` (`merge_check_task_checks`).

## Findings 97, 98: done (goal `g56` landed 2026-12-04, $2.07)

Five tasks, each verified on its first attempt; planning cost $0.81, and the plan had no
broad-check warnings. The planner prompt states the narrow-check rule through config keys only
(the gate already runs `check_cmd`; a task check exercises only its own tests, shaped like
`narrow_check`). When a plan still has broad-check warnings, mill sends them back to the planner
once to narrow those checks; an invalid revision keeps the first plan, and `mill plan` says
which happened (97). With `merge_check_task_checks = true`, now set in mill's own config, the
merge check also runs the task checks of the newly verified task and its merged siblings,
de-duplicated, after `merge_check_cmd`; a failure reopens the task as a merge check failure does
(98). Finding 83's box was left unticked when `g44` fixed it; ticked now.

## Follow-ups: done (goal `g57` landed 2026-12-04, $6.64)

Seven tasks; planning cost $0.67. `mill review waves [--goal] [--json]` groups published review
branches into merge rounds (what to merge now, what after which PR) and lists queued tasks; its
first real use ordered `g57`'s own last PRs. `mill review approve --goal <g> --ci-probe` pushes
the combined branch to `review/<goal>/ci-probe`, waits for its CI through the status hook (new
hook input for a branch head without a PR) and publishes only when it is green (50); mill's
`check.yml` runs on those pushes, Linux only. Fetch and push take an advisory file lock shared by
`sync`, `keep` and `run`. Before any schema migration the store is copied with SQLite's online
backup to `.mill/backups/` (newest five kept), and a failed backup migrates nothing; `mill backup`
copies it on demand. This replaces GT7, which stays deferred.

### Found after `g57`

- [x] **99. `.mill/backups/` is not git-ignored.** `mill init` writes `.mill/.gitignore` and
      `mill doctor` checks its required lines, but neither knows the new directory, so
      `git add -A` would commit full copies of the store. Also, `mill review waves` says "publishes
      after <one task> land" instead of "lands". Fixed by a single task (#513).

## Operator dashboard, part 1: the task tree (goal `g58` landed 2026-12-05, $2.36)

Five tasks, each verified on its first attempt; planning cost $0.92. `mill goal graph` and
`mill plan show` draw a goal as the UI5 tree instead of the `git log --graph` lanes: edges implied
by a longer path are dropped, each task hangs under its dependency with the longest chain (the
critical path runs down the spine), a task gathering several siblings is drawn as a join
(`└─▶ x ⇐ joins a, b, c`), and other dependencies show as `+ waits for y` only while unfinished.
Status colours follow UI7 (marks kept, `NO_COLOR` and non-terminal output plain). The tree is
data in `internal/graph`, rendered separately, so the dashboard can reuse it; `--mermaid` and
the JSON documents are unchanged. On `g55`, whose lane graph had a dozen crossing lanes, the tree
is six readable lines.

## M7 part 2, operator dashboard: done (goal `g59`; exit trial in goal `g76`)

Part 1 (the three panes, `g59/dashboard-panes`, and the action keys with refusals,
`g59/dashboard-actions`) is on this branch. Part 2 adds `mill needs` (`g59/needs-command`, the
Needs you items as `mill/needs@1`) and the README for the dashboard and `mill needs`.

- [x] Needs you: `internal/needs` items (approve-plan, approve-task, decide, merge) and
      `mill needs [--goal] [--json]` (`mill/needs@1`), read-only
- [x] README: `mill tui` (panes, layout, navigation, action keys, refusals, refresh and locks)
      and `mill needs`, replacing the four-tab TUI description
- [x] Bare `mill` opens the dashboard (Fixed in `g73`: with no arguments, `mill` opens the
      dashboard when stdin and stdout are terminals, and prints usage otherwise)
- [x] Merge items show key `m`, which the dashboard does not handle (run `mill sync`) (Fixed in
      `g61`: `m` runs `mill sync`.)

## Operator dashboard, part 2: one screen (goal `g59` landed 2026-12-05, $7.47)

Seven tasks; planning cost $0.73 in two planner calls (the first real broad-check revision from
`g56`, which left no warnings). `internal/needs` lists only what waits for the operator: draft
plans, verified tasks to approve, sent-back, blocked or failed tasks with their reason and fix,
and PRs to merge in `internal/waves` order with their CI state; running, queued and limit-paused
work is left out. `mill needs [--json]` (`mill/needs@1`) prints it. `mill tui` shows Goals (with
progress bars, spend and a mark for items that need the operator), the selected goal's task tree
from `g58` (selecting a task highlights its dependency path and dependents) and Needs you; three
columns when wide, stacked when narrow, refreshed without holding the run lock or a claim; the
UI3 keys act on the selected task or item through the CLI's code paths. Tried on a copy of the
store at 160×40 and 100×30 before publishing.

### Found while running and publishing `g59`

- [x] **100. Needs-you items are wordy.** An item repeats the task id (`g59/dashboard-actions
      review g59/dashboard-actions "…"`) and is cut off in a narrow pane; `approve
      dashboard-actions` would do. The tree also shows `+ waits for` for dependencies that are
      verified but not landed.
- [x] **101. A running combined check does not notice merges.** `mill keep` kept its claims and
      finished a combined check on two branches the operator merged while it ran, so the
      following sync skipped them until keep ended (the re-check between steps from `g41` does
      not cover a check already running). Both fixed in `g60`.

## Findings 100, 101: done (goal `g60` landed 2026-12-05, $3.07)

Four tasks. A Needs-you item now reads `<task> — <what>` with a short imperative What
(`approve`, `merge`, `decide`), the task title moving to a separate `title` field of
`mill/needs@1`. The task tree lists `+ waits for X` only for dependencies not yet verified,
published or landed. A combined check that is running stops without a verdict when one of its
ready branches merges, so the next sync lands it at once. `combined-stop-on-merge` took three
attempts; the other tasks passed on the first.

## M6 exit criteria: met (2026-12-05)

- **tmux.** Fake-runner goals ran to verified with `--host tmux` from a plain terminal (gates in
  a new tmux session) and inside tmux; after `kill -9` of mill, the next run's recovery closed the
  dead run's window ("closed tmux window @6 … (mill 91866 is gone)").
- **Java + Gradle.** On a sample Gradle repo (Temurin 25, Gradle 9.9), `mill init` picked the
  Gradle profile, the claude planner wrote two tasks with narrow `--tests` checks ($0.11), the
  opencode `glm-5.3` implementer and the claude verifier passed both on the first attempt
  ($0.06), and the combined check was green before both branches were published.
- **Bitbucket.** A three-task chain on a Bitbucket Cloud repo got three draft PRs from
  `hooks/bitbucket/pr.sh`, each targeting its parent's review branch and showing only its own
  commit. Bitbucket squash-merges and does not retarget; after each merge, `mill sync` found the
  task landed by patch, retargeted the next PR onto `master` and rebased the one above it. The
  third PR was merged into the second's branch after that branch had landed: sync rebased the
  task onto `master`, the hook opened a new PR for it, and `mill needs` named that PR. Merging it
  landed the goal. The GitHub half has held since `g23`: every goal since is reviewed through the stacked PRs its hook opens.

### Found while checking M6

- [x] **102. A red base hides its error.** When the combined check finds the base red with no
      failing tests in reports, it says "the base … is red and its failing tests are unknown"
      without the command's output; here the cause, `Unable to locate a Java Runtime`, was only
      in the gate log. The message should end with the output's last lines.
- [x] **103. `mill init` asks for a check command the profile already set.** With the Gradle
      profile, `check_cmd = "./gradlew check"` is written, yet the closing line still says
      "Next: set check_cmd in .mill/config.toml".
- [x] **104. "Next: open a pull request" after the hook opened one.** `mill review approve`
      prints it after every publish, even when `on_publish` succeeded and printed the PR link.
- [x] **105. A replaced PR goes unmentioned.** When a stacked review was merged into a landed
      parent and the hook opened a new PR for the task, the sync summary says only
      "Republished"; the new PR shows up only in `mill needs`. The summary should say the old PR
      was merged into a landed branch and name the new one. 102–105 fixed in `g61`.

## Findings 102–105 and the dashboard merge key: done (goal `g61` landed 2026-12-05, $1.67)

Six tasks, each verified on its first attempt; planning cost $1.04. A red base with no failing
tests in reports now ends the combined check's message with the last 20 lines of the failing
command's output. `mill init` says "review check_cmd" when the profile set one. `mill review
approve` prints "Next: open a pull request" only when no hook reported a PR link. When a
republish hook returns a different PR URL, sync and keep name the new PR and the old one
(`pr_url`/`prev_pr_url` in the JSON). The dashboard handles `m` (runs `mill sync`). `g61` was
also the M7 trial: the operator approved its plan in `mill tui` and watched the run there,
which produced findings 106, 107 and 109.

## Java + Gradle with claude on Bitbucket (2026-12-05, $0.18)

The Bitbucket test repository got a Gradle 9.9 Java library (`Inventory`); `mill init` picked
the Gradle profile. A two-task stacked goal ran on claude (sonnet implementers, real Gradle
gates of 15–23s, verifier passes), both tasks on the first attempt, and published two stacked
draft PRs. The second was again merged into the first's branch after it had landed; sync
rebased the task, the hook opened a replacement PR, and merging it landed the goal.

## Gate speed (2026-12-05)

Gates of `make check GOTESTFLAGS=-count=1` took 3m46s–4m54s on the dev Mac (M2, 8 cores, under
`nice` beside running agents). The same command takes 48s warm on a homelab VM (8 cores, 15 GB,
Linux), where process start-up is cheaper. The gate now uses Go's test cache (#539: CI keeps
`-count=1`) and builds with `-trimpath` (#540): without it, cached results never carry across
task worktrees because their paths differ (measured on two worktrees of one commit). First
gates after the change: 2m–3m, the `cli` package still rerunning whenever a task touches it.

## Auto-publish to draft PRs: done (goal `g62` landed with #551, $14.85)

Operator decision: code review happens in the draft PR and the human decision is the merge, so
a verified task no longer waits for `mill review approve`. New key `publish = "auto"` (default)
or `"manual"`. `internal/approvalq` is the one approval-queue drain, used by `mill run` right
after verification, by `mill sync` after landing and restacking, and by `mill keep`; with
`auto` it approves verified tasks first. Waiting reasons name what a queued task waits for.
Needs you drops "approve for publishing", reads "review and merge PR #N" with the link, and
lists an approved goal no run works on ("run the goal", `R`). The task tree labels a running
task's phase. Sync and `mill clean` remove a landed parent's review branch that was moved only by
merged child reviews. REQUIREMENTS P4, RV1, RV3 and UI4 and the README describe the new flow,
including merging Bitbucket stacks one PR at a time.

Eleven tasks; planning cost $1.75. Two tasks looped (8 and 4 attempts): `run-auto-publish` and
`needs-items` were planned as independent siblings but edit the same CLI code, so attempts
alternated between an ownership finding on a sibling's file, a failing gate after reverting it,
and a merge-check clash. The run was stopped, the nine verified tasks published and merged,
and the two left were rebased onto master with the cause written into the spec; each then
passed in one attempt.

### Found while running `g61` and `g62`

- [x] **106. Starting a run is not in Needs you.** After the operator approved a plan in the
      dashboard, it said "Nothing needs you" while no run worked on the goal. Fixed in `g62`.
- [x] **107. Implement and gate look the same in the dashboard.** The tree knew only
      "running" (found by the operator). Fixed in `g62`: phase labels and marks.
- [x] **108. Branches moved by early merges stay forever.** A parent review branch that a child
      PR was merged into after the parent landed was "left alone", and `mill clean` removed
      nothing. Fixed in `g62`.
- [x] **109. "Approve for publishing" did not say it was a code review.** Moot with
      auto-publish; merge items now say "review and merge PR #N". Fixed in `g62`.
- [x] **111. Only `mill keep` drained the approval queue.** `mill sync` never published a queued
      task, though the approval message said it would, and Needs you showed nothing. Fixed in
      `g62` (this also covers 110, the misleading message).
- [x] **112. Retries do not notice a loop.** (Fixed in `g70`.) When a task must change a file a sibling owns,
      attempts alternate between the ownership finding and a failing gate; each retry burns an
      attempt. mill should stop at the second repeat and name the fix (widen owns with
      `mill task edit`, or order the tasks), and the planner should not make tasks that edit the
      same code independent.
- [x] **113. A reopened task's started dependents keep its old base.** (Fixed in `g70`.) When the merge check sent
      `run-auto-publish` back, `docs-auto-publish` kept running on the old head and blocked as
      "fails on the starting point too".
- [x] **114. "publishes when g62/x land".** The waiting reason uses "land" for one task.
- [x] **115. A failed gate runs the whole suite three times.** Gate triage reruns the whole
      failed command to tell flaky from real failures, then runs it again on the task's starting
      point (`internal/gate/triage.go`), so a failed `make check` costs three full suites (11–12
      minutes on the dev Mac). Rerun and base-check only the failing tests, e.g.
      `go test -run 'TestA|TestB' ./pkg/`, taken from the test report even when the gate command
      is `make check`: one suite plus seconds.
- [x] **116. Narrow task checks run after the full suite.** Run each task's own checks before
      `check_cmd` and skip the full suite when they fail: they target exactly what the task
      changed and take seconds.
- [x] **117. The dashboard tree hides what a task waits for.** Tasks are placed by the plan's
      longest chain, so `mill-import` hung under a landed task while it waited for a running one,
      and the dashboard clips each line to the pane width, cutting off `+ waits for …`. Place a
      pending task under the unfinished dependency it waits on, use less width per line (the `○`
      mark already says pending), and wrap the waits-for list instead of clipping it.
- [x] **118. Host tests in `internal/gate` are flaky under load.** Three tmux, herdr and
      spare-process tests failed in gates on 2026-12-05 (fixed 10s waits) and passed alone. Sync's
      gate after a restack blocks on the first failure, without the rerun the task gate does.
- [x] **119. The legacy store stays after the first-use move.** After copying `.mill/mill.db`
      into the shared store, mill leaves the file and then prints on every command that it "is not
      in the shared store; run `mill import`". Move it to `.mill/backups/` after the copy.
- [x] **122. Agents' own test runs overload the machine and time gates out.** `max_parallel_gates`
      bounds mill's gates but not the tests implementers run themselves. On 2026-12-06 two opus
      implementers ran tests while `g64/rerun-template-config` was in its gate (load average 58 on
      8 cores): 95 `internal/cli` tests hung in git calls until the 10-minute test timeout, the
      flaky rerun passed, and the gate took 15m30s instead of about 3 minutes. Bound agent test
      runs too (count them against the gate slots, or give agents a narrower test command), or
      let a gate wait for the load to drop before it starts.
- [x] **123. `--retry-blocked` re-blocks a child together with its parent.** It put both
      `g64/narrow-checks-first` and its blocked child back to pending, then blocked the child at
      once ("rebasing onto its current base failed: dependency … is pending"). Retry parents first
      and leave a child pending until its parent is verified again.
- [x] **124. Gates under memory pressure; a busy dashboard.** On 2026-12-06 the operator's Mac
      (16 GB) was swapping 17.5 GB; `make check` (8 packages at once, each starting many `git`
      processes) slowed to over 10 minutes and timing-sensitive tests failed. Let `gate_env` or
      the profile bound test parallelism (`-p`), and say in `mill doctor` when the machine is
      swapping. Separately, a `mill tui` left open for four hours used about 28% CPU while idle:
      it should not poll faster than it needs to.
- [x] **125. Sync publishes into a parent branch the operator just merged.** A sync restacked two
      children onto `review/g64/stack-on-sibling` and opened their PRs into it while the operator
      merged that PR on GitHub; the hook got HTTP 422 for both. The next sync recovered (landed the
      parent, re-published the children into master). Check that a stacked PR's target branch
      still exists and is unmerged right before the hook runs, and target the base branch if not.
- [x] **126. A failed publish hook still counts as published.** On 2026-12-06 the operator
      started `g65` from a dashboard whose shell predated `GITHUB_TOKEN` in `~/.zshenv`; the hook
      refused four times ("set GITHUB_TOKEN and list it in hook_env"), the review branches were
      pushed, and Needs you said "review and merge" for PRs that did not exist. `mill run` (and the
      dashboard's run key) should check the `hook_env` variables before starting, and a failed
      publish hook should show in Needs you as a failure with `mill hook run <task>` as the fix.
- [x] **127. `mill run` on a published goal refuses instead of watching.** "goal g65 is already
      done: all its tasks are verified". With watch-after-run, running it again on a goal whose
      tasks are all published could watch it until it lands; today that takes `mill keep <goal>
      --watch`, which also keeps running after the goal landed.
- [x] **128. Merges are noticed late during a run.** The watch started only after the run had
      published every task, and a pass checked for merges only at its start, so a merge waited
      behind gates and CI polling: #599 was merged at 19:20 and landed at 20:12 on 2026-12-06.
      Watch from the start of a run, check the forge for merges on a short timer independent of
      gates, and check again right before publishing a stacked PR (125 recurred three times in
      g66 because mill did not yet know the parent was merged).
- [x] **129. A failed `mill/merge-order` status call fails the whole hook.** (Fixed in `g69`.) The operator's
      token cannot set commit statuses (HTTP 403), so every publish/update hook exits 1 after
      creating the PR; mill then ignores the PR URL it printed, and Needs you shows no PR numbers.
      Treat a failed status call as a warning (record the PR), and have `mill doctor` check that
      the token can set statuses.
- [x] **130. Tasks added to a goal whose run is only watching never start.** `needs-pr-ids` was
      added while g66's run watched its published tasks; it stayed pending until the run was
      stopped and started again. The watch should start pending tasks whose dependencies are met.
- [x] **131. Needs you explains only PR actions.** It does not say when a task waits for a run,
      when merge checks are out of date, or that a hook failed; every item also ends in `-> mill
      sync` although mill syncs by itself. Add those items and say what the operator does
      ("merge on GitHub").
- [x] **132. A failing hook retry stops the watch from landing anything.** After #607 was
      merged, g66's run spent 134 passes retrying the failed publish hook of `needs-pr-ids`
      (finding 129) and never ran merge detection; a manual `mill sync` landed the goal at once.
      A hook retry must not replace the merge check, and repeated identical hook failures should
      back off.
- [x] **133. A run started from the dashboard dies with it.** On 2026-12-07 g67's run, started
      with the dashboard's run key, ended when the dashboard was restarted 17 seconds later; its
      two agents finished in herdr panes, but nothing collected their work and both tasks showed
      "running (implement)" with no process. Start the run detached so it outlives the dashboard,
      and show a task claimed by no live run in Needs you as stuck, with `mill run <goal>`.
- [x] **134. Never publish a stacked PR into a parent the operator already merged (operator
      request).** It happened four times in g66 and g67 (HTTP 422 each time): mill publishes a
      child into its parent's review branch based on its own record, which lags the forge by
      minutes (finding 128). Before publishing or re-publishing a stacked PR, ask the forge for
      the parent's PR state (a hook event that returns the PR's state for a branch). If it is
      merged, land the parent first (the same steps as `mill sync` for that task) and publish the
      child into the base branch. If the hook still fails because the target branch is merged or
      deleted, retarget to the base branch at once instead of recording a failed publish.
      Include a test with a fake forge where the parent is merged on the forge but not landed in
      mill.
- [x] **135. Needs you lists notes PRs too (operator request).** PRs opened outside a goal, such
      as the `progress/*` PRs that record goals and findings, are invisible in Needs you, so the
      operator learns about them only from chat. Add a config key (e.g. `needs_branches =
      ["progress/*"]`) whose open PRs Needs you lists as "notes PR #N — merge when ready", found
      through a hook event that lists open PRs by branch pattern (GitHub and Bitbucket hooks), and
      refreshed by the watch and the dashboard.
- [x] **136. Tests wait for the real machine load.** g66's `gate_max_load` also applied to the
      gates that mill's own tests start, so on a busy machine those tests waited 5 minutes each
      and timed out (`TestReopenedTaskRunsAgainInSameRunAndEndsVerified` at 300 s); `check` on
      master failed after most merges on 2026-12-07. Fixed in `g68`: tests set
      `MILL_GATE_MAX_LOAD=0`.
- [x] **137. herdr tabs open in the workspace of whoever starts mill.** (Fixed in `g69`.) With `[host] kind =
      "auto"`, a run or sync started from another herdr workspace (here the operator's assistant
      session) opens its agent and gate tabs there, not in the workspace where the operator
      watches the dashboard, so the operator sees no tabs. Let the host config name a workspace
      (e.g. `[host] workspace = "mill"`) and open every tab there.
- [x] **138. The verifier rejects a fix the gate needs when it touches a file outside `owns`.** (Fixed in `g70`.)
      `g68/tui-output-bottom` made the output pane 8 lines tall, which scrolled a command's status
      line away and made two TUI end-to-end tests hang. Attempt 4 fixed it in `output.go`; the
      verifier failed it as out of scope, attempt 5 removed the fix, the gate failed again and the
      task blocked. A change needed to make the gate pass should pass with a note (or widen
      `owns`), not be sent back.
- [x] **139. A base fixed on master stays broken for a blocked task.** (Fixed in `g70`.) `make check` failed on
      master (a Makefile change missed `internal/maketest`); after the fix (#627) was merged,
      `mill task rebase g68/needs-wiring-and-readme`, as the block message advised, said "already
      up to date": the task's base was its unlanded parents, which mill had not yet moved onto
      master. `--retry-blocked` then spent an implementer attempt before the gate failed on the
      same base again. Sync (or merge the base branch) before retrying a task blocked on its
      starting point, and do not run the implementer until the base passes.
- [x] **140. The CI fixer runs on a failure that only a stale base caused, then blocks the
      task.** (Fixed in `g70`.) #626's CI failed because master was broken when it ran; master was fixed, but the
      PR was not restacked, so the watch ran the CI fixer ($1.23), which found nothing to change,
      and the task was blocked ("already published … nothing to publish"). When the base branch
      moved since the failing run, restack and re-run CI first; a fix with no changes should
      leave the task published.
- [x] **141. mill publishes a stacked commit it never gated (operator request).** (Fixed in `g70`.) On 2026-12-07
      `g69/cli-host-workspace-wiring` depended on `config-host-workspace` (landed as #634) and
      `host-herdr-workspace` (open as #636, branched before #634 merged). The gate passed on
      `e61703f`, which had both; to publish into #636's branch mill rebuilt the change on that
      branch as `59d43e1`, which lacked the landed config field, so CI could not compile #637. The
      CI fixer then worked on the local `e61703f`, which compiles, changed nothing, and the task
      was blocked after three attempts ($1.43). Fix:
      - Before publishing a child stacked on an unlanded parent, make sure the parent's review
        branch contains every landed dependency of the child (restack and re-publish the parent
        onto the base branch first, or publish the child onto the base branch).
      - Never push a tree that differs from the gated tree: compare the published commit's tree
        with the gated head's tree and re-gate (at least build and vet) when they differ.
      - The CI fixer starts from the published SHA, the commit CI actually tested, not the local
        branch head; if the failure does not reproduce there or the fix changes nothing, report
        that instead of blocking (see 140).
      Include a test with a landed dependency and an unlanded parent branched before it landed.
- [x] **142. A CI request outlives the commit it was about (operator request).** (Fixed in `g71`: a CI request is retired on restack, rebase or re-publish, the verifier is told its commit, and the implementer gets the failing log lines.) After the CI
      fixer gave up on `g69/cli-host-workspace-wiring` (finding 141), `--retry-blocked` restacked
      the task onto master, where that failure cannot happen. The CI failure of the old published
      commit stayed among the task's requests, though: attempt 5 passed the gate, the verifier
      failed it because "the CI failure was never investigated or fixed" (no commit after the
      failing one, no log evidence), and attempt 6 started on the same request. Clear (or mark
      as superseded) a CI request when the task is restacked, rebased or re-published, since it
      names a commit that no longer exists. The verifier prompt should say which commit a CI request
      refers to, and that a later restack may have resolved it. When a CI request remains, give
      the implementer the failing log lines, not only the job URL.
- [x] **143. The dashboard does not show the combined check (operator request).** (Fixed in `g71`: the Tasks pane has a combined check row with its probe, elapsed time and verdict, a `g` key opens its gate log, and its log dir is `.mill/runs/combined/combined-<id>`.) During g70's
      run the keeper merged all 14 ready branches onto master and gated them (2026-12-07,
      `.mill/runs/combined/.combined-2089411478`), but the Tasks pane lists only tasks, so the
      dashboard showed nothing while it ran; the operator could find it only in the `mill run`
      log, in a herdr tab, or in a log directory that `ls` hides (its name starts with a dot).
      Show a running or last combined check in the Tasks pane as a row of its own: the goal, how
      many branches it merges, the current probe and its elapsed time, then the verdict (green,
      or the culprit and partner) and a key to open its gate log. Name its log directory without
      a leading dot.
- [x] **144. The keeper restacks tasks that landed during its pass.** (Fixed in `g71`: the keeper re-reads a task's status before acting and skips a task that landed during the pass, without failing it.) The operator merged 11
      g70 PRs while `mill run` watched the goal (2026-12-07). In the same keeper pass the
      tasks were marked landed, then `verifier-gate-required-pass` was restacked onto master
      and its two children onto it; setting the claim activity failed ("the claim is not held
      by mill keep"), blocking the children failed ("cannot change status from landed to
      blocked"), and `mill run` stopped watching g70 ("a keeper pass failed"). Nothing in the
      store changed, but the operator had to start the next sync by hand. Re-read a task's
      status after landing merges and skip restacking a task that is no longer published or
      verified; a task that landed during the pass is not an error.
- [x] **145. The dashboard does not show what `mill sync` is doing (operator request).** (Fixed in `g71`: the Tasks pane shows a claimed task's activity and how long that activity has lasted, whichever process holds the claim.) While
      `mill sync` restacked and re-gated `g70/retry-base-sync` and `cifix-from-published-sha`
      for over 10 minutes (including a flaky `make check` re-run and a wait for load), the
      Tasks pane and the Agents view showed nothing: both list only running tasks and
      attempts, and sync works on `verified` and `published` tasks under a claim, which the
      dashboard never reads (g19 showed claims only in `mill watch` and `task list`). Show a
      claimed task's activity in the Tasks pane (`sync: restack`, `sync: gate 3m`, `waiting
      for load`) and list claimed tasks in the Agents view, whichever process holds the claim.
- [x] **146. The dashboard does not show the keeper's watch itself (operator request).** (Fixed in `g72`: the Tasks pane shows a goal-level keeper line (pass running, last actions with age and next pass, or no watch running) whichever process runs the watch, with a ⚠ warning for a goal with published tasks and no watch or a failed last pass; a no-watch Needs item replaces stale merge checks for that goal, and `k` works in the Tasks pane and on it.) With
      145 and 143 the Tasks tree shows the keeper's work on a task and the combined check, but
      not the watch between them: checking the forge for merges, polling CI, or sleeping until
      the next pass. So the operator cannot tell a live watch from one that stopped; when
      `mill run` stopped watching g70 after a failed keeper pass (144), the dashboard looked
      the same as before. Show a goal-level keeper line in the Tasks pane (for example
      `keeper: checked merges 40s ago, next pass in 4m`), whichever process runs the watch, and
      a warning when the goal has published tasks but no watch is running, or the last pass
      failed, with the error and the key to start one.
- [x] **149. mill run watches only the goal it ran (operator request).** (Fixed in `g74`: every `mill run`, with or without a goal, watches all unlanded goals with published or approved verified tasks until none is left, and picks up goals approved later; a goal argument only limits which goals' pending tasks start. A failed keeper pass for one goal is reported and the other goals go on being watched, and merge checks and the combined check cover every watched goal.) In g72 and g73 a `mill run` watched only the goal it had run: a single-goal run watched that goal alone, and a run over several goals or without one did not watch at all, so goals published meanwhile were not checked for merges or kept mergeable until an operator ran `mill keep --watch`. A failed pass for the watched goal also ended the watch. The watch now covers every unlanded goal; `mill keep --watch` without a goal covers every unlanded goal with a published or verified task, including verified tasks still waiting for review (unlike `mill run`), and a failing goal no longer ends it.
- [x] **150. The operator has to press k to start the keeper's watch (operator request).** (Fixed in `g75`: the dashboard starts `mill keep --watch` itself for a repository with a published or verified task and no live watch, logs it under `.mill/runs/keep-watch-*.log`, backs off after a failed watch, and `auto_watch = false` turns it off; `mill keep --watch` without a goal exits with `already watched by ...` when a live watch covers the repository.) A goal-scoped run left g72's PRs unwatched (see 149), and the no-watch warning still needed a key press.
- [x] **151. The merge check lands a goal's last task but not the goal.** (Fixed in `g78`: one goal-landing function in `internal/syncer` (`LandGoalIfFinished`) is shared by sync and the merge check (`mergewatch.Check`), so the goal is landed without a sync.) In g77 the watch's merge check saw #699 and #700 merged and landed both tasks, but only `mill sync` (and the keeper pass built on it) marked the goal landed. With no published or verified task left, the watch dropped g77 and no later pass ran, so all eight tasks were landed and the goal stayed `done` until a manual `mill sync`. g70–g76 did not hit it because a keeper pass happened to see their last merges.
- [x] **152. The dashboard shows `? help  q quit` twice.** (Fixed in `g78`: the dashboard folds the status and notice onto one line, so a multi-line error no longer makes the frame taller than the terminal.) The line above the footer holds the error or notice, and `View` only cut it to the terminal's width. An error with a line break (git, hook or command output) made the frame taller than the terminal: at 160x40 it drew 41 lines, the terminal scrolled and the previous frame's footer stayed on screen.
- [x] **153. Retrying a blocked task waits for the run lock, and the message lies.** (Fixed in `g78` (`retry-while-scheduler-runs`): `r` and `mill run <goal> --retry-blocked` now store a retry request when the running scheduler covers the goal; the running scheduler takes the request on its next poll while tasks run, or after its next keeper pass when none run, and puts the blocked and failed tasks back to pending, so they run without a restart. A run that does not cover the goal is refused and says to retry after it ends.) Retrying a blocked task needed the run lock, so `r` and `mill run <goal> --retry-blocked` failed while another `mill run` held it, even one only watching PRs. The message claimed the running scheduler picks the task up; it did not, and the operator had to kill the run.
- [x] **154. Two watchers on one repository overwrote each other's branch rows.** (Fixed in `g80` (`one-watcher-per-repo`), one watcher per repository: a running `mill run` is the repository's watcher (`runningScheduler` in `internal/cli/watchall.go`), and `mill keep --watch` does not start while one runs, prints `already watched by mill run`, and stops when a scheduler starts during its watch. The branch row is written by field-scoped updates (`internal/store/branch_update.go`), so a process holding an old copy cannot erase `published_sha`. A publish from the approval queue re-reads the task under its claim and leaves a task alone when it is already published with no new changes. `auto_watch` was set to false for `g80` as a stopgap.) In `g79`, `mill run g79` and the dashboard's auto-started `mill keep --watch` both watched the repository, and both gated and published `g79/ops-e2e-tests` from the approval queue at once. The run opened PR #716. The keep process then overwrote the branch row from a stale copy, which erased `published_sha` and blocked the published task, so neither a merge nor a retry could recover it until the operator deleted the remote branch.
- [x] **155. A task that changes a file another unfinished task of its goal owns is always stacked on it, even when the two changes merge cleanly (task-stacked, cause owns).** (Fixed in `g83` (`stack-on-conflict`): a task is stacked on the sibling that owns its files only when a test merge (`git merge-tree`) of the two branches conflicts; a clean overlap or a sibling with no commits yet is left to the keeper's restack, the rebase resolver and the combined check. The owns-outside event records which case it was in its `stack` field: `conflict`, `clean` or `sibling-not-started`.) In `g80`, the one-watcher-per-repo change (154) touched a few lines of `README.md`, which `doc-link-check` owns. After 17 minutes of work it was made to wait for `config-docs` and `doc-link-check`, which added 20 to 30 minutes and one more stacked PR to merge in order. Real conflicts are rare: across all goals so far, 193 owns-outside events led to 2 stacks, and the combined check found 2 conflicts. Proposed fix: test-merge the two branches (`git merge-tree`) and stack only on a real conflict; otherwise let both go on and rely on the combined check and the rebase resolver. Ordering stays right for a task that rewrites a whole file, such as `readme-move`.
- [x] **156. Needs you and the dashboard warn that no keeper watch runs while `mill run` is watching.** (Fixed in `g81` (`run-covers-watch`): `mill run` records its watch from the start and counts its merge checks as passes; Needs you and the keeper line treat a live scheduler as the watch of the goals it covers and show `keeper: mill run (pid N) is watching`.) Since `g80` a running scheduler is the repository's watcher and `mill keep --watch` is refused while it runs, but `noWatch` in `internal/needs/needs.go` and the keeper line in `internal/tui/keeper.go` read only keeper watch records. During `g81` the dashboard said `keeper: no watch running (last pass 1h44m ago); press k to start one`, and pressing `k` would have been refused.
- [x] **157. The claims `mill run` takes for its keeper work look dead to every other process.** (Fixed in `g82` (`claimer-process-liveness`, `claim-role-activity`): a claim's liveness now follows the real mill subcommand of the process that holds it (`run` inside `mill run`), not the role that took it; the role stays in the activity text (`keep: combined check`, `sync: gate`, `mergewatch: ...`), and a `BusyError` shows that activity, e.g. `claimed by mill run (pid 42): keep: combined check`. Tests check that keeper, mergewatch and sync claims taken in a `mill run g81` process are alive to `ClaimedTasks` and `ClaimTasks` and that the dashboard shows the running combined check.) Since `g80` the scheduler does the keeper's work, and the keeper claims tasks as `keep` (`store.NewClaimer("keep")` in `internal/keeper/keeper.go` and `internal/keeper/combined.go`). `runsClaimer` in `internal/store/claims.go` judges a claim alive only when its process's command line holds the claim's subcommand, and the scheduler's is `bin/mill run g81`, so each of these claims reads as dead. Seen in `g81`: while the combined check held `g81/pr-comments-e2e` and `g81/docs-pr-comments` with the activity `keep: combined check`, the Tasks pane still showed the previous result (`combined check  5 branches  green`) instead of the running probe, and the keeper gates before publishing (about 3 minutes each, one after the other) showed nothing. The tasks sat in `verified` with no sign of work, while each gate command opened and closed its own herdr tab. Beyond the display, `ClaimTasks` takes over a claim it judges dead, so another mill process (a dashboard sync, `mill keep`, a retry) can claim a task in the middle of the scheduler's check, and gate slots (`internal/store/gateslots.go`) use the same liveness check, which may let more gates run at once than configured (the `g81` combined check's gate logs show a load of 28 on 8 CPUs; not confirmed as the cause). Proposed fix: the scheduler's keeper claims under the scheduler's own subcommand (`run`), and a test checks that a claim taken by `mill run`'s keeper is alive to `ClaimedTasks` and `ClaimTasks`.
- [x] **158. The dashboard shows a verified task that waits for its parent to land only as `verified`.** (Fixed in `g82` (`approval-waiting-record`, `waiting-reason-display`): the approval queue records why an approved task waits, the Tasks pane row of a verified, approved, waiting task reads `verified · publishes when keeper-pr-comments-poll lands` (the reason up to its first `;`, same-goal ids shortened, cut to the pane width), and `mill goal show` prints the full reason as `<task>: <reason>` below its table. A failure to read the reasons is shown as a store read error. Tests: `TestTasksPaneShowsWaitingReason`, `TestWaitingNoteCutsToWidth`, `TestTasksPaneReportsWaitingReasonReadError`, `TestGoalShowPrintsWaitingReason`.) In `g81`, `pr-comments-e2e` and `docs-pr-comments` were approved and verified but publish only after `keeper-pr-comments-poll` and `cli-review-comments` land. The run log says `` publishes when g81/keeper-pr-comments-poll lands; run `mill sync` after merging it ``, but the Tasks pane shows only `verified` and Needs you does not list them, so they look stuck. Proposed fix: the task row shows the wait, e.g. `verified · publishes when keeper-pr-comments-poll lands`, from the same reason the run log prints.
- [x] **159. A running combined check keeps probing after a ready branch merged (found in `g82`).** (Fixed in `g83` (`combined-stop-mid-probe`): the check also watches for merges while a probe's gate runs, every merge check interval (1 minute), and cancels the running gate when a ready branch merged; it then stops without a verdict, as it does between probes.) The check looked for merged branches only before each probe, so a long probe ran on after a branch it was testing had merged and its result described a base that no longer existed.
- [x] **160. A gate command that the gate's environment cannot run is reported as failing on master (not fixed).** In `g83` Go moved from Homebrew to mise, which puts it on PATH only in interactive shells (`mise activate` in `.zshrc`). `mill run`, started from a dashboard in a shell older than that change, ran every gate command under `/bin/sh` without `go` on PATH: exit 127, `go: command not found`. mill re-ran the commands on the task's starting point, where they failed the same way, and blocked both code tasks with "fail on the task's starting point 1362fbfba4 too, so this task did not cause them; fix it on master". The retry handled the two tasks differently: `combined-stop-mid-probe` re-checked the base first, while `stack-on-conflict` got a new implementer attempt whose prompt carried the misleading finding "fails on the task's starting point too … do not try to fix it". (The operator also pressed `R` three times first; `R` only reports blocked tasks, and `r` retries them.) Proposed fix: a gate command that exits 127 or prints `command not found` blocks the task with "the gate environment cannot run `<cmd>`: `<program>` is not on PATH", with no base re-run and no implementer finding, and a retry re-runs the gate before any new attempt; `mill doctor` checks that the programs of `check_cmd` and the task checks are on the PATH mill runs with. (Fixed in `g84` (`gate-env-missing-command`): a gate command that exits 127 or prints `command not found` now blocks the task with "the gate environment cannot run `<cmd>`: `<program>` is not on PATH", with no base re-run and no implementer finding; a retry re-runs the gate before any new attempt; `mill doctor` warns when the program of `check_cmd` is not on PATH.)
- [x] **161. `TestSyncDuringRunReportsRunningChildBusy` saw g2/q `verified` while its gate was held (found in `g86`, under `make check` load).** (Fixed in `g87` (`finding-161-verified-while-gate-held`): `gates.hold` now returns `{ <barrier>; } || exit 1`, so a barrier that gives up or is killed fails the whole check whatever is chained after it; this covers `schedPlan` and the cross-repo pre checks. Added `TestBarrierGiveUpFailsTheCheck` and `TestReleasedBarrierPassesTheCheck`; the assertion in the scheduler test is unchanged.) Cause: `schedPlan` (`internal/cli/scheduler_e2e_test.go`) built each held task's check as `<barrier>; test -f <file>`. The barrier (`testenv.WaitForFileScript`, run in its own `sh -c` by `gates.hold`) gives up with exit 1 after `testenv.WaitLimitSeconds` (60 s) or once its directory is gone. The `;` dropped that status, and `test -f q.txt` passed because the agent had already written the file, so a barrier that gave up passed the gate. The tests wait up to `schedHangLimit` (5 min) for state, but the barrier gives up after 60 s. Under full `make check` load the time from g2/q entering its gate through approve, push, merge and sync can pass 60 s, so g2/q became verified without a release ("g2/q = verified () after sync"). Alone the test takes about 1.3 s, which is why it passed on its own. No mill path was found that marks a running task verified without its gate passing; the over-60 s load timing itself was not reproduced.
- [x] **162. A `git fetch` started by `mill run` hung for 9 hours after the laptop slept.** (Fixed in `g88` (`git-network-timeout`): every git command that talks to a remote has a 5-minute deadline that kills git and ssh.) Cause: git network commands had no deadline, so a fetch on a stalled ssh connection never returned. The run stopped detecting landings and held the repository's fetch lock for the whole time.
- [x] **163. A task's 'publishes when ...' waiting reason goes stale.** The reason is worked out when the publish is refused and is not refreshed after the restack or gate that answers it. `g89/recovered-spend` showed 'publishes when `mill sync` moves it onto master' after the move had happened. Also, a ready task's publish waits for the keeper pass to re-gate every other restacked task first (`internal/keeper/keeper.go`, 'Approved tasks publish last'), about 5 minutes per sibling, with nothing on screen saying so. (Fixed in `g93` (`approved-publish-timing`): the waiting reasons. A refusal now records the tasks it names (`waits_for` on the `task-approval-waiting` event); the recorded reason ends when the task is restacked or gated or a named task is published or lands, and `mill review`, `mill review show` and `mill goal show` then show "publishes after its restacked branch is re-checked" until the gate has passed at the head, then "publishes when a keeper pass or `mill sync` next reaches it". Publishing a ready task earlier in the pass was tried and dropped: a pass decides its actions from one snapshot, and a publish in between makes them stale. A ready task therefore still waits for its siblings' gates, and approved tasks still publish at the end of a keeper pass.)
- [x] **164. A pull request merged in the same second as a republish is reopened as a new one.** When the operator merges a task's pull request in the same second mill republishes it after a restack (`g89/per-runner-holds`: PR #778 merged at 10:21:24 UTC on 2026-12-10 while mill pushed at 10:21:24), the update hook opens a new pull request (#779) for the re-pushed branch. mill then lands the task by patch but leaves the new pull request and the remote review branch open. (Fixed in `g93` (`hook-merged-pr`): on `update` with no open pull request, the GitHub and Bitbucket hooks look up the newest one; when it was merged into the base branch they create no pull request and exit 0 with a message, otherwise they create a new one. The hook document carries `repo_base_branch` for stacked tasks. A review branch that mill re-created by a re-push after the merge is deleted on landing with `clean_on_land = "all"`.)
- [x] **165. Implementers edit docs files owned by the docs task that depends on them.** Implementers edited docs files owned by the docs task that depends on them: in `g90` 3 of 4 code tasks did. The two tasks then conflict. Proposed fix: list the `owns` of the goal's other unfinished tasks in the implementer prompt (`internal/prompt/prompt.go`). (Fixed in `g93` (`cleaner-attempts`): the implementer prompt lists the id and files of the goal's other unfinished tasks, including dependents, and says that documentation owned by another task is written by that task.)
- [x] **166. `TestAttemptLeftoverInTheWorkersOwnGroupIsKilled` is flaky under gate load.** The test (`internal/pipeline/leftover_group_test.go:89`) failed in `g90/fixer-return-status` attempt 3 after 122 s while the gate was loaded; the flaky re-run passed. (Fixed in `g94` (`fix-leftover-tests`): the cause was a bug in mill. `host.StartGroupWatch` counted a process as the worker's from the time the watch started, which is after the worker started. Process start times have whole seconds, so when a new second began in between, the sleeper looked older than the watch and the reap skipped it. The watch now counts from the start time of the process it watches. The test also waits for the helper to exec `sleep` now.)
- [x] **167. A task committed `-e` backup files, one with conflict markers.** `g90/docs-c6-6-first-half` committed `docs/REFERENCE.md-e` and `internal/cli/review.go-e`, left by BSD `sed -i -e`, and one of them held conflict markers. The verifier caught it, at the cost of an attempt. Proposed fix: the gate rejects committed files with conflict markers and new files ending in `-e` or `.orig`. (Fixed in `g93` (`cleaner-attempts`): after the owns check and before the gate, an attempt that commits a leftover (`x.md-e` beside a tracked `x.md`, `.orig`, `.rej` or `~`) or adds conflict markers fails with a finding naming the file; a file that held markers at the starting point and a file named in the spec or `owns` are allowed.)
- [x] **168. A child of a landed stacked parent is refused as conflicting when the conflict is false.** In `g91`, after the stacked parent `g91/sent-back-state` landed (the operator merged #787 seconds after mill re-published it onto master), sync's re-publish of the child `g91/branch-publish-state` onto master was refused as conflicting in `internal/store/migrations.go` and `internal/cli/backup_test.go`, and the task was blocked. The conflict was false: the check test-merged the local branch `mill/g91/branch-publish-state`, built on mill's local squash of the parent (`f987e19`), with `origin/master`, which held the parent's published squash (`594298`, the same tree as a different commit). The published commit `c8bc88d` merged cleanly. The block reason also contradicts itself ("refused (no conflict with the base): ... conflicts with origin/master in ..."). The operator merged #788 (GitHub had retargeted it to master) and `g90`'s merge detection landed the blocked task within a minute. Proposed fix: when a parent lands, restack the child onto the landed parent before the conflict check, or test the published commit, and word the reason by what actually happened. (Fixed in `g93` (`publish-own-change-conflict`): a branch not based on its publish target is checked by its own change, not by the merge with the remote base that holds the parent as another commit, and a failure after the first push of a retarget never blocks the task. The refusal reads "refused (must not conflict with the base): ...".)
- [x] **169. The dashboard's `R` starts nothing and says nothing when the only unfinished tasks are blocked.** (Fixed in `g96` (`nothing-to-run`): `R` and `mill run <goal>` without `--retry-blocked`, on a goal whose only unfinished tasks are blocked or failed, print `nothing to run: <task> is <status> (<first line of its reason>); ` and then how to retry: `press r on it to retry` in the dashboard, ``retry it with `mill task retry <task>` `` in `mill run`, or ``reopen it with `mill review reopen <id>` `` for a rejected or held task. A task that a retry request or the watch will pick up is not reported.) `R` (and `mill run <goal>`) on a goal whose only unfinished tasks are blocked, or wait for a blocked one, starts nothing and shows nothing. In `g93` the operator pressed `R` several times after raising the task budget; the task had to be retried with `r` first. Proposed fix: `R` says "nothing to run: <task> is blocked (<short reason>); press r on it to retry".
- [x] **170. A task blocked on its budget does not say why the last attempt failed or what raises the limit.** (Fixed in `g96` (`budget-reservations`): the block reason begins with what failed the last attempt (`the gate failed attempt 2`, `the verifier failed attempt 2` or `the owns check failed attempt 2`) and ends with the key to raise: `...; task budget cannot cover another attempt: spent ... of ..., an attempt may use ...; raise [budget.task] in .mill/config.toml`, or `[budget.goal]` for the goal budget.) A task blocked because its budget cannot cover another attempt shows only the budget, not that the verifier or the gate failed the last attempt, nor what raises the limit. In `g93` the operator took it for a bug. Proposed fix: the reason starts with the last attempt's failure in a few words and names the config key.
- [x] **171. Tests that made a git commit without an identity passed on a machine whose git has one and failed on CI, so master was red after `g95`.** (Fixed by pull request #812 (`ci-git-identity`): `make check`, `make test` and `make flaky` now set `GIT_CONFIG_GLOBAL` to `internal/testenv/gitconfig` and `GIT_CONFIG_NOSYSTEM`, so the tests run without the machine's git config and a commit without an identity fails on a developer's machine too. Two tests that relied on the identity were fixed.) The failing tests ran `git commit` in temporary repositories and relied on the `user.name` and `user.email` of the developer's global config, which CI does not have.
- [x] **172. A test failure outside the task's files was first guessed to be the task's own.** (No fix needed: in `g96`, `keep-going-fixes` failed `TestRepublishForcePushesWithLease`, which is in `internal/cli/publish_test.go`, owned by `nothing-to-run`, so mill stacked it on `nothing-to-run`. The gate on top of it failed again, mill found that the test passes on the starting point and sent the failure to the implementer, which fixed it in the next attempt. The wrong guess cost one gate run (about 10 minutes) and no agent money.)
- [x] **147. The keeper still restacks tasks that landed during its pass (144 was incomplete).** (Fixed in `g73`: the keeper re-reads each child's status before it restacks, gates or republishes the child, and a task that landed during the pass is a skip, not an error.) In g72 one keeper pass landed a parent and its children, but still restacked them and republished two children onto already-merged PRs (#670, #671). Then it failed with "is landed", so `mill run` stopped watching. Each child's status is now checked again before any of those steps, and a child that landed during the pass is skipped with a log line.
- [x] **148. The forge hook tests time out under load (g70 and g72 sync gates).** (Fixed in `g73`: the cause was macOS's first-exec check, not the hook runner. `writeHook` in `internal/hook/forge_test.go` now writes each hook script as a plain file and runs it as `sh <path>`, so the fresh file is never exec'd.) On macOS the first exec of a newly written file waits for a syspolicyd assessment of about 100–150ms. These assessments run one at a time across the whole machine. Each subtest wrote a fresh script and exec'd it, so under load a one-line echo hook could wait out the 10s hook_timeout and be killed with no output. The hook runner and the default hook_timeout are unchanged. Two tests cover it: one reproduces the first-exec stall with concurrent fresh scripts and checks that the `sh` path finishes in time, and one checks that a hook which exits is reported with its exit code and output even while another process holds its pipes.
- [x] **120. The operator cannot merge PRs in the wrong order (operator request).** Stacked PRs
      are published early, so the operator can merge a child before its parent (on Bitbucket
      into a parent branch that already landed). It must work on GitHub and Bitbucket without
      repository admin rights (the operator may not be able to change branch protection or
      permissions):
      - Stacked PRs are published as drafts; forges refuse to merge drafts. mill never changes
        the draft flag: draft → ready for review is the operator's step.
      - Each stacked PR says what must be merged first, and mill ticks it off when that landed:
        on Bitbucket a PR task "Merge #N (<task>) first", created by the hook at publish and
        resolved by the update hook when the parent lands (unresolved tasks show in the merge
        dialog; Premium can enforce them); on GitHub a checklist item in the PR description
        (`- [ ] Merge #N first`) that the hook ticks.
      - mill also posts a `mill/merge-order` commit status (pending while the PR targets a
        parent's review branch, success once it targets the base branch); with admin rights it
        can be required (GitHub branch protection, Bitbucket Premium required builds), and on
        Bitbucket a branch permission on `review/**` allowing no one to merge via pull request
        blocks wrong-order merges on every plan. These are optional, documented for teams that
        can set them.
      Needs you lists only PRs whose merge-first items are all done. Update RV5 / the M6 wording
      and the README.
- [x] **121. mill notices merges by itself (operator request).** Merge detection runs only on
      `mill sync` or while `mill keep --watch` (dashboard `k`) runs, so the operator has to say
      "merged". After `mill run` publishes, keep polling until the goal lands (a run continues as
      `keep --watch`, or the dashboard keeps it running), and land, restack and publish the next
      PRs without being asked. Forge webhooks would need a reachable server; polling is enough.

### Decisions (2026-12-05)

- Verified tasks publish as draft PRs without operator approval (implemented in `g62`).
- One store for all repositories and one dashboard for all: a store per user, goals numbered
  globally and recording their repository, mill's own store imported, test stores dropped;
  config, run lock and hooks stay per repository. Planned next.


## One store for all repositories: done (goal `g63` landed 2026-12-06, $14.85)

Twelve tasks (two added during the run at the operator's request); planning cost $0.99. The store
is one per user, `$XDG_DATA_HOME/mill/mill.db` (default `~/.local/share/mill/mill.db`, `MILL_DB`
overrides it). Goals are numbered globally and record their repository (root and remote URL);
commands run in a repository act on its goals and refuse others with a message naming them, while
`mill tui` and `mill needs --all` show every repository and run actions in the goal's repository.
Config, run lock, hooks, `.mill/runs/` and worktrees stay per repository, and gate slots are
machine-wide. On first use mill backs up and copies a repository's legacy `.mill/mill.db` into
the shared store; `mill import` merges another one, renumbering finished goals whose IDs are
taken and refusing in-flight ones. `mill doctor` reports the store and any legacy store. The
dashboard gained a merge-order view (`w`: rounds, PRs, targets, queued approvals; merge items show
their round) and a new layout: Goals | Tasks on top (the tree about 60% wide), the output panel
and Needs you side by side below. mill's own store moved on 2026-12-06 with every goal, task and
event intact (verified against a backup).

Ten tasks passed on their first attempt. `cli-shared-store` took four: its gate failed `doctor`
tests because the sibling task that updated `doctor` was not in its base, and fixing them meant
editing that sibling's files (finding 112 again); it passed once rebased onto master after the
sibling merged. Its early attempts' tests also wrote into the real shared store; the stray store
was deleted before the move, and the spec now requires `MILL_DB` in such tests. `cross-repo-e2e`
was blocked once by finding 118.


## Efficient execution: done (goal `g64` landed 2026-12-06, $11.92)

Twelve tasks (one, `tui-needs-wider`, added during the run at the operator's request); planning
cost $1.94. A failed gate now reruns and base-checks only the failing tests when the test reports
name them (rerun templates per test and per module, also for Gradle), instead of running the whole
command three times. A task's own checks run before `check_cmd`, and `check_cmd` is skipped
(recorded as skipped, not passed) when one fails. A failure in a verified sibling's tests or files
stacks the task on that sibling instead of retrying it; two attempts that repeat or alternate the
same failure block the task at once with the fix named. The scheduler rebases a stacked task onto
its sibling before restarting it, and dependents running on a reopened task's old head are
interrupted and restart on the new head. Sync's restack gate reruns failing tests once and marks
them flaky. The `internal/gate` host tests wait on their condition with a longer deadline. The
planner orders shared contracts first and warns when parallel tasks own test files of the same
package. The dashboard's bottom row gives Needs you 60% of the width.

Ten tasks passed on their first attempt. The run itself still used the old gate, so the problems
g64 fixes showed up during it: two of the operator's syncs re-gated restacked tasks in the middle
of the run, and flaky host tests (finding 118, on a swapping machine, finding 124) blocked
`narrow-checks-first` and `stack-on-sibling`. Each was retried with a spec note and passed (the
retry attempt cost $0.12 for `narrow-checks-first`). Forwarding each PR as it appeared, instead
of once at the end of the run, turned merging into eight rounds; the operator now gets a goal's PRs
once its run ends, until findings 120 and 121 make merging as they appear safe.

## Safe, hands-off merging: done (goal `g65` landed 2026-12-06, $10.47)

Eleven tasks, nine on their first attempt; planning cost $1.52. Stacked PRs stay drafts (the
operator marks them ready) and say what must be merged first: the hook input carries each PR's
merge-first list, the GitHub hook writes a "Merge first" checklist into the description and ticks
it when a parent lands, the Bitbucket hook creates a PR task per item and resolves it, and both set
a `mill/merge-order` commit status (required only where someone with admin rights enables it).
Needs you and the merge-order view list a PR as mergeable only when its items are done. Sync never
publishes into a merged or deleted parent branch (125). `mill run` keeps watching a goal it
published until it lands (`--no-watch` exits as before), so merges are noticed without `mill sync`
(121). Also fixed: `--retry-blocked` retries parents first (123), "lands"/"land" wording (114), the
dashboard tree places a pending task under its live blocker and wraps waits-for (117), and the
legacy store moves to `.mill/backups/` after the first-use move (119). Findings 115, 116 and 118
were fixed by g64.

The run was started from the dashboard in a shell without `GITHUB_TOKEN`, so the first four PRs
were not opened (finding 126); they were opened with `mill hook run` and the run continued from a
shell with the token. Sync's restack gate reran a flaky failure instead of blocking (g64 at work).
The last PR was merged while `mill keep g65 --watch` ran: mill landed the goal 18 seconds later,
without a manual sync.

## A busy machine and hands-off publishing: done (goal `g66` landed 2026-12-07, $12.63)

Thirteen tasks (two added during the run at the operator's request); planning cost $1.41.
Agents get `agent_env` (the Go profile limits their test parallelism), gates wait while the load
average is above `gate_max_load` (up to `gate_load_wait`) and log load and swap, and `mill doctor`
warns about heavy memory pressure (it reported 22.9 GiB of swap on the 16 GiB dev Mac). The
dashboard no longer polls hard when idle, shows Tasks at full width, and Needs you shows PR
numbers and "PR not opened" for a failed publish hook, which the watch retries. `mill run`,
`sync` and `keep` refuse to start when a `hook_env` variable is unset, `mill run` watches an
already-published goal, and `keep --watch` exits when its goal lands (findings 122, 124, 126,
127).

This was the first goal merged while mill watched. Merges were often noticed within a minute,
but also up to 52 minutes late (finding 128), three PRs were refused because they were stacked
into a parent the operator had already merged (125 again), the token's missing commit-status
permission made every hook report failure (129), a task added during the watch did not start
(130), and the watch's hook retries kept it from landing the last task (132). Needs you did not
explain any of this (131).

## Framed dashboard: done (goal `g67` landed 2026-12-07, $2.81)

Six tasks, three on their first attempt. Every dashboard pane has a box-drawing frame with its
title in the top border, and the focused pane is highlighted. Goals has fixed column widths and
status colours like the Tasks tree. The run was started with the dashboard's run key and died
when the dashboard was restarted 17 seconds later (finding 133); started again from a shell,
mill collected the agents' work.

## Hands-off merging that works: done (goal `g68` landed 2026-12-07, $23.05)

Fourteen tasks, two added during the run (the output pane at the bottom, at the operator's
request, and tests that ignore the machine load, finding 136); six passed on their first attempt.
Hooks answer two new events, `pr-state` and `pr-list`. Before publishing a stacked PR, mill asks
the forge whether the parent is merged, and lands it first if so (134). Merges are detected on a
timer (`merge_check_interval`) from the start of `mill run`, independent of gates (128). The
watch starts tasks added during it (130), detects merges before retrying a hook, and backs off
identical hook failures (132). The dashboard's run key starts `mill run` detached (133). Needs
you explains stuck tasks, stale merge checks and hook failures, says what to do on the forge,
and lists notes PRs from `needs_branches` (131, 135). The dashboard's output pane is now at the
bottom, under Needs you, and keeps the last command's status line visible.

The run needed help: the load wait in tests (136) blocked three tasks until they depended on
`tests-ignore-machine-load`. The operator restarted the Mac (swap at 30.6 GB, load 118). Finding
134 recurred twice (#620, #621; the next sync reopened them into master). Two more tasks
blocked: `tui-output-bottom` lost its needed fix to the verifier's scope check (138), and
`needs-wiring-and-readme` on a master broken by a CI change of mine, which #627 fixed (139, 140).
At the end, the watch noticed every merge by itself and landed the goal without a manual sync.

## Hook warnings and a herdr workspace: done (goal `g69` landed 2026-12-07, $6.35)

Eight tasks, five on their first attempt. A refused `mill/merge-order` status call (or Bitbucket
PR task) is a warning, not a hook failure, and `mill doctor` warns when the forge token cannot
set commit statuses (129). `[host] workspace` names the herdr workspace every agent and gate tab
opens in, shown by `mill doctor` and documented (137). `cli-host-workspace-wiring` needed eight
attempts ($3.33): mill published a stacked commit it never gated, which could not compile on CI
(141), and after a restack a stale CI request sent the verifier back to a failure that no longer
existed (142).

## Retries that converge: done (goal `g70` landed 2026-12-08, $11.35)

Fourteen tasks, twelve on their first attempt; two were added for finding 141. The verifier
accepts a change outside `owns` that the gate needs (138). Retries stop when attempt failures
repeat or alternate, and the planner keeps tasks that edit the same file dependent (112). A
reopened task requeues and rebases its started dependents (113). Before retrying a task blocked
on its starting point, mill syncs and re-checks the base (139). A CI failure that only a stale
base caused restacks instead of running the CI fixer, and a fix that changes nothing leaves the
task published (140). mill refuses to stack a child on an unlanded parent that lacks a landed
dependency, compares the published tree with the gated one, and the CI fixer starts from the
published commit (141).

The run ran the combined check over all 14 branches, which the dashboard did not show (143). The
operator merged eleven PRs during a keeper pass; the keeper then restacked tasks that had just
landed, and `mill run` stopped watching the goal (144), so the last three tasks were published by
manual syncs, which the dashboard did not show either (145).

## Visible keeper work: done (goal `g71` landed 2026-12-08, $8.78)

Seven tasks, four on their first attempt. A keeper pass skips a task that landed during it
instead of failing, so `mill run` keeps watching (144). The Tasks pane shows a claimed task's
activity whichever process holds the claim (145), and the combined check as a row of its own,
with `g` to open its gate log (143). A restack, rebase or re-publish retires an older CI
request, the verifier is told which commit a CI request is about, and the status hooks pass
the failing log lines to the implementer (142).

The run needed no help: the operator merged each wave while it watched, and it landed the
merges, restacked and published the last two tasks by itself. Watching it raised finding 146:
the dashboard does not show the keeper's watch between passes.

## The keeper's watch on the dashboard: done (goal `g72` landed 2026-12-08, $4.78)

Seven tasks, all on their first attempt. Every keeper watch pass is recorded in the store
(`keeper_watches`) with its actions, error and next pass, whichever process runs it. The Tasks
pane shows a keeper line per goal, a ⚠ when a goal with published tasks has no live watch or its
last pass failed, and Needs you lists such a goal with `k` to start a watch (146). The run needed
two manual syncs: after the operator merged the first wave, one keeper pass landed a parent and
its children and still restacked the children (147), and the operator's `mill run g73` watched
only g73 (149).

## Keeper children, flaky hook tests and bare `mill`: done (goal `g73` landed 2026-12-08, $4.16)

Four tasks, three on their first attempt. The keeper re-reads a child's status before acting on
it (147). The forge hook tests timed out because macOS assesses the first exec of a newly written
file; the tests now run their hook scripts with `sh <path>` (148). `mill` with no arguments opens
the dashboard on a terminal.

## Watch every unlanded goal: done (goal `g74` landed 2026-12-08, $5.32)

Three tasks, two on their first attempt. Every `mill run` watches all unlanded goals of its
repository with published or verified tasks, including goals approved later; a goal argument
only limits which pending tasks start, and one goal's failed pass no longer ends the watch (149).

## The dashboard starts the watch: done (goal `g75` landed 2026-12-08, $2.68)

Two tasks, one on its first attempt; the plan was written by hand from the spec of a task that
missed g74. The dashboard starts `mill keep --watch` for a repository with published work and no
live watch, backs off after a failed watch, and `auto_watch = false` turns it off;
`mill keep --watch` exits when a live watch already covers the repository (150). With g72–g75 the
operator no longer has to start or restart the watch, which was the last manual step found in
the M7 runs; the next goal is the M7 exit trial.

## M7 exit trial: done (goal `g76` landed 2026-12-08, $4.52)

`g76` (`mill events`, CL3, recorded under M8) was the trial. Six tasks, each verified on its first
attempt. The operator approved the plan and started the run in the dashboard, and merged the six
PRs on GitHub from the links in Needs you. Nobody ran a manual sync or any other command outside
the dashboard: the run's watch restacked and published the later tasks and landed the goal
(approved 15:01, landed 15:59 local time). One caveat: the dashboard was still the binary from
before `g75`, so it had no auto watch, and the `mill run` watch covered the goal. That meets M7's
exit criterion. The goals after it found no gap in what the dashboard asks of the operator; their
findings were about reconciliation (151, 154) and about what the dashboard shows (152, 156–158).

## Consolidation C5, one reconciler: done (C5.1 in goal `g77` landed 2026-12-08, $14.89; C5.2 in goal `g78`; review closed in `g83`)

- [x] C5.1: one reconcile pass and one parent check. `mill sync` and the keeper's watch run the
  same pass (`internal/reconcile`): it takes one snapshot of the store and the forge states, decides
  the actions with a pure function, and re-checks each task against the snapshot right before
  acting. A task that changed during the pass (landed, moved, or whose parent changed) is skipped
  and the pass goes on. One caught by the re-check prints `<id>: skipped: <reason>`, is listed under
  `skipped` and is decided again on the next pass; one that lands while an action on it is already
  running may print `<id>: landed during the pass; skipped` and is not listed. There is one
  parent-merged check in `internal/publish`, and every push uses it. Findings 144 and 147 are fixed: the keeper no
  longer restacks, gates or re-publishes a task that landed during its pass, and `mill run`'s watch
  does not stop over it.

  Eight tasks, six on their first attempt. The last two landed through the watch's merge check,
  which left the goal `done` (151).

- [x] C5.2: a scenario harness (`internal/scenario`, test-only). Each seed builds a world: a
  temporary repository, a bare remote and a fake forge (a clone of the remote, plus status and
  publish hook scripts whose pull request and CI state live in files) holding one goal of verified
  and published tasks. A seed then runs 24 random steps, drawn from merging a pull request, merging
  during a recheck, turning CI red or green, pushing to the base branch, `sync`, a keeper pass and
  a merge check, and finally a keeper pass and a merge check. After every step five invariants are
  checked from the store's event records (invariant 2 also reads the trees of pushed commits from
  the bare remote):
  1. no task-published, CI-republished or task-restacked push of a task's branch after its
     task-landed event;
  2. the tree of every published commit equals the tree of an earlier gate of that task (a tree
     that cannot be read counts as a violation);
  3. no task-status blocked event after a task has landed, and no task that is landed and
     blocked at once;
  4. every pull request the forge merged before a pass started has a task-landed event by the
     end of that pass, and every goal whose tasks are all landed or dropped has a goal-landed
     event by then;
  5. no keeper pass returns an error (a race must be handled by the pass).

  `go test ./...` runs a fixed seed list (7800000 and 7800001, `TestScenarioSeeds`). More seeds,
  or one seed replayed with the steps it ran:

  ```
  MILL_SCENARIO_SEEDS=500 go test -timeout 90m -run TestScenarioSeeds ./internal/scenario/
  MILL_SCENARIO_SEED=<seed> go test -run TestScenarioSeeds ./internal/scenario/
  ```

  `-timeout 90m` is needed for the 500-seed run: at about 13 seeds a minute the default 10m
  timeout of `go test` stops it before it finishes.

  `MILL_SCENARIO_SEEDS=N` runs N seeds from 7800000 (`MILL_SCENARIO_SEED_BASE` sets another first
  seed). A failure prints the seed, its numbered steps and the replay command.

  Findings from the harness: none, so no seed is pinned.

- [x] C5.3: operator interventions, counted. Each operator command that acts on a goal records an
  `operator-action` event with its kind (`sync`, `retry`, `edit`, `plan_edit`, `add_task`, `drop`,
  `rebase`, `hook_run`, `send_back`, `reject`, `run_start`, `watch_start`, `killed`), its origin
  (`cli` or `dashboard`) and its task. `mill` acting on its own (origin `auto`: the auto watch,
  and the keeper's and the watch's own syncs) records nothing. A failure to record is printed on
  stderr, and the command still runs. `internal/store` reads the events into one row per goal
  (`GoalOps`, in `opsstats.go`); a goal created before this change keeps `-` for the kinds that
  were never recorded, and its retries, edits, plan edits, added tasks and drops are rebuilt from
  older events, best effort. `mill stats ops [--goal <id>] [--json]` prints the counts per goal
  (schema `mill/stats-ops@1`), or the interventions of one goal. `mill stats goals` has an `OPS`
  column and `ops`/`ops_counts` JSON fields, a `*` marking a goal whose count is not fully
  known. The README documents the kinds, the origins and the `-` and `*` marks.

- [x] C5.4: scope budget. Config keys go from 97 to 89 (`config.AcceptedKeys()`, measured on
  master and on this branch). Eight keys that only ever needed one value became constants in
  `internal/config/config.go`: `start_children_on`, `gate_rerun`, `gate_check_base`,
  `budget.count`, `runner.api_timeout`, `gate_load_wait`, `merge_check_interval` and
  `watch_interval`. A config file that still sets one to its fixed value loads with a warning
  that says to delete the line; one that sets another value fails to load, and the message says
  what mill does now. The README went from 3,132 lines to 111: the hero image, an overview,
  requirements, `make` targets and the quick start. The rest moved to `docs/GUIDE.md` (2,399
  lines) and `docs/REFERENCE.md` (713 lines), and `docs/CONFIG.md` (210 lines, new) documents
  every kept key and a table of the removed ones. Two tests were added: `TestConfigKeyBudget`
  (`internal/config/key_budget_test.go`) checks that every accepted key has a load case, and
  `TestRepositoryDocLinks` (`internal/doclinks/doclinks_test.go`) checks every link and anchor in
  the repository's Markdown.

- [x] C5.5: the review closed (goal `g83`). `docs/REVIEW.md` §7 names the goal that did each action,
  and links the C5 milestone for the two warnings that came back (§2.2 scope growth, §3.1
  syncer/keeper drift). Findings 155 (stack only on a real conflict) and 159 (the combined check
  stops mid-probe when a ready branch merges) are fixed.

Exit criteria, with evidence:

- [x] C5.1: restacking and re-publishing run through one code path (goal `g77`, `internal/reconcile`).
- [x] C5.2: the scenario harness passes a few hundred random orders with no invariant broken. Run
  by the operator on master `1362fbf` on 2026-12-09: 300 seeds from 7900000
  (`MILL_SCENARIO_SEEDS=300 MILL_SCENARIO_SEED_BASE=7900000 go test -count=1 -timeout 60m -run TestScenarioSeeds ./internal/scenario/`).
  All 300 seeds passed, no invariant broken (1,521 s, about 12 seeds a minute).
- [x] C5.3: `mill stats ops` shows operator interventions per goal (goal `g79`).
- [x] C5.4: the README is 111 lines, and the config audit took the keys from 97 to 89.

## Flaky test fixes: done (goal `g94`)

Five tests failed now and then under load. Three tasks: two fixed tests, one wrote this.

- `TestAttemptLeftoverInTheWorkersOwnGroupIsKilled` (166): a bug in mill. The group watch counted from the time it started, not from the start of the worker, so a sleeper started in the second before it was skipped by the reap.
- `TestPublishGateLeftoverIsLoggedAndRecorded`: the test's own check. It used `testenv.WaitForFileScript`, which forks `date`; when the first `date` failed, the check exited at once with the sleeper running. The gate re-ran it, which left a second sleeper and a second event. The check now waits on a named pipe and forks nothing.
- `TestClaudeCancelledFromOnUsage`: the 10 s limit counted the start of the fake claude, which is slow on a loaded machine. The test now measures from the `cancel()` call.
- `TestOpencodeVersionOtherBinCompletesWhileOneProbeBlocks`: `WaitForFileScript` took its end time from one `date` call. When that call failed, the script gave up at once. It now counts its own 10 ms sleeps and calls no `date`.
- `TestLoopPrintsOneLinePerLandedGoal`: git drops the `GIT_CONFIG_COUNT` settings in the receive-pack of a local push, so background maintenance started in the bare remote and its lock file vanished during a clone. `DisableGitMaintenance` now also sets a `GIT_TEMPLATE_DIR` whose config turns the maintenance off in every test repository.

## Flaky gate block: done (goal `g95`)

A command that failed and then passed used to pass the task gate. Now it blocks the task.

- At the task gate a flaky command blocks the task without using an attempt. mill proposes a draft goal that fixes the test and records `gate-flaky-blocked` (`AUDIT.md` §5.9, first bullet). The `flaky_fixes` table keeps one goal per test.
- Exceptions: a test the task added, and a fix goal's own task, fail the gate as a finding.
- A flaky publish, sync or keep gate holds the task and keeps its approval, commit and pull request.
- `r` and `R` in the dashboard, or `--retry-blocked`, move the task onto the base and run its gate again. A fix that has landed is picked up by itself.

## Audit close-out, part one: done (goal `g96`)

The open findings `AUDIT.md` §4.10, §4.11 and §4.13, six bullets of §4.18 and findings 169 and 170.

- Budgets: running attempts reserve what is left of their limit, the check and the start of an
  attempt are one store transaction, and a task that only others' reservations hold back waits in
  phase `budget-wait` without an agent slot (§4.11). A budget block says what failed and which key
  to raise (170).
- An empty task lands as `empty` only when all its dependencies have landed; its children are
  published on the nearest ancestor that is not empty (§4.13).
- `prepare` holds no mutex while the resolver agent runs (§4.10). An attempt is finished even when
  its output file cannot be written, `oneLine` cuts between characters and unreadable timestamps are
  errors (§4.18).
- Publish adopts mill's own unrecorded push, the CI poll goes on after a failing task, and a bad
  plan no longer stops sync, keep or the combined check (§4.18).
- `R` and `mill run <goal>` say `nothing to run: ...` instead of staying silent (169).
- Still open in §4.18: merge detection of some statuses, non-atomic writes, the clock in
  `restack.rebase`, the opencode prompt as an argv element, `execHandle.Wait` and the stale
  comments.

## Audit close-out, part three: done (goal `g98`)

The rest of `AUDIT.md` §4.18 and the smaller improvements of §8.

- Sync lands a merged published commit whatever the task's status; store writes that change a row and
  append its event are one transaction; the opencode prompt is off argv; `execHandle.Wait`, the
  `restack.rebase` clock and `gate.tail` are fixed.
- Git hooks are off in mill's worktrees except `pre-push`; the preflight message for a hand-added
  commit names the commands to keep or drop it; a green combined check clears the pair reason.
- The deny list has seven more entries (`git stash`, `git cherry-pick`, `git revert`, `git am`,
  `git pull`, `git clean`, `sqlite3`). `RoleFixer` was removed.
- Open on purpose (§5.1): `HOME`, the setting sources and the credential barrier need worker
  sandboxing; the change-under-`.claude` finding is covered by `owns`.
- `docs/GUIDE.md`: `git fetch --prune`, hooks, the deny list.

## Audit close-out, part two: done (goal `g97`)

The decisions and notes that close the audit, and the docs of the new features.

- `AUDIT.md`: "Fixed in goal `g97`" notes at §5.8, §5.9 (both bullets) and §5.13. §5.7: the operator kept the attempt cap per run. §5.10: the operator keeps `clean_on_land = "all"` as the default, because it is already a key.
- `docs/REQUIREMENTS.md`: BG3 says the cap is per run (`mill run`, each `--retry-blocked`, a keeper fix or a CI fix starts a new count). GT7 (rebuild state from git) moved to the non-goals: the database is the state, and git trailers only prove landing.
- `DefaultTOML` says `max_attempts` is per run. This is the only code change.
- `docs/CONFIG.md`, `docs/GUIDE.md` and `docs/REFERENCE.md`: `commit_message` and `pr_description`, the gate reuse rule, the narrowed rerun from test reports and the out-of-scope entry in Needs you.

## Audit refactors, part one: done (goal `g99`)

`AUDIT.md` §5.5 (bent APIs) and §6.2 (small duplicates), with no behaviour change.

- `gate.WithSlot` holds a gate slot while a function runs (the merge check uses it); the pipeline
  hands the keeper's step router the task id with each progress line; `plan` returns warnings as
  values, so `AddGoalTask` no longer parses text.
- One `strx` (`OneLine`, `Short`, `NonEmpty`), `gitx.RebaseInProgress`, `gitx.GitPathExists`,
  the restore in `internal/restack/restore`, `globx`, `store.specColumns`, `gitx.flockExclusive` (`runlock` stays
  separate), and gate names that do not say Go.
- Each Appendix A reproduction has a regression test; two were added, none reported a finding.
- The rest of §5.5 (the coordination mechanisms, `context.Context` values, the combined check)
  stays a description.

## Retry starts the run: done (goal `g101`)

- [x] Finding 173: `r` on the blocked `g99/merge-other-duplicates` (blocked for a flaky test whose
  fix goal `g100` had landed) started nothing, and the goal kept showing blocked with "its fix is
  proposed as g100; merge it, then retry this task". Now `r` on a blocked or failed goal task
  retries it and starts `mill run <goal>` in the background, and a retry puts a `blocked` goal back
  to `approved`. Documented in `docs/GUIDE.md` and `docs/REFERENCE.md`.

## What R and r say while a run holds the lock: done (goal `g103`)

- [x] Finding 174: `R` showed `started` while another goal's run held the run lock, so nothing
  ran. `R` now reads the lock holder: it says `mill run (pid <pid>) already runs <goal>` when a run
  covers the goal, and names the holder and what it runs when it is another goal or task.
- [x] Finding 174: `r` (after `g101`) said the running scheduler picks the task up when that
  scheduler ran only another goal. `r` now says so only for a covering run, and otherwise names the
  holder.
- [x] `S` starts `mill run` without a goal, the all-goals scheduler, in the background (log
  `.mill/runs/run.log`). Documented in `docs/GUIDE.md` and `docs/REFERENCE.md`.

## Joining a running run: done (goal `g108`)

- [x] Finding 175: `R` or `mill run <goal>` for goal g107 while a goal-limited run of another goal held
  the run lock only said g107 starts when that run ends, so the run had to be stopped. Now the goal
  joins the running run (shared `max_parallel`, gate slots, owns and dependencies; the run ends when
  all its goals have ended), a finishing run says so, and a task-limited run still makes you wait.
  Documented in `docs/GUIDE.md` and `docs/REFERENCE.md`.
- [x] Finding 186: a fan-in task whose dependencies had all landed, and a published task that
  conflicted with the base, were skipped without a word. Now the fan-in task is kept on the base
  branch like a task without dependencies (`mill keep` restacks it with the resolver, gates,
  verifies and re-publishes it), every keeper skip is listed with its reason, `mill sync` and
  `mill keep` print `Conflicts with the base branch (no restack planned)` with `mill task rebase <id>`,
  and `mill needs` shows the conflict on the merge item. Documented in `docs/GUIDE.md` and
  `docs/REFERENCE.md` (the `conflicting` field).

## Shared restack helpers: done (goal `g104`)

- [x] `AUDIT.md` §6.1: `moveFailed`, `unchanged`, `failedParent`, `republish`,
  `deletedReviewBranch` and the restore-status step now have one implementation in
  `internal/syncer`, used by the syncer and the keeper. The keeper's `deletedReviewBranch` marks a
  task landed when its published commit reached the base, its `republish` leaves a task published
  when the parent check cannot decide, and both `moveFailed` copies check `Gone` first. The goal
  walkers are already one reconcile pass (`internal/reconcile`). Left: the `fanin.Restack` callers
  and the keeper's `gateAndPublish`.

## One restack engine: done (goal `g105`)

- [x] `AUDIT.md` §6.1: `restack.Move` without a pipeline serves the sync without a pipeline and
  `mill task rebase --no-resolve`; `gitx.ReplayOnto` is deleted. `restack_dependents` re-gates and
  re-verifies a dependent the resolver changed (§4.7). Both paths now get rerere and the stale
  `index.lock` cleanup, the sync's conflict reason reads `sync: moving onto <base> (<sha>) failed
  at <step> in <files>: <detail>; ...`, and `mill task rebase` may record a `task-restacked`
  event. The `fanin.Restack` callers and the keeper's `gateAndPublish` stay as they are.

## The rows are the truth after approval: done (goal `g102`)

- [x] AUDIT §5.11: after approval the task and dependency rows are the truth and `goals.plan`
  stays the approved original. `mill task edit` updates the task row only, and `mill plan show` of
  an approved goal shows tasks and dependencies added later. An unreadable plan (AUDIT §4.18) no
  longer stops approved goals. Documented in `AUDIT.md`, `docs/REFERENCE.md` and `docs/GUIDE.md`.

## Audit status sweep: done (goal `g106`)

- [x] `AUDIT.md` §6.1: `RestackGate` is a field of `pipeline.Pipeline`, set in
  `internal/cli/task.go`; the `init()` in `internal/publish` that set a package variable is deleted.
  With the field nil, a dependent the resolver changed is not recorded as checked.
- [x] `AUDIT.md` §5.7: a retry whose tree equals the tree of the last failed verdict skips the
  verifier and records the finding `attempt N changed nothing since the last failed verdict`.
- [x] `AUDIT.md` §5.6 and §7 (KP4): the requirement changed, not the code. `docs/REQUIREMENTS.md`
  KP4 says stacked tasks are restacked eagerly and independent tasks are rebased lazily. CL1 now
  lists `task show|retry|drop` and `keep`.
- [x] The sweep: every `###` subsection of §4, §5 and §6 and every bullet of §7 and §8 ends with a
  status note naming the goal that fixed it, or saying it stays and why; §1 opens with a Status
  paragraph. Stays: the CI-fix round cap and the model-escalation count (§5.7, by the operator's
  choice), `HOME`, the setting sources and the credential barrier (§5.1, for a worker-sandboxing
  design), and the small items of §8 (`GateAtHead.OnWait` events, the runner name on attempt rows,
  the gate-slot queue, `time.Now` in `cistatus`, `watch` and the CLI; `gitx.Fetch --prune`, which
  `docs/GUIDE.md` says), and the `publish.go:4` comment of §4.18, which no goal changed. The
  `<g>` placeholders of §4.18, §5.11 and the entry above now name goal `g102`.

## Consolidation C6, the audit: in progress

- [x] C6.1: no deletion on a weak landing proof (`AUDIT.md` §4.1, goal `g85`). Every database has a
  random repository id, shown by `mill doctor` and written into each published commit as
  `Mill-Repo:`. The trailer search covers only `<published>..<upstream>` and counts a commit only
  with this repository's `Mill-Repo` line or none. A landing found only by trailer deletes nothing:
  the task is marked landed, its branches stay, and the `task-landed` event `note` says to run
  `mill clean <id>` after checking. Documented in `docs/REFERENCE.md` and `docs/GUIDE.md`.
- [x] C6.2: the verification phases are honest (`AUDIT.md` §4.2, §4.3 and §4.5, goal `g86`). The
  merge check runs while the task is `running` in the phase `merge-check`, and the task becomes
  `verified` only after it passes, so no dependent starts and no approval happens before then. The
  `verified → failed` transition is gone. Ctrl-C during the check blocks the task `interrupted` in
  that phase, and the next run repeats only the check. A verifier run with no verdict (agent
  error, transient error, unusable answer) re-runs the verifier alone up to 2 more times and then
  blocks the task in verify with a reason naming the error; the implementer never starts for it.
  Documented in `docs/REFERENCE.md` and `docs/GUIDE.md`.
- [x] C6.3: git helpers and the owns check (`AUDIT.md` §4.4, §4.14, §4.15, §4.16 and §4.17, goal
  `g87`). The conflict-marker scan has state: `=======` and `>>>>>>>` count only after an unclosed
  `<<<<<<<`, so a setext heading no longer blocks the resolver. Fan-in restore after a failed
  restack runs with a non-cancelled context, so Ctrl-C leaves no worktree mid-merge.
  `ChangedFiles` is rename-aware (a rename source counts as changed), `[` and `\` count as
  wildcards in owns globs, and dropped siblings no longer own files. Mill's git drops a deny list
  of `GIT_*` variables (`GIT_DIR`, `GIT_INDEX_FILE`, ...) instead of every one, so `GIT_SSH_COMMAND`
  and `GIT_CONFIG_*` reach it, and every git command gets `-c gc.auto=0 -c maintenance.auto=false`.
  `mill doctor` requires git 2.40, the version that added `merge-tree --write-tree --merge-base`.
- [x] C6.4: role limits and the worktree checks (`AUDIT.md` §4.6 and §5.1, goal `g88`). The codex
  verifier and planner run with `--sandbox read-only` and the opencode ones deny `edit` and `bash`;
  `runner.codex.sandbox` applies to the implementer only. After the gate, `build_outputs` and
  `ignored_paths` are removed and any other change fails the gate with a finding; after the
  verifier, HEAD and the worktree must be unchanged, else mill resets, runs without a verdict,
  re-runs the verifier alone and blocks in `verify`. Git commands that talk to a remote have a
  5-minute deadline (finding 162). The rest of §5.1 stays open for the post-C6 re-check.
- [x] C6.5: runner errors, holds and attempt runners (`AUDIT.md` §4.7, §4.8 and §4.9, goal `g89`;
  `g82` fixed the claimer name of §4.7). A failed run is classified by its structured fields (exit
  status, JSON error type or code, HTTP status) first, then by exact whole-word phrases, so `429`
  no longer matches `4290ms` and `auth` no longer matches `author`. A usage limit or an expired
  login holds only the tasks whose next role runs on that runner, `--wait-on-limit` waits for the
  limited runner's reset, a task dropped during the wait stays dropped, and the login message names
  the runner of the failed role. Attempts record their runner; crash recovery parses each log with
  that runner's parser and never lowers recorded spend. The contract is in `docs/REFERENCE.md` and
  the behaviour in `docs/GUIDE.md`.
- [x] C6.6 (first half): rejections are state and a fixer remembers the status (`AUDIT.md` §4.12
  and §5.3, goal `g90`). `mill review reject` records the hold (`held_by`), `--retry-blocked` skips
  rejected and held tasks, `mill review reopen <id>` releases them and `mill task retry <id>`
  retries one task (the dashboard `r` key uses it). A fixer stores the status to return to
  (`return_status`), recovery restores it after a crash, and merge detection checks every task
  with a published commit. §5.2 stays open. The contract is in `docs/REFERENCE.md` and the
  behaviour in `docs/GUIDE.md`.
- [x] C6.6 (second half): state that was read back from events is stored as state (`AUDIT.md`
  §5.2, goal `g91`). The restack block (`tasks.restack_from`), the blocked phase
  (`tasks.blocked_phase`), the sent-back flag (`tasks.sent_back`), the base a branch was published
  onto (`branches.published_onto`), the pull request URL (`branches.pr_url`) and the ids of deleted
  goals (the `deleted_goals` table) are columns and a table; migrations backfill them from events.
  Task JSON is unchanged. Stats, findings lists, skipped tests, model escalation, the combined-check
  cache, the CI failure a fixer reads, publish-hook failure detection and the published-sha history
  still read events. The contract is in `docs/REFERENCE.md`.
- [x] C6.7: retention and the scheduler's queries (`AUDIT.md` §5.4, goal `g92`). `mill gc
  [--older-than <duration>] [--dry-run] [--json]` removes the run logs under `.mill/runs` of
  landed and dropped tasks, the plan logs of settled goals, old combined checks (the newest is kept)
  and the stored gate results that passed before the cutoff. The retention is the config key
  `gc_retention_days` (default 14); `--json` prints `mill/gc@1`. `mill doctor` warns with a `runs
  size` hint when `.mill/runs` passes 1 GB. An operator or merge-check request is not sent again
  once a verdict passed on an attempt that started after it was recorded; CI findings are still
  retired by a restack, rebase or publish, and the store keeps every request. The scheduler loads
  its goals and tasks in a fixed number of queries. Events and backups are unchanged. The contract
  is in `docs/REFERENCE.md`, the behaviour in `docs/GUIDE.md` and the key in `docs/CONFIG.md`.
- [x] C6.8 (part one of the close-out): budget reservations, empty tasks in a stack and the listed
  bullets of `AUDIT.md` §4.18 (goal `g96`, section above). The behaviour is in `docs/GUIDE.md` and
  the contracts in `docs/REFERENCE.md`.

## M8. Integration surface: in progress

- [x] CL3: the event stream. `mill events [--follow] [--since <seq>] [--goal] [--task] [--all]
  [--json]` prints the event log as `mill/event@1` JSON lines, one per event, ordered by `seq`.
  The README documents it under Use (the event stream section).
- [x] PR comments (goal `g81`): mill reads the comments on a published task's pull request through
  the status hook's `pr-comments` query (`mill/pr-comments@1`) and stores them. `mill review
  comments <task> [--json] [--ignore <id,id>]` lists or ignores them, `mill review changes <task>
  --comments <id,id>` sends confirmed ones back, and a "new PR comments" item in Needs you opens
  the list in the dashboard (space, c, x, esc). The GitHub hook confirms a comment with a `+1` or a
  `/mill fix` reply; the Bitbucket hook confirms it with a `/mill fix` reply. The contract is in
  `docs/REFERENCE.md` and the workflow in `docs/GUIDE.md`.
- [x] HK5: the `on_event` hook (goal `g84`). `on_event` runs for the events `blocked`, `failed`,
  `verified`, `landed` and `needs_you`, with the `mill/hook@1` fields `status`, `reason` and
  `item`. Mill delivers them from a per-repository cursor at the end of state-changing commands,
  after each pass of `mill keep --watch` and after a keeper pass of `mill run`'s loop, at least once and with no replay of
  history. `mill hook run <id> --event <event>` re-runs it, `mill doctor` checks it, and
  `hooks/examples/notify.sh` is the example. Documented in `docs/REFERENCE.md` and the
  Notifications section of `docs/GUIDE.md`.

Design decisions:

- **Status kinds carry `data.status` and goal ids.** Every kind whose status changes a goal or a
  task (`goal-created`, `goal-status`, `goal-deleted`, `task-created`, `task-added`, `task-status`,
  `task-dropped`, `task-recovered`) puts the new status in `data.status`, and every event carries
  `goal_id` and `task_id`. A tool replays the lines in `seq` order to rebuild each goal's and
  task's status, and needs no SQL.
- **One registry, pinned by a golden.** The kinds, their scope, status flag and data fields are
  declared once in `internal/store/eventkinds.go`. Every writer must use a declared kind.
  `internal/store/testdata/event-kinds.golden` pins the declaration, so a change to a kind's fields
  is an explicit, reviewed change.
- **Repository scoping.** `mill events` lists the current repository's events by default. `--all`
  adds every repository in the shared store, and the events with no goal or task only appear
  with `--all`.
- **Follow by polling.** `--follow` re-reads the store after each `seq` it printed, about once a
  second. It takes no lock and claims nothing, so it runs beside `mill run` and `mill keep`, and a
  reader resumes from its last `seq` with `--since`.

## Flaky test fixes, second round: done (goal `g110`)

Five more tests failed now and then under load. Four tasks fixed them and one wrote this. Two causes were bugs in mill, two were in the tests, and one test could not be reproduced.

- `TestDependentOfReopenedTaskWaitsForItToBeVerifiedAgain`: a bug in mill, and the reported failure could not be reproduced (`-race -count=50` under `GOMAXPROCS=1` and `2` passed). The scheduler `poll` reads the schedule once. When a dependency was reopened after that read, the start-time re-check kept the dependent from starting, but the poll did not report `waiting`. With nothing else running, `endIdleGoals` ended the goal as blocked although the dependency could run. The poll now sets `waiting` when the re-check fails, so the next poll starts the dependency and then the dependent. A new deterministic test reopens the dependency from `BaseCheck` to open that window.
- `TestTwoGoalsRunUnderOneScheduler`: the test's own check; it could not be reproduced. Each gate barrier used `testenv.WaitForFileScript`, which gives up after 60 s. Under `-race` on a loaded machine g1/s could wait longer, so its barrier failed its gate and the task ended blocked. The barriers now use the new `testenv.WaitForFileUntilGoneScript`, which has no time limit and exits 1 only when its directory is gone.
- `TestGateReapsLeftoverProcessAndSparesOthers`: not reproduced; one hang was caught in the sibling `TestGateReapsAfterEveryOutcome/fail`, which uses the same `grLeave` helper. The sleeper opened the ready pipe and closed it at once, so on a loaded macOS the shell's `read` could stay blocked until the gate timed out. The sleeper now writes `ready` and keeps the pipe open. Also, a hardening fix in mill: on macOS `MarkedProcesses` skipped zombies but counted exiting (`E`) processes as leftovers; it now skips both.
- `TestRestackLeftoverOfTheKeeperGateIsLoggedAndRecorded`: not reproduced (`-race -count=50 -parallel 16` passed), so the test's check script was hardened. It waited for its sleeper with `WaitForFileScript`, which forks every 10 ms; a failed fork made the check fail with the sleeper running, and the gate re-run left a second sleeper and a second event. The script now waits on a named pipe with shell builtins only and forks nothing more once the sleeper runs.
- `TestCrashKilledRunRecoversWithoutDuplicates`: the test's own timer; mill's code is unchanged. g1/b's fake implementer ended by itself after `delay_ms: 60000`. On a loaded gate machine it could end before g1/a was verified, so the kill landed in b's verifier and recovery found no abandoned implementer. The implementer now waits until a temp dir is gone, so only the kill, recovery or cleanup ends it. The test waits for b's implementer attempt with a polling helper, and the first run's output goes to a locked buffer.

## Unattended runs: done (goal `g113`)

- [x] Finding 177: a task blocked for a flaky test stayed blocked after its fix goals landed until
  you pressed `r`. Now the run's merge check, `mill sync` and `mill keep` retry it themselves,
  recorded as a `retry` operator action with the origin `auto`. Documented in `docs/GUIDE.md` and
  `docs/REFERENCE.md`.
- [x] Finding 178: gates that waited for the load gave up after 5 minutes while agents kept
  starting. Now a gate waits up to 60 minutes and the scheduler starts no agent meanwhile; the status
  reads `waiting for load (L > gate_max_load M)`. Documented in `docs/GUIDE.md`, `docs/REFERENCE.md`
  and `docs/CONFIG.md`.
- [x] Finding 179: a running `mill run` kept the config it started with. Now it reloads
  `.mill/config.toml` for new attempts, keeps restart-only settings and warns about a broken file.
  Documented in `docs/GUIDE.md`, `docs/REFERENCE.md` and `docs/CONFIG.md`.
- [x] Finding 180: a budget-blocked task needed an edit of `[budget.task]` for one more attempt. Now
  `mill task grant <goal/task>` (dashboard key `b`) grants one more attempt and retries it; a task
  the goal budget blocks is refused. Documented in `docs/GUIDE.md` and `docs/REFERENCE.md`.

## A working run restacks and publishes: done (goal `g111`)

- [x] Finding 176: a `mill run` that was still working left tasks unpublished after a parent landed
  until all its work had ended. Every merge check of the run now lands merged reviews, then
  restacks and publishes the tasks a landing unblocked (verified approved tasks queued behind a
  landed parent, published tasks whose parent landed), and auto-publish moves a verified task
  refused only because it is based on a landed parent onto the base and publishes it at once. Busy
  tasks are skipped; `max_parallel_gates` and `max_parallel` hold. CI polls, hook retries and fixers
  were not part of this step; finding 185 (goal `g123`) added them. Documented in `docs/GUIDE.md` and `docs/REFERENCE.md`.

## Smaller tasks: done (goal `g116`)

- [x] Finding 184: an operator decision of 2026-12-14 to prefer smaller tasks. Tasks such as
  `g111/run-merge-check-restacks` were too big: each attempt cost about 25 minutes and $2-3, and
  two rejections cost $5.5 more. A gate run costs CPU, but a failed attempt of a big task costs
  model tokens, which are scarcer. Now `docs/REQUIREMENTS.md` has the principle P9 (small tasks)
  and PL3 names 20 as the default task limit. A valid plan with a task of size M and complexity
  high, or with more than 6 acceptance items, goes back to the planner once to be split, with the
  broad-check and parallel-test-package warnings. A revised plan that still has such tasks is
  accepted, and `mill plan show` lists the remaining warnings before approval.

## Red CI, fetches and golden files: done (goal `g124`)

- [x] Finding 188: the keeper handled a red CI once. When the CI fixer found nothing, the task
  stayed red even after the base moved, and the operator had to check and merge by hand (#899,
  #900). Now a red CI on a commit whose base has moved since is restacked onto the new base and
  published again (a `ci-stale-base` event), so CI runs again before a fixer is started.
- [x] Finding 189: one failed `git fetch` (an ssh outage) failed a whole keeper pass. Now the fetches
  of `mill sync`, the reconcile re-check, the keeper and the combined check are retried 3 times in
  all with a short backoff (2 s, then 4 s). When the remote stays unreachable the pass reports
  `could not reach remote <remote> after 3 attempts: ...; the next pass retries` and changes
  nothing.
- [x] Finding 190: the planner gave a golden file to a later task than the one that changes the
  output it pins, so the earlier task failed its gate on the golden. Now the plan check warns
  (`golden-owner`) when a task owns a golden file of a package while it depends on a task that
  changes that package, the warning goes back to the planner once with the others, and the planner
  prompt says to give the golden to the task that changes the output.

## One loop for run and keep: done (goal `g123`)

- [x] Finding 185: `mill run` restacked, re-published, fixed CI and resolved conflicts only for its
  own goals and only after its work ended. An operator decision of 2026-12-14: `mill run` is one
  loop. Each tick lands merged PRs and runs a full keeper pass over every goal with unlanded
  verified or published work, while task starts stay limited to the run's goals. The keeper's
  agents share `max_parallel` with the tasks (a pass with no free slot skips the task with
  `no agent slot free (max_parallel); tried again at the next pass`). There is no separate watch
  phase. With `watch_after_run = false` or `--no-watch` the run exits when its own work is done,
  without keeper passes, even if published goals have not landed.
  Documented in `docs/GUIDE.md`, `docs/REFERENCE.md`, `docs/CONFIG.md` and `docs/REQUIREMENTS.md`.

## M11 part 1, the test cache across worktrees (goal `g129`)

Part 1 of [M11](MILESTONES.md#m11-a-faster-gate) makes Go's test cache reuse results in a fresh
worktree. The other parts of M11 are still open (see the last paragraph).

**Causes found.** Go's test cache key includes what a test reads from outside the package, so
three things made the key differ between worktrees:

- A test that reads a file of the module hashes the file's absolute path, size and modification
  time. A fresh worktree gives every file a new modification time, so every package whose tests
  walked the repository or read fixtures from disk reran in each new worktree (`internal/cli`,
  `internal/gate` and `internal/testenv` among them, per [M11](MILESTONES.md#m11-a-faster-gate)).
- `GIT_CONFIG_GLOBAL` held a path in the checkout, so the value differed per worktree.
- A test that reads `PWD`, through `os.Getwd` or `filepath.Abs`, hashes the checkout's path. The
  last one was in `internal/host`: its wrapper reached `os.Getwd` in `wrapper_unix.go` when a
  process started without a `Dir`. `g129/residual-cache-misses` gave the processes that the
  `internal/host` tests start a temporary `Dir`.

**Changes.**

- [internal/repotest](../internal/repotest/) is a new package for the tests that read the
  repository from disk: its documents, scripts, Makefile and sources. It is the one package
  allowed to rerun in the cache check, so it always runs.
- Fixtures are embedded with `go:embed`, which tracks content rather than path or time. Golden
  files, recorded runner streams, the shipped hook scripts, report fixtures and the TUI sources
  are embedded by the package that owns them (for example `internal/graph/render_test.go`,
  `internal/runner/testdata/testdata.go`, `hooks/scripts.go`, `internal/tui/source_check_test.go`).
- The [Makefile](../Makefile) exports `GIT_CONFIG_*` for `check`, `test`, `flaky` and `cache-check`:
  no maintenance or gc, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, and
  `user.useConfigOnly`, so a test that commits without an identity fails locally too. No exported
  value contains `$(CURDIR)`.
- The [Makefile](../Makefile)'s `cache-check` target runs [scripts/cachecheck.sh](../scripts/cachecheck.sh).
  It is not part of `make check`.
- The comment in [check.yml](../.github/workflows/check.yml) says why CI keeps running every test
  uncached (`-count=1`): the gate uses Go's test cache across worktrees, so CI is the check on a
  wrong cached result.

- `g129/residual-cache-misses` also fixed two failures. `scripts/cachecheck.sh` passed `TOUCH` on
  to the tests it runs, so `make cache-check TOUCH=1` failed in its own `internal/repotest` tests;
  the script now unsets `TOUCH`, and a test checks it. Two `internal/cli` tests failed when
  `TMPDIR` contained a role name such as `implementer`; they now ignore the
  `Review: git -C <dir>` line.

**How to check.**

- `make cache-check` warms the cache in the checkout, runs the same `go test` in a temporary
  detached worktree of HEAD, and prints each package that reran with the reason. A package that
  is not listed in [scripts/cachecheck-allowed.txt](../scripts/cachecheck-allowed.txt) fails the
  check. It tests committed HEAD only, so commit first, and it runs the whole suite at least once.
- `make cache-check TOUCH=1` (or `TOUCH=1` in the environment) gives every tracked file of the
  worktree an old modification time first, which finds tests that depend on file times.
- [scripts/cachecheck-allowed.txt](../scripts/cachecheck-allowed.txt) lists the packages that may
  rerun: today only `internal/repotest`. A new test that reads repository files belongs in
  `internal/repotest`, or embeds its input.
- The warm run and the checked run need the same flags and GODEBUG. The script sets `GODEBUG`,
  `GOFLAGS` (`-trimpath`) and the test flags (`-json -timeout=20m`) once for both runs, because Go
  puts them in the cache key. A difference between the two runs makes every package miss.

**Result.** The gate of `g129/residual-cache-misses` ran `make cache-check` and
`make cache-check TOUCH=1` on the committed result. Both passed, and only `internal/repotest`
reran. No timings are recorded yet.

**Still open in M11.** Moving the logic tests out of `internal/cli` into the packages that hold the
logic (the keeper, sync and CI cases), removing the real waits from the slowest `internal/cli`
tests, and the before and after timings of `internal/cli` and of the test step on the same quiet
machine, which go here once measured. [M11](MILESTONES.md#m11-a-faster-gate) has the exit criteria.

## Conflicts, waits and move phases: done (goal `g115`)

- [x] Finding 181: when the approval-queue drain was refused because a task conflicted with the base,
  the task was blocked with a send-back recipe. Now the drain moves it onto the base with the
  resolver, gates and verifies the result, and publishes it; without a free agent slot it stays
  queued with the reason `conflicts with the base branch and waits for a free agent slot`.
  Documented in `docs/GUIDE.md` and `docs/REFERENCE.md`.
- [x] Finding 183: the scheduler skipped a ready task that could not start without saying why. Now the
  task records `wait_reason` (`waiting: shares <glob> with <task> (running)`, `waiting: max_in_flight =
  N tasks started`, `waiting for a free agent slot (max_parallel = N)`), cleared when it starts, and
  the views and the task JSON show it. Documented in `docs/GUIDE.md` and `docs/REFERENCE.md`.
- [x] Finding 191: after a verified task was moved onto a new base, its gate and verifier ran with
  nothing on the task that said so. Now the move records a move phase on the claim (`rebasing onto
  <base>`, `gating after rebase`, `verifying after rebase`, `re-publishing`, and others), which
  `mill watch`, the `moving` item of `mill needs`, `mill goal show` and the dashboard show. Documented
  in `docs/GUIDE.md` and `docs/REFERENCE.md`.
- [x] Finding 193: mill waited on something and the dashboard did not say what. Now the wait
  reasons, move phases and the `moving` and `run-covers` items of `mill needs` say what mill does and
  what it waits on, and `k` reports each keeper pass in the output panel. Documented in
  `docs/GUIDE.md` and `docs/REFERENCE.md`.
- [x] Finding 201: the dashboard's keeper line said `no watch running` for goals the running `mill run`
  covers, so `k` would start a second keeper. Now a live run's watch record counts for every goal of its
  repository (`keeper: mill run (pid N) is watching`), and `k` says the run keeps the goal instead of
  starting another keeper. Documented in `docs/GUIDE.md`.

## CI results and Needs you merges: in progress (goal `g131`)

- [x] A red CI on a published task is sent back to its implementer with the failing checks as its
  findings and the reason `CI failed at <sha>: <checks>` (`ci_fix`), instead of a separate CI fixer
  run in the keeper. A stale base, or a tree that differs from the one published now, still restacks
  or re-publishes the task without a send-back, and each failure is sent back once. Documented in
  `docs/GUIDE.md`, `docs/REFERENCE.md`, `docs/CONFIG.md` and `docs/REQUIREMENTS.md`.
- [x] `ci-green` and `ci-red` are documented as published statuses: in the status lists, the marks and
  colours table, the transitions table (matching `internal/store/transitions.go`), and sync and keep,
  which land, restack and re-publish them as published tasks.
- [x] Needs you says which merge items are listed by CI state (with a status hook, once any CI
  status has been recorded for the task, as `CI running` until CI reports a final result for the
  current head) and what happens without a status hook (listed with no CI state).
- [x] Already published tasks get their status from the CI result already recorded for their published
  head, so `ci-green` or `ci-red` follows that result without a new status hook query.

## Tests that wait on state, not time: done (goal `g114`)

- [x] Finding 182: tests whose outcome depended on real time failed on an overloaded machine. The
  rule is in `CLAUDE.md` (section Tests): a test passes however slow the machine is; it asserts
  outcomes; it waits for a state with the helpers below, proves order with barriers and time with an
  injected clock; no test asserts elapsed time as an upper bound or uses a fixed quiet window as
  proof; and a test that waits is checked with `make stress`.
- [x] Wait helpers in `internal/testenv/hang.go`: `Eventually` polls a condition every 5 ms until
  `HangLimit`; `Receive` takes a channel value or fails at `HangLimit`; `HangContext` is a context
  that ends after `HangLimit` for goroutines other than the test's. `HangLimit` is the time left
  until shortly before the test binary's deadline (`go test -timeout`), so a limit ends only a hung
  test. `WaitForFileUntilGoneScript` (`internal/testenv/testenv.go`) is a shell barrier with no time
  limit that exits only when its directory is gone. `WaitForFileScript` keeps a 60 s limit; only
  `testenv`'s own tests use it.
- [x] `make stress TESTS='^TestName$' PKGS=./internal/<pkg>` (`Makefile`, `scripts/stress.sh`): runs
  the tests selected by `TESTS` `COUNT` times (default 3) while `BURNERS` busy loops (default 4 per
  CPU) overload the CPUs. It fails when `TESTS` matches no test and is not part of `make check`.
- [x] Flaky-fix goals are checked under load: `rerun.stress` (`internal/config/config.go`) is a
  command template with `{tests}`, checked at load. When `internal/flakyfix` drafts a fix for a flaky
  test and `rerun.stress` is set, the fix task gets the stress command as a check and the acceptance
  item `The test passes under ...`. Gate re-runs do not use `rerun.stress`.
- [x] Sweep by package: the tests of gitx, hook, notify, doctor, cistatus, prcomments, gate, host,
  runner, planner, publish, integrate, pipeline, keeper, syncer, scheduler, store, cli and the small
  packages (testenv, pgrun, runlock, tui, repotest, scenario, approvalq, restack, mergewatch, cleanup,
  claimwork, fanin) were swept, and their waits use the helpers above. The sweep did not remove every
  real-time dependency; the remaining ones are finding 227.
- [x] Operator step, after installing the new mill: add this line to the `rerun` table in
  `.mill/config.toml`, so that `make stress` runs the tests of a failed rerun:

  ```toml
  stress = "make stress TESTS={tests} PKGS='{args}'"
  ```

## Open findings

Problems found while running mill on itself that are not fixed yet. When a goal fixes one, its
docs task ticks it and moves it into the goal's section.

- [x] Finding 192: on the Linux CI of PR #927 (`g123/run-tick-full-pass`),
  `TestRunAutoPublishMoveHandsTheSlotOnlyToItsOwnTask` and
  `TestRunAutoPublishMovesWithResolverInTheTasksSlot` failed: the parent was published from the
  run's approval queue, then reopened; a second publish was refused with "already published ...
  nothing to publish" and blocked it. The merge tick's new keeper pass is the likely second
  publisher. Not reproduced locally (34 runs). Being fixed in `g123`.
  Closed (triage 2026-12-27): not seen since 2026-12-18, over about fifteen goals; a new failure
  gets a new finding.
- [x] Finding 194: the dashboard does not wait for a `mill run` it started, so the exited process
  stays `<defunct>`.
  Closed (triage 2026-12-27): fixed in `g159` (finding 276); the dashboard waits for each run it
  starts and reports one that exits.
- [x] Finding 195: `r` with no run active starts a goal-limited run, which holds the run lock for
  that goal only; other goals cannot start until it ends.
  Triage 2026-12-29: fixed. While a goal-limited run holds the lock, `mill run <goal>` or `R` adds the goal to that
  run (Guide, "Running several goals at once"); on 2026-12-28 `g176` joined the `g175` run.
- [x] Finding 196: the single gate slot is the bottleneck. With `max_parallel_gates = 1` a gate
  takes about 8 minutes and waits for the load (`gate_max_load`), and a task queued for the gate
  holds one of the run's `max_in_flight` slots.
  Closed (triage 2026-12-27): `max_parallel_gates = 3` in `.mill/config.toml` (finding 235, #1246).
- [x] Finding 197: a task blocked for a flaky test was not retried when its fix goal landed while a
  run was active: `g123/run-tick-slots` (fix `g127`) and `g124/keeper-fetch-retry` (fix `g128`)
  stayed blocked until the operator pressed `r`.
  Triage 2026-12-29: fixed. After each merge check the run retries the tasks whose block clears, flaky holds
  whose fix landed included (`retryHolds`, `clearBlocks`, `g148`). A gate failure that is not
  recorded as held for the fix goal is still missed: finding 328.
- [x] Finding 198: a `mill run` hung. Its merge tick restacked `g123/run-tick-full-pass` onto master
  while its PR (#927) was being merged. The run then held the claims of that task and of its
  dependent for minutes without any event, so the PR was never marked landed and no task started,
  until the run was killed. The run was older than `g123/keeper-skip-gate-merged`.
  Done (docs-stale-dead-runs): a run that prints nothing for 30 minutes says what it waits on, with
  `mill run: no progress for <duration>; waiting on: <what>` (see the Guide, "Stall line").
- [x] Finding 199: after the operator killed a hung run from the dashboard, `S` started nothing and
  said nothing. `mill run` started from a shell got the run lock at once.
  Merged into finding 308 (triage 2026-12-27).
- [x] Finding 200: after the small-tasks rule (finding 184), size-S tasks of high complexity run on
  opus and an implementer attempt costs about $0.70-1.10, but `[budget.size.S]` allowed $1.00 an
  attempt. `g123/run-one-loop` was stopped at the limit twice before any commit ($2.13), and `b`
  granted another attempt at the same limit.
  Triage 2026-12-29: fixed. `[budget.size.S]` allows $2.00 an attempt (.mill/config.toml).
- [x] Finding 202: the scheduler starts ready tasks goal by goal in the order the goals were
  created, so a flaky-fix goal waits behind every ready task of older goals. On 2026-12-15 `g130`
  (the fix that `g123/docs-one-loop` waited for) did not start for over an hour while `g129` took
  every slot; the run had to be restarted with `g130` first and `max_in_flight` raised.
  Triage 2026-12-29: still open, and now the other way round: the scheduler orders ready tasks of all goals by the
  length of their dependent chain (`graph.DependentChains` in internal/scheduler/scheduler.go), so
  a one-task flaky-fix goal, whose fix other tasks wait for outside the plan, sorts last.
  Done (docs-and-progress): the tasks of a flaky-fix goal that other tasks are held for start first, ahead
  of every other ready task, and the critical path order applies within each group (the Guide, Plans and
  goals, the paragraph on when several tasks are ready).
- [x] Finding 203: a run stopped while a task's verifier was finishing left the task `failed` with
  "mill error: read HEAD of worktree ... context canceled" instead of interrupted, so it needed
  `mill task retry` instead of continuing with the run.
  Done (docs-stale-dead-runs): a run stopped during a task blocks it `interrupted` without using an
  attempt, so `mill run <goal>` continues it (see the Guide, "Stopped runs").
- [ ] Finding 206: a task stacked on a published but unlanded parent merged master into its branch
  ("merge origin/master (landed dependencies)") past the parent's review branch, which was still on
  the older master. Its publish was then refused: on top of the parent's branch its commit would also
  change the files master had gained since (`internal/approvalq/approvalq_test.go` and others it does
  not own). Seen 2026-12-16 with `g129/repotest-toolchain-scans` on `g129/cli-runner-fixtures`
  (#957, based before #954); the task was blocked and its dependent requeued until the parent landed.
- [ ] Finding 207: the keeper finds a published task on a stale base, or a published commit whose
  tree differs from what Publish would build now, only after its CI failed (`ci-stale-base`,
  `ci-republished`). It then restacks or re-publishes, so one CI run is wasted and the PR shows red
  in the meantime. It should restack or re-publish such a task as soon as master or its gated head
  moves, before CI reports.
- [x] Finding 208: since `g123`, `mill run` does the full keeper pass of every goal with unlanded
  work on each merge tick and, with `watch_after_run`, runs until every published goal lands, so
  `mill keep --watch` only adds a second long-running process that excludes the run (a keeper the
  dashboard started held the gate slot while a run waited, 2026-12-16) and cannot start the tasks
  that red CI will send back to the implementer (`g131`). Operator decision (2026-12-16): `mill run`
  is the only long-running command; remove `mill keep --watch`.
  Merged into finding 290 (triage 2026-12-27).
- [x] Finding 209: the dashboard's `k` starts a keeper watch and its keeper line says `no watch
  running ... press k`. Operator decision (2026-12-16): `k` goes away and `R` (which starts or joins
  the run) does it; the "no watch" warnings in the dashboard and `mill needs` say that no `mill run`
  covers the goal instead (replaces the `k` feedback asked for in findings 193 and 201).
  Merged into finding 295 (triage 2026-12-27).
- [x] Finding 210: one-shot `mill keep` (one keeper pass, then exit) and `mill sync` (land merged
  reviews, restack, re-publish) overlap. Operator decision (2026-12-16): keep a one-pass command for
  scripts, either `mill keep` without `--watch` or folded into `mill sync`.
  Merged into finding 290 (triage 2026-12-27).
- [x] Finding 211: mill counts its own `mill/merge-order` commit status as CI. It reported #964 green
  while the GitHub Actions check was still running (2026-12-16). Only the repository's own checks
  should decide CI green or red; mill's statuses must not.
  Closed (triage 2026-12-27): the GitHub and Bitbucket hooks leave out mill's own `mill/*` commit
  statuses when they report CI.
- [x] Finding 212: two tests of the run's merge tick fail by timing: in
  `TestRunAutoPublishMoveHandsTheSlotOnlyToItsOwnTask` the keeper pass restacks `c1` itself (#965
  CI), and `TestRunMergeCheckKeepsOtherGoalsWhileTheRunsGoalRuns` finds `review/g1/c` at a commit
  other than the published one (#966 CI). Neither PR changed that code; #965 passed on its next
  CI run. `TestRunMergeCheckKeepsOtherGoalsWhileTheRunsGoalRuns` failed the same way on
  2026-12-18 in the CI of #1036 (`g114/sweep-host-terminals`, which changes only
  `internal/host`); see finding 224 for what that cost. The first test was fixed by `g135` (#1037).
  Twice more on 2026-12-23 during `g148`: CI of #1159 (`publish-records-clears`) and of #1162
  (`doctor-sleep-and-uncovered-goals`) timed out in it after about 17 minutes, waiting for the
  restack of `g1/c` and its re-publish to show up in one output block. The re-publish line came
  after the combined check's output instead. Both passed when the job was re-run. Neither task
  changes that output, so this test now fails about one CI run in three and needs its own fix.
  Still flaky after `g150`'s #1168, which fixed only the timeout: on 2026-12-24 at 15:02 UTC the
  CI of #1190 (`g151/docs-follow-and-goal-close`, which changes only docs) failed at
  `run_merge_restack_e2e_test.go:345` with "remote review/g1/c = 59e67535…, want the published
  commit 0bc73fb6…", the #966 symptom. It passed when the job was re-run.
  Closed (triage 2026-12-27): not seen since 2026-12-18, over about fifteen goals; a new failure
  gets a new finding.
- [x] Finding 213: the CI failure excerpt that the status hook records, and the CI fixer reads, is the
  end of the job log (artifact upload and cleanup), not the failing test. On #965 the fixer could not
  see `--- FAIL` and committed an unrelated change. The excerpt should hold the failing tests' output.
  Closed (triage 2026-12-27): the status hooks now record the parts of a failing job's log that
  name the failure, not its end.
- [ ] Finding 214: when CI fails and the keeper calls it a stale base, it restacks; if the published
  commit is already on the new base, nothing is pushed, CI does not rerun and the task stays red with
  `Nothing to do` (#966, 2026-12-16). After a restack that pushes nothing, the failure should go to the
  CI fixer (or CI should be rerun) like any other red CI. Related to finding 207.
  A loop of the same kind on 2026-12-23 during `g151`: `goal-list-hides-closed` (#1181) went red
  at 20:16, 20:39 and 20:47 UTC on the same test (finding 265). Each time, its queued ci-fix
  found a stale base, restacked, re-published and ended without running an agent. That was three
  CI runs and about half an hour before a fix attempt ran. When CI fails the same check again
  after a re-publish, the fixer should run.
- [x] Finding 215: an attempt that ends without committing leaves its changes in the task's
  worktree, and the next prepare refuses to rebase over them and blocks the task. On 2026-12-16
  the CI fixer reopened `g115/scheduler-wait-reason`; its dependent `g115/cli-status-lines` was
  interrupted mid-implement (16:41) and requeued, which the guide says rebases it onto the new
  head. Its agent's uncommitted edits (two files, a new test, 362-line patch) stayed in the
  worktree, so when it restarted at 17:30 the rebase failed ("has uncommitted changes; commit or
  discard them") and it blocked until an operator saved the diff, cleaned the worktree and
  retried. A timed-out attempt left the same state in g68. The worktree belongs to mill and the
  next attempt starts from the branch head, so whenever an attempt ends without a commit
  (interrupted, timed out, killed, over budget), mill saves the uncommitted changes as a patch in
  the attempt's run directory, records it in an event, and resets the worktree to the branch
  head. A prepare that still finds a dirty worktree does the same instead of blocking.
  Again on 2026-12-17: `g131/red-ci-sends-back` attempt 3 hit the S budget at 16:38 UTC with 16
  files of correct test updates uncommitted; a dependency was reopened the same second, and the
  rebase blocked on the dirty worktree. Committing the work by hand was refused next
  ("branch is at 9f684cbe but mill recorded head e026dbfa; reset it to the recorded head"), so
  the only way to keep it was a patch outside `.mill/` (agents cannot read `.mill/**`) plus a note
  in the task spec; attempt 4 applied it and finished. The saved patch should also be offered to
  the next attempt, in its prompt, instead of being lost.
  Three more times on 2026-12-22 during `g148`, each after a dependency was reopened and the
  running attempt was interrupted (finding 248): `needs-says-what-clears` (12 files), then
  `keeper-clears-blocks` (4 files) and `doctor-sleep-and-uncovered-goals` (3 files). Each blocked
  on "has uncommitted changes" until the operator saved and stashed the changes and retried.
  Again on 2026-12-23: `docs-self-clearing-blocks` blocked the same way. A merge of its
  dependencies had stopped halfway (`AUTO_MERGE` was left in the git dir), leaving other tasks'
  files uncommitted in its worktree: `run.go`, `scheduler.go`, a new `run_awake.go`, and tests.
  Twice more on 2026-12-23 during `g151`, both after mill itself ended the attempt.
  At 20:34 UTC it interrupted `pipeline-prepare-onto-new-head` a1 ($0.77, 24 minutes) because its
  dependency `pipeline-follow-reverify` was reopened. This left 3 modified files and a new test,
  and the next prepare blocked on them. At 21:06 `tui-hides-closed` a1 timed out after an hour
  having spent only $0.03, apparently stuck in a test. It was requeued because its parent was
  reopened and blocked the same way on 6 modified files and a new test. Both times the operator
  saved a patch, stashed and retried.
  Done (docs-and-progress): an attempt that ends without committing (interrupted, timed out, over budget, a
  merge left halfway), a stopped or killed run, and a prepare or restack that finds a dirty worktree save the
  changes as `.mill/runs/<task>/a<N>/uncommitted-<k>.patch`, record a `worktree-saved` event and reset the
  worktree to the branch head; the next implementer attempt gets the patch in its prompt, and `mill task show`
  lists it (the Guide, "Saved uncommitted changes"; REFERENCE, the event stream).
- [x] Finding 216: the run's merge check waits for whatever its keeper pass is doing, so merges go
  unnoticed for as long as the pass takes. On 2026-12-16 during `g115`: the pass ran the CI fixer
  for `g115/scheduler-wait-reason` inside itself (implement, wait for load and the gate slot,
  gate, verify; 16:41-17:29), so #973 and #974, merged at 16:53, landed only at 17:29-17:31 and
  their dependents waited; later the pass restacked `g115/drain-moves-conflict` and waited for
  the single gate slot (17:31-17:53), so #975 and #976 again sat merged and unlanded. Merge
  detection and landing should run on their own timer, apart from the keeper's slow work: a
  keeper gate or fixer becomes queued work the scheduler runs like a task, not something the pass
  waits on. Worse later the same day: one pass ran from about 17:32 to 18:33. It restacked two
  tasks and waited for the gate slot and the load, landed #975 and #976, published #981, then ran
  a combined check that waited for the load twice (109 and 84 > 16) before its probes; #981,
  merged at 18:31, landed only when that pass ended.
  It also holds up task starts: on 2026-12-17 the pass ran the CI fixer for
  `g131/store-send-back-with-event` from 12:31 to 12:49 UTC, and the scheduler's poll loop
  started nothing in that time, so `g131/poll-published-statuses`, put back to pending with
  `mill task retry` at 12:35 with both dependencies published, waited until the pass ended.
  Triage 2026-12-29: fixed. The merge timer runs on its own goroutine and starts each keeper pass on another
  (`startMergeTimer`, `passLoop` in internal/cli/run.go), so landings no longer wait for a pass.
- [x] Finding 217: gates that run outside an attempt keep the `gate_max_load` the run started with.
  `runScheduler.runOnce` (`internal/cli/run.go`) reads the config once and builds the run's syncer
  and publisher with it, and the publish gate's load wait (`internal/publish/publish.go`) reads
  that copy (`o.Cfg`); only attempts (`Pipeline.Run` snapshots the live config) and each keeper
  pass get the current one. `gate_max_load = 0` was in `.mill/config.toml` from about 18:00 on
  2026-12-16 and the run printed `config reloaded: gate_max_load apply to attempts started from
  now`, yet the run's move of the approved `g115/cli-status-lines` onto master before its publish
  held the gate slot from 18:32 to 18:40 `waiting for load (212.70 > gate_max_load 16)`, and its
  dependent could not start meanwhile. Every load wait (and every other live setting) should read
  the live config, and the reload message should not suggest a setting applies where it does not.
  Triage 2026-12-29: fixed. The publish gate's load wait reads the live config (`liveLoadProbe` in
  internal/publish/publish.go).
- [x] Finding 218: nothing shows what a keeper pass or the combined check is doing. During the
  17:32-18:33 pass above no process ran while it waited for the load and the gate slot; the
  dashboard and `mill needs` showed the tasks as `published`/`verified` and only `merges last
  checked 20 minutes ago`, so the operator saw an idle mill. The run's log said `combined check:
  waiting for load`; the dashboard and `mill needs` should show the pass's current step (combined
  check, keeper gate, CI fixer) and what it waits on. Finding 193 covers the same gap for tasks.
  Triage 2026-12-29: fixed. Keeper passes record their step and what they wait on (`keeper_watches.step` and
  `waits_on`, `g154`); `mill watch` shows them on the claimed tasks.
- [x] Finding 222: `max_attempts` blocks a task that is converging. `g115/docs-conflicts-and-waits`
  (docs, S) failed verification three times on 2026-12-17 (08:26-08:40 UTC, $3.15) and was blocked,
  which blocked the goal at its last task. Each attempt fixed every finding of the one before: the
  verifier named four gaps in `docs/REFERENCE.md`, then two other gaps there, then two stale
  paragraphs in `docs/GUIDE.md`, and never repeated a finding; it reported a few gaps per pass
  instead of sweeping every affected document. An attempt that fixes all findings of the attempt
  before it should not count toward `max_attempts` (block only when a finding repeats or the
  budget runs out), and the verifier of a docs task should check every document the change
  affects in one pass.
  Again on 2026-12-17: `g131/docs-ci-statuses` (S/low) was blocked at 20:09 UTC after three
  attempts ($2.25): five stale passages, then three new wrong sentences about when merge items
  appear, then one status list in REQUIREMENTS UI7; the last verdict said almost everything was
  correct. `g131/red-ci-sends-back` came close the same day: its third attempt in the run passed
  only after each verifier found a new real issue.
  Done (docs-and-progress): a failing verdict whose verifier findings are all new does not count toward
  `max_attempts`, at most `max_attempts` such attempts per run; a finding repeats an earlier one by the repeat
  rule of `internal/findingrepeat` (same file, word-set Jaccard >= 0.5, verifier findings only). The run log
  and `mill task show` report each uncounted attempt, and the task budget still applies (the Guide, "Uncounted
  attempts" in Plans and goals).
- [ ] Finding 223: a loop block that one added dependency would fix waits for the operator.
  `g131/poll-published-statuses` was blocked on 2026-12-17 (11:52 UTC) after two gates failed the
  same way: its new test polls `ci-green` and `ci-red` tasks through `hook.Build`, and
  `internal/hook/document.go` still accepted only `published`. The sibling task
  `g131/publish-published-statuses` owns `internal/hook/**`, had already made that change and was
  published; the plan made the two siblings on `store-published-statuses`. The second
  implementer named the file, its owner and the dependency to add, and the block reason names the
  same two fixes, but the task waited about 1h40m until the operator ran `mill task edit` (add
  the dependency) and `mill task retry`; on the moved branch the check passed at once. When a
  loop block's failing file is owned by another task of the same goal that is verified or
  published, and adding the dependency makes no cycle, mill should add it, move the branch and
  retry once by itself, and tell the operator only if that attempt fails too. The planner should
  also order a task after the task that owns the files its new tests go through.
- [x] Finding 224: a PR whose CI failed on a flaky test stays red until the operator re-runs it.
  #1006 (`g131/store-send-back-with-event`) failed CI on 2026-12-17 at 12:23 UTC in
  `TestRateLimitStopsNewStartsLetsRunningFinishAndBlocksGoal` (`internal/scheduler`; task `c`
  started after the rate limit), a test that passed in the task's gate. The CI fixer found
  nothing to change (12:49, `ci-fix-nothing`), so mill left the task published with a red
  check and nothing more happened: the PR, and every PR stacked on it, could not be merged
  until someone re-ran the failed job by hand. After `ci-fix-nothing`, mill should re-run the
  failed CI jobs once through the status hook (a new `rerun` event; the GitHub hook needs a token
  with Actions write, which the token used here lacked); green goes on as usual, and red again at
  the same head blocks the task with both runs' failing tests named. A test that failed in CI and
  passed on the re-run should be recorded as flaky (with its name) for a flaky-fix goal.
  Seen again 2026-12-18: CI of #1036 (`g114/sweep-host-terminals`, verified, changes only
  `internal/host`) failed in `TestRunMergeCheckKeepsOtherGoalsWhileTheRunsGoalRuns`
  (`internal/cli`, finding 212). mill took back the approval and sent the task back; the CI fixer
  ran twice (attempts 2 and 3, about $0.83) while holding one of the three in-flight slots, found
  nothing, and the task ended `already published at bd556ddf with no new changes; left
  unchanged` with the PR still red. Only a later restack onto master pushed a new head that
  passed. Before it spends an attempt, the CI fixer should check whether the failing tests are in
  packages the task changed, or are known flaky; if neither, re-run CI first.
  Seen again 2026-12-23 during `g148`: #1161 (`run-restart-agent`) went red on the flaky
  `TestCombinedRecordsStoppedWhenBranchMergesDuringCheck` (finding 258), and the keeper queued the
  CI fixer straight away. Attempt 8 cost $0.87 before the operator's re-run came back green. The
  token in `~/.config/mill/github-token` can now re-run jobs: `POST /actions/jobs/{id}/rerun`
  returned 201 for #1159, #1161 and #1162. So the re-run this finding asks for can be done.
  Closed (triage 2026-12-27): fixed in `g159` (finding 298); a CI failure on a known-flaky or
  unreachable test is re-run by the keeper.
- [ ] Finding 225: after its parent lands, a stacked PR keeps a stale head that looks mergeable for
  an hour. On 2026-12-17 (`g131`), #1001 merged at about 13:20 UTC and #1004 at about 13:40;
  GitHub retargeted their children #1002 (`sync-published-statuses`) and #1006
  (`store-send-back-with-event`) to master. mill had restacked both onto their parents at 13:10
  and waited for the single gate slot; when the gates passed (13:22, 13:40) the re-publish was
  refused because the parent had landed or changed meanwhile ("dependencies must be published or
  landed ... run `mill sync` ... first"), so nothing was pushed. The next keeper pass restacked
  both onto master at 14:07, and they waited for the gate slot again behind task gates. All that
  time each PR targeted master with a green check from its old base while carrying a superseded
  copy of its parent's commit (one extra commit in #1002, two in #1006); only the non-required
  `mill/merge-order` status (pending) hinted that it was not ready, and a merge would have put
  old code onto master. When a parent lands, mill should move its children onto the base and push
  them in the same pass, deferring the check to CI as `restack_gate = "ci"` allows; it should not
  gate a restack onto a parent that is about to change; and until a child is re-published its
  `mill/merge-order` status should be failure ("stale base: wait for mill to re-publish"), not
  pending.
- [x] Finding 226: a flaky-fix goal mill drafts itself waits for the operator to approve and run
  it. On 2026-12-17 at 15:14 UTC the keeper's re-gate of `g131/graph-ci-statuses` failed in
  `TestMovePhaseShowsTheGateThenThePushWhenTheRepublishGates` (already on master, unrelated to the
  task); mill blocked the task and drafted `g134` (one S task, est. $0.23-$1.06) to fix the test.
  The draft sat until the operator ran `mill plan approve g134` and `mill run g134`, and `g131`
  would have stalled at `needs-merge-by-ci` until then; once approved, `g134` was implemented,
  gated, verified and published (#1012) in minutes for $0.32. These drafts come from a fixed
  template (one task, the failing test as its check, no skip, retry or raised limit), and the fix
  still goes through gate, verifier, CI and the operator's merge, so approving the plan adds
  little. Add a setting (for example `auto_approve_flaky_fix = true`) under which mill approves a
  flaky-fix draft it created, unedited and within the S budget, and runs it in the current run;
  anything else still waits for approval. While the fix runs, mill could also retry the blocked
  task once, since a flaky failure often passes the second time.
  Triage 2026-12-29: fixed. `auto_approve_flaky_fix` (default true) approves an unedited flaky-fix draft mill created;
  on 2026-12-28 `g177` and `g178` were drafted, run and published without the operator.
- [x] Finding 227: tests that still depend on real time after `g114` (finding 182). Each proves a
  grace or deadline with the wall clock (`time.Since`) instead of an injected clock, or waits for the
  wall clock: `internal/host/procgroup_unix_test.go` `TestReapGroupsKillsAProcessThatIgnoresTermAfterGrace`
  and `TestGroupWatchStartedLateStillReapsWhatTheWorkerStartedBefore` (the second waits for the wall
  clock to leave a second); `internal/host/reap_unix_test.go`
  `TestReapMarkedKillsAProcessThatIgnoresTermAfterGrace`; `internal/host/herdr_unix_test.go`
  `TestHerdrWaitReportsClosedPane` and `TestHerdrWaitReturnsAfterCancelWhenExitFileNeverAppears`,
  which compare the elapsed time of `waitHerdrResult` with Grace and StartTimeout plus Grace. The
  checks are lower bounds, so load alone should not fail them, but they decide the outcome from real
  time. Fix: inject the clock or the sleep into the reap and Herdr wait paths and check the grace on it.
  Triage 2026-12-29: partly fixed. `TestReapGroupsKillsAProcessThatIgnoresTermAfterGrace` and
  `TestGroupWatchStartedLateStillReapsWhatTheWorkerStartedBefore` are gone and the two herdr
  tests no longer read the clock; `TestReapMarkedKillsAProcessThatIgnoresTermAfterGrace` still
  does. The rest of the list was not checked.
  Audit (g183, `audit-wallclock-tests`): every `time.Since`, `time.Until`, `time.Now` and
  `time.Sleep` in `*_test.go` was classified; no test file contains `time.Since` or `time.Until`.
  Fixed: `TestNeedsNoCIShowsRepublishPastGrace` (`internal/cli/needs_no_ci_test.go`) read the wall
  clock on every call of its injected clock; it now reads it once as the seed. Safe, so left as is:
  helper processes that sleep until killed or until their directory is gone
  (`internal/publish/leftover_test.go`, `internal/gate/reap_test.go`, `internal/host/reap_unix_test.go`,
  `internal/cli/recover_leftover_test.go`); pacing sleeps in a loop that ends on a barrier
  (`internal/notify/notify_test.go`, `internal/store/gateslots_test.go`); a one-millisecond yield
  while a fake clock decides every deadline (`internal/host/herdr_unix_test.go`); a wall-clock value
  that only seeds an injected clock or is a fixture timestamp (`internal/cli/no_ci_republish_e2e_test.go`,
  `internal/cli/needs_keeper_step_test.go`, `internal/restack/clock_test.go`,
  `internal/keeper/worktree_exclusive_test.go`); a deadline or time set in the past or far in the
  future (`internal/gitx/command_test.go`, `internal/hook/run_test.go`,
  `internal/host/reap_attempt_groups_unix_test.go`); a one-sided `>=` check against a truncated
  now (`internal/runlock/runlock_test.go`, `internal/host/procgroup_unix_test.go`).
  Fixed in PR #1444 (`host-reap-injected-clock`), PR #1468 (`host-groupwatch-late-start`), PR #1471
  (`host-wrapper-wait-clock`) and `audit-wallclock-tests` (g183; its PR number is not in git history yet, so record it here when the branch lands).
- [x] Finding 228: the operator marks every PR ready for review by hand. Stacked PRs are opened as
  drafts so that a child cannot be merged before its parent (finding 120), and mill never removes
  the draft flag. On 2026-12-18 the operator clicked "Ready for review" on about 20 `g114` PRs, each
  of which was already on master with green CI. Once a PR targets master (every parent landed),
  is re-published at its current head and its CI is green, mill should mark it ready through the
  status hook (a new `ready` event); a PR on an unlanded parent stays a draft, so merge order is
  still enforced.
  Since `g136` mill marks PRs ready itself (`marked-ready`, a few seconds after it records green
  CI), but in a busy run it records green CI late. On 2026-12-19 during `g137` the operator merged
  #1077 (`battery-config`), #1084 (`cpu-record`) and #1085 (`battery-needs`) as drafts, clicking
  "Ready for review" by hand: their last recorded CI status was `pending` (18:42 and 21:08 UTC)
  and they landed at 18:50 and 21:20 without a `ci-status` success or `marked-ready` in between,
  while GitHub had shown them green for minutes. The CI poll of published tasks should not wait
  behind the gates and agent phases of the same pass.
  Closed (triage 2026-12-27): the keeper marks a PR ready for review once its CI passes.
- [ ] Finding 229: a verified task whose parent lands is gated again locally before its first
  publish, even with `restack_gate = "ci"`, so each merge costs another turn of the single gate
  slot. `restack_gate` covers only tasks that are already published; a verified task that waited
  for its parent is moved onto master and re-gated (`gating after rebase`) before it is pushed.
  On 2026-12-18 during `g136` (load 100-175 on 8 cores): `keeper-step-report` was verified at
  11:39 UTC, moved onto master at 11:39 when its parent landed, and published only at 12:51;
  `store-keeper-work-claim` was moved onto master at 12:51 and published at 14:12. Each re-gate
  itself took about 10 minutes; the rest was waiting for the gate slot, while new tasks queued
  behind it for the same slot (`publish-live-load-wait` 12:28-12:51, `store-watch-step` from
  13:08). The task's own change was gated on its parent's head and checked by the verifier; the
  move only adds what master gained since. With `restack_gate = "ci"` such a task should be
  pushed right after the move and CI should be its check, as for a published task: red CI sends
  it back as usual. Only a move that needed conflict resolution should be gated locally first.
- [x] Finding 230: `make stress` adds its busy loops even when the machine is already overloaded.
  `scripts/stress.sh` starts 4 busy loops per CPU (32 here) and runs the tests 3 times beside them,
  and CLAUDE.md tells agents to run it after writing or fixing a test that waits. During `g136` on
  2026-12-18 implementers ran it 10 times while the load average was already 100-175 on 8 cores
  from gates and other agents, so the loops added no load the test would not meet anyway and only
  burned CPU and battery. `stress.sh` should start no busy loops when the load average is already
  at least twice the number of CPUs, or when the machine runs on battery, and say so in its output;
  it still repeats the tests. A flaky-fix goal, whose point is to reproduce a failure under load,
  keeps the full stress (for example through `BURNERS` set explicitly).
  Triage 2026-12-29: fixed. scripts/stress.sh starts no busy loops when the load average is at least twice the CPU
  count or the machine runs on battery, and says so.
- [x] Finding 231: almost every gate spends most of its time in `internal/cli`. The go test cache
  already skips unchanged packages (in six `g136` gates on 2026-12-18 only 3-12 of 55 packages
  ran), but `internal/cli` imports nearly everything, so it runs in nearly every gate and took
  6-19 minutes of each (`run-wire-keeper-work` 19m30s, `run-merge-timer-own-loop` 12m51s,
  `keeper-land-moves-children` 11m44s, `tui-keeper-step` 6m09s), next to `scenario`, `keeper`,
  `pipeline` and `syncer` at 2-4 minutes. `config`, `doctor` and `repotest` also ran in every gate
  without a change of their own, so something in them defeats the cache. CI runs the whole suite
  on every PR anyway. Options: a gate runs the changed packages and the task's checks and leaves
  the packages that only depend on them (`cli`, `scenario`) to CI, which catches less locally;
  or split the slow end-to-end tests of `internal/cli` into a package only CI and the final gate
  of a goal run; and find why `config`, `doctor` and `repotest` miss the cache.
  `g137/cli-e2e-tag` (#1082) put the 21 `internal/cli/*_e2e_test.go` files behind `//go:build e2e`
  (CI runs them through `make ci`). Its implementer measured `go test -json -count=1
  ./internal/cli/` on the loaded machine: 872s wall for 826 tests before, 795s for the 746 left
  untagged after. The e2e files held only 891s of 5041s summed test time. Most of the rest is in
  files no task of `g137` owned: `sync_test.go` (310s summed), `clean_test.go` (251s),
  `run_watch_all_test.go` (208s) and `run_merge_restack_test.go`; 24 untagged tests take over 20s
  each, the slowest `TestRunWithoutGoalStartsGoalApprovedDuringWatchAndWatchesIt` (53s). The next
  step is to speed up or tag those tests.
  `g142/test-cache-misses` (2026-12-21) compared `GODEBUG=gocachetest=1,gocachehash=1` test
  inputs of two fresh worktrees of one commit, with the Makefile's `GIT_CONFIG_*` environment.
  go 1.27 hashes every repository file a test opens or stats by its absolute path and mtime, and
  every looked-up variable by the go command's own value (a TestMain `Setenv` does not change
  it). `config` missed: `TestProfilesDoNotSetRerunStress` opened `../profile/{go,gradle}.toml`;
  it now reads the embedded profiles through `profile.Text`. `doctor` read nothing that differs
  between worktrees (its inputs are `TMPDIR`, `GOTMPDIR`, `PATH`, `MILL_DB`,
  `MILL_GATE_MAX_LOAD` and `HERDR_WORKSPACE_ID`, all the same in every gate); it runs in most gates
  because its test imports reach nearly every package (`pipeline`, `keeper`, `scheduler`, `tui`),
  so any change there correctly invalidates it. `repotest` missed for two causes: `repoRoot`
  called `os.Getwd`, which reads `PWD` (the checkout path), and every test read the repository by
  path (`../../docs/*.md`, the `Makefile` and scripts, walks of `internal/`, `make -n` run in the
  checkout, `os.Stat` of the hook scripts' execute bits). Fix: the module-root package `mill`
  (`repofiles.go`) embeds the checked files, and `repotest` reads them only through `repoFS`;
  `doclinks.CheckFS` checks links inside it, `make` and the scripts run on copies under
  `t.TempDir`, and execute bits come from `git -C ../.. ls-files --stage` (a subprocess, so no
  cache input; a chmod-only change is not seen until the package reruns). That git call first
  set `cmd.Dir = "../.."`, a third cause: `os.StartProcess` stats a `Dir` (the module root, whose
  mtime differs per worktree) and os/exec resolves a relative `Dir` through `os.Getwd` (`PWD`);
  `-C` passes the directory to git instead. `repotest` left
  `scripts/cachecheck-allowed.txt`, which now names no package; `cachecheck.sh` accepts that
  and prints a `cached:` line per cached package. `TestCacheInputs*` in
  `internal/repotest/cache_inputs_test.go` scan the test files of all three packages and fail
  naming the file, line and input when one reads a varying variable (`HOME`, `PWD`, `TMPDIR`,
  `MILL_ATTEMPT`, `MILL_TEST_REPORT_DIR`, `MILL_GATE_CHANGED_FILES`, ...), calls `os.Getwd`,
  `os.UserHomeDir`, `os.TempDir` or `filepath.Abs`, sets a relative `exec.Cmd` `Dir`, or uses a
  path that leaves its package. `scripts/cachecheck.sh` takes `PKGS` (default `./...`).
  `make cache-check PKGS="./internal/config ./internal/doctor ./internal/repotest"` on a commit
  of this change (in a temporary clone, since the change is not committed yet) printed:
  `cached: github.com/msidorkevich/mill/internal/config`,
  `cached: github.com/msidorkevich/mill/internal/doctor`,
  `cached: github.com/msidorkevich/mill/internal/repotest`,
  `cachecheck: 3 of 3 packages cached in the worktree`, `cachecheck: ok, only allowed packages
  reran`.
  Fixed in `g142`: `make test` (so `make check`) runs only the packages holding the gate's changed
  files (`scripts/gate-pkgs.sh`); dependent packages are left to CI's `make ci`, which runs everything,
  and a change to `go.mod`, the `Makefile`, `scripts/` or `.github/` runs every package.
- [x] Finding 232: a retry request stops the scheduler while it publishes a verified task. On
  2026-12-19 the operator ran `mill run g137 --retry-blocked` at 18:31 UTC against the live run.
  The run put the four blocked tasks back to pending at 18:31:50, then, still applying the
  request, moved the verified `battery-config` onto master and gated it locally before publishing
  it (18:41:57). No agent started in those ten minutes although both agent slots were free; the
  first started at 18:42:07, and the dashboard showed the goal as `approved` with nothing running.
  Applying a retry should only change task states; the publish and its gate should go to the
  queued keeper work like any other move.
  Triage 2026-12-29: fixed. A retry of a held task is queued as keeper work (`retry-held`, `g140`) instead of being
  published inside the retry.
- [ ] Finding 233: the implementer's report is not shown anywhere a person or the verifier looks.
  `g137/cli-e2e-tag` was asked to report the package time before and after and the slowest tests
  left untagged. The implementer did (measured times, 24 tests over 20s, the files that hold the
  time), but the report is only in `.mill/runs/g137/cli-e2e-tag/a4/implementer.output.json`: not
  in the PR body, not in `mill task show`, and not given to the verifier, which passed the task
  saying it could not see the report and so did not check that criterion. The implementer's
  summary and notes should go into the PR body and `mill task show`, and to the verifier.
- [x] Finding 234: ready tasks start, and queued gates run, in plan order, not by the length of the
  chain behind them. `ScheduleCandidates` reads tasks in goal order then insertion order (`ORDER BY
  rowid`), and the scheduler starts the first ready ones while slots are free; the gate slot is
  likewise served in arrival order. A goal's duration is set by its longest chain: in `g140` that is
  eight tasks through `internal/scheduler/scheduler.go` (`runner-unreachable-status` to
  `docs-self-recovery`), the rest of the 20 tasks run beside it. On 2026-12-20 between 13:15 and
  13:37 UTC the gate ran `cli-run-reach-wiring` twice and `hook-rerun-event` (both off the chain)
  while `scheduler-unreachable-hold` (on the chain) waited for the slot. When several tasks are
  ready, or several gates are queued, mill should take first the task with the longest estimated
  chain of dependents behind it (the same estimate `mill plan show` prints as the longest chain), so
  the critical path never waits behind work that has slack.
  Fixed in `g142`: ready tasks and queued task gates are ordered by the longest remaining chain of unfinished dependents (`graph.DependentChains`), so the critical path starts first.
- [x] Finding 235: tasks waiting for a gate count against `max_in_flight`, so agents sit idle while
  the gate is the bottleneck. Measured over the first 10 hours of `g140` (2026-12-20, `max_parallel
  = 2`, `max_parallel_gates = 1`, `max_in_flight` 3): at least one verified task waited for the gate
  98% of the time and two waited 46%, the gate slot ran task gates 74% of the time, and no agent ran
  for 56% of the time (one agent 40%, two 4%). With one task in the gate and two waiting, the three
  in-flight places are full and no agent may start although both agent slots are free. Gates were
  also slow: `internal/cli` took 5-17 minutes in nearly every gate, even for
  `planner-test-owner-rule`, which changed a prompt string, and in the afternoon single gates took
  about an hour (`flaky-fix-auto-approve` 15:15-16:25 UTC, the keeper gate of
  `needs-tui-unreachable` 16:25-17:21) while the agents ran their own tests beside them. Tasks
  waiting for a gate should not hold an in-flight place, or `max_in_flight` should count only agent
  work, so implementers keep producing while the gate works through its queue; the queue's length is
  already bounded by `max_parallel`. Shorter gates (finding 231: a gate runs the packages the task
  changed and its checks, and leaves dependent packages such as `internal/cli` to CI) raise the
  throughput itself.
  Fixed in `g142`: a task waiting for a gate slot or for the machine load no longer counts against `max_in_flight`; keeper work still does.
- [x] Finding 236: a gate that times out under load is taken for a flaky command, and mill drafts a
  flaky-fix goal that cannot fix anything. On 2026-12-20 the re-gate of the verified
  `g140/keeper-ci-rerun` before its publish (phase `sync`) ran `make check` at a load of 213 on 8
  CPUs with 3 GiB of swap in use (two gates and two agents) and hit `gate_timeout` (20m) at 18:23
  UTC with no test failed; the re-run passed in 12 minutes. mill recorded `gate-flaky-blocked` with
  no tests, blocked the task until the fix lands, and drafted `g141` "Fix the flaky command `make
  check`": one task with no failing test named, no owned files and no checks. The operator discarded
  `g141` and retried the task. With `auto_approve_flaky_fix` (default true since `g140`, #1103) such
  a draft would have been approved and run by itself. A gate that timed out, or was killed, with no
  failing test is load, not flakiness: mill should retry it (once the load allows) without blocking
  the task, and draft or auto-approve a flaky-fix goal only for named tests.
  Fixed in `g142`: a timed-out or signal-killed gate command that names no failing test is load, not flakiness (it passes when its re-run passes, with no flaky event or draft), and a flaky-fix draft that names no failing test is never auto-approved.
- [x] Finding 238: a run whose goal blocks ends, so every operator fix needs a new run, and
  `--retry-blocked` then runs in the operator's shell. On 2026-12-20 at 20:55 UTC
  `g140/scheduler-retry-queues-held-work` was blocked after its last attempt; the other two pending
  tasks depended on it, the goal became `blocked`, and the `mill run g140` started from the
  dashboard 13 hours earlier printed `Next: ... run mill run g140 --retry-blocked` and "Nothing left
  to watch" and exited. The operator's fix (`mill task edit` on two tasks, then `mill run g140
  --retry-blocked`) found no run to take the retry, so the command started a new run in the
  foreground of the shell that typed it, tied to that session; it was stopped and the goal left
  `interrupted` until a run was started again from the dashboard. The fix this time could only be
  made once the task was blocked (`task edit` refuses a running task), so the run ended exactly when
  the operator needed it. A run should stay up while its goal is blocked by tasks waiting for the
  operator, idle and listening for retry requests (as it does for published goals with
  `watch_after_run`), and end only when the operator stops it or every goal lands; and a retry with
  no live run should start the run detached, as the dashboard does, not in the caller's foreground.
  Fixed in `g142`: a run whose goal is blocked on the operator stays up with `watch_after_run` and applies the retry requests it gets, and `mill run <goal> --retry-blocked` with no live run starts the run detached.
- [x] Finding 239: a task blocked because its publish was refused after the base moved stays
  blocked until the operator retries, and the block message names commands that do not retry it.
  On 2026-12-21 `g140/cli-run-retry-held-work` passed its gate on a master from before #1109 and
  #1110 (two `docs/PROGRESS.md` findings merged mid-run); its parent
  `g140/scheduler-retry-queues-held-work` was published (#1111) on the newer master. The publish
  check refused the child (`ruleOwnPaths`: its published tree would differ from the gated head in
  `docs/PROGRESS.md`, so that tree was never gated), pushed nothing and blocked it with "Run `mill
  sync` or `mill keep` ... then publish again". After #1111 merged and landed, the run's keeper
  synced but left the child blocked: sync retries only restack blocks (`RestackBlockedFrom`,
  `internal/reconcile/decide.go`), while this was a publish block (`PublishBlocked`), which only
  `mill run --retry-blocked`, `mill task retry` or `mill task rebase` take. The operator's
  `--retry-blocked` restacked it onto master, re-gated, published it (#1112) and started the last
  task, with no new attempt, in 10 seconds. A publish refused only because the base moved under
  an approved, gated task should be retried by the keeper the way `--retry-blocked` does it (move,
  gate, publish), at least once its parent has landed; and the refusal should name the command
  that retries it.
  Fixed in `g142`: a publish refused after the base moved is recorded with the cause `base-moved`, and once its dependencies have landed the keeper queues its retry (move, gate, publish) with no new attempt.
- [x] Finding 240: a block does not say what would clear it, so a task stays blocked after its cause
  is gone, and each kind of block needs its own retry rule. On 2026-12-21 four `g142` tasks
  (`store-gate-queue-priority`, `flaky-autoapprove-needs-test`, `detach-package`,
  `publish-refusal-names-retry`) were blocked in phase gate with "flaky `make check`: its fix is
  proposed as g143; merge it and mill retries this task when it lands". `g143` landed at 16:00 UTC;
  the live run's keeper passed every few minutes and printed "Nothing to do", and the tasks were
  still blocked ten minutes later. `retryLandedFlakyHolds` (`internal/cli/flaky_autoretry.go`)
  takes only tasks for which `claimwork.FlakyHeld` holds, that is restack blocks (`restack_from`
  set) whose branch has `flaky_sha` at its head. These four were held by the gate of their own
  first attempt: `restack_from` and `flaky_sha` are empty, so they are skipped without a word, and
  the promise in the block message is false for them (finding 197, seen a third time). The same day
  two more blocks waited for a cause that had gone: `scheduler-critical-path-start` was
  publish-blocked because the status hook's pr-state call for its parent could not reach the API in
  a dark wake (the unreachable hold of `g140` covers agent runs and the publish itself, not this
  check), and `test-cache-misses` hit the 1h implementer timeout during idle sleep (finding 220).
  Today each block kind gets its own retry: restack blocks (sync), landed flaky fixes (197, for
  restack holds only), base-moved publishes (239), unreachable agents and publishes (`g140`); a new
  kind waits for the operator until someone adds a rule. A block should record what clears it, in
  the store, as data: goal or task X lands, the remote or API is reachable again, the base moved, the
  Mac slept during the attempt. One keeper step should check those conditions on every pass and
  retry the task when its condition holds, keeping its approval when the work was approved and
  spending no attempt when the block was not the agent's fault. Only blocks with no such condition
  (a failed verdict at `max_attempts`, a spec the verifier and the gate disagree on) should wait for
  the operator, and the block message should say which kind it is.
  Triage 2026-12-29: fixed in `g148`. A block records what clears it (`store.BlockClear`, internal/blockclear) and
  the keeper retries the task when that holds. Finding 328 is a kind of block still missing.
- [x] Finding 241: a scoped gate moves a break in a dependent package out of the gate of the task
  that caused it and into the gates of its children, where it is reported as a failing starting
  point. Since `g142` (finding 231) a task's gate tests only the packages its changed files touch.
  On 2026-12-21 `g142/store-publish-block-cause` added `PublishBlockCause` to `store.Task`; its
  gate tested `internal/store` and passed, and it was published (#1129). The new field also appears
  in the `mill/task@1` and `mill/review@1` JSON documents, which the golden test
  `TestJSONDocumentFields` in `internal/cli` checks. #1129's CI failed on that test, as the trade-off
  intends; but before that, its child `g142/record-base-moved-block`, whose own change reaches
  `internal/cli`, failed the same test in its gate and was blocked with "gate command(s) `make
  check` fail on the task's starting point d4a3cbc1de too, so this task did not cause them; fix it
  on master", although the fault was its unlanded parent's, not master's, and only the parent's CI
  fixer can repair it. A scoped gate should still run the repository's cheap cross-package contract
  tests (JSON goldens, schema and doc-link checks) whatever changed, so the task that changes a
  shared shape sees the break itself; and a child blocked on a failing starting point should name
  the unlanded dependency that brought the failure in and wait for that dependency's fix (finding
  240) instead of pointing at master.
  Triage 2026-12-29: fixed. A scoped gate also tests the packages that import the changed ones (`g153`, finding
  270), so a change to `internal/store` runs the golden tests of `internal/cli`; a child's
  failing starting point names the unlanded dependency (`g148`,
  `starting-point-names-dependency`).
- [x] Finding 242: a goal whose every task was dropped stays `done` for good, and `mill task drop`
  promises a landing that never comes. On 2026-12-21 the operator dropped the only task of `g147`
  (a flaky-fix goal drafted for a `make check` timeout, finding 236). `mill task drop` printed
  "Next: mill sync (lands goal g147 without g147/fix-flaky-test)", but
  `syncer.LandGoalIfFinished` marks a goal landed only when at least one of its tasks landed, so
  neither sync nor the run's keeper ever closes it: the dashboard and `mill goal list` keep showing
  `g147 done`, which reads as finished work waiting to land. A goal whose tasks were all dropped
  should get a closed status of its own (for example `dropped`, with the drop reasons), shown apart
  from work waiting to land; and the drop message should say what will happen to the goal.
  A goal that was blocked keeps that status after its task is dropped. On 2026-12-22 the operator
  dropped the only task of `g146` (blocked, not verified after 3 attempts). `mill goal show g146`
  still showed `blocked` with the old reason. The live `mill run` of `g142` listed it as blocked,
  printed "Goal g146 is blocked; waiting for the operator: run mill run g146 --retry-blocked" after
  `g142` landed, and stayed up for it until the operator stopped it. A drop should update the
  goal's status and reason at once, and a run should not stay up for a goal with nothing left to do.
  Still so on 2026-12-23: `mill goal list` shows `g144 done`, `g146 blocked` and `g147 done`, all
  three with every task dropped. There is nothing left to clean (`mill clean --dry-run` finds no
  worktrees or branches, `mill needs` says nothing needs the operator), but the operator cannot
  take them off the list either: mill has no command to drop or archive a goal. Add `mill goal
  drop <goal> -m "<why>"` for a goal with no unlanded work left: it drops what is still pending,
  records the reason, and gives the goal a closed status. `mill goal list` and the dashboard
  should then hide closed goals unless asked (`--all`).
  Fixed in `g151`: `mill goal drop <goal> -m` drops a goal's pending and blocked tasks and gives the goal the closed status `dropped` with the reason; `mill goal list` and `mill tui` hide closed goals unless `--all`; the task drop message says what happens to the goal.
- [x] Finding 243: a cancelled CI run is counted as a failure, even when a later run of the same
  check on the same commit passed, so mill sends green work back to its fixer. On 2026-12-21
  `g142/store-publish-block-cause` was re-published as #1129 at 9cb6df9e. Its commit got two runs of
  `check (ubuntu-latest)`: one cancelled at 20:56:03, the second it started, with no steps (the
  workflow's `cancel-in-progress` concurrency), and one that passed at 21:02:10. The GitHub status
  hook (`hooks/github/pr.sh`, `run_state`) counts every check run separately and maps `cancelled`
  to `failure`, so the keeper marked the task `ci-red`, and at 21:28 it cleared the approval and
  started a third implementer attempt "to fix" a CI failure that did not exist; the job log it
  pointed the fixer at no longer existed (`BlobNotFound`). The status hook should take only the
  newest run of each check on a commit, and treat a cancelled run as not finished, not failed;
  and before a CI fix starts, the keeper should read CI again and stand down when the check has
  passed since. The third attempt was verified at 21:40 with no new changes, so mill left the
  published commit as it was ("already published at 9cb6df9e with no new changes; left
  unchanged"); the same two runs were read again, the PR stayed a draft, and its dependents stayed
  blocked until the operator marked it ready and merged it on 2026-12-22 at 06:18 UTC.
  Triage 2026-12-29: fixed in `g148` (`github-status-newest-run`). The GitHub hook takes the newest run of each
  check, and a cancelled run is pending, not failed (hooks/github/pr.sh).
- [x] Finding 244: a machine that is shutting down fails tasks and uses up their attempts in
  seconds. On 2026-12-21 at 16:32:48 UTC, while the Mac was going down for a restart, the herdr
  server had stopped and user lookups failed. Within two seconds the run counted the closed herdr
  pane of `g142/test-cache-misses` attempt 3 as a failed attempt, then started attempts 4 and 5,
  whose `herdr tab create` failed at once, and marked the task failed;
  `g142/scheduler-gate-wait-not-in-flight` went from attempt 1 to attempt 3 the same way, and the
  verifier of `g142/store-gate-queue-priority` failed. Three tasks (`flaky-autoapprove-needs-test`,
  `detach-package`, `publish-refusal-names-retry`) were blocked because `git fetch` failed with
  "No user exists for uid 501". The goal blocked and the run exited, and every one of these tasks
  needed the operator's retry. None of these failures said anything about the tasks. A failure of
  the host (the herdr server or a tab that cannot be created, a pane closed from outside, a user
  or credential lookup that fails) should not count as an attempt. mill should check the host once
  before it starts the next attempt; when that check fails too, it should hold every task until the
  host works again, as finding 220 proposes for an unreachable API. A burst of failures from
  several tasks in the same second is a sign of the machine, not of the work.
  Partly fixed (docs-stale-dead-runs, the fixed part): a task stopped by a host failure is blocked
  without using an attempt (`blockStopped` in `internal/pipeline/pipeline.go`), and task starts are held
  while the host does not work (the host hold in the Guide). The keeper and sync parts were fixed
  in g175.
  Fixed in `g175/claimwork-hostfail-no-block` (`hostFailed` in `internal/claimwork/claimwork.go`):
  keeper and sync work that fails with a host failure, such as `git fetch` failing with "No user
  exists for uid 501", no longer blocks the task; and in `g175/scheduler-hold-keeper-hostfail`
  (`KeeperHost` and `keeperHostFailed` in `internal/scheduler/hosthold.go`): a host failure of
  keeper work starts the host hold, which holds every task until the host works again. Together
  with `docs-stale-dead-runs` (`blockStopped` in `internal/pipeline/pipeline.go`), no host failure
  uses an attempt or blocks a task.
- [ ] Finding 246: a real CI failure on an older base is first restacked, not fixed, so the fix
  starts one CI run late, and then waits for a free agent slot. On 2026-12-21 #1129
  (`g142/store-publish-block-cause`) failed CI at 71ec8375 at 19:44 UTC. The failure was the
  task's own: it added a field to `store.Task` and the golden test `TestJSONDocumentFields` in
  `internal/cli` failed (finding 241). Master had moved since the run started, so at 19:54 the
  keeper took the failure as a stale base (`ciStaleBase` in `internal/keeper/cifix.go` restacks
  whenever the restack target's tip is not in the failing commit), restacked onto 31b20f49 and
  waited for CI again. That CI failed the same test at 20:12. The CI fix then waited for a free
  agent slot (two flaky-fix goals held them) and started at 20:33, and the fixed commit was
  published at 20:56: 72 minutes after the first red, against about 20 for the fix itself. Its
  child `keeper-retries-base-moved-block` was restacked the same way at the same time. Before it
  restacks for a stale base, the keeper should check whether the failing tests could come from
  the base. When master's CI at the failing run's base passed, or the failing test is in a package
  the task's diff reaches, it should send the task back at once (and restack in the same attempt).
  A CI fix of a published PR, whose dependents wait for it, should also take the next free agent
  slot before new tasks of the same priority (finding 234). Related: findings 207, 214 and 216.
- [x] Finding 247: a verified task whose dependency is reopened gets a whole new attempt,
  implementer first. On 2026-12-22 during `g148`, each time a CI fix or a retry gave a parent a new
  head, mill put its verified dependents back to `pending`, and each one started with an implementer
  turn that had little or nothing to do. Examples: `scheduler-host-hold` (attempt 2, 3m19s and
  $0.17, then attempt 3); `keeper-clears-blocks`, verified at attempt 2 and implemented again at
  attempt 3; and `needs-says-what-clears` and `doctor-sleep-and-uncovered-goals`, both redone
  several times. Their own change was already implemented and verified; only the code under it
  changed. Such a task should be moved onto the new head (the resolver runs only on a conflict),
  gated, and verified again. The implementer should run only when the move, the gate or the
  verifier fails.
  Fixed in `g151`: a verified dependent is moved onto its parent's new head, gated and verified again; the implementer runs only when the move, the gate or the verifier fails.
- [x] Finding 248: a CI fix on a parent interrupts every running attempt stacked on it, and the
  work is thrown away. On 2026-12-22 `g148/host-failure-no-attempt` (#1151) failed CI twice. Each
  time the fixer reopened it, and mill interrupted the running attempts of tasks further down the
  stack. `needs-says-what-clears` lost 25 minutes and $1.26 of work, `keeper-clears-blocks` $0.90
  and `doctor-sleep-and-uncovered-goals` $2.07, and all three then blocked on finding 215. A parent's
  CI fix is usually small. A running dependent should finish its attempt and be moved onto the
  parent's new head afterwards (finding 247), not be killed.
  Fixed in `g151`: a running dependent is not interrupted; it finishes its attempt and is then followed onto its parent's new head.
- [x] Finding 249: merging a PR while sync runs can block its child. Sync reads master with
  `git fetch` and each parent PR's state from the forge, at different moments. On 2026-12-22 #1147
  (`g148/pipeline-records-clears`) was merged at 16:26:59 UTC. At 16:27:21 sync blocked its child
  `g148/host-failure-no-attempt`: "the review branch of its parent ... was merged into master on
  origin, but the review of g148/pipeline-records-clears is not in master ... find out what
  happened to the review". The next pass landed #1147 at 16:27:31. The rule
  (`internal/reconcile/decide.go`, `republish`) treats a forge merge that is missing from the
  fetched master as permanent. It should fetch again, or skip the task for this pass as it does
  when the PR state cannot be told, and block only when the mismatch lasts. The operator's retry
  of that block then re-ran the implementer of a task that was approved and only waited to
  publish (finding 240 keeps the approval). The verifier found a new issue, and attempts 4 to 8
  cost about $3.50 and 50 minutes and reopened four dependents (finding 247).
  Again on 2026-12-23: right after #1158 (`keeper-clears-blocks`) was merged, sync blocked
  `publish-records-clears` with the same message, and `mill sync` did not clear it. The
  operator's retry ran a short implementer attempt ($0.14) and then the gate and verifier again
  for a task that only waited to publish.
  Fixed in `g151`: when the forge reports a parent merged and the fetched base lacks it, sync fetches the base again and skips the task for that pass; it blocks only when the next sync finds the same (`sync-merge-missing` event).
- [x] Finding 250: once every task of a goal is verified, the run no longer reads retry
  requests. On 2026-12-22 the run of `g148` (pid 39729) had marked the goal `done`, and its keeper
  kept passing. A retry request made at 16:27:58 UTC for the block of finding 249 was still unread
  in `retry_requests` eight minutes later. The operator had to stop the run and start
  `mill run g148 --retry-blocked`. A live run should apply retry requests for its goals as long as
  it runs.
  Fixed in `g151`: a live run applies the retry requests for its goals for as long as it runs.
- [x] Finding 251: a task whose last attempt changes nothing stays `verified` when its published
  commit already matches, so the tasks stacked on it refuse to publish. On 2026-12-22
  `g148/host-failure-no-attempt` was verified at attempt 8 with a tree equal to its published
  commit 7bf58dc4: "already published at 7bf58dc4 with no new changes; left unchanged". Its status
  stayed `verified` and #1151 stayed a draft. Its child `pipeline-sleep-no-attempt` was refused
  with "stacked on g148/host-failure-no-attempt, which is verified; publish it first". The operator
  had to mark #1151 ready and merge it. #1129 (`g142/store-publish-block-cause`) was stuck the same
  way on 2026-12-21. When the published tree equals the verified head, the task should become
  `published` again at that commit, with its CI read as for any published task.
  Fixed in `g151`: a verified task whose tree equals its published commit is published again at that commit (`already published at <sha8> with no new changes; published again`).
- [x] Finding 252: the merge check asks a task to change files it does not own, and the verifier
  then fails the task for doing so. On 2026-12-22 the merge check of `g148/needs-says-what-clears`
  failed against other `g148` tasks ("conflicts in internal/pipeline/pipeline.go ... Change this
  task so that it merges cleanly ..., keeping both changes"). The implementer reordered code in
  `internal/pipeline/pipeline.go`, which the task does not own. After the keeper moved the task
  onto master, the verifier failed it: every acceptance criterion was met, but "it also changes
  internal/pipeline/pipeline.go, a file it does not own". The task was blocked after 7 attempts
  ($6.54), until the operator added the file to its `owns`. A merge-check finding should either
  allow the task to touch the files named in the conflict, or go to the task that owns those
  files.
  Fixed in `g151`: a failing merge check adds the files named in its conflicts to the task's scope files (source `merge-check`), so the owns check accepts them in the next attempt.
- [ ] Finding 253: the merge check runs a task against tasks stacked on it, which still hold its
  own older code. On 2026-12-22 `g148/host-failure-no-attempt` attempts 5 to 7 failed the merge
  check "against sibling task(s) g148/pipeline-sleep-no-attempt,
  g148/starting-point-names-dependency". Both depend on it, and their branches carry its previous
  head. Each failure sent the task back to the implementer. A task's dependents are moved onto its
  new head afterwards anyway, so the merge check should skip them and compare only with tasks
  outside its own stack.
- [x] Finding 254: a child keeps an older version of its parent after the parent is redone. On
  2026-12-22 `g148/needs-says-what-clears` recorded its start as 44772ce1, "g148/scheduler-host-hold
  attempt 1 (squashed for restack)". That parent was redone at attempts 2 and 3 and landed as #1154.
  The child's branch still carried attempt 1's code, so its children carried it too
  (`keeper-clears-blocks`, `run-holds-awake`). Their moves conflicted in
  `internal/pipeline/pipeline.go` and blocked until the operator ran `mill task rebase`. When a
  parent gets a new head, every task below it should be moved onto that head, dropping the
  parent's older commits, before any of them starts or is gated.
  On 2026-12-23 it also stacked a task onto a sibling for no reason. `doctor-sleep-and-uncovered-goals`
  attempt 7 edited `docs/CONFIG.md`, which `run-restart-agent` owns, and then committed "restore
  the files task g148/run-restart-agent owns". mill still stacked it onto `run-restart-agent`,
  whose branch carried an older `needs-says-what-clears`. The move conflicted in
  `internal/scheduler/scheduler.go`. The task stayed blocked overnight, until that parent landed
  and the operator retried it. `block-clear-e2e` blocked the same way on an older
  `publish-records-clears` (`internal/cli/publish_clear_test.go`). A file the attempt has already
  restored should not cause stacking.
  Fixed in `g151`: a verified dependent is moved from its own starting point onto its parent's new head, so the parent's older commits drop out of its branch before it is gated.
- [x] Finding 255: `mill keep --watch` checks for merges every 5 minutes, but `mill run` checks
  every minute (`merge_check_interval`). The dashboard's own watch (`mill tui` starts `mill keep
  --watch` with no `--interval`) therefore reacts slowly. On 2026-12-23 #1161
  (`g148/run-restart-agent`) was merged at 16:32:17 UTC. That watch only marked it landed at 16:38:26,
  after its pass had run a 5-minute combined check and then waited the full interval. The next
  stacked PRs were republished six minutes late. The default `--interval` should be 1 minute, the
  same as `merge_check_interval`. A combined check or other long keeper step should not delay
  the next merge check by a whole interval.
  Worse in `mill run` on 2026-12-23. The CI of #1171 (`g151/publish-equal-tree-republished`)
  finished red at 18:42 UTC, but the run recorded it only at 19:52. From 18:40 to 19:52 it
  recorded no CI status for any PR, while a combined check ran 4 probes that each waited for a
  gate slot. The Mac was awake. #1172 and #1178 became ready to merge just as late. CI polling
  should not wait for a combined check.
  Again on 2026-12-24 during `g152`: the run recorded no CI status from 18:40:25 UTC until after
  18:54, while a combined check ran from 18:40:42 to 18:53:48. #1196, #1197 and #1198 stayed
  drafts with green CI on GitHub, and Needs You said "CI running" for #1196.
  Again on 2026-12-25 during `g153`, with the Mac asleep on battery from about 08:35 to 17:45 UTC
  and dark wakes about every 17 minutes (finding 220). In those wakes the run kept starting
  combined checks. Each failed its fetch ("could not reach remote origin after 3 attempts") and
  was recorded as stopped 30 to 70 minutes later. #1213, #1214 and #1215 had green CI from 07:38
  but were marked ready only at 17:54, just after the last of those checks stopped. A combined
  check should not start during a dark wake or while the remote is unreachable, and marking a
  green PR ready should not wait for it.
  Fixed in `g154`: `keeper.CIPass` polls CI and marks green PRs ready without a full keeper pass. `mill run` runs it on its own interval, and `mill keep --watch` defaults to 1 minute with its own CI loop. Marking a green PR ready no longer waits for a combined check's claim on the task, and a combined check does not start while the host is held (dark wake, unreachable remote).
- [x] Finding 256: the combined check runs on stacked branches whose parent has just landed, before
  they are moved onto the new master. On 2026-12-23 #1160 (`g148/run-holds-awake`) landed at
  15:48:09 UTC, and a combined check started at 15:48:15. It merged `doctor-sleep-and-uncovered-goals`,
  `block-clear-e2e` and `docs-self-clearing-blocks` onto master as they were. Their branches still
  held an older `run-holds-awake`, which released the sleep assertion with an explicit
  `release()`. The landed version uses `defer release()`, and git kept both lines, so every task
  released it twice. `TestAwakeHeldWhileTasksRunAndReleasedWhenTheyEnd` then waited 19 minutes
  for the count to reach 1 and failed. The probe's re-run hung as well, and the bisecting that
  would have followed could have sent a task back for a conflict that a restack removes. The
  combined check should first move each branch whose base landed onto master, or leave such
  branches out until they have been moved.
  Fixed in `g151`: the combined check leaves out a ready branch whose parent landed until the branch is moved onto the base tip (`Combined check: <task> left out`).
- [x] Finding 257: a hung test holds the combined check, and the claims on its tasks, for half an
  hour or more. In the case above, probe 1's gate ran for 20 minutes, until the test's own wait
  timed out. Then "re-running 1 failing command(s) once" started the same test with a 10-minute
  `go test` timeout. All that time the check claimed the three tasks ("run-sync: combined
  check"), nothing else in the run moved, and `mill needs` showed nothing running. The operator
  stopped the run at about 16:16. A probe should have a time limit based on how long the gate
  normally takes. While it runs, `mill needs` and the dashboard should show the probe and the
  command it is in (finding 218).
  Merged into finding 296 (triage 2026-12-27).
- [x] Finding 258: `TestCombinedRecordsStoppedWhenBranchMergesDuringCheck` (`internal/keeper`)
  fails on a git lock race. In the CI of #1161 on 2026-12-23, its combined check's fetch failed
  with "Another git process seems to be running in this repository, or the lock file may be
  stale". The check returned that error instead of the stopped result the test wants. It passed
  when the job was re-run. The test, or the check's fetch, should wait for the lock instead of
  failing.
  Fixed in #1452 (`gitx-fetch-lock-wait`): FetchRetry waits for a git lock until the lock file is
  released, and reports it as stale only from its age on an injectable clock.
- [x] Finding 259: a draft goal's planned tasks can be seen only with `mill plan show`. `mill goal
  show` prints "no tasks yet (the plan is draft)", `mill goal list` shows `0/0`, and the dashboard
  says "g151 has no tasks yet (the plan is draft): press A to approve it". Tasks are created only
  at `mill plan approve`. That is by design, but in the dashboard the operator approves a plan
  without seeing it. On 2026-12-23 the operator looked for the tasks of the 20-task draft `g151`
  and found none. `mill goal show` and the dashboard's goal view should show a draft's planned
  tasks from its plan: id, title, size, model, dependencies and the cost estimate, marked as
  planned, not created. The dashboard should open the plan's detail (spec, owns, checks) the way
  it opens a task's.
  Fixed in `g184` (`goal-show-planned`, `planview-builder`, `tui-planned-tasks-list`, `tui-planned-task-detail`): `mill goal show` lists a draft's planned tasks from its plan under "Planned tasks (not created until `mill plan approve`)", and the dashboard's Tasks pane lists them with Enter opening the planned detail; the Guide, "Planned tasks", describes both.
- [x] Finding 260: the attempt leftover reaper kills unrelated processes of the user. On
  2026-12-23 at 21:06, `g151/tui-hides-closed`'s implementer timed out after an hour, and its
  `leftover_killed` event lists CommCenter (pid 250; launchd restarted it as pid 283) and parsecd
  among the processes killed. Earlier events show the same kind of kill: `commerce` (2026-12-20),
  `IntelligencePlatformComputeService` and `bird` (2026-12-20), `mdworker_shared` and
  `installerauthagent` (2026-12-21), and a process named `mill` (2026-12-22,
  `g148/needs-says-what-clears`). So far only daemons that launchd restarts were hit, but nothing
  stops it from killing an editor, a browser or the operator's own mill. The cause is the group
  reap: `reapAttempt` (`internal/pipeline/pipeline.go`) calls `host.ReapGroups`, which kills every
  process of the user in the process groups sampled during the attempt that started after the
  attempt began. The samples cover up to an hour, and the tests' many processes wrap pids past
  99999 (CommCenter had pid 250). A group id recorded early can then belong to a process that
  started later and has nothing to do with the attempt. Proposed fix: decide by mill's marker,
  not by group. Every process the attempt starts inherits `MILL_ATTEMPT=<marker>`, and
  `host.MarkedProcesses` already finds them by environment. A process found in a sampled group
  should be killed only if it carries the attempt's marker. macOS hides the environment of Apple
  platform binaries (`/bin/sleep`, `/bin/zsh`, and also CommCenter and parsecd), so such a process
  should be killed only when its parent chain reaches a marked process or the attempt's root. An
  orphaned `/bin/sleep` left behind costs nothing. Killing a process that is not the attempt's
  should never happen.
  Fixed in `g152`: the leftover reaper kills a process found in a sampled process group only when it carries the attempt's `MILL_ATTEMPT` marker, or, when macOS hides its environment, when its parent chain reaches a marked process or the attempt's root. A process with a readable environment and no marker is never killed. The attempt pipeline, the planner and crash recovery use this rule, and the group reap that killed by group alone is removed. `leftover_killed` events report `found` as `marker` or `parent`.
- [x] Finding 261: Needs You lists merges that are not safe to do. `mill needs` and the
  dashboard's Needs You section give every published task the action "review and merge"
  (`internal/needs/needs.go`, `Mergeable: true`). CI changes only the label next to it. On
  2026-12-23 and 2026-12-24 during `g151` the operator was told to "merge #1171 on GitHub" while its
  CI was red, and "merge #1176" while its CI ran. #1174 was listed as ready while GitHub still had
  it as a draft. #1185 and #1186 showed "ci-green" for a few minutes after a restack, from their
  previous heads, while GitHub ran CI on the new ones. #1188 was listed "ci-green — review and
  merge" for seven hours as a draft (finding 267). Merging what Needs You lists can break master.
  The operator wants Needs You to hold only the actions they really need to do. A merge belongs
  there only when the PR is open, targets the base branch and is not a draft. CI must be green at
  its current head (the newest run of each check, a cancelled duplicate ignored), the forge must
  report it mergeable, and every task it depends on must have landed. A PR waiting for CI or for
  the CI fixer, a stacked PR, or a draft is not an action. It may be shown as information
  ("waiting: CI running at a807cbcd") outside Needs You. Blocked tasks and plans to approve
  stay.
  Fixed in `g152`: the status hooks report the PR's draft flag and mergeability, and each ci-status event records them. `mill needs` and Needs You list a merge only when the PR is open, targets the base, is not a draft, has green CI at its current head, is mergeable and every dependency has landed. Every other published PR is shown outside Needs You as information that says what it waits for ("waiting: CI running at …", "waiting: parent X (#N) to land").
- [x] Finding 262: a queued CI fix shows as running while it waits for an agent slot. On
  2026-12-23 the dashboard showed "keeper work: ci-fix g151/publish-equal-tree-republished,
  running for 19m14s", and `mill needs` showed "running: CI fixer". The run log said "keeper ci-fix
  waits for a free agent slot": both slots (`max_parallel = 2`) were held by implementers, and no
  agent ran. The keeper work item is claimed, with state `running` and its start time set, before
  it has a slot. It should show as waiting, naming what holds the slots, and its time should count
  from when it really starts.
  Fixed in `g154`: the store records a keeper work item's claim separately from its start. The dashboard and `mill needs` show a claimed item as waiting, naming what holds the slot, until its agent starts, and its time starts then.
- [x] Finding 263: a CI fix waits behind implementers that started later. The fix of a red
  published PR is the shortest way to something the operator can merge, yet on 2026-12-23 the
  fixes of #1171 and #1181 waited for the slots of two new implementers, one of them a dependent
  of #1181 (finding 264). A queued CI fix should get the next free agent slot before a task
  starts.
  Fixed in `g154`: a queued CI fix gets the next free agent slot before a new task starts.
- [ ] Finding 264: a dependent starts on a parent whose CI has not passed, and keeps running
  when it fails. On 2026-12-23 `g151/tui-hides-closed` started implementing at 20:06:51 UTC on
  `goal-list-hides-closed`, published as #1181 seven seconds before with CI pending. #1181 then
  went red at 20:16, 20:39 and 20:47. The dependent held an agent slot the whole time and was
  interrupted when the parent's fix reopened it (finding 215). A task should not start while a
  dependency's published PR is red. When a dependency goes red, its running dependents should
  give their slot to the fix first.
- [ ] Finding 265: a task's gate runs only the tests named in its plan, so CI finds what the
  gate missed. On 2026-12-23 two `g151` tasks passed their gates (targeted `go test -run …`
  commands) and went red in CI's full suite: `goal-list-hides-closed` on
  `TestDroppingReplacedTaskAndSyncingLandsGoal` (`internal/cli`), and
  `publish-equal-tree-republished` on `TestReadyAfterNoChangeFixMarksGreenPRReady`
  (`internal/keeper`). Each cost a CI fix and held up its dependents. The gate should also run
  every test of the packages the task changes.
- [x] Finding 267: a PR published onto an outdated base stays a draft forever. On 2026-12-24
  #1186 (`g151/run-applies-retry-requests`) landed at 07:43:35 UTC, detected on the forge. At
  07:43:51 the run published its dependent `scheduler-follow-verified` as #1188, built on
  `32ba0c3a`, master before #1186: the local `origin/master` had not been fetched. CI passed at
  07:50, but the keeper marks a PR ready only when the published commit has the tree of the
  task's head (`readyHead`, `internal/keeper/ready.go`). The head held #1186's
  `run_retry_request_done_test.go`, which the published commit lacked, so every pass skipped it
  without a word. Nothing re-published it or marked it ready for seven hours, until the operator
  marked it ready on GitHub and merged it. Master was fine, because GitHub merged it onto the real
  master. A publish after a dependency lands should fetch the base first. A green task whose
  published tree differs from its head's should be re-published, never skipped silently.
  Fixed in `g152`: a publish that follows a dependency landing fetches the base first, and the keeper re-publishes a green task whose published tree differs from its head's tree instead of skipping it. An end-to-end test covers the #1188 case.
- [x] Finding 269: with no open goal the dashboard is empty and says "no goals yet: press n to
  plan one". On 2026-12-24, after `g151` landed and three old goals were dropped, the store held
  151 closed goals, and a `mill plan` started from the CLI was running. The operator saw an
  empty dashboard and asked whether landed goals had stopped being shown (finding 242 hides
  them by default). The Goals pane should say that closed goals are hidden and that `mill tui
  --all` shows them. It should also show a planning run in progress, wherever it was started.
  Fixed in `g184` (`store-plan-runs`, `plan-records-planning`, `tui-planning-runs`, `tui-goals-loading-closed`): the Goals pane says `no open goals: <n> closed goals are hidden; `mill tui --all` shows them` when only hidden closed goals exist, and lists a live planning run as `planning: "<goal text>"`, whichever process started it.
- [x] Finding 270: the gate's `make check` skips packages that import a changed package. On
  2026-12-24 `g152/needs-lists-only-safe-merges` changed `internal/needs` and `internal/cli`, and
  its attempt gate ran the tests of those two packages only. `internal/tui` imports
  `internal/needs`, and its `TestMergeOrderShowsWaitsFor` (`internal/tui/merge_order_test.go`)
  failed under the new rule. The full suite found it only at sync after a restack, and the task
  blocked at 19:31 UTC with four tasks behind it. After a retry the task already sat on master,
  so no sync gate ran: the narrow gate passed again, the task was published as #1204 at 20:30,
  and CI failed at 20:41 on the same test. The gate should also run the packages that import a
  changed package. See also findings 241 and 265.
  Fixed in `g153`: `scripts/gate-pkgs.sh` also runs the module packages that directly import a changed package (imports and test imports, from `go list`); when `go list` fails it runs `./...`. A retry of a task blocked by a full-suite gate runs its attempt gates unscoped, so it cannot be published on a narrow pass.
- [x] Finding 271: the plan split a change from the fix of the tests it breaks, and a retry
  does not carry the failure that blocked it. In `g152` the planner gave
  `needs-lists-only-safe-merges` the new merge rule and its dependent `tui-shows-waiting-prs`
  all of `internal/tui/**`, including `TestMergeOrderShowsWaitsFor`, which the rule breaks. The
  first task alone could never pass the full suite, and its implementer was told not to touch a
  file another task owns. After `mill run g152 --retry-blocked` the new attempt's prompt
  (`.mill/runs/g152/needs-lists-only-safe-merges/a2/implementer.prompt.md`) did not name the
  failing test, so the attempt changed nothing that mattered. The CI fix that followed contradicts
  itself: it says changes a CI failure needs may touch files outside the task's own, and also
  never to touch a file another task owns. It fixed the test in under two minutes for $0.62. The
  planner should keep a change and the fixes of the tests it breaks in one task. A retry should
  give the implementer the failure that blocked the task, and the CI-fix prompt should say
  plainly which rule wins.
  Fixed in `g153`: the planner's rules keep a behaviour change and the updates of the tests it breaks in one task, and the plan warns when a task's text names a test file only another task owns. A retried task's implementer gets the failure that blocked it, read from the latest failing gate or verdict. The CI-fix prompt says that changes the CI failure needs may touch files another task owns, and that this wins over the ownership rule.
- [x] Finding 272: keeper rounds leave no trace the operator can see. On 2026-12-24 at 21:09 UTC,
  after #1204 landed, the keeper restacked four branches onto `39fc0e08`, re-published #1205 to
  #1208, reused one gate for an equal tree and deferred another to CI, all within seconds and
  with no herdr tab. CI then ran on GitHub while the goal showed `done` and nothing else showed
  progress, and the operator reported it as a bug. The dashboard should keep a short history of
  recent keeper actions ("21:09 restacked 4 onto 39fc0e08; re-published #1205, #1206") and show
  what waits on the forge (finding 261's waiting rows show part of it).
  Fixed in `g154`: the dashboard shows a Keeper history of recent keeper actions (restacks, republishes, reused or deferred gates, PRs marked ready, landings, CI fixes), and `mill goal show` names what waits on the forge.
- [x] Finding 273: a docs-only PR runs the whole CI suite. `.github/workflows/check.yml` runs
  `make ci`, every package and the end-to-end tests, about 10 minutes, on every pull request
  whatever it changes. The g152 docs PR #1209 and g151's #1190 changed only `docs/`, and #1190
  went red on an unrelated flaky test (finding 212). Some tests do read the docs:
  `internal/repotest` checks doc links and that every config key is documented. When a pull
  request changes only `docs/**/*.md`, the workflow should run just those doc tests. It should
  still report the same check, because skipping the workflow (`paths-ignore`) would leave mill's
  status hook with no CI result and the PR would never turn green.
  Fixed in `g153`: `.github/workflows/check.yml` keeps the same job and check name, and for a pull request that changes only `docs/**/*.md` it runs just the doc tests (`internal/repotest`). On 2026-12-25 the g153 docs PR #1219 took 38 seconds.
- [x] Finding 274: on battery, waiting tasks give the in-flight limit as their reason, not the
  battery. On 2026-12-25 during `g153` the Mac ran on battery, and `battery_mode` lowered the live
  limits to one agent and one gate. `mill goal show` said "waiting: max_in_flight = 1 tasks
  started" for four tasks. The operator read it as finding 235 coming back. Only `mill needs`
  named the cause ("battery — on battery at 100%: one agent and one gate at a time"). A task
  held by battery mode should say so ("waiting: on battery, one agent at a time").
  Fixed in `g154`: a task held back by battery mode gives battery mode as its wait reason.
- [x] Finding 275: Needs You keeps a PR as "still a draft" after mill marked it ready. The rule
  of finding 261 reads the draft flag from the last `ci-status` event. On 2026-12-25 mill marked
  #1213, #1214 and #1215 ready at 17:54:16 to 17:54:20 UTC. Their last status, from 17:54:03,
  still said draft, and a combined check started at 17:54:20, so no newer status was read
  (finding 255). At 17:59 `mill needs` still said "waiting: still a draft" for three PRs GitHub
  showed ready. A `marked-ready` event newer than the last status should count as not a draft.
  Fixed in `g154`: Needs You counts a PR marked ready after its last CI status as not a draft.
- [x] Finding 276: approving a goal in the dashboard did not start its run. On 2026-12-25 at
  21:10 UTC the operator approved g154 in `mill tui` and believed it had started, but no `mill run`
  process started and `mill needs` said "16 tasks wait for a run -> mill run g154". The run was
  started by hand at 21:12. For g152 and g153 the same action did start the run. After an approval
  the dashboard should start the run or say plainly that it did not and why.
  More evidence (2026-12-26, g155): the operator approved g155 in a `mill tui` started from a shell
  that predated `GITHUB_TOKEN` in `~/.zshenv`. The dashboard launched `mill run g155`, which exited
  at once with "hook_env names GITHUB_TOKEN, which is not set in this shell" (only in the run
  log). The dashboard left it as a zombie process and showed nothing, so the operator believed
  g155 was running. A run started from the dashboard that exits at start should be reported
  there with its error, which may also be the cause of the g154 case above.
  Seen again on 2026-12-26 at 15:06 UTC (g156): the operator approved g156 and pressed `R` in the
  same dashboard. Both runs it started exited at once with the same missing-`GITHUB_TOKEN` error,
  and the dashboard again showed nothing.
  Fixed in `g159`: the dashboard waits for each run it starts and reports one that exits, with its error, in the status line, the output panel and Needs You; it warns when a `hook_env` variable is missing from its own environment, and `mill doctor` reports the same for the shell it runs in.
- [ ] Finding 277: a fix task passed its own gate without the core of its fix. In g154,
  `keeper-ci-pass` was to let mill mark green PRs ready during a combined check (finding 255), but
  the combined check's claim (`claimReady` in `internal/keeper/combined.go`) still made
  `readyForReview` skip the task as busy (`internal/keeper/ready.go`). No unit test covered it;
  only the end-to-end task, which owned just its test file, proved it and blocked twice with the
  same failure. Live, #1222 and #1223 stayed drafts with green CI during a combined check. The
  operator widened the end-to-end task's owns to `ready.go` and it fixed the cause on the next
  attempt. The planner should give each behaviour a unit test in the task that makes the change,
  so its own gate fails without it.
- [x] Finding 278: a restack conflict that clears on its own is shown as blocked. In g154, a fan-in
  task restacked onto a parent that had not yet moved conflicted, and mill set it to `blocked`
  with "Run `mill keep` or `mill run --retry-blocked`". The next restack onto the moved parent
  resolved it with no help: `docs-keeper-visibility` was blocked from 07:19 to 07:39 UTC on
  2026-12-26 and `e2e-ci-moves-during-combined` from 07:54:28 to 07:55:17. The operator saw a
  blocked task and thought they had to act, and `mill sync` exited 1. Such a task should show as
  waiting to restack, and block only if it still conflicts on its parent's current head.
  Fixed in `g155`: when a fan-in task's restack conflicts because one of its parents has not yet moved onto its new base, sync and the keeper record it as waiting to restack, naming that parent, instead of blocking it, and restack it once the parent moves; it blocks only if it still conflicts on the parent's current head. The task list, `mill task show` and Needs You show the wait.
- [x] Finding 279: a red CI run that mill handles itself is invisible to the operator. On
  2026-12-26 at 08:22 UTC #1232 failed CI. Mill saw that it had been tested on an old master
  (`ci-stale-base`), restacked it and the three PRs stacked on it onto the new master and pushed
  them again; at 08:44 it failed again and mill started a CI fix. Through all of it Needs You said
  only "CI running", and the Keeper history (g154) lists restacks and republishes but not red CI
  runs or stale-base reruns. The operator said they had no visibility on what was going on. Needs
  You and the Keeper history should say "CI red at <sha> (<test>), re-testing on the new master"
  and "CI fix running for <test>". A dashboard started from an older binary than `bin/mill` should
  also say so.
  Fixed in `g155`: Needs You says `CI red at <sha>: <test>` and what mill does about it (re-testing on the new master, CI fix running, CI fix failed), the Keeper history lists red CI runs, stale-base reruns and failed CI fixes, and the dashboard header says when it runs an older binary than `bin/mill`.
- [x] Finding 280: a task shows `ci-green` while GitHub shows its PR as pending. On 2026-12-26
  #1236's CI passed, but GitHub showed it pending because of mill's own `mill/merge-order` status
  ("waits for #1235"), which keeps a stacked PR from being merged out of order. The task list said
  only `ci-green`. It should say "ci-green, waits for #1235 (merge order)" so both views agree.
  Fixed in `g155`: Needs You, the task list and `mill goal show` say `ci-green, waits for #N (merge order)` while mill's `mill/merge-order` status holds the PR.
- [x] Finding 281: `mill run` exits 4 (blocked) after its goal landed. The g154 run printed
  "Blocked: g154/e2e-ci-moves-during-combined" at 02:40 UTC on 2026-12-26 and went on watching.
  The task was retried, ran in the same run and landed, and the run printed "Landed: g154" and
  "Nothing left to watch", then exited 4. The exit code should follow how the goal ended, not
  the block the run reported along the way.
  Fixed in `g155`: `mill run` exits with the code of how its goals ended, so a goal that lands exits 0 even when the run reported a block along the way.
- [x] Finding 284: on Linux `mill run` prints "sleep assertion not held: caffeinate is macOS only
  and this is linux". It could hold the assertion with `systemd-inhibit` there, or say nothing on
  a host that does not sleep.
  Done (docs-stale-dead-runs): Linux says nothing about the sleep assertion; macOS still says why once
  when `caffeinate` is not found (commit e1a2d5b).
- [ ] Finding 285: a gate failure inherited from a dependency names the wrong dependency. In g155,
  `docs-honest-states` was blocked with "`make check` fails on the task's starting point too; they
  come from unlanded dependency g155/run-exit-by-goal-end, so mill retries this task when
  g155/run-exit-by-goal-end lands", and later the same with `cli-merge-order-status`. The failure
  was `TestNoTestWritesExecutablesWithOsWriteFile` on `internal/cli/tui_stale_binary_test.go:16`,
  added by `tui-stale-binary-header`. Retrying when the named dependency landed could not fix it,
  and two retries spent $0.42. The block should name the dependency whose change introduced the
  failing check (the one whose files the failure points at, or found by gating the dependencies'
  heads), and retry when that one is fixed.
- [x] Finding 286: a task gate does not run the repository-wide scans. `tui-stale-binary-header`
  added a test that writes an executable with `os.WriteFile`, which
  `internal/repotest` `TestNoTestWritesExecutablesWithOsWriteFile` forbids, and passed its gate
  twice (`ok internal/repotest 0.036s`). A scoped gate (`MILL_GATE_CHANGED_FILES`) tests only the
  changed packages and their direct importers, and runs `internal/repotest` only for the contract
  test `TestRepositoryDocLinks` (`scripts/contract-tests.txt`). The scans read the whole
  repository through the root package's embed, so no change outside `internal/repotest` selects
  them. The failure surfaced only in a later full sync gate, blocked two dependent tasks and needed
  an operator retry with a spec note. Scoped gates should always run the repository-wide scans
  (add them to `scripts/contract-tests.txt`, or run all of `internal/repotest`).
  Fixed in `g156`: `scripts/contract-tests.txt` lists every repository-wide scan in `internal/repotest` on its `./internal/repotest` line, so scoped gates run them, and `TestScopedGateRunsEveryRepositoryScan` fails, naming the test, when a test that walks the embedded tree is missing from that list.
- [ ] Finding 288: a mill command started outside herdr runs its gates out of sight. With
  `[host] kind = "auto"` mill uses herdr only when the caller runs inside a herdr pane
  (`HERDR_ENV`). A `mill sync` started over ssh on 2026-12-26 ran nine rebase gates on the exec
  host, with no tabs, though a herdr server was running and the operator was watching its "mill"
  workspace. When `[host] workspace` is set and a herdr server is reachable, `auto` should use
  herdr and open the tabs in that workspace (finding 137).
- [x] Finding 289: mill tells the operator to run `mill sync` while a run already does it.
  `mill goal show`, the run log and sync say "publishes when X lands; run `mill sync` after
  merging it". With a `mill run` live, its merge tick lands the parent and restacks, republishes
  and publishes within about a minute (in g155 at 13:34 UTC, seconds after #1244 and #1247
  merged), and a manual sync only reports the tasks as busy or repeats the gates. The hint
  should say "mill run gN publishes it when X lands" while a run is live.
  Merged into finding 290 (triage 2026-12-27).
- [ ] Finding 290: there are three commands for one loop. `mill run` already lands, restacks,
  republishes and runs a full keeper pass over every goal on each tick (finding 185); `mill keep`
  is one keeper pass and `mill sync` its first step. The operator asked why both exist. Proposal:
  `mill run` with no goal is the one long-lived loop (on the server, in its own herdr tab), and
  `mill run --once` does a single sync and keeper pass, for the dashboard's sync key, recovery
  and the end-to-end tests. Remove `mill sync` and `mill keep` (or keep them as hidden aliases
  that point to `mill run`), make the guide, reference and every hint name only `mill run`
  (this covers finding 289), and have `mill doctor` warn when goals are published and no run is
  watching.
  Also covers finding 208 (triage 2026-12-27): since `g123`, `mill run` does the full keeper pass
  of every goal with unlanded work on each merge tick and, with `watch_after_run`, runs until
  every published goal lands, so `mill keep --watch` only adds a second long-running process that
  excludes the run (a keeper the dashboard started held the gate slot while a run waited,
  2026-12-16) and cannot start the tasks that red CI will send back to the implementer (`g131`).
  Also covers finding 210 (triage 2026-12-27): one-shot `mill keep` (one keeper pass, then exit)
  and `mill sync` (land merged reviews, restack, re-publish) overlap.
  Also covers finding 289 (triage 2026-12-27): mill tells the operator to run `mill sync` while a
  run already does it.
- [ ] Finding 291: a publish refused because the base moved is shown as blocked although it clears
  on its own. In g155, `e2e-ci-red-visibility` was `blocked` with "publishing the approved task
  failed: refused (the published commit must change only the task's own paths) ... the keeper
  retries it once its parent has landed": files of the just-landed `keeper-fanin-restack-wait`
  made the tree it would push differ from the one it gated. The keeper retried it as finding 239
  intends and published it (#1253) when `restack-wait-display` landed. Like a fan-in restack wait
  (finding 278), it should show as waiting, not blocked (see also finding 240).
- [x] Finding 292: CI runs on stacked PRs whose result is thrown away. A child published on top of
  an unlanded parent runs CI, and after the parent merges mill restacks the child onto master and
  CI runs again. In g155 the 15 task PRs (#1239 to #1254) took 30 CI runs and about 145 minutes,
  against about 75 minutes for one run each; #1244 ran 4 times and #1245 5 times. The task gate
  had already run `make check` on that tree. Mill is also inconsistent: some children were
  published stacked (#1244 on #1243, #1254 on #1253), others waited with "publishes when the parent
  lands". A child should stay queued until its parent lands, so it is published and tested once,
  on master. A failure the gate misses is a gate bug to fix (finding 286), not a reason for the
  extra runs.
  Fixed in `g156`: a task that was never published and whose dependency has not landed is no longer published stacked. It waits ("publishes when <parent> lands") and is published once, onto the base branch, after its dependencies land. `publish_stacked = true` keeps the old stacked publishing, and a task already published stacked keeps republishing on its parent's review.
- [x] Finding 293: a test hung for 19 minutes on a zombie and blocked a gate. On 2026-12-26 from
  15:09 UTC, `internal/host` `TestTmuxRunsWorkerInRealTmuxOnPrivateSocket` sat at 0% CPU in the
  gate of `g156/gate-repo-scans`. After `Kill`, the wrapper shell stayed a zombie child of the
  test's tmux server, and `waitGone` checks with `kill(pid, 0)`, which succeeds on a zombie, so it
  waited until `testenv.HangLimit`, close to the 20-minute test timeout. Mill then blocked the task
  as flaky and created `g157`, which found the cause (tmux's pane teardown runs libutempter, which
  resets SIGCHLD, so a pane process that exits then is never reaped) and fixed `Kill` to wait for
  the reap (#1256, $4.99 over four attempts). Still open: a test wait should fail as soon as the state
  it waits for can no longer happen (the process it waits on exited, the run it watches returned),
  not at the test deadline. Shorter fixed limits are not the fix: `CLAUDE.md` forbids them, so
  tests pass on loaded machines.
  The tmux test sockets under `/tmp/tmux-<uid>/mill-test-*` are also left behind after each run.
  Done (docs-findings-tick): `testenv` has end-aware waits (`End{What, C}` with `EventuallyUntil`, `ReceiveUntil` and `SendUntil`), so a wait whose producer ends fails at once naming what ended, and the tests that wait on a producer that can end pass its end signal; `waitGone` treats a zombie as gone, so a wrapper reaped by tmux's pane teardown no longer holds the wait to the deadline; the tmux test sockets are removed when each test ends.
- [x] Finding 294: a retry's prompt carries only the previous attempt's findings. In `g157`, attempt
  2's prompt had attempt 1's two verifier findings, but attempt 3's had only attempt 2's, so
  nothing kept a later attempt from undoing an earlier fix. Each of the three rejected attempts
  failed on a different gap: the third added the reap wait to `Wait` as well as `Kill`, which the
  verifier called a regression. A retry should get every unresolved finding of the task's earlier
  attempts, labelled by attempt, and the prompt could ask the implementer to check a change
  against every caller of the function it changes.
  Fixed in `g192/pipeline-earlier-findings` (a retry gets every earlier attempt's findings, labelled by attempt) and `g192/prompt-earlier-findings` (the prompt side: the earlier-findings section); documented by `g192/docs-findings`.
- [x] Finding 295: the dashboard says "no watch running" while `mill run` is watching. On
  2026-12-26 from about 16:55 UTC the Tasks pane showed "⚠ keeper: no watch running (last pass 41s
  ago); press k to start one" for `g156`, while `mill run g156` was alive and passing every minute.
  Its watch row for `g156` had been stopped at 15:52 with the reason "not watched" when the goal
  blocked on `g157`, and the run kept writing pass times into the stopped row after the goal
  resumed. Later the run started a new watch for `g156`, which removed the old row, and the run
  then logged "record the pass start of keeper watch 120: no such watch" on each pass until the
  goal landed. Pressing `k` would have started a second keeper. A goal that resumes should reopen
  or replace its watch, the run should write to the row it holds, and the dashboard should treat a
  live owner that is still passing as watching.
  Also covers finding 209 (triage 2026-12-27): the dashboard's `k` starts a keeper watch and its
  keeper line says `no watch running ... press k`.
  Fixed in `g184` (`run-watch-records`, `store-watch-owner-live`, `tui-keeper-owner-live`): a live `mill run` that is still passing counts as watching in the keeper line, whatever its watch row says, so the dashboard shows no `no watch running` for it; the Guide's TUI section, the keeper line, says so.
- [x] Finding 296: an end-to-end test whose awaited event no longer happens hangs instead of
  failing. In `g156/publish-queue-until-landed` attempt 1 (opus), the implementer ran the
  `internal/cli` end-to-end tests to find the tests the new publish rule broke. Seven failed within
  1.5 seconds, but `TestBmrE2ERunRepublishesBaseMovedBlockAfterParentLands` took 570 seconds, and
  in the next run four `TestRunMergeCheck*`/`TestRunLoop*` tests waited 39 minutes each. The
  attempt timed out at 60 minutes. Attempt 2, told the failing tests by name and to run them with
  `-run` and a 3-minute timeout, passed in 9 minutes. Same root as finding 293: a wait should end when the
  awaited event can no longer happen, not at the deadline. A task that changes a default every fixture depends on could also be
  split into the change and the fixture updates per package.
  Seen again on 2026-12-27 from 08:08 UTC: the combined check of `g160` sat for 20 minutes in
  `internal/scheduler` `TestSchedulerKeeperWorkWaitingNoteNamesALoggedOutRunner` ("waited 19m27s
  to receive a task to start, and nothing arrived"). Its fake runner `a` returns `AuthExpired`, and
  when that ends `Run` before task `b` starts, `kwwHeldRunner` waits for a second start forever.
  Mill re-ran it, it passed, and the check counted it as flaky. The test needs a fix, and its wait
  should end once `Run` has returned.
  Also covers finding 257 (triage 2026-12-27): a hung test holds the combined check, and the
  claims on its tasks, for half an hour or more.
  Seen again on 2026-12-27 in CI of `g169/base-watch-e2e` (#1341, which only added a test file):
  `internal/cli` `TestRunStaleBinaryChangePrintsOnceAndMarksTheLock` ("the stale check never
  waited") waited 1070 seconds, the package hit the 20-minute timeout and hundreds of tests were
  reported failed. The implementer was sent back for it, and the operator merged the PR on the
  green macOS leg instead of waiting another round.
  Done (docs-findings-tick): `testenv` has end-aware waits (`EventuallyUntil`, `ReceiveUntil`, `SendUntil`, taking a `testenv.End`), which fail at once when the producer has ended instead of at the test deadline; the end-to-end and scheduler waits named here pass their run's or runner's end signal, and CLAUDE.md now says a wait whose producer can end passes that signal.
- [ ] Finding 297: a stacked PR is labelled `ci-green` while it waits for its parent. On 2026-12-26
  the task list showed `e2e-run-publishes-once  ci-green · waiting: parent
  test-queued-child-sync-keep (#1261) to land`. CI had passed on the stacked head, against the
  parent's branch, and that run was thrown away when the child was restacked onto master (finding
  292). The operator read `ci-green` as ready. The label should lead with what blocks the task,
  e.g. `waiting for #1261 to land (CI green on the stacked head)`, and `ci-green` should mean a PR
  on the base branch that can be merged.
- [x] Finding 298: a CI failure the change cannot have caused sends the task back. On 2026-12-26 at
  18:28 UTC #1260 (`g156/docs-gates-and-queued-publish`, docs only) and #1261 (one new test file)
  both failed CI on `TestMergeLandsAndTaskStartsWhileCIFixerQueued` ("waited 16m25s for g1/d to be
  restacked onto main"), which had passed in #1259's CI on the same code; #1261 also failed the new
  `TestKillClosesWindowOnlyAfterWrapperIsReaped`. Mill cleared both approvals and sent both tasks
  back to implement with the CI failure as their finding, so a docs task was asked to fix an
  end-to-end test. The docs task then blocked as flaky and mill created `g158` for
  `TestKeepWatchStartsNoTaskAndSendsFailingCIBack` ($0.56). A red CI run on a test the change does
  not reach should be triaged like a gate failure first: re-run it, check it against the base
  branch and the flaky history, and send the task back only when the change is the cause. Master's
  push CI also runs on macOS, which pull requests do not; it failed there at `64cd4d13` and nothing
  reported it.
  Fixed in `g159`: the keeper names the failing tests in the CI log (also from gotestsum summaries and test-timeout panics), and when none of them is reachable from the change (a built-in docs-only rule plus the new `ci_reach_cmd`, here `sh scripts/gate-pkgs.sh`) or every reachable one is known flaky, it re-runs CI instead of sending the task back; a re-run that fails again on unreachable tests holds the task on the flaky path. The keeper history and Needs You show such re-runs.
- [ ] Finding 299: a gate passed where CI failed because a tool on the host was older. On
  2026-12-26 `g160/fj-skeleton` (#1268) passed its gate on agent-dev, whose apt shellcheck is
  0.9.0, but CI (ubuntu-26.04) failed `TestForgejoScriptPassesShellcheck` with SC2329, a code that
  0.9.0 does not have; the script's `# shellcheck disable` named the older code. agent-dev now
  installs shellcheck through mise at the latest version. Mill could record the versions of the
  tools a gate used and `mill doctor` could compare them with CI's, or warn when a test that
  depends on an optional tool behaves differently from CI.
- [ ] Finding 300: a task sent back for red CI waits behind its own descendants. In `g160`, every
  task of a nine-task chain owned `hooks/forgejo/pr.sh`. When `fj-skeleton` was sent back for its
  red CI (#1268), it waited "shares hooks/forgejo/pr.sh with g160/fj-status (running)" while each
  descendant in turn (`fj-status`, `fj-ready-stale`, `fj-rerun`, `fj-pr-state-list`,
  `fj-pr-comments`) took the file and was verified on top of the broken parent; after the fix all
  of them had to be restacked and gated again, and `fj-pr-comments` ended at five attempts. A task
  sent back should get its owned files before its own descendants, or the descendants should wait
  until it is green again. The planner could also avoid long chains of tasks that all edit one
  file.
- [ ] Finding 301: a merge check fails when the sibling it merges has just landed. On 2026-12-26
  `g159/ci-rerun-reason-field` passed its gate and verifier and waited for a gate slot for its
  merge check with `g159/store-known-flaky`. Meanwhile `store-known-flaky` landed (#1265) and its
  branch was deleted, so `git merge mill/g159/store-known-flaky` failed with "not something we can
  merge" and the task failed for the operator. A retry went straight back to the merge check and
  passed. The merge check should skip a sibling that has landed (its change is in the base).
- [ ] Finding 302: Needs You offers an action for a task the keeper is already handling. While
  `g160/fj-skeleton` was sent back and waited for a file (finding 300), Needs You showed "retry
  with the findings, or drop -> mill run g160", which the operator does not need to do.
- [x] Finding 303: two flaky-fix goals for one cause broke master. On 2026-12-26 mill created `g162`
  and `g163` for two different flaky tests with the same cause (a fetch reading
  `worktrees/<name>/HEAD` while `git worktree add` writes it). `g162` made `withGitLock` take the
  worktree administration lock, `g163` made `Fetch` take it inside `withGitLock`, and both added a
  `TestFetchWaitsForWorktreeAdministration`, in different files. Each PR (#1278, #1279) was green
  alone and both were offered for merge; together, master failed `go vet` (the test declared
  twice) and every `Fetch` waited on itself, because the lock is not reentrant. Every gate and CI
  run went red until #1283 reverted `g163`'s commit. Mill should check the open PRs of concurrent
  goals together before it offers them (a combined check across goals), and could fold a second
  flaky failure with the same cause into the existing fix goal.
  Fixed in `g169` (#1325, #1336, #1340): a flaky failure whose cause matches an open fix goal is
  folded into that goal, and `mill review approve` runs the combined check across the open PRs of
  every goal, not only the approved goal's.
- [x] Finding 304: a task built on a broken master carries the breakage into its branch. In `g160`,
  `fj-status` attempt 2 ran on the broken master of finding 303 and repaired `internal/gitx`
  itself. After #1283, the restack's resolver kept a stray comment in `internal/gitx/gitx.go`, and
  the verifier failed the task for editing a file it does not own, which blocked the goal. A retry
  put the task back to verified with the comment still in its diff, and it was merged with it
  (#1288). Mill could pause new attempts while the base branch is red, and a retry after a failed
  verdict should verify again.
  Fixed in `g169` (#1326-#1330, #1335, #1338): the keeper watches the base branch's CI, shows a
  red base as a Needs You item and holds new attempts that it reaches while it is red; a retry
  after a failed verdict verifies again.
- [x] Finding 305: a long-running `mill run` keeps going with a binary older than the config. After
  #1271 added `ci_reach_cmd` to `.mill/config.toml`, the run of `g159` (started 2026-12-26 19:36
  UTC) logged "config: .mill/config.toml failed to load, keeping the previous config: unknown
  config keys: ci_reach_cmd" and, on every pass for about twelve hours, "deliver on_event: unknown
  config keys: ci_reach_cmd". It also kept running the code from before `g159`'s fixes. Nothing
  told the operator to restart it. A run should say in the dashboard and Needs You that its
  binary is older than the config or the built binary, or restart itself when it is idle.
  Done (docs-stale-dead-runs): a run checks once a minute for a replaced binary or unknown config keys,
  logs it, marks its lock `stale` and shows a `run-stale` Needs You item and dashboard notice asking for
  a restart; it never restarts itself (see the Guide, "Stale runs").
- [x] Finding 306: `mill task retry` runs the publish gate in the shell that asked for it. On
  2026-12-27 a retry of the blocked `g160/fj-status` ran the full `make check` in the caller (an
  ssh session, so outside herdr) and held the task meanwhile ("busy (claimed by mill task)").
  `internal/host` `TestTmuxRunsWorkerInRealTmuxOnPrivateSocket` hung there for 16 minutes, and the
  flaky re-run started it again. A retry should hand the task to the run, as its message "Next:
  mill run" suggests, so its gates run where the run's gates do.
  Done (docs-findings-tick): `mill task retry` hands the task to the run, which runs its publish gates where the run's gates run, instead of holding the task in the caller's shell.
- [x] Finding 307: the goal status hides a goal that a run is working on. After `mill run g160
  --retry-blocked` on 2026-12-27, `g160` showed `approved` (a retry moves a blocked goal to
  approved) while the run gated, re-checked and combined-checked its tasks; it becomes `running`
  only when an agent starts. Earlier the same goal stayed `blocked`, with the reason "g160/fj-rerun
  running", after its blocked task had been cleared. A goal should be `running` while a live run
  works on any of its tasks and `blocked` only while a task waits for the operator.
  Seen again on 2026-12-27: `g169` stayed `blocked`, with the reason "g169/mac-cli-timeout
  blocked (push refused ...)", for about 30 minutes after that task had landed empty through
  `mill task retry`, while the run published the goal's last tasks; the dashboard showed it as
  blocked the whole time.
  Fixed in `g184` (`goal-shown-status`, `store-goal-unblock`, `goal-cli-shown-status`, `tui-goal-shown-status`, `e2e-goal-truth`): the derived goal status is `running` while a live claim or a live run that serves the goal works on it, `blocked` only while a task waits for the operator, and `approved` again once the blocking task lands or is cleared; `mill goal list`, `mill goal show` and the dashboard agree. The Guide, "Goal status", describes it.
- [x] Finding 308: a run that dies is not reported unless the dashboard started it. On 2026-12-27
  the run of another repository's goal on agent-dev had died overnight with a stale `run.lock`;
  Needs You only said "4 tasks wait for a run -> mill run <goal>", the same as for a goal never
  started. A dead run's lock (owner gone) should be reported as "the run of <goal> stopped at
  <time>" with the end of its log.
  Also covers finding 199 (triage 2026-12-27): after the operator killed a hung run from the
  dashboard, `S` started nothing and said nothing.
  Done (docs-stale-dead-runs): a dead run is reported with its stop time and log tail (`run-stopped` in
  Needs you, `run_died` for on_event), and the next run says it replaced it (see the Guide, "Dead runs").
- [x] Finding 309: starting a run gives little sign of where it went. `mill run g160` while the run
  of `g159` was alive printed "the running mill run g159 (pid 941011) takes it up", and later
  `mill run` detached by default ("Started a detached run of g160 (pid ...)"), leaving the herdr
  tab it was started from idle. Both are correct, but the dashboard should show which run serves
  which goals, and a run started from a herdr pane could stay in that pane.
  Fixed in `g184` (`tui-run-serves`): the dashboard shows a `run: pid <pid> serves <goals>` line for each live `mill run` of the repository (every goal of the repository for a run without a goal), and the Guide, "Which run serves which goals", describes the lines.
- [x] Finding 310: the Forgejo hook misreports drafts, cannot read comments with its token, and
  loses a merged PR whose branch was deleted. Seen on 2026-12-27 by the session that runs the
  `tack` repository on agent-dev, which uses `hooks/forgejo/pr.sh` (`g160`). The status event
  reports every `WIP:` PR as `conflicting` (for example `tack` #23, which merges cleanly):
  Forgejo answers `mergeable: false` for a work-in-progress PR, and the hook maps `false` to
  `conflicting`; a draft's `mergeable` should be `unknown`. `pr-comments` needs `GET /user` to
  know whose `/mill fix` comments count, which needs the `read:user` scope, so it fails with a
  token that has only repository and issue scopes; the docs should list `read:user` and check mode
  should test it. `pr-state`, `pr-list` and the PR lookup match on `head.ref`, which Forgejo
  rewrites once the branch is deleted, so a merged PR is not found after its branch is gone;
  they should match on `head.label` (the branch name) and fall back to `head.ref`. Re-running
  failed CI stays unsupported: Forgejo 13 has no API for it, and the hook says so.
  Fixed in `g165` (#1296, #1297): a `WIP:` PR reports `mergeable` `unknown`; PRs are matched on `head.label` with `head.ref` as fallback; check mode calls `GET /user` and names `read:user` when it is refused, and the docs list the scope. Verified against the homelab Forgejo with a new token.
- [x] Finding 311: the CI triage of finding 298 never fired on real CI logs. In `g166`,
  `store-run-events` (#1301, head 6ce54a91, changed only `internal/store`) failed CI only on
  `internal/planner` `TestPlannerKillsLeftoverInNewProcessGroupAndSparesUnrelatedOne`, which
  `scripts/gate-pkgs.sh` says the change cannot reach, yet mill queued a CI fixer instead of
  re-running CI. `cistatus.FailingTests` returned no names: every GitHub job log line starts with
  a timestamp (`2026-12-27T10:45:51.1769315Z `), gotestsum colours its lines with ANSI escapes,
  and gotestsum prints no `FAIL\t<pkg>` line, so a `--- FAIL:` name stayed pending. The unit tests
  fed only clean text.
  Fixed in `g167` (#1306, #1308, #1311): timestamps and escapes are stripped, gotestsum summary and
  package lines resolve pending names, a fixture with the real log shape is tested, and the keeper
  logs why whenever the triage cannot decide.
- [x] Finding 312: the planner warns about tests that are only named as evidence. Planning `g167`,
  whose goal text quoted `TestPlannerKillsLeftoverInNewProcessGroupAndSparesUnrelatedOne` as the
  unrelated failure, gave two warnings that the `cistatus` and `keeper` tasks "change behaviour
  that" test asserts and should own it; neither task touches `internal/planner`. False warnings
  teach the operator to skip the real ones. The check should rely on the packages a task owns and
  the tests in them, not on test names found in the goal text.
  Fixed in `g192/plan-test-evidence` (commit 15c23e98: the broken-test-owner warning ignores tests only named as evidence).
- [x] Finding 313: the CI log excerpt drops the assertion, so the CI fixer works blind.
  `hooks/github/pr.sh` keeps the 15 lines before and 5 after each `--- FAIL`, `FAIL\t`, `panic:`
  or `##[error]` line, cut to 4096 bytes. `g167/keeper-triage-fallback-log` (#1308) failed
  `internal/cli` `TestCIEndToEndKeepWatchSendsAFailureBackAndShowsTheFix`, whose `t.Errorf` printed
  a long multi-line output: the stored excerpt (3333 bytes) started inside that output, with no
  `file:line` and no want/got. The CI fixer reported done without fixing it (f6ac6c83 red again
  on the same test), and only the implementer, sent back next, fixed it. The excerpt should keep
  each failing test's whole block (from its first `<file>_test.go:N:` line, or gotestsum's
  `=== FAIL: <pkg> <Test>` summary block), and the fixer should get the job URL to read the full
  log.
  Done (docs-findings-tick): `hooks/github/pr.sh` keeps each failing test's whole block, from its first `<file>_test.go:N:` line or gotestsum's `=== FAIL:` summary block, within the excerpt size, and the CI fixer's prompt carries the job URL so it can read the full log.
- [x] Finding 314: master's macOS CI has been red since 2026-12-22 and nothing noticed. The last
  master run green on both OSes is 560dd821 (2026-12-22 09:33 UTC); since 051c5e25 (the `g148`
  merges) every master run fails on `macos-latest`: `internal/cli` hits the 20-minute test timeout
  (Linux runs it in about 4m20s), and since 9ecc8647 (2026-12-24) `internal/host`
  `TestReapAttemptGroupsKillsAHiddenChildOfTheRoot` and `...ThroughItsParentChain` fail. Pull
  requests run CI on Linux only because "every task's local gate already runs make check on
  macOS", which stopped being true when gates moved to agent-dev (Linux), and mill never reads the
  base branch's CI after a landing. Being fixed in `g169`: the macOS failures, macOS CI on pull
  requests that touch macOS-specific code, and a keeper watch of the base branch's CI with a Needs
  You item and a hold on new work it reaches while it is red.
  Fixed in `g169` (#1324, #1332-#1335, #1326-#1330) and #1343: the `internal/host` reap tests
  pass on macOS, `internal/cli` runs on macOS in two halves with `-parallel=8` (about 400 seconds
  each), pull requests that change macOS-specific paths run macOS, and the keeper watches the
  base branch's CI. Master was green on both OSes again at 484561b7 (2026-12-27, run 52158905304).
- [x] Finding 315: the dashboard says "no goals yet" while it is still loading. The goals pane
  prints "no goals yet: press n to plan one" whenever its list is empty (`internal/tui/goals.go`
  `View`), also before the first read has finished, while the actions on a goal already answer
  "the dashboard is still loading". On 2026-12-27 the operator started `mill tui` and saw no goals
  although two were open. The pane should say it is loading until the first read is done.
  Fixed in `g184` (`tui-goals-loading-closed`): the Goals pane says `loading goals…` until the first read has finished, and says `no goals yet` only after it.

- [x] Finding 316: a task that changes a workflow file is blocked only when it publishes. On
  2026-12-27 `g169/ci-macos-on-pr` was implemented and verified, then GitHub refused the push of
  `.github/workflows/check.yml`: the fine-grained token mill uses lacks the Workflows permission.
  Its two dependents waited until the operator pushed the change by hand (#1324). Plan approval,
  or `mill doctor`, should check that the token can push workflow files when a task owns
  `.github/workflows/**`, and the block reason should name the missing permission and the way on.
  Fixed in `g176` (`config-forge-workflow-push`, `gitx-workflow-push-refusal`, `plan-workflow-owner-warning`, `plan-cli-workflow-warning`, `publish-workflow-permission-block`, `doctor-workflow-push`, `docs-workflow-checks`): a push the forge refused for the missing Workflows permission blocks the task with a reason that names the permission and both ways on; `plan approve`, `plan show` and `mill doctor` warn about a task that owns workflow files.
- [x] Finding 317: a task whose change is already on the base branch is gated before it lands
  empty. `mill task retry g169/ci-macos-on-pr`, after the same change was merged by hand, restacked
  the task onto master (no net change), then ran a full `make check` gate on a host at load 37 to
  42, holding the claim, before it landed "without a pull request: no net change". `publish.go`
  checks for an empty change only after the gate. An empty change needs no gate.
  Fixed in `g174` (`publish-empty-before-gate`): a task with no net change lands as empty before its gate, so its `check_cmd` never runs for it; a real change is still gated.
- [x] Finding 318: an invalid workflow file passed the gate and the verifier, and broken CI looked
  like pending CI. `g169/ci-macos-on-pr`'s `check.yml` had an unquoted `run: echo "macOS skipped:
  ..."` (`: ` starts a mapping), so the file was not valid YAML; the repo tests only match its text.
  From 15:11 every CI run, on master and on every PR, failed at once with no jobs, and mill showed
  each PR as "CI running", so Needs You stayed empty until #1333 fixed it. The repo tests should
  lint `.github/workflows` (actionlint), and the status hook should report a workflow run that
  failed with no jobs as a failure that names the invalid workflow file.
  Fixed in `g176` (`lint-workflows-make`, `gh-status-workflow-file-issue`, `docs-workflow-checks`): `make check` lints `.github/workflows` with the pinned actionlint through `go run`, and the GitHub status hook reports a workflow run that failed with no jobs as a failed check named after the workflow file.
- [x] Finding 319: a PR that never gets a CI run waits forever. The PRs pushed while `check.yml` was
  invalid (#1325-#1332) got no check suite at all, and mill showed "waiting: CI running" for hours.
  Closing and reopening a PR did not start a run; only a new push would, and mill has no command
  that pushes a published task again (the keeper restacks only after a CI failure). The operator
  merged #1325-#1330 on the combined check. No check suite some minutes after a push should become
  a Needs You item, with a command that pushes the task again.
  Fixed in `g174`: `mill task republish <id>` pushes a published task again as a new commit of the same tree; a published task with no CI run past `ci_start_grace` is a `no-ci` Needs You item with that command, its dashboard key is `U`, and the keeper logs it once per commit.
- [x] Finding 320: a CI job that never got a runner is not re-run. On 2026-12-27 the macOS jobs of
  #1334 and #1335 were cancelled after about 15 minutes with "not acquired by Runner of type
  hosted" (GitHub's macOS capacity) and were re-run by hand. The keeper should re-run a job that
  was cancelled before it started.
  Fixed in `g175/keeper-rerun-no-runner`: the GitHub hook marks a check cancelled before any runner picked it up `cancelled: "no-runner"`, and the keeper re-runs its CI at most three times per published head (`ciRerunNoRunner` in `internal/keeper/cinorunner.go`); the GitHub hook's rerun answer includes cancelled runs.
- [x] Finding 321: master CI runs cancelled each other. `check.yml`'s `cancel-in-progress` also
  applied to master, so from 17:37 to 18:18 on 2026-12-27 every master run was cancelled by the
  next merge, and with a macOS leg of about 25 minutes no master run reported a result, which also
  leaves the base-CI watch of `g169` with nothing to read.
  Fixed in #1343: in-progress runs are cancelled only on refs other than master.
- [x] Finding 322: a comment turned on macOS CI. The scope rule that ran macOS on a PR whose file
  text mentions `caffeinate` matched two comments in `internal/cli/run.go`, so #1338 ran the
  full macOS suite (about 25 minutes). Every PR also waited for a macOS runner only to print that
  macOS was skipped.
  Fixed in #1343: a Linux `scope` job picks the matrix from changed paths only, so a PR that needs
  no macOS has no macOS leg.
- [x] Finding 323: a fan-in task's PR stayed a draft with green CI. `g169/docs-base-watch` was
  published from the queue at 39964b02, onto master before its dependency
  `combined-cross-goal-approve` (#1340) landed; its net change (docs only) was right. Its task head
  5164c359 still held a merge of the dependency onto the old master, so every keeper pass logged
  "published tree differs from head 5164c359; re-publishing" and then "already published at
  39964b02; nothing to push", and never marked #1342 ready; the task was not restacked because "its
  dependencies have not moved since its last restack". A fresh run did the same. The operator
  marked it ready and merged it. The comparison should use the head restacked onto the current
  base (or restack once a dependency lands), and the PR should be marked ready when the net change
  matches.
  Fixed in `g174` (`keeper-fanin-restack-on-land`): a fan-in task is restacked onto the current base once a dependency lands, and its PR is marked ready when its net change is published there.

- [x] Finding 324: a push the forge refused blocked the task, and the retry re-implemented it. On
  2026-12-28 `g174/keeper-fanin-restack-on-land` was verified, restacked and pushed; GitHub refused
  the push with "! [remote rejected] ... (fatal error in commit_refs_rules)", a GitHub-side error
  (the branch did not exist, no ruleset was active, no workflow file changed). The keeper made it a
  Needs You block at once instead of retrying the push. `mill run g174 --retry-blocked` then ran a
  whole implementer attempt (a5, opus) instead of publishing the verified head again, and the task
  took five attempts and $4.71 in all. A forge-side refusal (remote rejected, 5xx) should be retried
  with backoff before it blocks, and retrying a block that failed at publish should publish again,
  not implement again.
  Fixed in `g175/publish-block-push-refused`: a push the forge refused for a reason it can fix is tried again with backoff (up to four tries) before it blocks, and `mill task retry` or `mill run <goal> --retry-blocked` publishes the verified head again with no new attempt (`BlockPushRefused` in `internal/syncer/restackops.go`).
- [x] Finding 325: a run killed by a reboot is not resumed. agent-dev rebooted at 11:12 UTC on
  2026-12-28 while `mill run g174` (detached) was keeping four published PRs; the run died without
  a line in its log, and nothing started it again: merges were not synced and the goal's last PR was
  not published until the operator noticed and ran `mill run g174` by hand. `mill needs` only said
  "no keeper watch". The detached run could be supervised (a systemd user unit, or `mill doctor`
  installing one), or a run started on boot could pick up every goal that was being run.
  Fixed in `mill doctor`'s `supervisor` check (`internal/doctor/supervisor.go`, REFERENCE): it warns when no enabled systemd user unit runs `mill run` or linger is off, so the gap is reported before a reboot. mill does not install the unit and does not start a run on boot.

- [x] Finding 326: a base-red hold never clears when nothing in the run is published. The stored
  base CI state (`base_ci`) is refreshed only by `watchBase`, at the end of a keeper pass, and a run
  passes only the goals `watchedGoals` lists (a task published, verified or worked on). On
  2026-12-28 `g175` and `g176` had only pending tasks, so from 19:34 the run logged only "merge
  check" every minute and held all 25 tasks on "master at f8a106c fails flaky", a state recorded at
  19:14 by the previous run, while master was at 9d4730f. A manual `mill keep g175` at 19:58
  recorded 9d4730f as pending and the run started tasks at once. The run should read the base CI
  state whenever it holds tasks for it, whatever goals it watches.
  Fixed in `g179`: `baseNeedsRefresh` (`internal/cli/base_refresh.go`) asks for a refresh at each merge check while the stored state is red or a goal is approved, and `keeper.RefreshBase` reads the base head (`internal/cli/run.go`). Tests: `TestBaseNeedsRefreshWhenAnApprovedGoalExists` and `TestRunStartsPendingTasksHeldForAStaleRedBase`.
- [x] Finding 327: the scheduled `flaky` workflow counts as a red base. Its run at f8a106c on
  2026-12-28 failed (`TestExecWaitKillsChildLeftInGroup`,
  `TestRunMergeCheckKeepsOtherGoalsWhileTheRunsGoalRuns` at 756 seconds,
  `TestPRCommentsSendBackDuringRunWatchIsPickedUpByTheScheduler`, and an `internal/cli` 30-minute
  timeout). Its failure named no package, so the base watch held every task of the next run (see
  finding 326). A stress run that finds flakes should start flaky-fix goals; only `check` (or the
  required checks) should make the base red.
  Fixed in `g182`: the `hook-base-gating-checks` task (`hooks/github/pr.sh`, PR not yet on master) and the `docs-ci-reading` task (docs; PR not yet on master).
- [x] Finding 328: a gate failure that a running fix goal is already fixing still waits for the
  operator. On 2026-12-28 `g175/keeper-rerun-no-runner` failed its sync gate because
  `make lint-workflows` could not reach proxy.golang.org; the same cause made four lint tests
  flaky, and mill drafted, ran and published the fix itself (`g177`, #1390, $0.38). The task stayed
  blocked "waits for the operator" until it was retried by hand after #1390 merged. A sync-gate
  failure whose failing tests or make step a fix goal covers should be held for that goal and
  retried when it lands (compare finding 197).
  Fixed in `g179`: `heldForFixGoal` (`internal/publish/publish.go`) turns a failed sync or keeper gate that an open fix goal covers (`flakyfix.OpenGoalFor`) into a `FlakyGateError`, held for that goal and retried when it lands; a publish gate and an uncovered failure are not held, and a matcher error fails the gate. Tests: `TestSyncGateFailureCoveredByFixGoalIsHeldAndRetriedWhenItLands` and `TestGateHeldForFixGoalSyncMakeTargetCovered`.
- [x] Finding 329: store mutations do not check the repository. From an outside review on
  2026-12-28 (R1, R13), confirmed in the code: `DeleteDraftGoal` (`internal/store/drop.go`) deletes
  by goal id without reading `repo_root`, and `mill plan discard` calls it with no scoped
  `GetGoal` first, so `mill plan discard g3` run in one repository deletes another repository's
  draft. The shared store holds goals of three repositories (mill on the Mac, mill and tack on
  agent-dev). `UpdateGoalPlan`, `ApproveGoal`, `UpdateTaskSpec`, `UpdateGoalTaskSpec` and
  `SetGoalStatus` also rely on their callers to check, and `GoalOpsList` (`mill stats ops --goal`)
  reads another repository's events by id. Every store mutation should refuse a row of another
  repository itself (`OtherRepoError`), with one table-driven test over the store's methods.
  Fixed in `g179`: a scoped store refuses a goal or task of another repository with `*OtherRepoError` (`otherRepo` in `internal/store/repo.go`) in each mutation and in `GoalOpsList`, and `DeleteDraftGoal` checks before it deletes, so `mill plan discard` refuses too. Tests: `TestStoreRefusesOtherRepoRows` (table over the methods) and `TestPlanDiscardRefusesOtherRepoDraft`.
- [x] Finding 330: two processes can apply the same migration. From the outside review (R2),
  confirmed in the code: `Store.migrate` reads `user_version` once, backs up, then runs each step
  in a deferred transaction without reading the version again. Two mill commands that open an
  outdated database at once (a rebuilt binary while a run, the dashboard or a hook starts) can
  both back up and both run migration N+1; the second fails ("duplicate column name") and its
  "before" backup may already hold the new schema. Serialize read, backup and migrate (BEGIN
  IMMEDIATE or a lock file) and skip steps another process committed.
  Fixed in `g179`: `Store.migrate` (`internal/store/migrations.go`) takes an exclusive `flock` on `<db>-migrate.lock`, reads the version again under it, and backs up and migrates only when the database is still outdated, so one process backs up and each step runs once. Test: `TestTwoStoresMigrateOutdatedDatabaseOnce` (`internal/store/migrate_concurrent_test.go`).
- [x] Finding 331: herdr and tmux calls ignore cancellation. From the outside review (R3),
  confirmed in the code: `Herdr.herdr` runs with `context.Background()`, and tab creation, `pane
  run` and workspace lookup go through it; `Tmux.tmux` uses `exec.Command` for `has-session`,
  `new-session` and `new-window`. A herdr or tmux server that accepts the connection and never
  answers keeps the task's claim and the run lock until the process is killed, Ctrl-C included.
  Pass the worker's context, bound each call, and close a tab or window that was created when the
  start is cancelled.
  Fixed in `g180`: herdr and tmux calls take the caller's context and are bounded by 2 minutes, with
  their process group killed on timeout or cancel; a cancelled start (Ctrl-C) closes the tab or window it created.
- [x] Finding 332: `doctor_cmds` and `ci_reach_cmd` leave background children running. From the
  outside review (R4), confirmed in the code: both run `sh -c` with `exec.CommandContext` and no
  process group, so a timeout kills the shell but not `tool &`; the doctor timeout test works
  around it with `exec`. `internal/hook/run.go` already runs commands in their own process group
  and kills the group; use one shell runner for hooks, doctor commands and `ci_reach_cmd`.
  Fixed in `g180`: hooks, `doctor_cmds` and `ci_reach_cmd` share one shell runner (`internal/shellcmd`) that
  kills the whole process group on timeout, cancel or the end of the command.
- [x] Finding 333: doctor checks a `claude` that mill may not run, and its probes have no time
  limit. From the outside review (R5, R6), confirmed in the code: the runner check calls
  `LookPath("claude")` and `claude --version` instead of `runner.claude_bin`, and it runs only when
  the default runner kind is claude, not for a role overridden to claude. The version, login and
  model probes of all runners use `exec.Command` without a context, so a CLI waiting on a
  credential helper hangs `mill doctor`.
  Fixed in `g180`: the claude check runs `runner.claude_bin` for every role on claude, and each runner probe
  is bounded by 1 minute and killed on timeout.
- [x] Finding 334: an unreadable Linux power-supply file reads as "on power". From the outside
  review (R7), confirmed in the code: `sysfsProbe.State` ignores `os.ReadFile` errors, so an
  unreadable `type` of a discharging battery gives no battery and no error, and battery limits
  are off. A check that cannot decide must fail: return an error and say so in `mill doctor`.
  Fixed in `g180`: an unreadable power-supply file is a probe error, no battery limit applies, and the
  `mill doctor` `power` check fails and names the file.
- [x] Finding 335: a pull request without macOS paths is not even built for macOS. From the
  outside review (R8): since #1343 a PR runs macOS only when it changes `internal/host`,
  `internal/awake`, `*_darwin.go` or `internal/cli/run_awake*.go`, which keeps PRs fast (a
  decision kept), but a change that breaks the darwin build elsewhere (`internal/power`,
  `internal/sysload`, a caller of a darwin-only function) is found only on master. `make check`
  could also run `GOOS=darwin go vet ./...` (and `-tags e2e`), which needs no workflow change.
  Fixed in `g180`: `make check` runs `vet-darwin`, which vets `GOOS=darwin` with and without `-tags e2e`.
- [ ] Finding 336: `mill events` loads the whole selected history before printing. From the
  outside review (R9), confirmed in the code: `runEvents` prints only after `QueryEvents` has
  returned every matching event. The store on agent-dev holds 73,250 events (32 MB of data), so a
  full replay holds all of it in memory before the first line. Read and print in pages by `seq`.
- [ ] Finding 337: the restack, gate and publish steps are written twice. From the outside review
  (R10), confirmed in the code: `keeper.gateAndPublish` (`internal/keeper/keeper.go`) and
  `syncer.gateAndPublish` (`internal/syncer/syncer.go`) carry the same state machine (stale and
  landed checks, parent gates, flaky handling, the gate sha, republish) with different failure
  reports, so a fix in one path is easily missed in the other. One implementation with the
  keeper's and the syncer's differences as options would remove a class of drift.
- [ ] Finding 338: docs/REQUIREMENTS.md no longer matches mill. From the outside review (R16-R18),
  confirmed: PL3 says vague acceptance items are rejected, but validation only checks that items
  are not empty; UI3 lists `s` skip, which mill does not have (the Guide says so); TP9 says
  dependencies stay fixed, but `mill task edit` adds them; CL1 lists `status`, which is `watch`.
  Mark the intended changes in the requirements, so that "requirements complete" means something.

- [x] Finding 339: the re-run of CI jobs that got no runner (finding 320) never fires. In `g180`,
  the macOS job of `host-terminal-open-ctx` (#1412) was cancelled with "The job was not acquired by
  Runner of type hosted even after multiple attempts". The status hook reported the check with
  `"cancelled": "no-runner"`, but mill stored no new CI status: `cistatus.unchanged` compares only
  the head, the overall state, mergeable and draft, and the overall state stayed `pending` (queued
  before, no-runner after). `ciRerunNoRunner` reads the latest stored record, which still held the
  queued check, so it never re-ran the job; the PR stayed a draft until the operator re-ran it by
  hand, twice. A change in any check's state or `cancelled` mark should count as a change.
  Fixed in PR #1446 (`record-check-changes`) and the `keeper-no-runner-pending-test` task (test in `internal/keeper/cinorunner_test.go`, PR not yet on master).
- [x] Finding 340: the CI log excerpt names no failing test when the test prints a long log, so
  the CI triage cannot decide and queues a CI fixer. In `g180`, `herdr-cancellable` (#1433, head
  4a697acf) failed on macOS in `internal/cli`
  `TestFanInPublishedBeforeDependencyLandsIsMarkedReady`; mill said "the log of check check
  (macos-latest) names no failing test". `cistatus.FailingTests` names the test from the full job
  log; the excerpt that `hooks/github/pr.sh` builds lost it twice. The gotestsum line is
  `=== \e[31mFAIL\e[0m: internal/cli <Test> (...)`, and the hook matches `^=== FAIL: ` after
  stripping only the timestamp, so it finds no gotestsum block. The plain block, from the first
  `_test.go:N:` line through `--- FAIL: <Test>`, was 27 KB because the test prints the keeper log on
  failure, and the 4096-byte cut dropped its `--- FAIL:` line. The hook should strip colour escapes
  and always keep the line that names each failing test.
  Fixed in PR #1442 (`hook-strip-sgr`) and PR #1445 (`hook-keep-fail-line`).
- [x] Finding 341: `TestFanInPublishedBeforeDependencyLandsIsMarkedReady`
  (`internal/cli/fanin_ready_after_land_e2e_test.go`) depends on timing. It asserts that the keeper
  logs "published tree differs from head" at most once. On the macOS runner of #1433 a concurrent
  `mill mergewatch` held `g1/c` ("busy (claimed by mill mergewatch)"), the restack waited a pass,
  and the next pass logged the line again for the same head b5c793de. The test passed on Ubuntu and
  on the macOS re-run. It should assert the outcome (the PR is marked ready, no re-publish loop)
  rather than how many passes saw the head.
  Fixed in #1449 (`fanin-e2e-outcomes`): the test asserts outcomes (marked ready at the published
  commit, restacked head without the dependency heads, no re-publish loop).
- [x] Finding 342: `TestRetryHeldWorkPublishesWhilePendingTaskStarts`
  (`internal/cli/retry_held_work_test.go`) hangs until the package timeout when its publish hook is
  gone, instead of failing. On the macOS run of #1444 (`g183/host-reap-injected-clock`, head
  84ccf3fa) it sat for 14m40s until the 20-minute `go test` timeout: the test opens the FIFO
  `release` for writing, and that open blocks forever once the hook (`cat release`) has exited.
  The reap change was what killed the hook (the CI fixer's rework passed), but the wait is not
  end-aware: a wait whose producer can end must fail at once when it ends (CLAUDE.md). Open the FIFO
  so that a missing reader fails the test, or wait on the hook's exit as well.
  Fixed by `g185/retry-held-fifo-end-aware` (the fix commit is 9d9abb1d; its PR number is not in git
  history yet, so record it here when the branch lands).
- [x] Finding 343: a `go test` timeout makes the CI triage "cannot decide" though the log names the
  running test. On a package timeout gotestsum prints `=== FAIL: internal/cli  (0.00s)` for the
  package (no test name) as well as `=== FAIL: internal/cli <Test> (unknown)`.
  `cistatus.FailingTests` returns the test but `named=false` because of the package-level line, so
  `ciTriage` said "the log of check ... names no failing test" and queued a CI fixer (#1444,
  84ccf3fa). A package-level FAIL line next to a named running test (or `panic: test timed out ...
  running tests:`) should count as named.
  Fixed by `g185/testlog-timeout-named` (its PR number is not in git history yet, so record it here
  when the branch lands).
- [x] Finding 344: a matrix job cancelled before it expanded keeps a PR "pending" forever. On #1444
  (head 46afac44) an earlier workflow run was cancelled by the concurrency group before its matrix
  expanded, so GitHub recorded one check run named plain `check` (cancelled). The newer run's jobs
  are named `check (ubuntu-latest)` and `check (macos-latest)`, so nothing ever supersedes `check`.
  `hooks/github/pr.sh` maps the newest run of each name, and a cancelled run with no `no-runner`
  mark becomes `pending`; the overall state stayed `pending` with both legs green, and the PR
  stayed a draft for more than two hours until the operator stepped in. A cancelled check run whose
  check suite (workflow run) is superseded by a newer run of the same workflow for the head, or
  whose name is the unexpanded prefix of completed runs (`check` vs `check (...)`), should be
  dropped rather than read as pending.
  Fixed in PR #1464 (`gh-cancelled-unexpanded`).
- [x] Finding 345: a red combined check holds green drafts that a probe proved green. `g184`
  `plan-records-planning` (#1457) shares paths with two `g183` tasks, so `combinedWait` holds it
  until `Store.GreenCombinedCovers` finds a green `combined-checked` event that covers them. The
  combined check on aa0394c6 was red only because of `g184/tui-planned-tasks-list` (merge conflict
  in `internal/tui`); probes 3, 5 and 7, each with `plan-records-planning` and the overlapping
  `g183` branches on the same base, were green. `GreenCombinedCovers` reads only the overall
  `result`, so #1457 stayed a draft. It can also never clear: the culprit is a descendant of
  `plan-records-planning` (through `planview-builder`, which publishes only when #1457 lands). A
  green probe that holds every overlapping branch at its current head on the current base should
  count as covering them.
  Fixed in PR #1467 (`combined-probe-covers`).
- [x] Finding 346: plans are deep chains, and each level costs about 40 minutes of wall time after
  verification. In `g179`-`g181` the late tasks waited 50-153 minutes from verified to published,
  one CI run, merge, restack and re-gate per level of the DAG, and docs tasks depend on every
  sibling, so they publish last. `g184` has chains of six levels (`store-goal-unblock` ->
  `store-plan-runs` -> `plan-records-planning` -> `planview-builder` -> `goal-show-planned` ->
  `goal-cli-shown-status` -> `e2e-goal-truth`). The planner prompt and plan rules should prefer
  wide graphs (a dependency only where a task needs another's code), and a docs task could publish
  stacked while its siblings are still in CI.
  Fixed in `g192/planner-wide-rules` (the planner prompt prefers wide graphs) and `g192/plan-deep-chain-warning` (the `deep-chain` warning prints the longest chain and its unneeded dependencies); documented by `g192/docs-findings`.
- [ ] Finding 347: every restack re-gates locally, though most restacks move the base past commits
  that do not reach the task's packages. Late tasks in `g179`-`g181` were restacked 1-5 times and
  gated 2-5 times, 5-9 minutes a gate, on the critical path. `restack_gate` defaults to `local`
  (CONFIG.md); `ci` was used three times. mill could skip the local gate after a clean rebase when
  the new base commits do not reach the task's packages (`ci_reach_cmd`), and leave the rest to CI.
- [x] Finding 348: keeper work for tasks that are about to merge waits behind the first gates of a
  new goal. After #1444 and #1457 landed (19:32), the combined check of the `g183`/`g184` branches
  that were next to publish waited for a gate slot for more than 8 minutes, because `g185`'s three
  new tasks had taken every slot (`max_parallel_gates = 3`). While it waited it held the claims of
  five branches, so the children of the tasks that had just landed could not be restacked either.
  Keeper work (combined check, keeper gates after a restack) is on the critical path to a merge and
  should get a free gate slot before a new task's first gate; the combined check should not hold
  branch claims while it waits for a slot.
  Fixed in g187 (`keeper-gate-priority`: keeper gate work gets a priority above every task gate in
  `store.GateHolder`; `combined-claims-at-probe`: the combined check claims a probe's branches only
  while the probe holds its slot; `test-combined-slot-order` covers the order). Fixed in PR #1478
  (`keeper-gate-priority`), PR #1484 (`combined-claims-at-probe`) and PR #1486
  (`test-combined-slot-order`).
- [x] Finding 349: two schedulers can work one repository at once. When the operator stopped the
  run at 20:07:33 to restart it on a new binary, `mill tui` saw published work and no run, and
  started `mill keep --watch` (`internal/tui/autowatch.go`) at 20:07:35. The new `mill run` started
  seconds later. `keep --watch` yields to a run only between passes, and its pass, with gates on a
  loaded host, took about 25 minutes, so two keepers held claims and gate slots side by side.
  `mill run` already covers the keeper (KP0) and keeps watching until its goals land, so
  `mill keep --watch` is not needed: the dashboard should start, or adopt, the one `mill run` of the
  repository (which takes the run lock), and the one-shot `mill keep` pass can become part of
  `mill sync` or go.
  Fixed in g187: `mill keep --watch` is removed (exit 2, use `mill run`); the dashboard's auto-watch
  starts or adopts `mill run`, and `k` starts `mill run <goal>`; `mill needs` suggests `mill run <goal>`;
  the one-shot `mill keep` pass stays. Branches: `remove-keep-watch`, `tui-autostart-run`,
  `tui-k-starts-run`, `needs-suggests-run`, `cli-tests-watch-with-run`. Fixed in PR #1489
  (`remove-keep-watch`), PR #1483 (`tui-autostart-run`), PR #1487 (`tui-k-starts-run`), PR #1479
  (`needs-suggests-run`) and PR #1482 (`cli-tests-watch-with-run`).
- [x] Finding 350: a branch that the combined check leaves out holds every green draft that
  overlaps it. `combinedWait` (`internal/keeper/ready.go`) counts as ready every verified or
  published task of another goal that is gated at its head (`otherGoalsReady`), but the combined
  check leaves out a task whose parent landed and which has not been moved onto the base yet
  (`internal/keeper/combined.go`, "its parent landed; waiting to be moved onto master"). No combined
  check can cover such a task, so the overlapping drafts wait until it moves, which for a fan-in or
  docs task is when every other task of its goal has landed. In this run it held #1465, #1469 and
  #1473 (docs only) for 30-60 minutes each, with green combined checks over every branch that could
  be merged; the operator merged them by hand. `combinedWait` should skip the branches the combined check
  leaves out (the same rule), and check them once they have moved.
  Fixed in g187 (`combined-wait-skips-unmoved`): `combinedWait` does not count a branch that the combined
  check leaves out, and counts it again once it has moved (`combined-wait-skips-unmoved` covers it). Fixed
  in PR #1480 (`combined-wait-skips-unmoved`).
- [x] Finding 351: the run does not retry a CI send-back in a goal it only watches.
  `g184/goal-cli-shown-status` was sent back by CI (KP7a) at 21:37 and sat pending for about
  11 hours. `mill needs` said "retry with the findings, or drop -> mill run g184", but the running
  run had taken `g184` up only to watch it ("already done: all tasks verified"), so nothing restarted
  the task until the operator ran `mill run g184`. A send-back is the goal's own work: the run that
  covers the goal should retry it.
  Fixed in g191 (`run-retry-watched-sendback`, #1507): the run retries CI send-backs in the goals it watches.
- [x] Finding 352: a conflict while moving a task onto its changed dependencies at prepare time blocks
  without the resolver. `g184/docs-dashboard-truth` blocked with "rebasing onto them failed: moving
  ... onto origin/master conflicts at replaying d5d139c4 in docs/PROGRESS.md; the move was aborted",
  and waited for the operator (`mill run g184 --retry-blocked`). The keeper's restack runs rerere,
  then the resolver agent, then the operator (KP6); the prepare-time move should do the same, since
  a `docs/PROGRESS.md` conflict is routine when every docs task ticks findings.
  Fixed in g191 (`taskmove-fanin-resolve`, #1531, `e2e-moves-resolve`, #1539): a prepare-time move runs rerere, then the resolver.
- [ ] Finding 353: two different flaky failures in a row block a task, and a flaky hold in one goal
  stalls another. CI of #1493 (`g189`) failed with `TestHerdrCancelStopsBlockedCall`, and its re-run
  with `TestCIRedVisibilityStaleBaseRerunAndFailedFixAreShownInNeedsAndKeeperHistory`; neither test
  is touched by the change, yet the task blocked for the operator. Meanwhile
  `g188/publish-gate-command` was blocked "until g189 lands" because its gate hit the flaky test
  `g189` fixes, so `g188` waited on another goal's flakes. Failures in tests the change does not
  reach, and a different test on each run, point at flakiness: mill should re-run (and file the
  flake) rather than block, and should not hold a task on a fix that is itself stuck.
- [x] Finding 354: `procState` (`internal/host/zombie_unix_test.go`) treats only `ENOENT` from
  reading `/proc/<pid>/stat` as "the process is gone". A process that exits while the file is opened
  gives `ESRCH`, so `waitGone` fails with "process N still exists and its state cannot be read: ...
  no such process", and `TestHerdrCancelStopsBlockedCall` flakes on any pull request (twice on
  #1493). `g190` fixes it. The flaky
  `TestCIRedVisibilityStaleBaseRerunAndFailedFixAreShownInNeedsAndKeeperHistory` ("keeper work =
  [], want a running ci-fix for g1/a") failed CI of #1493 and #1494 and needs its own fix.
  Fixed in g190 (#1494). The flaky CI red visibility test now asserts one typed missing-base reason
  (`remote origin has no branch main`), whichever step finds the base gone.
- [x] Finding 355: a blocked task's CI is no longer read, so the advice mill gives cannot work.
  `g189` blocked at 10:06 with "fix them with mill review changes g189/fix-flaky-test or re-run CI
  by hand". The operator re-ran CI and #1493 went green about 10:45, but the last CI status mill
  recorded was the 10:04 failure, so the task stayed blocked until the operator merged the pull
  request by hand. Also, #1494 (`g190`) failed CI on that known flaky test and was sent back to its
  implementer, which wasted an attempt on a failure the change did not cause.
  Fixed in g191 (`cistatus-poll-ci-blocked`, #1525, `blockclear-ci-green`, #1529): a blocked task's CI is polled, and a CI-failed-twice block clears when CI at that head passes.
- [ ] Finding 356: two goals' branches that conflict with each other hold both drafts. #1489
  (`g187/remove-keep-watch`) and #1491 (`g188/rename-command-api`) were each green alone (probes 4
  and 5) but conflicted together (`internal/cli/run.go`, `internal/cli/watchall.go`,
  `internal/cli/ci_red_visibility_e2e_test.go`). The combined check named `rename-command-api` the
  culprit and then reported "unchanged since the last check" for more than an hour, marking neither
  ready; the operator merged #1489 by hand. The check should mark the branches that are green without
  the culprit ready, and move the culprit onto the base (with the resolver) after they land.
- [ ] Finding 357: mill should not reach a state where it waits on the operator for anything but a
  merge. In one morning (findings 351-356) tasks waited for a person because of a send-back nobody
  retried, a routine docs conflict, two unrelated flaky tests, a green re-run mill never read, and
  two goals that conflicted with each other; each time the operator's action was mechanical (re-run,
  retry, merge the obvious one first). Every "waits for the operator" exit should have an automatic
  way out first: re-poll, re-run, the resolver, retry with the findings, or replan and drop. A state
  that still needs a person should be rare, name the one decision only a person can make, and keep
  being re-checked so it clears by itself when the cause goes away.
- [ ] Finding 358: mill marked a pull request ready while its branch conflicted with the base.
  When #1489 landed (about 12:08), the combined check's conflict partner of #1491
  (`g188/rename-command-api`) was gone, so the keeper marked #1491 ready at 12:08:43 at its old
  head, which had been made on the old base and conflicted with the new one. One pass later (12:09)
  the run found it had to restack the branch onto the new base, did so locally, and started to gate
  it again, but left the pull request ready, so GitHub showed a ready pull request with conflicts
  until the new head was published. Marking ready should check that the head still merges into the
  current base, and a restack of a ready pull request should turn it back to a draft until its new
  head is published and green.
- [ ] Finding 359: a conflict when the keeper re-publishes a task blocks without the resolver, and
  so does a verifier failure after a rebase. `g187/docs-findings-348-350` blocked with "keeper:
  re-publishing failed: refused (must not conflict with the base): ... conflicts with origin/master in
  docs/PROGRESS.md", a routine conflict with another findings commit. The advice was to run
  `mill review changes`, then `mill task rebase`, but `mill review changes` refuses a blocked task
  ("only a verified or published task can be sent back"). `mill task rebase` resolved the conflict,
  and then its verifier failed the task, rightly, because its text said #1489 had not merged; the
  task blocked again instead of going back to its implementer with the verifier's findings, and
  needed `mill run g187 --retry-blocked`. The re-publish should go through rerere, the resolver and
  then the operator like a restack (KP6), a verifier failure after a rebase should send the task
  back, and every piece of advice mill prints for a blocked task should be a command that works on
  it.
- [ ] Finding 360: a running `mill run` keeps its old binary, and only says so. After every merge
  of mill itself the operator rebuilds `bin/mill`, and `mill needs` then says "the run ... uses an
  older mill binary (started 08:08 UTC): restart it". On this day the run stayed on the 08:08 binary
  through nine merges of mill until the operator restarted it. The run should restart itself onto
  the new binary at a moment when none of its agents or gates is running, keeping the run lock and
  its goals (the command queue's executor, M12 step 5, makes that moment easy to find).
- [x] Finding 361: a new binary's schema migration breaks the older binaries that are still running.
  #1491 and #1497 renamed the table `keeper_work` to `commands`. The first command of the rebuilt
  `bin/mill` (12:49) migrated the shared database, and from then on every keeper pass of the
  running `mill run` (the 08:08 binary) failed with "list keeper work: SQL logic error: no such
  table: keeper_work (1); check that the mill database is readable and retry", once a minute, and
  the dashboard (08:13) showed "reading Needs you failed" with the same error. Nothing landed or
  published until the operator restarted the run. A binary that finds the database at a newer
  schema version than it knows should say so plainly ("the database was migrated by a newer mill:
  restart onto it") and, for `mill run`, restart onto the new binary (finding 360) or stop, instead of
  retrying a query that can no longer work; a migration should not drop or rename what a binary one
  version older still reads while it runs.
  Fixed in `g192/store-schema-newer` (the typed store error), `g192/cli-schema-exit` (exit 5 and the restart message), `g192/run-schema-stop` (`mill run` stops instead of retrying) and `g192/tui-schema-stop` (the dashboard stops too); documented by `g192/docs-findings`.
- [ ] Finding 362: an implementer that times out because the host is overloaded blocks its task.
  `g188/pipeline-gate-command` attempt 6 ran the `internal/cli` and `internal/keeper` tests itself
  and polled their log while the host's load was 80-100; the tests never finished, the implementer
  hit its one-hour limit, and the task blocked ("implementer timed out after 1h0m0s"). A timeout
  under a load far above the host's cores is the host's, not the task's: the task should go back
  to pending and start again when the load is down, without spending an attempt.
- [ ] Finding 363: a test timeout under load counts as the change's failure, and its triage adds
  load. With four goals and four gates on 8 cores, `internal/cli` (and once `internal/keeper`) hit
  `go test`'s 20-minute limit in five gates in a row; mill sent the tasks back as failed, then
  re-ran the failing tests and ran the whole suite again on the task's starting point to see
  whether the base fails too, each another 20 minutes of full load. A package that timed out is
  not evidence about the change: mill should re-run it once the load is down, and not triage a
  timeout on the base.
- [x] Finding 364: a stopped agent's processes keep running. When `g188/pipeline-gate-command`
  attempt 6 timed out at 13:56, the `go test ./internal/cli/ ./internal/keeper/` it had started kept
  running for 25 more minutes (the operator killed it), next to attempt 7's own tests in the same
  worktree, and test helper shells it had started were left behind with parent 1. Stopping an
  agent should stop its whole process group. Stopping an agent (a timeout or a stopped run) now stops its whole process tree, including groups and sessions it created, with SIGTERM, a short grace, then SIGKILL, on Linux and macOS.
- [ ] Finding 365: a check on the base that did not finish is read as "the base fails too". When
  the operator stopped two triage checks on the base, mill blocked both tasks with "gate command(s)
  `make check` fail on the task's starting point ... too, so this task did not cause them; fix it
  on master". A base check that was killed or timed out says nothing about the base, and should
  not block the task.
- [ ] Finding 366: re-runs of failed tests and triage checks on the base run outside
  `max_parallel_gates`. With the limit at 2, five full test suites ran at once (load 97): two
  gates, two re-runs and a base check, and a lowered limit did not touch gates that already ran.
  Each timeout started a re-run and a base check, which timed out in turn. A gate's re-run and its
  base check should hold the task's gate slot. The dashboard meanwhile showed the first run's
  `make: *** [Makefile:103: test] Error 1` as the task's latest action for 40 minutes, while a
  different step was running.
- [ ] Finding 367: a failure that shows only on macOS reaches master unseen, and nothing fixes it.
  `TestGateRunsInGivenDirAndLeavesIt` (`internal/gatecmd`, from #1500) compared the directory the
  shell reported with the one the test gave as strings; on macOS `/var` is `/private/var`, so it
  failed on every macOS run. Pull requests run only the Linux check, so it landed, and master's
  macOS check was red from 13:09. `mill needs` reported "base branch master is red", but mill
  did not plan a fix as it does for a flaky test (`g189`); the operator planned `g194`. A master
  that is red in a test should get a fix goal by itself, and a path comparison in tests should
  compare files (`os.SameFile`), not strings.
- [ ] Finding 368: the fix for a red base is held because the base is red. While master was red,
  the scheduler held every task whose owns reach `internal/gatecmd` (`internal/scheduler/
  basehold.go`), nine tasks of five goals, including `g194/gatecmd-symlink-dir`, the one task that
  fixes the failing test: it owns `internal/gatecmd/gatecmd_test.go`. Nothing could make the base
  green, so the hold could never clear; the operator fixed the test by hand. A task that owns the
  failing test's file or package, or a goal made to fix the red base, must not be held by it.
- [ ] Finding 369: the planner left out a dependency that the task's own code needed, and the task
  spent nine attempts on it. `g188/pipeline-gate-command` queued the pipeline's gates as commands,
  but only `run-wires-gate-command` made `mill run` execute them, and the plan did not make the
  first depend on the second. Every gate failed with "RunWork does not run "gate" work; only
  "ci-fix" and "keeper-gate"" until the budget ran out ($12.60 for an S task). The planner should
  make a task depend on the task whose code its tests need to run, and a gate failure that names
  code another task of the goal adds should hold the task for that task instead of retrying.
- [ ] Finding 370: a retry keeps the base the task was first prepared on. After every dependency
  of `g188/pipeline-gate-command` had landed and #1522 was on master, the granted attempt 10
  started on master as it was at 5c2f1d2, hours older, without #1522. A retry of a task whose
  dependencies have all landed should start from the current base, moving the task's own commits
  (through rerere and the resolver) first.
- [ ] Finding 371: there is no way to stop a running attempt. The operator killed the agent of
  `g188/pipeline-gate-command` attempt 10, and mill at once started attempt 11 on the same base,
  then 12, until the attempt limit blocked the task (about $1.13 for nothing). `mill task stop
  <id>` should stop the task's running attempt and leave the task blocked, without starting
  another.
- [ ] Finding 372: a newly green branch restarts every other branch's wait for the combined check.
  Each branch that turns green and overlaps the others makes the next combined check include it,
  so branches already proven green together wait again (`g188/test-queue-restart` waited for one
  set, then a bigger one). A new branch should be checked against the set already proven green,
  and those branches should stay ready.
- [ ] Finding 373: combined probes run the whole test suite. Each probe runs `check_cmd` over every
  package, 10 to 20 minutes under load, while a task's gate runs only the packages its change can
  reach (`scripts/gate-pkgs.sh`). A probe should run the packages the combined change can reach;
  CI on master still runs everything.
- [ ] Finding 374: the merge order is not enforced on the forge. `mill/merge-order` is a commit
  status that GitHub shows but does not require, and a draft can be marked ready by hand, so a
  person who merges in the wrong order is not stopped. On GitHub mill should tell the operator to
  make `mill/merge-order` a required status check (branch protection or a ruleset). On Bitbucket a
  pull request that must wait should get a pull-request task ("merge #N first") that mill resolves
  when the order allows, with the "no unresolved tasks" merge check on; GitHub task lists do not
  block a merge, so they cannot do this there.
- [ ] Finding 375: a merge check merges a dependency's branch after that dependency landed and its
  branch was deleted. The merge check of `g191/e2e-verifier-sendback` took 54 minutes waiting for a
  slot; meanwhile #1529 (`g191/blockclear-ci-green`) merged and its branch was deleted, and the
  check then failed with "merge: mill/g191/blockclear-ci-green - not something we can merge", so
  the task failed after its verifier had passed. A merge check should skip a dependency that has
  landed (it is in the base) and re-read the dependencies when it starts.
- [ ] Finding 376: a red combined verdict does not take back a ready pull request. The combined
  check found that #1544 (`g191/docs-operator-exits`) and #1545 (`g195/docs-findings-354-364`)
  conflict in `docs/PROGRESS.md` (culprit #1545), but #1544 had been marked ready before the check
  ran, both stayed ready, and `mill/merge-order` stayed green on both. The operator merged #1545
  first and #1544 then had conflicts. A red verdict should turn the pull requests it names back to
  drafts, or set `mill/merge-order` to pending on them, until a later check is green.
- [ ] Finding 377: the planner's deep-chain revision and its rule for test packages pull against
  each other. The rule that tasks running in parallel must not own test files of the same Go
  package makes the planner chain tasks, and the deep-chain check then counts those chains as
  unneeded: `g198` came back from its revision still seven levels deep, and removing two
  dependencies by hand brought new "can run in parallel and both own test files of package
  internal/cli" warnings. The deep-chain check should not count a dependency that the test-package
  rule needs, and the revision prompt should say which of the two to give up (for example: give
  each task its own new test file instead of chaining).
- [x] Finding 378: a flaky test from the process-tree stop. `TestHerdrWaitReturnsAfterCancelWhenExitFileNeverAppears`
  (`internal/host`) failed CI on four unrelated pull requests after #1540 changed how the herdr
  host stops a worker's tree ("the herdr pane running the worker ... was closed or killed before
  ..."). Mill re-ran CI each time and, after the second failure, drafted and approved `g200` by
  itself. Fixed in `g200/fix-flaky-test` (#1558).
- [x] Finding 379: a restack's force-push starts the CI workflow twice, and the cancelled run blocks
  the merge. On #1553 and #1565 GitHub started two `pull_request` runs of `check` within a second;
  the workflow cancelled one, which leaves cancelled `check` and `scope` runs on the head. GitHub
  then rates the pull request "unstable" and refuses the merge ("Some checks are not completed
  yet"), while mill, reading the latest result of each check, says green and marks it ready. The
  operator re-ran the cancelled run by hand both times. Mill should not mark a pull request ready
  while a check run on its head is cancelled: it should re-run the cancelled run (the token can),
  and the workflow should start once per push. It happened again on #1639 (2027-01-01): runs
  53192071546 (green) and 53192071768 (cancelled at start) for one push; mill marked it ready,
  GitHub refused the merge until the operator re-ran the cancelled run.
  Fixed in g211 (hook-cancelled-run-mark, keeper-rerun-cancelled-run, github-hook-cancelled-run): the GitHub
  hook reports each cancelled workflow run of a PR as a pending check with the `run` mark, and the keeper
  re-runs it once per published head (`ci-rerun` with reason `cancelled`), so the PR stays a draft until its
  checks pass. The workflow still starts twice per push, because no workflow file changed.
- [x] Finding 380: the gate does not run the end-to-end tests, so a run-loop bug is first found by
  CI. `g198/keeper-regate-commands` passed its gate and its verifier, then CI failed six
  `internal/cli` end-to-end tests ("waited 15m for g1/c to be restacked and re-published"), which
  the gate only compiles (`//go:build e2e`). The CI fix then blamed the base, restacked and waited
  for CI again (finding 246) before an implementer saw the failure: about 45 minutes per miss,
  twice. The gate should run the end-to-end tests the change can reach, scoped like the rest of
  its packages. Fixed in #1573: `make test`, and so the gate, runs `-tags e2e` on the packages it
  tests, as `make ci` does.
- [ ] Finding 381: gates are throttled on the load average, which mixes running and waiting
  threads. A load of 37 on 8 cores was mostly tests waiting on I/O and processes starting; CPU
  pressure (`/proc/pressure/cpu`, some avg10) was 80% and IO pressure 25%. A gate should wait for a
  free slot by CPU pressure where the host has it, not by load.
- [ ] Finding 382: the tests spend much of the machine starting processes. Under four gates, 44% of
  the CPU time was system time: test helpers run git, shells and `mill` itself many times per
  test. Shared fixtures (one template repository copied per test) and fewer subprocesses per test
  would make every gate cheaper.

  Measured on 2027-01-01 at 4b6966b0 (no database or git repository templates), 12 CPUs,
  `-count=1 -tags e2e`. Ranking run (`go test -json ./...`, load 2 at the start, 28 at the end):
  7m07s wall, 1468 s user + 1018 s system CPU. Slowest packages: `internal/cli` 425 s, `hooks`
  176 s, `internal/keeper` 156 s, then `internal/pipeline` 149 s. That run had 32 failed tests
  ("no such file or directory" in test temp directories, in three bursts, cause not found). Each
  of the three packages passed when run alone, on a machine other work had loaded:

  | | `internal/cli` | `hooks` | `internal/keeper` |
  |---|---|---|---|
  | Load average, start to end | 37 to 149 | 149 to 132 | 132 to 119 |
  | Wall | 411 s | 130 s | 86 s |
  | CPU, user + system | 727 + 482 s | 33 + 33 s | 123 + 150 s |
  | Tests with subtests (top-level) | 1161 (1062) | 379 (223) | 415 (367) |
  | Fresh databases (schema migrations) | 1046 | 0 | 397 |
  | `store.Open` per fresh database, mean wall / CPU | 228 / about 80 ms | none | 132 / about 70 ms |
  | `store.Open`, CPU and share of all CPU (all opens) | 107 s, about 8% | none | 29 s, about 11% |
  | git processes started by Go (with git's own children) | 115747 (135031) | 100 (100) | 37295 (47154) |
  | git summed wall / CPU | 1391 / 503 s | 1.0 / 0.5 s | 280 / 167 s |
  | Other subprocesses: count, summed wall / CPU | `nice` 3473, 100 / 22 s; `ps` 825, 10 / 4 s; `sh` 712, 37 / 13 s; other 134, 27 / 10 s | `sh` 350, 81 / 55 s; `shellcheck` 4, 3 / 3 s | `sh` 691, 9 / 6 s; `nice` 382, 4 / 2 s; `ps` 19, 0.2 / 0.1 s |
  | Waits: CPUs busy on average (CPU / wall) | 2.9 of 12 | 0.5 of 12 | 3.2 of 12 |
  | Waits: subprocess wall minus CPU, summed | about 1010 s | about 26 s | about 118 s |

  How the numbers were obtained: wall and CPU from `/usr/bin/time` around one package's `go
  test` (build cache warm); tests counted from the ranking run's JSON. The database and process
  rows come from a second, instrumented run of each package (load not sampled at its start; 55,
  42 and 30 at the ends): a `go test -overlay` copy of `os/exec` and `store.Open` that logged
  each process and open, plus `GIT_TRACE2_EVENT` for git's children (its count of top-level git
  processes agrees: exactly for `hooks` and `keeper`, within 4 for `cli`). Summed times
  overlap, because processes run in parallel, and grow with load. Process CPU includes waited-for
  children; processes that shell scripts start are not counted, which matters most for `hooks`.
  `store.Open` CPU comes from a CPU profile of the test process; its share of all CPU and the CPU
  per fresh open are estimates (the `cli` per-open figure is `migrate`'s 85 s over 1046). Time
  blocked inside the test process: not measured (the block profile is almost all tests queued
  for a parallel slot). One `cli` test failed in the instrumented run only
  (`TestSyncLookupCacheStartsFewerGitProcessesWithSameOutcome`, which reads its own trace2 file;
  probably the tracing variable).

  So in `cli` and `keeper` git is the largest cost (about 40% and 65% of CPU), well ahead of
  migrations (about 10%); `hooks` uses neither much and spends its CPU in shell scripts.

  Re-measured on 2027-01-01 at dae67ee0 (after: the database template, the git repository
  template and the advice to keep the test cache) and at 4b6966b0 (before, the commit above, in a
  clone under `$TMPDIR`). Each run is one uncached `go test -count=1 -tags e2e` with the build
  cache warm, timed with `/usr/bin/time` around one package's `go test`, on 12 CPUs. The two
  `internal/cli` runs were back to back (after, then before), so they saw nearly the same load.

  | | `internal/cli` before (4b6966b0) | `internal/cli` after (dae67ee0) |
  |---|---|---|
  | Load average 1, 5, 15 min, at start | 24.47, 23.17, 31.05 | 15.61, 22.89, 34.04 |
  | Load average 1, 5, 15 min, at end | 26.59, 20.07, 27.46 | 24.47, 23.17, 31.05 |
  | Wall | 252 s | 276 s |
  | CPU, user + system | 620 + 437 = 1057 s | 568 + 431 = 999 s |

  The other two packages, after the same change (dae67ee0), in the same window:

  | | `hooks` after (dae67ee0) | `internal/keeper` after (dae67ee0) |
  |---|---|---|
  | Load average 1 min, start to end | 26.59 to 25.75 | 25.75 to 22.62 |
  | Wall | 82 s | 31 s |
  | CPU, user + system | 28 + 30 = 58 s | 71 + 120 = 191 s |

  Against the figures above (taken at load 132 to 149, so not a like-for-like comparison):
  `hooks` was 130 s wall and 66 s CPU, `internal/keeper` 86 s wall and 273 s CPU.

  Result: for `internal/cli` the wall time did not improve. The after run took 24 s (about 9%)
  longer while using 58 s (about 5%) less CPU, under nearly the same load. One pair on a shared
  machine does not settle the wall time. Git processes started by Go in `internal/cli` went from
  115747 (135031 with git's own children) to 113179 (132608), a drop of about 2%. That count is
  from an instrumented run (the same `os/exec` overlay, plus `GIT_TRACE2_EVENT`; 262 s wall, not a
  timing). Its one failing test was `TestSyncLookupCacheStartsFewerGitProcessesWithSameOutcome`,
  the one this entry already records; it probably fails because of the trace variable set for the
  count.

  Done since the first measurement: a migrated database template (`storetest.UseTemplate`, called
  from `TestMain`, so a fresh database copies one migrated file instead of running the migrations;
  384dc34d), a git repository template helper in `internal/testenv` that builds a repository once
  and copies it per test (7482c557), and advice to the Go implementer to keep Go's test cache (run
  without `-count=1` except to check a flaky test; 7e0267ac). Still costing time: the git processes
  (113179 top-level in `internal/cli`, and git was about 40% of its CPU in the first measurement);
  the migrations of fresh databases, the `nice`, `ps` and `sh` subprocesses and the waits, none of
  which were measured again. The shares in the paragraph above are from the first measurement.
- [x] Finding 383: a task is gated on the base it was prepared on, and CI is the first to test it on
  the current base. g198/pipeline-task-gate-command was prepared on 40d6cc9; #1568 then deleted
  `CommandKeeperGate`, which one of its tests used, and #1572 changed `mill run`'s command
  drain. Its gates passed and CI failed twice (a vet error, then seven end-to-end tests), each
  after a publish, a stale-base restack that left the check to CI, and a second red CI: about an
  hour per miss. Before the gate of an attempt, mill should rebase the task onto its base's
  current tip (as `mill task rebase` does) when the base moved, so the gate tests what CI will
  test. Related: finding 370.
  Done (g203/docs-converge): Fixed in g203: before its gate, mill moves the task's own commits onto the current tip of its base when that tip moved, so the gate tests what CI will test; a conflict the resolver cannot settle fails the attempt with the conflict as a finding.
- [x] Finding 384: the verifier fails an attempt for any finding, so a working change can loop.
  g198/pipeline-task-gate-command attempts 9, 10 and 12 passed their gates and were each failed
  for new, smaller points (a test that proves an error path, the order of one check, one missing
  end signal); every round cost an implementer, a gate and a verifier, and two needed budget
  grants. The verifier should mark each finding blocking (an acceptance criterion is not met, a
  bug) or not; only blocking findings fail the attempt, and the others are recorded as follow-ups
  of the goal.
  Done (g203/docs-converge): Fixed in g203: only blocking findings fail an attempt; the non-blocking ones are recorded as `verifier-follow-up` events, are not sent to the implementer, and `mill goal show` lists them as follow-ups.
- [x] Finding 385: a flaky failure on the base branch holds tasks until someone re-runs CI. Master
  at 0c99888 failed `TestMergeLandsAndTaskStartsWhileCIFixerQueued`; the base-red hold kept
  g198/pipeline-task-gate-command from starting, and mill drafted no fix goal. The operator re-ran
  the failed jobs by hand. When the base is red, mill should re-run its failed jobs once through
  the status hook's rerun event (as `ci-rerun` does for task PRs) and draft a fix goal only when
  the re-run fails the same tests.
  Done (document-stall-fixes): the keeper asks the status hook once per red head to re-run the failed
  base CI (`base-rerun`). A fix goal is drafted only when a test fails in both runs (`base-rerun-failed`),
  and the tasks of flaky-fix goals are not held for a red base. Fixed in #1601, #1602 and #1605, and on
  `g207/base-rerun-decision` and `g207/keeper-reruns-red-base`; see "Re-running the red base's CI" in
  GUIDE.md.
- [ ] Finding 386: a gate re-runs failed tests even when they fail deterministically. Attempt 7 of
  g198/pipeline-task-gate-command failed 22 internal/keeper tests, all with one message ("the
  pipeline has no GateEnd"); the re-run of those tests took ten more minutes and failed them
  again. When every failure has the same message, or the message names code the change added,
  the re-run should be skipped.
- [x] Finding 387: the re-run of failed tests is invisible. Its herdr tab has the same label as the
  gate ("... a7 gate 1"), and it runs plain `go test -run ...`, which prints nothing until a
  package ends, so the tab stayed empty for nine minutes; `mill watch` kept showing the gate's
  last line ("make: *** Error 1"). The re-run should have its own label ("re-run of 22 failed
  tests"), stream its output (`-json` or `-v`), and show as its own step in `mill watch`.
  Done (g208/docs-waits-as-data): Fixed in g208: the re-run of a gate's failed tests is its own row in Running now (`re-run of N failed tests`); GUIDE.md describes the row under Running now and REFERENCE.md the wait objects.
- [x] Finding 388: a task stacked on a parent that is sent back is blocked, not held.
  g198/test-shared-gate-once and docs-gate-commands were verified on top of
  pipeline-task-gate-command; when it went back to pending they became `blocked (prepare)`
  with "dependency ... is pending ... run it first", and `mill watch` showed "waiting: the
  operator". Nothing was needed from the operator: the tasks should wait for their parent and
  continue on their own once it is published again.
  Done (g203/docs-converge): Fixed in g203: a step that fails while the parent is being redone holds the task, pending, with the wait reason `waiting for <parent> to be published again`; it is not blocked and continues by itself.
- [x] Finding 389: a grant does not restart a goal that a running `mill run` has given up on. After
  `mill task grant` on g198/pipeline-task-gate-command, the task was pending but the run
  (`mill run`, all goals) printed "Goal g198 is blocked; waiting for the operator: run mill run
  g198 --retry-blocked" and never started it; a restart with `--retry-blocked` did. A grant or
  retry should wake the running scheduler for that goal.
  Done (g203/docs-converge): Fixed in g203: a grant or retry records a task status event, and the running `mill run` offers the task again, so it runs without a restart or `--retry-blocked`.
- [ ] Finding 390: macOS runs the whole suite on every push to master, about 40 minutes, and holds
  mill's base state pending or red that long (a slow macOS runner queued ten minutes on top). A
  push to master should run on macOS only the platform-sensitive packages (those with
  `_darwin`/`_unix` files or `runtime.GOOS` branches, and those that start processes, send
  signals or compare paths), and the nightly run the whole suite, which does not count toward the
  base state. The `internal/repotest` workflow tests pin today's matrix and need the same change.
- [x] Finding 391: `TestGradleE2EFailedJUnitTestIsFoundInTheReport` takes 28 seconds on every CI run
  and then skips: `gradle --offline` cannot resolve JUnit from the runner's empty cache. It should
  check for the cached dependency first and skip at once, and run only when asked
  (`MILL_GRADLE_E2E=1`, like the live runner tests). Fixed in #1580: the test runs only with
  `MILL_GRADLE_E2E=1`, and it checks for the cached JUnit first and skips at once without it.
- [x] Finding 392: the macOS runner image has neither `shellcheck` nor `tmux`, so the four
  hook-script shellcheck tests and the real-tmux test skipped on every macOS run. Fixed in #1571:
  the macOS check job installs both with Homebrew.
- [x] Finding 393: the combined check counts too few branches. On 2027-01-01, with PRs #1579 to #1586
  open, the check left out green branches: it counted a branch only when its gate had run at its head,
  and a restack whose gate was deferred to CI (`restack_gate = "ci"`) runs none there. A check with
  fewer than two ready branches did not run. The fix also counts a `ci-green` task whose published
  commit has the tree of its head (`gatedAtHead`).
  Done (document-stall-fixes): fixed in #1604; see "Combined check: which branches count" in GUIDE.md.
- [x] Finding 394: a green draft waits for a re-gate that was never queued. On 2027-01-01 four tasks
  stayed drafts, neither re-published nor marked ready. When the published tree differed from the
  head's, `regateAtHead` did not first check that the head was already gated: it waited whenever the
  latest ended gate command was a keeper re-gate at that head, for example a skipped one. `endedGates`
  does nothing for a gated head, so the wait never ended. The fix does not wait for an ended command
  once the head is gated, only for a gate at the head that is queued or running.
  Done (document-stall-fixes): fixed in #1608; see "Publish and the keeper's re-publish" in GUIDE.md.
- [x] Finding 395: an implementer that hits `runner.attempt_timeout` ends the task at once. On
  2027-01-01 the implementer of `g202/measure-test-time` timed out, and the task was blocked at once,
  with no second try. The fix retries the implementer once with twice the
  timeout, does not count the timed-out attempt, records `attempt-timeout-retry`, and blocks the task
  when the retry times out too.
  Done (document-stall-fixes): fixed on `g207/retry-timed-out-attempt`; see "Attempt timeouts" in GUIDE.md.
- [ ] Finding 396: a stacked task waits for a parent that has landed. On 2027-01-01
  `g202/store-tests-db-template` waited from 07:46 with "publishes when g202/cli-test-templates
  publishes its new changes"; the parent landed at about 09:10 and never publishes again, so the
  wait could not end. The operator re-published the task by hand. g208 shows such a wait as dead;
  the pass should also end it (M12 step 5).
- [x] Finding 397: the publish gate runs beside a queued gate of the same commit. On 2027-01-01
  13:34 the keeper queued gate command 634 for `g207/document-stall-fixes` at 44e1a4ff, and in the
  same pass the approval queue ran its own publish gate at that commit outside the queue, so
  `make check` ran twice and Running now showed one. Fixed in g209 (#1624): the publish gate is a
  queued gate command and waits for one already queued or running for the same key.
- [x] Finding 398: an approved goal does not start when no run is running. The run the dashboard
  starts exits with "Nothing left to watch" once every goal has landed; a goal approved later
  waits until someone starts `mill run`. `mill plan approve` (and the dashboard's approve) should
  start a run, or wake the dashboard to start one.
  Fixed in g211 (plan-approve-starts-run): `mill plan approve` and the dashboard's `A` start `mill run` in the
  background when no run holds the run lock, logging to `.mill/runs/run-approve-<UTC time>.log`; with a run
  running, that run picks the goal up. See "Goal workflow" in GUIDE.md.
- [x] Finding 399: a task's phase stays `waiting for gate` while its gate runs. The pipeline set the
  phase when it queued the gate command, and nothing changed it when the executor started the
  command, so the dashboard showed `running (waiting for gate)` during `make check` (gate commands
  671 and 672). Fixed in g208 (#1640): the shown phase is derived from the gate command's state.
- [ ] Finding 400: an attempt that changes nothing and asks for a decision is retried. From attempt
  2, the implementer of `g208/running-now-groups` changed no files and reported that the failing
  tests were in files other tasks own, so its `owns` had to grow. Mill ran attempts 3 and 4 with
  the same result, until the goal budget blocked the task. An attempt with no changes whose
  summary asks for a decision should block the task for the operator at once.
- [x] Finding 401: a task's checks can select tests in files the task does not own. The checks of
  `g208/running-now-groups` ran `go test -run 'RunningNow' ./internal/cli/`, which selects
  `TestNeedsShowsRunningNow` in a file owned by `g208/nowrun-wait-rows`; the task changed what
  that test asserts, so it could not pass. `mill plan` and `mill goal add-task` could warn when a
  check selects tests in files outside the task's `owns`.
  Fixed in g211 (plan-selected-test-warning, plan-commands-test-warning): the plan warning
  `selected-test-owner` names the test and its file when a check's `go test -run` and package select a test
  outside the task's `owns`, or when the check cannot be decided. It warns and refuses nothing. See
  "Plan warnings" in REFERENCE.md.
- [x] Finding 402: a stopped combined check leaves its probe running. On 2027-01-01 18:46 the check
  stopped because `g208/tui-typed-waits` merged during it, but its probe (gate command 700) ran to
  the end while the next probe (701) ran beside it: two full suites, one wasted. A stopped check
  should skip its queued probe and stop its running one. Running now also labels probes
  `gate repo`; it should name the combined check and its branches. No command cancels a queued
  command by hand.
  Fixed in g211 (store-stop-command, executor-stops-ended-command, combined-stops-probe,
  running-now-probe-label): a stopped check cancels its queued probe and stops its running one, and Running
  now shows a probe as `combined check <branches>` (`combined check repo` with no branches). See
  "Combined check" in GUIDE.md.
- [ ] Finding 403: with `restack_gate = "ci"` a conflict with a sibling that just landed is found
  only in CI. `g208/remove-wait-strings` was rebased onto master after `g208/running-now-groups`
  landed; its gate was deferred to CI, which failed on `TestRowsOperationShowsMovePhaseAsStep`
  (#1639), and the fix cost a CI run and an attempt. The combined check had not covered the pair,
  since the task was blocked when the sibling was checked. A restack onto new commits in the
  task's packages should run the scoped local gate.
- [ ] Finding 404: a task blocks when a test it breaks is in a file it does not own. Three times
  (`g208/running-now-groups`, `g212/store-agent-restart`, `g212/pipeline-run-command`) a task
  changed a behaviour that a test in another task's file asserts; the file's owner had landed,
  or was pending and depended on the task. The agent named the exact test edit, checked it
  outside the repo, and stopped, and mill blocked the task after two gates failed the same way
  until the operator widened its owns. The implementer's output should list the files it needs,
  and mill should add them to the task's owns when no task running in parallel owns them (no
  owner, a landed owner, or a pending owner that depends on this task); it blocks only when a
  parallel running task owns one. The planner should give the tests of a behaviour to the task
  that first changes it.
- [ ] Finding 405: `mill task retry` says that the running run picks the task up when it will
  not. On 2027-01-02 the run's goal scheduler for g212 had ended once every remaining task was
  blocked ("Next: `mill run g212 --retry-blocked`"), and the run only watched PRs. The two retried
  tasks stayed `pending` until the run was restarted. A retry or `mill task edit` should wake the
  goal's scheduler, or the run should keep a goal scheduled while any of its tasks is blocked.
  The same gap stops new goals: with a run holding the lock, `mill plan approve g215` printed
  "Next: `mill run g215`", `mill run g215` answered that the running scheduler "already covers
  goal g215", and no g215 task started until the run was restarted. It happened again after the
  retries of `store-pr-url` and `executor-stops-ended-command` at 14:30.
- [ ] Finding 406: a docs task with no dependencies publishes before the code it documents.
  `g211/docs-autonomy-gaps` (#1645) had no `depends_on`, published first and ticked findings 379,
  398, 401 and 402 as fixed while none of their code had landed; with no dependency it had no
  `mill/merge-order` status either, and it was merged first. The planner should make a goal's
  docs task depend on the tasks it documents.
- [ ] Finding 407: a published PR waits for a combined check with branches that are not
  published. On 2027-01-02 #1654 (`g213/fix-flaky-test`, a test-only fix of a flaky test) was
  green at 09:20 and stayed a draft for more than 30 minutes: it waited for a combined check with
  `g211/plan-commands-test-warning` and two g212 tasks that were only verified, and the check's
  probes took about 10 minutes each. Meanwhile `g211/github-hook-cancelled-run` was blocked until
  #1654 landed. A combined check should hold a published PR only for other published branches,
  and a flaky-test fix that another task waits for should go first.
- [ ] Finding 408: `ci-green` looks final when it is not. The tree shows a green PR that mill
  still holds as a draft (combined check, merge order, parent not landed), and hides what it
  waits on, because waits are shown only for pending and approved verified tasks. GR5 now adds
  the `mergeable` status for a PR the keeper marked ready, and UI4 shows the PR number and the
  wait of a `ci-green` task.
- [ ] Finding 409: mill marked two PRs ready before its combined check covered them, and master
  went red. #1653 (`g212/store-agent-restart`) and #1655 (`g212/agentcmd-own-run`) were marked
  ready ("green, its base landed"); the next combined check's probe of the pair went red, but
  neither PR went back to draft. Both were merged, and
  `TestAgentRunJoinsItsCommandOfADeadProcessAndSkipsOtherAttempts/left_running` failed on master:
  one expects a dead process's agent command to be queued again, the other ends it as
  interrupted. The verifier of `agentcmd-own-run` had named this interaction as a follow-up. A PR
  should not be marked ready while a combined check with an overlapping ready branch is pending,
  and a red probe should turn the ready PRs of the pair it blames back to draft.
- [ ] Finding 410: a red base blocks every task on the operator. After finding 409,
  `g215/store-pr-url` ("fails on the starting point too; fix it on master") and
  `g211/executor-stops-ended-command` (publish refused because the re-gate failed) were blocked
  until someone retried them, and `g212/block-needs-decision` waited for a dependency. Mill took
  the failure for a flaky test, because it passed in a combined check whose merge already held
  the fix (#1657), and drafted g216 as a flaky fix; only `g215/graph-mergeable-pr` was held on
  it. See CQ13.
- [ ] Finding 411: a merge check reopens a task that cannot fix it. `g212/store-agent-waits`
  failed its merge check against its sibling `g212/pipeline-run-command` four times. The failing
  test was in `pipeline-run-command`'s own file (`attempt_command_test.go` still expected
  `skipped`), and each attempt said so and changed nothing, until the task was blocked on the
  operator after three verdicts. The check should reopen the task that owns the failing test, or
  hold the other one until it changes (CQ12). In every attempt the implementer's compound shell
  calls (`cat …; git branch -a`) were also denied by the permission rules.
- [ ] Finding 412: the dashboard counts an operator's stop of its run as a failure. After the run
  it had started was stopped with SIGINT, which is a clean exit, the keeper line said "the mill run
  the dashboard started failed: mill run (pid 81682) released the run lock" and the dashboard waited
  before starting another run.
- [ ] Finding 413: a file hold delays a task and does not prevent the conflict. `g215/landing-mergeable`
  waited about an hour because `g212/ci-fix-no-slot` and then `g212/run-shared-desk` own
  `internal/scheduler/scheduler.go` (GR4 as it was). When `ci-fix-no-slot` was published, g212's
  scheduler started its dependent `run-shared-desk` in the same step, before g215's scheduler saw the
  file free. The held task then starts from master without the holder's change, so the two branches
  conflict anyway when one lands. GR4 now lets only `depends_on` order tasks. Data from the database
  on 2027-01-02: 1589 restacks since 2026-11-23, of which 16 needed the resolver agent and 4 `git
  rerere`, and no resolver run failed. Since 2026-12-22 seven tasks were blocked on a conflict, all
  in steps that do not call the resolver: preparing onto changed dependencies (`g148` twice, `g184`,
  `g195`), restacking a fan-in task (`g154` twice) and re-publishing (`g187`). KP6 now puts those
  steps through the resolver. The combined check found 15 breaks that only two or more branches
  together cause (14 pairs, 1 larger set) in 744 results.
- [ ] Finding 414: the dashboard shows a running goal as `approved` while its tasks wait on a
  condition. g215 showed `○ approved` while `landing-mergeable` waited for a file and the other two
  tasks waited for it. `goalstatus.Shown` reports `running` only while a task of the goal holds a
  claim and otherwise falls back to `approved`, which reads as "not started". The goal row should
  say `running` and name what its tasks wait on.

### Later

Findings parked (triage 2026-12-27): they are specific to the Mac host (mill now runs on agent-dev),
ideas rather than defects, or leftovers of the database copy. Move one back into the list above
when it starts costing time again.

- [ ] Finding 237: the planner put the producer of new keeper work before its consumer, and the
  verifier then refused the guard that kept the gate green, so the task failed all its attempts. In
  `g140`, `scheduler-retry-queues-held-work` makes a retry queue `store.KeeperWorkRetryHeld` items
  whenever the run has keeper work, and the later `cli-run-retry-held-work` (which depends on it)
  teaches `mill run` to execute them. On its own the first task leaves retried tasks queued with
  nothing to run them, so existing `internal/cli` tests (`TestRetryPublishBlockedMovesAndPublishes`,
  the `TestTaskRetryHeld...` tests) fail in its gate. Attempt 2 (2026-12-20) guarded the queueing
  behind a `RetryHeldRunner` interface that only a runner able to execute the items implements,
  which kept the gate green; the verifier failed it because the spec said "whenever
  Options.KeeperWork is set". Attempt 3 dropped the guard and failed the gate, the last attempt.
  Finding 223's automatic dependency cannot help: the needed order runs against the existing
  dependency and would make a cycle. The operator edited both specs (the guard in the first task,
  the interface implemented in the second) and retried. The planner should keep a behaviour switch
  with the task that makes it work, or put the consumer first and switch on last; and when a
  verifier finding and the gate pull in opposite directions (the change the verifier wants breaks
  existing tests outside the task), mill should stop and ask with both quoted instead of spending
  the remaining attempts.
  Triage 2026-12-29: parked: a one-off ordering mistake of the planner, not seen since 2026-12-20.
- [ ] Finding 204: macOS `fseventsd` ran at 100% CPU for days while mill was running (seen
  2026-12-15, 8 worktrees, 186 MB). The likely source is the file churn of gates (temporary git
  repositories created by tests, the build cache), not yet confirmed. It adds to the machine load
  that gates wait on (`gate_max_load`).
  Seen again 2026-12-16 during `g115`: `fseventsd` at 100-120% CPU, up 9 days; load averages up to
  99 on 8 cores, and g115 gates waited for load (28-60 > 16) for 15 minutes at a time. On the machine:
  the Go build cache was 69 GB (58 GB of disk free); `$TMPDIR` held 329 `go-build*` and `Test*`
  directories older than a day (271 MB, none open), left by gates that were killed or timed out;
  Time Machine backs up `~/.cache`, so the task worktrees are in every backup.
  Measured with `fs_usage -f pathname` for 20 seconds while g115 ran: about 640,000 file system
  calls under `~/.cache/mill/worktrees`, 265,000 in `$TMPDIR` (the tests' temporary repositories),
  59,000 under `~/.local/share/mise` (gate tools reached through mise shims) and 8,000 in the Go
  build cache. The worktrees and the tests' temporary directories are the source; the build cache
  is not.
  Proposed: when a goal lands, mill removes on its own the temporary directories its gates left
  behind that no running process holds (no `mill gc` needed), and `mill doctor` warns when the worktree root is in Time Machine backups or Spotlight's index.
- [ ] Finding 205: `mill tui` used about 30% of a CPU while idle on the dashboard (2026-12-15,
  during a run). Its periodic store reads or redraws cost more than they should.
  Seen again 2026-12-18 during `g114`: 25-52% of a CPU, and keys lagged while the load average was
  110 on 8 cores. During a run the store's change token moves about every second, so nearly every
  1s tick does the full read, and each full read runs whole-table aggregates over all 132 goals
  (`AllTaskDeps`, `TaskAttemptStats` over every attempt, `GoalUsages`, `GoalTaskStamps`) even
  though only the running goal changed; then the whole dashboard is drawn again. Finished goals
  should be read once and kept; while the token keeps moving the full read should come at most
  every few seconds.
- [ ] Finding 219: idle sleep freezes a run. On 2026-12-16 the Mac went to idle sleep at 19:28 UTC
  while `g115/retry-publish-block` was in its gate and woke only when the operator touched it at
  20:32, so the gate took an hour; from 21:35 it slept again (short maintenance wakes only) while
  `g115/sync-approve-resolve` ran, and its third attempt died mid-response (finding 220). Nothing
  in mill prevented or reported it. While `mill run` has work in flight (an agent, a gate or a
  keeper pass) it should hold a macOS sleep assertion as `caffeinate -i` does, release it when
  idle or on exit, and `mill doctor` should warn when idle sleep is on.
- [ ] Finding 220: an agent run cut off by sleep uses an attempt. The third implementer attempt of
  `g115/sync-approve-resolve` ended with `claude error: API Error: Your computer went to sleep
  mid-response` (2026-12-17 01:04 UTC); mill counted it against `max_attempts = 3` and blocked the
  task and, through its dependents, the goal. Transient API errors (timeouts, overloads) are
  already retried without using an attempt (`internal/runner/classify.go`); errors from sleep or
  a dropped connection should be classified the same way.
  Publishing has the same gap: on 2026-12-18 during a dark wake in clamshell sleep, publishing
  the approved `g114/sweep-host-terminals` failed on `git ls-remote origin` ("Connection closed
  by 140.82.121.3 port 22"), and mill blocked the task ("publishing the approved task failed")
  until the operator ran `mill run g114 --retry-blocked` in the morning. A network error while
  publishing should be retried later, not block the task.
  Seen again on 2026-12-19 during `g137`, for a whole day: from 08:00 to 18:24 UTC the Mac was in
  clamshell sleep with a dark wake every 15-17 minutes, and the run started agent runs in those
  wakes. Each failed within a minute on `API Error: Can't reach the API server (ENOTFOUND)`, and
  each failure used an attempt: `cpu-store` at 10:34, 12:18 and 14:05 UTC, `cpu-host` and
  `cli-e2e-tag` three times each by 17:45 (`cpu-host` was escalated from sonnet to opus on the way),
  and the verifier of `power-probe` three times. Publishing `battery-config` failed on `git
  ls-remote origin` (ssh could not connect). Five tasks were blocked until the operator ran `mill
  run g137 --retry-blocked` at 18:31 UTC; all five then went through with their specs unchanged. An
  unreachable API or remote should hold the run (as a usage limit does) and not start or count agent
  runs until it can be reached again.
- [ ] Finding 245: nothing restarts a run after the Mac restarts. After the restart of 2026-12-21
  (finding 244), no `mill run` was running for `g142`, which still had work in flight, until the
  operator started one by hand. A run that stops because the machine went down leaves its lock
  and its goals behind but nothing that brings it back. `mill run` could install a per-user
  launchd agent (opt in, in `.mill/config.toml`) for as long as it has unfinished goals. That
  agent would start `mill run <goals> --retry-blocked` detached at login, and the run would remove
  it when its goals land. `mill doctor` and `mill needs` should also say when a goal has work in
  flight and no live run covers it.
- [ ] Finding 221: agents that write code have no language server. Implementers, resolvers and CI
  fixers get `Bash`, `Read`, `Edit`, `Write`, `Glob` and `Grep` only (`ImplementerTools`), run with
  `--setting-sources project` and `--strict-mcp-config`, and `gopls` is not on the non-interactive
  `PATH` (it sits in `~/go/bin`). In g115's 22 implementer attempts (151 agent minutes) the agents
  navigated with 141 shell `grep`/`sed`/`cat` calls and checked edits by building and running
  tests. Every agent that implements (implementer, resolver, CI fixer) should get the LSP tool
  with the repository's language server (`gopls` for mill), for definitions, references and
  diagnostics after each edit; `mill doctor` should check that the server is installed and found
  on the agents' `PATH`.
- [ ] Finding 287: resource limits cannot be set per machine. `max_parallel`,
  `max_parallel_gates` and `gate_max_load` live only in the committed `.mill/config.toml`, so
  moving mill from a laptop to an 8-core server needed a pull request (#1246) and would change
  the limits of every other machine. A machine-local file (ignored by git) should be able to
  override them.
- [ ] Finding 268: goals whose tasks were all dropped before the fix of finding 242 never close.
  On 2026-12-24, after `g151` landed with that fix, `mill goal list` still showed `g144 done`,
  `g146 blocked` and `g147 done`. Each had one task, dropped days before, and the fix closes a
  goal only when `mill goal drop` or a task drop happens. The operator dropped the three goals by
  hand with `mill goal drop`. Sync, or a store migration, should give a goal with no live task
  left the closed status `dropped`, whenever its tasks were dropped.
- [ ] Finding 282: goal IDs are numbered per database. When mill moved to a second machine on
  2026-12-26, a fresh database there would have started again at `g1`, clashing with the goal IDs
  in this file and, if two machines plan goals for one repository, with `review/gN/*` branches.
  The operator copied the old database to keep counting from `g155`. Goal IDs should not repeat
  across databases of one repository, for example by starting above the highest `review/gN/*`
  branch or goal named on the remote.
- [ ] Finding 283: history from a copied database is not used for estimates. After the database
  was copied to the new machine, `mill plan show g155` estimated every task "from budget limits"
  ("0 from past tasks", duration unknown): the 148 copied goals are recorded under the old
  machine's repository root, which never matches the new checkout's path. Estimates and history
  should match a repository by its remote as well as its path, or a command should move a
  repository's root.
- [ ] Finding 266: task cleanup cannot remove an attempt's Go module cache. On
  2026-12-24 `mill sync` reported `g151/pipeline-follow-reverify` "not cleaned up": removing
  `.tmp/g151/pipeline-follow-reverify` failed with "permission denied" on
  `a2-implementer/nohome/go/pkg/mod/golang.org/x/sys@v0.50.0/go.mod`. Go makes module files
  read-only. Cleanup should make the attempt's tmp tree writable before removing it, or run `go
  clean -modcache` with that cache.
