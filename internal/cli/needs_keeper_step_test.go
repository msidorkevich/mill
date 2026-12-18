package cli

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/store"
)

// nksWatch records a live watch of g1 in needsRepo and returns the store and the watch id.
func nksWatch(t *testing.T, root string) (*store.Store, int64) {
	t.Helper()
	s := openTestStore(t, root)
	c := store.Claimer{Owner: "needs-step-test", PID: os.Getpid(), Executable: os.Args[0]}
	id, err := s.StartKeeperWatch(context.Background(), c, needsStateRoot(t, root), "g1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return s, id
}

func TestNeedsKeeperStepPrintsStepAndWaitsOn(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	s, id := nksWatch(t, root)
	at := time.Date(2026, 1, 2, 9, 30, 0, 0, time.Local)
	if err := s.SetKeeperWatchStep(context.Background(), id, "waiting for CI", "g1/b", at); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	want := "g1     keeper: waiting for CI, waiting on g1/b since 09:30\n"
	if !strings.Contains(r.stdout, want) {
		t.Errorf("needs lacks %q:\n%s", want, r.stdout)
	}
}

func TestNeedsKeeperStepWithoutWaitsOnOmitsWaitingPart(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	s, id := nksWatch(t, root)
	if err := s.SetKeeperWatchStep(context.Background(), id, "restacking", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "needs")
	if !strings.Contains(r.stdout, "g1     keeper: restacking\n") || strings.Contains(r.stdout, "waiting on") {
		t.Errorf("needs = %q, want a step line without waiting on", r.stdout)
	}
}

func TestNeedsKeeperStepLineAbsentWithoutStep(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	s, id := nksWatch(t, root)
	if err := s.SetKeeperWatchStep(context.Background(), id, "restacking", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.KeeperPassEnded(context.Background(), id, time.Now(), nil, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "needs")
	if strings.Contains(r.stdout, "keeper:") {
		t.Errorf("needs prints a keeper line without a step:\n%s", r.stdout)
	}
}

func TestNeedsKeeperStepListsQueuedAndRunningWork(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	s := openTestStore(t, root)
	ctx := context.Background()
	if _, _, err := s.QueueKeeperWork(ctx, store.KeeperWorkCIFix, "g1/b", "ci red", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.QueueKeeperWork(ctx, store.KeeperWorkGate, "g1/a", "gate", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ClaimKeeperWork(ctx, store.Claimer{Owner: "w", PID: os.Getpid(), Executable: os.Args[0]}, time.Now()); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "needs")
	for _, want := range []string{"g1     running: CI fixer for g1/b\n", "g1     queued: gate g1/a\n"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("needs lacks %q:\n%s", want, r.stdout)
		}
	}
	items := cnwItemsKind(t, root, needs.KindKeeper)
	if len(items) != 1 || len(items[0].KeeperWork) != 2 {
		t.Fatalf("keeper items = %+v, want one with two work lines", items)
	}
}

func TestNeedsKeeperStepJSONCarriesFields(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	s, id := nksWatch(t, root)
	at := time.Date(2026, 1, 2, 9, 30, 0, 0, time.UTC)
	if err := s.SetKeeperWatchStep(context.Background(), id, "waiting for CI", "g1/b", at); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "needs", "--json")
	for _, k := range []string{`"keeper_step":"waiting for CI"`, `"keeper_waits_on":"g1/b"`, `"keeper_step_since":"2026-01-02T09:30:00Z"`} {
		if !strings.Contains(strings.ReplaceAll(r.stdout, `": "`, `":"`), k) {
			t.Errorf("needs --json lacks %s:\n%s", k, r.stdout)
		}
	}
}

func TestNeedsKeeperStepFuncRecordsStepAndPassEndClearsIt(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	s, id := nksWatch(t, root)
	w := &keepWatch{env: Env{Stderr: &strings.Builder{}}, s: s, id: id, name: "mill keep"}
	ctx := context.Background()
	w.stepFunc(ctx)("restacking", "g1/b")
	ws, err := s.KeeperWatches(ctx)
	if err != nil || len(ws) != 1 || ws[0].Step != "restacking" || ws[0].WaitsOn != "g1/b" {
		t.Fatalf("watches = %+v, %v; want the step recorded", ws, err)
	}
	w.stepFunc(ctx)("", "")
	if !w.passEnded(ctx, time.Now(), nil, nil, time.Time{}) {
		t.Fatal("passEnded failed")
	}
	ws, err = s.KeeperWatches(ctx)
	if err != nil || ws[0].Step != "" || ws[0].WaitsOn != "" || !ws[0].StepSince.IsZero() {
		t.Fatalf("watches = %+v, %v; want the step cleared", ws, err)
	}
}

// cnwItemsKind returns the items of mill needs --json of kind.
func cnwItemsKind(t *testing.T, root, kind string) []needs.Item {
	t.Helper()
	var out []needs.Item
	r := run(t, root, nil, "needs", "--json")
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, r.stdout)
	}
	for _, it := range doc.Items {
		if it.Kind == kind {
			out = append(out, it)
		}
	}
	return out
}

// Not parallel: it replaces keeperPassFn, which parallel tests only read after it is restored.
func TestNeedsKeeperStepIsRecordedOnTheWatchDuringAPassAndClearedAtItsEnd(t *testing.T) {
	orig := keeperPassFn
	var passes atomic.Int64
	var root string // the repository of the running case
	keeperPassFn = func(ctx context.Context, o keeper.Options) (keeper.Result, error) {
		if o.Step == nil {
			t.Errorf("the pass of goal %q has no Step", o.Goal)
			return orig(ctx, o)
		}
		passes.Add(1)
		o.Step("restacking", o.Goal+"/a")
		if w := waWatch(t, root, o.Goal); w.Step != "restacking" || w.WaitsOn != o.Goal+"/a" || w.StepSince.IsZero() {
			t.Errorf("watch of %s during the pass = %+v, want step restacking waiting on %s/a", o.Goal, w, o.Goal)
		}
		o.Step("", "")
		if w := waWatch(t, root, o.Goal); w.Step != "" || w.WaitsOn != "" {
			t.Errorf("watch of %s after the pass = %+v, want no step", o.Goal, w)
		}
		return orig(ctx, o)
	}
	t.Cleanup(func() { keeperPassFn = orig })
	keepRoot := keepRepo(t, "true")
	runRoot, _ := rwRepo(t, "")
	allRoot, _ := waSetupTwoGoals(t)
	for _, tc := range []struct {
		name string
		root string
		args []string
	}{
		{"keep goal", keepRoot, []string{"keep", "g1", "--watch", "--interval", "10s"}},
		{"keep every goal", allRoot, []string{"keep", "--watch", "--interval", "10s"}},
		{"run", runRoot, []string{"run", "g2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root = tc.root
			passes.Store(0)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			wait := func(context.Context, time.Duration) bool {
				cancel()
				return false
			}
			r := cwrRun(t, ctx, tc.root, wait, cwrNewClock().now, tc.args...)
			if passes.Load() == 0 {
				t.Fatalf("no keeper pass ran: %+v", r)
			}
			for _, w := range cwrWatches(t, tc.root) {
				if w.Step != "" || w.WaitsOn != "" {
					t.Errorf("watch %+v keeps a step after the command ended", w)
				}
			}
		})
	}
}
