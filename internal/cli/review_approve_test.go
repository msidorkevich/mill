package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// approvedEvents counts the task-approved events of a task.
func approvedEvents(t *testing.T, root, id string) int {
	t.Helper()
	evs, err := openTestStore(t, root).TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range evs {
		if e.Kind == "task-approved" {
			n++
		}
	}
	return n
}

func TestApproveQueuesChildOfUnpublishedParent(t *testing.T) {
	t.Parallel()
	root, bare := chainPublished(t, false)
	before := remoteRefs(t, bare)

	r := run(t, root, nil, "review", "approve", "g2/b")
	want := "approved g2/b: queued; publishes when g2/a is published\n"
	if r.code != ExitOK || r.stdout != want {
		t.Fatalf("approve child: %+v", r)
	}
	if refs := remoteRefs(t, bare); refs["refs/heads/review/g2/b"] != "" || refs["refs/heads/review/g2/a"] != "" {
		t.Fatalf("queued approve pushed: %v", refs)
	}
	assertOnlyReviewRefsMoved(t, bare, before)
	tk, err := openTestStore(t, root).GetTask(context.Background(), "g2/b")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskVerified || !tk.Approved || tk.ApprovedAttempt < 1 {
		t.Fatalf("task = %s approved=%v attempt=%d", tk.Status, tk.Approved, tk.ApprovedAttempt)
	}
	if n := approvedEvents(t, root, "g2/b"); n != 1 {
		t.Fatalf("task-approved events = %d, want 1", n)
	}

	// Approving again refreshes the approval and prints the same line.
	r = run(t, root, nil, "review", "approve", "g2/b")
	if r.code != ExitOK || r.stdout != want {
		t.Fatalf("re-approve child: %+v", r)
	}
	if n := approvedEvents(t, root, "g2/b"); n != 2 {
		t.Fatalf("task-approved events after re-approve = %d, want 2", n)
	}
	if _, ok := remoteRefs(t, bare)["refs/heads/review/g2/b"]; ok {
		t.Fatal("re-approve pushed the child")
	}
}

// The reason `mill review approve` records names the parent, so the parent's publish ends it.
func TestReviewQueuedApprovalStopsNamingPublishedParent(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, false)
	if r := run(t, root, nil, "review", "approve", "g2/b"); r.code != ExitOK {
		t.Fatalf("approve child: %+v", r)
	}
	if _, err := openTestStore(t, root).AppendEvent(context.Background(), "task-published", "g2", "g2/a", map[string]string{"sha": "abc"}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"review"}, {"review", "show", "g2/b"}, {"goal", "show", "g2"}} {
		r := run(t, root, nil, args...)
		if r.code != ExitOK || strings.Contains(r.stdout, "publishes when g2/a is published") ||
			!strings.Contains(r.stdout, "publishes when a keeper pass or `mill sync` next reaches it") {
			t.Errorf("mill %s = %+v, want the derived reason", strings.Join(args, " "), r)
		}
	}
}

func TestReviewListAndShowQueuedApproval(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, false)
	if r := run(t, root, nil, "review", "approve", "g2/b"); r.code != ExitOK {
		t.Fatalf("approve child: %+v", r)
	}
	tk, err := openTestStore(t, root).GetTask(context.Background(), "g2/b")
	if err != nil {
		t.Fatal(err)
	}
	reason := "publishes when g2/a is published"

	r := run(t, root, nil, "review")
	if r.code != ExitOK || !strings.Contains(r.stdout, "WAITING FOR") {
		t.Fatalf("review: %+v", r)
	}
	var childLine, parentLine string
	for _, line := range strings.Split(r.stdout, "\n") {
		switch {
		case strings.HasPrefix(line, "g2/b "):
			childLine = line
		case strings.HasPrefix(line, "g2/a "):
			parentLine = line
		}
	}
	if !strings.Contains(childLine, " approved ") || !strings.Contains(childLine, reason) {
		t.Errorf("child row = %q\n%s", childLine, r.stdout)
	}
	if !strings.Contains(parentLine, " verified ") || strings.Contains(parentLine, "approved") {
		t.Errorf("parent row = %q", parentLine)
	}

	r = run(t, root, nil, "review", "--json")
	var doc struct {
		Tasks []struct {
			ID      string `json:"id"`
			Status  string `json:"status"`
			Waiting string `json:"waiting"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("json: %v\n%s", err, r.stdout)
	}
	got := map[string][2]string{}
	for _, x := range doc.Tasks {
		got[x.ID] = [2]string{x.Status, x.Waiting}
	}
	if got["g2/b"] != [2]string{"approved", reason} || got["g2/a"] != [2]string{store.TaskVerified, ""} {
		t.Errorf("json tasks = %v", got)
	}

	approval := "approved " + tk.ApprovedAt + " at attempt " + strconv.Itoa(tk.ApprovedAttempt)
	r = run(t, root, nil, "review", "show", "g2/b")
	if r.code != ExitOK || !strings.Contains(r.stdout, approval) || !strings.Contains(r.stdout, reason) {
		t.Errorf("show missing %q:\n%+v", approval, r)
	}
	r = run(t, root, nil, "review", "show", "g2/b", "--json")
	var view struct {
		Approval string `json:"approval"`
		Waiting  string `json:"waiting"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &view); err != nil || view.Approval != approval || view.Waiting != reason {
		t.Errorf("show json = %+v, %v\n%s", view, err, r.stdout)
	}
	if r := run(t, root, nil, "review", "show", "g2/a"); r.code != ExitOK || strings.Contains(r.stdout, "approval") {
		t.Errorf("unapproved show: %+v", r)
	}
}

// writeCheckCmd replaces the project's check_cmd.
func writeCheckCmd(t *testing.T, root, cmd string) {
	t.Helper()
	cfgPath := project.PathsAt(root).Config
	cfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(strings.Replace(string(cfg), `check_cmd = "true"`, `check_cmd = "`+cmd+`"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestApproveGoalPublishesParentsFirstAndQueuesBlockedChild(t *testing.T) {
	t.Parallel()
	// g1: c depends on a and b, so c waits for the other dependency to land.
	root, bare := publishedGoal(t)
	before := remoteRefs(t, bare)

	r := run(t, root, nil, "review", "approve", "--goal", "g1")
	if r.code != ExitOK {
		t.Fatalf("approve --goal: %+v", r)
	}
	ia, ib := strings.Index(r.stdout, "Published g1/a "), strings.Index(r.stdout, "Published g1/b ")
	ic := strings.Index(r.stdout, "approved g1/c: queued; publishes when g1/a lands; run `mill sync` after merging it")
	if ia < 0 || ib < 0 || ic < 0 || ic < ia || ic < ib {
		t.Fatalf("output order wrong:\n%s", r.stdout)
	}
	refs := remoteRefs(t, bare)
	if refs["refs/heads/review/g1/a"] == "" || refs["refs/heads/review/g1/b"] == "" || refs["refs/heads/review/g1/c"] != "" {
		t.Fatalf("remote refs = %v", refs)
	}
	assertOnlyReviewRefsMoved(t, bare, before)
	if tk, _ := openTestStore(t, root).GetTask(context.Background(), "g1/c"); !tk.Approved || tk.Status != store.TaskVerified {
		t.Errorf("g1/c = %s approved=%v", tk.Status, tk.Approved)
	}
}

func TestApproveGoalOnStackPublishesParentBeforeChild(t *testing.T) {
	t.Parallel()
	root, bare := chainPublished(t, false)
	r := run(t, root, nil, "review", "approve", "--goal", "g2")
	if r.code != ExitOK {
		t.Fatalf("approve --goal: %+v", r)
	}
	// Once the parent is published in this invocation, the child can stack on it right away.
	ia, ib := strings.Index(r.stdout, "Published g2/a "), strings.Index(r.stdout, "Published g2/b ")
	if ia < 0 || ib < 0 || ib < ia || !strings.Contains(r.stdout, "into review/g2/a") {
		t.Fatalf("parent not published before child:\n%s", r.stdout)
	}
	refs := remoteRefs(t, bare)
	parentPub, childPub := refs["refs/heads/review/g2/a"], refs["refs/heads/review/g2/b"]
	if parentPub == "" || childPub == "" {
		t.Fatalf("remote refs = %v", refs)
	}
	if got := gitC(t, bare, "rev-list", "--parents", "-n1", childPub); got != childPub+" "+parentPub {
		t.Errorf("child parents = %q, want %s", got, parentPub)
	}
}

func TestApproveRefusalByGateRecordsNoApproval(t *testing.T) {
	t.Parallel()
	root, bare := publishedGoal(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	br, _ := s.GetBranch(ctx, "g1/a")
	br.GateSHA = ""
	if err := s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	writeCheckCmd(t, root, "exit 7")

	r := run(t, root, nil, "review", "approve", "g1/a")
	if r.code != ExitError || !strings.Contains(r.stderr, "the gate must be green at the current head") || strings.Contains(r.stdout, "queued") {
		t.Fatalf("approve: %+v", r)
	}
	assertNotApproved(t, root, "g1/a")
	if _, ok := remoteRefs(t, bare)["refs/heads/review/g1/a"]; ok {
		t.Error("failing gate pushed a branch")
	}
}

func TestApproveRefusalByConflictRecordsNoApproval(t *testing.T) {
	t.Parallel()
	root, _ := publishedGoal(t)
	commitOnMain(t, root, "a.txt", "other\n")
	gitC(t, root, "push", "-q", "origin", "main")

	r := run(t, root, nil, "review", "approve", "g1/a")
	if r.code != ExitError || !strings.Contains(r.stderr, "refused (must not conflict with the base)") || strings.Contains(r.stdout, "queued") {
		t.Fatalf("approve: %+v", r)
	}
	assertNotApproved(t, root, "g1/a")
}

func TestApproveSeveralIdsKeepsGoingAfterStatusRefusal(t *testing.T) {
	t.Parallel()
	root, bare := publishedGoal(t)
	setStatus(t, root, "g1/a", store.TaskPending)

	r := run(t, root, nil, "review", "approve", "g1/a", "g1/b")
	if r.code != ExitError || !strings.Contains(r.stderr, "the task must be verified") || !strings.Contains(r.stdout, "Published g1/b ") {
		t.Fatalf("approve: %+v", r)
	}
	assertNotApproved(t, root, "g1/a")
	if refs := remoteRefs(t, bare); refs["refs/heads/review/g1/b"] == "" || refs["refs/heads/review/g1/a"] != "" {
		t.Errorf("remote refs = %v", refs)
	}
}

func TestApproveNeedsExactlyIdsOrGoal(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)
	for _, args := range [][]string{
		{"review", "approve"},
		{"review", "approve", "g1/a", "--goal", "g1"},
		{"review", "approve", "--goal", "g1", "g1/a"},
	} {
		r := run(t, root, nil, args...)
		if r.code != ExitUsage || !strings.Contains(r.stderr, "Usage: mill review approve") {
			t.Errorf("%v: %+v", args, r)
		}
	}
	assertNotApproved(t, root, "g1/a")
}

func assertNotApproved(t *testing.T, root, id string) {
	t.Helper()
	tk, err := openTestStore(t, root).GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Approved {
		t.Errorf("%s has an approval", id)
	}
	if n := approvedEvents(t, root, id); n != 0 {
		t.Errorf("%s has %d task-approved events", id, n)
	}
}

// approveLatch is a gate command or git hook that creates started and waits until release
// exists, polling every few milliseconds.
type approveLatch struct{ started, release string }

func newApproveLatch(t *testing.T) approveLatch {
	dir := t.TempDir()
	return approveLatch{started: filepath.Join(dir, "started"), release: filepath.Join(dir, "release")}
}

func (l approveLatch) script() string {
	return "touch '" + l.started + "'; while [ ! -f '" + l.release + "' ]; do sleep 0.005; done"
}

// approveWithLatch runs `mill review approve id` while l holds it, and returns the claim on
// id seen once l's holder started (as `mill watch` reads it) and the command's result.
func approveWithLatch(t *testing.T, root, id string, l approveLatch) (store.TaskClaim, result) {
	t.Helper()
	done := make(chan result, 1)
	go func() {
		var out, errb bytes.Buffer
		code := Run(context.Background(), Env{Stdout: &out, Stderr: &errb, Dir: root}, []string{"review", "approve", id})
		done <- result{code, out.String(), errb.String()}
	}()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		if _, err := os.Stat(l.started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the latched step never started")
		}
		time.Sleep(time.Millisecond)
	}
	// The test binary does not run a mill command, so the observer counts every claim's
	// process as alive.
	ctx := context.Background()
	s, err := store.Open(ctx, project.PathsAt(root).DB, store.Options{ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := s.ClaimedTasks(ctx)
	s.Close()
	if err := os.WriteFile(l.release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if err != nil {
		t.Fatal(err)
	}
	c, ok := claims[id]
	if !ok {
		t.Fatalf("%s is not claimed; claims = %+v", id, claims)
	}
	return c, r
}

func TestReviewApproveClaimActivityShowsGateWhileTheGateRuns(t *testing.T) {
	t.Parallel()
	root, bare := publishedGoal(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	br, _ := s.GetBranch(ctx, "g1/a")
	br.GateSHA = ""
	if err := s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	l := newApproveLatch(t)
	writeCheckCmd(t, root, l.script())

	c, r := approveWithLatch(t, root, "g1/a", l)
	if r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	if c.Command != "review approve" || c.Activity != "approve: gate" || c.ActivitySince.IsZero() {
		t.Fatalf("claim during the gate = %+v, want approve: gate", c)
	}
	if remoteRefs(t, bare)["refs/heads/review/g1/a"] == "" {
		t.Fatal("review/g1/a was not pushed")
	}
}

func TestReviewApproveClaimActivityShowsPushWhilePushing(t *testing.T) {
	t.Parallel()
	root, bare := publishedGoal(t)
	l := newApproveLatch(t)
	testenv.WriteExecutable(t, filepath.Join(bare, "hooks", "pre-receive"), []byte("#!/bin/sh\ncat >/dev/null\n"+l.script()+"\n"))

	c, r := approveWithLatch(t, root, "g1/a", l)
	if r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	if c.Command != "review approve" || c.Activity != "approve: push" {
		t.Fatalf("claim during the push = %+v, want approve: push", c)
	}
}

// Not parallel: it replaces setClaimActivity for the package.
func TestReviewApproveClaimActivityErrorStopsTheApprovalNamingTaskAndStep(t *testing.T) {
	root, bare := publishedGoal(t)
	defer func(f func(*store.Store, context.Context, store.Claimer, string, string) error) { setClaimActivity = f }(setClaimActivity)
	setClaimActivity = func(*store.Store, context.Context, store.Claimer, string, string) error {
		return errors.New("database is locked")
	}

	r := run(t, root, nil, "review", "approve", "g1/a")
	if r.code != ExitError || !strings.Contains(r.stderr, "g1/a") || !strings.Contains(r.stderr, `"push"`) ||
		!strings.Contains(r.stderr, "database is locked") {
		t.Fatalf("approve: %+v", r)
	}
	if _, ok := remoteRefs(t, bare)["refs/heads/review/g1/a"]; ok {
		t.Error("the approval pushed despite the failure")
	}
	assertNotApproved(t, root, "g1/a")
}

// Not parallel: it shortens approveGateSlotPoll for the package.
func TestReviewApproveClaimActivityShowsWaitingForGateUntilItHoldsASlot(t *testing.T) {
	defer func(d time.Duration) { approveGateSlotPoll = d }(approveGateSlotPoll)
	approveGateSlotPoll = time.Millisecond
	root, bare := publishedGoal(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	br, _ := s.GetBranch(ctx, "g1/a")
	br.GateSHA = ""
	if err := s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	l := newApproveLatch(t)
	writeCheckCmd(t, root, l.script())
	release, err := s.AcquireGateSlot(ctx, store.GateHolder{TaskID: "other", Attempt: 1, PID: os.Getpid()},
		1, time.Millisecond, func() { t.Error("the test's own slot had to wait: a slot was left held") })
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan result, 1)
	go func() {
		var out, errb bytes.Buffer
		code := Run(context.Background(), Env{Stdout: &out, Stderr: &errb, Dir: root}, []string{"review", "approve", "g1/a"})
		done <- result{code, out.String(), errb.String()}
	}()

	// The test binary does not run a mill command, so the observer counts every claim's
	// process as alive.
	obs, err := store.Open(ctx, project.PathsAt(root).DB, store.Options{ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer obs.Close()
	claim := func() (store.TaskClaim, bool) {
		claims, err := obs.ClaimedTasks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		c, ok := claims["g1/a"]
		return c, ok
	}
	// The task is in phase gate-wait only while its gate waits for a slot.
	deadline := time.Now().Add(3 * time.Minute)
	var c store.TaskClaim
	for {
		tk, err := obs.GetTask(ctx, "g1/a")
		if err != nil {
			t.Fatal(err)
		}
		var ok bool
		if c, ok = claim(); ok && tk.Phase == store.PhaseGateWait {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the approval's gate never waited for a slot; claim = %+v", c)
		}
		time.Sleep(time.Millisecond)
	}
	if c.Command != "review approve" || c.Activity != "approve: waiting for gate" {
		t.Fatalf("claim while waiting for a gate slot = %+v, want approve: waiting for gate", c)
	}
	if _, err := os.Stat(l.started); !os.IsNotExist(err) {
		t.Fatalf("the gate ran while every slot was held (stat: %v)", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(l.started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the gate never started after the slot was freed")
		}
		time.Sleep(time.Millisecond)
	}
	c, _ = claim()
	if err := os.WriteFile(l.release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	if c.Activity != "approve: gate" {
		t.Fatalf("claim while holding the gate slot = %+v, want approve: gate", c)
	}
	if remoteRefs(t, bare)["refs/heads/review/g1/a"] == "" {
		t.Fatal("review/g1/a was not pushed")
	}
}
