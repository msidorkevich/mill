package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// tcpuRepo returns a repo with task "solo" holding one finished attempt per entry of cpus:
// the attempt's CPU time is recorded through the store, or left unknown when the entry is nil.
func tcpuRepo(t *testing.T, cpus ...*time.Duration) string {
	t.Helper()
	root := planRepo(t)
	ctx := context.Background()
	s, err := store.Open(ctx, project.PathsAt(root).DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateTask(ctx, mustSpec(t, taskModelsSpec)); err != nil {
		t.Fatal(err)
	}
	for i, cpu := range cpus {
		id, err := s.StartAttempt(ctx, "solo", i+1, "implementer")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAttempt(ctx, id, "ok", budget.Usage{}, false, "", ""); err != nil {
			t.Fatal(err)
		}
		if cpu != nil {
			if err := s.SetAttemptCPU(ctx, id, *cpu); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

func tcpuDur(d time.Duration) *time.Duration { return &d }

// tcpuLines returns the output lines that contain substr, whitespace collapsed.
func tcpuLines(out, substr string) []string {
	var got []string
	for _, l := range strings.Split(out, "\n") {
		if c := strings.Join(strings.Fields(l), " "); strings.Contains(" "+c+" ", substr) {
			got = append(got, c)
		}
	}
	return got
}

func TestTaskShowCPUPrintsEachAttemptAndDashWhenUnknown(t *testing.T) {
	t.Parallel()
	root := tcpuRepo(t, tcpuDur(72*time.Second), nil)
	r := run(t, root, nil, "task", "show", "solo")
	if r.code != ExitOK {
		t.Fatalf("task show: %+v", r)
	}
	lines := tcpuLines(r.stdout, " implementer ")
	if len(lines) != 2 {
		t.Fatalf("attempt lines = %q\n%s", lines, r.stdout)
	}
	if !strings.HasSuffix(lines[0], " 1m12s CPU") {
		t.Errorf("attempt 1 line = %q, want it to end in 1m12s CPU", lines[0])
	}
	if !strings.HasSuffix(lines[1], " -") {
		t.Errorf("attempt 2 line = %q, want it to end in -", lines[1])
	}
}

func TestTaskShowCPUTotalIsMarkedPartialWhenARunIsUnknown(t *testing.T) {
	t.Parallel()
	root := tcpuRepo(t, tcpuDur(72*time.Second), nil)
	r := run(t, root, nil, "task", "show", "solo")
	got := tcpuLines(r.stdout, "cpu 1m12s")
	if len(got) != 1 || !strings.Contains(got[0], "partial") {
		t.Errorf("total lines = %q, want one marked partial\n%s", got, r.stdout)
	}
}

func TestTaskShowCPUTotalIsUnmarkedWhenEveryRunIsKnown(t *testing.T) {
	t.Parallel()
	root := tcpuRepo(t, tcpuDur(60*time.Second), tcpuDur(30*time.Second))
	r := run(t, root, nil, "task", "show", "solo")
	got := tcpuLines(r.stdout, "cpu 1m30s")
	if len(got) != 1 || got[0] != "cpu 1m30s CPU" {
		t.Errorf("total lines = %q, want cpu 1m30s CPU\n%s", got, r.stdout)
	}
}

func TestTaskShowCPUTotalIsDashWhenNoRunIsKnown(t *testing.T) {
	t.Parallel()
	root := tcpuRepo(t, nil)
	r := run(t, root, nil, "task", "show", "solo")
	if got := tcpuLines(r.stdout, "cpu -"); len(got) != 1 || got[0] != "cpu -" {
		t.Errorf("total lines = %q, want cpu -\n%s", got, r.stdout)
	}
}

func TestTaskShowJSONHasCPUPerAttemptAndTaskTotal(t *testing.T) {
	t.Parallel()
	root := tcpuRepo(t, tcpuDur(72*time.Second), nil)
	r := run(t, root, nil, "task", "show", "solo", "--json")
	if r.code != ExitOK {
		t.Fatalf("task show --json: %+v", r)
	}
	var doc struct {
		Attempts   []map[string]json.RawMessage `json:"attempts"`
		CPUMS      *int64                       `json:"cpu_ms"`
		CPUPartial bool                         `json:"cpu_partial"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("parse: %v\n%s", err, r.stdout)
	}
	if len(doc.Attempts) != 2 {
		t.Fatalf("attempts = %s", r.stdout)
	}
	if got := string(doc.Attempts[0]["cpu_ms"]); got != "72000" {
		t.Errorf("attempt 1 cpu_ms = %s, want 72000", got)
	}
	if got := string(doc.Attempts[1]["cpu_ms"]); got != "null" {
		t.Errorf("attempt 2 cpu_ms = %s, want null", got)
	}
	if doc.CPUMS == nil || *doc.CPUMS != 72000 || !doc.CPUPartial {
		t.Errorf("task cpu_ms = %v, cpu_partial = %v, want 72000, true", doc.CPUMS, doc.CPUPartial)
	}
}

func TestTaskShowJSONTaskCPUIsNullWhenNoRunIsKnown(t *testing.T) {
	t.Parallel()
	root := tcpuRepo(t, nil)
	r := run(t, root, nil, "task", "show", "solo", "--json")
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("parse: %v\n%s", err, r.stdout)
	}
	if got := string(doc["cpu_ms"]); got != "null" {
		t.Errorf("task cpu_ms = %s, want null", got)
	}
}
