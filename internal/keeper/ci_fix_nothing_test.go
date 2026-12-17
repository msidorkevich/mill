package keeper

import "testing"

// fixNothingEvents are the data of the events of g1/a of the given kind.
func fixNothingEvents(t *testing.T, e *ciFixEnv, kind string) []map[string]any {
	t.Helper()
	return cbmEvents(t, e, taskID, kind)
}
