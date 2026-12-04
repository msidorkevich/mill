package runner

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
)

const codexFixture = "exec-with-schema.jsonl"

const codexVerdict = `{"verdict":"pass","summary":"The worktree is clean; nothing to fix."}`

// codexFixtureLines returns the lines of a recorded codex fixture, without newlines.
func codexFixtureLines(t *testing.T, name string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "codex", name))
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n"))
}

// codexReplay feeds lines through the parser and returns it and the usage deltas it reported.
func codexReplay(lines [][]byte) (*codexStream, []budget.Usage) {
	s := &codexStream{}
	var deltas []budget.Usage
	for _, l := range lines {
		if u, ok := s.Handle(l); ok {
			deltas = append(deltas, u)
		}
	}
	return s, deltas
}

// codexWriteStream writes lines to a stream file in a temporary directory.
func codexWriteStream(t *testing.T, lines [][]byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "stream.jsonl")
	if err := os.WriteFile(p, append(bytes.Join(lines, []byte("\n")), '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCodexFixtureHoldsSevenEvents(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "codex", codexFixture))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(data, []byte("}\n")) {
		t.Fatal("fixture must end with one trailing newline")
	}
	if n := len(codexFixtureLines(t, codexFixture)); n != 7 {
		t.Fatalf("fixture has %d lines, want 7", n)
	}
}

func TestCodexStreamParsesFixtureUsageAndFinal(t *testing.T) {
	s, deltas := codexReplay(codexFixtureLines(t, codexFixture))
	want := budget.Usage{InputTokens: 14290, CacheReadTokens: 13824, CacheWriteTokens: 0, OutputTokens: 116}
	if s.Usage != want {
		t.Fatalf("usage = %+v, want %+v", s.Usage, want)
	}
	if len(deltas) != 1 || deltas[0] != want {
		t.Fatalf("deltas = %+v, want one %+v", deltas, want)
	}
	if !s.TurnCompleted {
		t.Fatal("TurnCompleted = false, want true")
	}
	if s.Final != codexVerdict {
		t.Fatalf("Final = %q, want %q", s.Final, codexVerdict)
	}
	if s.LastError != "" {
		t.Fatalf("LastError = %q, want none", s.LastError)
	}
}

func TestCodexStreamSumsTurnsAndMapsReasoningAndCacheWrite(t *testing.T) {
	s, deltas := codexReplay([][]byte{
		[]byte(`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":7,"output_tokens":10,"reasoning_output_tokens":5}}`),
		[]byte(`{"type":"turn.completed","usage":{"input_tokens":50,"cached_input_tokens":0,"output_tokens":3}}`),
	})
	want := budget.Usage{InputTokens: 110, CacheReadTokens: 40, CacheWriteTokens: 7, OutputTokens: 18}
	if s.Usage != want || len(deltas) != 2 {
		t.Fatalf("usage = %+v over %d deltas, want %+v over 2", s.Usage, len(deltas), want)
	}
	if s.Usage.CostUSD != 0 {
		t.Fatalf("cost = %v, want none", s.Usage.CostUSD)
	}
}

func TestCodexStreamErrorEventsSetLastError(t *testing.T) {
	s, _ := codexReplay([][]byte{[]byte(`{"type":"error","message":"stream disconnected before completion"}`)})
	if s.LastError != "stream disconnected before completion" {
		t.Fatalf("LastError after error = %q", s.LastError)
	}
	s, _ = codexReplay([][]byte{
		[]byte(`{"type":"error","message":"reconnecting"}`),
		[]byte(`{"type":"turn.failed","error":{"message":"usage limit reached"}}`),
	})
	if s.LastError != "usage limit reached" {
		t.Fatalf("LastError after turn.failed = %q", s.LastError)
	}
	if s.TurnCompleted {
		t.Fatal("TurnCompleted = true after turn.failed")
	}
}

func TestCodexStreamSkipsPartialLines(t *testing.T) {
	lines := codexFixtureLines(t, codexFixture)
	last := lines[len(lines)-1]
	cut := append(append([][]byte{}, lines[:len(lines)-1]...), last[:len(last)/2])
	s, deltas := codexReplay(append(cut, []byte(`{"type":"item.completed","item":{"type":"agent_message","te`)))
	if len(deltas) != 0 || s.TurnCompleted || s.Usage != (budget.Usage{}) {
		t.Fatalf("partial turn.completed counted: %+v, %+v", s.Usage, deltas)
	}
	if s.Final != codexVerdict {
		t.Fatalf("Final = %q, want %q", s.Final, codexVerdict)
	}
}

func TestCodexLastActionOnFixtureIsLastAgentMessage(t *testing.T) {
	got, err := LastAction(filepath.Join("testdata", "codex", codexFixture))
	if err != nil {
		t.Fatal(err)
	}
	if got != codexVerdict {
		t.Fatalf("LastAction = %q, want %q", got, codexVerdict)
	}
}

func TestCodexLastActionWhileCommandRunsDescribesBash(t *testing.T) {
	lines := codexFixtureLines(t, codexFixture)
	got, err := LastAction(codexWriteStream(t, lines[:4]))
	if err != nil {
		t.Fatal(err)
	}
	if want := "Bash /bin/zsh -lc 'git status --short'"; got != want {
		t.Fatalf("LastAction = %q, want %q", got, want)
	}
}

func TestCodexLastAssistantTextOnFixture(t *testing.T) {
	if got := LastAssistantText(filepath.Join("testdata", "codex", codexFixture), 1000); got != codexVerdict {
		t.Fatalf("LastAssistantText = %q, want %q", got, codexVerdict)
	}
	if got := LastAssistantText(filepath.Join("testdata", "codex", codexFixture), 10); got != codexVerdict[len(codexVerdict)-10:] {
		t.Fatalf("truncated LastAssistantText = %q", got)
	}
}
