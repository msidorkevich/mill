package gitx

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestCheckRemoteTrackingBranchPresentAndMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := repo(t)
	mustRun(t, ctx, r, "update-ref", "refs/remotes/origin/main", "main")
	if err := CheckRemoteTrackingBranch(ctx, r, "origin", "main"); err != nil {
		t.Fatalf("present ref: %v; want nil", err)
	}
	mustRun(t, ctx, r, "update-ref", "-d", "refs/remotes/origin/main")
	err := CheckRemoteTrackingBranch(ctx, r, "origin", "main")
	var me *MissingRemoteBranchError
	if !errors.As(err, &me) || me.Remote != "origin" || me.Branch != "main" {
		t.Fatalf("deleted ref: %v; want a *MissingRemoteBranchError for origin/main", err)
	}
}

func TestCheckRemoteTrackingBranchFailsPlainWhenGitFails(t *testing.T) {
	t.Parallel()
	err := CheckRemoteTrackingBranch(context.Background(), t.TempDir()+"/nope", "origin", "main")
	var me *MissingRemoteBranchError
	if err == nil || errors.As(err, &me) {
		t.Fatalf("err = %v; want a plain error", err)
	}
}

func TestMissingRemoteBranchErrorText(t *testing.T) {
	t.Parallel()
	e := &MissingRemoteBranchError{Remote: "origin", Branch: "main"}
	if got := e.Error(); got != "remote origin has no branch main" {
		t.Fatalf("Error() = %q", got)
	}
	cause := errors.New("boom")
	e.Err = cause
	if got := e.Error(); got != "remote origin has no branch main: boom" {
		t.Fatalf("Error() = %q", got)
	}
	var me *MissingRemoteBranchError
	if !errors.Is(e, cause) || !errors.As(fmt.Errorf("wrap: %w", e), &me) {
		t.Fatal("error does not unwrap to its cause or satisfy errors.As when wrapped")
	}
}
