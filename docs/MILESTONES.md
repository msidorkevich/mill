# mill: milestones

Requirement IDs refer to [REQUIREMENTS.md](REQUIREMENTS.md).

**The MVP is M0–M3**: planning, execution, review, publishing and merge detection, all from the
CLI. M4 makes parallel work safe at scale, M5 makes it pleasant to use, M6 connects forges, more
agent runners and Java + Gradle projects, M7 turns the TUI into a one-screen operator
dashboard, C5 brings reconciliation back to one path before more surface is added, C6 works
through the second-pass audit, M8 opens mill to other tools, M9 lets mill watch and steer
itself so the operator only decides, M10 makes a task show that its tests prove it, M11 makes
mill's own gate faster, and M12 makes every action a command in one queue, so that only
slots and inputs make work wait.

## Dogfood gate

The goal is to have mill build mill as early as possible. Only the **dogfood cut** (all of M0
plus a slice of M1) is written by hand. Every remaining requirement becomes a task file that
mill runs on its own repo.

### Dogfood cut (built by hand)

From M0:

- Go module, config loading, SQLite with a minimal schema (`tasks`, `attempts`, `events`).
- Runner interface, `fake` runner, `exec` host.

From M1:

- Worktree and branch per task.
- implement → gate → verify → retry with findings, capped at `max_attempts`.
- `claude` runner with `--json-schema` and `--max-budget-usd` only (the token limit comes later).
- Settings file per role: the verifier gets no Edit or Write, no role gets `git push`, no role
  can access `.mill/`.
- `mill task run --file task.json` and `mill task show <id>`.

**Done when:** a hand-written task on mill's own repo produces a verified branch you'd actually
merge.

### What's done by hand until mill can do it

| Normally provided by | During early dogfooding |
|---|---|
| Planner (M2) | write the task file yourself, using the same schema as one task in a plan |
| Graph and parallel tasks (M2) | run one task at a time |
| Review and publishing (M3) | `git diff main...mill/t/<task>`, then `git push` and open the PR yourself |
| Merge detection, restacking, keeper (M3–M4) | not needed with one PR at a time |
| TUI (M5) | `mill task show` plus the log files under `.mill/runs/` |

### Safety rules for working on mill with mill

1. **Run the installed binary, never the code under change.** `go install` to `~/go/bin/mill`
   (or similar), and update it only after merging. A broken branch can never break the running
   mill.
2. **Tests never touch the live `.mill/`.** Every test uses a temp dir and a temp repo. This
   rule applies from the first commit, because agents run mill's tests inside their worktrees.
3. **The gate is `go vet ./... && go test ./...`** in the task's worktree (plus `golangci-lint`
   if used).
4. **`.mill/runs/` is in `.gitignore`.**

### First tasks for mill to build itself

Pure code with clear acceptance criteria comes first:

1. **BG1 token limit:** read usage from stream-json and kill the worker on the limit. Testable
   with the fake runner.
2. **PL2–PL3:** plan schema and validator (cycles, overlapping `owns`, rule checks).
3. **`mill doctor`:** check the git version, `claude` login, config.
4. **GR1–GR5:** graph and scheduler. From here mill takes whole goals instead of single tasks.
5. Then M3, M4 and M5 in order. After M2, hand mill full goals such as "implement M3".

## M0. Foundations

- Repo skeleton, config loading (`.mill/config.toml`).
- SQLite schema and append-only event log.
- Runner interface and `fake` runner.
- Host interface and `exec` host.
- `mill init`, `mill doctor`.

**Requirements:** ST1–3, RN1–2, HO1–2, CL1 (partial), TS1
**Exit criterion:** CI green with zero tokens spent.

## M1. Single-task pipeline

- Worktree and branch preparation.
- Implement → gate → verify → retry with findings.
- `claude` runner with JSON schemas.
- Settings file per role, allowlisted environment.
- Per-attempt budget in USD and/or tokens (live usage from the stream, kill on limit), attempt
  cap, `budget_exceeded` handling.

**Requirements:** TP1–6, RN3, SE1, SE3, BG1, BG3, BG5–6
**Exit criterion:** a real task on a toy repo goes implement → gate fail → retry → verify pass;
an attempt with a deliberately low token limit is stopped and the task is blocked with the
reason.

## M2. Planner and graph

- Plan schema, planner call, validator, approval from the CLI.
- Scheduler with N parallel tasks and `owns` serialization.
- Branch base rules, including fan-in.
- Per-task and per-goal budgets.
- Crash recovery.

**Requirements:** PL1–6, GR1–6, GT2–3, BG2, TS3
**Exit criterion:** a goal becomes 3–8 tasks, all verified as local branches; killing and
restarting mill finishes with nothing duplicated.

## M3. Review, publish and merge detection

- Draft review from the CLI: approve / request changes / reject.
- Squash to one commit with trailers, push `review/<task>` with lease.
- Publish rules (gate, verifier, conflicts, stack and fan-in order).
- Branch-push allowlist (`review/*` only, never `main`).
- Merge detection after fetch; restack children after a merge.

**Requirements:** GT1, GT4–7, RV1–7, KP2–3, SE2, TS2 (merge cases)
**Exit criterion:** the full flow works against a local bare remote, with merges done by a test
script that plays the forge (merge commit, rebase, squash), and mill detects each one.

## M4. Keeper

- Reconcile loop with lazy rebasing.
- Conflict detection via `git merge-tree`, `git rerere`.
- Resolver agent and fixer agent.
- Combined check with bisect.

**Requirements:** KP1, KP4–8, TS2 (conflict cases)
**Exit criterion:** scenario tests with injected textual and semantic conflicts are resolved or
flagged correctly.

## M5. TUI and herdr

- Graph view, review queue, task detail, live log tail, key bindings.
- Optional herdr host.

**Requirements:** UI1–3, HO3–4
**Exit criterion:** the whole workflow works from the TUI, with and without herdr.

## M6. Extensions

- Hooks (`on_publish`, `on_update`, `status`) plus example GitHub and Bitbucket scripts outside
  the core: POSIX `sh` with `git`, `curl` and `jq` over the forges' REST APIs, no forge CLI.
  The scripts open one draft PR per published task (or update the open one), targeting the
  parent task's review branch so a stack reviews bottom-up, retarget it when the parent lands,
  and name the parent PR in the body. This is the first goal of M6: everything after it is
  reviewed through PRs the hook opens.
- External CI signal via the `status` hook (GitHub checks, Bitbucket Pipelines build statuses).
- `opencode` runner (any provider opencode supports) and `codex` runner. The runner is chosen per
  role, so the verifier can use a different provider than the implementer.
- Java + Gradle projects: a toolchain adapter for the check command, narrow test checks,
  failing-test triage from JUnit XML reports, added skipped tests, and Gradle caches and daemons
  across worktrees.
- `tmux` host: workers and gates in tmux windows, for operators who use plain tmux instead of
  herdr.
- Spend reports.

**Requirements:** HK1–4, KP9, RN4–5, TC1–4, HO5, BG4
**Exit criteria:**

- a stack of three tasks gets three PRs from the GitHub hook, each showing only its own commits,
  and merging them bottom-up lands all three with no compare links and zero forge code in the
  core; the same works on Bitbucket;
- a goal on a sample Java + Gradle repo runs from plan to published branches, with an `opencode`
  implementer and a `claude` verifier;
- a goal runs to verified with `--host tmux`, both inside a tmux session and from a plain
  terminal, and a killed mill leaves no tmux window open after the next run's recovery.

## Consolidation (after RN5, before the rest of M6)

M6 so far added hooks, CI signals, a tmux host and per-role runners; the keeper, gates and
integration checks grew per call site. Before codex (RN4), Java + Gradle (TC1–TC4) and M7, the
core is consolidated, in this order:

- **C1. Correctness and hygiene.** Gate slots record the holder's executable and command and
  are reclaimed like claims (a reused pid no longer leaks a slot); liveness checks batch `ps`;
  the syncer and the keeper share one set of helpers (claims, activity, publish options,
  blocking, preflight, one `lockWorktree`); `start_children_on` is validated at config load;
  small fixes (an ignored state-changing error, a misleading identifier, the busy-claim message
  naming the recovery, wrapper files named by host kind, `pipeline/keeper.go` renamed); stale
  notes in PROGRESS.md marked superseded; README notes the trade-off of a same-family verifier.
- **C2. One gate engine.** Slot acquisition, gate reuse, logs and triage live in
  `internal/gate` behind one entry point used by the pipeline, publish, keeper, syncer, merge
  check and combined check.
- **C3. One integration check.** The merge check (on verify) and the combined check (before
  publishing, in the keeper) share one engine for merging branches, running a command,
  re-running failures and naming the culprits; one republish path in `internal/publish`.
- **C4. Invariants and visibility.** A legal-transition table for task statuses in
  `internal/store`; spend reports (BG4) that include the keeper's cost (resolver and fixer
  attempts, restacks) per goal next to the implementer's; versioned `mill/<cmd>@1` JSON
  documents with tests that pin their fields.

**Exit criterion:** every gate and integration check runs through one engine each, the syncer
and the keeper share their helpers, a task status change outside the transition table is
refused, and `mill stats` shows what the keeper costs per goal.

## M7. Operator dashboard

Built after M6 and the consolidation milestone. The TUI becomes one screen an operator can watch without switching tabs:

- Three panes on one screen: every goal with its progress; the selected goal's tasks as a tree;
  and "Needs you", the items across all goals that wait for the operator, and nothing else.
- The task tree replaces today's lane graph (`git log --graph` style, unreadable with fan-in):
  redundant edges are dropped, each task hangs under the dependency it waits on longest, a task
  that gathers several sibling branches is drawn as a join below them, and a task's other
  dependencies are listed only while they are not yet verified, published or landed ("+ waits for
  X"); a dropped one is never listed.
- Colours carry status everywhere (done, running, blocked or failed, published, pending), and
  the selected task's dependency path is highlighted.
- The same tree is used by `mill goal graph` and `mill plan show`.

**Requirements:** UI4–UI8
**Exit criterion:** an operator runs a goal from plan to landed PRs watching only the dashboard:
every decision mill needs appears in "Needs you" with the key or command that resolves it, and
the tree shows at a glance what runs, what waits and on what.


## C5. One reconciler

Built after M7 and M8's event stream (CL3, the M7 exit trial), before the rest of M8. The
consolidation milestone closed every item of [REVIEW.md](REVIEW.md), but its two warnings are back.
Since the review the Go code grew from 78k to 155k lines, the README from 1,171 to 2,993 lines
and the config to 102 keys. Reconciliation is again the main source of bugs: 30 of findings
80–150 are about the keeper, sync, publishing, merges or the watch, and the operator found most
of them while merging. Each keeper pass runs `syncer.Sync` and then restacks and re-publishes
from a task list read before that sync (findings 144, 147). Three places ask the forge whether
a parent merged, and only sync's re-publish runs that check. The cost of small PRs moved from
tokens (the keeper's token share is about 0% since `g63`) to the operator's time, which nothing
measures. In this order:

- **C5.1. One reconcile pass.** A pass reads the state once, decides per task what to do
  (land, restack, gate, re-publish, block, wait), and right before each action checks the task
  again: its status, its head and its parents' forge state. Sync and the keeper's watch use this
  one pass; the keeper adds only the watch loop, the CI fixer and the combined check on top. One
  parent-merged check, in `internal/publish`, used by every push.
- **C5.2. A scenario harness for reconciliation.** Tests that play random orders of what the
  operator and the forge do against a fake forge: merges mid-pass, a child before its parent,
  several merges in one pass, CI red and green, pushes to master, restacks. After every step
  they check invariants:
  - no push to the branch of a landed task;
  - no published tree that differs from a gated one;
  - no blocked landed task;
  - every merged PR lands;
  - the watch never stops on a race.

  Events from `mill events` (CL3) are the harness's record.
- **C5.3. Operator interventions in `mill stats`.** Per goal: manual syncs, retries, spec
  edits, unblocks, drops, and runs or watches started by hand, next to tokens and USD, so the
  cost of small PRs stays visible where it now falls.
- **C5.4. A scope budget.**
  - A short README (what mill is, install, a quick start) with the operation guide and the
    reference in `docs/`.
  - An audit of every config key against the rule in REQUIREMENTS §4: a key stays only when
    every value it accepts works and users need more than one value. Single-value keys become
    constants; the others keep a default that covers most users.
  - A test that fails when a key is added without a default, load-time validation and
    documentation.
- **C5.5. The review closed.** `docs/REVIEW.md` notes for each action the goal that did it, and
  links this milestone for the warnings that came back.

**Exit criterion:**
- restacking and re-publishing run through one code path;
- the scenario harness passes a few hundred random orders, seeded and repeatable, with no
  invariant broken;
- `mill stats` shows operator interventions per goal;
- the README's quick start fits in a few hundred lines;
- every config key passes the audit.

## C6. The audit

Built after C5, before the rest of M8. [AUDIT.md](../AUDIT.md) (the second-pass audit, at commit
`40b6aa0`, 2026-12-05) was not worked through when C5 was planned. Checked again on 2026-12-09
at `df56f69`: of its bugs, only §4.10 is fixed and §4.7 mostly (finding 157, `g82`); C5 fixed
the structural items it overlapped (§5.6 and §6.1 through one reconcile pass, §5.12 through the
scope budget). Still open are a bug that deletes the review branch of an unmerged task (§4.1),
three that waste paid attempts at the end of the pipeline (§4.2, §4.3, §4.5), lost spend after a
crash (§4.8), role limits that only the claude runner honours (§5.1), and run logs that are
never pruned (§5.4; `.mill/runs` is 3.3 GB). In the audit's own order (§10):

- **C6.1. No deletion on a weak landing proof (§4.1).** A landing found only by a `Mill-Task:`
  trailer deletes nothing; the trailer search covers only commits after the task's published
  commit; every database gets a random repository id, written into the commit message as
  `Mill-Repo:`, and a trailer counts only when both lines match.
- **C6.2. The end of the pipeline (§4.2, §4.3, §4.5).** The merge check runs as a phase of its
  own before `verified`; an interrupt there blocks the task in that phase instead of failing it;
  a verifier run that gives no verdict re-runs the verifier alone, never the implementer.
- **C6.3. Small fixes (§4.4, §4.14, §4.15, §4.16, §4.17).** Conflict markers scanned with state,
  the fan-in restore with an uncancelled context, `--no-renames` and character classes in the
  owns check, a deny list instead of dropping every `GIT_*` variable, git 2.40 as the minimum.
- **C6.4. Clean worktrees and role limits (§4.6, §5.1).** After the gate and after the verifier
  the worktree is checked; a verifier that changed files does not count. The codex and opencode
  verifiers and planners run read-only, and a role does not start on a runner that cannot enforce
  its limits unless the config accepts that.
- **C6.5. Usage and errors (§4.7, §4.8, §4.9).** Recovery keeps recorded usage and parses each
  log with the runner that wrote it; limits and login errors are classified from structured
  fields and held per runner; a claim's subcommand matches as the subcommand, not as any word.
- **C6.6. State instead of events (§4.12, §5.3, §5.2).** A rejection and a hold are state that
  `--retry-blocked` leaves alone, with `mill task retry <id>` and `mill review reopen <id>`; a
  task that a fixer runs keeps the status it returns to.
- **C6.7. Retention (§5.4).** `mill gc` removes the run logs of landed and dropped tasks after a
  retention period and old gate results, and reports what it freed.

The remaining findings (§4.11, §4.13, §4.18, §5.5, §5.7–§5.9, §5.11, §5.13, §6.2, §7, §8) are
checked again after C6.7 and either planned or answered in AUDIT.md. Two of them change
defaults and wait for the operator's decision: `clean_on_land` (§5.10) and the gate rerun
(§5.9).

**Exit criterion:**
- every reproduction in AUDIT.md Appendix A is a regression test in the repository, named by
  the behaviour it covers, and passes;
- every finding in AUDIT.md §4–§6 names the goal that fixed it, or says why it stays.

## M8. Integration surface

Built after M7 and C5; its event stream (CL3) comes first, as the M7 exit trial, and its remaining items come after C6. Other tools can already attach to mill in five places: work goes in as files
(`mill task run --file`, `mill plan create`), hooks go out (`on_publish`, `on_update`, `status`),
state is readable as versioned `--json` documents, the gate runs any command, and git carries
`review/<task>` branches and `Mill-*` trailers. M8 closes the four gaps that still force a tool
to poll, to read the database, or to change Go code:

- **Hook events beyond publishing.** One `on_event` hook that receives a `mill/hook@1` document
  for the events an operator or a tool reacts to: a task was blocked, failed, verified or landed,
  and an item entered "Needs you". One key for all events, not one key per event. A notifier no
  longer polls `mill needs --json`.
- **Review comments in.** A `comments` hook event: the hook returns the unresolved review
  comments of a published task. mill shows them in "Needs you", and
  `mill review changes <id> --comments` sends the task back with them as findings. Comment text
  is untrusted, so no agent starts without that step. A human reviews in the forge; mill picks
  it up. The GitHub and Bitbucket example scripts implement it.
- **A command runner.** A runner kind defined only in config: an executable that gets the
  prompt, the role and the working directory and prints the answer and its usage as JSON. Any
  agent CLI becomes usable without a Go change. The runner declares whether it enforces the
  role's tool limits; mill refuses to run the verifier or the planner on one that does not,
  unless the config accepts that (see AUDIT.md §5.1).
- **An event stream.** `mill events [--follow] [--since <seq>] --json` prints the event log as
  versioned documents, so a dashboard or a bot mirrors task state without reading SQLite.
- **An operator guide.** `docs/WORKFLOW.md`, short: invest in a fast, deterministic gate first;
  write small tasks with precise `owns`; run `mill keep --watch` beside `mill run`; approve whole
  goals with `--ci-probe`; use `--wait-on-limit` with budgets for unattended runs; pick models
  from `mill stats`. It also shows one worked example for each seam above (an issue turned into a
  task file, a chat notifier, a comment round trip, a wrapped agent CLI).

**Requirements:** HK5–HK6, RN6, CL3, UI6 (review comments item). The operator guide is
documentation and has no requirement.
**Exit criteria:**

- a notifier configured as `on_event` posts once for each new "Needs you" item, with no polling;
- a comment left on a pull request appears in "Needs you", one command sends it to the
  implementer as a finding, and the fix is republished, without the operator typing the comment
  into mill;
- a goal runs to verified with a runner that exists only in `.mill/config.toml` (a script around
  an agent CLI), with zero changes to mill's Go code;
- an external script rebuilds the status of every task of a goal from `mill events --json` alone,
  and the result equals `mill goal show --json`.

## M9. Self-supervision

Built after M8. Until now the operator, often with an assistant, has done the work above the
goal by hand: noticing that a run stopped moving, checking that a landed goal did what it said,
choosing and writing the next goal, recording findings, and correcting the planner's model
choices. Each item below comes from that work in C6 (2026-12-08 to 2026-12-10). mill still
never merges, and every goal it proposes waits for the operator's approval.

- **A watchdog.** Every phase has a usual duration in `mill stats`. When a task, a gate, a
  keeper pass or a git command makes no progress for several times that duration, mill says so
  in "Needs you" and the dashboard: what it waits on (process, command, since when) and what to
  do. mill also watches the CI of the base branch, not only of its own pull requests. The
  stalls that were found by hand: a combined check the dashboard did not show (finding 157), a
  verified task waiting without a reason (158, 159), gates blamed on master for a missing
  command (160), and a `git fetch` hung for nine hours after the laptop slept (162); and master
  CI red for a day, noticed only by email.
- **Goal verification.** A plan states the goal's own acceptance criteria, not only each
  task's. After the last task of a goal is verified, a goal verifier checks the combined change
  against them; what is missing becomes a proposed follow-up task, not something an operator
  has to notice. Today a milestone's exit criteria are checked by a hand-run trial.
- **A backlog.** Milestones, their items and findings are data in the store, readable as
  versioned `--json` documents, and linked to the goals that addressed them. mill records the
  findings it detects itself (a flaky gate, a failed CI run, a stall). `mill next` proposes the
  next goal from the backlog, with the code locations it concerns and whether each item is
  still open, for the operator to approve or edit. docs/PROGRESS.md stops being the only record
  of what is open.
- **Issues from trackers.** Jira issues and GitHub issues become backlog items. As with forges,
  the tracker lives in a hook, not in mill's core: an `issues` query returns the open issues
  that match the hook's own filter (a JQL query, a label) as a versioned document, and mill adds
  new ones to the backlog with a link back to the issue. Example scripts for Jira and GitHub
  ship with mill. Issue text is untrusted, like review comments: an imported issue is only an
  item, and no agent works on it until the operator approves a goal made from it. When that
  goal lands, `on_event` lets the script comment on or close the issue.
- **Learning from history.** mill compares its model mapping with the outcomes in
  `mill stats` (escalations, attempts, cost per size, complexity and kind) and proposes changes
  with the numbers behind them. In C6 every docs task was moved from haiku to sonnet by hand.
  Findings that recur across tasks of a repository are summarised into a short file that the
  planner and implementer prompts include.

**Requirements:** written into REQUIREMENTS.md when M9 is planned, after M8's exit trial.
**Exit criteria:**

- each stall listed above, reproduced in a test, appears in "Needs you" with what it waits on,
  within a fixed multiple of the phase's usual duration, and master CI turning red
  appears there too;
- a goal whose tasks all pass but which misses one of its stated criteria gets a proposed
  follow-up task, with no operator reading the diff;
- the operator approves a goal proposed by `mill next` without writing its text, and a finding
  mill detected appears in the backlog without anyone writing it up;
- an issue created in Jira and one created on GitHub appear in the backlog through their example
  hook scripts, a goal made from each lands, and the script marks the issue done;
- after a run of goals, `mill stats` proposes a model mapping change backed by its numbers, and
  a finding that recurred in earlier tasks is in the prompts of later ones.

## M10. Test evidence

Built after M9. A green gate says that the tests pass, not that they prove the task. Of 158
failed verdicts up to 2026-12-15, very roughly a third were about missing or weak tests (a
keyword count), each found only because the verifier read closely. One prompt change and three
checks give it evidence instead, with no extra agent run:

- **The implementer works test-first.** Its prompt says only to add or update tests that prove
  each criterion, not when. It will say: for each criterion, write the test from the spec, see
  it fail for the expected reason, then implement. A test written after the code can end up
  describing what the code does, and the checks below cannot see that. mill cannot prove the
  order was followed, so this is an instruction, not a check. It is tried first, on its own, so
  its effect can be measured.
- **Every criterion names its proof.** The implementer reports, for each acceptance criterion,
  the tests that prove it, or why no test can (a docs change, for example). The gate fails when
  a criterion has neither, or when a named test does not exist or did not run. The verifier
  judges the reasons.
- **New tests run against the old code.** mill runs the named tests, with the task's test files,
  on the code the task started from. A test that passes there may prove nothing, so the verifier
  is told. It is not a gate failure: a test that pins existing behaviour rightly passes there. A
  test that does not compile there is reported as undecided, never as failing as expected.
- **Edits to existing tests are listed.** The verifier gets every existing test that the task
  changed or deleted, and fails each edit that the spec, the acceptance criteria or a request
  does not justify.

A separate agent that writes the failing tests before the implementer starts was considered and
deferred: 229 of 662 implement tasks edited an existing test, so locking the tests would block
legitimate work, and it adds agent runs to every task. If the share of failed verdicts about
missing or weak tests does not fall, it is tried next, on bug fixes first.

**Requirements:** written into REQUIREMENTS.md when M10 is planned.
**Exit criteria:**

- a task with a criterion that names no test and gives no reason fails the gate, and so does one
  that names a test that does not exist or did not run;
- a new test that also passes on the old code, and one that does not compile there, reach the
  verifier by name, each with its result;
- a changed or deleted existing test reaches the verifier by name, and an edit that nothing
  justifies fails the verdict;
- first-pass rate, cost per task and the share of failed verdicts about missing or weak tests are
  compared before and after the test-first prompt, and again after the three checks; the result
  decides whether the prompt stays and whether the separate test writer is tried.

## M11. A faster gate

This milestone is about mill's own gate, `make check`, and does not depend on M9 or M10. Over the
319 most recent gate logs up to 2026-12-15 the median test step took just under 7 minutes. Go's
test cache already picks the affected packages (typically 36 cached, 15 run), so a separate tool
for that would gain little. The time goes to packages that rerun without need, and to
`internal/cli`, which takes about 5.5 minutes and depends on nearly every package.

- **The cache works across worktrees.** Go's cache tracks a repository file that a test opens by
  its size and modification time, and a fresh worktree gives every file a new time. So a package
  whose tests walk the repository or read fixtures from disk reruns in every new worktree:
  `internal/cli`, `internal/gate` and `internal/testenv` ran in all 67 docs-only gates measured.
  The tests that scan the repository move to one small package that always runs, and fixtures
  are loaded with `go:embed`, which is tracked by content, from the package that owns them. This
  helps the gates that have no reason to run `internal/cli`, about 16% of them.
- **CI keeps running everything uncached.** It already does (`-count=1`), and stays the check on
  a cached result that is wrong.
- **Logic is tested in its own package.** Cases in `internal/cli` that test the keeper, sync or
  CI handling move to the package with that logic, and `internal/cli` keeps a few end-to-end
  tests per command. Splitting the end-to-end tests into more packages is not the plan: each
  would still depend on everything. `internal/cli` is not dropped from the gate either: 38 of 136
  failed `make check` runs failed only there.
- **Tests do not really wait.** The slowest 100 of about 740 `internal/cli` tests take 39% of its
  summed test time (one gate, 2026-12-15). They are profiled on a quiet machine first, to tell
  waiting from work; then waits are replaced by injected clocks and events.

**Requirements:** none; this changes mill's tests, not its behaviour.
**Exit criteria:**

- in a fresh worktree with a warm cache, the gate of a docs-only change runs only the
  repository-scanning package and the packages whose tests check the docs, and its test step
  takes under a minute;
- changing only the modification times of files makes no other package rerun;
- every case moved out of `internal/cli` is still covered in the package it moved to;
- the median time of `internal/cli` and of the test step is measured before and after on the same
  quiet machine, and recorded in PROGRESS.md.

## M12. One command queue

On 2026-12-29 most of the time between a merge and the next PR went to actions waiting behind
other actions, not to work. `mill run` and the keeper run one serial pass (`keeper.Pass`: fetch
and reconcile, restack and gate, the fixer, the publish queue, merge watching, hook retries, CI
polls, marking PRs ready, CI fixes and re-runs), and a goal request is taken only between passes.
So a combined check waiting for a gate slot held five restacks for 8 minutes (finding 348), PRs
whose combined check had passed stayed drafts behind keeper gates, a newly approved goal waited
4.5 minutes for a pass to end, and a dashboard `keep --watch` ran beside a new run for 25 minutes
because it could stop only between passes (finding 349). Task gates, gates after a restack and
combined probes are three code paths for one operation.

The design is a reconcile loop and a work queue (CQ1–CQ9): a fast pass decides and enqueues, and
commands run as soon as their slot class and their task allow. Only two classes load the machine
and have limits: agents (`max_parallel`) and gates (`max_parallel_gates`), together capped by
`max_in_flight`. Everything else (fetch, restack, publish, CI polls, marking ready, landing,
taking up a goal) needs no slot. An event-driven dispatcher was considered and not taken: forge
state has to be polled anyway, and a dispatcher that may miss an event needs a periodic sweep,
which is this pass.

The queue is built in steps, each a goal that mill runs on itself while it keeps working. **Each
step deletes the inline code it replaces**; no step leaves the old path as a fallback.

1. **The queue and gates (done).** The command table and its executor in `mill run`, the three slot
   classes, priority (CQ4) and start checks (CQ5), with one kind moved: the gate (CQ6). Task
   gates, keeper gates and combined probes become `gate <commit>` commands; the combined check
   holds no claims while its probes wait.
2. **The queue is visible (done).** The TUI dashboard gets a Running now pane to the right of the
   Tasks tree (the two panes split the width by how wide their rows are: each gets at least 30
   columns, and a short or empty Running now takes little room; below Tasks when the terminal is
   narrow). It
   is the queue: every running and queued command of every goal and repository, with kind, task,
   holder, elapsed time and, for a queued one, why it waits (CQ9); enter on a row opens the task.
   `mill watch` and `mill needs` read the queue too. From this step it shows everything mill is
   doing, not only what is already in the queue: next to the queue's commands (gates at first),
   the running agent attempts (implement, verify, fix, resolve), read from the attempts until step 3
   moves them into the queue, and operations started from the command line (`mill task rebase`,
   `mill task retry`) with the step they are in. Each task that waits gets one line saying on what:
   a combined check with the named tasks, a red base, a gate slot, its budget, or the operator. As
   the next steps move each kind into the queue, its rows come from the queue instead. Waits
   become data (CQ10): a kind and a reference, derived by one function, in place of the wait
   reason strings set in many places. A wait whose reference is gone is shown as a dead wait
   (for example "waits for a re-gate, but no gate is queued"), so it is seen at once; the re-run
   of a gate's failed tests is its own row.
3. **Agents.** Implement, verify, fix and resolve attempts become commands; starting a task is
   enqueueing its first attempt.
4. **Quick commands.** Fetch, landing, restack, publish and re-publish, marking ready, CI polls
   and re-runs, PR comments and hook retries become commands.
5. **The pass only decides.** `keeper.Pass` enqueues and returns; the run loop is the pass on its
   timer plus the executor, and takes up goals on every pass. The pass's catch-up logic (tasks gone
   stale during a pass, "again" passes, re-checks that a task landed while a fixer ran) goes.
   `mill keep --watch` goes (finding 349); `mill sync` and the other one-shot commands enqueue
   (CQ8). The pass decides from the stored state alone (CQ11): nothing a process remembered
   between passes decides anything, so a dead wait is decided again on the next pass. The
   decisions are written as pure functions of the stored state (state in, commands out), still in
   today's packages, so that M13 moves them instead of rewriting them.
6. **Blocks clear themselves.** Every block records a condition or a decision (CQ12). The
   blocks that today fall back to `operator` with no action get a condition: a gate that fails on
   the base tip, a publish refused because the re-gate failed on the base, a merge check whose
   failing test another task owns. The rest get a decision with a TUI key. A red base gets one
   fix goal, and the tasks it breaks wait for that goal (CQ13).

**Requirements:** CQ1–CQ13, KP0, KP8.
**Exit criteria:**

- a test with a gate slot busy for a long time shows that, meanwhile, a green PR of another task
  is marked ready, a merged PR is landed and its children restacked, and a newly approved goal
  starts, each within one pass;
- a queued combined probe holds no task's claim, and a probe and a task gate of the same tree run
  `check_cmd` once;
- the serial steps of `keeper.Pass` are gone from the code, and no command runs inside the pass;
- the TUI's Running now pane and `mill watch` list every running and queued command with why it
  waits, every running agent attempt and command-line operation, and for every waiting task what
  it waits on;
- a restart of `mill run` while commands are queued and running loses none and runs none twice;
- every wait is recorded as a kind and a reference, and a test over every wait kind shows that
  each reference is live or the next pass decides again: a task whose gate already ran but whose
  re-publish was never queued is re-published, and a green, combined-checked PR left a draft is
  marked ready, each within one pass;
- a test over every place that blocks a task shows that each block records a condition or a
  decision with an action, and a test with the base red shows one fix goal drafted and started,
  every task whose gate fails on that base tip held until the goal lands, and those tasks
  retried without an attempt once it does.

## M13. Pure core and state machines

Finishing g198 on 2026-12-31 took thirteen attempts of one task, and most of the time went to
finding problems late: in CI instead of the gate, after a restack instead of before it, and by an
operator instead of by mill. Decisions and effects are mixed: the keeper decides whether to
re-publish in the middle of running git, reading the forge and writing the store, so testing a
decision means setting all of them up. `internal/cli` holds 1,068 test functions, most of them
small end-to-end runs; one uncached run of the package starts about 115,000 git processes and
keeps 3 of 12 CPUs busy. Mill also stopped, again and again, in states nothing led out of: a task
held on a red base nobody re-ran, stacked tasks blocked behind a parent that was sent back, PRs
left as drafts waiting for a re-gate that was never queued.

The design is a pure core and an effect shell (CO1–CO3), with domain models as state machines
(CO4–CO6). The boundary is enforced by the build, so new code cannot put an effect into the
core. This milestone comes after M12: M12 step 5 leaves the pass's decisions as pure functions,
and M13 moves them first.

1. **The boundary.** `internal/core` and `internal/shell` exist, and `make check` runs the
   purity check (CO3). The command types the core returns and the shell carries out are defined.
   From this step all new decision code goes into the core. CLAUDE.md and the planner prompt
   state the rule and the test layers (TS4, TS5).
2. **Fixed values are types.** Every fixed value set becomes a named type (CO7), starting with
   the wait kind M12 step 2 stores as a string, then task, goal and command states, phases and
   command kinds, which the state machines of the next step need. The store and the JSON
   decoders reject unknown values, display text moves to methods, and `make check` runs the
   exhaustiveness check and the untyped-constant check.
3. **State machines.** Goal, task, attempt, review, command and combined check become core state
   machines with transition functions (CO4). `mill doctor` checks the stored state against them
   (CO5), and the test of CO6 runs in the gate.
4. **The pass's decisions move.** The pure decisions M12 step 5 left in the keeper and the
   scheduler move into the core; their tests move with them, and the end-to-end tests that only
   covered those decisions are deleted.
5. **The remaining decisions move, one area per goal:** the CI fix (unrelated failure, real
   failure or stale base), the combined check (next probe or verdict), the scheduler (what
   starts next), the pipeline attempt (re-run, triage, retry, block) and the planner's checks.
   Each goal deletes the shell code and the tests it replaces, and splits the commands it touches
   out of `internal/cli` into smaller packages.

**Requirements:** CO1–CO7, TS4, TS5.
**Exit criteria:**

- `make check` fails on a core package that imports an effectful package or calls an effectful
  function, directly or through another package;
- every fixed value set is a named type; the store rejects a stored value outside its set, and
  `make check` fails on a non-exhaustive `switch` over such a type and on an untyped string
  constant group in the store, the core or the shell;
- every domain model is a state machine whose illegal transitions return an error, and
  `mill doctor` names a stored record that breaks its machine or an invariant;
- the test of CO6 passes: every non-terminal state has an exit that needs no person, except
  waiting for a merge and the states that name the operator;
- the decisions of the keeper, the CI fix, the combined check, the scheduler and the pipeline
  attempt are core functions with unit tests, and the end-to-end tests cover only happy paths;
- an uncached run of the test suite is measured against the numbers recorded under finding 382.
