package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// deniedCommands are the shell commands no role may run: git operations that belong to
// mill or rewrite the worktree's history and state, privilege escalation, process killers
// that would hit other agents, direct database access, and mill itself. Both the claude
// settings and the opencode config are built from this one list. It is a guard rail against
// mistakes, not a security boundary: prefix rules are easy to sidestep (a wrapper script, a
// different spelling), so nothing may rely on them to contain a hostile agent.
var deniedCommands = []string{
	"git push", "git commit", "git reset", "git checkout",
	"git switch", "git rebase", "git merge", "git branch",
	"git worktree", "git tag", "git remote", "git config",
	"git stash", "git cherry-pick", "git revert", "git am",
	"git pull", "git clean",
	"sudo", "pkill", "killall", "pgrep", "sqlite3", "mill",
}

// rolePerms is the permission definition of one role, from which every runner's
// configuration format is derived.
type rolePerms struct {
	tools     []string // allowed tools, in the caller's order
	mayEdit   bool     // the tools include Edit or Write
	mayBash   bool     // the tools include Bash
	commands  []string // shell commands the role must not run
	protected []string // cleaned absolute directories the role must not touch
}

func newRolePerms(tools, protected []string) rolePerms {
	r := rolePerms{
		tools:    tools,
		mayEdit:  slices.Contains(tools, "Edit") || slices.Contains(tools, "Write"),
		mayBash:  slices.Contains(tools, "Bash"),
		commands: deniedCommands,
	}
	if r.tools == nil {
		r.tools = []string{}
	}
	for _, p := range protected {
		r.protected = append(r.protected, filepath.Clean(p))
	}
	return r
}

// readOnlyTools reports whether a role with these tools may neither edit files nor run
// commands: tools is non-nil and contains none of Edit, Write or Bash. nil tools mean the
// runner's default and are not read-only.
func readOnlyTools(tools []string) bool {
	if tools == nil {
		return false
	}
	r := newRolePerms(tools, nil)
	return !r.mayEdit && !r.mayBash
}

// claudeSettings renders the definition as claude settings JSON.
func (r rolePerms) claudeSettings() ([]byte, error) {
	deny := make([]string, 0, len(r.commands)+3*len(r.protected))
	for _, c := range r.commands {
		deny = append(deny, "Bash("+c+":*)")
	}
	for _, p := range r.protected {
		// Claude permission rules use //path for absolute paths.
		rule := "//" + strings.TrimPrefix(p, "/") + "/**"
		deny = append(deny, "Read("+rule+")", "Edit("+rule+")", "Write("+rule+")")
	}
	return json.MarshalIndent(map[string]any{
		"permissions": map[string]any{"allow": r.tools, "deny": deny},
	}, "", "  ")
}

// opencodeBashDeny lists the opencode bash patterns the role must not run: each denied
// command alone and with arguments, any command touching a .mill/ directory, and any
// command touching a protected path.
func (r rolePerms) opencodeBashDeny() []string {
	var deny []string
	for _, c := range r.commands {
		deny = append(deny, c, c+" *")
	}
	deny = append(deny, "*.mill/*", "*.mill")
	for _, p := range r.protected {
		deny = append(deny, "*"+p+"*")
	}
	return deny
}

// opencodeReadDeny lists the opencode read patterns the role must not read, the
// counterpart of claude's Read denies: any .mill/ directory and every protected path.
func (r rolePerms) opencodeReadDeny() []string {
	deny := []string{"*.mill/*", "*.mill"}
	for _, p := range r.protected {
		deny = append(deny, p+"/*")
	}
	return deny
}

// opencodeReadEnv lists the read rules for environment files, overriding opencode's built-in
// "ask" for *.env and *.env.*: both are denied and *.env.example, which the later rule wins
// for, is allowed.
var opencodeReadEnv = [][2]string{{"*.env", "deny"}, {"*.env.*", "deny"}, {"*.env.example", "allow"}}

// opencodeConfig renders the definition as an opencode config for an attempt whose TMPDIR is
// tmpDir. Keys are written in a fixed order (edit, read, bash, external_directory, doom_loop,
// webfetch) because opencode lets later patterns override earlier ones: "*" comes first in
// each pattern map. Every permission whose built-in default is "ask" (read of .env files,
// external_directory, doom_loop) gets an explicit rule, so no rule makes opencode wait for
// approval: reads of .env files are denied except *.env.example, directories outside the
// worktree are denied except tmpDir, and doom_loop is denied. edit is "deny" for roles
// without Edit or Write; bash is denied outright ("bash": "deny", a plain string like edit)
// for roles without Bash, in the same permission format verified below for opencode 1.19.x
// and 2.4.x, and otherwise is "*": "allow" followed by the denied-command patterns.
//
// Reads use the "read" permission key with a pattern map. Verified for opencode 2.4.1 by
// running `opencode debug agents --standalone` with OPENCODE_CONFIG set to such a config
// (isolated XDG directories, no model call): every agent's resolved rules list
// {"action": "read", "resource": <pattern>, "effect": "deny"} for each pattern. opencode
// 1.19.5 is not installed here; the recording testdata/opencode/v1.19.5-denied.jsonl shows it
// evaluates the same permission/pattern/action rules (with a "*" permission catch-all), and
// its README records that it honours the same OPENCODE_CONFIG permission format, so the same
// "read" key is emitted for both versions.
func (r rolePerms) opencodeConfig(tmpDir string) ([]byte, error) {
	if tmpDir == "" {
		return nil, fmt.Errorf("opencode config: the attempt's TMPDIR is not set; pass the request's TmpDir")
	}
	tmpDir = filepath.Clean(tmpDir)
	edit := "deny"
	if r.mayEdit {
		edit = "allow"
	}
	// The .env rules precede the protected-path denies so a protected *.env.example stays
	// denied.
	read := append([][2]string{{"*", "allow"}}, opencodeReadEnv...)
	for _, p := range r.opencodeReadDeny() {
		read = append(read, [2]string{p, "deny"})
	}
	var bash [][2]string
	if r.mayBash {
		bash = [][2]string{{"*", "allow"}}
		for _, p := range r.opencodeBashDeny() {
			bash = append(bash, [2]string{p, "deny"})
		}
	}
	var b bytes.Buffer
	b.WriteString("{\n  \"permission\": {\n    \"edit\": ")
	if err := writeJSONString(&b, edit); err != nil {
		return nil, err
	}
	b.WriteString(",\n    \"read\": ")
	if err := writePatternMap(&b, read); err != nil {
		return nil, err
	}
	b.WriteString(",\n    \"bash\": ")
	if r.mayBash {
		if err := writePatternMap(&b, bash); err != nil {
			return nil, err
		}
	} else if err := writeJSONString(&b, "deny"); err != nil {
		return nil, err
	}
	b.WriteString(",\n    \"external_directory\": ")
	external := [][2]string{{"*", "deny"}, {tmpDir, "allow"}, {tmpDir + "/**", "allow"}}
	if err := writePatternMap(&b, external); err != nil {
		return nil, err
	}
	b.WriteString(",\n    \"doom_loop\": \"deny\",\n    \"webfetch\": \"deny\"\n  }\n}")
	if !json.Valid(b.Bytes()) {
		return nil, fmt.Errorf("opencode config is not valid JSON: %s", b.Bytes())
	}
	return b.Bytes(), nil
}

// writePatternMap writes pattern/action pairs as a JSON object in the given order.
func writePatternMap(b *bytes.Buffer, kvs [][2]string) error {
	b.WriteString("{")
	for i, kv := range kvs {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("\n      ")
		if err := writeJSONString(b, kv[0]); err != nil {
			return err
		}
		b.WriteString(": ")
		if err := writeJSONString(b, kv[1]); err != nil {
			return err
		}
	}
	b.WriteString("\n    }")
	return nil
}

func writeJSONString(b *bytes.Buffer, s string) error {
	q, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encode %q for the opencode config: %w", s, err)
	}
	b.Write(q)
	return nil
}

// OpencodeConfig returns the opencode config JSON for a role in an attempt whose TMPDIR is
// tmpDir: edit allowed only for roles whose tools include Edit or Write, .mill directories,
// every protected path and .env files (except *.env.example) denied as read patterns, bash
// denied outright for roles without Bash and otherwise every denied command and protected
// path denied as a bash pattern, external directories denied
// except tmpDir, and doom_loop and webfetch denied. No rule resolves to "ask".
func OpencodeConfig(tools, protected []string, tmpDir string) ([]byte, error) {
	return newRolePerms(tools, protected).opencodeConfig(tmpDir)
}

// WriteOpencodeConfig writes the role's opencode.json into runDir, the attempt's run
// directory, and returns its path. It refuses a runDir inside worktree (Request.Dir), where
// the agent could rewrite its own permissions. tmpDir is the attempt's TMPDIR, the one
// directory outside the worktree the agent may use.
func WriteOpencodeConfig(runDir, worktree, tmpDir string, tools, protected []string) (string, error) {
	if runDir == "" || worktree == "" {
		return "", fmt.Errorf("write opencode config: run directory %q and worktree %q must both be set", runDir, worktree)
	}
	inside, err := pathWithin(runDir, worktree)
	if err != nil {
		return "", fmt.Errorf("write opencode config: %w", err)
	}
	if inside {
		return "", fmt.Errorf("write opencode config: run directory %s lies inside the worktree %s; use a run directory outside the worktree", runDir, worktree)
	}
	b, err := OpencodeConfig(tools, protected, tmpDir)
	if err != nil {
		return "", fmt.Errorf("write opencode config: %w", err)
	}
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return "", fmt.Errorf("write opencode config: create %s: %w", runDir, err)
	}
	path := filepath.Join(runDir, "opencode.json")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		return "", fmt.Errorf("write opencode config: %w", err)
	}
	return path, nil
}

// pathWithin reports whether path is dir or lies below it, resolving symlinks of the
// longest existing prefix of each so /tmp and /private/tmp compare equal.
func pathWithin(path, dir string) (bool, error) {
	p, err := resolvePath(path)
	if err != nil {
		return false, err
	}
	d, err := resolvePath(dir)
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(d, p)
	if err != nil {
		return false, fmt.Errorf("compare %s with %s: %w", path, dir, err)
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))), nil
}

// resolvePath returns the absolute path with symlinks resolved in its longest existing
// prefix; the missing remainder is appended unchanged.
func resolvePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	rest := ""
	cur := abs
	for {
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(r, rest), nil
		}
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("resolve %s: %w", path, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}
