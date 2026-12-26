package needs

import "testing"

func TestMergeOrderWaitNamesUnlandedParentPR(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	f.publish("g1/a", "main", "https://github.com/o/r/pull/11")
	f.publish("g1/b", "review/g1/a", "https://github.com/o/r/pull/12")
	f.safe("g1/b")

	got, err := MergeOrderWait(f.ctx, f.s, "g1/b")
	if err != nil || got != "#11" {
		t.Fatalf("MergeOrderWait(b) = %q, %v; want #11", got, err)
	}
	items := nmcMerges(nmcCompute(f, false))
	if l := items["g1/b"].CILabel; l != "ci-green, waits for #11 (merge order)" {
		t.Errorf("stacked ci-green CILabel = %q", l)
	}
	if got, err := MergeOrderWait(f.ctx, f.s, "g1/a"); err != nil || got != "" {
		t.Errorf("MergeOrderWait(a) = %q, %v; want empty", got, err)
	}
}

func TestMergeOrderWaitEmptyWhenUnstacked(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	f.publish("g1/a", "main", "https://github.com/o/r/pull/11")
	f.publish("g1/b", "main", "https://github.com/o/r/pull/12")
	f.safe("g1/b")

	if got, err := MergeOrderWait(f.ctx, f.s, "g1/b"); err != nil || got != "" {
		t.Fatalf("MergeOrderWait = %q, %v; want empty", got, err)
	}
	if l := nmcMerges(nmcCompute(f, false))["g1/b"].CILabel; l != "ci-green" {
		t.Errorf("unstacked ci-green CILabel = %q, want ci-green", l)
	}
}

func TestMergeOrderWaitEmptyWhenParentLanded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	f.publish("g1/a", "main", "https://github.com/o/r/pull/11")
	f.publish("g1/b", "review/g1/a", "https://github.com/o/r/pull/12")
	f.safe("g1/b")
	f.status("g1/a", "landed")

	if got, err := MergeOrderWait(f.ctx, f.s, "g1/b"); err != nil || got != "" {
		t.Fatalf("MergeOrderWait = %q, %v; want empty", got, err)
	}
	if l := nmcMerges(nmcCompute(f, false))["g1/b"].CILabel; l != "ci-green" {
		t.Errorf("CILabel = %q, want ci-green", l)
	}
}

func TestMergeOrderWaitEmptyWhenParentHasNoPR(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	f.publish("g1/a", "main", "")
	f.publish("g1/b", "review/g1/a", "https://github.com/o/r/pull/12")
	if got, err := MergeOrderWait(f.ctx, f.s, "g1/b"); err != nil || got != "" {
		t.Fatalf("MergeOrderWait = %q, %v; want empty", got, err)
	}
}

func TestCIGreenLabel(t *testing.T) {
	t.Parallel()
	if got := CIGreenLabel(""); got != "ci-green" {
		t.Errorf("CIGreenLabel(\"\") = %q", got)
	}
	if got := CIGreenLabel("#7"); got != "ci-green, waits for #7 (merge order)" {
		t.Errorf("CIGreenLabel(#7) = %q", got)
	}
}
