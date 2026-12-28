package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const millUnit = "[Service]\nExecStart=/usr/local/bin/mill run --watch\nRestart=always\n"

type supervisorDirs struct{ unit, linger string }

// supervisorCheck runs doctor on goos with temporary unit and linger directories for user
// "alice" and returns the supervisor check and whether doctor reported one.
func supervisorCheck(t *testing.T, goos string, setup func(d supervisorDirs)) (Check, bool) {
	t.Helper()
	root := t.TempDir()
	d := supervisorDirs{filepath.Join(root, "units"), filepath.Join(root, "linger")}
	for _, p := range []string{d.unit, d.linger} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if setup != nil {
		setup(d)
	}
	o := fakeEnv{tools: goodTools}.opts(t.TempDir())
	o.GOOS, o.UnitDir, o.LingerDir, o.User = goos, d.unit, d.linger, "alice"
	c, ok := byName(Run(context.Background(), o))["supervisor"]
	return c, ok
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func installUnit(t *testing.T, d supervisorDirs, body string) {
	writeFile(t, filepath.Join(d.unit, "mill-run.service"), body)
}

func enableUnit(t *testing.T, d supervisorDirs) {
	wants := filepath.Join(d.unit, "default.target.wants")
	if err := os.MkdirAll(wants, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(d.unit, "mill-run.service"), filepath.Join(wants, "mill-run.service")); err != nil {
		t.Fatal(err)
	}
}

func TestDoctorSupervisorOKWhenInstalledEnabledAndLingering(t *testing.T) {
	t.Parallel()
	c, ok := supervisorCheck(t, "linux", func(d supervisorDirs) {
		installUnit(t, d, millUnit)
		enableUnit(t, d)
		writeFile(t, filepath.Join(d.linger, "alice"), "")
	})
	if !ok || c.Status != OK || c.Detail != "mill-run.service installed and enabled; linger on" {
		t.Fatalf("supervisor = %+v (reported %v), want ok", c, ok)
	}
}

func TestDoctorSupervisorAcceptsAnyUnitName(t *testing.T) {
	t.Parallel()
	c, ok := supervisorCheck(t, "linux", func(d supervisorDirs) {
		writeFile(t, filepath.Join(d.unit, "other.service"), "[Service]\nExecStart=/opt/mill run\n")
		writeFile(t, filepath.Join(d.unit, "unrelated.service"), "[Service]\nExecStart=/bin/true\n")
		wants := filepath.Join(d.unit, "default.target.wants")
		_ = os.MkdirAll(wants, 0o755)
		if err := os.Symlink(filepath.Join(d.unit, "other.service"), filepath.Join(wants, "other.service")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(d.linger, "alice"), "")
	})
	if !ok || c.Status != OK || !strings.HasPrefix(c.Detail, "other.service installed and enabled") {
		t.Fatalf("supervisor = %+v (reported %v), want ok for other.service", c, ok)
	}
}

func TestDoctorSupervisorWarnsWhenNoUnit(t *testing.T) {
	t.Parallel()
	c, ok := supervisorCheck(t, "linux", func(d supervisorDirs) {
		writeFile(t, filepath.Join(d.unit, "unrelated.service"), "[Service]\nExecStart=/bin/true\n")
	})
	if !ok || c.Status != Warn || !strings.Contains(c.Detail, "docs/GUIDE.md#keep-mill-run-running") {
		t.Fatalf("supervisor = %+v (reported %v), want warn naming the Guide section", c, ok)
	}
}

func TestDoctorSupervisorWarnsWhenUnitDirectoryIsMissing(t *testing.T) {
	t.Parallel()
	c, ok := supervisorCheck(t, "linux", func(d supervisorDirs) {
		if err := os.Remove(d.unit); err != nil {
			t.Fatal(err)
		}
	})
	if !ok || c.Status != Warn || !strings.Contains(c.Detail, "docs/GUIDE.md#keep-mill-run-running") {
		t.Fatalf("supervisor = %+v (reported %v), want warn naming the Guide section", c, ok)
	}
}

func TestDoctorSupervisorWarnsWhenUnitNotEnabled(t *testing.T) {
	t.Parallel()
	c, ok := supervisorCheck(t, "linux", func(d supervisorDirs) {
		installUnit(t, d, millUnit)
		writeFile(t, filepath.Join(d.linger, "alice"), "")
	})
	if !ok || c.Status != Warn || !strings.Contains(c.Detail, "systemctl --user enable --now mill-run.service") {
		t.Fatalf("supervisor = %+v (reported %v), want warn with the enable command", c, ok)
	}
}

func TestDoctorSupervisorWarnsWhenNoLinger(t *testing.T) {
	t.Parallel()
	c, ok := supervisorCheck(t, "linux", func(d supervisorDirs) {
		installUnit(t, d, millUnit)
		enableUnit(t, d)
	})
	if !ok || c.Status != Warn || !strings.Contains(c.Detail, "loginctl enable-linger alice") {
		t.Fatalf("supervisor = %+v (reported %v), want warn with the linger command", c, ok)
	}
	if strings.Contains(c.Detail, "systemctl") {
		t.Errorf("supervisor detail %q names the enable command for an enabled unit", c.Detail)
	}
}

func TestDoctorSupervisorSkippedOffLinux(t *testing.T) {
	t.Parallel()
	c, ok := supervisorCheck(t, "darwin", func(d supervisorDirs) {
		installUnit(t, d, millUnit)
	})
	if ok {
		t.Fatalf("supervisor = %+v on darwin, want no supervisor check", c)
	}
}

func TestDoctorSupervisorUnreadableDirectoryWarns(t *testing.T) {
	t.Parallel()
	c, ok := supervisorCheck(t, "linux", func(d supervisorDirs) {
		// A regular file where the directory should be cannot be listed, even as root.
		if err := os.Remove(d.unit); err != nil {
			t.Fatal(err)
		}
		writeFile(t, d.unit, "not a directory")
	})
	if !ok || c.Status != Warn || !strings.Contains(c.Detail, "could not decide") {
		t.Fatalf("supervisor = %+v (reported %v), want a could-not-decide warning, never ok", c, ok)
	}
}
