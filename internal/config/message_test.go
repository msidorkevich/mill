package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMessageTemplateErrorsFailLoad(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, toml, key, want string }{
		{"commit_message does not parse", `commit_message = "{{.Title"`, "commit_message", "does not parse"},
		{"pr_description does not parse", `pr_description = "{{if .GatePassed}}x"`, "pr_description", "does not parse"},
		{"commit_message unknown field", `commit_message = "{{.Title}} {{.Nope}}"`, "commit_message", "Nope"},
		{"pr_description unknown field", `pr_description = "{{.Nope}}"`, "pr_description", "Nope"},
		{"commit_message empty first line", `commit_message = "{{if false}}x{{end}}\n\nbody"`, "commit_message", "first line renders empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tt.toml+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil {
				t.Fatalf("Load succeeded, want an error naming %s", tt.key)
			}
			if !strings.Contains(err.Error(), tt.key+":") || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load err = %v, want it to name %s and contain %q", err, tt.key, tt.want)
			}
		})
	}
}

func TestMessageTemplatesLoadAndRender(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	text := `commit_message = "{{.Title}}\n\n{{.Summary}}"` + "\n" + `pr_description = "{{.TaskID}} costs {{printf \"%.1f\" .CostUSD}}"` + "\n"
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	d := MessageData{Title: "T", TaskID: "g/a", Summary: "ok", CostUSD: 2}
	if got, err := RenderCommitMessage(cfg, d); err != nil || got != "T\n\nok" {
		t.Errorf("RenderCommitMessage = %q, %v; want %q", got, err, "T\n\nok")
	}
	if got, err := RenderPRDescription(cfg, d); err != nil || got != "g/a costs 2.0" {
		t.Errorf("RenderPRDescription = %q, %v; want %q", got, err, "g/a costs 2.0")
	}
}

func TestMessageDefaultsRenderWithoutSubjectInDescription(t *testing.T) {
	t.Parallel()
	cfg := Default()
	d := MessageData{Title: "Add x", TaskID: "g/a", GoalID: "g", GoalTitle: "Goal", Stacked: "on review/g/b",
		Acceptance: []string{"x exists"}, GateSHA: "abcd1234", GateCommands: []string{"make check"},
		Verdict: "pass", Summary: "fine", SummaryCut: true, CostUSD: 1.234, Attempts: 2}
	msg, err := RenderCommitMessage(cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := RenderPRDescription(cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	want := "Task: g/a\nGoal: Goal (g)\nStacked on review/g/b\n\nAcceptance:\n- x exists\n\n" +
		"Gate: deferred to CI at abcd1234\n  make check\n\nVerifier: pass: fine\n" +
		"Full verdict: mill review show g/a\nCost: $1.23 over 2 attempt(s)\n"
	if desc != want {
		t.Errorf("description =\n%q\nwant\n%q", desc, want)
	}
	if msg != "Add x\n\n"+want {
		t.Errorf("commit message =\n%q\nwant the subject, a blank line and the description", msg)
	}
}

func TestDefaultTOMLDocumentsMessageTemplates(t *testing.T) {
	t.Parallel()
	for _, want := range []string{`# commit_message = ""`, `# pr_description = ""`, ".Title", ".TaskID", ".GoalID", ".GoalTitle",
		".Stacked", ".Acceptance", ".GatePassed", ".GateSHA", ".GateCommands", ".Verdict", ".Summary", ".SummaryCut", ".CostUSD", ".Attempts",
		"Mill-Task, Mill-Goal, Mill-Repo and Mill-Base"} {
		if !strings.Contains(DefaultTOML, want) {
			t.Errorf("DefaultTOML does not document %q", want)
		}
	}
	cfg, err := Parse(DefaultTOML)
	if err != nil {
		t.Fatalf("DefaultTOML does not parse: %v", err)
	}
	if cfg.CommitMessage != "" || cfg.PRDescription != "" {
		t.Errorf("DefaultTOML sets commit_message %q, pr_description %q; want both empty", cfg.CommitMessage, cfg.PRDescription)
	}
}
