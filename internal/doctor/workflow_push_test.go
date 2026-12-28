package doctor

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
)

// trackWorkflowFile writes a workflow file under .github/workflows/ in the repository at dir
// and stages it, so git ls-files lists it.
func trackWorkflowFile(t *testing.T, dir string) {
	t.Helper()
	wf := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wf, "ci.yml"), []byte("on: push\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(gitx.Bin(), "-C", dir, "add", "--", ".github/workflows/ci.yml").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v: %s", err, out)
	}
}

// workflowPushRepo is an initialised repository tracking one workflow file, whose config
// holds the given forge_workflow_push line ("" for no setting).
func workflowPushRepo(t *testing.T, setting string) string {
	t.Helper()
	dir := gitRepo(t)
	cfg := `check_cmd = "true"` + "\n"
	if setting != "" {
		cfg += "forge_workflow_push = \"" + setting + "\"\n"
	}
	initRepo(t, dir, cfg)
	trackWorkflowFile(t, dir)
	return dir
}

func workflowPushCheck(t *testing.T, dir string) (Check, bool) {
	t.Helper()
	for _, c := range Run(context.Background(), fakeEnv{tools: goodTools}.opts(dir)).Checks {
		if c.Name == "workflow_push" {
			return c, true
		}
	}
	return Check{}, false
}

func TestDoctorWorkflowPushWarnsWhenSettingUnknown(t *testing.T) {
	t.Parallel()
	c, ok := workflowPushCheck(t, workflowPushRepo(t, ""))
	if !ok || c.Status != Warn {
		t.Fatalf("workflow_push = %+v (present %v), want warn", c, ok)
	}
	for _, want := range []string{"Workflows permission", "forge_workflow_push = \"yes\"", ".mill/config.toml"} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("detail %q does not contain %q", c.Detail, want)
		}
	}
}

func TestDoctorWorkflowPushWarnsWhenSettingNo(t *testing.T) {
	t.Parallel()
	c, ok := workflowPushCheck(t, workflowPushRepo(t, "no"))
	if !ok || c.Status != Warn || !strings.Contains(c.Detail, "blocked at publish") || !strings.Contains(c.Detail, "pushed by hand") {
		t.Fatalf("workflow_push = %+v (present %v), want warn that such tasks are blocked at publish and pushed by hand", c, ok)
	}
}

func TestDoctorWorkflowPushPassesWhenSettingYes(t *testing.T) {
	t.Parallel()
	c, ok := workflowPushCheck(t, workflowPushRepo(t, "yes"))
	if !ok || c.Status != OK {
		t.Fatalf("workflow_push = %+v (present %v), want ok", c, ok)
	}
}

func TestDoctorWorkflowPushAbsentWithoutWorkflowFiles(t *testing.T) {
	t.Parallel()
	dir := gitRepo(t)
	initRepo(t, dir, `check_cmd = "true"`)
	if c, ok := workflowPushCheck(t, dir); ok {
		t.Fatalf("workflow_push = %+v, want no check in a repository without tracked workflow files", c)
	}
}

func TestDoctorWorkflowPushAbsentForUntrackedWorkflowFiles(t *testing.T) {
	t.Parallel()
	dir := gitRepo(t)
	initRepo(t, dir, `check_cmd = "true"`)
	wf := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wf, "ci.yml"), []byte("on: push\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if c, ok := workflowPushCheck(t, dir); ok {
		t.Fatalf("workflow_push = %+v, want no check for a workflow file git does not track", c)
	}
}

func TestDoctorWorkflowPushFailsWhenTrackedFilesCannotBeListed(t *testing.T) {
	t.Parallel()
	dir := workflowPushRepo(t, "yes")
	// A corrupt index makes git ls-files fail; the check must fail, not pass.
	if err := os.WriteFile(filepath.Join(dir, ".git", "index"), []byte("not an index"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, ok := workflowPushCheck(t, dir)
	if !ok || c.Status != Fail || !strings.Contains(c.Detail, "ls-files") {
		t.Fatalf("workflow_push = %+v (present %v), want fail naming ls-files", c, ok)
	}
}

func TestDoctorWorkflowPushInJSON(t *testing.T) {
	t.Parallel()
	dir := workflowPushRepo(t, "")
	r := Run(context.Background(), fakeEnv{tools: goodTools}.opts(dir))
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var got Report
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	c, ok := byName(got)["workflow_push"]
	if !ok || c.Status != Warn {
		t.Fatalf("JSON report workflow_push = %+v (present %v), want warn; JSON %s", c, ok, b)
	}
}
