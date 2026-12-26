package cli

import (
	"context"
	"strings"
	"testing"
)

// restackWaitReason is why g1/b waits to restack in these tests.
const restackWaitReason = "waits for g1/a to move onto its new base"

// restackWaitRepo plans and approves goal g1, where b depends on a, and records that b waits to
// restack.
func restackWaitRepo(t *testing.T) string {
	t.Helper()
	root := planRepo(t)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, validPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	s := wrdStore(t, root)
	if err := s.SetRestackWait(context.Background(), "g1/b", restackWaitReason); err != nil {
		t.Fatal(err)
	}
	return root
}

// taskRow returns the task list row of task id, "" when there is none.
func taskRow(out, id string) string {
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) > 0 && f[0] == id {
			return l
		}
	}
	return ""
}

// lineContaining returns the first line of out that contains substr, "" when none does.
func lineContaining(out, substr string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, substr) {
			return l
		}
	}
	return ""
}

func TestRestackWaitDisplayTaskListNamesTheParentInTheStatus(t *testing.T) {
	t.Parallel()
	root := restackWaitRepo(t)
	r := run(t, root, nil, "task", "list")
	if r.code != ExitOK {
		t.Fatalf("task list: %+v", r)
	}
	if !strings.Contains(r.stdout, "pending, waiting to restack (parent g1/a)") {
		t.Errorf("task list does not show the wait with its parent:\n%s", r.stdout)
	}
}

func TestRestackWaitDisplayTaskShowPrintsTheReason(t *testing.T) {
	t.Parallel()
	root := restackWaitRepo(t)
	r := run(t, root, nil, "task", "show", "g1/b")
	if r.code != ExitOK || !strings.Contains(r.stdout, "\nWaiting: "+restackWaitReason+"\n") {
		t.Fatalf("task show does not print the wait reason: %+v", r)
	}
}

func TestRestackWaitDisplayTasksWithoutAWaitAreShownAsBefore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := restackWaitRepo(t)
	s := wrdStore(t, root)

	list := run(t, root, nil, "task", "list")
	if row := taskRow(list.stdout, "g1/a"); row == "" || strings.Contains(row, "waiting") || !strings.Contains(row, "pending") {
		t.Errorf("task list row of g1/a = %q, want pending with no wait", row)
	}
	if show := run(t, root, nil, "task", "show", "g1/a"); show.code != ExitOK || strings.Contains(show.stdout, "Waiting:") {
		t.Errorf("task show of g1/a prints a wait: %+v", show)
	}

	if err := s.ClearRestackWait(ctx, "g1/b"); err != nil {
		t.Fatal(err)
	}
	list = run(t, root, nil, "task", "list")
	if row := taskRow(list.stdout, "g1/b"); row == "" || strings.Contains(row, "waiting") || !strings.Contains(row, "pending") {
		t.Errorf("task list row of g1/b after the wait cleared = %q, want pending with no wait", row)
	}
	if show := run(t, root, nil, "task", "show", "g1/b"); show.code != ExitOK || strings.Contains(show.stdout, "Waiting:") {
		t.Errorf("task show of g1/b prints a wait after it cleared: %+v", show)
	}
}

func TestRestackWaitDisplayNeedsYouListsAnInformationalItemNamingTheParent(t *testing.T) {
	t.Parallel()
	root := restackWaitRepo(t)
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	const want = "waiting to restack: parent g1/a has not moved onto its new base yet"
	line := lineContaining(r.stdout, want)
	if line == "" {
		t.Fatalf("needs does not list the wait naming its parent:\n%s", r.stdout)
	}
	if strings.Contains(line, "->") {
		t.Errorf("waiting-to-restack item %q has a command; it is informational", line)
	}
	if strings.Contains(r.stdout, "g1/b no PR yet — retry") || strings.Contains(r.stdout, "g1/b no PR yet — reopen") {
		t.Errorf("needs lists a blocked item for the waiting task g1/b:\n%s", r.stdout)
	}
}
