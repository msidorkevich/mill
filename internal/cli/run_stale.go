package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/binstale"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// staleCheckInterval is how often a run checks for a replaced mill binary or config keys
// this mill does not know.
const staleCheckInterval = time.Minute

// unknownKeysReporter is the part of the live config reloader the stale check reads.
type unknownKeysReporter interface {
	UnknownKeys() error
}

// startStaleCheck watches, on each wait of env.StaleWait, whether the mill binary
// (env.Executable) was replaced since the run started and whether .mill/config.toml has keys
// this mill does not know. On the first finding it prints one line saying to restart the run
// and marks lock stale; it then checks only the schema. env.liveConfig, when set, is read
// before each config check so a changed file is reloaded. On every wait it also checks the
// schema of the stores the invocation opened (env.schema): a database migrated by a newer
// mill prints one line, marks lock stale and stops the run through env.schema, so Run exits
// with ExitSchemaNewer. The returned stop ends the check and waits for it.
func startStaleCheck(ctx context.Context, env Env, lock *runlock.Lock, reloader unknownKeysReporter) (stop func()) {
	var watch *binstale.Watch
	exe, err := env.executable()
	if err == nil {
		watch, err = binstale.New(exe, nil)
	}
	if err != nil {
		fmt.Fprintf(env.Stdout, "mill run: cannot watch the mill binary for a newer build: %v; restart the run by hand after you rebuild mill\n", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		lastErr, lastSchemaErr := "", ""
		stale := false
		for env.staleWait(ctx, staleCheckInterval) {
			if newer := schemaFinding(ctx, env, &lastSchemaErr); newer != nil {
				fmt.Fprintf(env.Stdout, "mill run: %s\n", newer.Error())
				if err := lock.MarkStale(newer.Error()); err != nil {
					fmt.Fprintf(env.Stdout, "mill run: %v\n", err)
				}
				env.schema.stopNewerSchema(newer)
				return
			}
			if stale {
				continue
			}
			line, reason := staleFinding(env, exe, watch, reloader, &lastErr)
			if line == "" {
				continue
			}
			fmt.Fprintln(env.Stdout, line)
			if err := lock.MarkStale(reason); err != nil {
				fmt.Fprintf(env.Stdout, "mill run: %v\n", err)
			}
			stale = true
		}
	}()
	return func() {
		cancel()
		wg.Wait()
	}
}

// schemaFinding checks the schema of each store the invocation opened and returns the first
// newer-schema error. A check that cannot read the version is printed once per distinct
// error and is not a finding.
func schemaFinding(ctx context.Context, env Env, lastErr *string) *store.SchemaNewerError {
	for _, s := range env.schema.openedStores() {
		err := s.CheckSchema(ctx)
		if err == nil {
			continue
		}
		var newer *store.SchemaNewerError
		if errors.As(err, &newer) {
			return newer
		}
		if ctx.Err() != nil {
			return nil // the run is ending; the failed read says nothing about the database
		}
		if msg := err.Error(); msg != *lastErr {
			*lastErr = msg
			fmt.Fprintf(env.Stdout, "mill run: checking the mill database for a newer schema failed: %v; the check runs again in a minute\n", err)
		}
	}
	return nil
}

// staleFinding returns the line to print and the lock's stale reason when the run is stale,
// or empty strings. A failed binary check is printed once per distinct error and is not a
// finding.
func staleFinding(env Env, exe string, watch *binstale.Watch, reloader unknownKeysReporter, lastErr *string) (line, reason string) {
	if watch != nil {
		why, changed, err := watch.Changed()
		if err != nil {
			if msg := err.Error(); msg != *lastErr {
				*lastErr = msg
				fmt.Fprintf(env.Stdout, "mill run: checking the mill binary for a newer build failed: %v; the check runs again in a minute\n", err)
			}
		} else if changed {
			return fmt.Sprintf("mill run: this run uses an older mill binary than %s (%s); restart it", exe, why), why
		}
	}
	if reloader == nil {
		return "", ""
	}
	if env.liveConfig != nil {
		env.liveConfig()
	}
	if err := reloader.UnknownKeys(); err != nil {
		keys := unknownKeyList(err)
		return fmt.Sprintf("mill run: .mill/config.toml has keys this mill does not know (%s); restart it with a newer mill", keys),
			fmt.Sprintf(".mill/config.toml has keys this mill does not know (%s)", keys)
	}
	return "", ""
}

// unknownKeyList returns the keys named by an error wrapping config.ErrUnknownKeys, or the
// whole error when it names none.
func unknownKeyList(err error) string {
	msg := err.Error()
	prefix := config.ErrUnknownKeys.Error() + ": "
	if i := strings.Index(msg, prefix); i >= 0 {
		return msg[i+len(prefix):]
	}
	return msg
}
