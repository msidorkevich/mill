package runner

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"strings"
	"unicode/utf8"
)

// LastAssistantText returns the last assistant text in a raw agent stream file, claude
// stream-json, opencode JSON or codex JSON, truncated to its last max bytes. The format is detected line
// by line. It returns "" when the file cannot be read or holds no text. Lines that do not
// parse, such as a partially written last line, are skipped.
func LastAssistantText(path string, max int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	last := ""
	opencode := false // whether the latest text is an opencode one
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, rerr := r.ReadBytes('\n')
		if t := claudeText(line); t != "" {
			last, opencode = t, false
		} else if t := codexText(line); t != "" {
			last, opencode = t, false
		} else if isOpencodeText(line) {
			opencode = true
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return ""
		}
	}
	if opencode {
		return LastOpencodeText(path, max)
	}
	if max >= 0 && len(last) > max {
		last = last[len(last)-max:]
		for last != "" && !utf8.RuneStart(last[0]) {
			last = last[1:]
		}
	}
	return last
}

// claudeText joins the text blocks of a claude assistant event line. It returns "" for any
// other line and for an event without text.
func claudeText(line []byte) string {
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &ev) != nil || ev.Type != "assistant" {
		return ""
	}
	var texts []string
	for _, b := range ev.Message.Content {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			texts = append(texts, b.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// isOpencodeText reports whether the line is an opencode text event with text.
func isOpencodeText(line []byte) bool {
	var ev opencodeEvent
	return json.Unmarshal(line, &ev) == nil && ev.Type == "text" && strings.TrimSpace(ev.Part.Text) != ""
}
