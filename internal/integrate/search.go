package integrate

import (
	"context"
	"fmt"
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

// Bisection is what Bisect found. When Red is set it is one of three cases: the culprit is
// red alone (AloneRed), it is red with one earlier branch (Partner >= 0), or it is red only
// with several earlier branches (Earlier).
type Bisection[T any] struct {
	Red      bool // all branches together are red
	Culprit  int  // the last branch of the shortest red prefix; -1 when green
	AloneRed bool // the culprit is red alone
	Partner  int  // the first earlier branch red when paired with the culprit; -1 when none
	Earlier  []int
	// Result is the result of the probe that decided: the culprit alone, the red pair, or the
	// shortest red prefix when several are needed. When green, it is that of all together.
	Result T
}

// Bisect probes the n branches together, in order, and, when that is red, bisects the
// prefixes for the shortest red one; its last branch is the culprit. It then probes the
// culprit alone and, when that is green, paired with each earlier branch in order. An error
// from probe is returned at once.
func Bisect[T any](ctx context.Context, n int, probe Probe[T]) (Bisection[T], error) {
	var none Bisection[T]
	if n < 1 {
		return none, fmt.Errorf("bisect: no branches to probe (n = %d); pass at least one", n)
	}
	all, red, err := probe(ctx, indices(n))
	if err != nil {
		return none, err
	}
	if !red {
		return Bisection[T]{Culprit: -1, Partner: -1, Result: all}, nil
	}

	// The shortest red prefix: prefixes shorter than lo are green, the prefix of hi is red.
	failures := map[int]T{n: all}
	lo, hi := 1, n
	for lo < hi {
		mid := (lo + hi) / 2
		res, red, err := probe(ctx, indices(mid))
		if err != nil {
			return none, err
		}
		if red {
			failures[mid] = res
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	culprit := hi - 1
	found := Bisection[T]{Red: true, Culprit: culprit, Partner: -1}

	// A culprit red alone has no partner: every pair with it would be red. The first branch
	// alone is the prefix of one, which is already known to be red.
	if culprit == 0 {
		found.AloneRed, found.Result = true, failures[1]
		return found, nil
	}
	alone, red, err := probe(ctx, []int{culprit})
	if err != nil {
		return none, err
	}
	if red {
		found.AloneRed, found.Result = true, alone
		return found, nil
	}

	for i := range culprit {
		res, red, err := probe(ctx, []int{i, culprit})
		if err != nil {
			return none, err
		}
		if red {
			found.Partner, found.Result = i, res
			return found, nil
		}
	}
	found.Earlier, found.Result = indices(culprit), failures[hi]
	return found, nil
}

// indices returns 0 to n-1.
func indices(n int) []int {
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	return idx
}
