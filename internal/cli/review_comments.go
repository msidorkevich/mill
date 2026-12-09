package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/msidorkevich/mill/internal/store"
)

const schemaPRCommentsList = "mill/pr-comments-list@1"

const reviewCommentsUsage = "mill review comments <task> [--json] [--ignore <id,id>]"

// prCommentsListDoc is the document of mill review comments --json.
type prCommentsListDoc struct {
	Schema   string            `json:"schema"`
	Task     string            `json:"task"`
	Comments []store.PRComment `json:"comments"`
}

// runReviewComments lists the stored pull request comments of a task, or ignores some.
func runReviewComments(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "review comments")
	asJSON := fs.Bool("json", false, "print one JSON document")
	ignore := fs.String("ignore", "", "ignore these comments (comma-separated ids)")
	id, code, ok := goalArg(env, "review comments", reviewCommentsUsage, fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill review comments: %v\n", err)
		return ExitError
	}
	if *ignore != "" && *asJSON {
		fmt.Fprintln(env.Stderr, "mill review comments: --ignore and --json cannot be combined; ignore first, then list")
		return ExitUsage
	}
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if _, err := s.GetTask(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fail(fmt.Errorf("no task %s; see `mill review` for the tasks to review", id))
		}
		return fail(err)
	}
	if *ignore != "" {
		ids, err := commentIDs(*ignore)
		if err != nil {
			return fail(err)
		}
		if err := s.IgnorePRComments(ctx, id, ids); err != nil {
			return fail(err)
		}
		fmt.Fprintf(env.Stdout, "Ignored %d PR comment(s) of %s: %s\n", len(ids), id, strings.Join(ids, ", "))
		return ExitOK
	}
	list, err := s.ListPRComments(ctx, id)
	if err != nil {
		return fail(err)
	}
	if list == nil {
		list = []store.PRComment{}
	}
	if *asJSON {
		return encodeJSON(env, "mill review comments", prCommentsListDoc{Schema: schemaPRCommentsList, Task: id, Comments: list})
	}
	if len(list) == 0 {
		fmt.Fprintf(env.Stdout, "no PR comments on %s\n", id)
		return ExitOK
	}
	tw := tabwriter.NewWriter(env.Stdout, 2, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATE\tAUTHOR\tWHERE\tCOMMENT\tURL")
	for _, c := range list {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", c.ID, c.State, dash(c.Author), commentWhere(c), dash(firstLine(c.Body)), dash(c.URL))
	}
	tw.Flush()
	return ExitOK
}

// commentsToConfirm checks the comments ids of task can be sent back and returns those not
// confirmed yet. An unknown or already sent id is an error naming it.
func commentsToConfirm(ctx context.Context, s *store.Store, task string, ids []string) ([]string, error) {
	list, err := s.ListPRComments(ctx, task)
	if err != nil {
		return nil, err
	}
	states := map[string]string{}
	for _, c := range list {
		states[c.ID] = c.State
	}
	var confirm []string
	for _, cid := range ids {
		switch st, ok := states[cid]; {
		case !ok:
			return nil, fmt.Errorf("comment %s of %s is unknown; see `mill review comments %s` for its comments; nothing was sent", cid, task, task)
		case st == store.PRCommentSent:
			return nil, fmt.Errorf("comment %s of %s is sent already; see `mill review comments %s` for the comments still to send; nothing was sent", cid, task, task)
		case st != store.PRCommentConfirmed:
			confirm = append(confirm, cid)
		}
	}
	return confirm, nil
}

// commentIDs splits a comma-separated list of comment ids.
func commentIDs(v string) ([]string, error) {
	var ids []string
	seen := map[string]bool{}
	for _, f := range strings.Split(v, ",") {
		if f = strings.TrimSpace(f); f != "" && !seen[f] {
			seen[f] = true
			ids = append(ids, f)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("no comment ids in %q; give them comma-separated, as `mill review comments <task>` lists them", v)
	}
	return ids, nil
}

// commentWhere is path:line of a comment, its path without a line, or "-" for a comment on
// the whole pull request.
func commentWhere(c store.PRComment) string {
	switch {
	case c.Path != "" && c.Line > 0:
		return c.Path + ":" + strconv.Itoa(c.Line)
	case c.Path != "":
		return c.Path
	}
	return "-"
}
