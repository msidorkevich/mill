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
// mill, privilege escalation, process killers that would hit other agents, and mill itself.
// Both the claude settings and the opencode config are built from this one list.
var deniedCommands = []string{
	"git push", "git commit", "git reset", "git checkout",
	"git switch", "git rebase", "git merge", "git branch",
	"git worktree", "git tag", "git remote", "git config",
	"sudo", "pkill", "killall", "pgrep", "mill",
}

// rolePerms is the permission definition of one role, from which every runner's
// configuration format is derived.
type rolePerms struct {
	tools     []string // allowed tools, in the caller's order
	mayEdit   bool     // the tools include Edit or Write
	commands  []string // shell commands the role must not run
	protected []string // cleaned absolute directories the role must not touch
}

func newRolePerms(tools, protected []string) rolePerms {
	r := rolePerms{
		tools:    tools,
		mayEdit:  slices.Contains(tools, "Edit") || slices.Contains(tools, "Write"),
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

// opencodeConfig renders the definition as an opencode config. Keys are written in a fixed
// order because opencode lets later bash patterns override earlier ones: "*" comes first.
// It sets no option that makes opencode wait for approval.
func (r rolePerms) opencodeConfig() ([]byte, error) {
	edit := "deny"
	if r.mayEdit {
		edit = "allow"
	}
	bash := [][2]string{{"*", "allow"}}
	for _, p := range r.opencodeBashDeny() {
		bash = append(bash, [2]string{p, "deny"})
	}
	var b bytes.Buffer
	b.WriteString("{\n  \"permission\": {\n    \"edit\": ")
	if err := writeJSONString(&b, edit); err != nil {
		return nil, err
	}
	b.WriteString(",\n    \"bash\": {")
	for i, kv := range bash {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("\n      ")
		if err := writeJSONString(&b, kv[0]); err != nil {
			return nil, err
		}
		b.WriteString(": ")
		if err := writeJSONString(&b, kv[1]); err != nil {
			return nil, err
		}
	}
	b.WriteString("\n    },\n    \"webfetch\": \"deny\"\n  }\n}")
	if !json.Valid(b.Bytes()) {
		return nil, fmt.Errorf("opencode config is not valid JSON: %s", b.Bytes())
	}
	return b.Bytes(), nil
}

func writeJSONString(b *bytes.Buffer, s string) error {
	q, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encode %q for the opencode config: %w", s, err)
	}
	b.Write(q)
	return nil
}

// OpencodeConfig returns the opencode config JSON for a role: edit allowed only for roles
// whose tools include Edit or Write, every denied command and protected path denied as a
// bash pattern, and webfetch denied.
func OpencodeConfig(tools, protected []string) ([]byte, error) {
	return newRolePerms(tools, protected).opencodeConfig()
}

// WriteOpencodeConfig writes the role's opencode.json into runDir, the attempt's run
// directory, and returns its path. It refuses a runDir inside worktree (Request.Dir), where
// the agent could rewrite its own permissions.
func WriteOpencodeConfig(runDir, worktree string, tools, protected []string) (string, error) {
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
	b, err := OpencodeConfig(tools, protected)
	if err != nil {
		return "", err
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
