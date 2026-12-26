//go:build e2e

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/syncer"
)

// snpChain is goal g2 (b stacked on a) published with hooks that print the URL in <dir>/url,
// with g2/a merged on the forge so the next sync restacks and republishes g2/b.
func snpChain(t *testing.T) (root, dir string) {
	t.Helper()
	dir = t.TempDir()
	snpSetURL(t, dir, "https://example.test/pr/1")
	script := "cat '" + filepath.Join(dir, "url") + "'"
	root = goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "publish_stacked = true\non_publish = '''"+script+"'''\non_update = '''"+script+"'''\nhook_timeout = \""+runwHookTimeout+"\"\n")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, chainPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	if r := groupBRun(t, root, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	bare := addRemote(t, root)
	approve(t, root, "g2/a")
	approve(t, root, "g2/b")
	mergeReview(t, forge(t, bare), "g2/a")
	return root, dir
}

func snpSetURL(t *testing.T, dir, url string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "url"), []byte(url+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// snpRepublished decodes the republished entries of a `mill sync --json` document.
func snpRepublished(t *testing.T, stdout string) []syncer.Republished {
	t.Helper()
	var doc struct {
		Republished []syncer.Republished `json:"republished"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, stdout)
	}
	return doc.Republished
}

func TestSyncOutputNamesNewPullRequest(t *testing.T) {
	t.Parallel()
	root, dir := snpChain(t)
	snpSetURL(t, dir, "https://example.test/pr/2")
	r := run(t, root, nil, "sync")
	if r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	for _, want := range []string{
		"Republished:",
		"g2/b  review/g2/b at ",
		"  new pull request https://example.test/pr/2 (was https://example.test/pr/1)\n",
		"; the hook opened a new pull request https://example.test/pr/2 (was https://example.test/pr/1)",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output missing %q:\n%s", want, r.stdout)
		}
	}
}

func TestSyncJSONCarriesNewPullRequestOnlyWhenItChanged(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, url, wantPR, wantPrev string
	}{
		{"changed", "https://example.test/pr/2", "https://example.test/pr/2", "https://example.test/pr/1"},
		{"unchanged", "https://example.test/pr/1", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, dir := snpChain(t)
			snpSetURL(t, dir, c.url)
			r := run(t, root, nil, "sync", "--json")
			if r.code != ExitOK {
				t.Fatalf("sync --json: %+v", r)
			}
			rps := snpRepublished(t, r.stdout)
			if len(rps) != 1 || rps[0].TaskID != "g2/b" || rps[0].PRURL != c.wantPR || rps[0].PrevPRURL != c.wantPrev {
				t.Errorf("republished = %+v, want pr_url %q prev_pr_url %q", rps, c.wantPR, c.wantPrev)
			}
			if c.wantPR == "" && (strings.Contains(r.stdout, `"pr_url"`) || strings.Contains(r.stdout, `"prev_pr_url"`)) {
				t.Errorf("JSON carries pull request fields for an unchanged URL:\n%s", r.stdout)
			}
		})
	}
}

func TestSyncOutputPlainWhenPullRequestUnchanged(t *testing.T) {
	t.Parallel()
	root, _ := snpChain(t)
	r := run(t, root, nil, "sync")
	if r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	if !strings.Contains(r.stdout, "Republished:") || !strings.Contains(r.stdout, "g2/b  review/g2/b") || strings.Contains(r.stdout, "new pull request") {
		t.Errorf("output is not the plain republished section:\n%s", r.stdout)
	}
}

func TestKeepSummaryNamesNewPullRequest(t *testing.T) {
	t.Parallel()
	res := &keeper.Result{Republished: []syncer.Republished{
		{TaskID: "g1/a", Ref: "review/g1/a", SHA: "0123456789abcdef", PRURL: "https://example.test/pr/2", PrevPRURL: "https://example.test/pr/1"},
		{TaskID: "g1/b", Ref: "review/g1/b", SHA: "fedcba9876543210"},
	}}
	var out bytes.Buffer
	printKeep(&out, res, keeper.CombinedResult{})
	s := out.String()
	for _, want := range []string{
		"g1/a  review/g1/a at 0123456789  new pull request https://example.test/pr/2 (was https://example.test/pr/1)\n",
		"g1/b  review/g1/b at fedcba9876\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("keep summary missing %q:\n%s", want, s)
		}
	}
}
