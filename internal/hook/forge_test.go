package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"syscall"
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

// writeHook writes a shell script and returns the command that runs it: `sh <script>`, which
// reads the script rather than executing the file. The script is never executed: macOS
// holds the first exec of every newly written file (it carries com.apple.provenance) for a
// syspolicyd assessment of about 100ms, and those assessments are queued machine-wide, so
// with many tests running in parallel a one-line hook waited out the whole hook_timeout
// before its shell even started.
func (f *fixture) writeHook(t *testing.T, name, body string) string {
	t.Helper()
	p := f.path(name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write hook script: %v", err)
	}
	return "sh " + testenv.Quote(p)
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

// The forge tests timed out (finding 148) because every subtest wrote a fresh hook script and
// exec'd it: on macOS the first exec of a newly written file waits for a syspolicyd assessment,
// and those are served one at a time machine-wide, so a one-line echo hook waited out the
// whole hook_timeout and was killed before it printed anything. How long that stall lasts is up
// to the machine, so this does not time it. With run() alone (no git, no store, no locks,
// nothing else forking) it checks that the fixture's hooks are files that are only read
// (`sh <script>`, not executable), which no assessment holds up, and that many fresh hooks of
// both kinds, run concurrently, end with their own exit code and output when hook_timeout
// leaves them the time.
func TestFreshHookScriptsRunConcurrentlyFinishWithinTheHookTimeout(t *testing.T) {
	const hooks = 48
	timeout := testenv.HangLimit(t)
	f := newFixture(t)
	runAll := func(cmds []string) []outcome {
		outs := make([]outcome, len(cmds))
		var wg sync.WaitGroup
		for i, cmd := range cmds {
			wg.Add(1)
			go func() {
				defer wg.Done()
				outs[i] = run(context.Background(), f.dir, cmd, nil, []byte("{}"), timeout, nil, true)
			}()
		}
		wg.Wait()
		return outs
	}
	want := func(i int) string { return fmt.Sprintf("hook %d failed", i) }

	var viaSh []string
	for i := range hooks {
		name := fmt.Sprintf("sh-%d.sh", i)
		cmd := f.writeHook(t, name, fmt.Sprintf("echo '%s' >&2; exit 3\n", want(i)))
		if cmd != "sh "+testenv.Quote(f.path(name)) {
			t.Fatalf("fixture hook command = %q, want sh to read the script", cmd)
		}
		if fi, err := os.Stat(f.path(name)); err != nil {
			t.Fatal(err)
		} else if fi.Mode()&0o111 != 0 {
			t.Fatalf("fixture hook %s has mode %s, want it not executable", name, fi.Mode())
		}
		viaSh = append(viaSh, cmd)
	}
	for i, out := range runAll(viaSh) {
		if out.timedOut || out.exitCode != 3 || out.tail != want(i) {
			t.Errorf("fixture hook %d = timed out %v, exit %d, tail %q; want exit 3 with tail %q",
				i, out.timedOut, out.exitCode, out.tail, want(i))
		}
	}

	// The old fixture: write an executable, then exec it.
	var viaExec []string
	for i := range hooks {
		p := f.path(fmt.Sprintf("exec-%d.sh", i))
		testenv.WriteExecutable(t, p, []byte(fmt.Sprintf("#!/bin/sh\necho '%s' >&2; exit 3\n", want(i))))
		viaExec = append(viaExec, testenv.Quote(p))
	}
	for i, out := range runAll(viaExec) {
		if out.timedOut || out.exitCode != 3 || out.tail != want(i) {
			t.Errorf("first exec of fresh script %d = timed out %v, exit %d, tail %q; want exit 3 with tail %q",
				i, out.timedOut, out.exitCode, out.tail, want(i))
		}
	}
}

// A process that outlives the hook and keeps its stdout and stderr open (here the hook's own
// background child; a process forked concurrently elsewhere would do the same) delays Wait by
// at most waitDelay after the hook exits. The hook is reported with its exit code and output,
// not as a timeout: the child never lets go by itself, so waiting for it would end in one.
func TestHookThatExitsIsNotTimedOutWhileAnotherProcessHoldsItsPipes(t *testing.T) {
	t.Parallel()
	f := newForgeFixture(t)
	cfg := hookConfig(t)
	// The background child blocks opening a FIFO nobody writes to and holds the hook's
	// stdout and stderr open until the runner kills the group.
	if err := syscall.Mkfifo(f.path("fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Status = f.writeHook(t, "hook.sh", "cat "+testenv.Quote(f.path("fifo"))+" &\necho 'forge is down' >&2; exit 3\n")
	res, err := f.runner(cfg, 0).Run(context.Background(), EventPRState, "", "", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if res.TimedOut || res.ExitCode != 3 || res.Tail != "forge is down" {
		t.Errorf("result = timed out %v, exit %d, tail %q; want exit 3 with tail %q", res.TimedOut, res.ExitCode, res.Tail, "forge is down")
	}
}

func TestQueryPRStateReturnsWhatTheHookPrints(t *testing.T) {
	t.Parallel()
	f := newForgeFixture(t)
	cfg := hookConfig(t)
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
	cfg := hookConfig(t)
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
	cfg := hookConfig(t)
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
	cfg := hookConfig(t)
	cfg.Status = f.recordingHook(t, `{"schema":"mill/pr-list@1","prs":[]}`)

	got, err := ListPRs(context.Background(), f.runner(cfg, 0), "review/*")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("prs = %#v, err = %v; want an empty list", got, err)
	}
}

func TestForgeQueriesNeedAStatusHook(t *testing.T) {
	t.Parallel()
	cfg := hookConfig(t)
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
		name   string
		status string // the hook body; empty leaves the hook unconfigured
		hangs  bool   // the hook never ends by itself and has a short hook_timeout
		want   []string
	}{
		{name: "unconfigured", want: []string{"no status hook is configured", "set `status` in the config"}},
		{name: "non-zero exit", status: "echo 'forge is down' >&2; exit 3", want: []string{"failed (exit 3)", "forge is down", "fix the status hook"}},
		{name: "timeout", hangs: true, want: []string{"timed out", "raise hook_timeout"}},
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
				cfg := hookConfig(t)
				var hang hangingCommand
				if tc.hangs {
					hang = newHangingCommand(t)
					cfg.HookTimeout = config.Duration{Duration: 50 * time.Millisecond}
					cfg.Status = f.writeHook(t, "hook.sh", hang.script+"\n")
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
				if tc.hangs {
					hang.waitGone(t)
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
			cfg := hookConfig(t)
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
	cfg := hookConfig(t)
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

// prcQuery runs QueryPRComments against a hook with the given body.
func prcQuery(t *testing.T, body string) (*fixture, []PRComment, error) {
	t.Helper()
	f := newForgeFixture(t)
	cfg := hookConfig(t)
	cfg.Status = f.writeHook(t, "hook.sh", body+"\n")
	got, err := QueryPRComments(context.Background(), f.runner(cfg, 0), "review/g1/a", 7)
	return f, got, err
}

func TestQueryPRCommentsReturnsWhatTheHookPrints(t *testing.T) {
	t.Parallel()
	f := newForgeFixture(t)
	cfg := hookConfig(t)
	cfg.Status = f.recordingHook(t, `{"schema":"mill/pr-comments@1","comments":[
  {"id":"c1","author":"ann","created_at":"2026-01-02T03:04:05Z","url":"https://forge.example.test/pr/7#c1","body":"Looks odd","confirmed":false},
  {"id":"c2","author":"bob","created_at":"2026-01-02T04:00:00Z","url":"https://forge.example.test/pr/7#c2","path":"a.go","line":12,"body":"Rename this","confirmed":true}
]}`)
	got, err := QueryPRComments(context.Background(), f.runner(cfg, 0), "review/g1/a", 7)
	if err != nil {
		t.Fatal(err)
	}
	want := []PRComment{
		{ID: "c1", Author: "ann", CreatedAt: "2026-01-02T03:04:05Z", URL: "https://forge.example.test/pr/7#c1", Body: "Looks odd"},
		{ID: "c2", Author: "bob", CreatedAt: "2026-01-02T04:00:00Z", URL: "https://forge.example.test/pr/7#c2", Path: "a.go", Line: 12, Body: "Rename this", Confirmed: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("comments = %+v\nwant     %+v", got, want)
	}
	if ev := strings.TrimSpace(read(t, f.path("event"))); ev != EventPRComments {
		t.Errorf("MILL_HOOK_EVENT = %q, want %s", ev, EventPRComments)
	}
	wantQ := ForgeQuery{Schema: "mill/forge-query@1", Event: "pr-comments", Remote: "origin", RemoteURL: forgeRemoteURL, BaseBranch: cfg.BaseBranch, Branch: "review/g1/a", PR: 7}
	if q := readQuery(t, f); q != wantQ {
		t.Errorf("stdin = %+v, want %+v", q, wantQ)
	}
	if evs := hookEvents(t, f.st); len(evs) != 0 {
		t.Errorf("got %d %s events for a forge query, want 0", len(evs), RunEvent)
	}
}

func TestQueryPRCommentsEmptyListIsNotNil(t *testing.T) {
	t.Parallel()
	_, got, err := prcQuery(t, `echo '{"schema":"mill/pr-comments@1","comments":[]}'`)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("comments = %#v, err = %v; want an empty list", got, err)
	}
}

func TestQueryPRCommentsRejectsInvalidAnswers(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ out, want string }{
		"missing comments": {`{"schema":"mill/pr-comments@1"}`, "comments is missing"},
		"wrong schema":     {`{"schema":"mill/pr-list@1","comments":[]}`, "schema is"},
		"empty id":         {`{"schema":"mill/pr-comments@1","comments":[{"id":"","body":"x"}]}`, "no id"},
		"empty body":       {`{"schema":"mill/pr-comments@1","comments":[{"id":"c1","body":""}]}`, "no body"},
		"duplicate id":     {`{"schema":"mill/pr-comments@1","comments":[{"id":"c1","body":"x"},{"id":"c1","body":"y"}]}`, "appears twice"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, got, err := prcQuery(t, "echo '"+tc.out+"'")
			if err == nil {
				t.Fatalf("comments = %+v, err = nil; want an error", got)
			}
			for _, w := range []string{"status hook (pr-comments)", "mill/pr-comments@1", tc.want, "fix the hook"} {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("err = %q, want it to contain %q", err, w)
				}
			}
			if errors.Is(err, ErrPRCommentsUnsupported) {
				t.Errorf("err = %v matches ErrPRCommentsUnsupported, want a plain answer error", err)
			}
		})
	}
}

func TestQueryPRCommentsUnsupportedHooks(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		body        string
		unsupported bool
	}{
		"exit 64":          {"echo 'unknown event' >&2; exit 64", true},
		"exit 0 no object": {"echo 'all fine'", true},
		"exit 1":           {"echo 'forge is down' >&2; exit 1", false},
		"exit 3":           {"exit 3", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, got, err := prcQuery(t, tc.body)
			if err == nil {
				t.Fatalf("comments = %+v, err = nil; want an error", got)
			}
			if is := errors.Is(err, ErrPRCommentsUnsupported); is != tc.unsupported {
				t.Errorf("errors.Is(err, ErrPRCommentsUnsupported) = %v, want %v; err = %v", is, tc.unsupported, err)
			}
			if !tc.unsupported && !strings.Contains(err.Error(), "failed (exit") {
				t.Errorf("err = %q, want the usual failure text", err)
			}
		})
	}
}
