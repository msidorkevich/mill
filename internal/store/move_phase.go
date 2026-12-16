package store

import "strings"

// The move phases of a claimed task (see SetMovePhase) that name nothing; the others are
// built by MovePhaseRebasing and MovePhaseResolving.
const (
	MovePhaseWaitingForSlot = "waiting for a free gate slot"
	MovePhaseGating         = "gating after rebase"
	MovePhaseVerifying      = "verifying after rebase"
	MovePhaseRepublishing   = "re-publishing"
)

// MovePhaseRebasing is the move phase of a task being rebased onto base.
func MovePhaseRebasing(base string) string {
	return "rebasing onto " + base
}

// MovePhaseResolving is the move phase of a task whose conflicts in files are being
// resolved.
func MovePhaseResolving(files []string) string {
	return "resolving conflicts in " + strings.Join(files, ", ")
}
