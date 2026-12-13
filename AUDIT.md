# mill: audit (second pass)

Audited at commit `40b6aa0` (master, 2026-12-05). About 43k lines of non-test Go, 19 schema
migrations, 90 config keys. This document replaces the first pass. What changed against it is
listed in Appendix B.

Every finding carries one of three marks:

- **[R]** reproduced with a throwaway test in a scratch copy of the repository (Appendix A).
- **[C]** confirmed by reading the code path end to end, not run.
- **[U]** inferred from the code, effect not verified.

## 1. Summary

Status: as of goal `g106`, every finding in §4 to §8 is closed by a named goal or stays open with
a reason, and each one ends with a status note. What stays: the `HOME`, setting-source and
credential-barrier points of §5.1 (they need a worker-sandboxing design), the CI-fix round count
and the model-escalation count of §5.7, the `publish.go:4` comment of §4.18, and the small items
of §8 and §5.12 listed there. The findings below are the state at the audit; the notes at the end
of each finding say what changed.

The structure is sound. All SQL is in `internal/store`, the status transition table is enforced,
errors name the next step, and `go build` and `go vet` are clean. Most P0/P1 items of the earlier
`docs/REVIEW.md` are fixed (§3).

The first pass said "no bug that silently loses work". That was wrong. One bug deletes an
unmerged review branch, and with it closes the pull request (§4.1). The rest are wrong decisions
at the edges: an interrupt that turns a verified task into a failed one, a verifier outage that
makes the implementer rewrite good code, a resolver that cannot succeed on some files, lost
spend after a crash, and guard rails that only one of the three runners honours.

The findings to act on first:

| # | Finding | Kind | Mark | § |
|---|---|---|---|---|
| 1 | A `Mill-Task:` trailer anywhere in the base history marks a task landed. Task ids repeat across databases. With the default `clean_on_land = "all"`, mill then deletes the worktree, the local branch and the remote review branch of an unmerged task | bug, data loss | R | 4.1 |
| 2 | Ctrl-C during the merge check marks an already verified task `failed`; the next run starts a new implementer attempt | bug | R | 4.2 |
| 3 | When the verifier run itself fails (API error, unusable answer), the implementer runs again with the finding "the verifier could not complete its review" | bug | R | 4.3 |
| 4 | A line `=======` counts as a conflict marker on its own, so a resolved Markdown or RST file is always rejected | bug | R | 4.4 |
| 5 | A task is `verified` before its merge check has run; children start on a head that may be reopened | bug | C | 4.5 |
| 6 | Nothing checks that the worktree is clean after the gate and the verifier; a verified task can hold uncommitted files, which blocks every later restack | bug | R | 4.6 |
| 7 | Role limits (read-only verifier, no shell) are honoured only by the claude runner. A codex verifier can write, an opencode verifier has a shell | security | C | 5.1 |
| 8 | A claim taken by `mill keep` for a dependent restack is recorded as `run`, so other mill processes judge it dead and may take the task | bug | R | 4.7 |
| 9 | Crash recovery overwrites the recorded spend of an attempt with zero | bug | R | 4.8 |
| 10 | Error text decides "login expired" and "rate limited" by substring (`auth`, `429`); either result stops every runner | bug | R | 4.9 |
| 11 | `--retry-blocked` puts rejected tasks and tasks on hold back to pending | bug | C | 4.12 |
| 12 | `.mill/runs` is 1.1 GB after two weeks; runs, events and gate results are never pruned | design | C | 5.4 |

## 2. Scope and method

**Read line by line:** `store` (all but the stats queries), `scheduler`, `pipeline`, `gitx`,
`syncer`, `keeper`, `restack`, `fanin`, `claimwork`, `publish`, `integrate`, `cleanup`,
`gate` (`check.go`, `gate.go`, `triage.go`, `globs.go`, most of `gotest.go`), `runner`
(`runner.go`, `byrole.go`, `files.go`, `roleperms.go`, `claude.go`, `codex.go`, `opencode.go`,
`stream.go`), `host` (`host.go`, `select.go`, `exec_unix.go`, `reap_unix.go`,
`procgroup_unix.go`), `taskspec`, `cistatus`, `prompt` (verifier prompt), the config defaults
and `DefaultTOML`, and in `cli`: `run.go`, `keep.go`, `watch.go`, `tui.go`, the review
commands, `task_rebase.go` and the crash-recovery path.

**Skimmed** (function lists, call sites, selected functions): the rest of `cli`, `tui`
(`runner.go` and `actions.go` read, the views not), `plan` (validation, ordering, globs),
`hook` (`run.go`, status parsing), `doctor` (git version check only), `gate/report.go`, the
tmux and herdr hosts and their wrapper, `store/stats.go`, `hooks/github/pr.sh`, the two CI
workflows, the Makefile.

**Not read:** `planner`, `prompt/resolver.go`, `needs`, `waves`, `graph`, `skiptest`, `price`,
`jsondoc`, `profile`, `schemacheck`, `hooks/bitbucket/pr.sh`, the TUI views. I report nothing
about these.

**Reproduction.** I copied the repository (without `.git` and `.mill`) to a scratch directory
and added test files named `zz_audit_test.go` to six packages. They use the existing test
helpers, temporary repositories and the fake runner; no agent, no network, and the repository's
own `.mill/` was never touched. The repository itself is unchanged apart from this file. The
scratch copy is temporary, so Appendix A describes each test well enough to write it again.

**Checks run:** `go build ./...` and `go vet ./...` (both clean). I did not run `make check`: no
repository code changed.

**Two findings I could not reproduce cheaply** and left at [C]: §4.13 (empty landing inside a
stack) and §4.14 (fan-in restore after Ctrl-C).

## 3. Status of the earlier review (`docs/REVIEW.md`)

Fixed: the transition table (A1), gate-slot pid reuse (4.1, migration 15), `ps` outside the
write transaction and batched (4.7), `start_children_on` validated at load (2.3), the busy error
that names the remedy (4.8), the ignored `SetTaskStatus` error (4.4), the `inProgress` name
(4.5), shared claim helpers (`internal/claimwork`), a shared restack engine (`internal/restack`),
a shared merge-and-run engine (`internal/integrate`), one `publish.Republish`.

Still open or only partly done:

- **Syncer and keeper still duplicate each other** (§6.1). The helpers moved to `claimwork` and
  `restack`. Goal `g104` made six of the copies one implementation in `internal/syncer`; the
  restack paths and `gateAndPublish` are still separate.
- **One gate engine** is closer (`gate.Check` with slot, reuse and triage), but the merge check
  uses it through a sentinel error (§5.5).
- **Scope.** The review asked for a freeze. The config is at 90 keys and the README at 2,262
  lines (§5.12).

I did not re-open the two decisions that review settled: one branch and one pull request per
task, and the mandatory independent verifier.

## 4. Bugs

Ordered by damage.

### 4.1 An unrelated commit marks a task landed, and mill deletes its branches (high) [R]

`landedBy` (`internal/syncer/syncer.go:803-838`) tries three proofs in order: the published
commit is an ancestor of the base, `git cherry` finds the same patch, or `gitx.FindTrailer`
(`syncer.go:830`, `gitx/gitx.go:634`) finds a commit whose message has the line
`Mill-Task: <id>`. The third search runs `git log --grep` over the **whole history** of the
base branch and checks nothing else about the commit.

Task ids are not unique outside one database. A goal task is `g<n>/<slug>`, and `<n>` restarts
at 1 in every new `.mill/mill.db`. A single task (`mill task run --file`) is the bare slug. A
new clone, a second developer, a second machine or a deleted `.mill` directory all start again
at `g1`. This repository's master holds 464 distinct `Mill-Task:` trailers.

Reproduced end to end through `syncer.Sync`: a task `t` is published as `review/t`; the remote
base has an unrelated commit whose message ends in `Mill-Task: t`. Result:

```
status=landed landed=[{TaskID:t Method:trailer ...}]
published commit in origin/main: false
worktree still exists: false; local branch exists: false; remote review branch exists: false
```

With the default `clean_on_land = "all"` (`config/config.go:552`), `cleanup.Task` removes the
worktree, runs `git branch -D`, and deletes the remote `review/<task>` branch. Deleting the
head branch closes the pull request. The work survives only in the reflog and on the forge.

The same function also decides for blocked tasks with a published commit
(`detectBlockedPublished`), for `LandIfMerged` (keeper, combined check) and for
`deletedReviewBranch`. A false landing spreads: children are rebased onto the base without the
parent's code, and `fanin.landing()` reads the old commit from the `task-landed` event as the
parent's landing point.

Fix, in order of value:

1. Give every database a random id at `mill init` and write it into the commit message
   (`Mill-Repo: <8 hex>`). Accept a trailer match only when both lines match. This is the only
   fix that also covers two developers who work at the same time.
2. Search only commits that are not reachable from the task's published commit
   (`<published_sha>..<upstream>`), never the whole history.
3. Do not delete anything on a trailer-only landing. Mark the task landed, keep the branches,
   and let `mill clean` remove them after the operator has seen it.

Fixed in goal `g85` (C6.1): all three. Every database has a repository id, published commits carry
`Mill-Repo:`, the trailer search covers only `<published>..<upstream>` and counts only this
repository's id or none, and a trailer-only landing keeps the branches until `mill clean`.

### 4.2 Ctrl-C during the merge check turns a verified task into a failed one (high) [R]

`Pipeline.verified` (`internal/pipeline/pipeline.go:658-672`) sets the status to `verified` and
then calls `mergeCheck`. When the context is cancelled while the check waits for a gate slot or
runs its commands, `mergeCheck` returns `merge check of <id> interrupted`
(`pipeline/mergecheck.go:238`, `:260`). `Pipeline.Run` treats every error the same way
(`pipeline.go:183-196`): the task becomes `failed` with the reason `mill error: ...`.

Reproduced:

```
status=failed phase="" reason="mill error: merge check of g1/b interrupted: context canceled"
```

A `task-verdict` event with `pass` exists at that point. On the next run the task does not
resume at the merge check: a new implementer attempt starts on code that already passed the
verifier. Every other interrupt in the pipeline blocks the task with the reason `interrupted`
and resumes at the right phase (`pipeline.go:277`, `:447`, `:489`). The existing test for this
path asserts only that an error is returned.

Fix: treat a cancelled merge check like the other interrupts. Together with §4.5 (the merge
check runs while the task is still `running`, phase `merge-check`), the interrupt blocks the
task in that phase and the next run repeats only the check.

Fixed in goal `g86` (C6.2): a cancelled merge check blocks the task `interrupted` in phase
`merge-check`, and the next run or `--retry-blocked` repeats only the check.

### 4.3 A failed verifier run sends the implementer back to work (high) [R]

When the verifier run ends with `StatusError`, or its answer cannot be parsed, the pipeline
records a finding and continues the loop (`pipeline.go:605-618`). The next iteration runs the
**implementer** with the finding `the verifier could not complete its review: <error>`.

Reproduced with a verifier that fails once with "API Error: 500":

```
outcome=verified agent runs in order=[implementer verifier implementer verifier] attempts=4
```

The implementer cannot fix an API error. It gets a paid attempt, may change code that was
fine, and the cap of `max_attempts` is used up by outages. Only `StatusTransient` re-runs the
verifier alone, and only the claude runner ever returns it (`runner/claude.go`). For codex and
opencode every hiccup of the verifier takes this path.

Fix: a verifier run that produced no verdict is a verifier retry, not a finding. Re-run the
verifier alone, with its own small cap, and then block the task in phase `verify` so that the
next run resumes there. Never start the implementer without a real finding.

Fixed in goal `g86` (C6.2): a verifier run with no verdict re-runs the verifier alone up to 2 more
times, then blocks the task in verify with a reason naming the error. The implementer is not
started for it.

### 4.4 The resolver cannot succeed on files with a `=======` line (medium) [R]

`isMarker` (`internal/gitx/gitx.go:1017`) treats a line that is exactly `=======` as a conflict
marker, with no `<<<<<<<` before it. `HasConflictMarkers` (`gitx.go:1073`) runs on resolved
files in `pipeline/prepare_resolve.go`, `pipeline/restack_dependents.go`, the keeper's resolve
step and `rerereMarkedFiles` (`gitx.go:889`).

Reproduced: a clean `README.md` containing `Install\n=======\n` is reported as marked.

Failure: a conflict in a Markdown or RST file with a setext heading whose underline is seven
characters long (`Install`, `License`, `Summary`, `Example`, `Testing`). The resolver resolves
it correctly, mill reports "conflict markers are left", restores the branch and blocks the
task. Every retry ends the same way, and rerere's resolution of such a file is never accepted.
The line does not have to be part of the conflict.

Fix: scan with state. `=======` and `>>>>>>>` count only after an unclosed `<<<<<<<`. Or ask
git: `git diff --check` reports leftover markers.

Fixed in goal `g87` (C6.3): the scan keeps state, so `=======` and `>>>>>>>` count only after an
unclosed `<<<<<<<`.

### 4.5 A task is visible as `verified` before its merge check finishes (medium) [C]

`Pipeline.verified` sets `verified` and only then runs `mergeCheck`, which waits for a gate
slot and runs commands, often for minutes. On failure it sends the task back to pending.

Failure: the scheduler polls every two seconds and treats a `verified` dependency as done. It
starts the children during the merge check. The parent is then reopened and gets a new head.
`restackDependents` does not repair this: it looks for a status event with the reason
`changes requested` (`restack_dependents.go:17`), and the merge check writes another reason.
The children stay on the old head until `mill sync` or `mill keep` runs. `mill review approve`
can publish the parent in the same window.

This needs `merge_check_cmd` or `merge_check_task_checks` to be set.

Fix: run the merge check while the task is `running` (a phase `merge-check`) and set `verified`
after it passes. The `verified → failed` transition, which exists only for this ordering
(`store/transitions.go:32`), can then go.

Fixed in goal `g86` (C6.2): the merge check runs in phase `merge-check` while the task is
`running`, the task becomes `verified` only after it passes, and `verified → failed` is removed.

### 4.6 A verified task can have a dirty worktree (medium) [R]

The pipeline commits the implementer's work, then runs the gate and the verifier in the same
worktree, and never looks at the worktree again.

Reproduced with a gate command that writes `coverage.out` and a verifier that edits a file:

```
outcome=verified; git status in its worktree: "M pkg/a.go\n?? coverage.out"
```

Consequences:

- The verified commit is not what the verifier last saw, if the verifier edited files.
- `restack.Preflight` and `publish.headTree` refuse a worktree with uncommitted changes, so the
  next restack blocks the task.
- If the task is sent back, `commitWorktree` commits the stray files as the implementer's work.

Gate commands that write into the tree are common (coverage files, generated code, lock
files). A verifier that writes is possible on codex and opencode (§5.1).

Fix: after the gate and after the verifier, run `git status --porcelain`. Files matched by
`ignored_paths` or `build_outputs` are removed. Anything else after the verifier is an error of
the verifier run ("the verifier modified files"): reset the worktree and do not accept the
verdict. Anything else after the gate is a finding for the implementer, or a config hint to add
the path to `build_outputs`.

Fixed in goal `g88` (C6.4): after the gate, `build_outputs` and `ignored_paths` are removed and any
other change fails the gate with a finding and resets the worktree. After the verifier, HEAD and the
worktree must be unchanged; otherwise mill resets, runs without a verdict, re-runs the verifier
alone and blocks the task in `verify`.

### 4.7 Claims taken under the wrong command name look dead (medium) [R]

A claim records the pid, the executable and the mill subcommand. Another process accepts the
claim as live only when `ps` shows that pid running that subcommand (`runsClaimer`,
`store/claims.go:525`).

`restackDepsClaimed` creates its claimer with a fixed name: `store.NewClaimer("run")`
(`pipeline/restack_dependents.go:197`). The same code runs under `mill keep`: the keeper's
fixers call `Pipeline.Run` (`keeper/keeper.go:1128`, `keeper/cifix.go:104`), which ends in
`verified` and `restackDependents`.

Reproduced at the function level:
`runsClaimer("/usr/local/bin/mill keep --watch", "/usr/local/bin/mill", "run")` is false.

Failure: `mill keep` fixes a task and restacks its dependent with the resolver agent. The claim
on the dependent says `run`, the process is `mill keep`. A concurrent `mill run`,
`mill review approve` or `mill task rebase` judges the claim dead, deletes it and works in the
same worktree while the resolver is still in it.

The matcher is also loose in the other direction: the subcommand matches as any word of the
command line, so `mill task show run` counts as `mill run` (reproduced). A reused pid can keep
a dead claim alive.

Fix: pass the claimer down from the command that owns the process (`Pipeline` already gets a
name from `newPipeline(env, "keep", ...)`). In `runsClaimer`, compare the first non-flag
arguments, as `millSubcommand` in `store/gateslots.go` does.

Fixed in two goals. Goal `g82` fixed the first half: the claimer name now comes from the command
that owns the process. Goal `g89` (C6.5) fixed the matcher: it compares the first non-flag
arguments, so `mill task show run` no longer counts as `mill run`.

### 4.8 Crash recovery zeroes the recorded spend of an attempt (medium) [R]

`RecoverInterrupted` (`internal/store/tasks.go:1013`) writes `prior + usage[id]` into every
abandoned attempt. For an attempt that is not in the map this is `prior + 0`, which overwrites
what `UpdateAttemptUsage` recorded while the attempt ran.

`interruptedUsage` (`internal/cli/task.go:361`) leaves an attempt out of the map when its log
path is empty, the file is gone, or the parsed usage is zero. It parses every log with
`runner.UsageFromStream`, the claude stream parser. A codex or opencode log gives zero.

Reproduced: an attempt with $1.25 and 59,000 tokens recorded; after `RecoverInterrupted` with an
empty map, the task's usage is $0.00 and 0 tokens.

Failure: mill is killed while an opencode implementer has spent 300k tokens. The next
`mill run` records the attempt as abandoned with zero cost. Task and goal budgets and
`mill stats` undercount. GR8 asks for the opposite.

Fix: leave the usage columns alone for attempts that are not in the map. Record the runner name
on the attempt row and parse each log with the parser of the runner that wrote it.

Fixed in goal `g89` (C6.5): `RecoverInterrupted` leaves the usage of an attempt that is not in the
map alone, and recovered usage is written only where it is higher than what was recorded. The attempt
row records its runner, and each log is parsed with the parser of that runner.

### 4.9 Substrings of error text stop the whole run (medium) [R]

The codex and opencode runners classify a failed run by searching the last 2,000 bytes of
stderr for substrings. Reproduced:

| Runner | Text | Result |
|---|---|---|
| opencode | `... cannot parse internal/author/list.go` | login expired (`auth`) |
| opencode | `... build failed after 4290ms` | rate limited (`429`) |
| codex | `... panic at worker.go:1429` | rate limited (`429`) |

The scheduler reacts to either result for the whole process. It keeps one `limit` for the run,
commented "the usage limit is account-wide" (`scheduler/scheduler.go:350`), and one `auth`
value; while either is set, nothing new starts. With per-role runners that is no longer true:
codex verifies, claude implements, codex reports a limit (real or misread), and claude stops
too. With `--wait-on-limit` the run sleeps until a reset time that may not exist.

Two related defects [C]:

- After the wait, the scheduler sets each rate-limited task to pending (`scheduler.go:489`). If
  the operator dropped one meanwhile, the transition is illegal and the run ends with an error.
- `pauseAuth` (`pipeline.go:1391`) names `p.Runner.Name()`. For a `ByRole` runner that is the
  default runner (`runner/byrole.go`), so the message "log in to X" can name the wrong tool.

The claude runner has a milder form: `transientTexts` contains the word `timeout`, so any
failed result that mentions a timeout counts as a transient API error.

Fix: classify from structured fields (exit code, the JSON error event, the HTTP status when the
runner reports one) and keep text matching for exact phrases with word boundaries. Keep limit
and auth state per runner name and hold back only the roles that use that runner.

Fixed in goal `g89` (C6.5): a failed run is classified from structured fields first (exit status,
JSON error type or code, HTTP status), then from exact whole-word phrases, so `4290ms`, `1429` and
`author` no longer match; the bare word `timeout` is not a claude transient error. Limit and login
holds are kept per runner name and hold only the tasks whose next role runs on that runner;
`--wait-on-limit` waits for the limited runner's reset, a task dropped during the wait is left
alone, and the login message names the runner of the failed role.

### 4.10 `prepare` holds the pipeline's git mutex while an agent runs (medium) [C]

`Pipeline.prepare` (`pipeline.go:903-904`) locks `p.gitMu` with `defer` for the whole function.
For a fan-in task it calls `mergeDependency`, which on a conflict runs the resolver agent. An
agent run can take up to `attempt_timeout` (30 minutes by default).

Failure: while the resolver runs, no other task can prepare, create a base worktree for gate
triage, or add a merge-check worktree. With `max_parallel = 4`, three tasks sit idle and still
hold their agent slots.

Fix: `gitx` already serialises worktree administration per repository and locks each worktree.
`gitMu` is probably redundant. Remove it, or release it before `mergeDependency`.

Fixed in goal `g96`: `gitMu` is removed. No pipeline mutex is held while the resolver agent runs,
so other tasks prepare, triage and add merge-check worktrees meanwhile.

### 4.11 Budgets overshoot under parallelism (medium) [C]

`checkBudgets` (`pipeline.go:1354`) reads the spend so far and starts the attempt if the rest
covers one attempt. Nothing is reserved, and the scheduler never checks budgets at all (BG2
says it does).

Failure: the goal budget has room for one attempt. Four tasks check at the same moment, all
pass, all run. The goal ends up to `(max_parallel - 1) × attempt budget` over its limit.

Fix: reserve in the scheduler, which already owns the agent slots, or do the check and a
`reserved` write in one store transaction.

Fixed in goal `g96`: `Store.StartAttemptInBudget` checks the task and goal budgets and starts the
attempt in one write transaction. Each running attempt reserves the limits it started with, less
what it used so far, and a new attempt must fit on top of what is spent and reserved. When only
other attempts' reservations stand in the way, the task releases its agent slot and waits in phase
`budget-wait` (`waiting for the goal budget: spent ... of ..., running attempts may use ...`) until
it fits or none of them runs. When nothing else runs, the task is blocked, and the reason begins
with what failed in the last attempt and ends with the config key that raises the limit. The
scheduler itself still does not check budgets; the pipeline does, before each agent starts.

### 4.12 `--retry-blocked` revives rejected tasks and tasks on hold (medium) [C]

`mill review reject` blocks a task with the reason `rejected: ...` and blocks its descendants
with `on hold: dependency <id> was rejected` (`store/review.go:90-136`). Both are ordinary
blocked tasks. `--retry-blocked` calls `ResetGoalTasks(goal, [blocked, failed], "", ...)`
(`scheduler/scheduler.go:439`): the empty `onlyReason` means every blocked task, whatever its
reason.

Failure: the operator rejects `g1/a` ("replaced by g43", the README's own example). Later a
usage limit pauses the goal, and the printed hint says `mill run g1 --retry-blocked`. That
command also puts `g1/a` and everything on hold behind it back to pending, and agents work on
a task a human rejected. `mill run --retry-blocked` without a goal does this for every goal
that is approved, running, blocked or done. The TUI's `r` key on one goal task runs
`mill run <goal> --retry-blocked` too (`tui/review.go:95`), so retrying one task retries the
whole goal.

Nothing else releases a hold. There is no command that says "un-reject this task".

A second, smaller hole [C]: `RejectTask` reads the descendants outside its transaction and can
block one that a live pipeline is running. `blocked → verified` is a legal transition, so the
pipeline later overwrites the hold.

Fix: store the rejection as state (a `held_by` column or a status of its own), make
`--retry-blocked` skip it, and add `mill review reopen <id>` (or let `review changes` on the
rejected task release the holds). Add `mill task retry <id>` for one task.

Fixed in goal `g90` (C6.6, first half): the rejection is stored as state (`held_by`, `return_status`),
`--retry-blocked` skips rejected and held tasks, `mill review reopen <id>` releases them and
`mill task retry <id>` retries one task; the dashboard `r` key uses it. `mill review reject` lists
descendants it skipped because they were running.

### 4.13 An empty task inside a stack drops the parent from its children (medium) [C]

`landEmpty` (`publish/publish.go:376`) marks a verified task `landed` when it has no net change
against its parent's published commit. The parent may be only published, not landed. No other
package treats this kind of landing specially.

Failure, by reading: A is published and unmerged. B depends on A and turns out empty, so B is
`landed`. C depends on B. For C, the dependency "landed", so sync rebases C onto the remote
base (`syncer.restack`: dependency landed and `br.Base` is its branch), and `stackOf` publishes
C against the base. A's commits are no longer under C. If C needs A's code, its gate turns red
and C is blocked with a misleading reason; if it does not, C's pull request no longer says that
it was built on A.

Fix: an empty task takes the place of its parent in the stack. Either mark it `landed` only
when the parent is landed, or keep it `verified`/"empty" and let children resolve their parent
through it.

Fixed in goal `g96`: a verified task with no net change lands as `empty` only when all its
dependencies have landed; until then it stays `verified` and approved, and publishing it is refused
with `<task> has no net change against <onto>; it lands when <parent> lands`. A child of an empty
task is published on the review branch of the nearest published ancestor (`review/A` in the
example), with that commit as its parent, and the `on_publish` document names that branch. After
the parent lands, the empty task lands and the child is restacked onto the base.

### 4.14 Ctrl-C during a fan-in restack leaves the worktree mid-merge (medium) [C]

`fanin.Restack` calls `restore(ctx, br)` on failure (`fanin/fanin.go:494`) with the same
context that was just cancelled, so the git commands of the restore fail at once.
`restack.Move` uses `context.WithoutCancel` for the same step.

Failure, by reading: the operator interrupts `mill sync` or `mill task rebase` while a fan-in
task is being merged. The worktree stays detached with a merge in progress. The next
`Preflight` blocks the task ("not a checkout of branch ...") and the operator must repair the
worktree by hand.

Fix: `restore(context.WithoutCancel(ctx), br)`.

Fixed in goal `g87` (C6.3): `fanin.Restack` restores with `context.WithoutCancel(ctx)`.

### 4.15 The owns check has three holes (low) [R, R, C]

- **Rename source hidden [R].** `gitx.ChangedFiles` (`gitx.go:142`) uses `-M` and returns only
  the new path of a rename. The owns check uses it; publish and the merge check use
  `ChangedPaths` (`gitx.go:528`, `--no-renames`). A task that moves `other/owned.go` into its
  own directory removes a file another task owns, and nothing reports it, even with
  `owns_policy = "enforce"`. Use `--no-renames` in both.
- **Character classes [R].** `isWild` (`plan/plan.go:601`) knows only `*` and `?`, while
  `MatchOwns` uses `path.Match`, which knows `[...]`. `GlobsOverlap("src/[ab].go", "src/a.go")`
  is false, so GR4 lets both tasks run at once. The doc comment says the function "never
  under-reports". Add `[` and `\` to `isWild`.
- **Dropped tasks still own files [C].** `siblingOwners` and `splitOutOfScope`
  (`pipeline/owns.go`) leave out only landed siblings. A dropped task still "owns" its files:
  a finding is marked out of scope and "left to" a task that will never run.

Related: `owns` may be empty and its patterns are not validated (`taskspec.ValidateFields`).
A task without `owns` never overlaps anything, so GR4 is only as good as the planner's lists.
A warning for an implement task without `owns` would cost nothing.

Fixed in goal `g87` (C6.3): `ChangedFiles` uses `--no-renames`, `isWild` knows `[` and `\`, and
`siblingOwners` and `splitOutOfScope` skip dropped siblings as well as landed ones.

### 4.16 mill's own git ignores the operator's `GIT_*` environment (low) [R]

`cleanEnv` (`gitx/gitx.go:49`) drops every variable that starts with `GIT_`. That is right for
`GIT_DIR` and `GIT_INDEX_FILE`. It also drops:

- `GIT_SSH_COMMAND`, `GIT_ASKPASS`, `GIT_CONFIG_GLOBAL`: an operator who authenticates through
  them can fetch and push by hand, but mill's fetch and push fail.
- `GIT_CONFIG_COUNT/KEY_n/VALUE_n`: the Makefile and `testenv.DisableGitMaintenance` set these
  to switch off `gc.auto` and `maintenance.auto`. For the git processes mill itself starts in
  tests they have no effect, so the detached-gc problem they were added for can still happen.

Fix: drop a deny list (`GIT_DIR`, `GIT_WORK_TREE`, `GIT_INDEX_FILE`, `GIT_OBJECT_DIRECTORY`,
`GIT_NAMESPACE`, `GIT_PREFIX`, ...) instead of the prefix. Pass `-c gc.auto=0
-c maintenance.auto=false` from `gitx.Command` itself.

Fixed in goal `g87` (C6.3): `cleanEnv` drops a deny list of `GIT_*` variables instead of the
prefix, and `gitx.Command` passes `-c gc.auto=0 -c maintenance.auto=false`.

### 4.17 `mill doctor` accepts a git that mill cannot use (low) [C]

`doctor.MinGit` is 2.38 (`doctor/doctor.go:55`, "merge-tree --write-tree"). `gitx.go:501` calls
`git merge-tree --write-tree --merge-base=<rev>`, an option that git added in 2.40. With git
2.38 or 2.39 the doctor reports OK and the first restack check fails with a usage error. Raise
`MinGit` to 2.40.

Fixed in goal `g87` (C6.3): `doctor.MinGit` is 2.40.

### 4.18 Smaller defects [C]

- **A pushed commit that was not recorded blocks the next publish.** `Publish` pushes, then
  writes the branch row, the status and the event in three calls (`publish.go:331-362`). If
  mill dies in between, the next `--force-with-lease` uses the old sha and git refuses. Nothing
  is pushed twice, but the operator is told someone else moved the branch. When the lease
  fails, read the remote sha; if that commit carries this task's trailers, adopt it.
- **An attempt stays `running` when its output file cannot be written.** `writeFile` runs
  before `FinishAttempt` and returns on error (`pipeline.go:1165`). Finish first.
- **One unreadable plan stops everything.** `restackGoal`, `keeper.goal` and `readyBranches`
  unmarshal `goals.plan` for every goal, landed ones included. One bad row fails every sync,
  keep and combined check. Skip landed goals and report the bad goal without aborting.
  Fixed in goal `g102`: this no longer applies to approved goals; after approval these readers use
  the task and dependency rows, so an unreadable `goals.plan` stops nothing (§5.11).
- **One failing task stops the CI poll.** `cistatus.Poll` returns on the first `GetBranch` or
  `hook.Build` error; tasks after it are not polled in that pass.
- **Merge detection skips some statuses.** Sync looks for a merge of published tasks, blocked
  tasks with a published commit and verified tasks. A `failed`, pending or running task whose
  published commit was merged is never landed (see §5.3).
- **Non-atomic writes.** `CreateTask`, `UpdateTaskSpec`, `MarkTaskCleaned`, `syncer.finish`
  and `Publish` change a row and append the event in separate calls.
- **Timestamps that fail to parse are ignored** in `GetTask`, `queryAttempts`, `scanClaim` and
  `GetBranch`; goals and events report them.
- **Byte slicing of text.** `pipeline.oneLine` (`pipeline.go:1516`) cuts at a byte offset and
  can split a UTF-8 character.
- **`restack.rebase` calls `time.Now` directly**; the rest of the code injects a clock.
- **The opencode prompt is an argv element.** The verifier prompt may hold a 150,000-byte diff
  plus the spec. It fits under macOS's argument limit today, but nothing checks it. Pass the
  prompt on stdin or in a file.
- **`execHandle.Wait`** (`host/exec_unix.go`) signals the process group after the leader was
  reaped and ignores the error. The window for a reused group id is tiny; checking that the
  group still has members closes it.
- **Stale comments.** `publish.go:4` says "The caller holds the run lock"; sync, keep and
  approve take claims and hold no run lock. `DefaultTOML` says `max_attempts` is "per task";
  it is per run (§5.7). The comment at `store/tasks.go:577` says the pipeline passes
  `RoleFixer`; nothing does.

Fixed in goal `g96`: a pushed commit that was not recorded (the next publish adopts mill's own
push, or pushes over it, and says so); an attempt that stays `running` (the attempt is finished
before the write error is returned); one unreadable plan (a landed goal is not read; sync and keep
skip the fan-in tasks of a goal with a bad plan and report each once, and the combined check leaves
its tasks out with `combined check: goal <id> has an unreadable plan: ...; its tasks are left
out`, unless the run names that goal or one of its tasks); one failing task stops the CI poll (the poll goes on and
reports one `CI status query:` line per failed task); timestamps that fail to parse (`GetTask`,
`queryAttempts`, `scanClaim` and `GetBranch` return an error naming the row); byte slicing of text
(`pipeline.oneLine` cuts at a character boundary).

Still open after `g96`, checked in the code: merge detection skips some statuses
(`syncer.detectMerge` looks at published, verified and blocked tasks only; a failed, pending or
running task whose published commit merged is not landed by it, although §5.3's note says merge
detection checks every task with a published commit); non-atomic writes (`CreateTask`,
`UpdateTaskSpec`, `MarkTaskCleaned` still change the row and append the event in separate calls);
`restack.rebase` calls `time.Now` (`restack.go:194`); the opencode prompt is still an argv element
(`runner/opencode.go:120`); `execHandle.Wait` still ignores the error of `KillGroup`; and the stale
comments (`publish.go:4`, `max_attempts` in `DefaultTOML`, the `RoleFixer` comment in
`store/tasks.go`).

Fixed in goal `g98`: merge detection by status (sync lands a merged published commit whatever the
status of the task, `failed`, pending and running included); non-atomic store writes (the row and
its event are written in one transaction); the opencode prompt (it is no longer an argv element);
`execHandle.Wait` (it checks that the process group still has members before it signals it, and
reports the error); the `restack.rebase` clock (it is injected).

Status of §4.18: the pushed commit, the `running` attempt, the CI poll, the timestamps and the
byte slicing were fixed in `g96`. The unreadable plan was fixed in `g96` and no longer applies to
approved goals since `g102`. Merge detection, the non-atomic writes, the `restack.rebase` clock,
the opencode prompt and `execHandle.Wait` were fixed in `g98`. Of the stale comments, the
`max_attempts` text in `DefaultTOML` says "per run" since `g97`, and the `RoleFixer` comment went
with `RoleFixer` in `g98`. The `publish.go:4` comment ("The caller holds the run lock") stays. No
goal recorded a fix or a decision for it, and it is a comment, not behaviour.

## 5. Design problems

### 5.1 Only one runner honours the role limits (high) [C]

The pipeline gives each role a tool list: the implementer `Bash, Read, Edit, Write, Glob, Grep`
and the verifier `Read, Glob, Grep` (`pipeline.go:37-38`). P2 rests on this: the verifier is
independent and read-only.

| Runner | What the verifier can actually do |
|---|---|
| claude | The tool list and the deny list from `runner/roleperms.go` apply. |
| codex | `Tools` is ignored. The run uses `--sandbox workspace-write` (`codex.go:57`); the config accepts only `workspace-write` and `danger-full-access`. The verifier and the planner can write files in the worktree. |
| opencode | The generated config always sets `bash: {"*": "allow"}`. The verifier has a shell. |

Using another provider for the verifier is the configuration the README recommends for
independence, and it is exactly the one in which the verifier is not read-only. §4.6 shows the
effect: a verifier edit is never noticed.

Even on claude the limits are guard rails, not a boundary (SE4 says so, the README should too):

- The deny list matches command prefixes. `git -C . push`, `/usr/bin/git push`,
  `sh -c 'git push'` and `env git commit` pass. `git stash`, `git cherry-pick`, `git revert`,
  `git am`, `git pull` and `git clean` are not listed.
- `.mill/` is denied for Read, Edit and Write, but Bash can read and write it, including
  `sqlite3 .mill/mill.db`. Other tasks' worktrees and the main checkout are not protected.
- Workers keep `HOME` (`host/host.go:51`), so `~/.ssh`, `~/.aws`, `~/.config/gh` and the git
  credential helper are reachable. The environment allow list keeps variables out, not files.
- The claude runner starts every role with `--setting-sources project` (`claude.go:179`). That
  loads `.claude/settings.json` and `CLAUDE.md` from the worktree, which the implementer of the
  same task may have just changed. The verifier then runs with hooks and instructions that come
  from the code under review. [U]: I did not test how the CLI merges these with `--settings`.

Suggested:

- Codex verifier and planner: `--sandbox read-only`. Opencode verifier: a config without bash
  and without edit. Refuse to start a role on a runner that cannot enforce its limits, unless a
  config key says the operator accepts that.
- After every verifier run, check that HEAD and the worktree are unchanged (§4.6). This catches
  all runners at once and is cheap.
- Treat a change under `.claude/`, to `CLAUDE.md`, `AGENTS.md`, `.mcp.json` or `opencode.json`
  as a mandatory finding unless the task owns the file.
- A real barrier for the worst case: push with a credential the workers cannot use (a deploy
  key passed only to mill's own `git push`), or run workers under `sandbox-exec`/`bwrap`.

Fixed in goal `g88` (C6.4): partly. Done: the codex verifier and planner run with
`--sandbox read-only`, the opencode verifier and planner deny `edit` and `bash`, and the
after-verifier check (§4.6) catches any change on every runner. Still open for the post-C6
re-check: the claude deny-list holes, `HOME`, the setting sources, the credential barrier and the
`.claude/CLAUDE.md` finding.

Fixed in goal `g98`: the deny list was extended with `git stash`, `git cherry-pick`, `git revert`,
`git am`, `git pull`, `git clean` and `sqlite3`, for the claude and the opencode runner. Still
open, on purpose: `HOME`, the setting sources and the credential barrier need their own design
(worker sandboxing), because the deny list is a guard rail and cannot contain them. The
change-under-`.claude` finding needs no new work: `owns` already covers it, since a task cannot
change a file it does not own.

Status of §5.1: the codex and opencode role limits and the after-verifier check were fixed in
`g88`, and the deny-list holes in `g98`. The `.claude`/`CLAUDE.md` finding is covered by `owns`.
`HOME`, the setting sources and the credential barrier stay open for a worker-sandboxing design,
as the `g98` note says.

### 5.2 The event log is used as state [C]

REQUIREMENTS calls `events` an append-only audit log. Many decisions read it back, parse JSON
or match strings:

- `Task.RestackBlockedFrom` comes from the latest `task-status` event, with a fallback that
  matches the reason prefix `"sync: restacking "`.
- `restackDepsOldHead` matches the reason `"changes requested"`, a string that must stay equal
  to one in `cli/review.go`.
- Resuming at the verifier reads the last blocked phase and the last `task-gate` event.
- The combined check's cache is the latest `combined-checked` event. The base a task was last
  published onto, the verifier summary in the commit message, the pull-request URL, the CI
  failure a fixer works on, the landing commit used by fan-in, findings, scope requests, skipped
  tests and model escalation all come from scanning events.
- `CreateGoal` reads `goal-deleted` events to avoid reusing an id.

Consequences: a renamed reason breaks behaviour with no compile error; every `GetTask` of a
blocked task costs an extra query; events can never be pruned (§5.4); a wrong event (§4.1)
keeps misleading later decisions. Event payloads are untyped maps written in about 35 places,
in two spellings (`leftover_killed`, `task-status`), often with an empty goal id, once with a
NULL goal id, and once with a dynamic key (`recordGate` writes `<phase>: true`).

Suggested: give state a column or a table (`tasks.restack_from`, `tasks.blocked_phase`,
`tasks.held_by`, `branches.published_onto`, `branches.pr_url`, a `findings` table), keep events
for the audit trail, and declare event kinds and payload structs in one file in
`internal/store`.

Fixed in goal `g91` (C6.6, second half): the state moved to columns and a table: the restack block
(`tasks.restack_from`), the blocked phase (`tasks.blocked_phase`), sent-back (`tasks.sent_back`),
the base a branch was published onto (`branches.published_onto`), the pull request URL
(`branches.pr_url`) and deleted goal ids (the `deleted_goals` table). Migrations backfill them from
events. These readers stay on events, as history: stats, findings lists, skipped tests, model
escalation, the combined-check cache, the CI failure a fixer reads, publish-hook failure detection
and the published-sha history.

### 5.3 `running` erases the status a task had [C]

A verified or published task becomes `running` when a fixer or CI fixer works on it. The former
status is stored nowhere. If mill is killed then, `RecoverInterrupted` sets the task to
`pending` and clears its approval. A published task with an open pull request drops back to the
start of the pipeline. While it is pending or running, sync does not look for its merge. A
fixer that fails on a published task leaves it blocked, and only a merge gets it out.

Suggested: store the status to return to and let recovery restore it. Run merge detection for
every task that has a `published_sha`.

Fixed in goal `g90` (C6.6, first half): a fixer stores the status to return to (`return_status`),
recovery restores it with the approval and published commit kept, and merge detection checks every
task with a published commit. §5.2 was fixed in goal `g91` (C6.6, second half).

### 5.4 Nothing is ever pruned [C]

- `.mill/runs` in this repository is **1.1 GB** after two weeks (90 entries). `mill clean`
  removes worktrees, branches and temporary directories, not run logs.
- `gate_results` has no delete at all: one row per passing tree, with the full result JSON.
- `events` cannot be deleted (triggers), and hook output tails are stored in it.
- `ScopeRequests` (`pipeline/requests.go`) sends every operator, merge-check and CI finding
  recorded since the last landing to every later implementer and verifier of the task. A
  finding that was fixed three attempts ago is still in the prompt.
- The scheduler reloads every approved, running, blocked and done goal with all its tasks every
  two seconds, one `GetTask` per task. Goals whose pull requests wait for a merge stay in that
  set for days.

Suggested: `mill gc` with a retention key: remove run directories of landed and dropped tasks
after N days, delete old gate results, report what was freed. Load the schedule with two
queries. Mark a scope request as addressed when a verdict passes.

Fixed in goal `g92` (C6.7): `mill gc` removes the run logs of landed and dropped tasks, the plan logs
of settled goals, old combined checks (the newest stays) and gate results that passed before the
cutoff. It keeps anything a live claim or a running `mill run` holds, and it never follows a symlink.
The retention is `gc_retention_days` (default 14), or `--older-than` for one run; `--dry-run` lists
without removing. An operator or merge-check request is no longer sent once a verdict passed on an
attempt that started after it was recorded; CI findings are still retired by restack, rebase or
publish, and the store keeps every request. On the scheduler: the poll did one `GetTask` per task
before this change; it now loads goals, tasks and dependencies in a fixed number of queries. Events
and backups are unchanged.

### 5.5 Too many coordination mechanisms [C]

Counted: the run lock (fcntl), task claims (table, liveness by `ps`), gate slots (table),
agent slots (in memory), `pipeline.gitMu`, the per-repository fetch/push mutex plus
`mill-git.lock`, the worktree-administration mutex plus `mill-worktrees.lock`, the per-worktree
mutex plus `mill-worktree.lock`, and `Stack.pub`. Each exists for a reason found the hard way
and is commented well. Together they are hard to reason about. §4.10 is two of them
overlapping, §4.7 is the claim liveness rule failing, and the scheduler's overlap check
(`overlapsRunning`) sees only the tasks of its own process, not a fixer that `mill keep` runs.

Two places bend an API to fit:

- The merge check takes a gate slot by calling `gate.Check` with an `OnAcquired` callback that
  does all the work and returns a sentinel error, then unpicks a joined error by index
  (`pipeline/mergecheck.go`). `gate.Slot` should offer `With(ctx, fn)`.
- `AddGoalTask` (`store/goals.go:312`, four regular expressions over warning text) and
  `keeper.stepRouter` (parses the first word of each log line as a task id, and swaps
  `Pipeline.Out` for the length of a goal) recover structure from formatted strings. Return
  structured values and format at the edge.

Fixed in goal `g99`: the two bent APIs and the warning regexes. The merge check holds its gate
slot with `gate.WithSlot(ctx, slot, load, fn)` (`internal/gate/slot.go`); `Check` shares its
`hold` helper, and the sentinel error and the index-based unpicking are gone. The pipeline hands
each progress line to the keeper together with the task id, so `keeper.stepRouter.progress` takes
the id and no longer parses the first word of a line. `plan` returns its warnings as values
(`Plan.WarningValues`, `OwnsOverlapWarningValues`, `TestOverlapWarningValues`), and `AddGoalTask`
uses the values instead of four regular expressions over text; `Plan.Warnings` formats them at
the edge. The rest of §5.5 stays as a description and is not changed: the many coordination
mechanisms and locks, the values carried in `context.Context`, and the claim that the combined
check holds every ready task for the whole bisect.

`context.Context` also carries the agent slot, the attempt origin, the git lookup cache and the
ownership of a worktree lock. A function's behaviour then depends on values no signature
shows. §4.14 is this kind of bug.

The combined check claims every ready task for the whole bisect, which can be many gate runs.
During that time `mill run` and `mill review approve` see those tasks as busy.

Status of §5.5: the two bent APIs and the warning regexes were fixed in `g99`. The coordination
mechanisms, the values carried in `context.Context` and the combined check's claims stay as a
description and are not changed, as the `g99` note says.

### 5.6 Sync is eager, keep is lazy, and keep runs sync first [C]

KP4 says: rebase only on a real conflict or before publishing. `syncer.restack` restacks a
single-dependency task whenever the dependency's head differs from the task's base. The keeper
applies the lazy rule, but a keeper pass starts with a full sync, so the lazy rule only ever
reaches tasks without dependencies. Either change KP4 for stacked tasks (eager is simpler and
publish needs it anyway) or make sync lazy. Today the code and the requirement disagree, and
two walkers implement two policies with two engines (§6.1).

Fixed in goal `g106`: the requirement changed, not the code. `docs/REQUIREMENTS.md` KP4 now says
stacked tasks are restacked eagerly when their parent's head moves, because publishing needs it
anyway, and tasks without dependencies are rebased lazily. The sync and the keeper already do this;
the two engines were merged in §6.1 (goals `g104`, `g105`).

### 5.7 The attempt cap and the retry loop do not bound what they claim to [C]

- `max_attempts` is per run: `for n := prev+1; n <= prev+MaxAttempts` (`pipeline.go:264`).
  Each `--retry-blocked`, each keeper fix and each CI fix gets a fresh set. BG3 calls the cap
  hard and per task, and `DefaultTOML` says "per task".

  Decision in goal `g97`: the operator chose to keep the attempt cap per run. BG3 and the
  `max_attempts` text in `DefaultTOML` now say so.
- With `ci_fix = true` (off by default), every CI failure at a new published head starts a new
  `Pipeline.Run`. There is no count of CI-fix rounds; only the budgets end the loop.

  Stays, by the operator's choice: there is no round cap. `ci_fix` is off by default and the
  budgets bound the loop.
- A retry that changes nothing asks the verifier again. The "no changes" check compares the
  head with the task's start, not with the previous attempt's head (`pipeline.go:368`). The
  gate result is reused and the verifier runs on the same diff. A verifier that is not
  deterministic may pass what it failed a minute ago.

  Fixed in goal `g106`: a retry whose tree equals the tree of the last failed verdict skips the
  verifier and records the finding `attempt N changed nothing since the last failed verdict`.
- Model escalation counts attempt numbers that have findings, including operator and CI
  findings recorded at `prev+1` (`pipeline/models.go`).

  Stays, by the operator's choice: such findings also mean the task needs a stronger model.

Suggested: count attempts per task since the last human action (approve, changes, edit), cap
CI-fix rounds with a key, and when the tree equals the tree of the last failed verdict, record
"attempt N changed nothing" and stop instead of asking again.

Status of §5.7: the cap stays per run (`g97`); a retry that changes nothing skips the verifier
(`g106`); the CI-fix round cap and the model-escalation count stay, for the reasons above.

### 5.8 "All findings are out of scope" passes the task [C]

`splitOutOfScope` drops verifier findings that point at a file another task owns and passes the
task when nothing else is left. A finding "this change breaks the caller in `other/file.go:40`"
points at the other task's file, though the cause is in this task. There is a test for this
behaviour, so it is a decision, not an accident.

Fixed in goal `g97`: a task whose findings are all out of scope shows in "Needs you" with an
out-of-scope entry (see docs/GUIDE.md), so the operator decides.

Suggested: keep the split, but show such a task in "Needs you" instead of verifying it, or ask
the verifier to say for each finding whether the fix belongs in this task's diff.

Status of §5.8: fixed in goal `g97`. The split stays, and a task whose findings are all out of
scope goes to "Needs you" for the operator to decide.

### 5.9 The gate can pass what it should not [C]

- **`gate_rerun = true` is the default.** A command that fails and then passes is called flaky
  and the gate passes. A task that introduces an intermittent failure passes with the
  probability of that failure not repeating. The verifier is told about the flaky command,
  which helps only if it reads the test. Suggested: accept a rerun pass only for tests that
  also fail intermittently on the base, which `gate_check_base` can already tell.

  Fixed in goal `g95`: a flaky command no longer passes the task gate. The task is blocked
  without using an attempt, and mill proposes the fix as a draft goal. A flaky publish, sync or
  keep gate holds the task.
- **The cache key is too narrow.** A pass is reused for the same tree and the same commands
  (`store.GateFingerprint`). `gate_env`, `test_reports` and the toolchain version are not in
  the key. A pass recorded before a Go upgrade is reused forever. Add the gate environment and
  a maximum age.

  Fixed in goal `g97`: the reuse key now includes `check_cmd`, the task checks, `gate_env` and
  `test_reports`, and a pass older than 7 days is not reused.
- **`integrate.rerunFailing`** finds failing tests only by parsing Go test output; triage uses
  the structured reports. The two can disagree for any non-Go project.

  Fixed in goal `g97`: the narrowed rerun takes the failing tests from the test reports.

Status of §5.9: all three bullets are fixed: the flaky pass in `g95`, and the cache key and the
narrowed rerun in `g97`.

### 5.10 Automatic deletion rests on a heuristic [C]

`clean_on_land = "all"` is the default, and it deletes a remote branch as soon as any of three
landing proofs holds. The first two (ancestor, patch id) are proofs. The third (§4.1) is a
text match. Even with §4.1 fixed, deleting remote refs by default is a strong choice for a tool
whose P7 says the checkout is the operator's. The forge already deletes merged head branches if
asked to. Suggested default: `local`, and never delete the remote branch on a trailer-only
landing.

Decision in goal `g97`: the operator keeps `clean_on_land = "all"` as the default, because it
is already a key.

Status of §5.10: the default stays `all` by the operator's decision (`g97`). The trailer-only
landing was fixed in `g85` (§4.1): it marks the task landed and deletes no branch.

### 5.11 The plan is stored twice [C]

A goal's plan lives as JSON in `goals.plan` and as rows in `tasks` and `deps`. `AddGoalTask`,
`UpdateGoalTaskSpec` and `AddTaskDeps` rewrite both. The syncer, the keeper and publish read
the JSON for task order and the deepest parent; everything else reads the rows. Dropping a task
changes only the row. Make the rows the truth after approval (add an `ordinal` column) and
keep the JSON as the approved original. That also removes the "one bad plan" failure of §4.18.

Fixed in goal `g102`: after approval the `tasks` and `deps` rows are the truth and `goals.plan`
stays the approved original; it is no longer rewritten by `AddGoalTask`, `UpdateGoalTaskSpec` or
`AddTaskDeps`. The syncer, the keeper, publish and `mill plan show` of a non-draft goal read the
rows, so an unreadable plan no longer stops an approved goal (§4.18).

### 5.12 Scope keeps growing [C]

- 90 TOML keys. REQUIREMENTS §4 has the rule "a proposal to add a config key says which
  existing one it replaces"; the count says the rule is not applied. `build_outputs` and
  `ignored_paths` are two keys for nearly the same thing.
- README: 2,262 lines. Split it: a 200-line README (what it is, install, the happy path) and
  `docs/` pages per topic, with the config reference generated from the struct.
- `docs/PROGRESS.md`: 2,426 lines. It is a changelog; git already is one.
- Three roles are named, four exist in code: `RoleFixer` is compared against in several places
  but no attempt is ever started with it. Delete it or use it.

  Fixed in goal `g98`: `RoleFixer` was removed.
- `run`, `sync`, `keep`, `task rebase`, `review approve` each do part of "bring the task graph
  up to date". Many error messages end in "run `mill sync` or `mill keep`". That is the user
  doing the scheduler's work (see §9, item 3).

Status of §5.12: `RoleFixer` was removed in goal `g98`. The README is 111 lines and the config keys
went from 97 to 89 in C5.4 (`docs/PROGRESS.md`). The rest stays: no goal changed the length of
`docs/PROGRESS.md`, the rule that a new key replaces one, or the commands that bring the task graph
up to date.

### 5.13 What mill writes into the commit message [C]

The squashed commit (`publish.go:862-905`) contains `Cost: $x.xx over n attempt(s)`, the
verifier's summary, and the acceptance list with **every** box ticked, whatever the verifier
said about each criterion. Cost in a public history is a choice the operator should make with
a key. Ticked boxes that nobody checked individually claim more than mill knows. Print the
criteria as a plain list, or tick only what the verdict names as met.

Fixed in goal `g97`: `commit_message` and `pr_description` are templates; a template without
the cost line drops it. mill always appends the `Mill-*` trailers.

## 6. Redundancy

### 6.1 Restacking exists in four places

- `syncer` without a pipeline replays commits with `gitx.ReplayOnto`; with a pipeline it calls
  `restack.Move` with the resolver. `mill task rebase` has both branches again
  (`cli/task_rebase.go:235-360`).
- `keeper` calls `restack.Move` with `Verify: false` and then runs its own gate and verify in
  `gateAndPublish`; the syncer calls it with `Verify: true`. The same check is implemented
  twice (`restack.check` and the keeper's branch).
- `pipeline/restack_dependents.go` is a third caller with its own claim handling (§4.7), and it
  does **not** re-verify a dependent that the resolver agent changed. The keeper does.
- Fan-in tasks go through `fanin.Restack` from three callers.

Fixed in goal `g104`: partly. `moveFailed`, `unchanged`, `failedParent`, `republish`,
`deletedReviewBranch` and the restore-status step (`syncer.settle` / `keeper.restoreStatus`) now
have one implementation in `internal/syncer`, used by both, with the prefixes and the advice passed
in. Three differences were resolved toward the more careful copy: the keeper's
`deletedReviewBranch` now marks a task landed when its published commit reached the base; the
keeper's `republish` now leaves a task published when the parent check cannot decide; and both
`moveFailed` copies check `Gone` first. The goal walkers the audit names (`restackSteps`,
`goalSteps`) no longer exist: the syncer and the keeper already share one reconcile pass
(`internal/reconcile`).

Fixed in goal `g105`: partly, the single restack engine. `restack.Move` without a pipeline now
serves the sync without a pipeline and `mill task rebase` without the resolver (`--no-resolve`),
so the first bullet's two-branch code is gone and `gitx.ReplayOnto` is deleted.
`pipeline/restack_dependents.go` re-gates and re-verifies a dependent the resolver changed, as the
keeper does (§4.7 and the third bullet). Behaviour changes: both paths now get rerere and the
stale `index.lock` cleanup; the sync's conflict reason changed from `sync: restacking onto <base>
(<sha>) conflicts in <files>; the branch is unchanged. ...` to `sync: moving onto <base> (<sha>)
failed at <step> in <files>: <detail>; the branch is unchanged; run `mill keep` or `mill run
--retry-blocked` to try again`; and `mill task rebase` may now also record a `task-restacked`
event if that task did so. Left as they are: the `fanin.Restack` callers, which restack several
dependencies by merging them again rather than moving one branch, a shape `restack.Move` does not
cover; and the keeper's `gateAndPublish` (fixer, verifier after the resolver, CI deferral), which
carries keeper-only steps around the move that the syncer does not have.

Fixed in goal `g106`: the `RestackGate` that `pipeline/restack_dependents.go` used for the
re-gate of the third bullet was a package variable that `internal/publish` set in an `init()`.
It is now a field of `pipeline.Pipeline`, set where the Pipeline is built (`internal/cli/task.go`),
and the `init()` is deleted. With the field nil, a dependent the resolver changed is not recorded
as checked.

Copies between `syncer` and `keeper`: the goal walkers (`restackSteps`, `goalSteps`),
`moveFailed`, `unchanged`, `settle`, `gateAndPublish`, `republish`, `deletedReviewBranch`,
`failedParent`.

Suggested end state: one reconciler package with one walker and one "target of a task"
function. "sync" is that reconciler without agents, "keep" the same with a pipeline,
`task rebase` the same for one task. The `Options.Pipeline != nil` switch in the syncer
already points that way. Do this after §5.3, because restoring the former status is where the
copies differ most.

Status of §6.1: the copies between `syncer` and `keeper` were merged in `g104`, the single restack
engine and the re-verify of the third bullet came in `g105`, and the `RestackGate` `init()` was
replaced by a `Pipeline` field in `g106`. The `fanin.Restack` callers and the keeper's
`gateAndPublish` stay as they are, for the reasons in the `g105` note: fan-in merges several
dependencies again, which `restack.Move` does not cover, and `gateAndPublish` carries keeper-only
steps.

### 6.2 Smaller duplicates

- `rebaseInProgress` three times (`gitx`, `keeper`, `restack`); the restore-after-failure logic
  three times (`keeper.restoreLocked`, `restack.restoreLocked`, `fanin.restore`), one of them
  with the context bug of §4.14.

  Fixed in goal `g99`: one `gitx.RebaseInProgress`; one restore, in
  `internal/restack/restore`, which `restack` and `fanin` call (`keeper` calls `restack.Restore`).
- Two glob matchers with `**`: `plan.MatchOwns` and `gate/globs.go`. One has the character
  class bug (§4.15), the other does not.

  Fixed in goal `g99`: one matcher, `internal/globx` (`Match`, `Overlap`, `HasWildcard`); `plan`
  and `gate` delegate to it.
- `oneLine` in five packages (some truncate, some do not), `short(sha)` in four,
  `gitPathExists` in two, `nonEmpty` in two.

  Fixed in goal `g99`: the new package `internal/strx` (`OneLine`, `OneLineMax`, `Short`,
  `ShortN`, `NonEmpty`) holds the first, second and fourth; `gitx.GitPathExists` is the one
  path-exists helper.
- Three flock loops: `flockGit`, `flockFile` and the run lock.

  Fixed in goal `g99`: `flockGit` and `flockFile` share one loop, `gitx.flockExclusive`
  (`internal/gitx/flock.go`). The run lock stays separate in `internal/runlock`, unchanged.
- `insertGoalTaskTx`, `CreateTask`, `UpdateTaskSpec` and `UpdateGoalTaskSpec` each marshal the
  same three JSON lists and spell out the column list.

  Fixed in goal `g99`: `store.specColumns` (`internal/store/tasks.go`) writes the lists and the
  column list once, and all four functions use it.
- Go-specific names in a gate that claims to be language-neutral: `GoTests`,
  `GoTestComparison`, `goTestFinding`, `gate/gotest.go`.

  Fixed in goal `g99`: `GoTestComparison` is now `gate.TestComparison`, and `compareTests`,
  `disjointTests` and the triage finding use neutral names. `gate/gotest.go` and its `GoTest*`
  functions keep their names because they parse the `go test` format.

Status of §6.2: every bullet was fixed in goal `g99`. The run lock stays separate in
`internal/runlock`, and `gate/gotest.go` keeps its Go names because it parses `go test` output.

## 7. Requirements that the code does not meet

- **GT7** (state can be rebuilt from git alone): no command, no code. Implement `mill rebuild`
  from branches and trailers or move it to non-goals. With a repository id in the trailers
  (§4.1) a rebuild becomes safe.
  Closed in goal `g97`: GT7 moved to the non-goals; the database is the state and git trailers
  only prove landing.
- **P2** (independent, read-only verifier): true only on the claude runner (§5.1).
  Fixed in goal `g88` for the codex and opencode verifier (read-only modes, and the
  after-verifier check of §4.6) and in `g98` for the claude deny-list holes. `HOME`, the setting
  sources and the credential barrier stay open for a worker-sandboxing design (§5.1).
- **BG2** says the scheduler enforces budgets before dispatch; the pipeline does, per attempt,
  without a reservation (§4.11).
  Fixed in goal `g96`: running attempts reserve what is left of their limit (§4.11).
- **BG3** calls the attempt cap hard and per task; it is per run (§5.7).
  Decided in goal `g97`: BG3 says the cap is per run.
- **GR4** (tasks with overlapping files do not run together) holds only within one process and
  only as far as `owns` is filled in and free of character classes (§4.15, §5.5).
  Fixed in goal `g87` for character classes (§4.15). The rest of §5.5 stays a description (`g99`).
- **GR8** (spend is never lost): lost on crash recovery (§4.8) and when the output file cannot
  be written (§4.18).
  Fixed in goal `g89` for crash recovery (§4.8) and in `g96` for the output file (§4.18).
- **KP4** (lazy rebasing) is not what sync does (§5.6).
  Closed in goal `g106`: the requirement changed. KP4 says stacked tasks are restacked eagerly and
  independent tasks are rebased lazily.
- **TC1/TC3** call mill language-neutral; the triage path has Go names and `integrate` parses
  only Go output (§5.9).
  Partly fixed: the gate names are neutral since goal `g99` (§6.2), and goal `g97` changed the
  gate reuse key and the narrowed rerun (§5.9).
- **CL1** lists `task skip|cancel` and `keeper`; the code has `task drop` and `keep`.
  Fixed in goal `g106`: `docs/REQUIREMENTS.md` CL1 now lists `task show|retry|drop` and `keep`.

## 8. Smaller improvements

- Suppress git hooks in one place. Rebases set `core.hooksPath=/dev/null`; commits and merges
  use `--no-verify`, which still runs `post-commit`, `post-merge` and `post-checkout` hooks of
  the user's repository inside mill's worktrees. `push --no-verify` skips `pre-push`, which is
  where Git LFS uploads objects [U].
  Fixed in goal `g98`: one place (`gitx.hooksOff`) switches hooks off for every mill git command except a push; the push runs the repository's `pre-push` hook, so Git LFS uploads. The `--no-verify` on push was removed.
- `gitx.Fetch` uses `--prune`, which deletes remote-tracking refs in the operator's
  repository. Say so in the README or fetch into `refs/mill/remotes/*`.
  Stays (goal `g98`): `--prune` is kept and `docs/GUIDE.md` says so.
- `Preflight` blocks a task when a human added a commit to its branch. A message that names
  `mill review changes` (or the adopt command of §9) would be kinder than "recorded head
  differs".
  Fixed in goal `g98`: the message names the first commit added by hand and the commands to keep it (`mill task retry`) or drop it (`git reset`, then `mill task rebase`). `--prune` of the fetch stays; GUIDE.md says so.
- `gate.tail` reads the whole log into memory to return 40 lines. Seek from the end.
  Fixed in goal `g98`: `gate.tail` reads from the end of the file.
- `ApprovedTasks` is cubic in the number of approved tasks. A Kahn ordering is shorter.
  Fixed in goal `g98`: `ApprovedTasks` no longer is cubic.
- Index `events(kind, seq)`; `LatestEvent` scans the table.
  Fixed in goal `g98`: the index exists.
- Record the runner name on each attempt row. Recovery, stats and the run log all guess it.
  Stays: small, and not a correctness problem.
- `GateAtHead.OnWait` writes task status rows while it waits for a slot, which adds
  `task-status` events that are not status changes.
  Stays: small, and not a correctness problem.
- `recordPair` (`keeper/combined.go:746`) writes a reason onto verified and published tasks;
  check that a later green combined check clears it.
  Fixed in goal `g98`: a green combined check clears the reason.
- The scheduler leaves a goal `running` when mill dies by SIGKILL. Recovery could set goals
  with no running task back to `approved`.
  Fixed in goal `g98`: recovery sets a goal with no running task back to `approved`.
- Gate slots are polled without a queue, so a waiter can starve under load.
  Stays: small, and not a correctness problem.
- Add `git stash`, `git cherry-pick`, `git revert`, `git am`, `git pull`, `git clean` and
  `sqlite3` to the denied commands, knowing it stays a guard rail.
  Fixed in goal `g98`: the seven entries are on the deny list (see §5.1).
- `cistatus.Poll`, `watch` and several CLI paths call `time.Now` where a clock is injected
  elsewhere; harmless, but it makes those paths harder to test.
  Stays: small, and not a correctness problem.

## 9. Future features worth considering

Ordered by how directly they follow from what the code already has.

1. **`mill gc` and retention** (§5.4). Small, and the disk numbers already ask for it.
2. **A repository id and `mill rebuild`** (§4.1, GT7). Write task state as git notes or under
   `refs/mill/*`. A second operator, a second machine and a lost database then get the same
   answer, and the id-reuse problem is gone for good.
3. **One reconciler.** `mill up`: the scheduler plus a keeper pass on a timer. Most "run
   `mill sync` or `mill keep`" messages become unnecessary (§5.12, §6.1).
4. **Per-task retry and reopen.** `mill task retry <id>` and `mill review reopen <id>`
   (§4.12). Today the only tool is the whole-goal `--retry-blocked`.
5. **Sandboxed workers** (§5.1). Network off for the verifier and the gate, read-only outside
   the worktree. `sandbox-exec` on macOS and `bwrap` on Linux need no container runtime, so
   this fits the "no containers for now" non-goal.
6. **Fallback runner.** When one runner is rate limited or its login expired, run the role on
   a configured second runner instead of pausing everything (follows §4.9).
7. **Review comments as findings.** The `status` hook already reads the forge. A `comments`
   event that returns unresolved review comments could feed `mill review changes`, so a human
   reviews in the forge and mill picks the comments up.
8. **Verifier quality numbers.** Per verifier model: how often a human rejected or requested
   changes on a task it passed, and how often a second run on the same diff disagreed. That
   says whether the verifier earns its cost.
9. **Budget forecast at plan approval.** `store/stats.go` already has cost by size, complexity
   and model. Show "about $X (p50) to $Y (p90)" in `mill plan show`.
10. **Adopt manual commits.** `mill task adopt <id>` records commits a human added to a task
    branch, runs the gate and keeps the verdict open. Small hand fixes become cheap.
11. **Notifications.** An `on_needs_you` hook, fired when an item enters "Needs you".
12. **Dry run.** `mill run --dry-run`: what would start, in which order, with which model and
    budget. The scheduler is deterministic, so this is mostly a formatter.
13. **Feedback into planning.** Rejection reasons and repeated verifier findings per
    repository, summarised into a short file that the planner and implementer prompts include.

## 10. Suggested order

1. **§4.1.** Stop deleting on trailer-only landings today (a few lines), then add the
   repository id.
2. **§4.2, §4.3, §4.5 together.** One change to the end of the pipeline: the merge check runs
   in its own phase before `verified`, an interrupt blocks instead of failing, and a verifier
   run without a verdict retries the verifier.
3. **§4.4, §4.14, §4.17, §4.16.** Each is a few lines.
4. **§4.6 and §5.1.** The clean-worktree check after gate and verifier, then read-only modes
   for the codex and opencode verifier.
5. **§4.7, §4.8, §4.9.** Claimer passed down; recovery keeps recorded usage; classification by
   structure and limits per runner.
6. **§4.12 and §5.3 with §5.2.** One migration that adds the state columns (`held_by`,
   `restack_from`, former status, `published_onto`), then delete the event parsing.
7. **§5.4.** `mill gc`.
8. **§6.1.** Fold syncer, keeper and `task rebase` into one reconciler.
9. §4.10, §4.11, §4.13, §4.15 and the rest.

## Appendix A: reproductions

All tests were named `TestAudit...` in files `zz_audit_test.go` inside a scratch copy at
`/private/tmp/claude-501/s/445424548496/scratchpad/millcopy` (temporary; not in the
repository). Each passes when the bug is present. The last column names the regression test in the
repository (goal `g99`, task `appendix-a-regression-tests`); it fails if the bug comes back.
Two rows (§4.6, §4.7) had no matching test and got one in `regressions_test.go`; the other ten
were already covered. The task reported no findings: all twelve tests pass, so none of the bugs
reproduces any more.

| § | Package | Test | Setup | Observed | Regression test |
|---|---|---|---|---|---|
| 4.1 | `syncer` | `TestAuditTrailerOfAnotherDatabaseLandsUnmergedTask` | Task `t` published as `review/t`; an unrelated commit with `Mill-Task: t` on the remote base; `clean_on_land = "all"`; `Sync` | Landed by `trailer`; published commit not in `origin/main`; worktree, local branch and remote `review/t` gone | `TestSyncDoesNotLandOnUnrelatedTrailerInBaseHistory` |
| 4.1 | `gitx` | `TestAuditFindTrailerSearchesWholeHistory` | Trailer in the root commit, many commits later | Found | `TestFindTrailerIgnoresCommitsBeforeRangeStart` |
| 4.2 | `pipeline` | `TestAuditInterruptDuringMergeCheck` | Context cancelled while the merge check runs | `failed`, reason `mill error: merge check of g1/b interrupted: context canceled`; a pass verdict event exists | `TestMergeCheckInterruptBlocksAndResumesAtMergeCheck` |
| 4.3 | `pipeline` | `TestAuditVerifierErrorRunsImplementerAgain` | Fake verifier fails once with "API Error: 500" | Runs: implementer, verifier, implementer, verifier | `TestVerifierErrorRerunsVerifierAlone` |
| 4.4 | `gitx` | `TestAuditMarkersFlagSetextHeading` | Committed `README.md` with `Install\n=======\n` | `HasConflictMarkers` returns `[README.md]` | `TestConflictMarkersIgnoreSetextUnderline` |
| 4.6 | `pipeline` | `TestAuditVerifiedWithDirtyWorktree` | `check_cmd` writes `coverage.out`; fake verifier edits `pkg/a.go` | `verified`; `git status`: `M pkg/a.go`, `?? coverage.out` | `TestVerifiedTaskWorktreeIsCleanAfterWritingGateAndEditingVerifier` |
| 4.7 | `store` | `TestAuditClaimLiveness` | `runsClaimer("/usr/local/bin/mill keep --watch", ..., "run")` and `("mill task show run", "mill", "run")` | false; true | `TestClaimOfRunRoleInsideMillKeepIsAliveAndTaskShowIsNotRun` |
| 4.8 | `store` | `TestAuditRecoveryZeroesLiveUsage` | `UpdateAttemptUsage` with $1.25, then `RecoverInterrupted` with an empty map | Task usage $0.00, 0 tokens | `TestRecoverInterruptedWithoutRecoveredUsageKeepsRecordedSpend` |
| 4.9 | `runner` | `TestAuditErrorTextClassifiedAsAuthOrLimit` | The three texts in §4.9 | auth, rate limited, rate limited | `TestClassifyAuditTextsAreOrdinaryErrors` |
| 4.15 | `gitx` | `TestAuditChangedFilesHidesRenameSource` | `git mv other/owned.go mine/owned.go` | `ChangedFiles`: `[mine/owned.go]`; `ChangedPaths`: both | `TestChangedFilesReportsBothPathsOfRename` |
| 4.15 | `plan` | `TestAuditOverlapMissesCharacterClass` | `src/[ab].go` and `src/a.go` | `MatchOwns` true for both, `GlobsOverlap` false | `TestGlobsOverlapBracketClass` |
| 4.16 | `gitx` | `TestAuditCleanEnvDropsGitConfigEnv` | `GIT_CONFIG_COUNT/KEY/VALUE`, `GIT_SSH_COMMAND` set | Not in the environment of mill's git | `TestGitChildReceivesSSHCommand` |

## Appendix B: changes against the first pass

- **New, reproduced:** §4.2, §4.3, §4.6, §4.7 (the keeper case), §4.9 (the codex and opencode
  classification), §4.16.
- **New, by reading:** §4.12, §4.13, §4.14, §4.17, §5.7 (CI-fix loop), §5.9 (`gate_rerun`),
  §5.10, §5.13, the per-runner table in §5.1.
- **Raised:** §4.1 from "branch left open with work mill calls landed" to "remote review branch
  deleted". The first pass missed that `clean_on_land = "all"` deletes the remote branch, and
  its summary sentence about no lost work was wrong.
- **Now reproduced** instead of read: §4.1, §4.4, §4.8, both owns findings in §4.15.
- **Withdrawn:** "`AddGoalTask` hard-codes 12 as the task limit". The code is
  `max(len(tasks), 12)`, an awkward way to say "no limit", not a defect.
- **Moved:** "out-of-scope findings pass the task" from a bug to a design decision (§5.8); a
  test pins the behaviour.
- **Checked and fine:** the TUI runs every action as a `mill` subprocess, so its claims carry
  the right command name. The CLI commands create claimers with their real names.
  `FindTrailer` matches whole lines, so `g1/a` does not match `g1/ab`. The verifier prompt
  caps the diff at 150,000 bytes. No package outside `store` writes SQL.
