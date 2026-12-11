package pipeline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func TestTriageNarrowRerunMarksTheGateCommandFlaky(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	argv := filepath.Join(dir, "argv")
	fake := filepath.Join(dir, "go.sh")
	if err := os.WriteFile(fake, []byte("echo \"$*\" >> '"+argv+"'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The gate command fails once, writing a go test -json report naming TestA in
	// example.com/a and TestB in example.com/b, and passes afterwards.
	cmd := `n=$(cat '` + count + `' 2>/dev/null || echo 0); echo $((n+1)) > '` + count + `'; [ "$n" -ge 1 ] || { printf -- '` +
		`{"Action":"fail","Package":"example.com/a","Test":"TestA","Elapsed":0}\n` +
		`{"Action":"fail","Package":"example.com/b","Test":"TestB","Elapsed":0}\n` +
		`' > "$MILL_TEST_REPORT_DIR/go.json"; exit 1; }`
	e := setup(t, cmd, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) {
		c.Rerun = &config.RerunRule{Cmd: "sh " + fake + " test -run {tests} {args}"}
	})
	flakyBlockBase(t, e, "TestA", "TestB")
	e.task(t, "narrow")
	out := e.run(t, "narrow")
	if out.Status != store.TaskBlocked || !strings.HasPrefix(out.Reason, "flaky test TestA and 1 more: ") || out.Attempts != 1 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	b, err := os.ReadFile(argv)
	if err != nil {
		t.Fatalf("narrowed rerun did not run: %v\n%s", err, e.out)
	}
	if got, want := string(b), "test -run ^(TestA|TestB)$ example.com/a example.com/b\n"; got != want {
		t.Errorf("narrowed rerun argv = %q, want %q", got, want)
	}
	if b, err := os.ReadFile(count); err != nil || string(b) != "1\n" {
		t.Errorf("gate command runs = %q (%v), want 1: the rerun should be narrowed", b, err)
	}
	evs := e.events(t, "narrow", "gate-flaky")
	if len(evs) != 1 {
		t.Fatalf("gate-flaky events = %v", evs)
	}
	if cmds, _ := evs[0]["commands"].([]any); len(cmds) != 1 || cmds[0] != cmd {
		t.Fatalf("gate-flaky commands = %v, want the gate command", evs[0]["commands"])
	}
}
