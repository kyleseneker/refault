package cgroup

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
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

func TestPoll(t *testing.T) {
	tests := []struct {
		name string
		gone bool // the file
	}{
		{name: "read"},
		{name: "no pressure accounting", gone: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := fake(t, nil, []string{"io.pressure"})
			opened := make(chan error, 1)
			if tt.gone {
				close(opened)
			} else {
				pressure := filepath.Join(dir, "io.pressure")
				if err := syscall.Mkfifo(pressure, 0o600); err != nil {
					t.Fatal(err)
				}
				go func() {
					w, err := os.OpenFile(pressure, os.O_WRONLY, 0) // returns once the file is being read
					opened <- errors.Join(err, w.Close())
				}()
			}
			(&Group{dir: dir}).Poll()
			if err := <-opened; err != nil {
				t.Error(err)
			}
		})
	}
}

func TestSurvey(t *testing.T) {
	const inPages = 8 << 20
	sizes := func(shmem, mapped int) map[string]string {
		return map[string]string{"memory.stat": fmt.Sprintf("file 90000000\nshmem %d\nfile_mapped %d\n", shmem, mapped)}
	}
	tests := []struct {
		name    string
		changed map[string]string
		missing []string // of the lists of pages
		gone    bool     // the cgroup is, at the time of the survey
		want    uint64   // mapped files afterwards
	}{
		{name: "some of the shared memory is mapped", changed: sizes(20<<20, 40<<20), want: 28 << 20},
		{name: "none is, and less than that is mapped", changed: sizes(inPages, 5<<20), want: 5 << 20},
		{name: "less shared memory than a moment ago", changed: sizes(6<<20, 40<<20), want: 40 << 20},
		{name: "little shared memory", changed: sizes(1<<20, 40<<20), want: 39 << 20},
		{name: "little is mapped", changed: sizes(20<<20, 1<<20)},
		{name: "the kernel does not let it look", changed: sizes(20<<20, 40<<20), missing: []string{"kpageflags"}, want: 20 << 20},
		{name: "the cgroup is gone for a moment", changed: sizes(20<<20, 40<<20), gone: true, want: 20 << 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := fake(t, tt.changed, nil)
			proc := fakePages(t, dir, inPages/os.Getpagesize(), []testPage{{".", unmapped}, {".", mapped}}, tt.missing...)
			g := &Group{dir: dir, opened: identity(t, dir), proc: proc}
			g.unmapped.Store(1) // of a survey before
			if tt.gone {
				g.dir = filepath.Join(dir, "gone")
			}
			g.Survey()
			g.dir = dir
			if s, err := g.Read(); s.Mapped != tt.want || err != nil {
				t.Errorf("mapped = %d, %v, want %d", s.Mapped, err, tt.want)
			}
		})
	}
}

func TestReclaim(t *testing.T) {
	refused := errors.New("refused")
	tests := []struct {
		name    string
		canSwap bool
		replies []error
		want    []string // requests in order, for two calls
		err     error
	}{
		{name: "kernel that spares the heap", canSwap: true, replies: []error{nil, nil},
			want: []string{"4096 swappiness=0", "4096 swappiness=0"}},
		{name: "older kernel without swap", replies: []error{syscall.EINVAL, nil, nil},
			want: []string{"4096 swappiness=0", "4096", "4096"}},
		{name: "older kernel with swap", canSwap: true, replies: []error{syscall.EINVAL},
			want: []string{"4096 swappiness=0"}, err: ErrSwap},
		{name: "refused", replies: []error{refused, refused},
			want: []string{"4096 swappiness=0", "4096 swappiness=0"}, err: refused},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			g := &Group{fileOnly: true, canSwap: tt.canSwap, request: func(r string) error {
				got = append(got, r)
				return tt.replies[len(got)-1]
			}}
			for range 2 {
				if err := g.Reclaim(4096); !errors.Is(err, tt.err) {
					t.Errorf("error = %v, want %v", err, tt.err)
				}
			}
			if strings.Join(got, "|") != strings.Join(tt.want, "|") {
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
		{name: "not writable", dirs: []string{"memory.reclaim"}, err: "open memory.reclaim"},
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

func TestIgnorePartial(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want error
	}{
		{name: "all reclaimed"},
		{name: "less reclaimed", err: syscall.EAGAIN},
		{name: "interrupted", err: syscall.EINTR},
		{name: "no such argument", err: syscall.EINVAL, want: syscall.EINVAL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ignorePartial(tt.err); !errors.Is(got, tt.want) {
				t.Errorf("error = %v, want %v", got, tt.want)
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
	if got, err := NewNode().Pressure(); got < 0 || got > 1 || err != nil && !errors.Is(err, ErrPressure) {
		t.Errorf("pressure of this machine = %v, %v", got, err)
	}
}

func TestNode(t *testing.T) {
	const second = time.Second
	stat := func(kswapd, direct int) string {
		return fmt.Sprintf("pgsteal_kswapd %d\npgsteal_direct %d\npgsteal_proactive 7\n", kswapd, direct)
	}
	type look struct {
		after    time.Duration // since the one before
		pressure string        // the machine's, or no such file when empty
		vmstat   string        // no such file when empty
		want     float64
	}
	const waiting = "some avg10=30.00 avg60=0.00 avg300=0.00 total=0\n"
	tests := []struct {
		name  string
		looks []look
		err   string // of the last
	}{
		{name: "calm", looks: []look{{0, noPressure, stat(5, 0), 0}, {second, noPressure, stat(9, 0), 0}}},
		{name: "a cgroup at its limit", looks: []look{
			{0, waiting, stat(5, 1), 0.3}, {9 * second, waiting, stat(5, 1), 0.3}, {2 * second, waiting, stat(5, 1), 0}, {time.Hour, waiting, stat(5, 1), 0}}},
		{name: "the machine reclaims in the background", looks: []look{
			{0, waiting, stat(5, 1), 0.3}, {time.Minute, waiting, stat(6, 1), 0.3}, {time.Minute, waiting, stat(7, 1), 0.3}}},
		{name: "tasks have to reclaim for the machine", looks: []look{
			{0, waiting, stat(5, 1), 0.3}, {time.Minute, waiting, stat(5, 2), 0.3}, {11 * second, waiting, stat(5, 2), 0}}},
		{name: "no counters", looks: []look{{0, waiting, "", 0.3}, {time.Minute, waiting, "", 0.3}}},
		{name: "no such counter", looks: []look{{0, waiting, "nr_free_pages 1\n", 0.3}, {time.Minute, waiting, "nr_free_pages 1\n", 0.3}}},
		{name: "no pressure accounting", looks: []look{{0, "", stat(5, 1), 0}}, err: "no pressure accounting"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				proc := t.TempDir()
				if err := os.Mkdir(filepath.Join(proc, "pressure"), 0o700); err != nil {
					t.Fatal(err)
				}
				n := &Node{proc: proc}
				for i, l := range tt.looks {
					time.Sleep(l.after)
					for name, content := range map[string]string{"pressure/memory": l.pressure, "vmstat": l.vmstat} {
						if content == "" {
							continue
						}
						if err := os.WriteFile(filepath.Join(proc, name), []byte(content), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					got, err := n.Pressure()
					checkErr(t, err, tt.err)
					if math.Abs(got-l.want) > 1e-9 {
						t.Errorf("look %d: pressure = %v, want %v", i+1, got, l.want)
					}
				}
			})
		})
	}
}
