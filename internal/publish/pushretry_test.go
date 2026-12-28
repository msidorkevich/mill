package publish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// prtHook installs a pre-receive hook in bare that prints msg and fails the first failing
// pushes (all of them when failing is negative). It counts the pushes in the file it returns.
func prtHook(t *testing.T, bare, msg string, failing int) (count string) {
	t.Helper()
	count = filepath.Join(t.TempDir(), "count")
	script := fmt.Sprintf(`#!/bin/sh
n=$(cat %[1]q 2>/dev/null || echo 0)
n=$((n+1))
echo $n > %[1]q
if [ %[3]d -lt 0 ] || [ $n -le %[3]d ]; then
	echo %[2]q >&2
	exit 1
fi
`, count, msg, failing)
	hooks := filepath.Join(bare, "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	testenv.WriteExecutable(t, filepath.Join(hooks, "pre-receive"), []byte(script))
	return count
}

func prtPushes(t *testing.T, count string) int {
	t.Helper()
	b, err := os.ReadFile(count)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if _, err := fmt.Sscan(string(b), &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// prtSleeps makes o record the sleeps it is asked for instead of waiting.
func prtSleeps(o *Options) *[]time.Duration {
	var got []time.Duration
	o.PushRetry.Sleep = func(ctx context.Context, d time.Duration) error {
		got = append(got, d)
		return nil
	}
	return &got
}

func TestPushRetryPublishesAfterTransientRefusals(t *testing.T) {
	t.Parallel()
	o, bare, _ := fixture(t)
	count := prtHook(t, bare, "remote: fatal error in commit_refs_rules", 2)
	sleeps := prtSleeps(&o)
	var out bytes.Buffer
	o.Out = &out
	res, err := Publish(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if n := prtPushes(t, count); n != 3 {
		t.Errorf("%d pushes, want 3", n)
	}
	if got := git(t, bare, "rev-parse", "refs/heads/review/t1"); got != res.SHA {
		t.Errorf("remote review/t1 = %s, want %s", got, res.SHA)
	}
	if tk, _ := o.Store.GetTask(context.Background(), "t1"); tk.Status != store.TaskPublished {
		t.Errorf("status = %s", tk.Status)
	}
	if want := []time.Duration{5 * time.Second, 10 * time.Second}; fmt.Sprint(*sleeps) != fmt.Sprint(want) {
		t.Errorf("sleeps = %v, want %v", *sleeps, want)
	}
	if n := strings.Count(out.String(), "refused by the forge"); n != 2 {
		t.Errorf("%d retry lines, want 2:\n%s", n, &out)
	}
	for _, want := range []string{"t1: push to origin/review/t1 refused by the forge (fatal error in commit_refs_rules); retrying in 5s (try 2 of 4)", "retrying in 5s (try 2 of 4)", "retrying in 10s (try 3 of 4)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, &out)
		}
	}
}

func TestPushRetryFailsAtOnceOnPermanentRefusal(t *testing.T) {
	t.Parallel()
	o, bare, _ := fixture(t)
	count := prtHook(t, bare, "protected branch hook declined", -1)
	sleeps := prtSleeps(&o)
	_, err := Publish(context.Background(), o)
	if err == nil {
		t.Fatal("publish succeeded")
	}
	if n := prtPushes(t, count); n != 1 {
		t.Errorf("%d pushes, want 1", n)
	}
	if len(*sleeps) != 0 {
		t.Errorf("slept %v, want no sleep", *sleeps)
	}
	var pe *PushRefusedError
	if !errors.As(err, &pe) || pe.Tries != 1 || pe.Retryable {
		t.Errorf("error %v (%+v), want a PushRefusedError of 1 try, not retryable", err, pe)
	}
}

func TestPushRetryGivesUpAfterTheLimit(t *testing.T) {
	t.Parallel()
	o, bare, _ := fixture(t)
	count := prtHook(t, bare, "remote: fatal error in commit_refs_rules", -1)
	sleeps := prtSleeps(&o)
	o.PushRetry.Tries = 3
	_, err := Publish(context.Background(), o)
	var pe *PushRefusedError
	if !errors.As(err, &pe) {
		t.Fatalf("error %v is no PushRefusedError", err)
	}
	if pe.Tries != 3 || !pe.Retryable || pe.Ref != "review/t1" || pe.Remote != "origin" {
		t.Errorf("PushRefusedError = %+v, want 3 tries, retryable, origin review/t1", pe)
	}
	if !strings.Contains(err.Error(), "fatal error in commit_refs_rules") || !strings.Contains(err.Error(), "push review/t1 to origin") {
		t.Errorf("error text lost the push error: %v", err)
	}
	if n := prtPushes(t, count); n != 3 {
		t.Errorf("%d pushes, want 3", n)
	}
	if len(*sleeps) != 2 {
		t.Errorf("slept %v, want 2 sleeps", *sleeps)
	}
}

func TestPushRetryStopsWhenContextEndsInBackoff(t *testing.T) {
	t.Parallel()
	o, bare, _ := fixture(t)
	count := prtHook(t, bare, "remote: fatal error in commit_refs_rules", -1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o.PushRetry.Sleep = func(ctx context.Context, d time.Duration) error {
		cancel()
		return ctx.Err()
	}
	_, err := Publish(ctx, o)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the context error", err)
	}
	if n := prtPushes(t, count); n != 1 {
		t.Errorf("%d pushes, want 1", n)
	}
}
