package publish

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// newParentCheck is the forgeParent fixture (b stacked on the published a) with the status
// hook answering state and a LandParent stub that only records the call and lands a in the
// store: the tests move the remote themselves.
func newParentCheck(t *testing.T, state string) *forgeParent {
	t.Helper()
	f := newForgeParent(t, state)
	f.o.LandParent = func(ctx context.Context, parentID string) (bool, error) {
		f.landed = append(f.landed, parentID)
		storetest.SetStatus(t, f.o.Store, parentID, store.TaskLanded)
		return true, nil
	}
	return f
}

// mergeParentReview fast-forwards the remote main to a's published review commit, as a merge
// of a's pull request does, and returns that commit.
func (f *forgeParent) mergeParentReview(t *testing.T) string {
	t.Helper()
	sha := strings.TrimSpace(git(t, f.bare, "rev-parse", "refs/heads/review/"+f.a.TaskID))
	git(t, f.bare, "update-ref", "refs/heads/main", sha)
	return sha
}

func (f *forgeParent) reviewExists(t *testing.T, id string) bool {
	t.Helper()
	_, exists, err := gitx.RemoteBranchSHA(context.Background(), f.o.Paths.Root, "origin", "review/"+id)
	if err != nil {
		t.Fatal(err)
	}
	return exists
}

func TestParentStateNoneForTaskOnTheBaseBranch(t *testing.T) {
	t.Parallel()
	f := newParentCheck(t, "open")
	ps, err := ParentState(context.Background(), f.o, f.a.TaskID)
	if err != nil || ps.State != ParentNone || ps.ParentID != "" {
		t.Fatalf("ParentState(a) = %+v, %v; want none", ps, err)
	}
}

func TestParentStateOpenWhenParentReviewIsOnTheRemote(t *testing.T) {
	t.Parallel()
	f := newParentCheck(t, "open")
	f.o.Cfg.Status = ""
	ps, err := ParentState(context.Background(), f.o, f.b.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if ps.State != ParentOpen || ps.ParentID != f.a.TaskID || ps.Ref != "review/"+f.a.TaskID {
		t.Errorf("ParentState(b) = %+v, want open on review/%s", ps, f.a.TaskID)
	}
}

func TestParentStateMergedLandedWhenParentReviewIsInBase(t *testing.T) {
	t.Parallel()
	f := newParentCheck(t, "open")
	f.o.Cfg.Status = ""
	sha := f.mergeParentReview(t)
	ps, err := ParentState(context.Background(), f.o, f.b.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if ps.State != ParentMergedLanded || ps.Method != methodAncestor || ps.Commit != sha {
		t.Errorf("ParentState(b) = %+v, want merged-landed by %s at %s", ps, methodAncestor, sha)
	}
}

func TestParentStateUsesInjectedLandingDetection(t *testing.T) {
	t.Parallel()
	f := newParentCheck(t, "open")
	f.o.Cfg.Status = ""
	var asked []string
	f.o.DetectLanding = func(ctx context.Context, parentID string) (string, string, error) {
		asked = append(asked, parentID)
		return "patch", "abc123", nil
	}
	ps, err := ParentState(context.Background(), f.o, f.b.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if ps.State != ParentMergedLanded || ps.Method != "patch" || ps.Commit != "abc123" {
		t.Errorf("ParentState(b) = %+v, want merged-landed by patch at abc123", ps)
	}
	if len(asked) != 1 || asked[0] != f.a.TaskID {
		t.Errorf("DetectLanding asked for %q, want [%s]", asked, f.a.TaskID)
	}
}

func TestParentStateGoneWhenParentReviewBranchDeleted(t *testing.T) {
	t.Parallel()
	f := newParentCheck(t, "open")
	f.o.Cfg.Status = ""
	git(t, f.bare, "update-ref", "-d", "refs/heads/review/"+f.a.TaskID)
	ps, err := ParentState(context.Background(), f.o, f.b.TaskID)
	if err != nil || ps.State != ParentGone {
		t.Fatalf("ParentState(b) = %+v, %v; want gone", ps, err)
	}

	r := Republish(context.Background(), f.o, nil)
	if r.Outcome != Failed || r.Err == nil || !strings.Contains(r.Err.Error(), "was not published") || !strings.Contains(r.Err.Error(), "was deleted") {
		t.Fatalf("Republish = %+v, want failed naming the deleted parent branch", r)
	}
	if f.reviewExists(t, f.b.TaskID) || len(f.landed) != 0 {
		t.Errorf("review/b pushed = %v, LandParent calls %q; want neither", f.reviewExists(t, f.b.TaskID), f.landed)
	}
}

func TestParentStateMergedNotInBaseBlocksThePublish(t *testing.T) {
	t.Parallel()
	f := newParentCheck(t, "open")
	f.o.Cfg.Status = ""
	// review/a is moved back to main: its branch is in main, its published review is not.
	git(t, f.bare, "update-ref", "refs/heads/review/"+f.a.TaskID, "refs/heads/main")
	ps, err := ParentState(context.Background(), f.o, f.b.TaskID)
	if err != nil || ps.State != ParentMergedNotInBase {
		t.Fatalf("ParentState(b) = %+v, %v; want merged-not-in-base", ps, err)
	}

	r := Republish(context.Background(), f.o, nil)
	if r.Outcome != Failed || r.Err == nil || !strings.Contains(r.Err.Error(), "was merged into main") {
		t.Fatalf("Republish = %+v, want failed naming the merge", r)
	}
	if f.reviewExists(t, f.b.TaskID) || len(f.landed) != 0 {
		t.Errorf("review/b pushed = %v, LandParent calls %q; want neither", f.reviewExists(t, f.b.TaskID), f.landed)
	}
}

func TestParentStateForgeMergedNeedsNoGit(t *testing.T) {
	t.Parallel()
	f := newParentCheck(t, "merged")
	// The remote cannot be reached: the forge's answer alone decides.
	git(t, f.o.Paths.Root, "remote", "set-url", "origin", t.TempDir()+"/missing.git")
	ps, err := ParentState(context.Background(), f.o, f.b.TaskID)
	if err != nil || ps.State != ParentMergedLanded || ps.Forge != "merged" {
		t.Fatalf("ParentState(b) = %+v, %v; want merged-landed reported by the forge", ps, err)
	}
	if f.queryCount(t) != 1 {
		t.Errorf("forge asked %d times, want once", f.queryCount(t))
	}
}

func TestParentStateForgeFailureFallsBackToGit(t *testing.T) {
	t.Parallel()
	f := newParentCheck(t, "fail")
	sha := f.mergeParentReview(t)
	ctx := context.Background()
	ps, err := ParentState(ctx, f.o, f.b.TaskID)
	if err != nil || ps.State != ParentMergedLanded || ps.Commit != sha {
		t.Fatalf("ParentState(b) = %+v, %v; want merged-landed at %s found by git", ps, err, sha)
	}

	r := Republish(ctx, f.o, nil)
	if r.Outcome != Published || r.Result.Onto != "main" || r.Result.Retarget != "retargeted to main: review/"+f.a.TaskID+" was merged" {
		t.Fatalf("Republish = %+v, want published onto main after landing a", r)
	}
	if len(f.landed) != 1 || f.landed[0] != f.a.TaskID {
		t.Errorf("LandParent calls = %q, want [%s]", f.landed, f.a.TaskID)
	}
}

func TestParentStatePublishesOntoBaseWhenParentLandsDuringTheCheck(t *testing.T) {
	t.Parallel()
	f := newParentCheck(t, "open")
	f.o.Cfg.Status = ""
	ctx := context.Background()
	f.mergeParentReview(t)
	// A concurrent sync lands a after b's stack was read; detection then reports nothing for
	// the landed a, as the syncer's does.
	f.o.DetectLanding = func(ctx context.Context, parentID string) (string, string, error) {
		storetest.SetStatus(t, f.o.Store, parentID, store.TaskLanded)
		return "", "", nil
	}
	r := Republish(ctx, f.o, nil)
	if r.Outcome != Published || r.Err != nil || r.Result.Onto != "main" {
		t.Fatalf("Republish = %+v, want published onto main, never blocked as merged-not-in-base", r)
	}
	if !f.reviewExists(t, f.b.TaskID) {
		t.Error("review/b was not pushed")
	}
}

func TestParentStateForgeFailureWithOpenParentIsAnError(t *testing.T) {
	t.Parallel()
	f := newParentCheck(t, "fail")
	ps, err := ParentState(context.Background(), f.o, f.b.TaskID)
	if err == nil || !strings.Contains(err.Error(), "forge unreachable") {
		t.Fatalf("ParentState(b) = %+v, %v; want the forge's failure, never open", ps, err)
	}
}

func TestParentStateLsRemoteFailureIsAnErrorAndPushesNothing(t *testing.T) {
	t.Parallel()
	f := newParentCheck(t, "open")
	f.o.Cfg.Status = ""
	ctx := context.Background()
	url := strings.TrimSpace(git(t, f.o.Paths.Root, "remote", "get-url", "origin"))
	git(t, f.o.Paths.Root, "remote", "set-url", "origin", t.TempDir()+"/missing.git")

	ps, err := ParentState(ctx, f.o, f.b.TaskID)
	if err == nil || !strings.Contains(err.Error(), "ls-remote") {
		t.Fatalf("ParentState(b) = %+v, %v; want an ls-remote error", ps, err)
	}
	r := Republish(ctx, f.o, nil)
	if r.Outcome != Failed || r.Err == nil || !strings.Contains(r.Err.Error(), "nothing was pushed") {
		t.Fatalf("Republish = %+v, want failed with nothing pushed", r)
	}

	git(t, f.o.Paths.Root, "remote", "set-url", "origin", url)
	if f.reviewExists(t, f.b.TaskID) {
		t.Error("review/b was pushed, want nothing pushed")
	}
	if st := f.taskStatus(t, f.b.TaskID); st != store.TaskVerified {
		t.Errorf("b is %s, want still verified", st)
	}
}

func TestParentStateRepublishOfMergedParentPublishesOntoBase(t *testing.T) {
	t.Parallel()
	f := newParentCheck(t, "open")
	f.o.Cfg.Status = "" // no forge: git alone sees the merge
	ctx := context.Background()
	f.o.TaskID = f.b.TaskID
	if r := Republish(ctx, f.o, nil); r.Outcome != Published || r.Result.Onto != "review/"+f.a.TaskID {
		t.Fatalf("first publish of b = %+v, want onto review/%s", r, f.a.TaskID)
	}
	main := f.mergeParentReview(t)
	// b gets a new change to republish.
	br, err := f.o.Store.GetBranch(ctx, f.b.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	head := ldCommit(t, f.b.Worktree, "b2.txt")
	br.HeadSHA, br.GateSHA = head, head
	if err := f.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}

	r := Republish(ctx, f.o, nil)
	if r.Outcome != Published || r.Err != nil {
		t.Fatalf("republish of b = %+v, want published", r)
	}
	if len(f.landed) != 1 || f.landed[0] != f.a.TaskID {
		t.Errorf("LandParent calls = %q, want [%s]", f.landed, f.a.TaskID)
	}
	want := "retargeted to main: review/" + f.a.TaskID + " was merged"
	if r.Result.Onto != "main" || r.Result.Retarget != want {
		t.Errorf("onto %q, retarget %q; want main and %q", r.Result.Onto, r.Result.Retarget, want)
	}
	if got := f.remoteParent(t, f.b.TaskID); got != main {
		t.Errorf("remote review/%s sits on %s, want main %s", f.b.TaskID, got, main)
	}
	if got := publishedOntos(t, f.o.Store, f.b.TaskID); len(got) != 2 || got[1] != "main" {
		t.Errorf("task-published ontos of b = %q, want the republish onto main", got)
	}
}

// failedHookLine is the failed line of a hook report that is not the hook's own output.
func failedHookLine(t *testing.T, r Result, prefix string) string {
	t.Helper()
	for _, l := range r.HookReport {
		if l.Failed && strings.HasPrefix(l.Line, prefix) {
			return l.Line
		}
	}
	t.Fatalf("hook report %+v has no failed line starting %q", r.HookReport, prefix)
	return ""
}

func TestParentStateUndecidedAfterFailedHookNamesTheFailedCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// onPublish fails the hook of a publish into review/<parent> and breaks the check.
		onPublish func(f *forgeParent, missing string) string
		check     string
	}{
		{
			name: "ls-remote",
			onPublish: func(f *forgeParent, missing string) string {
				return fmt.Sprintf(`echo fail > '%s'; git remote set-url origin '%s'; echo "forge down"; exit 1`, f.stateFile, missing)
			},
			check: "git ls-remote origin review/",
		},
		{
			name: "forge query",
			onPublish: func(f *forgeParent, missing string) string {
				return fmt.Sprintf(`echo fail > '%s'; echo "forge down"; exit 1`, f.stateFile)
			},
			check: "the status hook's " + hook.EventPRState + " query for review/",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newParentCheck(t, "open")
			url := strings.TrimSpace(git(t, f.o.Paths.Root, "remote", "get-url", "origin"))
			f.o.Cfg.OnPublish = tc.onPublish(f, t.TempDir()+"/missing.git")

			r := Republish(context.Background(), f.o, nil)
			git(t, f.o.Paths.Root, "remote", "set-url", "origin", url)
			if r.Outcome != Published || r.Result.Onto != "review/"+f.a.TaskID {
				t.Fatalf("Republish = %+v, want published onto review/%s", r, f.a.TaskID)
			}
			line := failedHookLine(t, r.Result, f.b.TaskID+": could not tell whether review/"+f.a.TaskID+" was merged")
			if !strings.Contains(line, tc.check+f.a.TaskID+" failed") {
				t.Errorf("hook line %q does not name the failed check %q", line, tc.check+f.a.TaskID)
			}
			for _, wrong := range []string{"nothing was pushed", "nothing was published", "was not published"} {
				if strings.Contains(line, wrong) {
					t.Errorf("hook line %q claims %q, but b was pushed", line, wrong)
				}
			}
			if !f.reviewExists(t, f.b.TaskID) {
				t.Error("review/b is not on the remote, want it pushed")
			}
			if len(f.landed) != 0 {
				t.Errorf("LandParent calls = %q, want none", f.landed)
			}
		})
	}
}
