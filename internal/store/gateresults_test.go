package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func gateReuseStore(t *testing.T) *Store {
	t.Helper()
	return open(t, filepath.Join(t.TempDir(), "mill.db"))
}

func TestGateReuseRecordedPassIsFoundForSameTreeAndChecks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := gateReuseStore(t)
	fp := GateFingerprint("make check", []string{"go test ./b", "go test ./a"}, nil, nil)
	if err := s.RecordGatePass(ctx, "tree1", fp, "G-1/a", []byte(`{"passed":true}`)); err != nil {
		t.Fatalf("RecordGatePass: %v", err)
	}
	r, ok, err := s.PassedGate(ctx, "tree1", GateFingerprint("make check", []string{"go test ./a", "go test ./b"}, nil, nil))
	if err != nil || !ok {
		t.Fatalf("PassedGate = %v, %v; want a hit (checks in another order)", ok, err)
	}
	if r.TaskID != "G-1/a" || string(r.Result) != `{"passed":true}` || !r.PassedAt.Equal(fixed) || r.TreeSHA != "tree1" {
		t.Fatalf("PassedGate = %+v", r)
	}
}

func TestGateReuseMissesOnOtherTreeOrChangedChecks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := gateReuseStore(t)
	fp := GateFingerprint("make check", []string{"go test ./a"}, nil, nil)
	if err := s.RecordGatePass(ctx, "tree1", fp, "G-1/a", []byte(`{"passed":true}`)); err != nil {
		t.Fatalf("RecordGatePass: %v", err)
	}
	for name, k := range map[string][2]string{
		"other tree":      {"tree2", fp},
		"other check_cmd": {"tree1", GateFingerprint("make test", []string{"go test ./a"}, nil, nil)},
		"changed check":   {"tree1", GateFingerprint("make check", []string{"go test ./b"}, nil, nil)},
		"added check":     {"tree1", GateFingerprint("make check", []string{"go test ./a", "go vet ./..."}, nil, nil)},
		"dropped check":   {"tree1", GateFingerprint("make check", nil, nil, nil)},
	} {
		if _, ok, err := s.PassedGate(ctx, k[0], k[1]); err != nil || ok {
			t.Errorf("%s: PassedGate = %v, %v; want a miss", name, ok, err)
		}
	}
}

func TestGateReuseFingerprintSeparatesCheckCmdFromChecks(t *testing.T) {
	t.Parallel()
	if GateFingerprint("a", []string{"b"}, nil, nil) == GateFingerprint("", []string{"a", "b"}, nil, nil) {
		t.Fatal("check_cmd a + check b fingerprints like no check_cmd + checks a, b")
	}
	if GateFingerprint("x", []string{"a", " "}, nil, nil) != GateFingerprint("x", []string{"a"}, nil, nil) {
		t.Fatal("a blank check changed the fingerprint")
	}
}

func TestGateReuseRecordRequiresTreeAndFingerprint(t *testing.T) {
	t.Parallel()
	s := gateReuseStore(t)
	if err := s.RecordGatePass(context.Background(), "", "fp", "G-1/a", nil); err == nil {
		t.Fatal("RecordGatePass without a tree succeeded")
	}
}

func TestGateReuseMissesOnOtherGateEnvOrTestReports(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := gateReuseStore(t)
	fp := GateFingerprint("make check", nil, []string{"A=1"}, []string{"x/*.xml"})
	if err := s.RecordGatePass(ctx, "tree1", fp, "G-1/a", nil); err != nil {
		t.Fatalf("RecordGatePass: %v", err)
	}
	if _, ok, err := s.PassedGate(ctx, "tree1", fp); err != nil || !ok {
		t.Fatalf("PassedGate with the same inputs = %v, %v; want a hit", ok, err)
	}
	for name, other := range map[string]string{
		"other gate_env":     GateFingerprint("make check", nil, []string{"A=2"}, []string{"x/*.xml"}),
		"other test_reports": GateFingerprint("make check", nil, []string{"A=1"}, []string{"y/*.xml"}),
	} {
		if _, ok, err := s.PassedGate(ctx, "tree1", other); err != nil || ok {
			t.Errorf("%s: PassedGate = %v, %v; want a miss", name, ok, err)
		}
	}
}

func TestGateFingerprintIgnoresOrderOfEnvAndReportsButNotMembership(t *testing.T) {
	t.Parallel()
	base := GateFingerprint("c", nil, []string{"A=1", "B=2"}, []string{"x/*.xml", "y/*.xml"})
	if got := GateFingerprint("c", nil, []string{"B=2", "A=1", " "}, []string{"y/*.xml", "x/*.xml"}); got != base {
		t.Error("reordering gate_env or test_reports (or adding blanks) changed the fingerprint")
	}
	for name, got := range map[string]string{
		"env added":      GateFingerprint("c", nil, []string{"A=1", "B=2", "C=3"}, []string{"x/*.xml", "y/*.xml"}),
		"env removed":    GateFingerprint("c", nil, []string{"A=1"}, []string{"x/*.xml", "y/*.xml"}),
		"reports added":  GateFingerprint("c", nil, []string{"A=1", "B=2"}, []string{"x/*.xml", "y/*.xml", "z/*.xml"}),
		"reports gone":   GateFingerprint("c", nil, []string{"A=1", "B=2"}, nil),
		"env as reports": GateFingerprint("c", nil, nil, []string{"A=1", "B=2", "x/*.xml", "y/*.xml"}),
	} {
		if got == base {
			t.Errorf("%s: fingerprint did not change", name)
		}
	}
}

func TestGateReuseExpiresAfterSevenDays(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := fixed
	s, err := Open(ctx, filepath.Join(t.TempDir(), "mill.db"), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	fp := GateFingerprint("make check", nil, nil, nil)
	if err := s.RecordGatePass(ctx, "tree1", fp, "G-1/a", nil); err != nil {
		t.Fatalf("RecordGatePass: %v", err)
	}
	now = fixed.Add(6 * 24 * time.Hour)
	if _, ok, err := s.PassedGate(ctx, "tree1", fp); err != nil || !ok {
		t.Fatalf("pass 6 days old: PassedGate = %v, %v; want a hit", ok, err)
	}
	now = fixed.Add(7*24*time.Hour + time.Second)
	if _, ok, err := s.PassedGate(ctx, "tree1", fp); err != nil || ok {
		t.Fatalf("pass 7 days + 1s old: PassedGate = %v, %v; want a miss", ok, err)
	}
}
