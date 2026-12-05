package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// GoalStat is what one goal's attempts spent, split by who spent it, and how often the keeper
// restacked, combined-checked and CI-fixed the goal's tasks.
type GoalStat struct {
	Goal              string  `json:"goal"`
	ImplementerTokens int64   `json:"implementer_tokens"`
	ImplementerUSD    float64 `json:"implementer_usd"`
	VerifierTokens    int64   `json:"verifier_tokens"`
	VerifierUSD       float64 `json:"verifier_usd"`
	KeeperTokens      int64   `json:"keeper_tokens"`
	KeeperUSD         float64 `json:"keeper_usd"`
	TotalTokens       int64   `json:"total_tokens"`
	TotalUSD          float64 `json:"total_usd"`
	// KeeperShare is KeeperUSD / TotalUSD (0..1), 0 when TotalUSD is 0.
	KeeperShare    float64 `json:"keeper_share"`
	Restacks       int     `json:"restacks"`
	CombinedChecks int     `json:"combined_checks"`
	CIFixes        int     `json:"ci_fixes"`
}

// add adds o's counters to g; KeeperShare is left for finish.
func (g *GoalStat) add(o GoalStat) {
	g.ImplementerTokens += o.ImplementerTokens
	g.ImplementerUSD += o.ImplementerUSD
	g.VerifierTokens += o.VerifierTokens
	g.VerifierUSD += o.VerifierUSD
	g.KeeperTokens += o.KeeperTokens
	g.KeeperUSD += o.KeeperUSD
	g.Restacks += o.Restacks
	g.CombinedChecks += o.CombinedChecks
	g.CIFixes += o.CIFixes
}

// finish sets the totals and the keeper share from the per-role columns.
func (g *GoalStat) finish() {
	g.TotalTokens = g.ImplementerTokens + g.VerifierTokens + g.KeeperTokens
	g.TotalUSD = g.ImplementerUSD + g.VerifierUSD + g.KeeperUSD
	g.KeeperShare = 0
	if g.TotalUSD != 0 {
		g.KeeperShare = g.KeeperUSD / g.TotalUSD
	}
}

// GoalStats returns one row per goal that has attempts, ordered by goal id (g2 before g10),
// and a totals row (goal "total") summing them. Attempts started by the pipeline (origin
// run) count as implementer (roles implementer and fixer) or verifier (role verifier); every
// attempt with another origin counts as keeper. The usage columns already include the usage
// of earlier runs of a reused row (the prior_ columns), so they are summed as they are.
// restacks counts task-restacked events, ci_fixes ci-fix-started events and combined_checks
// the combined-checked events naming a branch of one of the goal's tasks. It changes nothing.
func (s *Store) GoalStats(ctx context.Context) (rows []GoalStat, total GoalStat, err error) {
	byGoal := map[string]*GoalStat{}
	r, err := s.db.QueryContext(ctx, `SELECT t.goal_id,
		CASE WHEN a.origin <> ? THEN 'keeper' WHEN a.role = 'verifier' THEN 'verifier'
			WHEN a.role IN (?, ?) THEN 'implementer' ELSE '' END,
		COALESCE(SUM(a.input_tokens + a.output_tokens + a.cache_write_tokens + a.cache_read_tokens), 0),
		COALESCE(SUM(a.cost_usd), 0)
		FROM attempts a JOIN tasks t ON t.id = a.task_id
		WHERE t.goal_id IS NOT NULL AND t.goal_id <> '' AND `+s.repoCond("t.repo_root")+`
		GROUP BY 1, 2`, s.withRepo(OriginRun, RoleImplementer, RoleFixer)...)
	if err != nil {
		return nil, GoalStat{}, fmt.Errorf("read goal stats: %w", err)
	}
	defer r.Close()
	for r.Next() {
		var goal, who string
		var tokens int64
		var usd float64
		if err := r.Scan(&goal, &who, &tokens, &usd); err != nil {
			return nil, GoalStat{}, fmt.Errorf("read goal stats: %w", err)
		}
		g := byGoal[goal]
		if g == nil {
			g = &GoalStat{Goal: goal}
			byGoal[goal] = g
		}
		switch who {
		case "implementer":
			g.ImplementerTokens += tokens
			g.ImplementerUSD += usd
		case "verifier":
			g.VerifierTokens += tokens
			g.VerifierUSD += usd
		case "keeper":
			g.KeeperTokens += tokens
			g.KeeperUSD += usd
		}
		// A pipeline attempt of another role (resolver) is in none of the columns.
	}
	if err := r.Err(); err != nil {
		return nil, GoalStat{}, fmt.Errorf("read goal stats: %w", err)
	}
	r.Close()

	counts, err := s.db.QueryContext(ctx, `SELECT goal_id, kind, COUNT(*) FROM events
		WHERE kind IN ('task-restacked', 'ci-fix-started') AND goal_id IS NOT NULL GROUP BY 1, 2`)
	if err != nil {
		return nil, GoalStat{}, fmt.Errorf("read goal stats: count restacks and CI fixes: %w", err)
	}
	defer counts.Close()
	for counts.Next() {
		var goal, kind string
		var n int
		if err := counts.Scan(&goal, &kind, &n); err != nil {
			return nil, GoalStat{}, fmt.Errorf("read goal stats: count restacks and CI fixes: %w", err)
		}
		g := byGoal[goal]
		if g == nil {
			continue // a goal without attempts has no row
		}
		if kind == "task-restacked" {
			g.Restacks += n
		} else {
			g.CIFixes += n
		}
	}
	if err := counts.Err(); err != nil {
		return nil, GoalStat{}, fmt.Errorf("read goal stats: count restacks and CI fixes: %w", err)
	}
	counts.Close()

	if err := s.countCombinedChecks(ctx, byGoal); err != nil {
		return nil, GoalStat{}, err
	}

	rows = make([]GoalStat, 0, len(byGoal))
	for _, g := range byGoal {
		g.finish()
		rows = append(rows, *g)
	}
	sort.Slice(rows, func(i, j int) bool { return goalIDLess(rows[i].Goal, rows[j].Goal) })
	total = GoalStat{Goal: "total"}
	for _, row := range rows {
		total.add(row)
	}
	total.finish()
	return rows, total, nil
}

// countCombinedChecks adds to each goal of byGoal the number of combined-checked events whose
// branches include a branch of one of its tasks. The events carry no goal id; their branches
// are matched against the branches table by branch name or task id.
func (s *Store) countCombinedChecks(ctx context.Context, byGoal map[string]*GoalStat) error {
	goalOf := map[string]string{}
	br, err := s.db.QueryContext(ctx, `SELECT b.task_id, b.name, t.goal_id FROM branches b
		JOIN tasks t ON t.id = b.task_id WHERE t.goal_id IS NOT NULL AND t.goal_id <> ''
		AND `+s.repoCond("t.repo_root"), s.repoArgs()...)
	if err != nil {
		return fmt.Errorf("read goal stats: read branches: %w", err)
	}
	defer br.Close()
	for br.Next() {
		var taskID, name, goal string
		if err := br.Scan(&taskID, &name, &goal); err != nil {
			return fmt.Errorf("read goal stats: read branches: %w", err)
		}
		goalOf[taskID] = goal
		goalOf[name] = goal
	}
	if err := br.Err(); err != nil {
		return fmt.Errorf("read goal stats: read branches: %w", err)
	}
	br.Close()

	evs, err := s.db.QueryContext(ctx, `SELECT seq, data FROM events WHERE kind = 'combined-checked' ORDER BY seq`)
	if err != nil {
		return fmt.Errorf("read goal stats: read combined-checked events: %w", err)
	}
	defer evs.Close()
	for evs.Next() {
		var seq int64
		var data string
		if err := evs.Scan(&seq, &data); err != nil {
			return fmt.Errorf("read goal stats: read combined-checked events: %w", err)
		}
		var d struct {
			Branches []string `json:"branches"`
		}
		if err := json.Unmarshal([]byte(data), &d); err != nil {
			return fmt.Errorf("read goal stats: corrupt combined-checked event %d: %w; check the mill database", seq, err)
		}
		seen := map[string]bool{}
		for _, b := range d.Branches {
			goal, ok := goalOf[b]
			if !ok || seen[goal] {
				continue
			}
			seen[goal] = true
			if g := byGoal[goal]; g != nil {
				g.CombinedChecks++
			}
		}
	}
	if err := evs.Err(); err != nil {
		return fmt.Errorf("read goal stats: read combined-checked events: %w", err)
	}
	return nil
}

// goalIDLess orders goal ids g<n> by n; other ids sort after them, as strings.
func goalIDLess(a, b string) bool {
	na, errA := strconv.Atoi(strings.TrimPrefix(a, "g"))
	nb, errB := strconv.Atoi(strings.TrimPrefix(b, "g"))
	okA := errA == nil && strings.HasPrefix(a, "g")
	okB := errB == nil && strings.HasPrefix(b, "g")
	switch {
	case okA && okB && na != nb:
		return na < nb
	case okA != okB:
		return okA
	}
	return a < b
}
