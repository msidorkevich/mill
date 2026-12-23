package launchagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// fakeLaunchctl records its calls and keeps the set of loaded services.
type fakeLaunchctl struct {
	mu     sync.Mutex
	calls  [][]string
	loaded map[string]bool
	fail   string // a subcommand that exits 1
}

func (f *fakeLaunchctl) run(_ context.Context, args ...string) (string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, args)
	if f.loaded == nil {
		f.loaded = map[string]bool{}
	}
	if args[0] == f.fail {
		return "boom", 1, nil
	}
	switch args[0] {
	case "print":
		if f.loaded[args[1]] {
			return "", 0, nil
		}
		return "Could not find service", notLoaded, nil
	case "bootstrap":
		label := strings.TrimSuffix(filepath.Base(args[2]), ".plist")
		f.loaded[args[1]+"/"+label] = true
	case "bootout":
		if !f.loaded[args[1]] {
			return "No such process", notLoaded, nil
		}
		delete(f.loaded, args[1])
	}
	return "", 0, nil
}

// verbs lists the subcommands called, in order.
func (f *fakeLaunchctl) verbs() []string {
	var v []string
	for _, c := range f.calls {
		v = append(v, c[0])
	}
	return v
}

func testAgent(t *testing.T, f *fakeLaunchctl) Agent {
	return Agent{Home: t.TempDir(), Label: "dev.mill.restart.test", UID: 501, Dir: "/repo",
		Env: []string{"PATH=/usr/bin:/bin"}, Launchctl: f.run}
}

func TestInstallWritesRunAtLoadPlistAndBootstraps(t *testing.T) {
	f := &fakeLaunchctl{}
	a := testAgent(t, f)
	argv := []string{"/usr/local/bin/mill", "run", "g1", "--retry-blocked"}
	if err := Install(context.Background(), a, argv); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(a.Home, "Library", "LaunchAgents", "dev.mill.restart.test.plist")
	body, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<key>RunAtLoad</key>\n\t<true/>",
		"<key>ProgramArguments</key>\n\t<array>\n\t\t<string>/usr/local/bin/mill</string>\n\t\t<string>run</string>\n\t\t<string>g1</string>\n\t\t<string>--retry-blocked</string>\n\t</array>",
		"<key>WorkingDirectory</key>\n\t<string>/repo</string>",
		"<key>Label</key>\n\t<string>dev.mill.restart.test</string>",
		"<key>PATH</key>\n\t\t<string>/usr/bin:/bin</string>",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("plist lacks %q:\n%s", want, body)
		}
	}
	if want := []string{"bootstrap", "gui/501", p}; !reflect.DeepEqual(f.calls[len(f.calls)-1], want) {
		t.Errorf("last launchctl call = %q, want %q", f.calls[len(f.calls)-1], want)
	}
}

func TestInstallIsIdempotentAndReloadsChangedPlist(t *testing.T) {
	f := &fakeLaunchctl{}
	a := testAgent(t, f)
	argv := []string{"mill", "run", "g1", "--retry-blocked"}
	if err := Install(context.Background(), a, argv); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if err := Install(context.Background(), a, argv); err != nil {
		t.Fatal(err)
	}
	if got := f.verbs(); !reflect.DeepEqual(got, []string{"print"}) {
		t.Errorf("second install of the same agent called %q, want only print", got)
	}
	f.calls = nil
	if err := Install(context.Background(), a, []string{"mill", "run", "g2", "--retry-blocked"}); err != nil {
		t.Fatal(err)
	}
	if got, want := f.verbs(), []string{"print", "bootout", "bootstrap"}; !reflect.DeepEqual(got, want) {
		t.Errorf("install of a changed agent called %q, want %q", got, want)
	}
	body, _ := os.ReadFile(Path(a.Home, a.Label))
	if !strings.Contains(string(body), "<string>g2</string>") {
		t.Errorf("plist not updated:\n%s", body)
	}
}

func TestInstallReportsBootstrapFailureWithNextStep(t *testing.T) {
	f := &fakeLaunchctl{fail: "bootstrap"}
	a := testAgent(t, f)
	err := Install(context.Background(), a, []string{"mill", "run", "--retry-blocked"})
	if err == nil || !strings.Contains(err.Error(), "exited 1: boom") || !strings.Contains(err.Error(), "plutil -lint") {
		t.Fatalf("err = %v, want the bootstrap failure and what to do", err)
	}
}

func TestInstallFailsWhenLoadedStateIsUnknown(t *testing.T) {
	f := &fakeLaunchctl{fail: "print"}
	a := testAgent(t, f)
	if err := Install(context.Background(), a, []string{"mill", "run"}); err == nil || !strings.Contains(err.Error(), "cannot tell") {
		t.Fatalf("err = %v, want a failure saying the loaded state is unknown", err)
	}
	broken := func(context.Context, ...string) (string, int, error) { return "", -1, errors.New("not found") }
	a.Launchctl = broken
	if err := Install(context.Background(), a, []string{"mill", "run"}); err == nil || !strings.Contains(err.Error(), "launchctl is on PATH") {
		t.Fatalf("err = %v, want a failure naming launchctl", err)
	}
}

func TestRemoveBootsOutAndDeletesPlist(t *testing.T) {
	f := &fakeLaunchctl{}
	a := testAgent(t, f)
	if err := Install(context.Background(), a, []string{"mill", "run", "g1", "--retry-blocked"}); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if err := Remove(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(Path(a.Home, a.Label)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("plist still there after Remove: %v", err)
	}
	if want := []string{"bootout", "gui/501/dev.mill.restart.test"}; !reflect.DeepEqual(f.calls[len(f.calls)-1], want) {
		t.Errorf("last launchctl call = %q, want %q", f.calls[len(f.calls)-1], want)
	}
	if len(f.loaded) != 0 {
		t.Errorf("agent still loaded: %v", f.loaded)
	}
}

func TestRemoveAbsentAgentIsNotAnError(t *testing.T) {
	f := &fakeLaunchctl{}
	a := testAgent(t, f)
	for i := 0; i < 2; i++ {
		if err := Remove(context.Background(), a); err != nil {
			t.Fatalf("remove %d: %v", i+1, err)
		}
	}
	for _, c := range f.calls {
		if c[0] == "bootout" {
			t.Errorf("bootout called for an agent that is not loaded: %q", c)
		}
	}
}

func TestRemoveReportsBootoutFailure(t *testing.T) {
	f := &fakeLaunchctl{}
	a := testAgent(t, f)
	if err := Install(context.Background(), a, []string{"mill", "run"}); err != nil {
		t.Fatal(err)
	}
	f.fail = "bootout"
	if err := Remove(context.Background(), a); err == nil || !strings.Contains(err.Error(), "bootout") {
		t.Fatalf("err = %v, want the bootout failure", err)
	}
}
