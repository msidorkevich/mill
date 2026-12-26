package cli

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/syncer"
)

func TestSyncPrintsWaitingTaskAndExitsOK(t *testing.T) {
	t.Parallel()
	res := syncer.Result{Remote: "origin", BaseBranch: "main", BaseSHA: "0123456789abcdef",
		Waiting: []syncer.Waiting{{TaskID: "g1/c", Reason: "waiting to restack: parent g1/a has not moved onto its new base yet (conflict at merging g1/a in f.txt)"}}}
	var out strings.Builder
	printSync(&out, res)
	want := "waiting to restack: g1/c (parent g1/a has not moved onto its new base yet (conflict at merging g1/a in f.txt))\n"
	if !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
	if strings.Contains(out.String(), "Nothing changed.") {
		t.Errorf("output says nothing changed with a waiting task:\n%s", out.String())
	}
	if code := syncExit(res); code != ExitOK {
		t.Errorf("exit = %d with only a waiting task, want %d", code, ExitOK)
	}
}
