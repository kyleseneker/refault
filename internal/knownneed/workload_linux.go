// Package knownneed runs processes whose memory need is known by construction, to check a measurement against.
package knownneed

import (
	"context"
	"crypto/rand"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"syscall"
	"time"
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
	Hot, Warm, Cold int
	HotMapped       bool          // use hot and warm data through a mapping and not read()
	ColdMapped      bool          // use cold data through a mapping and not read()
	ReadTwice       bool          // use cold data twice, which the classic LRU takes for a need
	Random          int           // file data used through read() a page at a time in random order, like a database's
	RandomPeriod    time.Duration // how often it uses a page of that, on average
	Stream          int           // MiB per second of new file data that is never used again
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
	heap, err := allocate(w.Heap)
	if err != nil {
		return err
	}
	if _, err := allocate(w.ColdHeap); err != nil {
		return err
	}
	cold.all()
	if w.ReadTwice {
		cold.all()
	}
	hot.all()
	random.all()
	ready()

	loops := []*loop{
		{data: hot, size: w.Hot * mib, period: hotPeriod},
		{data: hot, base: w.Hot * mib, size: w.Warm * mib, period: warmPeriod},
		{data: data{size: len(heap), use: func(off int) { heap[off]++ }}, size: len(heap), period: hotPeriod},
	}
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
		if w.Stream > 0 && n%int(time.Second/slice) == 0 {
			if _, err := w.create(fmt.Sprintf("stream%d", n), w.Stream); err != nil {
				return err
			}
		}
		time.Sleep(slice - time.Since(start))
	}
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

// allocate returns heap that is in memory and not in the Go heap.
func allocate(size int) ([]byte, error) {
	if size == 0 {
		return nil, nil
	}
	b, err := syscall.Mmap(-1, 0, size*mib, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	for off := 0; off < len(b); off += page {
		b[off] = 1
	}
	return b, err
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
	b := make([]byte, 1)
	return data{size: size * mib, use: func(off int) { _, _ = f.ReadAt(b, int64(off)) }}, nil
}
