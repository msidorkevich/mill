package scheduler

// Awake is a counted sleep assertion (awake.Holder): the machine stays awake while at least
// one Acquire has no matching Release.
type Awake interface {
	// Acquire adds a holder of the assertion. It never fails.
	Acquire()
	// Release removes a holder; the last one ends the assertion.
	Release() error
}

// holdAwake acquires o.Awake for one running item and returns what releases it, once the
// item ended. A failed release is printed. Without Awake both do nothing.
func (s *Scheduler) holdAwake(o Options, what string) (release func()) {
	a := o.Awake
	if a == nil {
		return func() {}
	}
	a.Acquire()
	return func() {
		if err := a.Release(); err != nil {
			s.logf("%s: releasing the sleep assertion failed: %v", what, err)
		}
	}
}
