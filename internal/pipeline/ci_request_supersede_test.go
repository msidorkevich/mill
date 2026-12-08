package pipeline

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// crsEvent appends an event of the given kind to the task.
func crsEvent(t *testing.T, e *env, taskID, kind string) {
	t.Helper()
	if _, err := e.p.Store.AppendEvent(context.Background(), kind, "", taskID, map[string]any{}); err != nil {
		t.Fatal(err)
	}
}

// crsRequests returns ScopeRequests of the task.
func crsRequests(t *testing.T, e *env, taskID string) []prompt.Finding {
	t.Helper()
	got, err := ScopeRequests(context.Background(), e.p.Store, taskID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestScopeRequestsDropsCIRequestAfterRestackRebaseOrPublish(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"task-restacked", "task-rebased", "task-published"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			e := setup(t, "true", nil, nil)
			ctx := context.Background()
			e.task(t, "moved")
			old := prompt.Finding{Source: "ci", Issue: "old lint failure", Commit: "aaaa"}
			op := prompt.Finding{Source: "operator", Issue: "rename the flag"}
			mc := prompt.Finding{Source: "merge-check", File: "a.go", Issue: "conflicts with main"}
			if err := e.p.recordFindings(ctx, "moved", 1, []prompt.Finding{old, op, mc}); err != nil {
				t.Fatal(err)
			}
			crsEvent(t, e, "moved", kind)
			if got, want := crsRequests(t, e, "moved"), []prompt.Finding{op, mc}; !reflect.DeepEqual(got, want) {
				t.Fatalf("ScopeRequests after %s = %+v, want %+v", kind, got, want)
			}
			fresh := prompt.Finding{Source: "ci", Issue: "new unit failure", Commit: "bbbb"}
			if err := e.p.recordFindings(ctx, "moved", 2, []prompt.Finding{fresh}); err != nil {
				t.Fatal(err)
			}
			if got, want := crsRequests(t, e, "moved"), []prompt.Finding{op, mc, fresh}; !reflect.DeepEqual(got, want) {
				t.Fatalf("ScopeRequests with a ci request after the last %s = %+v, want %+v", kind, got, want)
			}
		})
	}
}

func TestScopeRequestsKeepsCIRequestOfAnotherTaskRestack(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", nil, nil)
	ctx := context.Background()
	e.task(t, "kept")
	e.task(t, "other")
	ci := prompt.Finding{Source: "ci", Issue: "lint fails", Commit: "aaaa"}
	if err := e.p.recordFindings(ctx, "kept", 1, []prompt.Finding{ci}); err != nil {
		t.Fatal(err)
	}
	crsEvent(t, e, "other", "task-restacked")
	if got, want := crsRequests(t, e, "kept"), []prompt.Finding{ci}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ScopeRequests = %+v, want %+v", got, want)
	}
}

func TestCIRequestRecordedByRecordCIFailureNamesTestedCommit(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"}), impl(map[string]string{"hello.txt": "hello again\n"})},
		runner.RoleVerifier:    {verdict("pass"), verdict("pass")},
	}, nil)
	e.task(t, "named")
	if out := e.run(t, "named"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	ctx := context.Background()
	sha := "0123456789abcdef0123456789abcdef01234567"
	if err := e.p.RecordCIFailure(ctx, "named", sha, []CICheck{{Name: "unit", State: "failure"}, {Name: "e2e", State: "failure"}}); err != nil {
		t.Fatal(err)
	}
	got := crsRequests(t, e, "named")
	if len(got) != 2 {
		t.Fatalf("ScopeRequests = %+v, want the two ci findings", got)
	}
	for _, f := range got {
		if f.Source != "ci" || f.Commit != sha {
			t.Fatalf("ci finding = %+v, want commit %s", f, sha)
		}
	}
	if out := e.run(t, "named"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	vp := prompts(e.fake, runner.RoleVerifier)
	if len(vp) != 2 {
		t.Fatalf("verifier prompts = %d, want 2", len(vp))
	}
	for _, want := range []string{"CI check `unit` failed", "CI tested commit 0123456789ab", "a later restack may already have resolved it"} {
		if !strings.Contains(vp[1], want) {
			t.Fatalf("verifier prompt lacks %q:\n%s", want, vp[1])
		}
	}
}
