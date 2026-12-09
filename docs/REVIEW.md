# mill: design and code review

Reviewed at commit `6096293` (~78k LOC Go, 323 files, 1,367 tests, M0–M5 done, M6 in progress).
Method: read of REQUIREMENTS.md, README.md, and the source of `store`, `pipeline`, `scheduler`,
`syncer`, `keeper`, `publish`, `runner`, `host`, `gitx`, `cli`, `config`, CI and hooks.

Each item carries a **resolution** agreed with the maintainer and, where relevant, an action.
Actions are collected in §7 with priorities.

**Overall verdict.** Unusually well-engineered for a solo project. The risks are not code
quality but scope, the cost of the (upheld) stacked-branch design, and copy-paste drift between
the syncer and the keeper.

---

## 1. Architecture — accepted

The bones are right:

- **Layering.** `store` (SQLite, all state changes) → `gitx`/`gate`/`runner`/`host` (mechanisms)
  → `pipeline` (one task) → `scheduler` (many tasks) → `syncer`/`keeper`/`publish`
  (reconciliation) → `cli`/`tui` (surface). State changes really do go through `internal/store`
  only, per the repo rule.
- **Determinism.** Scheduling, gating, retries and git are code. LLMs exist only inside
  implementer/verifier/resolver/fixer roles behind `runner.Runner`. The fake runner +
  bare-remote strategy (P8) keeps the whole suite offline at zero tokens.
- **Concurrency primitives.** The fcntl run lock handles both classic fcntl traps and comments
  them (`internal/runlock/runlock.go:1-10`). Claims detect pid reuse via executable+command
  (`internal/store/claims.go:256-294`). The herdr/tmux wrapper protocol (pid/rc/exit files,
  atomic `.tmp`+`mv`, outer wrapper survives a group kill) is meticulous
  (`internal/host/wrapper_unix.go:159-231`). Crash recovery records abandoned-attempt usage
  from raw stream files (GR8).
- **Migrations.** Append-only, additive vs non-additive tracked, `schema_min_reader` lets an
  older binary open or refuse a newer DB correctly (`internal/store/migrations.go:213-259`).
- **Dependency discipline** matches the repo rules: sqlite, toml, bubbletea/lipgloss/bubbles only.

Two improvements survive the review:

- **A1. Guard the task state machine in the store.** `SetTaskStatus` is a bare UPDATE
  (`internal/store/tasks.go:199`); GR5's state machine is enforced only by caller discipline,
  and side effects (approval clearing is wired only to `TaskPending`) are easy to miss.
  Add a legal-transition table in `internal/store`, reject illegal transitions, keep the event
  log as the audit trail.
- **A2. Version the `--json` outputs explicitly.** `internal/cli` (5,718 LOC, 17 files)
  composes rather than duplicates domain logic, which saves it, but the JSON shapes live in
  each command's encoder. CL2 promises stable schemas; nothing pins them. Define one
  `mill/<cmd>@1` document struct per command in a single place, with tests that pin the field
  set, as `mill/hook@1` and `mill/status@1` already do.
- Minor: move `ExitNotVerified = 4` from `internal/cli/task.go:35` into the exit-code block in
  `internal/cli/cli.go:28-33`.

---

## 2. Design decisions

### 2.1 One branch + one PR per task — **upheld (reviewer concern rejected)**

Reviewer concern: everything in KP (lazy rebasing, rerere, resolver, fixer, combined check,
approval queue) exists only because tasks are separate branches on a moving `main`, and the
stacked-PR workflow imposes choreography on the human (bottom-up merges, forge branch-deletion
settings, retarget races).

**Resolution: rejected.** PRs are reviewed by humans, so they should be as small and as atomic
as possible. Per-task branches are not an implementation accident; they are the product's core
value — reviewable, independently mergeable units of agent work. The keeper is the price of
that property, and it is worth paying.

What survives of the concern:

- **Measure the price.** `mill stats` should report keeper cost (resolver + fixer attempts,
  tokens, USD, and restack count) per goal, next to implementer cost, so the tax of small PRs
  stays visible and can be contained. Today there is no such telemetry.
- **It raises the criticality of syncer/keeper.** This is now unambiguously the most important
  code in the repo; the duplication in §3.1 is therefore P0, not cosmetic.

### 2.2 Feature scope exceeds what the control plane can stay simple under — **accepted; improvement plan below**

The README is 1,171 lines; sections like "When the fixer keeps an approval" show combinatorial
pain (approval queue × fixer × restack × `restack_gate=ci` × `ci_fix`). Each feature is
reasonable; the sum needs active management. Plan:

1. **Freeze new surface after M6.** Insert a consolidation milestone before M7/RN4/RN5: burn
   down §3.1, §4.1, A1, A2 first. Use the REQUIREMENTS "Non-goals" list actively — add to it
   (new forges, new hosts, new toolchains) instead of only removing from it.
2. **One gate engine.** Gates currently run from the pipeline, publish, keeper, syncer, merge
   check, combined check, triage re-run and base check, with slot acquisition, reuse and logging
   re-implemented per call site (`pipeline.gateInSlot`, `keeper.gateAtHead`, publish's gate
   path, syncer's). Move slot acquisition + reuse + logs + triage into `internal/gate` behind
   one entry point used by every caller. This removes both code and an entire class of
   "which path gated this head?" questions.
3. **One integration check, two triggers.** `merge_check_cmd` (merge a verified task with its
   directory-sharing siblings, run a command) and the combined check (merge all ready branches
   onto the base, run the gate, bisect on red) are two implementations of "merge branches
   together and run a command". Unify the merge + gate + flaky-rerun + culprit-attribution
   machinery into one engine with two trigger points (on-verify, pre-publish/keeper).
4. **Prefer convention over configuration.** No new config key without two genuinely supported
   values and a default that covers most users. Prune or hard-code single-value options
   (see 2.3). New policies must say which existing policy they replace, not only what they add.
5. **Push optional behavior to the edges.** Forge specifics already live in hooks; keep new
   optional behavior there or in toolchain adapters rather than in the core state machine.

### 2.3 Premature config surface — **accepted; fix below**

`start_children_on` accepts `"published"` per GR2 but is rejected at runtime
(`internal/cli/run.go:65-67`) with a stale justification, "(publishing does not exist)", false
since M3.

Fix:

1. Validate `start_children_on` in `config.Load`: only `"verified"` is supported today; reject
   anything else at load with `start_children_on = "published" is not supported yet; use
   "verified"`. Remove the runtime check in `run.go` and its stale message.
2. Audit the other keys for unsupported combinations at load, keeping doctor warnings for
   soft cases (e.g. `restack_gate = "ci"` without a status hook stays a doctor warning, since
   the local fallback is legitimate).
3. Standing rule (fold into 2.2.4): a config key ships only when every value it accepts works,
   or the unsupported values are rejected at load with an accurate message.

### 2.4 Gate slots vs claims rigor — **accepted, keep the finding**

Claims record `executable`+`command`; gate slots record only `pid` (migration 11 vs 9). Fix in
§4.1.

### 2.5 Verifier model family — **reviewer concern rejected; user's choice**

Reviewer concern: same-family verifier shares the implementer's blind spots; cross-provider
verification (RN4) should outrank new surfaces.

**Resolution: rejected.** The verifier's model and provider are the user's choice and must stay
configurable per role. `[roles].verifier_min` already sets the floor; RN5's per-role runner and
model overrides will make cross-provider verification a configuration choice when it lands —
not a design mandate.

Residual action (documentation only): one paragraph in README's Models section noting that a
same-family verifier can share the implementer's blind spots, and that a different provider for
the verifier role is worth considering once per-role runners exist — so users can choose
knowingly.

---

## 3. Redundancy in implementation — all accepted

### 3.1 syncer ↔ keeper copy-paste, with drift (P0)

`withClaim` is a ~30-line verbatim copy (`internal/syncer/syncer.go:388-421` vs
`internal/keeper/keeper.go:222-255`); same for `activity`, `publishOptions`, `logf`, `block`,
`blockRestack`, `preflight`, `short`. The copied `lockWorktree` has already diverged
semantically: the syncer guards with `ctx.Err() == nil` before swallowing a lock failure
(`syncer.go:1126`), the keeper doesn't (`keeper.go:174`) — see §4.2.

**Action.** Hoist the shared helpers into the syncer (the keeper already imports it:
`syncer.Busy`, `syncer.Stack`) or a small shared package, following the precedent of
`internal/fanin` ("it lives in its own package because the keeper imports the syncer").
Adopt the syncer's `ctx.Err() == nil` guard as the single behavior.

### 3.2 Three shapes of `republish`

Syncer's inline version (`syncer.go:1329`), keeper's `republish` → `republishWith(skipGate)`
(`keeper.go:1183-1216`), and `publish.Options.SkipGate` — three places deciding how a re-push
happens and how it is reported. Fold into one path in `internal/publish` with options.

### 3.3 herdr naming leaks into the tmux host

The shared terminal-host wrapper writes `herdr-*.sh` temp files and a "mill herdr wrapper"
comment even for tmux workers (`internal/host/wrapper_unix.go:180,210`). Parameterize by
`term.kind()`.

### 3.4 `internal/pipeline/keeper.go`

The resolver-agent support lives in a file named for a different package. Rename to
`resolve.go` (it contains `Pipeline.Resolve`).

### Non-issues (checked)

`internal/fanin` vs `keeper/fanin.go` is a proper extraction, not duplication. The graph
renderer *is* shared between `mill goal graph`, `mill plan show` and the TUI per UI5
(`internal/graph`, used by `cli/goal_graph.go`, `cli/plan.go`, `tui/goals.go`). The TUI runner
is a *command* runner (mill subprocesses — the thin-client claim checks out), not a duplicate
of `internal/runner`.

---

## 4. Bugs — all accepted

Nothing found that corrupts state or loses work; the important paths are well-guarded.

### 4.1 Gate-slot liveness is defeated by pid reuse (P0)

`tryGateSlot` reclaims dead processes' slots via `s.alive(TaskClaim{TaskID: sl.taskID, PID:
sl.pid})` with empty `Command`/`Executable` (`internal/store/gateslots.go:88`), and
`runsClaimer` with empty arguments returns true for *any* live process with that pid
(`internal/store/claims.go:286-294`). A crashed mill whose pid is recycled leaks its gate slot
until the impostor exits; with `max_parallel_gates = 1` (default) one leak silently stops gate
throughput.

**Fix.** Migration 15: add `command` and `executable` columns to `gate_slots`; populate them at
acquire (`os.Args[0]` and the mill subcommand, as `NewClaimer` does); reclaim through
`runsClaimer` exactly as claims do. Test pid-reuse via the injected `ClaimAlive` hook.

### 4.2 `lockWorktree` drift between the two copies

The keeper's version can swallow a cancelled-context lock error and run the restack body with
an already-cancelled context when the worktree isn't on its branch. Effects are bounded
(downstream git fails on the dead ctx), but two functions that should be one now behave
differently. Fixed by §3.1, adopting the syncer's guard.

### 4.3 Stale error text

`run.go:66` rejects `start_children_on = "published"` with "(publishing does not exist)" —
false since M3. Fixed by §2.3 (validation moves to config load with an accurate message).

### 4.4 Ignored error on a state-changing call

`_ = p.Store.SetTaskStatus(...)` in `pipeline.Run`'s error path
(`internal/pipeline/pipeline.go:158`) violates the repo's own rule ("no ignored errors on
state-changing calls"). Defensible in context (the primary error is returned), but either join
it into the returned error or add a comment scoping the exception. (`out.Usage, _ =
TaskUsage(...)` on the next line is a read; lower concern, same treatment for consistency.)

### 4.5 Misleading identifier

`RebaseOnto` does `_, inProgress := Run(...)` where `inProgress` is an `error`, then tests
`if inProgress == nil` to mean "rebase in progress" (`internal/gitx/gitx.go:250-251`). Rename
to `rebaseErr`/`verifyErr` style that reads correctly.

### 4.6 Doc drift in PROGRESS.md

"Go 1.24… newer sqlite releases require Go 1.26" and "Module path is `mill` for now" — go.mod
says Go 1.27 / `github.com/msidorkevich/mill`. A progress log may be historical, but "Notes and
decisions" invites trust. Mark stale notes as superseded with one-line pointers to the current
state instead of rewriting history.

### 4.7 `ps` subprocesses inside the write transaction (P1)

Gate-slot acquisition and claim liveness run `ps` per row while holding a `BEGIN IMMEDIATE`
write transaction on the single allowed connection (`gateslots.go:55-99`; the same pattern in
`ClaimTasks` and `deleteDeadClaimsTx`), serializing all other DB access in the process during
the checks.

**Fix (two-phase, batched):**

1. **Read phase, no transaction:** `SELECT` the slot/claim rows and close the cursor.
2. **Classify outside any transaction:** one *batched* `ps -o pid=,args= -p <pid1,pid2,…>`
   (or `ps -eo pid,args` filtered in Go) per pass — not one subprocess per row — then apply
   `runsClaimer` per row.
3. **Write phase:** `BEGIN IMMEDIATE`; re-read the rows; delete only rows that still match the
   ones classified dead (guard on `id`/`task_id` + `pid` + `acquired_at`/`claimed_at` so a row
   replaced in between is untouched); insert if there is capacity; `COMMIT`.

Reclaim is heuristic by nature — a pid can die right after the check — so the two-phase form
weakens nothing; re-validating inside the transaction keeps it honest. Apply to
`tryGateSlot`, `ClaimTasks`, `deleteDeadClaimsTx` and `ClaimedTasks`. The single connection
can stay; no pool change is needed.

### 4.8 Busy-after-crash UX

Only scheduler commands run crash recovery, and `ClaimTasks` treats `status=running` as busy.
A killed `mill run` therefore wedges `mill review changes/approve` on the affected tasks until
someone runs `mill run`/`mill task run`. The behavior is deliberate (never reset a merely-slow
task) and stays; the error message should name the remedy: append "if no mill run is active,
run `mill run` once to recover interrupted tasks" to the busy error when the holder is not
alive.

---

## 5. The idea itself

**The core thesis is right and better than most of what is being built in this space:**

- **"Plain code controls the flow. Models only work inside tasks" (P1)** is the correct division
  of labor. The common failure mode is LLMs making control-flow decisions; mill makes all of
  that deterministic and auditable, with an append-only event log enforced by SQLite triggers.
- **"Evidence over claims" (P3)** — a real gate run plus an independent verifier, and "a check
  that cannot decide fails" — directly attacks agent self-reporting, the #1 reliability problem.
- **Small, atomic, per-task PRs (upheld in §2.1)** match how humans actually review: review
  bandwidth is the bottleneck, and small diffs with independent mergeability are the unit that
  respects it. Git-as-delivery means no new surface to trust; state rebuildable from git alone
  (GT7) is a genuinely good escape hatch.
- **Test economics (P8)** — fake runner, bare remote, recorded streams, 1,367 tests at zero
  marginal cost — is what makes the rest maintainable. Dogfooding since M2 (installed-binary
  rule, per-goal spend tracked in PROGRESS.md) validates the workflow continuously.

**Where the idea is exposed:**

- **The keeper is the tax on small PRs — keep it visible and contained.** The design buys
  reviewability with permanent reconciliation. That is a good trade *as long as* the tax is
  measured (§2.1 telemetry) and the machinery is unified (§2.2.2-3, §3.1-3.2) rather than
  accreting per call site.
- **Scope trajectory.** RN5 is currently recorded testdata only; M7's dashboard is unstarted
  while the TUI ships the older 4-tab design. The risk is not any single gap but adding
  surfaces faster than the core loop hardens. The consolidation milestone in §2.2.1 is the
  proposed brake.
- **Verifier choice belongs to the user (§2.5)** — with the trade-off documented so the choice
  is informed.

**Bottom line.** A technically excellent execution of a sound idea, with scope as the main
risk. The stacked-branch decision stands; its machinery must now be unified, measured, and
given the same engineering discipline as the pipeline. Fix the syncer/keeper duplication before
it drifts again, close the gate-slot liveness gap, then consolidate before extending.

---

## 7. Consolidated action list

| Priority | Item | Where | Done in |
|---|---|---|---|
| P0 | §3.1/§4.2: extract shared syncer/keeper helpers; single `lockWorktree` with the ctx guard | `internal/syncer`, `internal/keeper` | `g33` |
| P0 | §4.1: `gate_slots` gains `command`+`executable` (migration 15); reclaim via `runsClaimer`; pid-reuse test | `internal/store` | `g33` |
| P1 | §2.2.2: one gate engine (slots, reuse, logs, triage) for all call sites | `internal/gate`, `pipeline`, `publish`, `keeper`, `syncer` | `g37` |
| P1 | §2.2.3: unify merge check and combined check into one integration-check engine | `pipeline/mergecheck.go`, `keeper/combined.go` | `g38` |
| P1 | §4.7: liveness checks outside the write tx + batched `ps`, with in-tx revalidation | `internal/store/gateslots.go`, `claims.go` | `g33` (batched `ps`), `g37` (outside the write transaction) |
| P1 | §2.3/§4.3: `start_children_on` validated at config load; stale message removed; audit other keys | `internal/config`, `internal/cli/run.go` | `g33` |
| P1 | A1: legal-transition table in `SetTaskStatus` | `internal/store/tasks.go` | `g46`, `g47` |
| P1 | A2: versioned `mill/<cmd>@1` JSON document structs + field-pinning tests | `internal/cli` | `g49` |
| P1 | §2.1: keeper-cost telemetry in `mill stats` (resolver/fixer attempts, tokens, USD, restacks per goal) | `internal/store/stats.go`, `internal/cli/stats.go` | `g48` |
| P2 | §3.2: single republish path | `internal/publish`, `keeper`, `syncer` | `g38` |
| P2 | §4.4: join or explicitly scope the ignored `SetTaskStatus` error | `internal/pipeline/pipeline.go:158` | `g33` |
| P2 | §4.8: busy error names the recovery remedy | `internal/store/claims.go` | `g33` |
| P2 | §4.5: rename `inProgress` (holds an `error`) | `internal/gitx/gitx.go:250` | `g33` |
| P2 | §4.6: mark stale PROGRESS.md notes as superseded | `docs/PROGRESS.md` | `g33` |
| P2 | §3.3: wrapper temp files named by host kind | `internal/host/wrapper_unix.go:180,210` | `g33` |
| P2 | §3.4: rename `pipeline/keeper.go` → `resolve.go` | `internal/pipeline` | `g33` |
| P2 | §1: move `ExitNotVerified` next to the other exit codes | `internal/cli/task.go:35` | `g33` |
| P2 | §2.2.1: consolidation milestone before M7/RN4/RN5; extend non-goals | `docs/MILESTONES.md`, `docs/REQUIREMENTS.md` | done by hand in commit `cabeb44` (2026-11-29, before `g33`) |
| P2 | §2.5: document same-family verifier trade-off in README Models | `README.md` | `g33` |

Every row is done. Two of the review's warnings came back after it closed: §2.2 scope growth and
§3.1 syncer/keeper drift. They are handled in [C5, one reconciler](MILESTONES.md#c5-one-reconciler),
closed in goal `g83`.
