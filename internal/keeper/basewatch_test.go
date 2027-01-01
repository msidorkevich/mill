package keeper

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// bwSetup returns a keeper over a repo whose status hook prints the contents of the returned
// status file and appends a line to the returned calls file on each base-status run. A rerun
// event is answered with exit 0 and appends a line to the calls file plus ".rerun".
func bwSetup(t *testing.T) (k *keeper, e *env, status, calls string, stderr *bytes.Buffer) {
	t.Helper()
	e = setup(t, "true", nil)
	dir := t.TempDir()
	status, calls = filepath.Join(dir, "status"), filepath.Join(dir, "calls")
	e.o.Cfg.Status = `if [ "$MILL_HOOK_EVENT" = rerun ]; then echo x >> '` + calls + `.rerun'; exit 0; fi; ` +
		`echo x >> '` + calls + `'; cat '` + status + `' || exit 4`
	stderr = &bytes.Buffer{}
	e.o.Stderr = stderr
	return &keeper{Options: e.o, upstream: "origin/main"}, e, status, calls, stderr
}

func bwWrite(t *testing.T, path, doc string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
}

func bwCalls(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "x")
}

func bwKinds(t *testing.T, s *store.Store, kind string) int {
	t.Helper()
	evs, err := s.Events(context.Background(), 0, 10000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

const bwRed = `{"schema":"mill/status@1","state":"failure","url":"https://ci.test/run/1","checks":[` +
	`{"name":"test","state":"failure","url":"https://ci.test/job/1","summary":"x","log":"--- FAIL: TestX (0.00s)\nFAIL\texample.com/p\t0.1s\n"},` +
	`{"name":"lint","state":"success","summary":"ok"}]}`

const bwGreen = `{"schema":"mill/status@1","state":"success","checks":[]}`

func bwState(t *testing.T, k *keeper) store.BaseCI {
	t.Helper()
	b, ok, err := k.Store.BaseCI(context.Background(), k.Paths.Root)
	if err != nil || !ok {
		t.Fatalf("BaseCI = %v, %v", ok, err)
	}
	return b
}

func TestWatchBaseRecordsRedOnceWithTests(t *testing.T) {
	k, _, status, _, _ := bwSetup(t)
	bwWrite(t, status, bwRed)
	for i := 0; i < 2; i++ {
		if err := k.watchBase(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	b := bwState(t, k)
	if b.State != store.BaseCIRed || b.RunURL != "https://ci.test/run/1" || len(b.Checks) != 1 {
		t.Fatalf("state = %+v", b)
	}
	c := b.Checks[0]
	if c.Name != "test" || !c.Named || len(c.Tests) != 1 || c.Tests[0].Name != "TestX" || c.Tests[0].Pkg != "example.com/p" {
		t.Fatalf("check = %+v", c)
	}
	if n := bwKinds(t, k.Store, "base-red"); n != 1 {
		t.Fatalf("base-red events = %d, want 1", n)
	}
}

func TestWatchBaseGreenAfterRedRecordsBaseGreen(t *testing.T) {
	k, e, status, _, _ := bwSetup(t)
	bwWrite(t, status, bwRed)
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.moveMain(t, "other.txt", "x\n")
	bwWrite(t, status, bwGreen)
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b := bwState(t, k); b.State != store.BaseCIGreen {
		t.Fatalf("state = %+v", b)
	}
	if n := bwKinds(t, k.Store, "base-green"); n != 1 {
		t.Fatalf("base-green events = %d, want 1", n)
	}
}

func TestWatchBaseGreenHeadIsNotQueriedAgain(t *testing.T) {
	k, e, status, calls, _ := bwSetup(t)
	bwWrite(t, status, bwGreen)
	for i := 0; i < 2; i++ {
		if err := k.watchBase(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := bwCalls(t, calls); n != 1 {
		t.Fatalf("hook runs = %d, want 1", n)
	}
	e.moveMain(t, "other.txt", "x\n")
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := bwCalls(t, calls); n != 2 {
		t.Fatalf("hook runs after the head moved = %d, want 2", n)
	}
}

func TestWatchBaseHookErrorLoggedOncePerHeadAndKeepsState(t *testing.T) {
	k, e, _, _, stderr := bwSetup(t) // no status file: the hook exits 4
	for i := 0; i < 2; i++ {
		if err := k.watchBase(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(stderr.String(), "base CI of"); n != 1 {
		t.Fatalf("log lines = %d, want 1:\n%s", n, stderr)
	}
	if _, ok, err := k.Store.BaseCI(context.Background(), k.Paths.Root); err != nil || ok {
		t.Fatalf("BaseCI ok = %v, err = %v; want nothing stored", ok, err)
	}
	e.moveMain(t, "other.txt", "x\n")
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(stderr.String(), "base CI of"); n != 2 {
		t.Fatalf("log lines after the head moved = %d, want 2", n)
	}
}

func TestWatchBaseRecordsPending(t *testing.T) {
	k, _, status, _, _ := bwSetup(t)
	bwWrite(t, status, `{"schema":"mill/status@1","state":"pending","checks":[]}`)
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b := bwState(t, k); b.State != store.BaseCIPending {
		t.Fatalf("state = %+v", b)
	}
}

func TestWatchBaseWithoutStatusHookDoesNothing(t *testing.T) {
	k, _, _, calls, _ := bwSetup(t)
	k.Cfg.Status = ""
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := k.Store.BaseCI(context.Background(), k.Paths.Root); err != nil || ok {
		t.Fatalf("BaseCI ok = %v, err = %v; want nothing stored", ok, err)
	}
	if n := bwCalls(t, calls); n != 0 {
		t.Fatalf("hook runs = %d", n)
	}
}

func TestRefreshBaseRecordsGreenForNewHeadReplacingRed(t *testing.T) {
	k, e, status, _, _ := bwSetup(t)
	bwWrite(t, status, bwRed)
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	old := bwState(t, k)
	if old.State != store.BaseCIRed {
		t.Fatalf("state = %+v, want red", old)
	}
	newHead := e.moveMain(t, "other.txt", "x\n")
	bwWrite(t, status, bwGreen)
	if err := RefreshBase(context.Background(), e.o); err != nil {
		t.Fatal(err)
	}
	b := bwState(t, k)
	if b.State != store.BaseCIGreen || b.HeadSHA != newHead || b.HeadSHA == old.HeadSHA {
		t.Fatalf("state = %+v, want green at %s", b, newHead)
	}
}

func TestRefreshBaseWithoutStatusHookChangesNothing(t *testing.T) {
	k, e, status, calls, _ := bwSetup(t)
	bwWrite(t, status, bwRed)
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := bwState(t, k)
	e.moveMain(t, "other.txt", "x\n")
	e.o.Cfg.Status = ""
	if err := RefreshBase(context.Background(), e.o); err != nil {
		t.Fatal(err)
	}
	after := bwState(t, k)
	if after.State != before.State || after.HeadSHA != before.HeadSHA {
		t.Fatalf("state = %+v, want %+v", after, before)
	}
	if n := bwCalls(t, calls); n != 1 {
		t.Fatalf("hook runs = %d, want 1", n)
	}
}

func TestRefreshBaseRecordsRedWithNewHead(t *testing.T) {
	k, e, status, _, _ := bwSetup(t)
	bwWrite(t, status, bwGreen)
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	newHead := e.moveMain(t, "other.txt", "x\n")
	bwWrite(t, status, bwRed)
	if err := RefreshBase(context.Background(), e.o); err != nil {
		t.Fatal(err)
	}
	b := bwState(t, k)
	if b.State != store.BaseCIRed || b.HeadSHA != newHead || len(b.Checks) != 1 {
		t.Fatalf("state = %+v, want red at %s", b, newHead)
	}
}

func TestRefreshBaseFetchFailureNamesRemoteAndNextStep(t *testing.T) {
	_, e, status, _, _ := bwSetup(t)
	bwWrite(t, status, bwGreen)
	e.o.Fetch = func(context.Context, string, string) error { return os.ErrPermission }
	e.o.Sleep = func(context.Context, time.Duration) error { return nil }
	err := RefreshBase(context.Background(), e.o)
	if err == nil || !strings.Contains(err.Error(), "origin") || !strings.Contains(err.Error(), "main") || !strings.Contains(err.Error(), "run it again") {
		t.Fatalf("err = %v, want one naming the remote and branch and what to do", err)
	}
}

// kbrRed is a red status whose failing check has the URL of job and fails TestX, plus the
// given further checks.
func kbrRed(job string, more ...string) string {
	checks := append([]string{`{"name":"test","state":"failure","url":"https://ci.test/job/` + job +
		`","summary":"x","log":"--- FAIL: TestX (0.00s)\nFAIL\texample.com/p\t0.1s\n"}`}, more...)
	return `{"schema":"mill/status@1","state":"failure","url":"https://ci.test/run/1","checks":[` + strings.Join(checks, ",") + `]}`
}

func kbrWatch(t *testing.T, k *keeper, status, doc string) {
	t.Helper()
	bwWrite(t, status, doc)
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func kbrGoals(t *testing.T, s *store.Store) []store.Goal {
	t.Helper()
	goals, err := s.ListGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(goals, func(g store.Goal) bool { return g.ID == "g1" })
}

// kbrWantReruns checks how often the hook got the rerun event and how often it was recorded.
func kbrWantReruns(t *testing.T, k *keeper, calls string, want int) {
	t.Helper()
	if n := bwCalls(t, calls+".rerun"); n != want {
		t.Fatalf("rerun hook runs = %d, want %d", n, want)
	}
	if n := bwKinds(t, k.Store, "base-rerun"); n != want {
		t.Fatalf("base-rerun events = %d, want %d", n, want)
	}
}

func TestWatchBaseAsksForOneRerunOfARedHead(t *testing.T) {
	k, _, status, calls, _ := bwSetup(t)
	kbrWatch(t, k, status, kbrRed("1"))
	kbrWatch(t, k, status, kbrRed("1"))
	kbrWantReruns(t, k, calls, 1)
	if goals := kbrGoals(t, k.Store); len(goals) != 0 {
		t.Fatalf("goals = %+v, want none before the re-run failed", goals)
	}
}

func TestWatchBaseWaitsForPendingChecksBeforeTheRerun(t *testing.T) {
	k, _, status, calls, _ := bwSetup(t)
	kbrWatch(t, k, status, kbrRed("1", `{"name":"e2e","state":"pending","summary":"running"}`))
	kbrWantReruns(t, k, calls, 0)
	kbrWatch(t, k, status, kbrRed("1"))
	kbrWantReruns(t, k, calls, 1)
}

func TestWatchBaseDraftsOneFixGoalWhenTheRerunFailsTheSameTest(t *testing.T) {
	k, _, status, calls, _ := bwSetup(t)
	k.Cfg.AutoApproveFlakyFix = false
	kbrWatch(t, k, status, kbrRed("1"))
	kbrWatch(t, k, status, kbrRed("2"))
	kbrWatch(t, k, status, kbrRed("2"))
	kbrWantReruns(t, k, calls, 1)
	goals := kbrGoals(t, k.Store)
	if len(goals) != 1 || goals[0].Status != store.GoalDraft {
		t.Fatalf("goals = %+v, want one draft fix goal", goals)
	}
}

func TestWatchBaseGreenAfterRerunDraftsNoGoal(t *testing.T) {
	k, _, status, _, _ := bwSetup(t)
	kbrWatch(t, k, status, kbrRed("1"))
	kbrWatch(t, k, status, bwGreen)
	if n := bwKinds(t, k.Store, "base-green"); n != 1 {
		t.Fatalf("base-green events = %d, want 1", n)
	}
	if goals := kbrGoals(t, k.Store); len(goals) != 0 {
		t.Fatalf("goals = %+v, want none", goals)
	}
}

func TestRefreshBaseAsksForTheRerunOfARedHead(t *testing.T) {
	k, e, status, calls, _ := bwSetup(t)
	bwWrite(t, status, kbrRed("1"))
	if err := RefreshBase(context.Background(), e.o); err != nil {
		t.Fatal(err)
	}
	kbrWantReruns(t, k, calls, 1)
}

func TestPassWatchesBaseRedStillMarksGreenPRReady(t *testing.T) {
	r := readySetup(t)
	r.publishA(t, store.TaskCIGreen)
	status := filepath.Join(t.TempDir(), "status")
	bwWrite(t, status, kbrRed("1"))
	rerun := status + ".rerun"
	r.o.Cfg.Status = `case "$MILL_HOOK_EVENT" in ` +
		`base-status) cat '` + status + `';; ` +
		`rerun) echo x >> '` + rerun + `';; ` +
		`ready) echo ready >> '` + r.records + `';; ` +
		`*) echo '` + bwGreen + `';; esac`
	res := r.pass(t)
	if res.BaseWatchError != "" {
		t.Fatalf("BaseWatchError = %q; want none", res.BaseWatchError)
	}
	if b := bwState(t, &keeper{Options: r.o}); b.State != store.BaseCIRed {
		t.Fatalf("base CI = %+v, want red", b)
	}
	if n := bwCalls(t, rerun); n != 1 {
		t.Fatalf("rerun hook runs = %d, want 1", n)
	}
	if len(res.ReadyHooks) != 1 || !res.ReadyHooks[0].OK || res.ReadyHooks[0].TaskID != taskID {
		t.Fatalf("ready hooks = %+v, want %s marked ready\n%s", res.ReadyHooks, taskID, r.out)
	}
	if n := r.markedReady(t, taskID); n != 1 {
		t.Fatalf("marked-ready events = %d, want 1", n)
	}
}
