package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The tool sets each role runs with (internal/pipeline and internal/planner).
var (
	rolePermEditTools     = []string{"Bash", "Read", "Edit", "Write", "Glob", "Grep"}
	rolePermReadOnlyTools = []string{"Read", "Glob", "Grep"}
	rolePermRoleTools     = map[Role][]string{
		RoleImplementer: rolePermEditTools,
		RoleFixer:       rolePermEditTools,
		RoleResolver:    rolePermEditTools,
		RoleVerifier:    rolePermReadOnlyTools,
		RolePlanner:     rolePermReadOnlyTools,
	}
)

// legacyRoleSettings is RoleSettings as it was before the shared role definition, kept to
// prove the claude settings did not change.
func legacyRoleSettings(tools []string, protected []string) ([]byte, error) {
	deny := []string{
		"Bash(git push:*)", "Bash(git commit:*)", "Bash(git reset:*)", "Bash(git checkout:*)",
		"Bash(git switch:*)", "Bash(git rebase:*)", "Bash(git merge:*)", "Bash(git branch:*)",
		"Bash(git worktree:*)", "Bash(git tag:*)", "Bash(git remote:*)", "Bash(git config:*)",
		"Bash(sudo:*)", "Bash(pkill:*)", "Bash(killall:*)", "Bash(pgrep:*)", "Bash(mill:*)",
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
      "sudo": "deny",
      "sudo *": "deny",
      "pkill": "deny",
      "pkill *": "deny",
      "killall": "deny",
      "killall *": "deny",
      "pgrep": "deny",
      "pgrep *": "deny",
      "mill": "deny",
      "mill *": "deny",
      "*.mill/*": "deny",
      "*.mill": "deny",
      "*/repo/.mill*": "deny"
    },`

func rolePermGolden(edit string) string {
	return `{
  "permission": {
    "edit": "` + edit + `",
    "read": {
      "*": "allow",
      "*.mill/*": "deny",
      "*.mill": "deny",
      "/repo/.mill/*": "deny"
    },
    "bash": {` + rolePermGoldenBash + `
    "webfetch": "deny"
  }
}`
}

func TestOpencodeConfigGoldenForEveryRole(t *testing.T) {
	t.Parallel()
	want := map[Role]string{
		RoleImplementer: rolePermGolden("allow"),
		RoleFixer:       rolePermGolden("allow"),
		RoleResolver:    rolePermGolden("allow"),
		RoleVerifier:    rolePermGolden("deny"),
		RolePlanner:     rolePermGolden("deny"),
	}
	for role, tools := range rolePermRoleTools {
		got, err := OpencodeConfig(tools, []string{"/repo/.mill/"})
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
		Bash     map[string]string `json:"bash"`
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
		ob, err := OpencodeConfig(tools, []string{"/repo/.mill"})
		if err != nil {
			t.Fatal(err)
		}
		var oc opencodeConfigDoc
		if err := json.Unmarshal(ob, &oc); err != nil {
			t.Fatal(err)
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
				if oc.Permission.Bash[pattern] != "deny" {
					t.Errorf("%s: bash[%q] = %q, want deny", role, pattern, oc.Permission.Bash[pattern])
				}
			}
		}
		if commands == 0 {
			t.Fatalf("%s: no command deny rules in %s; the check cannot decide", role, cb)
		}
		if oc.Permission.Bash["*"] != "allow" {
			t.Errorf("%s: bash[*] = %q, want allow", role, oc.Permission.Bash["*"])
		}
		if oc.Permission.Bash["*/repo/.mill*"] != "deny" {
			t.Errorf("%s: protected path not denied in bash: %v", role, oc.Permission.Bash)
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
		b, err := OpencodeConfig(tools, protected)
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
		if len(oc.Permission.Read) != len(want)+1 {
			t.Errorf("%s: read has %d rules, want %d: %v", role, len(oc.Permission.Read), len(want)+1, oc.Permission.Read)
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
		b, err := OpencodeConfig(c.tools, nil)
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
	path, err := WriteOpencodeConfig(runDir, worktree, rolePermReadOnlyTools, []string{"/repo/.mill"})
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
	want, err := OpencodeConfig(rolePermReadOnlyTools, []string{"/repo/.mill"})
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
		if _, err := WriteOpencodeConfig(runDir, worktree, rolePermEditTools, nil); err == nil {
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
	if _, err := WriteOpencodeConfig(worktree+"-runs", worktree, rolePermEditTools, nil); err != nil {
		t.Fatalf("sibling directory rejected: %v", err)
	}
}
