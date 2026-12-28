package plan

import (
	"slices"
	"strings"
	"testing"
)

func workflowOwnerTask(id string, owns ...string) Plan {
	s := task(id)
	s.Owns = owns
	return mk(s)
}

func TestWorkflowOwnerWarnsWhenPushIsUnknown(t *testing.T) {
	t.Parallel()
	for _, owns := range []string{".github/workflows/**", ".github/workflows/check.yml", ".github/**", "**"} {
		for _, push := range []string{"", "unknown"} {
			p := workflowOwnerTask("x", owns)
			vs := p.WorkflowOwnerWarningValues(Toolchain{WorkflowPush: push})
			if len(vs) != 1 || vs[0].Kind != WorkflowOwner || !slices.Equal(vs[0].Tasks, []string{"x"}) {
				t.Fatalf("owns %q push %q: values = %+v, want one workflow-owner warning for x", owns, push, vs)
			}
			for _, want := range []string{`"x"`, "Workflows permission", `forge_workflow_push = "yes"`, ".mill/config.toml"} {
				if !strings.Contains(vs[0].Text, want) {
					t.Errorf("owns %q push %q: text %q lacks %q", owns, push, vs[0].Text, want)
				}
			}
		}
	}
}

func TestWorkflowOwnerSaysPushIsRefusedWhenPushIsNo(t *testing.T) {
	t.Parallel()
	vs := workflowOwnerTask("x", ".github/workflows/**").WorkflowOwnerWarningValues(Toolchain{WorkflowPush: "no"})
	if len(vs) != 1 {
		t.Fatalf("values = %+v, want one", vs)
	}
	for _, want := range []string{`"x"`, "push will be refused", "pushed by hand"} {
		if !strings.Contains(vs[0].Text, want) {
			t.Errorf("text %q lacks %q", vs[0].Text, want)
		}
	}
}

func TestWorkflowOwnerNoWarningWhenPushIsYes(t *testing.T) {
	t.Parallel()
	p := workflowOwnerTask("x", ".github/workflows/**")
	if got := p.WorkflowOwnerWarnings(Toolchain{WorkflowPush: "yes"}); len(got) != 0 {
		t.Errorf("warnings = %q, want none", got)
	}
}

func TestWorkflowOwnerNoWarningForTasksWithoutWorkflowPaths(t *testing.T) {
	t.Parallel()
	p := workflowOwnerTask("x", "internal/**", ".github/CODEOWNERS", "docs/*.md")
	for _, push := range []string{"", "no", "unknown", "yes"} {
		if got := p.WorkflowOwnerWarnings(Toolchain{WorkflowPush: push}); len(got) != 0 {
			t.Errorf("push %q: warnings = %q, want none", push, got)
		}
	}
}

func TestWorkflowOwnerIsPartOfWarningValuesFor(t *testing.T) {
	t.Parallel()
	p := workflowOwnerTask("x", ".github/workflows/check.yml")
	n := 0
	for _, w := range p.WarningValuesFor("make check", Toolchain{}) {
		if w.Kind == WorkflowOwner {
			n++
		}
	}
	if n != 1 {
		t.Errorf("workflow-owner warnings in WarningValuesFor = %d, want 1", n)
	}
}
