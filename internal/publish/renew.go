package publish

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// renewTrailer is the message trailer that sets a renewed publish (Options.Renew) apart from
// the commit it replaces: the commit has the same tree and parent, and the trailer's count,
// one more than the old commit's, gives it a different id.
const renewTrailer = "Mill-Republished"

// checkRenew refuses Options.Renew for a task that is not published: there is no published
// commit to push again.
func checkRenew(o Options, t store.Task, br store.Branch) error {
	if !o.Renew || (store.IsPublished(t.Status) && br.PublishedSHA != "") {
		return nil
	}
	return refuse(ruleStatus, "task %s is %s and has no published commit to push again; get it verified and publish it with `mill review approve %s` first",
		t.ID, t.Status, t.ID)
}

// renewMessage is msg with the renew trailer that gives the commit replacing the published
// commit old (same tree and parent) a different id: its count is one more than old's.
func renewMessage(ctx context.Context, root, id, msg, old string) (string, error) {
	oldMsg, err := gitx.Run(ctx, root, "log", "-1", "--format=%B", old)
	if err != nil {
		return "", fmt.Errorf("read the message of the published commit %s of %s to renew it: %w; fetch it and publish again", strx.Short(old), id, err)
	}
	n := renewCount(oldMsg) + 1
	return strings.TrimRight(msg, "\n") + fmt.Sprintf("\n%s: %d\n", renewTrailer, n), nil
}

// renewCount is the count of the last renew trailer in msg, 0 when it has none.
func renewCount(msg string) int {
	n := 0
	for _, line := range strings.Split(msg, "\n") {
		v, ok := strings.CutPrefix(strings.TrimSpace(line), renewTrailer+":")
		if !ok {
			continue
		}
		if c, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			n = c
		}
	}
	return n
}

// renewPush pushes sha like keepGoingPush. A renew whose branch ends at the published commit
// old it was to replace pushed nothing new: that is a failed push, never a publish of old.
func renewPush(ctx context.Context, o Options, t store.Task, br store.Branch, st stack, tree, sha string) (string, error) {
	pushed, err := pushRetry(ctx, o, t, func() (string, error) {
		return keepGoingPush(ctx, o, t, br, st, tree, sha)
	})
	if err == nil && o.Renew && pushed == br.PublishedSHA {
		return "", fmt.Errorf("the renewed commit %s of %s was not pushed and the branch is still at the published commit %s", strx.Short(sha), t.ID, strx.Short(pushed))
	}
	return pushed, err
}

// renewedCommit creates the commit of a renewed publish of id: tree on parent with msg and the
// renew trailer. Its id is never old's.
func renewedCommit(ctx context.Context, root, id, tree, parent, msg, old string) (string, error) {
	msg, err := renewMessage(ctx, root, id, msg, old)
	if err != nil {
		return "", err
	}
	sha, err := gitx.CommitTree(ctx, root, tree, parent, msg)
	if err != nil {
		return "", fmt.Errorf("create the renewed squashed commit: %w", err)
	}
	if sha == old {
		return "", fmt.Errorf("the renewed commit of %s is the published commit %s itself; nothing was pushed, publish %s again", id, strx.Short(old), id)
	}
	return sha, nil
}
