// Package liveconfig reloads .mill/config.toml while mill runs, so settings that can change
// take effect without a restart.
package liveconfig

import (
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/config"
)

// FixedKey is a setting that changes only after mill restarts.
type FixedKey struct {
	// Name is the human name printed in the warning.
	Name string
	// differs reports whether the two configs differ in this setting.
	differs func(a, b config.Config) bool
	// keep copies the setting of old into next.
	keep func(next *config.Config, old config.Config)
}

// FixedKeys lists the settings a reload never applies. The store location and the repository
// root are not config settings: mill derives them from the working directory, so the only
// file setting that moves the store's files is worktree_root.
var FixedKeys = []FixedKey{
	{"store", func(a, b config.Config) bool { return a.WorktreeRoot != b.WorktreeRoot },
		func(n *config.Config, o config.Config) { n.WorktreeRoot = o.WorktreeRoot }},
	{"base_branch", func(a, b config.Config) bool { return a.BaseBranch != b.BaseBranch },
		func(n *config.Config, o config.Config) { n.BaseBranch = o.BaseBranch }},
	{"remote", func(a, b config.Config) bool { return a.Remote != b.Remote },
		func(n *config.Config, o config.Config) { n.Remote = o.Remote }},
	{"host", func(a, b config.Config) bool { return !reflect.DeepEqual(a.Host, b.Host) },
		func(n *config.Config, o config.Config) { n.Host = o.Host }},
}

// LoadFunc loads the config at path.
type LoadFunc func(path string) (config.Config, error)

// StatFunc stats a path; os.Stat is the default.
type StatFunc func(path string) (os.FileInfo, error)

// signature identifies one state of the file.
type signature struct {
	mod  time.Time
	size int64
	err  string
}

// Reloader hands out the current config and reloads it when the file changes. It is safe for
// concurrent use.
type Reloader struct {
	path string
	load LoadFunc
	stat StatFunc
	warn io.Writer

	mu      sync.Mutex
	current config.Config
	seen    signature
	unknown error
}

// New returns a Reloader whose current config is initial. A nil stat means os.Stat; a nil
// warn discards warnings.
func New(path string, load LoadFunc, initial config.Config, stat StatFunc, warn io.Writer) *Reloader {
	if stat == nil {
		stat = os.Stat
	}
	if warn == nil {
		warn = io.Discard
	}
	r := &Reloader{path: path, load: load, stat: stat, warn: warn, current: initial}
	r.seen = r.signature()
	return r
}

func (r *Reloader) signature() signature {
	fi, err := r.stat(r.path)
	if err != nil {
		return signature{err: err.Error()}
	}
	return signature{mod: fi.ModTime(), size: fi.Size()}
}

// Current returns the current config and the live keys (such as budget.task) that changed
// since the previous call. It reloads first when the file's modification time or size changed.
func (r *Reloader) Current() (config.Config, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sig := r.signature()
	if sig == r.seen {
		return r.current, nil
	}
	r.seen = sig
	r.unknown = nil
	if sig.err != "" {
		fmt.Fprintf(r.warn, "config: .mill/config.toml failed to load, keeping the previous config: %s\n", sig.err)
		return r.current, nil
	}
	next, err := r.load(r.path)
	if err != nil {
		if errors.Is(err, config.ErrUnknownKeys) {
			r.unknown = err
		}
		fmt.Fprintf(r.warn, "config: .mill/config.toml failed to load, keeping the previous config: %v\n", err)
		return r.current, nil
	}
	var fixed []string
	for _, k := range FixedKeys {
		if k.differs(r.current, next) {
			fixed = append(fixed, k.Name)
			k.keep(&next, r.current)
		}
	}
	if len(fixed) > 0 {
		fmt.Fprintf(r.warn, "config: %s change only after mill restarts; keeping the old values\n", strings.Join(fixed, ", "))
	}
	changed := changedKeys(r.current, next)
	r.current = next
	return next, changed
}

// UnknownKeys returns the error of the last load when it failed on unknown config keys. It is
// nil after a successful load and after a load that failed for another reason.
func (r *Reloader) UnknownKeys() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unknown
}

// expanded names the struct fields whose sub-keys are reported on their own (budget.task).
var expanded = map[string]bool{"Budget": true, "Runner": true, "Roles": true}

// changedKeys lists the toml keys whose values differ between a and b.
func changedKeys(a, b config.Config) []string {
	var out []string
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	t := va.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		key := tomlName(f)
		if !f.IsExported() || key == "" {
			continue
		}
		if expanded[f.Name] {
			ft := f.Type
			for j := 0; j < ft.NumField(); j++ {
				sf := ft.Field(j)
				sk := tomlName(sf)
				if !sf.IsExported() || sk == "" {
					continue
				}
				if !reflect.DeepEqual(va.Field(i).Field(j).Interface(), vb.Field(i).Field(j).Interface()) {
					out = append(out, key+"."+sk)
				}
			}
			continue
		}
		if !reflect.DeepEqual(va.Field(i).Interface(), vb.Field(i).Interface()) {
			out = append(out, key)
		}
	}
	return out
}

func tomlName(f reflect.StructField) string {
	tag := strings.Split(f.Tag.Get("toml"), ",")[0]
	if tag == "-" {
		return ""
	}
	return tag
}
