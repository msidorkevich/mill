package store

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// claimStore opens a store whose claim liveness check reports the pids in dead as dead
// and every other pid as alive.
func claimStore(t *testing.T, dead map[int]bool, ids ...string) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), Options{
		Now:        func() time.Time { return fixed },
		ClaimAlive: func(c TaskClaim) (bool, error) { return !dead[c.PID], nil },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	for _, id := range ids {
		if err := s.CreateTask(context.Background(), spec(id)); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func wantBusy(t *testing.T, err error, task, doing string) {
	t.Helper()
	var be *BusyError
	if !errors.As(err, &be) {
		t.Fatalf("err = %v; want *BusyError", err)
	}
	if be.TaskID != task || be.Doing != doing {
		t.Fatalf("BusyError = %+v; want task %q doing %q", be, task, doing)
	}
	msg := be.Error()
	for _, w := range []string{task, doing, "retry"} {
		if !strings.Contains(msg, w) {
			t.Errorf("Error() = %q; want it to mention %q", msg, w)
		}
	}
}

func TestClaimTasksOnIdleTasksListsThemAsClaimed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a", "b")
	c := Claimer{Owner: "o1", PID: 101, Command: "run", Executable: "mill"}
	if err := s.ClaimTasks(ctx, c, []string{"a", "b"}); err != nil {
		t.Fatalf("ClaimTasks: %v", err)
	}
	got, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("ClaimedTasks = %+v; want a and b", got)
	}
	for _, id := range []string{"a", "b"} {
		cl := got[id]
		if cl.TaskID != id || cl.Owner != "o1" || cl.PID != 101 || cl.Command != "run" || !cl.ClaimedAt.Equal(fixed) {
			t.Errorf("claim on %s = %+v", id, cl)
		}
	}
}

func TestClaimTasksRefusesTaskWithRunningAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a")
	if err := s.SetTaskStatus(ctx, "a", TaskRunning, PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttempt(ctx, "a", 2, "implementer"); err != nil {
		t.Fatal(err)
	}
	err := s.ClaimTasks(ctx, Claimer{Owner: "o1", PID: 1}, []string{"a"})
	wantBusy(t, err, "a", "attempt 2 (implementer) running")
}

func TestClaimTasksRefusesRunningTaskWithoutAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a")
	if err := s.SetTaskStatus(ctx, "a", TaskRunning, PhaseGate, ""); err != nil {
		t.Fatal(err)
	}
	err := s.ClaimTasks(ctx, Claimer{Owner: "o1", PID: 1}, []string{"a"})
	wantBusy(t, err, "a", "running (gate)")
}

const recoverRemedy = "if no mill run is active, run `mill run <goal>` once to recover interrupted tasks"

// runningTaskHeldBy returns a store where task a is running at the gate phase and claimed
// by a holder with pid 101, whose liveness is judged by a hook that reports pid 101 dead
// when dead is true.
func runningTaskHeldBy(t *testing.T, dead bool) *Store {
	t.Helper()
	ctx := context.Background()
	s := claimStore(t, map[int]bool{101: dead}, "a")
	if err := s.ClaimTasks(ctx, Claimer{Owner: "o1", PID: 101, Command: "run"}, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "a", TaskRunning, PhaseGate, ""); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBusyErrorNamesRecoveryWhenRunningTaskHolderIsDead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := runningTaskHeldBy(t, true)
	err := s.ClaimTasks(ctx, Claimer{Owner: "o2", PID: 202, Command: "run"}, []string{"a"})
	wantBusy(t, err, "a", "running (gate)")
	if !strings.Contains(err.Error(), recoverRemedy) {
		t.Errorf("Error() = %q; want it to contain %q", err.Error(), recoverRemedy)
	}
}

func TestBusyErrorOmitsRecoveryWhenRunningTaskHolderIsAlive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := runningTaskHeldBy(t, false)
	err := s.ClaimTasks(ctx, Claimer{Owner: "o2", PID: 202, Command: "run"}, []string{"a"})
	wantBusy(t, err, "a", "running (gate)")
	if strings.Contains(err.Error(), "recover") {
		t.Errorf("Error() = %q; want no recovery remedy while the holder is alive", err.Error())
	}
}

func TestClaimTasksRefusesSecondOwnerInSameProcessUntilReleased(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a")
	first, second := NewClaimer("run"), NewClaimer("task run")
	if first.Owner == second.Owner || first.PID != os.Getpid() {
		t.Fatalf("NewClaimer owners %q, %q pid %d", first.Owner, second.Owner, first.PID)
	}
	if err := s.ClaimTasks(ctx, first, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	err := s.ClaimTasks(ctx, second, []string{"a"})
	wantBusy(t, err, "a", "claimed by mill run (pid "+strconv.Itoa(os.Getpid())+")")

	// Releasing as the second owner does not drop the first owner's claim.
	if err := s.ReleaseClaims(ctx, second, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimTasks(ctx, second, []string{"a"}); err == nil {
		t.Fatal("second claimer took the task after releasing a claim it did not hold")
	}
	if err := s.ReleaseClaims(ctx, first, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimTasks(ctx, second, []string{"a"}); err != nil {
		t.Fatalf("ClaimTasks after release: %v", err)
	}
	got, _ := s.ClaimedTasks(ctx)
	if got["a"].Owner != second.Owner {
		t.Errorf("claim on a = %+v; want owner %s", got["a"], second.Owner)
	}
}

func TestClaimTasksClaimsNoneWhenOneIsBusy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a", "b", "c")
	if err := s.SetTaskStatus(ctx, "b", TaskRunning, PhaseVerify, ""); err != nil {
		t.Fatal(err)
	}
	err := s.ClaimTasks(ctx, Claimer{Owner: "o1", PID: 1, Command: "run"}, []string{"a", "b", "c"})
	wantBusy(t, err, "b", "running (verify)")
	got, err := s.ClaimedTasks(ctx)
	if err != nil || len(got) != 0 {
		t.Fatalf("ClaimedTasks = %+v, %v; want none", got, err)
	}
}

func TestClaimTasksTakesOverClaimOfDeadProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, map[int]bool{200: true}, "a")
	if err := s.ClaimTasks(ctx, Claimer{Owner: "dead", PID: 200, Command: "run"}, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ClaimedTasks(ctx); len(got) != 0 {
		t.Errorf("ClaimedTasks lists a dead claim: %+v", got)
	}
	if err := s.ClaimTasks(ctx, Claimer{Owner: "live", PID: 300, Command: "task run"}, []string{"a"}); err != nil {
		t.Fatalf("ClaimTasks over a dead claim: %v", err)
	}
	got, _ := s.ClaimedTasks(ctx)
	if got["a"].Owner != "live" || got["a"].PID != 300 || got["a"].Command != "task run" {
		t.Errorf("claim on a = %+v; want owner live", got["a"])
	}
}

func TestRecoverInterruptedRemovesDeadClaimsAndKeepsLiveOnes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, map[int]bool{200: true}, "a", "b")
	if err := s.ClaimTasks(ctx, Claimer{Owner: "dead", PID: 200}, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimTasks(ctx, Claimer{Owner: "live", PID: 300}, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RecoverInterrupted(ctx, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB().QueryContext(ctx, `SELECT task_id, owner FROM task_claims ORDER BY task_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id, owner string
		if err := rows.Scan(&id, &owner); err != nil {
			t.Fatal(err)
		}
		got = append(got, id+":"+owner)
	}
	if strings.Join(got, ",") != "b:live" {
		t.Errorf("task_claims rows = %v; want [b:live]", got)
	}
}

func TestClaimTasksTakesOverClaimWhosePidNoLongerRunsMill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// The default liveness check: a live process that is not the claiming command.
	s := newStore(t)
	for _, id := range []string{"a", "b"} {
		if err := s.CreateTask(ctx, spec(id)); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid

	// A claim recorded by "mill run" whose pid now runs sleep: taken over.
	if err := s.ClaimTasks(ctx, Claimer{Owner: "reused", PID: pid, Command: "run", Executable: "mill"}, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimTasks(ctx, NewClaimer("run"), []string{"a"}); err != nil {
		t.Fatalf("ClaimTasks over a reused pid: %v", err)
	}

	// A claim whose pid still runs the recorded command: refused.
	if err := s.ClaimTasks(ctx, Claimer{Owner: "same", PID: pid, Command: "60", Executable: "sleep"}, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	err := s.ClaimTasks(ctx, NewClaimer("run"), []string{"b"})
	wantBusy(t, err, "b", "claimed by mill 60 (pid "+strconv.Itoa(pid)+")")
}

func TestRunsClaimerMatchesExecutableAndCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cmdline, exe, command string
		want                  bool
	}{
		{"/usr/local/bin/mill run --goal g1", "/usr/local/bin/mill", "run", true},
		{"mill task run g1/a", "mill", "task run", true},
		{"mill", "mill", "", true},
		{"/usr/bin/vim notes", "mill", "run", false},
		{"mill status", "mill", "run", false},
		{"millx run", "mill", "run", false},
	} {
		if got := runsClaimer(tc.cmdline, tc.exe, tc.command); got != tc.want {
			t.Errorf("runsClaimer(%q, %q, %q) = %v; want %v", tc.cmdline, tc.exe, tc.command, got, tc.want)
		}
	}
}

func TestMigrateFromV12OldClaimsReadWithEmptyActivity(t *testing.T) {
	// Serial: swaps the package-level migrations and LatestVersion that every Open reads.
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	saved := migrations
	migrations = saved[:12]
	LatestVersion = 12
	s, err := Open(ctx, path, Options{})
	migrations, LatestVersion = saved, len(saved)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO tasks (id, title, kind, spec, status, created_at, updated_at)
		VALUES ('t1', 'T', 'implement', 's', 'verified', '2026-01-01T00:00:00.000000000Z', '2026-01-01T00:00:00.000000000Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `INSERT INTO task_claims (task_id, owner, pid, command, executable, claimed_at)
		VALUES ('t1', 'o1', 101, 'run', 'mill', '2026-01-01T00:00:00.000000000Z')`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s2, err := Open(ctx, path, Options{ClaimAlive: func(TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if v, _ := s2.SchemaVersion(ctx); v != LatestVersion || v < 13 {
		t.Fatalf("schema = %d, want %d", v, LatestVersion)
	}
	var activity string
	var since *string
	if err := s2.DB().QueryRowContext(ctx, `SELECT activity, activity_since FROM task_claims WHERE task_id = 't1'`).
		Scan(&activity, &since); err != nil {
		t.Fatalf("new columns: %v", err)
	}
	if activity != "" || since != nil {
		t.Errorf("activity = %q, since = %v; want empty and NULL", activity, since)
	}
	got, err := s2.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cl := got["t1"]
	if cl.Owner != "o1" || cl.Activity != "" || !cl.ActivitySince.IsZero() || cl.ClaimedAt.IsZero() {
		t.Errorf("claim after upgrade = %+v", cl)
	}
}

func TestSetClaimActivityUpdatesHoldersClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a", "b")
	c := Claimer{Owner: "o1", PID: 101, Command: "run", Executable: "mill"}
	if err := s.ClaimTasks(ctx, c, []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetClaimActivity(ctx, c, "a", "merging"); err != nil {
		t.Fatalf("SetClaimActivity: %v", err)
	}
	got, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if a := got["a"]; a.Activity != "merging" || !a.ActivitySince.Equal(fixed) || !a.ClaimedAt.Equal(fixed) || a.Owner != "o1" {
		t.Errorf("claim on a = %+v; want activity merging since %v", a, fixed)
	}
	if b := got["b"]; b.Activity != "" || !b.ActivitySince.IsZero() {
		t.Errorf("claim on b = %+v; want no activity", b)
	}
}

func TestSetClaimActivityRefusesClaimHeldByAnotherClaimer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a", "b")
	holder := Claimer{Owner: "o1", PID: 101, Command: "run"}
	other := Claimer{Owner: "o2", PID: 202, Command: "task run"}
	if err := s.ClaimTasks(ctx, holder, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetClaimActivity(ctx, holder, "a", "gating"); err != nil {
		t.Fatal(err)
	}
	err := s.SetClaimActivity(ctx, other, "a", "stolen")
	if err == nil || !strings.Contains(err.Error(), "not held") {
		t.Fatalf("SetClaimActivity by another claimer: err = %v; want a not-held error", err)
	}
	if err := s.SetClaimActivity(ctx, holder, "b", "x"); err == nil || !strings.Contains(err.Error(), "not held") {
		t.Fatalf("SetClaimActivity on an unclaimed task: err = %v; want a not-held error", err)
	}
	got, _ := s.ClaimedTasks(ctx)
	if got["a"].Activity != "gating" || got["a"].Owner != "o1" {
		t.Errorf("claim on a = %+v; want o1 gating unchanged", got["a"])
	}
	if _, ok := got["b"]; ok {
		t.Errorf("unclaimed task b gained a claim: %+v", got["b"])
	}
}

func TestClaimTakenOverFromDeadProcessStartsWithoutActivity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, map[int]bool{200: true}, "a")
	dead := Claimer{Owner: "dead", PID: 200, Command: "run"}
	if err := s.ClaimTasks(ctx, dead, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetClaimActivity(ctx, dead, "a", "merging"); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimTasks(ctx, Claimer{Owner: "live", PID: 300, Command: "run"}, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.ClaimedTasks(ctx)
	if a := got["a"]; a.Owner != "live" || a.Activity != "" || !a.ActivitySince.IsZero() {
		t.Errorf("claim on a = %+v; want live owner with no activity", a)
	}
}

func TestLivenessPassRunsOnePSWhateverTheNumberOfClaims(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const n = 20
	pids := batchPSLivePIDs(t, n)
	h := &batchPSHook{cmds: map[int]string{}}
	var ids []string
	for i := 0; i < n; i++ {
		ids = append(ids, "t"+strconv.Itoa(i))
		h.cmds[pids[i]] = "mill run --goal g"
	}
	s := batchPSStore(t, h, ids...)
	for i, id := range ids {
		c := Claimer{Owner: "o" + strconv.Itoa(i), PID: pids[i], Command: "run", Executable: "mill"}
		if err := s.ClaimTasks(ctx, c, []string{id}); err != nil {
			t.Fatal(err)
		}
	}

	h.reset()
	got, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != n {
		t.Errorf("ClaimedTasks listed %d claims; want %d", len(got), n)
	}
	if calls := h.callList(); len(calls) != 1 || len(calls[0]) != n {
		t.Fatalf("ClaimedTasks ps calls = %v; want one call with %d pids", calls, n)
	}

	h.reset()
	err = s.ClaimTasks(ctx, NewClaimer("run"), ids)
	wantBusy(t, err, "t0", "claimed by mill run (pid "+strconv.Itoa(pids[0])+")")
	if calls := h.callList(); len(calls) != 1 || len(calls[0]) != n {
		t.Fatalf("ClaimTasks ps calls = %v; want one call with %d pids", calls, n)
	}

	h.reset()
	if _, _, err := s.RecoverInterrupted(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if calls := h.callList(); len(calls) != 1 || len(calls[0]) != n {
		t.Fatalf("RecoverInterrupted ps calls = %v; want one call with %d pids", calls, n)
	}

	for i := 0; i < n; i++ {
		h2 := GateHolder{TaskID: ids[i], Attempt: 1, PID: pids[i], Executable: "mill", Command: "run"}
		if _, err := s.AcquireGateSlot(ctx, h2, n+1, time.Millisecond, nil); err != nil {
			t.Fatal(err)
		}
	}
	h.reset()
	if _, err := s.AcquireGateSlot(ctx, GateHolder{TaskID: "t0", Attempt: 2, PID: os.Getpid()}, n+1, time.Millisecond, nil); err != nil {
		t.Fatal(err)
	}
	if calls := h.callList(); len(calls) != 1 || len(calls[0]) != n {
		t.Fatalf("AcquireGateSlot ps calls = %v; want one call with %d pids", calls, n)
	}
}

func TestLivenessClassifiesLiveDeadAndReusedPIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pids := batchPSLivePIDs(t, 3)
	live, reused, vanished := pids[0], pids[1], pids[2]
	dead := batchPSDeadPID(t)
	h := &batchPSHook{cmds: map[int]string{
		live:   "/usr/local/bin/mill run --goal g",
		reused: "/usr/bin/vim notes.txt",
		// vanished passes kill -0 but exits before ps lists it.
	}}
	s := batchPSStore(t, h, "live", "reused", "vanished", "dead")
	holders := map[string]int{"live": live, "reused": reused, "vanished": vanished, "dead": dead}
	for id, pid := range holders {
		c := Claimer{Owner: id, PID: pid, Command: "run", Executable: "/usr/local/bin/mill"}
		if err := s.ClaimTasks(ctx, c, []string{id}); err != nil {
			t.Fatal(err)
		}
	}

	h.reset()
	got, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["live"].PID != live {
		t.Errorf("ClaimedTasks = %v; want only the claim of live pid %d", got, live)
	}
	for _, call := range h.callList() {
		for _, p := range call {
			if p == dead {
				t.Errorf("gone pid %d was passed to ps: %v", dead, call)
			}
		}
	}

	// Taking over: the live claim is refused, the others are replaced.
	err = s.ClaimTasks(ctx, NewClaimer("run"), []string{"reused", "vanished", "dead", "live"})
	wantBusy(t, err, "live", "claimed by mill run (pid "+strconv.Itoa(live)+")")
	if err := s.ClaimTasks(ctx, NewClaimer("run"), []string{"reused", "vanished", "dead"}); err != nil {
		t.Fatalf("ClaimTasks over dead, vanished and reused pids: %v", err)
	}

	// Gate slots: only the live holder keeps its slot.
	for id, pid := range holders {
		gh := GateHolder{TaskID: id, Attempt: 1, PID: pid, Executable: "/usr/local/bin/mill", Command: "run"}
		if _, err := s.AcquireGateSlot(ctx, gh, 10, time.Millisecond, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AcquireGateSlot(ctx, GateHolder{TaskID: "live", Attempt: 2, PID: os.Getpid(), Executable: "me", Command: "gate"}, 2, time.Millisecond, nil); err != nil {
		t.Fatalf("AcquireGateSlot with max 2 and one live holder: %v", err)
	}
	rows, err := s.DB().QueryContext(ctx, `SELECT task_id, attempt FROM gate_slots ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var slots []string
	for rows.Next() {
		var id string
		var attempt int
		if err := rows.Scan(&id, &attempt); err != nil {
			t.Fatal(err)
		}
		slots = append(slots, id+"/"+strconv.Itoa(attempt))
	}
	if strings.Join(slots, ",") != "live/1,live/2" {
		t.Errorf("gate slots = %v; want [live/1 live/2]", slots)
	}
}

func TestLivenessPSFailureFailsClaimsAndGateSlots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pid := batchPSLivePIDs(t, 1)[0]
	h := &batchPSHook{cmds: map[int]string{pid: "mill run"}}
	s := batchPSStore(t, h, "a")
	if err := s.ClaimTasks(ctx, Claimer{Owner: "other", PID: pid, Command: "run", Executable: "mill"}, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcquireGateSlot(ctx, GateHolder{TaskID: "a", Attempt: 1, PID: pid, Executable: "mill", Command: "run"}, 5, time.Millisecond, nil); err != nil {
		t.Fatal(err)
	}
	h.err = errors.New("exit status 2: ps: broken")
	wantPSErr := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s succeeded; want a ps failure", what)
		}
		msg := err.Error()
		for _, w := range []string{"ps failed", strconv.Itoa(pid), "ps: broken"} {
			if !strings.Contains(msg, w) {
				t.Errorf("%s error %q; want it to mention %q", what, msg, w)
			}
		}
	}
	_, err := s.ClaimedTasks(ctx)
	wantPSErr("ClaimedTasks", err)
	wantPSErr("ClaimTasks", s.ClaimTasks(ctx, NewClaimer("run"), []string{"a"}))
	_, _, err = s.RecoverInterrupted(ctx, nil)
	wantPSErr("RecoverInterrupted", err)
	_, err = s.AcquireGateSlot(ctx, GateHolder{TaskID: "a", Attempt: 2, PID: os.Getpid()}, 5, time.Millisecond, nil)
	wantPSErr("AcquireGateSlot", err)

	// Nothing was taken over on the failed checks.
	h.err = nil
	got, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got["a"].Owner != "other" {
		t.Errorf("claim on a = %+v; want it still held by other", got["a"])
	}
}
