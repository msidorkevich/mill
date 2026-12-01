package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

// landCheckPublished is a fixture whose task "t" is published: its branch is pushed to the
// remote's branch "review".
func landCheckPublished(t *testing.T) (Options, string, store.Branch) {
	t.Helper()
	ctx := context.Background()
	o, bare := fixture(t, "t")
	br, err := o.Store.GetBranch(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	git(t, o.Paths.Root, "push", "-q", "origin", br.Name+":refs/heads/review")
	br.PublishedSHA, br.PublishedRef = br.HeadSHA, "review"
	if err := o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	if err := o.Store.SetTaskStatus(ctx, "t", store.TaskPublished, "", ""); err != nil {
		t.Fatal(err)
	}
	return o, bare, br
}

// landCheckMerge merges the remote branch "review" into the remote main and returns the merge.
func landCheckMerge(t *testing.T, bare string) string {
	t.Helper()
	forge := filepath.Join(t.TempDir(), "forge")
	git(t, t.TempDir(), "clone", "-q", bare, forge)
	git(t, forge, "checkout", "-q", "-B", "main", "origin/main")
	git(t, forge, "merge", "-q", "--no-ff", "-m", "Merge review", "origin/review")
	git(t, forge, "push", "-q", "origin", "main")
	return git(t, forge, "rev-parse", "HEAD")
}

// landCheckState is the task row and the events of task "t".
func landCheckState(t *testing.T, o Options) (store.Task, []store.Event) {
	t.Helper()
	tk, err := o.Store.GetTask(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	evs, err := o.Store.TaskEvents(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	return tk, evs
}

// landCheckLanded checks that "t" is landed, with the log line and the event data of a sync,
// and that its claim was released.
func landCheckLanded(t *testing.T, o Options, log string, want map[string]string) {
	t.Helper()
	tk, evs := landCheckState(t, o)
	if tk.Status != store.TaskLanded {
		t.Errorf("status = %s", tk.Status)
	}
	var got []map[string]string
	for _, e := range evs {
		if e.Kind != "task-landed" {
			continue
		}
		var d map[string]string
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		got = append(got, d)
	}
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Errorf("task-landed events = %v, want %v", got, want)
	}
	if line := "t: landed in " + short(want["commit"]) + " (" + want["method"] + ")\n"; log != line {
		t.Errorf("log = %q, want %q", log, line)
	}
	if err := o.Store.ClaimTasks(context.Background(), store.NewClaimer("other"), []string{"t"}); err != nil {
		t.Errorf("claim not released: %v", err)
	}
}

func TestLandCheckLandsPublishedTaskOnlyOnceFetched(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, bare, br := landCheckPublished(t)
	var out bytes.Buffer
	o.Out = &out
	merge := landCheckMerge(t, bare)
	tracked := git(t, o.Paths.Root, "rev-parse", "origin/main")

	// The merge is not fetched yet, and the check does not fetch it.
	landed, method, err := LandIfMerged(ctx, o, "t")
	if err != nil || landed || method != "" {
		t.Fatalf("before fetch = %v %q %v", landed, method, err)
	}
	if got := git(t, o.Paths.Root, "rev-parse", "origin/main"); got != tracked {
		t.Fatalf("origin/main moved to %s: the check fetched", got)
	}

	if err := gitx.Fetch(ctx, o.Paths.Root, "origin"); err != nil {
		t.Fatal(err)
	}
	landed, method, err = LandIfMerged(ctx, o, "t")
	if err != nil || !landed || method != MethodAncestor {
		t.Fatalf("after fetch = %v %q %v", landed, method, err)
	}
	landCheckLanded(t, o, out.String(), map[string]string{
		"method": MethodAncestor, "commit": merge, "upstream": "origin/main", "published_sha": br.PublishedSHA})
}

func TestLandCheckLeavesUnmergedTaskUnchanged(t *testing.T) {
	t.Parallel()
	for _, status := range []string{store.TaskPublished, store.TaskVerified} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			o, _, _ := landCheckPublished(t)
			if err := o.Store.SetTaskStatus(ctx, "t", status, "", ""); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			o.Out = &out
			tk, evs := landCheckState(t, o)

			landed, method, err := LandIfMerged(ctx, o, "t")
			if err != nil || landed || method != "" {
				t.Fatalf("result = %v %q %v", landed, method, err)
			}
			tkAfter, evsAfter := landCheckState(t, o)
			if !reflect.DeepEqual(tk, tkAfter) || !reflect.DeepEqual(evs, evsAfter) || out.Len() != 0 {
				t.Errorf("changed: task %+v, events %+v, log %q", tkAfter, evsAfter, out.String())
			}
		})
	}
}

func TestLandCheckLandsVerifiedTaskMergedIntoLocalBaseWithoutRemote(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, _ := fixture(t, "t")
	o.Cfg.Remote = ""
	var out bytes.Buffer
	o.Out = &out
	br, err := o.Store.GetBranch(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	git(t, o.Paths.Root, "merge", "-q", "--no-ff", "-m", "Merge t", br.Name)
	merge := git(t, o.Paths.Root, "rev-parse", "HEAD")

	landed, method, err := LandIfMerged(ctx, o, "t")
	if err != nil || !landed || method != MethodMerged {
		t.Fatalf("result = %v %q %v", landed, method, err)
	}
	landCheckLanded(t, o, out.String(), map[string]string{
		"method": MethodMerged, "commit": merge, "upstream": "main", "head_sha": br.HeadSHA})
}

func TestLandCheckLeavesBusyTaskUnchanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, bare, _ := landCheckPublished(t)
	var out bytes.Buffer
	o.Out = &out
	landCheckMerge(t, bare)
	if err := gitx.Fetch(ctx, o.Paths.Root, "origin"); err != nil {
		t.Fatal(err)
	}
	// A test process does not look like a live mill holder, so say every claim is alive.
	st, err := store.Open(ctx, o.Paths.DB, store.Options{ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	o.Store = st
	if err := o.Store.ClaimTasks(ctx, store.NewClaimer("other"), []string{"t"}); err != nil {
		t.Fatal(err)
	}

	landed, method, err := LandIfMerged(ctx, o, "t")
	if err != nil || landed || method != "" {
		t.Fatalf("result = %v %q %v", landed, method, err)
	}
	if tk, _ := landCheckState(t, o); tk.Status != store.TaskPublished {
		t.Errorf("status = %s", tk.Status)
	}
	if !strings.Contains(out.String(), "t: busy") {
		t.Errorf("log = %q", out.String())
	}
}
