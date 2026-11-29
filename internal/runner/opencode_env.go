package runner

import (
	"fmt"
	"os"
	"path/filepath"
)

// OpencodeDataEnv gives opencode its own XDG directories under dataDir: it creates data,
// config, state and cache there and returns the XDG_*_HOME entries pointing at them. An
// empty dataDir returns nil, leaving the inherited XDG variables in place.
func OpencodeDataEnv(dataDir string) ([]string, error) {
	if dataDir == "" {
		return nil, nil
	}
	var env []string
	for _, d := range []struct{ key, name string }{
		{"XDG_DATA_HOME", "data"},
		{"XDG_CONFIG_HOME", "config"},
		{"XDG_STATE_HOME", "state"},
		{"XDG_CACHE_HOME", "cache"},
	} {
		dir := filepath.Join(dataDir, d.name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create opencode data directory %s: %w; fix runner.opencode.data_dir", dir, err)
		}
		env = append(env, d.key+"="+dir)
	}
	return env, nil
}
