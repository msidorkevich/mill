package cistatus_test

import (
	"context"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

const norunGrace = 10 * time.Minute

// norunPublish records a push of g1/a at sha and returns the task id.
func (e *ciEnv) norunPublish(sha string) string {
	e.t.Helper()
	ctx := context.Background()
	id := "g1/a"
	br, err := e.s.GetBranch(ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	br.PublishedSHA = sha
	if err := e.s.SaveBranch(ctx, br); err != nil {
		e.t.Fatal(err)
	}
	if err := e.s.RecordTaskPublished(ctx, "g1", id, store.TaskPublishedData{SHA: sha, Onto: "main"}); err != nil {
		e.t.Fatal(err)
	}
	storetest.SetStatus(e.t, e.s, id, store.TaskPublished)
	return id
}

func TestNoRunSincePush(t *testing.T) {
	cases := []struct {
		name    string
		wait    time.Duration
		records [][2]string // sha, state
		want    bool
	}{
		{"within the grace", norunGrace - time.Second, nil, false},
		{"past the grace with no record", norunGrace + time.Second, nil, true},
		{"past the grace with only none", norunGrace + time.Second, [][2]string{{"s2", "none"}}, true},
		{"pending record at the sha", norunGrace + time.Second, [][2]string{{"s2", "pending"}}, false},
		{"record for an older sha only", norunGrace + time.Second, [][2]string{{"s1", "success"}}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := ciSetup(t)
			id := e.norunPublish("s2")
			for _, r := range c.records {
				e.rcsRecord(id, r[0], r[1])
			}
			pushed := e.now
			e.advance(c.wait)
			got, ok, err := cistatus.NoRunSincePush(context.Background(), e.s, id, e.now, norunGrace)
			if err != nil {
				t.Fatal(err)
			}
			if ok != c.want {
				t.Fatalf("NoRunSincePush = %v, want %v", ok, c.want)
			}
			if ok && (got.SHA != "s2" || !got.PushedAt.Equal(pushed)) {
				t.Errorf("NoRun = %+v, want sha s2 pushed at %v", got, pushed)
			}
		})
	}
}

func TestNoRunSincePushFailsWithoutPublishedEvent(t *testing.T) {
	e := ciSetup(t)
	ctx := context.Background()
	br, err := e.s.GetBranch(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	br.PublishedSHA = "s2"
	if err := e.s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, e.s, "g1/a", store.TaskPublished)
	e.advance(time.Hour)
	if _, ok, err := cistatus.NoRunSincePush(ctx, e.s, "g1/a", e.now, norunGrace); err == nil || ok {
		t.Fatalf("NoRunSincePush = %v, %v; want an error", ok, err)
	}
}
