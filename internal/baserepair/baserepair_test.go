package baserepair

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

const pkgA = "example.com/a"

// fixture is a temporary repository with one commit, a store and a status hook that appends
// each event it gets to a file and fails while the file "fail" exists.
type fixture struct {
	t           *testing.T
	dir, head   string
	o           Options
	out, stderr bytes.Buffer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{t: t, dir: t.TempDir()}
	root := filepath.Join(f.dir, "repo")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", "git@github.com:acme/widgets.git"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "base"},
	} {
		if _, err := gitx.Run(ctx, root, args...); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	if f.head, err = gitx.RevParse(ctx, root, "HEAD"); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Unix(0, 0) }
	s, err := store.Open(ctx, filepath.Join(f.dir, "mill.db"), store.Options{Now: now, Repo: store.Repo{Root: root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	script := filepath.Join(f.dir, "status.sh")
	body := "cat > /dev/null\necho \"$MILL_HOOK_EVENT\" >> '" + f.dir + "/calls'\n" +
		"if [ -e '" + f.dir + "/fail' ]; then echo no-such-workflow >&2; exit 3; fi\n"
	if err := os.WriteFile(script, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Status = "sh '" + script + "'"
	cfg.HookTimeout.Duration = time.Hour
	cfg.AutoApproveFlakyFix = false
	f.o = Options{Store: s, Cfg: cfg, Root: root, Out: &f.out, Stderr: &f.stderr, Now: now}
	return f
}

// setHookFails makes the status hook fail or succeed from now on.
func (f *fixture) setHookFails(fails bool) {
	f.t.Helper()
	path := filepath.Join(f.dir, "fail")
	var err error
	if fails {
		err = os.WriteFile(path, nil, 0o644)
	} else {
		err = os.Remove(path)
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) act(b store.BaseCI, pending bool) {
	f.t.Helper()
	if err := Act(context.Background(), f.o, b, pending); err != nil {
		f.t.Fatal(err)
	}
}

// red is the red reading of the fixture's head with checks.
func (f *fixture) red(checks ...store.BaseCICheck) store.BaseCI {
	return store.BaseCI{Branch: "main", HeadSHA: f.head, State: store.BaseCIRed, Checks: checks, RunURL: "https://ci.example/run/7"}
}

// check is a failing check at url that names tests of pkgA.
func check(url string, tests ...string) store.BaseCICheck {
	c := store.BaseCICheck{Name: "test", URL: url, Named: len(tests) > 0, Tests: []store.BaseCITest{}}
	for _, n := range tests {
		c.Tests = append(c.Tests, store.BaseCITest{Pkg: pkgA, Name: n})
	}
	return c
}

// wantCalls checks that the hook ran n times, each time with the rerun event.
func (f *fixture) wantCalls(n int) {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, "calls"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		f.t.Fatal(err)
	}
	if got, want := string(b), strings.Repeat("rerun\n", n); got != want {
		f.t.Errorf("hook events = %q, want %q", got, want)
	}
}

func (f *fixture) events(kind string) []store.Event {
	f.t.Helper()
	evs, err := f.o.Store.QueryEvents(context.Background(), store.EventQuery{All: true})
	if err != nil {
		f.t.Fatal(err)
	}
	var out []store.Event
	for _, e := range evs {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// wantCounts checks the number of base-rerun and base-rerun-failed events and of open fix goals.
func (f *fixture) wantCounts(reruns, failed, goals int) {
	f.t.Helper()
	open, err := f.o.Store.OpenFlakyFixGoals(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	got := [3]int{len(f.events("base-rerun")), len(f.events("base-rerun-failed")), len(open)}
	if want := [3]int{reruns, failed, goals}; got != want {
		f.t.Errorf("base-rerun events, base-rerun-failed events, fix goals = %v, want %v", got, want)
	}
}

// failedData returns the data of the one base-rerun-failed event.
func (f *fixture) failedData() store.BaseRerunFailedData {
	f.t.Helper()
	evs := f.events("base-rerun-failed")
	if len(evs) != 1 {
		f.t.Fatalf("got %d base-rerun-failed events, want 1", len(evs))
	}
	var d store.BaseRerunFailedData
	if err := json.Unmarshal(evs[0].Data, &d); err != nil {
		f.t.Fatal(err)
	}
	return d
}

func wantText(t *testing.T, what, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("%s lacks %q:\n%s", what, p, text)
		}
	}
}

func TestBaseRepairFirstRedReadingRerunsTheCIOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.red(check("https://ci.example/job/1", "TestA"), store.BaseCICheck{Name: "lint", URL: "https://ci.example/job/2", Tests: []store.BaseCITest{}})
	for range 3 {
		f.act(b, false)
	}
	f.wantCalls(1)
	f.wantCounts(1, 0, 0)
	d, ok, err := f.o.Store.BaseRerun(context.Background(), f.o.Root, f.head)
	if err != nil || !ok {
		t.Fatalf("BaseRerun = ok %t, err %v; want the event", ok, err)
	}
	if want := (store.BaseRerunData{Root: f.o.Root, Branch: "main", HeadSHA: f.head, Checks: b.Checks, RunURL: b.RunURL}); !reflect.DeepEqual(d, want) {
		t.Errorf("base-rerun = %+v, want %+v", d, want)
	}
	wantText(t, "progress", f.out.String(), "main", f.head[:8], "TestA", "lint")
	if n := strings.Count(f.out.String(), "\n"); n != 1 {
		t.Errorf("progress has %d lines, want 1:\n%s", n, f.out.String())
	}
}

func TestBaseRepairSecondFailureOfATestDraftsOneFixGoal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.act(f.red(check("https://ci.example/job/1", "TestA", "TestB")), false)
	again := f.red(check("https://ci.example/job/2", "TestA", "TestC"))
	f.act(again, false)
	f.act(again, false)
	f.act(f.red(check("https://ci.example/job/3", "TestB")), false)
	f.wantCalls(1)
	f.wantCounts(1, 1, 1)
	d := f.failedData()
	if len(d.Goals) != 1 || !reflect.DeepEqual(d.Tests, []store.BaseCITest{{Pkg: pkgA, Name: "TestA"}}) ||
		d.Root != f.o.Root || d.Branch != "main" || d.HeadSHA != f.head {
		t.Fatalf("base-rerun-failed = %+v, want TestA and one goal at the head", d)
	}
	g, err := f.o.Store.GetGoal(context.Background(), d.Goals[0])
	if err != nil {
		t.Fatal(err)
	}
	wantText(t, "the plan", string(g.Plan), "TestA", "https://ci.example/run/7", f.head[:8], "base branch failed twice")
	if strings.Contains(string(g.Plan), "TestB") || strings.Contains(string(g.Plan), "TestC") {
		t.Errorf("the plan names a test that failed in one run only:\n%s", g.Plan)
	}
	wantText(t, "progress", f.out.String(), "drafted goal "+d.Goals[0])
	drafted := f.events("flaky-fix-drafted")
	if len(drafted) != 1 {
		t.Fatalf("got %d flaky-fix-drafted events, want 1", len(drafted))
	}
	var dd store.FlakyFixDraftedData
	if err := json.Unmarshal(drafted[0].Data, &dd); err != nil {
		t.Fatal(err)
	}
	if dd.ForTask != "" || !reflect.DeepEqual(dd.Packages, []string{pkgA}) {
		t.Errorf("flaky-fix-drafted = %+v, want no task and the package %s", dd, pkgA)
	}
}

func TestBaseRepairIgnoresTestsOfChecksThatDidNotRunAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	old := check("https://ci.example/job/1", "TestA")
	f.act(f.red(old, check("https://ci.example/job/2", "TestB")), false)
	f.act(f.red(old, check("https://ci.example/job/3", "TestB")), false)
	f.wantCounts(1, 1, 1)
	if d := f.failedData(); !reflect.DeepEqual(d.Tests, []store.BaseCITest{{Pkg: pkgA, Name: "TestB"}}) {
		t.Errorf("tests = %+v, want only TestB, whose check ran again", d.Tests)
	}
}

func TestBaseRepairNewHeadStartsOverAndReusesTheOpenGoal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.act(f.red(check("https://ci.example/job/1", "TestA")), false)
	f.act(f.red(check("https://ci.example/job/2", "TestA")), false)
	goal := f.failedData().Goals[0]
	f.out.Reset()

	if _, err := gitx.Run(context.Background(), f.o.Root, "-c", "user.name=t", "-c", "user.email=t@example.com",
		"commit", "-q", "--allow-empty", "-m", "next"); err != nil {
		t.Fatal(err)
	}
	var err error
	if f.head, err = gitx.RevParse(context.Background(), f.o.Root, "HEAD"); err != nil {
		t.Fatal(err)
	}
	f.act(f.red(check("https://ci.example/job/3", "TestA")), false)
	f.wantCalls(2)
	f.wantCounts(2, 1, 1)
	f.act(f.red(check("https://ci.example/job/4", "TestA")), false)
	f.wantCounts(2, 2, 1)
	d, ok, err := f.o.Store.BaseRerunFailed(context.Background(), f.o.Root, f.head)
	if err != nil || !ok || !reflect.DeepEqual(d.Goals, []string{goal}) {
		t.Errorf("BaseRerunFailed = %+v, ok %t, err %v; want the goal %s", d, ok, err, goal)
	}
	wantText(t, "progress", f.out.String(), "reused the open fix goal "+goal)
}

func TestBaseRepairWithoutACommonTestDraftsNothing(t *testing.T) {
	t.Parallel()
	otherPkg := check("https://ci.example/job/2")
	otherPkg.Named, otherPkg.Tests = true, []store.BaseCITest{{Pkg: "example.com/b", Name: "TestA"}}
	for name, again := range map[string]store.BaseCICheck{
		"other test":                   check("https://ci.example/job/2", "TestB"),
		"same name in another package": otherPkg,
		"no test named":                check("https://ci.example/job/2"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.act(f.red(check("https://ci.example/job/1", "TestA")), false)
			f.act(f.red(again), false)
			f.act(f.red(again), false)
			f.wantCalls(1)
			f.wantCounts(1, 1, 0)
			if d := f.failedData(); d.Tests == nil || len(d.Tests) != 0 || d.Goals == nil || len(d.Goals) != 0 {
				t.Errorf("base-rerun-failed = %+v, want empty lists", d)
			}
			if n := strings.Count(f.out.String(), "no fix goal drafted: no test is named as failing in both runs"); n != 1 {
				t.Errorf("the reason is logged %d times, want once:\n%s", n, f.out.String())
			}
		})
	}
}

func TestBaseRepairFailingHookIsLoggedOnceAndTriedAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.setHookFails(true)
	b := f.red(check("https://ci.example/job/1", "TestA"))
	f.act(b, false)
	f.act(b, false)
	f.wantCalls(2)
	f.wantCounts(0, 0, 0)
	if n := strings.Count(f.stderr.String(), "no-such-workflow"); n != 1 {
		t.Errorf("the hook failure is logged %d times, want once:\n%s", n, f.stderr.String())
	}
	wantText(t, "stderr", f.stderr.String(), "main", f.head[:8], "tried again in the next pass")

	// Another head is logged on its own.
	other := b
	other.HeadSHA = strings.Repeat("b", 40)
	f.act(other, false)
	if n := strings.Count(f.stderr.String(), "no-such-workflow"); n != 2 {
		t.Errorf("the hook failures of two heads are logged %d times, want 2:\n%s", n, f.stderr.String())
	}

	f.setHookFails(false)
	f.act(b, false)
	f.act(b, false)
	f.wantCalls(4)
	f.wantCounts(1, 0, 0)
}

func TestBaseRepairDoesNothingWithoutAFinishedRedReading(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		state   string
		pending bool
		noHook  bool
	}{
		"pending check":  {state: store.BaseCIRed, pending: true},
		"green base":     {state: store.BaseCIGreen},
		"pending base":   {state: store.BaseCIPending},
		"no status hook": {state: store.BaseCIRed, noHook: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if c.noHook {
				f.o.Cfg.Status = ""
			}
			b := f.red(check("https://ci.example/job/1", "TestA"))
			b.State = c.state
			f.act(b, c.pending)
			f.wantCalls(0)
			f.wantCounts(0, 0, 0)
			if f.out.Len()+f.stderr.Len() != 0 {
				t.Errorf("printed %q and %q, want nothing", f.out.String(), f.stderr.String())
			}
		})
	}
}

func TestBaseRepairWaitsWhileAReRunCheckIsPending(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.act(f.red(check("https://ci.example/job/1", "TestA")), false)
	again := f.red(check("https://ci.example/job/2", "TestA"))
	f.act(again, true)
	f.wantCounts(1, 0, 0)
	f.act(again, false)
	f.wantCounts(1, 1, 1)
}

func TestBaseRepairReturnsStoreErrors(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.o.Store.Close()
	err := Act(context.Background(), f.o, f.red(check("https://ci.example/job/1", "TestA")), false)
	if err == nil {
		t.Fatal("Act = nil with a closed store, want an error")
	}
	wantText(t, "the error", err.Error(), "check that the mill database is readable")
	f.wantCalls(0)
}
