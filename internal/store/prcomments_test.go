package store

import (
	"context"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// prCommentTask returns a goal task the pull request comment tests can use.
func prCommentTask(t *testing.T, s *Store) (goalID, task string) {
	t.Helper()
	g := addTaskGoal(t, s, GoalApproved)
	return g, TaskID(g, "a")
}

func prCommentStates(t *testing.T, s *Store, task string) map[string]PRComment {
	t.Helper()
	list, err := s.ListPRComments(context.Background(), task)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]PRComment{}
	for _, c := range list {
		out[c.ID] = c
	}
	return out
}

func TestPRCommentSyncedTwiceIsStoredOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	_, task := prCommentTask(t, s)
	in := []PRCommentInput{
		{ID: "c1", Author: "ann", URL: "https://forge/c1", Path: "a.go", Line: 3, Body: "rename x"},
		{ID: "c2", Author: "bob", Body: "whole PR"},
	}
	n, err := s.SyncPRComments(ctx, task, in)
	if err != nil || n != 2 {
		t.Fatalf("first sync = %d, %v; want 2 new", n, err)
	}
	n, err = s.SyncPRComments(ctx, task, in)
	if err != nil || n != 0 {
		t.Fatalf("second sync = %d, %v; want 0 new", n, err)
	}
	list, err := s.ListPRComments(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("stored %d comments, want 2: %+v", len(list), list)
	}
	c := prCommentStates(t, s, task)["c1"]
	if c.State != PRCommentNew || c.ConfirmOrigin != "" || c.Author != "ann" || c.Path != "a.go" || c.Line != 3 ||
		c.Body != "rename x" || c.URL != "https://forge/c1" || c.TaskID != task || c.FirstSeen.IsZero() {
		t.Fatalf("c1 = %+v", c)
	}
	if seen := eventsOfKind(t, s, task, "pr-comments-seen"); len(seen) != 1 || seen[0]["new"] != float64(2) {
		t.Fatalf("pr-comments-seen events = %v, want one with new 2", seen)
	}
}

func TestPRCommentEditUpdatesOnlyNewRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	_, task := prCommentTask(t, s)
	ids := []string{"new", "conf", "ign", "sent"}
	var in []PRCommentInput
	for _, id := range ids {
		in = append(in, PRCommentInput{ID: id, Path: "a.go", Line: 1, Body: "old"})
	}
	if _, err := s.SyncPRComments(ctx, task, in); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmPRComments(ctx, task, []string{"sent"}, OpOriginCLI); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SendBackPRComments(ctx, task, 1, []string{"fix"}, "comments", OpOriginCLI); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmPRComments(ctx, task, []string{"conf"}, OpOriginDashboard); err != nil {
		t.Fatal(err)
	}
	if err := s.IgnorePRComments(ctx, task, []string{"ign"}); err != nil {
		t.Fatal(err)
	}
	for i := range in {
		in[i].Body, in[i].Path, in[i].Line = "edited", "b.go", 9
	}
	if n, err := s.SyncPRComments(ctx, task, in); err != nil || n != 0 {
		t.Fatalf("sync of edits = %d, %v; want 0 new", n, err)
	}
	got := prCommentStates(t, s, task)
	want := map[string]struct{ state, body, path string }{
		"new":  {PRCommentNew, "edited", "b.go"},
		"conf": {PRCommentConfirmed, "old", "a.go"},
		"ign":  {PRCommentIgnored, "old", "a.go"},
		"sent": {PRCommentSent, "old", "a.go"},
	}
	for id, w := range want {
		c := got[id]
		if c.State != w.state || c.Body != w.body || c.Path != w.path {
			t.Errorf("%s = state %s body %q path %q; want %s %q %q", id, c.State, c.Body, c.Path, w.state, w.body, w.path)
		}
	}
}

func TestPRCommentForgeConfirmation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	_, task := prCommentTask(t, s)
	if _, err := s.SyncPRComments(ctx, task, []PRCommentInput{
		{ID: "fresh", Body: "x", Confirmed: true},
		{ID: "later", Body: "y"},
		{ID: "ign", Body: "z"},
		{ID: "op", Body: "w"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.IgnorePRComments(ctx, task, []string{"ign"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmPRComments(ctx, task, []string{"op"}, OpOriginCLI); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncPRComments(ctx, task, []PRCommentInput{
		{ID: "fresh", Body: "x", Confirmed: true},
		{ID: "later", Body: "y", Confirmed: true},
		{ID: "ign", Body: "z", Confirmed: true},
		{ID: "op", Body: "w", Confirmed: true},
	}); err != nil {
		t.Fatal(err)
	}
	got := prCommentStates(t, s, task)
	want := map[string][2]string{
		"fresh": {PRCommentConfirmed, OpOriginForge},
		"later": {PRCommentConfirmed, OpOriginForge},
		"ign":   {PRCommentIgnored, ""},
		"op":    {PRCommentConfirmed, OpOriginCLI},
	}
	for id, w := range want {
		if c := got[id]; c.State != w[0] || c.ConfirmOrigin != w[1] {
			t.Errorf("%s = %s/%q, want %s/%q", id, c.State, c.ConfirmOrigin, w[0], w[1])
		}
	}
}

func TestPRCommentConfirmAndIgnoreRefuseUnknownOrWrongState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	_, task := prCommentTask(t, s)
	if _, err := s.SyncPRComments(ctx, task, []PRCommentInput{{ID: "c1"}, {ID: "c2"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmPRComments(ctx, task, []string{"c1"}, OpOriginCLI); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SendBackPRComments(ctx, task, 1, nil, "r", OpOriginCLI); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		run  func() error
		want []string
	}{
		{"confirm unknown", func() error { return s.ConfirmPRComments(ctx, task, []string{"c2", "zz"}, OpOriginCLI) }, []string{"zz", "unknown"}},
		{"confirm sent", func() error { return s.ConfirmPRComments(ctx, task, []string{"c1"}, OpOriginCLI) }, []string{"c1", "is sent"}},
		{"ignore sent", func() error { return s.IgnorePRComments(ctx, task, []string{"c2", "c1"}) }, []string{"c1", "is sent"}},
		{"ignore unknown", func() error { return s.IgnorePRComments(ctx, task, []string{"nope"}) }, []string{"nope", "unknown"}},
		{"bad origin", func() error { return s.ConfirmPRComments(ctx, task, []string{"c2"}, OpOriginAuto) }, []string{`origin "auto"`}},
	}
	for _, c := range cases {
		err := c.run()
		for _, w := range c.want {
			if err == nil || !strings.Contains(err.Error(), w) {
				t.Errorf("%s: err = %v, want one containing %q", c.name, err, w)
			}
		}
	}
	// The refused calls changed nothing: c2 is still new.
	if c := prCommentStates(t, s, task)["c2"]; c.State != PRCommentNew {
		t.Fatalf("c2 = %s after refused calls, want new", c.State)
	}
}

func TestSendBackPRCommentsSendsConfirmedAtomically(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g, task := prCommentTask(t, s)
	if err := s.SetTaskStatus(ctx, task, TaskRunning, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, task, TaskVerified, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncPRComments(ctx, task, []PRCommentInput{
		{ID: "f", Confirmed: true}, {ID: "c"}, {ID: "n"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmPRComments(ctx, task, []string{"c"}, OpOriginDashboard); err != nil {
		t.Fatal(err)
	}
	ids, err := s.SendBackPRComments(ctx, task, 2, []string{"fix f", "fix c"}, "pull request comments", "")
	if err != nil {
		t.Fatalf("SendBackPRComments: %v", err)
	}
	sort.Strings(ids)
	if want := []string{"c", "f"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("sent ids = %v, want %v", ids, want)
	}
	tk, err := s.GetTask(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != TaskPending || tk.Reason != "pull request comments" {
		t.Fatalf("task = %s (%q), want pending", tk.Status, tk.Reason)
	}
	if f := eventsOfKind(t, s, task, "attempt-findings"); len(f) != 1 || f[0]["attempt"] != float64(2) {
		t.Fatalf("attempt-findings = %v, want one for attempt 2", f)
	}
	got := prCommentStates(t, s, task)
	for id, want := range map[string]string{"f": PRCommentSent, "c": PRCommentSent, "n": PRCommentNew} {
		if got[id].State != want {
			t.Errorf("%s = %s, want %s", id, got[id].State, want)
		}
	}
	ops := operatorActionEvents(t, s)
	if len(ops) != 1 {
		t.Fatalf("operator-action events = %d, want 1: %+v", len(ops), ops)
	}
	if ops[0].GoalID != g || ops[0].TaskID != task ||
		!strings.Contains(string(ops[0].Data), `"action":"send_back","origin":"dashboard"`) {
		t.Fatalf("operator action = %+v (data %s); want send_back by dashboard", ops[0], ops[0].Data)
	}

	// Nothing confirmed any more: a second send-back is refused and changes nothing.
	if _, err := s.SendBackPRComments(ctx, task, 3, nil, "again", OpOriginCLI); err == nil || !strings.Contains(err.Error(), "no comment is confirmed") {
		t.Fatalf("second send-back err = %v, want no comment is confirmed", err)
	}
	if len(operatorActionEvents(t, s)) != 1 || len(eventsOfKind(t, s, task, "attempt-findings")) != 1 {
		t.Fatal("a refused send-back wrote events")
	}
}

func TestSendBackPRCommentsOriginForgeWhenForgeConfirmedAll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	_, task := prCommentTask(t, s)
	if _, err := s.SyncPRComments(ctx, task, []PRCommentInput{{ID: "f", Confirmed: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SendBackPRComments(ctx, task, 1, nil, "r", ""); err != nil {
		t.Fatal(err)
	}
	ops := operatorActionEvents(t, s)
	if len(ops) != 1 || !strings.Contains(string(ops[0].Data), `"origin":"forge"`) {
		t.Fatalf("operator actions = %+v, want one with origin forge", ops)
	}
}

func TestSendBackPRCommentsRollsBackWhenTheTaskCannotGoPending(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g, _ := prCommentTask(t, s)
	task := TaskID(g, "b") // nothing depends on b, so it can be dropped
	if _, err := s.SyncPRComments(ctx, task, []PRCommentInput{{ID: "c", Confirmed: true}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DropTask(ctx, task, "not needed"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SendBackPRComments(ctx, task, 1, nil, "r", OpOriginCLI); err == nil {
		t.Fatal("send-back of a dropped task: want an error")
	}
	if c := prCommentStates(t, s, task)["c"]; c.State != PRCommentConfirmed {
		t.Fatalf("comment = %s after a refused send-back, want confirmed", c.State)
	}
	if len(operatorActionEvents(t, s)) != 0 || len(eventsOfKind(t, s, task, "attempt-findings")) != 0 {
		t.Fatal("a refused send-back wrote events")
	}
}

func TestPRCommentsUnsupportedRecordedPerRepoAndCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "mill.db"), Options{Repo: Repo{Root: root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.PRCommentsUnsupportedRecorded(ctx, root, "gh") {
		t.Fatal("recorded before any event")
	}
	if _, err := s.AppendEvent(ctx, "pr-comments-unsupported", g.ID, "", PRCommentsUnsupportedData{Command: "gh"}); err != nil {
		t.Fatal(err)
	}
	if !s.PRCommentsUnsupportedRecorded(ctx, root, "gh") {
		t.Fatal("not recorded after the event")
	}
	if s.PRCommentsUnsupportedRecorded(ctx, root, "glab") || s.PRCommentsUnsupportedRecorded(ctx, "/other", "gh") {
		t.Fatal("recorded for another command or repository")
	}
}
