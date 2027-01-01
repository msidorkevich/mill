package store

import (
	"context"
	"strings"
	"testing"
)

func TestBaseRerunReturnsNewestEventOfRootAndHead(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	first := BaseRerunData{Root: "/repo/a", Branch: "master", HeadSHA: "aaa", RunURL: "https://ci/run/1", Checks: []BaseCICheck{}}
	second := BaseRerunData{Root: "/repo/a", Branch: "master", HeadSHA: "aaa", RunURL: "https://ci/run/2",
		Checks: []BaseCICheck{{Name: "test", URL: "https://ci/check", Named: true, Tests: []BaseCITest{{Pkg: "./internal/x", Name: "TestX"}}}}}
	for _, d := range []BaseRerunData{first, second} {
		if _, err := s.AppendEvent(ctx, "base-rerun", "", "", d); err != nil {
			t.Fatal(err)
		}
	}
	got, ok, err := s.BaseRerun(ctx, "/repo/a", "aaa")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("BaseRerun reported none; want the newest base-rerun event")
	}
	if got.RunURL != "https://ci/run/2" || got.Branch != "master" || got.Root != "/repo/a" || got.HeadSHA != "aaa" {
		t.Errorf("BaseRerun = %+v; want the second event", got)
	}
	if len(got.Checks) != 1 || got.Checks[0].URL != "https://ci/check" || got.Checks[0].Tests[0].Name != "TestX" {
		t.Errorf("BaseRerun checks = %+v; want the failing check with its URL and tests", got.Checks)
	}
}

func TestBaseRerunReportsNoneForOtherRootOrHead(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.AppendEvent(ctx, "base-rerun", "", "", BaseRerunData{Root: "/repo/a", HeadSHA: "aaa", RunURL: "u"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ root, head string }{{"/repo/b", "aaa"}, {"/repo/a", "bbb"}, {"/repo/a", "aa"}} {
		if _, ok, err := s.BaseRerun(ctx, c.root, c.head); err != nil || ok {
			t.Errorf("BaseRerun(%s, %s) = ok %t, err %v; want none", c.root, c.head, ok, err)
		}
	}
	if _, ok, err := s.BaseRerun(ctx, "/repo/a", "aaa"); err != nil || !ok {
		t.Errorf("BaseRerun(/repo/a, aaa) = ok %t, err %v; want the event", ok, err)
	}
}

func TestBaseRerunFailedReturnsNewestEventOfRootAndHead(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.AppendEvent(ctx, "base-rerun-failed", "", "", BaseRerunFailedData{Root: "/repo/a", Branch: "master", HeadSHA: "aaa",
		Tests: []BaseCITest{}, Goals: []string{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "base-rerun-failed", "", "", BaseRerunFailedData{Root: "/repo/a", Branch: "master", HeadSHA: "aaa",
		Tests: []BaseCITest{{Pkg: "./internal/x", Name: "TestX"}}, Goals: []string{"g1"}}); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.BaseRerunFailed(ctx, "/repo/a", "aaa")
	if err != nil || !ok {
		t.Fatalf("BaseRerunFailed = ok %t, err %v; want the newest event", ok, err)
	}
	if len(got.Tests) != 1 || got.Tests[0].Name != "TestX" || len(got.Goals) != 1 || got.Goals[0] != "g1" {
		t.Errorf("BaseRerunFailed = %+v; want the second event's tests and goals", got)
	}
	if _, ok, err := s.BaseRerunFailed(ctx, "/repo/b", "aaa"); err != nil || ok {
		t.Errorf("BaseRerunFailed for another root = ok %t, err %v; want none", ok, err)
	}
	if _, ok, err := s.BaseRerunFailed(ctx, "/repo/a", "bbb"); err != nil || ok {
		t.Errorf("BaseRerunFailed for another head = ok %t, err %v; want none", ok, err)
	}
}

func TestBaseRerunUnreadableDataNamesEvent(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.AppendEvent(ctx, "base-rerun", "", "", map[string]any{"root": "/repo/a", "head_sha": "aaa", "checks": "not a list"}); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.BaseRerun(ctx, "/repo/a", "aaa")
	if err == nil || !strings.Contains(err.Error(), "base-rerun") {
		t.Errorf("BaseRerun with unreadable data = %v; want an error naming the base-rerun event", err)
	}
}

func TestBaseRerunFailedUnreadableDataNamesEvent(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ctx := context.Background()
	if _, err := s.AppendEvent(ctx, "base-rerun-failed", "", "", map[string]any{"root": "/repo/a", "head_sha": "aaa", "tests": 7}); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.BaseRerunFailed(ctx, "/repo/a", "aaa")
	if err == nil || !strings.Contains(err.Error(), "base-rerun-failed") {
		t.Errorf("BaseRerunFailed with unreadable data = %v; want an error naming the base-rerun-failed event", err)
	}
}
