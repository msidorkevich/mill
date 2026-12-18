//go:build unix

package gate

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestGateSpareProcessesLeavesMatchingLeftoverRunning(t *testing.T) {
	t.Parallel()
	bin := grSleepBin(t)
	keepDir, killDir := t.TempDir(), t.TempDir()

	o := grOpts(t, grLeave(t, bin, keepDir, "spare-me")+"\n"+grLeave(t, bin, killDir, "other"))
	o.SpareProcesses = []*regexp.Regexp{regexp.MustCompile(`(?:^|\s)spare-me(?:\s|$)`)}
	r := Run(context.Background(), o)
	keep, kill := grPid(t, keepDir), grPid(t, killDir)
	c := r.Commands[0]
	if !r.Passed || c.Exit != 0 || c.Note != "" {
		t.Fatalf("result = %+v", r)
	}
	grWaitGone(t, kill)
	if !grAlive(keep) {
		t.Fatalf("spared process %d was stopped", keep)
	}
	if !slices.Equal(c.Leftover, []string{"sleep"}) {
		t.Fatalf("leftover = %q, want only the non-matching sleep", c.Leftover)
	}
	log := grLog(t, c)
	if n := strings.Count(log, "spared process(es)"); n != 1 || !strings.Contains(log, "mill: left 1 spared process(es) running (spare_processes): sleep\n") {
		t.Fatalf("log = %q, want one line naming the spared process", log)
	}
	if !strings.Contains(log, grLine) {
		t.Fatalf("log = %q, want the killed leftover line %q", log, grLine)
	}
}

func TestGateSpareProcessesOnlyMatchingLeftoverIsNotRecorded(t *testing.T) {
	t.Parallel()
	bin, dir := grSleepBin(t), t.TempDir()

	o := grOpts(t, grLeave(t, bin, dir, "spare-me"))
	o.SpareProcesses = []*regexp.Regexp{regexp.MustCompile(`spare-me`)}
	r := Run(context.Background(), o)
	pid := grPid(t, dir)
	c := r.Commands[0]
	if !r.Passed || c.Note != "" {
		t.Fatalf("result = %+v", r)
	}
	if !grAlive(pid) {
		t.Fatalf("spared process %d was stopped", pid)
	}
	if len(c.Leftover) != 0 {
		t.Fatalf("leftover = %q, want none", c.Leftover)
	}
	if log := grLog(t, c); log != "mill: left 1 spared process(es) running (spare_processes): sleep\n" || strings.Contains(log, "killed") {
		t.Fatalf("log = %q", log)
	}
}

func TestGateSpareProcessesNonMatchingLeftoverKilledAsBefore(t *testing.T) {
	t.Parallel()
	bin, dir := grSleepBin(t), t.TempDir()

	o := grOpts(t, grLeave(t, bin, dir, "other"))
	o.SpareProcesses = []*regexp.Regexp{regexp.MustCompile(`spare-me`)}
	r := Run(context.Background(), o)
	pid := grPid(t, dir)
	c := r.Commands[0]
	if !r.Passed || c.Note != "" {
		t.Fatalf("result = %+v", r)
	}
	grWaitGone(t, pid)
	if !slices.Equal(c.Leftover, []string{"sleep"}) {
		t.Fatalf("leftover = %q, want [sleep]", c.Leftover)
	}
	if got := grLog(t, c); got != grLine {
		t.Fatalf("log = %q, want %q", got, grLine)
	}
}
