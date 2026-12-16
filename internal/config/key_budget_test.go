package config

import (
	"slices"
	"testing"
)

func TestAcceptedKeysListNoRemovedKeys(t *testing.T) {
	keys := AcceptedKeys()
	for _, k := range removedKeys {
		if slices.Contains(keys, k.key) {
			t.Errorf("AcceptedKeys() lists removed key %s", k.key)
		}
	}
	for _, want := range []string{"check_cmd", "broad_checks[].pattern", "rerun.match", "runner.roles.<role>",
		"runner.codex.add_dirs", "models.<size>.<complexity>", "budget.size.<size>.attempt.usd", "prices.<model>.cache_read", "gate_max_load"} {
		if !slices.Contains(keys, want) {
			t.Errorf("AcceptedKeys() does not list %s: %v", want, keys)
		}
	}
}
