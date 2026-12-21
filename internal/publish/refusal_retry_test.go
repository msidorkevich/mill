package publish

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestRefusalRetryNamesGoalRetryForTaskOfGoal: a base-moved refusal of a task of a goal tells the
// operator to retry the goal's blocked work or the task itself, not to run sync or keep.
func TestRefusalRetryNamesGoalRetryForTaskOfGoal(t *testing.T) {
	t.Parallel()
	o, _, _ := fixture(t)
	ctx := context.Background()
	br, err := o.Store.GetBranch(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	base := git(t, o.Paths.Root, "rev-parse", "main")

	err = checkOwnPaths(ctx, o.Paths.Root, "g1/t1", br.StartSHA, br.HeadSHA, base, base)
	if !BaseMovedRefusal(err) {
		t.Fatalf("checkOwnPaths = %v, want a base-moved refusal", err)
	}
	msg := err.Error()
	for _, want := range []string{"mill run g1 --retry-blocked", "mill task retry g1/t1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal lacks %q:\n%s", want, msg)
		}
	}
	for _, bad := range []string{"then publish again", "mill sync", "mill keep"} {
		if strings.Contains(msg, bad) {
			t.Errorf("refusal still says %q:\n%s", bad, msg)
		}
	}
}

// TestRefusalRetryTaskWithoutGoalOnlyTaskRetry: a task without a goal is told only the task's retry.
func TestRefusalRetryTaskWithoutGoalOnlyTaskRetry(t *testing.T) {
	t.Parallel()
	o, _, _ := fixture(t)
	ctx := context.Background()
	br, err := o.Store.GetBranch(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	base := git(t, o.Paths.Root, "rev-parse", "main")

	err = checkOwnPaths(ctx, o.Paths.Root, "t1", br.StartSHA, br.HeadSHA, base, base)
	if !BaseMovedRefusal(err) {
		t.Fatalf("checkOwnPaths = %v, want a base-moved refusal", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "to retry now run mill task retry t1") {
		t.Errorf("refusal lacks the task retry:\n%s", msg)
	}
	if strings.Contains(msg, "mill run") || strings.Contains(msg, "--retry-blocked") {
		t.Errorf("task without a goal is told a goal retry:\n%s", msg)
	}
}

// TestRefusalRetryGatedTreeRefusalNamesRetry: the refusal for a tree that differs from the gated
// head outside the parent's change names the retry too.
func TestRefusalRetryGatedTreeRefusalNamesRetry(t *testing.T) {
	t.Parallel()
	f := newLandedDepStack(t, false)
	ctx := context.Background()

	_, err := Publish(ctx, f.o)
	if !BaseMovedRefusal(err) {
		t.Fatalf("publish of c = %v, want a base-moved refusal", err)
	}
	msg := err.Error()
	if want := "to retry now run mill run g1 --retry-blocked (or mill task retry " + f.c.TaskID + ")"; !strings.Contains(msg, want) {
		t.Errorf("refusal lacks %q:\n%s", want, msg)
	}
	if strings.Contains(msg, "then publish again") {
		t.Errorf("refusal still says then publish again:\n%s", msg)
	}
}

// TestRefusalRetryBaseMovedRefusalOnlyForOwnPaths: BaseMovedRefusal is true for the own-paths
// refusal, wrapped or not, and false for other refusals and plain errors.
func TestRefusalRetryBaseMovedRefusalOnlyForOwnPaths(t *testing.T) {
	t.Parallel()
	own := refuse(ruleOwnPaths, "x")
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"own paths", own, true},
		{"wrapped own paths", fmt.Errorf("publish: %w", own), true},
		{"dependency rule", refuse(ruleParent, "x"), false},
		{"gate rule", refuse(ruleGate, "x"), false},
		{"conflict rule", refuse(ruleConflict, "x"), false},
		{"plain error", errors.New("x"), false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := BaseMovedRefusal(c.err); got != c.want {
			t.Errorf("%s: BaseMovedRefusal = %v, want %v", c.name, got, c.want)
		}
	}
}
