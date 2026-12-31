package knownneed

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kyleseneker/refault/internal/cgroup"
	"github.com/kyleseneker/refault/internal/meter"
)

const (
	root        = "/sys/fs/cgroup"
	workloadEnv = "REFAULT_WORKLOAD"
	cgroupEnv   = "REFAULT_CGROUP"
	tick        = 200 * time.Millisecond
)

func TestMain(m *testing.M) {
	if spec := os.Getenv(workloadEnv); spec != "" {
		var w Workload
		err := json.Unmarshal([]byte(spec), &w)
		if err == nil {
			// Docker denies clone3, which could start the process in its cgroup.
			err = os.WriteFile(filepath.Join(os.Getenv(cgroupEnv), "cgroup.procs"), []byte("0"), 0)
		}
		if err == nil && w.Pinned {
			err = pin()
		}
		if err == nil {
			err = w.Run(context.Background(), func() { fmt.Println("ready") })
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// pin keeps this process on one CPU, so that the kernel shows all the time that its threads wait. See TestPoll.
func pin() error {
	var all, one unix.CPUSet
	if err := unix.SchedGetaffinity(0, &all); err != nil {
		return err
	}
	cpu := 0
	for skip := os.Getpid() % all.Count(); skip > 0 || !all.IsSet(cpu); cpu++ {
		if all.IsSet(cpu) {
			skip--
		}
	}
	one.Set(cpu)
	threads, err := os.ReadDir("/proc/self/task")
	for _, thread := range threads { // later ones start on the CPU of the one that starts them
		id, _ := strconv.Atoi(thread.Name())
		err = errors.Join(err, unix.SchedSetaffinity(id, &one))
	}
	return err
}

// kernelTest skips t unless REFAULT_KERNEL says that this process may change its cgroup hierarchy, as it may in the
// container of `make test-kernel`.
func kernelTest(t *testing.T) {
	t.Helper()
	if os.Getenv("REFAULT_KERNEL") == "" {
		t.Skip("set REFAULT_KERNEL=1 to measure workloads on this kernel")
	}
	if err := delegate(); err != nil {
		t.Fatal("cannot set up cgroups:", err)
	}
}

// delegate moves this process out of the root of its hierarchy so that cgroups below it can have controllers.
func delegate() error {
	// Only the root of the whole machine has no type. Its processes are not for a test to move.
	if _, err := os.Stat(filepath.Join(root, "cgroup.type")); err != nil {
		return fmt.Errorf("run this in a container that has a cgroup namespace: %w", err)
	}
	leaf := filepath.Join(root, "test")
	if err := os.MkdirAll(leaf, 0o755); err != nil {
		return err
	}
	pids, err := os.ReadFile(filepath.Join(root, "cgroup.procs"))
	if err != nil {
		return err
	}
	for _, pid := range strings.Fields(string(pids)) {
		if err := os.WriteFile(filepath.Join(leaf, "cgroup.procs"), []byte(pid), 0); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), []byte("+memory +io"), 0)
}

// start runs the workloads in one cgroup of their own, a process each, and returns once they have loaded their data.
func start(t *testing.T, ws []Workload) string {
	t.Helper()
	dir := filepath.Join(root, strings.NewReplacer("/", "_", " ", "_", ",", "").Replace(t.Name()))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(dir) })
	// The known needs are those without swap. A kernel that has none has no such file.
	if err := os.WriteFile(filepath.Join(dir, "memory.swap.max"), []byte("0"), 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, w := range ws {
		w.Dir = t.TempDir()
		spec, err := json.Marshal(w)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/proc/self/exe")
		cmd.Env = append(os.Environ(), workloadEnv+"="+string(spec), cgroupEnv+"="+dir, "GOMAXPROCS=1")
		cmd.Stderr = os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		if line, err := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
			t.Fatalf("workload did not start: %q %v", line, err)
		}
	}
	return dir
}

// known returns the MiB of cache that the workloads keep using, and of memory that cannot be taken from them.
func known(ws []Workload) (cache, fixed int) {
	for _, w := range ws {
		cache += w.Hot + w.Warm + w.Random
		if w.ReadBack || w.StreamPeriod > config().Horizon {
			cache += w.Stream // the piece that waits to be read, or room for a burst
		}
		fixed += w.Heap + w.ColdHeap + w.Shared + w.InMemory
	}
	return cache, fixed
}

func config() meter.Config {
	c := meter.DefaultConfig()
	c.Horizon = 2500 * time.Millisecond
	c.StallBudget = 1 // the tests share a disk, where they stall each other
	return c
}

func read(t *testing.T, g *cgroup.Group) cgroup.Sample {
	t.Helper()
	s, err := g.Read()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRun(t *testing.T) {
	const tooMuch = 1 << 40 // MiB
	tests := []struct {
		name  string
		w     Workload
		noDir bool
		full  bool     // no space for hot data
		files []string // left behind by a run
		err   bool
	}{
		{name: "read", w: Workload{Heap: 1, Hot: 1, Warm: 1, Cold: 1, ReadTwice: true}, files: []string{"cold", "hot"}},
		{name: "mapped", w: Workload{Hot: 1, Cold: 1, HotMapped: true, ColdMapped: true}, files: []string{"cold", "hot"}},
		{name: "streaming", w: Workload{Stream: 1}, files: []string{"stream0"}},
		{name: "bursts read back", w: Workload{Stream: 1, StreamPeriod: time.Minute, ReadBack: true}, files: []string{"stream0"}},
		{name: "shared memory", w: Workload{Shared: 1}},
		{name: "file in memory", w: Workload{InMemory: 1}},
		{name: "waiting", w: Workload{Waiting: 0.5}, files: []string{"waiting"}},
		{name: "random", w: Workload{Random: 1, RandomPeriod: slice}, files: []string{"random"}},
		{name: "nowhere for hot data", w: Workload{Hot: 1}, noDir: true, err: true},
		{name: "no space", w: Workload{Hot: 1}, full: true, files: []string{"hot"}, err: true},
		{name: "nowhere for cold data", w: Workload{Cold: 1}, noDir: true, err: true},
		{name: "nowhere for random data", w: Workload{Random: 1}, noDir: true, err: true},
		{name: "nowhere to stream to", w: Workload{Stream: 1}, noDir: true, err: true},
		{name: "nothing to wait for", w: Workload{Waiting: 1}, noDir: true, err: true},
		{name: "too much heap", w: Workload{Heap: tooMuch}, err: true},
		{name: "too much cold heap", w: Workload{ColdHeap: tooMuch}, err: true},
		{name: "too much shared memory", w: Workload{Shared: tooMuch}, err: true},
		{name: "too large a file in memory", w: Workload{InMemory: tooMuch}, err: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.w.Dir = dir; tt.noDir {
				tt.w.Dir = filepath.Join(dir, "missing")
			}
			if tt.full {
				if err := os.Symlink("/dev/full", filepath.Join(dir, "hot")); err != nil {
					t.Fatal(err)
				}
			}
			ctx, stop := context.WithTimeout(t.Context(), 3*slice)
			defer stop()
			ready := false
			if err := tt.w.Run(ctx, func() { ready = true }); (err != nil) != tt.err {
				t.Fatalf("error = %v, want any: %t", err, tt.err)
			}
			if !tt.err && !ready {
				t.Error("never became ready")
			}
			var files []string
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				files = append(files, e.Name())
			}
			if !slices.Equal(files, tt.files) {
				t.Errorf("files = %v, want %v", files, tt.files)
			}
		})
	}
}

// counter returns the number after key in a file of names and numbers, or the number that is all of the file when key
// is empty. It is zero when there is none.
func counter(path, key string) uint64 {
	b, _ := os.ReadFile(path)
	for line := range strings.Lines(string(b)) {
		if f := strings.Fields(line); len(f) > 0 && (key == "" || f[0] == key) {
			n, _ := strconv.ParseUint(f[len(f)-1], 10, 64)
			return n
		}
	}
	return 0
}

// logOthers reports, once t is done, what was reclaimed for other reasons than a measurement: because the machine or
// the container of the test ran short. That evicts cold data too, which the measurements are meant to find themselves.
func logOthers(t *testing.T) {
	t.Helper()
	machine := func() uint64 { return counter("/proc/vmstat", "pgsteal_kswapd") }
	container := func() uint64 { return counter(filepath.Join(root, "memory.events.local"), "max") }
	m, c := machine(), container()
	t.Cleanup(func() {
		t.Logf("reclaimed by others: %d MiB on the machine, and the container was at its limit %d times; in use at most %d MiB",
			(machine()-m)*uint64(os.Getpagesize())/mib, container()-c, counter(filepath.Join(root, "memory.peak"), "")/mib)
	})
}

// watch polls g for a while, with the turn of a measurement or as told, and returns a sample from before and one from
// after. Told a turn that is longer than that, it reads how long tasks wait at every poll, and told none, at no poll.
func watch(t *testing.T, g *cgroup.Group, d time.Duration, turn ...time.Duration) (a, b cgroup.Sample) {
	t.Helper()
	turn = append(turn, meter.Turn(config().Horizon))
	poll := time.NewTicker(cgroup.PollEvery)
	defer poll.Stop()
	g.Poll(0)
	a = read(t, g)
	for time.Since(a.Time) < d {
		if <-poll.C; turn[0] > 0 {
			g.Poll(turn[0])
		}
	}
	g.Poll(0)
	return a, read(t, g)
}

// TestPoll checks that the waits of a thread show: of one that always waits, though it moves between CPUs, and of one
// that waits a little at a time, though its CPU then has next to nothing to do. Neither shows in the other's way.
func TestPoll(t *testing.T) {
	kernelTest(t)
	always, little := Workload{Waiting: 1}, Workload{Waiting: 0.03, Pinned: true}
	tests := []struct {
		name string
		w    Workload
		disk string          // limit on what the disk reads for it in a second, as in io.max; none when empty
		turn []time.Duration // that of a measurement when empty
		lo   float64         // share of the time
	}{
		// For comparison: the more CPUs there are, the less shows.
		{name: "always waits, never read", w: always, disk: "riops=120", turn: []time.Duration{0}},
		{name: "always waits", w: always, disk: "riops=120", lo: 0.7},
		// For comparison: the slower the kernel's clock ticks, the less shows. Of a thread that waits this little, nothing does.
		{name: "waits a little, always read", w: little, turn: []time.Duration{time.Hour}},
		{name: "waits a little", w: little, lo: 0.01},
		// For comparison: both at once is more than the kernel can show.
		{name: "waits a little, on any CPU", w: Workload{Waiting: 0.03}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := start(t, []Workload{tt.w})
			if tt.disk != "" {
				slowDisk(t, dir, tt.disk)
			}
			g, err := cgroup.Open(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			from, to := watch(t, g, 5*time.Second, tt.turn...)
			share := func(a, b cgroup.Stall) float64 {
				return 100 * (b.IO - a.IO).Seconds() / max(b.Over-a.Over, 1).Seconds()
			}
			t.Logf("waits %.2f%% of the time: %.2f%% of the %s in which that was read often, %.2f%% of the %s in which it was not",
				100*to.Stalled(from), share(from.Often, to.Often), (to.Often.Over - from.Often.Over).Round(time.Millisecond),
				share(from.Seldom, to.Seldom), (to.Seldom.Over - from.Seldom.Over).Round(time.Millisecond))
			if got := to.Stalled(from); got < tt.lo {
				t.Errorf("want at least %.0f%%", 100*tt.lo)
			}
		})
	}
}

func TestMeasuredNeed(t *testing.T) {
	kernelTest(t)
	logOthers(t)
	base := Workload{Heap: 50, Hot: 50, Warm: 50, Cold: 200}
	tests := []struct {
		name   string
		change func(*Workload)
		beside *Workload // a second process in the same cgroup
		burst  uint64    // MiB; the default when zero
		budget float64   // share of the time that a round may stall; that of config when zero
		settle int       // bounces in a row that settle; those of config when zero
		limit  int       // MiB; none when zero
		later  bool      // the limit begins in the second round
		want   meter.Phase
		lo, hi int    // MiB of cache
		slack  bool   // part of the result may be untested
		either bool   // may also end unsettled, which leaves the need high and reports no slack
		alone  bool   // too large to run beside others, or needs more of the disk than they leave
		disk   string // limit on what the disk reads for it in a second, as in io.max; none when empty
	}{
		{name: "read", want: meter.Settled, lo: 95, hi: 120},
		{name: "read twice", change: func(w *Workload) { w.ReadTwice = true }, want: meter.Settled, lo: 95, hi: 120},
		{name: "mmap", change: func(w *Workload) { w.HotMapped, w.ColdMapped = true, true }, want: meter.Settled, lo: 95, hi: 120},
		{name: "hot read, cold mmap", change: func(w *Workload) { w.ColdMapped = true }, want: meter.Settled, lo: 95, hi: 120},
		{name: "hot read, cold mmap, no burst", change: func(w *Workload) { w.ColdMapped = true }, burst: 1, want: meter.Settled, lo: 95, hi: 305, slack: true},
		// Its reads wait for each other. With no stall budget, data that a slow disk holds up would pass for cold.
		{name: "random read, cold mmap", alone: true, budget: 0.3, change: func(w *Workload) {
			*w = Workload{Heap: 150, Random: 100, RandomPeriod: 3 * config().Horizon, Cold: 60, ColdMapped: true}
		}, want: meter.Settled, lo: 80, hi: 120},
		{name: "streaming", change: func(w *Workload) { w.Stream = 4 }, want: meter.Settled, lo: 95, hi: 140, slack: true},
		{name: "log", change: func(w *Workload) { w.Cold, w.Stream = 0, 4 }, want: meter.Settled, lo: 95, hi: 140, slack: true},
		// Eight run at a time, in this order. No more than two of them write new data, which slows the others' disk.
		{name: "hot mmap, cold read", change: func(w *Workload) { w.HotMapped = true }, want: meter.Settled, lo: 95, hi: 120},
		{name: "cold heap", change: func(w *Workload) { w.ColdHeap = 150 }, want: meter.Settled, lo: 95, hi: 120},
		// At a new limit the kernel first takes more than it has to. Until a busy disk has brought that back, nothing is evicted.
		{name: "constrained", alone: true, change: func(w *Workload) { w.Cold = 0 }, limit: 110, want: meter.Constrained},
		{name: "constrained later", limit: 135, later: true, want: meter.Constrained},
		// A burst evicts some 75 MiB at once. With no stall budget, refault does not wait for a disk that is slow to bring it back.
		{name: "two processes", alone: true, change: func(w *Workload) { *w = Workload{Heap: 25, Hot: 25, Warm: 25, Cold: 100} },
			beside: &Workload{Heap: 25, Hot: 25, Warm: 25, Cold: 100, HotMapped: true, ColdMapped: true}, want: meter.Settled, lo: 95, hi: 120},
		// 8 MiB per second, too slow to bring back within a horizon what the kernel evicts at once, in a burst or not. By
		// bytes, because some disks split what is read ahead into reads of 4 KiB, and each would count.
		{name: "two processes, slow disk", alone: true, disk: "rbps=8388608", budget: meter.DefaultConfig().StallBudget,
			change: func(w *Workload) { *w = Workload{Heap: 25, Hot: 25, Warm: 25, Cold: 100} },
			beside: &Workload{Heap: 25, Hot: 25, Warm: 25, Cold: 100, HotMapped: true, ColdMapped: true}, want: meter.Settled, lo: 98, hi: 120},
		// So slow that five horizons bring back most of what a burst evicts, but not all. The rest may not pass for cold. One
		// round has to do before the burst, because more of them often reach mapped files, and then none is needed.
		{name: "two processes, very slow disk", alone: true, disk: "rbps=5242880", budget: meter.DefaultConfig().StallBudget, settle: 1,
			change: func(w *Workload) { *w = Workload{Heap: 25, Hot: 15, Warm: 15} },
			beside: &Workload{Heap: 25, Hot: 110, Warm: 110, HotMapped: true}, want: meter.Settled, either: true, lo: 240, hi: 260},
		{name: "shared memory", change: func(w *Workload) { w.Shared = 100 }, want: meter.Settled, lo: 95, hi: 120},
		{name: "file in memory, cold mmap", change: func(w *Workload) { w.ColdMapped, w.InMemory = true, 200 }, want: meter.Settled, lo: 95, hi: 120},
		// It must not pass for mapped files, which would be out of reach here and so count as slack.
		{name: "much shared memory, no burst", change: func(w *Workload) { w.Shared = 300 }, burst: 1, want: meter.Settled, lo: 95, hi: 120},
		{name: "stream read back", change: func(w *Workload) { w.Stream, w.ReadBack = 4, true }, want: meter.Settled, lo: 95, hi: 145, slack: true},
		{name: "bursts", change: func(w *Workload) { w.Stream, w.StreamPeriod = 30, 3*config().Horizon }, want: meter.Settled, either: true,
			lo: 120, hi: 170, slack: true},
		// Ten times the others. The steps are shares of the cache, but the burst is a fixed size and too small for the second.
		{name: "large", alone: true, change: func(w *Workload) { *w = Workload{Heap: 50, Hot: 500, Warm: 500, Cold: 1000} },
			want: meter.Settled, lo: 950, hi: 1200},
		{name: "large, hot read, cold mmap", alone: true, change: func(w *Workload) { *w = Workload{Heap: 50, Hot: 250, Warm: 250, Cold: 750, ColdMapped: true} },
			want: meter.Settled, lo: 475, hi: 1275, slack: true},
		// A thread that waits for a slow disk anyway hides that the others wait for what was evicted. A figure may be too high
		// then, but not too low. If it nearly always waits, nothing can be told, so nothing may be evicted.
		{name: "random read, a thread waits", disk: "riops=120", budget: meter.DefaultConfig().StallBudget, change: func(w *Workload) {
			*w = Workload{Heap: 150, Random: 100, RandomPeriod: 3 * config().Horizon, Cold: 60, ColdMapped: true, Waiting: 0.8, Pinned: true}
		}, want: meter.Settled, either: true, lo: 80, hi: 180},
		{name: "random read, a thread always waits", disk: "riops=120", budget: meter.DefaultConfig().StallBudget, change: func(w *Workload) {
			*w = Workload{Heap: 150, Random: 100, RandomPeriod: 3 * config().Horizon, Cold: 60, ColdMapped: true, Waiting: 1, Pinned: true}
		}, want: meter.Unsettled, lo: 170, hi: 180},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.alone {
				t.Parallel() // which starts after those that run alone
			}
			w, cfg := base, config()
			if tt.change != nil {
				tt.change(&w)
			}
			ws := []Workload{w}
			if tt.beside != nil {
				ws = append(ws, *tt.beside)
			}
			uses, heap := known(ws)
			if tt.burst > 0 {
				cfg.Burst = tt.burst * mib
			}
			if tt.budget > 0 {
				cfg.StallBudget = tt.budget
			}
			if tt.settle > 0 {
				cfg.Confirm = tt.settle
			}
			dir := start(t, ws)
			if tt.limit > 0 && !tt.later {
				setLimit(t, dir, uint64(tt.limit)*mib)
			}
			if tt.disk != "" {
				slowDisk(t, dir, tt.disk)
			}
			g, err := cgroup.Open(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			before, began := read(t, g), time.Now()
			got, err := meter.Run(t.Context(), g, cfg, tick, func(_ cgroup.Sample, s meter.Status) {
				if tt.later && s.Rounds == 2 {
					setLimit(t, dir, uint64(tt.limit)*mib)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			after := read(t, g)
			need := got.Need(after)
			t.Logf("in use %d, working set %d -> need %d, slack %d MiB (cache %d, known %d); %s, %d rounds, %s; evicted %d, returned %d; "+
				"slack: mapped %d, new %d, room %d",
				before.Current/mib, before.WorkingSet()/mib, need/mib, got.Slack.Total()/mib, got.Cache/mib, uses,
				got.Phase, got.Rounds, time.Since(began).Round(time.Second), got.Evicted/mib, got.Returned/mib,
				got.Slack.Mapped/mib, got.Slack.New/mib, got.Slack.Room/mib)
			if got.Phase != tt.want && (!tt.either || got.Phase != meter.Unsettled) {
				t.Fatalf("phase = %s, want %s", got.Phase, tt.want)
			}
			if tt.want == meter.Settled && got.Rounds == 0 {
				t.Fatal("measured nothing")
			}
			if tt.want == meter.Constrained {
				if got.Evicted != 0 && !tt.later {
					t.Errorf("evicted %d MiB from a cgroup that is short of memory", got.Evicted/mib)
				}
				return
			}
			if fixed := int(after.Fixed() / mib); fixed < heap {
				t.Errorf("fixed = %d MiB, less than the %d that cannot be taken", fixed, heap)
			}
			var wrong []string
			if cache := int(got.Cache / mib); cache < tt.lo || cache > tt.hi {
				wrong = append(wrong, fmt.Sprintf("cache need = %d MiB, want %d to %d", cache, tt.lo, tt.hi))
			}
			if got.Slack.Total() > 0 && !tt.slack {
				wrong = append(wrong, fmt.Sprintf("slack = %d MiB, want none", got.Slack.Total()/mib))
			}
			if least, most := int((got.Cache-got.Slack.Total())/mib), uses*13/10; least > most && got.Phase == meter.Settled {
				wrong = append(wrong, fmt.Sprintf("cache need without slack = %d MiB, want at most %d", least, most))
			}
			if tt.burst == 0 && got.Burst > 0 { // which is what it suggests to reach the mapped files, so that has to do it
				cfg.Burst = got.Burst
				again, err := meter.Run(t.Context(), g, cfg, tick, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("with a burst of %d MiB: %s, cache %d, slack %+v, returned %d MiB", cfg.Burst/mib, again.Phase, again.Cache/mib, again.Slack, again.Returned/mib)
				if again.Slack.Mapped > 0 || int(again.Cache/mib) > uses*13/10 {
					wrong = append(wrong, "the burst that it suggests does not reach the mapped files")
				}
			}
			if tt.burst == 0 && tt.disk == "" { // on a slow disk that others wait for, a limit that is too low does not show
				refill(t, g, max(w.RandomPeriod, cfg.Horizon))
				least := need
				if tt.slack {
					least = after.Fixed() + uint64(uses)*mib
				}
				wrong = append(wrong, checkLimits(t, g, dir, need, least, max(cfg.Horizon, w.StreamPeriod))...)
			}
			for _, w := range wrong {
				t.Error(w)
			}
		})
	}
}

// TestSwap checks that measuring puts nothing in swap, on a machine where the kernel would if it were left to choose.
func TestSwap(t *testing.T) {
	kernelTest(t)
	var machine unix.Sysinfo_t
	if err := unix.Sysinfo(&machine); err != nil {
		t.Fatal(err)
	}
	if machine.Freeswap == 0 {
		t.Skip("this machine has no swap")
	}
	w := Workload{Heap: 50, ColdHeap: 150, Shared: 50, Hot: 50, Warm: 50, Cold: 200}
	dir := start(t, []Workload{w})
	if err := os.WriteFile(filepath.Join(dir, "memory.swap.max"), []byte("max"), 0); err != nil {
		t.Fatal(err)
	}
	swapped := func() uint64 { return counter(filepath.Join(dir, "memory.swap.current"), "") / mib }
	g, err := cgroup.Open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := meter.Run(t.Context(), g, config(), tick, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s after %d rounds, evicted %d MiB; cache need = %d MiB, %d in swap", got.Phase, got.Rounds, got.Evicted/mib, got.Cache/mib, swapped())
	if got.Phase != meter.Settled || got.Cache < 95*mib || got.Cache > 120*mib {
		t.Error("want settled, with a cache need of 95 to 120 MiB")
	}
	if n := swapped(); n > 0 {
		t.Errorf("%d MiB went to swap", n)
	}
	// The same request without a word on swap. Getting less than that is not an error here.
	err = os.WriteFile(filepath.Join(dir, "memory.reclaim"), []byte(strconv.Itoa(200*mib)), 0)
	t.Logf("%d MiB in swap after a request that allows it (%v)", swapped(), err)
	if swapped() == 0 {
		t.Error("the kernel does not swap here, so this shows nothing")
	}
}

// slowDisk limits what the disk with the files of the test does for a cgroup, with a key and value of io.max.
func slowDisk(t *testing.T, dir, limit string) {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(t.TempDir(), &st); err != nil {
		t.Fatal(err)
	}
	disk := fmt.Sprintf("/sys/dev/block/%d:%d/", unix.Major(st.Dev), unix.Minor(st.Dev))
	if _, err := os.Stat(disk + "partition"); err == nil {
		disk += "../" // a limit is for a whole disk
	}
	number, err := os.ReadFile(disk + "dev")
	if err != nil {
		t.Skip("the files of the test are not on a disk of their own:", err)
	}
	limit = strings.TrimSpace(string(number)) + " " + limit
	if err := os.WriteFile(filepath.Join(dir, "io.max"), []byte(limit), 0); err != nil {
		t.Fatal(err)
	}
}

// refill waits until next to nothing of what the measurement evicted still comes back. On a slow disk that takes a while.
func refill(t *testing.T, g *cgroup.Group, period time.Duration) {
	t.Helper()
	for range 16 {
		before := read(t, g).Refaulted
		time.Sleep(period)
		if read(t, g).Refaulted-before < mib {
			return
		}
	}
}

// checkLimits uses the need as a limit. A little above it the workload must run undisturbed, and well below it must not:
// that is what makes the number a need. With slack the measured need may be too high, and well below the known one counts.
// Each limit is held for two windows. It returns what speaks against the need.
func checkLimits(t *testing.T, g *cgroup.Group, dir string, need, known uint64, window time.Duration) (wrong []string) {
	t.Helper()
	above, stallAbove, killed := reread(t, g, dir, need+need/10, window)
	if killed {
		return []string{fmt.Sprintf("the kernel killed the workload at 10%% above the need, %d MiB", (need+need/10)/mib)}
	}
	below, stallBelow, killed := reread(t, g, dir, known-known/5, window)
	t.Logf("re-read per second (time stalled): %.1f MiB (%.0f%%) at need + 10%%, %.1f MiB (%.0f%%) at need - 20%%, killed there: %t",
		above, 100*stallAbove, below, 100*stallBelow, killed)
	if above > 2 {
		wrong = append(wrong, fmt.Sprintf("re-reads %.1f MiB per second at 10%% above the need", above))
	}
	// On a slow disk the workload does not get to read much, but waits. One that is killed does not run either.
	if below < 10*max(above, 0.5) && stallBelow < stallAbove+0.2 && !killed {
		wrong = append(wrong, fmt.Sprintf("re-reads only %.1f MiB per second at 20%% below the need", below))
	}
	return wrong
}

// reread returns the MiB per second that the workload reads back under a limit, once it has settled under it, the
// share of time that it waits, and whether the kernel has killed it.
func reread(t *testing.T, g *cgroup.Group, dir string, limit uint64, window time.Duration) (rate, stalled float64, killed bool) {
	t.Helper()
	setLimit(t, dir, limit)
	time.Sleep(window)
	a, b := watch(t, g, window) // or a thread that waits all the time hardly shows
	events, err := os.ReadFile(filepath.Join(dir, "memory.events"))
	if err != nil {
		t.Fatal(err)
	}
	seconds := b.Time.Sub(a.Time).Seconds()
	return float64(b.Refaulted-a.Refaulted) / mib / seconds, b.Stalled(a), !strings.Contains(string(events), "oom_kill 0")
}

func setLimit(t *testing.T, dir string, bytes uint64) {
	t.Helper()
	for range 100 {
		// The os package opens it with O_NONBLOCK. Since Linux 6.16 such a limit does not take effect until the next allocation.
		fd, err := syscall.Open(filepath.Join(dir, "memory.max"), syscall.O_WRONLY|syscall.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = syscall.Write(fd, []byte(strconv.FormatUint(bytes, 10)))
		_ = syscall.Close(fd)
		if err != nil {
			t.Fatal(err)
		}
		// A signal, such as those of the Go runtime, has the same effect without an error.
		if counter(filepath.Join(dir, "memory.current"), "") <= bytes {
			return
		}
	}
	t.Fatalf("still uses more than its limit of %d MiB", bytes/mib)
}
