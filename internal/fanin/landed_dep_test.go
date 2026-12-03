package fanin

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

func fldGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func fldCommit(t *testing.T, dir, file string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(file+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fldGit(t, dir, "add", file)
	fldGit(t, dir, "commit", "-q", "-m", file)
	return fldGit(t, dir, "rev-parse", "HEAD")
}

type fldFixture struct {
	s            *store.Store
	cfg          config.Config
	root         string
	task         store.Task
	baseTip      string // the tip of the remote base branch
	verifiedHead string
}

// fldSetup builds goal g1 with task c depending on a landed and a verified task, in the order
// given (the last of equally deep dependencies is the deepest). The landed dependency was
// squash-landed and its local branch deleted; withRow keeps its branch row in the store.
func fldSetup(t *testing.T, deps []string, withRow bool) fldFixture {
	t.Helper()
	return fldSetupLandedAs(t, deps, withRow, store.TaskLanded)
}

// fldSetupLandedAs is fldSetup with the dependency named landed in status landedStatus. The
// task-landed event is recorded either way, so only the status differs.
func fldSetupLandedAs(t *testing.T, deps []string, withRow bool, landedStatus string) fldFixture {
	t.Helper()
	ctx := context.Background()
	remote, root := t.TempDir(), t.TempDir()
	fldGit(t, remote, "init", "-q", "--bare", "-b", "main")
	fldGit(t, root, "init", "-q", "-b", "main")
	fldCommit(t, root, "base")
	fldGit(t, root, "remote", "add", "origin", remote)
	fldGit(t, root, "push", "-q", "origin", "main")
	heads := map[string]string{}
	for _, id := range []string{"landed", "verified"} {
		fldGit(t, root, "checkout", "-q", "-b", "mill/g1/"+id, "main")
		heads[id] = fldCommit(t, root, id)
	}
	fldGit(t, root, "checkout", "-q", "main")
	landing := fldCommit(t, root, "landed")
	fldGit(t, root, "push", "-q", "origin", "main")
	fldGit(t, root, "branch", "-q", "-D", "mill/g1/landed")

	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	var pl plan.Plan
	for _, id := range []string{"landed", "verified", "c"} {
		spec := taskspec.Spec{ID: id, Title: id, Kind: "implement", Size: "S"}
		if id == "c" {
			spec.DependsOn = deps
		}
		pl.Tasks = append(pl.Tasks, spec)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	for id, status := range map[string]string{"landed": landedStatus, "verified": store.TaskVerified} {
		storetest.SetStatus(t, s, "g1/"+id, status)
		if id == "landed" && !withRow {
			continue
		}
		if err := s.SaveBranch(ctx, store.Branch{TaskID: "g1/" + id, Name: "mill/g1/" + id, Base: "main", HeadSHA: heads[id]}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AppendEvent(ctx, "task-landed", "", "g1/landed", map[string]string{"commit": landing}); err != nil {
		t.Fatal(err)
	}
	task, err := s.GetTask(ctx, "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Remote, cfg.BaseBranch = "origin", "main"
	return fldFixture{s: s, cfg: cfg, root: root, task: task, baseTip: landing, verifiedHead: heads["verified"]}
}

var fldOrders = map[string][]string{
	"landed is deepest":   {"verified", "landed"},
	"verified is deepest": {"landed", "verified"},
}

func TestStartResolvesLandedDepWithoutBranchToRemoteBase(t *testing.T) {
	for name, deps := range fldOrders {
		for _, withRow := range []bool{true, false} {
			f := fldSetup(t, deps, withRow)
			tg, err := Start(context.Background(), f.s, f.cfg, f.root, f.task)
			if err != nil {
				t.Fatalf("%s, row %v: %v", name, withRow, err)
			}
			if tg.Wait != "" || tg.BaseSHA != f.verifiedHead || tg.Upstream == nil ||
				tg.Upstream.Branch != "origin/main" || tg.Upstream.Head != f.baseTip {
				t.Errorf("%s, row %v: target %+v, upstream %+v", name, withRow, tg, tg.Upstream)
			}
		}
	}
}

func TestPlanResolvesLandedDepWithoutBranchToRemoteBase(t *testing.T) {
	for name, deps := range fldOrders {
		for _, withRow := range []bool{true, false} {
			f := fldSetup(t, deps, withRow)
			tg, err := Plan(context.Background(), f.s, f.cfg, f.root, f.task)
			if err != nil {
				t.Fatalf("%s, row %v: %v", name, withRow, err)
			}
			if deps[1] == "landed" {
				if !tg.Landed || tg.Onto != "origin/main" || tg.BaseSHA != f.baseTip {
					t.Errorf("%s, row %v: target %+v", name, withRow, tg)
				}
				continue
			}
			if tg.BaseSHA != f.verifiedHead || tg.Upstream == nil ||
				tg.Upstream.Branch != "origin/main" || tg.Upstream.Head != f.baseTip {
				t.Errorf("%s, row %v: target %+v, upstream %+v", name, withRow, tg, tg.Upstream)
			}
		}
	}
}

func TestStartFailsOnVerifiedNotLandedDepWithoutBranch(t *testing.T) {
	f := fldSetup(t, fldOrders["verified is deepest"], true)
	fldGit(t, f.root, "branch", "-q", "-D", "mill/g1/verified")
	_, err := Start(context.Background(), f.s, f.cfg, f.root, f.task)
	if err == nil || !strings.Contains(err.Error(), `head of dependency branch "mill/g1/verified"`) {
		t.Fatalf("error = %v", err)
	}
}

func TestPlanMergesBaseTipForLandedDepWithoutBranchOrLanding(t *testing.T) {
	f := fldSetup(t, fldOrders["verified is deepest"], false)
	// A later task-landed event without a commit leaves the landing unknown.
	if _, err := f.s.AppendEvent(context.Background(), "task-landed", "", "g1/landed", map[string]string{}); err != nil {
		t.Fatal(err)
	}
	tg, err := Plan(context.Background(), f.s, f.cfg, f.root, f.task)
	if err != nil {
		t.Fatal(err)
	}
	if tg.BaseSHA != f.verifiedHead || tg.Upstream == nil || tg.Upstream.Head != f.baseTip {
		t.Errorf("target %+v, upstream %+v", tg, tg.Upstream)
	}
}

func TestPlanFailsOnNotLandedDepWithoutBranchRow(t *testing.T) {
	f := fldSetupLandedAs(t, fldOrders["verified is deepest"], false, store.TaskVerified)
	_, err := Plan(context.Background(), f.s, f.cfg, f.root, f.task)
	if err == nil || !strings.Contains(err.Error(), "dependency g1/landed of g1/c has no branch") {
		t.Fatalf("error = %v", err)
	}
}
