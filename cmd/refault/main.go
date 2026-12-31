// Command refault measures how much memory a cgroup needs.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"k8s.io/klog/v2"

	"github.com/kyleseneker/refault/internal/cli"
)

var exit = os.Exit // replaced in tests

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The agent's Kubernetes client logs through klog, whose logger has to be set before anything else runs.
	klog.SetSlogLogger(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	exit(cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}
