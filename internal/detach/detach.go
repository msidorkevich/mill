// Package detach starts a mill command that outlives the process that started it.
package detach

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/store"
)

// Start starts exe with args in dir in its own session, so that it has no controlling terminal
// and neither the starter's quit nor a terminal hangup reaches it. Its stdin is /dev/null and
// its stdout and stderr are appended to logPath, whose directory is created when missing. The
// command gets store.OpOriginEnv set to origin. Start releases the process without waiting for
// it and returns its pid.
func Start(exe, dir string, args []string, logPath, origin string) (int, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return 0, fmt.Errorf("create the log directory of %s: %w", logPath, err)
	}
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return 0, fmt.Errorf("open the log %s: %w", logPath, err)
	}
	defer log.Close() // the child holds its own descriptor
	null, err := os.Open(os.DevNull)
	if err != nil {
		return 0, fmt.Errorf("open %s for stdin: %w", os.DevNull, err)
	}
	defer null.Close()
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, log, log
	cmd.SysProcAttr = detachAttr()
	setOrigin(cmd, origin)
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start mill %v: %w", args, err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Process.Release(); err != nil {
		return pid, fmt.Errorf("release mill %v (pid %d): %w", args, pid, err)
	}
	return pid, nil
}

// setOrigin gives cmd the inherited environment with store.OpOriginEnv set to origin,
// replacing an inherited value. Call it after setting cmd.Dir: cmd.Environ sets PWD from it.
func setOrigin(cmd *exec.Cmd, origin string) {
	prefix := store.OpOriginEnv + "="
	env := slices.DeleteFunc(cmd.Environ(), func(kv string) bool { return strings.HasPrefix(kv, prefix) })
	cmd.Env = append(env, prefix+origin)
}
