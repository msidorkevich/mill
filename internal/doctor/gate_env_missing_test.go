package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// TestCheckCmdPathWarnsWhenProgramIsNotOnPath covers the doctor warning for a check_cmd whose
// program, after its NAME=value assignments, is not on mill's PATH.
func TestCheckCmdPathWarnsWhenProgramIsNotOnPath(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := gitRepo(t)
	initRepo(t, dir, `check_cmd = "GOFLAGS=-count=1 CGO_ENABLED=0 millgatetool-missing check ./..."`)
	r := Run(context.Background(), fakeEnv{tools: goodTools}.opts(dir))
	c, ok := byName(r)["check_cmd"]
	if !ok || c.Status != Warn {
		t.Fatalf("check_cmd check = %+v (present %v), want a warning; checks %+v", c, ok, r.Checks)
	}
	if !strings.Contains(c.Detail, "`millgatetool-missing`") || !strings.Contains(c.Detail, "put it on PATH for non-interactive shells") {
		t.Errorf("detail = %q, want the program named and the PATH advice", c.Detail)
	}
	if !r.OK {
		t.Error("a warning must not fail the report")
	}
}

func TestCheckCmdPathQuietWhenProgramIsOnPath(t *testing.T) {
	bin := t.TempDir()
	testenv.WriteExecutable(t, filepath.Join(bin, "millgatetool"), []byte("#!/bin/sh\nexit 0\n"))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := gitRepo(t)
	initRepo(t, dir, `check_cmd = "GOFLAGS=-count=1 millgatetool check ./..."`)
	r := Run(context.Background(), fakeEnv{tools: goodTools}.opts(dir))
	if c, ok := byName(r)["check_cmd"]; ok {
		t.Fatalf("check_cmd check = %+v, want none: the program is on PATH", c)
	}
}
