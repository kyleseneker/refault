// Package cgroup reads the memory accounting of one cgroup v2 directory and asks the kernel to reclaim from it.
package cgroup

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ErrSwap means a reclaim could push heap out to swap and this kernel offers no way to forbid it.
var ErrSwap = errors.New("cgroup can swap and the kernel's memory.reclaim has no swappiness argument (needs Linux 6.11)")

// ErrPressure means that the kernel does not say how long tasks wait, so nothing would stop a measurement that hurts.
var ErrPressure = errors.New("no pressure accounting (some distributions need psi=1 on the kernel command line)")

// ErrReplaced means that the path now leads to another cgroup than the one that was opened.
var ErrReplaced = errors.New("the cgroup was removed and a new one is in its place, as after the restart of a service")

// Sample is the state of a cgroup at one moment. Sizes are bytes. The counters and the stall times only ever grow.
type Sample struct {
	Time            time.Time
	Current         uint64
	File            uint64 // page cache, including shared memory
	Shmem           uint64
	Mapped          uint64 // file pages that some process has mapped, without shared memory; Survey makes it exact
	InactiveFile    uint64
	SlabReclaimable uint64
	Evicted         uint64 // pages reclaimed from the cgroup
	Refaulted       uint64 // file pages read back after they were evicted
	MajorFaults     uint64 // times a process waited for a page that it had mapped
	Often, Seldom   Stall  // what tasks waited while Poll read often, and while it did not
}

// Stall is how long tasks waited, by what Poll has counted.
type Stall struct {
	Mem, IO time.Duration // the time in which some task waited for memory, and for IO
	Over    time.Duration // the time that those are the totals of
}

// share is the share of the time since an earlier count in which tasks waited for memory or for IO, whichever was more.
// The time counts as no shorter than least.
func (s Stall) share(since Stall, least time.Duration) float64 {
	over := max(s.Over-since.Over, least)
	if over <= 0 {
		return 0
	}
	return min(1, float64(max(s.Mem-since.Mem, s.IO-since.IO))/float64(over))
}

// Stalled is the share of the time since an earlier sample in which tasks waited for memory or for IO, whichever was
// more. Some waits show only while Poll reads often and others only while it does not, so each way stands for all of
// the time, and the one that shows more counts. Each has about half of the time. One that had less than a third, as
// after a single read, counts as if it had seen nothing else in a third: what one read finds says little about the rest.
func (s Sample) Stalled(since Sample) float64 {
	least := (s.Often.Over - since.Often.Over + s.Seldom.Over - since.Seldom.Over) / 3
	return max(s.Often.share(since.Often, least), s.Seldom.share(since.Seldom, least))
}

// Cache is the memory that reclaim can take back without swap: file pages and reclaimable kernel caches.
func (s Sample) Cache() uint64 { return min(sub(s.File, s.Shmem)+s.SlabReclaimable, s.Current) }

// Fixed is the memory that reclaim cannot take back without swap: heap, shared memory and the rest of the kernel's.
func (s Sample) Fixed() uint64 { return s.Current - s.Cache() }

// WorkingSet is the figure the kubelet evicts by and the Vertical Pod Autoscaler sizes by.
func (s Sample) WorkingSet() uint64 { return sub(s.Current, s.InactiveFile) }

func sub(a, b uint64) uint64 { return a - min(a, b) }

// Group is a cgroup v2 directory.
type Group struct {
	dir      string
	opened   os.FileInfo // what dir was when it was opened
	fileOnly bool        // the kernel takes swappiness=0
	blind    bool        // go on without pressure accounting
	canSwap  bool
	request  func(string) error // writes to memory.reclaim
	proc     string             // where procfs is mounted
	unmapped atomic.Uint64      // bytes of shared memory that no process had mapped at the last survey

	mu            sync.Mutex
	began         time.Time     // when Poll first took turns
	polled        time.Time     // when it last read how long tasks have waited
	cycle         int           // which two turns that was in, counted from the first; -1 if it had no turn
	mem, io       time.Duration // what it read
	often, seldom Stall
	failed        error // why it could not, the last time
}

// Open checks that dir is a cgroup whose memory can be read and reclaimed. It also has to have pressure accounting, unless
// blind is set. Stall times then read as zero where there is none.
func Open(dir string, blind bool) (*Group, error) {
	opened, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(dir, "memory.current")); err != nil {
		return nil, fmt.Errorf("not a cgroup v2 directory with the memory controller: %w", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "memory.reclaim")); err != nil {
		return nil, fmt.Errorf("no memory.reclaim (needs Linux 5.19): %w", err)
	}
	g := &Group{
		dir: dir, opened: opened, fileOnly: true, canSwap: canSwap(dir, "/proc/meminfo"), blind: blind, proc: "/proc",
	}
	if g.Poll(0); g.failed != nil {
		return nil, g.failed
	}
	g.request = g.write
	return g, nil
}

// canSwap errs towards true: only a proven absence of swap makes a plain reclaim safe for the heap.
func canSwap(dir, meminfo string) bool {
	if b, err := os.ReadFile(filepath.Join(dir, "memory.swap.max")); err == nil && strings.TrimSpace(string(b)) == "0" {
		return false
	}
	info, err := readKeyed(meminfo)
	total, ok := info["SwapTotal:"]
	return err != nil || !ok || total > 0
}

// Read takes a sample. Its stall times are those of the last Poll, and so is its error if that failed.
func (g *Group) Read() (Sample, error) {
	s := Sample{Time: time.Now()}
	b, err := os.ReadFile(filepath.Join(g.dir, "memory.current"))
	if err != nil {
		return s, err
	}
	if s.Current, err = strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64); err != nil {
		return s, fmt.Errorf("memory.current: %w", err)
	}
	stat, err := readKeyed(filepath.Join(g.dir, "memory.stat"))
	if err != nil {
		return s, err
	}
	page := uint64(os.Getpagesize())
	s.File = stat["file"]
	s.Shmem = stat["shmem"]
	s.Mapped = sub(stat["file_mapped"], sub(s.Shmem, g.unmapped.Load()))
	s.InactiveFile = stat["inactive_file"]
	s.SlabReclaimable = stat["slab_reclaimable"]
	s.Evicted = stat["pgsteal"] * page
	s.Refaulted = stat["workingset_refault_file"] * page
	s.MajorFaults = stat["pgmajfault"]
	g.mu.Lock()
	s.Often, s.Seldom, err = g.often, g.seldom, g.failed
	g.mu.Unlock()
	if err != nil {
		return s, err
	}
	return s, g.same()
}

// same returns ErrReplaced if another cgroup has taken the place of the one that was opened. The kernel uses no inode
// number of a cgroup twice, so a cgroup that is there now has not been away. That vouches for the files opened before
// this call, but not for those opened after it.
func (g *Group) same() error {
	now, err := os.Stat(g.dir)
	if err == nil && !os.SameFile(g.opened, now) {
		return ErrReplaced
	}
	return err
}

// minShmem is how much shared memory, mapped or not, makes no difference.
const minShmem = 4 << 20

// Survey finds out how much of the shared memory is mapped, for the samples from now on. It reads about every page of the
// machine, so it is slow, and does so only for a cgroup with shared memory and mapped files. Before the first survey, and
// where the kernel does not let it look, all shared memory counts as mapped. Mapped files may then seem to be fewer. That
// another cgroup was there instead shows in the next Read.
func (g *Group) Survey() {
	unmapped := uint64(0)
	if stat, err := readKeyed(filepath.Join(g.dir, "memory.stat")); err == nil && min(stat["shmem"], stat["file_mapped"]) >= minShmem {
		unmapped, _ = unmappedShmem(g.dir, g.proc)
	}
	g.unmapped.Store(unmapped)
}

// stall returns the total time in which some task of the cgroup waited, by the pressure file of that name.
func (g *Group) stall(name string) (time.Duration, error) {
	d, err := readStall(filepath.Join(g.dir, name))
	if g.blind && errors.Is(err, ErrPressure) {
		return 0, nil
	}
	return d, err
}

// PollEvery is how often to call Poll for as long as the waits of tasks matter.
const PollEvery = 20 * time.Millisecond

// Poll adds what tasks have waited to the stall times of later samples. The kernel works that out when a pressure file
// is read, from what each CPU saw since the last time, and how long ago that was decides what shows:
//
//   - It takes the average over the CPUs on which tasks ran or waited. A task that always waits but moves between CPUs
//     shows as less, down to one part in as many as it was on. The shorter the time, the fewer those are.
//   - It weighs each CPU by the time that it had a task of the cgroup, in whole ticks of 1 to 10 ms. Of a CPU that had
//     one for less than a tick, nothing counts, then or later. The longer the time, the fewer those are.
//
// No one time is right for both, and a cgroup has only one. So Poll reads at every call for one turn, and then not at
// all for as long, and keeps apart what the two show, as Often and Seldom. With no turn it reads now, whichever it is.
func (g *Group) Poll(turn time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now, cycle := time.Now(), -1
	if turn > 0 {
		if g.began.IsZero() {
			g.began = now
		}
		since := now.Sub(g.began) + PollEvery/2 // so that no call is due just when a turn ends
		if since%(2*turn) >= turn+PollEvery {   // the one read more ends the turn
			return
		}
		cycle = int(since / (2 * turn))
	}
	mem, err := g.stall("memory.pressure") // which makes the kernel work out both
	io := time.Duration(0)
	if err == nil {
		io, err = g.stall("io.pressure")
	}
	if g.failed = err; err != nil {
		return
	}
	if !g.polled.IsZero() {
		to := &g.seldom
		if cycle >= 0 && cycle == g.cycle {
			to = &g.often
		}
		to.Mem, to.IO, to.Over = to.Mem+max(0, mem-g.mem), to.IO+max(0, io-g.io), to.Over+now.Sub(g.polled)
	}
	g.polled, g.cycle, g.mem, g.io = now, cycle, mem, io
}

// Reclaim asks the kernel to take back up to n bytes of cache, never heap. Getting less than n is not an error.
func (g *Group) Reclaim(n uint64) error {
	if g.fileOnly {
		err := g.request(fmt.Sprintf("%d swappiness=0", n))
		if !errors.Is(err, syscall.EINVAL) {
			return err
		}
		g.fileOnly = false
	}
	if g.canSwap {
		return ErrSwap
	}
	return g.request(strconv.FormatUint(n, 10))
}

// write goes around os.File, which repeats a write that a signal interrupts and would so reclaim n bytes again.
func (g *Group) write(request string) error {
	fd, err := syscall.Open(filepath.Join(g.dir, "memory.reclaim"), syscall.O_WRONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open memory.reclaim: %w", err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if err := g.same(); err != nil {
		return err
	}
	_, err = syscall.Write(fd, []byte(request))
	return ignorePartial(err)
}

// ignorePartial drops the errors that mean the kernel reclaimed less than it was asked to.
func ignorePartial(err error) error {
	if err == nil || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) {
		return nil
	}
	return fmt.Errorf("write memory.reclaim: %w", err)
}

// readKeyed parses lines of a name and a number, as in memory.stat and /proc/meminfo.
func readKeyed(path string) (map[string]uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	m := make(map[string]uint64, 64)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if fields := strings.Fields(sc.Text()); len(fields) >= 2 {
			if v, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				m[fields[0]] = v
			}
		}
	}
	return m, sc.Err()
}

// readPressure returns what a pressure file says about the time in which some task waited.
func readPressure(path string) (string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EOPNOTSUPP) {
		return "", fmt.Errorf("%s: %w", path, ErrPressure)
	}
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(b)) {
		if some, ok := strings.CutPrefix(line, "some "); ok {
			return some, nil
		}
	}
	return "", fmt.Errorf("%s: %w", path, ErrPressure)
}

// readStall returns the total time in which some task waited.
func readStall(path string) (time.Duration, error) {
	some, err := readPressure(path)
	if err != nil {
		return 0, err
	}
	_, total, _ := strings.Cut(some, "total=")
	us, err := strconv.ParseInt(strings.TrimSpace(total), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	return time.Duration(us) * time.Microsecond, nil
}

// Node watches the memory of the machine as a whole.
type Node struct {
	proc string // where procfs is mounted

	mu        sync.Mutex
	reclaimed uint64    // pages that the machine had reclaimed at the last look
	at        time.Time // of the first look that found so many
}

// NewNode returns the machine that this runs on.
func NewNode() *Node { return &Node{proc: "/proc"} }

// pressureWindow is the time that the pressure is an average of.
const pressureWindow = 10 * time.Second

// Pressure returns the share of the last ten seconds in which some task waited because the machine is short of memory.
//
// The kernel's figure also counts tasks that wait because their own cgroup is at its limit, on a machine with memory to
// spare. It counts what it reclaims for such a limit apart from what it reclaims for the machine. If that is nothing in
// those ten seconds, as far as calls of Pressure can tell, the machine is not short.
func (n *Node) Pressure() (float64, error) {
	p, err := nodePressure(filepath.Join(n.proc, "pressure", "memory"))
	if err != nil {
		return 0, err
	}
	stat, _ := readKeyed(filepath.Join(n.proc, "vmstat"))
	background, known := stat["pgsteal_kswapd"]
	if !known {
		return p, nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if reclaimed := background + stat["pgsteal_direct"]; n.at.IsZero() || reclaimed != n.reclaimed {
		n.reclaimed, n.at = reclaimed, time.Now()
	}
	if time.Since(n.at) > pressureWindow {
		return 0, nil
	}
	return p, nil
}

func nodePressure(path string) (float64, error) {
	some, err := readPressure(path)
	if err != nil {
		return 0, err
	}
	var avg10 float64
	if _, err := fmt.Sscanf(some, "avg10=%f", &avg10); err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	return avg10 / 100, nil
}
