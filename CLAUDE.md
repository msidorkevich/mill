# mill: conventions for agents working on this repo

mill is a Go CLI (Go 1.27, module `github.com/msidorkevich/mill`). Requirements: docs/REQUIREMENTS.md.

## Code
- Match the style of the surrounding code. Standard library first.
- New dependencies: only github.com/charmbracelet/bubbletea, github.com/charmbracelet/lipgloss
  and github.com/charmbracelet/bubbles (for `mill tui`) and the modules they pull in. Add no
  others.
- Package layout: `cmd/mill` (entry), `internal/<pkg>`. CLI commands live in `internal/cli`.
- Errors say what failed and what to do next. Never hide a failure (no ignored errors on
  state-changing calls, no `|| true`).
- A check that cannot decide fails; it never reports success.
- State changes go through `internal/store`; never write SQL outside that package.
- Run `gofmt` on every file you touch.

## Tests
- Name tests by the behaviour they cover (`TestRetryContinuesOnSameBranch`), never after
  milestones or tickets.
- Tests assert outcomes (output, exit codes, DB rows, files), not internals.
- Test a behaviour in the package that owns the decision, as a unit test. End-to-end tests cover
  only happy paths across components. A fixed bug gets a test of the corrected behaviour, not a
  test named after the incident.
- Tests use temporary directories and temporary git repos only. Never touch `~/.mill`, the
  repo's own `.mill/`, `~/.claude` or the network.
- No real agent calls in tests: use the fake runner (`internal/runner/fake.go`).
- Tests are deterministic: inject clocks, no sleeps to wait for state (wait with the helpers below).
- A test passes however slow or loaded the machine is. The outcome of a test never depends on
  real time:
  - No assertion on elapsed time as an upper bound, no fixed limit a slow machine can exceed,
    and no `nothing happened within N ms` as proof. Fixed quiet windows are not allowed.
  - Wait for a state with `testenv.Eventually`, `testenv.Receive` or `testenv.HangContext`.
    Each wait fails after 3 minutes (`MILL_TEST_HANG_LIMIT` overrides it) or at the test binary's
    deadline when that is nearer; the limit only ends a hung test.
  - End-aware forms: `testenv.EventuallyUntil`, `testenv.ReceiveUntil` and `testenv.SendUntil`
    take a `testenv.End{What, C}`, and fail at once when `C` is closed and the state still
    cannot happen. Use them for every wait whose producer can end.
  - A wait whose producer can end passes that end signal: a goroutine that runs `mill run` or a
    fake runner's `Run` closes its `End.C` when it returns, so the wait fails naming what ended
    instead of waiting for the deadline.
  - Prove order with barriers (files, channels) and time with an injected clock.
  - A test of a timeout passes however late the timeout is noticed. A command or hook that is
    expected to finish gets a timeout no loaded machine reaches.
  - Raising a time limit is not a fix for a flaky test.
- After writing or fixing a test that waits for something, run it on an overloaded machine:
  `make stress TESTS='^TestName$' PKGS=./internal/<pkg>`.
- A slow end-to-end test of `internal/cli` goes in a `*_e2e_test.go` file behind `//go:build e2e`; the gate and CI both run it.

## Before you finish
- Agents cannot run `mill` or `./bin/mill`: workers are denied the command by their role
  settings, which also blocks a freshly built binary. Don't try. Verify behaviour through
  tests (`cli.Run` in a temporary repo) or `go run ./cmd/mill <args>` from a temporary
  directory. Never point mill at the repository's own `.mill/`.
- `make check` must pass (gofmt, go vet, go test).
- Document user-visible changes: CLI usage in docs/GUIDE.md, contracts (hooks, reports, JSON
  documents, events) in docs/REFERENCE.md, config keys in docs/CONFIG.md. README.md holds only
  the quick start; change it only when the quick start changes.
