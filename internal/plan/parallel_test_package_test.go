package plan

import (
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/taskspec"
)

func ptpPlan(aOwns, bOwns []string, bDeps ...string) Plan {
	return Plan{Goal: "g", Tasks: []taskspec.Spec{
		{ID: "a", Owns: aOwns},
		{ID: "b", Owns: bOwns, DependsOn: bDeps},
	}}
}

func TestParallelTestPackageWarnsForIndependentGoTasks(t *testing.T) {
	t.Parallel()
	p := ptpPlan([]string{"internal/foo/a.go", "internal/foo/a_test.go"}, []string{"internal/foo/b_test.go"})
	want := `tasks "a" and "b" can run in parallel and both own test files of package internal/foo; make one depend on the other`
	if got := p.ParallelTestPackageWarnings(); !slices.Equal(got, []string{want}) {
		t.Errorf("warnings = %q, want %q", got, want)
	}
	if got := p.WarningsFor("", Toolchain{}); !slices.Contains(got, want) {
		t.Errorf("WarningsFor = %q, want it to contain %q", got, want)
	}
}

func TestParallelTestPackageDependencyRemovesWarning(t *testing.T) {
	t.Parallel()
	p := ptpPlan([]string{"internal/foo/a_test.go"}, []string{"internal/foo/b_test.go"}, "a")
	if got := p.ParallelTestPackageWarnings(); len(got) != 0 {
		t.Errorf("warnings = %q, want none", got)
	}
	if got := p.WarningsFor("", Toolchain{}); len(got) != 0 {
		t.Errorf("WarningsFor = %q, want none", got)
	}
}

func TestParallelTestPackageWarnsForGradleModule(t *testing.T) {
	t.Parallel()
	p := ptpPlan([]string{"app/src/test/**"}, []string{"app/src/test/**"})
	want := `tasks "a" and "b" can run in parallel and both own test files of package app; make one depend on the other`
	if got := p.ParallelTestPackageWarnings(); !slices.Equal(got, []string{want}) {
		t.Errorf("warnings = %q, want %q", got, want)
	}
}

func TestParallelTestPackageIgnoresOtherPackagesAndWildcards(t *testing.T) {
	t.Parallel()
	for name, p := range map[string]Plan{
		"different go packages": ptpPlan([]string{"internal/foo/a_test.go"}, []string{"internal/bar/b_test.go"}),
		"different modules":     ptpPlan([]string{"app/src/test/**"}, []string{"lib/src/test/**"}),
		"non-test files":        ptpPlan([]string{"internal/foo/a.go"}, []string{"internal/foo/b.go"}),
		"wildcard directory":    ptpPlan([]string{"internal/*/a_test.go"}, []string{"internal/*/b_test.go"}),
		"wildcard module":       ptpPlan([]string{"*/src/test/**"}, []string{"*/src/test/**"}),
	} {
		if got := p.ParallelTestPackageWarnings(); len(got) != 0 {
			t.Errorf("%s: warnings = %q, want none", name, got)
		}
	}
}
