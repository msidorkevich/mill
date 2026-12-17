package publish

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func ppsStatus(t *testing.T, o Options, id string) string {
	t.Helper()
	tk, err := o.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status
}

func TestRepublishCIRedTaskPushesNewHeadAndRunsOnUpdate(t *testing.T) {
	t.Parallel()
	o, bare, br := fixture(t)
	ctx := context.Background()
	log := filepath.Join(t.TempDir(), "hook")
	o.Cfg.OnPublish = "echo publish >> '" + log + "'"
	o.Cfg.OnUpdate = "echo update >> '" + log + "'"
	first, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, o.Store, "t1", store.TaskCIRed)
	advance(t, o, br, "more.txt")

	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Republish || res.SHA == first.SHA {
		t.Errorf("result = %+v, want a re-publish of a new head", res)
	}
	if got := git(t, bare, "rev-parse", "refs/heads/review/t1"); got != res.SHA {
		t.Errorf("remote review/t1 = %s, want %s", got, res.SHA)
	}
	runs, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if string(runs) != "publish\nupdate\n" {
		t.Errorf("hooks run = %q, want on_publish then on_update", runs)
	}
	if got := ppsStatus(t, o, "t1"); got != store.TaskPublished {
		t.Errorf("status = %s, want published", got)
	}
}

func TestCIGreenAndCIRedTasksWithNothingNewAreRefusedAndKeepTheirStatus(t *testing.T) {
	t.Parallel()
	for _, status := range []string{store.TaskCIGreen, store.TaskCIRed} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			o, _, _ := fixture(t)
			ctx := context.Background()
			first, err := Publish(ctx, o)
			if err != nil {
				t.Fatal(err)
			}
			_, published := Publish(ctx, o)
			storetest.SetStatus(t, o.Store, "t1", status)

			_, err = Publish(ctx, o)
			if sha, ok := AlreadyPublished(err); !ok || sha != first.SHA || published == nil || err.Error() != published.Error() {
				t.Errorf("err = %v, want the refusal of a published task: %v", err, published)
			}
			if got := ppsStatus(t, o, "t1"); got != status {
				t.Errorf("status = %s, want %s", got, status)
			}
		})
	}
}

func TestCIGreenAndCIRedParentLetsItsChildPublish(t *testing.T) {
	t.Parallel()
	for _, status := range []string{store.TaskCIGreen, store.TaskCIRed} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			o, a, b := stackedFixture(t)
			ctx := context.Background()
			o.TaskID = a.TaskID
			if _, err := Publish(ctx, o); err != nil {
				t.Fatal(err)
			}
			storetest.SetStatus(t, o.Store, a.TaskID, status)
			o.TaskID = b.TaskID
			res, err := Publish(ctx, o)
			if err != nil {
				t.Fatal(err)
			}
			if res.Onto != "review/"+a.TaskID {
				t.Errorf("published onto %s, want the parent's review branch", res.Onto)
			}
		})
	}
}
