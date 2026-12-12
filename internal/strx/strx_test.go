package strx

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestOneLineCollapsesWhitespace(t *testing.T) {
	for in, want := range map[string]string{
		"":                      "",
		"  \n\t ":               "",
		"one":                   "one",
		" a  b\n\nc\td \r\n":    "a b c d",
		"already one line here": "already one line here",
	} {
		if got := OneLine(in); got != want {
			t.Errorf("OneLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOneLineMaxCutsAtCharacterBoundary(t *testing.T) {
	if got := OneLineMax("a\n b", 10); got != "a b" {
		t.Errorf("OneLineMax of a short text = %q, want %q", got, "a b")
	}
	if got := OneLineMax(strings.Repeat("a", 10), 10); got != strings.Repeat("a", 10) {
		t.Errorf("OneLineMax of a text of exactly n bytes = %q, want it unchanged", got)
	}
	if got, want := OneLineMax(strings.Repeat("a", 11), 10), "aaaaaaa..."; got != want {
		t.Errorf("OneLineMax of 11 bytes = %q, want %q", got, want)
	}
	for _, ch := range []string{"é", "世", "😀"} {
		for pad := range 4 {
			in := strings.Repeat("a", pad) + strings.Repeat(ch, 10)
			got := OneLineMax(in, 12)
			if !utf8.ValidString(got) {
				t.Fatalf("OneLineMax(%q, 12) = %q, not valid UTF-8", in, got)
			}
			body, cut := strings.CutSuffix(got, "...")
			if !cut || !strings.HasPrefix(in, body) || len(got) > 12 || len(got) <= 12-len(ch) {
				t.Fatalf("OneLineMax(%q, 12) = %q (%d bytes), want its longest whole start within 12 bytes", in, got, len(got))
			}
		}
	}
}

func TestShortCutsLongSHAAndKeepsShortOne(t *testing.T) {
	sha := "0123456789abcdef0123456789abcdef01234567"
	if got := Short(sha); got != "01234567" {
		t.Errorf("Short = %q, want 8 characters", got)
	}
	if got := Short("abc"); got != "abc" {
		t.Errorf("Short of a short sha = %q, want it unchanged", got)
	}
	if got := Short(""); got != "" {
		t.Errorf("Short of an empty sha = %q, want it empty", got)
	}
	for _, n := range []int{7, 10, 12} {
		if got := ShortN(sha, n); got != sha[:n] {
			t.Errorf("ShortN(sha, %d) = %q, want %q", n, got, sha[:n])
		}
	}
	if got := ShortN("abcdef", 10); got != "abcdef" {
		t.Errorf("ShortN of a shorter sha = %q, want it unchanged", got)
	}
}

func TestNonEmptyDropsBlankCommands(t *testing.T) {
	got := NonEmpty([]string{"", "make test", "  ", "\t\n", "go vet ./..."})
	if want := []string{"make test", "go vet ./..."}; !reflect.DeepEqual(got, want) {
		t.Errorf("NonEmpty = %q, want %q", got, want)
	}
	if got := NonEmpty([]string{" ", ""}); got != nil {
		t.Errorf("NonEmpty of blanks = %q, want nil", got)
	}
}
