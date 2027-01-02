package needs

import "testing"

func okFacts() MergeFacts {
	return MergeFacts{Open: true, TargetBranch: "main", BaseBranch: "main", DraftKnown: true,
		CIState: "success", CISha: "0123456789abcdef", PublishedSha: "0123456789abcdef",
		TaskStatus: "ci-green", Mergeable: "mergeable"}
}

func TestMergeWaitDecidesFirstUnmetRule(t *testing.T) {
	tests := []struct {
		name string
		mod  func(*MergeFacts)
		want string
	}{
		{"all met", func(f *MergeFacts) {}, ""},
		{"parent", func(f *MergeFacts) { f.Unlanded = []UnlandedDep{{"g1/a", "#12"}} }, "waiting: parent g1/a (#12) to land"},
		{"ci fixer", func(f *MergeFacts) { f.CIFixActive = true }, "waiting: CI fixer"},
		{"older head", func(f *MergeFacts) { f.CISha = "aaaaaaaaaaaa" }, "waiting: CI running at 01234567"},
		{"not final", func(f *MergeFacts) { f.CIState = "pending" }, "waiting: CI running at 01234567"},
		{"status not ci-green", func(f *MergeFacts) { f.TaskStatus = "published" }, "waiting: CI running at 01234567"},
		{"status mergeable", func(f *MergeFacts) { f.TaskStatus = "mergeable" }, ""},
		{"failed", func(f *MergeFacts) { f.CIState = "failure" }, "waiting: CI red at 01234567: checks; the keeper's CI fixer takes it"},
		{"red with checks", func(f *MergeFacts) {
			f.CIState, f.RedSHA, f.RedChecks = "failure", f.PublishedSha, []string{"unit"}
		}, "waiting: CI red at 01234567: unit; the keeper's CI fixer takes it"},
		{"red with many checks", func(f *MergeFacts) {
			f.CIState, f.RedSHA, f.RedChecks = "failure", f.PublishedSha, []string{"a", "b", "c", "d", "e"}
		}, "waiting: CI red at 01234567: a, b, c +2 more; the keeper's CI fixer takes it"},
		{"red with fix running", func(f *MergeFacts) {
			f.CIState, f.RedSHA, f.RedChecks, f.CIFixActive = "failure", f.PublishedSha, []string{"unit"}, true
		}, "waiting: CI red at 01234567: unit; CI fix running for unit"},
		{"red with fix failed", func(f *MergeFacts) {
			f.CIState, f.RedSHA, f.RedChecks, f.CIFixFailed = "failure", f.PublishedSha, []string{"unit"}, "agent gave up"
		}, "waiting: CI red at 01234567: unit; CI fix failed: agent gave up"},
		{"red re-tested on the new base", func(f *MergeFacts) {
			f.CIState, f.CISha, f.RedSHA, f.RedChecks = "failure", "aaaaaaaaaaaa", "aaaaaaaaaaaa", []string{"unit"}
			f.StaleBaseRerun, f.StaleTarget = true, "bbbbbbbbbbbb"
		}, "waiting: CI red at aaaaaaaa: unit; re-testing on the new main (bbbbbbbb) at 01234567"},
		{"draft", func(f *MergeFacts) { f.Draft = true }, "waiting: still a draft"},
		{"draft unknown", func(f *MergeFacts) { f.DraftKnown = false }, "waiting: draft state unknown"},
		{"conflicting", func(f *MergeFacts) { f.Mergeable = "conflicting" }, "waiting: forge reports conflicting"},
		{"mergeable unknown", func(f *MergeFacts) { f.Mergeable = "" }, "waiting: forge has not reported mergeable"},
		{"not open", func(f *MergeFacts) { f.Open = false }, "waiting: PR is not open"},
		{"other target", func(f *MergeFacts) { f.TargetBranch = "feature" }, "waiting: PR targets feature, not main"},
		{"parent before fixer and ci", func(f *MergeFacts) {
			f.Unlanded = []UnlandedDep{{"g1/a", "#12"}}
			f.CIFixActive = true
			f.CIState = "failure"
		}, "waiting: parent g1/a (#12) to land"},
		{"fixer before ci running", func(f *MergeFacts) { f.CIFixActive = true; f.CISha = "b" }, "waiting: CI fixer"},
		{"red before draft and mergeable", func(f *MergeFacts) {
			f.CIState, f.RedSHA, f.Draft, f.Mergeable = "failure", f.PublishedSha, true, ""
		}, "waiting: CI red at 01234567: checks; the keeper's CI fixer takes it"},
		{"ci before draft and mergeable", func(f *MergeFacts) { f.CIState = "pending"; f.Draft = true; f.Mergeable = "" }, "waiting: CI running at 01234567"},
		{"draft before mergeable", func(f *MergeFacts) { f.Draft = true; f.Mergeable = "conflicting" }, "waiting: still a draft"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := okFacts()
			tc.mod(&f)
			if got := MergeWait(f); got != tc.want {
				t.Fatalf("MergeWait = %q, want %q", got, tc.want)
			}
		})
	}
}
