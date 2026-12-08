package syncer

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestSyncListsTaskChangedBeforeItsLandAsSkipped(t *testing.T) {
	t.Parallel()
	o, bare := fixture(t, "x")
	ctx := context.Background()
	git(t, o.Paths.Root, "push", "-q", bare, "mill/t/x:main")
	var out bytes.Buffer
	o.Out = &out
	o.BeforeAct = func(a reconcile.Action) {
		if a.TaskID == "x" && a.Kind == reconcile.Land {
			// Another process blocks x between the decision and the land.
			storetest.SetStatus(t, o.Store, "x", store.TaskBlocked)
		}
	}
	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatalf("Sync: %v (a changed task is not an error)", err)
	}
	if len(res.Landed) != 0 {
		t.Errorf("landed = %+v, want x left alone", res.Landed)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].TaskID != "x" || !strings.Contains(res.Skipped[0].Reason, "status changed from verified to blocked") {
		t.Fatalf("skipped = %+v", res.Skipped)
	}
	if !strings.Contains(out.String(), "x: skipped: its status changed") {
		t.Errorf("output lacks the skip of x:\n%s", out.String())
	}
	if tk, _ := o.Store.GetTask(ctx, "x"); tk.Status != store.TaskBlocked {
		t.Errorf("x is %s, want blocked", tk.Status)
	}
}
