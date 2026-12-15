package cli

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
)

// kpsRun runs one keepPass over g1 in root with tryAgent and returns what it asked for and printed.
func kpsRun(t *testing.T, root string, tryAgent func(string) (func(), bool)) (out string) {
	t.Helper()
	var o, e bytes.Buffer
	env := Env{Stdout: &o, Stderr: &e, Dir: root}
	_, _, err := keepPass(context.Background(), env, keepPassOpts{Goals: []string{"g1"}, Who: "keep", TryAgent: tryAgent})
	if err != nil {
		t.Fatalf("keepPass: %v\nstdout:\n%s\nstderr:\n%s", err, &o, &e)
	}
	return o.String()
}

func TestKeepPassSkipsCIFixerWhenSlotHookRefuses(t *testing.T) {
	t.Parallel()
	root, _, h := ciE2ESetup(t)
	s := openTestStore(t, root)
	old := ciPollPublishedSHA(t, s, ciE2ETask)
	ciE2EStatus(t, h, "failure", hook.StatusCheck{Name: "unit", State: "failure", URL: "https://example.test/checks/unit", Summary: "FAIL TestA"})

	var mu sync.Mutex
	var asked []string
	out := kpsRun(t, root, func(id string) (func(), bool) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, id)
		return nil, false
	})
	if len(asked) != 1 || asked[0] != ciE2ETask {
		t.Fatalf("slots asked for %v, want [%s]\n%s", asked, ciE2ETask, out)
	}
	if strings.Contains(out, "running the fixer") {
		t.Errorf("the fixer ran although the slot was refused:\n%s", out)
	}
	if got := ciPollPublishedSHA(t, s, ciE2ETask); got != old {
		t.Errorf("published head = %s, want unchanged %s", got, old)
	}
}

func TestKeepPassRunsCIFixerWhenSlotHookGrants(t *testing.T) {
	t.Parallel()
	root, _, h := ciE2ESetup(t)
	s := openTestStore(t, root)
	old := ciPollPublishedSHA(t, s, ciE2ETask)
	ciE2EStatus(t, h, "failure", hook.StatusCheck{Name: "unit", State: "failure", URL: "https://example.test/checks/unit", Summary: "FAIL TestA"})

	released := 0
	out := kpsRun(t, root, func(string) (func(), bool) { return func() { released++ }, true })
	if !strings.Contains(out, "running the fixer") || ciPollPublishedSHA(t, s, ciE2ETask) == old {
		t.Errorf("the fixer did not republish with a granted slot:\n%s", out)
	}
	if released != 1 {
		t.Errorf("slot released %d times, want 1", released)
	}
}
