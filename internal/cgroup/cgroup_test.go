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
	}
	polled := full
	polled.Often, polled.Seldom = Stall{Mem: 1, IO: 2, Over: 3}, Stall{Mem: 4, IO: 5, Over: 6}
	tests := []struct {
		name    string
		changed map[string]string
		missing []string
		dirs    []string
		polled  bool  // what the polls counted is in polled
		failed  error // the last poll
		want    Sample
		err     string
	}{
		{name: "all files", want: full},
		{name: "with what the polls counted", polled: true, want: polled},
		{name: "no pressure accounting", missing: []string{"memory.pressure", "io.pressure"}, want: full},
		{name: "the last poll failed", failed: errors.New("no poll"), err: "no poll"},
		{name: "current is gone", dirs: []string{"memory.current"}, err: "memory.current"},
		{name: "current is not a number", changed: map[string]string{"memory.current": "max\n"}, err: "memory.current"},
		{name: "stat is gone", missing: []string{"memory.stat"}, err: "memory.stat"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := fake(t, tt.changed, tt.missing, tt.dirs...)
			g := &Group{dir: dir, opened: identity(t, dir), failed: tt.failed}
			if tt.polled {
				g.often, g.seldom = polled.Often, polled.Seldom
			}
			got, err := g.Read()
			checkErr(t, err, tt.err)
			if got.Time = (time.Time{}); err == nil && got != tt.want {
				t.Errorf("sample = %+v\nwant     %+v", got, tt.want)
			}
		})
	}
}

func TestStalled(t *testing.T) {
	const ms, s = time.Millisecond, time.Second
	tests := []struct {
		name          string
		since         Sample
		often, seldom Stall
		want          float64
	}{
		{name: "never polled"},
		{name: "not polled since", since: Sample{Often: Stall{IO: s, Over: 10 * s}}, often: Stall{IO: s, Over: 10 * s}},
		{name: "no wait", often: Stall{Over: s}, seldom: Stall{Over: s}},
		{name: "shows more when read often", often: Stall{IO: 300 * ms, Over: s}, seldom: Stall{IO: 50 * ms, Over: s}, want: 0.3},
		{name: "shows more when read seldom", often: Stall{IO: 10 * ms, Over: s}, seldom: Stall{IO: 200 * ms, Over: s}, want: 0.2},
		{name: "for memory more than for IO", often: Stall{Mem: 400 * ms, IO: 100 * ms, Over: s}, seldom: Stall{Over: s}, want: 0.4},
		{name: "for one when read often, for the other when not", often: Stall{Mem: 100 * ms, Over: s}, seldom: Stall{IO: 150 * ms, Over: s}, want: 0.15},
		{name: "read often only", often: Stall{IO: 200 * ms, Over: 2 * s}, want: 0.1},
		{name: "read seldom only", seldom: Stall{Mem: 200 * ms, Over: 2 * s}, want: 0.1},
		{name: "since an earlier sample", since: Sample{Often: Stall{IO: s, Over: 10 * s}, Seldom: Stall{IO: 3 * s, Over: 10 * s}},
			often: Stall{IO: s + 500*ms, Over: 11 * s}, seldom: Stall{IO: 3 * s, Over: 11 * s}, want: 0.5},
		{name: "read often for less of the time", often: Stall{IO: 80 * ms, Over: 800 * ms}, seldom: Stall{IO: 70 * ms, Over: 1200 * ms}, want: 0.1},
		{name: "read seldom for less of the time", often: Stall{IO: 70 * ms, Over: 1300 * ms}, seldom: Stall{IO: 70 * ms, Over: 700 * ms}, want: 0.1},
		{name: "read often for a third of the time", often: Stall{IO: 100 * ms, Over: s}, seldom: Stall{Over: 2 * s}, want: 0.1},
		{name: "hardly read often", often: Stall{IO: 20 * ms, Over: 20 * ms}, seldom: Stall{IO: 10 * ms, Over: 2980 * ms}, want: 0.02},
		{name: "hardly read seldom", often: Stall{IO: 10 * ms, Over: 2900 * ms}, seldom: Stall{Mem: 50 * ms, Over: 100 * ms}, want: 0.05},
		{name: "one read so far", often: Stall{IO: 15 * ms, Over: 20 * ms}, want: 0.75},
		// The time and the waits are not read at the same moment, so that waits can seem to take longer than the time.
		{name: "seemingly more than all the time", often: Stall{IO: 1100 * ms, Over: s}, seldom: Stall{Over: s}, want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := (Sample{Often: tt.often, Seldom: tt.seldom}).Stalled(tt.since); math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("stalled = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPoll(t *testing.T) {
	const ms = time.Millisecond
	type poll struct {
		after   time.Duration     // since the one before
		turn    time.Duration     // none when zero
		mem, io time.Duration     // what the pressure files say then
		changed map[string]string // or what they hold instead
		missing []string
		dirs    []string // those that are directories, which cannot be read
	}
	none := []string{"memory.pressure", "io.pressure"}
	// every returns polls 20 ms apart with a turn of 80 ms, in each of which a task has waited 1 ms for memory and 2 for IO.
	every := func(n int) (polls []poll) {
		for i := range n {
			polls = append(polls, poll{after: 20 * ms, turn: 80 * ms, mem: time.Duration(i) * ms, io: 2 * time.Duration(i) * ms})
		}
		return polls
	}
	tests := []struct {
		name          string
		blind         bool
		polls         []poll
		often, seldom Stall
		err           string
	}{
		{name: "never"},
		{name: "once", polls: []poll{{mem: 5 * ms, io: 7 * ms}}},
		{name: "with no turn", polls: []poll{{mem: 5 * ms, io: 7 * ms}, {after: 20 * ms, mem: 6 * ms, io: 9 * ms}, {after: 200 * ms, mem: 9 * ms, io: 10 * ms}},
			seldom: Stall{Mem: 4 * ms, IO: 3 * ms, Over: 220 * ms}},
		{name: "one turn", polls: every(5), often: Stall{Mem: 4 * ms, IO: 8 * ms, Over: 80 * ms}},
		{name: "a turn without", polls: every(8), often: Stall{Mem: 4 * ms, IO: 8 * ms, Over: 80 * ms}},
		{name: "another turn", polls: every(13), often: Stall{Mem: 8 * ms, IO: 16 * ms, Over: 160 * ms}, seldom: Stall{Mem: 4 * ms, IO: 8 * ms, Over: 80 * ms}},
		{name: "many turns", polls: every(8 * 50), often: Stall{Mem: 200 * ms, IO: 400 * ms, Over: 4000 * ms},
			seldom: Stall{Mem: 196 * ms, IO: 392 * ms, Over: 3920 * ms}},
		{name: "a long turn", polls: []poll{{turn: time.Hour}, {after: 20 * ms, turn: time.Hour, io: ms}, {after: time.Minute, turn: time.Hour, io: 3 * ms}},
			often: Stall{IO: 3 * ms, Over: time.Minute + 20*ms}},
		{name: "late, in the same turn", polls: []poll{{turn: 80 * ms}, {after: 70 * ms, turn: 80 * ms, io: ms}}, often: Stall{IO: ms, Over: 70 * ms}},
		{name: "late for the read that ends the turn", polls: []poll{{turn: 80 * ms}, {after: 89 * ms, turn: 80 * ms, io: ms}}, often: Stall{IO: ms, Over: 89 * ms}},
		{name: "too late for that", polls: []poll{{turn: 80 * ms}, {after: 90 * ms, turn: 80 * ms, io: ms}}},
		{name: "late, in the turn without", polls: []poll{{turn: 80 * ms}, {after: 100 * ms, turn: 80 * ms, io: ms}, {after: 20 * ms, turn: 80 * ms, io: ms}}},
		{name: "early for the next turn", polls: []poll{{turn: 80 * ms}, {after: 149 * ms, turn: 80 * ms, io: ms}}},
		{name: "as early as is in the next turn", polls: []poll{{turn: 80 * ms}, {after: 150 * ms, turn: 80 * ms, io: ms}}, seldom: Stall{IO: ms, Over: 150 * ms}},
		{name: "late, in the next turn", polls: []poll{{turn: 80 * ms}, {after: 170 * ms, turn: 80 * ms, io: ms}}, seldom: Stall{IO: ms, Over: 170 * ms}},
		{name: "late, in the same turn of a later two", polls: []poll{{turn: 80 * ms}, {after: 20 * ms, turn: 80 * ms}, {after: 320 * ms, turn: 80 * ms, io: ms}},
			often: Stall{Over: 20 * ms}, seldom: Stall{IO: ms, Over: 320 * ms}},
		{name: "told to in a turn", polls: []poll{{turn: 80 * ms}, {after: 20 * ms, io: ms}, {after: 20 * ms, turn: 80 * ms, io: 2 * ms},
			{after: 20 * ms, turn: 80 * ms, io: 4 * ms}}, often: Stall{IO: 2 * ms, Over: 20 * ms}, seldom: Stall{IO: 2 * ms, Over: 40 * ms}},
		{name: "told to in a turn without", polls: []poll{{turn: 80 * ms}, {after: 120 * ms, io: ms}}, seldom: Stall{IO: ms, Over: 120 * ms}},
		{name: "counters that start again", polls: []poll{{turn: 80 * ms, mem: 5 * ms, io: 7 * ms}, {after: 20 * ms, turn: 80 * ms, mem: ms, io: ms}},
			often: Stall{Over: 20 * ms}},
		{name: "no memory pressure", polls: []poll{{missing: []string{"memory.pressure"}}}, err: "memory.pressure: no pressure accounting"},
		{name: "io pressure goes away", polls: []poll{{}, {after: 20 * ms, missing: []string{"io.pressure"}}}, err: "io.pressure: no pressure accounting"},
		{name: "io pressure is not a number", polls: []poll{{changed: map[string]string{"io.pressure": "some total=x\n"}}}, err: "io.pressure"},
		{name: "memory pressure is unreadable", polls: []poll{{dirs: []string{"memory.pressure"}}}, err: "memory.pressure"},
		{name: "memory pressure is empty", polls: []poll{{changed: map[string]string{"memory.pressure": ""}}}, err: "memory.pressure: no pressure accounting"},
		{name: "pressure accounting comes later", polls: []poll{{missing: none}, {after: 20 * ms, mem: 5 * ms}, {after: 20 * ms, mem: 6 * ms}},
			seldom: Stall{Mem: ms, Over: 20 * ms}},
		{name: "one poll fails", polls: []poll{{turn: 80 * ms}, {after: 20 * ms, turn: 80 * ms, missing: none}, {after: 20 * ms, turn: 80 * ms, mem: 4 * ms}},
			often: Stall{Mem: 4 * ms, Over: 40 * ms}},
		{name: "a failed poll in a turn without", polls: []poll{{turn: 80 * ms}, {after: 120 * ms, turn: 80 * ms, missing: none}}},
		{name: "no pressure accounting, as agreed", blind: true, polls: []poll{{missing: none}, {after: 20 * ms, missing: none}}, seldom: Stall{Over: 20 * ms}},
		{name: "empty pressure files, as agreed", blind: true,
			polls: []poll{{turn: 80 * ms}, {after: 20 * ms, turn: 80 * ms, changed: map[string]string{"memory.pressure": "", "io.pressure": ""}}},
			often: Stall{Over: 20 * ms}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := fake(t, nil, nil)
				g := &Group{dir: dir, opened: identity(t, dir), blind: tt.blind}
				for _, p := range tt.polls {
					time.Sleep(p.after)
					files := map[string]string{
						"memory.pressure": fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\nfull avg10=0.00 total=9\n", p.mem.Microseconds()),
						"io.pressure":     fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n", p.io.Microseconds()),
					}
					maps.Copy(files, p.changed)
					for _, name := range slices.Concat(p.missing, p.dirs) {
						delete(files, name)
						if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
							t.Fatal(err)
						}
					}
					for _, name := range p.dirs {
						if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
							t.Fatal(err)
						}
					}
					for name, content := range files {
						if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					g.Poll(p.turn)
				}
				got, err := g.Read()
				checkErr(t, err, tt.err)
				if got.Often != tt.often || got.Seldom != tt.seldom {
					t.Errorf("often %+v, seldom %+v\nwant  %+v, seldom %+v", got.Often, got.Seldom, tt.often, tt.seldom)
				}
			})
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
