package cli

import (
	"fmt"
	"sync"

	"github.com/msidorkevich/mill/internal/config"
)

// warnedSet remembers which config warnings one invocation already printed.
type warnedSet struct {
	mu   sync.Mutex
	seen map[string]bool
}

// first reports whether msg has not been seen yet, and records it.
func (w *warnedSet) first(msg string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.seen[msg] {
		return false
	}
	if w.seen == nil {
		w.seen = map[string]bool{}
	}
	w.seen[msg] = true
	return true
}

// loadConfig loads the config at path and prints each warning (removed keys still set to
// their fixed value) to stderr as `warning: <text>`, once per invocation. Load errors are
// returned unchanged.
func loadConfig(env Env, path string) (config.Config, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return cfg, err
	}
	for _, w := range cfg.Warnings() {
		if env.warned == nil || env.warned.first(w) {
			fmt.Fprintf(env.Stderr, "warning: %s\n", w)
		}
	}
	return cfg, nil
}
