package runner

import (
	"encoding/json"
	"strings"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/strx"
)

// codexStream parses `codex exec --json` events one line at a time
// (testdata/codex/README.md describes the format).
type codexStream struct {
	// Usage is the sum of every turn.completed so far.
	Usage budget.Usage
	// Final is the text of the last agent_message with text: the agent's final answer.
	Final string
	// LastError is the message of the last error or turn.failed event.
	LastError string
	// LastAPIError holds the structured fields (HTTP status, error type or code) of the
	// last error or turn.failed event.
	LastAPIError apiError
	// TurnCompleted is whether any turn.completed event arrived.
	TurnCompleted bool
}

// codexEvent is the subset of a codex JSON event the parser reads.
type codexEvent struct {
	Type    string          `json:"type"`
	Message string          `json:"message"`
	Code    json.RawMessage `json:"code"`
	Status  json.RawMessage `json:"status"`
	Error   struct {
		Message string          `json:"message"`
		Type    string          `json:"type"`
		Code    json.RawMessage `json:"code"`
		Status  json.RawMessage `json:"status"`
	} `json:"error"`
	Item struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Text    string `json:"text"`
		Command string `json:"command"`
	} `json:"item"`
	Usage struct {
		InputTokens           int64 `json:"input_tokens"`
		CachedInputTokens     int64 `json:"cached_input_tokens"`
		CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
		OutputTokens          int64 `json:"output_tokens"`
		ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	} `json:"usage"`
}

// Handle parses one event line. For a turn.completed it returns the turn's usage delta and
// true. Lines that do not parse, such as a partially written last line, are skipped.
func (s *codexStream) Handle(line []byte) (budget.Usage, bool) {
	var ev codexEvent
	if json.Unmarshal(line, &ev) != nil {
		return budget.Usage{}, false
	}
	switch ev.Type {
	case "item.completed":
		if ev.Item.Type == "agent_message" && strings.TrimSpace(ev.Item.Text) != "" {
			s.Final = ev.Item.Text
		}
	case "turn.completed":
		t := ev.Usage
		u := budget.Usage{
			InputTokens:      t.InputTokens - t.CachedInputTokens,
			OutputTokens:     t.OutputTokens + t.ReasoningOutputTokens,
			CacheReadTokens:  t.CachedInputTokens,
			CacheWriteTokens: t.CacheWriteInputTokens,
		}
		s.Usage = s.Usage.Add(u)
		s.TurnCompleted = true
		return u, true
	case "error":
		if msg := strings.TrimSpace(ev.Message); msg != "" {
			s.LastError = msg
			s.LastAPIError = (&apiErrorJSON{Code: ev.Code, Status: ev.Status}).fields().orElse(embeddedAPIError(msg))
		}
	case "turn.failed":
		if msg := strings.TrimSpace(ev.Error.Message); msg != "" {
			s.LastError = msg
			e := &apiErrorJSON{Type: ev.Error.Type, Code: ev.Error.Code, Status: ev.Error.Status}
			s.LastAPIError = e.fields().orElse(embeddedAPIError(msg))
		}
	}
	return budget.Usage{}, false
}

// codexAction describes a codex event line's action: a command_execution item as
// "Bash <command>", or an agent_message as its text. It returns "" for any other line.
func codexAction(line []byte) string {
	var ev codexEvent
	if json.Unmarshal(line, &ev) != nil {
		return ""
	}
	switch {
	case (ev.Type == "item.started" || ev.Type == "item.completed") && ev.Item.Type == "command_execution":
		return strx.OneLine("Bash " + ev.Item.Command)
	case ev.Type == "item.completed" && ev.Item.Type == "agent_message":
		return strx.OneLine(ev.Item.Text)
	}
	return ""
}

// codexText returns the text of a codex agent_message line. It returns "" for any other line
// and for a message without text.
func codexText(line []byte) string {
	var ev codexEvent
	if json.Unmarshal(line, &ev) != nil || ev.Type != "item.completed" || ev.Item.Type != "agent_message" {
		return ""
	}
	if strings.TrimSpace(ev.Item.Text) == "" {
		return ""
	}
	return ev.Item.Text
}
