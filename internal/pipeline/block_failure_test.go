package pipeline_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
)

func bfStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func bfGate(t *testing.T, s *store.Store, passed bool, mark func(*store.TaskGateData)) {
	t.Helper()
	res := gate.Result{Passed: passed, Commands: []gate.CmdResult{{Cmd: "make check", Exit: 0}}}
	if !passed {
		res.Commands = []gate.CmdResult{{Cmd: "make check", Exit: 2, Tail: "FAIL: TestX",
			Tests: &gate.TestReport{Failed: []gate.TestCase{{Name: "TestX"}}}}}
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	d := store.TaskGateData{Attempt: 1, Head: "0123456789abcdef", Result: raw}
	mark(&d)
	if _, err := s.AppendEvent(context.Background(), "task-gate", "", "t1", d); err != nil {
		t.Fatal(err)
	}
}

func bfFindings(t *testing.T, s *store.Store) {
	t.Helper()
	raw, _ := json.Marshal([]prompt.Finding{{Source: "gate", Issue: "x"}})
	if _, err := s.AppendEvent(context.Background(), "attempt-findings", "", "t1",
		store.AttemptFindingsData{Attempt: 1, Findings: raw}); err != nil {
		t.Fatal(err)
	}
}

func TestBlockFailureReturnsFailingSyncGate(t *testing.T) {
	s := bfStore(t)
	bfFindings(t, s)
	bfGate(t, s, false, func(d *store.TaskGateData) { d.Sync = true })
	bf, ok, err := pipeline.LastBlockFailure(context.Background(), s, "t1")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if bf.Phase != "sync" || bf.Head != "0123456789abcdef" {
		t.Fatalf("got %+v", bf)
	}
	issue := bf.Findings[0].Issue
	for _, want := range []string{"the sync gate at ", " blocked this task: ", "`make check`", "FAIL: TestX", "TestX"} {
		if !strings.Contains(issue, want) {
			t.Errorf("issue lacks %q: %s", want, issue)
		}
	}
}

func TestBlockFailureNoneAfterNewerAttemptFindings(t *testing.T) {
	s := bfStore(t)
	bfGate(t, s, false, func(d *store.TaskGateData) { d.Rebase = true })
	bfFindings(t, s)
	if _, ok, err := pipeline.LastBlockFailure(context.Background(), s, "t1"); err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestBlockFailureNoneAfterLaterPassingKeeperGate(t *testing.T) {
	s := bfStore(t)
	bfGate(t, s, false, func(d *store.TaskGateData) { d.Publish = true })
	bfGate(t, s, true, func(d *store.TaskGateData) { d.Keeper = true })
	if _, ok, err := pipeline.LastBlockFailure(context.Background(), s, "t1"); err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestBlockFailureSkipsPipelineGateEvents(t *testing.T) {
	s := bfStore(t)
	bfGate(t, s, false, func(d *store.TaskGateData) {})
	if _, ok, err := pipeline.LastBlockFailure(context.Background(), s, "t1"); err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestBlockFailureNoEvents(t *testing.T) {
	if _, ok, err := pipeline.LastBlockFailure(context.Background(), bfStore(t), "t1"); err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestBlockFailureUnreadableResultNamesTask(t *testing.T) {
	s := bfStore(t)
	d := store.TaskGateData{Head: "abc", Result: json.RawMessage(`"junk"`), Sync: true}
	if _, err := s.AppendEvent(context.Background(), "task-gate", "", "t1", d); err != nil {
		t.Fatal(err)
	}
	_, ok, err := pipeline.LastBlockFailure(context.Background(), s, "t1")
	if err == nil || ok || !strings.Contains(err.Error(), "t1") {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}
