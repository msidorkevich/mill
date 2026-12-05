package integrate

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// fakeProbe is red when the probed set holds every member of one of the red sets. Its result
// is the probed indices as text. The probe of call number failAt (from 1) fails.
type fakeProbe struct {
	red    [][]int
	failAt int
	calls  []string
}

var errProbe = errors.New("the gate could not run")

func (f *fakeProbe) probe(_ context.Context, idx []int) (string, bool, error) {
	res := fmt.Sprint(idx)
	f.calls = append(f.calls, res)
	if len(f.calls) == f.failAt {
		return "", false, errProbe
	}
	for _, set := range f.red {
		if !slices.ContainsFunc(set, func(i int) bool { return !slices.Contains(idx, i) }) {
			return res, true, nil
		}
	}
	return res, false, nil
}

func TestIsolateFindsClashingBranches(t *testing.T) {
	tests := []struct {
		name  string
		n     int
		red   [][]int
		calls []string
		want  Isolation[string]
	}{
		{"green", 3, nil, []string{"[0 1 2]"},
			Isolation[string]{All: "[0 1 2]"}},
		{"only branch is not probed twice", 1, [][]int{{0}}, []string{"[0]"},
			Isolation[string]{Red: true, All: "[0]", Clashes: []Clash[string]{{0, "[0]"}}}},
		{"single red sibling", 3, [][]int{{1}}, []string{"[0 1 2]", "[0]", "[1]", "[2]"},
			Isolation[string]{Red: true, All: "[0 1 2]", Clashes: []Clash[string]{{1, "[1]"}}}},
		{"two red siblings", 3, [][]int{{0}, {2}}, []string{"[0 1 2]", "[0]", "[1]", "[2]"},
			Isolation[string]{Red: true, All: "[0 1 2]", Clashes: []Clash[string]{{0, "[0]"}, {2, "[2]"}}}},
		{"red only together", 3, [][]int{{0, 2}}, []string{"[0 1 2]", "[0]", "[1]", "[2]"},
			Isolation[string]{Red: true, Together: true, All: "[0 1 2]"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeProbe{red: tc.red}
			got, err := Isolate(context.Background(), tc.n, f.probe)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Isolate = %+v, want %+v", got, tc.want)
			}
			if !slices.Equal(f.calls, tc.calls) {
				t.Errorf("probes = %q, want %q", f.calls, tc.calls)
			}
		})
	}
}

// rec is a probe record of idx that counts as red when red is set.
func rec(red bool, idx ...int) ProbeRecord {
	if idx == nil {
		idx = []int{}
	}
	return ProbeRecord{Indices: idx, Red: red}
}

func TestBisectFindsCulpritAndPartner(t *testing.T) {
	tests := []struct {
		name  string
		n     int
		red   [][]int
		calls []string
		want  Bisection[string]
	}{
		{"green", 4, nil, []string{"[0 1 2 3]"},
			Bisection[string]{Verdict: Green, Culprit: -1, Result: "[0 1 2 3]"}},
		{"only branch", 1, [][]int{{0}}, []string{"[0]"},
			Bisection[string]{Verdict: Alone, Result: "[0]"}},
		{"culprit at index 0 reuses the prefix of one", 4, [][]int{{0}},
			[]string{"[0 1 2 3]", "[0 1]", "[0]"},
			Bisection[string]{Verdict: Alone, Result: "[0]"}},
		{"culprit red alone", 4, [][]int{{2}},
			[]string{"[0 1 2 3]", "[0 1]", "[0 1 2]", "[2]"},
			Bisection[string]{Verdict: Alone, Culprit: 2, Result: "[2]"}},
		{"culprit with a partner", 5, [][]int{{1, 3}},
			[]string{"[0 1 2 3 4]", "[0 1 2]", "[0 1 2 3]", "[3]", "[0 3]", "[1 3]", "[1]"},
			Bisection[string]{Verdict: Pair, Culprit: 3, With: []int{1}, Result: "[1 3]"}},
		{"red only with several earlier", 4, [][]int{{0, 1, 2}},
			[]string{"[0 1 2 3]", "[0 1]", "[0 1 2]", "[2]", "[0 2]", "[1 2]"},
			Bisection[string]{Verdict: Several, Culprit: 2, With: []int{0, 1}, Result: "[0 1 2]"}},
		{"red only with several, all branches needed", 3, [][]int{{0, 1, 2}},
			[]string{"[0 1 2]", "[0 1]", "[2]", "[0 2]", "[1 2]"},
			Bisection[string]{Verdict: Several, Culprit: 2, With: []int{0, 1}, Result: "[0 1 2]"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeProbe{red: tc.red}
			got, err := Bisect(context.Background(), tc.n, f.probe, BisectOptions[string]{})
			if err != nil {
				t.Fatal(err)
			}
			got.Probes = nil
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Bisect = %+v, want %+v", got, tc.want)
			}
			if !slices.Equal(f.calls, tc.calls) {
				t.Errorf("probes = %q, want %q", f.calls, tc.calls)
			}
		})
	}
}

// scripted is a probe result: the probed set and the tests that failed.
type scripted struct {
	set    string
	failed []string
	known  bool
}

// scriptProbe probes with script, which says whether a set is red and which tests failed
// (nil when unknown). It records every probed set.
func scriptProbe(calls *[]string, script func(idx []int) (red bool, failed []string)) Probe[scripted] {
	return func(_ context.Context, idx []int) (scripted, bool, error) {
		set := fmt.Sprint(idx)
		*calls = append(*calls, set)
		red, failed := script(idx)
		return scripted{set: set, failed: failed, known: failed != nil}, red, nil
	}
}

func scriptedFailures(r scripted) ([]string, bool) { return r.failed, r.known }

func TestBisectJudgesStackedBranchByWhatItAdds(t *testing.T) {
	// Branch 2 stacks on 1. The probe of [0 1] happens to pass, so the prefix search lands
	// on 2; the search must find that 1 without 2 is already red.
	deps := [][]int{nil, nil, {1}}
	tests := []struct {
		name    string
		culprit int
		red     func(idx []int) bool
		calls   []string
	}{
		{"harmless stacked branch, red dependency", 1,
			func(idx []int) bool { return slices.Contains(idx, 1) && fmt.Sprint(idx) != "[0 1]" },
			[]string{"[0 1 2]", "[0 1]", "[1 2]", "[1]"}},
		{"stacked branch that is red itself", 2,
			func(idx []int) bool { return slices.Contains(idx, 2) },
			[]string{"[0 1 2]", "[0 1]", "[1 2]", "[1]"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			probe := scriptProbe(&calls, func(idx []int) (bool, []string) {
				if slices.Contains(idx, 2) && !slices.Contains(idx, 1) {
					t.Errorf("probe %v holds branch 2 without its dependency 1", idx)
				}
				return tc.red(idx), nil
			})
			got, err := Bisect(context.Background(), 3, probe, BisectOptions[scripted]{Deps: deps})
			if err != nil {
				t.Fatal(err)
			}
			if got.Verdict != Alone || got.Culprit != tc.culprit || got.With != nil {
				t.Errorf("Bisect = %v of %d with %v, want alone of %d", got.Verdict, got.Culprit, got.With, tc.culprit)
			}
			if !slices.Equal(calls, tc.calls) {
				t.Errorf("probes = %q, want %q", calls, tc.calls)
			}
		})
	}
}

func TestBisectIgnoresProbeFailingOnlyOnBaseFailingTest(t *testing.T) {
	// TestOld fails on the base and so in every probe; branch 1 adds TestNew's failure.
	var calls []string
	probe := scriptProbe(&calls, func(idx []int) (bool, []string) {
		if slices.Contains(idx, 1) {
			return true, []string{"TestNew", "TestOld"}
		}
		return true, []string{"TestOld"}
	})
	base := func(ctx context.Context) (scripted, bool, error) {
		return scripted{set: "base", failed: []string{"TestOld"}, known: true}, true, nil
	}
	got, err := Bisect(context.Background(), 3, probe,
		BisectOptions[scripted]{Base: base, Failures: scriptedFailures})
	if err != nil {
		t.Fatal(err)
	}
	if got.Verdict != Alone || got.Culprit != 1 {
		t.Errorf("Bisect = %v of %d, want alone of 1", got.Verdict, got.Culprit)
	}
	base0 := rec(true)
	base0.BaseFailure = true
	only0 := rec(true, 0)
	only0.BaseFailure = true
	want := []ProbeRecord{base0, rec(true, 0, 1, 2), rec(true, 0, 1), only0, rec(true, 1)}
	if !reflect.DeepEqual(got.Probes, want) {
		t.Errorf("probes = %+v, want %+v", got.Probes, want)
	}
}

func TestBisectCountsProbeWithUnknownFailuresRed(t *testing.T) {
	// As above, but the probe of [0] cannot say which tests failed: it stays red.
	var calls []string
	probe := scriptProbe(&calls, func(idx []int) (bool, []string) {
		if slices.Contains(idx, 1) {
			return true, []string{"TestNew", "TestOld"}
		}
		return true, nil
	})
	base := func(ctx context.Context) (scripted, bool, error) {
		return scripted{set: "base", failed: []string{"TestOld"}, known: true}, true, nil
	}
	got, err := Bisect(context.Background(), 3, probe,
		BisectOptions[scripted]{Base: base, Failures: scriptedFailures})
	if err != nil {
		t.Fatal(err)
	}
	if got.Verdict != Alone || got.Culprit != 0 {
		t.Errorf("Bisect = %v of %d, want alone of 0", got.Verdict, got.Culprit)
	}
	for _, r := range got.Probes[1:] {
		if !r.CountsRed() {
			t.Errorf("probe %+v counts as green; want every branch probe red", r)
		}
	}
}

func TestBisectRefusesRedBaseWithUnknownFailures(t *testing.T) {
	var calls []string
	probe := scriptProbe(&calls, func(idx []int) (bool, []string) { return true, nil })
	base := func(ctx context.Context) (scripted, bool, error) { return scripted{set: "base"}, true, nil }
	if _, err := Bisect(context.Background(), 2, probe, BisectOptions[scripted]{Base: base}); err == nil {
		t.Errorf("Bisect on a red base reported a result; probes = %q", calls)
	}
}

func TestBisectBaseRedWithUnknownFailuresEndsWithDetail(t *testing.T) {
	const plain = "bisect: the base with no branches is red and its failing tests are unknown; fix the base or report its failing tests"
	var calls []string
	probe := scriptProbe(&calls, func(idx []int) (bool, []string) { return true, nil })
	base := func(ctx context.Context) (scripted, bool, error) { return scripted{set: "base"}, true, nil }
	run := func(detail func(scripted) string) string {
		_, err := Bisect(context.Background(), 2, probe, BisectOptions[scripted]{Base: base, Detail: detail})
		if err == nil {
			t.Fatal("Bisect on a red base reported a result")
		}
		return err.Error()
	}
	if got := run(nil); got != plain {
		t.Errorf("error without Detail = %q, want %q", got, plain)
	}
	if got := run(func(scripted) string { return "" }); got != plain {
		t.Errorf("error with empty detail = %q, want %q", got, plain)
	}
	got := run(func(scripted) string { return "line1\nUnable to locate a Java Runtime\n\n" })
	if want := plain + ":\nline1\nUnable to locate a Java Runtime"; got != want {
		t.Errorf("error with Detail = %q, want %q", got, want)
	}
	if !strings.HasSuffix(got, "Unable to locate a Java Runtime") {
		t.Errorf("error %q does not end with the detail", got)
	}
}

func TestBisectIgnoresProbeGreenOnRerun(t *testing.T) {
	// Branch 2 is red; the probe of [0 1] fails once and passes on re-run.
	var calls, reruns []string
	probe := scriptProbe(&calls, func(idx []int) (bool, []string) {
		return slices.Contains(idx, 2) || fmt.Sprint(idx) == "[0 1]", nil
	})
	rerun := func(_ context.Context, idx []int) (bool, error) {
		reruns = append(reruns, fmt.Sprint(idx))
		return !slices.Contains(idx, 2), nil
	}
	got, err := Bisect(context.Background(), 3, probe, BisectOptions[scripted]{Rerun: rerun})
	if err != nil {
		t.Fatal(err)
	}
	if got.Verdict != Alone || got.Culprit != 2 {
		t.Errorf("Bisect = %v of %d, want alone of 2", got.Verdict, got.Culprit)
	}
	flaky := rec(true, 0, 1)
	flaky.GreenOnRerun = true
	want := []ProbeRecord{rec(true, 0, 1, 2), flaky, rec(true, 2)}
	if !reflect.DeepEqual(got.Probes, want) {
		t.Errorf("probes = %+v, want %+v", got.Probes, want)
	}
	if !slices.Equal(reruns, []string{"[0 1 2]", "[0 1]", "[2]"}) {
		t.Errorf("re-runs = %q", reruns)
	}
}

func TestBisectVerdictMatchesRecordedProbes(t *testing.T) {
	tests := []struct {
		name string
		n    int
		deps [][]int
		red  [][]int
		want Verdict
	}{
		{"green", 4, nil, nil, Green},
		{"alone", 4, nil, [][]int{{2}}, Alone},
		{"alone on its dependency", 4, [][]int{nil, nil, {0}, {2}}, [][]int{{3}}, Alone},
		{"dependency blamed instead of stacked branch", 4, [][]int{nil, nil, {1}, {2}}, [][]int{{1}}, Alone},
		{"pair", 5, nil, [][]int{{1, 3}}, Pair},
		{"pair with dependencies", 5, [][]int{nil, {0}, nil, {2}, nil}, [][]int{{1, 3}}, Pair},
		{"several", 4, nil, [][]int{{0, 1, 2}}, Several},
		{"several with a dependency", 5, [][]int{nil, nil, nil, {2}, nil}, [][]int{{0, 1, 3}}, Several},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeProbe{red: tc.red}
			got, err := Bisect(context.Background(), tc.n, f.probe, BisectOptions[string]{Deps: tc.deps})
			if err != nil {
				t.Fatal(err)
			}
			if got.Verdict != tc.want {
				t.Fatalf("verdict = %v, want %v", got.Verdict, tc.want)
			}
			if len(got.Probes) != len(f.calls) {
				t.Errorf("%d probe records for %d probes", len(got.Probes), len(f.calls))
			}
			closure, err := closures(tc.n, tc.deps)
			if err != nil {
				t.Fatal(err)
			}
			last := map[string]bool{"[]": false} // the base, not probed, is green
			for _, r := range got.Probes {
				for _, i := range r.Indices {
					for _, d := range closure[i] {
						if !slices.Contains(r.Indices, d) {
							t.Errorf("probe %v holds %d without its dependency %d", r.Indices, i, d)
						}
					}
				}
				last[fmt.Sprint(r.Indices)] = r.CountsRed()
			}
			set := func(xs ...int) string {
				var out []int
				for _, x := range xs {
					out = union(out, closure[x], []int{x})
				}
				if out == nil {
					out = []int{}
				}
				return fmt.Sprint(out)
			}
			without := func(xs ...int) string { // the set of xs without the culprit
				out := slices.Clone(closure[got.Culprit])
				for _, x := range xs {
					out = union(out, closure[x], []int{x})
				}
				if out == nil {
					out = []int{}
				}
				return fmt.Sprint(out)
			}
			probed := func(key string, red bool) {
				t.Helper()
				if r, ok := last[key]; !ok || r != red {
					t.Errorf("%v: want a recorded probe of %s with red = %v (recorded: %v)", got.Verdict, key, red, ok)
				}
			}
			c := got.Culprit
			switch got.Verdict {
			case Green:
				probed(fmt.Sprint(indices(tc.n)), false)
				if c != -1 || got.With != nil {
					t.Errorf("green names culprit %d with %v", c, got.With)
				}
			case Alone:
				probed(set(c), true)
				probed(without(), false)
				if got.With != nil {
					t.Errorf("alone names others %v", got.With)
				}
			case Pair:
				if len(got.With) != 1 {
					t.Fatalf("pair with %v", got.With)
				}
				probed(set(c), false)
				probed(set(c, got.With[0]), true)
				probed(without(got.With...), false)
			case Several:
				if len(got.With) < 2 {
					t.Fatalf("several with %v", got.With)
				}
				probed(set(c), false) // so it is not alone
				for _, p := range got.With {
					probed(set(c, p), false)
				}
				probed(set(append([]int{c}, got.With...)...), true)
				probed(without(got.With...), false)
			}
		})
	}
}

func TestIsolateStopsAtProbeError(t *testing.T) {
	// The probes of this search: all together, then each of the three alone.
	for failAt := 1; failAt <= 4; failAt++ {
		f := &fakeProbe{red: [][]int{{0}}, failAt: failAt}
		got, err := Isolate(context.Background(), 3, f.probe)
		if !errors.Is(err, errProbe) {
			t.Errorf("failing probe %d: error = %v, want %v", failAt, err, errProbe)
		}
		if len(f.calls) != failAt || !reflect.DeepEqual(got, Isolation[string]{}) {
			t.Errorf("failing probe %d: probes = %q, result = %+v, want it to stop with no result", failAt, f.calls, got)
		}
	}
}

func TestBisectStopsAtProbeError(t *testing.T) {
	// The probes of this search: all, two prefixes, the culprit alone and two pairs.
	for failAt := 1; failAt <= 6; failAt++ {
		f := &fakeProbe{red: [][]int{{0, 1, 2}}, failAt: failAt}
		got, err := Bisect(context.Background(), 4, f.probe, BisectOptions[string]{})
		if !errors.Is(err, errProbe) {
			t.Errorf("failing probe %d: error = %v, want %v", failAt, err, errProbe)
		}
		if len(f.calls) != failAt || !reflect.DeepEqual(got, Bisection[string]{}) {
			t.Errorf("failing probe %d: probes = %q, result = %+v, want it to stop with no result", failAt, f.calls, got)
		}
	}
}

func TestIsolateAndBisectRefuseNoBranches(t *testing.T) {
	f := &fakeProbe{}
	if _, err := Isolate(context.Background(), 0, f.probe); err == nil {
		t.Error("Isolate of no branches reported success")
	}
	if _, err := Bisect(context.Background(), 0, f.probe, BisectOptions[string]{}); err == nil {
		t.Error("Bisect of no branches reported success")
	}
	if len(f.calls) != 0 {
		t.Errorf("probes = %q, want none", f.calls)
	}
}

func TestBisectRefusesDependencyOnLaterBranch(t *testing.T) {
	for _, deps := range [][][]int{{nil, {1}}, {{1}, nil}, {nil}, {nil, {-1}}} {
		f := &fakeProbe{}
		if _, err := Bisect(context.Background(), 2, f.probe, BisectOptions[string]{Deps: deps}); err == nil {
			t.Errorf("deps %v: Bisect reported success", deps)
		}
		if len(f.calls) != 0 {
			t.Errorf("deps %v: probes = %q, want none", deps, f.calls)
		}
	}
}
