package pipeline_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// scopeRecFiles returns the extra scope files of the task short.
func scopeRecFiles(t *testing.T, e *mergeCheckEnv, short string) []string {
	t.Helper()
	files, err := e.s.TaskScopeFiles(context.Background(), e.id(short))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestMergeCheckRecordsScopeConflictFiles(t *testing.T) {
	t.Parallel()
	e := mergeCheckSetup(t, "true", runner.FakeScript{Tasks: map[string]runner.Script{
		"a": mcTask(map[string]string{"pkg/x.go": "package pkg\n\nconst X = 1\n"}),
		"b": mcTask(map[string]string{"pkg/x.go": "package pkg\n\nconst X = 2\n"}),
	}})
	e.run(t, "a")
	if out := e.run(t, "b"); out.Status != pipeline.OutcomeReopened {
		t.Fatalf("b outcome = %+v, want %s\n%s", out, pipeline.OutcomeReopened, e.out)
	}
	if got := scopeRecFiles(t, e, "b"); !reflect.DeepEqual(got, []string{"pkg/x.go"}) {
		t.Errorf("b scope files = %v, want [pkg/x.go]", got)
	}
	if got := e.status(t, "b").Status; got != store.TaskPending {
		t.Errorf("b = %s, want pending", got)
	}
}

func TestMergeCheckRecordsScopePassingAddsNothing(t *testing.T) {
	t.Parallel()
	e := mergeCheckSetup(t, "true", runner.FakeScript{Tasks: map[string]runner.Script{
		"a": mcTask(map[string]string{"pkg/a.go": hookRunFile}),
		"b": mcTask(map[string]string{"pkg/b.go": hookRunFile}),
	}})
	e.run(t, "a")
	if out := e.run(t, "b"); out.Status != store.TaskVerified {
		t.Fatalf("b outcome = %+v, want verified\n%s", out, e.out)
	}
	if !strings.Contains(e.out.String(), e.id("b")+" a1 merge check ok") {
		t.Fatalf("the merge check did not pass on b:\n%s", e.out)
	}
	if got := scopeRecFiles(t, e, "b"); len(got) != 0 {
		t.Errorf("b scope files = %v, want none", got)
	}
}

func TestMergeCheckRecordsScopeFailureIsReturned(t *testing.T) {
	t.Parallel()
	e := mergeCheckSetup(t, "true", runner.FakeScript{Tasks: map[string]runner.Script{
		"a": mcTask(map[string]string{"pkg/x.go": "package pkg\n\nconst X = 1\n"}),
		"b": mcTask(map[string]string{"pkg/x.go": "package pkg\n\nconst X = 2\n"}),
	}})
	e.run(t, "a")
	// Every insert into the scope table fails, so the conflicting file cannot be recorded.
	if _, err := e.s.DB().Exec(`CREATE TRIGGER scope_rec_fail BEFORE INSERT ON task_scope_files
		BEGIN SELECT RAISE(ABORT, 'scope table unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	_, err := e.p.Run(context.Background(), e.id("b"))
	if err == nil || !strings.Contains(err.Error(), "conflicting files pkg/x.go") {
		t.Fatalf("Run b error = %v, want the scope recording failure\n%s", err, e.out)
	}
	if got := e.status(t, "b").Status; got == store.TaskPending {
		t.Errorf("b = %s after the failed scope recording, want it not reopened", got)
	}
}
