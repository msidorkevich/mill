// Package sleepwatch detects that the machine slept during a span of work: the wall clock
// moved on by more than the monotonic clock, which stands still while the machine sleeps.
package sleepwatch

import "time"

// DefaultThreshold is how much more the wall clock must advance than the monotonic clock
// for a span to count as slept.
const DefaultThreshold = 30 * time.Second

// Reading is one reading of both clocks.
type Reading struct {
	Wall time.Time     // wall clock, without a monotonic reading
	Mono time.Duration // monotonic time since a fixed point; it does not advance in sleep
}

// Clock reads both clocks.
type Clock func() Reading

// RealClock reads the system clocks.
func RealClock() Clock {
	base := time.Now()
	return func() Reading {
		now := time.Now()
		return Reading{Wall: now.Round(0), Mono: now.Sub(base)}
	}
}

// Watch starts spans on an injected clock.
type Watch struct {
	// Clock reads the clocks; it must be set.
	Clock Clock
	// Threshold is the excess of wall over monotonic elapsed time that counts as a sleep;
	// zero means DefaultThreshold.
	Threshold time.Duration
}

// New returns a Watch on the system clocks with the default threshold.
func New() *Watch { return &Watch{Clock: RealClock()} }

// Span is a stretch of work started by Watch.Start.
type Span struct {
	w     *Watch
	start Reading
}

// Start begins a span.
func (w *Watch) Start() *Span { return &Span{w: w, start: w.Clock()} }

// Slept reports whether the machine slept since the span started: the wall clock elapsed
// more than the monotonic clock by more than the threshold.
func (s *Span) Slept() bool {
	th := s.w.Threshold
	if th == 0 {
		th = DefaultThreshold
	}
	end := s.w.Clock()
	return end.Wall.Sub(s.start.Wall)-(end.Mono-s.start.Mono) > th
}
