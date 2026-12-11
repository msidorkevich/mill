package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The tool sets each role runs with (internal/pipeline and internal/planner).
var (
	rolePermEditTools     = []string{"Bash", "Read", "Edit", "Write", "Glob", "Grep"}
	rolePermReadOnlyTools = []string{"Read", "Glob", "Grep"}
	rolePermRoleTools     = map[Role][]string{
		RoleImplementer: rolePermEditTools,
		RoleResolver:    rolePermEditTools,
		RoleVerifier:    rolePermReadOnlyTools,
		RolePlanner:     rolePermReadOnlyTools,
	}
)

// legacyRoleSettings is RoleSettings as it was before the shared role definition, with the
// deny list as it is now, kept to prove the claude settings did not change otherwise.
func legacyRoleSettings(tools []string, protected []string) ([]byte, error) {
	deny := []string{
		"Bash(git push:*)", "Bash(git commit:*)", "Bash(git reset:*)", "Bash(git checkout:*)",
		"Bash(git switch:*)", "Bash(git rebase:*)", "Bash(git merge:*)", "Bash(git branch:*)",
		"Bash(git worktree:*)", "Bash(git tag:*)", "Bash(git remote:*)", "Bash(git config:*)",
		"Bash(git stash:*)", "Bash(git cherry-pick:*)", "Bash(git revert:*)", "Bash(git am:*)",
		"Bash(git pull:*)", "Bash(git clean:*)",
		"Bash(sudo:*)", "Bash(pkill:*)", "Bash(killall:*)", "Bash(pgrep:*)", "Bash(sqlite3:*)",
		"Bash(mill:*)",
	}
	for _, p := range protected {
		rule := "//" + strings.TrimPrefix(filepath.Clean(p), "/") + "/**"
		deny = append(deny, "Read("+rule+")", "Edit("+rule+")", "Write("+rule+")")
	}
	allow := tools
	if allow == nil {
		allow = []string{}
	}
	return json.MarshalIndent(map[string]any{
		"permissions": map[string]any{"allow": allow, "deny": deny},
	}, "", "  ")
}

func TestRoleSettingsUnchangedForEveryRole(t *testing.T) {
	t.Parallel()
	protectedSets := [][]string{nil, {"/repo/.mill"}, {"/repo/.mill/", "/other/secret"}}
	toolSets := map[string][]string{"nil": nil, "empty": {}}
	for role, tools := range rolePermRoleTools {
		toolSets[string(role)] = tools
	}
	for name, tools := range toolSets {
		for _, protected := range protectedSets {
			got, err := RoleSettings(tools, protected)
			if err != nil {
				t.Fatal(err)
			}
			want, err := legacyRoleSettings(tools, protected)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Errorf("%s %v:\ngot  %s\nwant %s", name, protected, got, want)
			}
		}
	}
}

const rolePermGoldenBash = `
      "*": "allow",
      "git push": "deny",
      "git push *": "deny",
      "git commit": "deny",
      "git commit *": "deny",
      "git reset": "deny",
      "git reset *": "deny",
      "git checkout": "deny",
      "git checkout *": "deny",
      "git switch": "deny",
      "git switch *": "deny",
      "git rebase": "deny",
      "git rebase *": "deny",
      "git merge": "deny",
      "git merge *": "deny",
      "git branch": "deny",
      "git branch *": "deny",
      "git worktree": "deny",
      "git worktree *": "deny",
      "git tag": "deny",
      "git tag *": "deny",
      "git remote": "deny",
      "git remote *": "deny",
      "git config": "deny",
      "git config *": "deny",
      "git stash": "deny",
      "git stash *": "deny",
      "git cherry-pick": "deny",
      "git cherry-pick *": "deny",
      "git revert": "deny",
      "git revert *": "deny",
      "git am": "deny",
      "git am *": "deny",
      "git pull": "deny",
      "git pull *": "deny",
      "git clean": "deny",
      "git clean *": "deny",
      "sudo": "deny",
      "sudo *": "deny",
      "pkill": "deny",
      "pkill *": "deny",
      "killall": "deny",
      "killall *": "deny",
      "pgrep": "deny",
      "pgrep *": "deny",
      "sqlite3": "deny",
      "sqlite3 *": "deny",
      "mill": "deny",
      "mill *": "deny",
      "*.mill/*": "deny",
      "*.mill": "deny",
      "*/repo/.mill*": "deny"
    },
    "external_directory": {
      "*": "deny",
      "/wt/.tmp/t1/a1": "allow",
      "/wt/.tmp/t1/a1/**": "allow"
    },
    "doom_loop": "deny",`

// rolePermTmpDir is the attempt TMPDIR the tests pass to the opencode config.
const rolePermTmpDir = "/wt/.tmp/t1/a1/"

// rolePermGoldenReadOnlyBash is rolePermGoldenBash for a role without Bash: bash is denied
// outright, followed by the same external_directory and doom_loop rules.
var rolePermGoldenReadOnlyBash = `"deny",` + rolePermGoldenBash[strings.Index(rolePermGoldenBash, "\n    \"external_directory\""):]

func rolePermGolden(edit string, mayBash bool) string {
	bash := "{" + rolePermGoldenBash
	if !mayBash {
		bash = rolePermGoldenReadOnlyBash
	}
	return `{
  "permission": {
    "edit": "` + edit + `",
    "read": {
      "*": "allow",
      "*.env": "deny",
      "*.env.*": "deny",
      "*.env.example": "allow",
      "*.mill/*": "deny",
      "*.mill": "deny",
      "/repo/.mill/*": "deny"
    },
    "bash": ` + bash + `
    "webfetch": "deny"
  }
}`
}

func TestOpencodeConfigGoldenForEveryRole(t *testing.T) {
	t.Parallel()
	want := map[Role]string{
		RoleImplementer: rolePermGolden("allow", true),
		RoleResolver:    rolePermGolden("allow", true),
		RoleVerifier:    rolePermGolden("deny", false),
		RolePlanner:     rolePermGolden("deny", false),
	}
	for role, tools := range rolePermRoleTools {
		got, err := OpencodeConfig(tools, []string{"/repo/.mill/"}, rolePermTmpDir)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want[role] {
			t.Errorf("%s:\ngot  %s\nwant %s", role, got, want[role])
		}
	}
}

type opencodeConfigDoc struct {
	Permission struct {
		Edit     string            `json:"edit"`
		Read     map[string]string `json:"read"`
		Bash     json.RawMessage   `json:"bash"`
		External map[string]string `json:"external_directory"`
		DoomLoop string            `json:"doom_loop"`
		Webfetch string            `json:"webfetch"`
	} `json:"permission"`
}

func TestOpencodeConfigDeniesEveryClaudeCommandRule(t *testing.T) {
	t.Parallel()
	for role, tools := range rolePermRoleTools {
		cb, err := RoleSettings(tools, []string{"/repo/.mill"})
		if err != nil {
			t.Fatal(err)
		}
		var cs struct {
			Permissions struct {
				Deny []string `json:"deny"`
			} `json:"permissions"`
		}
		if err := json.Unmarshal(cb, &cs); err != nil {
			t.Fatal(err)
		}
		ob, err := OpencodeConfig(tools, []string{"/repo/.mill"}, rolePermTmpDir)
		if err != nil {
			t.Fatal(err)
		}
		var oc opencodeConfigDoc
		if err := json.Unmarshal(ob, &oc); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(tools, "Bash") {
			if string(oc.Permission.Bash) != `"deny"` {
				t.Errorf("%s: bash = %s, want \"deny\" for a role without Bash", role, oc.Permission.Bash)
			}
			continue
		}
		var bash map[string]string
		if err := json.Unmarshal(oc.Permission.Bash, &bash); err != nil {
			t.Fatalf("%s: bash is not a pattern map: %v", role, err)
		}
		commands := 0
		for _, d := range cs.Permissions.Deny {
			cmd, ok := strings.CutPrefix(d, "Bash(")
			if !ok {
				continue
			}
			cmd = strings.TrimSuffix(cmd, ":*)")
			commands++
			for _, pattern := range []string{cmd, cmd + " *"} {
				if bash[pattern] != "deny" {
					t.Errorf("%s: bash[%q] = %q, want deny", role, pattern, bash[pattern])
				}
			}
		}
		if commands == 0 {
			t.Fatalf("%s: no command deny rules in %s; the check cannot decide", role, cb)
		}
		if bash["*"] != "allow" {
			t.Errorf("%s: bash[*] = %q, want allow", role, bash["*"])
		}
		if bash["*/repo/.mill*"] != "deny" {
			t.Errorf("%s: protected path not denied in bash: %v", role, bash)
		}
		if oc.Permission.Webfetch != "deny" {
			t.Errorf("%s: webfetch = %q, want deny", role, oc.Permission.Webfetch)
		}
	}
}

func TestOpencodeConfigDeniesReadsOfMillAndProtectedPathsForEveryRole(t *testing.T) {
	t.Parallel()
	protected := []string{"/repo/.mill", "/home/u/.mill/", "/home/u/.claude"}
	for role, tools := range rolePermRoleTools {
		b, err := OpencodeConfig(tools, protected, rolePermTmpDir)
		if err != nil {
			t.Fatal(err)
		}
		var oc opencodeConfigDoc
		if err := json.Unmarshal(b, &oc); err != nil {
			t.Fatalf("%s: config is not valid JSON: %v\n%s", role, err, b)
		}
		if oc.Permission.Read["*"] != "allow" {
			t.Errorf("%s: read[*] = %q, want allow", role, oc.Permission.Read["*"])
		}
		want := []string{"*.mill/*", "*.mill", "/repo/.mill/*", "/home/u/.mill/*", "/home/u/.claude/*"}
		for _, pattern := range want {
			if oc.Permission.Read[pattern] != "deny" {
				t.Errorf("%s: read[%q] = %q, want deny", role, pattern, oc.Permission.Read[pattern])
			}
		}
		// "*" plus the three .env rules.
		if len(oc.Permission.Read) != len(want)+4 {
			t.Errorf("%s: read has %d rules, want %d: %v", role, len(oc.Permission.Read), len(want)+4, oc.Permission.Read)
		}
		// The read key sits between edit and bash, and "*" precedes the denies so they win.
		s := string(b)
		edit, read, bash := strings.Index(s, `"edit"`), strings.Index(s, `"read"`), strings.Index(s, `"bash"`)
		if edit < 0 || read < edit || bash < read {
			t.Errorf("%s: keys out of order (edit %d, read %d, bash %d):\n%s", role, edit, read, bash, s)
		}
		if star, deny := strings.Index(s[read:], `"*": "allow"`), strings.Index(s[read:], `"*.mill/*": "deny"`); star < 0 || deny < star {
			t.Errorf("%s: read[*] does not precede the denies:\n%s", role, s)
		}
	}
}

// opencodeRuleOrder returns the patterns of a permission's pattern map in file order.
func opencodeRuleOrder(t *testing.T, b []byte, key string) []string {
	t.Helper()
	var doc struct {
		Permission map[string]json.RawMessage `json:"permission"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(doc.Permission[key]))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("permission %s is not an object: %s", key, doc.Permission[key])
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, tok.(string))
		var v string
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

func TestOpencodeConfigOverridesBuiltinAskRulesForEveryRole(t *testing.T) {
	t.Parallel()
	for role, tools := range rolePermRoleTools {
		b, err := OpencodeConfig(tools, []string{"/repo/.mill"}, rolePermTmpDir)
		if err != nil {
			t.Fatal(err)
		}
		var oc opencodeConfigDoc
		if err := json.Unmarshal(b, &oc); err != nil {
			t.Fatalf("%s: config is not valid JSON: %v\n%s", role, err, b)
		}
		for pattern, want := range map[string]string{"*.env": "deny", "*.env.*": "deny", "*.env.example": "allow"} {
			if got := oc.Permission.Read[pattern]; got != want {
				t.Errorf("%s: read[%q] = %q, want %s", role, pattern, got, want)
			}
		}
		// opencode applies the last matching rule, so the allow must follow both denies, and
		// the protected-path denies must follow the allow.
		order := opencodeRuleOrder(t, b, "read")
		idx := func(p string) int { return slices.Index(order, p) }
		if !(idx("*.env") < idx("*.env.example") && idx("*.env.*") < idx("*.env.example") && idx("*.env.example") < idx("/repo/.mill/*")) {
			t.Errorf("%s: read rules out of order: %v", role, order)
		}
		tmp := filepath.Clean(rolePermTmpDir)
		wantExt := map[string]string{"*": "deny", tmp: "allow", tmp + "/**": "allow"}
		if !maps.Equal(oc.Permission.External, wantExt) {
			t.Errorf("%s: external_directory = %v, want %v", role, oc.Permission.External, wantExt)
		}
		if ext := opencodeRuleOrder(t, b, "external_directory"); len(ext) == 0 || ext[0] != "*" {
			t.Errorf("%s: external_directory does not start with the \"*\" deny: %v", role, ext)
		}
		if oc.Permission.DoomLoop != "deny" {
			t.Errorf("%s: doom_loop = %q, want deny", role, oc.Permission.DoomLoop)
		}
	}
}

// TestOpencodeConfigHasNoAskRuleForAnyRole walks every value of the generated config and
// fails on any "ask" action.
func TestOpencodeConfigHasNoAskRuleForAnyRole(t *testing.T) {
	t.Parallel()
	for role, tools := range rolePermRoleTools {
		b, err := OpencodeConfig(tools, []string{"/repo/.mill", "/home/u/.claude"}, rolePermTmpDir)
		if err != nil {
			t.Fatal(err)
		}
		var doc any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("%s: config is not valid JSON: %v\n%s", role, err, b)
		}
		actions := 0
		var walk func(path string, v any)
		walk = func(path string, v any) {
			switch v := v.(type) {
			case map[string]any:
				for k, c := range v {
					walk(path+"/"+k, c)
				}
			case []any:
				for i, c := range v {
					walk(fmt.Sprintf("%s[%d]", path, i), c)
				}
			case string:
				actions++
				if v == "ask" {
					t.Errorf("%s: %s = ask", role, path)
				}
			}
		}
		walk("", doc)
		if actions == 0 {
			t.Fatalf("%s: no actions found in %s; the check cannot decide", role, b)
		}
	}
}

func TestOpencodeConfigRequiresTmpDir(t *testing.T) {
	t.Parallel()
	if b, err := OpencodeConfig(rolePermEditTools, nil, ""); err == nil || !strings.Contains(err.Error(), "TMPDIR") {
		t.Fatalf("config = %s, err = %v; want an error naming TMPDIR", b, err)
	}
}

func TestOpencodeConfigEditFollowsTools(t *testing.T) {
	t.Parallel()
	cases := []struct {
		tools []string
		want  string
	}{
		{rolePermEditTools, "allow"},
		{rolePermReadOnlyTools, "deny"},
		{[]string{"Read", "Write"}, "allow"},
		{[]string{"Read", "Edit"}, "allow"},
		{[]string{"Bash", "Read"}, "deny"},
		{nil, "deny"},
	}
	for _, c := range cases {
		b, err := OpencodeConfig(c.tools, nil, rolePermTmpDir)
		if err != nil {
			t.Fatal(err)
		}
		var oc opencodeConfigDoc
		if err := json.Unmarshal(b, &oc); err != nil {
			t.Fatal(err)
		}
		if oc.Permission.Edit != c.want {
			t.Errorf("tools %v: edit = %q, want %q", c.tools, oc.Permission.Edit, c.want)
		}
	}
}

func TestRolePermWriteOpencodeConfigOutsideWorktree(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	worktree := filepath.Join(base, "worktree")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(base, "runs", "t1", "a1")
	path, err := WriteOpencodeConfig(runDir, worktree, rolePermTmpDir, rolePermReadOnlyTools, []string{"/repo/.mill"})
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(runDir, "opencode.json") {
		t.Fatalf("path = %s, want %s", path, filepath.Join(runDir, "opencode.json"))
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want, err := OpencodeConfig(rolePermReadOnlyTools, []string{"/repo/.mill"}, rolePermTmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("file = %s, want %s", got, want)
	}
	entries, err := os.ReadDir(worktree)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("worktree has %d entries after the write, want none", len(entries))
	}
}

func TestRolePermWriteOpencodeConfigRejectsWorktreePath(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	worktree := filepath.Join(base, "worktree")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(worktree, link); err != nil {
		t.Fatal(err)
	}
	for _, runDir := range []string{
		worktree,
		filepath.Join(worktree, "runs", "a1"),
		filepath.Join(worktree, "sub", "..", "x"),
		filepath.Join(link, "runs"),
	} {
		if _, err := WriteOpencodeConfig(runDir, worktree, rolePermTmpDir, rolePermEditTools, nil); err == nil {
			t.Errorf("run directory %s inside the worktree accepted", runDir)
		} else if !strings.Contains(err.Error(), "inside the worktree") {
			t.Errorf("run directory %s: err = %v, want an error naming the worktree", runDir, err)
		}
	}
	var files []string
	if err := filepath.WalkDir(worktree, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != worktree {
			files = append(files, p)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("worktree gained %v", files)
	}
	// A sibling whose name starts with the worktree's name is outside it.
	if _, err := WriteOpencodeConfig(worktree+"-runs", worktree, rolePermTmpDir, rolePermEditTools, nil); err != nil {
		t.Fatalf("sibling directory rejected: %v", err)
	}
}

// opencodeBashOf returns the opencode config's bash permission as the plain string action
// (empty for a pattern map) and the pattern map (nil for a plain string).
func opencodeBashOf(t *testing.T, b []byte) (string, map[string]string) {
	t.Helper()
	var oc opencodeConfigDoc
	if err := json.Unmarshal(b, &oc); err != nil {
		t.Fatalf("config is not valid JSON: %v\n%s", err, b)
	}
	var action string
	if json.Unmarshal(oc.Permission.Bash, &action) == nil {
		return action, nil
	}
	var m map[string]string
	if err := json.Unmarshal(oc.Permission.Bash, &m); err != nil {
		t.Fatalf("bash is neither a string nor a pattern map: %s", oc.Permission.Bash)
	}
	return "", m
}

func TestOpencodeConfigDeniesBashAndEditForReadOnlyRoles(t *testing.T) {
	t.Parallel()
	for _, role := range []Role{RoleVerifier, RolePlanner} {
		b, err := OpencodeConfig(rolePermRoleTools[role], []string{"/repo/.mill"}, rolePermTmpDir)
		if err != nil {
			t.Fatal(err)
		}
		action, m := opencodeBashOf(t, b)
		if action != "deny" || m != nil {
			t.Errorf("%s: bash = %q %v, want \"deny\"", role, action, m)
		}
		var oc opencodeConfigDoc
		if err := json.Unmarshal(b, &oc); err != nil {
			t.Fatal(err)
		}
		if oc.Permission.Edit != "deny" {
			t.Errorf("%s: edit = %q, want deny", role, oc.Permission.Edit)
		}
	}
}

func TestOpencodeConfigAllowsEditAndBashWithDeniedCommandsForImplementer(t *testing.T) {
	t.Parallel()
	b, err := OpencodeConfig(rolePermRoleTools[RoleImplementer], []string{"/repo/.mill"}, rolePermTmpDir)
	if err != nil {
		t.Fatal(err)
	}
	var oc opencodeConfigDoc
	if err := json.Unmarshal(b, &oc); err != nil {
		t.Fatal(err)
	}
	if oc.Permission.Edit != "allow" {
		t.Errorf("edit = %q, want allow", oc.Permission.Edit)
	}
	action, m := opencodeBashOf(t, b)
	if action != "" || m["*"] != "allow" {
		t.Fatalf("bash = %q %v, want a pattern map with \"*\": \"allow\"", action, m)
	}
	for _, c := range deniedCommands {
		if m[c] != "deny" || m[c+" *"] != "deny" {
			t.Errorf("bash does not deny %q: %v", c, m)
		}
	}
	if order := opencodeRuleOrder(t, b, "bash"); len(order) == 0 || order[0] != "*" {
		t.Errorf("bash[*] is not the first rule: %v", order)
	}
}

func TestOpencodeConfigBashFollowsTheBashTool(t *testing.T) {
	t.Parallel()
	cases := []struct {
		tools []string
		deny  bool
	}{
		{[]string{"Bash", "Read"}, false},
		{[]string{"Read", "Edit", "Write"}, true},
		{[]string{}, true},
		{nil, true},
	}
	for _, c := range cases {
		b, err := OpencodeConfig(c.tools, nil, rolePermTmpDir)
		if err != nil {
			t.Fatal(err)
		}
		action, _ := opencodeBashOf(t, b)
		if (action == "deny") != c.deny {
			t.Errorf("tools %v: bash action %q, want denied outright = %v", c.tools, action, c.deny)
		}
	}
}

// rolePermHistoryAndDBCommands are the commands that rewrite the worktree's history or state,
// or open mill's database directly.
var rolePermHistoryAndDBCommands = []string{
	"git stash", "git cherry-pick", "git revert", "git am", "git pull", "git clean", "sqlite3",
}

func TestDenyHistoryAndDatabaseCommandsInClaudeSettingsAndOpencodeConfig(t *testing.T) {
	t.Parallel()
	for role, tools := range rolePermRoleTools {
		b, err := RoleSettings(tools, nil)
		if err != nil {
			t.Fatal(err)
		}
		var s struct {
			Permissions struct {
				Deny []string `json:"deny"`
			} `json:"permissions"`
		}
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		for _, c := range rolePermHistoryAndDBCommands {
			if !slices.Contains(s.Permissions.Deny, "Bash("+c+":*)") {
				t.Errorf("%s: claude settings do not deny %q: %v", role, c, s.Permissions.Deny)
			}
		}
	}
	// Only roles with Bash get bash patterns; the others deny bash outright.
	b, err := OpencodeConfig(rolePermEditTools, nil, rolePermTmpDir)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Permission struct {
			Bash map[string]string `json:"bash"`
		} `json:"permission"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	for _, c := range rolePermHistoryAndDBCommands {
		for _, p := range []string{c, c + " *"} {
			if doc.Permission.Bash[p] != "deny" {
				t.Errorf("opencode config bash[%q] = %q, want deny", p, doc.Permission.Bash[p])
			}
		}
	}
}
