package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/store"
)

// nmcRepo is goalRepo with g1/a, g1/b and g1/c published; a is ci-green, b is ci-red and c has
// no CI record. The forge reports a and b ready and mergeable.
func nmcRepo(t *testing.T, extraCfg string) string {
	t.Helper()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), extraCfg)
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		wavesTPublish(t, root, id, "main", "")
	}
	s := openTestStore(t, root)
	ctx := context.Background()
	for id, state := range map[string]string{"g1/a": "success", "g1/b": "failure"} {
		if _, err := s.AppendEvent(ctx, cistatus.Event, "g1", id, map[string]any{"sha": "abc", "state": state,
			"draft": false, "mergeable": "mergeable"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetCIStatus(ctx, id, "abc", state); err != nil {
			t.Fatal(err)
		}
	}
	if tk, err := s.GetTask(ctx, "g1/a"); err != nil || tk.Status != store.TaskCIGreen {
		t.Fatalf("g1/a = %+v, %v; want ci-green", tk, err)
	}
	return root
}

func TestNeedsMarksMergeItemsByCIState(t *testing.T) {
	t.Parallel()
	root := nmcRepo(t, `status = "true"`)
	for _, args := range [][]string{{"needs"}, {"needs", "--all"}} {
		r := run(t, root, nil, args...)
		if r.code != ExitOK {
			t.Fatalf("%v: %+v", args, r)
		}
		for _, want := range []string{"g1/a no PR yet ci-green — review and merge  ->  ",
			"g1/b no PR yet ci-red — waiting: CI red at abc: checks; the keeper's CI fixer takes it\n"} {
			if !strings.Contains(r.stdout, want) {
				t.Errorf("%v lacks %q:\n%s", args, want, r.stdout)
			}
		}
		if strings.Contains(r.stdout, "g1/c") {
			t.Errorf("%v lists g1/c, which has no CI record:\n%s", args, r.stdout)
		}
	}
}

func TestNeedsWithoutStatusHookListsUnreportedTasks(t *testing.T) {
	t.Parallel()
	root := nmcRepo(t, "")
	r := run(t, root, nil, "needs")
	if r.code != ExitOK || !strings.Contains(r.stdout, "g1/c no PR yet — waiting: parent g1/a to land\n") {
		t.Errorf("needs = %+v, want g1/c listed as waiting without a CI state", r)
	}
}

func TestNeedsPaintsCIStateWhenColourIsOn(t *testing.T) {
	t.Parallel()
	var items []needs.Item
	for _, ci := range [][2]string{{"g1/a", "ci-green"}, {"g1/b", "ci-red"}, {"g1/c", "CI running"}} {
		items = append(items, needs.Item{Kind: needs.KindMerge, Repo: "/r", GoalID: "g1", TaskID: ci[0],
			What: "review and merge", Command: "merge the PR on the forge", CILabel: ci[1]})
	}
	for name, print := range map[string]func(io.Writer, []needs.Item, bool){"printNeeds": printNeeds, "printNeedsAll": printNeedsAll} {
		for color, want := range map[bool][]string{
			true:  {"g1/a \x1b[32mci-green\x1b[0m — ", "g1/b \x1b[31mci-red\x1b[0m — ", "g1/c CI running — "},
			false: {"g1/a ci-green — ", "g1/b ci-red — ", "g1/c CI running — "},
		} {
			var buf bytes.Buffer
			print(&buf, items, color)
			for _, w := range want {
				if !strings.Contains(buf.String(), w) {
					t.Errorf("%s with colour %v lacks %q:\n%q", name, color, w, buf.String())
				}
			}
		}
	}
}
