package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// autoRetryRepo is a retryHeldRepo whose task g1/a, moved onto main's tip, is held from
// status from for the flaky tests of fixes, each fixed by its own open goal (fixes[test]).
type autoRetryRepo struct {
	retryHeldRepo
	rs    *store.Store // scoped to the repository: fix goals belong to one
	fixes map[string]string
}

func newAutoRetryRepo(t *testing.T, tests ...string) autoRetryRepo {
	t.Helper()
	ctx := context.Background()
	h := autoRetryRepo{retryHeldRepo: newRetryHeldRepo(t, store.TaskVerified), fixes: map[string]string{}}
	rs, err := store.Open(ctx, project.PathsAt(h.root).DB, store.Options{Repo: store.Repo{Root: h.root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rs.Close() })
	h.rs = rs
	var goals []string
	for _, test := range tests {
		pl := plan.Plan{Goal: "Fix " + test, Assumptions: []string{}, Tasks: []taskspec.Spec{
			{ID: "fix", Title: "Fix " + test, Kind: "test", Spec: "x", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"}}}
		_, id, err := rs.ProposeFlakyFix(ctx, "g1/a", []store.FlakyName{{Kind: store.FlakyTest, Name: test}},
			func([]store.FlakyName) (string, json.RawMessage, error) {
				raw, err := json.Marshal(pl)
				return pl.Goal, raw, err
			})
		if err != nil {
			t.Fatal(err)
		}
		if err := rs.ApproveGoal(ctx, id, pl); err != nil {
			t.Fatal(err)
		}
		h.fixes[test] = id
		goals = append(goals, id)
	}
	// A first sync moves g1/a onto main's tip; then a gate there holds it for the flaky tests,
	// as a sync or keep gate does: its base does not move again.
	if r := h.sync(t); r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	h.from = h.task(t, "g1/a").Status
	// The gate that held it was flaky, so no pass is recorded for reuse at its head: from here
	// on the gate runs another command line (same script), whose passes none are recorded yet.
	cfgPath := project.PathsAt(h.root).Config
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(h.gateDir, "gate.sh")
	old := `check_cmd = "sh ` + script + `"`
	if !strings.Contains(string(b), old) {
		t.Fatalf("config lacks %s:\n%s", old, b)
	}
	b = []byte(strings.Replace(string(b), old, `check_cmd = "sh `+script+` held"`, 1))
	if err := os.WriteFile(cfgPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	br, err := rs.GetBranch(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	gitC(t, h.root, "merge-base", "--is-ancestor", h.tip, br.Name)
	d := store.GateFlakyBlockedData{Attempt: 1, Commands: []string{"go test ./..."},
		Tests: map[string][]string{"go test ./...": tests}, Goals: goals, Phase: "sync", Head: br.HeadSHA}
	if err := rs.HoldFlaky(ctx, "g1/a", h.from, "flaky test: its fix is proposed", d); err != nil {
		t.Fatal(err)
	}
	h.attempts = h.countAttempts(t)
	for _, e := range h.events(t) {
		h.seq = e.Seq
	}
	return h
}

// land makes the fix goal of test land, in main's tip.
func (h autoRetryRepo) land(t *testing.T, test string) {
	t.Helper()
	ctx := context.Background()
	id := h.fixes[test]
	storetest.SetStatus(t, h.rs, id+"/fix", store.TaskLanded)
	if err := h.rs.SetGoalStatus(ctx, id, store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.rs.AppendEvent(ctx, "task-landed", id, id+"/fix", map[string]string{"commit": h.tip, "method": "squash"}); err != nil {
		t.Fatal(err)
	}
}

// gates is the number of gates run so far, and the head of the last one.
func (h autoRetryRepo) gates(t *testing.T) (int, string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.gateDir, "heads"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	lines := strings.Fields(string(b))
	if len(lines) == 0 {
		return 0, ""
	}
	return len(lines), lines[len(lines)-1]
}

// sync runs `mill sync` with an injected clock and millisecond polling.
func (h autoRetryRepo) sync(t *testing.T) result {
	t.Helper()
	var tick atomic.Int64
	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base.Add(time.Duration(tick.Add(1)) * time.Millisecond) }
	getenv := func(k string) string {
		if k == store.OpOriginEnv {
			return store.OpOriginAuto
		}
		return os.Getenv(k)
	}
	return runEnv(t, h.root, Env{SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, Getenv: getenv, Now: now}, "sync")
}

// autoRetries returns the operator-action events of goal g1 of origin auto.
func (h autoRetryRepo) autoRetries(t *testing.T) []store.OperatorActionData {
	t.Helper()
	var out []store.OperatorActionData
	for _, e := range h.events(t) {
		if e.Kind != "operator-action" {
			continue
		}
		var d store.OperatorActionData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Origin == store.OpOriginAuto {
			out = append(out, d)
		}
	}
	return out
}

// wantHeld checks that g1/a is still held, untouched by the pass r.
func (h autoRetryRepo) wantHeld(t *testing.T, r result, gatesBefore int) {
	t.Helper()
	tk := h.task(t, "g1/a")
	if tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != h.from {
		t.Fatalf("g1/a = %s (%s) from %q, want it held from %s\n%s%s", tk.Status, tk.Reason, tk.RestackBlockedFrom, h.from, r.stdout, r.stderr)
	}
	if n, _ := h.gates(t); n != gatesBefore {
		t.Errorf("gates = %d, want %d: a held task was gated", n, gatesBefore)
	}
	if strings.Contains(r.stdout, "retried") || len(h.autoRetries(t)) != 0 {
		t.Errorf("a held task was retried:\n%s", r.stdout)
	}
}

func TestFlakyAutoRetryRetriesTheHeldTaskOnceItsFixLands(t *testing.T) {
	t.Parallel()
	h := newAutoRetryRepo(t, "TestX")
	gates, _ := h.gates(t)
	r := h.sync(t)
	h.wantHeld(t, r, gates)

	h.land(t, "TestX")
	r = h.sync(t)
	h.want(t, h.from, r)
	n, head := h.gates(t)
	if n != gates+1 {
		t.Fatalf("gates = %d, want %d: the retry gates the task once\n%s%s", n, gates+1, r.stdout, r.stderr)
	}
	gitC(t, h.root, "merge-base", "--is-ancestor", h.tip, head) // the gate ran at the new base
}

func TestFlakyAutoRetryKeepsATaskHeldUntilEveryFixLands(t *testing.T) {
	t.Parallel()
	h := newAutoRetryRepo(t, "TestX", "TestY")
	gates, _ := h.gates(t)
	h.land(t, "TestX")
	r := h.sync(t)
	h.wantHeld(t, r, gates)

	h.land(t, "TestY")
	r = h.sync(t)
	h.want(t, h.from, r)
	want := "g1/a: its flaky fix " + h.fixes["TestX"] + ", " + h.fixes["TestY"] + " landed; retried: " + h.from
	if !strings.Contains(r.stdout, want) {
		t.Errorf("sync output lacks %q:\n%s", want, r.stdout)
	}
}

func TestFlakyAutoRetryIsRecordedWithOriginAutoAndPrinted(t *testing.T) {
	t.Parallel()
	h := newAutoRetryRepo(t, "TestX")
	h.land(t, "TestX")
	r := h.sync(t)
	if r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	fix := h.fixes["TestX"]
	if want := "g1/a: its flaky fix " + fix + " landed; retried: " + h.from + "\n"; !strings.Contains(r.stdout, want) {
		t.Errorf("sync output lacks %q:\n%s", want, r.stdout)
	}
	got := h.autoRetries(t)
	if len(got) != 1 || got[0].Action != store.OpRetry || got[0].Task != "g1/a" || !strings.Contains(got[0].Detail, fix) {
		t.Fatalf("auto operator actions = %+v, want one retry of g1/a naming %s", got, fix)
	}
	// It is mill acting on its own: no operator retry is counted.
	rows, _, err := h.s.GoalOps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if n := row.Counts[store.OpRetry]; row.Goal == "g1" && n != nil && *n != 0 {
			t.Errorf("g1 counts %d retries, want 0", *n)
		}
	}
	// The next pass leaves the retried task alone.
	gates, _ := h.gates(t)
	r = h.sync(t)
	if n, _ := h.gates(t); n != gates || strings.Contains(r.stdout, "retried") {
		t.Errorf("a second pass retried g1/a again (gates %d, was %d):\n%s", n, gates, r.stdout)
	}
}
