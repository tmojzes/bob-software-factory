// Command factory builds features with Bob: see docs/factory.md.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/tmojzes/bob-software-factory/internal/cli"
)

func main() {
	// A terminal that is closed stops it as Ctrl-C does.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	// A second signal ends the program at once.
	context.AfterFunc(ctx, stop)
	os.Exit(cli.Main(ctx, os.Args[1:], os.Stdout, os.Stderr))
}
