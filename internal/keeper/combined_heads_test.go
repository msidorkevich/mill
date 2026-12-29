package keeper

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

func TestCombinedRecordsTheHeadOfEachCheckedBranch(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b", "c"}, nil)
	if _, err := Combined(context.Background(), e.o); err != nil {
		t.Fatalf("Combined: %v\n%s", err, e.out)
	}
	d, ok := latestEventData(t, e, "combined-checked")
	if !ok {
		t.Fatal("no combined-checked recorded")
	}
	heads, _ := d["heads"].(map[string]any)
	if len(heads) != len(e.ids) {
		t.Fatalf("heads = %v, want one per task %v", heads, e.ids)
	}
	want := map[string]string{}
	for _, id := range e.ids {
		br, err := e.o.Store.GetBranch(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if heads[id] != br.HeadSHA {
			t.Fatalf("heads[%s] = %v, want %s", id, heads[id], br.HeadSHA)
		}
		want[id] = br.HeadSHA
	}
	base, _ := d["base"].(string)
	var s *store.Store = e.o.Store
	ok, err := s.GreenCombinedCovers(context.Background(), want, base)
	if err != nil || !ok {
		t.Fatalf("GreenCombinedCovers = %v, %v, want true", ok, err)
	}
}

// cpcRecordRed records a red combined check of a, other and the culprit on base, with heads
// recorded for each task and the given probes.
func cpcRecordRed(t *testing.T, r *readyEnv, base, culprit string, heads map[string]string, probes []ProbeSummary) {
	t.Helper()
	ids := []string{}
	for id := range heads {
		ids = append(ids, id)
	}
	if _, err := r.o.Store.AppendEvent(context.Background(), "combined-checked", "", "", map[string]any{
		"fingerprint": "fp-red", "base": base, "branches": ids, "heads": heads, "result": "red",
		"verdict": "culprit", "culprit": culprit, "probes": probes}); err != nil {
		t.Fatal(err)
	}
}

// cpcSetup publishes a, adds another goal's task overlapping it on shared.txt and a third
// task, of a third goal, that changes nothing of theirs. It returns the overlapping task, the
// third task and the remote base tip.
func cpcSetup(t *testing.T) (*readyEnv, string, string, string) {
	t.Helper()
	r := readySetup(t)
	other, _ := otherGoalTask(t, r, "shared.txt", "other side\n")
	culprit, _ := otherGoalTask(t, r, "sub/culprit.txt", "culprit\n")
	r.publishA(t, store.TaskCIGreen)
	base, err := gitx.RevParse(context.Background(), r.root, "refs/remotes/origin/main")
	if err != nil {
		t.Fatal(err)
	}
	return r, other, culprit, base
}

func TestReadyAfterRedCombinedCheckWithGreenProbeOfTheOverlappingPair(t *testing.T) {
	t.Parallel()
	r, other, culprit, base := cpcSetup(t)
	heads := map[string]string{taskID: headOf(t, r, taskID), other: headOf(t, r, other), culprit: headOf(t, r, culprit)}
	cpcRecordRed(t, r, base, culprit, heads, []ProbeSummary{
		{Result: "green"},
		{Branches: []string{taskID, other}, Result: "green"},
		{Branches: []string{taskID, other, culprit}, Result: "red"},
	})
	hooks := r.readyPass(t)
	if len(hooks) != 1 || !hooks[0].OK || hooks[0].TaskID != taskID || r.markedReady(t, taskID) != 1 || r.sent(t) != 1 {
		t.Fatalf("hooks = %+v; want %s marked ready, a green probe merged it with %s\n%s", hooks, taskID, other, r.out)
	}
}

func TestReadyStaysDraftWhenNoGreenProbeHoldsThePairAtItsHeads(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		record func(t *testing.T, r *readyEnv, other, culprit, base string)
	}{
		{"probe missing one of the pair", func(t *testing.T, r *readyEnv, other, culprit, base string) {
			heads := map[string]string{taskID: headOf(t, r, taskID), other: headOf(t, r, other), culprit: headOf(t, r, culprit)}
			cpcRecordRed(t, r, base, culprit, heads, []ProbeSummary{
				{Result: "green"},
				{Branches: []string{other}, Result: "green"},
				{Branches: []string{other, culprit}, Result: "red"},
			})
		}},
		{"recorded at an older head", func(t *testing.T, r *readyEnv, other, culprit, base string) {
			// other's branch was one commit behind its current head: its start.
			heads := map[string]string{taskID: headOf(t, r, taskID), other: r.base, culprit: headOf(t, r, culprit)}
			cpcRecordRed(t, r, base, culprit, heads, []ProbeSummary{
				{Branches: []string{taskID, other}, Result: "green"},
				{Branches: []string{taskID, other, culprit}, Result: "red"},
			})
		}},
		{"recorded on an older base", func(t *testing.T, r *readyEnv, other, culprit, base string) {
			heads := map[string]string{taskID: headOf(t, r, taskID), other: headOf(t, r, other), culprit: headOf(t, r, culprit)}
			cpcRecordRed(t, r, strings.Repeat("1", len(base)), culprit, heads, []ProbeSummary{
				{Branches: []string{taskID, other}, Result: "green"},
				{Branches: []string{taskID, other, culprit}, Result: "red"},
			})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r, other, culprit, base := cpcSetup(t)
			c.record(t, r, other, culprit, base)
			if hooks := r.readyPass(t); len(hooks) != 0 || r.markedReady(t, taskID) != 0 || r.sent(t) != 0 {
				t.Fatalf("hooks = %+v; want %s held\n%s", hooks, taskID, r.out)
			}
			if want := "waits for a combined check with " + other + " (both change shared.txt)"; !strings.Contains(r.out.String(), want) {
				t.Fatalf("output lacks %q:\n%s", want, r.out)
			}
		})
	}
}
