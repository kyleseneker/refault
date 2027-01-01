package agent

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/kyleseneker/refault/internal/meter"
)

var labels = []string{"namespace", "pod", "container"}

func desc(name, help string, extra ...string) *prometheus.Desc {
	return prometheus.NewDesc("refault_container_"+name, help, append(labels[:len(labels):len(labels)], extra...), nil)
}

var (
	needDesc = desc("need_bytes",
		"Memory the container needs: heap and other fixed memory now, and the cache it was measured to use within a horizon.")
	slackDesc = desc("need_slack_bytes",
		"Part of the need that could not be tested. The true need may be lower by up to this.")
	slackPartDesc = desc("need_slack_part_bytes",
		"The slack by the reason why it could not be tested: mapped data that no eviction reached, new data that has not "+
			"had its turn, or room for a burst of new data that has come and gone.", "part")
	burstDesc = desc("suggested_burst_bytes",
		"The -burst that would have tested the mapped part of the slack. Missing if there is none, or none is known to.")
	cacheDesc = desc("cache_need_bytes",
		"Page cache that the container uses within a horizon.")
	resultDesc = desc("result",
		"Outcome of the last measurement. A constrained container needs more than it has, but by how much is not known, so "+
			"its need, cache need and slack are missing.", "result")
	measuredDesc = desc("measured_timestamp_seconds",
		"When the last measurement ended.")
	measuringDesc = desc("measuring",
		"Whether a measurement is under way.")
	usageDesc = desc("usage_bytes",
		"Memory in use.")
	fixedDesc = desc("fixed_bytes",
		"Memory in use that cannot be reclaimed without swap.")
	workingSetDesc = desc("working_set_bytes",
		"Memory in use without inactive file pages, as the kubelet reports it.")
	evictedDesc = desc("evicted_bytes_total",
		"Memory that left the container during measurements.")
	returnedDesc = desc("returned_bytes_total",
		"Memory that the container read back during measurements: what they cost it.")
)

// Describe implements prometheus.Collector.
func (a *Agent) Describe(ch chan<- *prometheus.Desc) { prometheus.DescribeByCollect(a, ch) }

// Collect implements prometheus.Collector. It samples every container, so that the need follows the heap between
// measurements.
func (a *Agent) Collect(ch chan<- prometheus.Metric) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, c := range a.containers {
		c.collect(ch)
	}
}

func (c *container) collect(ch chan<- prometheus.Metric) {
	s, err := c.group.Read()
	if err != nil {
		return // the container has ended and the next Sync drops it
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	emit := func(d *prometheus.Desc, kind prometheus.ValueType, v float64, extra ...string) {
		ch <- prometheus.MustNewConstMetric(d, kind, v, append([]string{c.Namespace, c.Pod, c.Container}, extra...)...)
	}
	measuring := 0.0
	if c.measuring {
		measuring = 1
	}
	emit(measuringDesc, prometheus.GaugeValue, measuring)
	emit(usageDesc, prometheus.GaugeValue, float64(s.Current))
	emit(fixedDesc, prometheus.GaugeValue, float64(s.Fixed()))
	emit(workingSetDesc, prometheus.GaugeValue, float64(s.WorkingSet()))
	emit(evictedDesc, prometheus.CounterValue, float64(c.evicted+c.current.Evicted))
	emit(returnedDesc, prometheus.CounterValue, float64(c.returned+c.current.Returned))
	if !c.result.Phase.Done() {
		return
	}
	emit(resultDesc, prometheus.GaugeValue, 1, string(c.result.Phase))
	emit(measuredDesc, prometheus.GaugeValue, float64(c.result.Finished.Unix()))
	if c.result.Phase == meter.Constrained {
		return // what it has is not what it needs, and would pass for that in Prometheus long after the container is gone
	}
	emit(needDesc, prometheus.GaugeValue, float64(c.result.Need(s)))
	emit(slackDesc, prometheus.GaugeValue, float64(c.result.Slack.Total()))
	emit(slackPartDesc, prometheus.GaugeValue, float64(c.result.Slack.Mapped), "mapped")
	emit(slackPartDesc, prometheus.GaugeValue, float64(c.result.Slack.New), "new")
	emit(slackPartDesc, prometheus.GaugeValue, float64(c.result.Slack.Room), "room")
	if c.result.Burst > 0 {
		emit(burstDesc, prometheus.GaugeValue, float64(c.result.Burst))
	}
	emit(cacheDesc, prometheus.GaugeValue, float64(c.result.Cache))
}
