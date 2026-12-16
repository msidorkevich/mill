package publish

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestBaseConflictRecognisesConflictWithBaseBranch(t *testing.T) {
	t.Parallel()
	o, _ := conflictHintFixture(t, "g1/a")
	conflictHintMoveMain(t, o.Paths.Root)

	_, err := Publish(context.Background(), o)
	what, ok := BaseConflict(fmt.Errorf("publish: %w", err))
	if want := "mill/g1-a conflicts with origin/main in x.txt"; !ok || what != want {
		t.Errorf("BaseConflict(%v) = %q, %v; want %q, true", err, what, ok, want)
	}
	if RedGate(err) {
		t.Errorf("RedGate(%v) = true, want false", err)
	}
}

func TestBaseConflictIgnoresOwnChangeConflict(t *testing.T) {
	t.Parallel()
	f := pocStack(t, "merged", "parent\nother\n")

	_, err := Publish(context.Background(), f.o)
	var re *RefusedError
	if !errors.As(err, &re) || re.Rule != ruleConflict || !strings.Contains(err.Error(), "the own change of") {
		t.Fatalf("publish error = %v, want an own-change conflict refusal", err)
	}
	if what, ok := BaseConflict(err); ok || what != "" {
		t.Errorf("BaseConflict(%v) = %q, %v; want \"\", false", err, what, ok)
	}
}

func TestBaseConflictIgnoresOtherErrors(t *testing.T) {
	t.Parallel()
	for _, err := range []error{nil, errors.New("boom"), refuse(ruleGate, "red"), refuse(ruleParent, "waits")} {
		if what, ok := BaseConflict(err); ok || what != "" {
			t.Errorf("BaseConflict(%v) = %q, %v; want \"\", false", err, what, ok)
		}
	}
}
