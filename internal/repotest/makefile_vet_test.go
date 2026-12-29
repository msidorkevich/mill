package repotest

import (
	"strings"
	"testing"
)

// The two darwin vets the Makefile runs, with and without the e2e build tag.
const (
	darwinVet    = "GOOS=darwin CGO_ENABLED=0 go vet ./..."
	darwinVetE2E = "GOOS=darwin CGO_ENABLED=0 go vet -tags e2e ./..."
)

func TestMakeVetDarwinVetsWithAndWithoutTheE2ETag(t *testing.T) {
	out := mkDryRun(t, "vet-darwin")
	for _, want := range []string{darwinVet, darwinVetE2E} {
		if !strings.Contains(out, want) {
			t.Errorf("make vet-darwin does not run %q:\n%s", want, out)
		}
	}
}

func TestMakeCheckAndCIRunTheDarwinVet(t *testing.T) {
	for _, target := range []string{"check", "ci"} {
		out := mkDryRun(t, target, "GOTESTFLAGS=-count=1")
		for _, want := range []string{darwinVet, darwinVetE2E} {
			if !strings.Contains(out, want) {
				t.Errorf("make %s does not run %q:\n%s", target, want, out)
			}
		}
	}
}
