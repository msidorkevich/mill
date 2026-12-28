// Command mill is a deterministic task-graph harness for coding agents.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/msidorkevich/mill/internal/cli"
)

func main() {
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "mill: %v\n", err)
		os.Exit(cli.ExitError)
	}
	// SIGINT, SIGTERM and SIGHUP cancel the context with a cause naming the signal, so the
	// command can say which one stopped it.
	ctx, cancel := context.WithCancelCause(context.Background())
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for sig := range sigs {
			cancel(cli.SignalError{Signal: sig})
		}
	}()
	code := cli.Run(ctx, cli.Env{Stdout: os.Stdout, Stderr: os.Stderr, Dir: dir, RunWatch: true}, os.Args[1:])
	signal.Stop(sigs)
	cancel(nil)
	os.Exit(code)
}
