package gate

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/host"
)

// envLines runs env in a gate with o and returns the lines of its output that set name.
func envLines(t *testing.T, o Options, name string) []string {
	t.Helper()
	o.Cmds = []string{"env"}
	r := Run(context.Background(), o)
	if !r.Passed || len(r.Commands) != 1 {
		t.Fatalf("gate = %+v", r)
	}
	b, err := os.ReadFile(r.Commands[0].LogPath)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, name+"=") {
			lines = append(lines, l)
		}
	}
	return lines
}

func TestGateEnvAppendsToExistingVariable(t *testing.T) {
	t.Parallel()
	o := opts(t)
	o.Env = append(withoutVar(o.Env, "MILL_GATE_OPTS"), "MILL_GATE_OPTS=-Xmx512m -Dfoo=bar")
	o.ExtraEnv = []string{"MILL_GATE_OPTS=-Didle=60000"}
	got := envLines(t, o, "MILL_GATE_OPTS")
	want := "MILL_GATE_OPTS=-Xmx512m -Dfoo=bar -Didle=60000"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("MILL_GATE_OPTS in the gate command = %q, want [%q]", got, want)
	}
	if o.Env[len(o.Env)-1] != "MILL_GATE_OPTS=-Xmx512m -Dfoo=bar" {
		t.Fatalf("gate modified the caller's Env: %q", o.Env)
	}
}

func TestGateEnvSetsMissingVariable(t *testing.T) {
	t.Parallel()
	o := opts(t)
	o.Env = withoutVar(o.Env, "MILL_GATE_EXTRA")
	o.ExtraEnv = []string{"MILL_GATE_EXTRA=a=b c"}
	got := envLines(t, o, "MILL_GATE_EXTRA")
	want := "MILL_GATE_EXTRA=a=b c"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("MILL_GATE_EXTRA in the gate command = %q, want [%q]", got, want)
	}
}

func TestGateWithoutGateEnvAddsNothing(t *testing.T) {
	t.Parallel()
	o := opts(t)
	o.Env = withoutVar(o.Env, "GRADLE_OPTS")
	if got := envLines(t, o, "GRADLE_OPTS"); len(got) != 0 {
		t.Fatalf("GRADLE_OPTS in the gate command = %q, want none", got)
	}
}

// recordingHost starts commands on the exec host and records every argv it was given.
type recordingHost struct {
	host.Host
	mu    sync.Mutex
	argvs [][]string
}

func (h *recordingHost) Start(ctx context.Context, spec host.ProcSpec) (host.Handle, error) {
	h.mu.Lock()
	h.argvs = append(h.argvs, append([]string{}, spec.Argv...))
	h.mu.Unlock()
	return h.Host.Start(ctx, spec)
}

func TestGateNeverAddsGradleStopCommand(t *testing.T) {
	t.Parallel()
	h := &recordingHost{Host: host.NewExec()}
	o := opts(t, "./gradlew build", "gradle test")
	o.Host = h
	Run(context.Background(), o)
	if len(h.argvs) != 2 {
		t.Fatalf("gate started %d commands, want the 2 configured: %q", len(h.argvs), h.argvs)
	}
	for _, argv := range h.argvs {
		for _, a := range argv {
			if strings.Contains(a, "--stop") {
				t.Fatalf("gate started a command with --stop: %q", argv)
			}
		}
	}
}

// TestNoGoCodeRunsGradleStop scans the module's non-test Go code: no string literal may
// hold --stop, so nothing in mill can run `gradle --stop` or `./gradlew --stop`.
func TestNoGoCodeRunsGradleStop(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found at %s: %v", root, err)
	}
	scanned := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		scanned++
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if s, err := strconv.Unquote(lit.Value); err == nil && strings.Contains(s, "--stop") {
				t.Errorf("%s: string literal %s holds --stop", path, lit.Value)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned == 0 {
		t.Fatal("found no Go files to scan")
	}
}
