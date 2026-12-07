package hook

import (
	"context"
	"encoding/json"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/testenv"
)

const forgeRemoteURL = "https://forge.example.test/acme/widgets.git"

// newForgeFixture is newFixture with a git repository at the root whose origin is set.
func newForgeFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", forgeRemoteURL}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = f.root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return f
}

// writeHook writes an executable shell script and returns the command that runs it.
func (f *fixture) writeHook(t *testing.T, name, body string) string {
	t.Helper()
	p := f.path(name)
	testenv.WriteExecutable(t, p, []byte("#!/bin/sh\n"+body))
	return "'" + p + "'"
}

// recordingHook saves its event and stdin, prints noise, then prints out on stdout.
func (f *fixture) recordingHook(t *testing.T, out string) string {
	return f.writeHook(t, "hook.sh", `echo "$MILL_HOOK_EVENT" > '`+f.path("event")+`'
cat > '`+f.path("stdin")+`'
echo 'querying the forge...'
echo '{"noise":1}' >&2
cat <<'EOF'
`+out+`
EOF
`)
}

func readQuery(t *testing.T, f *fixture) ForgeQuery {
	t.Helper()
	var q ForgeQuery
	if err := json.Unmarshal([]byte(read(t, f.path("stdin"))), &q); err != nil {
		t.Fatalf("stdin is not JSON: %v", err)
	}
	return q
}

func TestQueryPRStateReturnsWhatTheHookPrints(t *testing.T) {
	t.Parallel()
	f := newForgeFixture(t)
	cfg := hookConfig()
	cfg.Status = f.recordingHook(t, `{"schema":"mill/pr-state@1","number":42,"state":"merged","target":"main","url":"https://forge.example.test/pr/42"}`)

	got, err := QueryPRState(context.Background(), f.runner(cfg, time.Millisecond), "mill/g1/a")
	if err != nil {
		t.Fatal(err)
	}
	want := PRState{Number: 42, State: "merged", Target: "main", URL: "https://forge.example.test/pr/42"}
	if got != want {
		t.Errorf("state = %+v, want %+v", got, want)
	}
	if ev := strings.TrimSpace(read(t, f.path("event"))); ev != EventPRState {
		t.Errorf("MILL_HOOK_EVENT = %q, want %s", ev, EventPRState)
	}
	wantQ := ForgeQuery{Schema: "mill/forge-query@1", Event: "pr-state", Remote: "origin", RemoteURL: forgeRemoteURL, BaseBranch: cfg.BaseBranch, Branch: "mill/g1/a"}
	if q := readQuery(t, f); q != wantQ {
		t.Errorf("stdin = %+v, want %+v", q, wantQ)
	}
	if strings.Contains(read(t, f.path("stdin")), "branch_pattern") {
		t.Errorf("pr-state stdin has a branch_pattern: %s", read(t, f.path("stdin")))
	}
	if evs := hookEvents(t, f.st); len(evs) != 0 {
		t.Errorf("got %d %s events for a forge query, want 0", len(evs), RunEvent)
	}
	if f.stderr.Len() != 0 {
		t.Errorf("stderr = %q, want nothing", f.stderr.String())
	}
}

func TestQueryPRStateAcceptsNone(t *testing.T) {
	t.Parallel()
	f := newForgeFixture(t)
	cfg := hookConfig()
	cfg.Status = f.recordingHook(t, `{"schema":"mill/pr-state@1","number":0,"state":"none","target":"","url":""}`)

	got, err := QueryPRState(context.Background(), f.runner(cfg, 0), "mill/g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if got != (PRState{State: "none"}) {
		t.Errorf("state = %+v, want none", got)
	}
}

func TestListPRsReturnsWhatTheHookPrints(t *testing.T) {
	t.Parallel()
	f := newForgeFixture(t)
	cfg := hookConfig()
	cfg.Status = f.recordingHook(t, `{"schema":"mill/pr-list@1","prs":[
  {"number":7,"branch":"review/g1/a","target":"main","url":"https://forge.example.test/pr/7","title":"Add a"},
  {"number":8,"branch":"review/g1/b","target":"review/g1/a","url":"https://forge.example.test/pr/8","title":"Add b"}
]}`)

	got, err := ListPRs(context.Background(), f.runner(cfg, 0), "review/*")
	if err != nil {
		t.Fatal(err)
	}
	want := []PR{
		{Number: 7, Branch: "review/g1/a", Target: "main", URL: "https://forge.example.test/pr/7", Title: "Add a"},
		{Number: 8, Branch: "review/g1/b", Target: "review/g1/a", URL: "https://forge.example.test/pr/8", Title: "Add b"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("prs = %+v\nwant  %+v", got, want)
	}
	if ev := strings.TrimSpace(read(t, f.path("event"))); ev != EventPRList {
		t.Errorf("MILL_HOOK_EVENT = %q, want %s", ev, EventPRList)
	}
	wantQ := ForgeQuery{Schema: "mill/forge-query@1", Event: "pr-list", Remote: "origin", RemoteURL: forgeRemoteURL, BaseBranch: cfg.BaseBranch, BranchPattern: "review/*"}
	if q := readQuery(t, f); q != wantQ {
		t.Errorf("stdin = %+v, want %+v", q, wantQ)
	}
	if evs := hookEvents(t, f.st); len(evs) != 0 {
		t.Errorf("got %d %s events for a forge query, want 0", len(evs), RunEvent)
	}
}

func TestListPRsEmptyListIsNotNil(t *testing.T) {
	t.Parallel()
	f := newForgeFixture(t)
	cfg := hookConfig()
	cfg.Status = f.recordingHook(t, `{"schema":"mill/pr-list@1","prs":[]}`)

	got, err := ListPRs(context.Background(), f.runner(cfg, 0), "review/*")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("prs = %#v, err = %v; want an empty list", got, err)
	}
}

func TestForgeQueriesNeedAStatusHook(t *testing.T) {
	t.Parallel()
	cfg := hookConfig()
	if ForgeQueries(cfg) {
		t.Error("ForgeQueries = true without a status hook")
	}
	cfg.Status = "true"
	if !ForgeQueries(cfg) {
		t.Error("ForgeQueries = false with a status hook")
	}
}

func TestForgeQueryFailuresSayWhatFailedAndWhatToDo(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		status  string // the hook body; empty leaves the hook unconfigured
		timeout time.Duration
		want    []string
	}{
		{name: "unconfigured", want: []string{"no status hook is configured", "set `status` in the config"}},
		{name: "non-zero exit", status: "echo 'forge is down' >&2; exit 3", want: []string{"failed (exit 3)", "forge is down", "fix the status hook"}},
		{name: "timeout", status: "sleep 5", timeout: 50 * time.Millisecond, want: []string{"timed out", "raise hook_timeout"}},
		{name: "no JSON", status: "echo 'all fine'", want: []string{"no valid", "stdout has no JSON object", "fix the hook"}},
		{name: "wrong schema", status: `echo '{"schema":"mill/status@1","state":"none","prs":[]}'`, want: []string{"schema is", "fix the hook"}},
		{name: "invalid state", status: `echo '{"schema":"mill/pr-state@1","number":1,"state":"draft","prs":[{"number":0}]}'`, want: []string{"fix the hook"}},
		{name: "truncated JSON", status: "echo '{\"schema\":' ; exit 0", want: []string{"stdout has no JSON object"}},
	}
	for _, tc := range cases {
		for _, event := range []string{EventPRState, EventPRList} {
			t.Run(tc.name+"/"+event, func(t *testing.T) {
				t.Parallel()
				f := newForgeFixture(t)
				cfg := hookConfig()
				if tc.timeout != 0 {
					cfg.HookTimeout = config.Duration{Duration: tc.timeout}
				}
				if tc.status != "" {
					cfg.Status = f.writeHook(t, "hook.sh", tc.status+"\n")
				}
				r := f.runner(cfg, 0)
				var err error
				if event == EventPRState {
					var st PRState
					st, err = QueryPRState(context.Background(), r, "mill/g1/a")
					if st.State == "none" {
						t.Errorf("state = none for a failed query")
					}
				} else {
					var prs []PR
					prs, err = ListPRs(context.Background(), r, "review/*")
					if prs != nil {
						t.Errorf("prs = %v for a failed query", prs)
					}
				}
				if err == nil {
					t.Fatal("err = nil, want an error")
				}
				for _, w := range append([]string{event}, tc.want...) {
					if !strings.Contains(err.Error(), w) {
						t.Errorf("err = %q, want it to contain %q", err, w)
					}
				}
				if evs := hookEvents(t, f.st); len(evs) != 0 {
					t.Errorf("got %d %s events for a forge query, want 0", len(evs), RunEvent)
				}
			})
		}
	}
}

func TestForgeQueryInvalidPRStateIsAnError(t *testing.T) {
	t.Parallel()
	for name, out := range map[string]string{
		"unknown state":       `{"schema":"mill/pr-state@1","number":1,"state":"draft","target":"main","url":"u"}`,
		"open without number": `{"schema":"mill/pr-state@1","number":0,"state":"open","target":"main","url":"u"}`,
		"number not a number": `{"schema":"mill/pr-state@1","number":"1","state":"open","target":"main","url":"u"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newForgeFixture(t)
			cfg := hookConfig()
			cfg.Status = f.recordingHook(t, out)
			st, err := QueryPRState(context.Background(), f.runner(cfg, 0), "mill/g1/a")
			if err == nil || !strings.Contains(err.Error(), "pr-state") || !strings.Contains(err.Error(), "fix the hook") {
				t.Errorf("state = %+v, err = %v; want an error naming pr-state and the fix", st, err)
			}
		})
	}
}

func TestRunRejectsUnknownEventListingEveryEvent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig()
	cfg.Status = "true"
	_, err := f.runner(cfg, 0).Run(context.Background(), "merge", "g1", "g1/a", struct{}{})
	if err == nil {
		t.Fatal("err = nil for an unknown event")
	}
	for _, ev := range []string{"merge", "publish", "update", "status", "pr-state", "pr-list"} {
		if !strings.Contains(err.Error(), ev) {
			t.Errorf("err = %q, want it to list %q", err, ev)
		}
	}
}
