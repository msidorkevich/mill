package gitx

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

func installPreReceive(t *testing.T, bare, body string) {
	t.Helper()
	hook := filepath.Join(bare, "hooks", "pre-receive")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	testenv.WriteExecutable(t, hook, []byte("#!/bin/sh\n"+body+"\n"))
}

func TestPushReviewWorkflowPermissionMessagesAreClassified(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"pat":   "refusing to allow a Personal Access Token to create or update workflow `.github/workflows/ci.yml` without `workflow` scope",
		"oauth": "refusing to allow an OAuth App to create or update workflow `.github/workflows/ci.yml` without `workflow` scope",
		"app":   "refusing to allow a GitHub App to create or update workflow `.github/workflows/ci.yml` without `workflows` permission",
		"case":  "Refusing To Allow a Personal Access Token TO CREATE OR UPDATE WORKFLOW `.github/workflows/ci.yml` without `workflow` scope",
	}
	for name, msg := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			r := repo(t)
			bare := bareRemote(t, r)
			sha, _ := RevParse(ctx, r, "main")
			installPreReceive(t, bare, "echo '"+msg+"' >&2\nexit 1")
			err := PushReview(ctx, r, "origin", sha, "review/g1/a", "")
			if err == nil {
				t.Fatal("push refused by the hook succeeded")
			}
			paths, ok := WorkflowPermissionRefusal(err)
			if !ok || !reflect.DeepEqual(paths, []string{".github/workflows/ci.yml"}) {
				t.Fatalf("WorkflowPermissionRefusal = %v, %v for %v", paths, ok, err)
			}
			if PushRetryable(err) {
				t.Fatalf("workflow-permission refusal is retryable: %v", err)
			}
		})
	}
}

func TestPushReviewWorkflowPermissionReturnsEveryPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := repo(t)
	bare := bareRemote(t, r)
	sha, _ := RevParse(ctx, r, "main")
	installPreReceive(t, bare, "for f in a b; do echo \"refusing to allow a Personal Access Token to create or update workflow \\`.github/workflows/$f.yml\\` without \\`workflow\\` scope\" >&2; done\nexit 1")
	err := PushReview(ctx, r, "origin", sha, "review/g1/a", "")
	paths, ok := WorkflowPermissionRefusal(err)
	if !ok || !reflect.DeepEqual(paths, []string{".github/workflows/a.yml", ".github/workflows/b.yml"}) {
		t.Fatalf("WorkflowPermissionRefusal = %v, %v for %v", paths, ok, err)
	}
}

func TestPushReviewWorkflowPermissionIgnoresOtherRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := repo(t)
	bare := bareRemote(t, r)
	first, _ := RevParse(ctx, r, "main")
	second := commitFile(t, r, "a.txt", "a\n", "a")
	if err := PushReview(ctx, r, "origin", first, "review/g1/a", ""); err != nil {
		t.Fatal(err)
	}
	// A lease failure.
	err := PushReview(ctx, r, "origin", second, "review/g1/a", second)
	if err == nil {
		t.Fatal("stale lease push succeeded")
	}
	if paths, ok := WorkflowPermissionRefusal(err); ok {
		t.Fatalf("lease failure classified as workflow refusal: %v", paths)
	}
	// Another hook message.
	installPreReceive(t, bare, "echo 'protected branch hook declined' >&2\nexit 1")
	err = PushReview(ctx, r, "origin", second, "review/g1/b", "")
	if err == nil {
		t.Fatal("push refused by the hook succeeded")
	}
	if paths, ok := WorkflowPermissionRefusal(err); ok {
		t.Fatalf("other refusal classified as workflow refusal: %v", paths)
	}
	if _, ok := WorkflowPermissionRefusal(nil); ok {
		t.Fatal("nil classified")
	}
}
