package runner

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
)

// opencodeVersionRe matches a bare X.Y.Z version.
var opencodeVersionRe = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)$`)

// ParseOpencodeVersion reads the output of `opencode --version` ("X.Y.Z", "vX.Y.Z" or
// "opencode X.Y.Z") and returns the supported series ("1.19" or "2.4") and the version.
// Any other version, or output that is not a version, is an error.
func ParseOpencodeVersion(out string) (series string, version string, err error) {
	text := strings.TrimSpace(out)
	v := strings.TrimSpace(strings.TrimPrefix(text, "opencode "))
	v = strings.TrimPrefix(v, "v")
	m := opencodeVersionRe.FindStringSubmatch(v)
	if m == nil {
		return "", "", fmt.Errorf("opencode %s is not supported: use 1.19.x or 2.4.x", text)
	}
	switch s := m[1] + "." + m[2]; s {
	case "1.19", "2.4":
		return s, v, nil
	}
	return "", "", fmt.Errorf("opencode %s is not supported: use 1.19.x or 2.4.x", v)
}

// opencodeVersions caches the detected series per bin path for the life of the process.
var opencodeVersions = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

// version returns the series of o's opencode binary, running `<bin> --version` the first
// time a bin path is seen. Only successes are cached.
func (o *Opencode) version(ctx context.Context, env []string) (string, error) {
	bin := o.argv0()
	opencodeVersions.Lock()
	defer opencodeVersions.Unlock()
	if s, ok := opencodeVersions.m[bin]; ok {
		return s, nil
	}
	cmd := exec.CommandContext(ctx, bin, "--version")
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := err.Error()
		if e := strings.TrimSpace(stderr.String()); e != "" {
			msg += ": " + e
		}
		return "", fmt.Errorf("`%s --version` failed: %s; install opencode 1.19.x or 2.4.x or set runner.opencode.bin", bin, msg)
	}
	s, _, err := ParseOpencodeVersion(string(out))
	if err != nil {
		return "", err
	}
	opencodeVersions.m[bin] = s
	return s, nil
}
