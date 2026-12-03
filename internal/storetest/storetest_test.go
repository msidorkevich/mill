package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

func newStoreWithTask(t *testing.T, id string) *store.Store {
	t.Helper()
	ctx := context.Background()
	fixed := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return fixed }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateTask(ctx, taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "s", Size: "S"}); err != nil {
		t.Fatal(err)
	}
	return s
}

func taskStatus(t *testing.T, s *store.Store, id string) string {
	t.Helper()
	task, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task.Status
}

// eventStatuses returns the kind and status of each task-status or task-dropped event of id.
func eventStatuses(t *testing.T, s *store.Store, id string) []string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if e.Kind != "task-status" && e.Kind != "task-dropped" {
			continue
		}
		var d map[string]string
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, e.Kind+":"+d["status"])
	}
	return out
}

// recordingTB records Fatalf and stops the calling goroutine, as testing.T does.
type recordingTB struct {
	testing.TB
	fatal string
}

func (r *recordingTB) Helper() {}

func (r *recordingTB) Fatalf(format string, args ...any) {
	r.fatal = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// runRecording runs SetStatus with a recordingTB in its own goroutine and returns the
// recorded fatal message, empty when SetStatus did not fail.
func runRecording(s *store.Store, id, status string) string {
	r := &recordingTB{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		SetStatus(r, s, id, status)
	}()
	<-done
	return r.fatal
}

func TestSetStatusWalksShortestPathToLanded(t *testing.T) {
	t.Parallel()
	s := newStoreWithTask(t, "t1")
	want, err := store.TaskStatusPath(store.TaskPending, store.TaskLanded)
	if err != nil {
		t.Fatal(err)
	}

	SetStatus(t, s, "t1", store.TaskLanded)

	if got := taskStatus(t, s, "t1"); got != store.TaskLanded {
		t.Fatalf("status = %s, want landed", got)
	}
	var wantEvents []string
	for _, st := range want {
		wantEvents = append(wantEvents, "task-status:"+st)
	}
	if got := eventStatuses(t, s, "t1"); !reflect.DeepEqual(got, wantEvents) {
		t.Fatalf("events = %v, want %v", got, wantEvents)
	}
	// The shortest legal path from pending to landed goes through blocked.
	if !reflect.DeepEqual(want, []string{store.TaskBlocked, store.TaskLanded}) {
		t.Fatalf("path = %v, want [blocked landed]", want)
	}
}

func TestSetStatusWalksViaRunningToFailed(t *testing.T) {
	t.Parallel()
	s := newStoreWithTask(t, "t1")

	SetStatus(t, s, "t1", store.TaskFailed)

	if got := taskStatus(t, s, "t1"); got != store.TaskFailed {
		t.Fatalf("status = %s, want failed", got)
	}
	want := []string{"task-status:running", "task-status:failed"}
	if got := eventStatuses(t, s, "t1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestSetStatusFailsTestWhenNoPathExists(t *testing.T) {
	t.Parallel()
	s := newStoreWithTask(t, "t1")
	SetStatus(t, s, "t1", store.TaskLanded)

	msg := runRecording(s, "t1", store.TaskVerified)

	if msg == "" {
		t.Fatal("SetStatus landed -> verified did not fail the test")
	}
	for _, want := range []string{"t1", "landed", "verified", "no chain of allowed transitions"} {
		if !strings.Contains(msg, want) {
			t.Errorf("fatal message %q does not mention %q", msg, want)
		}
	}
	if got := taskStatus(t, s, "t1"); got != store.TaskLanded {
		t.Fatalf("status = %s, want landed unchanged", got)
	}
}

func TestSetStatusFailsTestWhenDropUnreachable(t *testing.T) {
	t.Parallel()
	s := newStoreWithTask(t, "t1")
	SetStatus(t, s, "t1", store.TaskLanded)

	msg := runRecording(s, "t1", store.TaskDropped)

	for _, want := range []string{"t1", "landed", "dropped"} {
		if !strings.Contains(msg, want) {
			t.Errorf("fatal message %q does not mention %q", msg, want)
		}
	}
}

func TestSetStatusSucceedsWithoutFailingRecorder(t *testing.T) {
	t.Parallel()
	s := newStoreWithTask(t, "t1")
	if msg := runRecording(s, "t1", store.TaskVerified); msg != "" {
		t.Fatalf("SetStatus pending -> verified failed: %s", msg)
	}
	if got := taskStatus(t, s, "t1"); got != store.TaskVerified {
		t.Fatalf("status = %s, want verified", got)
	}
}

func TestSetStatusDropsPendingTaskThroughDropTask(t *testing.T) {
	t.Parallel()
	s := newStoreWithTask(t, "t1")

	SetStatus(t, s, "t1", store.TaskDropped)

	if got := taskStatus(t, s, "t1"); got != store.TaskDropped {
		t.Fatalf("status = %s, want dropped", got)
	}
	want := []string{"task-dropped:dropped"}
	if got := eventStatuses(t, s, "t1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func TestSetStatusDropsRunningTaskAfterWalkingToPending(t *testing.T) {
	t.Parallel()
	s := newStoreWithTask(t, "t1")
	SetStatus(t, s, "t1", store.TaskRunning)

	SetStatus(t, s, "t1", store.TaskDropped)

	if got := taskStatus(t, s, "t1"); got != store.TaskDropped {
		t.Fatalf("status = %s, want dropped", got)
	}
	want := []string{"task-status:running", "task-status:pending", "task-dropped:dropped"}
	if got := eventStatuses(t, s, "t1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}
