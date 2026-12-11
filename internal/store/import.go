package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ImportedGoal is one legacy goal and the ID it has in the shared store. Present is true when
// the goal was already in the shared store (it was moved there earlier) and nothing was copied.
type ImportedGoal struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Present bool   `json:"present,omitempty"`
}

// ImportResult reports what ImportLegacy copied.
type ImportResult struct {
	Goals  []ImportedGoal `json:"goals"`
	Tasks  int            `json:"tasks"`
	Events int            `json:"events"`
}

// importFinishedGoal reports whether a goal in status is finished (landed, done or dropped), so
// its ID may be renumbered. Goals have no dropped status of their own; "dropped" is accepted
// for stores that recorded one.
func importFinishedGoal(status string) bool {
	switch status {
	case GoalLanded, GoalDone, TaskDropped:
		return true
	}
	return false
}

// ImportLegacy copies the per-repository store at legacyPath into this store in one
// transaction: goals, tasks, deps, attempts and their process groups, branches, passed gate
// results, flaky test fixes and events, recording repo on every goal and task. Task claims and gate slots belong
// to running processes and are not copied.
//
// A legacy goal whose ID is free keeps it; one whose ID is taken gets the next global goal
// number, and its task IDs and the references in deps, attempts, branches and events are
// rewritten. Branch names stay as recorded. When a goal under a taken ID is still in flight
// (not landed, done or dropped) nothing is imported. A goal or task already in this store
// (same ID and creation time, as left by moving the legacy store here) is not copied again.
//
// The legacy store is attached read-only; when its schema is older than this build, a
// migrated temporary copy is imported instead and the legacy file is left unchanged.
func (s *Store) ImportLegacy(ctx context.Context, legacyPath string, repo Repo) (ImportResult, error) {
	if repo.Root == "" {
		return ImportResult{}, errors.New("import a legacy store: the repository root is empty; pass the root of the git repository")
	}
	src, cleanup, err := importLegacySource(ctx, legacyPath)
	if err != nil {
		return ImportResult{}, err
	}
	defer cleanup()

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return ImportResult{}, fmt.Errorf("import %s: get a connection: %w", legacyPath, err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS legacy`, importReadOnlyURI(src)); err != nil {
		return ImportResult{}, fmt.Errorf("import %s: attach it read-only: %w", legacyPath, err)
	}
	res, err := s.importLegacyAttached(ctx, conn, repo)
	if _, detachErr := conn.ExecContext(ctx, `DETACH DATABASE legacy`); detachErr != nil {
		detachErr = fmt.Errorf("detach %s: %w", legacyPath, detachErr)
		if err == nil {
			// The import committed; report it and the cleanup failure together.
			return res, fmt.Errorf("imported %s but %w; restart mill", legacyPath, detachErr)
		}
		err = errors.Join(err, detachErr)
	}
	if err != nil {
		return ImportResult{}, fmt.Errorf("import %s: %w", legacyPath, err)
	}
	return res, nil
}

// importReadOnlyURI returns the SQLite URI that opens path read-only.
func importReadOnlyURI(path string) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro"}
	if !strings.HasPrefix(u.Path, "/") {
		u.Path = "/" + u.Path
	}
	return u.String()
}

// importLegacySource checks the schema version of the legacy store at path and returns the
// file to attach: path itself at this build's version, or a migrated copy in a temporary
// directory when it is older. cleanup removes the copy.
func importLegacySource(ctx context.Context, path string) (src string, cleanup func(), err error) {
	cleanup = func() {}
	if _, err := os.Stat(path); err != nil {
		return "", cleanup, fmt.Errorf("legacy store %s: %w", path, err)
	}
	db, err := sql.Open("sqlite", importReadOnlyURI(path))
	if err != nil {
		return "", cleanup, fmt.Errorf("open the legacy store %s read-only: %w", path, err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return "", cleanup, fmt.Errorf("read the schema version of the legacy store %s: %w", path, err)
	}
	switch {
	case version == 0:
		return "", cleanup, fmt.Errorf("%s is not a mill store (it has no schema version); check the path", path)
	case version > LatestVersion:
		return "", cleanup, fmt.Errorf("the legacy store %s has schema version %d, newer than this mill (%d); upgrade mill, then run mill import again", path, version, LatestVersion)
	case version == LatestVersion:
		return path, cleanup, nil
	}
	dir, err := os.MkdirTemp("", "mill-import-*")
	if err != nil {
		return "", cleanup, fmt.Errorf("create a temporary directory to migrate a copy of %s: %w", path, err)
	}
	cleanup = func() { os.RemoveAll(dir) }
	cp := filepath.Join(dir, "legacy.db")
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, cp); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("copy the legacy store %s to migrate it: %w", path, err)
	}
	m, err := Open(ctx, cp, Options{})
	if err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("migrate a copy of the legacy store %s from schema v%d: %w", path, version, err)
	}
	if err := m.Close(); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("close the migrated copy of %s: %w", path, err)
	}
	return cp, cleanup, nil
}

// importGoalNumber returns the number of a goal ID gN, or false when id has another form.
func importGoalNumber(id string) (int, bool) {
	if !strings.HasPrefix(id, "g") {
		return 0, false
	}
	n, err := strconv.Atoi(id[1:])
	return n, err == nil
}

// importStrings runs a query that returns one text column and collects it.
func importStrings(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// importLegacyAttached imports the attached legacy schema inside one transaction on conn.
func (s *Store) importLegacyAttached(ctx context.Context, conn *sql.Conn, repo Repo) (ImportResult, error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return ImportResult{}, err
	}
	defer tx.Rollback()

	// IDs taken in the shared store, by the rule CreateGoal uses.
	takenList, err := importStrings(ctx, tx, `SELECT id FROM main.goals
		UNION SELECT id FROM main.deleted_goals`)
	if err != nil {
		return ImportResult{}, fmt.Errorf("read the goal IDs of the shared store: %w", err)
	}
	taken := map[string]bool{}
	maxNum := 0
	for _, id := range takenList {
		taken[id] = true
		if n, ok := importGoalNumber(id); ok && n > maxNum {
			maxNum = n
		}
	}

	// Legacy goals, with their status and whether the shared store already holds them.
	type legacyGoal struct {
		id, status string
		row        bool // has a goals row (not only events of a deleted goal)
		present    bool
	}
	var goals []legacyGoal
	rows, err := tx.QueryContext(ctx, `SELECT l.id, l.status, EXISTS (SELECT 1 FROM main.goals m
			WHERE m.id = l.id AND m.created_at = l.created_at AND m.repo_root IN ('', ?))
		FROM legacy.goals l`, repo.Root)
	if err != nil {
		return ImportResult{}, fmt.Errorf("read the legacy goals: %w", err)
	}
	seen := map[string]bool{}
	for rows.Next() {
		g := legacyGoal{row: true}
		if err := rows.Scan(&g.id, &g.status, &g.present); err != nil {
			rows.Close()
			return ImportResult{}, fmt.Errorf("read the legacy goals: %w", err)
		}
		seen[g.id] = true
		goals = append(goals, g)
	}
	if err := rows.Close(); err != nil {
		return ImportResult{}, fmt.Errorf("read the legacy goals: %w", err)
	}
	if err := rows.Err(); err != nil {
		return ImportResult{}, fmt.Errorf("read the legacy goals: %w", err)
	}
	// Goals that only events or tasks still name (deleted goals) are renumbered too, so their
	// history never mixes with a shared goal of the same ID.
	refs, err := importStrings(ctx, tx, `SELECT goal_id FROM legacy.events WHERE goal_id IS NOT NULL
		UNION SELECT goal_id FROM legacy.tasks WHERE goal_id IS NOT NULL`)
	if err != nil {
		return ImportResult{}, fmt.Errorf("read the goal IDs the legacy events name: %w", err)
	}
	for _, id := range refs {
		if !seen[id] {
			seen[id] = true
			goals = append(goals, legacyGoal{id: id})
		}
	}
	for _, g := range goals {
		if n, ok := importGoalNumber(g.id); ok && n > maxNum {
			maxNum = n
		}
	}
	sort.Slice(goals, func(i, j int) bool {
		ni, oki := importGoalNumber(goals[i].id)
		nj, okj := importGoalNumber(goals[j].id)
		if oki != okj {
			return oki
		}
		if oki && ni != nj {
			return ni < nj
		}
		return goals[i].id < goals[j].id
	})

	var inFlight []string
	for _, g := range goals {
		if g.row && !g.present && taken[g.id] && !importFinishedGoal(g.status) {
			inFlight = append(inFlight, fmt.Sprintf("goal %s is still in flight and %s is taken in the shared store; land, finish or drop it with the legacy store, then run mill import again", g.id, g.id))
		}
	}
	if len(inFlight) > 0 {
		return ImportResult{}, errors.New(strings.Join(inFlight, "\n"))
	}

	var res ImportResult
	goalMap := map[string]string{} // renumbered goals only
	next := maxNum
	for _, g := range goals {
		to := g.id
		if !g.present && taken[g.id] {
			next++
			to = "g" + strconv.Itoa(next)
			goalMap[g.id] = to
		}
		if g.row {
			res.Goals = append(res.Goals, ImportedGoal{From: g.id, To: to, Present: g.present})
		}
	}

	// Legacy tasks: their new IDs, and those the shared store already holds.
	type legacyTask struct {
		id, goal string
		present  bool
		taken    bool
	}
	var tasks []legacyTask
	rows, err = tx.QueryContext(ctx, `SELECT l.id, COALESCE(l.goal_id, ''),
			EXISTS (SELECT 1 FROM main.tasks m WHERE m.id = l.id AND m.created_at = l.created_at AND m.repo_root IN ('', ?)),
			EXISTS (SELECT 1 FROM main.tasks m WHERE m.id = l.id)
		FROM legacy.tasks l ORDER BY l.id`, repo.Root)
	if err != nil {
		return ImportResult{}, fmt.Errorf("read the legacy tasks: %w", err)
	}
	for rows.Next() {
		var t legacyTask
		if err := rows.Scan(&t.id, &t.goal, &t.present, &t.taken); err != nil {
			rows.Close()
			return ImportResult{}, fmt.Errorf("read the legacy tasks: %w", err)
		}
		tasks = append(tasks, t)
	}
	if err := rows.Close(); err != nil {
		return ImportResult{}, fmt.Errorf("read the legacy tasks: %w", err)
	}
	if err := rows.Err(); err != nil {
		return ImportResult{}, fmt.Errorf("read the legacy tasks: %w", err)
	}
	taskMap := map[string]string{} // renumbered tasks only
	var taskConflicts []string
	for i, t := range tasks {
		g, local := SplitTaskID(t.id)
		if to, ok := goalMap[t.goal]; ok && g == t.goal {
			taskMap[t.id] = TaskID(to, local)
			tasks[i].present = false
			continue
		}
		if t.taken && !t.present {
			taskConflicts = append(taskConflicts, t.id)
		}
	}
	if len(taskConflicts) > 0 {
		return ImportResult{}, fmt.Errorf("task IDs %s are taken in the shared store by other tasks; drop or rename them in the legacy store, then run mill import again", strings.Join(taskConflicts, ", "))
	}

	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE import_goal_map (old TEXT PRIMARY KEY, new TEXT NOT NULL);
		CREATE TEMP TABLE import_task_map (old TEXT PRIMARY KEY, new TEXT NOT NULL);
		CREATE TEMP TABLE import_skip_goal (id TEXT PRIMARY KEY);
		CREATE TEMP TABLE import_skip_task (id TEXT PRIMARY KEY);`); err != nil {
		return ImportResult{}, fmt.Errorf("create the ID mapping tables: %w", err)
	}
	for from, to := range goalMap {
		if _, err := tx.ExecContext(ctx, `INSERT INTO temp.import_goal_map (old, new) VALUES (?, ?)`, from, to); err != nil {
			return ImportResult{}, fmt.Errorf("record goal %s as %s: %w", from, to, err)
		}
	}
	for _, g := range goals {
		if g.present {
			if _, err := tx.ExecContext(ctx, `INSERT INTO temp.import_skip_goal (id) VALUES (?)`, g.id); err != nil {
				return ImportResult{}, fmt.Errorf("record goal %s as already imported: %w", g.id, err)
			}
		}
	}
	for from, to := range taskMap {
		if _, err := tx.ExecContext(ctx, `INSERT INTO temp.import_task_map (old, new) VALUES (?, ?)`, from, to); err != nil {
			return ImportResult{}, fmt.Errorf("record task %s as %s: %w", from, to, err)
		}
	}
	for _, t := range tasks {
		if t.present {
			if _, err := tx.ExecContext(ctx, `INSERT INTO temp.import_skip_task (id) VALUES (?)`, t.id); err != nil {
				return ImportResult{}, fmt.Errorf("record task %s as already imported: %w", t.id, err)
			}
		} else {
			res.Tasks++
		}
	}

	// Branch names are unique across the shared store and stay as recorded.
	clash, err := importStrings(ctx, tx, `SELECT l.name || ' (task ' || l.task_id || ')' FROM legacy.branches l
		JOIN main.branches m ON m.name = l.name
		WHERE l.task_id NOT IN (SELECT id FROM temp.import_skip_task) ORDER BY l.name`)
	if err != nil {
		return ImportResult{}, fmt.Errorf("compare branch names: %w", err)
	}
	if len(clash) > 0 {
		return ImportResult{}, fmt.Errorf("branches %s are already recorded in the shared store for other tasks; clean those tasks up (mill clean) in the repository that owns them, then run mill import again", strings.Join(clash, ", "))
	}

	var offset int64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(
			COALESCE((SELECT MAX(id) FROM main.attempts), 0),
			COALESCE((SELECT seq FROM main.sqlite_sequence WHERE name = 'attempts'), 0))`).Scan(&offset); err != nil {
		return ImportResult{}, fmt.Errorf("read the last attempt ID of the shared store: %w", err)
	}

	const (
		goalExpr = `COALESCE((SELECT new FROM temp.import_goal_map WHERE old = %[1]s), %[1]s)`
		taskExpr = `COALESCE((SELECT new FROM temp.import_task_map WHERE old = %[1]s), %[1]s)`
		skipTask = `NOT IN (SELECT id FROM temp.import_skip_task)`
	)
	off := strconv.FormatInt(offset, 10)
	copies := []struct {
		table, verb, where string
		set                map[string]string
	}{
		{"goals", "INSERT", `id NOT IN (SELECT id FROM temp.import_skip_goal)`,
			map[string]string{"id": fmt.Sprintf(goalExpr, "id")}},
		{"tasks", "INSERT", "id " + skipTask,
			map[string]string{"id": fmt.Sprintf(taskExpr, "id"), "goal_id": fmt.Sprintf(goalExpr, "goal_id")}},
		{"deps", "INSERT", "task_id " + skipTask,
			map[string]string{"task_id": fmt.Sprintf(taskExpr, "task_id"), "depends_on": fmt.Sprintf(taskExpr, "depends_on")}},
		{"attempts", "INSERT", "task_id " + skipTask,
			map[string]string{"id": "id + " + off, "task_id": fmt.Sprintf(taskExpr, "task_id")}},
		{"attempt_groups", "INSERT", "attempt_id IN (SELECT id FROM legacy.attempts WHERE task_id " + skipTask + ")",
			map[string]string{"attempt_id": "attempt_id + " + off}},
		{"branches", "INSERT", "task_id " + skipTask,
			map[string]string{"task_id": fmt.Sprintf(taskExpr, "task_id")}},
		{"gate_results", "INSERT OR IGNORE", "1",
			map[string]string{"task_id": fmt.Sprintf(taskExpr, "task_id")}},
		// A row whose goal was deleted is not open and never will be: it is left out.
		{"flaky_fixes", "INSERT", "goal_id IN (SELECT id FROM legacy.goals WHERE id NOT IN (SELECT id FROM temp.import_skip_goal))",
			map[string]string{"goal_id": fmt.Sprintf(goalExpr, "goal_id"), "first_task": fmt.Sprintf(taskExpr, "first_task")}},
	}
	for _, c := range copies {
		if err := importCopyTable(ctx, tx, c.table, c.verb, c.where, c.set); err != nil {
			return ImportResult{}, err
		}
	}
	// Imported goals and tasks record repo; those already present get it when they have none.
	for _, u := range []struct{ table, expr, skip string }{
		{"goals", goalExpr, "temp.import_skip_goal"},
		{"tasks", taskExpr, "temp.import_skip_task"},
	} {
		if _, err := tx.ExecContext(ctx, `UPDATE main.`+u.table+` SET repo_root = ?, repo_remote = ?
			WHERE id IN (SELECT `+fmt.Sprintf(u.expr, "l.id")+` FROM legacy.`+u.table+` l
				WHERE l.id NOT IN (SELECT id FROM `+u.skip+`))`, repo.Root, repo.Remote); err != nil {
			return ImportResult{}, fmt.Errorf("record repository %s on the imported %s: %w", repo, u.table, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE main.`+u.table+` SET repo_root = ?, repo_remote = ?
			WHERE repo_root = '' AND id IN (SELECT id FROM `+u.skip+`)`, repo.Root, repo.Remote); err != nil {
			return ImportResult{}, fmt.Errorf("record repository %s on the %s already in the shared store: %w", repo, u.table, err)
		}
	}

	// The fixes of flaky tests belong to the repository of their goals.
	if _, err := tx.ExecContext(ctx, `UPDATE main.flaky_fixes SET repo_root = ?
		WHERE goal_id IN (SELECT `+fmt.Sprintf(goalExpr, "l.id")+` FROM legacy.goals l)`, repo.Root); err != nil {
		return ImportResult{}, fmt.Errorf("record repository %s on the imported flaky_fixes: %w", repo, err)
	}

	n, err := importEvents(ctx, tx, goalMap, taskMap)
	if err != nil {
		return ImportResult{}, err
	}
	res.Events = n

	if _, err := tx.ExecContext(ctx, `DROP TABLE temp.import_goal_map; DROP TABLE temp.import_task_map; DROP TABLE temp.import_skip_goal; DROP TABLE temp.import_skip_task;`); err != nil {
		return ImportResult{}, fmt.Errorf("drop the ID mapping tables: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ImportResult{}, fmt.Errorf("commit the import: %w", err)
	}
	return res, nil
}

// importCopyTable inserts the rows of legacy.table that match where into main.table, with the
// columns in set computed by their SQL expressions instead of copied.
func importCopyTable(ctx context.Context, tx *sql.Tx, table, verb, where string, set map[string]string) error {
	cols, err := importColumns(ctx, tx, table)
	if err != nil {
		return err
	}
	exprs := make([]string, len(cols))
	for i, c := range cols {
		if e, ok := set[c]; ok {
			exprs[i] = e
		} else {
			exprs[i] = c
		}
	}
	q := verb + ` INTO main.` + table + ` (` + strings.Join(cols, ", ") + `)
		SELECT ` + strings.Join(exprs, ", ") + ` FROM legacy.` + table + ` WHERE ` + where + ` ORDER BY rowid`
	if _, err := tx.ExecContext(ctx, q); err != nil {
		return fmt.Errorf("copy the legacy %s: %w", table, err)
	}
	return nil
}

// importColumns returns the column names of main.table.
func importColumns(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(?, 'main')`, table)
	if err != nil {
		return nil, fmt.Errorf("read the columns of %s: %w", table, err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, fmt.Errorf("read the columns of %s: %w", table, err)
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the columns of %s: %w", table, err)
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("read the columns of %s: the shared store has no such table", table)
	}
	return cols, nil
}

// importEvents appends the legacy events in their order, with renumbered goal and task IDs
// rewritten in goal_id, task_id and the string values of data. An event the shared store
// already holds verbatim is skipped. It returns how many events it appended.
func importEvents(ctx context.Context, tx *sql.Tx, goalMap, taskMap map[string]string) (int, error) {
	type event struct {
		at, kind   string
		goal, task sql.NullString
		data       string
	}
	rows, err := tx.QueryContext(ctx, `SELECT at, kind, goal_id, task_id, data FROM legacy.events ORDER BY seq`)
	if err != nil {
		return 0, fmt.Errorf("read the legacy events: %w", err)
	}
	var events []event
	for rows.Next() {
		var e event
		if err := rows.Scan(&e.at, &e.kind, &e.goal, &e.task, &e.data); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read the legacy events: %w", err)
		}
		events = append(events, e)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("read the legacy events: %w", err)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("read the legacy events: %w", err)
	}
	rename := func(v string) (string, bool) {
		if to, ok := taskMap[v]; ok {
			return to, true
		}
		to, ok := goalMap[v]
		return to, ok
	}
	n := 0
	for _, e := range events {
		goal, task, data := e.goal, e.task, e.data
		if to, ok := goalMap[goal.String]; goal.Valid && ok {
			goal.String = to
		}
		if to, ok := taskMap[task.String]; task.Valid && ok {
			task.String = to
		}
		rewritten, err := importRewriteJSON(data, rename)
		if err != nil {
			return 0, fmt.Errorf("rewrite the data of legacy event %s at %s: %w", e.kind, e.at, err)
		}
		data = rewritten
		var dup bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM main.events
				WHERE task_id IS ? AND goal_id IS ? AND at = ? AND kind = ? AND data = ?)`,
			task, goal, e.at, e.kind, data).Scan(&dup); err != nil {
			return 0, fmt.Errorf("compare legacy event %s at %s: %w", e.kind, e.at, err)
		}
		if e.kind == "goal-deleted" && goal.Valid {
			// A deleted legacy goal's id stays used in the shared store, as DeleteDraftGoal keeps it.
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO main.deleted_goals (id, deleted_at) VALUES (?, ?)`,
				goal.String, e.at); err != nil {
				return 0, fmt.Errorf("record the deleted legacy goal %s: %w", goal.String, err)
			}
		}
		if dup {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO main.events (at, kind, goal_id, task_id, data) VALUES (?, ?, ?, ?, ?)`,
			e.at, e.kind, goal, task, data); err != nil {
			return 0, fmt.Errorf("copy legacy event %s at %s: %w", e.kind, e.at, err)
		}
		n++
	}
	return n, nil
}

// importRewriteJSON replaces every string value in the JSON document data for which rename
// reports a new value. data is returned unchanged when nothing was renamed.
func importRewriteJSON(data string, rename func(string) (string, bool)) (string, error) {
	dec := json.NewDecoder(strings.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return data, nil // not JSON: nothing mill can rewrite; keep it as recorded
	}
	changed := false
	var walk func(any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case string:
			if to, ok := rename(t); ok {
				changed = true
				return to
			}
		case []any:
			for i := range t {
				t[i] = walk(t[i])
			}
		case map[string]any:
			for k := range t {
				t[k] = walk(t[k])
			}
		}
		return x
	}
	v = walk(v)
	if !changed {
		return data, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}
