package cistatus

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// NoRun describes a published task whose published sha has had no CI run since its push.
type NoRun struct {
	SHA      string    // the published sha
	PushedAt time.Time // when the latest task-published event for SHA was recorded
}

// NoRunSincePush reports whether task id is published (published, ci-green or ci-red) at a
// recorded PublishedSHA, has no ci-status record for that sha with a state other than "none",
// and was pushed more than grace before now. A record for another sha is not a run of this
// one. A published task with no readable task-published event for its sha is an error, never
// false.
func NoRunSincePush(ctx context.Context, s *store.Store, id string, now time.Time, grace time.Duration) (NoRun, bool, error) {
	task, err := s.GetTask(ctx, id)
	if err != nil {
		return NoRun{}, false, fmt.Errorf("read task %s to check for a CI run: %w", id, err)
	}
	if !store.IsPublished(task.Status) {
		return NoRun{}, false, nil
	}
	br, err := s.GetBranch(ctx, id)
	if err != nil {
		return NoRun{}, false, fmt.Errorf("read the branch of %s to check for a CI run: %w", id, err)
	}
	sha := br.PublishedSHA
	if sha == "" {
		return NoRun{}, false, nil
	}
	evs, err := s.TaskEvents(ctx, id)
	if err != nil {
		return NoRun{}, false, fmt.Errorf("read the events of %s to check for a CI run: %w", id, err)
	}
	var pushed time.Time
	var havePush bool
	for _, e := range evs {
		switch e.Kind {
		case publishedEvent:
			var d struct {
				SHA string `json:"sha"`
			}
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return NoRun{}, false, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", publishedEvent, e.Seq, id, err)
			}
			if d.SHA == sha {
				pushed, havePush = e.At, true
			}
		case Event:
			rec, err := decode(e, id)
			if err != nil {
				return NoRun{}, false, err
			}
			if rec.SHA == sha && rec.State != "none" {
				return NoRun{}, false, nil
			}
		}
	}
	if !havePush {
		return NoRun{}, false, fmt.Errorf("task %s is published at %s but has no %s event for it; check the mill database or republish the task", id, sha, publishedEvent)
	}
	if !pushed.Before(now.Add(-grace)) {
		return NoRun{}, false, nil
	}
	return NoRun{SHA: sha, PushedAt: pushed}, true, nil
}
