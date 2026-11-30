package integrate

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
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

func TestBisectFindsCulpritAndPartner(t *testing.T) {
	tests := []struct {
		name  string
		n     int
		red   [][]int
		calls []string
		want  Bisection[string]
	}{
		{"green", 4, nil, []string{"[0 1 2 3]"},
			Bisection[string]{Culprit: -1, Partner: -1, Result: "[0 1 2 3]"}},
		{"only branch", 1, [][]int{{0}}, []string{"[0]"},
			Bisection[string]{Red: true, AloneRed: true, Partner: -1, Result: "[0]"}},
		{"culprit at index 0 reuses the prefix of one", 4, [][]int{{0}},
			[]string{"[0 1 2 3]", "[0 1]", "[0]"},
			Bisection[string]{Red: true, AloneRed: true, Partner: -1, Result: "[0]"}},
		{"culprit red alone", 4, [][]int{{2}},
			[]string{"[0 1 2 3]", "[0 1]", "[0 1 2]", "[2]"},
			Bisection[string]{Red: true, Culprit: 2, AloneRed: true, Partner: -1, Result: "[2]"}},
		{"culprit with a partner", 5, [][]int{{1, 3}},
			[]string{"[0 1 2 3 4]", "[0 1 2]", "[0 1 2 3]", "[3]", "[0 3]", "[1 3]"},
			Bisection[string]{Red: true, Culprit: 3, Partner: 1, Result: "[1 3]"}},
		{"red only with several earlier", 4, [][]int{{0, 1, 2}},
			[]string{"[0 1 2 3]", "[0 1]", "[0 1 2]", "[2]", "[0 2]", "[1 2]"},
			Bisection[string]{Red: true, Culprit: 2, Partner: -1, Earlier: []int{0, 1}, Result: "[0 1 2]"}},
		{"red only with several, all branches needed", 3, [][]int{{0, 1, 2}},
			[]string{"[0 1 2]", "[0 1]", "[2]", "[0 2]", "[1 2]"},
			Bisection[string]{Red: true, Culprit: 2, Partner: -1, Earlier: []int{0, 1}, Result: "[0 1 2]"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeProbe{red: tc.red}
			got, err := Bisect(context.Background(), tc.n, f.probe)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Bisect = %+v, want %+v", got, tc.want)
			}
			if !slices.Equal(f.calls, tc.calls) {
				t.Errorf("probes = %q, want %q", f.calls, tc.calls)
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
		got, err := Bisect(context.Background(), 4, f.probe)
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
	if _, err := Bisect(context.Background(), 0, f.probe); err == nil {
		t.Error("Bisect of no branches reported success")
	}
	if len(f.calls) != 0 {
		t.Errorf("probes = %q, want none", f.calls)
	}
}
