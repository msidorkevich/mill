package keeper

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func pbwEnv(t *testing.T, hookCmd string) *env {
	t.Helper()
	e := setup(t, "true", nil)
	e.o.Cfg.Status = hookCmd
	e.o.Stderr = &bytes.Buffer{}
	return e
}

func TestPassWatchesBaseRecordsRedForTheNewHead(t *testing.T) {
	status := filepath.Join(t.TempDir(), "status")
	if err := os.WriteFile(status, []byte(bwRed), 0o644); err != nil {
		t.Fatal(err)
	}
	e := pbwEnv(t, `cat '`+status+`'`)
	tip := e.moveMain(t, "landed.txt", "landed\n")
	res := e.pass(t)
	if res.BaseWatchError != "" {
		t.Fatalf("BaseWatchError = %q; want none", res.BaseWatchError)
	}
	b, ok, err := e.o.Store.BaseCI(context.Background(), e.o.Paths.Root)
	if err != nil || !ok {
		t.Fatalf("BaseCI = %v, %v", ok, err)
	}
	if b.State != store.BaseCIRed || b.HeadSHA != tip {
		t.Fatalf("base CI = %+v; want red at %s", b, tip)
	}
}

func TestPassWatchesBaseErrorIsReportedAndPassGoesOn(t *testing.T) {
	e := pbwEnv(t, `echo '{"schema":"mill/status@1","state":"success","checks":[]}'`)
	// The base ref disappears when the pass reaches the base watch, so reading the head fails.
	e.o.Step = func(step, _ string) {
		if step == "base CI" {
			git(t, e.root, "update-ref", "-d", "refs/remotes/origin/main")
		}
	}
	res := e.pass(t)
	if !strings.Contains(res.BaseWatchError, "fetch the remote") {
		t.Fatalf("BaseWatchError = %q; want the error with a next step", res.BaseWatchError)
	}
	if !strings.Contains(e.o.Stderr.(*bytes.Buffer).String(), "fetch the remote") {
		t.Fatalf("stderr = %q; want the report", e.o.Stderr)
	}
}
