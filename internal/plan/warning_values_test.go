package plan

import (
	"slices"
	"testing"
)

func TestWarningValuesNameTheTasksInvolved(t *testing.T) {
	t.Parallel()
	a := task("a")
	a.Owns = []string{"internal/x/x.go"}
	a.Checks = []string{"go test ./internal/x/"}
	a.Acceptance = []string{"README.md documents X"}
	b := task("b")
	b.Owns = []string{"internal/x/**"}
	c := task("c", "d")
	c.Owns = []string{"internal/y/y_test.go"}
	d := task("d")
	d.Owns = []string{"README.md", "internal/y/y_test.go"}
	e := task("e")
	e.Owns = []string{"internal/z/z_test.go"}
	f := task("f")
	f.Owns = []string{"internal/z/extra_test.go"}
	g := task("g")
	g.Size, g.Complexity = "M", "high"
	h := task("h", "i")
	h.Owns = []string{"internal/w/testdata/out.golden"}
	i := task("i")
	i.Owns = []string{"internal/w/w.go"}
	p := mk(a, b, c, d, e, f, g, h, i)

	want := []struct {
		kind  WarningKind
		tasks []string
	}{
		{OwnsOverlap, []string{"a", "b"}},
		{TestFileOverlap, []string{"c", "d"}},
		{BroadCheck, []string{"a"}},
		{Acceptance, []string{"a", "d"}},
		{ParallelTestPackage, []string{"e", "f"}},
		{GoldenOwner, []string{"h", "i"}},
		{TooBigTask, []string{"g"}},
	}
	got := p.WarningValuesFor("make check", goToolchain)
	texts := p.WarningsFor("make check", goToolchain)
	if len(got) != len(want) || len(texts) != len(want) {
		t.Fatalf("got %d values and %d texts, want %d each: %+v", len(got), len(texts), len(want), got)
	}
	for i, w := range want {
		if got[i].Kind != w.kind {
			t.Errorf("warning %d: kind %q, want %q", i, got[i].Kind, w.kind)
		}
		if !slices.Equal(got[i].Tasks, w.tasks) {
			t.Errorf("warning %d (%s): tasks %q, want %q", i, w.kind, got[i].Tasks, w.tasks)
		}
		if got[i].Text != texts[i] {
			t.Errorf("warning %d (%s): text %q, want %q", i, w.kind, got[i].Text, texts[i])
		}
	}
}
