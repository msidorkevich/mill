package needs

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// needsBaseConflictCompute computes the items of f with a fake BaseConflicts func.
func needsBaseConflictCompute(f *fixture, fn func(ctx context.Context, id string) ([]string, error)) ([]Item, error) {
	f.t.Helper()
	return Compute(f.ctx, f.s, Options{Base: "main", AutoPublish: true, BaseConflicts: fn})
}

func TestNeedsBaseConflictNamesFilesAndKeepCommand(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	f.safe("g1/a")
	got, err := needsBaseConflictCompute(f, func(context.Context, string) ([]string, error) {
		return []string{"a.txt", "b.txt"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Kind != KindMerge {
		t.Fatalf("Compute = %+v, want one merge item", got)
	}
	if want := "conflicts with main in a.txt, b.txt; rebase it"; got[0].What != want {
		t.Errorf("What = %q, want %q", got[0].What, want)
	}
	if got[0].Command != "mill keep" {
		t.Errorf("Command = %q, want mill keep", got[0].Command)
	}
}

func TestNeedsBaseConflictKeepsCIFixerNote(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	f.safe("g1/a")
	fixNothingEvent(f, "ci-fix-nothing", fixNothingSeq(f))
	got, err := needsBaseConflictCompute(f, func(context.Context, string) ([]string, error) {
		return []string{"a.txt"}, nil
	})
	if err != nil || len(got) != 1 {
		t.Fatalf("Compute = %+v, %v", got, err)
	}
	if !strings.HasPrefix(got[0].What, "conflicts with main in a.txt; rebase it") || !strings.Contains(got[0].What, fixNothingNote) {
		t.Errorf("What = %q, want the conflict and the CI fixer note", got[0].What)
	}
}

func TestNeedsBaseConflictLeavesItemUnchangedWithoutConflict(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	f.safe("g1/a")
	want, err := needsBaseConflictCompute(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, fn := range map[string]func(context.Context, string) ([]string, error){
		"no files": func(context.Context, string) ([]string, error) { return nil, nil },
	} {
		got, err := needsBaseConflictCompute(f, fn)
		if err != nil || len(got) != 1 || got[0].What != want[0].What || got[0].Command != want[0].Command {
			t.Errorf("%s: Compute = %+v, %v, want %+v", name, got, err, want)
		}
	}
	if len(want) != 1 || strings.Contains(want[0].What, "conflicts") || want[0].Command == "mill keep" {
		t.Errorf("nil func: Compute = %+v", want)
	}
}

func TestNeedsBaseConflictErrorNamesTask(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	f.safe("g1/a")
	_, err := needsBaseConflictCompute(f, func(context.Context, string) ([]string, error) {
		return nil, errors.New("boom")
	})
	if err == nil || !strings.Contains(err.Error(), "g1/a") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want one naming g1/a and boom", err)
	}
}
