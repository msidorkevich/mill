package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSpareProcessesEmptyByDefault(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.SpareProcesses) != 0 || len(cfg.SpareProcessRegexps()) != 0 {
		t.Fatalf("spare_processes = %q (compiled %v), want none by default", cfg.SpareProcesses, cfg.SpareProcessRegexps())
	}
}

func TestSpareProcessesLoadCompiled(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`spare_processes = ['\bDaemon\b', '^/opt/cache-server ']`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	res := cfg.SpareProcessRegexps()
	if len(res) != 2 || res[0].String() != `\bDaemon\b` || res[1].String() != `^/opt/cache-server ` {
		t.Fatalf("compiled spare_processes = %v", res)
	}
	if !res[0].MatchString("/bin/java -cp x.jar Daemon 1") || res[0].MatchString("/bin/java Daemons") {
		t.Fatalf("spare_processes[0] matches wrongly")
	}
}

func TestSpareProcessesInvalidRegexpFailsLoad(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ text, want string }{
		{`spare_processes = ['ok', '(']`, "spare_processes[1]"},
		{`spare_processes = ['']`, "spare_processes[0] must not be empty"},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(tt.text), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Load(%s) err = %v, want one naming %q", tt.text, err, tt.want)
		}
	}
}
