package publish

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

func TestPublishWorkflowPermissionRefusalBlocksOnceWithInstructions(t *testing.T) {
	t.Parallel()
	o, bare, _ := fixture(t)
	counter := filepath.Join(t.TempDir(), "pushes")
	hook := "#!/bin/sh\n" +
		"echo x >> '" + counter + "'\n" +
		"while read old new ref; do\n" +
		"  case \"$ref\" in\n" +
		"    refs/heads/review/*)\n" +
		"      echo 'remote: error: refusing to allow a Personal Access Token to create or update workflow `.github/workflows/ci.yml` without `workflow` scope' >&2\n" +
		"      exit 1;;\n" +
		"  esac\n" +
		"done\n"
	testenv.WriteExecutable(t, filepath.Join(bare, "hooks", "pre-receive"), []byte(hook))

	_, err := Publish(context.Background(), o)
	var we *WorkflowPermissionError
	if !errors.As(err, &we) {
		t.Fatalf("err = %v, want a *WorkflowPermissionError", err)
	}
	if BaseMovedRefusal(err) {
		t.Errorf("err = %v is a base-moved refusal, want none", err)
	}
	if we.Ref != "review/t1" || we.Remote != "origin" || we.Base != "main" || we.SHA == "" ||
		len(we.Paths) != 1 || we.Paths[0] != ".github/workflows/ci.yml" {
		t.Errorf("error fields = %+v", we)
	}
	for _, want := range []string{
		"cannot push workflow files (.github/workflows/ci.yml)",
		"lacks the Workflows permission",
		"Workflows: Read and write",
		"mill task retry t1",
		"git fetch origin && git switch main && git cherry-pick ",
		"git push origin main",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}

	data, rerr := os.ReadFile(counter)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if n := strings.Count(string(data), "x"); n != 1 {
		t.Errorf("push attempts = %d, want exactly 1", n)
	}
	if out := git(t, bare, "branch", "--list", "review/t1"); out != "" {
		t.Errorf("remote has review/t1 after the refusal: %q", out)
	}
	if shas := rnwEventSHAs(t, o.Store, "t1"); len(shas) != 0 {
		t.Errorf("task-published events = %v, want none", shas)
	}
	br, gerr := o.Store.GetBranch(context.Background(), "t1")
	if gerr != nil {
		t.Fatal(gerr)
	}
	if br.PublishedSHA != "" || br.PublishedRef != "" {
		t.Errorf("branch published = %s %s, want nothing", br.PublishedRef, br.PublishedSHA)
	}
	tk, gerr := o.Store.GetTask(context.Background(), "t1")
	if gerr != nil {
		t.Fatal(gerr)
	}
	if tk.Status != "verified" {
		t.Errorf("status = %s, want verified", tk.Status)
	}
}
