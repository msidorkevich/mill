package plan

import (
	"fmt"
	"strings"
	"testing"
)

func maxTasksPlan(n int) Plan {
	p := Plan{Goal: "g"}
	for i := range n {
		p.Tasks = append(p.Tasks, task(fmt.Sprintf("t%d", i)))
	}
	return p
}

func TestValidateAllowsTwentyTasksByDefault(t *testing.T) {
	t.Parallel()
	if err := maxTasksPlan(20).Validate(Options{}); err != nil {
		t.Fatalf("20 tasks should be valid by default: %v", err)
	}
}

func TestValidateRejectsTwentyOneTasksByDefault(t *testing.T) {
	t.Parallel()
	err := maxTasksPlan(21).Validate(Options{})
	if err == nil {
		t.Fatal("21 tasks should be rejected by default")
	}
	for _, want := range []string{"21 tasks", "at most 20"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in: %v", want, err)
		}
	}
}
