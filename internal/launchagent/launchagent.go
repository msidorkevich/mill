// Package launchagent installs and removes the per-user launchd agent that restarts
// `mill run` at login (restart_at_login, macOS only).
package launchagent

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// GOOS is the system mill runs on. Only darwin has launchd, so only there does `mill run`
// manage the agent.
const GOOS = runtime.GOOS

// notLoaded is the exit code launchctl prints and bootout return for a service that is not
// loaded ("Could not find service").
const notLoaded = 113

// Launchctl runs launchctl with args and returns its combined output and exit code. err is set
// only when launchctl could not be run at all.
type Launchctl func(ctx context.Context, args ...string) (out string, code int, err error)

// Agent is the launchd agent of one repository.
type Agent struct {
	Home  string // the user's home: the agent lives in <Home>/Library/LaunchAgents
	Label string // the launchd label, also the plist's file name
	UID   int    // the user whose gui domain loads the agent
	Dir   string // the working directory of the program: the repository root
	Log   string // where the program's stdout and stderr go; "" = /dev/null
	// Env holds environment variables (NAME=VALUE) the program runs with, e.g. PATH: launchd
	// starts agents with a minimal environment.
	Env       []string
	Launchctl Launchctl
}

// Path is the agent's plist file: ~/Library/LaunchAgents/<label>.plist under home.
func Path(home, label string) string {
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

func (a Agent) path() string    { return Path(a.Home, a.Label) }
func (a Agent) domain() string  { return "gui/" + strconv.Itoa(a.UID) }
func (a Agent) service() string { return a.domain() + "/" + a.Label }

// Install writes the agent's plist, which runs argv in a.Dir at login (RunAtLoad), and loads
// it with `launchctl bootstrap gui/<uid>`. It is idempotent: an agent already loaded with the
// same plist is left as it is, and one loaded with another plist is unloaded and loaded again.
func Install(ctx context.Context, a Agent, argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("install launchd agent %s: no program to run; pass the command line of the agent", a.Label)
	}
	p := a.path()
	body := a.plist(argv)
	old, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("install launchd agent %s: read %s: %w; check its permissions or delete it", a.Label, p, err)
	}
	loaded, err := a.loaded(ctx)
	if err != nil {
		return err
	}
	if loaded && bytes.Equal(old, body) {
		return nil
	}
	if err := writeFile(p, body); err != nil {
		return fmt.Errorf("install launchd agent %s: %w; check that %s is writable", a.Label, err, filepath.Dir(p))
	}
	if loaded {
		if err := a.bootout(ctx); err != nil {
			return err
		}
	}
	out, code, err := a.Launchctl(ctx, "bootstrap", a.domain(), p)
	if err != nil {
		return fmt.Errorf("install launchd agent %s: run launchctl bootstrap: %w; check that launchctl is on PATH", a.Label, err)
	}
	if code != 0 {
		return fmt.Errorf("install launchd agent %s: launchctl bootstrap %s %s exited %d: %s; check the plist with `plutil -lint %s`",
			a.Label, a.domain(), p, code, strings.TrimSpace(out), p)
	}
	return nil
}

// Remove deletes the agent's plist and unloads it with `launchctl bootout`. Removing an agent
// that is not installed or not loaded is not an error. The file goes first: bootout ends the
// agent's process, which may be the caller.
func Remove(ctx context.Context, a Agent) error {
	p := a.path()
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove launchd agent %s: delete %s: %w; delete it by hand, then run `launchctl bootout %s`", a.Label, p, err, a.service())
	}
	loaded, err := a.loaded(ctx)
	if err != nil || !loaded {
		return err
	}
	return a.bootout(ctx)
}

// loaded reports whether the agent is loaded in the user's gui domain (`launchctl print`).
func (a Agent) loaded(ctx context.Context) (bool, error) {
	out, code, err := a.Launchctl(ctx, "print", a.service())
	if err != nil {
		return false, fmt.Errorf("launchd agent %s: run launchctl print: %w; check that launchctl is on PATH", a.Label, err)
	}
	switch code {
	case 0:
		return true, nil
	case notLoaded:
		return false, nil
	}
	return false, fmt.Errorf("launchd agent %s: cannot tell whether it is loaded: launchctl print %s exited %d: %s; run it by hand to see why",
		a.Label, a.service(), code, strings.TrimSpace(out))
}

// bootout unloads the agent; one that is no longer loaded is not an error.
func (a Agent) bootout(ctx context.Context) error {
	out, code, err := a.Launchctl(ctx, "bootout", a.service())
	if err != nil {
		return fmt.Errorf("unload launchd agent %s: run launchctl bootout: %w; check that launchctl is on PATH", a.Label, err)
	}
	if code != 0 && code != notLoaded {
		return fmt.Errorf("unload launchd agent %s: launchctl bootout %s exited %d: %s; run it by hand to see why",
			a.Label, a.service(), code, strings.TrimSpace(out))
	}
	return nil
}

// plist renders the agent's property list. AbandonProcessGroup keeps a run the program starts
// detached alive when the program exits.
func (a Agent) plist(argv []string) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	key := func(k string) { fmt.Fprintf(&b, "\t<key>%s</key>\n", esc(k)) }
	str := func(indent, s string) { fmt.Fprintf(&b, "%s<string>%s</string>\n", indent, esc(s)) }
	key("Label")
	str("\t", a.Label)
	key("ProgramArguments")
	b.WriteString("\t<array>\n")
	for _, arg := range argv {
		str("\t\t", arg)
	}
	b.WriteString("\t</array>\n")
	key("WorkingDirectory")
	str("\t", a.Dir)
	key("RunAtLoad")
	b.WriteString("\t<true/>\n")
	key("AbandonProcessGroup")
	b.WriteString("\t<true/>\n")
	if len(a.Env) > 0 {
		key("EnvironmentVariables")
		b.WriteString("\t<dict>\n")
		for _, kv := range a.Env {
			k, v, _ := strings.Cut(kv, "=")
			fmt.Fprintf(&b, "\t\t<key>%s</key>\n", esc(k))
			str("\t\t", v)
		}
		b.WriteString("\t</dict>\n")
	}
	log := a.Log
	if log == "" {
		log = os.DevNull
	}
	key("StandardOutPath")
	str("\t", log)
	key("StandardErrorPath")
	str("\t", log)
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes()
}

func esc(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s)) // a strings.Builder never fails a write
	return b.String()
}

// writeFile writes body to p through a temporary file renamed into place.
func writeFile(p string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(p), err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".mill-agent-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", p, err)
	}
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return fmt.Errorf("write %s: %w", p, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("write %s: %w", p, err)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("write %s: %w", p, err)
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("write %s: %w", p, err)
	}
	return nil
}

// Exec is the Launchctl that runs the program at path.
func Exec(path string) Launchctl {
	return func(ctx context.Context, args ...string) (string, int, error) {
		out, err := exec.CommandContext(ctx, path, args...).CombinedOutput()
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() >= 0 {
			return string(out), exit.ExitCode(), nil
		}
		if err != nil {
			return string(out), -1, err
		}
		return string(out), 0, nil
	}
}
