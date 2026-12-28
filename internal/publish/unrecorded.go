package publish

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// keepGoingPush pushes sha, the commit of tree on st's parent, to the review branch of task t
// and returns the commit the branch is at afterwards. A push that fails because an earlier
// publish of mill pushed and died before recording it is made good: a remote commit that is
// the same publish is returned instead of sha, and one mill published after the recorded
// commit is replaced by sha, with the lease on it. Otherwise the error is the one of the failed push.
func keepGoingPush(ctx context.Context, o Options, t store.Task, br store.Branch, st stack, tree, sha string) (string, error) {
	root, remote, ref := o.Paths.Root, o.Cfg.Remote, ReviewRef(t.ID)
	pushErr := gitx.PushReview(ctx, root, remote, sha, ref, br.PublishedSHA)
	if pushErr == nil {
		return sha, nil
	}
	// A failure to look at the remote commit is no reason to adopt it: the push error stands.
	tip, ok, err := gitx.RemoteBranchSHA(ctx, root, remote, ref)
	if err != nil || !ok {
		return "", pushErr
	}
	// A renew replaces the recorded commit: the branch still at it is not a push to adopt.
	if o.Renew && tip == br.PublishedSHA {
		return "", pushErr
	}
	if err := gitx.FetchRemoteCommit(ctx, root, remote, ref, tip); err != nil {
		return "", pushErr
	}
	ours, err := keepGoingOurs(ctx, o, t.ID, tip)
	if err != nil || !ours {
		return "", pushErr
	}
	same, err := keepGoingSame(ctx, root, tip, tree, st.parentSHA)
	if err != nil {
		return "", pushErr
	}
	how := "nothing was pushed"
	if !same {
		// The lease on the recorded commit was not what failed the push: trying it again is
		// pointless.
		if tip == br.PublishedSHA {
			return "", pushErr
		}
		published, err := keepGoingPublished(ctx, o.Store, t.ID, tip, br.PublishedSHA)
		if err != nil || !published {
			return "", pushErr
		}
		if err := gitx.PushReview(ctx, root, remote, sha, ref, tip); err != nil {
			return "", pushErr
		}
		how = "pushed " + strx.Short(sha) + " over it"
	} else {
		sha = tip
	}
	if o.Out != nil {
		fmt.Fprintf(o.Out, "%s: adopted mill's own unrecorded push of %s to %s/%s; %s\n", t.ID, strx.Short(tip), remote, ref, how)
	}
	return sha, nil
}

// keepGoingOurs reports whether commit's message names task id and this repository, and no
// other, in its Mill-Task and Mill-Repo lines.
func keepGoingOurs(ctx context.Context, o Options, id, commit string) (bool, error) {
	repoID, err := o.Store.RepoID(ctx, o.Paths.Root)
	if err != nil {
		return false, err
	}
	body, err := gitx.Run(ctx, o.Paths.Root, "show", "-s", "--no-show-signature", "--format=%B", commit)
	if err != nil {
		return false, err
	}
	lines := strings.Split(body, "\n")
	only := func(key, value string) bool {
		found := false
		for _, l := range lines {
			if !strings.HasPrefix(l, key) {
				continue
			}
			if l != key+" "+value {
				return false
			}
			found = true
		}
		return found
	}
	return repoID != "" && only("Mill-Task:", id) && only("Mill-Repo:", repoID), nil
}

// keepGoingSame reports whether commit has the given tree and parent as its only parent.
func keepGoingSame(ctx context.Context, root, commit, tree, parent string) (bool, error) {
	out, err := gitx.Run(ctx, root, "show", "-s", "--no-show-signature", "--format=%T %P", commit)
	if err != nil {
		return false, err
	}
	return slices.Equal(strings.Fields(out), []string{tree, parent}), nil
}

// keepGoingPublished reports whether mill published sha for task id after recorded, the commit
// its branch row holds: whether one of its task-published events records sha and, unless
// recorded is empty, comes after the last one of recorded. A remote branch at a commit older
// than recorded was moved back by someone else, so that commit is no unrecorded push.
func keepGoingPublished(ctx context.Context, s *store.Store, id, sha, recorded string) (bool, error) {
	evs, err := s.TaskEvents(ctx, id)
	if err != nil {
		return false, err
	}
	var last, lastRecorded int64 = -1, -1
	for _, e := range evs {
		if e.Kind != "task-published" {
			continue
		}
		var d store.TaskPublishedData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return false, fmt.Errorf("corrupt task-published event %d of %s: %w", e.Seq, id, err)
		}
		switch d.SHA {
		case sha:
			last = e.Seq
		case recorded:
			lastRecorded = e.Seq
		}
	}
	if last < 0 {
		return false, nil
	}
	return recorded == "" || lastRecorded >= 0 && last > lastRecorded, nil
}
