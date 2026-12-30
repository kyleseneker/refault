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
	"syscall"
	"time"
)

// ErrSwap means a reclaim could push heap out to swap and this kernel offers no way to forbid it.
var ErrSwap = errors.New("cgroup can swap and the kernel's memory.reclaim has no swappiness argument (needs Linux 6.11)")

// ErrPressure means that the kernel does not say how long tasks wait, so nothing would stop a measurement that hurts.
var ErrPressure = errors.New("no pressure accounting (some distributions need psi=1 on the kernel command line)")

// ErrReplaced means that the path now leads to another cgroup than the one that was opened.
var ErrReplaced = errors.New("the cgroup was removed and a new one is in its place, as after the restart of a service")

const (
	minPiece   = 256 << 10 // least to ask for at once
	mostPieces = 256       // most requests to split a reclaim into, so that a large one does not take long
)

// Sample is the state of a cgroup at one moment. Sizes are bytes. The counters and the stall times only ever grow.
type Sample struct {
	Time            time.Time
	Current         uint64
	File            uint64 // page cache, including shared memory
	Shmem           uint64
	Mapped          uint64 // file pages that some process has mapped, without shared memory
	InactiveFile    uint64
	SlabReclaimable uint64
	Evicted         uint64 // pages reclaimed from the cgroup
	Refaulted       uint64 // file pages read back after they were evicted
	MajorFaults     uint64 // times a process waited for a page that it had mapped
	MemStall        time.Duration
	IOStall         time.Duration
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
	g := &Group{dir: dir, opened: opened, fileOnly: true, canSwap: canSwap(dir, "/proc/meminfo"), blind: blind}
	if _, err := g.stall("memory.pressure"); err != nil {
		return nil, err
	}
	if _, err := g.stall("io.pressure"); err != nil {
		return nil, err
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

// Read takes a sample.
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
	s.Mapped = sub(stat["file_mapped"], s.Shmem)
	s.InactiveFile = stat["inactive_file"]
	s.SlabReclaimable = stat["slab_reclaimable"]
	s.Evicted = stat["pgsteal"] * page
	s.Refaulted = stat["workingset_refault_file"] * page
	s.MajorFaults = stat["pgmajfault"]
	if s.MemStall, err = g.stall("memory.pressure"); err != nil {
		return s, err
	}
	if s.IOStall, err = g.stall("io.pressure"); err != nil {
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

// stall returns the total time in which some task of the cgroup waited, by the pressure file of that name.
func (g *Group) stall(name string) (time.Duration, error) {
	d, err := readStall(filepath.Join(g.dir, name))
	if g.blind && errors.Is(err, ErrPressure) {
		return 0, nil
	}
	return d, err
}

// Reclaim asks the kernel to take back up to n bytes of cache, never heap. Getting less than n is not an error.
//
// It asks for a piece at a time and stops once n bytes are gone. The multi-generational LRU never ends a pass over a
// cgroup early. The passes grow, up to all of its cache, while data in use keeps the kernel from what it was asked for,
// and only a small request is met before that.
func (g *Group) Reclaim(n uint64) error {
	piece := max(n/mostPieces, minPiece)
	var before uint64
	for asked := uint64(0); asked < n; asked += piece {
		stat, err := readKeyed(filepath.Join(g.dir, "memory.stat"))
		if err != nil {
			return err
		}
		evicted := stat["pgsteal"] * uint64(os.Getpagesize())
		if asked == 0 {
			before = evicted
		}
		if evicted-before >= n {
			return nil
		}
		switch err := g.reclaim(min(piece, n-asked)); {
		case errors.Is(err, syscall.EAGAIN):
			return nil // the kernel has tried many times and there is no more to take
		case err != nil && !errors.Is(err, syscall.EINTR):
			return fmt.Errorf("memory.reclaim: %w", err)
		}
	}
	return nil
}

// reclaim makes one request, in the form that this kernel takes.
func (g *Group) reclaim(n uint64) error {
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
		return err
	}
	defer func() { _ = syscall.Close(fd) }()
	if err := g.same(); err != nil {
		return err
	}
	_, err = syscall.Write(fd, []byte(request))
	return err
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

// NodePressure returns the share of the last ten seconds in which some task on this machine waited for memory.
func NodePressure() (float64, error) { return nodePressure("/proc/pressure/memory") }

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
