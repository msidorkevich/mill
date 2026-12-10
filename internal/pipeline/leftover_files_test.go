package pipeline

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// claMarkers is a file body with a conflict.
func claMarkers() string {
	return "top\n" + strings.Repeat("<", 7) + " ours\na\n" + strings.Repeat("=", 7) + "\nb\n" + strings.Repeat(">", 7) + " theirs\n"
}

// claRun is a one-attempt run of a standalone task: base is committed on main first, shell
// and files are the attempt's edits.
type claRun struct {
	base  map[string]string
	shell string
	files map[string]string
	spec  string
	accs  []string
	owns  []string
}

// claResult is what one claRun did.
type claResult struct {
	e       *env
	out     Outcome
	gateRan bool
}

func (r claRun) run(t *testing.T) claResult {
	t.Helper()
	marker, check := gateMarker(t)
	step := impl(r.files)
	step.Shell = r.shell
	e := setup(t, check, runner.Script{
		runner.RoleImplementer: {step},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) { c.MaxAttempts = 1; c.OwnsPolicy = "warn" })
	if len(r.base) > 0 {
		stackWriteFiles(t, e.root, r.base)
		if _, err := gitx.CommitAll(context.Background(), e.root, "base"); err != nil {
			t.Fatal(err)
		}
	}
	spec := taskspec.Spec{ID: "t", Title: "Task t", Kind: "implement", Spec: "edit files. " + r.spec,
		Acceptance: append([]string{"files edited"}, r.accs...), Checks: []string{}, Owns: append([]string{}, r.owns...), Size: "S"}
	if err := e.p.Store.CreateTask(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	out := e.run(t, "t")
	_, err := os.Stat(marker)
	return claResult{e: e, out: out, gateRan: err == nil}
}

// claRefused asserts that the attempt failed before the gate with one finding per file,
// each with the instruction want.
func claRefused(t *testing.T, r claResult, want string, files ...string) {
	t.Helper()
	if r.out.Status != store.TaskBlocked || r.gateRan || len(prompts(r.e.fake, runner.RoleVerifier)) != 0 {
		t.Fatalf("outcome = %+v, gate ran %v, want blocked before the gate and verifier\n%s", r.out, r.gateRan, r.e.out)
	}
	fs, err := LastFindings(context.Background(), r.e.p.Store, "t")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range fs {
		if f.Source != "mill" || !strings.Contains(f.Issue, want) {
			t.Errorf("finding = %+v, want source mill and %q", f, want)
		}
		got = append(got, f.File)
	}
	slices.Sort(got)
	slices.Sort(files)
	if !slices.Equal(got, files) {
		t.Fatalf("findings name %q, want %q", got, files)
	}
}

func claAllowed(t *testing.T, r claResult) {
	t.Helper()
	if r.out.Status != store.TaskVerified || !r.gateRan {
		t.Fatalf("outcome = %+v, gate ran %v\n%s", r.out, r.gateRan, r.e.out)
	}
}

func TestLeftoverFileFailsBeforeGate(t *testing.T) {
	t.Parallel()
	base := map[string]string{"docs/x.md": "x\n"}
	for _, f := range []string{"docs/x.md-e", "docs/x.md~", "y.orig", "docs/x.md.rej"} {
		t.Run(f, func(t *testing.T) {
			t.Parallel()
			claRefused(t, claRun{base: base, files: map[string]string{f: "x\n"}, owns: []string{"**"}}.run(t), "delete the file", f)
		})
	}
	t.Run("several", func(t *testing.T) {
		t.Parallel()
		claRefused(t, claRun{base: base, files: map[string]string{"a.orig": "1\n", "b.rej": "2\n"}}.run(t), "delete the file", "a.orig", "b.rej")
	})
	t.Run("counterpart added by the attempt", func(t *testing.T) {
		t.Parallel()
		claRefused(t, claRun{files: map[string]string{"n.md": "n\n", "n.md-e": "old\n"}}.run(t), "delete the file", "n.md-e")
	})
	t.Run("counterpart deleted by the attempt", func(t *testing.T) {
		t.Parallel()
		claRefused(t, claRun{base: base, shell: "mv docs/x.md docs/x.md~"}.run(t), "delete the file", "docs/x.md~")
	})
	t.Run("glob, longer path and similar name do not name it", func(t *testing.T) {
		t.Parallel()
		claRefused(t, claRun{base: base, files: map[string]string{"y.orig": "x\n"}, owns: []string{"*.orig"},
			spec: "Remove *y.orig, docs/y.orig, y.orig.txt and my.orig."}.run(t), "delete the file", "y.orig")
	})
}

func TestLeftoverFileAllowed(t *testing.T) {
	t.Parallel()
	for name, r := range map[string]claRun{
		"named in spec":          {files: map[string]string{"t/y.orig": "x\n"}, spec: "Create my/t/y.orig-like `t/y.orig`."},
		"ends a spec sentence":   {files: map[string]string{"t/y.orig": "x\n"}, spec: "Create ./t/y.orig."},
		"named in acceptance":    {files: map[string]string{"README-e": "x\n"}, accs: []string{"README-e exists"}},
		"a link in the spec":     {files: map[string]string{"y.rej": "x\n"}, spec: "Create [y.rej](y)."},
		"literal owns":           {files: map[string]string{"y.rej": "x\n"}, owns: []string{"y.rej"}},
		"no tracked counterpart": {files: map[string]string{"run-e": "x\n", "z~": "x\n"}},
		"changed, not added":     {base: map[string]string{"y.orig": "x\n"}, files: map[string]string{"y.orig": "y\n"}},
		"moved directory":        {base: map[string]string{"a/y.orig": "one\ntwo\n"}, shell: "mv a b"},
		"deleted":                {base: map[string]string{"y.orig": "x\n"}, shell: "rm y.orig"},
		"symlink":                {shell: "ln -s nowhere y.orig; ln -s nowhere link"},
		"submodule":              {shell: "git init -q sub && cd sub && git -c user.name=a -c user.email=a@b commit -q --allow-empty -m x"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			claAllowed(t, r.run(t))
		})
	}
}

func TestConflictMarkersAddedFailBeforeGate(t *testing.T) {
	t.Parallel()
	base := map[string]string{"x.md": "x\n"}
	for name, r := range map[string]claRun{
		"changed file":          {base: base, files: map[string]string{"x.md": claMarkers(), "ok.txt": "ok\n"}},
		"new file it owns":      {files: map[string]string{"x.md": claMarkers()}, owns: []string{"x.md"}},
		"beside a deleted file": {base: base, shell: "rm README", files: map[string]string{"x.md": claMarkers()}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			claRefused(t, r.run(t), "resolve the markers", "x.md")
		})
	}
}

func TestConflictMarkersAtStartAreAllowed(t *testing.T) {
	t.Parallel()
	base := map[string]string{"x.md": claMarkers() + strings.Repeat("line\n", 50)}
	for name, r := range map[string]claRun{
		"changed": {base: base, files: map[string]string{"x.md": "new\n" + base["x.md"]}},
		"renamed": {base: base, shell: "mv x.md y.md && echo more >> y.md"},
		// Indented, so not a marker, though it starts the file.
		"indented text": {files: map[string]string{"z.md": "  " + strings.Repeat("<", 7) + " x\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			claAllowed(t, r.run(t))
		})
	}
}

func TestLeftoverFileRepeatedBlocksAsLoop(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"y.orig": "1\n"}), impl(map[string]string{"y.orig": "2\n"})},
	}, func(c *config.Config) { c.MaxAttempts = 5 })
	e.task(t, "t")
	out := e.run(t, "t")
	if out.Status != store.TaskBlocked || out.Attempts != 2 || !strings.Contains(out.Reason, "committed y.orig") || strings.Contains(out.Reason, "widen owns") {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if ip := prompts(e.fake, runner.RoleImplementer); !strings.Contains(ip[1], "[mill] y.orig: ") {
		t.Fatalf("second prompt lacks the finding:\n%s", ip[1])
	}
}

func TestLeftoverFileFailsGateOnlyAttempt(t *testing.T) {
	t.Parallel()
	marker, check := gateMarker(t)
	e := setup(t, check, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"y.orig": "1\n"})},
	}, func(c *config.Config) { c.MaxAttempts = 1 })
	e.task(t, "t")
	e.run(t, "t") // commits y.orig, is refused and blocks
	// A gate that could not run makes the next run start with a gate-only attempt.
	if _, err := e.p.Store.AppendEvent(context.Background(), EventGateEnvMissing, "", "t", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	e.run(t, "t")
	if !strings.Contains(e.out.String(), "t a2 gate      checking the head") || !strings.Contains(e.out.String(), "t a2 leftover  1 file(s)") {
		t.Fatalf("log:\n%s", e.out)
	}
	if _, err := os.Stat(marker); err == nil || len(prompts(e.fake, runner.RoleVerifier)) != 0 {
		t.Fatal("the gate or the verifier ran")
	}
}

func TestLeftoverCheckErrorIsNotAPass(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{}, nil)
	ctx := context.Background()
	if _, err := leftoverFiles(ctx, store.Task{}, e.root, "no-such-rev", "HEAD"); err == nil {
		t.Error("an unknown starting point gave no error")
	}
	if _, err := markedBlobs(ctx, e.root, []string{strings.Repeat("1", 40)}); err == nil {
		t.Error("an unreadable file gave no error")
	}
}

// claSection is the section of the implementer prompt on other tasks' files, "" when absent.
func claSection(p string) string {
	_, s, _ := strings.Cut(p, "## Files other tasks of this goal own\n")
	s, _, _ = strings.Cut(s, "\n##")
	return s
}

func TestSiblingFilesReachEveryImplementerPromptOfGoalTask(t *testing.T) {
	t.Parallel()
	e := setup(t, "test -f ok", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a"}), impl(map[string]string{"ok": "a"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) { c.OwnsPolicy = "warn" })
	e.ownsDepsGoal(t,
		goalTask{id: "a", owns: []string{"a.txt", "ok", "pkg/**"}},
		goalTask{id: "b", owns: []string{"b.txt", "ok", "pkg/x.go", "pkg/*.go"}},
		goalTask{id: "c", owns: []string{"docs/**"}, deps: []string{"a"}},
		goalTask{id: "landed", owns: []string{"landed.txt"}},
		goalTask{id: "dropped", owns: []string{"dropped.txt"}},
		goalTask{id: "same", owns: []string{"a.txt"}},
	)
	storetest.SetStatus(t, e.p.Store, "g1/landed", store.TaskLanded)
	storetest.SetStatus(t, e.p.Store, "g1/dropped", store.TaskDropped)
	if out := e.run(t, "g1/a"); out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	ps := prompts(e.fake, runner.RoleImplementer)
	for i, p := range ps {
		list, rule, _ := strings.Cut(claSection(p), "\n\n")
		if list != "- g1/b: b.txt, pkg/*.go\n- g1/c: docs/**" {
			t.Errorf("attempt %d lists %q", i+1, list)
		}
		if !strings.Contains(rule, "Do not change these files") || !strings.Contains(rule, "Documentation owned by another task is written by that task.") {
			t.Errorf("attempt %d lacks the rules: %q", i+1, rule)
		}
	}
}

func TestSiblingFilesAbsentFromStandalonePrompt(t *testing.T) {
	t.Parallel()
	r := claRun{files: map[string]string{"a": "a"}}.run(t)
	claAllowed(t, r)
	if ps := prompts(r.e.fake, runner.RoleImplementer); len(ps) != 1 || strings.Contains(ps[0], "other tasks of this goal own") {
		t.Fatalf("prompts = %q", ps)
	}
}
