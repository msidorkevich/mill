package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
)

func TestNeedsPaneMarksMergeItemsByCIState(t *testing.T) {
	t.Parallel()
	opts := dashOptions(t, seed(t))
	opts.Needs = func(context.Context) ([]needs.Item, error) {
		var items []needs.Item
		for id, label := range map[string]string{"g1/a": "ci-green", "g1/b": "ci-red", "g1/c": "CI running"} {
			items = append(items, needs.Item{Kind: needs.KindMerge, GoalID: "g1", TaskID: id, What: "review and merge", Key: "m", CILabel: label})
		}
		return items, nil
	}
	m := dashModel(t, opts, 160)
	raw := m.View()
	for id, want := range map[string]string{
		"g1/a": "\x1b[32mci-green\x1b[0m",
		"g1/b": "\x1b[31mci-red\x1b[0m",
		"g1/c": "CI running",
	} {
		if row := gcsRawRow(raw, id+" "); !strings.Contains(row, want) {
			t.Errorf("row of %s = %q, want it to contain %q:\n%s", id, row, want, screen(m))
		}
	}
}
