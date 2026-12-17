package hook_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestCIGreenAndCIRedDocumentsEqualPublishedOnes(t *testing.T) {
	t.Parallel()
	for _, status := range []string{store.TaskCIGreen, store.TaskCIRed} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			e := stack(t)
			e.publish(t, "g1/a")
			e.publish(t, "g1/b")
			build := func(id string) hook.Document {
				d, err := hook.Build(context.Background(), e.opts.Store, e.opts.Cfg, e.opts.Paths.Root, id, hook.EventUpdate, "")
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
			parent, child := build("g1/a"), build("g1/b")

			storetest.SetStatus(t, e.opts.Store, "g1/a", status)
			if got := build("g1/a"); !reflect.DeepEqual(got, parent) {
				t.Errorf("document of a %s task = %+v, want %+v", status, got, parent)
			}
			if got := build("g1/b"); !reflect.DeepEqual(got, child) {
				t.Errorf("document of a child of a %s parent = %+v, want %+v", status, got, child)
			}
		})
	}
}
