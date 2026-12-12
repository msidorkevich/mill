package publish

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/strx"
)

// pocCommit writes content to name in dir, commits it and returns the commit.
func pocCommit(t *testing.T, dir, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", name)
	git(t, dir, "commit", "-q", "-m", "change "+name)
	return git(t, dir, "rev-parse", "HEAD")
}

// pocSetHead records head as the gated head of the task's branch, made from start ("" keeps
// the start it has).
func pocSetHead(t *testing.T, s *store.Store, id, start, head string) {
	t.Helper()
	br := pocBranch(t, s, id)
	if start != "" {
		br.BaseSHA, br.StartSHA = start, start
	}
	br.HeadSHA, br.GateSHA = head, head
	if err := s.SetBranchHead(context.Background(), br); err != nil {
		t.Fatal(err)
	}
}

func pocBranch(t *testing.T, s *store.Store, id string) store.Branch {
	t.Helper()
	br, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return br
}

// pocStack is the forgeParent fixture where the published parent a replaces the line of README
// and its child b adds a line next to it. LandParent lands a as a squash, a commit on main
// other than a's, whose README is mainReadme.
func pocStack(t *testing.T, state, mainReadme string) *forgeParent {
	t.Helper()
	ctx := context.Background()
	f := newForgeParent(t, state)
	s, root := f.o.Store, f.o.Paths.Root

	aHead := pocCommit(t, f.a.Worktree, "README", "parent\n")
	pocSetHead(t, s, f.a.TaskID, "", aHead)
	f.o.TaskID = f.a.TaskID
	if _, err := Publish(ctx, f.o); err != nil {
		t.Fatalf("publish a: %v", err)
	}
	git(t, f.b.Worktree, "rebase", "-q", "--onto", aHead, f.a.HeadSHA)
	pocSetHead(t, s, f.b.TaskID, aHead, pocCommit(t, f.b.Worktree, "README", "parent\nchild\n"))
	f.a, f.b = pocBranch(t, s, f.a.TaskID), pocBranch(t, s, f.b.TaskID)
	f.o.TaskID = f.b.TaskID

	f.o.LandParent = func(_ context.Context, parentID string) (bool, error) {
		f.landed = append(f.landed, parentID)
		git(t, root, "merge", "-q", "--squash", aHead)
		pocCommit(t, root, "README", mainReadme)
		git(t, root, "push", "-q", "origin", "main")
		storetest.SetStatus(t, s, parentID, store.TaskLanded)
		return true, nil
	}
	return f
}

// pocPublishedChild publishes b into review/<a>, gives it a new change, and sets an on_update
// hook that fails on review/<a> because the forge merged it meanwhile.
func pocPublishedChild(t *testing.T, f *forgeParent) {
	t.Helper()
	if r := Republish(context.Background(), f.o, nil); r.Outcome != Published || r.Result.Onto != "review/"+f.a.TaskID {
		t.Fatalf("first publish of b = %+v, want onto review/%s", r, f.a.TaskID)
	}
	pocSetHead(t, f.o.Store, f.b.TaskID, "", pocCommit(t, f.b.Worktree, "b2.txt", "b2\n"))
	f.o.Cfg.OnUpdate = fmt.Sprintf(`if grep -q '"base_branch":"review/'; then echo merged > '%s'; echo "base branch was merged"; exit 1; fi; echo updated`, f.stateFile)
}

func TestRetargetOfNeighbouringOwnChangePublishesOntoBase(t *testing.T) {
	t.Parallel()
	f := pocStack(t, "open", "parent\n")
	pocPublishedChild(t, f)
	ctx := context.Background()

	r := Republish(ctx, f.o, nil)
	if r.Outcome != Published || r.Err != nil || r.Result.Onto != "main" || r.Result.Retarget == "" {
		t.Fatalf("result = %+v, want retargeted onto main", r)
	}
	for _, l := range r.Result.HookReport {
		if l.Failed {
			t.Errorf("report has failure line %q after the retarget", l.Line)
		}
	}
	main := git(t, f.bare, "rev-parse", "refs/heads/main")
	if got := f.remoteParent(t, f.b.TaskID); got != main {
		t.Errorf("remote review/%s sits on %s, want main %s", f.b.TaskID, got, main)
	}
	if got := git(t, f.bare, "show", "refs/heads/review/"+f.b.TaskID+":README"); strings.TrimSpace(got) != "parent\nchild" {
		t.Errorf("published README = %q, want the parent's and the child's line", got)
	}
	br := pocBranch(t, f.o.Store, f.b.TaskID)
	if br.PublishedSHA != r.Result.SHA || br.PublishedOnto != "main" || f.taskStatus(t, f.b.TaskID) != store.TaskPublished {
		t.Errorf("b is %s, branch %+v; want published onto main at %s", f.taskStatus(t, f.b.TaskID), br, r.Result.SHA)
	}
	if last := latestHookRun(t, f.o.Store, f.b.TaskID); last["event"] != hook.EventUpdate || last["exit_code"] != float64(0) {
		t.Errorf("latest hook run = %v, want a successful on_update", last)
	}
	// The whole branch does conflict with main: checking it would refuse the publish.
	files, err := gitx.MergeConflicts(ctx, f.o.Paths.Root, main, br.HeadSHA)
	if err != nil || len(files) != 1 || files[0] != "README" {
		t.Errorf("merge of the whole branch conflicts in %q (err %v), want README", files, err)
	}
}

func TestPublishRefusesOwnChangeConflictBeforeGateAndPush(t *testing.T) {
	t.Parallel()
	f := pocStack(t, "merged", "parent\nother\n")
	ctx := context.Background()
	br := f.b
	br.GateSHA = "" // the gate would run
	if err := f.o.Store.SetBranchHead(ctx, br); err != nil {
		t.Fatal(err)
	}

	res, err := Publish(ctx, f.o)
	var re *RefusedError
	if !errors.As(err, &re) || re.Rule != ruleConflict {
		t.Fatalf("publish error = %v, want a conflict refusal", err)
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "refused (must not conflict with the base): ") || !strings.Contains(msg, "in README;") ||
		!strings.Contains(msg, "`mill sync` or `mill keep`") {
		t.Errorf("message = %q, want the rule, README and the restack advice", msg)
	}
	if res.GateRerun != nil {
		t.Errorf("gate ran: %+v", res.GateRerun)
	}
	if f.reviewExists(t, f.b.TaskID) {
		t.Error("review/b exists, want nothing pushed")
	}
	if st := f.taskStatus(t, f.b.TaskID); st != store.TaskVerified {
		t.Errorf("b is %s, want still verified", st)
	}
}

func TestRetargetFailureLeavesTaskPublished(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mainReadme string
		// onLand runs once the parent landed, before the second publish.
		onLand func(t *testing.T, f *forgeParent, cancel func())
		want   string // what the failed line says
	}{
		{name: "conflict", mainReadme: "parent\nother\n", want: "refused (must not conflict with the base)"},
		{name: "fetch", mainReadme: "parent\n", want: "fetch origin", onLand: func(t *testing.T, f *forgeParent, _ func()) {
			git(t, f.o.Paths.Root, "remote", "set-url", "origin", t.TempDir()+"/missing.git")
		}},
		{name: "cancelled", mainReadme: "parent\n", want: "context canceled", onLand: func(_ *testing.T, _ *forgeParent, cancel func()) {
			cancel()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := pocStack(t, "open", tc.mainReadme)
			pocPublishedChild(t, f)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			land := f.o.LandParent
			f.o.LandParent = func(ctx context.Context, parentID string) (bool, error) {
				ok, err := land(ctx, parentID)
				if tc.onLand != nil {
					tc.onLand(t, f, cancel)
				}
				return ok, err
			}

			r := Republish(ctx, f.o, nil)
			if r.Outcome != Published || r.Err != nil || r.Result.Onto != "review/"+f.a.TaskID || r.Result.Retarget != "" {
				t.Fatalf("result = %+v, want still published onto review/%s", r, f.a.TaskID)
			}
			if len(f.landed) != 1 {
				t.Fatalf("LandParent calls = %q, want one", f.landed)
			}
			br := pocBranch(t, f.o.Store, f.b.TaskID)
			remote := git(t, f.bare, "rev-parse", "refs/heads/review/"+f.b.TaskID)
			if r.Result.SHA != remote || br.PublishedSHA != remote || br.PublishedOnto != r.Result.Onto {
				t.Errorf("result at %s, remote at %s, recorded %s onto %s; want the first push everywhere", r.Result.SHA, remote, br.PublishedSHA, br.PublishedOnto)
			}
			if git(t, f.bare, "show", remote+":b2.txt") != "b2" {
				t.Error("the published commit lacks b's new change")
			}
			if st := f.taskStatus(t, f.b.TaskID); st != store.TaskPublished {
				t.Errorf("b is %s, want published", st)
			}
			line := failedHookLine(t, r.Result, f.b.TaskID+": review/"+f.a.TaskID+" was merged but")
			for _, want := range []string{tc.want, "stays published", "`mill sync` or keeper pass"} {
				if !strings.Contains(line, want) {
					t.Errorf("failed line %q lacks %q", line, want)
				}
			}
		})
	}
}

func TestRetargetFailureAfterPushDescribesWhatIsRecorded(t *testing.T) {
	t.Parallel()
	for _, recorded := range []bool{false, true} {
		t.Run(fmt.Sprintf("recorded=%v", recorded), func(t *testing.T) {
			t.Parallel()
			f := newForgeParent(t, "open")
			ctx := context.Background()
			first, err := Publish(ctx, f.o)
			if err != nil {
				t.Fatal(err)
			}
			again := first
			again.SHA, again.Parent, again.Onto = strings.Repeat("1", 40), strings.Repeat("2", 40), "main"
			want := first
			if recorded {
				// The commit was recorded, its base was not.
				if err := f.o.Store.SetBranchPublished(ctx, f.b.TaskID, again.Ref, again.SHA); err != nil {
					t.Fatal(err)
				}
				want.SHA, want.Parent = again.SHA, again.Parent
			}
			got := retargetFailed(ctx, f.o, first, again, "was merged", errors.New("disk full"))
			if got.SHA != want.SHA || got.Parent != want.Parent || got.Onto != "review/"+f.a.TaskID {
				t.Errorf("result = %+v, want %s on %s into review/%s", got, want.SHA, want.Parent, f.a.TaskID)
			}
			if line := failedHookLine(t, got, f.b.TaskID); !strings.Contains(line, "disk full") || !strings.Contains(line, strx.Short(want.SHA)) {
				t.Errorf("failed line = %q, want the cause and the recorded commit", line)
			}
		})
	}
}
