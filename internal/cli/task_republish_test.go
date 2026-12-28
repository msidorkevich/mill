package cli

import (
	"regexp"
	"strings"
	"testing"
)

// trpPublished makes the chain goal g2 with g2/a published to a bare remote; g2/b stays verified.
func trpPublished(t *testing.T) (root, bare string) {
	t.Helper()
	root, bare = chainPublished(t, false)
	if r := run(t, root, nil, "review", "approve", "g2/a"); r.code != ExitOK {
		t.Fatalf("approve g2/a: %+v", r)
	}
	return root, bare
}

func TestTaskRepublishPushesNewCommitWithSameTree(t *testing.T) {
	t.Parallel()
	root, bare := trpPublished(t)
	old := remoteRefs(t, bare)["refs/heads/review/g2/a"]
	if old == "" {
		t.Fatal("review/g2/a was not pushed")
	}

	r := run(t, root, nil, "task", "republish", "g2/a")
	if r.code != ExitOK {
		t.Fatalf("republish: %+v", r)
	}
	now := remoteRefs(t, bare)["refs/heads/review/g2/a"]
	if now == old {
		t.Fatalf("remote ref stayed at %s", old)
	}
	if got, want := gitC(t, bare, "rev-parse", now+"^{tree}"), gitC(t, bare, "rev-parse", old+"^{tree}"); got != want {
		t.Errorf("tree = %s, want the old tree %s", got, want)
	}
	m := regexp.MustCompile(`(?m)^g2/a: pushed again at ([0-9a-f]+) on origin/review/g2/a; CI starts on the new commit$`).FindStringSubmatch(r.stdout)
	if m == nil {
		t.Fatalf("stdout lacks the pushed-again line:\n%s", r.stdout)
	}
	if !strings.HasPrefix(now, m[1]) {
		t.Errorf("printed sha %s is not a prefix of the pushed %s", m[1], now)
	}
}

func TestTaskRepublishRefusesTaskThatIsNotPublished(t *testing.T) {
	t.Parallel()
	root, bare := trpPublished(t)
	before := remoteRefs(t, bare)

	r := run(t, root, nil, "task", "republish", "g2/b")
	if r.code == ExitOK {
		t.Fatalf("republish of a verified task succeeded: %+v", r)
	}
	if !strings.Contains(r.stderr, "g2/b is verified") {
		t.Errorf("stderr does not name the status:\n%s", r.stderr)
	}
	if after := remoteRefs(t, bare); len(after) != len(before) {
		t.Errorf("remote refs changed: %v -> %v", before, after)
	}
}

func TestTaskRepublishFailsForUnknownTask(t *testing.T) {
	t.Parallel()
	root, _ := trpPublished(t)
	r := run(t, root, nil, "task", "republish", "g2/nope")
	if r.code == ExitOK {
		t.Fatalf("republish of an unknown task succeeded: %+v", r)
	}
	if !strings.Contains(r.stderr, "g2/nope") {
		t.Errorf("stderr does not name the task:\n%s", r.stderr)
	}
}

func TestTaskRepublishUsageListsIt(t *testing.T) {
	t.Parallel()
	r := run(t, t.TempDir(), nil, "task", "--help")
	if !strings.Contains(r.stdout, "mill task republish <id>") {
		t.Errorf("usage lacks republish:\n%s", r.stdout)
	}
}
