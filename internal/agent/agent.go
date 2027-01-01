// Package agent keeps the memory need of the containers on a node measured and exports it.
package agent

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"sync"
	"syscall"
	"time"

	"github.com/kyleseneker/refault/internal/cgroup"
	"github.com/kyleseneker/refault/internal/meter"
)

var errBusy = errors.New("the node is short of memory")

// Target is a container to measure.
type Target struct {
	Namespace, Pod, Container string
	ID                        string // unique to this run of the container
	Dir                       string // its cgroup
	Started                   time.Time
}

// Config sets how the agent spreads measurements over the node.
type Config struct {
	Meter meter.Config
	// Tick is the time between two samples of a container under measurement.
	Tick time.Duration
	// Every is the longest pause between two measurements of a container. A new one may not have loaded all of its data
	// yet, so after each measurement it is measured again once it has run for twice as long.
	Every time.Duration
	// Parallel is the number of containers under measurement at once.
	Parallel int
	// MaxPressure is the share of time that tasks on the node may wait for memory before measurements stop.
	MaxPressure float64
	// Blind is whether to measure where the kernel has no pressure accounting. Nothing then stops a measurement that hurts,
	// and on a slow disk a need can come out too low.
	Blind bool
}

// Agent measures the containers that Sync names.
type Agent struct {
	cfg      Config
	log      *slog.Logger
	open     func(dir string) (meter.Group, error)
	pressure func() float64
	slots    chan struct{}
	running  sync.WaitGroup

	mu         sync.Mutex
	containers map[string]*container
}

// New returns an agent that measures nothing yet.
func New(cfg Config, log *slog.Logger) *Agent {
	return &Agent{
		cfg:        cfg,
		log:        log,
		open:       func(dir string) (meter.Group, error) { return cgroup.Open(dir, cfg.Blind) },
		pressure:   nodePressure(cgroup.NewNode()),
		slots:      make(chan struct{}, cfg.Parallel),
		containers: map[string]*container{},
	}
}

// nodePressure counts a node whose pressure cannot be read as calm. The caller of New sees to it that this is wanted.
func nodePressure(n *cgroup.Node) func() float64 {
	return func() float64 {
		p, _ := n.Pressure()
		return p
	}
}

// container is a target and what is known about it.
type container struct {
	Target
	group meter.Group
	stop  context.CancelFunc

	mu        sync.Mutex
	measuring bool
	current   meter.Status // the measurement under way, or the last one
	result    meter.Status // the last one that finished
	evicted   uint64       // totals of the measurements before the current one
	returned  uint64
}

// Sync starts to track the targets that are new and stops tracking all that are not named. One whose cgroup was replaced
// counts as new. Tracking ends with ctx.
func (a *Agent) Sync(ctx context.Context, targets []Target) {
	a.mu.Lock()
	defer a.mu.Unlock()
	wanted := make(map[string]bool, len(targets))
	for _, t := range targets {
		wanted[t.ID] = true
	}
	for id, c := range a.containers {
		if !wanted[id] || c.replaced() {
			c.stop()
			delete(a.containers, id)
		}
	}
	for _, t := range targets {
		if a.containers[t.ID] != nil {
			continue
		}
		log := a.log.With("namespace", t.Namespace, "pod", t.Pod, "container", t.Container)
		g, err := a.open(t.Dir)
		if err != nil {
			log.Warn("cannot measure", "error", err)
			continue
		}
		ctx, stop := context.WithCancel(ctx)
		c := &container{Target: t, group: g, stop: stop}
		a.containers[t.ID] = c
		a.running.Go(func() { a.track(ctx, c, log) })
	}
}

// Wait returns once all tracking has ended.
func (a *Agent) Wait() { a.running.Wait() }

// loading is how many horizons a container has to have run before its first measurement. What it loads after its start
// would pass for a burst, of which there may be more and which it needs room for.
const loading = 5

// track measures c again and again until ctx is done.
func (a *Agent) track(ctx context.Context, c *container, log *slog.Logger) {
	wait := loading * a.cfg.Meter.Horizon
	if !sleep(ctx, min(wait, wait-time.Since(c.Started))) { // a start in the future comes from a clock that is off
		return
	}
	for a.turn(ctx) {
		status, err := a.measure(ctx, c)
		<-a.slots
		pause := min(a.cfg.Every, max(a.cfg.Meter.Horizon, time.Since(c.Started)))
		switch {
		case err == nil:
			log.Info("measured", "result", status.Phase, "cache", status.Cache, "slack", status.Slack.Total(),
				"evicted", status.Evicted, "returned", status.Returned, "rounds", status.Rounds)
		case errors.Is(err, errBusy):
			pause = a.cfg.Meter.Horizon
			log.Info("measurement stopped", "reason", err, "evicted", status.Evicted, "returned", status.Returned)
		case ctx.Err() != nil:
		case ended(err):
			log.Info("the container ended while it was measured", "evicted", status.Evicted, "returned", status.Returned)
		default:
			log.Warn("measurement failed", "error", err)
		}
		if !sleep(ctx, pause) {
			return
		}
	}
}

// ended reports whether err comes from a cgroup that is no longer there.
func ended(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENODEV) || errors.Is(err, cgroup.ErrReplaced)
}

// turn waits until the node has memory to spare and fewer than Parallel measurements run. It takes a slot.
func (a *Agent) turn(ctx context.Context) bool {
	for a.pressure() > a.cfg.MaxPressure {
		if !sleep(ctx, a.cfg.Tick) {
			return false
		}
	}
	select {
	case a.slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (a *Agent) measure(ctx context.Context, c *container) (meter.Status, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	c.begin()
	status, err := meter.Run(ctx, c.group, a.cfg.Meter, a.cfg.Tick, func(_ cgroup.Sample, s meter.Status) {
		c.update(s)
		if a.pressure() > a.cfg.MaxPressure {
			cancel(errBusy)
		}
	})
	c.end(status)
	return status, err
}

// replaced reports whether another cgroup has taken the place of the one that c was tracked with.
func (c *container) replaced() bool {
	_, err := c.group.Read()
	return errors.Is(err, cgroup.ErrReplaced)
}

func (c *container) begin() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evicted += c.current.Evicted
	c.returned += c.current.Returned
	c.current, c.measuring = meter.Status{}, true
}

func (c *container) update(s meter.Status) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = s
}

// end notes how a measurement ended. One that was stopped has a cost but no result.
func (c *container) end(s meter.Status) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current, c.measuring = s, false
	if s.Phase.Done() {
		c.result = s
	}
}

// sleep reports whether it slept for all of d and was not cut short by ctx.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
