package keeper

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"
)

// The keep result's JSON keys are what `mill keep --json` readers rely on.
func TestPassResultJSONFieldsAreStable(t *testing.T) {
	b, err := json.Marshal(Result{})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	var got []string
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	want := []string{"blocked", "busy", "ci", "fixed", "hook_retries", "needs_approval", "needs_republish", "queue",
		"rebased", "republished", "resolved_agent", "resolved_rerere", "skipped", "sync"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Result JSON keys = %v, want %v", got, want)
	}
}
