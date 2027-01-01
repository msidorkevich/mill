package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// migration is one schema step. Additive marks a migration that only adds tables, columns
// or indexes, so a mill that predates it can still read and write the database. Backfill,
// when set, runs after SQL in the same transaction, for backfills SQL cannot express.
type migration struct {
	Additive bool
	SQL      string
	Backfill func(ctx context.Context, tx *sql.Tx) error
}

// migrationsTo42 holds migrations 1 to 42; migrations continues it. Never edit an applied
// migration.
var migrationsTo42 = []migration{
	// 1: initial schema.
	{Additive: true, SQL: `
CREATE TABLE goals (
	id         TEXT PRIMARY KEY,
	title      TEXT NOT NULL,
	status     TEXT NOT NULL,
	plan       TEXT NOT NULL DEFAULT '{}',   -- approved plan JSON
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE tasks (
	id         TEXT PRIMARY KEY,
	goal_id    TEXT REFERENCES goals(id),
	title      TEXT NOT NULL,
	kind       TEXT NOT NULL,
	spec       TEXT NOT NULL,
	acceptance TEXT NOT NULL DEFAULT '[]',   -- JSON array of strings
	checks     TEXT NOT NULL DEFAULT '[]',   -- JSON array of commands
	owns       TEXT NOT NULL DEFAULT '[]',   -- JSON array of globs
	size       TEXT NOT NULL DEFAULT 'S',
	status     TEXT NOT NULL,
	reason     TEXT NOT NULL DEFAULT '',     -- why blocked/failed
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE deps (
	task_id    TEXT NOT NULL REFERENCES tasks(id),
	depends_on TEXT NOT NULL REFERENCES tasks(id),
	PRIMARY KEY (task_id, depends_on),
	CHECK (task_id <> depends_on)
);

CREATE TABLE attempts (
	id                 INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id            TEXT NOT NULL REFERENCES tasks(id),
	n                  INTEGER NOT NULL,            -- attempt number within the task
	role               TEXT NOT NULL,               -- implementer, verifier, resolver, fixer
	status             TEXT NOT NULL,               -- running, ok, failed, budget_exceeded, ...
	started_at         TEXT NOT NULL,
	ended_at           TEXT,
	input_tokens       INTEGER NOT NULL DEFAULT 0,
	output_tokens      INTEGER NOT NULL DEFAULT 0,
	cache_write_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
	cost_usd           REAL    NOT NULL DEFAULT 0,
	output_path        TEXT NOT NULL DEFAULT '',    -- file under .mill/runs/
	log_path           TEXT NOT NULL DEFAULT '',
	UNIQUE (task_id, n, role)
);

CREATE TABLE branches (
	task_id       TEXT PRIMARY KEY REFERENCES tasks(id),
	name          TEXT NOT NULL UNIQUE,   -- mill/<goal>/<task>
	base          TEXT NOT NULL,          -- base branch name
	base_sha      TEXT NOT NULL,          -- base tip the branch was built on (GT3)
	head_sha      TEXT NOT NULL DEFAULT '',
	published_ref TEXT NOT NULL DEFAULT '',
	updated_at    TEXT NOT NULL
);

CREATE TABLE events (
	seq     INTEGER PRIMARY KEY AUTOINCREMENT,  -- ordering authority (ST2)
	at      TEXT NOT NULL,
	kind    TEXT NOT NULL,
	goal_id TEXT,
	task_id TEXT,
	data    TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX events_task ON events(task_id, seq);

-- The event log is append-only.
CREATE TRIGGER events_no_update BEFORE UPDATE ON events
BEGIN SELECT RAISE(ABORT, 'events are append-only'); END;
CREATE TRIGGER events_no_delete BEFORE DELETE ON events
BEGIN SELECT RAISE(ABORT, 'events are append-only'); END;
`},
	// 2: task phase and worktree path.
	{Additive: true, SQL: `
ALTER TABLE tasks ADD COLUMN phase TEXT NOT NULL DEFAULT '';
ALTER TABLE branches ADD COLUMN worktree TEXT NOT NULL DEFAULT '';
`},
	// 3: fixed-width timestamps (events are append-only and left alone).
	{Additive: false, SQL: `
UPDATE goals SET created_at = substr(created_at,1,19) || '.' || substr(CASE WHEN length(created_at) > 20 THEN substr(created_at,21,length(created_at)-21) ELSE '' END || '000000000',1,9) || 'Z', updated_at = substr(updated_at,1,19) || '.' || substr(CASE WHEN length(updated_at) > 20 THEN substr(updated_at,21,length(updated_at)-21) ELSE '' END || '000000000',1,9) || 'Z' WHERE (created_at IS NULL OR created_at LIKE '____-__-__T__:__:__%Z') AND (updated_at IS NULL OR updated_at LIKE '____-__-__T__:__:__%Z');
UPDATE tasks SET created_at = substr(created_at,1,19) || '.' || substr(CASE WHEN length(created_at) > 20 THEN substr(created_at,21,length(created_at)-21) ELSE '' END || '000000000',1,9) || 'Z', updated_at = substr(updated_at,1,19) || '.' || substr(CASE WHEN length(updated_at) > 20 THEN substr(updated_at,21,length(updated_at)-21) ELSE '' END || '000000000',1,9) || 'Z' WHERE (created_at IS NULL OR created_at LIKE '____-__-__T__:__:__%Z') AND (updated_at IS NULL OR updated_at LIKE '____-__-__T__:__:__%Z');
UPDATE attempts SET started_at = substr(started_at,1,19) || '.' || substr(CASE WHEN length(started_at) > 20 THEN substr(started_at,21,length(started_at)-21) ELSE '' END || '000000000',1,9) || 'Z', ended_at = substr(ended_at,1,19) || '.' || substr(CASE WHEN length(ended_at) > 20 THEN substr(ended_at,21,length(ended_at)-21) ELSE '' END || '000000000',1,9) || 'Z' WHERE (started_at IS NULL OR started_at LIKE '____-__-__T__:__:__%Z') AND (ended_at IS NULL OR ended_at LIKE '____-__-__T__:__:__%Z');
UPDATE branches SET updated_at = substr(updated_at,1,19) || '.' || substr(CASE WHEN length(updated_at) > 20 THEN substr(updated_at,21,length(updated_at)-21) ELSE '' END || '000000000',1,9) || 'Z' WHERE (updated_at IS NULL OR updated_at LIKE '____-__-__T__:__:__%Z');
`},
	// 4: why a goal is blocked; the tip a task branch started from.
	{Additive: true, SQL: `
ALTER TABLE goals ADD COLUMN reason TEXT NOT NULL DEFAULT '';
ALTER TABLE branches ADD COLUMN start_sha TEXT NOT NULL DEFAULT '';
`},
	// 5: the worker process behind a running attempt.
	{Additive: true, SQL: `
ALTER TABLE attempts ADD COLUMN pid INTEGER NOT NULL DEFAULT 0;
ALTER TABLE attempts ADD COLUMN command TEXT NOT NULL DEFAULT '';
`},
	// 6: attempt cost estimated from tokens because claude reported none.
	{Additive: true, SQL: `
ALTER TABLE attempts ADD COLUMN cost_estimated INTEGER NOT NULL DEFAULT 0;
`},
	// 7: the sha published for review and the head the gate passed at.
	{Additive: true, SQL: `
ALTER TABLE branches ADD COLUMN published_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE branches ADD COLUMN gate_sha TEXT NOT NULL DEFAULT '';
`},
	// 8: operator approval of a verified task and the attempt it approved.
	{Additive: true, SQL: `
ALTER TABLE tasks ADD COLUMN approved_at TEXT NULL;
ALTER TABLE tasks ADD COLUMN approved_attempt INTEGER NULL;
`},
	// 9: short-lived per-task claims held by a mill command while it works on the tasks.
	{Additive: true, SQL: `
CREATE TABLE task_claims (
	task_id    TEXT PRIMARY KEY REFERENCES tasks(id),
	owner      TEXT NOT NULL,                -- Claimer.Owner: pid and a random nonce
	pid        INTEGER NOT NULL,
	command    TEXT NOT NULL DEFAULT '',     -- mill subcommand, e.g. "run"
	executable TEXT NOT NULL DEFAULT '',     -- argv[0] of the claiming process
	claimed_at TEXT NOT NULL
);
`},
	// 10: task complexity and model override; the model each attempt ran with and why.
	{Additive: true, SQL: `
ALTER TABLE tasks ADD COLUMN complexity TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN complexity_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN model TEXT NOT NULL DEFAULT '';
ALTER TABLE attempts ADD COLUMN model TEXT NOT NULL DEFAULT '';
ALTER TABLE attempts ADD COLUMN model_reason TEXT NOT NULL DEFAULT '';
`},
	// 11: gate slots, bounding the gates that run at once across mill processes.
	{Additive: true, SQL: `
CREATE TABLE gate_slots (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id     TEXT NOT NULL,
	attempt     INTEGER NOT NULL,
	pid         INTEGER NOT NULL,
	acquired_at TEXT NOT NULL
);
`},
	// 12: passed gate results, reused when the same tree is gated with the same checks.
	{Additive: true, SQL: `
CREATE TABLE gate_results (
	tree_sha    TEXT NOT NULL,               -- git tree the gate passed on
	fingerprint TEXT NOT NULL,               -- GateFingerprint of check_cmd and the task's checks
	task_id     TEXT NOT NULL,               -- the task whose gate passed
	result      TEXT NOT NULL DEFAULT '{}',  -- the passing gate result JSON
	passed_at   TEXT NOT NULL,
	PRIMARY KEY (tree_sha, fingerprint)
);
`},
	// 13: what a claim's holder is doing with the task, and since when.
	{Additive: true, SQL: `
ALTER TABLE task_claims ADD COLUMN activity TEXT NOT NULL DEFAULT '';
ALTER TABLE task_claims ADD COLUMN activity_since TEXT NULL;
`},
	// 14: how long the agent reports it worked on an attempt; NULL when unknown.
	{Additive: true, SQL: `
ALTER TABLE attempts ADD COLUMN agent_ms INTEGER NULL;
`},
	// 15: the executable and mill subcommand of a gate slot's holder, so a slot whose pid
	// was reused by another program is reclaimed; '' on older rows (judged by pid alone).
	{Additive: true, SQL: `
ALTER TABLE gate_slots ADD COLUMN executable TEXT NOT NULL DEFAULT '';
ALTER TABLE gate_slots ADD COLUMN command TEXT NOT NULL DEFAULT '';
`},
	// 16: usage of earlier runs of a reused attempt row (StartAttempt on an unfinished row).
	// The usage columns hold prior + the current run's usage, so sums over attempts count
	// every run; older rows have zero prior usage.
	{Additive: true, SQL: `
ALTER TABLE attempts ADD COLUMN prior_input_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE attempts ADD COLUMN prior_output_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE attempts ADD COLUMN prior_cache_write_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE attempts ADD COLUMN prior_cache_read_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE attempts ADD COLUMN prior_cost_usd REAL NOT NULL DEFAULT 0;
ALTER TABLE attempts ADD COLUMN prior_cost_estimated INTEGER NOT NULL DEFAULT 0;
`},
	// 17: the marker of a running attempt; '' on older rows.
	{Additive: true, SQL: `
ALTER TABLE attempts ADD COLUMN marker TEXT NOT NULL DEFAULT '';
`},
	// 18: the process groups sampled for an attempt; older attempts have none.
	{Additive: true, SQL: `
CREATE TABLE attempt_groups (
	attempt_id INTEGER NOT NULL REFERENCES attempts(id),
	pgid       INTEGER NOT NULL,
	since_unix INTEGER NOT NULL,             -- Unix seconds
	PRIMARY KEY (attempt_id, pgid)
);
`},
	// 19: what started an attempt (see the Origin constants); older rows are backfilled best
	// effort: resolver attempts came from resolve, and the first implementer or fixer attempt
	// started at or after a ci-fix-started event of its task (and that attempt's verifier)
	// came from the keeper's CI fix. Attempt timestamps are fixed-width (migration 3) but
	// events were never rewritten, so an event's at is brought to the same width before the
	// string comparison.
	{Additive: true, SQL: `
ALTER TABLE attempts ADD COLUMN origin TEXT NOT NULL DEFAULT 'run';
UPDATE attempts SET origin = 'resolve' WHERE role = 'resolver';
UPDATE attempts SET origin = 'keep-ci-fix' WHERE id IN (
	SELECT (SELECT a.id FROM attempts a
		WHERE a.task_id = e.task_id AND a.role IN ('implementer', 'fixer')
		AND a.started_at >= CASE WHEN e.at LIKE '____-__-__T__:__:__%Z'
			THEN substr(e.at,1,19) || '.' || substr(CASE WHEN length(e.at) > 20 THEN substr(e.at,21,length(e.at)-21) ELSE '' END || '000000000',1,9) || 'Z'
			ELSE e.at END
		ORDER BY a.started_at, a.id LIMIT 1)
	FROM events e WHERE e.kind = 'ci-fix-started' AND e.task_id IS NOT NULL);
UPDATE attempts SET origin = 'keep-ci-fix' WHERE role = 'verifier' AND EXISTS (
	SELECT 1 FROM attempts f WHERE f.task_id = attempts.task_id AND f.n = attempts.n
	AND f.role IN ('implementer', 'fixer') AND f.origin = 'keep-ci-fix');
`},
	// 20 (repoColumnsVersion): the repository each goal and task belongs to. Open fills the
	// older rows with its repository through AssignRepo.
	{Additive: true, SQL: `
ALTER TABLE goals ADD COLUMN repo_root TEXT NOT NULL DEFAULT '';
ALTER TABLE goals ADD COLUMN repo_remote TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN repo_root TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN repo_remote TEXT NOT NULL DEFAULT '';
CREATE INDEX goals_repo_root ON goals(repo_root);
CREATE INDEX tasks_repo_root ON tasks(repo_root);
`},
	// 21: state kept per repository: the last merge check and the notes PRs last read; NULL
	// until first recorded.
	{Additive: true, SQL: `
CREATE TABLE repo_state (
	repo_root        TEXT PRIMARY KEY,
	merge_checked_at TEXT NULL,
	notes_prs        TEXT NULL,              -- JSON array of NotesPR
	notes_prs_at     TEXT NULL               -- when notes_prs was read
);
`},
	// 22: keeper watches: a mill process keeping the goals of a repository (goal_id '' means
	// every goal of it), and its last pass. No foreign key to goals: a watch may outlive its goal.
	{Additive: true, SQL: `
CREATE TABLE keeper_watches (
	id              INTEGER PRIMARY KEY,
	repo_root       TEXT NOT NULL,
	goal_id         TEXT NOT NULL DEFAULT '',   -- '' = every goal of the repository
	owner           TEXT NOT NULL,              -- Claimer.Owner: pid and a random nonce
	pid             INTEGER NOT NULL,
	command         TEXT NOT NULL DEFAULT '',   -- mill subcommand, e.g. "keep"
	executable      TEXT NOT NULL DEFAULT '',   -- argv[0] of the watching process
	started_at      TEXT NOT NULL,
	pass_started_at TEXT NULL,
	pass_ended_at   TEXT NULL,
	pass_actions    TEXT NOT NULL DEFAULT '[]', -- JSON array of strings
	pass_error      TEXT NOT NULL DEFAULT '',
	next_pass_at    TEXT NULL,
	stopped_at      TEXT NULL,
	stop_reason     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX keeper_watches_repo_goal ON keeper_watches(repo_root, goal_id);
`},
	// 23: retry requests: `mill run --retry-blocked` asking the repository's running scheduler
	// to put the blocked and failed tasks of a goal (goal_id '' = every goal it runs) back to
	// pending. The scheduler deletes each request as it applies it.
	{Additive: true, SQL: `
CREATE TABLE retry_requests (
	id           INTEGER PRIMARY KEY,
	repo_root    TEXT NOT NULL DEFAULT '',
	goal_id      TEXT NOT NULL DEFAULT '',   -- '' = every goal the scheduler runs
	requested_at TEXT NOT NULL
);
CREATE INDEX retry_requests_repo ON retry_requests(repo_root);
`},
	// 24 (opsRecordedVersion): whether a goal's operator actions are recorded as
	// operator-action events. Goals that existed before this migration were not recorded (0);
	// goals created after it are (default 1).
	{Additive: true, SQL: `
ALTER TABLE goals ADD COLUMN ops_recorded INTEGER NOT NULL DEFAULT 1;
UPDATE goals SET ops_recorded = 0;
`},
	// 25: the review comments of each task's pull request, as the forge reported them, and
	// what the operator did with each: new (unread), confirmed (to send back; confirm_origin
	// says who confirmed it), ignored, or sent (sent back to the agent).
	{Additive: true, SQL: `
CREATE TABLE pr_comments (
	task_id        TEXT NOT NULL REFERENCES tasks(id),
	comment_id     TEXT NOT NULL,              -- the forge's id of the comment
	author         TEXT NOT NULL DEFAULT '',
	created_at     TEXT NOT NULL DEFAULT '',   -- when the forge says it was written
	url            TEXT NOT NULL DEFAULT '',
	path           TEXT NOT NULL DEFAULT '',   -- '' = a comment on the whole pull request
	line           INTEGER NOT NULL DEFAULT 0,
	body           TEXT NOT NULL DEFAULT '',
	state          TEXT NOT NULL DEFAULT 'new' CHECK (state IN ('new', 'confirmed', 'ignored', 'sent')),
	confirm_origin TEXT NOT NULL DEFAULT '' CHECK (confirm_origin IN ('', 'forge', 'cli', 'dashboard')),
	first_seen     TEXT NOT NULL,
	updated_at     TEXT NOT NULL,
	PRIMARY KEY (task_id, comment_id)
);
`},
	// 26: on_event delivery per repository: the last delivered event seq (NULL until the
	// first claim sets it), the in-flight claim of (event_seq, event_claim_to] and its holder
	// (owner '' = no claim; pid, command and executable as task claims store them), and the
	// Needs-you keys already reported (JSON array of strings; NULL until first recorded).
	{Additive: true, SQL: `
ALTER TABLE repo_state ADD COLUMN event_seq INTEGER NULL;
ALTER TABLE repo_state ADD COLUMN event_claim_to INTEGER NOT NULL DEFAULT 0;
ALTER TABLE repo_state ADD COLUMN event_claim_owner TEXT NOT NULL DEFAULT '';
ALTER TABLE repo_state ADD COLUMN event_claim_pid INTEGER NOT NULL DEFAULT 0;
ALTER TABLE repo_state ADD COLUMN event_claim_command TEXT NOT NULL DEFAULT '';
ALTER TABLE repo_state ADD COLUMN event_claim_executable TEXT NOT NULL DEFAULT '';
ALTER TABLE repo_state ADD COLUMN event_claim_at TEXT NULL;
ALTER TABLE repo_state ADD COLUMN reported_needs TEXT NULL;
`},
	// 27: a random id per repository ('' until store.RepoID first sets it), written as
	// Mill-Repo by publish.
	{Additive: true, SQL: `
ALTER TABLE repo_state ADD COLUMN repo_id TEXT NOT NULL DEFAULT '';
`},
	// 28: the runner (claude, codex, opencode) that ran an attempt, so crash recovery parses
	// its log with the right parser; NULL for attempts recorded before it (unknown).
	{Additive: true, SQL: `
ALTER TABLE attempts ADD COLUMN runner TEXT NULL;
`},
	// 29: rejections and holds as task state: held_by is the rejected task that holds a
	// task (the task's own id when it was rejected, '' when not held), return_status the
	// status (verified or published) a held task goes back to when released ('' = pending).
	{Additive: true, SQL: `
ALTER TABLE tasks ADD COLUMN held_by TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN return_status TEXT NOT NULL DEFAULT '';
`},
	// 30: block state as task state instead of event scans. restack_from is the status
	// (verified or published) a task blocked by a restack goes back to when a restack retry
	// succeeds ('' = not a restack block). It is a column of its own rather than a reuse of
	// return_status: a held task is blocked with return_status set (the status its release
	// restores), so a blocked task with return_status could not tell a hold from a restack
	// block, and the hold and fixer paths write and clear return_status on their own rules.
	// blocked_phase is the phase of the task's latest block, kept through a reset to pending
	// and cleared when the task reaches verified, published, landed or dropped (what
	// --retry-blocked resumes from). deleted_goals keeps the ids of deleted draft goals so
	// they are never reused. All three are backfilled from task-status and goal-deleted
	// events. Not additive: an older mill would change task status without writing the
	// columns or delete a goal without the row, leaving them stale.
	{Additive: false, SQL: `
ALTER TABLE tasks ADD COLUMN restack_from TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN blocked_phase TEXT NOT NULL DEFAULT '';
CREATE TABLE deleted_goals (
	id         TEXT PRIMARY KEY,
	deleted_at TEXT NOT NULL
);
UPDATE tasks SET restack_from = COALESCE((
	SELECT CASE WHEN json_valid(e.data) THEN CASE WHEN json_extract(e.data, '$.status') = 'blocked'
		AND json_extract(e.data, '$.restack_from') IN ('verified', 'published')
		THEN json_extract(e.data, '$.restack_from') END END
	FROM events e WHERE e.task_id = tasks.id AND e.kind = 'task-status'
	ORDER BY e.seq DESC LIMIT 1), '')
WHERE status = 'blocked';
UPDATE tasks SET restack_from = CASE
	WHEN EXISTS (SELECT 1 FROM branches b WHERE b.task_id = tasks.id AND b.published_sha != '') THEN 'published'
	ELSE 'verified' END
WHERE status = 'blocked' AND restack_from = '' AND substr(reason, 1, 17) = 'sync: restacking ';
UPDATE tasks SET blocked_phase = COALESCE((
	SELECT CASE WHEN json_extract(e.data, '$.status') = 'blocked'
		THEN COALESCE(json_extract(e.data, '$.phase'), '') ELSE '' END
	FROM events e WHERE e.task_id = tasks.id AND e.kind = 'task-status'
		AND CASE WHEN json_valid(e.data) THEN json_extract(e.data, '$.status') END IN ('blocked', 'verified', 'published', 'landed', 'dropped')
	ORDER BY e.seq DESC LIMIT 1), '');
INSERT OR IGNORE INTO deleted_goals (id, deleted_at)
	SELECT goal_id, MIN(at) FROM events WHERE kind = 'goal-deleted' AND goal_id IS NOT NULL GROUP BY goal_id;
`},
	// 31: changes requested as task state: sent_back is 1 while a task `mill review changes`
	// sent back is pending, set by RequestChanges and cleared by every other status change
	// (the rule its reason 'changes requested' followed until now). Backfilled from that
	// reason. Not additive: an older mill would change the status without clearing it.
	{Additive: false, SQL: `
ALTER TABLE tasks ADD COLUMN sent_back INTEGER NOT NULL DEFAULT 0;
UPDATE tasks SET sent_back = 1 WHERE status = 'pending' AND reason = 'changes requested';
`},
	// 32: publish state of a branch as branch state instead of event scans. published_onto
	// is the branch the task's review branch was last published onto (what its PR targets;
	// '' before onto was recorded), written with the task-published event. pr_url is the PR
	// URL of the task: the last URL in the output of the newest successful (exit 0, not timed
	// out) publish or update hook run that printed one, written with the hook-run event; a
	// run that prints no URL keeps it. published_onto is backfilled from each task's latest
	// task-published event, pr_url by backfillPRURL from the hook-run events (corrupt event
	// JSON is skipped, not fatal). Not additive: an older mill would publish or run hooks
	// without writing the columns, leaving them stale.
	{Additive: false, SQL: `
ALTER TABLE branches ADD COLUMN published_onto TEXT NOT NULL DEFAULT '';
ALTER TABLE branches ADD COLUMN pr_url TEXT NOT NULL DEFAULT '';
UPDATE branches SET published_onto = COALESCE((
	SELECT CASE WHEN json_valid(e.data) THEN json_extract(e.data, '$.onto') END
	FROM events e WHERE e.task_id = branches.task_id AND e.kind = 'task-published'
	ORDER BY e.seq DESC LIMIT 1), '');
`, Backfill: backfillPRURL},
	// 33: the goals proposed to fix flaky tests (see ProposeFlakyFix). name is a test name
	// without its subtest part (kind 'test') or a gate command (kind 'command'); a name may
	// have several rows over time. goal_id is no foreign key: a draft goal that is deleted
	// keeps its rows, which then no longer count as open.
	{Additive: true, SQL: `
CREATE TABLE IF NOT EXISTS flaky_fixes (
	repo_root  TEXT NOT NULL,
	name       TEXT NOT NULL,
	kind       TEXT NOT NULL,
	goal_id    TEXT NOT NULL,
	first_task TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS flaky_fixes_name ON flaky_fixes (repo_root, kind, name);
`},
	// 34: the branch head whose publish, sync or keep gate was flaky, '' when none was (see
	// HoldFlaky). An older mill ignores it: it only gates a held task again on every pass.
	{Additive: true, SQL: `
ALTER TABLE branches ADD COLUMN flaky_sha TEXT NOT NULL DEFAULT '';
`},
	// 35: the limits a running attempt reserves in the budget check, 0 for none (see
	// StartAttemptInBudget). An older mill ignores them and reserves nothing.
	{Additive: true, Backfill: addReserveColumns},
	// 36: events by kind in seq order, for LatestEvent and the other by-kind lookups. An
	// older mill ignores the index.
	{Additive: true, SQL: `
CREATE INDEX IF NOT EXISTS events_kind_seq ON events(kind, seq);
`},
	// 37: goal run requests: `mill run <goal>` asking the running scheduler (the run with
	// run_id) to take a goal into its run, and the run IDs whose run has closed, so a request
	// made while a run ends is never lost (see RequestGoalRun, CloseGoalRun). An older mill
	// ignores both tables.
	{Additive: true, SQL: `
CREATE TABLE IF NOT EXISTS goal_run_requests (
	id           INTEGER PRIMARY KEY,
	repo_root    TEXT NOT NULL,
	goal_id      TEXT NOT NULL,
	run_id       TEXT NOT NULL,
	requested_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS goal_run_requests_repo ON goal_run_requests(repo_root);
CREATE TABLE IF NOT EXISTS goal_run_closed (
	repo_root TEXT NOT NULL,
	run_id    TEXT NOT NULL,
	closed_at TEXT NOT NULL,
	PRIMARY KEY (repo_root, run_id)
);
`},
	// 38: budget the operator granted a task on top of [budget.task] (see GrantTaskBudget);
	// the budget check adds a task's grants to its task budget. origin is the OpOrigin the
	// grant came from. An older mill ignores the table and checks the configured budget alone.
	{Additive: true, SQL: `
CREATE TABLE IF NOT EXISTS task_budget_grants (
	id         INTEGER PRIMARY KEY,
	task_id    TEXT NOT NULL REFERENCES tasks(id),
	usd        REAL NOT NULL DEFAULT 0,
	tokens     INTEGER NOT NULL DEFAULT 0,
	granted_by TEXT NOT NULL DEFAULT '',
	origin     TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS task_budget_grants_task ON task_budget_grants(task_id);
`},
	// 39: the step of the move of a claimed task and the directory of its gate logs (see
	// SetMovePhase), '' when none. An older mill ignores both.
	{Additive: true, Backfill: addMovePhaseColumns},
	// 40: the approved attempt of a task blocked because publishing it failed (see
	// BlockPublish), 0 when none. An older mill ignores it.
	{Additive: true, Backfill: addPublishBlockedColumn},
	// 41: why a ready pending task does not start (the older form of Task.Wait), '' when nothing is
	// recorded. An older mill ignores it.
	{Additive: true, Backfill: addWaitReasonColumn},
	// 42: the queue of keeper work (see QueueCommand): a CI fix or a gate the keeper asks
	// for on a task, queued until a worker runs it. At most one item of a kind per task is
	// queued or running. An older mill ignores the table.
	{Additive: true, SQL: `
CREATE TABLE IF NOT EXISTS keeper_work (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	kind       TEXT NOT NULL,
	task_id    TEXT NOT NULL REFERENCES tasks(id),
	reason     TEXT NOT NULL DEFAULT '',
	state      TEXT NOT NULL,
	owner      TEXT NOT NULL DEFAULT '',
	queued_at  TEXT NOT NULL,
	started_at TEXT,
	ended_at   TEXT,
	outcome    TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS keeper_work_active ON keeper_work(kind, task_id)
	WHERE state IN ('queued', 'running');
CREATE INDEX IF NOT EXISTS keeper_work_state ON keeper_work(state, queued_at);
`},
}

// addWaitReasonColumn adds tasks.wait_reason (migration 41) when it is missing: a database
// set back to an earlier version may still have it.
func addWaitReasonColumn(ctx context.Context, tx *sql.Tx) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name = 'wait_reason'`).Scan(&n); err != nil {
		return fmt.Errorf("read the columns of tasks: %w", err)
	}
	if n > 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE tasks ADD COLUMN wait_reason TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add column wait_reason to tasks: %w", err)
	}
	return nil
}

// addPublishBlockedColumn adds tasks.publish_blocked (migration 40) when it is missing: a
// database set back to an earlier version may still have it.
func addPublishBlockedColumn(ctx context.Context, tx *sql.Tx) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name = 'publish_blocked'`).Scan(&n); err != nil {
		return fmt.Errorf("read the columns of tasks: %w", err)
	}
	if n > 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE tasks ADD COLUMN publish_blocked INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("add column publish_blocked to tasks: %w", err)
	}
	return nil
}

// addMovePhaseColumns adds the move phase columns of task_claims (migration 39) that are
// missing: a database set back to an earlier version may still have them.
func addMovePhaseColumns(ctx context.Context, tx *sql.Tx) error {
	for _, name := range []string{"move_phase", "move_log_dir"} {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('task_claims') WHERE name = ?`, name).Scan(&n); err != nil {
			return fmt.Errorf("read the columns of task_claims: %w", err)
		}
		if n > 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE task_claims ADD COLUMN `+name+` TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add column %s to task_claims: %w", name, err)
		}
	}
	return nil
}

// addReserveColumns adds the reserve columns of attempts (migration 35) that are missing: a
// database set back to an earlier version may still have them.
func addReserveColumns(ctx context.Context, tx *sql.Tx) error {
	for _, c := range []struct{ name, def string }{
		{"reserve_usd", "REAL NOT NULL DEFAULT 0"},
		{"reserve_tokens", "INTEGER NOT NULL DEFAULT 0"},
	} {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('attempts') WHERE name = ?`, c.name).Scan(&n); err != nil {
			return fmt.Errorf("read the columns of attempts: %w", err)
		}
		if n > 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE attempts ADD COLUMN `+c.name+` `+c.def); err != nil {
			return fmt.Errorf("add column %s to attempts: %w", c.name, err)
		}
	}
	return nil
}

// backfillPRURL sets branches.pr_url from the hook-run events (migration 32): per task, the
// URL of the newest successful publish or update run that printed one.
func backfillPRURL(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT task_id, data FROM events
		WHERE kind = 'hook-run' AND task_id IS NOT NULL ORDER BY seq`)
	if err != nil {
		return fmt.Errorf("read the hook-run events: %w", err)
	}
	urls := map[string]string{}
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			rows.Close()
			return fmt.Errorf("read the hook-run events: %w", err)
		}
		if u := hookRunPRURL([]byte(data)); u != "" {
			urls[id] = u
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("read the hook-run events: %w", err)
	}
	rows.Close()
	for id, u := range urls {
		if _, err := tx.ExecContext(ctx, `UPDATE branches SET pr_url = ? WHERE task_id = ?`, u, id); err != nil {
			return fmt.Errorf("set the PR URL of %s: %w", id, err)
		}
	}
	return nil
}

// migrations[i] moves the schema from version i to i+1: migrationsTo42, then the migrations
// after it. Never edit an applied migration; append a new one, and mark it Additive only if
// an older mill can ignore it safely.
var migrations = append(migrationsTo42[:len(migrationsTo42):len(migrationsTo42)],
	// 43: the step a keeper watch is in during a pass, what it waits on, and since when (see
	// SetKeeperWatchStep). '' when none. An older mill ignores the columns.
	migration{Additive: true, SQL: `
ALTER TABLE keeper_watches ADD COLUMN step TEXT NOT NULL DEFAULT '';
ALTER TABLE keeper_watches ADD COLUMN waits_on TEXT NOT NULL DEFAULT '';
ALTER TABLE keeper_watches ADD COLUMN step_since TEXT NULL;
`},
	// 44: the CPU time an attempt used in milliseconds (see SetAttemptCPU), NULL when unknown.
	// An older mill ignores it.
	migration{Additive: true, Backfill: addCPUColumn},
	// 45: the run hold of a repository (see SetRunHold): why runs of the repository wait,
	// since when and the process that set it. At most one per repository root. An older mill
	// ignores the table.
	migration{Additive: true, SQL: `
CREATE TABLE IF NOT EXISTS run_holds (
	repo_root TEXT PRIMARY KEY,
	kind      TEXT NOT NULL,
	what      TEXT NOT NULL DEFAULT '',
	since     TEXT NOT NULL,
	pid       INTEGER NOT NULL DEFAULT 0
);
`},
	// 46: the holders waiting for a gate slot (see AcquireGateSlot), so a freed slot goes to
	// the highest priority, then the earliest waiter. An older mill ignores the table.
	migration{Additive: true, SQL: `
CREATE TABLE IF NOT EXISTS gate_slot_waiters (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id    TEXT NOT NULL,
	attempt    INTEGER NOT NULL,
	pid        INTEGER NOT NULL,
	executable TEXT NOT NULL DEFAULT '',
	command    TEXT NOT NULL DEFAULT '',
	priority   INTEGER NOT NULL DEFAULT 0
);
`},
	// 47: why a publish-blocked task is blocked (see BlockPublishCause), '' when not recorded.
	// An older mill ignores it.
	migration{Additive: true, Backfill: addPublishBlockCauseColumn},
	// 48: what clears a blocked task (see SetBlockClear): its kind, reference and whether
	// clearing it is free; '', '' and 0 when nothing is recorded. An older mill ignores them.
	migration{Additive: true, Backfill: addBlockClearColumns},
	// 49: the extra files a task may change beyond its declared scope (see AddTaskScopeFiles)
	// and what added them. An older mill ignores the table.
	migration{Additive: true, SQL: `
CREATE TABLE IF NOT EXISTS task_scope_files (
	task_id    TEXT NOT NULL,
	file       TEXT NOT NULL,
	source     TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (task_id, file)
);
`},
	// 50: when a keeper work item was claimed, apart from when its work started (see
	// ClaimCommandPending and StartCommand), and what a claimed item waits on before it
	// starts (see SetCommandWaiting), '' when nothing. An older mill ignores them.
	migration{Additive: true, Backfill: addCommandClaimColumns},
	// 51: why a task waits to be restacked (see SetRestackWait), NULL when it does not. An
	// older mill ignores it.
	migration{Additive: true, Backfill: addRestackWaitColumn},
	// 52: the CI state of each repository's base branch (see RecordBaseCI). An older mill
	// ignores the table.
	migration{Additive: true, SQL: baseCIMigrationSQL},
	// 53: the task a retry request covers (see RequestTaskRetry), '' for a request of a whole
	// goal. An older mill ignores it.
	migration{Additive: true, Backfill: addRetryRequestTaskColumn},
	// 54: planning runs: a mill process planning a goal of a repository (see StartPlanRun),
	// and the goal it created ('' until then or when none). An older mill ignores the table.
	migration{Additive: true, SQL: planRunsMigrationSQL},
	// 55: the command queue (see QueueCommand) replaces keeper_work, keeping its rows and
	// ids: state becomes status, owner becomes holder, a former gate item becomes a
	// keeper-gate command, and each row is keyed kind || ' ' || task_id. A repository command
	// has task_id '' and names its repository in repo. Not additive: an older mill reads
	// and writes keeper_work.
	migration{Additive: false, Backfill: migrateCommands},
	// 56: the gate command replaces keeper-gate: every queued or running keeper-gate command
	// ends skipped, its reason in outcome as SkipCommand records it. Rows only change state, so
	// an older mill can read the result.
	migration{Additive: true, SQL: `
UPDATE commands
SET status = 'skipped',
	outcome = 'replaced by the gate command; the next pass queues it again',
	ended_at = strftime('%Y-%m-%dT%H:%M:%f000Z', 'now')
WHERE kind = 'keeper-gate' AND status IN ('queued', 'running');
`},
	// 57: what a task waits on, as JSON (see SetWait), '' when nothing is recorded. An older
	// mill ignores it.
	migration{Additive: true, Backfill: addWaitColumn},
	// 58: the tasks an older mill blocked on a budget get clear kind budget (ClearBudget), with
	// the task or goal whose budget it is as the reference. Only clear_kind and clear_ref
	// change, and an older mill does not retry a kind it does not know. The reason texts are
	// matched here and nowhere else.
	migration{Additive: true, SQL: `
UPDATE tasks SET clear_kind = 'budget', clear_ref = id
WHERE status = 'blocked' AND clear_kind IN ('', 'operator')
	AND instr(reason, 'task budget cannot cover') > 0;
UPDATE tasks SET clear_kind = 'budget', clear_ref = goal_id
WHERE status = 'blocked' AND clear_kind IN ('', 'operator') AND COALESCE(goal_id, '') <> ''
	AND instr(reason, 'goal budget exhausted for') > 0;
`},
	// 59: the step a running command is in and since when (see SetCommandStep), '' and NULL
	// when none. An older mill ignores them.
	migration{Additive: true, Backfill: addCommandStepColumns},
)

// commandsTableSQL creates the commands table of migration 55. task_id has no foreign key:
// a repository command has none. repo is the repository root of the command's task, or of
// the repository a repository command belongs to.
const commandsTableSQL = `
CREATE TABLE IF NOT EXISTS commands (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	kind       TEXT NOT NULL,
	task_id    TEXT NOT NULL DEFAULT '',
	repo       TEXT NOT NULL DEFAULT '',
	key        TEXT NOT NULL,
	input      TEXT NOT NULL DEFAULT '{}',
	status     TEXT NOT NULL,
	holder     TEXT NOT NULL DEFAULT '',
	priority   INTEGER NOT NULL DEFAULT 0,
	reason     TEXT NOT NULL DEFAULT '',
	outcome    TEXT NOT NULL DEFAULT '',
	waiting    TEXT NOT NULL DEFAULT '',
	result_ref TEXT NOT NULL DEFAULT '',
	queued_at  TEXT NOT NULL,
	claimed_at TEXT,
	started_at TEXT,
	ended_at   TEXT
);
`

// commandsCopySQL moves the rows of keeper_work into commands (migration 55), keeping ids.
const commandsCopySQL = `
INSERT INTO commands (id, kind, task_id, repo, key, status, holder, reason, outcome, waiting,
	queued_at, claimed_at, started_at, ended_at)
SELECT w.id, CASE WHEN w.kind = 'gate' THEN 'keeper-gate' ELSE w.kind END, w.task_id,
	COALESCE((SELECT t.repo_root FROM tasks t WHERE t.id = w.task_id), ''),
	(CASE WHEN w.kind = 'gate' THEN 'keeper-gate' ELSE w.kind END) || ' ' || w.task_id,
	w.state, w.owner, w.reason, w.outcome, w.waiting, w.queued_at, w.claimed_at, w.started_at, w.ended_at
FROM keeper_work w ORDER BY w.id;
UPDATE sqlite_sequence SET seq = COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'keeper_work'), 0)
	WHERE name = 'commands' AND seq < COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'keeper_work'), 0);
`

// commandsIndexSQL indexes commands (migration 55).
const commandsIndexSQL = `
CREATE UNIQUE INDEX IF NOT EXISTS commands_active ON commands(repo, key) WHERE status IN ('queued', 'running');
CREATE INDEX IF NOT EXISTS commands_status ON commands(status, queued_at);
`

// addRetryRequestTaskColumn adds retry_requests.task_id (migration 53) when it is missing: a
// database set back to an earlier version may still have it.
func addRetryRequestTaskColumn(ctx context.Context, tx *sql.Tx) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('retry_requests') WHERE name = 'task_id'`).Scan(&n); err != nil {
		return fmt.Errorf("read the columns of retry_requests: %w", err)
	}
	if n > 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE retry_requests ADD COLUMN task_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add column task_id to retry_requests: %w", err)
	}
	return nil
}

// addRestackWaitColumn adds tasks.restack_wait (migration 51) when it is missing: a database
// set back to an earlier version may still have it.
func addRestackWaitColumn(ctx context.Context, tx *sql.Tx) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name = 'restack_wait'`).Scan(&n); err != nil {
		return fmt.Errorf("read the columns of tasks: %w", err)
	}
	if n > 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE tasks ADD COLUMN restack_wait TEXT NULL`); err != nil {
		return fmt.Errorf("add column restack_wait to tasks: %w", err)
	}
	return nil
}

// addWaitColumn adds tasks.wait (migration 57) when it is missing: a database set back to an
// earlier version may still have it.
func addWaitColumn(ctx context.Context, tx *sql.Tx) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name = 'wait'`).Scan(&n); err != nil {
		return fmt.Errorf("read the columns of tasks: %w", err)
	}
	if n > 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE tasks ADD COLUMN wait TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add column wait to tasks: %w", err)
	}
	return nil
}

// migrateCommands is migration 55: it creates commands and moves the rows of keeper_work into
// it. A database set back to an earlier version may have commands and no keeper_work; it
// keeps its commands.
func migrateCommands(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, commandsTableSQL); err != nil {
		return fmt.Errorf("create table commands: %w", err)
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'keeper_work'`).Scan(&n); err != nil {
		return fmt.Errorf("look up table keeper_work: %w", err)
	}
	if n > 0 {
		if _, err := tx.ExecContext(ctx, commandsCopySQL); err != nil {
			return fmt.Errorf("copy keeper_work into commands: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DROP TABLE keeper_work`); err != nil {
			return fmt.Errorf("drop table keeper_work: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, commandsIndexSQL); err != nil {
		return fmt.Errorf("index commands: %w", err)
	}
	return nil
}

// addCommandStepColumns adds commands.step and step_since (migration 59) when they are
// missing: a database set back to an earlier version may still have them.
func addCommandStepColumns(ctx context.Context, tx *sql.Tx) error {
	for _, c := range []struct{ name, def string }{
		{"step", "TEXT NOT NULL DEFAULT ''"},
		{"step_since", "TEXT NULL"},
	} {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('commands') WHERE name = ?`, c.name).Scan(&n); err != nil {
			return fmt.Errorf("read the columns of commands: %w", err)
		}
		if n > 0 {
			continue
		}
		// The name and definition are constants above; ALTER TABLE takes no bound parameters.
		if _, err := tx.ExecContext(ctx, `ALTER TABLE commands ADD COLUMN `+c.name+` `+c.def); err != nil {
			return fmt.Errorf("add column %s to commands: %w", c.name, err)
		}
	}
	return nil
}

// addCommandClaimColumns adds keeper_work.claimed_at and waiting (migration 50) when they
// are missing: a database set back to an earlier version may still have them, or may have
// moved keeper_work into commands (migration 55) already.
func addCommandClaimColumns(ctx context.Context, tx *sql.Tx) error {
	var tables int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'keeper_work'`).Scan(&tables); err != nil {
		return fmt.Errorf("look up table keeper_work: %w", err)
	}
	if tables == 0 {
		return nil
	}
	for _, c := range []struct{ name, def string }{
		{"claimed_at", "TEXT NULL"},
		{"waiting", "TEXT NOT NULL DEFAULT ''"},
	} {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('keeper_work') WHERE name = ?`, c.name).Scan(&n); err != nil {
			return fmt.Errorf("read the columns of keeper_work: %w", err)
		}
		if n > 0 {
			continue
		}
		// The name and definition are constants above; ALTER TABLE takes no bound parameters.
		if _, err := tx.ExecContext(ctx, `ALTER TABLE keeper_work ADD COLUMN `+c.name+` `+c.def); err != nil {
			return fmt.Errorf("add column %s to keeper_work: %w", c.name, err)
		}
	}
	return nil
}

// addBlockClearColumns adds tasks.clear_kind, clear_ref and clear_free (migration 48) when
// they are missing: a database set back to an earlier version may still have them.
func addBlockClearColumns(ctx context.Context, tx *sql.Tx) error {
	for _, c := range []struct{ name, def string }{
		{"clear_kind", "TEXT NOT NULL DEFAULT ''"},
		{"clear_ref", "TEXT NOT NULL DEFAULT ''"},
		{"clear_free", "INTEGER NOT NULL DEFAULT 0"},
	} {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name = ?`, c.name).Scan(&n); err != nil {
			return fmt.Errorf("read the columns of tasks: %w", err)
		}
		if n > 0 {
			continue
		}
		// The name and definition are constants above; ALTER TABLE takes no bound parameters.
		if _, err := tx.ExecContext(ctx, `ALTER TABLE tasks ADD COLUMN `+c.name+` `+c.def); err != nil {
			return fmt.Errorf("add column %s to tasks: %w", c.name, err)
		}
	}
	return nil
}

// addPublishBlockCauseColumn adds tasks.publish_block_cause (migration 47) when it is
// missing: a database set back to an earlier version may still have it.
func addPublishBlockCauseColumn(ctx context.Context, tx *sql.Tx) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name = 'publish_block_cause'`).Scan(&n); err != nil {
		return fmt.Errorf("read the columns of tasks: %w", err)
	}
	if n > 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE tasks ADD COLUMN publish_block_cause TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("add column publish_block_cause to tasks: %w", err)
	}
	return nil
}

// addCPUColumn adds attempts.cpu_ms (migration 44) when it is missing: a database set back
// to an earlier version may still have it.
func addCPUColumn(ctx context.Context, tx *sql.Tx) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('attempts') WHERE name = 'cpu_ms'`).Scan(&n); err != nil {
		return fmt.Errorf("read the columns of attempts: %w", err)
	}
	if n > 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE attempts ADD COLUMN cpu_ms INTEGER NULL`); err != nil {
		return fmt.Errorf("add column cpu_ms to attempts: %w", err)
	}
	return nil
}

// LatestVersion is the schema version this build writes.
var LatestVersion = len(migrations)

// minReaderTable holds one row: the lowest schema version that can still read and write the
// database (min_reader), and the schema version that wrote it. It lives outside the
// migration list so every build can create and read it.
const minReaderTable = `
CREATE TABLE IF NOT EXISTS schema_min_reader (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	version    INTEGER NOT NULL,
	min_reader INTEGER NOT NULL
);
`

// minReaderVersion is the highest version among the non-additive migrations in list: an
// older mill at or above it understands every change the database has seen.
func minReaderVersion(list []migration) int {
	min := 0
	for i, m := range list {
		if !m.Additive {
			min = i + 1
		}
	}
	return min
}

// migrateAfterVersionRead, when set, is called by migrate right after it first reads the
// schema version and before it takes the migration lock. Tests use it to hold stores at a
// barrier.
var migrateAfterVersionRead func()

// migrateLockPoll is how often a held migration lock is retried.
const migrateLockPoll = 20 * time.Millisecond

// migrateLockTimeout bounds the wait for the migration lock. It only guards against a hang:
// a migration holding it normally finishes long before.
var migrateLockTimeout = 10 * time.Minute

// migrate brings the database up to len(list). A database newer than list opens unmigrated
// when its recorded minimum reader version is at most len(list); otherwise it is refused.
// When the database has a schema (version > 0) and a migration is pending, backup is called
// first with the old and new versions; if it fails nothing is migrated.
//
// When lockPath is set, the backup and the migrations run holding an exclusive flock on
// lockPath, and the version is read again once the lock is held: of several processes that
// open an outdated database at once, the first migrates it (and takes the backup) and the
// others find it current and do nothing.
func (s *Store) migrate(ctx context.Context, list []migration, lockPath string, backup func(old, new int) error) (err error) {
	latest := len(list)
	cur, err := s.SchemaVersion(ctx)
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if migrateAfterVersionRead != nil {
		migrateAfterVersionRead()
	}
	if cur == latest {
		return nil
	}
	if cur < latest && lockPath != "" {
		f, err := lockMigrations(ctx, lockPath)
		if err != nil {
			return err
		}
		defer func() {
			// Closing the descriptor releases the flock too; unlock first so the release does
			// not depend on close succeeding.
			uerr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			cerr := f.Close()
			if uerr != nil || cerr != nil {
				err = errors.Join(err, fmt.Errorf("release the migration lock %s: %w", lockPath, errors.Join(uerr, cerr)))
			}
		}()
		// Another process may have migrated while this one waited for the lock.
		if cur, err = s.SchemaVersion(ctx); err != nil {
			return fmt.Errorf("read schema version after taking the migration lock %s: %w", lockPath, err)
		}
		if cur == latest {
			return nil
		}
	}
	if cur > latest {
		min, ok, err := s.recordedMinReader(ctx, cur)
		if err != nil {
			return fmt.Errorf("read minimum reader schema version: %w", err)
		}
		if ok && latest >= min {
			return nil
		}
		return &SchemaNewerError{DB: cur, Known: latest}
	}
	if cur > 0 && backup != nil {
		if err := backup(cur, latest); err != nil {
			return fmt.Errorf("backup before migrating schema v%d to v%d failed, nothing was migrated (the database is still at v%d); fix the backups directory or free disk space and retry: %w", cur, latest, cur, err)
		}
	}
	for v := cur; v < latest; v++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("migration %d: begin transaction: %w", v+1, err)
		}
		if _, err := tx.ExecContext(ctx, list[v].SQL); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", v+1, err)
		}
		if list[v].Backfill != nil {
			if err := list[v].Backfill(ctx, tx); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration %d: %w", v+1, err)
			}
		}
		if _, err := tx.ExecContext(ctx, minReaderTable); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: create schema_min_reader: %w", v+1, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_min_reader (id, version, min_reader) VALUES (1, ?, ?)
			 ON CONFLICT(id) DO UPDATE SET version = excluded.version, min_reader = excluded.min_reader`,
			v+1, minReaderVersion(list[:v+1])); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: record minimum reader version: %w", v+1, err)
		}
		// PRAGMA does not accept bound parameters; v is an int we control.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", v+1)); err != nil {
			tx.Rollback()
			return fmt.Errorf("set schema version %d: %w", v+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", v+1, err)
		}
	}
	return nil
}

// lockMigrations opens lockPath (creating it if missing) and takes an exclusive flock on it,
// retrying until it succeeds, migrateLockTimeout passes or ctx is done. The returned file
// holds the lock. The file is never deleted.
func lockMigrations(ctx context.Context, lockPath string) (*os.File, error) {
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open the migration lock %s: %w; check that its directory is writable", lockPath, err)
	}
	deadline := time.NewTimer(migrateLockTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(migrateLockPoll)
	defer tick.Stop()
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return nil, errors.Join(fmt.Errorf("flock the migration lock %s: %w", lockPath, err), f.Close())
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			return nil, errors.Join(fmt.Errorf("migration lock %s still held after %v: another mill process may be stuck migrating the database; stop it and retry", lockPath, migrateLockTimeout), f.Close())
		case <-ctx.Done():
			return nil, errors.Join(fmt.Errorf("wait for the migration lock %s: %w; another mill process is migrating the database, retry when it finishes", lockPath, ctx.Err()), f.Close())
		}
	}
}

// ErrSchemaNewer matches a *SchemaNewerError with errors.Is.
var ErrSchemaNewer = errors.New("the mill database was migrated by a newer mill")

// SchemaNewerError reports a database whose schema version DB is above the Known version of
// this binary and whose recorded minimum reader version does not admit it: a newer mill
// migrated it, and this process must restart onto that binary.
type SchemaNewerError struct {
	DB    int
	Known int
}

func (e *SchemaNewerError) Error() string {
	return fmt.Sprintf("the mill database was migrated by a newer mill (schema %d, this binary knows %d): restart onto the new binary", e.DB, e.Known)
}

// Is makes errors.Is(err, ErrSchemaNewer) hold for a *SchemaNewerError.
func (e *SchemaNewerError) Is(target error) bool { return target == ErrSchemaNewer }

// CheckSchema reports whether the database is still readable by this binary: nil when its
// schema version is the one the store opened with or a newer one whose recorded minimum
// reader version is at most that, *SchemaNewerError when a newer mill migrated it beyond
// what this binary can read. It reads only PRAGMA user_version and schema_min_reader, so a
// newer schema cannot break it.
func (s *Store) CheckSchema(ctx context.Context) error {
	cur, err := s.SchemaVersion(ctx)
	if err != nil {
		return fmt.Errorf("read the schema version of the mill database: %w", err)
	}
	if cur <= s.known {
		return nil
	}
	min, ok, err := s.recordedMinReader(ctx, cur)
	if err != nil {
		return fmt.Errorf("read the minimum reader schema version of the mill database: %w", err)
	}
	if ok && s.known >= min {
		return nil
	}
	return &SchemaNewerError{DB: cur, Known: s.known}
}

// recordedMinReader returns the minimum reader version the database records; ok is false
// when the database predates the record or the record was not written at schema version
// cur, so it cannot vouch for the current schema.
func (s *Store) recordedMinReader(ctx context.Context, cur int) (min int, ok bool, err error) {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_min_reader'`).Scan(&n); err != nil {
		return 0, false, err
	}
	if n == 0 {
		return 0, false, nil
	}
	var version int
	err = s.db.QueryRowContext(ctx,
		`SELECT version, min_reader FROM schema_min_reader WHERE id = 1`).Scan(&version, &min)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if version != cur {
		return 0, false, nil
	}
	return min, true, nil
}
