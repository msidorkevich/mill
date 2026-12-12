package store

import "testing"

func TestClaimOfRunRoleInsideMillKeepIsAliveAndTaskShowIsNotRun(t *testing.T) {
	const exe = "/usr/local/bin/mill"
	keep := exe + " keep --watch"
	// The pipeline's dependent restack labels its claim "run", also inside `mill keep`.
	c := NewClaimerFor("run", []string{exe, "keep", "--watch"})
	if c.Command != "keep" {
		t.Fatalf("claimer command = %q, want %q", c.Command, "keep")
	}
	if !runsClaimer(keep, exe, c.Command) {
		t.Errorf("runsClaimer(%q, %q, %q) = false, want the claim of the keeper alive", keep, exe, c.Command)
	}
	if runsClaimer("mill task show run", "mill", "run") {
		t.Errorf("runsClaimer(%q, %q, %q) = true, want `mill task show run` not counted as `mill run`", "mill task show run", "mill", "run")
	}
}
