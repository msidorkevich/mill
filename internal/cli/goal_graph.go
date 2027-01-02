package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/msidorkevich/mill/internal/graph"
	"github.com/msidorkevich/mill/internal/waits"
)

// runGoalGraph prints a goal's task graph: the task tree and the counts by status, or a
// Mermaid flowchart with --mermaid.
func runGoalGraph(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "goal graph")
	asMermaid := fs.Bool("mermaid", false, "print a Mermaid flowchart (renders in GitHub Markdown)")
	color := fs.Bool("color", false, "force colour even when stdout is not a terminal")
	id, code, ok := goalArg(env, "goal graph", "mill goal graph <goal> [--mermaid] [--color]", fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill goal graph: %v\n", err)
		return ExitError
	}
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	v, err := loadGoalView(ctx, s, id)
	if err != nil {
		return fail(err)
	}
	if len(v.Tasks) == 0 {
		fmt.Fprintf(env.Stdout, "no tasks yet (the plan is %s): approve it with `mill plan approve %s`\n", v.Goal.Status, id)
		return ExitOK
	}
	queue, err := s.CommandQueue(ctx)
	if err != nil {
		return fail(err)
	}
	gates := waits.GateStates(queue)
	var g graph.Graph
	for _, t := range v.Tasks {
		g.Nodes = append(g.Nodes, graph.Node{ID: t.LocalID, Label: t.LocalID, Status: t.Status, Phase: waits.GatePhase(t.Phase, gates[t.ID]), PR: t.PR})
		for _, d := range t.DependsOn {
			g.Edges = append(g.Edges, graph.Edge{From: t.LocalID, To: d})
		}
	}
	if *asMermaid {
		if err := graph.Mermaid(env.Stdout, g); err != nil {
			return fail(err)
		}
		return ExitOK
	}
	rows, err := graph.Tree(g)
	if err != nil {
		return fail(err)
	}
	var b strings.Builder
	if err := graph.RenderTree(&b, rows, graph.UseColor(env.Stdout, env.getenv("NO_COLOR"), *color)); err != nil {
		return fail(err)
	}
	b.WriteString(graph.Counts(g) + "\n")
	if _, err := io.WriteString(env.Stdout, b.String()); err != nil {
		return fail(err)
	}
	return ExitOK
}
