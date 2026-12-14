package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestTaskGrantShowListsGrants(t *testing.T) {
	t.Parallel()
	root := grantRepo(t, "[budget]\nverifier_share = 1.0\n[budget.attempt]\nusd = 1.0\n[budget.task]\nusd = 0.5\n")
	groupBRun(t, root, "run", "g1")
	if r := grantRun(t, root, "", "task", "grant", "g1/a"); r.code != ExitOK {
		t.Fatalf("grant: %+v", r)
	}
	groupBRun(t, root, "run", "g1")
	if r := grantRun(t, root, store.OpOriginDashboard, "task", "grant", "g1/a"); r.code != ExitOK {
		t.Fatalf("second grant: %+v", r)
	}

	r := run(t, root, nil, "task", "show", "g1/a")
	if r.code != ExitOK {
		t.Fatalf("show: %+v", r)
	}
	for _, want := range []string{"grant     $1.00 / 200,000 tok by alice (cli) at ", "grant     $1.00 / 200,000 tok by alice (dashboard) at "} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("show is missing %q:\n%s", want, r.stdout)
		}
	}

	r = run(t, root, nil, "task", "show", "g1/a", "--json")
	var doc struct {
		Grants []struct {
			USD       float64 `json:"usd"`
			Tokens    int64   `json:"tokens"`
			GrantedBy string  `json:"granted_by"`
			Origin    string  `json:"origin"`
			At        string  `json:"at"`
		} `json:"grants"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("show --json: %v\n%s", err, r.stdout)
	}
	if len(doc.Grants) != 2 || doc.Grants[0].USD != 1 || doc.Grants[0].GrantedBy != "alice" || doc.Grants[0].Origin != "cli" ||
		doc.Grants[0].At == "" || doc.Grants[1].Origin != "dashboard" {
		t.Errorf("grants = %+v", doc.Grants)
	}
}
