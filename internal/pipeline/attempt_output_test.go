package pipeline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/strx"
)

func TestAttemptIsFinishedWhenOutputCannotBeWritten(t *testing.T) {
	t.Parallel()
	used := budget.Usage{InputTokens: 100, OutputTokens: 7, CostUSD: 0.25}
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"}, used)},
	}, nil)
	e.task(t, "unwritable")
	// A directory where the output file goes makes writing it fail.
	if err := os.MkdirAll(filepath.Join(e.p.Paths.Runs, "unwritable", "a1", "implementer.output.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, err := e.p.Run(ctx, "unwritable")
	if !errors.Is(err, syscall.EISDIR) || !strings.Contains(err.Error(), "implementer.output.json") {
		t.Fatalf("Run error = %v, want the failed write of implementer.output.json", err)
	}
	atts, err := e.p.Store.Attempts(ctx, "unwritable")
	if err != nil {
		t.Fatal(err)
	}
	if len(atts) != 1 {
		t.Fatalf("attempts = %+v, want one", atts)
	}
	a := atts[0]
	if a.Status != string(runner.StatusOK) || a.EndedAt == nil || a.Usage != used {
		t.Fatalf("attempt = %+v, want it finished as ok with usage %+v", a, used)
	}
	if a.OutputPath != "" {
		t.Fatalf("output path = %q, but no output was written", a.OutputPath)
	}
}

func TestOneLineKeepsCharactersWhole(t *testing.T) {
	t.Parallel()
	for _, ch := range []string{"x", "é", "世", "😀"} {
		for pad := range 8 {
			// Text of every length around the limit, with the cut at every offset in a character.
			for n := 140; n < 170; n++ {
				in := strings.Repeat("a", pad)
				for len(in) < n {
					in += ch
				}
				got := strx.OneLineMax(in, 160)
				if !utf8.ValidString(got) {
					t.Fatalf("oneLine(%q) = %q, not valid UTF-8", in, got)
				}
				if len(in) <= 160 {
					if got != in {
						t.Fatalf("oneLine(%q) = %q, want it unchanged", in, got)
					}
					continue
				}
				body, cut := strings.CutSuffix(got, "...")
				if !cut || !strings.HasPrefix(in, body) || len(got) > 160 || len(got) <= 160-len(ch) {
					t.Fatalf("oneLine(%q) = %q (%d bytes), want its longest whole start within 160 bytes", in, got, len(got))
				}
			}
		}
	}
}
