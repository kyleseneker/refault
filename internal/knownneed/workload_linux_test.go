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
		if err == nil {
			err = w.Run(context.Background(), func() { fmt.Println("ready") })
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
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

// start runs w in a cgroup of its own and returns once it has loaded its data.
func start(t *testing.T, w Workload) string {
	t.Helper()
	dir := filepath.Join(root, strings.NewReplacer("/", "_", " ", "_", ",", "").Replace(t.Name()))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The known needs are those without swap. A kernel that has none has no such file.
	if err := os.WriteFile(filepath.Join(dir, "memory.swap.max"), []byte("0"), 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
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
		_ = os.Remove(dir)
	})
	if line, err := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
		t.Fatalf("workload did not start: %q %v", line, err)
	}
	return dir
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
		{name: "random", w: Workload{Random: 1, RandomPeriod: slice}, files: []string{"random"}},
		{name: "nowhere for hot data", w: Workload{Hot: 1}, noDir: true, err: true},
		{name: "no space", w: Workload{Hot: 1}, full: true, files: []string{"hot"}, err: true},
		{name: "nowhere for cold data", w: Workload{Cold: 1}, noDir: true, err: true},
		{name: "nowhere for random data", w: Workload{Random: 1}, noDir: true, err: true},
		{name: "nowhere to stream to", w: Workload{Stream: 1}, noDir: true, err: true},
		{name: "too much heap", w: Workload{Heap: tooMuch}, err: true},
		{name: "too much cold heap", w: Workload{ColdHeap: tooMuch}, err: true},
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

func TestMeasuredNeed(t *testing.T) {
	kernelTest(t)
	base := Workload{Heap: 50, Hot: 50, Warm: 50, Cold: 200}
	tests := []struct {
		name   string
		change func(*Workload)
		burst  uint64 // MiB; the default when zero
		limit  int    // MiB; none when zero
		want   meter.Phase
		lo, hi int  // MiB of cache
		slack  bool // part of the result may be untested
	}{
		{name: "read", want: meter.Settled, lo: 95, hi: 120},
		{name: "read twice", change: func(w *Workload) { w.ReadTwice = true }, want: meter.Settled, lo: 95, hi: 120},
		{name: "mmap", change: func(w *Workload) { w.HotMapped, w.ColdMapped = true, true }, want: meter.Settled, lo: 95, hi: 120},
		{name: "hot read, cold mmap", change: func(w *Workload) { w.ColdMapped = true }, want: meter.Settled, lo: 95, hi: 120},
		{name: "hot read, cold mmap, no burst", change: func(w *Workload) { w.ColdMapped = true }, burst: 1, want: meter.Settled, lo: 95, hi: 305, slack: true},
		{name: "random read, cold mmap", change: func(w *Workload) {
			*w = Workload{Heap: 150, Random: 100, RandomPeriod: 3 * config().Horizon, Cold: 60, ColdMapped: true}
		}, want: meter.Settled, lo: 80, hi: 120},
		{name: "hot mmap, cold read", change: func(w *Workload) { w.HotMapped = true }, want: meter.Settled, lo: 95, hi: 120},
		{name: "cold heap", change: func(w *Workload) { w.ColdHeap = 150 }, want: meter.Settled, lo: 95, hi: 120},
		{name: "streaming", change: func(w *Workload) { w.Stream = 4 }, want: meter.Settled, lo: 95, hi: 140, slack: true},
		{name: "log", change: func(w *Workload) { w.Cold, w.Stream = 0, 4 }, want: meter.Settled, lo: 95, hi: 140, slack: true},
		{name: "constrained", change: func(w *Workload) { w.Cold = 0 }, limit: 110, want: meter.Constrained},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w, cfg := base, config()
			if tt.change != nil {
				tt.change(&w)
			}
			if tt.burst > 0 {
				cfg.Burst = tt.burst * mib
			}
			dir := start(t, w)
			if tt.limit > 0 {
				setLimit(t, dir, uint64(tt.limit)*mib)
			}
			g, err := cgroup.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			before, began := read(t, g), time.Now()
			got, err := meter.Run(t.Context(), g, cfg, tick, nil)
			if err != nil {
				t.Fatal(err)
			}
			after := read(t, g)
			need := got.Need(after)
			t.Logf("in use %d, working set %d -> need %d, slack %d MiB (cache %d, known %d); %s, %d rounds, %s; evicted %d, returned %d",
				before.Current/mib, before.WorkingSet()/mib, need/mib, got.Slack/mib, got.Cache/mib, w.Hot+w.Warm+w.Random,
				got.Phase, got.Rounds, time.Since(began).Round(time.Second), got.Evicted/mib, got.Returned/mib)
			if got.Phase != tt.want {
				t.Fatalf("phase = %s, want %s", got.Phase, tt.want)
			}
			if tt.want == meter.Constrained {
				if got.Evicted != 0 {
					t.Errorf("evicted %d MiB from a cgroup that is short of memory", got.Evicted/mib)
				}
				return
			}
			if cache := int(got.Cache / mib); cache < tt.lo || cache > tt.hi {
				t.Errorf("cache need = %d MiB, want %d to %d", cache, tt.lo, tt.hi)
			}
			if fixed := int(after.Fixed() / mib); fixed < w.Heap+w.ColdHeap {
				t.Errorf("fixed = %d MiB, less than the heap of %d", fixed, w.Heap+w.ColdHeap)
			}
			if got.Slack > 0 && !tt.slack {
				t.Errorf("slack = %d MiB, want none", got.Slack/mib)
			}
			if least := int((got.Cache - got.Slack) / mib); least > 130 {
				t.Errorf("cache need without slack = %d MiB, want at most 130", least)
			}
			if tt.burst > 0 {
				return
			}
			time.Sleep(3 * w.RandomPeriod) // for what the measurement evicted to come back
			known := need
			if tt.slack {
				known = after.Fixed() + uint64(w.Hot+w.Warm)*mib
			}
			checkLimits(t, g, dir, need, known)
		})
	}
}

// checkLimits uses the need as a limit. A little above it the workload must run undisturbed, and well below it must not:
// that is what makes the number a need. With slack the measured need may be too high, and well below the known one counts.
func checkLimits(t *testing.T, g *cgroup.Group, dir string, need, known uint64) {
	t.Helper()
	above, stallAbove := reread(t, g, dir, need+need/10)
	below, stallBelow := reread(t, g, dir, known-known/5)
	t.Logf("re-read per second (time stalled): %.1f MiB (%.0f%%) at need + 10%%, %.1f MiB (%.0f%%) at need - 20%%",
		above, 100*stallAbove, below, 100*stallBelow)
	if above > 2 {
		t.Errorf("re-reads %.1f MiB per second at 10%% above the need", above)
	}
	// On a slow disk the workload does not get to read much, but waits.
	if below < 10*max(above, 0.5) && stallBelow < stallAbove+0.2 {
		t.Errorf("re-reads only %.1f MiB per second at 20%% below the need", below)
	}
}

// reread returns the MiB per second that the workload reads back under a limit, once it has settled under it, and the
// share of time that it waits.
func reread(t *testing.T, g *cgroup.Group, dir string, limit uint64) (rate, stalled float64) {
	t.Helper()
	setLimit(t, dir, limit)
	time.Sleep(config().Horizon)
	a := read(t, g)
	time.Sleep(config().Horizon)
	b := read(t, g)
	events, err := os.ReadFile(filepath.Join(dir, "memory.events"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(events), "oom_kill 0") {
		t.Errorf("the kernel killed the workload at a limit of %d MiB", limit/mib)
	}
	seconds := b.Time.Sub(a.Time).Seconds()
	return float64(b.Refaulted-a.Refaulted) / mib / seconds, max(b.MemStall-a.MemStall, b.IOStall-a.IOStall).Seconds() / seconds
}

func setLimit(t *testing.T, dir string, bytes uint64) {
	t.Helper()
	// The os package opens it with O_NONBLOCK. Since Linux 6.16 such a limit does not take effect until the next allocation.
	fd, err := syscall.Open(filepath.Join(dir, "memory.max"), syscall.O_WRONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if _, err := syscall.Write(fd, []byte(strconv.FormatUint(bytes, 10))); err != nil {
		t.Fatal(err)
	}
}
