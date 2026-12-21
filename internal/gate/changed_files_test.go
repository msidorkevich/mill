package gate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// changedFilesCmd prints the variable, then the file it names.
const changedFilesCmd = `echo "${MILL_GATE_CHANGED_FILES-unset}"; if [ -n "${MILL_GATE_CHANGED_FILES+set}" ]; then cat "$MILL_GATE_CHANGED_FILES"; fi`

func TestChangedFilesEveryCommandSeesSortedList(t *testing.T) {
	t.Parallel()
	o := reportDirOpts(t, changedFilesCmd, changedFilesCmd)
	o.ChangedFiles = []string{"z/last.go", "a.go", "m/with space.go"}
	o.Env = append(o.Env, ChangedFilesEnv+"=/inherited")
	r := Run(context.Background(), o)
	if !r.Passed || len(r.Commands) != 2 {
		t.Fatalf("result = %+v", r)
	}
	path := filepath.Join(o.LogDir, "changed-files.txt")
	want := path + "\na.go\nm/with space.go\nz/last.go"
	for _, c := range r.Commands {
		if c.Tail != want {
			t.Fatalf("output = %q, want %q", c.Tail, want)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "a.go\nm/with space.go\nz/last.go\n" {
		t.Fatalf("file = %q", b)
	}
	if o.ChangedFiles[0] != "z/last.go" {
		t.Fatalf("Run reordered the caller's list: %v", o.ChangedFiles)
	}
}

func TestChangedFilesNilHidesInheritedVariable(t *testing.T) {
	t.Parallel()
	o := reportDirOpts(t, changedFilesCmd)
	o.Env = append(o.Env, ChangedFilesEnv+"=/inherited")
	o.ExtraEnv = []string{ChangedFilesEnv + "=/from-gate-env"}
	r := Run(context.Background(), o)
	if !r.Passed || r.Commands[0].Tail != "unset" {
		t.Fatalf("result = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(o.LogDir, "changed-files.txt")); !os.IsNotExist(err) {
		t.Fatalf("changed-files.txt: err = %v, want it absent", err)
	}
}

func TestChangedFilesEmptyListWritesEmptyFile(t *testing.T) {
	t.Parallel()
	o := reportDirOpts(t, changedFilesCmd)
	o.ChangedFiles = []string{}
	r := Run(context.Background(), o)
	path := filepath.Join(o.LogDir, "changed-files.txt")
	if !r.Passed || r.Commands[0].Tail != path {
		t.Fatalf("result = %+v", r)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) != 0 {
		t.Fatalf("file = %q, want empty", b)
	}
}

func TestChangedFilesWriteFailureFailsGate(t *testing.T) {
	t.Parallel()
	ran := filepath.Join(t.TempDir(), "ran")
	o := reportDirOpts(t, "touch "+reportDirShellQuote(ran))
	o.ChangedFiles = []string{"a.go"}
	// A directory in the file's place makes the write fail.
	if err := os.MkdirAll(filepath.Join(o.LogDir, "changed-files.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := Run(context.Background(), o)
	if r.Passed || !strings.Contains(r.Reason, "changed-files.txt") || !strings.Contains(r.Reason, "check LogDir") {
		t.Fatalf("result = %+v", r)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("command ran: err = %v", err)
	}
}
