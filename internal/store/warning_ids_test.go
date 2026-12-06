package store

import (
	"slices"
	"testing"
)

func TestWarningTaskIDsReadsParallelTestPackageWarning(t *testing.T) {
	t.Parallel()
	w := `tasks "a-1" and "b-2" can run in parallel and both own test files of package internal/foo; make one depend on the other`
	if got := warningTaskIDs(w); !slices.Equal(got, []string{"a-1", "b-2"}) {
		t.Errorf("warningTaskIDs = %q, want [a-1 b-2]", got)
	}
}
