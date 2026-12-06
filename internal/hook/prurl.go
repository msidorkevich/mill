package hook

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/msidorkevich/mill/internal/store"
)

var prURLRe = regexp.MustCompile(`https?://[^\s"'<>()]+`)

// prNumberRe matches the PR number in a GitHub (/pull/N) or Bitbucket (/pull-requests/N,
// /pullrequests/N) PR URL.
var prNumberRe = regexp.MustCompile(`/(?:pull|pull-requests|pullrequests)/(\d+)(?:[/?#]|$)`)

// PRURL is the last http(s) URL in tail with trailing ".,;:" trimmed; "" when tail has none.
func PRURL(tail string) string {
	all := prURLRe.FindAllString(tail, -1)
	for i := len(all) - 1; i >= 0; i-- {
		if u := strings.TrimRight(all[i], ".,;:"); u != "" {
			return u
		}
	}
	return ""
}

// PRNumber is the PR number in a GitHub or Bitbucket PR URL; 0 when the URL has none.
func PRNumber(url string) int {
	m := prNumberRe.FindStringSubmatch(url)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return n
}

// eventsPRURL is the PR URL in the output of the newest successful publish or update hook
// run that printed one; "" when none did. evs are the task's events in seq order.
func eventsPRURL(evs []store.Event) (string, error) {
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != RunEvent {
			continue
		}
		var d struct {
			Event      string `json:"event"`
			ExitCode   int    `json:"exit_code"`
			TimedOut   bool   `json:"timed_out"`
			OutputTail string `json:"output_tail"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return "", fmt.Errorf("corrupt %s event %d: %w", RunEvent, evs[i].Seq, err)
		}
		if (d.Event != EventPublish && d.Event != EventUpdate) || d.ExitCode != 0 || d.TimedOut {
			continue
		}
		if u := PRURL(d.OutputTail); u != "" {
			return u, nil
		}
	}
	return "", nil
}
