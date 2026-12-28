package cli

import (
	"os"
	"syscall"
)

// SignalError is the cause a signal cancels mill's context with: it names the signal that
// stopped the command.
type SignalError struct {
	Signal os.Signal
}

// Error says which signal stopped the command, e.g. "stopped by SIGTERM".
func (e SignalError) Error() string {
	return "stopped by " + signalName(e.Signal)
}

// signalName is the conventional name of sig (SIGINT, SIGTERM, SIGHUP), or its description
// for any other signal.
func signalName(sig os.Signal) string {
	switch sig {
	case os.Interrupt:
		return "SIGINT"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGHUP:
		return "SIGHUP"
	case nil:
		return "a signal"
	}
	return sig.String()
}
