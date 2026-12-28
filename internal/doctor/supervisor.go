package doctor

import (
	"bufio"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
)

const supervisorGuide = "docs/GUIDE.md#keep-mill-run-running"

// checkSupervisor looks for a systemd user unit whose ExecStart runs `mill run`, whether it is
// enabled (a symlink in a *.wants directory of the unit directory) and whether linger is on
// for the user (so the unit survives logout). ok is false off Linux: then there is nothing to
// check. It reads files only and never calls systemctl. A directory it cannot read warns: the
// check never passes undecided.
func checkSupervisor(opts Options) (c Check, ok bool) {
	if opts.GOOS != "linux" {
		return Check{}, false
	}
	c = Check{Name: "supervisor", Status: Warn}
	unitDir := opts.UnitDir
	if unitDir == "" {
		if x := opts.Getenv("XDG_CONFIG_HOME"); x != "" {
			unitDir = filepath.Join(x, "systemd", "user")
		} else if h := opts.Getenv("HOME"); h != "" {
			unitDir = filepath.Join(h, ".config", "systemd", "user")
		} else {
			c.Detail = "could not decide whether a systemd user unit keeps mill run up: neither XDG_CONFIG_HOME nor HOME is set; set one, or see " + supervisorGuide
			return c, true
		}
	}
	lingerDir := opts.LingerDir
	if lingerDir == "" {
		lingerDir = "/var/lib/systemd/linger"
	}
	name := opts.User
	if name == "" {
		name = opts.Getenv("USER")
	}
	if name == "" {
		if u, err := user.Current(); err == nil {
			name = u.Username
		}
	}

	entries, err := os.ReadDir(unitDir)
	if err != nil {
		if os.IsNotExist(err) {
			c.Detail = noUnitDetail(unitDir)
			return c, true
		}
		c.Detail = fmt.Sprintf("could not decide whether a systemd user unit keeps mill run up: read %s: %v; fix its permissions, or see %s", unitDir, err, supervisorGuide)
		return c, true
	}
	var units []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".service") {
			continue
		}
		runs, err := unitRunsMill(filepath.Join(unitDir, e.Name()))
		if err != nil {
			c.Detail = fmt.Sprintf("could not decide whether a systemd user unit keeps mill run up: %v; fix its permissions, or see %s", err, supervisorGuide)
			return c, true
		}
		if runs {
			units = append(units, e.Name())
		}
	}
	if len(units) == 0 {
		c.Detail = noUnitDetail(unitDir)
		return c, true
	}
	sort.Strings(units)

	unit := units[0]
	enabled := false
	for _, u := range units {
		en, err := unitEnabled(unitDir, u)
		if err != nil {
			c.Detail = fmt.Sprintf("could not decide whether %s is enabled: %v; fix its permissions, or see %s", u, err, supervisorGuide)
			return c, true
		}
		if en {
			unit, enabled = u, true
			break
		}
	}
	var missing []string
	if !enabled {
		missing = append(missing, fmt.Sprintf("%s is installed but not enabled: run systemctl --user enable --now %s", unit, unit))
	}
	if name == "" {
		missing = append(missing, "could not decide whether linger is on: the user name is unknown; set USER, or run loginctl enable-linger <user>")
	} else if _, err := os.Stat(filepath.Join(lingerDir, name)); err != nil {
		if os.IsNotExist(err) {
			missing = append(missing, fmt.Sprintf("linger is off, so mill run stops at logout: run loginctl enable-linger %s", name))
		} else {
			missing = append(missing, fmt.Sprintf("could not decide whether linger is on: %v; run loginctl enable-linger %s", err, name))
		}
	}
	if len(missing) > 0 {
		c.Detail = strings.Join(missing, "; ")
		return c, true
	}
	c.Status, c.Detail = OK, unit+" installed and enabled; linger on"
	return c, true
}

func noUnitDetail(unitDir string) string {
	return fmt.Sprintf("no systemd user unit in %s runs mill run, so nothing restarts it after a crash or reboot; see %s", unitDir, supervisorGuide)
}

// unitRunsMill reports whether an ExecStart line of the unit file runs `mill run`.
func unitRunsMill(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		rest, found := strings.CutPrefix(line, "ExecStart=")
		if !found {
			continue
		}
		f := strings.Fields(strings.TrimLeft(strings.TrimSpace(rest), "@-+!:"))
		for i := 0; i+1 < len(f); i++ {
			if filepath.Base(strings.Trim(f[i], `"'`)) == "mill" && f[i+1] == "run" {
				return true, nil
			}
		}
	}
	if err := sc.Err(); err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	return false, nil
}

// unitEnabled reports whether a *.wants directory under unitDir holds a symlink named unit.
func unitEnabled(unitDir, unit string) (bool, error) {
	dirs, err := filepath.Glob(filepath.Join(unitDir, "*.wants"))
	if err != nil {
		return false, err
	}
	for _, d := range dirs {
		fi, err := os.Lstat(filepath.Join(d, unit))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return false, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return true, nil
		}
	}
	return false, nil
}
