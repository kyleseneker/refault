package cgroup

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const noPressure = "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"

// fake returns a directory with the files of a cgroup, changed as asked. An empty name in dirs makes a file a
// directory, which can be found but neither read nor written.
func fake(t *testing.T, changed map[string]string, missing []string, dirs ...string) string {
	t.Helper()
	files := map[string]string{
		"memory.current":  "1000000\n",
		"memory.reclaim":  "",
		"memory.swap.max": "0\n",
		"memory.stat": "anon 300000\nfile 600000\nfile_mapped 150000\nshmem 50000\ninactive_file 400000\n" +
			"slab_reclaimable 20000\npgsteal 10\nworkingset_refault_file 3\npgmajfault 7\nodd\nodder x\n",
		"memory.pressure": "some avg10=0.00 avg60=0.00 avg300=0.00 total=1500\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=9\n",
		"io.pressure":     "some avg10=0.00 avg60=0.00 avg300=0.00 total=2500\n",
	}
	maps.Copy(files, changed)
	for _, name := range missing {
		delete(files, name)
	}
	dir := t.TempDir()
	for _, name := range dirs {
		delete(files, name)
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// identity returns what tells dir from another directory.
func identity(t *testing.T, dir string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestSample(t *testing.T) {
	tests := []struct {
		name                     string
		s                        Sample
		cache, fixed, workingSet uint64
	}{
		{name: "all kinds", s: Sample{Current: 1000, File: 600, Shmem: 50, InactiveFile: 400, SlabReclaimable: 20},
			cache: 570, fixed: 430, workingSet: 600},
		{name: "counters ahead of the total", s: Sample{Current: 100, File: 150, InactiveFile: 120}, cache: 100},
		{name: "more shared memory than file", s: Sample{Current: 100, File: 10, Shmem: 20}, fixed: 100, workingSet: 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.s.Cache(); got != tt.cache {
				t.Errorf("cache = %d, want %d", got, tt.cache)
			}
			if got := tt.s.Fixed(); got != tt.fixed {
				t.Errorf("fixed = %d, want %d", got, tt.fixed)
			}
			if got := tt.s.WorkingSet(); got != tt.workingSet {
				t.Errorf("working set = %d, want %d", got, tt.workingSet)
			}
		})
	}
}

func TestOpen(t *testing.T) {
	tests := []struct {
		name    string
		missing []string
		blind   bool
		err     string
	}{
		{name: "cgroup"},
		{name: "no memory pressure", missing: []string{"memory.pressure"}, err: "memory.pressure: no pressure accounting"},
		{name: "no io pressure", missing: []string{"io.pressure"}, err: "io.pressure: no pressure accounting"},
		{name: "no pressure, as agreed", missing: []string{"memory.pressure", "io.pressure"}, blind: true},
		{name: "another directory", missing: []string{"memory.current"}, err: "not a cgroup v2 directory"},
		{name: "old kernel", missing: []string{"memory.reclaim"}, err: "needs Linux 5.19"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkErr(t, func() error { _, err := Open(fake(t, nil, tt.missing), tt.blind); return err }(), tt.err)
		})
	}
	if _, err := Open(filepath.Join(t.TempDir(), "gone"), false); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no directory: error = %v", err)
	}
}

func checkErr(t *testing.T, err error, want string) {
	t.Helper()
	if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want %q", err, want)
	}
}

func TestCanSwap(t *testing.T) {
	tests := []struct {
		name    string
		limit   string // none when empty
		meminfo string // none when empty
		want    bool
	}{
		{name: "swap is off for the cgroup", limit: "0\n", meminfo: "SwapTotal: 1024 kB\n"},
		{name: "machine without swap", limit: "max\n", meminfo: "MemTotal: 1024 kB\nSwapTotal: 0 kB\n"},
		{name: "machine with swap", limit: "max\n", meminfo: "SwapTotal: 1024 kB\n", want: true},
		{name: "kernel without swap accounting", meminfo: "SwapTotal: 1024 kB\n", want: true},
		{name: "unknown", meminfo: "MemTotal: 1024 kB\n", want: true},
		{name: "unreadable", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range map[string]string{"memory.swap.max": tt.limit, "meminfo": tt.meminfo} {
				if content != "" {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got := canSwap(dir, filepath.Join(dir, "meminfo")); got != tt.want {
				t.Errorf("canSwap = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestRead(t *testing.T) {
	page := uint64(os.Getpagesize())
	full := Sample{
		Current: 1000000, File: 600000, Shmem: 50000, Mapped: 100000, InactiveFile: 400000, SlabReclaimable: 20000,
		Evicted: 10 * page, Refaulted: 3 * page, MajorFaults: 7,
		MemStall: 1500 * time.Microsecond, IOStall: 2500 * time.Microsecond,
	}
	noStall := full
	noStall.MemStall, noStall.IOStall = 0, 0
	tests := []struct {
		name    string
		changed map[string]string
		missing []string
		dirs    []string
		blind   bool
		want    Sample
		err     string
	}{
		{name: "all files", want: full},
		{name: "all files, though blind", blind: true, want: full},
		{name: "no pressure accounting", missing: []string{"memory.pressure", "io.pressure"}, blind: true, want: noStall},
		{name: "empty pressure files", changed: map[string]string{"memory.pressure": "", "io.pressure": ""}, blind: true, want: noStall},
		{name: "memory pressure goes away", missing: []string{"memory.pressure"}, err: "memory.pressure: no pressure accounting"},
		{name: "io pressure goes away", missing: []string{"io.pressure"}, err: "io.pressure: no pressure accounting"},
		{name: "current is gone", dirs: []string{"memory.current"}, err: "memory.current"},
		{name: "current is not a number", changed: map[string]string{"memory.current": "max\n"}, err: "memory.current"},
		{name: "stat is gone", missing: []string{"memory.stat"}, err: "memory.stat"},
		{name: "memory pressure is unreadable", dirs: []string{"memory.pressure"}, err: "memory.pressure"},
		{name: "io pressure is not a number", changed: map[string]string{"io.pressure": "some total=x\n"}, err: "io.pressure"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := fake(t, tt.changed, tt.missing, tt.dirs...)
			g := &Group{dir: dir, opened: identity(t, dir), blind: tt.blind}
			got, err := g.Read()
			checkErr(t, err, tt.err)
			if got.Time = (time.Time{}); err == nil && got != tt.want {
				t.Errorf("sample = %+v\nwant     %+v", got, tt.want)
			}
		})
	}
}

func TestReclaim(t *testing.T) {
	refused := errors.New("refused")
	const mib = 1 << 20
	tests := []struct {
		name    string
		bytes   []uint64 // of each call
		canSwap bool
		missing []string
		replies []error  // to the requests in order; none after the last
		evicts  uint64   // by each request that has no error for a reply
		want    []string // requests in order
		err     error    // of the last call
	}{
		{name: "nothing", bytes: []uint64{0}},
		{name: "kernel that spares the heap", bytes: []uint64{4096, 8192}, canSwap: true,
			want: []string{"4096 swappiness=0", "8192 swappiness=0"}},
		{name: "older kernel without swap", bytes: []uint64{4096, 8192}, replies: []error{syscall.EINVAL},
			want: []string{"4096 swappiness=0", "4096", "8192"}},
		{name: "older kernel with swap", bytes: []uint64{4096}, canSwap: true, replies: []error{syscall.EINVAL},
			want: []string{"4096 swappiness=0"}, err: ErrSwap},
		{name: "refused", bytes: []uint64{mib}, replies: []error{refused}, want: []string{"262144 swappiness=0"}, err: refused},
		{name: "in pieces", bytes: []uint64{mib/2 + 4096}, evicts: mib / 4,
			want: []string{"262144 swappiness=0", "262144 swappiness=0", "4096 swappiness=0"}},
		{name: "in larger pieces", bytes: []uint64{512 * mib}, evicts: 256 * mib,
			want: []string{"2097152 swappiness=0", "2097152 swappiness=0"}},
		{name: "more evicted than asked for", bytes: []uint64{8 * mib}, evicts: 5 * mib,
			want: []string{"262144 swappiness=0", "262144 swappiness=0"}},
		{name: "no more to take", bytes: []uint64{8 * mib}, evicts: mib, replies: []error{nil, syscall.EAGAIN},
			want: []string{"262144 swappiness=0", "262144 swappiness=0"}},
		{name: "interrupted", bytes: []uint64{mib / 2}, evicts: mib / 4, replies: []error{syscall.EINTR},
			want: []string{"262144 swappiness=0", "262144 swappiness=0"}},
		{name: "no counters", bytes: []uint64{4096}, missing: []string{"memory.stat"}, err: os.ErrNotExist},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			var pages uint64
			dir := fake(t, nil, tt.missing)
			g := &Group{dir: dir, fileOnly: true, canSwap: tt.canSwap, request: func(r string) error {
				got = append(got, r)
				if len(got) <= len(tt.replies) && tt.replies[len(got)-1] != nil {
					return tt.replies[len(got)-1]
				}
				pages += tt.evicts / uint64(os.Getpagesize())
				return os.WriteFile(filepath.Join(dir, "memory.stat"), fmt.Appendf(nil, "pgsteal %d\n", 10+pages), 0o600)
			}}
			var err error
			for _, n := range tt.bytes {
				err = g.Reclaim(n)
			}
			if !errors.Is(err, tt.err) {
				t.Errorf("error = %v, want %v", err, tt.err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("requests = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWrite(t *testing.T) {
	tests := []struct {
		name string
		dirs []string
		want string
		err  string
	}{
		{name: "request", want: "4096"},
		{name: "not writable", dirs: []string{"memory.reclaim"}, err: "is a directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := fake(t, nil, nil, tt.dirs...)
			checkErr(t, (&Group{dir: dir, opened: identity(t, dir)}).write("4096"), tt.err)
			if b, _ := os.ReadFile(filepath.Join(dir, "memory.reclaim")); string(b) != tt.want {
				t.Errorf("wrote %q, want %q", b, tt.want)
			}
		})
	}
}

func TestReplaced(t *testing.T) {
	tests := []struct {
		name     string
		replace  bool
		during   bool // once the first file of a sample is open, and not before the sample
		err      error
		received string // by the cgroup that is at the path in the end
	}{
		{name: "same cgroup", received: "4096 swappiness=0"},
		{name: "replaced before a sample", replace: true, err: ErrReplaced},
		{name: "replaced during a sample", replace: true, during: true, err: ErrReplaced},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, next := fake(t, nil, nil), fake(t, nil, nil)
			g, err := Open(dir, false)
			if err != nil {
				t.Fatal(err)
			}
			replace := func() {
				if err := errors.Join(os.RemoveAll(dir), os.Rename(next, dir)); err != nil {
					t.Error(err)
				}
			}
			switch {
			case tt.during:
				first := filepath.Join(dir, "memory.current")
				if err := errors.Join(os.Remove(first), syscall.Mkfifo(first, 0o600)); err != nil {
					t.Fatal(err)
				}
				go func() {
					w, err := os.OpenFile(first, os.O_WRONLY, 0) // returns once the sample has opened it too
					replace()
					_, writeErr := w.WriteString("1000000\n")
					if err := errors.Join(err, writeErr, w.Close()); err != nil {
						t.Error(err)
					}
				}()
			case tt.replace:
				replace()
			}
			if _, err := g.Read(); !errors.Is(err, tt.err) {
				t.Errorf("read: error = %v, want %v", err, tt.err)
			}
			if err := g.Reclaim(4096); !errors.Is(err, tt.err) {
				t.Errorf("reclaim: error = %v, want %v", err, tt.err)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, "memory.reclaim")); string(b) != tt.received {
				t.Errorf("reclaimed %q, want %q", b, tt.received)
			}
		})
	}
}

func TestNodePressure(t *testing.T) {
	tests := []struct {
		name    string
		content string // no file when empty
		want    float64
		err     string
	}{
		{name: "calm", content: noPressure},
		{name: "short of memory", content: "some avg10=12.50 avg60=0.00 avg300=0.00 total=0\n", want: 0.125},
		{name: "no pressure accounting", err: "no pressure accounting"},
		{name: "unknown format", content: "none\n", err: "no pressure accounting"},
		{name: "not a number", content: "some avg10=x\n", err: "invalid syntax"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "memory")
			if tt.content != "" {
				if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := nodePressure(path)
			checkErr(t, err, tt.err)
			if math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("pressure = %v, want %v", got, tt.want)
			}
		})
	}
	if got, err := NodePressure(); got < 0 || got > 1 || err != nil && !errors.Is(err, ErrPressure) {
		t.Errorf("pressure of this machine = %v, %v", got, err)
	}
}
