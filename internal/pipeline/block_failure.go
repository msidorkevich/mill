package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// BlockFailure is the failure of a gate outside the pipeline (publish, rebase, keeper or
// sync) that blocked a task.
type BlockFailure struct {
	Phase    string
	Head     string
	Findings []prompt.Finding
}

// LastBlockFailure reads the failure that blocked the task from its events, newest first. It
// returns ok=false when an attempt-findings event or a passing publish, rebase, keeper or sync
// gate comes before any failing one: the attempt's own findings or the later pass supersede
// it. Pipeline task-gate events, which mark no phase, are skipped.
func LastBlockFailure(ctx context.Context, s *store.Store, taskID string) (BlockFailure, bool, error) {
	events, err := s.TaskEvents(ctx, taskID)
	if err != nil {
		return BlockFailure{}, false, fmt.Errorf("read events of task %s for its block failure: %w", taskID, err)
	}
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		switch ev.Kind {
		case "attempt-findings":
			return BlockFailure{}, false, nil
		case "task-gate":
		default:
			continue
		}
		var d store.TaskGateData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			return BlockFailure{}, false, fmt.Errorf("decode task-gate event %d of task %s: %w; the event data is unreadable", ev.Seq, taskID, err)
		}
		phase := blockPhase(d)
		if phase == "" {
			continue
		}
		var res gate.Result
		if err := json.Unmarshal(d.Result, &res); err != nil {
			return BlockFailure{}, false, fmt.Errorf("decode gate result of event %d of task %s: %w; the event data is unreadable", ev.Seq, taskID, err)
		}
		if res.Passed {
			return BlockFailure{}, false, nil
		}
		findings := gateFindings(res)
		if len(findings) == 0 {
			findings = []prompt.Finding{{Source: "gate", Issue: "the gate failed without a failing command"}}
		}
		for _, c := range res.Commands {
			if c.Passed() || c.Skipped || c.Tests == nil || len(c.Tests.Failed) == 0 {
				continue
			}
			names := make([]string, 0, len(c.Tests.Failed))
			for _, tc := range c.Tests.Failed {
				names = append(names, tc.Name)
			}
			marker := "`" + c.Cmd + "`"
			for j := range findings {
				if strings.HasPrefix(findings[j].Issue, marker) {
					findings[j].Issue += "\nFailing tests: " + strings.Join(names, ", ")
				}
			}
		}
		findings[0].Issue = fmt.Sprintf("the %s gate at %s blocked this task: %s", phase, strx.Short(d.Head), findings[0].Issue)
		return BlockFailure{Phase: phase, Head: d.Head, Findings: findings}, true, nil
	}
	return BlockFailure{}, false, nil
}

// blockPhase is the phase a task-gate event is marked with, empty for a pipeline gate.
func blockPhase(d store.TaskGateData) string {
	switch {
	case d.Publish:
		return "publish"
	case d.Rebase:
		return "rebase"
	case d.Keeper:
		return "keeper"
	case d.Sync:
		return "sync"
	}
	return ""
}
