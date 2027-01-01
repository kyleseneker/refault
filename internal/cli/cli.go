// Package cli implements the refault command.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/kyleseneker/refault/internal/meter"
)

// Version is set at build time.
var Version = "dev"

const usage = `refault measures how much memory a cgroup needs.

  refault measure [flags] DIR   measure one cgroup v2 directory and print the result
  refault agent [flags]         measure the opted-in pods of this Kubernetes node and export metrics
  refault version               print the version

Run a command with -h for its flags.
`

type command func(ctx context.Context, args []string, stdout, stderr io.Writer) error

var commands = map[string]command{
	"measure": measure,
	"agent":   runAgent,
	"version": func(_ context.Context, _ []string, stdout, _ io.Writer) error {
		_, err := fmt.Fprintln(stdout, Version)
		return err
	},
}

// Run runs the command in args and returns the exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || commands[args[0]] == nil {
		fmt.Fprint(stderr, usage)
		return 2
	}
	err := commands[args[0]](ctx, args[1:], stdout, stderr)
	switch {
	case err == nil || errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		return 2
	}
	fmt.Fprintln(stderr, "refault:", err)
	return 1
}

// errUsage means that the flag package or the command has already told the user what is wrong.
var errUsage = errors.New("usage")

// parse reads flags and checks that exactly want arguments follow.
func parse(fs *flag.FlagSet, args []string, stderr io.Writer, want int) error {
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if fs.NArg() != want {
		fmt.Fprintf(stderr, "%s: want %d arguments, got %d\n", fs.Name(), want, fs.NArg())
		fs.Usage()
		return errUsage
	}
	return nil
}

// meterFlags adds the flags of a measurement to fs. The result is complete once fs is parsed.
func meterFlags(fs *flag.FlagSet) (cfg *meter.Config, tick *time.Duration, blind *bool) {
	c := meter.DefaultConfig()
	fs.DurationVar(&c.Horizon, "horizon", c.Horizon, "how long memory may sit unused before it counts as not needed")
	fs.Uint64Var(&c.Burst, "burst", c.Burst, "most hot cache, in bytes, to evict at once, along with a quarter of the cache, to test what lies behind it")
	fs.Float64Var(&c.StallBudget, "stall", c.StallBudget, "extra share of time that tasks may stall before a round stops evicting; with 1, nothing stops it, and on a slow disk the need can come out too low")
	tick = fs.Duration("tick", 2*time.Second, "time between samples during a measurement, at most a 30th of -horizon")
	blind = fs.Bool("without-pressure", false,
		"measure even if the kernel has no pressure accounting; nothing would stop a measurement that slows tasks down, and on a slow disk the need can come out too low")
	return &c, tick, blind
}

// checkMeter refuses values of the flags of meterFlags that no measurement works with. Others are only unusual: -stall 1
// lets nothing stop a round, and with -burst 0 none evicts hot cache to test what lies behind it.
func checkMeter(cfg *meter.Config, tick time.Duration) error {
	switch {
	case cfg.Horizon <= 0:
		return errors.New("-horizon must be above 0")
	case tick <= 0:
		return errors.New("-tick must be above 0")
	case math.IsNaN(cfg.StallBudget) || cfg.StallBudget < 0:
		return errors.New("-stall must be at least 0")
	}
	return nil
}
