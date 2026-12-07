//go:build unix

package doctor

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// wsDoctorList is a `herdr workspace list` response with two workspaces: "mill" (w9) and
// "prj" (w8), the workspace mill runs in.
const wsDoctorList = `{"id":"cli:workspace:list","result":{"type":"workspace_list","workspaces":[{"label":"prj","workspace_id":"w8"},{"label":"mill","workspace_id":"w9"}]}}`

// wsDoctorHerdr writes a fake herdr whose `workspace list` prints list and whose other calls
// fail.
func wsDoctorHerdr(t *testing.T, list string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "herdr")
	testenv.WriteExecutable(t, bin, []byte("#!/bin/sh\n"+
		"case \"$1 $2\" in\n"+
		"'workspace list') echo '"+list+"' ;;\n"+
		"*) echo \"unexpected herdr call: $*\" >&2; exit 2 ;;\n"+
		"esac\n"))
	return bin
}

// wsDoctorRun runs doctor in a new repository with host.kind = "herdr" and extra host
// settings, inside herdr (HERDR_ENV=1) with HERDR_WORKSPACE_ID set to env when env is not
// empty. herdr is the fake binary bin.
func wsDoctorRun(t *testing.T, extra, bin, env string) Report {
	t.Helper()
	dir := gitRepo(t)
	initRepo(t, dir, "check_cmd = \"true\"\n[host]\nkind = \"herdr\"\n"+extra)
	getenv := map[string]string{"HERDR_ENV": "1"}
	if env != "" {
		getenv["HERDR_WORKSPACE_ID"] = env
	}
	opts := fakeEnv{tools: map[string]string{"git": "git version 2.50.1", "claude": "2.1.0", "nice": "", "herdr": "herdr 0.9.5"}, getenv: getenv}.opts(dir)
	lookPath := opts.LookPath
	opts.LookPath = func(name string) (string, error) {
		if filepath.Base(name) == "herdr" {
			return bin, nil
		}
		return lookPath(name)
	}
	return Run(context.Background(), opts)
}

func TestDoctorShowsConfiguredHerdrWorkspace(t *testing.T) {
	t.Parallel()
	r := wsDoctorRun(t, "workspace = \"mill\"\n", wsDoctorHerdr(t, wsDoctorList), "w8")
	got := byName(r)["host"]
	want := `herdr (workspace w9, from host.workspace "mill")`
	if got.Status != OK || got.Detail != want || !r.OK {
		t.Fatalf("host = %+v (report ok %v), want ok %q", got, r.OK, want)
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"herdr_workspace":"w9"`) {
		t.Errorf("JSON %s lacks herdr_workspace w9", b)
	}
}

func TestDoctorShowsEnvHerdrWorkspaceWhenUnset(t *testing.T) {
	t.Parallel()
	r := wsDoctorRun(t, "", wsDoctorHerdr(t, wsDoctorList), "w8")
	got := byName(r)["host"]
	want := "herdr (workspace w8, from HERDR_WORKSPACE_ID)"
	if got.Status != OK || got.Detail != want || !r.OK {
		t.Fatalf("host = %+v (report ok %v), want ok %q", got, r.OK, want)
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"herdr_workspace":"w8"`) {
		t.Errorf("JSON %s lacks herdr_workspace w8", b)
	}
}

func TestDoctorWarnsWhenHerdrWorkspaceMissing(t *testing.T) {
	t.Parallel()
	r := wsDoctorRun(t, "workspace = \"gone\"\n", wsDoctorHerdr(t, wsDoctorList), "w8")
	got := byName(r)["host"]
	if got.Status != Warn || !r.OK {
		t.Fatalf("host = %+v (report ok %v), want warn with the report still ok", got, r.OK)
	}
	for _, want := range []string{`host.workspace "gone"`, "worker tabs open in the HERDR_WORKSPACE_ID workspace w8 instead"} {
		if !strings.Contains(got.Detail, want) {
			t.Errorf("detail %q lacks %q", got.Detail, want)
		}
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "herdr_workspace") {
		t.Errorf("JSON %s names a herdr workspace that did not resolve", b)
	}
}
