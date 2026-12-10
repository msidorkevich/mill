package store

import (
	"context"
	"strings"
	"testing"
)

// fixerReturnDeadPID is the pid of the killed fixer; claimStore treats it as dead.
const fixerReturnDeadPID = 200

// fixerReturnApproved creates task id verified and approved, with a branch whose published
// commit is pub, and puts it in status (verified or published).
func fixerReturnApproved(t *testing.T, s *Store, id, status, pub string) {
	t.Helper()
	verifiedTask(t, s, id)
	approve(t, s, id, 1)
	if err := s.SaveBranch(context.Background(), Branch{TaskID: id, Name: "mill/" + id, Base: "main",
		HeadSHA: "head-" + id, PublishedRef: "review/" + id, PublishedSHA: pub}); err != nil {
		t.Fatal(err)
	}
	storeSeedStatus(t, s, id, status)
}

// fixerReturnKilled starts a fixer run on id under a claim of the dead pid, as a fixer killed
// while it ran leaves it.
func fixerReturnKilled(t *testing.T, s *Store, id string) {
	t.Helper()
	fixerReturnKilledAs(t, s, id, OriginKeepFix)
}

// fixerReturnKilledAs is fixerReturnKilled for the fixer whose attempts have origin.
func fixerReturnKilledAs(t *testing.T, s *Store, id, origin string) {
	t.Helper()
	ctx := context.Background()
	if err := s.ClaimTasks(ctx, Claimer{Owner: id + "-owner", PID: fixerReturnDeadPID, Command: "keep"}, []string{id}); err != nil {
		t.Fatal(err)
	}
	if err := s.StartRun(ctx, id, PhasePrepare, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttemptOrigin(ctx, id, 2, RoleImplementer, origin); err != nil {
		t.Fatal(err)
	}
}

func fixerReturnGet(t *testing.T, s *Store, id string) Task {
	t.Helper()
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestFixerRunRecordsReturnStatusOfPublishedAndVerifiedTasks(t *testing.T) {
	t.Parallel()
	s := claimStore(t, map[int]bool{fixerReturnDeadPID: true})
	fixerReturnApproved(t, s, "pub", TaskPublished, "sha-pub")
	fixerReturnApproved(t, s, "ver", TaskVerified, "")
	fixerReturnKilled(t, s, "pub")
	fixerReturnKilled(t, s, "ver")
	for id, want := range map[string]string{"pub": TaskPublished, "ver": TaskVerified} {
		if tk := fixerReturnGet(t, s, id); tk.Status != TaskRunning || tk.ReturnStatus != want || !tk.Approved {
			t.Errorf("%s = %s return_status=%q approved=%v; want running, %s, approved", id, tk.Status, tk.ReturnStatus, tk.Approved, want)
		}
	}
}

func TestRecoverInterruptedRestoresFixerReturnStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, map[int]bool{fixerReturnDeadPID: true})
	fixerReturnApproved(t, s, "pub", TaskPublished, "sha-pub")
	fixerReturnApproved(t, s, "ver", TaskVerified, "")
	fixerReturnKilled(t, s, "pub")
	fixerReturnKilled(t, s, "ver")

	tasks, attempts, err := s.RecoverInterrupted(ctx, nil)
	if err != nil || tasks != 2 || attempts != 2 {
		t.Fatalf("RecoverInterrupted = %d, %d, %v; want 2, 2, nil", tasks, attempts, err)
	}
	for id, want := range map[string]string{"pub": TaskPublished, "ver": TaskVerified} {
		tk := fixerReturnGet(t, s, id)
		if tk.Status != want || tk.ReturnStatus != "" {
			t.Errorf("%s = %s return_status=%q; want %s with none", id, tk.Status, tk.ReturnStatus, want)
		}
		assertApproved(t, s, id, 1)
		evs := eventsOfKind(t, s, id, "task-recovered")
		if len(evs) != 1 || evs[0]["status"] != want {
			t.Errorf("%s task-recovered events = %+v; want one with status %s", id, evs, want)
		}
	}
	br, err := s.GetBranch(ctx, "pub")
	if err != nil {
		t.Fatal(err)
	}
	if br.PublishedSHA != "sha-pub" || br.PublishedRef != "review/pub" || br.HeadSHA != "head-pub" {
		t.Errorf("branch of pub = %+v; want its published commit and head unchanged", br)
	}
	if claims, err := s.ClaimedTasks(ctx); err != nil || len(claims) != 0 {
		t.Errorf("claims = %v, %v; want the dead fixer's claims gone", claims, err)
	}
}

func TestRecoverInterruptedRestoresCIFixerReturnStatusKeepingApproval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, map[int]bool{fixerReturnDeadPID: true})
	fixerReturnApproved(t, s, "pub", TaskPublished, "sha-pub")
	fixerReturnApproved(t, s, "ver", TaskVerified, "")
	fixerReturnKilledAs(t, s, "pub", OriginKeepCIFix)
	fixerReturnKilledAs(t, s, "ver", OriginKeepCIFix)
	for id, want := range map[string]string{"pub": TaskPublished, "ver": TaskVerified} {
		if tk := fixerReturnGet(t, s, id); tk.Status != TaskRunning || tk.ReturnStatus != want || !tk.Approved {
			t.Errorf("%s while the CI fixer runs = %s return_status=%q approved=%v; want running, %s, approved", id, tk.Status, tk.ReturnStatus, tk.Approved, want)
		}
	}

	if _, _, err := s.RecoverInterrupted(ctx, nil); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"pub": TaskPublished, "ver": TaskVerified} {
		if tk := fixerReturnGet(t, s, id); tk.Status != want || tk.ReturnStatus != "" {
			t.Errorf("%s = %s return_status=%q; want %s with none", id, tk.Status, tk.ReturnStatus, want)
		}
		assertApproved(t, s, id, 1)
	}
	br, err := s.GetBranch(ctx, "pub")
	if err != nil {
		t.Fatal(err)
	}
	if br.PublishedSHA != "sha-pub" {
		t.Errorf("published commit of pub = %q; want sha-pub unchanged", br.PublishedSHA)
	}
}

func TestRecoverInterruptedSendsRunWithoutReturnStatusToPending(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, map[int]bool{fixerReturnDeadPID: true})
	fixerReturnApproved(t, s, "plain", TaskVerified, "")
	// Not a fixer: the run records no status to return to.
	if err := s.StartRun(ctx, "plain", PhasePrepare, false); err != nil {
		t.Fatal(err)
	}
	if tk := fixerReturnGet(t, s, "plain"); tk.Status != TaskRunning || tk.ReturnStatus != "" {
		t.Fatalf("plain = %s return_status=%q; want running with none", tk.Status, tk.ReturnStatus)
	}
	if _, _, err := s.RecoverInterrupted(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if tk := fixerReturnGet(t, s, "plain"); tk.Status != TaskPending {
		t.Errorf("plain = %s; want pending", tk.Status)
	}
	assertCleared(t, s, "plain")
}

func TestFixerRunEndClearsReturnStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil)
	for _, end := range []string{TaskVerified, TaskBlocked, TaskFailed, TaskPending} {
		fixerReturnApproved(t, s, end, TaskPublished, "sha")
		if err := s.StartRun(ctx, end, PhasePrepare, true); err != nil {
			t.Fatal(err)
		}
		if err := s.EndFixerRun(ctx, end, end, "", "fixer ended"); err != nil {
			t.Fatal(err)
		}
		tk := fixerReturnGet(t, s, end)
		if tk.Status != end || tk.ReturnStatus != "" {
			t.Errorf("ended %s: task = %s return_status=%q; want %s with none", end, tk.Status, tk.ReturnStatus, end)
		}
		// Only the keeper settles the approval of a fixer that got the task verified.
		if wantApproved := end == TaskVerified; tk.Approved != wantApproved {
			t.Errorf("ended %s: approved = %v, want %v", end, tk.Approved, wantApproved)
		}
	}
}

func TestRunStartClearsReturnStatusLeftByFixer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil)
	fixerReturnApproved(t, s, "t", TaskPublished, "sha")
	if err := s.StartRun(ctx, "t", PhasePrepare, true); err != nil {
		t.Fatal(err)
	}
	// Changes requested during the fixer run end it outside EndFixerRun.
	if err := s.RequestChanges(ctx, "t", 2, []any{}, "merge check"); err != nil {
		t.Fatal(err)
	}
	if err := s.StartRun(ctx, "t", PhasePrepare, false); err != nil {
		t.Fatal(err)
	}
	if tk := fixerReturnGet(t, s, "t"); tk.Status != TaskRunning || tk.ReturnStatus != "" {
		t.Errorf("t = %s return_status=%q; want running with none", tk.Status, tk.ReturnStatus)
	}
}

func TestFixerRunRefusedLeavesReturnStatusUnset(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil)
	fixerReturnApproved(t, s, "t", TaskPublished, "sha")
	storeSeedStatus(t, s, "t", TaskLanded)
	err := s.StartRun(ctx, "t", PhasePrepare, true)
	if err == nil || !strings.Contains(err.Error(), "not an allowed transition") {
		t.Fatalf("StartRun on a landed task = %v; want a refused transition", err)
	}
	if tk := fixerReturnGet(t, s, "t"); tk.Status != TaskLanded || tk.ReturnStatus != "" {
		t.Errorf("t = %s return_status=%q; want landed with none", tk.Status, tk.ReturnStatus)
	}
}

func TestRecoverInterruptedLeavesHeldDescendantReturnStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, map[int]bool{fixerReturnDeadPID: true})
	fixerReturnApproved(t, s, "p", TaskVerified, "")
	fixerReturnApproved(t, s, "c", TaskPublished, "sha-c")
	addDep(t, s, "c", "p")
	if _, err := s.RejectTask(ctx, Claimer{Owner: "op", PID: 1, Command: "review"}, "p", "wrong approach"); err != nil {
		t.Fatal(err)
	}
	want := fixerReturnGet(t, s, "c")
	if want.Status != TaskBlocked || want.HeldBy != "p" || want.ReturnStatus != TaskPublished {
		t.Fatalf("c after reject = %s held_by=%q return_status=%q; want blocked, held by p, published", want.Status, want.HeldBy, want.ReturnStatus)
	}
	if _, _, err := s.RecoverInterrupted(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := fixerReturnGet(t, s, "c"); got.Status != TaskBlocked || got.HeldBy != "p" || got.ReturnStatus != TaskPublished {
		t.Errorf("c after recovery = %s held_by=%q return_status=%q; want it still held with return_status published", got.Status, got.HeldBy, got.ReturnStatus)
	}
}

func TestFixerReturnClearedWhenChangesRequestedDuringFixerRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil)
	fixerReturnApproved(t, s, "t", TaskPublished, "sha")
	if err := s.StartRun(ctx, "t", PhasePrepare, true); err != nil {
		t.Fatal(err)
	}
	if err := s.FixerRequestChanges(ctx, "t", 2, []any{}, "merge check failed"); err != nil {
		t.Fatal(err)
	}
	tk := fixerReturnGet(t, s, "t")
	if tk.Status != TaskPending || tk.ReturnStatus != "" || tk.Approved {
		t.Errorf("t = %s return_status=%q approved=%v; want pending with none, not approved", tk.Status, tk.ReturnStatus, tk.Approved)
	}
	if !strings.Contains(tk.Reason, "merge check failed") {
		t.Errorf("reason = %q, want the merge check's", tk.Reason)
	}
}
