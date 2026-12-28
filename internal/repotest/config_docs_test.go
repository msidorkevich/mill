package repotest

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
)

// keyBudgetEntry says how one accepted key is checked at load: invalid is a TOML document that
// sets the key to a value Parse must reject with an error containing wantErr (the key itself
// when empty), or freeForm marks a key whose values mill does not check.
type keyBudgetEntry struct {
	invalid  string
	wantErr  string
	freeForm bool
}

// keyBudgetFreeForm marks a key whose values mill does not check.
var keyBudgetFreeForm = keyBudgetEntry{freeForm: true}

// keyBudgetTable covers every key of AcceptedKeys.
var keyBudgetTable = map[string]keyBudgetEntry{
	"check_cmd":               keyBudgetFreeForm,
	"base_branch":             {invalid: `base_branch = ""`},
	"remote":                  {invalid: `remote = ""`},
	"max_parallel":            {invalid: `max_parallel = 0`},
	"max_parallel_gates":      {invalid: `max_parallel_gates = 0`},
	"max_in_flight":           {invalid: "max_parallel = 2\nmax_in_flight = 1"},
	"max_attempts":            {invalid: `max_attempts = 0`},
	"gc_retention_days":       {invalid: `gc_retention_days = 0`},
	"owns_policy":             {invalid: `owns_policy = "sometimes"`},
	"clean_on_land":           {invalid: `clean_on_land = "some"`},
	"publish":                 {invalid: `publish = "later"`},
	"publish_stacked":         {invalid: `publish_stacked = "yes"`},
	"forge_workflow_push":     {invalid: `forge_workflow_push = "maybe"`},
	"worktree_root":           keyBudgetFreeForm,
	"restack_gate":            {invalid: `restack_gate = "remote"`},
	"gate_timeout":            {invalid: `gate_timeout = "0s"`},
	"gate_nice":               {invalid: `gate_nice = -1`},
	"gate_max_load":           {invalid: `gate_max_load = -1.0`},
	"implementer_runs_check":  {invalid: `implementer_runs_check = "yes"`},
	"env_allow":               {invalid: `env_allow = ["1BAD"]`},
	"gate_env":                {invalid: `gate_env = ["NOEQUALS"]`},
	"agent_env":               {invalid: `agent_env = ["NOEQUALS"]`},
	"test_reports":            {invalid: `test_reports = ["/abs/report.xml"]`},
	"build_outputs":           {invalid: `build_outputs = ["../out"]`},
	"ignored_paths":           keyBudgetFreeForm,
	"spare_processes":         {invalid: `spare_processes = ["("]`},
	"narrow_check":            keyBudgetFreeForm,
	"verify_hint":             keyBudgetFreeForm,
	"doctor_cmds":             keyBudgetFreeForm,
	"merge_check_cmd":         keyBudgetFreeForm,
	"merge_check_task_checks": {invalid: `merge_check_task_checks = 1`},
	"commit_message":          {invalid: `commit_message = "{{.Nope}}"`},
	"pr_description":          {invalid: `pr_description = "{{.Title"`},
	"on_publish":              keyBudgetFreeForm,
	"on_event":                keyBudgetFreeForm,
	"on_update":               keyBudgetFreeForm,
	"hook_env":                {invalid: `hook_env = ["BAD-NAME"]`},
	"hook_timeout":            {invalid: `hook_timeout = "-1s"`},
	"status":                  keyBudgetFreeForm,
	"status_interval":         {invalid: `status_interval = "0s"`},
	"ci_probe_timeout":        {invalid: `ci_probe_timeout = "0s"`},
	"ci_start_grace":          {invalid: `ci_start_grace = "0s"`},
	"ci_reach_cmd":            keyBudgetFreeForm,
	"ci_fix":                  {invalid: `ci_fix = "yes"`},
	"watch_after_run":         {invalid: `watch_after_run = "yes"`},
	"auto_watch":              {invalid: `auto_watch = "yes"`},
	"restart_at_login":        {invalid: `restart_at_login = "yes"`},
	"auto_approve_flaky_fix":  {invalid: `auto_approve_flaky_fix = "yes"`},
	"needs_branches":          {invalid: `needs_branches = ["["]`},
	"battery_mode":            {invalid: `battery_mode = "yes"`},
	"battery_min_level":       {invalid: `battery_min_level = 101`},

	"broad_checks[].pattern":    {invalid: `broad_checks = [{ pattern = "" }]`, wantErr: "broad_checks[0].pattern"},
	"broad_checks[].except":     {invalid: `broad_checks = [{ pattern = "x", except = "(" }]`, wantErr: "broad_checks[0].except"},
	"covering_checks[].pattern": {invalid: `covering_checks = [{ pattern = "(" }]`, wantErr: "covering_checks[0].pattern"},
	"covering_checks[].except":  {invalid: `covering_checks = [{ pattern = "x", except = "(" }]`, wantErr: "covering_checks[0].except"},
	"rerun.match":               {invalid: `rerun = { match = "^go test (.*)", cmd = "x" }`},
	"rerun.except":              {invalid: `rerun = { match = "(?P<args>.*)", except = "(", cmd = "x" }`},
	"rerun.cmd":                 {invalid: `rerun = { match = "(?P<args>.*)", cmd = " " }`},
	"rerun.test":                {invalid: `rerun = { match = "(?P<args>.*)", cmd = "x", test = "--tests" }`},
	"rerun.module":              {invalid: `rerun = { match = "(?P<args>.*)", cmd = "x", module = ":test" }`},
	"rerun.stress":              {invalid: `rerun = { match = "(?P<args>.*)", cmd = "x", stress = "make stress {args}" }`},

	"skip_patterns[].files":            {invalid: `skip_patterns = [{ files = [], pattern = "x" }]`, wantErr: "skip_patterns[0].files"},
	"skip_patterns[].pattern":          {invalid: `skip_patterns = [{ files = ["*_test.go"], pattern = "" }]`, wantErr: "skip_patterns[0].pattern"},
	"skip_patterns[].comments":         {invalid: `skip_patterns = [{ files = ["*_test.go"], pattern = "x", comments = [""] }]`, wantErr: "skip_patterns[0].comments"},
	"skip_patterns[].declarations":     {invalid: `skip_patterns = [{ files = ["*_test.go"], pattern = "x", declarations = ["^func"] }]`, wantErr: "skip_patterns[0].declarations[0]"},
	"skip_patterns[].not_methods":      keyBudgetFreeForm,
	"skip_patterns[].next_declaration": {invalid: `skip_patterns = [{ files = ["*_test.go"], pattern = "x", next_declaration = "yes" }]`, wantErr: "skip_patterns.next_declaration"},

	"runner.kind":            {invalid: "[runner]\nkind = \"robot\""},
	"runner.fake_script":     {invalid: "[runner]\nkind = \"fake\"\nfake_script = \"\""},
	"runner.claude_bin":      {invalid: "[runner]\nclaude_bin = \"\""},
	"runner.attempt_timeout": {invalid: "[runner]\nattempt_timeout = \"0s\""},
	"runner.roles.<role>":    {invalid: "[runner.roles]\nplanner = \"robot\"", wantErr: "runner.roles.planner"},

	"runner.opencode.bin":            {invalid: "[runner]\nkind = \"opencode\"\n[runner.opencode]\nbin = \"\""},
	"runner.opencode.data_dir":       {invalid: "[runner.opencode]\ndata_dir = \"relative/dir\""},
	"runner.opencode.models.<role>":  {invalid: "[runner.opencode.models]\nplanner = \"no-provider\"", wantErr: "runner.opencode.models.planner"},
	"runner.codex.codex_bin":         {invalid: "[runner]\nkind = \"codex\"\n[runner.codex]\ncodex_bin = \"\""},
	"runner.codex.sandbox":           {invalid: "[runner.codex]\nsandbox = \"none\""},
	"runner.codex.add_dirs":          {invalid: "[runner.codex]\nadd_dirs = [\"relative\"]"},
	"runner.codex.models.<role>":     {invalid: "[runner.codex.models]\nplanner = \"gpt 5\"", wantErr: "runner.codex.models.planner"},
	"host.kind":                      {invalid: "[host]\nkind = \"cloud\""},
	"host.tmux_bin":                  keyBudgetFreeForm,
	"host.keep_failed":               {invalid: "[host]\nkeep_failed = \"-1s\""},
	"host.workspace":                 {invalid: "[host]\nworkspace = \" \""},
	"models.<size>.<complexity>":     {invalid: "[models]\nS = { low = \"\" }", wantErr: "models.S.low"},
	"sizes.<size>.model":             {invalid: "[sizes.S]\nmodel = \"\"", wantErr: "sizes.S.model"},
	"model_tiers":                    {invalid: `model_tiers = []`},
	"roles.planner":                  {invalid: "[roles]\nplanner = \"\""},
	"roles.verifier_min":             {invalid: "[roles]\nverifier_min = \"\""},
	"budget.verifier_share":          {invalid: "[budget]\nverifier_share = 0.0"},
	"budget.attempt.usd":             {invalid: "[budget.attempt]\nusd = -1.0"},
	"budget.attempt.tokens":          {invalid: "[budget.attempt]\ntokens = -1"},
	"budget.size.<size>.attempt.usd": {invalid: "[budget.size.S.attempt]\nusd = -1.0", wantErr: "budget.size.S.attempt.usd"},
	"budget.size.<size>.attempt.tokens": {
		invalid: "[budget.size.S.attempt]\ntokens = -1", wantErr: "budget.size.S.attempt.tokens"},
	"budget.task.usd":               {invalid: "[budget.task]\nusd = -1.0"},
	"budget.task.tokens":            {invalid: "[budget.task]\ntokens = -1"},
	"budget.goal.usd":               {invalid: "[budget.goal]\nusd = -1.0"},
	"budget.goal.tokens":            {invalid: "[budget.goal]\ntokens = -1"},
	"prices.<model>.input":          {invalid: "[prices.opus]\ninput = -1.0", wantErr: "prices.opus.input"},
	"prices.<model>.output":         {invalid: "[prices.opus]\noutput = -1.0", wantErr: "prices.opus.output"},
	"prices.<model>.cache_write_5m": {invalid: "[prices.opus]\ncache_write_5m = -1.0", wantErr: "prices.opus.cache_write_5m"},
	"prices.<model>.cache_write_1h": {invalid: "[prices.opus]\ncache_write_1h = -1.0", wantErr: "prices.opus.cache_write_1h"},
	"prices.<model>.cache_read":     {invalid: "[prices.opus]\ncache_read = -1.0", wantErr: "prices.opus.cache_read"},
}

// keyBudgetDoc is one key row of docs/CONFIG.md.
type keyBudgetDoc struct {
	defaults, accepted string
}

// keyBudgetReadDocs returns the documented keys of the text of docs/CONFIG.md, outside the
// Removed keys section, by key, and the problems with its key rows. No map means the rows
// could not be read.
func keyBudgetReadDocs(text string) (map[string]keyBudgetDoc, []string) {
	docs := map[string]keyBudgetDoc{}
	var problems []string
	removed := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "## ") {
			removed = strings.TrimSpace(line) == "## Removed keys"
			continue
		}
		if removed || !strings.HasPrefix(line, "| `") {
			continue
		}
		cells := strings.Split(line, " | ")
		if len(cells) < 3 {
			return nil, append(problems, fmt.Sprintf("docs/CONFIG.md: key row has fewer than 3 columns: %s", line))
		}
		key := strings.TrimPrefix(cells[0], "| `")
		key = key[:strings.Index(key, "`")]
		if _, dup := docs[key]; dup {
			problems = append(problems, fmt.Sprintf("docs/CONFIG.md documents %s twice", key))
		}
		docs[key] = keyBudgetDoc{defaults: cells[1], accepted: cells[2]}
	}
	if len(docs) == 0 {
		return nil, append(problems, "docs/CONFIG.md: no key rows found")
	}
	return docs, problems
}

// keyBudgetEmptyDefaults are what a docs Default cell says when empty or absent is the default.
// "if any" covers keys whose value is absent unless a built-in table outside the config supplies one,
// such as `prices.<model>.*`.
var keyBudgetEmptyDefaults = []string{"`\"\"`", "`[]`", "`false`", "`0`", "`\"0s\"`", "none", "unset", "if any"}

// keyBudgetHasValue reports whether the dotted key, in AcceptedKeys notation, holds a
// non-empty value anywhere under v.
func keyBudgetHasValue(v reflect.Value, segs []string) bool {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	if len(segs) == 0 {
		switch v.Kind() {
		case reflect.Slice, reflect.Map:
			return v.Len() > 0
		}
		return !v.IsZero()
	}
	seg := segs[0]
	if strings.HasPrefix(seg, "<") {
		for _, k := range v.MapKeys() {
			if keyBudgetHasValue(v.MapIndex(k), segs[1:]) {
				return true
			}
		}
		return false
	}
	name, array := strings.CutSuffix(seg, "[]")
	for i := range v.NumField() {
		tag, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("toml"), ",")
		if tag != name {
			continue
		}
		f := v.Field(i)
		if !array {
			return keyBudgetHasValue(f, segs[1:])
		}
		for j := range f.Len() {
			if keyBudgetHasValue(f.Index(j), segs[1:]) {
				return true
			}
		}
		return false
	}
	return false
}

// keyBudgetProblems checks every accepted config key against the text of docs/CONFIG.md and
// against table.
func keyBudgetProblems(t *testing.T, text string, table map[string]keyBudgetEntry) []string {
	t.Helper()
	keys := config.AcceptedKeys()
	docs, problems := keyBudgetReadDocs(text)
	if docs == nil {
		return problems
	}
	report := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}
	def, err := config.Parse("")
	if err != nil {
		t.Fatalf("parse an empty config: %v", err)
	}
	fromTOML, err := config.Parse(config.DefaultTOML)
	if err != nil {
		t.Fatalf("parse DefaultTOML: %v", err)
	}

	for _, key := range keys {
		doc, documented := docs[key]
		if !documented {
			report("%s: missing from docs/CONFIG.md; add a row for it", key)
		}
		entry, ok := table[key]
		if !ok {
			report("%s: no entry in keyBudgetTable; add an invalid value that Parse rejects naming the key, or mark it free-form", key)
			continue
		}

		segs := strings.Split(key, ".")
		if !keyBudgetHasValue(reflect.ValueOf(def), segs) && !keyBudgetHasValue(reflect.ValueOf(fromTOML), segs) {
			if !documented || !slices.ContainsFunc(keyBudgetEmptyDefaults, func(m string) bool { return strings.Contains(doc.defaults, m) }) {
				report("%s: no default in Default()/DefaultTOML and docs/CONFIG.md does not say empty or absent is the default (Default column: %q)", key, doc.defaults)
			}
		}

		switch {
		case entry.freeForm && entry.invalid != "":
			report("%s: keyBudgetTable entry is both free-form and has an invalid value; keep one", key)
		case entry.freeForm:
			if documented && !strings.Contains(doc.accepted, "free-form") {
				report("%s: marked free-form but docs/CONFIG.md does not say free-form for it (Accepted values: %q)", key, doc.accepted)
			}
		case entry.invalid == "":
			report("%s: keyBudgetTable entry has neither an invalid value nor a free-form marker", key)
		default:
			want := entry.wantErr
			if want == "" {
				want = key
			}
			if _, err := config.Parse(entry.invalid); err == nil {
				report("%s: invalid value loads without an error; add validation in config.go:\n%s", key, entry.invalid)
			} else if !strings.Contains(err.Error(), want) {
				report("%s: invalid value is rejected but the error does not name %q: %v", key, want, err)
			}
		}
	}

	for key := range table {
		if !slices.Contains(keys, key) {
			report("%s: keyBudgetTable has an entry for a key AcceptedKeys() does not list; remove it", key)
		}
	}
	for key := range docs {
		if !slices.Contains(keys, key) {
			report("%s: docs/CONFIG.md documents a key that is not in AcceptedKeys(); remove the row or move it to Removed keys", key)
		}
	}
	return problems
}

// keyBudgetConfigDoc returns the text of docs/CONFIG.md.
func keyBudgetConfigDoc(t *testing.T) string {
	t.Helper()
	return string(repoFile(t, "docs/CONFIG.md"))
}

func TestConfigKeyBudget(t *testing.T) {
	for _, p := range keyBudgetProblems(t, keyBudgetConfigDoc(t), keyBudgetTable) {
		t.Error(p)
	}
}

func TestConfigKeyBudgetReportsAnUndocumentedKey(t *testing.T) {
	var kept []string
	for _, line := range strings.Split(keyBudgetConfigDoc(t), "\n") {
		if !strings.HasPrefix(line, "| `check_cmd`") {
			kept = append(kept, line)
		}
	}
	got := keyBudgetProblems(t, strings.Join(kept, "\n"), keyBudgetTable)
	want := "check_cmd: missing from docs/CONFIG.md; add a row for it"
	if !slices.Contains(got, want) {
		t.Errorf("problems %q lack %q", got, want)
	}
}

func TestConfigKeyBudgetReportsAKeyWithoutATableEntry(t *testing.T) {
	table := maps.Clone(keyBudgetTable)
	delete(table, "check_cmd")
	got := keyBudgetProblems(t, keyBudgetConfigDoc(t), table)
	want := "check_cmd: no entry in keyBudgetTable; "
	if !slices.ContainsFunc(got, func(p string) bool { return strings.HasPrefix(p, want) }) {
		t.Errorf("problems %q lack %q", got, want)
	}
}

func TestAcceptedKeysAreAllLoadable(t *testing.T) {
	// Every listed key, with its placeholders filled in, is accepted by the loader as a key:
	// any failure is about the value, never an unknown key.
	for key, entry := range keyBudgetTable {
		if entry.invalid == "" {
			continue
		}
		if _, err := config.Parse(entry.invalid); err != nil && strings.Contains(err.Error(), "unknown config keys") {
			t.Errorf("%s: the loader does not accept the key: %v", key, err)
		}
	}
}
