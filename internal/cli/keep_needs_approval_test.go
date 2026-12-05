package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/keeper"
)

func TestKeepSummaryListsTasksThatNeedApprovalAgain(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	printKeep(&out, &keeper.Result{Fixed: []string{"g1/a", "g1/b"}, NeedsApproval: []string{"g1/a"}}, keeper.CombinedResult{})
	got := out.String()
	want := "Needs approval:\n  g1/a  the fixer changed files; approve it again with `mill review approve g1/a`\n"
	if !strings.Contains(got, want) {
		t.Fatalf("summary lacks %q:\n%s", want, got)
	}
	if strings.Contains(got, "g1/b  the fixer") {
		t.Errorf("summary lists g1/b under Needs approval:\n%s", got)
	}
}

func TestKeepSummaryOmitsNeedsApprovalWhenNoneNeedIt(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	printKeep(&out, &keeper.Result{Fixed: []string{"g1/a"}}, keeper.CombinedResult{})
	if strings.Contains(out.String(), "Needs approval") {
		t.Errorf("summary has a Needs approval section without such tasks:\n%s", out.String())
	}
}

func TestKeepJSONHasEmptyNeedsApprovalList(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	r := run(t, root, nil, "keep", "--json")
	if r.code != ExitOK {
		t.Fatalf("keep --json: %+v", r)
	}
	var doc struct {
		Keeper struct {
			NeedsApproval json.RawMessage `json:"needs_approval"`
		} `json:"keeper"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if v := strings.Join(strings.Fields(string(doc.Keeper.NeedsApproval)), ""); v != "[]" {
		t.Errorf("keeper.needs_approval = %s, want []\n%s", doc.Keeper.NeedsApproval, r.stdout)
	}
}

func TestKeepJSONHasQueuePublishedAndWaitingLists(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	r := run(t, root, nil, "keep", "--json")
	if r.code != ExitOK {
		t.Fatalf("keep --json: %+v", r)
	}
	var doc struct {
		Keeper struct {
			Queue struct {
				Published []json.RawMessage `json:"published"`
				Waiting   []json.RawMessage `json:"waiting"`
			} `json:"queue"`
		} `json:"keeper"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if doc.Keeper.Queue.Published == nil || doc.Keeper.Queue.Waiting == nil {
		t.Errorf("keeper.queue lacks the published or waiting list:\n%s", r.stdout)
	}
}
