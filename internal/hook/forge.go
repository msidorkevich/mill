package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
)

// The forge query events: the status hook answers questions about pull requests that
// belong to no task.
const (
	EventPRState    = "pr-state"    // to read the state of the pull request of one branch
	EventPRList     = "pr-list"     // to list the pull requests of branches matching a pattern
	EventPRComments = "pr-comments" // to list the comments on the pull request of one branch
)

// The versions of the forge query documents: ForgeQuerySchema on stdin, the others on
// stdout.
const (
	ForgeQuerySchema = "mill/forge-query@1"
	PRStateSchema    = "mill/pr-state@1"
	PRListSchema     = "mill/pr-list@1"
	PRCommentsSchema = "mill/pr-comments@1"
)

// ErrPRCommentsUnsupported is returned (wrapped) when the status hook does not answer
// pr-comments: it exits 64 or exits 0 printing no mill/pr-comments@1 object.
var ErrPRCommentsUnsupported = errors.New("the status hook does not support pr-comments")

// PRStates are the states a pr-state hook may report; "none" means the branch has no PR.
var PRStates = []string{"open", "merged", "closed", "none"}

// ForgeQuery is the JSON a status hook reads on stdin for a forge query event.
type ForgeQuery struct {
	Schema     string `json:"schema"`
	Event      string `json:"event"`
	Remote     string `json:"remote"`
	RemoteURL  string `json:"remote_url"`
	BaseBranch string `json:"base_branch"`
	// Branch is the branch whose PR a pr-state query asks about.
	Branch string `json:"branch,omitempty"`
	// BranchPattern selects the branches a pr-list query lists PRs for.
	BranchPattern string `json:"branch_pattern,omitempty"`
	// PR is the pull request number a pr-comments query asks about.
	PR int `json:"pr,omitempty"`
}

// PRState is the state of the pull request of one branch.
type PRState struct {
	Number int
	State  string // open, merged, closed or none
	Target string // the branch the PR targets
	URL    string
}

// PR is one pull request a pr-list query returned.
type PR struct {
	Number int    `json:"number"`
	Branch string `json:"branch"`
	Target string `json:"target"`
	URL    string `json:"url"`
	Title  string `json:"title"`
}

// PRStateDocument is what a status hook prints on stdout for a pr-state query.
type PRStateDocument struct {
	Schema string `json:"schema"`
	Number int    `json:"number"`
	State  string `json:"state"`
	Target string `json:"target"`
	URL    string `json:"url"`
}

// PRListDocument is what a status hook prints on stdout for a pr-list query.
type PRListDocument struct {
	Schema string `json:"schema"`
	PRs    []PR   `json:"prs"`
}

// PRComment is one comment on a pull request.
type PRComment struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	CreatedAt string `json:"created_at"`
	URL       string `json:"url"`
	Path      string `json:"path,omitempty"`
	Line      int    `json:"line,omitempty"`
	Body      string `json:"body"`
	Confirmed bool   `json:"confirmed"`
}

// PRCommentsDocument is what a status hook prints on stdout for a pr-comments query.
type PRCommentsDocument struct {
	Schema   string      `json:"schema"`
	Comments []PRComment `json:"comments"`
}

// ForgeQueries reports whether forge queries can run: a status hook is configured.
func ForgeQueries(cfg config.Config) bool {
	return cfg.Status != ""
}

// QueryPRState asks the status hook for the state of branch's pull request.
func QueryPRState(ctx context.Context, r Runner, branch string) (PRState, error) {
	q, err := forgeQuery(ctx, r, EventPRState)
	if err != nil {
		return PRState{}, err
	}
	q.Branch = branch
	raw, err := runQuery(ctx, r, q, "branch "+branch, PRStateSchema)
	if err != nil {
		return PRState{}, err
	}
	var d PRStateDocument
	if err := json.Unmarshal(raw, &d); err != nil {
		return PRState{}, queryOutputErr(EventPRState, "branch "+branch, PRStateSchema, fmt.Errorf("decode: %w", err))
	}
	if err := validPRState(d); err != nil {
		return PRState{}, queryOutputErr(EventPRState, "branch "+branch, PRStateSchema, err)
	}
	return PRState{Number: d.Number, State: d.State, Target: d.Target, URL: d.URL}, nil
}

// ListPRs asks the status hook for the pull requests of the branches matching pattern.
func ListPRs(ctx context.Context, r Runner, pattern string) ([]PR, error) {
	q, err := forgeQuery(ctx, r, EventPRList)
	if err != nil {
		return nil, err
	}
	q.BranchPattern = pattern
	what := "branch pattern " + pattern
	raw, err := runQuery(ctx, r, q, what, PRListSchema)
	if err != nil {
		return nil, err
	}
	var d struct {
		Schema string `json:"schema"`
		PRs    *[]PR  `json:"prs"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, queryOutputErr(EventPRList, what, PRListSchema, fmt.Errorf("decode: %w", err))
	}
	if d.Schema != PRListSchema {
		return nil, queryOutputErr(EventPRList, what, PRListSchema, fmt.Errorf("schema is %q, want %q", d.Schema, PRListSchema))
	}
	if d.PRs == nil {
		return nil, queryOutputErr(EventPRList, what, PRListSchema, errors.New("prs is missing; print an empty array when there are none"))
	}
	prs := *d.PRs
	for i, pr := range prs {
		if pr.Number <= 0 {
			return nil, queryOutputErr(EventPRList, what, PRListSchema, fmt.Errorf("pr %d has number %d, want a positive number", i+1, pr.Number))
		}
		if pr.Branch == "" {
			return nil, queryOutputErr(EventPRList, what, PRListSchema, fmt.Errorf("pr #%d has no branch", pr.Number))
		}
	}
	if prs == nil {
		prs = []PR{}
	}
	return prs, nil
}

// QueryPRComments asks the status hook for the comments on pull request pr of branch.
// It fails with ErrPRCommentsUnsupported when the hook does not answer pr-comments.
func QueryPRComments(ctx context.Context, r Runner, branch string, pr int) ([]PRComment, error) {
	q, err := forgeQuery(ctx, r, EventPRComments)
	if err != nil {
		return nil, err
	}
	q.Branch = branch
	q.PR = pr
	what := fmt.Sprintf("branch %s (pr #%d)", branch, pr)
	raw, err := runQuery(ctx, r, q, what, PRCommentsSchema)
	if err != nil {
		return nil, err
	}
	var d struct {
		Schema   string       `json:"schema"`
		Comments *[]PRComment `json:"comments"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, queryOutputErr(EventPRComments, what, PRCommentsSchema, fmt.Errorf("decode: %w", err))
	}
	if d.Schema != PRCommentsSchema {
		return nil, queryOutputErr(EventPRComments, what, PRCommentsSchema, fmt.Errorf("schema is %q, want %q", d.Schema, PRCommentsSchema))
	}
	if d.Comments == nil {
		return nil, queryOutputErr(EventPRComments, what, PRCommentsSchema, errors.New("comments is missing; print an empty array when there are none"))
	}
	comments := *d.Comments
	seen := map[string]bool{}
	for i, c := range comments {
		switch {
		case c.ID == "":
			return nil, queryOutputErr(EventPRComments, what, PRCommentsSchema, fmt.Errorf("comment %d has no id", i+1))
		case c.Body == "":
			return nil, queryOutputErr(EventPRComments, what, PRCommentsSchema, fmt.Errorf("comment %q has no body", c.ID))
		case seen[c.ID]:
			return nil, queryOutputErr(EventPRComments, what, PRCommentsSchema, fmt.Errorf("comment id %q appears twice; make ids unique", c.ID))
		}
		seen[c.ID] = true
	}
	if comments == nil {
		comments = []PRComment{}
	}
	return comments, nil
}

// forgeQuery builds the stdin document of event, or fails when no status hook is set.
func forgeQuery(ctx context.Context, r Runner, event string) (ForgeQuery, error) {
	if !ForgeQueries(r.Cfg) {
		return ForgeQuery{}, fmt.Errorf("forge query %s: no status hook is configured; set `status` in the config to a command that answers %s, %s and %s",
			event, EventPRState, EventPRList, EventPRComments)
	}
	url, err := gitx.RemoteURL(ctx, r.Root, r.Cfg.Remote)
	if err != nil {
		return ForgeQuery{}, fmt.Errorf("forge query %s: remote %q is not configured in git; add it with `git remote add %s <url>` or set `remote` in the config: %w",
			event, r.Cfg.Remote, r.Cfg.Remote, err)
	}
	return ForgeQuery{
		Schema:     ForgeQuerySchema,
		Event:      event,
		Remote:     r.Cfg.Remote,
		RemoteURL:  url,
		BaseBranch: r.Cfg.BaseBranch,
	}, nil
}

// runQuery runs the status hook for q and returns the last JSON object it printed.
func runQuery(ctx context.Context, r Runner, q ForgeQuery, what, schema string) (json.RawMessage, error) {
	res, err := r.Run(ctx, q.Event, "", "", q)
	if err != nil {
		return nil, fmt.Errorf("forge query %s for %s: %w", q.Event, what, err)
	}
	fix := fmt.Sprintf("fix the status hook's %s answer and try again", q.Event)
	switch {
	case res.Skipped:
		return nil, fmt.Errorf("forge query %s for %s: no status hook is configured; set `status` in the config", q.Event, what)
	case res.TimedOut:
		return nil, fmt.Errorf("status hook (%s) for %s timed out after %s: %s; make it faster or raise hook_timeout in the config",
			q.Event, what, r.Cfg.HookTimeout.Duration, res.Tail)
	case res.ExitCode == 64 && q.Event == EventPRComments:
		return nil, fmt.Errorf("status hook (%s) for %s exited 64: %w; make the hook answer pr-comments to use it", q.Event, what, ErrPRCommentsUnsupported)
	case res.ExitCode != 0:
		return nil, fmt.Errorf("status hook (%s) for %s failed (exit %d): %s; %s", q.Event, what, res.ExitCode, res.Tail, fix)
	}
	raw, ok := lastObject([]byte(res.Stdout))
	if !ok && q.Event == EventPRComments {
		return nil, fmt.Errorf("status hook (%s) for %s printed no %s object: %w; make the hook answer pr-comments to use it", q.Event, what, schema, ErrPRCommentsUnsupported)
	}
	if !ok {
		return nil, queryOutputErr(q.Event, what, schema, fmt.Errorf("stdout has no JSON object: %s", res.Tail))
	}
	return raw, nil
}

func queryOutputErr(event, what, schema string, err error) error {
	return fmt.Errorf("status hook (%s) for %s printed no valid %s JSON: %w; fix the hook to print a %s object on stdout",
		event, what, schema, err, schema)
}

func validPRState(d PRStateDocument) error {
	if d.Schema != PRStateSchema {
		return fmt.Errorf("schema is %q, want %q", d.Schema, PRStateSchema)
	}
	ok := false
	for _, s := range PRStates {
		ok = ok || d.State == s
	}
	if !ok {
		return fmt.Errorf("state is %q, want one of %v", d.State, PRStates)
	}
	if d.State != "none" && d.Number <= 0 {
		return fmt.Errorf("state is %q but number is %d, want a positive number", d.State, d.Number)
	}
	return nil
}
