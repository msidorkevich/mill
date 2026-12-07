package pipeline

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func TestBaseFailingMessageNamesGoalRetryForGoalTask(t *testing.T) {
	t.Parallel()
	e := setup(t, "test ! -f broken", runner.Script{
		runner.RoleImplementer: {goalImpl("a.txt", "a\n")},
		runner.RoleVerifier:    {verdict("pass")},
	}, checkBase)
	e.breakBase(t)
	e.goal(t, nil)
	out := e.run(t, "g1/a")
	if out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if !strings.Contains(out.Reason, "fail on the task's starting point") ||
		!strings.Contains(out.Reason, "fix it on main, then mill run g1 --retry-blocked") ||
		strings.Contains(out.Reason, "mill task rebase") {
		t.Fatalf("reason = %q", out.Reason)
	}
}

func TestBaseFailingMessageForTaskWithoutGoalNamesFileRetry(t *testing.T) {
	t.Parallel()
	e := setup(t, "test ! -f broken", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, checkBase)
	e.breakBase(t)
	e.task(t, "based")
	out := e.run(t, "based")
	if out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if !strings.Contains(out.Reason, "fix it on main, then mill task run --file <file> --retry") ||
		strings.Contains(out.Reason, "mill task rebase") {
		t.Fatalf("reason = %q", out.Reason)
	}
}
