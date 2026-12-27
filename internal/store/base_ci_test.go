package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// baseCIEvents returns the data of the events of kind recorded for root, oldest first.
func baseCIEvents(t *testing.T, s *Store, kind, root string) []map[string]any {
	t.Helper()
	rows, err := s.DB().Query(`SELECT data, COALESCE(goal_id, ''), COALESCE(task_id, '') FROM events
		WHERE kind = ? AND json_extract(data, '$.root') = ? ORDER BY seq`, kind, root)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var data, goal, task string
		if err := rows.Scan(&data, &goal, &task); err != nil {
			t.Fatal(err)
		}
		if goal != "" || task != "" {
			t.Errorf("%s event has goal %q task %q; want neither (scope none)", kind, goal, task)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(data), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func redBase(head string) BaseCI {
	return BaseCI{Branch: "master", HeadSHA: head, State: BaseCIRed, RunURL: "https://ci/run/" + head,
		Checks: []BaseCICheck{{Name: "test", URL: "https://ci/check", Named: true,
			Tests: []BaseCITest{{Pkg: "./internal/x", Name: "TestX"}}}}}
}

func mustRecordBaseCI(t *testing.T, s *Store, root string, b BaseCI) bool {
	t.Helper()
	changed, err := s.RecordBaseCI(context.Background(), root, b)
	if err != nil {
		t.Fatalf("RecordBaseCI(%s, %+v): %v", root, b, err)
	}
	return changed
}

func TestRecordBaseCIRedHeadRecordsOneBaseRedEvent(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	if !mustRecordBaseCI(t, s, "/repo/a", redBase("aaa")) {
		t.Error("first red record reported no change")
	}
	if mustRecordBaseCI(t, s, "/repo/a", redBase("aaa")) {
		t.Error("the same red record again reported a change")
	}
	ev := baseCIEvents(t, s, "base-red", "/repo/a")
	if len(ev) != 1 {
		t.Fatalf("base-red events after the same red head twice = %d; want 1", len(ev))
	}
	if ev[0]["branch"] != "master" || ev[0]["head_sha"] != "aaa" || ev[0]["run_url"] != "https://ci/run/aaa" || ev[0]["root"] != "/repo/a" {
		t.Errorf("base-red data = %v", ev[0])
	}
	checks, _ := ev[0]["checks"].([]any)
	if len(checks) != 1 {
		t.Fatalf("base-red checks = %v; want one check", ev[0]["checks"])
	}
	c := checks[0].(map[string]any)
	if c["name"] != "test" || c["url"] != "https://ci/check" || c["named"] != true {
		t.Errorf("base-red check = %v", c)
	}
	if tests, _ := c["tests"].([]any); len(tests) != 1 || tests[0].(map[string]any)["pkg"] != "./internal/x" || tests[0].(map[string]any)["name"] != "TestX" {
		t.Errorf("base-red check tests = %v", c["tests"])
	}

	mustRecordBaseCI(t, s, "/repo/a", redBase("bbb"))
	if ev := baseCIEvents(t, s, "base-red", "/repo/a"); len(ev) != 2 || ev[1]["head_sha"] != "bbb" {
		t.Errorf("base-red events after a new red head = %v; want a second one for bbb", ev)
	}
	// Another repository at the same head gets its own event.
	mustRecordBaseCI(t, s, "/repo/b", redBase("bbb"))
	if ev := baseCIEvents(t, s, "base-red", "/repo/b"); len(ev) != 1 {
		t.Errorf("base-red events of /repo/b = %d; want 1", len(ev))
	}
}

func TestRecordBaseCIGreenAfterRedRecordsOneBaseGreenEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	mustRecordBaseCI(t, s, "/repo/a", redBase("aaa"))
	green := BaseCI{Branch: "master", HeadSHA: "bbb", State: BaseCIGreen, RunURL: "https://ci/run/bbb"}
	if !mustRecordBaseCI(t, s, "/repo/a", green) {
		t.Error("green after red reported no change")
	}
	ev := baseCIEvents(t, s, "base-green", "/repo/a")
	if len(ev) != 1 {
		t.Fatalf("base-green events after green after red = %d; want 1", len(ev))
	}
	if ev[0]["branch"] != "master" || ev[0]["head_sha"] != "bbb" || ev[0]["root"] != "/repo/a" {
		t.Errorf("base-green data = %v", ev[0])
	}
	if got, ok, err := s.BaseCI(ctx, "/repo/a"); err != nil || !ok || got.State != BaseCIGreen || got.HeadSHA != "bbb" {
		t.Errorf("BaseCI after green = %+v, %v, %v; want green at bbb", got, ok, err)
	}

	green.HeadSHA = "ccc"
	mustRecordBaseCI(t, s, "/repo/a", green)
	if ev := baseCIEvents(t, s, "base-green", "/repo/a"); len(ev) != 1 {
		t.Errorf("base-green events after green after green = %d; want 1", len(ev))
	}
	// Green on a repository with no row is not a recovery.
	mustRecordBaseCI(t, s, "/repo/b", green)
	if ev := baseCIEvents(t, s, "base-green", "/repo/b"); len(ev) != 0 {
		t.Errorf("base-green events of a first green = %d; want 0", len(ev))
	}
}

func TestRecordBaseCIPendingKeepsRedRowOfSameHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	mustRecordBaseCI(t, s, "/repo/a", redBase("aaa"))
	if mustRecordBaseCI(t, s, "/repo/a", BaseCI{Branch: "master", HeadSHA: "aaa", State: BaseCIPending}) {
		t.Error("pending over red of the same head reported a change")
	}
	got, ok, err := s.BaseCI(ctx, "/repo/a")
	if err != nil || !ok || got.State != BaseCIRed || got.HeadSHA != "aaa" || got.RunURL != "https://ci/run/aaa" {
		t.Errorf("BaseCI after pending of the same head = %+v, %v, %v; want the red row", got, ok, err)
	}

	// Pending of a new head replaces the row, and records no event.
	if !mustRecordBaseCI(t, s, "/repo/a", BaseCI{Branch: "master", HeadSHA: "bbb", State: BaseCIPending}) {
		t.Error("pending of a new head reported no change")
	}
	if got, _, _ := s.BaseCI(ctx, "/repo/a"); got.State != BaseCIPending || got.HeadSHA != "bbb" {
		t.Errorf("BaseCI after pending of a new head = %+v; want pending at bbb", got)
	}
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM events WHERE kind IN ('base-red', 'base-green')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("base events = %d; want only the first base-red", n)
	}
}

func TestBaseCIReturnsStoredRowAndNoneForUnknownRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if got, ok, err := s.BaseCI(ctx, "/repo/none"); err != nil || ok {
		t.Errorf("BaseCI of a repository with no row = %+v, %v, %v; want ok=false", got, ok, err)
	}
	want := redBase("aaa")
	mustRecordBaseCI(t, s, "/repo/a", want)
	got, ok, err := s.BaseCI(ctx, "/repo/a")
	if err != nil || !ok {
		t.Fatalf("BaseCI = %+v, %v, %v; want the row", got, ok, err)
	}
	if !got.UpdatedAt.Equal(fixed) {
		t.Errorf("UpdatedAt = %v; want the store clock %v", got.UpdatedAt, fixed)
	}
	got.UpdatedAt = want.UpdatedAt
	if !reflect.DeepEqual(got, want) {
		t.Errorf("BaseCI = %+v; want %+v", got, want)
	}
}

func TestRecordBaseCIRejectsUnknownStateAndEmptyRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if _, err := s.RecordBaseCI(ctx, "/repo/a", BaseCI{Branch: "master", HeadSHA: "aaa", State: "orange"}); err == nil {
		t.Error("RecordBaseCI accepted state orange")
	}
	if _, err := s.RecordBaseCI(ctx, "", redBase("aaa")); err == nil {
		t.Error("RecordBaseCI accepted an empty root")
	}
	if _, ok, err := s.BaseCI(ctx, "/repo/a"); err != nil || ok {
		t.Errorf("BaseCI after rejected records = %v, %v; want none", ok, err)
	}
}

func TestBaseCIMigrationAppliesToExistingStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	i := -1
	for n, m := range migrations[:LatestVersion] {
		if strings.Contains(m.SQL, "CREATE TABLE IF NOT EXISTS base_ci ") {
			i = n
		}
	}
	if i < 0 || !migrations[i].Additive {
		t.Fatalf("no additive migration creates base_ci (found at index %d)", i)
	}
	old, err := openWith(ctx, path, migrations[:i])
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
	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("schema version = %d, %v; want %d", v, err, LatestVersion)
	}
	if _, err := s.GetGoal(ctx, g.ID); err != nil {
		t.Errorf("goal %s lost by the migration: %v", g.ID, err)
	}
	if _, ok, err := s.BaseCI(ctx, "/repo/a"); err != nil || ok {
		t.Errorf("BaseCI after migration = %v, %v; want none", ok, err)
	}
	mustRecordBaseCI(t, s, "/repo/a", redBase("aaa"))
	if got, ok, err := s.BaseCI(ctx, "/repo/a"); err != nil || !ok || got.State != BaseCIRed {
		t.Errorf("BaseCI after a record on the migrated store = %+v, %v, %v; want red", got, ok, err)
	}
}
