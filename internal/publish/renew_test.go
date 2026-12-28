package publish

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rnwPublished is the fixture with t1 published once and both hooks logging; it returns the
// options, the bare remote, the published commit and the hook log.
func rnwPublished(t *testing.T) (o Options, bare, sha, log string) {
	t.Helper()
	o, bare, _ = fixture(t)
	log = hookLog(t, &o)
	res, err := Publish(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	return o, bare, res.SHA, log
}

// rnwEventSHAs is the sha of every task-published event of id, in order.
func rnwEventSHAs(t *testing.T, s *store.Store, id string) []string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if e.Kind != "task-published" {
			continue
		}
		var d map[string]string
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d["sha"])
	}
	return out
}

// rnwRenew renews t1 and checks that the new commit has old's tree and parent, a different
// id, and is what the remote, the branch record and the last task-published event name.
func rnwRenew(t *testing.T, o Options, bare, old string) Result {
	t.Helper()
	ctx := context.Background()
	o.Renew = true
	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if res.SHA == old {
		t.Fatalf("renewed publish pushed %s, the old commit itself", old)
	}
	if !res.Republish {
		t.Errorf("result = %+v, want a republish", res)
	}
	if got, want := git(t, bare, "rev-parse", res.SHA+"^{tree}"), git(t, bare, "rev-parse", old+"^{tree}"); got != want {
		t.Errorf("renewed tree = %s, want the old tree %s", got, want)
	}
	if got, want := git(t, bare, "rev-parse", res.SHA+"^"), git(t, bare, "rev-parse", old+"^"); got != want {
		t.Errorf("renewed parent = %s, want the old parent %s", got, want)
	}
	if got := git(t, bare, "rev-parse", "refs/heads/review/t1"); got != res.SHA {
		t.Errorf("remote review/t1 = %s, want %s", got, res.SHA)
	}
	br, err := o.Store.GetBranch(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if br.PublishedSHA != res.SHA || br.PublishedRef != "review/t1" {
		t.Errorf("branch published = %s %s, want review/t1 %s", br.PublishedRef, br.PublishedSHA, res.SHA)
	}
	shas := rnwEventSHAs(t, o.Store, "t1")
	if len(shas) == 0 || shas[len(shas)-1] != res.SHA {
		t.Errorf("task-published events = %v, want the last at %s", shas, res.SHA)
	}
	tk, err := o.Store.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskPublished {
		t.Errorf("status = %s, want published", tk.Status)
	}
	return res
}

func TestRenewPushesUnchangedTaskAgainWithNewSHA(t *testing.T) {
	t.Parallel()
	o, bare, old, log := rnwPublished(t)
	res := rnwRenew(t, o, bare, old)
	if shas := rnwEventSHAs(t, o.Store, "t1"); len(shas) != 2 || shas[0] != old || shas[1] != res.SHA {
		t.Errorf("task-published events = %v, want [%s %s]", shas, old, res.SHA)
	}
	br, err := o.Store.GetBranch(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if br.PublishedSHA == old {
		t.Errorf("branch still records the old published commit %s", old)
	}
	docs := hookDocs(t, log)
	if len(docs) != 2 || docs[1]["event"] != "update" || docs[1]["head_sha"] != res.SHA {
		t.Errorf("hook documents = %v, want an update at %s after the publish", docs, res.SHA)
	}
}

func TestRenewTwiceGivesDistinctSHAs(t *testing.T) {
	t.Parallel()
	// No sleep between the renews: their ids differ even within the same second.
	o, bare, old, _ := rnwPublished(t)
	first := rnwRenew(t, o, bare, old)
	second := rnwRenew(t, o, bare, first.SHA)
	if second.SHA == old || second.SHA == first.SHA {
		t.Errorf("shas %s, %s, %s are not distinct", old, first.SHA, second.SHA)
	}
}

func TestRenewRefusesTaskThatIsNotPublished(t *testing.T) {
	t.Parallel()
	o, bare, _ := fixture(t)
	o.Renew = true
	_, err := Publish(context.Background(), o)
	var re *RefusedError
	if !errors.As(err, &re) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if !strings.Contains(re.Msg, "no published commit") || !strings.Contains(re.Msg, "mill review approve t1") {
		t.Errorf("refusal %q does not say what to do", re.Msg)
	}
	if out := git(t, bare, "branch", "--list", "review/t1"); out != "" {
		t.Errorf("remote has review/t1 after a refused renew: %q", out)
	}
	if shas := rnwEventSHAs(t, o.Store, "t1"); len(shas) != 0 {
		t.Errorf("task-published events = %v, want none", shas)
	}
}

func TestRenewOffKeepsNothingToPublishRefusal(t *testing.T) {
	t.Parallel()
	o, bare, old, _ := rnwPublished(t)
	_, err := Publish(context.Background(), o)
	if sha, ok := AlreadyPublished(err); !ok || sha != old {
		t.Fatalf("err = %v, want the already-published refusal at %s", err, old)
	}
	if !strings.Contains(err.Error(), "nothing to publish") {
		t.Errorf("err = %v, want 'nothing to publish'", err)
	}
	if got := git(t, bare, "rev-parse", "refs/heads/review/t1"); got != old {
		t.Errorf("remote review/t1 = %s, want the unchanged %s", got, old)
	}
}

func TestRenewFailsWhenPushIsRejectedAtOldCommit(t *testing.T) {
	t.Parallel()
	// The remote rejects every push while review/t1 is still at the published commit: the
	// lease holds, so the renew must fail and never adopt the old commit as its publish.
	o, bare, old, log := rnwPublished(t)
	testenv.WriteExecutable(t, filepath.Join(bare, "hooks", "pre-receive"),
		[]byte("#!/bin/sh\ncat >/dev/null\necho 'rejected by the test' >&2\nexit 1\n"))
	o.Renew = true
	if res, err := Publish(context.Background(), o); err == nil {
		t.Fatalf("renew with a rejected push published %s, want an error", res.SHA)
	}
	if got := git(t, bare, "rev-parse", "refs/heads/review/t1"); got != old {
		t.Errorf("remote review/t1 = %s, want the unchanged %s", got, old)
	}
	br, err := o.Store.GetBranch(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if br.PublishedSHA != old {
		t.Errorf("branch published = %s, want the unchanged %s", br.PublishedSHA, old)
	}
	if shas := rnwEventSHAs(t, o.Store, "t1"); len(shas) != 1 || shas[0] != old {
		t.Errorf("task-published events = %v, want only the first publish at %s", shas, old)
	}
	if docs := hookDocs(t, log); len(docs) != 1 {
		t.Errorf("hook documents = %v, want only the first publish's", docs)
	}
}
