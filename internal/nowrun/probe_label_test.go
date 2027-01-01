package nowrun

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/store"
)

// queueGate queues a repository gate command (no task) with input in, under key, and returns its id.
func queueGate(t *testing.T, s *store.Store, key string, in []byte) int64 {
	t.Helper()
	id, _, err := s.QueueCommand(context.Background(), store.QueueSpec{Kind: store.CommandGate, Key: key, Input: in}, t0)
	if err != nil {
		t.Fatalf("queue gate %s: %v", key, err)
	}
	return id
}

// marshalInput is the input a gate command stores.
func marshalInput(t *testing.T, in gatecmd.Input) []byte {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal the gate input: %v", err)
	}
	return b
}

func TestProbeLabelShowsQueuedProbeWithItsBranches(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "a", "b")
	queueGate(t, s, "probe", marshalInput(t, gatecmd.Input{Label: gatecmd.CombinedLabel, Branches: []string{"g1/a", "g2/b"}}))

	want := []string{"combined check g1/a, g2/b  queued 3m04s"}
	if got := lines(rows(t, s, Options{QueuedWaits: noWaits})); !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}

func TestProbeLabelShowsRunningProbeAndItsStepWithTheirBranches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	queueGate(t, s, "probe", marshalInput(t, gatecmd.Input{Label: gatecmd.CombinedLabel, Branches: []string{"g1/a", "g2/b"}}))
	c := grrRunning(t, s, t0)
	if err := s.SetCommandStep(ctx, c.ID, "h", "triage rerun", t0); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"combined check g1/a, g2/b  running 3m04s  holder h",
		"triage rerun g1/a, g2/b  running 3m04s  holder h",
	}
	if got := lines(rows(t, s, Options{QueuedWaits: noWaits})); !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}

func TestProbeLabelShowsProbeWithoutBranchesAsRepo(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	queueGate(t, s, "base", marshalInput(t, gatecmd.Input{Label: gatecmd.CombinedLabel}))
	grrRunning(t, s, t0)

	want := []string{"combined check repo  running 3m04s  holder h"}
	if got := lines(rows(t, s, Options{QueuedWaits: noWaits})); !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}

func TestProbeLabelKeepsRepositoryGateWithoutCombinedLabel(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "a")
	queueGate(t, s, "repo", marshalInput(t, gatecmd.Input{Label: "the repository", Branches: []string{"g1/a"}}))
	queueGate(t, s, "unlabelled", []byte(`[]`))

	want := []string{
		"gate repo  queued 3m04s",
		"gate repo  queued 3m04s",
	}
	if got := lines(rows(t, s, Options{QueuedWaits: noWaits})); !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}

func TestProbeLabelKeepsTaskGateShowingItsTask(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "a")
	if _, _, err := s.QueueCommand(context.Background(), store.QueueSpec{Kind: store.CommandGate, TaskID: "a",
		Key: "task", Input: marshalInput(t, gatecmd.Input{TaskID: "a", Label: gatecmd.CombinedLabel, Branches: []string{"g1/a"}})}, t0); err != nil {
		t.Fatalf("queue task gate: %v", err)
	}

	want := []string{"gate a  queued 3m04s"}
	if got := lines(rows(t, s, Options{QueuedWaits: noWaits})); !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
}

func TestProbeLabelCountsAndOrdersRunningProbeBesideATaskGate(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "a")
	grpQueue(t, s, "a", 0, t0)
	grrRunning(t, s, t0.Add(time.Minute))
	queueGate(t, s, "probe", marshalInput(t, gatecmd.Input{Label: gatecmd.CombinedLabel, Branches: []string{"g1/a", "g2/b"}}))
	grrRunning(t, s, t0) // queued after the gate, but running longer

	grpWant(t, grouped(t, s, Options{QueuedWaits: noWaits}),
		"Running (2)",
		"combined check g1/a, g2/b  running 3m04s  holder h",
		"gate a  running 2m04s  holder h",
	)
}

func TestProbeLabelKeepsPriorityOfQueuedProbe(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "a")
	grpQueue(t, s, "a", 0, t0)
	in := marshalInput(t, gatecmd.Input{Label: gatecmd.CombinedLabel, Branches: []string{"g1/a", "g2/b"}})
	if _, _, err := s.QueueCommand(context.Background(),
		store.QueueSpec{Kind: store.CommandGate, Key: "probe", Input: in, Priority: 1}, t0.Add(time.Minute)); err != nil {
		t.Fatalf("queue the probe: %v", err)
	}
	grpFillGates(t, s)

	grpWant(t, grouped(t, s, grpOptions(s)),
		"Queued for a slot (2): gates 2 of 2 in use",
		"1. combined check g1/a, g2/b  queued 2m04s",
		"2. gate a  queued 3m04s",
	)
}
