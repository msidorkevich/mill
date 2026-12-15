package cli

import (
	_ "embed"
	"encoding/json"
	"flag"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/doctor"
	"github.com/msidorkevich/mill/internal/jsondoc"
)

var update = flag.Bool("update", false, "rewrite golden files")

// jdGolden is the source path of the golden file pinning the field sets of the --json
// documents: -update writes it there.
var jdGolden = filepath.Join("testdata", "json-documents.golden")

// jdGoldenBytes is the golden file embedded at build time: the comparison reads it, not the disk.
//
//go:embed testdata/json-documents.golden
var jdGoldenBytes []byte

func TestJSONDocumentFields(t *testing.T) {
	var lines []string
	for _, d := range pinnedJSONDocuments() {
		lines = append(lines, jsondoc.Fields(d.Schema, d.Doc)...)
	}
	jsondoc.CompareGolden(t, jdGolden, jdGoldenBytes, lines, *update)
}

// pinnedJSONDocuments is every --json document the golden pins: jsonDocuments and the
// mill review comments list.
func pinnedJSONDocuments() []jsonDocument {
	return append(jsonDocuments(), jsonDocument{schemaPRCommentsList, prCommentsListDoc{}})
}

// jdSchema decodes the top-level "schema" field of a --json document.
func jdSchema(t *testing.T, args []string, r result) string {
	t.Helper()
	if r.code != ExitOK {
		t.Fatalf("%v: %+v", args, r)
	}
	var doc struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("%v: stdout is not one JSON document: %v\n%s", args, err, r.stdout)
	}
	return doc.Schema
}

func TestEveryJSONCommandPrintsItsSchema(t *testing.T) {
	t.Parallel()
	// Goal g1 is planned, goal g2's tasks a and b are verified, and the repo has a remote.
	root := keepRepo(t, "true")
	cases := []struct {
		args   []string
		schema string
	}{
		{[]string{"task", "show", "g2/a", "--json"}, schemaTask},
		{[]string{"task", "list", "--json"}, schemaTaskList},
		{[]string{"plan", "show", "g1", "--json"}, schemaPlan},
		{[]string{"goal", "list", "--json"}, schemaGoalList},
		{[]string{"goal", "show", "g1", "--json"}, schemaGoal},
		{[]string{"sync", "--json"}, schemaSync},
		{[]string{"review", "--json"}, schemaReviewList},
		{[]string{"review", "show", "g2/a", "--json"}, schemaReview},
		{[]string{"doctor", "--json"}, schemaDoctor},
		{[]string{"stats", "models", "--json"}, schemaStatsModels},
		{[]string{"stats", "goals", "--json"}, schemaStatsGoals},
		{[]string{"stats", "ops", "--json"}, schemaStatsOps},
		{[]string{"stats", "ops", "--goal", "g1", "--json"}, schemaStatsOps},
		{[]string{"review", "waves", "--json"}, schemaReviewWaves},
		{[]string{"needs", "--json"}, schemaNeeds},
		{[]string{"gc", "--dry-run", "--json"}, schemaGC},
		{[]string{"events", "--json"}, schemaEvent},
		{[]string{"review", "comments", "g2/a", "--json"}, schemaPRCommentsList},
		{[]string{"keep", "--json"}, schemaKeep}, // last: it may change the tasks' state
	}
	if len(cases) != len(pinnedJSONDocuments()) {
		t.Fatalf("%d commands checked, %d documents declared: add the new document's command here", len(cases), len(pinnedJSONDocuments()))
	}
	for _, c := range cases {
		var d *doctor.Options
		if c.args[0] == "doctor" {
			d = tools(machine) // simulated git and agent CLIs, as TestDoctorJSON does
		}
		r := run(t, root, d, c.args...)
		if c.args[0] == "events" {
			// One document per line: check the first.
			r.stdout, _, _ = strings.Cut(r.stdout, "\n")
		}
		if got := jdSchema(t, c.args, r); got != c.schema {
			t.Errorf("%v: schema = %q, want %q", c.args, got, c.schema)
		}
	}
}
