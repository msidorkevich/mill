package cli

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// needsClearItem runs `mill needs --json` in root and returns the item of task id.
func needsClearItem(t *testing.T, root, id string) needs.Item {
	t.Helper()
	r := run(t, root, nil, "needs", "--json")
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%+v", err, r)
	}
	for _, it := range doc.Items {
		if it.TaskID == id {
			return it
		}
	}
	t.Fatalf("needs --json lists no item for %s:\n%s", id, r.stdout)
	return needs.Item{}
}

// needsClearText runs `mill needs` in root and returns its output.
func needsClearText(t *testing.T, root string) string {
	t.Helper()
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	return r.stdout
}

func TestNeedsClearSelfClearingBlockIsInformationWithoutCommand(t *testing.T) {
	t.Parallel()
	root, _, _ := blockedUpRepo(t, "")
	needsClearBlock(t, root, &store.BlockClear{Kind: store.ClearTaskLands, Ref: "g1/a"})
	out := needsClearText(t, root)
	if !strings.Contains(out, "g2/a no PR yet — blocked; clears when g1/a lands (reason: check failed)\n") {
		t.Errorf("needs lacks the self-clearing block as information:\n%s", out)
	}
	if strings.Contains(out, "--retry-blocked") || strings.Contains(out, "waits for the operator") {
		t.Errorf("needs offers a command for a self-clearing block:\n%s", out)
	}
	it := needsClearItem(t, root, "g2/a")
	if !it.Info || it.Command != "" || it.ClearKind != store.ClearTaskLands || it.Clears != "clears when g1/a lands" {
		t.Errorf("item = %+v, want informational, no command, clear_kind %s and its clears phrase", it, store.ClearTaskLands)
	}
}

func TestNeedsClearOperatorBlockKeepsRetryCommandAndWaitsForOperator(t *testing.T) {
	t.Parallel()
	root, _, _ := blockedUpRepo(t, "")
	needsClearBlock(t, root, nil)
	out := needsClearText(t, root)
	want := "g2/a no PR yet — fix the cause and retry, or drop; waits for the operator (reason: check failed)  ->  mill run g2 --retry-blocked\n"
	if !strings.Contains(out, want) {
		t.Errorf("needs lacks %q:\n%s", want, out)
	}
	it := needsClearItem(t, root, "g2/a")
	if it.Info || it.ClearKind != store.ClearOperator || it.Clears != "waits for the operator" {
		t.Errorf("item = %+v, want an operator item with clear_kind %s", it, store.ClearOperator)
	}
	j := run(t, root, nil, "needs", "--json")
	for _, f := range []string{`"clear_kind":"operator"`, `"clears":"waits for the operator"`} {
		if !strings.Contains(strings.ReplaceAll(j.stdout, " ", ""), strings.ReplaceAll(f, " ", "")) {
			t.Errorf("needs --json lacks %s:\n%s", f, j.stdout)
		}
	}
}

func TestNeedsClearHostHoldIsAHostItem(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	holdScopedRunLock(t, root, runlock.Scope{})
	s := openTestStore(t, root)
	h := store.RunHold{Kind: store.RunHoldHost, What: "herdr is not running", Since: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), PID: os.Getpid()}
	if err := s.SetRunHold(context.Background(), project.PathsAt(root).Root, h); err != nil {
		t.Fatal(err)
	}
	out := needsClearText(t, root)
	want := "host — host does not work: herdr is not running; task starts held since 2026-01-02T03:04:05Z\n"
	if !strings.Contains(out, want) {
		t.Errorf("needs lacks the host line %q without a command:\n%s", want, out)
	}
	r := run(t, root, nil, "needs", "--json")
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, r.stdout)
	}
	found := false
	for _, it := range doc.Items {
		found = found || (it.Kind == needs.KindHost && it.Info)
	}
	if !found {
		t.Errorf("needs --json lacks an informational host item:\n%s", r.stdout)
	}
}
