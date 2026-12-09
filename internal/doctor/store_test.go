package doctor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func openStore(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(context.Background(), path, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
}

func TestDoctorStoreReportsSharedPath(t *testing.T) {
	t.Parallel()
	dir := gitRepo(t)
	initRepo(t, dir, `check_cmd = "true"`)
	shared := filepath.Join(t.TempDir(), "shared", "mill.db")
	openStore(t, shared)
	o := fakeEnv{tools: goodTools}.opts(dir)
	o.StorePath = shared
	c := byName(Run(context.Background(), o))["database"]
	if c.Status != OK || !strings.Contains(c.Detail, shared) || !strings.Contains(c.Detail, "schema v") || !strings.Contains(c.Detail, "wal") {
		t.Fatalf("database = %+v, want ok with path, schema and journal mode", c)
	}
}

func TestDoctorStoreMissingFailsWithNextStep(t *testing.T) {
	t.Parallel()
	dir := gitRepo(t)
	initRepo(t, dir, `check_cmd = "true"`)
	shared := filepath.Join(t.TempDir(), "shared", "mill.db")
	o := fakeEnv{tools: goodTools}.opts(dir)
	o.StorePath = shared
	c := byName(Run(context.Background(), o))["database"]
	if c.Status != Fail || c.Detail != shared+" missing (run mill init)" {
		t.Fatalf("database = %+v, want fail naming path and mill init", c)
	}
	if _, err := os.Stat(shared); err == nil {
		t.Fatal("doctor created the store; it must only report")
	}
}

func TestDoctorLegacyStoreWarnsToImport(t *testing.T) {
	t.Parallel()
	dir := gitRepo(t)
	p := initRepo(t, dir, `check_cmd = "true"`)
	shared := filepath.Join(t.TempDir(), "shared", "mill.db")
	openStore(t, shared)
	o := fakeEnv{tools: goodTools}.opts(dir)
	o.StorePath = shared
	r := Run(context.Background(), o)
	c := byName(r)["legacy store"]
	want := p.DB + " is not in the shared store; run mill import"
	if c.Status != Warn || c.Detail != want {
		t.Fatalf("legacy store = %+v, want warn %q", c, want)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var back struct {
		Checks []struct{ Name string } `json:"checks"`
	}
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range back.Checks {
		seen[c.Name] = true
	}
	if !seen["database"] || !seen["legacy store"] {
		t.Fatalf("json checks = %v, want database and legacy store", seen)
	}
}

func TestDoctorLegacyStoreOKWhenItIsTheSharedStore(t *testing.T) {
	t.Parallel()
	dir := gitRepo(t)
	p := initRepo(t, dir, `check_cmd = "true"`)
	o := fakeEnv{tools: goodTools}.opts(dir)
	o.StorePath = p.DB
	c := byName(Run(context.Background(), o))["legacy store"]
	if c.Status == Warn || c.Status == Fail {
		t.Fatalf("legacy store = %+v, want ok", c)
	}
}

func TestDoctorShowsRepositoryID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := gitRepo(t)
	p := initRepo(t, dir, `check_cmd = "true"`)
	shared := filepath.Join(t.TempDir(), "shared", "mill.db")
	openStore(t, shared)
	o := fakeEnv{tools: goodTools}.opts(dir)
	o.StorePath = shared

	// Doctor reads the id without creating it.
	r := Run(ctx, o)
	if c := byName(r)["repo id"]; c.Status != OK || !strings.Contains(c.Detail, "mill init or the first publish") || r.RepoID != "" {
		t.Fatalf("repo id before one is set = %+v, RepoID %q; want ok naming mill init and the first publish", c, r.RepoID)
	}
	s, err := store.Open(ctx, shared, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.StoredRepoID(ctx, p.Root); err != nil || ok {
		t.Fatalf("doctor created the repository id: ok = %v, err = %v", ok, err)
	}
	id, err := s.RepoID(ctx, p.Root)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	r = Run(ctx, o)
	if c := byName(r)["repo id"]; c.Status != OK || c.Detail != "repository id: "+id {
		t.Fatalf("repo id = %+v, want ok with repository id: %s", c, id)
	}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"repo_id":"`+id+`"`) {
		t.Fatalf("JSON report lacks repo_id %q: %s", id, b)
	}
}
