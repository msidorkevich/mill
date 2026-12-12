package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// emptyPubFixture is fixture with a last commit on the task branch that removes x.txt again,
// so the branch has no net change against its base, and an on_publish hook that writes a
// marker file. It returns the options, the bare remote and the marker's path.
func emptyPubFixture(t *testing.T) (Options, string, string) {
	t.Helper()
	ctx := context.Background()
	o, bare, br := fixture(t)
	git(t, br.Worktree, "rm", "-q", "x.txt")
	git(t, br.Worktree, "commit", "-q", "-m", "undo x")
	br.HeadSHA = git(t, br.Worktree, "rev-parse", "HEAD")
	br.GateSHA = br.HeadSHA
	if err := o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "hook-ran")
	o.Cfg.OnPublish = "touch '" + marker + "'"
	return o, bare, marker
}

// emptyPubLanded is the data of the task's task-landed events.
func emptyPubLanded(t *testing.T, s *store.Store, id string) []map[string]string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, e := range evs {
		if e.Kind != "task-landed" {
			continue
		}
		var d map[string]string
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func TestEmptyPubNoNetChangeLandsWithoutReviewBranchOrHook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, bare, marker := emptyPubFixture(t)
	var out bytes.Buffer
	o.Out = &out
	base := git(t, o.Paths.Root, "rev-parse", "main")

	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Empty || res.SHA != "" || len(res.HookReport) != 0 {
		t.Errorf("result = %+v, want an empty landing", res)
	}
	if _, err := gitx.RevParse(ctx, bare, "refs/heads/review/t1"); err == nil {
		t.Error("review/t1 was pushed to the remote")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("on_publish hook ran (marker stat: %v)", err)
	}
	tk, err := o.Store.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskLanded {
		t.Errorf("task status = %s, want landed", tk.Status)
	}
	landed := emptyPubLanded(t, o.Store, "t1")
	if len(landed) != 1 || landed[0]["method"] != MethodEmpty || landed[0]["commit"] != base || landed[0]["onto"] != "main" {
		t.Errorf("task-landed events = %v", landed)
	}
	want := "t1: no net change against main (" + strx.Short(base) + "); landed without a review branch (empty)\n"
	if !strings.Contains(out.String(), want) {
		t.Errorf("output = %q, want it to contain %q", out.String(), want)
	}
	if hookRuns(t, o.Store, "t1") != 0 {
		t.Error("a hook-run event was recorded")
	}
}

func TestEmptyPubRepublishPassesEmptyThrough(t *testing.T) {
	t.Parallel()
	o, _, _ := emptyPubFixture(t)
	r := Republish(context.Background(), o, nil)
	if r.Outcome != Published || !r.Empty || !r.Result.Empty || r.Err != nil {
		t.Errorf("republish = %+v, want an empty landing", r)
	}
}

func TestEmptyPubRealChangeStillPublishes(t *testing.T) {
	t.Parallel()
	o, bare, _ := fixture(t)
	res, err := Publish(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Empty || res.SHA == "" {
		t.Errorf("result = %+v, want a publish", res)
	}
	if got := git(t, bare, "rev-parse", "refs/heads/review/t1"); got != res.SHA {
		t.Errorf("remote review/t1 = %s, want %s", got, res.SHA)
	}
}
