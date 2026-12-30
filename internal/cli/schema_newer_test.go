package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// schemaNewerRepo initialises mill in a temporary git repo whose store lives at a temporary
// path, and returns the repo and an Env that points at that store.
func schemaNewerRepo(t *testing.T) (string, Env) {
	t.Helper()
	root := gitRepo(t)
	env := Env{StorePath: filepath.Join(t.TempDir(), "mill.db")}
	if r := runEnv(t, root, env, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	return root, env
}

// schemaNewerRaise makes the store at path look migrated by a newer mill this binary
// cannot read.
func schemaNewerRaise(t *testing.T, path string) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SimulateNewerSchema(ctx, s, store.LatestVersion+1, store.LatestVersion+1); err != nil {
		t.Fatal(errors.Join(err, s.Close()))
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNewerSchemaDatabaseExitsWithDistinctCode(t *testing.T) {
	t.Parallel()
	root, env := schemaNewerRepo(t)
	schemaNewerRaise(t, env.StorePath)
	r := runEnv(t, root, env, "goal", "list")
	if r.code != ExitSchemaNewer || ExitSchemaNewer != 5 {
		t.Fatalf("goal list exit = %d, want 5: %+v", r.code, r)
	}
	for _, want := range []string{"the mill database was migrated by a newer mill", "restart onto the new binary"} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, r.stderr)
		}
	}
	if n := strings.Count(r.stderr, "the mill database was migrated by a newer mill"); n != 1 {
		t.Errorf("restart message printed %d times, want once:\n%s", n, r.stderr)
	}
}

func TestNewerSchemaCancelStopsCommandWithDistinctCode(t *testing.T) {
	t.Parallel()
	root, env := schemaNewerRepo(t)
	guard := &schemaGuard{}
	env.schema = guard
	var out, errb bytes.Buffer
	env.Stdout, env.Stderr, env.Dir = &out, &errb, root
	codes := make(chan int, 1)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		codes <- Run(context.Background(), env, []string{"events", "--follow"})
	}()
	end := testenv.End{What: "mill events --follow", C: ended}
	testenv.EventuallyUntil(t, "events --follow opens its store", func() bool {
		return len(guard.openedStores()) > 0
	}, end)
	newer := &store.SchemaNewerError{DB: store.LatestVersion + 1, Known: store.LatestVersion}
	guard.stopNewerSchema(newer)
	code := testenv.Receive(t, "the exit code of mill events --follow", codes)
	if code != ExitSchemaNewer {
		t.Fatalf("exit = %d, want %d; stderr:\n%s", code, ExitSchemaNewer, errb.String())
	}
	want := "mill: " + newer.Error() + "\n"
	if got := errb.String(); strings.Count(got, newer.Error()) != 1 || !strings.Contains(got, want) {
		t.Errorf("stderr = %q, want the restart message %q once", got, want)
	}
}

func TestUsageNamesSchemaNewerExitCode(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	usage(&out)
	if !strings.Contains(out.String(), "5 database migrated by a newer mill") {
		t.Errorf("usage lacks exit code 5:\n%s", out.String())
	}
}
