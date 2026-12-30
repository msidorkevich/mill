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

func TestConflictRecognisesBaseAndOwnChangeConflicts(t *testing.T) {
	t.Parallel()
	o, _ := conflictHintFixture(t, "g1/a")
	conflictHintMoveMain(t, o.Paths.Root)
	_, baseErr := Publish(context.Background(), o)
	if !Conflict(fmt.Errorf("publish: %w", baseErr)) {
		t.Errorf("Conflict(%v) = false, want true for a conflict with the base", baseErr)
	}

	f := pocStack(t, "merged", "parent\nother\n")
	_, ownErr := Publish(context.Background(), f.o)
	if !strings.Contains(fmt.Sprint(ownErr), "the own change of") || !Conflict(ownErr) {
		t.Errorf("Conflict(%v) = false, want true for a conflict of the own change", ownErr)
	}
}

func TestConflictIgnoresOtherErrors(t *testing.T) {
	t.Parallel()
	for _, err := range []error{nil, errors.New("boom"), refuse(ruleGate, "red"), refuse(ruleParent, "waits")} {
		if Conflict(err) {
			t.Errorf("Conflict(%v) = true, want false", err)
		}
	}
}
