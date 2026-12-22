package sleepwatch

import (
	"testing"
	"time"
)

// readings returns a Clock that yields rs in order.
func readings(rs ...Reading) Clock {
	return func() Reading {
		r := rs[0]
		rs = rs[1:]
		return r
	}
}

func at(wall, mono time.Duration) Reading {
	return Reading{Wall: time.Unix(1000, 0).Add(wall), Mono: mono}
}

func TestSleptWhenWallAdvancesPastMonotonicByMoreThanThreshold(t *testing.T) {
	w := &Watch{Clock: readings(at(0, 0), at(10*time.Minute, 5*time.Second))}
	if !w.Start().Slept() {
		t.Fatal("Slept() = false, want true: wall ran 10m, monotonic 5s")
	}
}

func TestSleptFalseWhenClocksAgree(t *testing.T) {
	w := &Watch{Clock: readings(at(0, 0), at(10*time.Minute, 10*time.Minute))}
	if w.Start().Slept() {
		t.Fatal("Slept() = true, want false")
	}
}

func TestSleptFalseAtOrBelowThreshold(t *testing.T) {
	w := &Watch{Clock: readings(at(0, 0), at(DefaultThreshold, 0))}
	if w.Start().Slept() {
		t.Fatal("Slept() = true for a difference equal to the default threshold")
	}
}

func TestSleptThresholdIsSettable(t *testing.T) {
	w := &Watch{Clock: readings(at(0, 0), at(5*time.Second, 0)), Threshold: time.Second}
	if !w.Start().Slept() {
		t.Fatal("Slept() = false with a 1s threshold and a 5s difference")
	}
}

func TestSleptRealClockDoesNotReportASleepRightAway(t *testing.T) {
	if New().Start().Slept() {
		t.Fatal("Slept() = true for an instant span")
	}
}
