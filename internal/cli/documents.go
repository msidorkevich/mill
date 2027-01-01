package cli

import (
	"encoding/json"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/doctor"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/skiptest"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/syncer"
)

// Schemas of the --json documents. Each document carries its schema in its "schema" field.
const (
	schemaTask        = "mill/task@1"
	schemaTaskList    = "mill/task-list@1"
	schemaPlan        = "mill/plan@1"
	schemaGoalList    = "mill/goal-list@1"
	schemaGoal        = "mill/goal@1"
	schemaSync        = "mill/sync@1"
	schemaReviewList  = "mill/review-list@1"
	schemaReview      = "mill/review@1"
	schemaDoctor      = "mill/doctor@1"
	schemaStatsModels = "mill/stats-models@1"
	schemaStatsGoals  = "mill/stats-goals@1"
	schemaStatsOps    = "mill/stats-ops@1"
	schemaKeep        = "mill/keep@1"
	schemaReviewWaves = "mill/review-waves@1"
	schemaNeeds       = "mill/needs@1"
	schemaGC          = "mill/gc@1"
	schemaEvent       = store.EventSchema
)

// jsonDocument pairs a --json document type with its schema.
type jsonDocument struct {
	Schema string
	Doc    any
}

// jsonDocuments returns one zero value of every --json document with its schema.
func jsonDocuments() []jsonDocument {
	return []jsonDocument{
		{schemaTask, taskCPUView{}},
		{schemaTaskList, taskListDoc{}},
		{schemaPlan, planDoc{}},
		{schemaGoalList, goalListDoc{}},
		{schemaGoal, goalDoc{}},
		{schemaSync, syncDoc{}},
		{schemaReviewList, reviewListDoc{}},
		{schemaReview, reviewView{}},
		{schemaDoctor, doctorDoc{}},
		{schemaStatsModels, statsModelsDoc{}},
		{schemaStatsGoals, statsGoalsDoc{}},
		{schemaStatsOps, statsOpsDoc{}},
		{schemaStatsOps, statsOpsGoalDoc{}},
		{schemaKeep, keepDoc{}},
		{schemaReviewWaves, reviewWavesDoc{}},
		{schemaNeeds, needsDoc{}},
		{schemaGC, gcDoc{}},
		{schemaEvent, eventDoc{}},
	}
}

// taskView is the task show data; taskCPUView adds CPU times to it for mill task show --json.
type taskView struct {
	Schema   string          `json:"schema"`
	Task     store.Task      `json:"task"`
	Branch   *store.Branch   `json:"branch,omitempty"`
	Attempts []store.Attempt `json:"attempts"`
	Usage    budget.Usage    `json:"usage"`
	// Grants are the budget grants of the task, oldest first.
	Grants   []grantView      `json:"grants,omitempty"`
	Findings []prompt.Finding `json:"findings,omitempty"` // last failed attempt's findings
	Verdict  json.RawMessage  `json:"verdict,omitempty"`  // last verifier verdict
	RunsDir  string           `json:"runs_dir"`
	// NextModel is the model the task's next implementer attempt would run on, "" when the
	// config maps none; NextModelWhy says where it comes from or what to add.
	NextModel    string `json:"next_model"`
	NextModelWhy string `json:"next_model_why"`
	// DependsOn is a goal task's dependencies (full ids); DepsAdded lists the dependencies
	// added after the plan was approved, oldest first.
	DependsOn []string    `json:"depends_on,omitempty"`
	DepsAdded []depsAdded `json:"deps_added,omitempty"`
	// SkippedTests are the test skips the task's latest skipped-tests event recorded.
	SkippedTests []skiptest.Skip `json:"skipped_tests,omitempty"`
	// Hooks are the latest hook run of each event that has one, keyed by event.
	Hooks map[string]hookRun `json:"hooks,omitempty"`
	// CI is the task's latest recorded CI status, nil when none is recorded.
	CI *ciView `json:"ci"`
}

// taskListDoc is the document of mill task list --json.
type taskListDoc struct {
	Schema string       `json:"schema"`
	Tasks  []listedTask `json:"tasks"`
}

// planDoc is the document of mill plan --json.
type planDoc struct {
	Schema       string     `json:"schema"`
	Goal         store.Goal `json:"goal"`
	Order        []planTask `json:"order"`
	LongestChain planChain  `json:"longest_chain"`
	Warnings     []string   `json:"warnings"`
}

// goalListDoc is the document of mill goal list --json.
type goalListDoc struct {
	Schema string        `json:"schema"`
	Goals  []goalSummary `json:"goals"`
}

// goalDoc is the document of mill goal show --json.
type goalDoc struct {
	Schema string       `json:"schema"`
	Goal   store.Goal   `json:"goal"`
	Usage  budget.Usage `json:"usage"`
	Tasks  []goalTask   `json:"tasks"`
	// FollowUps are the non-blocking verifier findings of the goal's tasks, never null.
	FollowUps []store.FollowUp `json:"follow_ups"`
}

// syncDoc is the document of mill sync --json.
type syncDoc struct {
	Schema string `json:"schema"`
	syncer.Result
}

// reviewListDoc is the document of mill review --json without a task.
type reviewListDoc struct {
	Schema string      `json:"schema"`
	Tasks  []reviewRow `json:"tasks"`
}

// reviewView is the document of mill review <task> --json.
type reviewView struct {
	Schema   string                 `json:"schema"`
	Task     store.Task             `json:"task"`
	Branch   store.Branch           `json:"branch"`
	Attempts int                    `json:"attempts"`
	Usage    budget.Usage           `json:"usage"`
	Verdict  *prompt.VerifierOutput `json:"verdict,omitempty"`
	Gate     *gate.Result           `json:"gate,omitempty"`
	Approval string                 `json:"approval,omitempty"` // "approved <timestamp> at attempt <n>" while an approval stands
	Waiting  string                 `json:"waiting,omitempty"`  // what a queued approval waits for
	Events   []reviewEvent          `json:"events"`             // gate-flaky, gate-flaky-blocked, owns-outside, gate-base-failing, verifier-out-of-scope of the last attempt
	From     string                 `json:"from"`               // start of the diff
	DiffStat string                 `json:"diff_stat"`
	Diff     string                 `json:"diff,omitempty"`
	// BaseChanged are the files changed on the base since the task started that the task
	// owns or changed.
	BaseChanged []string `json:"base_changed,omitempty"`
	// CI is the task's latest recorded CI status, nil when none is recorded.
	CI *ciView `json:"ci"`
	// skipped are the test skips the latest skipped-tests event recorded; text only, so
	// --json keeps its fields as they are.
	skipped []skiptest.Skip
	// hooks are the latest hook run of each hook event; text only, like skipped.
	hooks map[string]hookRun
}

// doctorDoc is the document of mill doctor --json.
type doctorDoc struct {
	Schema string `json:"schema"`
	doctor.Report
}

// statsModelsDoc is the document of mill stats models --json.
type statsModelsDoc struct {
	Schema string            `json:"schema"`
	Models []store.ModelStat `json:"models"`
}

// statsGoalsDoc is the document of mill stats goals --json.
type statsGoalsDoc struct {
	Schema string         `json:"schema"`
	Goals  []statsGoalRow `json:"goals"`
	Total  statsGoalRow   `json:"total"`
}

// statsGoalRow is one goal (or the total) of mill stats goals --json: its stats followed by
// its operator interventions.
type statsGoalRow struct {
	store.GoalStat
	// Ops is the number of interventions on the goal; OpsCounts has one entry per
	// store.OpKinds kind, null when the kind was not recorded for the goal.
	Ops       int             `json:"ops"`
	OpsCounts map[string]*int `json:"ops_counts"`
	// Recorded is false for a goal whose interventions are not all known; text only.
	Recorded bool `json:"-"`
}

// statsOpsDoc is the document of mill stats ops --json.
type statsOpsDoc struct {
	Schema string          `json:"schema"`
	Goals  []store.GoalOps `json:"goals"`
	Total  store.GoalOps   `json:"total"`
}

// statsOpsGoalDoc is the document of mill stats ops --goal <id> --json.
type statsOpsGoalDoc struct {
	Schema        string          `json:"schema"`
	Goal          string          `json:"goal"`
	Recorded      bool            `json:"recorded"`
	Interventions []statsOpsEntry `json:"interventions"`
}

// statsOpsEntry is one intervention of statsOpsGoalDoc; task and detail are "" when empty.
type statsOpsEntry struct {
	At     time.Time `json:"at"`
	Action string    `json:"action"`
	Origin string    `json:"origin"`
	Task   string    `json:"task"`
	Detail string    `json:"detail"`
}

// needsDoc is the document of mill needs --json.
type needsDoc struct {
	Schema string       `json:"schema"`
	Items  []needs.Item `json:"items"`
}

// keepDoc is the --json document of one pass. Keeper is null when only the combined check ran.
type keepDoc struct {
	Schema   string                 `json:"schema"`
	Keeper   *keeper.Result         `json:"keeper"`
	Combined *keeper.CombinedResult `json:"combined"`
}

// eventDoc is one line of mill events: one event of the log. Data is the event's data as
// stored.
type eventDoc struct {
	Schema string          `json:"schema"`
	Seq    int64           `json:"seq"`
	At     time.Time       `json:"at"`
	Kind   string          `json:"kind"`
	GoalID string          `json:"goal_id"`
	TaskID string          `json:"task_id"`
	Data   json.RawMessage `json:"data"`
}
