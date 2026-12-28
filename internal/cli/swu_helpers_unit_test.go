package cli

import (
	"runtime"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

func TestSwuGoEndClosesAfterTheResultIsReady(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	done, end := swuGo("fn returned", func() int {
		<-release
		return 7
	})
	if end.What != "fn returned" {
		t.Errorf("End.What = %q, want %q", end.What, "fn returned")
	}
	select {
	case <-end.C:
		t.Fatal("the End closed while fn still ran")
	default:
	}
	close(release)
	testenv.Receive(t, "the End of fn", end.C)
	select {
	case v := <-done:
		if v != 7 {
			t.Errorf("result = %d, want 7", v)
		}
	default:
		t.Fatal("the End closed before fn's result was on the channel")
	}
}

func TestSwuGoEndClosesWhenItsGoroutineExitsWithoutReturning(t *testing.T) {
	t.Parallel()
	done, end := swuGo("fn exited", func() int {
		runtime.Goexit()
		return 0
	})
	testenv.Receive(t, "the End of fn", end.C)
	select {
	case v := <-done:
		t.Fatalf("got result %d from a goroutine that never returned", v)
	default:
	}
}
