package reconcile_test

import (
	"testing"

	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
)

// retryPubBlocked is task id, blocked because its publish of attempt 1 was refused for cause,
// on dependencies deps.
func retryPubBlocked(id, cause string, deps ...string) reconcile.Task {
	t := task(id, store.TaskBlocked, "main", "h"+id, deps...)
	t.PublishBlocked, t.PublishBlockCause = 1, cause
	return t
}

func retryPubKind(t *testing.T, as []reconcile.Action, id string) reconcile.Kind {
	t.Helper()
	for _, a := range as {
		if a.TaskID == id {
			return a.Kind
		}
	}
	return ""
}

func TestRetryPubDecidesRetryForBaseMovedBlockWithoutDependencies(t *testing.T) {
	as := reconcile.Decide(snap(retryPubBlocked("c", store.PublishBlockBaseMoved)))
	a := find(t, as, "c")
	if a.Kind != reconcile.RetryPublish || a.Expect.Status != store.TaskBlocked || a.Expect.HeadSHA != "hc" {
		t.Fatalf("action = %+v, want a retry-publish expecting blocked at hc", a)
	}
	if string(reconcile.RetryPublish) != "retry-publish" {
		t.Errorf("kind = %q, want retry-publish", reconcile.RetryPublish)
	}
}

func TestRetryPubDecidesRetryOnceEveryDependencyLanded(t *testing.T) {
	s := snap(task("a", store.TaskLanded, "main", "ha"), task("b", store.TaskLanded, "main", "hb"),
		retryPubBlocked("c", store.PublishBlockBaseMoved, "a", "b"))
	a := find(t, reconcile.Decide(s), "c")
	if a.Kind != reconcile.RetryPublish {
		t.Fatalf("action = %+v, want a retry-publish", a)
	}
	if len(a.Expect.Parents) != 2 || a.Expect.Parents[0].Status != store.TaskLanded {
		t.Errorf("expected parents = %+v, want both landed", a.Expect.Parents)
	}
}

func TestRetryPubDecidesRetryWhenParentLandsInSameSnapshot(t *testing.T) {
	p := merged(published(task("a", store.TaskPublished, "main", "ha"), "review/a", "ha"))
	s := snap(p, retryPubBlocked("c", store.PublishBlockBaseMoved, "a"))
	as := reconcile.Decide(s)
	if got := retryPubKind(t, as, "a"); got != reconcile.Land {
		t.Fatalf("parent action = %q, want land; actions %+v", got, as)
	}
	a := find(t, as, "c")
	if a.Kind != reconcile.RetryPublish || len(a.Expect.Parents) != 1 || a.Expect.Parents[0].Status != store.TaskLanded {
		t.Fatalf("action = %+v, want a retry-publish expecting its parent landed", a)
	}
}

func TestRetryPubLeavesTaskWhileDependencyIsUnlanded(t *testing.T) {
	for _, st := range []string{store.TaskPublished, store.TaskVerified, store.TaskRunning, store.TaskBlocked} {
		s := snap(task("a", store.TaskLanded, "main", "ha"), task("b", st, "main", "hb"),
			retryPubBlocked("c", store.PublishBlockBaseMoved, "a", "b"))
		if got := retryPubKind(t, reconcile.Decide(s), "c"); got != "" {
			t.Errorf("dependency b %s: action = %q, want none", st, got)
		}
		s = snap(task("b", st, "main", "hb"), retryPubBlocked("c", store.PublishBlockBaseMoved, "b"))
		if got := retryPubKind(t, reconcile.Decide(s), "c"); got != "" {
			t.Errorf("single dependency %s: action = %q, want none", st, got)
		}
	}
}

func TestRetryPubLeavesTaskWhoseDependencyIsMissing(t *testing.T) {
	s := snap(retryPubBlocked("c", store.PublishBlockBaseMoved, "gone"))
	if got := retryPubKind(t, reconcile.Decide(s), "c"); got != "" {
		t.Errorf("action = %q, want none", got)
	}
}

func TestRetryPubIgnoresPublishBlocksOfOtherCauses(t *testing.T) {
	for _, cause := range []string{"", "push-failed"} {
		s := snap(task("a", store.TaskLanded, "main", "ha"), retryPubBlocked("c", cause, "a"))
		if got := retryPubKind(t, reconcile.Decide(s), "c"); got == reconcile.RetryPublish {
			t.Errorf("cause %q: action = %q, want no retry-publish", cause, got)
		}
		if got := retryPubKind(t, reconcile.Decide(snap(retryPubBlocked("d", cause))), "d"); got == reconcile.RetryPublish {
			t.Errorf("cause %q without dependencies: action = %q, want no retry-publish", cause, got)
		}
	}
}

func TestRetryPubIgnoresBaseMovedCauseWithoutPublishBlock(t *testing.T) {
	c := retryPubBlocked("c", store.PublishBlockBaseMoved)
	c.PublishBlocked = 0
	if got := retryPubKind(t, reconcile.Decide(snap(c)), "c"); got == reconcile.RetryPublish {
		t.Errorf("action = %q, want no retry-publish", got)
	}
}
