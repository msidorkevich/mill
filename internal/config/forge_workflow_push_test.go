package config

import (
	"strings"
	"testing"
)

func TestForgeWorkflowPushDefaultsToUnknown(t *testing.T) {
	t.Parallel()
	if got := Default().ForgeWorkflowPush; got != "unknown" {
		t.Fatalf("Default().ForgeWorkflowPush = %q, want %q", got, "unknown")
	}
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ForgeWorkflowPush != "unknown" {
		t.Fatalf("config without forge_workflow_push: ForgeWorkflowPush = %q, want %q", cfg.ForgeWorkflowPush, "unknown")
	}
}

func TestForgeWorkflowPushYesAndNoLoadAsGiven(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"yes", "no", "unknown"} {
		cfg, err := Parse("forge_workflow_push = \"" + value + "\"")
		if err != nil {
			t.Fatalf("forge_workflow_push = %q: Parse: %v", value, err)
		}
		if cfg.ForgeWorkflowPush != value {
			t.Fatalf("forge_workflow_push = %q loaded as %q", value, cfg.ForgeWorkflowPush)
		}
	}
}

func TestForgeWorkflowPushOtherValuesFailLoad(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"maybe", "Yes", "", "true"} {
		_, err := Parse("forge_workflow_push = \"" + value + "\"")
		if err == nil {
			t.Fatalf("forge_workflow_push = %q loaded, want an error", value)
		}
		msg := err.Error()
		for _, want := range []string{"forge_workflow_push", "yes", "no", "unknown"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("forge_workflow_push = %q: error %q does not contain %q", value, msg, want)
			}
		}
	}
}
