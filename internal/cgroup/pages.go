package cgroup

import (
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// What /proc/kpageflags says about a page, from include/uapi/linux/kernel-page-flags.h.
const (
	pageMapped     = 1 << 11
	pageAnon       = 1 << 12
	pageSwapCache  = 1 << 13
	pageSwapBacked = 1 << 14 // heap or shared memory
	pageHuge       = 1 << 17 // reserved as huge, and not in memory.stat
)

// batch is the size of what is read at once about the pages of the machine. There are 8 bytes about each.
const batch = 4096

// unmappedShmem returns how much shared memory of the cgroup in dir no process has mapped.
//
// The files of the cgroup do not say. But the kernel lists each page of the machine, with the cgroup that it is charged
// to and what it is, in two files that only root can read, and for which root needs no capabilities. If it is unclear
// whether a page is mapped, it counts as mapped: large pages of which only a part is, and most of a large page before
// Linux 6.10, which does not say there that it is shared memory.
func unmappedShmem(dir, proc string) (uint64, error) {
	groups, err := os.Open(filepath.Join(proc, "kpagecgroup"))
	if err != nil {
		return 0, err
	}
	defer func() { _ = groups.Close() }()
	flags, err := os.Open(filepath.Join(proc, "kpageflags"))
	if err != nil {
		return 0, err
	}
	defer func() { _ = flags.Close() }()

	own := inodes(dir)
	g, f := make([]byte, batch), make([]byte, batch)
	for pages, off := uint64(0), int64(0); ; off += batch {
		n, err := groups.ReadAt(g, off)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		seen := false
		for at := 0; at < n && !seen; at += 8 {
			seen = own[binary.NativeEndian.Uint64(g[at:])]
		}
		if seen { // few parts of the memory have pages of the cgroup, so this saves about half of the time
			if _, err := flags.ReadAt(f[:n], off); err != nil {
				return 0, err
			}
			for at := 0; at < n; at += 8 {
				const kind = pageMapped | pageAnon | pageSwapCache | pageSwapBacked | pageHuge
				if own[binary.NativeEndian.Uint64(g[at:])] && binary.NativeEndian.Uint64(f[at:])&kind == pageSwapBacked {
					pages++
				}
			}
		}
		if err != nil {
			return pages * uint64(os.Getpagesize()), nil
		}
	}
}

// inodes returns the inodes of a cgroup and of those below it, whose memory counts as its own.
func inodes(dir string) map[uint64]bool {
	found := map[uint64]bool{}
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil // cgroups come and go during the walk
		}
		if info, err := d.Info(); err == nil {
			found[info.Sys().(*syscall.Stat_t).Ino] = true
		}
		return nil
	})
	return found
}
