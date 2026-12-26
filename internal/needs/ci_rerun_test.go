package needs

import (
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/store"
)

// rerunEvent records a ci-rerun event of g1/a at sha with reason.
func rerunEvent(f *fixture, sha, reason string) {
	f.t.Helper()
	if _, err := f.s.AppendEvent(f.ctx, "ci-rerun", "g1", "g1/a", store.CIRerunData{SHA: sha, Failed: []string{"unit"}, Reason: reason}); err != nil {
		f.t.Fatal(err)
	}
}

func TestNeedsCIRerunUnreachableIsWaitingWithoutCommand(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	redPublished(f, redHead)
	redCI(f, redHead, "unit")
	rerunEvent(f, redHead, store.CIRerunReasonUnreachable)
	it := redCompute(f)
	if want := "CI red on unit, not reachable from this change: re-running CI"; it.What != want {
		t.Fatalf("What = %q, want %q", it.What, want)
	}
	if !it.Info || it.Command != "" {
		t.Fatalf("item = %+v, want waiting without a command", it)
	}
}

func TestNeedsCIRerunKnownFlakyUsesFlakyWording(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	redPublished(f, redHead)
	redCI(f, redHead, "unit")
	rerunEvent(f, redHead, store.CIRerunReasonKnownFlaky)
	if want := "CI red on unit, known flaky: re-running CI"; redCompute(f).What != want {
		t.Fatalf("What = %q, want %q", redCompute(f).What, want)
	}
}

func TestNeedsCIRerunGoesAwayWithNewerResult(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	redPublished(f, redHead)
	redCI(f, redHead, "unit")
	rerunEvent(f, redHead, store.CIRerunReasonUnreachable)
	if _, err := f.s.AppendEvent(f.ctx, cistatus.Event, "g1", "g1/a", map[string]any{"sha": redHead, "state": "success"}); err != nil {
		t.Fatal(err)
	}
	if got := redCompute(f).What; got == "CI red on unit, not reachable from this change: re-running CI" {
		t.Fatalf("What = %q, want the rerun item gone", got)
	}
	redCI(f, redHead, "unit")
	if want := "waiting: CI red at 11111111: unit; the keeper's CI fixer takes it"; redCompute(f).What != want {
		t.Fatalf("after newer red: What = %q, want %q", redCompute(f).What, want)
	}
}

func TestNeedsCIRerunOtherReasonKeepsRedItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	redPublished(f, redHead)
	redCI(f, redHead, "unit")
	rerunEvent(f, redHead, store.CIRerunReasonFixNothing)
	if want := "waiting: CI red at 11111111: unit; the keeper's CI fixer takes it"; redCompute(f).What != want {
		t.Fatalf("What = %q, want %q", redCompute(f).What, want)
	}
}
