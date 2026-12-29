package kube

import (
	"io/fs"
	"path/filepath"
	"strings"
)

// cgroups returns the cgroup directory below root of each container in ids that has one.
//
// The directory is <id> with the cgroupfs driver and <runtime>-<id>.scope with the systemd driver, below a directory
// for the pod whose place depends on the kubelet's settings. So this looks for the container and not for the pod.
func cgroups(root string, ids map[string]bool) map[string]string {
	dirs := make(map[string]string, len(ids))
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil // cgroups come and go during the walk
		}
		if len(dirs) == len(ids) {
			return fs.SkipAll
		}
		if id := containerID(d.Name()); ids[id] {
			dirs[id] = path
			return fs.SkipDir
		}
		return nil
	})
	return dirs
}

// containerID returns the container whose cgroup directory has this name. CRI-O's monitor process has a scope with the
// container's ID too, which is not the container.
func containerID(name string) string {
	name, scope := strings.CutSuffix(name, ".scope")
	if !scope {
		return name
	}
	runtime, id, _ := strings.Cut(name, "-")
	if rest, ok := strings.CutPrefix(id, "containerd-"); ok && runtime == "cri" {
		return rest
	}
	return id
}
