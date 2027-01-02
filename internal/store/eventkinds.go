package store

import (
	"encoding/json"
	"sort"

	"github.com/msidorkevich/mill/internal/budget"
)

// EventSchema names the version of the event kinds and data fields declared here.
const EventSchema = "mill/event@1"

// EventKind declares one kind of event mill writes.
type EventKind struct {
	Kind string
	// Scope is "goal", "task" or "none": what the event's goal_id/task_id name.
	Scope string
	// Status reports that data.status is the new status of the goal (scope goal) or the
	// task (scope task).
	Status bool
	// Data is the zero value of a struct whose json tags are the kind's data fields.
	// Nested values of types owned by other packages are declared as json.RawMessage.
	Data any
}

// eventKinds is the one declaration of the event kinds mill writes. Every writer of an
// event (AppendEvent, appendEventTx and raw events INSERTs) must use a kind listed here,
// with the data fields declared by its struct.
var eventKinds = []EventKind{
	{"attempt-findings", "task", false, AttemptFindingsData{}},
	{"attempt-run-abandoned", "task", false, AttemptRunAbandonedData{}},
	{"attempt-signature", "task", false, AttemptSignatureData{}},
	{"attempt-timeout-retry", "task", false, AttemptTimeoutRetryData{}},
	{"attempt-uncounted", "task", false, AttemptUncountedData{}},
	{"base-changed", "task", false, BaseChangedData{}},
	{"base-green", "none", false, BaseGreenData{}},
	{"base-red", "none", false, BaseRedData{}},
	{"base-rerun", "none", false, BaseRerunData{}},
	{"base-rerun-failed", "none", false, BaseRerunFailedData{}},
	{"ci-fix-nothing", "task", false, CIFixData{}},
	{"ci-fix-started", "task", false, CIFixData{}},
	{"ci-flaky", "task", false, CIFlakyData{}},
	{"ci-rerun", "task", false, CIRerunData{}},
	{"ci-republished", "task", false, CIRepublishedData{}},
	{"ci-stale-base", "task", false, CIStaleBaseData{}},
	{"ci-status", "task", false, CIStatusData{}},
	{"command-ended", "task", false, CommandEndedData{}},
	{"command-started", "task", false, CommandStartedData{}},
	{"combined-checked", "none", false, CombinedCheckedData{}},
	{"combined-conflict", "task", false, CombinedConflictData{}},
	{"combined-flaky", "none", false, CombinedFlakyData{}},
	{"combined-probe", "none", false, CombinedProbeData{}},
	{"combined-started", "none", false, CombinedStartedData{}},
	{"combined-stopped", "none", false, CombinedStoppedData{}},
	{"dead-wait", "task", false, DeadWaitData{}},
	{"gate-base-compared", "task", false, GateBaseComparedData{}},
	{"gate-base-failing", "task", false, GateBaseFailingData{}},
	{"gate-deferred-to-ci", "task", false, GateDeferredToCIData{}},
	{"gate-env-missing", "task", false, GateEnvMissingData{}},
	{"gate-flaky", "task", false, GateFlakyData{}},
	{"gate-flaky-blocked", "task", false, GateFlakyBlockedData{}},
	{"flaky-fix-auto-approved", "goal", false, FlakyFixAutoApprovedData{}},
	{"flaky-fix-drafted", "goal", false, FlakyFixDraftedData{}},
	{"flaky-fix-folded", "goal", false, FlakyFixFoldedData{}},
	{"goal-created", "goal", true, GoalCreatedData{}},
	{"goal-deleted", "goal", true, GoalDeletedData{}},
	{"goal-dropped", "goal", false, GoalDroppedData{}},
	{"goal-plan-updated", "goal", false, NoEventData{}},
	{"goal-status", "goal", true, GoalStatusData{}},
	{"hook-run", "goal", false, HookRunData{}},
	{"init", "none", false, InitData{}},
	{"leftover_killed", "task", false, LeftoverKilledData{}},
	{"loop-dependency-added", "task", false, LoopDependencyAddedData{}},
	{"marked-ready", "task", false, MarkedReadyData{}},
	{"merge-check-failed", "task", false, MergeCheckFailedData{}},
	{"operator-action", "goal", false, OperatorActionData{}},
	{"owns-gate-required", "task", false, OwnsGateRequiredData{}},
	{"owns-outside", "task", false, OwnsOutsideData{}},
	{"pr-comment-confirmed", "task", false, PRCommentStateData{}},
	{"pr-comment-ignored", "task", false, PRCommentStateData{}},
	{"pr-comments-seen", "task", false, PRCommentsSeenData{}},
	{"pr-comments-sent", "task", false, PRCommentsSentData{}},
	{"pr-comments-unsupported", "goal", false, PRCommentsUnsupportedData{}},
	{"run-died", "goal", false, RunDiedData{}},
	{"skipped-tests", "task", false, SkippedTestsData{}},
	{"sync-merge-missing", "task", false, SyncMergeMissingData{}},
	{"task-added", "task", true, TaskCreatedData{}},
	{"task-approval-cleared", "task", false, TaskApprovalClearedData{}},
	{"task-approval-kept", "task", false, TaskApprovalKeptData{}},
	{"task-approval-waiting", "task", false, TaskApprovalWaitingData{}},
	{"task-approved", "task", false, TaskApprovedData{}},
	{"task-cleaned", "task", false, TaskCleanedData{}},
	{"task-created", "task", true, TaskCreatedData{}},
	{"task-deps-added", "task", false, TaskDepsAddedData{}},
	{"task-dropped", "task", true, TaskDroppedData{}},
	{"task-followed", "task", false, TaskFollowedData{}},
	{"task-gate", "task", false, TaskGateData{}},
	{"task-landed", "task", false, TaskLandedData{}},
	{"task-loop", "task", false, TaskLoopData{}},
	{"task-published", "task", false, TaskPublishedData{}},
	{"task-rebased", "task", false, TaskRebasedData{}},
	{"task-recovered", "task", true, TaskRecoveredData{}},
	{"task-requeued", "task", false, TaskRequeuedData{}},
	{"task-restacked", "task", false, TaskRestackedData{}},
	{"task-spec-updated", "task", false, NoEventData{}},
	{"task-stacked", "task", false, TaskStackedData{}},
	{"task-status", "task", true, TaskStatusData{}},
	{"task-verdict", "task", false, TaskVerdictData{}},
	{"verifier-follow-up", "task", false, VerifierFollowUpData{}},
	{"verifier-out-of-scope", "task", false, VerifierOutOfScopeData{}},
	{"worktree-saved", "task", false, WorktreeSavedData{}},
}

// EventKinds returns every declared event kind, sorted by Kind.
func EventKinds() []EventKind {
	out := append([]EventKind(nil), eventKinds...)
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out
}

// LookupEventKind returns the declaration of kind and whether it is declared.
func LookupEventKind(kind string) (EventKind, bool) {
	for _, k := range eventKinds {
		if k.Kind == kind {
			return k, true
		}
	}
	return EventKind{}, false
}

// NoEventData is the data of a kind written without data ({}).
type NoEventData struct{}

type AttemptFindingsData struct {
	Attempt  int             `json:"attempt"`
	Findings json.RawMessage `json:"findings"`
}

type AttemptRunAbandonedData struct {
	Attempt       int          `json:"attempt"`
	Role          string       `json:"role"`
	Status        string       `json:"status"` // the abandoned attempt's status, not the task's
	Usage         budget.Usage `json:"usage"`
	CostEstimated bool         `json:"cost_estimated"`
}

type AttemptSignatureData struct {
	Attempt int      `json:"attempt"`
	Kind    string   `json:"kind"`
	Tests   []string `json:"tests"`
	Files   []string `json:"files"`
}

// AttemptTimeoutRetryData is written when an attempt timed out and the task is retried: Attempt
// is the attempt that timed out, Timeout the limit it ran under and RetryTimeout the limit of the
// retry. Both are durations such as "1h0m0s".
type AttemptTimeoutRetryData struct {
	Attempt      int    `json:"attempt"`
	Timeout      string `json:"timeout"`
	RetryTimeout string `json:"retry_timeout"`
}

// AttemptUncountedData is written when an attempt does not count against the task's attempt
// budget: Reason says why.
type AttemptUncountedData struct {
	Attempt int    `json:"attempt"`
	Reason  string `json:"reason"`
}

type BaseChangedData struct {
	Attempt int      `json:"attempt"`
	Base    string   `json:"base"`
	From    string   `json:"from"`
	To      string   `json:"to"`
	Files   []string `json:"files"`
}

// BaseRedData is written once per repository (Root) and base head (HeadSHA) when the CI of
// the base branch is red: Checks are its failing checks and RunURL the CI run.
type BaseRedData struct {
	Branch  string        `json:"branch"`
	HeadSHA string        `json:"head_sha"`
	Checks  []BaseCICheck `json:"checks"`
	RunURL  string        `json:"run_url"`
	Root    string        `json:"root"`
}

// BaseGreenData is written when the CI of a repository's base branch turns green after red.
type BaseGreenData struct {
	Branch  string `json:"branch"`
	HeadSHA string `json:"head_sha"`
	Root    string `json:"root"`
}

// BaseRerunData is written when a re-run of the failing CI of the base branch is requested at
// HeadSHA. Checks are the failing checks with their URLs when the re-run was requested, and
// RunURL the CI run that failed.
type BaseRerunData struct {
	Root    string        `json:"root"`
	Branch  string        `json:"branch"`
	HeadSHA string        `json:"head_sha"`
	Checks  []BaseCICheck `json:"checks"`
	RunURL  string        `json:"run_url"`
}

// BaseRerunFailedData is written when the base branch's CI failed again at HeadSHA after a
// re-run: Tests are the tests that failed in both runs ([] when none) and Goals the fix goals
// drafted for them ([] when none).
type BaseRerunFailedData struct {
	Root    string       `json:"root"`
	Branch  string       `json:"branch"`
	HeadSHA string       `json:"head_sha"`
	Tests   []BaseCITest `json:"tests"`
	Goals   []string     `json:"goals"`
}

// CIFixData is the data of ci-fix-started and ci-fix-nothing.
type CIFixData struct {
	Seq int64  `json:"seq"`
	SHA string `json:"sha"`
}

// CIFlakyData is written when a rerun of a task's CI at SHA passed the tests that failed
// before: Tests are the tests that failed only once.
type CIFlakyData struct {
	SHA   string   `json:"sha"`
	Tests []string `json:"tests"`
}

// Reasons of a ci-rerun event (CIRerunData.Reason). Unreachable: every failing test is in a
// package the change cannot reach, or the change is docs only. KnownFlaky: every failing test is
// unreachable or known flaky. FixNothing: the ci-fix-nothing path. NoRunner: a CI job was
// cancelled before it got a runner. Cancelled: the CI run of the head was cancelled.
const (
	CIRerunReasonUnreachable = "unreachable"
	CIRerunReasonKnownFlaky  = "known-flaky"
	CIRerunReasonFixNothing  = "fix-nothing"
	CIRerunReasonNoRunner    = "no-runner"
	CIRerunReasonCancelled   = "cancelled"
)

// CIRerunData is written when the keeper asks for a rerun of the failed CI of a task at SHA,
// for the ci-status event Seq; Failed names the failed checks. Reason is one of the
// CIRerunReason constants, when the keeper gave one.
type CIRerunData struct {
	Seq    int64    `json:"seq"`
	SHA    string   `json:"sha"`
	Failed []string `json:"failed"`
	Reason string   `json:"reason,omitempty"`
}

// CommandStartedData is written when the run's executor starts a queued command: its kind,
// key, task and the holder that claimed it.
type CommandStartedData struct {
	Kind   string `json:"kind"`
	Key    string `json:"key"`
	Task   string `json:"task"`
	Holder string `json:"holder"`
}

// CommandEndedData is written when a command started by the run's executor ends: Status is
// the command's end status (done, failed or skipped), Outcome and ResultRef what it recorded.
type CommandEndedData struct {
	Kind      string `json:"kind"`
	Key       string `json:"key"`
	Task      string `json:"task"`
	Status    string `json:"status"`
	Outcome   string `json:"outcome"`
	ResultRef string `json:"result_ref"`
}

type CIRepublishedData struct {
	Seq        int64  `json:"seq"`
	SHA        string `json:"sha"`
	TestedTree string `json:"tested_tree"`
	Tree       string `json:"tree"`
}

type CIStaleBaseData struct {
	Seq    int64  `json:"seq"`
	SHA    string `json:"sha"`
	Target string `json:"target"`
}

type CIStatusData struct {
	SHA    string          `json:"sha"`
	State  string          `json:"state"`
	URL    string          `json:"url"`
	Checks json.RawMessage `json:"checks"`
	// Draft is omitted when the forge's draft flag is unknown.
	Draft     *bool  `json:"draft,omitempty"`
	Mergeable string `json:"mergeable"`
}

type CombinedCheckedData struct {
	Fingerprint string   `json:"fingerprint"`
	Base        string   `json:"base"`
	Branches    []string `json:"branches"`
	// Heads maps each checked task to the head SHA of its branch in the check.
	Heads     map[string]string `json:"heads"`
	Result    string            `json:"result"`
	Verdict   string            `json:"verdict"`
	Culprit   string            `json:"culprit"`
	Partner   string            `json:"partner"`
	With      []string          `json:"with"`
	Failed    string            `json:"failed"`
	Probes    json.RawMessage   `json:"probes"`
	LogDir    string            `json:"log_dir"`
	StartedAt string            `json:"started_at"`
}

type CombinedConflictData struct {
	Tasks   []string `json:"tasks"`
	Culprit string   `json:"culprit"`
	Partner string   `json:"partner"`
	Base    string   `json:"base"`
	Failed  string   `json:"failed"`
}

type CombinedFlakyData struct {
	Probe    int             `json:"probe"`
	Branches []string        `json:"branches"`
	Base     string          `json:"base"`
	Commands []string        `json:"commands"`
	Tests    json.RawMessage `json:"tests,omitempty"`
}

type CombinedProbeData struct {
	Probe       int    `json:"probe"`
	BranchCount int    `json:"branch_count"`
	StartedAt   string `json:"started_at"`
	LogDir      string `json:"log_dir"`
}

type CombinedStartedData struct {
	Tasks       []string `json:"tasks"`
	Goals       []string `json:"goals"`
	BranchCount int      `json:"branch_count"`
	Base        string   `json:"base"`
	LogDir      string   `json:"log_dir"`
	StartedAt   string   `json:"started_at"`
	Owner       string   `json:"owner"`
	PID         int      `json:"pid"`
	Command     string   `json:"command"`
	Executable  string   `json:"executable"`
}

type CombinedStoppedData struct {
	LogDir string `json:"log_dir"`
	Reason string `json:"reason"`
}

// DeadWaitData is a recorded wait of a task that nothing will end.
type DeadWaitData struct {
	Wait Wait `json:"wait"`
	// Key is the Key of Wait and Text the sentence shown for it.
	Key  string `json:"key"`
	Text string `json:"text"`
	// Why says why nothing will end the wait.
	Why string `json:"why"`
}

type GateBaseComparedData struct {
	Attempt int                              `json:"attempt"`
	Start   string                           `json:"start"`
	Tests   map[string]GateBaseTestsCompared `json:"tests"`
}

// GateBaseTestsCompared is the comparison of one command's failing Go tests on the head and
// on the starting point.
type GateBaseTestsCompared struct {
	Head     []string `json:"head"`
	Base     []string `json:"base"`
	HeadOnly []string `json:"head_only"`
}

type GateBaseFailingData struct {
	Attempt  int                              `json:"attempt"`
	Start    string                           `json:"start"`
	Commands []string                         `json:"commands"`
	Tests    map[string]GateBaseTestsCompared `json:"tests,omitempty"`
}

// GateEnvMissingData is written when a gate command could not run a program because the
// gate's environment does not have it on PATH.
type GateEnvMissingData struct {
	Attempt  int      `json:"attempt"`
	Command  string   `json:"command"`
	Program  string   `json:"program"`
	PathHead []string `json:"path_head"`
}

type GateDeferredToCIData struct {
	Head    string `json:"head"`
	Onto    string `json:"onto"`
	OntoSHA string `json:"onto_sha"`
}

// GateFlakyData is written by the pipeline (attempt) and by publish (phase).
type GateFlakyData struct {
	Attempt  int                 `json:"attempt,omitempty"`
	Phase    string              `json:"phase,omitempty"`
	Commands []string            `json:"commands"`
	Tests    map[string][]string `json:"tests,omitempty"`
	Runs     []GateFlakyRun      `json:"runs,omitempty"`
}

// GateFlakyBlockedData is written when a task is blocked because its gate failed only on flaky
// tests. Goals are the goals that fix them; none when the fix could not be proposed. Phase
// (publish, sync or keeper) and Head are the gate of a verified or published task that was
// held (HoldFlaky) and its branch head; a task gate has neither. Landed are the landed goals
// that fix all of them already and that the branch lacks: the task is to be moved onto its
// base instead of waiting for Goals.
type GateFlakyBlockedData struct {
	Attempt  int                 `json:"attempt"`
	Commands []string            `json:"commands"`
	Tests    map[string][]string `json:"tests"`
	Goals    []string            `json:"goals"`
	Landed   []string            `json:"landed,omitempty"`
	Phase    string              `json:"phase,omitempty"`
	Head     string              `json:"head,omitempty"`
}

// GateFlakyRun is the first, failed run of a flaky command; Tail is the end of its output.
type GateFlakyRun struct {
	Command string `json:"command"`
	Log     string `json:"log"`
	Tail    string `json:"tail"`
}

type GoalCreatedData struct {
	Title  string `json:"title"`
	Status string `json:"status"`
}

type GoalDeletedData struct {
	Status string `json:"status"`
}

type GoalDroppedData struct {
	Reason string   `json:"reason"`
	Tasks  []string `json:"tasks"`
}

type GoalStatusData struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

type HookRunData struct {
	Event      string `json:"event"`
	Command    string `json:"command"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
	OutputTail string `json:"output_tail"`
	TimedOut   bool   `json:"timed_out"`
	Error      string `json:"error,omitempty"`
}

type InitData struct {
	Version string `json:"version"`
}

// LeftoverKilledData is written for the leftover processes of an attempt (n, pids, found)
// and of a gate (phase, probe, cmd).
type LeftoverKilledData struct {
	N        int      `json:"n,omitempty"`
	Role     string   `json:"role"`
	Phase    string   `json:"phase,omitempty"`
	Probe    int      `json:"probe,omitempty"`
	Cmd      string   `json:"cmd,omitempty"`
	PIDs     []int    `json:"pids,omitempty"`
	Commands []string `json:"commands"`
	Found    []string `json:"found,omitempty"`
}

// MarkedReadyData names the head the keeper sent the ready status hook event for.
type MarkedReadyData struct {
	Head string `json:"head"`
}

type MergeCheckFailedData struct {
	Attempt  int             `json:"attempt"`
	Head     string          `json:"head"`
	Cmd      string          `json:"cmd"`
	Siblings []string        `json:"siblings"`
	Findings json.RawMessage `json:"findings"`
}

// OperatorActionData is an action an operator took on a goal (see the Op constants in ops.go).
type OperatorActionData struct {
	Action string `json:"action"`
	Origin string `json:"origin"`
	Task   string `json:"task,omitempty"`
	Detail string `json:"detail,omitempty"`
}

type OwnsGateRequiredData struct {
	Attempt  int             `json:"attempt"`
	Files    []string        `json:"files"`
	Findings json.RawMessage `json:"findings"`
}

type OwnsOutsideData struct {
	Attempt   int                 `json:"attempt"`
	Files     []string            `json:"files"`
	Owners    map[string][]string `json:"owners"`
	Requested []string            `json:"requested,omitempty"`
	Stack     string              `json:"stack,omitempty"`
}

// PRCommentStateData is the data of pr-comment-confirmed (origin set) and pr-comment-ignored.
type PRCommentStateData struct {
	CommentID string `json:"comment_id"`
	Origin    string `json:"origin,omitempty"`
}

// PRCommentsSeenData names the pull request comments a sync stored for the first time.
type PRCommentsSeenData struct {
	New       int      `json:"new"`
	Comments  []string `json:"comments"`
	Confirmed []string `json:"confirmed"` // of Comments, those the forge marked as confirmed
}

// PRCommentsSentData names the confirmed comments a send-back sent to the agent.
type PRCommentsSentData struct {
	Attempt  int      `json:"attempt"`
	Comments []string `json:"comments"`
	Origin   string   `json:"origin"`
}

// PRCommentsUnsupportedData names the forge command that cannot read pull request comments.
type PRCommentsUnsupportedData struct {
	Command string `json:"command"`
}

// RunDiedData is written once per run (RunID) when a mill run is found dead: its process
// PID is gone and its lock was left behind. Goals are the goals the run was working on,
// StoppedAt (RFC3339) is when it stopped, Log is its log file and LogTail the end of it.
type RunDiedData struct {
	RunID     string   `json:"run_id"`
	PID       int      `json:"pid"`
	Goals     []string `json:"goals"`
	StoppedAt string   `json:"stopped_at"`
	Log       string   `json:"log"`
	LogTail   []string `json:"log_tail"`
}

type SkippedTestsData struct {
	Attempt int             `json:"attempt"`
	Head    string          `json:"head"`
	Skips   json.RawMessage `json:"skips"`
}

type TaskApprovalClearedData struct {
	Reason string `json:"reason"`
}

type TaskApprovalKeptData struct {
	Attempt int    `json:"attempt"`
	Reason  string `json:"reason"`
}

type TaskApprovalWaitingData struct {
	Attempt int    `json:"attempt"`
	Reason  string `json:"reason"`
	// WaitsFor lists the tasks the reason names; older events lack it.
	WaitsFor []string `json:"waits_for,omitempty"`
	// Wait is what the task waits on, whose text is Reason; older events lack it.
	Wait *Wait `json:"wait,omitempty"`
}

type TaskApprovedData struct {
	Attempt int `json:"attempt"`
}

type TaskCleanedData struct {
	Branch   string `json:"branch"`
	Worktree string `json:"worktree"`
}

// TaskCreatedData is the data of task-created and task-added.
type TaskCreatedData struct {
	Title  string `json:"title"`
	Status string `json:"status"`
}

type TaskDepsAddedData struct {
	Added     []string `json:"added"`
	DependsOn []string `json:"depends_on"`
}

type TaskDroppedData struct {
	Status string `json:"status"`
	From   string `json:"from"`
	Reason string `json:"reason"`
}

// TaskGateData is written by the pipeline and by publish; publish sets the phase that ran
// the gate (publish, rebase, keeper or sync) to true.
type TaskGateData struct {
	Attempt    int             `json:"attempt"`
	Head       string          `json:"head"`
	Result     json.RawMessage `json:"result"`
	Reused     bool            `json:"reused,omitempty"`
	Tree       string          `json:"tree,omitempty"`
	ReusedFrom string          `json:"reused_from,omitempty"`
	Publish    bool            `json:"publish,omitempty"`
	Rebase     bool            `json:"rebase,omitempty"`
	Keeper     bool            `json:"keeper,omitempty"`
	Sync       bool            `json:"sync,omitempty"`
}

// SyncMergeMissingData is written by the syncer when the forge reports the review of the
// task's parent merged while the base, fetched again, still lacks it: the sync skipped the
// task, and blocks it when its next sync finds the same.
type SyncMergeMissingData struct {
	Parent    string `json:"parent"`
	ParentRef string `json:"parent_ref"`
	Base      string `json:"base"`
	BaseSHA   string `json:"base_sha"`
}

// TaskLandedData is written by publish (an empty landing) and by the syncer (published_sha
// or head_sha, and upstream).
type TaskLandedData struct {
	Method       string `json:"method"`
	Commit       string `json:"commit"`
	Onto         string `json:"onto,omitempty"`
	Upstream     string `json:"upstream,omitempty"`
	PublishedSHA string `json:"published_sha,omitempty"`
	HeadSHA      string `json:"head_sha,omitempty"`
}

// TaskLoopData is written when a task loops. Owners maps each file of the loop to the tasks
// that own it, and Dependency names the task the loop waits on, when one was found.
type TaskLoopData struct {
	Attempt    int                    `json:"attempt"`
	Kind       string                 `json:"kind"`
	Signatures []AttemptSignatureData `json:"signatures"`
	Reason     string                 `json:"reason"`
	Owners     map[string][]string    `json:"owners,omitempty"`
	Dependency string                 `json:"dependency,omitempty"`
}

// LoopDependencyAddedData is written when a looping task is made to depend on Dependency, the
// task that owns Files.
type LoopDependencyAddedData struct {
	Dependency string   `json:"dependency"`
	Files      []string `json:"files"`
}

// FlakyFixDraftedData is written when the plan of a goal fixing the flaky tests of task
// ForTask is drafted; PlanSHA256 is the hash of the plan. Packages, TestFiles and CallPaths
// are where the flaky tests are and failed, when known.
type FlakyFixDraftedData struct {
	PlanSHA256 string   `json:"plan_sha256"`
	ForTask    string   `json:"for_task"`
	Packages   []string `json:"packages,omitempty"`
	TestFiles  []string `json:"test_files,omitempty"`
	CallPaths  []string `json:"call_paths,omitempty"`
}

// FlakyFixFoldedData is written when a flaky failure is folded into the open task Task of a
// flaky-fix goal: the failing Test, its Package and TestFile, the CallPath it failed in and
// an excerpt of its Log.
type FlakyFixFoldedData struct {
	Task     string `json:"task"`
	Test     string `json:"test"`
	Package  string `json:"package"`
	TestFile string `json:"test_file"`
	CallPath string `json:"call_path"`
	Log      string `json:"log"`
}

// FlakyFixAutoApprovedData is written when the flaky-fix goal for task ForTask is approved
// without an operator.
type FlakyFixAutoApprovedData struct {
	ForTask string `json:"for_task"`
}

type TaskPublishedData struct {
	SHA    string `json:"sha"`
	Parent string `json:"parent"`
	Remote string `json:"remote"`
	Ref    string `json:"ref"`
	Onto   string `json:"onto"`
}

type TaskRebasedData struct {
	OldStart string `json:"old_start"`
	NewStart string `json:"new_start"`
	Onto     string `json:"onto,omitempty"`
	Merged   bool   `json:"merged,omitempty"`
}

type TaskRecoveredData struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// TaskFollowedData is written by the pipeline when a verified task moves onto its
// dependency's new head.
type TaskFollowedData struct {
	OldParentHead string `json:"old_parent_head"`
	NewParentHead string `json:"new_parent_head"`
	OldHead       string `json:"old_head"`
	NewHead       string `json:"new_head"`
	Resolved      bool   `json:"resolved"`
}

type TaskRequeuedData struct {
	Dependency string `json:"dependency"`
}

// TaskRestackedData is written by restack, the syncer, the keeper and the pipeline's
// restack of dependents.
type TaskRestackedData struct {
	Onto          string `json:"onto"`
	OntoSHA       string `json:"onto_sha"`
	OldStart      string `json:"old_start"`
	NewStart      string `json:"new_start,omitempty"`
	OldHead       string `json:"old_head"`
	NewHead       string `json:"new_head"`
	ResolvedBy    string `json:"resolved_by,omitempty"`
	AfterVerified string `json:"after_verified,omitempty"`
}

// TaskStackedData carries tests (cause gate) or files (cause owns).
type TaskStackedData struct {
	Attempt int      `json:"attempt"`
	Sibling string   `json:"sibling"`
	Cause   string   `json:"cause"`
	Tests   []string `json:"tests,omitempty"`
	Files   []string `json:"files,omitempty"`
	Reason  string   `json:"reason"`
}

type TaskStatusData struct {
	Status      string `json:"status"`
	Phase       string `json:"phase"`
	Reason      string `json:"reason"`
	RestackFrom string `json:"restack_from,omitempty"`
	// SentBack is true on the pending status an operator send-back (`mill review changes`)
	// records.
	SentBack bool `json:"sent_back,omitempty"`
}

type TaskVerdictData struct {
	Attempt int             `json:"attempt"`
	Head    string          `json:"head"`
	Verdict json.RawMessage `json:"verdict"`
}

// VerifierFollowUpData is written when a verifier of a task at Attempt reports findings that do
// not block the verdict: Findings are the verifier's findings as it gave them.
type VerifierFollowUpData struct {
	Attempt  int             `json:"attempt"`
	Findings json.RawMessage `json:"findings"`
}

type VerifierOutOfScopeData struct {
	Attempt  int                 `json:"attempt"`
	Findings json.RawMessage     `json:"findings"`
	Owners   map[string][]string `json:"owners"`
}

// WorktreeSavedData is written when the task's worktree had changes that were saved to a patch
// before the worktree was reset to Head. Patch is the absolute path of the saved patch, Files
// the changed and untracked paths. Aborted is "merge" or "rebase" when an operation left
// halfway was aborted first.
type WorktreeSavedData struct {
	Attempt int      `json:"attempt"`
	Reason  string   `json:"reason"`
	Patch   string   `json:"patch"`
	Files   []string `json:"files"`
	Head    string   `json:"head"`
	Aborted string   `json:"aborted,omitempty"`
}
