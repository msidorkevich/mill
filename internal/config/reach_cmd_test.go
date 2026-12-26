package config

import (
	"slices"
	"testing"
)

func TestReachCmdIsAcceptedAndEmptyByDefault(t *testing.T) {
	if !slices.Contains(AcceptedKeys(), "ci_reach_cmd") {
		t.Fatal("AcceptedKeys() does not list ci_reach_cmd")
	}
	if got := Default().CIReachCmd; got != "" {
		t.Fatalf("default ci_reach_cmd = %q, want empty", got)
	}
	c, err := Parse(`ci_reach_cmd = "sh scripts/gate-pkgs.sh"`)
	if err != nil {
		t.Fatal(err)
	}
	if c.CIReachCmd != "sh scripts/gate-pkgs.sh" {
		t.Fatalf("ci_reach_cmd = %q", c.CIReachCmd)
	}
}
