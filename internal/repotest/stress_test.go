package repotest

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// stressFakeGo stands in for go. A -list call prints $FAKE_LIST and exits $FAKE_LIST_EXIT. A test
// run records its arguments, one per line, waits for the file $FAKE_HOLD when that is set and
// exits $FAKE_EXIT.
const stressFakeGo = `#!/bin/sh
if [ "$2" = -list ]; then
	printf '%s\n' "$@" > "$FAKE_LOG.list"
	printf '%s\n' "$FAKE_LIST"
	exit "${FAKE_LIST_EXIT:-0}"
fi
printf '%s' "$GIT_CONFIG_COUNT" > "$FAKE_LOG.gitconfig"
printf '%s\n' "$@" > "$FAKE_LOG.tmp"
/bin/mv "$FAKE_LOG.tmp" "$FAKE_LOG"
if [ -n "$FAKE_HOLD" ]; then
	while [ ! -e "$FAKE_HOLD" ]; do /bin/sleep 0.05; done
fi
exit "${FAKE_EXIT:-0}"
`

// stressRun is one run of scripts/stress.sh, or of a command that runs it, in its own process
// group, so that every process it leaves behind can be found.
type stressRun struct {
	cmd     *exec.Cmd
	log     string // arguments of the test run
	hold    string // creating this file lets a held test run end
	outFile string
}

// stressCommand prepares name with args. PATH holds only the fake go and the given extra tools.
func stressCommand(t *testing.T, env []string, tools map[string]string, name string, args ...string) *stressRun {
	t.Helper()
	dir, bin := t.TempDir(), t.TempDir()
	testenv.WriteExecutable(t, filepath.Join(bin, "go"), []byte(stressFakeGo))
	for tool, body := range tools {
		testenv.WriteExecutable(t, filepath.Join(bin, tool), []byte(body))
	}
	r := &stressRun{
		log:     filepath.Join(dir, "argv.log"),
		hold:    filepath.Join(dir, "release"),
		outFile: filepath.Join(dir, "output"),
	}
	// A file, not a pipe: Wait must not wait for processes that outlive the script.
	out, err := os.Create(r.outFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := out.Close(); err != nil {
			t.Error(err)
		}
	})
	r.cmd = exec.CommandContext(testenv.HangContext(t), name, args...)
	r.cmd.Dir = dir
	r.cmd.Stdout, r.cmd.Stderr = out, out
	r.cmd.Env = append([]string{"PATH=" + bin, "HOME=" + dir, "FAKE_LOG=" + r.log}, env...)
	r.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return r
}

// stressScript prepares scripts/stress.sh, run by shell.
func stressScript(t *testing.T, shell string, tools map[string]string, env ...string) *stressRun {
	t.Helper()
	return stressCommand(t, env, tools, shell, filepath.Join(repoRoot(t), "scripts", "stress.sh"))
}

func (r *stressRun) start(t *testing.T) {
	t.Helper()
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := r.cmd.Process.Pid
	t.Cleanup(func() {
		if t.Failed() {
			_ = syscall.Kill(-pgid, syscall.SIGKILL) // fails only when the group is already gone
		}
	})
}

// run runs the command to its end and returns its exit status and output.
func (r *stressRun) run(t *testing.T) (int, string) {
	t.Helper()
	r.start(t)
	return r.wait(t)
}

func (r *stressRun) wait(t *testing.T) (int, string) {
	t.Helper()
	err := r.cmd.Wait()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatal(err)
	}
	out, err := os.ReadFile(r.outFile)
	if err != nil {
		t.Fatal(err)
	}
	return r.cmd.ProcessState.ExitCode(), string(out)
}

// argv returns the arguments of the test run, or nil when there was none.
func (r *stressRun) argv(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(r.log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func (r *stressRun) noProcessLeft(t *testing.T) {
	t.Helper()
	testenv.Eventually(t, "every process of the stress run to end", func() bool {
		return errors.Is(syscall.Kill(-r.cmd.Process.Pid, 0), syscall.ESRCH)
	})
}

// stressChildren counts the children of the process pid: its burners and its go test.
func stressChildren(t *testing.T, pid int) int {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "ppid=").Output()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, field := range strings.Fields(string(out)) {
		if field == strconv.Itoa(pid) {
			n++
		}
	}
	return n
}

func TestStressScriptIsExecutable(t *testing.T) {
	if p := embeddedModeProblem("scripts/stress.sh", filepath.Join(repoRoot(t), "scripts", "stress.sh")); p != "" {
		t.Fatal(p)
	}
}

func TestStressRunsGoTestAndExitsWithItsStatus(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		exit int
		want []string
	}{
		{"defaults", nil, 0, []string{"test", "-count=3", "-timeout=20m", "./..."}},
		{"settings", []string{"TESTS=^TestA$", "PKGS=./a ./b/...", "COUNT=7", "FAKE_LIST=TestA"}, 0,
			[]string{"test", "-count=7", "-timeout=20m", "-run", "^TestA$", "./a", "./b/..."}},
		{"failure", []string{"FAKE_EXIT=7"}, 7, []string{"test", "-count=3", "-timeout=20m", "./..."}},
	}
	shells := []string{"/bin/sh"}
	if dash, err := exec.LookPath("dash"); err == nil {
		shells = append(shells, dash)
	}
	for _, shell := range shells {
		for _, tt := range tests {
			t.Run(filepath.Base(shell)+" "+tt.name, func(t *testing.T) {
				r := stressScript(t, shell, nil, append([]string{"BURNERS=1"}, tt.env...)...)
				code, out := r.run(t)
				if code != tt.exit {
					t.Errorf("exit status = %d, want %d\n%s", code, tt.exit, out)
				}
				if got := r.argv(t); !slices.Equal(got, tt.want) {
					t.Errorf("go ran %q, want %q\n%s", got, tt.want, out)
				}
				r.noProcessLeft(t)
			})
		}
	}
}

func TestStressFailsWhenNoTestCanBeSelected(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		want string
	}{
		{"no match", []string{"FAKE_LIST=ok  \texample.com/a\t0.1s"}, "no test in ./a matches TESTS=^TestNone$"},
		{"only a benchmark", []string{"FAKE_LIST=BenchmarkNone"}, "no test in ./a matches"},
		{"listing fails", []string{"FAKE_LIST=broken build", "FAKE_LIST_EXIT=1"}, "go test -list failed; fix the error above"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := append([]string{"BURNERS=1", "TESTS=^TestNone$", "PKGS=./a"}, tt.env...)
			r := stressScript(t, "/bin/sh", nil, env...)
			code, out := r.run(t)
			if code == 0 || !strings.Contains(out, tt.want) {
				t.Errorf("exit status = %d, output:\n%s\nwant a failure saying %q", code, out, tt.want)
			}
			if got := r.argv(t); got != nil {
				t.Errorf("tests ran anyway: %q", got)
			}
			r.noProcessLeft(t)
		})
	}
}

func TestStressListsTopLevelTestsForASubtestPattern(t *testing.T) {
	r := stressScript(t, "/bin/sh", nil, "BURNERS=1", "TESTS=TestA/sub", "FAKE_LIST=TestA")
	if code, out := r.run(t); code != 0 {
		t.Fatalf("exit status = %d\n%s", code, out)
	}
	list, err := os.ReadFile(r.log + ".list")
	if err != nil {
		t.Fatal(err)
	}
	if want := "test\n-list\nTestA\n./...\n"; string(list) != want {
		t.Errorf("listing ran %q, want %q", list, want)
	}
	if got := r.argv(t); !slices.Contains(got, "TestA/sub") {
		t.Errorf("go ran %q, want -run TestA/sub", got)
	}
}

// stressTools returns fake tools for a machine of the given kernel with cpus CPUs. sysctl prints
// load and pmset prints batt; "fail" makes the tool exit 1.
func stressTools(kernel, cpus, load, batt string) map[string]string {
	tool := func(out string) string {
		if out == "fail" {
			return "#!/bin/sh\nexit 1\n"
		}
		return "#!/bin/sh\nwhile IFS= read -r line; do printf '%s\\n' \"$line\"; done <<'END'\n" + out + "\nEND\n"
	}
	return map[string]string{
		"uname":   "#!/bin/sh\necho " + kernel + "\n",
		"getconf": "#!/bin/sh\necho " + cpus + "\n",
		"sysctl":  tool(load),
		"pmset":   tool(batt),
	}
}

const (
	macAC      = "Now drawing from 'AC Power'\n -InternalBattery-0 (id=1)\t100%; charged; 0:00 remaining"
	macBattery = "Now drawing from 'Battery Power'\n -InternalBattery-0 (id=1)\t80%; discharging; 3:00 remaining"
)

// linuxFixture writes proc/loadavg and power_supply/<name>/<file> fixtures below a temporary
// directory and returns the environment that points the script at them. A nil load writes no
// loadavg. supplies maps "name/file" to its content.
func linuxFixture(t *testing.T, load *string, supplies map[string]string) []string {
	t.Helper()
	root := t.TempDir()
	proc, power := filepath.Join(root, "proc"), filepath.Join(root, "power_supply")
	for _, d := range []string{proc, power} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if load != nil {
		if err := os.WriteFile(filepath.Join(proc, "loadavg"), []byte(*load+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range supplies {
		path := filepath.Join(power, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"MILL_STRESS_PROC=" + proc, "MILL_STRESS_POWER_SUPPLY=" + power}
}

func strPtr(s string) *string { return &s }

// A run that holds go test until released, to count the script's children while it runs.
func stressChildrenWhileRunning(t *testing.T, r *stressRun) int {
	t.Helper()
	r.cmd.Env = append(r.cmd.Env, "FAKE_HOLD="+r.hold)
	r.start(t)
	testenv.Eventually(t, "the test run to start", func() bool { return r.argv(t) != nil })
	got := stressChildren(t, r.cmd.Process.Pid)
	if err := os.WriteFile(r.hold, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := r.wait(t); code != 0 {
		t.Errorf("exit status = %d\n%s", code, out)
	}
	r.noProcessLeft(t)
	return got
}

func TestStressStartsFourBurnersPerCPUOnLowLoadOnAC(t *testing.T) {
	tests := []struct {
		name  string
		tools map[string]string
		env   []string
	}{
		{"macOS", stressTools("Darwin", "1", "{ 1.50 1.00 1.00 }", macAC), nil},
		{"Linux", stressTools("Linux", "1", "", ""), linuxFixture(t, strPtr("1.99 1.00 1.00 1/100 5"), map[string]string{
			"AC/type": "Mains", "AC/online": "1", "BAT0/type": "Battery", "BAT0/status": "Charging"})},
		{"Linux without supplies", stressTools("Linux", "1", "", ""), linuxFixture(t, strPtr("0.00 0.00 0.00 1/1 1"), nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := stressScript(t, "/bin/sh", tt.tools, tt.env...)
			if got := stressChildrenWhileRunning(t, r); got != 5 {
				t.Errorf("the script has %d children, want 4 burners and go test", got)
			}
		})
	}
}

func TestStressStartsNoBurnersOnHighLoadOrBattery(t *testing.T) {
	tests := []struct {
		name   string
		tools  map[string]string
		env    []string
		reason string
	}{
		{"macOS load", stressTools("Darwin", "2", "{ 4.00 1.00 1.00 }", macAC), nil, "load average is 4.00"},
		{"macOS load above", stressTools("Darwin", "2", "{ 12.5 1.00 1.00 }", macAC), nil, "load average is 12.5"},
		{"macOS battery", stressTools("Darwin", "2", "{ 0.10 1.00 1.00 }", macBattery), nil, "runs on battery"},
		{"Linux load", stressTools("Linux", "2", "", ""), linuxFixture(t, strPtr("04.01 1.00 1.00 1/100 5"), nil), "load average is 04.01"},
		{"Linux mains offline", stressTools("Linux", "2", "", ""), linuxFixture(t, strPtr("0.10 1 1 1/1 1"), map[string]string{
			"AC/type": "Mains", "AC/online": "0"}), "runs on battery"},
		{"Linux discharging", stressTools("Linux", "2", "", ""), linuxFixture(t, strPtr("0.10 1 1 1/1 1"), map[string]string{
			"BAT0/type": "Battery", "BAT0/status": "Discharging"}), "runs on battery"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := stressScript(t, "/bin/sh", tt.tools, tt.env...)
			if got := stressChildrenWhileRunning(t, r); got != 1 {
				t.Errorf("the script has %d children, want only go test", got)
			}
			out, err := os.ReadFile(r.outFile)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(out), tt.reason) || !strings.Contains(string(out), "set BURNERS") ||
				strings.Contains(string(out), "starting") {
				t.Errorf("output:\n%s\nwant the reason %q and to set BURNERS, and no busy loops", out, tt.reason)
			}
			if got := r.argv(t); !slices.Equal(got, []string{"test", "-count=3", "-timeout=20m", "./..."}) {
				t.Errorf("go ran %q", got)
			}
		})
	}
}

func TestStressTreatsDischargingBatteryWithOnlineMainsAsAC(t *testing.T) {
	// A discharging battery next to an online mains supply is AC power.
	env := linuxFixture(t, strPtr("0.10 1 1 1/1 1"), map[string]string{
		"AC/type": "Mains", "AC/online": "1", "BAT0/type": "Battery", "BAT0/status": "Discharging"})
	r := stressScript(t, "/bin/sh", stressTools("Linux", "1", "", ""), env...)
	if got := stressChildrenWhileRunning(t, r); got != 5 {
		t.Errorf("the script has %d children, want 4 burners and go test", got)
	}
}

func TestStressBURNERSSkipsTheLoadAndPowerChecks(t *testing.T) {
	// Every tool fails and the load is high, yet BURNERS is used as given.
	tools := stressTools("Darwin", "1", "fail", "fail")
	r := stressScript(t, "/bin/sh", tools, "BURNERS=3")
	if got := stressChildrenWhileRunning(t, r); got != 4 {
		t.Errorf("the script has %d children, want 3 burners and go test", got)
	}
	tools = stressTools("Darwin", "1", "{ 99.00 1.00 1.00 }", macBattery)
	r = stressScript(t, "/bin/sh", tools, "BURNERS=2")
	if got := stressChildrenWhileRunning(t, r); got != 3 {
		t.Errorf("the script has %d children, want 2 burners and go test", got)
	}
}

func TestStressFailsWhenLoadOrPowerStateCannotBeRead(t *testing.T) {
	good := strPtr("0.10 1 1 1/1 1")
	tests := []struct {
		name  string
		tools map[string]string
		env   []string
		want  string
	}{
		{"sysctl fails", stressTools("Darwin", "1", "fail", macAC), nil, "sysctl -n vm.loadavg"},
		{"sysctl garbage", stressTools("Darwin", "1", "nonsense", macAC), nil, "sysctl -n vm.loadavg"},
		{"pmset fails", stressTools("Darwin", "1", "{ 0.10 1 1 }", "fail"), nil, "pmset -g batt"},
		{"pmset garbage", stressTools("Darwin", "1", "{ 0.10 1 1 }", "nonsense"), nil, "pmset -g batt"},
		{"no loadavg", stressTools("Linux", "1", "", ""), linuxFixture(t, nil, nil), "/loadavg"},
		{"loadavg garbage", stressTools("Linux", "1", "", ""), linuxFixture(t, strPtr("x y z"), nil), "/loadavg"},
		{"mains without online", stressTools("Linux", "1", "", ""), linuxFixture(t, good, map[string]string{"AC/type": "Mains"}), "AC/online"},
		{"supply without type", stressTools("Linux", "1", "", ""), linuxFixture(t, good, map[string]string{"AC/online": "1"}), "AC/type"},
		{"battery without status", stressTools("Linux", "1", "", ""), linuxFixture(t, good, map[string]string{"BAT0/type": "Battery"}), "BAT0/status"},
		{"unknown kernel", stressTools("Plan9", "1", "", ""), nil, "uname -s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := stressScript(t, "/bin/sh", tt.tools, tt.env...)
			code, out := r.run(t)
			if code == 0 || !strings.Contains(out, tt.want) || !strings.Contains(out, "set BURNERS") {
				t.Errorf("exit status = %d, output:\n%s\nwant a failure naming %q that says to set BURNERS", code, out, tt.want)
			}
			if got := r.argv(t); got != nil {
				t.Errorf("tests ran anyway: %q", got)
			}
			r.noProcessLeft(t)
		})
	}
}

func TestStressFailsWhenTheCPUCountCannotBeRead(t *testing.T) {
	getconf := map[string]string{"getconf": "#!/bin/sh\nexit 1\n"}
	r := stressScript(t, "/bin/sh", getconf)
	code, out := r.run(t)
	if code == 0 || !strings.Contains(out, "set BURNERS") {
		t.Errorf("exit status = %d, output:\n%s\nwant a failure that says to set BURNERS", code, out)
	}
	if got := r.argv(t); got != nil {
		t.Errorf("tests ran anyway: %q", got)
	}
}

func TestStressLeavesNoProcessAfterASignal(t *testing.T) {
	tests := []struct {
		signal syscall.Signal
		exit   int // -1: killed by the signal
	}{
		{syscall.SIGTERM, 143},
		{syscall.SIGINT, 130},
		{syscall.SIGHUP, 129},
		{syscall.SIGKILL, -1},
	}
	for _, tt := range tests {
		t.Run(tt.signal.String(), func(t *testing.T) {
			if tt.signal != syscall.SIGKILL && signal.Ignored(tt.signal) {
				t.Skip("the signal is ignored here, and a shell cannot trap an ignored signal")
			}
			r := stressScript(t, "/bin/sh", nil, "BURNERS=2")
			r.cmd.Env = append(r.cmd.Env, "FAKE_HOLD="+r.hold)
			r.start(t)
			testenv.Eventually(t, "the test run to start", func() bool { return r.argv(t) != nil })
			if got := stressChildren(t, r.cmd.Process.Pid); got != 3 {
				t.Errorf("the script has %d children, want 2 burners and go test", got)
			}
			if err := r.cmd.Process.Signal(tt.signal); err != nil {
				t.Fatal(err)
			}
			// The script ends while go test is still held.
			if code, out := r.wait(t); code != tt.exit {
				t.Errorf("exit status = %d, want %d\n%s", code, tt.exit, out)
			}
			if tt.signal == syscall.SIGKILL {
				// Nothing could stop go test; let it end, so only burners could remain.
				if err := os.WriteFile(r.hold, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			r.noProcessLeft(t)
		})
	}
}

// stressMake prepares make with args in a copy of the Makefile and scripts/stress.sh.
func stressMake(t *testing.T, env []string, args ...string) *stressRun {
	t.Helper()
	makeBin, err := exec.LookPath("make")
	if err != nil {
		t.Skip("make is not installed")
	}
	r := stressCommand(t, env, nil, makeBin, args...)
	if err := os.Mkdir(filepath.Join(r.cmd.Dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Makefile", "scripts/stress.sh"} {
		data, err := os.ReadFile(filepath.Join(repoRoot(t), name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.cmd.Dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestStressMakeTargetPassesSettingsUnchanged(t *testing.T) {
	for _, pattern := range []string{"^(TestA|TestB)$", "^TestA$|it's $x"} {
		settings := []string{"TESTS=" + pattern, "PKGS=./internal/x ./internal/y", "COUNT=2", "BURNERS=1"}
		for _, asArgs := range []bool{true, false} {
			env, args := []string{"FAKE_LIST=TestA"}, []string{"stress"}
			if asArgs {
				args = append(args, settings...)
			} else {
				env = append(env, settings...)
			}
			r := stressMake(t, env, args...)
			if code, out := r.run(t); code != 0 {
				t.Fatalf("make stress (%q, as arguments %v): exit status %d\n%s", pattern, asArgs, code, out)
			}
			want := []string{"test", "-count=2", "-timeout=20m", "-run", pattern, "./internal/x", "./internal/y"}
			if got := r.argv(t); !slices.Equal(got, want) {
				t.Errorf("make stress (as arguments %v) ran %q, want %q", asArgs, got, want)
			}
			gitConfig, err := os.ReadFile(r.log + ".gitconfig")
			if err != nil {
				t.Fatal(err)
			}
			if string(gitConfig) != "3" {
				t.Errorf("GIT_CONFIG_COUNT = %q, want 3", gitConfig)
			}
			r.noProcessLeft(t)
		}
	}
}

func TestStressMakeTargetFailsWhenGoTestFails(t *testing.T) {
	r := stressMake(t, []string{"BURNERS=1", "FAKE_EXIT=7"}, "stress")
	// make itself exits 2; it reports the recipe's status as "Error 7".
	if code, out := r.run(t); code == 0 || !strings.Contains(out, "Error 7") {
		t.Errorf("exit status = %d, output:\n%s\nwant a failure with status 7", code, out)
	}
	r.noProcessLeft(t)
}

func TestStressIsNotPartOfMakeCheck(t *testing.T) {
	r := stressMake(t, nil, "-n", "check")
	code, out := r.run(t)
	if code != 0 || !strings.Contains(out, "go vet") {
		t.Fatalf("make -n check: exit status %d\n%s", code, out)
	}
	if strings.Contains(out, "stress") {
		t.Errorf("make check would run the stress script:\n%s", out)
	}
}
