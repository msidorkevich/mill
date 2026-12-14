package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/store"
)

// flakyReport is a shell line writing a go test -json report in which TestA fails in
// example.com/a, then failing.
const flakyReport = `printf -- '` +
	`{"Action":"fail","Package":"example.com/a","Test":"TestA","Elapsed":0}\n` +
	`{"Action":"fail","Package":"example.com/a","Elapsed":0}\n` +
	`' > "$MILL_TEST_REPORT_DIR/go.json"; echo FAIL; exit 1`

// flakyFixture sets the gate command to a failing go-test report and a rerun rule whose fake
// go appends its arguments to a file and then runs rerunBody. It returns the options, the task,
// and the file holding the rerun arguments.
func flakyFixture(t *testing.T, rerunBody string) (Options, store.Task, store.Branch, string) {
	t.Helper()
	o, _, br := fixture(t)
	dir := t.TempDir()
	argv := filepath.Join(dir, "argv")
	script := filepath.Join(dir, "go.sh")
	if err := os.WriteFile(script, []byte("echo \"$*\" >> '"+argv+"'\n"+rerunBody+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	o.Cfg.CheckCmd = flakyReport
	o.Cfg.GateRerun = true
	o.Cfg.Rerun = &config.RerunRule{Cmd: "sh " + script + " test -run {tests} {args}"}
	o.Out = &bytes.Buffer{}
	tk, err := o.Store.GetTask(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	return o, tk, br, argv
}

func flakyEvents(t *testing.T, s *store.Store) []map[string]any {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, e := range evs {
		if e.Kind != "gate-flaky" {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func flakyArgv(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestGateAtHeadFlakyGateIsNeitherPassNorFailure(t *testing.T) {
	t.Parallel()
	o, tk, br, argv := flakyFixture(t, "exit 0")
	g, err := GateAtHead(context.Background(), o, tk, br, "sync")
	var fe *FlakyGateError
	if !errors.As(err, &fe) || g.Passed {
		t.Fatalf("gate = %+v, %v; want a flaky gate", g, err)
	}
	if fe.Phase != "sync" || fe.Head != br.HeadSHA || len(fe.Goals) != 1 || !strings.HasSuffix(fe.Reason, "merge it and mill retries this task when it lands") {
		t.Errorf("flaky gate = %+v", fe)
	}
	if got := flakyArgv(t, argv); len(got) != 1 || got[0] != "test -run ^(TestA)$ example.com/a" {
		t.Errorf("rerun ran with %q, want only TestA of example.com/a", got)
	}
	evs := flakyEvents(t, o.Store)
	if len(evs) != 1 || evs[0]["phase"] != "sync" {
		t.Fatalf("gate-flaky events = %v, want one with phase sync", evs)
	}
	if b, _ := json.Marshal(evs[0]["commands"]); !strings.Contains(string(b), "MILL_TEST_REPORT_DIR") {
		t.Errorf("gate-flaky commands = %s, want the gate command", b)
	}
	tests, _ := evs[0]["tests"].(map[string]any)
	if b, _ := json.Marshal(tests[flakyReport]); string(b) != `["TestA"]` {
		t.Errorf("gate-flaky tests = %v, want TestA", evs[0]["tests"])
	}
	runs, _ := evs[0]["runs"].([]any)
	if len(runs) != 1 {
		t.Fatalf("gate-flaky runs = %v, want one", evs[0]["runs"])
	}
	wantLog := filepath.Join(o.Paths.Runs, "t1", "sync", "gate-1.log")
	if r := runs[0].(map[string]any); r["command"] != flakyReport || r["log"] != wantLog || r["tail"] != "FAIL" {
		t.Errorf("gate-flaky run = %v, want the first run with log %s and tail FAIL", r, wantLog)
	}
	if out := o.Out.(*bytes.Buffer).String(); !strings.Contains(out, "t1 sync gate flaky (passed on a re-run): ") {
		t.Errorf("log = %q, want the flaky line", out)
	}
	// Not recorded as a reusable pass: a second gate runs again.
	if _, err := GateAtHead(context.Background(), o, tk, br, "sync"); !errors.As(err, &fe) {
		t.Fatalf("second gate: %v, want a flaky gate", err)
	}
	if got := flakyArgv(t, argv); len(got) != 2 {
		t.Errorf("rerun count after a second gate = %d, want 2 (the flaky pass is not reused)", len(got))
	}
}

func TestGateAtHeadFlakyTestFailingTwiceStaysRed(t *testing.T) {
	t.Parallel()
	o, tk, br, argv := flakyFixture(t, "echo '--- FAIL: TestA (0.00s)'; exit 1")
	g, err := GateAtHead(context.Background(), o, tk, br, "sync")
	if err != nil {
		t.Fatal(err)
	}
	if g.Passed {
		t.Fatalf("gate passed, want it red: %+v", g)
	}
	if got := flakyArgv(t, argv); len(got) != 1 {
		t.Errorf("rerun ran %d times, want once", len(got))
	}
	if evs := flakyEvents(t, o.Store); len(evs) != 0 {
		t.Errorf("gate-flaky recorded for a real failure: %v", evs)
	}
}

func TestGateAtHeadFlakyGateRerunOffRerunsNothing(t *testing.T) {
	t.Parallel()
	o, tk, br, argv := flakyFixture(t, "exit 0")
	o.Cfg.GateRerun = false
	g, err := GateAtHead(context.Background(), o, tk, br, "sync")
	if err != nil {
		t.Fatal(err)
	}
	if g.Passed {
		t.Fatalf("gate passed with gate_rerun = false, want it red: %+v", g)
	}
	if got := flakyArgv(t, argv); got != nil {
		t.Errorf("rerun ran with gate_rerun = false: %q", got)
	}
	if evs := flakyEvents(t, o.Store); len(evs) != 0 {
		t.Errorf("gate-flaky recorded with gate_rerun = false: %v", evs)
	}
}
