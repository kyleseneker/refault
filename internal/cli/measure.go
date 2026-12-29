package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"

	"github.com/kyleseneker/inseam/internal/cgroup"
	"github.com/kyleseneker/inseam/internal/meter"
)

// report is the output of the measure command. Sizes are bytes.
type report struct {
	Result     meter.Phase `json:"result"`
	Need       uint64      `json:"need"`
	Fixed      uint64      `json:"fixed"`
	Cache      uint64      `json:"cache"`
	Slack      uint64      `json:"slack"`
	Usage      uint64      `json:"usageBefore"`
	WorkingSet uint64      `json:"workingSetBefore"`
	Rounds     int         `json:"rounds"`
	Evicted    uint64      `json:"evicted"`
	Returned   uint64      `json:"returned"`
}

func measure(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("inseam measure", flag.ContinueOnError)
	cfg, tick := meterFlags(fs)
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := parse(fs, args, stderr, 1); err != nil {
		return err
	}
	g, err := cgroup.Open(fs.Arg(0))
	if err != nil {
		return err
	}
	var first, last cgroup.Sample
	round := -1
	status, err := meter.Run(ctx, g, *cfg, *tick, func(s cgroup.Sample, st meter.Status) {
		if last = s; first.Time.IsZero() {
			first = s
		}
		if st.Rounds != round {
			round = st.Rounds
			fmt.Fprintf(stderr, "round %d: %d MiB in use, %d MiB of it cache\n", round, mib(s.Current), mib(s.Cache()))
		}
	})
	if err != nil {
		return err
	}
	r := report{
		Result: status.Phase, Need: status.Need(last), Fixed: last.Fixed(), Cache: status.Cache, Slack: status.Slack,
		Usage: first.Current, WorkingSet: first.WorkingSet(),
		Rounds: status.Rounds, Evicted: status.Evicted, Returned: status.Returned,
	}
	if *asJSON {
		return json.NewEncoder(stdout).Encode(r)
	}
	return r.print(stdout, cfg)
}

func (r report) print(w io.Writer, cfg *meter.Config) error {
	if r.Result == meter.Constrained {
		_, err := fmt.Fprintf(w, "need: more than the %d MiB in use; it is already short of memory\n", mib(r.Need))
		return err
	}
	slack := ""
	if r.Slack > 0 {
		slack = fmt.Sprintf(" (up to %d MiB of it untested; a larger -burst tests it)", mib(r.Slack))
	}
	_, err := fmt.Fprintf(w, `need: %d MiB%s
  %6d MiB heap and other fixed memory
  %6d MiB cache used within %s
before: %d MiB in use, working set %d MiB
cost: %d MiB read back after eviction
`, mib(r.Need), slack, mib(r.Fixed), mib(r.Cache), cfg.Horizon, mib(r.Usage), mib(r.WorkingSet), mib(r.Returned))
	return err
}

func mib(bytes uint64) uint64 { return (bytes + 1<<19) >> 20 }
