package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestApprovedTasksOrdersLargeChainWithFanOutByDependencyThenId(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	const chain = 2000
	// The chain: c0000 <- c0001 <- ... <- c1999 (c[i] depends on c[i+1]), so the id order is
	// the reverse of the dependency order. Every tenth chain task has three fan-out children
	// b<i>-<k>, which sort before the chain ids. b-via depends on c1000 through the
	// unapproved u-mid, a-free on nothing.
	type dep struct{ child, parent string }
	var deps []dep
	approved := []string{"a-free", "b-via"}
	for i := 0; i < chain; i++ {
		c := fmt.Sprintf("c%04d", i)
		approved = append(approved, c)
		if i+1 < chain {
			deps = append(deps, dep{c, fmt.Sprintf("c%04d", i+1)})
		}
		if i%10 == 0 {
			for k := 0; k < 3; k++ {
				b := fmt.Sprintf("b%04d-%d", i, k)
				approved = append(approved, b)
				deps = append(deps, dep{b, c})
			}
		}
	}
	deps = append(deps, dep{"u-mid", "c1000"}, dep{"b-via", "u-mid"})

	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	ins := `INSERT INTO tasks (id, title, kind, spec, status, created_at, updated_at, approved_at, approved_attempt)
		VALUES (?, ?, 'implement', 'do it', ?, '2026-12-01T00:00:00.000000000Z', '2026-12-01T00:00:00.000000000Z', ?, ?)`
	for _, id := range approved {
		if _, err := tx.ExecContext(ctx, ins, id, id, TaskVerified, "2026-12-01T00:00:00.000000000Z", 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, ins, "u-mid", "u-mid", TaskVerified, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, d := range deps {
		if _, err := tx.ExecContext(ctx, `INSERT INTO deps (task_id, depends_on) VALUES (?, ?)`, d.child, d.parent); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	got, err := s.ApprovedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	pos := map[string]int{}
	for i, tk := range got {
		ids = append(ids, tk.ID)
		pos[tk.ID] = i
	}
	if len(ids) != len(approved) {
		t.Fatalf("ApprovedTasks listed %d tasks; want %d", len(ids), len(approved))
	}
	// A valid topological order: every dependency, also the one through u-mid, comes first.
	for _, d := range append(deps, dep{"b-via", "c1000"}) {
		cp, okc := pos[d.child]
		pp, okp := pos[d.parent]
		if okc && okp && pp > cp {
			t.Fatalf("%s listed at %d before its dependency %s at %d", d.child, cp, d.parent, pp)
		}
	}
	// The tie-break (created_at, then id) picks the lowest ready id each time: a-free, then
	// down the chain, each chain task followed by its ready children in id order.
	want := []string{"a-free"}
	for i := chain - 1; i >= 0; i-- {
		want = append(want, fmt.Sprintf("c%04d", i))
		if i == 1000 {
			want = append(want, "b-via")
		}
		if i%10 == 0 {
			for k := 0; k < 3; k++ {
				want = append(want, fmt.Sprintf("b%04d-%d", i, k))
			}
		}
	}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		for i := range want {
			if i >= len(ids) || ids[i] != want[i] {
				t.Fatalf("ApprovedTasks differs at %d: got %v, want %v", i, ids[i:min(i+5, len(ids))], want[i:min(i+5, len(want))])
			}
		}
		t.Fatalf("ApprovedTasks = %d tasks; want %d", len(ids), len(want))
	}
}
