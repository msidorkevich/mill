package doctor_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cli"
	"github.com/msidorkevich/mill/internal/doctor"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/sysload"
)

func TestDoctorPrintsMemoryLineForSwapAndCalm(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		mem   sysload.Memory
		wants []string
	}{
		{"heavy swap", sysload.Memory{TotalRAM: 16 << 30, Available: 1 << 30, SwapUsed: 12 << 30, SwapTotal: 16 << 30},
			[]string{"warn  memory", "swap used 12.0 GiB", "16.0 GiB RAM", `gate_env = ["GOFLAGS=-p=2"]`}},
		{"calm", sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30},
			[]string{"ok    memory", "16.0 GiB RAM"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := exec.LookPath(gitx.Bin()); err != nil {
				t.Skip("git not installed")
			}
			dir := t.TempDir()
			if out, err := exec.Command(gitx.Bin(), "init", "-q", dir).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v: %s", err, out)
			}
			tools := &doctor.Options{
				GitBin:   func() string { return "git" },
				LookPath: func(name string) (string, error) { return "/fake/" + name, nil },
				Output:   func(string, ...string) (string, error) { return "git version 2.50.1", nil },
				Getenv:   func(string) string { return "" },
				Memory:   sysload.NewFake(20, tc.mem, 8),
			}
			mill := func(args ...string) (int, string) {
				var out bytes.Buffer
				code := cli.Run(context.Background(), cli.Env{Stdout: &out, Stderr: &out, Dir: dir, Doctor: tools}, args)
				return code, out.String()
			}
			if code, out := mill("init"); code != cli.ExitOK {
				t.Fatalf("init: %d\n%s", code, out)
			}
			root, err := project.GitRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(project.PathsAt(root).Config, []byte("check_cmd = \"true\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			code, out := mill("doctor")
			if code != cli.ExitOK {
				t.Fatalf("doctor: %d, want success (a memory warning does not fail it)\n%s", code, out)
			}
			var line string
			for _, l := range strings.Split(out, "\n") {
				if strings.Contains(l, " memory ") {
					line = l
				}
			}
			for _, want := range tc.wants {
				if !strings.Contains(line, want) {
					t.Errorf("memory line %q lacks %q\n%s", line, want, out)
				}
			}
		})
	}
}
