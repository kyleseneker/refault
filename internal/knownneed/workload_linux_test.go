package knownneed

import (
	"bufio"
	"cmp"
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
// Given names, it makes a cgroup of each inside the one before and runs the workloads in the last.
func start(t *testing.T, ws []Workload, inside ...string) string {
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
	last := dir
	for _, name := range inside {
		if err := os.WriteFile(filepath.Join(last, "cgroup.subtree_control"), []byte("+memory +io"), 0); err != nil {
			t.Fatal(err)
		}
		in := filepath.Join(last, name)
		if err := os.Mkdir(in, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(in) })
		last = in
	}
	for _, w := range ws {
		w.Dir = t.TempDir()
		spec, err := json.Marshal(w)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/proc/self/exe")
		cmd.Env = append(os.Environ(), workloadEnv+"="+string(spec), cgroupEnv+"="+last, "GOMAXPROCS=1")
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

// watch polls the groups for a while, each with its turn, and returns a sample of each from before and one from after.
// A group whose turn is zero is asked how long tasks wait only at the start and the end.
func watch(t *testing.T, d time.Duration, groups []*cgroup.Group, turns []time.Duration) (from, to []cgroup.Sample) {
	t.Helper()
	poll := time.NewTicker(cgroup.PollEvery)
	defer poll.Stop()
	for _, g := range groups {
		g.Poll(0)
		from = append(from, read(t, g))
	}
	for time.Since(from[0].Time) < d {
		<-poll.C
		for i, g := range groups {
			if turns[i] > 0 {
				g.Poll(turns[i])
			}
		}
	}
	for _, g := range groups {
		g.Poll(0)
		to = append(to, read(t, g))
	}
	return from, to
}

// TestPoll checks that the waits of a thread show, whichever way the kernel hides them, when polled as a measurement
// with the default horizon polls.
func TestPoll(t *testing.T) {
	kernelTest(t)
	var tick unix.Timespec // of the kernel's clock, which is as fine as its coarse clocks are
	if err := unix.ClockGetres(unix.CLOCK_MONOTONIC_COARSE, &tick); err != nil {
		t.Fatal(err)
	}
	// So little that its CPU has something to do for six tenths of a tick between two polls, if the disk is fast.
	little := 0.6 * float64(tick.Nano()) / float64(cgroup.PollEvery)
	tests := []struct {
		name   string
		w      Workload
		disk   string  // limit on what the disk reads for it in a second, as in io.max; none when empty
		lo, hi float64 // share of the time; no upper bound when hi is zero
		unread bool    // or of what shows when the kernel is not asked in between
	}{
		// It moves between CPUs, and shows as less the longer the kernel is not asked: the more CPUs, the less.
		{name: "always waits", w: Workload{Waiting: 1}, disk: "riops=120", lo: 0.7},
		// Its CPU counts by whole ticks, so it shows as less the more often the kernel is asked: the slower the clock, the
		// less. Left alone, the kernel shows all of a thread that stays on its CPU. Polled, it is two thirds of that at
		// worst, if the disk is now and then slow and only while the kernel is asked often, where the short waits do not
		// show. And it is twice that at most, if all the waits are in the turns of one kind.
		{name: "waits a little", w: Workload{Waiting: little, Pinned: true}, lo: 0.5, hi: 2.5, unread: true},
		// For comparison: both at once is more than the kernel can show.
		{name: "waits a little, on any CPU", w: Workload{Waiting: little}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// The kernel counts the waits for each of three cgroups, one inside the other, and asking it for one's does not
			// change another's. So the three ways of asking are compared by the same waits.
			const turns, always = "turns", "always"
			dir := start(t, []Workload{tt.w}, turns, always)
			if tt.disk != "" {
				slowDisk(t, dir, tt.disk)
			}
			var groups []*cgroup.Group
			for _, dir := range []string{dir, filepath.Join(dir, turns), filepath.Join(dir, turns, always)} {
				g, err := cgroup.Open(dir, false)
				if err != nil {
					t.Fatal(err)
				}
				groups = append(groups, g)
			}
			from, to := watch(t, 8*time.Second, groups, []time.Duration{0, meter.Turn(meter.DefaultConfig().Horizon), time.Hour})
			unread, got := to[0].Stalled(from[0]), to[1].Stalled(from[1])
			t.Logf("waits %.2f%% of the time; %.2f%% if the kernel is not asked in between, %.2f%% if it is at every poll",
				100*got, 100*unread, 100*to[2].Stalled(from[2]))
			of := map[bool]float64{false: 1, true: unread}[tt.unread]
			if lo, hi := tt.lo*of, cmp.Or(tt.hi*of, 1); got < lo || got > hi {
				t.Errorf("want %.2f%% to %.2f%%", 100*lo, 100*hi)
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
		// round has to do before the burst, because more of them often reach mapped files, and then none is needed. The burst
		// can miss those too. Then they are slack.
		{name: "two processes, very slow disk", alone: true, disk: "rbps=5242880", budget: meter.DefaultConfig().StallBudget, settle: 1,
			change: func(w *Workload) { *w = Workload{Heap: 25, Hot: 15, Warm: 15} },
			beside: &Workload{Heap: 25, Hot: 110, Warm: 110, HotMapped: true}, want: meter.Settled, either: true, lo: 240, hi: 260, slack: true},
		// A round leaves less than what is too small to matter, and the disk takes more than six horizons to bring the rest back.
		{name: "small, very slow disk", disk: "rbps=65536", budget: meter.DefaultConfig().StallBudget,
			change: func(w *Workload) { *w = Workload{Heap: 20, Hot: 5} }, want: meter.Settled, either: true, lo: 4, hi: 6},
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
		// then, but not too low. If it nearly always waits, nothing can be told, so nothing may be evicted. But the kernel may
		// at first show less than that, and then the first round does evict something.
		{name: "random read, a thread waits", disk: "riops=120", budget: meter.DefaultConfig().StallBudget, change: func(w *Workload) {
			*w = Workload{Heap: 150, Random: 100, RandomPeriod: 3 * config().Horizon, Cold: 60, ColdMapped: true, Waiting: 0.8, Pinned: true}
		}, want: meter.Settled, either: true, lo: 80, hi: 180},
		{name: "random read, a thread always waits", disk: "riops=120", budget: meter.DefaultConfig().StallBudget, change: func(w *Workload) {
			*w = Workload{Heap: 150, Random: 100, RandomPeriod: 3 * config().Horizon, Cold: 60, ColdMapped: true, Waiting: 1, Pinned: true}
		}, want: meter.Unsettled, lo: 150, hi: 180},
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
			cfg.Trace = func(f string, a ...any) { fmt.Printf("TRACE "+strings.ReplaceAll(tt.name, " ", "_")+" "+f+"\n", a...) }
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
				if again.Phase != meter.Settled || again.Slack.Mapped > 0 {
					wrong = append(wrong, "the burst that it suggests does not reach the mapped files")
				}
				if cache := int(again.Cache / mib); cache < tt.lo || cache > uses*13/10 {
					wrong = append(wrong, fmt.Sprintf("with the burst that it suggests: cache need = %d MiB, want %d to %d", cache, tt.lo, uses*13/10))
				}
				after = read(t, g)
				need = again.Need(after) // the better figure, so that is the one to use as a limit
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
	// Polled as in a measurement, or a thread that waits all the time hardly shows.
	from, to := watch(t, window, []*cgroup.Group{g}, []time.Duration{meter.Turn(config().Horizon)})
	a, b := from[0], to[0]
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
