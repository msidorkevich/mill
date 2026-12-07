package publish

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// forgeParent is a stacked fixture (b on a) with a fake status hook that answers pr-state
// with the state written in a file ("fail" makes it exit non-zero) and a LandParent stub
// that merges a into the remote's main and lands it in the store.
type forgeParent struct {
	o         Options
	a, b      store.Branch
	bare      string
	stateFile string
	queries   string // the file each pr-state query appends its branch to
	landed    []string
}

func newForgeParent(t *testing.T, state string) *forgeParent {
	t.Helper()
	o, a, b := stackedFixture(t)
	dir := t.TempDir()
	f := &forgeParent{o: o, a: a, b: b, stateFile: filepath.Join(dir, "state"), queries: filepath.Join(dir, "queries")}
	f.bare = strings.TrimSpace(git(t, o.Paths.Root, "remote", "get-url", "origin"))
	f.setState(t, state)
	f.o.Cfg.Status = fmt.Sprintf(`q=$(cat); echo "$q" >> '%s'; s=$(cat '%s'); if [ "$s" = fail ]; then echo "forge unreachable"; exit 2; fi; n=7; [ "$s" = none ] && n=0; printf '{"schema":"mill/pr-state@1","number":%%s,"state":"%%s","target":"main","url":"https://forge.test/pull/7"}\n' "$n" "$s"`,
		f.queries, f.stateFile)
	f.o.LandParent = func(ctx context.Context, parentID string) (bool, error) {
		f.landed = append(f.landed, parentID)
		git(t, o.Paths.Root, "push", "-q", "origin", f.a.HeadSHA+":refs/heads/main")
		storetest.SetStatus(t, o.Store, parentID, store.TaskLanded)
		return true, nil
	}
	// a is published into main before any state is asked for: it has no parent.
	f.o.TaskID = a.TaskID
	if r := Republish(context.Background(), f.o, nil); r.Outcome != Published || r.Result.Onto != "main" {
		t.Fatalf("publish of a = %+v, want published onto main", r)
	}
	if got := f.queryCount(t); got != 0 {
		t.Fatalf("publishing a (no parent) asked the forge %d times, want 0", got)
	}
	f.o.TaskID = b.TaskID
	return f
}

func (f *forgeParent) setState(t *testing.T, state string) {
	t.Helper()
	if err := os.WriteFile(f.stateFile, []byte(state), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *forgeParent) queryCount(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(f.queries)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "\n")
}

func (f *forgeParent) taskStatus(t *testing.T, id string) string {
	t.Helper()
	tk, err := f.o.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status
}

// remoteParent is the parent commit of review/<id> on the remote.
func (f *forgeParent) remoteParent(t *testing.T, id string) string {
	t.Helper()
	return git(t, f.bare, "rev-parse", "refs/heads/review/"+id+"^")
}

// latestHookRun is the data of the task's latest hook-run event.
func latestHookRun(t *testing.T, s *store.Store, id string) map[string]any {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != hook.RunEvent {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	t.Fatalf("%s has no hook run", id)
	return nil
}

func TestPublishForgeParentMergedPublishesIntoBase(t *testing.T) {
	t.Parallel()
	f := newForgeParent(t, "merged")
	ctx := context.Background()

	r := Republish(ctx, f.o, nil)
	if r.Outcome != Published || r.Err != nil {
		t.Fatalf("result = %+v, want published", r)
	}
	if len(f.landed) != 1 || f.landed[0] != f.a.TaskID {
		t.Errorf("LandParent calls = %q, want [%s]", f.landed, f.a.TaskID)
	}
	want := "retargeted to main: review/" + f.a.TaskID + " was merged"
	if r.Result.Onto != "main" || r.Result.Retarget != want {
		t.Errorf("onto %q, retarget %q; want main and %q", r.Result.Onto, r.Result.Retarget, want)
	}
	if got, main := f.remoteParent(t, f.b.TaskID), git(t, f.bare, "rev-parse", "refs/heads/main"); got != main {
		t.Errorf("remote review/%s sits on %s, want main %s", f.b.TaskID, got, main)
	}
	if got := publishedOntos(t, f.o.Store, f.b.TaskID); len(got) != 1 || got[0] != "main" {
		t.Errorf("task-published ontos of b = %q, want [main]", got)
	}
	if st := f.taskStatus(t, f.b.TaskID); st != store.TaskPublished {
		t.Errorf("b is %s, want published", st)
	}
}

func TestPublishForgeParentOpenPublishesIntoParent(t *testing.T) {
	t.Parallel()
	f := newForgeParent(t, "open")

	r := Republish(context.Background(), f.o, nil)
	if r.Outcome != Published || r.Result.Onto != "review/"+f.a.TaskID || r.Result.Retarget != "" {
		t.Fatalf("result = %+v, want published onto review/%s", r, f.a.TaskID)
	}
	if len(f.landed) != 0 {
		t.Errorf("LandParent called for %q, want no call", f.landed)
	}
	if f.queryCount(t) != 1 {
		t.Errorf("forge asked %d times, want once", f.queryCount(t))
	}
	if got, aPub := f.remoteParent(t, f.b.TaskID), git(t, f.bare, "rev-parse", "refs/heads/review/"+f.a.TaskID); got != aPub {
		t.Errorf("remote review/%s sits on %s, want review/%s %s", f.b.TaskID, got, f.a.TaskID, aPub)
	}
}

func TestPublishForgeParentQueryFailurePublishesNothing(t *testing.T) {
	t.Parallel()
	f := newForgeParent(t, "fail")

	r := Republish(context.Background(), f.o, nil)
	if r.Outcome != Failed || r.Err == nil {
		t.Fatalf("result = %+v, want failed", r)
	}
	if msg := r.Err.Error(); !strings.Contains(msg, "forge unreachable") || !strings.Contains(msg, "nothing was published") {
		t.Errorf("err = %q, want the hook's failure and the next step", msg)
	}
	if _, exists, err := gitx.RemoteBranchSHA(context.Background(), f.o.Paths.Root, "origin", "review/"+f.b.TaskID); err != nil || exists {
		t.Errorf("remote review/%s exists = %v (err %v), want nothing pushed", f.b.TaskID, exists, err)
	}
	if st := f.taskStatus(t, f.b.TaskID); st != store.TaskVerified {
		t.Errorf("b is %s, want still verified", st)
	}
	if len(f.landed) != 0 {
		t.Errorf("LandParent called for %q, want no call", f.landed)
	}
}

func TestRetargetAfterFailedHookOnMergedParent(t *testing.T) {
	t.Parallel()
	f := newForgeParent(t, "open")
	ctx := context.Background()
	// The forge merges a while b is published: on_publish fails for a PR onto review/a and
	// the forge then reports review/a merged; a PR onto main opens.
	f.o.Cfg.OnPublish = fmt.Sprintf(`if grep -q '"base_branch":"review/'; then echo merged > '%s'; echo "base branch was merged"; exit 1; fi; echo https://forge.test/pull/9`, f.stateFile)

	r := Republish(ctx, f.o, nil)
	if r.Outcome != Published || r.Err != nil {
		t.Fatalf("result = %+v, want published", r)
	}
	want := "retargeted to main: review/" + f.a.TaskID + " was merged"
	if r.Result.Onto != "main" || r.Result.Retarget != want || r.Result.PRURL != "https://forge.test/pull/9" {
		t.Errorf("onto %q, retarget %q, PR %q; want main, %q and the PR onto main", r.Result.Onto, r.Result.Retarget, r.Result.PRURL, want)
	}
	if len(f.landed) != 1 || f.landed[0] != f.a.TaskID {
		t.Errorf("LandParent calls = %q, want [%s]", f.landed, f.a.TaskID)
	}
	if got, main := f.remoteParent(t, f.b.TaskID), git(t, f.bare, "rev-parse", "refs/heads/main"); got != main {
		t.Errorf("remote review/%s sits on %s, want main %s", f.b.TaskID, got, main)
	}
	last := latestHookRun(t, f.o.Store, f.b.TaskID)
	if last["event"] != hook.EventPublish || last["exit_code"] != float64(0) {
		t.Errorf("latest hook run = %v, want a successful on_publish", last)
	}
	evs, err := f.o.Store.TaskEvents(ctx, f.b.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if reason, failed, err := hook.PublishFailure(evs); err != nil || failed {
		t.Errorf("publish failure = %q, %v (err %v), want none recorded", reason, failed, err)
	}
	if st := f.taskStatus(t, f.b.TaskID); st != store.TaskPublished {
		t.Errorf("b is %s, want published", st)
	}
	for _, l := range r.Result.HookReport {
		if l.Failed {
			t.Errorf("report has failure line %q after the retarget", l.Line)
		}
	}
}

func TestRetargetAfterFailedHookOnDeletedParentBranch(t *testing.T) {
	t.Parallel()
	f := newForgeParent(t, "none")
	// The forge has no PR for review/a any more and deleted the branch.
	f.o.Cfg.OnPublish = fmt.Sprintf(`if grep -q '"base_branch":"review/'; then git push -q origin :refs/heads/review/%s; echo "no base branch"; exit 1; fi; echo opened`, f.a.TaskID)

	r := Republish(context.Background(), f.o, nil)
	if r.Outcome != Published || r.Result.Onto != "main" || r.Result.Retarget == "" {
		t.Fatalf("result = %+v, want retargeted onto main", r)
	}
	if last := latestHookRun(t, f.o.Store, f.b.TaskID); last["exit_code"] != float64(0) {
		t.Errorf("latest hook run = %v, want a success", last)
	}
}

func TestRetargetSkippedWhileParentOpen(t *testing.T) {
	t.Parallel()
	f := newForgeParent(t, "open")
	f.o.Cfg.OnPublish = `echo "forge down"; exit 1`

	r := Republish(context.Background(), f.o, nil)
	if r.Outcome != Published || r.Result.Onto != "review/"+f.a.TaskID || r.Result.Retarget != "" {
		t.Fatalf("result = %+v, want published onto review/%s", r, f.a.TaskID)
	}
	if len(f.landed) != 0 {
		t.Errorf("LandParent called for %q, want no call", f.landed)
	}
	if last := latestHookRun(t, f.o.Store, f.b.TaskID); last["exit_code"] != float64(1) {
		t.Errorf("latest hook run = %v, want the failed one", last)
	}
}

func TestPublishForgeParentOffWithoutLandParentOrStatusHook(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		off  func(o *Options)
	}{
		{name: "no LandParent", off: func(o *Options) { o.LandParent = nil }},
		{name: "no status hook", off: func(o *Options) { o.Cfg.Status = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newForgeParent(t, "merged")
			tc.off(&f.o)

			r := Republish(context.Background(), f.o, nil)
			if r.Outcome != Published || r.Result.Onto != "review/"+f.a.TaskID || r.Result.Retarget != "" {
				t.Fatalf("result = %+v, want published onto review/%s as before", r, f.a.TaskID)
			}
			if f.queryCount(t) != 0 || len(f.landed) != 0 {
				t.Errorf("forge asked %d times, LandParent calls %q; want neither", f.queryCount(t), f.landed)
			}
		})
	}
}
