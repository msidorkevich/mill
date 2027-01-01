package keeper

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rwrWaitReason returns the WaitReason recorded for task id.
func rwrWaitReason(t *testing.T, r *readyEnv, id string) string {
	t.Helper()
	task, err := r.o.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task.WaitReason
}

func TestReadyRecordsCombinedWaitUntilAGreenCheckCoversTheTasks(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	other, _ := otherGoalTask(t, r, "shared.txt", "other side\n")
	r.publishA(t, store.TaskCIGreen)
	r.readyPass(t)
	want := "waits for a combined check with " + other + " (both change shared.txt)"
	if got := rwrWaitReason(t, r, taskID); got != want {
		t.Fatalf("WaitReason = %q, want %q", got, want)
	}
	// A second pass with nothing changed keeps it.
	r.readyPass(t)
	if got := rwrWaitReason(t, r, taskID); got != want {
		t.Fatalf("WaitReason after a second pass = %q, want %q", got, want)
	}
	recordCombined(t, r, "green", map[string]string{taskID: headOf(t, r, taskID), other: headOf(t, r, other)})
	r.readyPass(t)
	if got := rwrWaitReason(t, r, taskID); got != "" {
		t.Fatalf("WaitReason after a green combined check = %q, want it cleared", got)
	}
}

func TestReadyRecordsNoCombinedWaitForOtherSkips(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	r.publishA(t, store.TaskCIGreen)
	r.readyPass(t) // marks it ready
	r.readyPass(t) // skipped: already marked ready
	if got := rwrWaitReason(t, r, taskID); got != "" {
		t.Fatalf("WaitReason = %q, want none for a task that is already marked ready", got)
	}
}

// ktrWait returns the wait recorded for task id, nil when none is.
func ktrWait(t *testing.T, r *readyEnv, id string) *store.Wait {
	t.Helper()
	task, err := r.o.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task.Wait
}

// ktrWantWait checks that the wait recorded for g1/a is want and that its text is the reason
// of the task's logged skip at its published commit.
func ktrWantWait(t *testing.T, r *readyEnv, want store.Wait) {
	t.Helper()
	if got := ktrWait(t, r, taskID); got == nil || !got.Equal(want) {
		t.Fatalf("wait = %+v, want %+v\n%s", got, want, r.out)
	}
	line := taskID + ": not marked ready for review at " + strx.Short(kpsBranch(t, r.env).PublishedSHA) + ": " + want.Text()
	if !strings.Contains(r.out.String(), line) {
		t.Fatalf("output lacks %q:\n%s", line, r.out)
	}
}

func TestReadyRecordsTheCombinedWaitAsData(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	other, _ := otherGoalTask(t, r, "shared.txt", "other side\n")
	r.publishA(t, store.TaskCIGreen)
	r.readyPass(t)
	ktrWantWait(t, r, store.Wait{Kind: store.WaitCombined, Tasks: []string{other}, Head: headOf(t, r, taskID),
		Base: git(t, r.root, "rev-parse", "refs/remotes/origin/main"), Detail: "shared.txt"})
}

func TestReadyRecordsTheRegateWaitUntilTheGateEnds(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	r.o.QueueWork = true
	r.publishA(t, store.TaskCIGreen)
	// The head moves past its last gate before a gate command is queued.
	gated := kpsBranch(t, r.env).HeadSHA
	head := r.moveHeadPastPublished(t)
	rdwSetGate(t, r, gated)
	want := store.Wait{Kind: store.WaitCommand, For: store.CommandGate, Head: head}
	r.readyPass(t)
	ktrWantWait(t, r, want)
	if text := "its head " + strx.Short(head) + " is re-gated; it is re-published when the gate ends"; want.Text() != text {
		t.Fatalf("text = %q, want %q", want.Text(), text)
	}

	// A later pass records the command once it is queued.
	rdwQueueGate(t, r)
	q, err := r.o.Store.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want.Ref = strconv.FormatInt(q[0].ID, 10)
	r.readyPass(t)
	ktrWantWait(t, r, want)

	// The command ends and the head is gated: nothing is waited for.
	if err := r.o.Store.SkipCommand(context.Background(), rdwClaimGate(t, r), "ended by the test", time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	rdwSetGate(t, r, head)
	r.readyPass(t)
	if got := ktrWait(t, r, taskID); got != nil {
		t.Fatalf("wait = %+v, want it cleared once the gate ended\n%s", got, r.out)
	}
}

// rwrHoldWriteLock makes a second connection to r's database take SQLite's write lock and
// keep it until the returned release is called. Reads of the keeper's store still succeed
// (the database is in WAL mode), but its writes fail once busy_timeout runs out.
func rwrHoldWriteLock(t *testing.T, r *readyEnv) (release func()) {
	t.Helper()
	ctx := context.Background()
	goal, _ := store.SplitTaskID(taskID)
	if _, err := r.o.Store.RequestRetry(ctx, goal); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, r.o.Paths.DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	held, done := make(chan struct{}), make(chan struct{})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		// TakeRetryRequests calls match inside its transaction, which holds the write lock.
		if _, err := s.TakeRetryRequests(ctx, func(store.RetryRequest) bool {
			close(held)
			<-done
			return false
		}); err != nil {
			t.Errorf("hold the write lock: %v", err)
		}
	}()
	var once sync.Once
	release = func() {
		once.Do(func() {
			close(done)
			testenv.Receive(t, "the end of the transaction holding the write lock", ended)
		})
	}
	t.Cleanup(release)
	testenv.ReceiveUntil(t, "the write lock", held, testenv.End{What: "the transaction holding the write lock", C: ended})
	return release
}

func TestReadyReturnsWaitRecordFailureNamingTheTask(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	otherGoalTask(t, r, "shared.txt", "other side\n")
	r.publishA(t, store.TaskCIGreen)
	release := rwrHoldWriteLock(t, r)
	k := &keeper{Options: r.o, upstream: "origin/main", res: &Result{}, recheck: &mergeRecheck{}}
	err := k.readyForReview(context.Background())
	release()
	if err == nil {
		t.Fatal("readyForReview succeeded while the wait reason could not be written; want an error")
	}
	for _, want := range []string{taskID, "the next pass will retry it"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v; want it to contain %q", err, want)
		}
	}
	if got := rwrWaitReason(t, r, taskID); got != "" {
		t.Fatalf("WaitReason = %q, want nothing recorded by the failed pass", got)
	}
}

func TestReadyRecordsNoCombinedWaitForAnUnlandedDependency(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	ctx := context.Background()
	r.publishA(t, store.TaskCIGreen)
	// c is green and published while its dependency a is not landed: it waits for a to land.
	pub := kpsBranch(t, r.env).PublishedSHA
	cb := store.Branch{TaskID: readyChild, Name: "mill/" + readyChild, Base: "mill/" + taskID, BaseSHA: pub, HeadSHA: r.base, PublishedRef: "review/c", PublishedSHA: pub}
	if err := r.o.Store.SaveBranch(ctx, cb); err != nil {
		t.Fatal(err)
	}
	if err := r.o.Store.RecordTaskPublished(ctx, "g1", readyChild, store.TaskPublishedData{SHA: pub, Onto: "main"}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, r.o.Store, readyChild, store.TaskCIGreen)
	r.readyPass(t)
	if !strings.Contains(r.out.String(), readyChild+": not marked ready for review at "+strx.Short(pub)+": waits for "+taskID+" to land") {
		t.Fatalf("output does not log that %s waits for %s to land:\n%s", readyChild, taskID, r.out)
	}
	if got := ktrWait(t, r, readyChild); got != nil {
		t.Fatalf("wait = %+v, want none for a task that waits for its dependency to land", got)
	}
	if got := rwrWaitReason(t, r, readyChild); got != "" {
		t.Fatalf("WaitReason = %q, want none for a task that waits for its dependency to land", got)
	}
}
