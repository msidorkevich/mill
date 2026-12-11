package config

import (
	"bytes"
	"fmt"
	"strings"
	"text/template"
)

// MessageData is what the commit_message and pr_description templates are executed on. Every
// text field is on one line.
type MessageData struct {
	Title     string // the task title
	TaskID    string
	GoalID    string // "" for a task outside a goal
	GoalTitle string // "" for a task outside a goal
	// Stacked says what the commit goes on: "on review/<parent>" or "on <base> @<short sha>".
	Stacked    string
	Acceptance []string // the task's acceptance criteria
	// GatePassed says whether the gate passed at the published head; false means the gate
	// was deferred to the review's CI.
	GatePassed   bool
	GateSHA      string   // the short head commit the gate passed (or was deferred) at
	GateCommands []string // check_cmd and the task's checks
	Verdict      string   // the verifier's verdict
	Summary      string   // the verifier's summary, cut to 600 characters
	SummaryCut   bool     // the summary was cut
	CostUSD      float64  // what the task's runs cost
	Attempts     int      // the task's attempts
}

// DefaultPRDescription is the pr_description template used when the key is empty: the default
// commit message without its subject line.
const DefaultPRDescription = `Task: {{.TaskID}}
{{if .GoalID}}Goal: {{.GoalTitle}} ({{.GoalID}})
{{end}}Stacked {{.Stacked}}
{{if .Acceptance}}
Acceptance:
{{range .Acceptance}}- {{.}}
{{end}}{{end}}
Gate: {{if .GatePassed}}gate passed{{else}}deferred to CI{{end}} at {{.GateSHA}}
{{range .GateCommands}}  {{.}}
{{end}}
Verifier: {{.Verdict}}: {{.Summary}}
{{if .SummaryCut}}Full verdict: mill review show {{.TaskID}}
{{end}}Cost: ${{printf "%.2f" .CostUSD}} over {{.Attempts}} attempt(s)
`

// DefaultCommitMessage is the commit_message template used when the key is empty. mill
// appends the Mill-Task, Mill-Goal, Mill-Repo and Mill-Base trailers after it.
const DefaultCommitMessage = "{{.Title}}\n\n" + DefaultPRDescription

// sampleMessage is what Validate executes the templates on.
var sampleMessage = MessageData{
	Title: "Add a thing", TaskID: "g1/a", GoalID: "g1", GoalTitle: "A goal", Stacked: "on main @0123abcd",
	Acceptance: []string{"the thing exists"}, GatePassed: true, GateSHA: "0123abcd", GateCommands: []string{"make check"},
	Verdict: "pass", Summary: "fine", CostUSD: 1.5, Attempts: 1,
}

// RenderCommitMessage renders cfg's commit_message (DefaultCommitMessage when it is empty) on
// d, without the Mill-* trailers.
func RenderCommitMessage(cfg Config, d MessageData) (string, error) {
	return renderCommitMessage(cfg.CommitMessage, d)
}

// RenderPRDescription renders cfg's pr_description (DefaultPRDescription when it is empty)
// on d.
func RenderPRDescription(cfg Config, d MessageData) (string, error) {
	return render("pr_description", orDefault(cfg.PRDescription, DefaultPRDescription), d)
}

func renderCommitMessage(text string, d MessageData) (string, error) {
	out, err := render("commit_message", orDefault(text, DefaultCommitMessage), d)
	if err != nil {
		return "", err
	}
	subject, _, _ := strings.Cut(out, "\n")
	if strings.TrimSpace(subject) == "" {
		return "", fmt.Errorf("commit_message: the first line renders empty, so the commit would have no subject; start the template with the subject, e.g. {{.Title}}")
	}
	return out, nil
}

func orDefault(text, def string) string {
	if text == "" {
		return def
	}
	return text
}

// render parses text as the template of key and executes it on d. An unknown field is an
// error.
func render(key, text string, d MessageData) (string, error) {
	tmpl, err := template.New(key).Option("missingkey=error").Parse(text)
	if err != nil {
		return "", fmt.Errorf("%s: the template does not parse: %v; fix the Go text/template syntax", key, err)
	}
	var b bytes.Buffer
	if err := tmpl.Execute(&b, d); err != nil {
		return "", fmt.Errorf("%s: the template does not render: %v; use only the fields listed next to %s in the default config", key, err, key)
	}
	return b.String(), nil
}

// validateMessages reports a commit_message or pr_description that does not render on sample
// data, or a commit_message whose first line renders empty.
func (c Config) validateMessages(add func(format string, a ...any)) {
	if _, err := renderCommitMessage(c.CommitMessage, sampleMessage); err != nil {
		add("%w", err)
	}
	if _, err := render("pr_description", orDefault(c.PRDescription, DefaultPRDescription), sampleMessage); err != nil {
		add("%w", err)
	}
}
