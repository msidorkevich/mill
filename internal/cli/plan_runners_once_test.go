package cli

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
)

// proMark is a variable only opencode's env allow-list admits (every OPENCODE_* one).
const proMark = "OPENCODE_PRO_MARK=1"

// proPlan runs mill plan in root and returns how often runners were built and the planner's
// requests. It sets package-level hooks, so its callers must not be parallel.
func proPlan(t *testing.T, root string) (int, []runner.Request) {
	t.Helper()
	k, v, _ := strings.Cut(proMark, "=")
	t.Setenv(k, v)

	builds := 0
	orig := newRunnersFn
	newRunnersFn = func(cfg config.Config, paths project.Paths, h host.Host) (runner.Runner, map[runner.Role][]string, error) {
		builds++
		return orig(cfg, paths, h)
	}
	rec := &recordingRunner{}
	wrapPlanRunner = func(r runner.Runner) runner.Runner { rec.Runner = r; return rec }
	t.Cleanup(func() { newRunnersFn, wrapPlanRunner = orig, nil })

	if r := runEnv(t, root, Env{Home: t.TempDir()}, "plan", "add a greeting"); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "goal", "list"); !strings.Contains(r.stdout, "draft") {
		t.Errorf("no draft goal after planning: %+v", r)
	}
	return builds, rec.reqs
}

// proRepo makes an initialized repo with the fake runner as default and the given
// [runner.*] tables.
func proRepo(t *testing.T, script, tables string) string {
	t.Helper()
	root := planRepo(t)
	cfg := "check_cmd = \"true\"\nworktree_root = \"" + t.TempDir() + "\"\n[host]\nkind = \"exec\"\n" +
		"[runner]\nkind = \"fake\"\nfake_script = \"script.json\"\n" + tables
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root+"/script.json", []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestPlanBuildsRunnersOnceWithFakePlanner(t *testing.T) {
	// The implementer is on opencode, so the planner's list must differ from the union.
	root := proRepo(t, `{"planner": [{"output": `+validPlan+`}]}`,
		"[runner.roles]\nimplementer = \"opencode\"\n[runner.opencode]\nbin = \""+rprFakeOpencode(t)+"\"\n"+
			"[runner.opencode.models]\nimplementer = \""+rprModel+"\"\n")
	builds, reqs := proPlan(t, root)
	if builds != 1 {
		t.Errorf("runners built %d times, want 1", builds)
	}
	if len(reqs) != 1 {
		t.Fatalf("planner requests = %d, want 1", len(reqs))
	}
	if slices.Contains(reqs[0].Env, proMark) {
		t.Errorf("the fake planner received opencode's variable %s", proMark)
	}
}

func TestPlanBuildsRunnersOnceWithOpencodePlanner(t *testing.T) {
	root := proRepo(t, `{}`,
		"[runner.roles]\nplanner = \"opencode\"\n[runner.opencode]\nbin = \""+rprPlannerOpencode(t)+"\"\n"+
			"[runner.opencode.models]\nplanner = \""+rprModel+"\"\n")
	builds, reqs := proPlan(t, root)
	if builds != 1 {
		t.Errorf("runners built %d times, want 1", builds)
	}
	if len(reqs) != 1 {
		t.Fatalf("planner requests = %d, want 1", len(reqs))
	}
	if !slices.Contains(reqs[0].Env, proMark) {
		t.Errorf("the opencode planner's env lacks %s, from opencode's allow-list", proMark)
	}
}
