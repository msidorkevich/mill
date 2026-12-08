package prompt

import (
	"encoding/json"
	"strings"
	"testing"
)

var ciCommitRequests = []Finding{
	{Source: "operator", Issue: "also rename the flag"},
	{Source: "ci", Issue: "CI check `unit` failed", Commit: "0123456789abcdef0123456789abcdef01234567"},
}

const ciCommitList = "- [operator] also rename the flag\n- [ci] CI check `unit` failed\n  CI tested commit 0123456789ab, which may no longer be the task's head; a later restack may already have resolved it.\n"

func TestCIRequestCommitNamedInVerifierPrompt(t *testing.T) {
	got := Verifier(VerifierInput{Task: requestsTask, Requests: ciCommitRequests})
	assertOrder(t, got, requestsHeading+ciCommitList, "must address every one")
}

func TestCIRequestCommitNamedInImplementerPrompt(t *testing.T) {
	got := Implementer(ImplementerInput{Task: requestsTask, Requests: ciCommitRequests})
	assertOrder(t, got, requestsHeading+ciCommitList, "must address every one")
}

func TestCIRequestCommitAbsentWithoutCommit(t *testing.T) {
	got := Verifier(VerifierInput{Task: requestsTask, Requests: testRequests})
	if strings.Contains(got, "CI tested commit") {
		t.Fatalf("verifier prompt names a commit for a ci request without one:\n%s", got)
	}
}

func TestCIRequestCommitMarshalsOnlyWhenSet(t *testing.T) {
	without, err := json.Marshal(Finding{Source: "ci", Issue: "lint fails"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(without), `"commit"`) {
		t.Fatalf("finding without a commit marshals as %s", without)
	}
	with, err := json.Marshal(Finding{Source: "ci", Issue: "lint fails", Commit: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(with), `"commit":"abc"`) {
		t.Fatalf("finding with a commit marshals as %s", with)
	}
}
