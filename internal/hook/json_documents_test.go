package hook_test

import (
	_ "embed"
	"flag"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/jsondoc"
)

var update = flag.Bool("update", false, "rewrite testdata/json-documents.golden with the current JSON document field sets")

// jsonDocumentsGolden is the golden file embedded at build time: the comparison reads it, not the disk.
//
//go:embed testdata/json-documents.golden
var jsonDocumentsGolden []byte

// TestJSONDocumentFields pins the field sets of the versioned hook documents: a change
// needs a new schema version, or, when compatible, a regenerated golden file.
func TestJSONDocumentFields(t *testing.T) {
	var lines []string
	lines = append(lines, jsondoc.Fields(hook.Schema, hook.Document{})...)
	lines = append(lines, jsondoc.Fields(hook.StatusSchema, hook.Status{})...)
	lines = append(lines, jsondoc.Fields(hook.ForgeQuerySchema, hook.ForgeQuery{})...)
	lines = append(lines, jsondoc.Fields(hook.PRStateSchema, hook.PRStateDocument{})...)
	lines = append(lines, jsondoc.Fields(hook.PRListSchema, hook.PRListDocument{})...)
	lines = append(lines, jsondoc.Fields(hook.PRCommentsSchema, hook.PRCommentsDocument{})...)
	jsondoc.CompareGolden(t, filepath.Join("testdata", "json-documents.golden"), jsonDocumentsGolden, lines, *update)
}
