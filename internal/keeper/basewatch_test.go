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

// bwSetup returns a keeper over a repo whose status hook prints the contents of the returned
// status file and appends a line to the returned calls file on each run.
func bwSetup(t *testing.T) (k *keeper, e *env, status, calls string, stderr *bytes.Buffer) {
	t.Helper()
	e = setup(t, "true", nil)
	dir := t.TempDir()
	status, calls = filepath.Join(dir, "status"), filepath.Join(dir, "calls")
	e.o.Cfg.Status = `echo x >> '` + calls + `'; cat '` + status + `' || exit 4`
	stderr = &bytes.Buffer{}
	e.o.Stderr = stderr
	return &keeper{Options: e.o, upstream: "origin/main"}, e, status, calls, stderr
}

func bwWrite(t *testing.T, path, doc string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
}

func bwCalls(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "x")
}

func bwKinds(t *testing.T, s *store.Store, kind string) int {
	t.Helper()
	evs, err := s.Events(context.Background(), 0, 10000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

const bwRed = `{"schema":"mill/status@1","state":"failure","url":"https://ci.test/run/1","checks":[` +
	`{"name":"test","state":"failure","url":"https://ci.test/job/1","summary":"x","log":"--- FAIL: TestX (0.00s)\nFAIL\texample.com/p\t0.1s\n"},` +
	`{"name":"lint","state":"success","summary":"ok"}]}`

const bwGreen = `{"schema":"mill/status@1","state":"success","checks":[]}`

func bwState(t *testing.T, k *keeper) store.BaseCI {
	t.Helper()
	b, ok, err := k.Store.BaseCI(context.Background(), k.Paths.Root)
	if err != nil || !ok {
		t.Fatalf("BaseCI = %v, %v", ok, err)
	}
	return b
}

func TestWatchBaseRecordsRedOnceWithTests(t *testing.T) {
	k, _, status, _, _ := bwSetup(t)
	bwWrite(t, status, bwRed)
	for i := 0; i < 2; i++ {
		if err := k.watchBase(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	b := bwState(t, k)
	if b.State != store.BaseCIRed || b.RunURL != "https://ci.test/run/1" || len(b.Checks) != 1 {
		t.Fatalf("state = %+v", b)
	}
	c := b.Checks[0]
	if c.Name != "test" || !c.Named || len(c.Tests) != 1 || c.Tests[0].Name != "TestX" || c.Tests[0].Pkg != "example.com/p" {
		t.Fatalf("check = %+v", c)
	}
	if n := bwKinds(t, k.Store, "base-red"); n != 1 {
		t.Fatalf("base-red events = %d, want 1", n)
	}
}

func TestWatchBaseGreenAfterRedRecordsBaseGreen(t *testing.T) {
	k, e, status, _, _ := bwSetup(t)
	bwWrite(t, status, bwRed)
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.moveMain(t, "other.txt", "x\n")
	bwWrite(t, status, bwGreen)
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b := bwState(t, k); b.State != store.BaseCIGreen {
		t.Fatalf("state = %+v", b)
	}
	if n := bwKinds(t, k.Store, "base-green"); n != 1 {
		t.Fatalf("base-green events = %d, want 1", n)
	}
}

func TestWatchBaseGreenHeadIsNotQueriedAgain(t *testing.T) {
	k, e, status, calls, _ := bwSetup(t)
	bwWrite(t, status, bwGreen)
	for i := 0; i < 2; i++ {
		if err := k.watchBase(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := bwCalls(t, calls); n != 1 {
		t.Fatalf("hook runs = %d, want 1", n)
	}
	e.moveMain(t, "other.txt", "x\n")
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := bwCalls(t, calls); n != 2 {
		t.Fatalf("hook runs after the head moved = %d, want 2", n)
	}
}

func TestWatchBaseHookErrorLoggedOncePerHeadAndKeepsState(t *testing.T) {
	k, e, _, _, stderr := bwSetup(t) // no status file: the hook exits 4
	for i := 0; i < 2; i++ {
		if err := k.watchBase(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(stderr.String(), "base CI of"); n != 1 {
		t.Fatalf("log lines = %d, want 1:\n%s", n, stderr)
	}
	if _, ok, err := k.Store.BaseCI(context.Background(), k.Paths.Root); err != nil || ok {
		t.Fatalf("BaseCI ok = %v, err = %v; want nothing stored", ok, err)
	}
	e.moveMain(t, "other.txt", "x\n")
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(stderr.String(), "base CI of"); n != 2 {
		t.Fatalf("log lines after the head moved = %d, want 2", n)
	}
}

func TestWatchBaseRecordsPending(t *testing.T) {
	k, _, status, _, _ := bwSetup(t)
	bwWrite(t, status, `{"schema":"mill/status@1","state":"pending","checks":[]}`)
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b := bwState(t, k); b.State != store.BaseCIPending {
		t.Fatalf("state = %+v", b)
	}
}

func TestWatchBaseWithoutStatusHookDoesNothing(t *testing.T) {
	k, _, _, calls, _ := bwSetup(t)
	k.Cfg.Status = ""
	if err := k.watchBase(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := k.Store.BaseCI(context.Background(), k.Paths.Root); err != nil || ok {
		t.Fatalf("BaseCI ok = %v, err = %v; want nothing stored", ok, err)
	}
	if n := bwCalls(t, calls); n != 0 {
		t.Fatalf("hook runs = %d", n)
	}
}
