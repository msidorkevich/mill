package hook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// StatusSchema is the version of the document a status hook prints on stdout.
const StatusSchema = "mill/status@1"

// maxSummary bounds a check's summary; a longer one is cut.
const maxSummary = 2048

// maxLog bounds a check's failing log lines; only the last maxLog bytes are kept.
const maxLog = 4096

// logCutNote starts a log whose earlier lines were cut.
const logCutNote = "[earlier log lines cut]\n"

// StatusStates are the states of a review and of each of its checks.
var StatusStates = []string{"success", "pending", "failure", "none"}

// Status is the review status a status hook reports for a published task.
type Status struct {
	Schema    string        `json:"schema"`
	State     string        `json:"state"`
	URL       string        `json:"url,omitempty"`
	Draft     *bool         `json:"draft,omitempty"`
	Mergeable string        `json:"mergeable,omitempty"`
	Checks    []StatusCheck `json:"checks"`
}

// Values of Status.Mergeable.
const (
	MergeableYes         = "mergeable"
	MergeableConflicting = "conflicting"
	MergeableUnknown     = "unknown"
)

// StatusMergeables are the allowed values of the mergeable field.
var StatusMergeables = []string{MergeableYes, MergeableConflicting, MergeableUnknown}

// DraftKnown returns the forge's draft flag and whether the hook reported it.
func (s Status) DraftKnown() (draft, known bool) {
	if s.Draft == nil {
		return false, false
	}
	return *s.Draft, true
}

// ForgeMergeable returns the forge's mergeability, "unknown" when the hook left it out.
func (s Status) ForgeMergeable() string {
	if s.Mergeable == "" {
		return MergeableUnknown
	}
	return s.Mergeable
}

// StatusCheck is one check of a review, such as a CI job. (It is not named Check because
// the package already has the Check function.)
type StatusCheck struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	URL       string `json:"url,omitempty"`
	Summary   string `json:"summary"`
	Log       string `json:"log,omitempty"`
	Cancelled string `json:"cancelled,omitempty"`
}

// Values of StatusCheck.Cancelled. A check with either mark must be pending.
const (
	// CancelledNoRunner marks a check whose CI job was cancelled before any runner picked it up.
	CancelledNoRunner = "no-runner"
	// CancelledRun marks a check that stands for a CI workflow run of the head that was
	// cancelled and can be re-run.
	CancelledRun = "run"
)

// StatusCancelled are the allowed values of StatusCheck.Cancelled.
var StatusCancelled = []string{CancelledNoRunner, CancelledRun}

// ParseStatus reads the last JSON object in stdout (one that starts a line) as a
// mill/status@1 document and validates it. A check summary longer than 2048 bytes is cut; of
// a check log only the last 4096 bytes are kept, cut on a line boundary.
func ParseStatus(stdout []byte) (Status, error) {
	raw, ok := lastObject(stdout)
	if !ok {
		return Status{}, errors.New("stdout has no JSON object")
	}
	var st Status
	if err := json.Unmarshal(raw, &st); err != nil {
		return Status{}, fmt.Errorf("decode %s document: %w", StatusSchema, err)
	}
	if st.Schema != StatusSchema {
		return Status{}, fmt.Errorf("schema is %q, want %q", st.Schema, StatusSchema)
	}
	if !validState(st.State) {
		return Status{}, fmt.Errorf("state is %q, want one of %v", st.State, StatusStates)
	}
	if st.Mergeable != "" {
		ok := false
		for _, v := range StatusMergeables {
			ok = ok || st.Mergeable == v
		}
		if !ok {
			return Status{}, fmt.Errorf("mergeable is %q, want one of %v", st.Mergeable, StatusMergeables)
		}
	}
	for i := range st.Checks {
		c := &st.Checks[i]
		if c.Name == "" {
			return Status{}, fmt.Errorf("check %d has no name", i+1)
		}
		if !validState(c.State) {
			return Status{}, fmt.Errorf("check %q has state %q, want one of %v", c.Name, c.State, StatusStates)
		}
		if c.Cancelled != "" {
			if !validCancelled(c.Cancelled) {
				return Status{}, fmt.Errorf("check %q has cancelled %q, want one of %v", c.Name, c.Cancelled, StatusCancelled)
			}
			if c.State != "pending" {
				return Status{}, fmt.Errorf("check %q has cancelled %q with state %q, want state \"pending\"", c.Name, c.Cancelled, c.State)
			}
		}
		c.Summary = cut(c.Summary, maxSummary)
		c.Log = cutLog(c.Log, maxLog)
	}
	return st, nil
}

// lastObject returns the last top-level JSON object in b that starts at the beginning of a
// line (after optional indentation).
func lastObject(b []byte) (json.RawMessage, bool) {
	var last json.RawMessage
	for pos := 0; pos < len(b); {
		end := bytes.IndexByte(b[pos:], '\n')
		next := len(b)
		if end >= 0 {
			next = pos + end + 1
		}
		start := pos + len(b[pos:next]) - len(bytes.TrimLeft(b[pos:next], " \t\r"))
		if start < next && b[start] == '{' {
			dec := json.NewDecoder(bytes.NewReader(b[start:]))
			var v json.RawMessage
			if err := dec.Decode(&v); err == nil {
				last = v
				pos = start + int(dec.InputOffset())
				continue
			}
		}
		pos = next
	}
	return last, last != nil
}

func validState(s string) bool {
	for _, v := range StatusStates {
		if s == v {
			return true
		}
	}
	return false
}

func validCancelled(s string) bool {
	for _, v := range StatusCancelled {
		if s == v {
			return true
		}
	}
	return false
}

// cut returns s cut to at most n bytes without splitting a UTF-8 sequence.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// cutLog keeps the last lines of s that fit in n bytes, together with a note that earlier
// lines were cut. The result starts at a line boundary; when even the last line does not
// fit, its tail is kept from a UTF-8 rune start.
func cutLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	budget := n - len(logCutNote)
	tail := s[len(s)-budget:]
	if s[len(s)-budget-1] == '\n' {
		return logCutNote + tail
	}
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i+1 < len(tail) {
		tail = tail[i+1:]
	} else {
		for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
			tail = tail[1:]
		}
	}
	return logCutNote + tail
}
