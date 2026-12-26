package reach

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestReachUnreachableClassifiesNetworkFailures(t *testing.T) {
	for text, want := range map[string]bool{
		"Connection closed by 140.82.121.3 port 22":              true,
		"ssh: Could not resolve hostname github.com":             true,
		"fatal: unable to access: Connection refused":            true,
		"ssh: connect to host x port 22: Network is unreachable": true,
		"rejected: non-fast-forward":                             false,
		"":                                                       false,
	} {
		if got := Unreachable(text); got != want {
			t.Errorf("Unreachable(%q) = %v, want %v", text, got, want)
		}
	}
}

func okDial(context.Context, string, string) (net.Conn, error) {
	c, _ := net.Pipe()
	return c, nil
}

func TestReachProbeSucceedsWhenAllReachable(t *testing.T) {
	p := Probe{
		Hosts: []string{"a:443"}, Remote: "origin", Dial: okDial,
		LsRemote: func(context.Context, string, string) error { return nil },
	}
	if err := p.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestReachProbeNamesHostWhenDialFails(t *testing.T) {
	p := Probe{
		Hosts: []string{"api.anthropic.com:443"}, Remote: "origin",
		Dial:     func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("boom") },
		LsRemote: func(context.Context, string, string) error { return nil },
	}
	err := p.Check(context.Background())
	if err == nil || !strings.Contains(err.Error(), "api.anthropic.com:443") {
		t.Fatalf("err = %v", err)
	}
}

func TestReachProbeNamesRemoteWhenLsRemoteFails(t *testing.T) {
	p := Probe{
		Hosts: []string{"a:443"}, Remote: "origin", Dial: okDial,
		LsRemote: func(context.Context, string, string) error { return errors.New("down") },
	}
	err := p.Check(context.Background())
	if err == nil || !strings.Contains(err.Error(), "origin cannot be reached") {
		t.Fatalf("err = %v", err)
	}
}

func TestReachProbeDefaultLsRemoteReachesLocalBareRepo(t *testing.T) {
	dir := t.TempDir()
	bare := dir + "/bare.git"
	if out, err := exec.Command(gitBin(t), "init", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	p := Probe{Dir: dir, Remote: bare}
	if err := p.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.Remote = dir + "/missing.git"
	if err := p.Check(context.Background()); err == nil {
		t.Fatal("want an error for a missing remote")
	}
}

func gitBin(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	return p
}

func TestReachAPIHostsMapsRunners(t *testing.T) {
	got := APIHosts([]string{"claude", "codex", "opencode"})
	want := []string{"api.anthropic.com:443", "api.openai.com:443"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if h := APIHosts([]string{"opencode"}); len(h) != 0 {
		t.Fatalf("opencode hosts = %v", h)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(gitBin(t), append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// changeRepo makes a temporary repo and a commit that writes files; it returns the repo, the
// parent and the head.
func changeRepo(t *testing.T, files ...string) (dir, parent, head string) {
	t.Helper()
	dir = t.TempDir()
	git(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "base")
	parent = git(t, dir, "rev-parse", "HEAD")
	for _, f := range files {
		p := filepath.Join(dir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("y\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "change")
	return dir, parent, git(t, dir, "rev-parse", "HEAD")
}

func reachCfg(t *testing.T, script string) *config.Config {
	t.Helper()
	cfg := new(config.Config)
	*cfg = config.Default()
	if script != "" {
		p := filepath.Join(t.TempDir(), "reach.sh")
		testenv.WriteExecutable(t, p, []byte(script))
		cfg.CIReachCmd = "sh " + p
	}
	return cfg
}

func TestReachDocsOnlyChangeRunsNoCommand(t *testing.T) {
	dir, parent, head := changeRepo(t, "README.md", "docs/guide.txt")
	marker := filepath.Join(t.TempDir(), "ran")
	for _, script := range []string{"", "touch " + marker + "\necho ./...\n"} {
		res, err := Reach(context.Background(), reachCfg(t, script), dir, parent, head)
		if err != nil {
			t.Fatal(err)
		}
		if !res.DocsOnly || res.Unknown || res.Everything || res.Reaches("internal/cli") {
			t.Fatalf("res = %+v", res)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the reach command ran for a docs-only change")
	}
}

func TestReachWithoutCommandIsUnknown(t *testing.T) {
	dir, parent, head := changeRepo(t, "internal/cli/a.go")
	res, err := Reach(context.Background(), reachCfg(t, ""), dir, parent, head)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Unknown || res.DocsOnly || res.Reaches("internal/cli") || res.Reaches("./...") {
		t.Fatalf("res = %+v", res)
	}
}

func TestReachCommandLinesBecomePackages(t *testing.T) {
	dir, parent, head := changeRepo(t, "internal/cli/a.go")
	res, err := Reach(context.Background(), reachCfg(t, "echo ./internal/cli\necho\necho ./internal/store\n"), dir, parent, head)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"./internal/cli", "./internal/store"}; !reflect.DeepEqual(res.Packages, want) {
		t.Fatalf("Packages = %v, want %v", res.Packages, want)
	}
	for pkg, want := range map[string]bool{
		"github.com/x/repo/internal/cli":  true,
		"internal/cli":                    true,
		"./internal/store":                true,
		"github.com/x/repo/internal/clix": false,
		"github.com/x/repo/cli":           false,
		"internal/gate":                   false,
	} {
		if got := res.Reaches(pkg); got != want {
			t.Errorf("Reaches(%q) = %v, want %v", pkg, got, want)
		}
	}
}

// scripts/gate-pkgs.sh prints the reached packages on one line, separated by spaces.
func TestReachSpaceSeparatedPackagesOnOneLineAreEachReached(t *testing.T) {
	dir, parent, head := changeRepo(t, "internal/cli/a.go")
	res, err := Reach(context.Background(), reachCfg(t, "sorted='./internal/cli\n./internal/store\n./internal/tui'\necho $(printf \"$sorted\")\n"), dir, parent, head)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"./internal/cli", "./internal/store", "./internal/tui"}; !reflect.DeepEqual(res.Packages, want) {
		t.Fatalf("Packages = %v, want %v", res.Packages, want)
	}
	for _, pkg := range []string{"internal/cli", "github.com/x/repo/internal/store", "./internal/tui"} {
		if !res.Reaches(pkg) {
			t.Errorf("Reaches(%q) = false, want true", pkg)
		}
	}
	if res.Reaches("internal/gate") {
		t.Error("Reaches(\"internal/gate\") = true, want false")
	}
}

func TestReachEverythingForDotDotDot(t *testing.T) {
	dir, parent, head := changeRepo(t, "go.mod")
	res, err := Reach(context.Background(), reachCfg(t, "echo ./...\n"), dir, parent, head)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Everything || !res.Reaches("anything/at/all") {
		t.Fatalf("res = %+v", res)
	}
}

func TestReachFailingOrSilentCommandIsAnError(t *testing.T) {
	dir, parent, head := changeRepo(t, "a.go")
	for name, script := range map[string]string{
		"failing":           "echo ./a\nexit 3\n",
		"silent":            "exit 0\n",
		"only blank output": "echo\necho '  '\n",
	} {
		if _, err := Reach(context.Background(), reachCfg(t, script), dir, parent, head); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestReachCommandGetsExactlyTheChangedPaths(t *testing.T) {
	dir, parent, head := changeRepo(t, "b.go", "a/c.go", "docs/x.md")
	out := filepath.Join(t.TempDir(), "seen.txt")
	script := "cp \"$MILL_GATE_CHANGED_FILES\" " + testenv.Quote(out) + "\npwd > " + testenv.Quote(out+".pwd") + "\necho ./a\n"
	if _, err := Reach(context.Background(), reachCfg(t, script), dir, parent, head); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if want := "a/c.go\nb.go\ndocs/x.md\n"; string(got) != want {
		t.Fatalf("changed files = %q, want %q", got, want)
	}
	pwd, err := os.ReadFile(out + ".pwd")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(pwd)) == dir {
		t.Fatal("the command ran in the repository itself, not a detached checkout")
	}
}
