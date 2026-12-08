// Package reconcile decides what a sync or keeper pass does to each task of the stack.
//
// A pass reads a Snapshot once (the base branch tip, every goal's plan order, every task's
// status, branch, ancestry, conflicts, parent forge states and merge detection) and hands it
// to Decide, a pure function that returns the list of Actions to take, parents first. Each
// Action records in Expect what it was decided on, so the executor can re-check the store
// right before acting and leave a task alone that changed meanwhile.
package reconcile
