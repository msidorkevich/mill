// Package reach classifies network failures of git, ssh and HTTP clients and probes whether
// the hosts mill needs (the agent APIs and the git remote) can be reached.
package reach

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
)

var unreachableMarkers = []string{
	"could not resolve host",
	"connection closed by",
	"connection refused",
	"connection reset",
	"connection timed out",
	"operation timed out",
	"network is unreachable",
	"temporary failure in name resolution",
	"ssh: connect to host",
}

// Unreachable reports whether text describes a network failure of git, ssh or an HTTP client.
func Unreachable(text string) bool {
	low := strings.ToLower(text)
	for _, m := range unreachableMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

// dialTimeout bounds one dial of the default Dial.
const dialTimeout = 5 * time.Second

// Probe checks that the API hosts and the git remote can be reached.
type Probe struct {
	// Hosts are host:port addresses to dial.
	Hosts []string
	// Dial opens a connection; the default is a net.Dialer with a short timeout.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// LsRemote lists the heads of remote from dir; the default runs git ls-remote --heads.
	LsRemote func(ctx context.Context, dir, remote string) error
	// Dir is the repository the remote belongs to.
	Dir string
	// Remote is the name or URL of the git remote.
	Remote string
}

// Check returns nil only when every host dials and ls-remote succeeds. Otherwise the error
// names what failed.
func (p Probe) Check(ctx context.Context) error {
	dial := p.Dial
	if dial == nil {
		d := net.Dialer{Timeout: dialTimeout}
		dial = d.DialContext
	}
	for _, h := range p.Hosts {
		conn, err := dial(ctx, "tcp", h)
		if err != nil {
			return fmt.Errorf("the API %s cannot be reached: %w; check the network and run again", h, err)
		}
		if conn != nil {
			_ = conn.Close()
		}
	}
	if p.Remote == "" {
		return nil
	}
	ls := p.LsRemote
	if ls == nil {
		ls = defaultLsRemote
	}
	if err := ls(ctx, p.Dir, p.Remote); err != nil {
		return fmt.Errorf("%s cannot be reached: %w; check the network and run again", p.Remote, err)
	}
	return nil
}

func defaultLsRemote(ctx context.Context, dir, remote string) error {
	_, err := gitx.Run(ctx, dir, "ls-remote", "--heads", remote)
	return err
}

// APIHosts maps runner names to the host:port of their API. opencode has none.
func APIHosts(runners []string) []string {
	var hosts []string
	seen := map[string]bool{}
	for _, r := range runners {
		var h string
		switch r {
		case "claude":
			h = "api.anthropic.com:443"
		case "codex":
			h = "api.openai.com:443"
		}
		if h != "" && !seen[h] {
			seen[h] = true
			hosts = append(hosts, h)
		}
	}
	return hosts
}
