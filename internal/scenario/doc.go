// Package scenario is a test-only harness that drives mill through scenarios: a world of a
// temporary repository, a bare remote and a fake forge (a clone of the remote plus status and
// publish hook scripts whose pull request and CI state lives in files) holds one goal of
// verified and published tasks, and steps such as merging a pull request, turning CI red or
// green, pushing to the base branch, syncing, running a keeper pass or a merge check change
// that world one at a time. The tests read what happened from the store's event records.
//
// Scenarios run under a few fixed seeds by default. Set MILL_SCENARIO_SEEDS to a number to
// run that many seeds, or MILL_SCENARIO_SEED to one seed to replay it.
package scenario
