package binstale

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestWatchUntouchedFileReportsNoChange(t *testing.T) {
	p := filepath.Join(t.TempDir(), "mill")
	writeFile(t, p, "abc", time.Unix(1700000000, 0))
	w, err := New(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reason, changed, err := w.Changed(); changed || err != nil || reason != "" {
		t.Fatalf("got %q %v %v", reason, changed, err)
	}
}

func TestWatchChangedMtimeNamesPath(t *testing.T) {
	p := filepath.Join(t.TempDir(), "mill")
	writeFile(t, p, "abc", time.Unix(1700000000, 0))
	w, err := New(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	later := time.Unix(1700005000, 0)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	reason, changed, err := w.Changed()
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if !strings.Contains(reason, p) || !strings.Contains(reason, later.Format(time.RFC3339)) {
		t.Fatalf("reason %q", reason)
	}
}

func TestWatchReplacedByRenameReportsChange(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "mill")
	mt := time.Unix(1700000000, 0)
	writeFile(t, p, "abc", mt)
	w, err := New(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	n := filepath.Join(dir, "mill.new")
	writeFile(t, n, "xyz", mt)
	if err := os.Rename(n, p); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := w.Changed(); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
}

func TestWatchChangedSizeReportsChange(t *testing.T) {
	p := filepath.Join(t.TempDir(), "mill")
	mt := time.Unix(1700000000, 0)
	writeFile(t, p, "abc", mt)
	w, err := New(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, p, "abcdef", mt)
	if _, changed, err := w.Changed(); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
}

func TestWatchMissingFileIsNotAChange(t *testing.T) {
	p := filepath.Join(t.TempDir(), "mill")
	writeFile(t, p, "abc", time.Unix(1700000000, 0))
	w, err := New(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if reason, changed, err := w.Changed(); changed || err != nil || reason != "" {
		t.Fatalf("got %q %v %v", reason, changed, err)
	}
}

func TestWatchOtherStatErrorIsReturned(t *testing.T) {
	p := filepath.Join(t.TempDir(), "mill")
	writeFile(t, p, "abc", time.Unix(1700000000, 0))
	boom := errors.New("boom")
	fail := false
	stat := func(s string) (os.FileInfo, error) {
		if fail {
			return nil, boom
		}
		return os.Stat(s)
	}
	w, err := New(p, stat)
	if err != nil {
		t.Fatal(err)
	}
	fail = true
	if _, changed, err := w.Changed(); changed || !errors.Is(err, boom) {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
}

func TestWatchNewMissingFileFails(t *testing.T) {
	if _, err := New(filepath.Join(t.TempDir(), "none"), nil); err == nil {
		t.Fatal("expected error")
	}
}
