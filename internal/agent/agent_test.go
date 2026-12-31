package agent

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kyleseneker/refault/internal/cgroup"
	"github.com/kyleseneker/refault/internal/meter"
)

const mib = 1 << 20

// group is a cgroup with 50 MiB of heap and some cache, all of which the workload reads back at once.
type group struct {
	mu      sync.Mutex
	cache   uint64
	evicted uint64
	err     error
}

func (g *group) Read() (cgroup.Sample, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return cgroup.Sample{
		Time: time.Now(), Current: 50*mib + g.cache, File: g.cache, InactiveFile: g.cache,
		Evicted: g.evicted, Refaulted: g.evicted,
	}, g.err
}

func (g *group) Poll(time.Duration) {}

func (g *group) Survey() {}

func (g *group) Reclaim(n uint64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.evicted += n
	return nil
}

func config() Config {
	return Config{Meter: meter.DefaultConfig(), Tick: 5 * time.Second, Every: time.Hour, Parallel: 1, MaxPressure: 0.1}
}

// newAgent returns an agent for fake groups by directory, and its log.
func newAgent(groups map[string]*group) (*Agent, *bytes.Buffer) {
	var log bytes.Buffer
	a := New(config(), slog.New(slog.NewTextHandler(&log, nil)))
	a.pressure = func() float64 { return 0 }
	a.open = func(dir string) (meter.Group, error) {
		if g := groups[dir]; g != nil {
			return g, nil
		}
		return nil, errors.New("no such cgroup")
	}
	return a, &log
}

func target(id string) Target {
	return Target{Namespace: "shop", Pod: "cart", Container: "app-" + id, ID: id, Dir: id}
}

func TestNew(t *testing.T) {
	a := New(config(), slog.New(slog.DiscardHandler))
	if _, err := a.open(t.TempDir()); err == nil {
		t.Error("opened a directory that is not a cgroup")
	}
	if p := a.pressure(); p < 0 || p > 1 {
		t.Errorf("pressure of this machine = %v", p)
	}
}

func TestSync(t *testing.T) {
	tests := []struct {
		name  string
		syncs [][]Target
		want  []string // IDs that are tracked at the end
		log   string
	}{
		{name: "new containers", syncs: [][]Target{{target("a"), target("b")}}, want: []string{"a", "b"}},
		{name: "same again", syncs: [][]Target{{target("a")}, {target("a")}}, want: []string{"a"}},
		{name: "one ends", syncs: [][]Target{{target("a"), target("b")}, {target("b")}}, want: []string{"b"}},
		{name: "all end", syncs: [][]Target{{target("a")}, nil}},
		{name: "no cgroup", syncs: [][]Target{{target("gone"), target("a")}}, want: []string{"a"}, log: "no such cgroup"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, log := newAgent(map[string]*group{"a": {}, "b": {}})
				ctx, stop := context.WithCancel(t.Context())
				for _, targets := range tt.syncs {
					a.Sync(ctx, targets)
					synctest.Wait()
				}
				if got := slices.Sorted(maps.Keys(a.containers)); !slices.Equal(got, tt.want) {
					t.Errorf("tracks %v, want %v", got, tt.want)
				}
				stop()
				a.Wait()
				if !strings.Contains(log.String(), tt.log) {
					t.Errorf("log = %s, want %q", log, tt.log)
				}
			})
		})
	}
}

func TestSyncReplaced(t *testing.T) {
	tests := []struct {
		name  string
		after time.Duration // since the first measurement began
		err   error         // of the old cgroup from then on
		want  bool          // whether the agent moves on to the new one
	}{
		{name: "during a measurement", after: 90 * time.Second, err: cgroup.ErrReplaced, want: true},
		{name: "between measurements", after: 30 * time.Minute, err: cgroup.ErrReplaced, want: true},
		{name: "another error", after: 90 * time.Second, err: errors.New("no such file")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				before, now, other := &group{cache: 100 * mib}, &group{cache: 200 * mib}, &group{cache: 100 * mib}
				groups := map[string]*group{"a": before, "b": other}
				a, log := newAgent(groups)
				ctx, stop := context.WithCancel(t.Context())
				a.Sync(ctx, []Target{target("a"), target("b")})
				time.Sleep(tt.after)
				before.mu.Lock()
				before.err = tt.err
				before.mu.Unlock()
				groups["a"] = now
				time.Sleep(30 * time.Second)
				a.Sync(ctx, []Target{target("a"), target("b")})
				time.Sleep(30 * time.Minute)
				if got := a.containers["a"].group == now; got != tt.want {
					t.Errorf("measures the new cgroup: %t, want %t", got, tt.want)
				}
				stop()
				a.Wait()
				if got := a.containers["a"].result.Phase.Done(); got != tt.want {
					t.Errorf("has a result for the new cgroup: %t, want %t; log = %s", got, tt.want, log)
				}
				if a.containers["b"].group != other || !a.containers["b"].result.Phase.Done() {
					t.Errorf("no result for the other container; log = %s", log)
				}
			})
		})
	}
}

func TestTrack(t *testing.T) {
	const ended = `level=INFO msg="the container ended while it was measured"`
	tests := []struct {
		name     string
		groups   map[string]*group
		pressure func(since time.Duration) float64
		age      time.Duration // of the containers at the start; unknown when zero
		after    time.Duration
		finished []string // containers with a result by then
		times    int      // how often they were measured by then, or any number when zero
		spared   bool     // whether nothing was evicted by then
		log      string
	}{
		{name: "measures one after the other", groups: map[string]*group{"a": {cache: 100 * mib}, "b": {cache: 100 * mib}},
			after: 8 * time.Minute, finished: []string{"a"}, log: "result=settled"},
		{name: "measures all in the end", groups: map[string]*group{"a": {cache: 100 * mib}, "b": {cache: 100 * mib}},
			after: 30 * time.Minute, finished: []string{"a", "b"}},
		{name: "measures an old container once", groups: map[string]*group{"a": {cache: 100 * mib}}, age: 24 * time.Hour,
			after: time.Hour, finished: []string{"a"}, times: 1},
		{name: "measures one of unknown age once", groups: map[string]*group{"a": {cache: 100 * mib}},
			after: time.Hour, finished: []string{"a"}, times: 1},
		{name: "measures a new container again as it ages", groups: map[string]*group{"a": {cache: 100 * mib}}, age: time.Second,
			after: time.Hour, finished: []string{"a"}, times: 3},
		{name: "leaves a container alone that may be loading", groups: map[string]*group{"a": {cache: 100 * mib}}, age: time.Second,
			after: 4 * time.Minute, spared: true},
		{name: "does so no longer for a clock that is behind", groups: map[string]*group{"a": {cache: 100 * mib}}, age: -24 * time.Hour,
			after: 12 * time.Minute, finished: []string{"a"}, times: 1},
		{name: "waits for a calm node", groups: map[string]*group{"a": {}},
			pressure: func(time.Duration) float64 { return 0.5 }, after: 30 * time.Minute},
		{name: "stops when the node gets busy and tries again", groups: map[string]*group{"a": {cache: 100 * mib}},
			pressure: func(d time.Duration) float64 {
				if d > 2*time.Minute && d < 5*time.Minute {
					return 0.5
				}
				return 0
			}, after: 30 * time.Minute, finished: []string{"a"}, log: "the node is short of memory"},
		{name: "owns up to what a stopped measurement cost", groups: map[string]*group{"a": {cache: 100 * mib}},
			pressure: func(d time.Duration) float64 {
				if d > 70*time.Second {
					return 0.5
				}
				return 0
			}, after: 5 * time.Minute, log: "the node is short of memory"},
		{name: "reports a failure", groups: map[string]*group{"a": {err: errors.New("cannot read")}},
			after: time.Minute, log: `level=WARN msg="measurement failed" namespace=shop pod=cart container=app-a error="cannot read"`},
		{name: "takes a cgroup that is gone for the end of its container", groups: map[string]*group{"a": {err: &fs.PathError{Err: syscall.ENOENT}}},
			after: time.Minute, log: ended},
		{name: "takes one that goes during a read for the same", groups: map[string]*group{"a": {err: &fs.PathError{Err: syscall.ENODEV}}},
			after: time.Minute, log: ended},
		{name: "takes one that was replaced for the same", groups: map[string]*group{"a": {err: cgroup.ErrReplaced}},
			after: time.Minute, log: ended},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, log := newAgent(tt.groups)
				began := time.Now()
				if tt.pressure != nil {
					a.pressure = func() float64 { return tt.pressure(time.Since(began)) }
				}
				ctx, stop := context.WithCancel(t.Context())
				for _, id := range slices.Sorted(maps.Keys(tt.groups)) {
					added := target(id)
					if tt.age != 0 {
						added.Started = began.Add(-tt.age)
					}
					a.Sync(ctx, append(tracked(a), added))
					synctest.Wait() // so that the first in line is the first by name
				}
				time.Sleep(tt.after)
				var got []string
				for _, id := range slices.Sorted(maps.Keys(a.containers)) {
					c := a.containers[id]
					c.mu.Lock()
					if c.result.Phase == meter.Settled {
						got = append(got, id)
					}
					s, _ := c.group.Read()
					if tt.spared && s.Evicted > 0 {
						t.Errorf("%s: evicted %d bytes", id, s.Evicted)
					}
					if counted := c.evicted + c.current.Evicted; !c.measuring && counted != s.Evicted {
						t.Errorf("%s: counted %d bytes of the %d evicted", id, counted, s.Evicted)
					}
					c.mu.Unlock()
				}
				if !slices.Equal(got, tt.finished) {
					t.Errorf("finished %v, want %v", got, tt.finished)
				}
				stop()
				a.Wait()
				if !strings.Contains(log.String(), tt.log) {
					t.Errorf("log = %s, want %q", log, tt.log)
				}
				if times := strings.Count(log.String(), "msg=measured"); tt.times > 0 && times != tt.times {
					t.Errorf("measured %d times, want %d", times, tt.times)
				}
			})
		})
	}
}

func tracked(a *Agent) []Target {
	var targets []Target
	for _, c := range a.containers {
		targets = append(targets, c.Target)
	}
	return targets
}
