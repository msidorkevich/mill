package gate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gateTailReference is the old tail, which read the whole log: the reference tail must match.
func gateTailReference(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	s := string(b)
	if strings.HasPrefix(s, LoadLinePrefix) {
		_, s, _ = strings.Cut(s, "\n")
	}
	if len(s) > TailBytes {
		s = s[len(s)-TailBytes:]
	}
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > TailLines {
		lines = lines[len(lines)-TailLines:]
	}
	return strings.Join(lines, "\n")
}

func writeTailLog(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "cmd.log")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func numbered(n int, prefix, sep string) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(prefix)
		b.WriteString(strings.Repeat("x", i%7))
		b.WriteString(sep)
	}
	return b.String()
}

func TestTailOfLargeLogMatchesReadingTheWholeLog(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	b.WriteString(LoadLinePrefix + "load 1.0, mem 2G\n")
	for i := 0; b.Len() <= 10<<20+1; i++ {
		b.WriteString("line ")
		b.WriteString(strings.Repeat("y", i%97))
		b.WriteString("\n")
	}
	p := writeTailLog(t, b.String())
	if info, err := os.Stat(p); err != nil || info.Size() <= 10<<20 {
		t.Fatalf("log size = %v, %v; want over 10 MiB", info, err)
	}
	got, want := tail(p), gateTailReference(p)
	if got != want {
		t.Fatalf("tail =\n%q\nwant\n%q", got, want)
	}
	if n := strings.Count(got, "\n") + 1; n != TailLines {
		t.Fatalf("tail has %d lines, want %d", n, TailLines)
	}
}

func TestTailEdgeCasesMatchReadingTheWholeLog(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("z", 3*tailChunk+17)
	cases := map[string]string{
		"empty":                     "",
		"only newlines":             "\n\n\n\n",
		"no trailing newline":       "a\nb\nc",
		"fewer than 40 lines":       numbered(12, "l", "\n"),
		"exactly 40 lines":          numbered(TailLines, "l", "\n"),
		"41 lines":                  numbered(TailLines+1, "l", "\n"),
		"many trailing newlines":    numbered(60, "l", "\n") + strings.Repeat("\n", 50),
		"lines longer than a chunk": long + "\n" + long + "\nend\n",
		"one line longer than a chunk without newline": long,
		"crlf":                       numbered(80, "w", "\r\n"),
		"crlf few lines":             "a\r\nb\r\n",
		"load line only":             LoadLinePrefix + "load 1\n",
		"load line without newline":  LoadLinePrefix + "load 1",
		"load line and short output": LoadLinePrefix + "load 1\nok\nfail\n",
		"load line and long output":  LoadLinePrefix + "load 1\n" + numbered(500, "out", "\n"),
		"load line and 4000 bytes":   LoadLinePrefix + "load 1\n" + strings.Repeat("q", TailBytes-1) + "\n",
		"prefix only":                LoadLinePrefix[:5],
		"long load line":             LoadLinePrefix + strings.Repeat("m", 2*tailChunk) + "\nafter\n",
		"exactly 4000 bytes":         strings.Repeat("r", TailBytes),
		"4001 bytes":                 strings.Repeat("r", TailBytes) + "\n",
		"many short lines then long": numbered(100, "s", "\n") + long,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := writeTailLog(t, content)
			if got, want := tail(p), gateTailReference(p); got != want {
				t.Fatalf("tail = %q, want %q", got, want)
			}
		})
	}
}

func TestTailOfMissingLogIsEmpty(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "missing.log")
	if got, want := tail(p), gateTailReference(p); got != want || got != "" {
		t.Fatalf("tail = %q, reference %q; want both empty", got, want)
	}
}
