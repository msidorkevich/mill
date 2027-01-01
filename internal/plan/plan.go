// Package plan is the plan a goal is broken into: a set of tasks with dependencies, and
// its validation.
package plan

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/globx"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// Plan is a goal broken into tasks.
type Plan struct {
	Goal        string          `json:"goal"`
	Assumptions []string        `json:"assumptions"`
	Tasks       []taskspec.Spec `json:"tasks"`
}

// DefaultMaxTasks is the task limit Validate applies when Options.MaxTasks is 0.
const DefaultMaxTasks = 20

// Options tune validation. MaxTasks 0 means DefaultMaxTasks.
type Options struct {
	MaxTasks int
}

// Parse decodes a plan strictly and applies per-task defaults. It does not validate.
func Parse(data []byte) (Plan, error) {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	var p Plan
	if err := dec.Decode(&p); err != nil {
		return Plan{}, fmt.Errorf("parse plan: %w", err)
	}
	if dec.More() {
		return Plan{}, errors.New("parse plan: trailing data after the plan object")
	}
	if p.Assumptions == nil {
		p.Assumptions = []string{}
	}
	if p.Tasks == nil {
		p.Tasks = []taskspec.Spec{}
	}
	for i := range p.Tasks {
		p.Tasks[i].ApplyDefaults()
	}
	return p, nil
}

// Validate reports every problem at once.
func (p Plan) Validate(o Options) error {
	max := o.MaxTasks
	if max == 0 {
		max = DefaultMaxTasks
	}
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if strings.TrimSpace(p.Goal) == "" {
		add("goal must not be empty")
	}
	if len(p.Tasks) == 0 {
		add("the plan has no tasks: it needs at least one")
	}
	if len(p.Tasks) > max {
		add("the plan has %d tasks, at most %d are allowed: merge or drop tasks", len(p.Tasks), max)
	}

	count := map[string]int{}
	for _, t := range p.Tasks {
		count[t.ID]++
	}
	reported := map[string]bool{}
	for i, t := range p.Tasks {
		name := fmt.Sprintf("task %q", t.ID)
		if t.ID == "" {
			name = fmt.Sprintf("task #%d", i+1)
		}
		if err := t.ValidateFields(); err != nil {
			for _, e := range unwrapJoin(err) {
				errs = append(errs, fmt.Errorf("%s: %w", name, e))
			}
		}
		if count[t.ID] > 1 && !reported[t.ID] {
			reported[t.ID] = true
			add("%s: id is used by %d tasks, ids must be unique", name, count[t.ID])
		}
		seen := map[string]bool{}
		for _, d := range t.DependsOn {
			switch {
			case d == t.ID:
				add("%s: depends_on lists the task itself", name)
			case count[d] == 0:
				add("%s: depends_on %q is not a task in the plan", name, d)
			case seen[d]:
				add("%s: depends_on lists %q twice", name, d)
			}
			seen[d] = true
		}
		if t.Kind == "implement" && len(t.Checks) == 0 {
			add("%s: an implement task needs at least one check", name)
		}
	}
	if cyc := p.findCycle(); cyc != nil {
		add("dependency cycle: %s", strings.Join(cyc, " -> "))
	}
	return errors.Join(errs...)
}

func unwrapJoin(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	return []error{err}
}

// index maps the first task with each id to its position.
func (p Plan) index() map[string]int {
	m := map[string]int{}
	for i, t := range p.Tasks {
		if _, ok := m[t.ID]; !ok {
			m[t.ID] = i
		}
	}
	return m
}

// findCycle returns a cycle such as [a b a], or nil. Unknown dependencies are ignored.
func (p Plan) findCycle() []string {
	idx := p.index()
	state := make([]int, len(p.Tasks)) // 0 new, 1 on stack, 2 done
	var stack []string
	var visit func(i int) []string
	visit = func(i int) []string {
		state[i] = 1
		stack = append(stack, p.Tasks[i].ID)
		for _, d := range p.Tasks[i].DependsOn {
			j, ok := idx[d]
			if !ok {
				continue
			}
			if state[j] == 1 {
				for k, id := range stack {
					if id == d {
						return append(append([]string{}, stack[k:]...), d)
					}
				}
			}
			if state[j] == 0 {
				if c := visit(j); c != nil {
					return c
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[i] = 2
		return nil
	}
	for i := range p.Tasks {
		if state[i] == 0 {
			if c := visit(i); c != nil {
				return c
			}
		}
	}
	return nil
}

// Order returns task ids with every task after its dependencies; ties follow plan order.
func (p Plan) Order() ([]string, error) {
	if cyc := p.findCycle(); cyc != nil {
		return nil, fmt.Errorf("dependency cycle: %s", strings.Join(cyc, " -> "))
	}
	idx := p.index()
	done := make([]bool, len(p.Tasks))
	var order []string
	for len(order) < len(p.Tasks) {
		progressed := false
		for i, t := range p.Tasks {
			if done[i] {
				continue
			}
			ready := true
			for _, d := range t.DependsOn {
				if j, ok := idx[d]; ok && !done[j] {
					ready = false
					break
				}
			}
			if ready {
				done[i] = true
				order = append(order, t.ID)
				progressed = true
				break
			}
		}
		if !progressed {
			return nil, errors.New("plan cannot be ordered: fix its dependencies")
		}
	}
	return order, nil
}

// Depth is the length of the longest dependency chain below the task.
func (p Plan) Depth(id string) int {
	return p.depth(id, map[string]int{}, map[string]bool{})
}

func (p Plan) depth(id string, memo map[string]int, onPath map[string]bool) int {
	if d, ok := memo[id]; ok {
		return d
	}
	i, ok := p.index()[id]
	if !ok || onPath[id] {
		return 0
	}
	onPath[id] = true
	best := 0
	for _, d := range p.Tasks[i].DependsOn {
		if _, ok := p.index()[d]; !ok {
			continue
		}
		if n := p.depth(d, memo, onPath) + 1; n > best {
			best = n
		}
	}
	onPath[id] = false
	memo[id] = best
	return best
}

// DeepestParent is the direct dependency with the greatest Depth, the last listed on a tie.
func (p Plan) DeepestParent(id string) string {
	i, ok := p.index()[id]
	if !ok {
		return ""
	}
	best, bestDepth := "", -1
	for _, d := range p.Tasks[i].DependsOn {
		if n := p.Depth(d); n >= bestDepth {
			best, bestDepth = d, n
		}
	}
	return best
}

// DependsOn reports whether task a depends on task b, directly or transitively.
func (p Plan) DependsOn(a, b string) bool {
	idx := p.index()
	seen := map[string]bool{}
	var walk func(id string) bool
	walk = func(id string) bool {
		i, ok := idx[id]
		if !ok || seen[id] {
			return false
		}
		seen[id] = true
		for _, d := range p.Tasks[i].DependsOn {
			if d == b || walk(d) {
				return true
			}
		}
		return false
	}
	return walk(a)
}

// Warnings lists pairs of tasks with overlapping owns and no dependency path between them,
// followed by the direct dependencies that share only test files.
func (p Plan) Warnings() []string {
	return texts(p.WarningValues())
}

// WarningValues is Warnings as values: the owns overlaps followed by the test-file overlaps.
func (p Plan) WarningValues() []Warning {
	return append(p.OwnsOverlapWarningValues(), p.TestOverlapWarningValues()...)
}

// OwnsOverlapWarningValues warns about every pair of tasks with overlapping owns and no
// dependency path between them.
func (p Plan) OwnsOverlapWarningValues() []Warning {
	var out []Warning
	for i, a := range p.Tasks {
		for _, b := range p.Tasks[i+1:] {
			if p.DependsOn(a.ID, b.ID) || p.DependsOn(b.ID, a.ID) {
				continue
			}
			var pats []string
			for _, o := range overlappingOwns(a.Owns, b.Owns) {
				pats = append(pats, o.String())
			}
			if len(pats) > 0 {
				out = append(out, Warning{Kind: OwnsOverlap, Tasks: []string{a.ID, b.ID},
					Text: fmt.Sprintf("tasks %q and %q own overlapping paths (%s) and neither depends on the other; they will not run at the same time",
						a.ID, b.ID, strings.Join(pats, ", "))})
			}
		}
	}
	return out
}

// TestOverlapWarningValues warns about every task whose owns overlap with a direct dependency
// consists of test files only. Tasks holds the dependent task, then the dependency.
func (p Plan) TestOverlapWarningValues() []Warning {
	idx := p.index()
	var out []Warning
	for _, b := range p.Tasks {
		for _, id := range b.DependsOn {
			i, ok := idx[id]
			if !ok || id == b.ID {
				continue
			}
			var pats []string
			testOnly := true
			for _, o := range overlappingOwns(p.Tasks[i].Owns, b.Owns) {
				pats = append(pats, o.String())
				testOnly = testOnly && strings.HasSuffix(o.x, "_test.go") && strings.HasSuffix(o.y, "_test.go")
			}
			if len(pats) > 0 && testOnly {
				out = append(out, Warning{Kind: TestFileOverlap, Tasks: []string{b.ID, id},
					Text: fmt.Sprintf("%s depends on %s but they share only test files (%s); consider moving the shared test into its own task",
						b.ID, id, strings.Join(pats, ", "))})
			}
		}
	}
	return out
}

// ownsPair is an owns pattern from each of two tasks that overlap.
type ownsPair struct{ x, y string }

func (o ownsPair) String() string {
	if o.x == o.y {
		return fmt.Sprintf("%q", o.x)
	}
	return fmt.Sprintf("%q and %q", o.x, o.y)
}

// overlappingOwns returns every pair of patterns from a and b that GlobsOverlap.
func overlappingOwns(a, b []string) []ownsPair {
	var out []ownsPair
	for _, x := range a {
		for _, y := range b {
			if GlobsOverlap(x, y) {
				out = append(out, ownsPair{x, y})
			}
		}
	}
	return out
}

// Toolchain holds the project's rules for telling broad task checks apart (config
// covering_checks, broad_checks and narrow_check). The zero Toolchain warns about nothing.
type Toolchain struct {
	// Covering match check commands that already run everything.
	Covering []config.CheckRule
	// Broad match task checks that run a whole test suite or package.
	Broad []config.CheckRule
	// NarrowCheck is an example of a narrow check, suggested in warnings; empty means none.
	NarrowCheck string
	// WorkflowPush says whether the forge token may push workflow files: "yes", "no" or
	// "unknown"; empty means unknown.
	WorkflowPush string
	// Root is the repository root whose test files are read to find the tests a check runs;
	// empty means that check is off.
	Root string
}

// WarningsFor is Warnings plus a warning for every task check that matches a broad rule of
// tc while checkCmd matches a covering rule of tc (the gate already runs it), the acceptance
// warnings, the ParallelTestPackageWarnings, the GoldenOwnerWarnings, the
// BrokenTestOwnerWarnings, the TooBigTaskWarnings, the WorkflowOwnerWarnings, the
// SelectedTestOwnerWarnings and the DeepChainWarnings.
func (p Plan) WarningsFor(checkCmd string, tc Toolchain) []string {
	return texts(p.WarningValuesFor(checkCmd, tc))
}

// WarningValuesFor is WarningsFor as values, in the same order.
func (p Plan) WarningValuesFor(checkCmd string, tc Toolchain) []Warning {
	out := append(p.WarningValues(), p.BroadCheckWarningValues(checkCmd, tc)...)
	out = append(out, p.AcceptanceWarningValues()...)
	out = append(out, p.ParallelTestPackageWarningValues()...)
	out = append(out, p.GoldenOwnerWarningValues()...)
	out = append(out, p.BrokenTestOwnerWarningValues()...)
	out = append(out, p.TooBigTaskWarningValues()...)
	out = append(out, p.WorkflowOwnerWarningValues(tc)...)
	out = append(out, p.SelectedTestOwnerWarningValues(tc)...)
	return append(out, p.DeepChainWarningValues()...)
}

// MaxAcceptance is the most acceptance items a task may have before TooBigTaskWarnings
// warns about it.
const MaxAcceptance = 6

// TooBigTaskWarnings warns about every task that is size M with complexity high or has more
// than MaxAcceptance acceptance items, in plan order. It is part of WarningsFor.
func (p Plan) TooBigTaskWarnings() []string {
	return texts(p.TooBigTaskWarningValues())
}

// TooBigTaskWarningValues is TooBigTaskWarnings as values.
func (p Plan) TooBigTaskWarningValues() []Warning {
	var out []Warning
	for _, t := range p.Tasks {
		var reasons []string
		if t.Size == "M" && t.Complexity == "high" {
			reasons = append(reasons, "size M with complexity high")
		}
		if n := len(t.Acceptance); n > MaxAcceptance {
			reasons = append(reasons, fmt.Sprintf("%d acceptance items, more than %d", n, MaxAcceptance))
		}
		if len(reasons) == 0 {
			continue
		}
		out = append(out, Warning{Kind: TooBigTask, Tasks: []string{t.ID},
			Text: fmt.Sprintf("task %q is too big (%s): split it into smaller tasks of one concern each",
				t.ID, strings.Join(reasons, "; "))})
	}
	return out
}

// ParallelTestPackageWarnings warns about every pair of tasks with no dependency path between
// them that both own test files of the same Go package or Gradle module: their tests would be
// changed side by side and can break each other. It is part of WarningsFor.
func (p Plan) ParallelTestPackageWarnings() []string {
	return texts(p.ParallelTestPackageWarningValues())
}

// ParallelTestPackageWarningValues is ParallelTestPackageWarnings as values.
func (p Plan) ParallelTestPackageWarningValues() []Warning {
	var out []Warning
	for i, a := range p.Tasks {
		for _, b := range p.Tasks[i+1:] {
			if a.ID == b.ID || p.DependsOn(a.ID, b.ID) || p.DependsOn(b.ID, a.ID) {
				continue
			}
			bPkgs := testPackages(b.Owns)
			for _, pkg := range testPackages(a.Owns) {
				if slices.Contains(bPkgs, pkg) {
					out = append(out, Warning{Kind: ParallelTestPackage, Tasks: []string{a.ID, b.ID},
						Text: fmt.Sprintf("tasks %q and %q can run in parallel and both own test files of package %s; make one depend on the other",
							a.ID, b.ID, pkg)})
				}
			}
		}
	}
	return out
}

// GoldenOwnerWarnings warns about every task that owns a golden file or testdata path pinning
// the output of a package while depending on a task that changes that package: the golden
// belongs with the task that changes the output. It is part of WarningsFor.
func (p Plan) GoldenOwnerWarnings() []string {
	return texts(p.GoldenOwnerWarningValues())
}

// GoldenOwnerWarningValues is GoldenOwnerWarnings as values. Tasks holds the golden owner,
// then the task it depends on.
func (p Plan) GoldenOwnerWarningValues() []Warning {
	var out []Warning
	for _, a := range p.Tasks {
		for _, glob := range a.Owns {
			pkg, ok := goldenPackage(glob)
			if !ok {
				continue
			}
			for _, b := range p.Tasks {
				if b.ID == a.ID || !p.DependsOn(a.ID, b.ID) || !ownsPackageSource(b.Owns, pkg) || ownsGlob(b.Owns, glob) {
					continue
				}
				out = append(out, Warning{Kind: GoldenOwner, Tasks: []string{a.ID, b.ID},
					Text: fmt.Sprintf("task %q owns %s, which pins the output of package %s, but depends on task %q that changes %s; give %s to %q",
						a.ID, glob, pkg, b.ID, pkg, glob, b.ID)})
			}
		}
	}
	return out
}

// goldenPackage returns the package a golden glob pins: the directory before `/testdata/` for a
// path under testdata, or the directory of a `.golden` file. It reports false for other globs.
func goldenPackage(glob string) (string, bool) {
	lit := glob
	if i := strings.IndexAny(glob, "*?[{"); i >= 0 {
		lit = glob[:i]
	}
	if i := strings.Index(lit, "/testdata/"); i > 0 {
		return lit[:i], true
	}
	if strings.HasSuffix(glob, ".golden") {
		if dir := path.Dir(glob); dir != "." && !globx.HasWildcard(dir) {
			return dir, true
		}
	}
	return "", false
}

// ownsGlob reports whether owns has a glob overlapping glob.
func ownsGlob(owns []string, glob string) bool {
	return slices.ContainsFunc(owns, func(o string) bool { return GlobsOverlap(o, glob) })
}

// ownsPackageSource reports whether owns has a glob that changes a non-test file of pkg: a
// glob directly in pkg that is not a test file, or a recursive glob covering pkg.
func ownsPackageSource(owns []string, pkg string) bool {
	for _, o := range owns {
		if strings.Contains(o, "/testdata/") || strings.HasSuffix(o, "_test.go") {
			continue
		}
		if i := strings.Index(o, "**"); i >= 0 {
			base := strings.TrimSuffix(o[:i], "/")
			if base == "" || pkg == base || strings.HasPrefix(pkg, base+"/") {
				return true
			}
			continue
		}
		if path.Dir(o) == pkg {
			return true
		}
	}
	return false
}

// testPackages returns the distinct packages of the test globs in owns, in owns order.
func testPackages(owns []string) []string {
	var out []string
	for _, o := range owns {
		if pkg, ok := testPackage(o); ok && !slices.Contains(out, pkg) {
			out = append(out, pkg)
		}
	}
	return out
}

// testPackage returns the package of a test glob: the directory of a glob ending in
// `_test.go`, or the path before `/src/test/` of a Gradle test glob. It reports false for
// other globs and when that part has a wildcard.
func testPackage(glob string) (string, bool) {
	var pkg string
	switch {
	case strings.Contains(glob, "/src/test/"):
		pkg = glob[:strings.Index(glob, "/src/test/")]
	case strings.HasSuffix(glob, "_test.go"):
		pkg = path.Dir(glob)
	default:
		return "", false
	}
	if pkg == "" || globx.HasWildcard(pkg) {
		return "", false
	}
	return pkg, true
}

// AcceptanceWarningValues warns about every acceptance criterion that asks to change a path
// owned by another task and not by the criterion's own task: its verifier would judge work it
// cannot do. Merely mentioning the path (a fixture, a file to read) is not warned about. Tasks
// holds the criterion's task, then the tasks that own the path.
func (p Plan) AcceptanceWarningValues() []Warning {
	var out []Warning
	for _, t := range p.Tasks {
		for _, a := range t.Acceptance {
			for _, path := range criterionPaths(a) {
				if ownsOverlap(t.Owns, path) || !asksChange(a, path) {
					continue
				}
				var others []string
				for _, o := range p.Tasks {
					if o.ID != t.ID && ownsOverlap(o.Owns, path) {
						others = append(others, o.ID)
					}
				}
				if len(others) > 0 {
					out = append(out, Warning{Kind: Acceptance, Tasks: append([]string{t.ID}, others...),
						Text: fmt.Sprintf("task %s: acceptance %q names %s, owned by %s and not by %s",
							t.ID, a, path, strings.Join(others, ", "), t.ID)})
				}
			}
		}
	}
	return out
}

// ownsOverlap reports whether some owns pattern matches or overlaps p.
func ownsOverlap(owns []string, p string) bool {
	for _, o := range owns {
		if MatchOwns(o, p) || GlobsOverlap(o, p) {
			return true
		}
	}
	return false
}

// criterionPaths returns the distinct words of a criterion that look like paths: they contain
// a `/` or end in a file extension.
func criterionPaths(criterion string) []string {
	var out []string
	seen := map[string]bool{}
	for _, w := range strings.Fields(criterion) {
		w = pathWord(w)
		if w == "" || seen[w] || strings.Contains(w, "://") {
			continue
		}
		if strings.Contains(w, "/") || hasFileExt(w) {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}

// pathWord strips the quoting and punctuation around a word of a criterion.
func pathWord(w string) string {
	const punct = "`'\"()[]{}<>,;:!?"
	w = strings.TrimRight(strings.TrimLeft(w, punct), punct+".")
	return strings.TrimPrefix(w, "./")
}

// changeLookBack is how many words before a path may hold the verb that asks to change it.
const changeLookBack = 4

// changeVerbs are looked for before a path. In a two-word entry the second word may come
// later than directly after the first: "add a section to README.md".
var changeVerbs = [][]string{
	{"update"}, {"change"}, {"modify"}, {"edit"}, {"add", "to"}, {"append", "to"},
	{"remove", "from"}, {"delete"}, {"rename"}, {"write"}, {"create"}, {"document", "in"},
}

// changePredicates are looked for directly after a path, as consecutive words.
var changePredicates = [][]string{
	{"is", "updated"}, {"is", "changed"}, {"is", "edited"}, {"mentions"}, {"documents"},
	{"lists"}, {"describes"}, {"gains"}, {"contains", "a", "new"},
}

// asksChange reports whether some mention of p in the criterion is worded as a change to it:
// a change verb shortly before it, or a change predicate directly after it.
func asksChange(criterion, p string) bool {
	raw := strings.Fields(criterion)
	words := make([]string, len(raw))
	for i, w := range raw {
		words[i] = strings.ToLower(pathWord(w))
	}
	for i, w := range raw {
		if pathWord(w) != p {
			continue
		}
		before := words[max(0, i-changeLookBack):i]
		for _, v := range changeVerbs {
			if containsInOrder(before, v) {
				return true
			}
		}
		// Punctuation after the path ends the clause, so what follows is not about it.
		if strings.ContainsAny(w[len(w)-1:], ".,;:!?)") {
			continue
		}
		for _, pred := range changePredicates {
			if end := i + 1 + len(pred); end <= len(words) && slices.Equal(words[i+1:end], pred) {
				return true
			}
		}
	}
	return false
}

// containsInOrder reports whether every word of want occurs in words, in that order.
func containsInOrder(words, want []string) bool {
	for _, w := range words {
		if len(want) > 0 && w == want[0] {
			want = want[1:]
		}
	}
	return len(want) == 0
}

// hasFileExt reports whether w ends in `.ext` with a non-empty name before it and an
// extension of letters and digits that is not all digits.
func hasFileExt(w string) bool {
	ext := path.Ext(w)
	if len(ext) < 2 || len(ext) == len(w) {
		return false
	}
	letter := false
	for _, r := range ext[1:] {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
			letter = true
		case r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return letter
}

// BroadCheckWarnings returns a warning for every task check that matches a broad rule of tc
// while checkCmd matches a covering rule of tc. It is the broad-check part of WarningsFor.
func (p Plan) BroadCheckWarnings(checkCmd string, tc Toolchain) []string {
	return texts(p.BroadCheckWarningValues(checkCmd, tc))
}

// BroadCheckWarningValues is BroadCheckWarnings as values.
func (p Plan) BroadCheckWarningValues(checkCmd string, tc Toolchain) []Warning {
	if !matchesAny(tc.Covering, checkCmd) {
		return nil
	}
	var out []Warning
	for _, t := range p.Tasks {
		for _, c := range t.Checks {
			if !matchesAny(tc.Broad, c) {
				continue
			}
			w := fmt.Sprintf("task %q check %q is a broad test run (matches broad_checks), but the gate already runs check_cmd (%s) over everything; narrow it",
				t.ID, c, strings.TrimSpace(checkCmd))
			if n := strings.TrimSpace(tc.NarrowCheck); n != "" {
				w += fmt.Sprintf(", e.g. `%s`", n)
			}
			out = append(out, Warning{Kind: BroadCheck, Tasks: []string{t.ID}, Text: w})
		}
	}
	return out
}

// matchesAny reports whether some rule in rules matches cmd.
func matchesAny(rules []config.CheckRule, cmd string) bool {
	for _, r := range rules {
		if r.Matches(cmd) {
			return true
		}
	}
	return false
}

// MatchOwns reports whether path is matched by an owns pattern: slash-separated, `*` and `?`
// match within one segment, `**` matches any number of segments including zero.
func MatchOwns(pattern, p string) bool {
	return globx.Match(pattern, p)
}

// OutsideOwns returns the files matched by no owns pattern, in input order. Empty owns
// means no restriction.
func OutsideOwns(owns, files []string) []string {
	if len(owns) == 0 {
		return nil
	}
	var out []string
	for _, f := range files {
		matched := false
		for _, o := range owns {
			if MatchOwns(o, f) {
				matched = true
				break
			}
		}
		if !matched {
			out = append(out, f)
		}
	}
	return out
}

// GlobsOverlap reports whether some path could match both patterns. It may over-report
// when both patterns have a wildcard in the same segment, but never under-reports.
func GlobsOverlap(x, y string) bool {
	return globx.Overlap(x, y)
}
