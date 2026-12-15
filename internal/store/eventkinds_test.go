package store

import (
	"bytes"
	_ "embed"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/jsondoc"
)

var kindsUpdate = flag.Bool("update", false, "rewrite golden files")

// kindsGolden is the source path of the golden file pinning every event kind's scope, status
// flag and data fields: -update writes it there.
var kindsGolden = filepath.Join("testdata", "event-kinds.golden")

// kindsGoldenBytes is the golden file embedded at build time: the comparison reads it, not the disk.
//
//go:embed testdata/event-kinds.golden
var kindsGoldenBytes []byte

func TestEventKindFields(t *testing.T) {
	var lines []string
	seen := map[string]bool{}
	for _, k := range EventKinds() {
		if seen[k.Kind] {
			t.Errorf("event kind %s is declared twice in eventkinds.go", k.Kind)
		}
		seen[k.Kind] = true
		if k.Scope != "goal" && k.Scope != "task" && k.Scope != "none" {
			t.Errorf("event kind %s has scope %q; want goal, task or none", k.Kind, k.Scope)
		}
		if got, ok := LookupEventKind(k.Kind); !ok || got.Kind != k.Kind {
			t.Errorf("LookupEventKind(%q) = %+v, %t; want the declared kind", k.Kind, got, ok)
		}
		lines = append(lines, fmt.Sprintf("%s kind=%s scope=%s status=%t", EventSchema, k.Kind, k.Scope, k.Status))
		lines = append(lines, jsondoc.Fields(EventSchema+" "+k.Kind, k.Data)...)
	}
	for _, k := range []string{"task-status", "task-recovered", "task-dropped", "task-created", "task-added",
		"goal-status", "goal-created", "goal-deleted"} {
		if d, ok := LookupEventKind(k); !ok || !d.Status {
			t.Errorf("event kind %s must be declared as a status kind", k)
		}
	}
	jsondoc.CompareGolden(t, kindsGolden, kindsGoldenBytes, lines, *kindsUpdate)
}

// kindsNonLiteral resolves the event writes whose kind is not a string literal. The key is
// "<directory under internal>.<kind expression>"; the value is the kind it writes. A new
// non-literal call site must be added here (and its kind declared in eventkinds.go).
var kindsNonLiteral = map[string]string{
	"cistatus.Event":                   "ci-status",
	"keeper.CIFixStartedEvent":         "ci-fix-started",
	"keeper.CIFixNothingEvent":         "ci-fix-nothing",
	"keeper.CIRepublishedEvent":        "ci-republished",
	"keeper.CIStaleBaseEvent":          "ci-stale-base",
	"keeper.GateDeferredToCIEvent":     "gate-deferred-to-ci",
	"pipeline.SignatureEvent":          "attempt-signature",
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
}

// kindsSite is one event write found in the sources.
type kindsSite struct {
	pos  token.Position
	expr ast.Expr
	fn   string // "<dir>.<enclosing func>"
	key  string // "<dir>.<kind expression>"
}

// kindsSites returns the event writes of the parsed files of one package directory dir:
// the kind arguments of AppendEvent, appendEventTx and SetTaskStatusWithEvent calls and of
// raw events INSERTs.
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
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				add := func(e ast.Expr) {
					out = append(out, kindsSite{pos: fset.Position(e.Pos()), expr: e, fn: fn, key: dir + "." + kindsSource(fset, e)})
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
		if _, declared := LookupEventKind(kind); !declared {
			out = append(out, fmt.Sprintf("%s: event kind %q is not declared in internal/store/eventkinds.go", s.pos, kind))
		}
	}
	return out
}

func TestEveryWrittenEventKindIsDeclared(t *testing.T) {
	t.Run("sources", func(t *testing.T) {
		root := ".." // internal/
		fset := token.NewFileSet()
		byDir := map[string][]*ast.File{}
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "testdata" {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, filepath.Dir(path))
			if err != nil {
				return err
			}
			byDir[filepath.ToSlash(rel)] = append(byDir[filepath.ToSlash(rel)], f)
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
}
`
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "demo.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		got := kindsProblems(fset, "demo", []*ast.File{f}, map[string]bool{})
		want := []string{"demo.go:7:", "no-such-kind", "demo.go:8:", "another-undeclared", "demo.go:9:", "raw-undeclared",
			"demo.go:10:", "someEvent"}
		joined := strings.Join(got, "\n")
		for _, w := range want {
			if !strings.Contains(joined, w) {
				t.Errorf("problems do not mention %q:\n%s", w, joined)
			}
		}
		if len(got) != 4 {
			t.Errorf("got %d problems, want 4 (the declared literal passes):\n%s", len(got), joined)
		}
	})
}
