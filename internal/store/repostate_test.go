package store

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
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

func TestRepoIDIsCreatedOnceAndStable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)

	if id, ok, err := s.StoredRepoID(ctx, "/repo/a"); err != nil || ok || id != "" {
		t.Fatalf("StoredRepoID before RepoID = %q, %v, %v; want none", id, ok, err)
	}
	first, err := s.RepoID(ctx, "/repo/a")
	if err != nil {
		t.Fatalf("RepoID: %v", err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}$`).MatchString(first) {
		t.Fatalf("RepoID = %q, want 8 lowercase hex characters", first)
	}
	if again, err := s.RepoID(ctx, "/repo/a"); err != nil || again != first {
		t.Fatalf("second RepoID = %q, %v; want %q", again, err, first)
	}
	if id, ok, err := s.StoredRepoID(ctx, "/repo/a"); err != nil || !ok || id != first {
		t.Fatalf("StoredRepoID = %q, %v, %v; want %q", id, ok, err, first)
	}
	other, err := s.RepoID(ctx, "/repo/b")
	if err != nil {
		t.Fatalf("RepoID of another root: %v", err)
	}
	if other == first {
		t.Fatalf("RepoID of /repo/b = %q, the same as /repo/a", other)
	}
	if _, err := s.RepoID(ctx, ""); err == nil {
		t.Fatal("RepoID of an empty root: no error")
	}
}

func TestRepoIDKeepsOtherRepoStateAndIsSharedByConcurrentCallers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if err := s.RecordMergeCheck(ctx, "/repo/a", fixed); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 8)
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids[i], errs[i] = s.RepoID(ctx, "/repo/a")
		}()
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("RepoID call %d = %q, %v; want %q", i, ids[i], errs[i], ids[0])
		}
	}
	if at, ok, err := s.LastMergeCheck(ctx, "/repo/a"); err != nil || !ok || !at.Equal(fixed) {
		t.Fatalf("LastMergeCheck after RepoID = %v, %v, %v; want %v", at, ok, err, fixed)
	}
}

func TestRepoIDMigrationKeepsExistingRepoState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:26])
	if err != nil {
		t.Fatal(err)
	}
	if err := old.RecordMergeCheck(ctx, "/repo/a", fixed); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := openWith(ctx, path, migrations[:LatestVersion])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if at, ok, err := s.LastMergeCheck(ctx, "/repo/a"); err != nil || !ok || !at.Equal(fixed) {
		t.Fatalf("LastMergeCheck after migration = %v, %v, %v; want %v", at, ok, err, fixed)
	}
	if id, ok, err := s.StoredRepoID(ctx, "/repo/a"); err != nil || ok || id != "" {
		t.Fatalf("StoredRepoID after migration = %q, %v, %v; want none", id, ok, err)
	}
	if id, err := s.RepoID(ctx, "/repo/a"); err != nil || len(id) != 8 {
		t.Fatalf("RepoID after migration = %q, %v; want an 8-character id", id, err)
	}
}
