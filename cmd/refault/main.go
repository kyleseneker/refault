// Command refault measures how much memory a cgroup needs.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/kyleseneker/refault/internal/cli"
)

var exit = os.Exit // replaced in tests

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	exit(cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}
