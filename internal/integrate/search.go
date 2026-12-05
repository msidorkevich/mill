package integrate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Probe checks the base merged with the branches at idx, in that order. red reports that the
// merged state fails; res is the caller's account of the run. An error means the probe could
// not decide, and it ends the search.
type Probe[T any] func(ctx context.Context, idx []int) (res T, red bool, err error)

// Clash is a branch that is red when probed alone.
type Clash[T any] struct {
	Index  int
	Result T
}

// Isolation is what Isolate found.
type Isolation[T any] struct {
	Red     bool       // all branches together are red
	Clashes []Clash[T] // the branches red alone, in index order
	// Together reports that the branches are red together and none of them is red alone.
	Together bool
	All      T // the result of the probe of all branches together
}

// Isolate probes the n branches together and, when that is red, each one alone. A single
// branch is not probed twice: it is the clash. An error from probe is returned at once.
func Isolate[T any](ctx context.Context, n int, probe Probe[T]) (Isolation[T], error) {
	var none Isolation[T]
	if n < 1 {
		return none, fmt.Errorf("isolate: no branches to probe (n = %d); pass at least one", n)
	}
	all, red, err := probe(ctx, indices(n))
	if err != nil {
		return none, err
	}
	found := Isolation[T]{Red: red, All: all}
	if !red {
		return found, nil
	}
	if n == 1 {
		found.Clashes = []Clash[T]{{Index: 0, Result: all}}
		return found, nil
	}
	for i := range n {
		res, red, err := probe(ctx, []int{i})
		if err != nil {
			return none, err
		}
		if red {
			found.Clashes = append(found.Clashes, Clash[T]{Index: i, Result: res})
		}
	}
	found.Together = len(found.Clashes) == 0
	return found, nil
}

// Verdict is what Bisect concluded about the branches.
type Verdict int

const (
	// Green: all branches together are green.
	Green Verdict = iota
	// Alone: the culprit is red on top of its dependencies with the base, and its
	// dependencies without it are green.
	Alone
	// Pair: the culprit is red only with one partner (each with its dependencies), and that
	// set without the culprit is green.
	Pair
	// Several: the culprit is red only with a set of earlier branches, with none of them
	// alone; that set without the culprit is green.
	Several
)

func (v Verdict) String() string {
	switch v {
	case Green:
		return "green"
	case Alone:
		return "alone"
	case Pair:
		return "pair"
	case Several:
		return "several"
	}
	return fmt.Sprintf("Verdict(%d)", int(v))
}

// ProbeRecord is one probe Bisect ran.
type ProbeRecord struct {
	// Indices is the probed set, dependencies included, in index order. It is empty for the
	// probe of the base with no branches.
	Indices []int
	Red     bool // the probe reported red
	// BaseFailure reports a red probe whose failing tests all fail on the base too.
	BaseFailure bool
	// GreenOnRerun reports a red probe the caller found green on re-run.
	GreenOnRerun bool
}

// CountsRed reports whether the probe counts as red for the search: it is red, and neither
// the base's failing tests nor a re-run explain it.
func (r ProbeRecord) CountsRed() bool { return r.Red && !r.BaseFailure && !r.GreenOnRerun }

// BisectOptions are the optional inputs of Bisect. The zero value probes independent
// branches with no base probe and no failure filtering.
type BisectOptions[T any] struct {
	// Deps lists, for each branch index, the indices of the earlier branches it stacks on.
	// nil means no branch stacks on another; otherwise it has one entry per branch.
	Deps [][]int
	// Base probes the base with no branches. Bisect runs it once, at the first red probe.
	// A base that counts as red (red with unknown or no failing tests) ends the search with
	// an error: nothing on top of it can be judged.
	Base func(ctx context.Context) (res T, red bool, err error)
	// Failures reports the tests that failed in a red probe's result; known is false when
	// they are unknown. A red probe whose known failing tests all fail on the base counts as
	// green.
	Failures func(res T) (tests []string, known bool)
	// Rerun re-runs a red probe of idx that the base does not explain. green reports that the
	// re-run passed; such a probe counts as green.
	Rerun func(ctx context.Context, idx []int) (green bool, err error)
	// Detail returns text appended to errors about res, e.g. the failing command's last output
	// lines.
	Detail func(res T) string
}

// Bisection is what Bisect found. Its Verdict follows from Probes.
type Bisection[T any] struct {
	Verdict Verdict
	Culprit int // the branch blamed; -1 when green
	// With are the other branches involved, besides the culprit's dependencies: the partner
	// for Pair, the earlier branches for Several, none for Green and Alone.
	With []int
	// Result is the result of the probe that decided: the culprit on its dependencies, the
	// red pair, or the red set of several. When green, it is that of all together.
	Result T
	Probes []ProbeRecord // every probe run, in order
}

// Bisect probes the n branches together, in order, and, when that counts as red, bisects
// the prefixes for the shortest red one; its last branch is the culprit candidate X. Every
// probed set holds the dependency closure of each of its branches. X is judged by what it
// adds: the search probes X on its dependencies and, when that is green, X with each earlier
// partner P (and P's dependencies), and compares a red set with the same set without X. X is
// blamed only when the set without it is green; when that is red, the blame moves into it
// and the search bisects within it. A red probe that the base's failing tests or a re-run
// explain counts as green; one with unknown failing tests counts as red. An error from a
// probe is returned at once.
func Bisect[T any](ctx context.Context, n int, probe Probe[T], opt BisectOptions[T]) (Bisection[T], error) {
	var none Bisection[T]
	if n < 1 {
		return none, fmt.Errorf("bisect: no branches to probe (n = %d); pass at least one", n)
	}
	closure, err := closures(n, opt.Deps)
	if err != nil {
		return none, err
	}
	s := &search[T]{ctx: ctx, probe: probe, opt: opt, closure: closure, seen: map[string]outcome[T]{}}
	all := indices(n)
	res, red, err := s.run(all, true)
	if err != nil {
		return none, err
	}
	if !red {
		return Bisection[T]{Verdict: Green, Culprit: -1, Result: res, Probes: s.probes}, nil
	}
	found, err := s.find(all)
	if err != nil {
		return none, err
	}
	found.Probes = s.probes
	return found, nil
}

// closures returns, for each branch, the sorted indices of all branches it stacks on,
// directly or not.
func closures(n int, deps [][]int) ([][]int, error) {
	if deps != nil && len(deps) != n {
		return nil, fmt.Errorf("bisect: %d dependency lists for %d branches; pass one per branch or none", len(deps), n)
	}
	closure := make([][]int, n)
	for i := range deps {
		var c []int
		for _, d := range deps[i] {
			if d < 0 || d >= i {
				return nil, fmt.Errorf("bisect: branch %d depends on %d; a branch can only stack on an earlier one", i, d)
			}
			c = union(c, closure[d], []int{d})
		}
		closure[i] = c
	}
	return closure, nil
}

// outcome is a probe's result and whether it counts as red.
type outcome[T any] struct {
	res T
	red bool
}

// search is the state of one Bisect.
type search[T any] struct {
	ctx     context.Context
	probe   Probe[T]
	opt     BisectOptions[T]
	closure [][]int
	seen    map[string]outcome[T] // the last outcome of each probed set
	probes  []ProbeRecord

	baseRan   bool
	baseFails []string // the base's failing tests when it is red with known ones
}

// set returns the branches xs with their dependency closures, in index order.
func (s *search[T]) set(xs ...int) []int {
	var out []int
	for _, x := range xs {
		out = union(out, s.closure[x], []int{x})
	}
	return out
}

// run probes idx, or, when reuse is set and idx was probed before, returns that outcome.
func (s *search[T]) run(idx []int, reuse bool) (T, bool, error) {
	key := fmt.Sprint(idx)
	if o, ok := s.seen[key]; ok && reuse {
		return o.res, o.red, nil
	}
	var zero T
	res, red, err := s.probe(s.ctx, idx)
	if err != nil {
		return zero, false, err
	}
	rec := ProbeRecord{Indices: slices.Clone(idx), Red: red}
	if red {
		if err := s.runBase(); err != nil {
			return zero, false, err
		}
		rec.BaseFailure = s.onBase(res)
		if !rec.BaseFailure && s.opt.Rerun != nil {
			green, err := s.opt.Rerun(s.ctx, idx)
			if err != nil {
				return zero, false, err
			}
			rec.GreenOnRerun = green
		}
	}
	s.probes = append(s.probes, rec)
	s.seen[key] = outcome[T]{res: res, red: rec.CountsRed()}
	return res, rec.CountsRed(), nil
}

// runBase runs the caller's base probe once.
func (s *search[T]) runBase() error {
	if s.baseRan || s.opt.Base == nil {
		return nil
	}
	s.baseRan = true
	res, red, err := s.opt.Base(s.ctx)
	if err != nil {
		return err
	}
	rec := ProbeRecord{Indices: []int{}, Red: red}
	if red {
		if s.opt.Failures != nil {
			if tests, known := s.opt.Failures(res); known && len(tests) > 0 {
				s.baseFails = tests
				rec.BaseFailure = true
			}
		}
		if !rec.BaseFailure {
			msg := "bisect: the base with no branches is red and its failing tests are unknown; fix the base or report its failing tests"
			if s.opt.Detail != nil {
				if d := strings.TrimRight(s.opt.Detail(res), "\n"); d != "" {
					msg += ":\n" + d
				}
			}
			return errors.New(msg)
		}
	}
	s.probes = append(s.probes, rec)
	return nil
}

// onBase reports whether res failed only tests that also fail on the base.
func (s *search[T]) onBase(res T) bool {
	if len(s.baseFails) == 0 || s.opt.Failures == nil {
		return false
	}
	tests, known := s.opt.Failures(res)
	if !known || len(tests) == 0 {
		return false
	}
	for _, t := range tests {
		if !slices.Contains(s.baseFails, t) {
			return false
		}
	}
	return true
}

// find judges list, a red set closed under dependencies in index order: it bisects its
// prefixes for the shortest red one and judges that prefix's last branch.
func (s *search[T]) find(list []int) (Bisection[T], error) {
	var none Bisection[T]
	// Prefixes shorter than lo are green, the prefix of hi is red.
	lo, hi := 1, len(list)
	for lo < hi {
		mid := (lo + hi) / 2
		_, red, err := s.run(list[:mid], true)
		if err != nil {
			return none, err
		}
		if red {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	x := list[hi-1]
	with := s.set(x)
	res, red, err := s.run(with, true)
	if err != nil {
		return none, err
	}
	if red {
		without := s.closure[x]
		if len(without) == 0 {
			return Bisection[T]{Verdict: Alone, Culprit: x, Result: res}, nil
		}
		return s.judge(x, nil, res, without)
	}
	// A pair is always probed afresh, so that a named pair was seen red in a probe of its own.
	for _, p := range list[:hi-1] {
		if slices.Contains(with, p) {
			continue
		}
		res, red, err := s.run(s.set(x, p), false)
		if err != nil {
			return none, err
		}
		if red {
			return s.judge(x, []int{p}, res, union(s.closure[x], s.set(p)))
		}
	}
	var earlier []int
	for _, p := range list[:hi-1] {
		if !slices.Contains(with, p) {
			earlier = append(earlier, p)
		}
	}
	// The prefix of hi is known red and the prefix before x green, from the bisection above
	// (or from the caller of find when hi is the whole list).
	return Bisection[T]{Verdict: Several, Culprit: x, With: earlier, Result: s.seen[fmt.Sprint(list[:hi])].res}, nil
}

// judge compares a red set holding x (and partners) with the same set without x: x is blamed
// when that is green; otherwise the blame moves into it.
func (s *search[T]) judge(x int, partners []int, res T, without []int) (Bisection[T], error) {
	_, red, err := s.run(without, true)
	if err != nil {
		return Bisection[T]{}, err
	}
	if red {
		return s.find(without)
	}
	v := Alone
	if len(partners) > 0 {
		v = Pair
	}
	return Bisection[T]{Verdict: v, Culprit: x, With: partners, Result: res}, nil
}

// union returns the sorted union of the sorted sets.
func union(sets ...[]int) []int {
	var out []int
	for _, set := range sets {
		for _, i := range set {
			if !slices.Contains(out, i) {
				out = append(out, i)
			}
		}
	}
	slices.Sort(out)
	return out
}

// indices returns 0 to n-1.
func indices(n int) []int {
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	return idx
}
