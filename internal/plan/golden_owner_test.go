package plan

import (
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/taskspec"
)

const goldenGlob = "internal/cli/testdata/json-documents.golden"

func goldenPlan(aOwns, bOwns []string, aDeps ...string) Plan {
	return Plan{Goal: "g", Tasks: []taskspec.Spec{
		{ID: "a", Owns: aOwns, DependsOn: aDeps},
		{ID: "b", Owns: bOwns},
	}}
}

func TestGoldenOwnerWarnsWhenDependingOnPackageChanger(t *testing.T) {
	t.Parallel()
	p := goldenPlan([]string{goldenGlob}, []string{"internal/cli/documents.go"}, "b")
	want := `task "a" owns ` + goldenGlob + `, which pins the output of package internal/cli, but depends on task "b" that changes internal/cli; give ` + goldenGlob + ` to "b"`
	if got := p.GoldenOwnerWarnings(); !slices.Equal(got, []string{want}) {
		t.Errorf("warnings = %q, want %q", got, want)
	}
	vs := p.WarningValuesFor("", Toolchain{})
	n := 0
	for _, v := range vs {
		if v.Kind == GoldenOwner {
			n++
			if !slices.Equal(v.Tasks, []string{"a", "b"}) || v.Text != want {
				t.Errorf("warning = %+v", v)
			}
		}
	}
	if n != 1 {
		t.Errorf("WarningValuesFor has %d golden-owner warnings, want 1: %+v", n, vs)
	}
}

func TestGoldenOwnerWarnsForTransitiveDependencyAndRecursiveGlob(t *testing.T) {
	t.Parallel()
	p := Plan{Goal: "g", Tasks: []taskspec.Spec{
		{ID: "a", Owns: []string{"internal/cli/out.golden"}, DependsOn: []string{"m"}},
		{ID: "m", DependsOn: []string{"b"}},
		{ID: "b", Owns: []string{"internal/**/*.go"}},
	}}
	if got := p.GoldenOwnerWarningValues(); len(got) != 1 || !slices.Equal(got[0].Tasks, []string{"a", "b"}) {
		t.Errorf("warnings = %+v, want one for a and b", got)
	}
}

func TestGoldenOwnerNoWarningWhenChangerOwnsGolden(t *testing.T) {
	t.Parallel()
	p := goldenPlan([]string{goldenGlob}, []string{"internal/cli/documents.go", goldenGlob}, "b")
	if got := p.GoldenOwnerWarnings(); len(got) != 0 {
		t.Errorf("warnings = %q, want none", got)
	}
	p = goldenPlan([]string{"internal/cli/documents.go"}, []string{goldenGlob}, "b")
	if got := p.GoldenOwnerWarnings(); len(got) != 0 {
		t.Errorf("warnings = %q, want none for a source owner depending on a golden owner", got)
	}
}

func TestGoldenOwnerNoWarningWithoutDependency(t *testing.T) {
	t.Parallel()
	p := goldenPlan([]string{goldenGlob}, []string{"internal/cli/documents.go"})
	if got := p.GoldenOwnerWarnings(); len(got) != 0 {
		t.Errorf("warnings = %q, want none", got)
	}
}

func TestGoldenOwnerNoWarningForTestsOrOtherPackage(t *testing.T) {
	t.Parallel()
	for _, owns := range [][]string{
		{"internal/cli/documents_test.go"},
		{"internal/cli/testdata/other.txt"},
		{"internal/other/documents.go"},
		{"internal/cli/sub/documents.go"},
	} {
		p := goldenPlan([]string{goldenGlob}, owns, "b")
		if got := p.GoldenOwnerWarnings(); len(got) != 0 {
			t.Errorf("owns %q: warnings = %q, want none", owns, got)
		}
	}
}
