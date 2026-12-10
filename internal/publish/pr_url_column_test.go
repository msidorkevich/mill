package publish

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// pucBranch is the stored branch row of task id.
func pucBranch(t *testing.T, o Options, id string) store.Branch {
	t.Helper()
	b, err := o.Store.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPublishHookWithoutURLKeepsStoredPRURL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, _, br := fixture(t)
	o.Cfg.OnPublish = hookScript(t, "echo opened https://example.test/pr/7.")
	if _, err := Publish(ctx, o); err != nil {
		t.Fatal(err)
	}
	if got := pucBranch(t, o, "t1").PRURL; got != "https://example.test/pr/7" {
		t.Fatalf("pr_url after publish = %q, want https://example.test/pr/7", got)
	}

	// A successful update that prints no URL, and a failing one that does, keep it.
	for i, body := range []string{"echo pushed", "echo https://example.test/pr/99\nexit 3"} {
		o.Cfg.OnUpdate = hookScript(t, body)
		advance(t, o, br, []string{"y.txt", "z.txt"}[i])
		res, err := Publish(ctx, o)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Republish {
			t.Fatalf("result = %+v, want a re-publish", res)
		}
		if got := pucBranch(t, o, "t1").PRURL; got != "https://example.test/pr/7" {
			t.Fatalf("pr_url after update hook %q = %q, want https://example.test/pr/7 kept", body, got)
		}
	}

	// A successful update that prints a new URL replaces it.
	o.Cfg.OnUpdate = hookScript(t, "echo moved to https://example.test/pr/8")
	advance(t, o, br, "w.txt")
	if _, err := Publish(ctx, o); err != nil {
		t.Fatal(err)
	}
	if got := pucBranch(t, o, "t1").PRURL; got != "https://example.test/pr/8" {
		t.Fatalf("pr_url after an update that printed a new URL = %q, want https://example.test/pr/8", got)
	}
}

func TestPublishRecordsPublishedOnto(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, _, _ := fixture(t)
	if got := pucBranch(t, o, "t1").PublishedOnto; got != "" {
		t.Fatalf("published_onto before publishing = %q, want empty", got)
	}
	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Onto != "main" {
		t.Fatalf("result onto = %q, want main", res.Onto)
	}
	if got := pucBranch(t, o, "t1").PublishedOnto; got != "main" {
		t.Fatalf("published_onto = %q, want main", got)
	}
}
