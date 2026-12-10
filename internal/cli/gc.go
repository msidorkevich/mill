package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/doctor"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// gcDoc is the document of mill gc --json.
type gcDoc struct {
	Schema    string      `json:"schema"`
	DryRun    bool        `json:"dry_run"`
	OlderThan string      `json:"older_than"`
	Removed   []gcRemoved `json:"removed"`
	// GateResultsDeleted counts the gate_results rows deleted (or, on --dry-run, that would be).
	GateResultsDeleted int `json:"gate_results_deleted"`
	// BytesFreed is the bytes of the removed directories plus the result bytes of the
	// deleted gate results.
	BytesFreed int64 `json:"bytes_freed"`
}

// gcRemoved is one directory gc removed (or would remove), relative to the repository root.
type gcRemoved struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// gcCandidate is a directory gc decided to remove.
type gcCandidate struct {
	path  string // absolute
	bytes int64
}

// gcPlanLayout is the timestamp a plan log directory is named with (newPlanLogDir).
const gcPlanLayout = "20060102-150405"

func runGC(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "gc")
	olderThan := fs.String("older-than", "", "remove what settled before this long ago (a Go duration or <n>d); default gc_retention_days")
	dry := fs.Bool("dry-run", false, "list what would be removed and how much, and remove nothing")
	asJSON := fs.Bool("json", false, "print a mill/gc@1 document")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill gc: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	retention := time.Duration(cfg.GCRetentionDays) * 24 * time.Hour
	if *olderThan != "" {
		if retention, err = gcParseAge(*olderThan); err != nil {
			fmt.Fprintf(env.Stderr, "mill gc: %v\n", err)
			return ExitUsage
		}
	}
	cutoff := env.now().Add(-retention)

	// A running `mill run` scoped to a goal or task covers that goal's or task's directories;
	// an unscoped one works only on tasks that are not landed or dropped, which gc never
	// removes. Live claims are part of GCTasks.
	_, scope, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		return fail(fmt.Errorf("read the run lock %s: %w; nothing was removed, run gc again", paths.RunLock, err))
	}
	if !held {
		scope = runlock.Scope{}
	}
	tasks, err := s.GCTasks(ctx, cutoff)
	if err != nil {
		return fail(err)
	}
	goals, err := s.GCGoals(ctx)
	if err != nil {
		return fail(err)
	}

	runs := filepath.Clean(paths.Runs)
	var skipped []string
	cands, err := gcCandidates(runs, tasks, goals, scope, cutoff, &skipped)
	if err != nil {
		return fail(err)
	}

	doc := gcDoc{Schema: schemaGC, DryRun: *dry, OlderThan: retention.String(), Removed: []gcRemoved{}}
	var failures []string
	dirs := 0
	for _, c := range cands {
		rel, err := filepath.Rel(paths.Root, c.path)
		if err != nil {
			rel = c.path
		}
		if !*dry {
			if err := os.RemoveAll(c.path); err != nil {
				failures = append(failures, fmt.Sprintf("remove %s: %v; fix its permissions and run `mill gc` again", rel, err))
				continue
			}
		}
		dirs++
		doc.Removed = append(doc.Removed, gcRemoved{Path: rel, Bytes: c.bytes})
		doc.BytesFreed += c.bytes
		if !*asJSON {
			fmt.Fprintf(env.Stdout, "%s %s (%s)\n", gcVerb(*dry, "removed", "would remove"), rel, doctor.HumanBytes(c.bytes))
		}
	}

	var rows int
	var gateBytes int64
	if *dry {
		rows, gateBytes, err = s.GateResultsBefore(ctx, cutoff)
	} else {
		rows, gateBytes, err = s.DeleteGateResultsBefore(ctx, cutoff)
	}
	if err != nil {
		failures = append(failures, err.Error())
	} else {
		doc.GateResultsDeleted = rows
		doc.BytesFreed += gateBytes
	}

	if *asJSON {
		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(doc); err != nil {
			return fail(err)
		}
	} else {
		fmt.Fprintf(env.Stdout, "%s %s: %d run directories, %d gate results\n",
			gcVerb(*dry, "freed", "would free"), doctor.HumanBytes(doc.BytesFreed), dirs, doc.GateResultsDeleted)
	}
	for _, sk := range skipped {
		fmt.Fprintf(env.Stderr, "mill gc: skipped %s\n", sk)
	}
	if len(failures) > 0 {
		for _, f := range failures {
			fmt.Fprintf(env.Stderr, "mill gc: %s\n", f)
		}
		return ExitError
	}
	return ExitOK
}

func gcVerb(dry bool, done, would string) string {
	if dry {
		return would
	}
	return done
}

// gcParseAge parses --older-than: a Go duration or <n>d (days).
func gcParseAge(s string) (time.Duration, error) {
	var d time.Duration
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil {
			return 0, fmt.Errorf("--older-than %q: want a Go duration (36h) or <n>d (14d)", s)
		}
		d = time.Duration(days) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(s); err != nil {
			return 0, fmt.Errorf("--older-than %q: want a Go duration (36h) or <n>d (14d)", s)
		}
	}
	if d <= 0 {
		return 0, fmt.Errorf("--older-than %q: must be positive", s)
	}
	return d, nil
}

// gcCandidates decides which directories under runs go, in the order they are reported:
// task run directories, then goal directories left with nothing, then plan directories,
// then old combined-check directories. Every candidate passed gcSafe and has its size
// measured; why a directory was left alone for safety is appended to skipped.
func gcCandidates(runs string, tasks []store.GCTask, goals []store.GCGoal, scope runlock.Scope, cutoff time.Time, skipped *[]string) ([]gcCandidate, error) {
	var out []gcCandidate
	add := func(path string) (bool, error) {
		ok, why, err := gcSafe(runs, path)
		if err != nil || !ok {
			if why != "" {
				*skipped = append(*skipped, why)
			}
			return false, err
		}
		n, err := doctor.DirSize(path)
		if err != nil {
			return false, fmt.Errorf("measure %s: %w; nothing was removed, fix its permissions and run gc again", path, err)
		}
		out = append(out, gcCandidate{path: path, bytes: n})
		return true, nil
	}
	covered := func(goal, task string) bool {
		return (scope.Goal != "" && scope.Goal == goal) || (scope.Task != "" && scope.Task == task)
	}

	// Task run directories, and per goal whether every one of its tasks goes.
	removed := map[string]bool{} // absolute paths of removed task directories
	keepGoal := map[string]bool{}
	for _, t := range tasks {
		if !t.Removable || covered(t.GoalID, t.ID) || gcReserved(t.ID) {
			keepGoal[t.GoalID] = true
			continue
		}
		dir := filepath.Join(runs, filepath.FromSlash(t.ID))
		ok, err := add(dir)
		if err != nil {
			return nil, err
		}
		if ok {
			removed[dir] = true
		} else if _, err := os.Lstat(dir); err == nil {
			keepGoal[t.GoalID] = true // its directory stays, so its goal's does too
		}
	}

	// Goal directories whose every entry was removed above.
	byGoal := map[string]store.GCGoal{}
	for _, g := range goals {
		byGoal[g.ID] = g
	}
	var goalIDs []string
	for _, t := range tasks {
		if t.GoalID != "" && !keepGoal[t.GoalID] && !slices.Contains(goalIDs, t.GoalID) {
			goalIDs = append(goalIDs, t.GoalID)
		}
	}
	sort.Strings(goalIDs)
	for _, id := range goalIDs {
		if covered(id, "") || gcReserved(id) {
			continue
		}
		dir := filepath.Join(runs, filepath.FromSlash(id))
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list %s: %w; nothing was removed, fix its permissions and run gc again", dir, err)
		}
		all := true
		for _, e := range entries {
			if !removed[filepath.Join(dir, e.Name())] {
				all = false
				break
			}
		}
		if all {
			// The goal directory is removed whole: it replaces the entries of its task
			// directories, so no removal is listed or its bytes counted twice.
			ok, err := add(dir)
			if err != nil {
				return nil, err
			}
			if ok {
				var kept []gcCandidate
				for _, c := range out {
					if !strings.HasPrefix(c.path, dir+string(filepath.Separator)) {
						kept = append(kept, c)
					}
				}
				out = kept
			}
		}
	}

	// Plan directories tied to a settled goal.
	plans, err := gcListDir(filepath.Join(runs, "plans"))
	if err != nil {
		return nil, err
	}
	for name, goalID := range gcTiePlans(plans, goals) {
		g := byGoal[goalID]
		settled := g.Status == store.GoalLanded || g.Status == store.GoalDone || g.Status == store.GoalDeleted
		if !settled || !g.Since.Before(cutoff) || covered(goalID, "") {
			continue
		}
		if _, err := add(filepath.Join(runs, "plans", name)); err != nil {
			return nil, err
		}
	}

	// Combined-check directories older than the cutoff, except the latest.
	combined, err := gcListDir(filepath.Join(runs, "combined"))
	if err != nil {
		return nil, err
	}
	latest, latestN := "", -1
	for _, name := range combined {
		if n, err := strconv.Atoi(strings.TrimPrefix(name, "combined-")); err == nil && strings.HasPrefix(name, "combined-") && n > latestN {
			latest, latestN = name, n
		}
	}
	for _, name := range combined {
		if !strings.HasPrefix(name, "combined-") || name == latest {
			continue
		}
		dir := filepath.Join(runs, "combined", name)
		info, err := os.Lstat(dir)
		if err != nil {
			return nil, fmt.Errorf("inspect %s: %w; nothing was removed, run gc again", dir, err)
		}
		if !info.ModTime().Before(cutoff) {
			continue
		}
		if _, err := add(dir); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// gcReserved reports whether a task or goal id would name a directory gc handles on its
// own (plans, combined), so it is never removed as a task or goal directory.
func gcReserved(id string) bool {
	first, _, _ := strings.Cut(id, "/")
	return first == "plans" || first == "combined" || first == "" || first == "." || first == ".."
}

// gcDigits reports whether s is a non-empty run of decimal digits.
func gcDigits(s string) bool {
	_, err := strconv.Atoi(s)
	return s != "" && err == nil && !strings.ContainsAny(s, "+-")
}

// gcListDir returns the sorted names of dir's entries; a missing dir has none.
func gcListDir(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w; nothing was removed, fix its permissions and run gc again", dir, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}

// gcTiePlans ties plan directory names to goals. The store records no plan directory, so
// the tie is made from times: `mill plan` creates the directory, then the goal once the
// planner succeeds. A directory is tied to the first goal created at or after its
// timestamp, and only when it is the latest directory started before that goal, so a
// failed planning run followed by a successful one ties only the successful run's
// directory. A directory whose name is not a plan timestamp, or that no created goal
// follows, is not tied (deleted goals record no creation time) and gc keeps it.
func gcTiePlans(names []string, goals []store.GCGoal) map[string]string {
	var created []store.GCGoal
	for _, g := range goals {
		if !g.CreatedAt.IsZero() {
			created = append(created, g)
		}
	}
	sort.SliceStable(created, func(i, j int) bool { return created[i].CreatedAt.Before(created[j].CreatedAt) })
	latest := map[string]string{} // goal id → latest plan directory before its creation
	for _, name := range names {  // sorted: later timestamps (and -n suffixes) come later
		if len(name) < len(gcPlanLayout) {
			continue
		}
		stamp, suffix := name[:len(gcPlanLayout)], name[len(gcPlanLayout):]
		if n, ok := strings.CutPrefix(suffix, "-"); suffix != "" && (!ok || !gcDigits(n)) {
			continue
		}
		at, err := time.Parse(gcPlanLayout, stamp)
		if err != nil {
			continue
		}
		for _, g := range created {
			if !g.CreatedAt.Truncate(time.Second).Before(at) {
				latest[g.ID] = name
				break
			}
		}
	}
	tied := map[string]string{}
	for goalID, name := range latest {
		tied[name] = goalID
	}
	return tied
}

// gcSafe reports whether path may be removed: it must stay inside runs after
// filepath.Clean, and neither it nor any directory between runs and it may be a symlink
// (gc never follows one). why says why a path was refused.
func gcSafe(runs, path string) (ok bool, why string, err error) {
	clean := filepath.Clean(path)
	rel, err := filepath.Rel(runs, clean)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false, fmt.Sprintf("%s: outside %s", path, runs), nil
	}
	cur := runs
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return false, "", nil // nothing to remove
		}
		if err != nil {
			return false, "", fmt.Errorf("inspect %s: %w; nothing was removed, run gc again", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Sprintf("%s: a symlink, which gc never follows or removes", cur), nil
		}
		if !info.IsDir() {
			return false, fmt.Sprintf("%s: not a directory", cur), nil
		}
	}
	return true, "", nil
}
