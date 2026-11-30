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

// opencodeVersionEntry is one bin's probe: done is closed once series or err is set.
type opencodeVersionEntry struct {
	done   chan struct{}
	series string
	err    error
}

// opencodeVersions caches the detected series per bin path for the life of the process.
// The mutex guards only the map; probes run with it released.
var opencodeVersions = struct {
	sync.Mutex
	m map[string]*opencodeVersionEntry
}{m: map[string]*opencodeVersionEntry{}}

// version returns the series of o's opencode binary, running `<bin> --version` the first
// time a bin path is seen. Concurrent callers for the same bin share one probe; only
// successes are cached, so a failed probe is retried by the next call.
func (o *Opencode) version(ctx context.Context, env []string) (string, error) {
	bin := o.argv0()
	opencodeVersions.Lock()
	e, ok := opencodeVersions.m[bin]
	if !ok {
		e = &opencodeVersionEntry{done: make(chan struct{})}
		opencodeVersions.m[bin] = e
	}
	opencodeVersions.Unlock()
	if ok {
		select {
		case <-e.done:
			return e.series, e.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	e.series, e.err = probeOpencodeVersion(ctx, bin, env)
	if e.err != nil {
		opencodeVersions.Lock()
		delete(opencodeVersions.m, bin)
		opencodeVersions.Unlock()
	}
	close(e.done)
	return e.series, e.err
}

// probeOpencodeVersion runs `<bin> --version` and returns the supported series.
func probeOpencodeVersion(ctx context.Context, bin string, env []string) (string, error) {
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
	return s, nil
}
