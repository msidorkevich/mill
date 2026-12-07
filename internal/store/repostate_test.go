package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestMergeCheckRecordsLatestTimePerRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)

	if at, ok, err := s.LastMergeCheck(ctx, "/repo/a"); err != nil || ok || !at.IsZero() {
		t.Fatalf("LastMergeCheck of unknown repo = %v, %v, %v; want not found", at, ok, err)
	}
	first := fixed.Add(time.Minute)
	second := fixed.Add(time.Hour)
	for _, r := range []struct {
		root string
		at   time.Time
	}{{"/repo/a", first}, {"/repo/b", first}, {"/repo/a", second}} {
		if err := s.RecordMergeCheck(ctx, r.root, r.at); err != nil {
			t.Fatalf("RecordMergeCheck: %v", err)
		}
	}
	for root, want := range map[string]time.Time{"/repo/a": second, "/repo/b": first} {
		if at, ok, err := s.LastMergeCheck(ctx, root); err != nil || !ok || !at.Equal(want) {
			t.Errorf("LastMergeCheck(%s) = %v, %v, %v; want %v", root, at, ok, err, want)
		}
	}
	// A merge check alone records no notes PR list.
	if _, _, ok, err := s.NotesPRs(ctx, "/repo/a"); err != nil || ok {
		t.Errorf("NotesPRs after only a merge check: ok = %v, err = %v; want not found", ok, err)
	}
}

func TestNotesPRsReplaceEarlierListPerRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)

	if prs, at, ok, err := s.NotesPRs(ctx, "/repo/a"); err != nil || ok || prs != nil || !at.IsZero() {
		t.Fatalf("NotesPRs of unknown repo = %v, %v, %v, %v; want not found", prs, at, ok, err)
	}
	one := NotesPR{Number: 1, Branch: "notes/one", URL: "https://example.test/pr/1", Title: "One"}
	two := NotesPR{Number: 2, Branch: "notes/two", URL: "https://example.test/pr/2", Title: "Two"}
	other := NotesPR{Number: 3, Branch: "notes/three", URL: "https://example.test/pr/3", Title: "Three"}
	later := fixed.Add(time.Hour)
	check := func(root string, want []NotesPR, wantAt time.Time) {
		t.Helper()
		prs, at, ok, err := s.NotesPRs(ctx, root)
		if err != nil || !ok || !slices.Equal(prs, want) || !at.Equal(wantAt) {
			t.Errorf("NotesPRs(%s) = %v, %v, %v, %v; want %v at %v", root, prs, at, ok, err, want, wantAt)
		}
	}
	set := func(root string, prs []NotesPR, at time.Time) {
		t.Helper()
		if err := s.SetNotesPRs(ctx, root, prs, at); err != nil {
			t.Fatalf("SetNotesPRs: %v", err)
		}
	}

	set("/repo/a", []NotesPR{one}, fixed)
	set("/repo/b", []NotesPR{other}, fixed)
	set("/repo/a", []NotesPR{two, one}, later)
	check("/repo/a", []NotesPR{two, one}, later)
	check("/repo/b", []NotesPR{other}, fixed)

	set("/repo/a", nil, later)
	check("/repo/a", nil, later)

	if _, ok, err := s.LastMergeCheck(ctx, "/repo/a"); err != nil || ok {
		t.Errorf("LastMergeCheck after only notes PRs: ok = %v, err = %v; want not found", ok, err)
	}
}

func TestMergeCheckAndNotesPRsWorkOnMigratedDatabase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:20])
	if err != nil {
		t.Fatalf("open at schema 20: %v", err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s := open(t, path)
	if err := s.RecordMergeCheck(ctx, "/repo/a", fixed); err != nil {
		t.Fatalf("RecordMergeCheck: %v", err)
	}
	if err := s.SetNotesPRs(ctx, "/repo/a", []NotesPR{{Number: 1}}, fixed); err != nil {
		t.Fatalf("SetNotesPRs: %v", err)
	}
	if at, ok, err := s.LastMergeCheck(ctx, "/repo/a"); err != nil || !ok || !at.Equal(fixed) {
		t.Fatalf("LastMergeCheck = %v, %v, %v; want %v", at, ok, err, fixed)
	}
}
