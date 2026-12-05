package keeper

import (
	"context"
	"strings"
	"testing"
)

// cbtNoisyGate prints 30 numbered lines, then the Java error, and fails without reports.
const cbtNoisyGate = `i=1; while [ $i -le 30 ]; do echo "noise line $i"; i=$((i+1)); done; echo 'Unable to locate a Java Runtime'; exit 1`

func TestCombinedBaseRedWithoutReportsShowsCommandOutput(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, cbtNoisyGate, []string{"a", "b"}, nil)
	_, err := Combined(context.Background(), e.o)
	if err == nil {
		t.Fatalf("Combined succeeded on a red base; log:\n%s", e.out)
	}
	msg := err.Error()
	if !strings.Contains(msg, "is red and its failing tests are unknown") {
		t.Fatalf("error lacks the base-red message:\n%s", msg)
	}
	if !strings.Contains(msg, "Unable to locate a Java Runtime") {
		t.Fatalf("error lacks the command's last line:\n%s", msg)
	}
	_, detail, ok := strings.Cut(msg, ":\n")
	if !ok {
		t.Fatalf("error has no output after the message:\n%s", msg)
	}
	if n := len(strings.Split(strings.TrimRight(detail, "\n"), "\n")); n > combinedTailLines {
		t.Fatalf("error shows %d output lines, want at most %d:\n%s", n, combinedTailLines, msg)
	}
	if strings.Contains(msg, "noise line 1\n") {
		t.Fatalf("error shows output older than the last %d lines:\n%s", combinedTailLines, msg)
	}
}
