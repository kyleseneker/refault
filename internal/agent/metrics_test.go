package agent

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"

	"github.com/kyleseneker/refault/internal/meter"
)

func TestCollect(t *testing.T) {
	names := []string{"need_bytes", "need_slack_bytes", "need_slack_part_bytes", "suggested_burst_bytes", "cache_need_bytes", "result", "measured_timestamp_seconds",
		"measuring", "usage_bytes", "fixed_bytes", "working_set_bytes", "evicted_bytes_total", "returned_bytes_total"}
	for i, name := range names {
		names[i] = "refault_container_" + name
	}
	ended := time.Unix(1700000000, 0)
	tests := []struct {
		name            string
		group           *group
		current, result meter.Status
		measuring       bool
		want            map[string]string // metric, with any extra label, to value
	}{
		{name: "before the first measurement", group: &group{cache: 100 * mib},
			want: map[string]string{"measuring": "0", "usage_bytes": "1.572864e+08", "fixed_bytes": "5.24288e+07",
				"working_set_bytes": "5.24288e+07", "evicted_bytes_total": "1000", "returned_bytes_total": "500"}},
		{name: "during the first measurement", group: &group{cache: 100 * mib},
			current: meter.Status{Phase: meter.Watch, Evicted: 20, Returned: 10}, measuring: true,
			want: map[string]string{"measuring": "1", "usage_bytes": "1.572864e+08", "fixed_bytes": "5.24288e+07",
				"working_set_bytes": "5.24288e+07", "evicted_bytes_total": "1020", "returned_bytes_total": "510"}},
		{name: "after a measurement that was stopped", group: &group{cache: 100 * mib},
			current: meter.Status{Phase: meter.Watch, Evicted: 20, Returned: 10},
			want: map[string]string{"measuring": "0", "usage_bytes": "1.572864e+08", "fixed_bytes": "5.24288e+07",
				"working_set_bytes": "5.24288e+07", "evicted_bytes_total": "1020", "returned_bytes_total": "510"}},
		{name: "after a measurement", group: &group{cache: 100 * mib},
			current: meter.Status{Phase: meter.Settled},
			result:  meter.Status{Phase: meter.Settled, Cache: 50 * mib, Slack: meter.Slack{Mapped: 4, New: 2, Room: 1}, Finished: ended},
			want: map[string]string{"measuring": "0", "usage_bytes": "1.572864e+08", "fixed_bytes": "5.24288e+07",
				"working_set_bytes": "5.24288e+07", "evicted_bytes_total": "1000", "returned_bytes_total": "500",
				"need_bytes": "1.048576e+08", "need_slack_bytes": "7",
				"need_slack_part_bytes/mapped": "4", "need_slack_part_bytes/new": "2", "need_slack_part_bytes/room": "1", "cache_need_bytes": "5.24288e+07",
				"result/settled": "1", "measured_timestamp_seconds": "1.7e+09"}},
		{name: "after a measurement with too small a burst", group: &group{cache: 100 * mib},
			result: meter.Status{Phase: meter.Settled, Cache: 50 * mib, Slack: meter.Slack{Mapped: 4}, Burst: 8, Finished: ended},
			want: map[string]string{"measuring": "0", "usage_bytes": "1.572864e+08", "fixed_bytes": "5.24288e+07",
				"working_set_bytes": "5.24288e+07", "evicted_bytes_total": "1000", "returned_bytes_total": "500",
				"need_bytes": "1.048576e+08", "need_slack_bytes": "4", "suggested_burst_bytes": "8",
				"need_slack_part_bytes/mapped": "4", "need_slack_part_bytes/new": "0", "need_slack_part_bytes/room": "0", "cache_need_bytes": "5.24288e+07",
				"result/settled": "1", "measured_timestamp_seconds": "1.7e+09"}},
		{name: "short of memory", group: &group{cache: 100 * mib},
			result: meter.Status{Phase: meter.Constrained, Cache: 100 * mib, Finished: ended},
			want: map[string]string{"measuring": "0", "usage_bytes": "1.572864e+08", "fixed_bytes": "5.24288e+07",
				"working_set_bytes": "5.24288e+07", "evicted_bytes_total": "1000", "returned_bytes_total": "500",
				"result/constrained": "1", "measured_timestamp_seconds": "1.7e+09"}},
		{name: "after the container has ended", group: &group{err: errors.New("gone")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, _ := newAgent(nil)
			a.containers["a"] = &container{
				Target: target("a"), group: tt.group, current: tt.current, result: tt.result, evicted: 1000, returned: 500,
				measuring: tt.measuring,
			}
			var want strings.Builder
			for name, value := range tt.want {
				name, extra, _ := strings.Cut(name, "/")
				switch name {
				case "result":
					extra = `,pod="cart",result="` + extra + `"`
				case "need_slack_part_bytes":
					extra = `,part="` + extra + `",pod="cart"`
				default:
					extra = `,pod="cart"`
				}
				want.WriteString("refault_container_" + name + `{container="app-a",namespace="shop"` + extra + "} " + value + "\n")
			}
			got, err := testutil.CollectAndFormat(a, expfmt.TypeTextPlain, names...)
			if err != nil {
				t.Fatal(err)
			}
			var samples strings.Builder
			for line := range strings.Lines(string(got)) {
				if !strings.HasPrefix(line, "#") {
					samples.WriteString(line)
				}
			}
			if g, w := sorted(samples.String()), sorted(want.String()); g != w {
				t.Errorf("metrics:\n%s\nwant:\n%s", g, w)
			}
			if problems, err := testutil.CollectAndLint(a); err != nil || len(problems) > 0 {
				t.Errorf("lint: %v %v", problems, err)
			}
		})
	}
}

func sorted(lines string) string {
	return strings.Join(slices.Sorted(strings.Lines(lines)), "")
}
