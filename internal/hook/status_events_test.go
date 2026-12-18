package hook_test

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
)

func TestStatusEventReadyAndStaleBuildWithPublishedHead(t *testing.T) {
	t.Parallel()
	e := stack(t)
	res := e.publish(t, "g1/a")
	for _, event := range []string{hook.EventReady, hook.EventStale} {
		d, m := e.build(t, "g1/a", event, "")
		if d.Event != event || m["event"] != event {
			t.Errorf("event = %q (JSON %v), want %q", d.Event, m["event"], event)
		}
		if d.HeadSHA != res.SHA || m["head_sha"] != res.SHA {
			t.Errorf("%s: head_sha = %q, want the published commit %q", event, d.HeadSHA, res.SHA)
		}
		if d.BaseBranch != e.opts.Cfg.BaseBranch {
			t.Errorf("%s: base_branch = %q, want %q", event, d.BaseBranch, e.opts.Cfg.BaseBranch)
		}
	}
}

func TestStatusEventStackedTaskTargetsParentReviewBranch(t *testing.T) {
	t.Parallel()
	e := stack(t)
	e.publish(t, "g1/a")
	e.publish(t, "g1/b")
	d, _ := e.build(t, "g1/b", hook.EventStale, "")
	if d.BaseBranch != d.ParentReviewBranch || d.BaseBranch == "" {
		t.Errorf("base_branch = %q, want the parent review branch %q", d.BaseBranch, d.ParentReviewBranch)
	}
}

func TestStatusEventUnknownEventListsEveryEvent(t *testing.T) {
	t.Parallel()
	e := stack(t)
	_, err := hook.Build(context.Background(), e.opts.Store, e.opts.Cfg, e.opts.Paths.Root, "g1/a", "bogus", "")
	if err == nil {
		t.Fatal("Build with an unknown event succeeded")
	}
	for _, want := range []string{"publish", "update", "status", "ready", "stale"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not list %q", err, want)
		}
	}
}

func TestStatusEventUnpublishedTaskFailsWithNextStep(t *testing.T) {
	t.Parallel()
	e := stack(t)
	for _, event := range []string{hook.EventReady, hook.EventStale} {
		_, err := hook.Build(context.Background(), e.opts.Store, e.opts.Cfg, e.opts.Paths.Root, "g1/b", event, "")
		if err == nil {
			t.Fatalf("%s: Build of an unpublished task succeeded", event)
		}
		if msg := err.Error(); !strings.Contains(msg, "not published") || !strings.Contains(msg, "mill review approve g1/b") {
			t.Errorf("%s: error = %v", event, err)
		}
	}
}
