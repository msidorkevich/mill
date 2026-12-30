package taskmove

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

func TestMoveResolvingSendsTaskBackWhenVerifierRejectsResolution(t *testing.T) {
	t.Parallel()
	e := tmsSetup(t, runner.Script{
		runner.RoleResolver: {{Output: json.RawMessage(`{"summary":"kept both sides","resolved":["shared.txt"]}`),
			Files: map[string]string{"shared.txt": "both\n"}}},
		runner.RoleVerifier: {{Output: json.RawMessage(`{"verdict":"fail","summary":"the resolution drops the task's change",` +
			`"findings":[{"source":"verifier","file":"shared.txt","issue":"the task's line is gone"}]}`)}},
	}, []taskspec.Spec{tmsSpec("a")})
	const id = "g1/a"
	e.wt = e.tmsBranch(t, id, "shared.txt", "task\n")
	head := git(t, e.wt, "rev-parse", "HEAD")
	tmsCommit(t, e.root, "shared.txt", "main\n")

	_, err := e.tmsMove(t, id)
	var be *BlockedError
	if !errors.As(err, &be) || !strings.Contains(err.Error(), "sent back to its implementer") {
		t.Fatalf("Move = %v, want a *BlockedError saying the task was sent back to its implementer", err)
	}
	tk, err := e.s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskPending || tk.RestackBlockedFrom != "" ||
		!strings.HasPrefix(tk.Reason, "the verifier rejected the rebase onto") {
		t.Fatalf("task = %s from %q: %q, want pending and sent back", tk.Status, tk.RestackBlockedFrom, tk.Reason)
	}
	if now := git(t, e.wt, "rev-parse", "HEAD"); now != head {
		t.Fatalf("head = %s, want the old head %s", now, head)
	}
}
