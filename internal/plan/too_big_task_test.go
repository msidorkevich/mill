package plan

import (
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/taskspec"
)

func tooBigTask(id, size, complexity string, acceptance int) taskspec.Spec {
	s := task(id)
	s.Size = size
	s.Complexity = complexity
	s.Acceptance = nil
	for range acceptance {
		s.Acceptance = append(s.Acceptance, "it works")
	}
	return s
}

func TestTooBigTaskWarnsForSizeMComplexityHigh(t *testing.T) {
	t.Parallel()
	p := mk(tooBigTask("x", "M", "high", 1))
	want := `task "x" is too big (size M with complexity high): split it into smaller tasks of one concern each`
	if got := p.TooBigTaskWarnings(); !slices.Equal(got, []string{want}) {
		t.Errorf("warnings = %q, want %q", got, want)
	}
	vs := p.TooBigTaskWarningValues()
	if len(vs) != 1 || vs[0].Kind != TooBigTask || !slices.Equal(vs[0].Tasks, []string{"x"}) {
		t.Errorf("values = %+v, want one too-big-task warning for x", vs)
	}
}

func TestTooBigTaskWarnsForMoreThanSixAcceptanceItems(t *testing.T) {
	t.Parallel()
	p := mk(tooBigTask("x", "S", "medium", 7), tooBigTask("y", "M", "high", 8))
	got := p.TooBigTaskWarnings()
	want := []string{
		`task "x" is too big (7 acceptance items, more than 6): split it into smaller tasks of one concern each`,
		`task "y" is too big (size M with complexity high; 8 acceptance items, more than 6): split it into smaller tasks of one concern each`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("warnings = %q, want %q", got, want)
	}
}

func TestTooBigTaskNotWarnedForSHighOrMMediumWithSixItems(t *testing.T) {
	t.Parallel()
	p := mk(tooBigTask("a", "S", "high", 1), tooBigTask("b", "M", "medium", 6))
	if got := p.TooBigTaskWarnings(); len(got) != 0 {
		t.Errorf("warnings = %q, want none", got)
	}
}

func TestTooBigTaskIsPartOfWarningsFor(t *testing.T) {
	t.Parallel()
	p := mk(tooBigTask("x", "M", "high", 7))
	texts := p.WarningsFor("", Toolchain{})
	values := p.WarningValuesFor("", Toolchain{})
	if len(texts) != 1 || !strings.Contains(texts[0], `task "x" is too big`) {
		t.Fatalf("WarningsFor = %q, want the too-big warning", texts)
	}
	if len(values) != 1 || values[0].Kind != TooBigTask || values[0].Text != texts[0] {
		t.Errorf("WarningValuesFor = %+v, want the same warning as WarningsFor", values)
	}
}
