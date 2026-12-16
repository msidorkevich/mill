package repotest

import (
	"os"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
)

func TestParseExampleValidatesCleanly(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../docs/examples/plan-todos.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Tasks) == 0 {
		t.Fatal("no tasks")
	}
	if err := p.Validate(plan.Options{}); err != nil {
		t.Fatalf("example should validate: %v", err)
	}
}

func TestComplexityExampleCarriesComplexityOnEveryTask(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../docs/examples/plan-todos.json")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), `"complexity":`); n != strings.Count(string(data), `"size":`) {
		t.Fatalf("complexity on %d tasks, size on %d", n, strings.Count(string(data), `"size":`))
	}
}
