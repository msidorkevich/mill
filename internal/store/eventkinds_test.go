package store

import (
	_ "embed"
	"flag"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/jsondoc"
)

var kindsUpdate = flag.Bool("update", false, "rewrite golden files")

// kindsGolden is the source path of the golden file pinning every event kind's scope, status
// flag and data fields: -update writes it there.
var kindsGolden = filepath.Join("testdata", "event-kinds.golden")

// kindsGoldenBytes is the golden file embedded at build time: the comparison reads it, not the disk.
//
//go:embed testdata/event-kinds.golden
var kindsGoldenBytes []byte

func TestEventKindFields(t *testing.T) {
	var lines []string
	seen := map[string]bool{}
	for _, k := range EventKinds() {
		if seen[k.Kind] {
			t.Errorf("event kind %s is declared twice in eventkinds.go", k.Kind)
		}
		seen[k.Kind] = true
		if k.Scope != "goal" && k.Scope != "task" && k.Scope != "none" {
			t.Errorf("event kind %s has scope %q; want goal, task or none", k.Kind, k.Scope)
		}
		if got, ok := LookupEventKind(k.Kind); !ok || got.Kind != k.Kind {
			t.Errorf("LookupEventKind(%q) = %+v, %t; want the declared kind", k.Kind, got, ok)
		}
		lines = append(lines, fmt.Sprintf("%s kind=%s scope=%s status=%t", EventSchema, k.Kind, k.Scope, k.Status))
		lines = append(lines, jsondoc.Fields(EventSchema+" "+k.Kind, k.Data)...)
	}
	for _, k := range []string{"task-status", "task-recovered", "task-dropped", "task-created", "task-added",
		"goal-status", "goal-created", "goal-deleted"} {
		if d, ok := LookupEventKind(k); !ok || !d.Status {
			t.Errorf("event kind %s must be declared as a status kind", k)
		}
	}
	jsondoc.CompareGolden(t, kindsGolden, kindsGoldenBytes, lines, *kindsUpdate)
}
