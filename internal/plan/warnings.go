package plan

// WarningKind says which check of the plan produced a Warning.
type WarningKind string

// The kinds of plan warnings.
const (
	// OwnsOverlap: two tasks own overlapping paths and neither depends on the other.
	OwnsOverlap WarningKind = "owns-overlap"
	// TestFileOverlap: a task depends on another and they share only test files.
	TestFileOverlap WarningKind = "test-file-overlap"
	// BroadCheck: a task check is a broad test run the gate's check_cmd already covers.
	BroadCheck WarningKind = "broad-check"
	// Acceptance: an acceptance criterion asks to change a path another task owns.
	Acceptance WarningKind = "acceptance"
	// ParallelTestPackage: two tasks can run in parallel and own test files of one package.
	ParallelTestPackage WarningKind = "parallel-test-package"
	// GoldenOwner: a task owns a golden file of a package but depends on a task changing it.
	GoldenOwner WarningKind = "golden-owner"
	// BrokenTestOwner: a task names a test that only another task owns.
	BrokenTestOwner WarningKind = "broken-test-owner"
	// TooBigTask: a task is size M with complexity high, or has more than 6 acceptance items.
	TooBigTask WarningKind = "too-big-task"
	// WorkflowOwner: a task owns workflow files and the forge token may not push them.
	WorkflowOwner WarningKind = "workflow-owner"
	// SelectedTestOwner: a task check runs a test defined in a file the task does not own.
	SelectedTestOwner WarningKind = "selected-test-owner"
	// DeepChain: the longest dependency chain is made deep by dependencies a task does not need.
	DeepChain WarningKind = "deep-chain"
)

// Warning is one plan warning: its kind, the ids of the tasks it is about and the text shown
// to the user.
type Warning struct {
	Kind WarningKind
	// Tasks are the ids of the tasks involved, in the order the text names them.
	Tasks []string
	Text  string
}

// texts returns the Text of every warning in ws, in order; nil when ws is empty.
func texts(ws []Warning) []string {
	var out []string
	for _, w := range ws {
		out = append(out, w.Text)
	}
	return out
}
