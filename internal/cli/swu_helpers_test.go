package cli

import "github.com/msidorkevich/mill/internal/testenv"

// swuGo runs fn in a goroutine and returns a channel that receives fn's result and the End of
// waits for a state fn should reach, named what. The End is closed once fn has returned, after
// its result is on the channel, or once its goroutine exited without returning.
func swuGo[T any](what string, fn func() T) (<-chan T, testenv.End) {
	done := make(chan T, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		done <- fn()
	}()
	return done, testenv.End{What: what, C: exited}
}
