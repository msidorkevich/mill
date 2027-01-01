package plan

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SelectedTestOwnerWarnings warns about every task check whose `go test -run` selects a test
// defined in a file under tc.Root that the task does not own. It is part of WarningsFor.
func (p Plan) SelectedTestOwnerWarnings(tc Toolchain) []string {
	return texts(p.SelectedTestOwnerWarningValues(tc))
}

// SelectedTestOwnerWarningValues is SelectedTestOwnerWarnings as values: in plan and check
// order, one warning per check and test file, and one per reason a check could not be decided.
func (p Plan) SelectedTestOwnerWarningValues(tc Toolchain) []Warning {
	if tc.Root == "" {
		return nil
	}
	var out []Warning
	for _, t := range p.Tasks {
		warn := func(format string, a ...any) {
			out = append(out, Warning{Kind: SelectedTestOwner, Tasks: []string{t.ID},
				Text: fmt.Sprintf(format, a...)})
		}
		for _, check := range t.Checks {
			selected, problems := selectedTests(tc.Root, check)
			for _, file := range slices.Sorted(maps.Keys(selected)) {
				if slices.ContainsFunc(t.Owns, func(o string) bool { return MatchOwns(o, file) }) {
					continue
				}
				warn("task %q: check %q runs %s, defined in %s, which the task does not own: add the file to its owns or narrow the check",
					t.ID, check, strings.Join(slices.Sorted(maps.Keys(selected[file])), ", "), file)
			}
			for _, why := range problems {
				warn("task %q: check %q could not be decided: %s; fix it, or make sure the task owns every test the check runs",
					t.ID, check, why)
			}
		}
	}
	return out
}

// selectedTests returns the tests the `go test` commands of check select, as file (relative to
// root) to test names, and why parts of the check could not be decided.
func selectedTests(root, check string) (map[string]map[string]bool, []string) {
	selected := map[string]map[string]bool{}
	var problems []string
	problem := func(why string) {
		if !slices.Contains(problems, why) {
			problems = append(problems, why)
		}
	}
	commands, err := shellCommands(check)
	if err != nil {
		if strings.Contains(check, "go test") {
			problem(err.Error())
		}
		return selected, problems
	}
	for _, words := range commands {
		pattern, pkgs := goTestSelection(words)
		if pattern == "" || len(pkgs) == 0 {
			continue
		}
		match, err := runMatcher(pattern)
		if err != nil {
			problem(fmt.Sprintf("invalid -run pattern %q: %v", pattern, err))
			continue
		}
		for _, pkg := range pkgs {
			dir, recursive := pkg, false
			if d, ok := strings.CutSuffix(pkg, "/..."); ok {
				dir, recursive = d, true
			}
			dir = path.Clean(dir)
			if dir == ".." || strings.HasPrefix(dir, "../") {
				continue
			}
			readTests(root, dir, recursive, func(file, name string) {
				if !match(name) {
					return
				}
				if selected[file] == nil {
					selected[file] = map[string]bool{}
				}
				selected[file][name] = true
			}, problem)
		}
	}
	return selected, problems
}

// shellCommands splits line into the words of its commands, which `&&`, `||`, `;`, `|` and
// newlines outside quotes separate. Quotes are removed and redirections are dropped.
func shellCommands(line string) ([][]string, error) {
	var (
		commands  [][]string
		words     []string
		word      strings.Builder
		inWord    bool
		quoted    bool // the word has a quoted or escaped part
		quote     byte
		redirects bool // the next word is the target of a redirection
	)
	endWord := func() {
		if !inWord {
			return
		}
		w := word.String()
		op := strings.TrimLeft(w, "0123456789&")
		switch {
		case redirects:
			redirects = false
		case !quoted && (strings.HasPrefix(op, ">") || strings.HasPrefix(op, "<")):
			redirects = strings.TrimLeft(op, "<>&|") == ""
		default:
			words = append(words, w)
		}
		word.Reset()
		inWord, quoted = false, false
	}
	endCommand := func() {
		endWord()
		if len(words) > 0 {
			commands = append(commands, words)
		}
		words, redirects = nil, false
	}
	add := func(c byte) {
		word.WriteByte(c)
		inWord = true
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		var next byte
		if i+1 < len(line) {
			next = line[i+1]
		}
		switch {
		case quote != 0 && c == quote:
			quote = 0
		case quote == '\'':
			add(c)
		case c == '\\' && next == '\n':
			i++
		case c == '\\' && next != 0 && (quote == 0 || strings.IndexByte("\"\\$`", next) >= 0):
			add(next)
			quoted = true
			i++
		case quote != 0:
			add(c)
		case c == '\'' || c == '"':
			quote, inWord, quoted = c, true, true
		case c == ' ' || c == '\t':
			endWord()
		case c == ';' || c == '\n':
			endCommand()
		case c == '|' && !strings.HasSuffix(word.String(), ">"):
			endCommand()
			if next == '|' {
				i++
			}
		case c == '&' && next == '&':
			endCommand()
			i++
		case c == '#' && !inWord:
			for i+1 < len(line) && line[i+1] != '\n' {
				i++
			}
		default:
			add(c)
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("it has an unterminated %c quote", quote)
	}
	endCommand()
	return commands, nil
}

var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// goTestValueFlags are the `go test` flags other than -run whose value may be the next word.
var goTestValueFlags = []string{
	"asmflags", "bench", "benchtime", "blockprofile", "buildmode", "count", "covermode",
	"coverpkg", "coverprofile", "cpu", "cpuprofile", "exec", "fuzz", "fuzztime", "gcflags",
	"ldflags", "list", "memprofile", "mod", "modfile", "mutexprofile", "o", "outputdir",
	"overlay", "p", "parallel", "shuffle", "skip", "tags", "timeout", "trace", "vet",
}

// goTestSelection returns the run pattern and the relative package arguments of a `go test`
// command; nothing for any other command.
func goTestSelection(words []string) (pattern string, pkgs []string) {
	for len(words) > 0 && assignment.MatchString(words[0]) {
		words = words[1:]
	}
	if len(words) < 2 || words[0] != "go" || words[1] != "test" {
		return "", nil
	}
	for i := 2; i < len(words); i++ {
		w := words[i]
		if !strings.HasPrefix(w, "-") {
			if w == "." || strings.HasPrefix(w, "./") {
				pkgs = append(pkgs, w)
			}
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(w[1:], "-"), "=")
		if name == "args" {
			break
		}
		if !hasValue && (name == "run" || slices.Contains(goTestValueFlags, name)) && i+1 < len(words) {
			i++
			value = words[i]
		}
		if name == "run" {
			pattern = value
		}
	}
	return pattern, pkgs
}

// runMatcher returns whether a top-level test name is selected by a -run pattern. As in the
// testing package, `/` and `|` outside brackets and parentheses separate subtest levels and
// alternatives, every part must compile, and the first level of an alternative matches the
// top-level name.
func runMatcher(pattern string) (func(string) bool, error) {
	pattern = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return '_'
		}
		return r
	}, pattern)
	var top []*regexp.Regexp
	var brackets, parens, start int
	first := true // the part being read is the first level of its alternative
	for i := 0; i <= len(pattern); i++ {
		var c byte
		if i < len(pattern) {
			c = pattern[i]
		}
		switch c {
		case '[':
			brackets++
		case ']':
			brackets = max(brackets-1, 0)
		case '(':
			if brackets == 0 {
				parens++
			}
		case ')':
			if brackets == 0 {
				parens--
			}
		case '\\':
			i++
		}
		end := i >= len(pattern)
		if !end && (brackets != 0 || parens != 0 || c != '/' && c != '|') {
			continue
		}
		re, err := regexp.Compile(pattern[start:min(i, len(pattern))])
		if err != nil {
			return nil, err
		}
		if first {
			top = append(top, re)
		}
		first = c == '|'
		start = i + 1
	}
	return func(name string) bool {
		return slices.ContainsFunc(top, func(re *regexp.Regexp) bool { return re.MatchString(name) })
	}, nil
}

// readTests calls found for every top-level test of the package directory dir (relative to
// root), and of the packages below it when recursive. A dir that does not exist has no tests;
// anything else that cannot be read is reported to problem.
func readTests(root, dir string, recursive bool, found func(file, name string), problem func(string)) {
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(dir)))
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		problem(fmt.Sprintf("cannot read directory %s: %v", dir, err))
		return
	}
	for _, e := range entries {
		name := e.Name()
		// The go command ignores files and directories with these prefixes.
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		file := path.Join(dir, name)
		full := filepath.Join(root, filepath.FromSlash(file))
		if e.IsDir() {
			if !recursive || name == "testdata" || name == "vendor" {
				continue
			}
			// A directory with its own go.mod is another module, which `/...` leaves out.
			_, err := os.Stat(filepath.Join(full, "go.mod"))
			switch {
			case errors.Is(err, fs.ErrNotExist):
				readTests(root, file, recursive, found, problem)
			case err != nil:
				problem(fmt.Sprintf("cannot read directory %s: %v", file, err))
			}
			continue
		}
		if !strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), full, nil, parser.SkipObjectResolution)
		if err != nil {
			problem(fmt.Sprintf("cannot read test file %s: %v", file, err))
			continue
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && isTest(fn) {
				found(file, fn.Name.Name)
			}
		}
	}
}

// isTest reports whether fn is a test function: a function, not a method, named TestX where X
// does not start with a lower-case letter. TestMain(*testing.M) is not one.
func isTest(fn *ast.FuncDecl) bool {
	rest, ok := strings.CutPrefix(fn.Name.Name, "Test")
	if !ok || fn.Recv != nil {
		return false
	}
	if r, _ := utf8.DecodeRuneInString(rest); rest != "" && unicode.IsLower(r) {
		return false
	}
	if params := fn.Type.Params.List; fn.Name.Name == "TestMain" && len(params) == 1 {
		if star, ok := params[0].Type.(*ast.StarExpr); ok {
			if sel, ok := star.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "M" {
				return false
			}
		}
	}
	return true
}
