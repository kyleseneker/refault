// Package knownneed runs processes whose memory need is known by construction, to check a measurement against.
package knownneed

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	mib  = 1 << 20
	page = 4096
	// slice is how often the workload wakes to use a part of what it needs. It uses all of it once a period.
	slice      = 100 * time.Millisecond
	hotPeriod  = 500 * time.Millisecond
	warmPeriod = 1250 * time.Millisecond
)

// Workload is a process with a known memory need: Heap, ColdHeap (which cannot be taken from it without swap), Hot and
// Warm. Cold is file data that it uses once, at the start. Sizes are MiB.
type Workload struct {
	Heap, ColdHeap  int
	Shared          int // shared memory that it uses like its heap
	InMemory        int // a file in memory, as on a tmpfs, that it writes once: like cold heap, it stays
	Hot, Warm, Cold int
	HotMapped       bool          // use hot and warm data through a mapping and not read()
	ColdMapped      bool          // use cold data through a mapping and not read()
	ReadTwice       bool          // use cold data twice, which the classic LRU takes for a need
	Random          int           // file data used through read() a page at a time in random order, like a database's
	RandomPeriod    time.Duration // how often it uses a page of that, on average
	Stream          int           // new file data that arrives at once every StreamPeriod and is not used again
	StreamPeriod    time.Duration // a second when zero
	ReadBack        bool          // read each piece of the stream once after all, when the next one arrives
	Waiting         float64       // least share of the time that a thread waits for the disk, reading past the page cache
	Pinned          bool          // stay on one CPU
	Dir             string        // where its files go
}

// Run loads everything, calls ready and then keeps using what it needs until ctx is done.
func (w Workload) Run(ctx context.Context, ready func()) error {
	hot, err := w.open("hot", w.Hot+w.Warm, w.HotMapped)
	if err != nil {
		return err
	}
	cold, err := w.open("cold", w.Cold, w.ColdMapped)
	if err != nil {
		return err
	}
	random, err := w.open("random", w.Random, false)
	if err != nil {
		return err
	}
	heap, shared, err := w.fixed()
	if err != nil {
		return err
	}
	cold.all()
	if w.ReadTwice {
		cold.all()
	}
	hot.all()
	random.all()
	if err := w.wait(ctx); err != nil {
		return err
	}
	ready()

	loops := []*loop{
		{data: hot, size: w.Hot * mib, period: hotPeriod},
		{data: hot, base: w.Hot * mib, size: w.Warm * mib, period: warmPeriod},
		{data: written(heap), size: len(heap), period: hotPeriod},
		{data: written(shared), size: len(shared), period: hotPeriod},
	}
	var last data
	for n := 0; ctx.Err() == nil; n++ {
		start := time.Now()
		for _, l := range loops {
			l.advance()
		}
		if w.Random > 0 {
			pages := w.Random * mib / page
			for range int(int64(pages) * int64(slice) / int64(w.RandomPeriod)) {
				random.use(mrand.IntN(pages) * page)
			}
		}
		if err := w.stream(n, &last); err != nil {
			return err
		}
		time.Sleep(slice - time.Since(start))
	}
	return nil
}

// wait starts the thread that waits for the disk.
func (w Workload) wait(ctx context.Context) error {
	if w.Waiting == 0 {
		return nil
	}
	const size = 16 // MiB
	f, err := w.create("waiting", size)
	if err != nil {
		return err
	}
	_, _ = unix.FcntlInt(f.Fd(), unix.F_SETFL, unix.O_DIRECT)
	block := make([]byte, 64<<10)[:page] // an allocation of this size starts on a page, as such reads need
	go func() {
		for ctx.Err() == nil {
			start := time.Now()
			_, _ = f.ReadAt(block, int64(mrand.IntN(size*mib/page))*page)
			// Not for long, or one read that the disk is slow with is all that the thread does for a while.
			time.Sleep(min(time.Duration(float64(time.Since(start))*(1/w.Waiting-1)), slice))
		}
	}()
	return nil
}

// stream writes the piece of new data that is due in slice n, if any. last is the piece before it.
func (w Workload) stream(n int, last *data) error {
	if w.Stream == 0 || n%max(1, int(cmp.Or(w.StreamPeriod, time.Second)/slice)) != 0 {
		return nil
	}
	f, err := w.create(fmt.Sprintf("stream%d", n), w.Stream)
	if err != nil {
		return err
	}
	if w.ReadBack {
		last.all()
	}
	*last = reads(f, w.Stream)
	return nil
}

// data is memory that is used a page at a time.
type data struct {
	size int
	use  func(off int)
}

func (d data) all() {
	for off := 0; off < d.size; off += page {
		d.use(off)
	}
}

// loop uses every page of a part of data once a period, a slice at a time.
type loop struct {
	data
	base, size int
	period     time.Duration
	at         int
}

func (l *loop) advance() {
	for range int(int64(l.size/page) * int64(slice) / int64(l.period)) {
		l.use(l.base + l.at)
		l.at = (l.at + page) % l.size
	}
}

// written is memory that is used by writing to it.
func written(b []byte) data { return data{size: len(b), use: func(off int) { b[off]++ }} }

// reads is the start of a file, used through read().
func reads(f *os.File, size int) data {
	b := make([]byte, 1)
	return data{size: size * mib, use: func(off int) { _, _ = f.ReadAt(b, int64(off)) }}
}

// fixed allocates what cannot be taken from the workload without swap, and returns the parts that it keeps using.
func (w Workload) fixed() (heap, shared []byte, err error) {
	const private = syscall.MAP_PRIVATE | syscall.MAP_ANON
	if heap, err = allocate(-1, w.Heap, private); err != nil {
		return nil, nil, err
	}
	if _, err = allocate(-1, w.ColdHeap, private); err != nil {
		return nil, nil, err
	}
	if shared, err = allocate(-1, w.Shared, syscall.MAP_SHARED|syscall.MAP_ANON); err != nil {
		return nil, nil, err
	}
	return heap, shared, inMemory(w.InMemory)
}

// allocate returns memory that is resident and not in the Go heap.
func allocate(fd, size, flags int) ([]byte, error) {
	if size == 0 {
		return nil, nil
	}
	b, err := syscall.Mmap(fd, 0, size*mib, syscall.PROT_READ|syscall.PROT_WRITE, flags)
	for off := 0; off < len(b); off += page {
		b[off] = 1
	}
	return b, err
}

// inMemory fills a file that has no disk behind it and leaves it unmapped, as a file on a tmpfs is once written.
func inMemory(size int) error {
	if size == 0 {
		return nil
	}
	// Without a file, the mapping fails. The file stays open, and so in memory, for as long as the process lives.
	fd, _ := unix.MemfdCreate("in-memory", 0)
	_ = syscall.Ftruncate(fd, int64(size)*mib)
	b, err := allocate(fd, size, syscall.MAP_SHARED)
	if err != nil {
		return err
	}
	return syscall.Munmap(b)
}

// create writes a file, leaving its pages clean and in the page cache.
func (w Workload) create(name string, size int) (*os.File, error) {
	f, err := os.Create(filepath.Join(w.Dir, name))
	if err != nil {
		return nil, err
	}
	block := make([]byte, mib)
	for range size {
		_, _ = rand.Read(block)
		if _, err := f.Write(block); err != nil {
			return nil, err
		}
	}
	return f, f.Sync()
}

// open returns file data that is on disk and not in the page cache.
func (w Workload) open(name string, size int, mapped bool) (data, error) {
	if size == 0 {
		return data{}, nil
	}
	f, err := w.create(name, size)
	if err != nil {
		return data{}, err
	}
	const dontNeed = 4 // POSIX_FADV_DONTNEED, which is advice and fails only for things that are not files
	_, _, _ = syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, 0, dontNeed, 0, 0)
	if mapped {
		m, err := syscall.Mmap(int(f.Fd()), 0, size*mib, syscall.PROT_READ, syscall.MAP_SHARED)
		var sink byte
		return data{size: size * mib, use: func(off int) { sink ^= m[off] }}, err
	}
	return reads(f, size), nil
}
