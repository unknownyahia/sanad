// Command sanad is the command line of the platform. docs/cli.md is its reference.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"sanad.internal/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Run(ctx, cli.System(), os.Args[1:])
	stop()
	os.Exit(code)
}
