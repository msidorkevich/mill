package plan

import (
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/taskspec"
)

func chainTask(id, kind string, owns []string, deps ...string) taskspec.Spec {
	s := task(id, deps...)
	s.Kind = kind
	s.Owns = owns
	return s
}

func TestDeepChainWarnsOnChainedTestTasks(t *testing.T) {
	t.Parallel()
	moves := chainTask("e2e-moves-resolve", "test", []string{"internal/cli/moves_e2e_test.go"}, "run-retry-watched-sendback")
	moves.Spec = "cover the retry in internal/cli/retry.go"
	p := mk(
		chainTask("taskmove-fanin-resolve", "implement", []string{"internal/taskmove/**"}),
		chainTask("run-retry-watched-sendback", "implement", []string{"internal/cli/retry.go"}, "taskmove-fanin-resolve"),
		moves,
		chainTask("e2e-verifier-sendback", "test", []string{"internal/cli/verifier_e2e_test.go"}, "e2e-moves-resolve"),
		chainTask("e2e-ci-block-clears", "test", []string{"internal/cli/ci_e2e_test.go"}, "e2e-verifier-sendback"),
	)
	want := `the longest dependency chain has 5 levels where 2 would do: ` +
		`taskmove-fanin-resolve -> run-retry-watched-sendback -> e2e-moves-resolve -> e2e-verifier-sendback -> e2e-ci-block-clears; ` +
		`unneeded dependencies on it: "run-retry-watched-sendback" on "taskmove-fanin-resolve" (shares and names none of its files), ` +
		`"e2e-verifier-sendback" on "e2e-moves-resolve" (a test task on a test task), ` +
		`"e2e-ci-block-clears" on "e2e-verifier-sendback" (a test task on a test task); ` +
		`depend only on tasks whose code a task needs`
	if got := p.DeepChainWarnings(); !slices.Equal(got, []string{want}) {
		t.Errorf("warnings = %q, want %q", got, want)
	}
	vs := p.DeepChainWarningValues()
	if len(vs) != 1 || vs[0].Kind != DeepChain || len(vs[0].Tasks) != 5 {
		t.Errorf("values = %+v, want one deep-chain warning naming 5 tasks", vs)
	}
	all := p.WarningValuesFor("", Toolchain{})
	if len(all) == 0 || all[len(all)-1].Kind != DeepChain {
		t.Errorf("WarningValuesFor = %+v, want deep-chain last", all)
	}
}

func TestDeepChainSilentForWidePlan(t *testing.T) {
	t.Parallel()
	p := mk(
		chainTask("a", "implement", []string{"a/**"}),
		chainTask("b", "implement", []string{"b/**"}),
		chainTask("c", "implement", []string{"c/**"}),
		chainTask("d", "test", []string{"d/**"}, "a", "b", "c"),
	)
	if got := p.DeepChainWarnings(); len(got) != 0 {
		t.Errorf("warnings = %q, want none", got)
	}
}

func TestDeepChainSilentWhenDependenciesShareFiles(t *testing.T) {
	t.Parallel()
	p := mk(
		chainTask("a", "implement", []string{"pkg/x.go"}),
		chainTask("b", "implement", []string{"pkg/x.go"}, "a"),
		chainTask("c", "implement", []string{"pkg/x.go"}, "b"),
		chainTask("d", "implement", []string{"pkg/x.go"}, "c"),
	)
	if got := p.DeepChainWarnings(); len(got) != 0 {
		t.Errorf("warnings = %q, want none", got)
	}
}
