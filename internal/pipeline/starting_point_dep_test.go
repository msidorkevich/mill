package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// breakParent commits a file named broken on the verified branch of task id, so that a child
// starting from that branch fails `test ! -f broken` on its starting point.
func (e *env) breakParent(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	br, err := e.p.Store.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(br.Worktree, "broken"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err := gitx.CommitAll(ctx, br.Worktree, "break the parent")
	if err != nil {
		t.Fatal(err)
	}
	br.HeadSHA = head
	if err := e.p.Store.SetBranchHead(ctx, br); err != nil {
		t.Fatal(err)
	}
}

func TestStartingPointFailureNamesUnlandedParent(t *testing.T) {
	t.Parallel()
	e := setup(t, "test ! -f broken", runner.Script{
		runner.RoleImplementer: {goalImpl("a.txt", "a\n"), goalImpl("b.txt", "b\n")},
		runner.RoleVerifier:    {verdict("pass")},
	}, checkBase)
	e.goal(t, nil, []string{"a"})
	if out := e.run(t, "g1/a"); out.Status != store.TaskVerified {
		t.Fatalf("a: %+v\n%s", out, e.out)
	}
	e.breakParent(t, "g1/a")
	out := e.run(t, "g1/b")
	if out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if !strings.Contains(out.Reason, "they come from unlanded dependency g1/a, so mill retries this task when g1/a lands") ||
		strings.Contains(out.Reason, "fix it on") {
		t.Fatalf("reason = %q", out.Reason)
	}
	if c := blockedClear(t, e, "g1/b"); *c != (store.BlockClear{Kind: store.ClearTaskLands, Ref: "g1/a", Free: true}) {
		t.Fatalf("clear = %+v", *c)
	}
}

func TestStartingPointFailureWithoutUnlandedDependencyNamesBase(t *testing.T) {
	t.Parallel()
	e := setup(t, "test ! -f broken", runner.Script{
		runner.RoleImplementer: {goalImpl("b.txt", "b\n")},
		runner.RoleVerifier:    {verdict("pass")},
	}, checkBase)
	e.breakBase(t)
	e.goal(t, nil, []string{"a"})
	out := e.run(t, "g1/a")
	if out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if !strings.Contains(out.Reason, "fix it on main, then mill run g1 --retry-blocked") ||
		strings.Contains(out.Reason, "unlanded dependency") {
		t.Fatalf("reason = %q", out.Reason)
	}
	if c := blockedClear(t, e, "g1/a"); c.Kind != store.ClearOperator {
		t.Fatalf("clear = %+v", *c)
	}
}
