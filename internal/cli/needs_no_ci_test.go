package cli

import (
	"strings"
	"testing"
	"time"
)

func TestNeedsNoCIShowsRepublishPastGrace(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), `status = "true"`)
	wavesTPublish(t, root, "g1/a", "main", "")
	// One wall-clock reading seeds the injected clock; no later reading decides the outcome.
	base := time.Now()
	at := func(d time.Duration) Env { return Env{Now: func() time.Time { return base.Add(d) }} }

	r := runEnv(t, root, at(2*time.Hour), "needs")
	if r.code != ExitOK {
		t.Fatalf("needs = %+v", r)
	}
	for _, want := range []string{"no CI run since the push at abc", "mill task republish g1/a"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("needs lacks %q:\n%s", want, r.stdout)
		}
	}

	r = runEnv(t, root, at(0), "needs")
	if r.code != ExitOK || strings.Contains(r.stdout, "no CI run since") || strings.Contains(r.stdout, "republish") {
		t.Errorf("within the grace needs = %+v, want no no-ci item", r)
	}
}
