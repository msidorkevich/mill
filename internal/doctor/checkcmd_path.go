package doctor

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
)

// shellWords are the shell builtins and keywords a check_cmd may start with: they are never
// on PATH, and the shell runs them itself.
var shellWords = []string{
	"!", ".", ":", "[", "[[", "{", "(", "cd", "case", "command", "eval", "exec", "export",
	"for", "if", "set", "source", "test", "true", "false", "until", "while",
}

// checkCmdPath warns when the program check_cmd starts with (after its NAME=value
// assignments) is not on mill's own PATH: the gate runs check_cmd in a non-interactive
// shell, which would fail with exit 127. ok is false when there is nothing to report: an
// empty check_cmd, a shell builtin, a path, or a program that is found.
func checkCmdPath(checkCmd string) (Check, bool) {
	prog := gate.CommandProgram(checkCmd)
	if prog == "" || strings.ContainsRune(prog, '/') || slices.Contains(shellWords, prog) {
		return Check{}, false
	}
	if _, err := exec.LookPath(prog); err == nil {
		return Check{}, false
	}
	return Check{Name: "check_cmd", Status: Warn, Detail: fmt.Sprintf(
		"`%s`, the program check_cmd runs, is not on PATH: the gate will fail with \"command not found\"; put it on PATH for non-interactive shells (e.g. in ~/.zshenv or ~/.profile), or name it by its full path in check_cmd", prog)}, true
}
