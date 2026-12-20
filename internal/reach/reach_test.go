package reach

import (
	"context"
	"errors"
	"net"
	"os/exec"
	"reflect"
	"strings"
	"testing"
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
