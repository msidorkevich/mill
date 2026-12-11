package gitx

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestGrepTreeSearchesTheRevisionForAFixedString(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := repo(t)
	before := mustRun(t, ctx, r, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(r, "a_test.go"), []byte("func TestNew(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	after, err := CommitAll(ctx, r, "add a test")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		rev, text string
		want      bool
	}{
		{before, "TestNew", false},
		{after, "TestNew", true},
		{after, "Test.ew", false},
		{after, "-e", false},
	} {
		if got, err := GrepTree(ctx, r, tc.rev, tc.text); err != nil || got != tc.want {
			t.Errorf("GrepTree(%s, %q) = %v, %v; want %v", tc.rev, tc.text, got, err, tc.want)
		}
	}
	if _, err := GrepTree(ctx, r, "0000000000000000000000000000000000000001", "x"); err == nil {
		t.Error("GrepTree of a missing revision succeeded")
	}
}
