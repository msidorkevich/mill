package runner

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner/testdata"
)

// fatalRecorder records the message of a failed helper call and ends the calling goroutine,
// as testing.T.Fatalf does, instead of failing the test.
type fatalRecorder struct {
	testing.TB
	msg string
}

func (f *fatalRecorder) Helper() {}

func (f *fatalRecorder) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// copyFailure runs testdata.Copy for name and returns the message it fails with, or "" if it
// does not fail.
func copyFailure(t *testing.T, name string) string {
	t.Helper()
	rec := &fatalRecorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		testdata.Copy(rec, name)
	}()
	<-done
	return rec.msg
}

func TestFixtureCopyHoldsTheEmbeddedContentAtAnAbsolutePath(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"two_results.jsonl", "codex/exec-with-schema.jsonl", "opencode/v2.4.1-edit.jsonl"} {
		path := testdata.Copy(t, name)
		if !filepath.IsAbs(path) {
			t.Errorf("%s: copy path %q is not absolute", name, path)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want, err := fs.ReadFile(testdata.FS, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: copy has %d bytes, want the embedded %d bytes", name, len(got), len(want))
		}
	}
}

func TestFixtureCopyFailsForUnknownName(t *testing.T) {
	t.Parallel()
	msg := copyFailure(t, "no-such-fixture.jsonl")
	if !strings.Contains(msg, `"no-such-fixture.jsonl"`) {
		t.Fatalf("unknown fixture failure = %q, want it to name the fixture", msg)
	}
}
