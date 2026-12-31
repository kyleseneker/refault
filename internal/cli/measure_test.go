package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kyleseneker/refault/internal/meter"
)

// cgroupDir returns files that look like a cgroup with heap and no cache to speak of, which settles without a round.
func cgroupDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"memory.current": "104857600\n", "memory.stat": "file 1048576\ninactive_file 1048576\n", "memory.reclaim": "",
		"memory.pressure": "some total=0\n", "io.pressure": "some total=0\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestMeasure(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	fast := []string{"-horizon", "20ms", "-tick", "5ms"}
	noPressure := cgroupDir(t)
	if err := os.Remove(filepath.Join(noPressure, "io.pressure")); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		ctx  context.Context
		args []string
		want string
		err  string
	}{
		{name: "text", args: append(fast, cgroupDir(t)), want: "result: settled\nneed: 100 MiB\n      99 MiB heap"},
		{name: "json", args: append(fast, "-json", cgroupDir(t)), want: `{"result":"settled","need":104857600,"fixed":103809024,"cache":1048576,`},
		{name: "interrupted", ctx: cancelled, args: []string{cgroupDir(t)}, err: "context canceled"},
		{name: "no directory", err: "usage"},
		{name: "no horizon", args: []string{"-horizon", "0", cgroupDir(t)}, err: "-horizon"},
		{name: "no tick", args: []string{"-tick", "0", cgroupDir(t)}, err: "-tick"},
		{name: "no pressure accounting", args: append(fast, noPressure), err: "psi=1"},
		{name: "no pressure accounting, as agreed", args: append(fast, "-without-pressure", noPressure), want: "result: settled\nneed: 100 MiB"},
		{name: "not a cgroup", args: []string{t.TempDir()}, err: "not a cgroup"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.ctx == nil {
				tt.ctx = t.Context()
			}
			var stdout, stderr bytes.Buffer
			err := measure(tt.ctx, tt.args, &stdout, &stderr)
			if (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) {
				t.Errorf("error = %v, want %q", err, tt.err)
			}
			if !strings.HasPrefix(stdout.String(), tt.want) {
				t.Errorf("printed %q, want %q", &stdout, tt.want)
			}
		})
	}
}

func TestPrint(t *testing.T) {
	const m = 1 << 20
	r := report{Result: meter.Settled, Need: 154 * m, Fixed: 54 * m, Cache: 100 * m, Usage: 354 * m, WorkingSet: 53 * m, Returned: 56 * m}
	untested, unsettled, constrained := r, r, r
	outOfReach := report{Result: meter.Settled, Need: 1306 * m, Fixed: 54 * m, Cache: 1252 * m, Slack: 750 * m,
		SlackParts: slackParts{Mapped: 750 * m}, Burst: 628 * m, Usage: 1304 * m, WorkingSet: 804 * m, Returned: 250 * m}
	allOfIt := outOfReach
	allOfIt.Burst = 1200 * m
	untested.Slack, untested.SlackParts = 20*m, slackParts{Mapped: 12 * m, New: 5 * m, Room: 3 * m}
	unsettled.Result, constrained.Result = meter.Unsettled, meter.Constrained
	const parts = `      54 MiB heap and other fixed memory
     100 MiB cache used within 1m0s
`
	const rest = `before: 354 MiB in use, working set 53 MiB
cost: 56 MiB read back after eviction
`
	tooSmall := func(burst string) string {
		return `result: settled
need: 1306 MiB (up to 750 MiB of it untested)
      54 MiB heap and other fixed memory
    1252 MiB cache used within 1m0s
untested:
     750 MiB mapped files that no eviction reached, in use or not
to test the mapped files, use -burst ` + burst + ` at once, maybe more than once, and what is in use has to be read back
before: 1304 MiB in use, working set 804 MiB
cost: 250 MiB read back after eviction
`
	}
	tests := []struct {
		name string
		r    report
		want string
	}{
		{name: "settled", r: r, want: "result: settled\nneed: 154 MiB\n" + parts + rest},
		{name: "partly untested", r: untested, want: "result: settled\nneed: 154 MiB (up to 20 MiB of it untested)\n" + parts + `untested:
      12 MiB mapped files that no eviction reached, in use or not
       5 MiB new data that had no turn for eviction, in use or not
       3 MiB room for a burst of new data like the largest one seen
` + rest},
		{name: "a larger burst would tell", r: outOfReach, want: tooSmall("658505728\n  it evicts some 941 MiB")},
		{name: "a larger burst would evict all there is", r: allOfIt, want: tooSmall("1258291200\n  it evicts some 1252 MiB")},
		{name: "unsettled", r: unsettled, want: "result: unsettled; use kept changing or stalls got in the way, so the need is a high estimate " +
			"and all of its cache is uncertain\nneed: 154 MiB\n" + parts + rest},
		{name: "constrained", r: constrained, want: "result: constrained\nneed: more than the 154 MiB in use; it is already short of memory\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got bytes.Buffer
			if err := tt.r.print(&got, &meter.Config{Horizon: time.Minute, MaxStep: 0.25}); err != nil {
				t.Fatal(err)
			}
			if got.String() != tt.want {
				t.Errorf("printed\n%s\nwant\n%s", &got, tt.want)
			}
		})
	}
}
