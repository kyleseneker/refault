package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"

	"github.com/kyleseneker/refault/internal/cgroup"
	"github.com/kyleseneker/refault/internal/meter"
)

// report is the output of the measure command. Sizes are bytes.
type report struct {
	Result     meter.Phase `json:"result"`
	Need       uint64      `json:"need"`
	Fixed      uint64      `json:"fixed"`
	Cache      uint64      `json:"cache"`
	Slack      uint64      `json:"slack"`
	SlackParts slackParts  `json:"slackParts"`
	Burst      uint64      `json:"suggestedBurst"` // for -burst, to test the mapped part of the slack; zero for none
	Usage      uint64      `json:"usageBefore"`
	WorkingSet uint64      `json:"workingSetBefore"`
	Rounds     int         `json:"rounds"`
	Evicted    uint64      `json:"evicted"`
	Returned   uint64      `json:"returned"`
}

// slackParts is a meter.Slack, whose parts add up to the slack of the report.
type slackParts struct {
	Mapped uint64 `json:"mapped"`
	New    uint64 `json:"new"`
	Room   uint64 `json:"room"`
}

func measure(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("refault measure", flag.ContinueOnError)
	cfg, tick, blind := meterFlags(fs)
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := parse(fs, args, stderr, 1); err != nil {
		return err
	}
	if err := checkMeter(cfg, *tick); err != nil {
		return err
	}
	g, err := cgroup.Open(fs.Arg(0), *blind)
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
		Result: status.Phase, Need: status.Need(last), Fixed: last.Fixed(), Cache: status.Cache,
		Slack: status.Slack.Total(), SlackParts: slackParts(status.Slack), Burst: status.Burst,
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
		_, err := fmt.Fprintf(w, "result: %s\nneed: more than the %d MiB in use; it is already short of memory\n", r.Result, mib(r.Need))
		return err
	}
	doubt := ""
	if r.Result == meter.Unsettled {
		doubt = "; use kept changing or stalls got in the way, so the need is a high estimate and all of its cache is uncertain"
	}
	slack, parts := "", ""
	if r.Slack > 0 {
		slack = fmt.Sprintf(" (up to %d MiB of it untested)", mib(r.Slack))
		parts = "untested:\n"
	}
	for _, p := range []struct {
		bytes uint64
		what  string
	}{
		{r.SlackParts.Mapped, "mapped files that no eviction reached, in use or not"},
		{r.SlackParts.New, "new data that had no turn for eviction, in use or not"},
		{r.SlackParts.Room, "room for a burst of new data like the largest one seen"},
	} {
		if p.bytes > 0 {
			parts += fmt.Sprintf("  %6d MiB %s\n", mib(p.bytes), p.what)
		}
	}
	if r.Burst > 0 {
		atOnce := min(r.Burst+uint64(cfg.MaxStep*float64(r.Cache)), r.Cache)
		parts += fmt.Sprintf("to test the mapped files, use -burst %d\n"+
			"  it evicts some %d MiB at once, maybe more than once, and what is in use has to be read back\n", r.Burst, mib(atOnce))
	}
	_, err := fmt.Fprintf(w, `result: %s%s
need: %d MiB%s
  %6d MiB heap and other fixed memory
  %6d MiB cache used within %s
%sbefore: %d MiB in use, working set %d MiB
cost: %d MiB read back after eviction
`, r.Result, doubt, mib(r.Need), slack, mib(r.Fixed), mib(r.Cache), cfg.Horizon, parts, mib(r.Usage), mib(r.WorkingSet), mib(r.Returned))
	return err
}

func mib(bytes uint64) uint64 { return (bytes + 1<<19) >> 20 }
