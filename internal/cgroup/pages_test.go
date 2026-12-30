package cgroup

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// testPage is a page of the machine: the cgroup it is charged to and what it is.
type testPage struct {
	group string // below the one under test, which is "."; that of others when empty
	flags uint64
}

// fakePages writes the two files that list the pages of the machine, of which each of these has n in a row.
func fakePages(t *testing.T, dir string, n int, pages []testPage, missing ...string) string {
	t.Helper()
	files := map[string][]byte{"kpagecgroup": nil, "kpageflags": nil}
	for _, p := range pages {
		inode := uint64(1)
		if p.group != "" {
			info, err := os.Stat(filepath.Join(dir, p.group))
			if err != nil {
				t.Fatal(err)
			}
			inode = info.Sys().(*syscall.Stat_t).Ino
		}
		for range n {
			files["kpagecgroup"] = binary.NativeEndian.AppendUint64(files["kpagecgroup"], inode)
			files["kpageflags"] = binary.NativeEndian.AppendUint64(files["kpageflags"], p.flags)
		}
	}
	for _, name := range missing {
		delete(files, name)
	}
	proc := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(proc, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return proc
}

const (
	lru      = 1 << 5
	unmapped = lru | pageSwapBacked
	mapped   = unmapped | pageMapped
)

func TestUnmappedShmem(t *testing.T) {
	tests := []struct {
		name    string
		pages   []testPage
		missing []string
		cut     bool // the flags end before the cgroups do
		want    uint64
		err     string
	}{
		{name: "unmapped shared memory", pages: []testPage{{".", unmapped}}, want: 1},
		{name: "that of a cgroup below", pages: []testPage{{"below", unmapped}, {".", unmapped}}, want: 2},
		{name: "that of others", pages: []testPage{{"", unmapped}}},
		{name: "among that of others", pages: []testPage{{"", unmapped}, {"", 0}, {".", unmapped}, {"", unmapped}}, want: 1},
		{name: "mapped shared memory", pages: []testPage{{".", mapped}}},
		{name: "files", pages: []testPage{{".", lru}, {".", lru | pageMapped}}},
		{name: "heap", pages: []testPage{{".", mapped | pageAnon}, {".", unmapped | pageAnon}}},
		{name: "heap that comes back from swap", pages: []testPage{{".", unmapped | pageSwapCache}}},
		{name: "huge pages", pages: []testPage{{".", unmapped | pageHuge}}},
		{name: "no pages"},
		{name: "no list of cgroups", pages: []testPage{{".", unmapped}}, missing: []string{"kpagecgroup"}, err: "kpagecgroup"},
		{name: "no list of flags", pages: []testPage{{".", unmapped}}, missing: []string{"kpageflags"}, err: "kpageflags"},
		{name: "fewer flags than cgroups", pages: []testPage{{".", unmapped}}, cut: true, err: "EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := fake(t, nil, nil, "below")
			const n = 700 // more than are read at once
			proc := fakePages(t, dir, n, tt.pages, tt.missing...)
			if tt.cut {
				if err := os.Truncate(filepath.Join(proc, "kpageflags"), 8); err != nil {
					t.Fatal(err)
				}
			}
			got, err := unmappedShmem(dir, proc)
			checkErr(t, err, tt.err)
			if want := tt.want * n * uint64(os.Getpagesize()); got != want {
				t.Errorf("unmapped = %d, want %d", got, want)
			}
		})
	}
	t.Run("a list that cannot be read", func(t *testing.T) {
		proc := t.TempDir()
		for _, name := range []string{"kpagecgroup", "kpageflags"} {
			if err := os.Mkdir(filepath.Join(proc, name), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		_, err := unmappedShmem(fake(t, nil, nil), proc)
		checkErr(t, err, "is a directory")
	})
}
