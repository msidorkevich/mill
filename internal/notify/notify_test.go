package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

var fixed = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

// fixture is a temporary git repository with a store holding one approved goal.
type fixture struct {
	t      *testing.T
	ctx    context.Context
	dir    string
	root   string
	dbPath string
	s      *store.Store
	goalID string
	tasks  []string
	log    string
	stderr *syncBuffer
}

func newFixture(t *testing.T, taskIDs ...string) *fixture {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	root := filepath.Join(dir, "repo")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	f := &fixture{t: t, ctx: ctx, dir: dir, root: root, dbPath: filepath.Join(dir, "mill.db"),
		log: filepath.Join(dir, "hook.log"), stderr: &syncBuffer{}}
	f.s = f.open()
	g, err := f.s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	var specs []taskspec.Spec
	for _, id := range taskIDs {
		specs = append(specs, taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: id,
			Acceptance: []string{id}, Checks: []string{}, Owns: []string{id + ".txt"}, DependsOn: []string{}, Size: "S"})
	}
	if err := f.s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: specs}); err != nil {
		t.Fatal(err)
	}
	ts, err := f.s.GoalTasks(ctx, g.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.goalID = g.ID
	for _, tk := range ts {
		f.tasks = append(f.tasks, tk.ID)
	}
	return f
}

// open opens another Store handle on the fixture's database, scoped to its repository. Every
// claim counts as live, as the claims of a running process do.
func (f *fixture) open() *store.Store {
	f.t.Helper()
	s, err := store.Open(f.ctx, f.dbPath, store.Options{
		Now:        func() time.Time { return fixed },
		Repo:       store.Repo{Root: f.root},
		ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil },
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { s.Close() })
	return s
}

// hookScript writes a hook that appends "<event> <stdin JSON>" to the log, then runs tail.
func (f *fixture) hookScript(tail string) string {
	f.t.Helper()
	path := filepath.Join(f.dir, "hook.sh")
	body := fmt.Sprintf("#!/bin/sh\n{ printf '%%s ' \"$MILL_HOOK_EVENT\"; cat; echo; } >> '%s'\n%s\n", f.log, tail)
	testenv.WriteExecutable(f.t, path, []byte(body))
	return path
}

func (f *fixture) config(onEvent string) config.Config {
	f.t.Helper()
	cfg := config.Default()
	cfg.HookTimeout = config.Duration{Duration: testenv.HangLimit(f.t)}
	cfg.OnEvent = onEvent
	return cfg
}

func (f *fixture) deliver(s *store.Store, cfg config.Config, opts Options) {
	f.t.Helper()
	if opts.Stderr == nil {
		opts.Stderr = f.stderr
	}
	if err := Deliver(f.ctx, s, cfg, f.root, opts); err != nil {
		f.t.Fatalf("Deliver: %v", err)
	}
}

func (f *fixture) setStatus(id, status, reason string) {
	f.t.Helper()
	if err := f.s.SetTaskStatus(f.ctx, id, status, "", reason); err != nil {
		f.t.Fatalf("set %s %s: %v", id, status, err)
	}
}

// delivery is one hook run as the hook logged it.
type delivery struct {
	event string
	doc   hook.Document
}

func (f *fixture) deliveries() []delivery {
	f.t.Helper()
	b, err := os.ReadFile(f.log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	var out []delivery
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		ev, js, ok := strings.Cut(line, " ")
		if !ok {
			f.t.Fatalf("hook log line %q has no document", line)
		}
		var d hook.Document
		if err := json.Unmarshal([]byte(js), &d); err != nil {
			f.t.Fatalf("hook log line %q: %v", line, err)
		}
		out = append(out, delivery{ev, d})
	}
	return out
}

// statusDeliveries renders the task-status deliveries as "event task status reason".
func statusDeliveries(ds []delivery) []string {
	var out []string
	for _, d := range ds {
		if d.event != hook.EventNeedsYou {
			out = append(out, fmt.Sprintf("%s %s %s %s", d.event, d.doc.TaskID, d.doc.Status, d.doc.Reason))
		}
	}
	return out
}

// needsKeys lists the item keys of the needs_you deliveries.
func needsKeys(ds []delivery) []string {
	var out []string
	for _, d := range ds {
		if d.event == hook.EventNeedsYou {
			out = append(out, d.doc.Item.Key)
		}
	}
	return out
}

func count(keys []string, key string) int {
	n := 0
	for _, k := range keys {
		if k == key {
			n++
		}
	}
	return n
}

// wantStatus lists the task-status events of interest in the store, in seq order, as
// statusDeliveries renders them.
func (f *fixture) wantStatus() []string {
	f.t.Helper()
	evs, err := f.s.Events(f.ctx, 0, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if e.Kind != "task-status" {
			continue
		}
		var d store.TaskStatusData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			f.t.Fatal(err)
		}
		switch d.Status {
		case store.TaskBlocked, store.TaskFailed, store.TaskVerified, store.TaskLanded:
			out = append(out, fmt.Sprintf("%s %s %s %s", d.Status, e.TaskID, d.Status, d.Reason))
		}
	}
	return out
}

func (f *fixture) hookRuns() []store.HookRunData {
	f.t.Helper()
	evs, err := f.s.Events(f.ctx, 0, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []store.HookRunData
	for _, e := range evs {
		if e.Kind != hook.RunEvent {
			continue
		}
		var d store.HookRunData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// decideKey returns the key of the Needs-you decide item of task id, failing when there is
// none.
func (f *fixture) decideKey(id string) string {
	f.t.Helper()
	items, err := needs.Compute(f.ctx, f.s, needs.Options{})
	if err != nil {
		f.t.Fatal(err)
	}
	for _, it := range items {
		if it.Kind == needs.KindDecide && it.TaskID == id {
			return Key(it)
		}
	}
	f.t.Fatalf("no decide item for %s in %+v", id, items)
	return ""
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestDeliverStatusEventOnceAcrossProcesses(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "a", "b", "c")
	cfg := f.config(f.hookScript(""))
	handles := []*store.Store{f.s, f.open()}
	// The first delivery starts the cursor at the current history.
	f.deliver(handles[0], cfg, Options{Claimer: store.NewClaimerFor("run", []string{"mill", "run"})})

	var produced atomic.Bool
	var wg sync.WaitGroup
	errs := make(chan error, len(handles))
	hang := testenv.HangContext(t)
	for _, s := range handles {
		wg.Add(1)
		go func() {
			defer wg.Done()
			opts := Options{Stderr: f.stderr, Claimer: store.NewClaimerFor("run", []string{"mill", "run"})}
			for {
				// Read before delivering: a pass after the last event was stored delivers it.
				done := produced.Load()
				if err := Deliver(f.ctx, s, cfg, f.root, opts); err != nil {
					errs <- err
					return
				}
				if done {
					return
				}
				if err := hang.Err(); err != nil {
					errs <- fmt.Errorf("wait for the last status event to be stored: %w", err)
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}
	for _, id := range f.tasks {
		f.setStatus(id, store.TaskBlocked, "gate failed for "+id)
		f.setStatus(id, store.TaskFailed, "run failed for "+id)
		f.setStatus(id, store.TaskRunning, "")
		f.setStatus(id, store.TaskVerified, "")
		f.setStatus(id, store.TaskLanded, "")
		time.Sleep(time.Millisecond)
	}
	produced.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Deliver: %v", err)
	}
	// The racers' last passes may have lost the claim to each other; one more pass drains.
	f.deliver(handles[1], cfg, Options{Claimer: store.NewClaimerFor("run", []string{"mill", "run"})})

	got, want := statusDeliveries(f.deliveries()), f.wantStatus()
	if len(want) != 4*len(f.tasks) {
		t.Fatalf("store holds %d status events of interest, want %d: %q", len(want), 4*len(f.tasks), want)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("delivered status events:\n%s\nwant, once each in seq order:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	keys := needsKeys(f.deliveries())
	for _, k := range keys {
		if count(keys, k) != 1 {
			t.Errorf("needs_you item %q delivered %d times, want once: no item cleared in between", k, count(keys, k))
		}
	}
}

func TestDeliverNeedsYouOnceAndAgainAfterItReturns(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "a")
	cfg := f.config(f.hookScript(""))
	id := f.tasks[0]
	f.deliver(f.s, cfg, Options{})

	f.setStatus(id, store.TaskBlocked, "gate failed")
	key := f.decideKey(id)
	f.deliver(f.s, cfg, Options{})
	if n := count(needsKeys(f.deliveries()), key); n != 1 {
		t.Fatalf("after the item appeared: %q delivered %d times, want 1; deliveries %+v", key, n, f.deliveries())
	}
	var item *hook.Item
	for _, d := range f.deliveries() {
		if d.event == hook.EventNeedsYou && d.doc.Item.Key == key {
			item = d.doc.Item
			if d.doc.TaskID != id || d.doc.GoalID != f.goalID || d.doc.Status != store.TaskBlocked {
				t.Errorf("needs_you document = %+v, want task %s of %s, blocked", d.doc, id, f.goalID)
			}
		}
	}
	if item.Kind != needs.KindDecide || item.Command == "" || !strings.Contains(item.Text, id) {
		t.Errorf("needs_you item = %+v, want a decide item naming %s with a command", item, id)
	}

	f.deliver(f.s, cfg, Options{})
	if n := count(needsKeys(f.deliveries()), key); n != 1 {
		t.Fatalf("on the next pass: %q delivered %d times, want still 1", key, n)
	}

	f.setStatus(id, store.TaskPending, "")
	f.deliver(f.s, cfg, Options{})
	if n := count(needsKeys(f.deliveries()), key); n != 1 {
		t.Fatalf("after the item cleared: %q delivered %d times, want still 1", key, n)
	}

	f.setStatus(id, store.TaskBlocked, "gate failed")
	f.deliver(f.s, cfg, Options{})
	if n := count(needsKeys(f.deliveries()), key); n != 2 {
		t.Fatalf("after the item returned: %q delivered %d times, want 2", key, n)
	}
}

func TestDeliverFailingHookRecordsRunAndKeepsDelivering(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "a", "b")
	cfg := f.config(f.hookScript("echo 'webhook refused' >&2; exit 1"))
	a, b := f.tasks[0], f.tasks[1]
	f.deliver(f.s, cfg, Options{})

	f.setStatus(a, store.TaskBlocked, "gate failed")
	f.setStatus(b, store.TaskRunning, "")
	f.setStatus(b, store.TaskFailed, "agent crashed")
	f.deliver(f.s, cfg, Options{})

	got := statusDeliveries(f.deliveries())
	want := []string{"blocked " + a + " blocked gate failed", "failed " + b + " failed agent crashed"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("delivered %q, want %q: a failing hook must not stop later events", got, want)
	}
	runs := f.hookRuns()
	if len(runs) == 0 {
		t.Fatal("no hook-run event recorded")
	}
	for _, r := range runs {
		if r.ExitCode != 1 {
			t.Errorf("hook-run %+v, want exit code 1", r)
		}
	}
	if !strings.Contains(f.stderr.String(), "webhook refused") {
		t.Errorf("stderr = %q, want the hook failure reported", f.stderr.String())
	}
	for id, st := range map[string]string{a: store.TaskBlocked, b: store.TaskFailed} {
		tk, err := f.s.GetTask(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status != st {
			t.Errorf("task %s is %s after a failing hook, want %s", id, tk.Status, st)
		}
	}

	f.setStatus(a, store.TaskRunning, "")
	f.setStatus(a, store.TaskVerified, "")
	f.deliver(f.s, cfg, Options{})
	got = statusDeliveries(f.deliveries())
	if len(got) != 3 || got[2] != "verified "+a+" verified " {
		t.Errorf("delivered %q, want the later verified event of %s delivered after failures", got, a)
	}
}

func TestDeliverOnEventSetLaterReplaysNoHistory(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "a", "b", "c")
	a, b := f.tasks[0], f.tasks[1]
	var computed atomic.Int64
	// Task c stays pending, so needs.Compute asks RunGoals about the goal.
	opts := Options{Needs: needs.Options{RunGoals: func(string) bool { computed.Add(1); return false }}}
	hookPath := f.hookScript("")

	f.setStatus(a, store.TaskBlocked, "gate failed")
	f.deliver(f.s, f.config(""), opts)
	f.setStatus(b, store.TaskRunning, "")
	f.setStatus(b, store.TaskFailed, "agent crashed")
	f.deliver(f.s, f.config(""), opts)
	if ds := f.deliveries(); len(ds) != 0 {
		t.Fatalf("on_event unset: the hook ran %d times", len(ds))
	}
	if n := computed.Load(); n != 0 {
		t.Fatalf("on_event unset: needs.Compute ran (%d goal checks)", n)
	}

	cfg := f.config(hookPath)
	f.deliver(f.s, cfg, opts)
	f.deliver(f.s, cfg, opts)
	if ds := f.deliveries(); len(ds) != 0 {
		t.Fatalf("on_event just set: delivered %+v, want no old events and no existing Needs-you items", ds)
	}
	if computed.Load() == 0 {
		t.Fatal("on_event set: needs.Compute never ran, so the unset check above proves nothing")
	}

	f.setStatus(a, store.TaskLanded, "")
	f.deliver(f.s, cfg, opts)
	got := statusDeliveries(f.deliveries())
	if want := []string{"landed " + a + " landed "}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("delivered %q, want only the later event %q", got, want)
	}
	for _, k := range needsKeys(f.deliveries()) {
		if strings.Contains(k, b) {
			t.Errorf("needs_you %q delivered: the item existed before on_event was set", k)
		}
	}

	// Unsetting and setting on_event again starts over: the history since is not replayed.
	f.deliver(f.s, f.config(""), opts)
	f.setStatus(b, store.TaskBlocked, "on hold again")
	before := len(f.deliveries())
	f.deliver(f.s, cfg, opts)
	if n := len(f.deliveries()); n != before {
		t.Errorf("on_event set again: %d new deliveries, want none", n-before)
	}
}
