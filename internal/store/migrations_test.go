package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
)

// openWith opens path with an injected migration list.
func openWith(ctx context.Context, path string, list []migration) (*Store, error) {
	return Open(ctx, path, Options{Now: func() time.Time { return fixed }, migrations: list})
}

// withExtra returns the build's migrations followed by extra, as a newer mill would have.
func withExtra(extra ...migration) []migration {
	list := append([]migration(nil), migrations[:LatestVersion]...)
	return append(list, extra...)
}

func readMinReader(t *testing.T, s *Store) (version, minReader int) {
	t.Helper()
	if err := s.DB().QueryRow(`SELECT version, min_reader FROM schema_min_reader WHERE id = 1`).
		Scan(&version, &minReader); err != nil {
		t.Fatalf("read schema_min_reader: %v", err)
	}
	return version, minReader
}

func TestMigrationsDeclareAdditiveFlag(t *testing.T) {
	t.Parallel()
	// Only migration 3 rewrites existing rows; every other one adds tables or columns.
	want := map[int]bool{3: false}
	if len(migrations) < 14 {
		t.Fatalf("len(migrations) = %d, want >= 14", len(migrations))
	}
	for i, m := range migrations[:14] {
		additive, ok := want[i+1]
		if !ok {
			additive = true
		}
		if m.Additive != additive {
			t.Errorf("migration %d: Additive = %v, want %v", i+1, m.Additive, additive)
		}
	}
}

func TestMigrationRecordsMinimumReaderVersion(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	version, minReader := readMinReader(t, s)
	if version != LatestVersion || minReader != minReaderVersion(migrations[:LatestVersion]) || minReader < 3 {
		t.Fatalf("schema_min_reader = (%d, %d), want (%d, %d)",
			version, minReader, LatestVersion, minReaderVersion(migrations[:LatestVersion]))
	}
}

func TestOlderMillOpensDatabaseWithNewerAdditiveMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	newer := withExtra(migration{Additive: true, SQL: `
CREATE TABLE future_things (id TEXT PRIMARY KEY);
ALTER TABLE goals ADD COLUMN future_note TEXT NOT NULL DEFAULT '';
`})
	s, err := openWith(ctx, path, newer)
	if err != nil {
		t.Fatalf("open with newer list: %v", err)
	}
	before, err := s.CreateGoal(ctx, "written by newer mill", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	old := open(t, path)
	if v, err := old.SchemaVersion(ctx); err != nil || v != LatestVersion+1 {
		t.Fatalf("schema version = %d, %v; want %d (left unmigrated)", v, err, LatestVersion+1)
	}
	if g, err := old.GetGoal(ctx, before.ID); err != nil || g.Title != "written by newer mill" {
		t.Fatalf("GetGoal = %+v, %v", g, err)
	}
	after, err := old.CreateGoal(ctx, "written by older mill", nil)
	if err != nil {
		t.Fatalf("CreateGoal on newer additive schema: %v", err)
	}
	if err := old.SetGoalStatus(ctx, after.ID, "blocked", "test"); err != nil {
		t.Fatalf("SetGoalStatus: %v", err)
	}
	goals, err := old.ListGoals(ctx)
	if err != nil || len(goals) != 2 {
		t.Fatalf("ListGoals = %d goals, %v; want 2", len(goals), err)
	}
	if _, err := old.AppendEvent(ctx, "test", after.ID, "", nil); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	old.Close()

	// The newer mill still opens it, finding nothing to migrate.
	s2, err := openWith(ctx, path, newer)
	if err != nil {
		t.Fatalf("reopen with newer list: %v", err)
	}
	defer s2.Close()
	if v, _ := s2.SchemaVersion(ctx); v != LatestVersion+1 {
		t.Fatalf("schema version = %d, want %d", v, LatestVersion+1)
	}
}

func TestRefusesNewerSchemaWithNonAdditiveMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	newer := withExtra(
		migration{Additive: false, SQL: `UPDATE goals SET title = upper(title);`},
		migration{Additive: true, SQL: `CREATE TABLE future_things (id TEXT PRIMARY KEY);`},
	)
	s, err := openWith(ctx, path, newer)
	if err != nil {
		t.Fatalf("open with newer list: %v", err)
	}
	s.Close()

	_, err = Open(ctx, path, Options{})
	if !errors.Is(err, ErrSchemaNewer) || !strings.Contains(err.Error(), "restart onto the new binary") {
		t.Fatalf("err = %v, want refusal asking to restart onto the new binary", err)
	}
	// A mill that knows the non-additive migration opens it.
	s2, err := openWith(ctx, path, newer[:LatestVersion+1])
	if err != nil {
		t.Fatalf("open with list including the non-additive migration: %v", err)
	}
	s2.Close()
}

func TestRefusesNewerSchemaWithoutMinimumReaderRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	s, err := openWith(ctx, path, withExtra(migration{Additive: true, SQL: `CREATE TABLE future_things (id TEXT PRIMARY KEY);`}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `DROP TABLE schema_min_reader`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	_, err = Open(ctx, path, Options{})
	if !errors.Is(err, ErrSchemaNewer) || !strings.Contains(err.Error(), "restart onto the new binary") {
		t.Fatalf("err = %v, want refusal asking to restart onto the new binary", err)
	}
}

func TestMigrationAddsMinimumReaderRecordToExistingDatabase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	s, err := openWith(ctx, path, migrations[:LatestVersion-1])
	if err != nil {
		t.Fatal(err)
	}
	// A database written before the record existed.
	if _, err := s.DB().ExecContext(ctx, `DROP TABLE schema_min_reader`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2 := open(t, path)
	version, minReader := readMinReader(t, s2)
	if version != LatestVersion || minReader != minReaderVersion(migrations[:LatestVersion]) {
		t.Fatalf("schema_min_reader = (%d, %d), want (%d, %d)",
			version, minReader, LatestVersion, minReaderVersion(migrations[:LatestVersion]))
	}
}

func TestMigrationAddsGateSlotHolderColumnsWithoutRaisingMinimumReader(t *testing.T) {
	t.Parallel()
	if len(migrations) < 15 || !migrations[14].Additive {
		t.Fatalf("migration 15 missing or not additive")
	}
	s := newStore(t)
	for _, col := range []string{"executable", "command"} {
		var n int
		if err := s.DB().QueryRow(`SELECT count(*) FROM pragma_table_info('gate_slots') WHERE name = ?`, col).Scan(&n); err != nil {
			t.Fatalf("read gate_slots columns: %v", err)
		}
		if n != 1 {
			t.Errorf("gate_slots column %q missing after Open", col)
		}
	}
	_, minReader := readMinReader(t, s)
	if want := blockStateMinReaderAfter(minReaderVersion(migrations[:14])); minReader != want {
		t.Fatalf("min_reader = %d after migration 15, want %d (unchanged)", minReader, want)
	}
}

func TestMigrationAddsPRCommentsTableAdditively(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	i := -1
	for n, m := range migrations[:LatestVersion] {
		if strings.Contains(m.SQL, "CREATE TABLE pr_comments") {
			i = n
		}
	}
	if i < 0 || !migrations[i].Additive {
		t.Fatalf("no additive migration creates pr_comments (found at index %d)", i)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	if _, err := s.DB().Exec(`INSERT INTO pr_comments (task_id, comment_id, state, first_seen, updated_at)
		VALUES ('t', 'c', 'bogus', 'x', 'x')`); err == nil {
		t.Fatal("pr_comments accepted state bogus")
	}
}

func TestMigrationAddsEventHookStateToExistingRepoState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	i := -1
	for n, m := range migrations[:LatestVersion] {
		if strings.Contains(m.SQL, "ADD COLUMN event_seq") {
			i = n
		}
	}
	if i < 0 || !migrations[i].Additive {
		t.Fatalf("no additive migration adds the on_event cursor (found at index %d)", i)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	if err := old.RecordMergeCheck(ctx, "/work/alpha", fixed); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	if at, ok, err := s.LastMergeCheck(ctx, "/work/alpha"); err != nil || !ok || !at.Equal(fixed) {
		t.Fatalf("LastMergeCheck after migration = %v, %v, %v; want the recorded check kept", at, ok, err)
	}
	if keys, init, err := s.ReportedNeeds(ctx, "/work/alpha"); err != nil || init || keys != nil {
		t.Fatalf("ReportedNeeds after migration = %v, %v, %v; want none", keys, init, err)
	}
	c, ok, err := s.ClaimEventHookRange(ctx, "/work/alpha", NewClaimerFor("run", []string{"mill", "run"}))
	if err != nil || !ok || !c.Initialized {
		t.Fatalf("first claim after migration = %+v, %v, %v; want the cursor initialized", c, ok, err)
	}
}

// blockStateMinReaderAfter returns the min_reader of a database that recorded old once every
// later migration has run: unchanged unless a later migration is not additive.
func blockStateMinReaderAfter(old int) int {
	if m := minReaderVersion(migrations); m > old {
		return m
	}
	return old
}

func TestMigrationAddsFlakyFixesToAnExistingDatabase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:32])
	if err != nil {
		t.Fatal(err)
	}
	g, err := old.CreateGoal(ctx, "before", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if !migrations[32].Additive {
		t.Error("migration 33 is not additive")
	}
	s := open(t, path)
	if _, err := s.GetGoal(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	a := flakyGoalTest("TestA")
	if _, created := flakyGoalPropose(t, s, []FlakyName{a}, a); created != "g2" {
		t.Errorf("created goal %s, want g2", created)
	}
}

func TestMigrationAddsGoalRunRequestTablesAdditively(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	i := -1
	for n, m := range migrations[:LatestVersion] {
		if strings.Contains(m.SQL, "CREATE TABLE IF NOT EXISTS goal_run_requests") {
			i = n
		}
	}
	if i < 0 || !migrations[i].Additive {
		t.Fatalf("no additive migration creates goal_run_requests (found at index %d)", i)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	for _, table := range []string{"goal_run_requests", "goal_run_closed"} {
		var n int
		if err := s.DB().QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatalf("table %s missing after migrating an older database: %v", table, err)
		}
	}
}

func TestMigrationAddsTaskBudgetGrantsToAnExistingDatabase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	i := -1
	for n, m := range migrations[:LatestVersion] {
		if strings.Contains(m.SQL, "CREATE TABLE IF NOT EXISTS task_budget_grants") {
			i = n
		}
	}
	if i < 0 || !migrations[i].Additive {
		t.Fatalf("no additive migration creates task_budget_grants (found at index %d)", i)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	reserveGoal(t, old, 1)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	if _, err := s.GetTask(ctx, "g1/t0"); err != nil {
		t.Fatalf("task from before the migration: %v", err)
	}
	if err := s.GrantTaskBudget(ctx, "g1/t0", budget.Limits{USD: 1}, "me", OpOriginCLI); err != nil {
		t.Fatal(err)
	}
	if gs, err := s.TaskBudgetGrants(ctx, "g1/t0"); err != nil || len(gs) != 1 {
		t.Fatalf("grants = %+v, %v; want one", gs, err)
	}
}

func TestCommandMigrationAddsClaimAndWaitingColumnsToAnExistingDatabase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	// Migration 50 adds the columns: open the database as the mill just before it.
	const i = 49
	if !migrations[i].Additive {
		t.Fatalf("migration %d is not additive", i+1)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := old.DB().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('keeper_work') WHERE name IN ('claimed_at', 'waiting')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("keeper_work has %d of the new columns before migration %d (%v); want none", n, i+1, err)
	}
	reserveGoal(t, old, 1)
	if _, err := old.DB().Exec(`INSERT INTO keeper_work (kind, task_id, state, queued_at) VALUES ('gate', 'g1/t0', 'queued', ?)`, fixed.UTC().Format(timeLayout)); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	st := open(t, path)
	if v, err := st.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("schema version = %d, %v; want %d", v, err, LatestVersion)
	}
	ws, err := st.CommandQueue(ctx)
	if err != nil {
		t.Fatalf("CommandQueue after migrating an older database: %v", err)
	}
	if len(ws) != 1 || !ws[0].ClaimedAt.IsZero() || ws[0].Waiting != "" {
		t.Errorf("queue = %+v; want the old item, unclaimed and waiting on nothing", ws)
	}
}

func TestCommandsMigrationKeepsKeeperWorkRowsAndIds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	// Migration 55 moves keeper_work into commands: open the database as the mill just before it.
	const i = 54
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	reserveGoal(t, old, 2)
	ts := func(d time.Duration) string { return fixed.Add(d).UTC().Format(timeLayout) }
	if _, err := old.DB().Exec(`INSERT INTO keeper_work (id, kind, task_id, reason, state, owner, queued_at, claimed_at, started_at, waiting)
		VALUES (5, 'gate', 'g1/t0', 'restacked', 'running', 'owner-1', ?, ?, ?, ''),
		       (9, 'ci-fix', 'g1/t1', 'CI failed', 'queued', '', ?, NULL, NULL, '')`,
		ts(0), ts(time.Second), ts(2*time.Second), ts(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	st := open(t, path)
	if v, err := st.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("schema version = %d, %v; want %d", v, err, LatestVersion)
	}
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'keeper_work'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("keeper_work still exists (%d, %v); want it replaced", n, err)
	}
	ws, err := st.CommandQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 2 {
		t.Fatalf("queue = %+v; want the two old items", ws)
	}
	gate, fix := ws[0], ws[1]
	if gate.ID != 5 || gate.Kind != CommandKeeperGate || gate.TaskID != "g1/t0" || gate.State != CommandRunning ||
		gate.Holder != "owner-1" || gate.Key != "keeper-gate g1/t0" || gate.Reason != "restacked" ||
		!gate.QueuedAt.Equal(fixed) || !gate.ClaimedAt.Equal(fixed.Add(time.Second)) || !gate.StartedAt.Equal(fixed.Add(2*time.Second)) {
		t.Errorf("former gate item = %+v; want id 5, keeper-gate, running for owner-1 with its times", gate)
	}
	if fix.ID != 9 || fix.Kind != CommandCIFix || fix.State != CommandQueued || fix.Holder != "" || fix.Key != "ci-fix g1/t1" ||
		!fix.QueuedAt.Equal(fixed.Add(3*time.Second)) || !fix.ClaimedAt.IsZero() || string(fix.Input) != "{}" {
		t.Errorf("former ci-fix item = %+v; want id 9, queued, unclaimed", fix)
	}
	// The migrated active rows still keep a second command of their key out.
	if id, queued, err := st.QueueCommand(ctx, QueueSpec{Kind: CommandKeeperGate, TaskID: "g1/t0"}, fixed); err != nil || queued || id != 5 {
		t.Errorf("QueueCommand(keeper-gate g1/t0) = (%d, %v, %v); want (5, false, nil)", id, queued, err)
	}
	// New ids continue after the migrated ones.
	id, queued, err := st.QueueCommand(ctx, QueueSpec{Kind: CommandRetryHeld, TaskID: "g1/t0"}, fixed)
	if err != nil || !queued || id <= 9 {
		t.Errorf("QueueCommand(retry-held) = (%d, %v, %v); want a new id after 9", id, queued, err)
	}
}
