package meter

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kyleseneker/refault/internal/cgroup"
)

const (
	mib = 1 << 20
	s   = time.Second
)

// chunk is a mebibyte of file data that is used once every period, or never again when period is zero.
type chunk struct {
	period    time.Duration
	mapped    bool
	resident  bool
	temporary bool // part of a file that is deleted again
	used      time.Time
	loaded    time.Time
}

// sim is a cgroup whose kernel evicts chunks in the order that victim prefers.
type sim struct {
	now      time.Time
	heap     uint64
	chunks   []*chunk
	victim   func(a, b *chunk) int
	limit    int                   // most chunks resident at once; zero for no limit
	limitAt  time.Duration         // when that begins, after the start
	over     int                   // chunks evicted on top of what is asked for, if anything is
	greed    float64               // share evicted on top of a request for more than 100 chunks, as in a burst
	surges   map[time.Duration]int // chunks evicted on top of a request, by the time since the start
	lag      bool                  // evictions show a step late
	shown    uint64                // the evictions that show then
	most     int                   // most chunks evicted per request; zero for no limit
	perFault time.Duration         // IO stall per chunk read back
	slow     int                   // of how many chunks read back one stalls for 100 ms; zero for none
	rate     int                   // most chunks read back per second; zero for no limit
	noFaults bool                  // the kernel reads mapped chunks back before a process has to wait for them
	busy     time.Duration         // how long other jobs keep the disk busy
	busyFrom time.Duration         // when that begins, after the start; at the first eviction when zero
	busyFor  float64               // the share of that time in which a task waits for them; all of it when zero
	inflow   int                   // new chunks per second, used once
	bursts   map[time.Duration]int // new chunks that come at once, by the time since the start
	file     int                   // chunks of a temporary file that is there for 10 s of every 30, from the 15th on
	slab     uint64                // reclaimable kernel caches, which nothing evicts here
	waiting  float64               // share of the time that another task waits for the disk anyway
	veiled   bool                  // what is mapped does not show before a survey
	surveys  int
	count    cgroup.Sample // the counters
}

func oldest(a, b *chunk) int { return a.used.Compare(b.used) }

// mappedLast is the multi-generational LRU: data used through read() goes before mapped data, however idle that is.
func mappedLast(a, b *chunk) int {
	switch {
	case a.mapped == b.mapped:
		return oldest(a, b)
	case a.mapped:
		return 1
	}
	return -1
}

// firstIn is the multi-generational LRU for data used through read() a few times at most: use does not move it back.
func firstIn(a, b *chunk) int { return a.loaded.Compare(b.loaded) }

func newSim(sizes map[time.Duration]int) *sim {
	k := &sim{now: time.Unix(1000, 0), heap: 50 * mib, victim: oldest}
	// In the same order every time, and the data that is never used last.
	for _, period := range slices.Backward(slices.Sorted(maps.Keys(sizes))) {
		for i := range sizes[period] {
			used := k.now.Add(-time.Duration(i) * time.Millisecond)
			k.chunks = append(k.chunks, &chunk{period: period, resident: true, used: used})
		}
	}
	return k
}

func (k *sim) resident() []*chunk {
	return slices.DeleteFunc(slices.Clone(k.chunks), func(c *chunk) bool { return !c.resident })
}

func (k *sim) evict(n int) {
	if k.most > 0 {
		n = min(n, k.most)
	}
	r := k.resident()
	slices.SortStableFunc(r, k.victim)
	for _, c := range r[:min(n, len(r))] {
		c.resident = false
		k.count.Evicted += mib
	}
}

func (k *sim) advance(d time.Duration) {
	k.now, k.shown = k.now.Add(d), k.count.Evicted
	k.count.Often.Over += d
	if since := k.now.Sub(time.Unix(1000, 0)) - cmp.Or(k.busyFrom, time.Minute); since > 0 && since < k.busy {
		k.count.Often.IO += time.Duration(cmp.Or(k.busyFor, 1) * float64(d))
	}
	for range int(float64(k.inflow)*d.Seconds()) + k.bursts[k.now.Sub(time.Unix(1000, 0))] {
		k.chunks = append(k.chunks, &chunk{resident: true, used: k.now, loaded: k.now})
	}
	k.chunks = slices.DeleteFunc(k.chunks, func(c *chunk) bool { return c.temporary })
	if (k.now.Sub(time.Unix(1000, 0))+15*s)%(30*s) < 10*s {
		for range k.file {
			k.chunks = append(k.chunks, &chunk{resident: true, temporary: true, used: k.now, loaded: k.now})
		}
	}
	before := k.count.Often.IO
	defer func() { // a wait shows only while the other task does not wait
		k.count.Often.IO = before + time.Duration(k.waiting*float64(d)+(1-k.waiting)*float64(k.count.Often.IO-before))
	}()
	reads := int(float64(k.rate) * d.Seconds())
	for _, c := range k.chunks {
		if c.period == 0 || k.now.Sub(c.used) < c.period {
			continue
		}
		if !c.resident && k.rate > 0 {
			if reads == 0 { // it has to wait for its turn
				k.count.Often.IO = before + d
				continue
			}
			reads--
		}
		c.used = k.now
		if !c.resident {
			c.resident, c.loaded = true, k.now
			k.count.Refaulted += mib
			k.count.Often.IO += k.perFault
			if k.slow > 0 && k.count.Refaulted/mib%uint64(k.slow) == 0 {
				k.count.Often.IO += 100 * time.Millisecond
			}
			if c.mapped && !k.noFaults {
				k.count.MajorFaults += mib / readahead
			}
		}
	}
	if k.limit > 0 && k.now.Sub(time.Unix(1000, 0)) >= k.limitAt {
		k.evict(len(k.resident()) - min(k.limit, len(k.resident())))
	}
}

func (k *sim) sample() cgroup.Sample {
	now := k.count
	now.Time, now.SlabReclaimable = k.now, k.slab
	if k.lag {
		now.Evicted = k.shown
	}
	for _, c := range k.resident() {
		now.File += mib
		if c.mapped && (!k.veiled || k.surveys > 0) {
			now.Mapped += mib
		}
	}
	now.Current = now.File + k.heap + k.slab
	return now
}

// measure measures k to the end.
func (k *sim) measure(t *testing.T, cfg Config) Status {
	t.Helper()
	m, began := New(cfg), k.now
	for asked := uint64(0); !m.Status().Phase.Done(); asked %= mib {
		if k.now.Sub(began) > 2*time.Hour {
			t.Fatalf("no result after two hours: %+v", m.Status())
		}
		asked += m.Step(k.sample())
		if n := int(asked / mib); n > 0 {
			if k.greed > 0 && n > 100 {
				n += int(k.greed * float64(n))
			}
			k.evict(n + k.over + k.surges[k.now.Sub(began)])
		}
		m.Reclaimed(k.sample())
		k.advance(s)
	}
	return m.Status()
}

func TestStep(t *testing.T) {
	mapped := func(used func(*chunk) bool) func(*sim, *Config) {
		return func(k *sim, _ *Config) {
			k.victim = mappedLast
			for _, c := range k.chunks {
				c.mapped = used(c)
			}
		}
	}
	idle := func(c *chunk) bool { return c.period == 0 }
	hotFirst := func(k *sim) { // the kernel evicts the hot data before the cold
		k.victim = firstIn
		for _, c := range k.chunks {
			if idle(c) {
				c.loaded = k.now
			}
		}
	}
	inFrontAndBehind := func(k *sim, _ *Config) { // three quarters of the cold data, the hot data, and the rest of the cold
		k.victim = firstIn
		for i, c := range k.chunks {
			c.mapped = idle(c) || i%2 == 0
			if idle(c) {
				c.loaded = k.now.Add(time.Duration(min(i-174, 0)) * time.Millisecond)
			} else {
				c.loaded = k.now.Add(time.Duration(i-100) * time.Microsecond)
			}
		}
	}
	readInFront := func(k *sim, _ *Config) { // half of the cold data, the hot data, and the other half, which is mapped
		k.victim = firstIn
		for i, c := range k.chunks {
			c.mapped, c.loaded = i%2 == 0, k.now.Add(time.Duration(i)*time.Microsecond)
			if idle(c) {
				c.mapped, c.loaded = i >= 200, k.now.Add(time.Duration(i-200)*time.Millisecond)
			}
		}
	}
	spread := func(k *sim) { // use of the data spreads over its period
		for i, c := range k.chunks {
			c.used = k.now.Add(-time.Duration(i%100) * c.period / 100)
		}
	}
	tests := []struct {
		name     string
		sizes    map[time.Duration]int // MiB used once every period
		setup    func(*sim, *Config)
		want     Phase
		lo, hi   uint64 // MiB of cache
		slack    Slack  // MiB
		burst    uint64 // MiB that it suggests, with which the mapped slack has to go
		returned uint64 // most MiB that the measurement may cost
	}{
		{name: "hot, warm and cold", sizes: map[time.Duration]int{s: 100, 20 * s: 100, 0: 400},
			want: Settled, lo: 195, hi: 220, returned: 200},
		{name: "nothing cold", sizes: map[time.Duration]int{s: 200, 30 * s: 100},
			want: Settled, lo: 300, hi: 300, returned: 100},
		{name: "nothing used", sizes: map[time.Duration]int{0: 400}, want: Settled, hi: 5},
		{name: "no cache", want: Settled},
		{name: "new data streams through", sizes: map[time.Duration]int{s: 200, 0: 300},
			setup: func(k *sim, _ *Config) { k.inflow = 1 },
			want:  Settled, lo: 195, hi: 320, slack: Slack{New: 113}, returned: 200},
		{name: "new data faster than the first evictions", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) { k.inflow = 4 },
			want:  Settled, lo: 340, hi: 345, slack: Slack{New: 240}, returned: 200},
		{name: "new data under a limit", sizes: map[time.Duration]int{s: 10, 0: 590},
			setup: func(k *sim, _ *Config) { k.inflow, k.limit = 4, 600 },
			want:  Settled, lo: 250, hi: 300, slack: Slack{New: 300}},
		{name: "new data that fills the limit within a horizon", sizes: map[time.Duration]int{s: 10, 0: 590},
			setup: func(k *sim, _ *Config) { k.inflow, k.limit = 16, 600 },
			want:  Settled, lo: 600, hi: 600, slack: Slack{New: 600}},
		{name: "a burst of new data between two rounds", sizes: map[time.Duration]int{s: 100},
			setup: func(k *sim, _ *Config) { k.bursts = map[time.Duration]int{90 * s: 30} },
			want:  Settled, lo: 130, hi: 130, slack: Slack{Room: 30}, returned: 100},
		{name: "bursts of new data three horizons apart", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) {
				k.bursts = map[time.Duration]int{}
				for at := 90 * s; at < 2*time.Hour; at += 180 * s {
					k.bursts[at] = 30
				}
			},
			want: Settled, lo: 130, hi: 130, slack: Slack{Room: 30}, returned: 300},
		{name: "a log behind the data", sizes: map[time.Duration]int{30 * s: 2000},
			setup: func(k *sim, _ *Config) { k.victim, k.inflow = firstIn, 2 },
			want:  Settled, lo: 2500, hi: 2600, slack: Slack{New: 570}, returned: 1000},
		// As the multi-generational LRU does before Linux 6.10: one round takes data in use, one new data, and one both.
		{name: "a stream, and a kernel that takes turns", sizes: map[time.Duration]int{s: 100, 0: 150},
			setup: func(k *sim, _ *Config) {
				k.bursts = map[time.Duration]int{}
				for at := 6 * s; at < time.Hour; at += 6 * s {
					k.bursts[at] = 1
				}
				first := func(c *chunk) bool {
					turn := int((k.now.Sub(time.Unix(1000, 0))-time.Minute)/(75*s)) % 3
					return c.loaded.IsZero() && c.period == 0 || turn == 0 && c.period == 0 || turn == 2 && c.period > 0
				}
				k.victim = func(a, b *chunk) int {
					if first(a) != first(b) {
						return map[bool]int{true: -1, false: 1}[first(a)]
					}
					return firstIn(a, b)
				}
			},
			want: Settled, lo: 173, hi: 173, slack: Slack{New: 18}, returned: 200},
		{name: "a job slower than the horizon", sizes: map[time.Duration]int{s: 100, 600 * s: 300},
			want: Unsettled, lo: 300, hi: 400, returned: 2000},
		{name: "already short of memory", sizes: map[time.Duration]int{5 * s: 300},
			setup: func(k *sim, _ *Config) { k.limit = 200 },
			want:  Constrained, lo: 200, hi: 200},
		{name: "measured before, and what that evicted still comes back", sizes: map[time.Duration]int{180 * s: 100, 0: 60},
			setup: func(k *sim, _ *Config) {
				spread(k)
				for i, c := range k.chunks {
					c.resident = c.period == 0 || i%2 == 0
				}
			},
			want: Settled, lo: 95, hi: 160, returned: 300},
		{name: "a temporary file that is not there at the end of the baseline", sizes: map[time.Duration]int{},
			setup: func(k *sim, _ *Config) { k.file = 100 },
			want:  Settled, lo: 100, hi: 100, slack: Slack{Room: 100}},
		{name: "short of memory since the first round", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) { k.limit, k.limitAt = 60, 70*s },
			want:  Constrained, lo: 60, hi: 60, returned: 10000},
		{name: "short of memory since a later round", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) { k.limit, k.limitAt = 80, 400*s },
			want:  Constrained, lo: 80, hi: 80, returned: 10000},
		{name: "a limit since the first round that is enough", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) { k.limit, k.limitAt = 105, 70*s },
			want:  Settled, lo: 100, hi: 105, returned: 100},
		{name: "a kernel that evicts more than asked", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) { k.over = 10 },
			want:  Settled, lo: 100, hi: 110, returned: 500},
		{name: "a kernel that evicts far more than asked in the last round", sizes: map[time.Duration]int{120 * s: 100},
			setup: func(k *sim, _ *Config) {
				k.victim = firstIn // whether or not it is used again soon
				for i, c := range k.chunks {
					c.used = k.now.Add(-time.Duration(i*37%100) * c.period / 100)
				}
				k.surges = map[time.Duration]int{217 * s: 60}
			},
			want: Settled, lo: 90, hi: 100, returned: 150},
		{name: "a kernel whose counters lag", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) { k.lag = true },
			want:  Settled, lo: 100, hi: 120, returned: 100},
		{name: "kernel caches that do not shrink", sizes: map[time.Duration]int{0: 0},
			setup: func(k *sim, _ *Config) { k.slab = 100 * mib },
			want:  Settled, lo: 100, hi: 100},
		{name: "reading back is slow", sizes: map[time.Duration]int{s: 200},
			setup: func(k *sim, _ *Config) { k.perFault = 200 * time.Millisecond },
			want:  Settled, lo: 200, hi: 200, returned: 100},
		{name: "a slow read now and then", sizes: map[time.Duration]int{s: 40, 0: 200},
			setup: func(k *sim, _ *Config) { hotFirst(k); k.slow = 5 },
			want:  Settled, lo: 40, hi: 50, returned: 150},
		{name: "cold data behind hot data on a slow disk", sizes: map[time.Duration]int{s: 25, 0: 200},
			setup: func(k *sim, _ *Config) { hotFirst(k); k.perFault = 200 * time.Millisecond },
			want:  Settled, lo: 25, hi: 35, returned: 150},
		{name: "other jobs keep the disk busy for a while", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) { k.busy = 10 * time.Minute },
			want:  Settled, lo: 100, hi: 120, returned: 100},
		{name: "other jobs keep the disk busy to the end", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) { k.busy = time.Hour },
			want:  Unsettled, lo: 250, hi: 300},
		{name: "stalls cut every round short, and what it took does not come back", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) { k.busy, k.busyFor = time.Hour, 0.3 },
			want:  Unsettled, lo: 300, hi: 300},
		{name: "another task waits for the disk most of the time", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) { k.waiting = 0.85 },
			want:  Settled, lo: 100, hi: 120, returned: 100},
		{name: "another task always waits for the disk", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) { k.waiting = 0.95 },
			want:  Unsettled, lo: 300, hi: 300},
		{name: "another task always waits for the disk, and stalls do not matter", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, c *Config) { k.waiting, c.StallBudget = 0.95, 1 },
			want:  Settled, lo: 100, hi: 120, returned: 100},
		{name: "new data in a database", sizes: map[time.Duration]int{s: 20, 180 * s: 300, 0: 60},
			setup: func(k *sim, _ *Config) { spread(k); k.inflow = 2 },
			want:  Settled, lo: 320, hi: 740, slack: Slack{New: 411}, returned: 350},
		{name: "new data while other jobs keep the disk busy", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, _ *Config) { k.inflow, k.busy = 4, 10*time.Minute },
			want:  Settled, lo: 340, hi: 345, slack: Slack{New: 240}, returned: 200},
		{name: "cold data behind hot data", sizes: map[time.Duration]int{s: 100, 0: 200}, setup: mapped(idle),
			want: Settled, lo: 100, hi: 120, returned: 600},
		// As the multi-generational LRU does now and then since Linux 7.2.
		{name: "cold data in front of hot data and behind it", sizes: map[time.Duration]int{s: 100, 0: 100}, setup: inFrontAndBehind,
			want: Settled, lo: 100, hi: 110, returned: 150},
		{name: "cold data read in front of hot data and mapped behind it", sizes: map[time.Duration]int{s: 100, 0: 200}, setup: readInFront,
			want: Settled, lo: 100, hi: 100, returned: 250},
		{name: "the same, and no round left for a burst", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, c *Config) { readInFront(k, c); c.MaxRounds = 5 },
			want:  Settled, lo: 199, hi: 199, returned: 90},
		{name: "the same, and no round left after the burst", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, c *Config) { readInFront(k, c); c.MaxRounds = 6 },
			want:  Unsettled, lo: 199, hi: 199, returned: 200},
		{name: "a burst that other jobs keep from coming back, after the rounds have agreed", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, c *Config) {
				mapped(func(*chunk) bool { return true })(k, c)
				k.busyFrom, k.busy = 661*s, time.Hour
			},
			want: Settled, lo: 100, hi: 100, returned: 100},
		{name: "cold data in front of hot data and behind it, and other jobs cut the burst short", sizes: map[time.Duration]int{s: 100, 0: 100},
			setup: func(k *sim, c *Config) { inFrontAndBehind(k, c); k.busyFrom, k.busy = 435*s, 2*s },
			want:  Settled, lo: 100, hi: 110, returned: 150},
		{name: "the same, and more hot data than the burst", sizes: map[time.Duration]int{s: 100, 0: 100},
			setup: func(k *sim, c *Config) { inFrontAndBehind(k, c); c.Burst = 20 * mib },
			want:  Settled, lo: 126, hi: 126, returned: 50},
		{name: "the same, all of it mapped, and no burst", sizes: map[time.Duration]int{s: 100, 0: 100},
			setup: func(k *sim, c *Config) {
				inFrontAndBehind(k, c)
				mapped(func(*chunk) bool { return true })(k, c)
				k.victim, c.Burst = firstIn, 0
			},
			want: Settled, lo: 126, hi: 126, returned: 50},
		{name: "cold data behind more hot data than the burst", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, c *Config) { mapped(idle)(k, c); c.Burst = 50 * mib },
			want:  Settled, lo: 300, hi: 300, slack: Slack{Mapped: 200}, burst: 125, returned: 100},
		{name: "cold data behind hot data, and no round left for a burst", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, c *Config) { mapped(idle)(k, c); c.MaxRounds = 3 },
			want:  Settled, lo: 300, hi: 300, slack: Slack{Mapped: 200}, returned: 100},
		{name: "a kernel that evicts less than asked", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, c *Config) { mapped(idle)(k, c); k.most = 130 },
			want:  Settled, lo: 100, hi: 120, returned: 1000},
		{name: "a kernel that never gets to the cold data", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, c *Config) { mapped(idle)(k, c); k.most = 100 },
			want:  Settled, lo: 300, hi: 300, slack: Slack{Mapped: 200}, returned: 200},
		{name: "a burst beside cold data that is out of reach", sizes: map[time.Duration]int{s: 150, 0: 200},
			setup: func(k *sim, c *Config) { mapped(idle)(k, c); k.bursts = map[time.Duration]int{90 * s: 60} },
			want:  Settled, lo: 410, hi: 410, slack: Slack{Mapped: 200, Room: 60}, burst: 188, returned: 200},
		{name: "a burst in a steady stream", sizes: map[time.Duration]int{s: 100},
			setup: func(k *sim, _ *Config) { k.inflow, k.bursts = 1, map[time.Duration]int{90 * s: 60} },
			want:  Settled, lo: 220, hi: 222, slack: Slack{New: 53, Room: 60}, returned: 200},
		{name: "everything mapped", sizes: map[time.Duration]int{s: 100, 0: 200}, setup: mapped(func(*chunk) bool { return true }),
			want: Settled, lo: 100, hi: 120, returned: 100},
		{name: "hardly any of the mapped data is left", sizes: map[time.Duration]int{s: 100, 0: 100},
			setup: func(k *sim, _ *Config) {
				for i, c := range k.chunks {
					c.mapped = idle(c) || i < 5
				}
			},
			want: Settled, lo: 100, hi: 105, returned: 60}, // a burst would evict 120 more
		{name: "everything mapped and nothing cold", sizes: map[time.Duration]int{s: 200}, setup: mapped(func(*chunk) bool { return true }),
			want: Settled, lo: 200, hi: 200, returned: 45}, // a burst would evict 50 more
		{name: "everything mapped, on fast storage", sizes: map[time.Duration]int{s: 100, 0: 200},
			setup: func(k *sim, c *Config) { mapped(func(*chunk) bool { return true })(k, c); k.noFaults = true },
			want:  Settled, lo: 100, hi: 120, returned: 100},
		{name: "cold data behind data used every few minutes", sizes: map[time.Duration]int{180 * s: 100, 0: 60},
			setup: func(k *sim, c *Config) { mapped(idle)(k, c); spread(k) },
			want:  Settled, lo: 95, hi: 110, returned: 300},
		{name: "hot data behind hot data", sizes: map[time.Duration]int{s: 100, 2 * s: 100},
			setup: mapped(func(c *chunk) bool { return c.period == 2*s }),
			want:  Settled, lo: 200, hi: 200, returned: 250},
		{name: "hot data that a slow disk brings back late", sizes: map[time.Duration]int{s: 35, 2 * s: 120},
			setup: func(k *sim, c *Config) {
				mapped(func(c *chunk) bool { return c.period != s })(k, c)
				slices.SortStableFunc(k.chunks, func(a, b *chunk) int { return cmp.Compare(a.period, b.period) }) // read in this order
				k.rate = 1
			},
			want: Settled, lo: 155, hi: 155, returned: 200},
		{name: "hot data that a slow disk does not bring back in time", sizes: map[time.Duration]int{s: 100, 2 * s: 300},
			setup: func(k *sim, c *Config) {
				mapped(func(c *chunk) bool { return c.period != s })(k, c)
				slices.SortStableFunc(k.chunks, func(a, b *chunk) int { return cmp.Compare(a.period, b.period) })
				k.rate, k.greed = 1, 1
			},
			want: Unsettled, lo: 400, hi: 400, returned: 700},
		{name: "a kernel that evicts more than a slow disk brings back in a horizon", sizes: map[time.Duration]int{s: 200},
			setup: func(k *sim, _ *Config) { k.over, k.rate = 89, 1 },
			want:  Settled, lo: 200, hi: 200, returned: 300},
		{name: "a kernel that evicts more than a slow disk brings back in five", sizes: map[time.Duration]int{s: 900},
			setup: func(k *sim, c *Config) { k.over, k.rate, c.Confirm = 499, 1, 1 },
			want:  Unsettled, lo: 900, hi: 900, returned: 320},
		// With short horizons, because no disk here reads less than a mebibyte per second.
		{name: "a kernel that evicts most of a small cache, on a slow disk", sizes: map[time.Duration]int{s: 8},
			setup: func(k *sim, c *Config) { k.over, k.rate, c.Horizon = 7, 1, 3*s },
			want:  Unsettled, lo: 8, hi: 8, returned: 20},
		{name: "a kernel that evicts all of a large cache, on a slow disk", sizes: map[time.Duration]int{s: 200},
			setup: func(k *sim, c *Config) { k.surges, k.rate, c.Horizon = map[time.Duration]int{3 * s: 200}, 1, 2*s },
			want:  Unsettled, lo: 200, hi: 200, returned: 200},
		{name: "a kernel that evicts all of a cache in every round, on a slow disk", sizes: map[time.Duration]int{s: 20},
			setup: func(k *sim, c *Config) { k.over, k.rate, c.Horizon = 200, 1, s },
			want:  Unsettled, lo: 20, hi: 20, returned: 100},
		{name: "a kernel that evicts more than a slow disk brings back before the last round", sizes: map[time.Duration]int{7 * s: 1000},
			setup: func(k *sim, c *Config) { k.surges, k.rate, c.Horizon = map[time.Duration]int{16 * s: 1000}, 1, 15*s },
			want:  Unsettled, lo: 1000, hi: 1000, returned: 500},
		{name: "other jobs keep the disk busy at the end of the only round", sizes: map[time.Duration]int{0: 100, s: 100},
			setup: func(k *sim, c *Config) { k.busy, c.Horizon, c.MaxRounds = time.Minute, 48*s, 1 },
			want:  Unsettled, lo: 180, hi: 180},
		{name: "a kernel that evicts more than asked while other jobs cut the only round short", sizes: map[time.Duration]int{0: 100, s: 100},
			setup: func(k *sim, c *Config) { k.over, k.busy, k.busyFor, c.MaxRounds = 50, 30*s, 0.4, 1 },
			want:  Unsettled, lo: 200, hi: 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, cfg := newSim(tt.sizes), DefaultConfig()
			if tt.setup != nil {
				tt.setup(k, &cfg)
			}
			got := k.measure(t, cfg)
			if got.Phase != tt.want {
				t.Fatalf("phase = %s, want %s", got.Phase, tt.want)
			}
			if got.Cache < tt.lo*mib || got.Cache > tt.hi*mib {
				t.Errorf("cache = %d MiB, want %d to %d (%d rounds)", got.Cache/mib, tt.lo, tt.hi, got.Rounds)
			}
			if slack := (Slack{got.Slack.Mapped / mib, got.Slack.New / mib, got.Slack.Room / mib}); slack != tt.slack {
				t.Errorf("slack = %+v MiB, want %+v", slack, tt.slack)
			}
			if got.Slack.Total() > got.Cache {
				t.Errorf("slack = %d MiB of %d", got.Slack.Total()/mib, got.Cache/mib)
			}
			if got.Returned > tt.returned*mib {
				t.Errorf("cost %d MiB of re-reading, want at most %d", got.Returned/mib, tt.returned)
			}
			if got.Burst != tt.burst*mib {
				t.Errorf("suggests a burst of %d MiB, want %d", got.Burst/mib, tt.burst)
			}
			if cfg.Burst = got.Burst; got.Burst > 0 {
				if again := k.measure(t, cfg); again.Phase != Settled || again.Slack.Mapped > 0 || again.Burst > 0 {
					t.Errorf("with the burst that it suggests: %+v", again)
				}
			}
		})
	}
}

// TestRefilling has less come back in a horizon than the mebibyte that a chunk of sim has.
func TestRefilling(t *testing.T) {
	const kib = 1 << 10
	tests := []struct {
		name     string
		round    bool    // the kernel has taken all but a mebibyte of ten in the first round, and not before the start
		early    uint64  // bytes read back within half a horizon
		back     uint64  // and per horizon since the eviction
		waiting  float64 // share of the time since then that tasks wait
		stops    int     // after how many horizons; never when zero
		budget   float64 // the default when zero
		want     Phase
		horizons int    // until then
		cache    uint64 // MiB, once done
	}{
		{name: "nothing comes back", want: Settled, horizons: 1, cache: 1},
		{name: "tasks wait for something else", back: 4 * kib, waiting: 0.95, want: Settled, horizons: 1, cache: 1},
		{name: "tasks wait half of the time", back: 200 * kib, waiting: 0.5, want: Settled, horizons: 1, cache: 1},
		{name: "tasks wait nearly all of the time for what comes back", back: 200 * kib, waiting: 0.95, want: Unsettled, horizons: 1, cache: 1},
		{name: "the same, and stalls do not matter", back: 200 * kib, waiting: 0.95, budget: 1, want: Settled, horizons: 1, cache: 1},
		{name: "nothing comes back after a round", round: true, want: Settled, horizons: 1, cache: 1},
		{name: "data comes back after a round and no task waits", round: true, back: 100 * kib, want: Settled, horizons: 1, cache: 1},
		{name: "tasks wait for something else after a round", round: true, back: 4 * kib, waiting: 0.5, want: Settled, horizons: 5, cache: 1},
		{name: "data in use is soon back after a round and tasks wait for something else", round: true, early: 500 * kib, waiting: 0.5, want: Settled, horizons: 5, cache: 1},
		{name: "tasks wait after a round for what comes back", round: true, back: 100 * kib, waiting: 0.5, want: Unsettled, horizons: 5, cache: 10},
		{name: "tasks wait after a round until all is back", round: true, back: 200 * kib, waiting: 0.5, stops: 2, want: Settled, horizons: 2, cache: 1},
		{name: "tasks wait after a round, and stalls do not matter", round: true, back: 100 * kib, waiting: 0.5, budget: 1, want: Settled, horizons: 1, cache: 1},
		{name: "enough comes back for another round", round: true, back: 1000 * kib, waiting: 0.5, want: Evict, horizons: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.StallBudget = cmp.Or(tt.budget, cfg.StallBudget)
			m, h := New(cfg), cfg.Horizon
			taken, since, rounds := uint64(9*mib), time.Duration(0), 1 // since the kernel has taken them
			if tt.round {
				taken, rounds = 0, 2
			}
			sample := func(now time.Duration) cgroup.Sample {
				back := tt.back * uint64(since/s) / uint64(h/s)
				if since >= h/2 {
					back += tt.early
				}
				cache, waited := 10*mib-taken+back, since
				if tt.stops > 0 {
					waited = min(since, time.Duration(tt.stops)*h)
				}
				return cgroup.Sample{
					Time: time.Unix(1000, 0).Add(now), Current: cache, File: cache, Refaulted: back, Evicted: taken,
					Often: cgroup.Stall{IO: time.Duration(tt.waiting * float64(waited)), Over: now},
				}
			}
			for now := time.Duration(0); ; now += s {
				n := m.Step(sample(now))
				if got := m.Status(); got.Phase.Done() || got.Rounds == rounds {
					if horizons := int(since / h); got.Phase != tt.want || horizons != tt.horizons || got.Cache/mib != tt.cache {
						t.Errorf("%s at %d MiB after %d horizons, want %s at %d after %d", got.Phase, got.Cache/mib, horizons, tt.want, tt.cache, tt.horizons)
					}
					return
				}
				if n > 0 {
					taken = 9 * mib
					m.Reclaimed(sample(now))
				}
				if taken > 0 {
					since += s
				}
			}
		})
	}
}

func TestSlowed(t *testing.T) {
	tests := []struct {
		name      string
		overspent bool
		tookMore  bool
		waiting   float64 // share of the time that tasks wait at the end of the round
		left      uint64  // MiB of 100
		uncut     uint64  // MiB
		small     bool    // the next round
	}{
		{name: "nothing of the kind", left: 90},
		{name: "stalls cut it short", overspent: true, left: 90, uncut: 100, small: true},
		{name: "tasks wait at the end", waiting: 0.5, left: 90},
		{name: "tasks wait and the kernel took far more", tookMore: true, waiting: 0.5, left: 50, uncut: 100},
		{name: "no task waits and the kernel took far more", tookMore: true, left: 50},
		{name: "tasks wait and too little is left", waiting: 0.5, left: 3, uncut: 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := New(DefaultConfig())
			at := func(d time.Duration, cache uint64) cgroup.Sample {
				stall := cgroup.Stall{IO: time.Duration(tt.waiting * float64(d)), Over: d}
				return cgroup.Sample{Time: time.Unix(1000, 0).Add(d), Current: cache * mib, File: cache * mib, Often: stall}
			}
			m.round, m.overspent, m.status.Phase = at(0, 100), tt.overspent, Watch
			now := at(time.Minute, tt.left)
			m.recent = []cgroup.Sample{m.round, now}
			if m.slowed(now, tt.tookMore); m.uncut != tt.uncut*mib || (m.step == m.cfg.MinStep) != tt.small {
				t.Errorf("no less than %d MiB, next step %.2f; want %d, small %t", m.uncut/mib, m.step, tt.uncut, tt.small)
			}
		})
	}
}

func TestOverBudget(t *testing.T) {
	tests := []struct {
		name   string
		before float64       // share of the time that tasks waited before the first eviction
		during float64       // and since the round began
		after  time.Duration // since the round began
		budget float64       // the default when zero
		want   bool
	}{
		{name: "no wait", after: 15 * s},
		{name: "within the budget", during: 0.04, after: 15 * s},
		{name: "over the budget", during: 0.06, after: 15 * s, want: true},
		{name: "one slow read at the start", during: 0.2, after: 3 * s},
		{name: "no more than before", before: 0.5, during: 0.5, after: 15 * s},
		{name: "less than before", before: 0.5, during: 0.2, after: 15 * s},
		{name: "within the budget, half of it hidden", before: 0.5, during: 0.52, after: 15 * s},
		{name: "over the budget, half of it hidden", before: 0.5, during: 0.53, after: 15 * s, want: true},
		{name: "over the budget, most of it hidden", before: 0.9, during: 0.91, after: 15 * s, want: true},
		// The time and the waits are not read at the same moment, so that waits can seem to take longer than the time.
		{name: "all the time, and stalls do not matter", before: 1, during: 1, after: 15 * s, budget: 1},
		{name: "seemingly more before, and stalls do not matter", before: 1.01, during: 0.9, after: 15 * s, budget: 1},
		{name: "seemingly more since, and stalls do not matter", before: 0.99, during: 1.01, after: 15 * s, budget: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.StallBudget = cmp.Or(tt.budget, cfg.StallBudget)
			m := New(cfg)
			waited := func(from cgroup.Sample, share float64) cgroup.Sample {
				stall := cgroup.Stall{IO: from.Often.IO + time.Duration(share*float64(tt.after)), Over: from.Often.Over + tt.after}
				return cgroup.Sample{Time: from.Time.Add(tt.after), Often: stall}
			}
			start := cgroup.Sample{Time: time.Unix(1000, 0)}
			m.round = waited(start, tt.before)
			m.stall = m.round.Stalled(start)
			now := waited(m.round, tt.during)
			if got := m.overBudget(now); got != tt.want {
				t.Errorf("over budget: %t, want %t", got, tt.want)
			}
		})
	}
}

func TestTurn(t *testing.T) {
	const ms = time.Millisecond
	tests := []struct {
		name    string
		horizon time.Duration
		want    time.Duration
	}{
		{name: "a minute", horizon: time.Minute, want: 200 * ms},
		{name: "an hour", horizon: time.Hour, want: 200 * ms},
		{name: "as short as leaves the turn as long", horizon: 6400 * ms, want: 200 * ms},
		{name: "shorter than that", horizon: 4800 * ms, want: 150 * ms},
		{name: "as short as shortens the turn", horizon: 2560 * ms, want: 80 * ms},
		{name: "shorter than that too", horizon: 2500 * ms, want: 80 * ms},
		{name: "absurd", horizon: 10, want: 80 * ms},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Turn(tt.horizon); got != tt.want {
				t.Errorf("turn = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestNeed(t *testing.T) {
	now := cgroup.Sample{Current: 900 * mib, File: 400 * mib}
	tests := []struct {
		name   string
		status Status
		now    cgroup.Sample
		want   uint64 // MiB
	}{
		{name: "heap now and cache as measured", status: Status{Phase: Settled, Cache: 100 * mib}, now: now, want: 600},
		{name: "cache that is not back yet", status: Status{Phase: Settled, Cache: 500 * mib}, now: now, want: 1000},
		{name: "all in use when constrained", status: Status{Phase: Constrained, Cache: 100 * mib}, now: now, want: 900},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.status.Need(tt.now); got != tt.want*mib {
				t.Errorf("need = %d MiB, want %d", got/mib, tt.want)
			}
		})
	}
}

// group is a sim that lives in the time of the test and fails when told to.
type group struct {
	*sim
	readErr, reclaimErr error
	goneErr             error            // from reading it once something was evicted
	polls               *[]time.Duration // the turn of each
}

func (g group) Read() (cgroup.Sample, error) {
	if d := time.Since(g.now); d > 0 {
		g.advance(d)
	}
	if g.count.Evicted > 0 && g.goneErr != nil {
		return cgroup.Sample{}, g.goneErr
	}
	return g.sample(), g.readErr
}

func (g group) Poll(turn time.Duration) { *g.polls = append(*g.polls, turn) }

func (g group) Reclaim(n uint64) error {
	g.evict(int(n / mib))
	return g.reclaimErr
}

func (g group) Survey() { g.surveys++ }

func TestRun(t *testing.T) {
	errRead, errReclaim, errStop := errors.New("read"), errors.New("reclaim"), errors.New("stop")
	tests := []struct {
		name       string
		group      group
		cold       int           // MiB beside the 100 that are in use
		veiled     bool          // the cold data is mapped, comes last, and shows only in a survey
		rate       int           // most MiB read back per second; no limit when zero
		confirm    int           // bounces in a row that settle; the default when zero
		stop       time.Duration // how long after the start it is stopped; never when zero
		noProgress bool
		horizon    time.Duration // a minute when zero
		tick       time.Duration // two seconds when zero
		every      time.Duration // time between two samples; two seconds when zero
		want       Phase
		err        error
	}{
		{name: "to the end", cold: 200, want: Settled},
		{name: "with more samples", cold: 200, tick: s / 2, every: s / 2, want: Settled},
		{name: "with a short horizon", cold: 200, horizon: 15 * s, every: s / 2, want: Settled},
		{name: "with an absurd horizon", horizon: 10, every: s / 1000, want: Settled},
		{name: "to the end, with data that only a survey shows", cold: 200, veiled: true, want: Settled},
		{name: "to the end, with a burst that takes long to come back", cold: 200, veiled: true, rate: 1, want: Settled},
		{name: "to the end, with one bounce that settles", cold: 200, confirm: 1, want: Settled},
		{name: "without progress", noProgress: true, want: Settled},
		{name: "cgroup is gone", group: group{readErr: errRead}, want: Baseline, err: errRead},
		{name: "cgroup goes away", group: group{goneErr: errRead}, want: Evict, err: errRead},
		{name: "reclaim is refused", group: group{reclaimErr: errReclaim}, want: Evict, err: errReclaim},
		{name: "stopped before the first eviction", stop: 30 * s, want: Baseline, err: errStop},
		{name: "stopped at a sample that asks for a reclaim", cold: 200, stop: 64 * s, want: Evict, err: errStop},
		{name: "stopped between two samples", cold: 200, stop: 65 * s, want: Evict, err: errStop},
		{name: "stopped while hot data comes back", stop: 65 * s, want: Evict, err: errStop},
		{name: "stopped in a later round", cold: 200, stop: 185 * s, want: Watch, err: errStop},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				g := tt.group
				g.sim, g.polls = newSim(map[time.Duration]int{s: 100, 0: tt.cold}), new([]time.Duration)
				g.now, g.rate = time.Now(), tt.rate
				if tt.veiled {
					g.veiled, g.victim = true, mappedLast
					for _, c := range g.chunks {
						c.mapped = c.period == 0
					}
				}
				began, steps, atStop := g.now, 0, uint64(0)
				stop := func() {
					atStop = g.count.Evicted
					cancel(errStop)
				}
				cfg := DefaultConfig()
				cfg.Horizon, cfg.Confirm = cmp.Or(tt.horizon, cfg.Horizon), cmp.Or(tt.confirm, cfg.Confirm)
				var last time.Time
				progress := func(cgroup.Sample, Status) {
					if every := cmp.Or(tt.every, 2*s); steps > 0 && time.Since(last) != every {
						t.Fatalf("%s between two samples, want %s", time.Since(last), every)
					}
					last = time.Now()
					if steps++; tt.stop > 0 && time.Since(began) == tt.stop {
						stop()
					}
				}
				if tt.stop%(2*s) != 0 {
					time.AfterFunc(tt.stop, func() {
						synctest.Wait()
						stop()
					})
				}
				if tt.noProgress {
					progress = nil
				}
				got, err := Run(ctx, g, cfg, cmp.Or(tt.tick, 2*s), progress)
				if got.Phase != tt.want || !errors.Is(err, tt.err) {
					t.Errorf("phase %s, error %v; want %s and %v", got.Phase, err, tt.want, tt.err)
				}
				polls, least := *g.polls, int(time.Since(began)/cgroup.PollEvery)*9/10
				if polls[0] != 0 || len(polls)-1 < least {
					t.Errorf("polled %d times, first with a turn of %s; want with none, and then at least %d times", len(polls), polls[0], least)
				}
				if i := slices.IndexFunc(polls[1:], func(turn time.Duration) bool { return turn != Turn(cfg.Horizon) }); i >= 0 {
					t.Errorf("polled with a turn of %s, want %s", polls[i+1], Turn(cfg.Horizon))
				}
				if tt.want == Settled && got.Cache > 120*mib {
					t.Errorf("cache = %d MiB, of which 100 are in use", got.Cache/mib)
				}
				if most := got.Rounds + 2; g.surveys > most { // at the start, before the first round and after each
					t.Errorf("%d surveys, want at most %d", g.surveys, most)
				}
				if (steps == 0) != (tt.noProgress || tt.group.readErr != nil) {
					t.Errorf("%d progress reports", steps)
				}
				if tt.stop > 0 && g.count.Evicted != atStop {
					t.Errorf("evicted %d MiB after the stop", (g.count.Evicted-atStop)/mib)
				}
				if (tt.err == nil || tt.stop > 0) && (got.Evicted != g.count.Evicted || got.Returned != g.count.Refaulted) {
					t.Errorf("evicted %d MiB and returned %d, but reports %d and %d", g.count.Evicted/mib, g.count.Refaulted/mib,
						got.Evicted/mib, got.Returned/mib)
				}
			})
		})
	}
}
