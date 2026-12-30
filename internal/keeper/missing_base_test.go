package keeper

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
)

// mbrKeeper is a keeper in a temporary repo whose refs/remotes/origin/main is deleted and whose
// fetch refspec does not bring it back.
func mbrKeeper(t *testing.T) (*keeper, *env) {
	t.Helper()
	e := setupWith(t, "true", runner.Script{})
	git(t, e.root, "config", "remote.origin.fetch", "+refs/heads/mbr-none/*:refs/remotes/origin/mbr-none/*")
	git(t, e.root, "update-ref", "-d", "refs/remotes/origin/main")
	e.o.Fetch = gitx.Fetch
	return &keeper{Options: e.o, upstream: "origin/main"}, e
}

func mbrAssertMissing(t *testing.T, err error) {
	t.Helper()
	var me *gitx.MissingRemoteBranchError
	if !errors.As(err, &me) {
		t.Fatalf("error = %v; want a *gitx.MissingRemoteBranchError", err)
	}
	if me.Remote != "origin" || me.Branch != "main" {
		t.Fatalf("error names %s/%s; want origin/main", me.Remote, me.Branch)
	}
	if !strings.Contains(err.Error(), "remote origin has no branch main") {
		t.Fatalf("error text = %q; want it to contain %q", err, "remote origin has no branch main")
	}
}

func TestMissingBaseLandedMeanwhileReportsTypedReason(t *testing.T) {
	k, _ := mbrKeeper(t)
	landed, err := k.landedMeanwhile(context.Background(), taskID, "publishing it")
	if landed {
		t.Fatal("landed = true; want false")
	}
	mbrAssertMissing(t, err)
	if !strings.HasPrefix(err.Error(), "check whether "+taskID+" merged before publishing it: ") {
		t.Fatalf("error text = %q; want the check-whether prefix", err)
	}
}

func TestMissingBaseCIRestackTargetReportsTypedReason(t *testing.T) {
	k, _ := mbrKeeper(t)
	_, err := k.ciRestackTarget(context.Background(), taskID)
	mbrAssertMissing(t, err)
}
