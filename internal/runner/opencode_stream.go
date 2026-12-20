package runner

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/strx"
)

// opencodeStream parses `opencode run --format json` events one line at a time
// (testdata/opencode/README.md describes the format).
type opencodeStream struct {
	// Usage is the sum of every step_finish so far.
	Usage budget.Usage
	// CostReported is whether any step_finish carried a cost.
	CostReported bool
	// Final is the last text part: the agent's final answer.
	Final string
	// Warnings describe tool calls the permission config denied, as "denied: <tool>: <input>".
	Warnings []string
	// LastError is the message of the last error event.
	LastError string
	// LastAPIError holds the structured fields (HTTP status, error name or code) of the
	// last error event.
	LastAPIError apiError
}

// opencodeEvent is the subset of an opencode JSON event the parser reads.
type opencodeEvent struct {
	Type  string          `json:"type"`
	Error json.RawMessage `json:"error"`
	Part  struct {
		Type   string   `json:"type"`
		Text   string   `json:"text"`
		Tool   string   `json:"tool"`
		Reason string   `json:"reason"`
		Cost   *float64 `json:"cost"`
		Tokens struct {
			Input     int64 `json:"input"`
			Output    int64 `json:"output"`
			Reasoning int64 `json:"reasoning"`
			Cache     struct {
				Read  int64 `json:"read"`
				Write int64 `json:"write"`
			} `json:"cache"`
		} `json:"tokens"`
		State struct {
			Status string          `json:"status"`
			Error  string          `json:"error"`
			Input  json.RawMessage `json:"input"`
		} `json:"state"`
	} `json:"part"`
}

// Handle parses one event line. For a step_finish it returns the step's usage delta and true.
// Lines that do not parse, such as a partially written last line, are skipped.
func (s *opencodeStream) Handle(line []byte) (budget.Usage, bool) {
	var ev opencodeEvent
	if json.Unmarshal(line, &ev) != nil {
		return budget.Usage{}, false
	}
	switch ev.Type {
	case "text":
		if strings.TrimSpace(ev.Part.Text) != "" {
			s.Final = ev.Part.Text
		}
	case "tool_use":
		st := ev.Part.State
		if st.Status == "error" && ocsIsDenial(st.Error) {
			w := "denied: " + ev.Part.Tool
			if in := strx.OneLine(toolInput(st.Input)); in != "" {
				w += ": " + in
			}
			s.Warnings = append(s.Warnings, w)
		}
	case "step_finish":
		t := ev.Part.Tokens
		u := budget.Usage{
			InputTokens:      t.Input,
			OutputTokens:     t.Output + t.Reasoning,
			CacheReadTokens:  t.Cache.Read,
			CacheWriteTokens: t.Cache.Write,
		}
		if ev.Part.Cost != nil {
			u.CostUSD = *ev.Part.Cost
			s.CostReported = true
		}
		s.Usage = s.Usage.Add(u)
		return u, true
	case "error":
		if msg := opencodeErrorMessage(ev.Error); msg != "" {
			s.LastError = msg
			s.LastAPIError = opencodeAPIError(ev.Error)
		}
	}
	return budget.Usage{}, false
}

// ocsRuleDenial is how opencode 1.19.x starts the error of a call its permission config
// denied.
const ocsRuleDenial = "The user has specified a rule which prevents you from using this specific tool call"

// ocsIsDenial reports whether a failed tool call's error says the permission config denied it:
// "Permission denied: <tool>" in 2.4.x, ocsRuleDenial in 1.19.x. The shell tool is named
// "shell" in 2.4.x and "bash" in 1.19.x.
func ocsIsDenial(msg string) bool {
	return strings.Contains(strings.ToLower(msg), "permission denied") || strings.HasPrefix(msg, ocsRuleDenial)
}

// opencodeErrorMessage extracts the message of an error event's error field, which is either
// a string or an object with a message (at the top or under data) and a name.
func opencodeErrorMessage(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return strings.TrimSpace(str)
	}
	var obj struct {
		Name    string `json:"name"`
		Message string `json:"message"`
		Data    struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return strings.TrimSpace(string(raw))
	}
	msg := obj.Data.Message
	if msg == "" {
		msg = obj.Message
	}
	switch {
	case msg != "" && obj.Name != "":
		return obj.Name + ": " + msg
	case msg != "":
		return msg
	case obj.Name != "":
		return obj.Name
	}
	return strings.TrimSpace(string(raw))
}

// opencodeAPIError reads the structured fields of an error event's error field: the HTTP
// status (data.statusCode), the error code, and the error name (e.g. ProviderAuthError). A
// response body under data.responseBody is read too.
func opencodeAPIError(raw json.RawMessage) apiError {
	var obj struct {
		Name string `json:"name"`
		apiErrorJSON
		Data struct {
			apiErrorJSON
			ResponseBody string `json:"responseBody"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return apiError{}
	}
	e := obj.Data.apiErrorJSON.fields().orElse(obj.apiErrorJSON.fields())
	e = e.orElse(embeddedAPIError(obj.Data.ResponseBody))
	if e.Code == "" && obj.Name == "ProviderAuthError" {
		e.Code = obj.Name
	}
	return e
}

// classifyOpencodeError maps a failed opencode run to a status and the message to report,
// from the structured fields of its last error event first, then from whole-word phrases in
// the message (with its stderr tail).
func classifyOpencodeError(e apiError, msg string) (Status, string) {
	if strings.EqualFold(e.Code, "insufficient_quota") { // sent with HTTP 429, but not a limit that resets
		return StatusError, msg + ": add credits to the provider"
	}
	if st := e.structuredStatus(false); st != "" {
		return st, msg
	}
	l := strings.ToLower(msg)
	switch {
	case isRateLimitText(msg):
		return StatusRateLimited, msg
	case strings.Contains(l, "insufficient") && (strings.Contains(l, "credit") ||
		strings.Contains(l, "balance") || strings.Contains(l, "quota")):
		return StatusError, msg + ": add credits to the provider"
	case isAuthText(msg):
		return StatusAuth, msg
	case isUnreachableText(msg):
		return StatusUnreachable, msg
	}
	return StatusError, msg
}

// LastOpencodeText returns the text of the last step with text in an opencode JSON stream
// file, truncated to its last max bytes. It returns "" when the file cannot be read or holds
// no text.
func LastOpencodeText(path string, max int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var step, last []string
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, rerr := r.ReadBytes('\n')
		var ev opencodeEvent
		if json.Unmarshal(line, &ev) == nil {
			switch ev.Type {
			case "step_start":
				step = nil
			case "text":
				if strings.TrimSpace(ev.Part.Text) != "" {
					step = append(step, ev.Part.Text)
					last = step
				}
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				return ""
			}
			break
		}
	}
	s := strings.Join(last, "\n")
	if max >= 0 && len(s) > max {
		s = s[len(s)-max:]
		for s != "" && !utf8.RuneStart(s[0]) {
			s = s[1:]
		}
	}
	return s
}
