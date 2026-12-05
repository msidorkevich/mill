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
