package tui

import (
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// tnpCIStatuses are the statuses of a published review whose CI has reported.
var tnpCIStatuses = []string{store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable}

func TestReviewKeysActOnCIPublishedStatuses(t *testing.T) {
	t.Parallel()
	for _, status := range append([]string{store.TaskPublished}, tnpCIStatuses...) {
		for _, tc := range []struct {
			name string
			keys []string
			want []string
		}{
			{"approve", []string{"a"}, []string{"review", "approve", "g1/v"}},
			{"reject", []string{"x", "too", " ", "big", "enter"}, []string{"review", "reject", "g1/v", "-m", "too big"}},
		} {
			t.Run(status+" "+tc.name, func(t *testing.T) {
				s := actStore(t)
				storetest.SetStatus(t, s, "g1/v", status)
				r := actModel(t, s)
				actSelectTask(t, r, "g1/v")
				drain(r.m, press(r.m, tc.keys...))
				if got := starts(r.f); len(got) != 1 || !slices.Equal(got[0], tc.want) {
					t.Errorf("starts = %q, want [%q]", got, tc.want)
				}
				if s := actStatus(r.m); s != "" {
					t.Errorf("status line = %q, want none", s)
				}
			})
		}
	}
}

func TestChangesKeyActsOnCIPublishedStatuses(t *testing.T) {
	t.Parallel()
	for _, status := range append([]string{store.TaskPublished}, tnpCIStatuses...) {
		t.Run(status, func(t *testing.T) {
			s := actStore(t)
			storetest.SetStatus(t, s, "g1/v", status)
			r := actModel(t, s)
			actSelectTask(t, r, "g1/v")
			drain(r.m, press(r.m, "c"))
			if len(*r.edited) != 1 {
				t.Fatalf("editor runs = %q, want one", *r.edited)
			}
			want := []string{"review", "changes", "g1/v", "--file"}
			if got := starts(r.f); len(got) != 1 || len(got[0]) != 5 || !slices.Equal(got[0][:4], want) {
				t.Errorf("starts = %q, want one beginning %q", got, want)
			}
		})
	}
}

func TestAutoWatchCountsCIPublishedStatuses(t *testing.T) {
	t.Parallel()
	for _, status := range tnpCIStatuses {
		t.Run(status, func(t *testing.T) {
			fx := tawSetup(t)
			storetest.SetStatus(t, fx.s, "g1/a", status)
			fx.open(t)
			fx.wantStarts(t, 1)
		})
	}
}

func TestKeeperLineCountsCIPublishedStatuses(t *testing.T) {
	t.Parallel()
	for _, status := range tnpCIStatuses {
		t.Run(status, func(t *testing.T) {
			fx := tklSetup(t)
			storetest.SetStatus(t, fx.s, "g1/a", status)
			m := fx.tklOpen(t, nil)
			tklWant(t, m, "⚠ keeper: no watch running; press k to start one")
		})
	}
}
