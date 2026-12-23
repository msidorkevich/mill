package repotest

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	pathpkg "path"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// kindsNonLiteral resolves the event writes whose kind is not a string literal. The key is
// "<directory under internal>.<kind expression>"; the value is the kind it writes. A new
// non-literal call site must be added here (and its kind declared in eventkinds.go).
var kindsNonLiteral = map[string]string{
	"cistatus.Event":                   "ci-status",
	"keeper.CIFixStartedEvent":         "ci-fix-started",
	"keeper.CIRepublishedEvent":        "ci-republished",
	"keeper.CIRerunEvent":              "ci-rerun",
	"keeper.CIStaleBaseEvent":          "ci-stale-base",
	"keeper.GateDeferredToCIEvent":     "gate-deferred-to-ci",
	"keeper.MarkedReadyEvent":          "marked-ready",
	"pipeline.SignatureEvent":          "attempt-signature",
	"pipeline.FollowedEvent":           "task-followed",
	"pipeline.LoopEvent":               "task-loop",
	"pipeline.MergeCheckFailedEvent":   "merge-check-failed",
	"pipeline.SkippedTestsEvent":       "skipped-tests",
	"pipeline.RestackedDependentEvent": "task-restacked",
	"pipeline.StackedEvent":            "task-stacked",
	"scheduler.EventTaskRequeued":      "task-requeued",
}

// kindsWriters are the generic writers: their kind is their caller's, checked at the call.
var kindsWriters = map[string]bool{
	"store.AppendEvent":   true,
	"store.appendEventTx": true,
	// setTaskStatusAndEvents passes its kind on; SetTaskStatusWithEvent calls are checked below.
	"store.setTaskStatusAndEvents": true,
	// requestChanges passes its kind on; RequestChangesWithEvent calls are checked below.
	"store.requestChanges": true,
	// Send passes Options.EventKind on; the places that set an EventKind field are checked below.
	"sendback.Send": true,
}

// kindsSite is one event write found in the sources.
type kindsSite struct {
	pos  token.Position
	expr ast.Expr
	fn   string // "<dir>.<enclosing func>"
	key  string // "<dir>.<kind expression>"
}

// kindsSites returns the event writes of the parsed files of one package directory dir:
// the kind arguments of AppendEvent, appendEventTx, SetTaskStatusWithEvent and
// RequestChangesWithEvent calls and of raw events INSERTs, and the values given to an EventKind
// field (sendback.Options), in a literal or by assignment.
func kindsSites(fset *token.FileSet, dir string, files []*ast.File) []kindsSite {
	var out []kindsSite
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fn := dir + "." + fd.Name.Name
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				add := func(e ast.Expr) {
					out = append(out, kindsSite{pos: fset.Position(e.Pos()), expr: e, fn: fn, key: dir + "." + kindsSource(fset, e)})
				}
				switch n := n.(type) {
				case *ast.KeyValueExpr:
					if k, ok := n.Key.(*ast.Ident); ok && k.Name == "EventKind" {
						add(n.Value)
					}
				case *ast.AssignStmt:
					for i, l := range n.Lhs {
						if sel, ok := l.(*ast.SelectorExpr); ok && sel.Sel.Name == "EventKind" {
							// A multi-value call on the right is reported as an unresolvable kind.
							add(n.Rhs[min(i, len(n.Rhs)-1)])
						}
					}
				}
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				name := ""
				switch f := c.Fun.(type) {
				case *ast.SelectorExpr:
					name = f.Sel.Name
				case *ast.Ident:
					name = f.Name
				}
				switch {
				case name == "AppendEvent" && len(c.Args) == 5:
					add(c.Args[1])
				case name == "appendEventTx" && len(c.Args) == 6:
					add(c.Args[2])
				case name == "SetTaskStatusWithEvent" && len(c.Args) == 7:
					add(c.Args[5])
				case name == "RequestChangesWithEvent" && len(c.Args) == 7:
					add(c.Args[5])
				}
				for i, a := range c.Args {
					if s, ok := kindsString(a); ok && strings.Contains(s, "INSERT INTO events") {
						// The columns are (at, kind, ...): the kind is the second value.
						if i+2 < len(c.Args) {
							add(c.Args[i+2])
						} else {
							add(a) // reported as an unresolvable kind
						}
					}
				}
				return true
			})
		}
	}
	return out
}

// kindsString returns the value of a string literal.
func kindsString(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

func kindsSource(fset *token.FileSet, e ast.Expr) string {
	var b bytes.Buffer
	if err := printer.Fprint(&b, fset, e); err != nil {
		return fmt.Sprintf("<%v>", err)
	}
	return b.String()
}

// kindsConsts returns the package-level string constants of files.
func kindsConsts(files []*ast.File) map[string]string {
	out := map[string]string{}
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, sp := range gd.Specs {
				vs := sp.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if i < len(vs.Values) {
						if s, ok := kindsString(vs.Values[i]); ok {
							out[n.Name] = s
						}
					}
				}
			}
		}
	}
	return out
}

// kindsProblems checks the event writes of one package directory and returns a message per
// write whose kind is not declared or cannot be resolved. used collects the kindsNonLiteral
// keys that resolved a write.
func kindsProblems(fset *token.FileSet, dir string, files []*ast.File, used map[string]bool) []string {
	consts := kindsConsts(files)
	var out []string
	for _, s := range kindsSites(fset, dir, files) {
		kind, ok := kindsString(s.expr)
		if !ok {
			if id, isIdent := s.expr.(*ast.Ident); isIdent && kindsWriters[s.fn] && id.Name == "kind" {
				continue
			}
			kind, ok = kindsNonLiteral[s.key]
			if !ok {
				out = append(out, fmt.Sprintf("%s: event kind %s is not a string literal and is not resolved by kindsNonLiteral; add %q with its kind",
					s.pos, kindsSource(fset, s.expr), s.key))
				continue
			}
			used[s.key] = true
			if id, isIdent := s.expr.(*ast.Ident); isIdent {
				if v, found := consts[id.Name]; found && v != kind {
					out = append(out, fmt.Sprintf("%s: %s is %q but kindsNonLiteral says %q", s.pos, id.Name, v, kind))
					continue
				}
			}
		}
		if _, declared := store.LookupEventKind(kind); !declared {
			out = append(out, fmt.Sprintf("%s: event kind %q is not declared in internal/store/eventkinds.go", s.pos, kind))
		}
	}
	return out
}

func TestEveryWrittenEventKindIsDeclared(t *testing.T) {
	t.Run("sources", func(t *testing.T) {
		root, err := fs.Sub(repoFS, "internal")
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		byDir := map[string][]*ast.File{}
		err = fs.WalkDir(root, ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "testdata" {
				return fs.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := fs.ReadFile(root, path)
			if err != nil {
				return err
			}
			f, err := parser.ParseFile(fset, "internal/"+path, src, 0)
			if err != nil {
				return err
			}
			byDir[pathpkg.Dir(path)] = append(byDir[pathpkg.Dir(path)], f)
			return nil
		})
		if err != nil {
			t.Fatalf("parse the sources under internal/: %v", err)
		}
		dirs := make([]string, 0, len(byDir))
		for d := range byDir {
			dirs = append(dirs, d)
		}
		sort.Strings(dirs)
		used := map[string]bool{}
		sites := 0
		for _, d := range dirs {
			sites += len(kindsSites(fset, d, byDir[d]))
			for _, p := range kindsProblems(fset, d, byDir[d], used) {
				t.Error(p)
			}
		}
		if sites == 0 {
			t.Fatal("found no event writes under internal/: the search is broken")
		}
		for k := range kindsNonLiteral {
			if !used[k] {
				t.Errorf("kindsNonLiteral entry %q matches no event write; remove it", k)
			}
		}
	})

	t.Run("an undeclared kind fails", func(t *testing.T) {
		src := `package demo

const someEvent = "task-status"

func f(s, tx any) {
	s.AppendEvent(ctx, "task-status", "", "", nil)
	s.AppendEvent(ctx, "no-such-kind", "", "", nil)
	s.appendEventTx(ctx, tx, "another-undeclared", "", "", nil)
	tx.ExecContext(ctx, ` + "`INSERT INTO events (at, kind) VALUES (?, ?)`" + `, now, "raw-undeclared")
	s.AppendEvent(ctx, someEvent, "", "", nil)
	s.RequestChangesWithEvent(ctx, "", 1, nil, "", "send-back-undeclared", nil)
	o := sendback.Options{EventKind: "option-undeclared"}
	o.EventKind, o.EventData = "assigned-undeclared", nil
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "demo.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		got := kindsProblems(fset, "demo", []*ast.File{f}, map[string]bool{})
		want := []string{"demo.go:7:", "no-such-kind", "demo.go:8:", "another-undeclared", "demo.go:9:", "raw-undeclared",
			"demo.go:10:", "someEvent", "demo.go:11:", "send-back-undeclared",
			"demo.go:12:", "option-undeclared", "demo.go:13:", "assigned-undeclared"}
		joined := strings.Join(got, "\n")
		for _, w := range want {
			if !strings.Contains(joined, w) {
				t.Errorf("problems do not mention %q:\n%s", w, joined)
			}
		}
		if len(got) != 7 {
			t.Errorf("got %d problems, want 7 (the declared literal passes):\n%s", len(got), joined)
		}
	})
}
