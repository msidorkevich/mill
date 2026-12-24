package cli

import (
	"strings"
	"testing"
)

func TestNeedsBaseConflictPrintsConflictAndCommand(t *testing.T) {
	t.Parallel()
	root, bare := chainPublished(t, true)
	baseConflictCLIMoveBase(t, bare)
	if r := run(t, root, nil, "sync"); r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	needsSafe(t, root, "g2/a")
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	if !strings.Contains(r.stdout, "conflicts with main in a.txt; rebase it") {
		t.Errorf("needs output lacks the conflict:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, "mill keep") {
		t.Errorf("needs output lacks `mill keep`:\n%s", r.stdout)
	}
}

func TestNeedsBaseConflictSilentWithoutConflict(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, true)
	r := run(t, root, nil, "needs")
	if r.code != ExitOK || strings.Contains(r.stdout, "conflicts with") {
		t.Fatalf("needs: %+v", r)
	}
}
