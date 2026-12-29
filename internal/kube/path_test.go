package kube

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The IDs of containers are 64 hexadecimal digits.
var (
	idA = strings.Repeat("a1", 32)
	idB = strings.Repeat("b2", 32)
)

func mkdirs(t *testing.T, dirs ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestCgroups(t *testing.T) {
	const slice = "kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod1.slice/"
	tests := []struct {
		name string
		dirs []string
		want map[string]string // ID to directory below the root
	}{
		{name: "containerd with systemd", dirs: []string{slice + "cri-containerd-" + idA + ".scope"},
			want: map[string]string{idA: slice + "cri-containerd-" + idA + ".scope"}},
		{name: "cri-o with its monitor and a nested cgroup",
			dirs: []string{slice + "crio-conmon-" + idA + ".scope", slice + "crio-" + idA + ".scope/container"},
			want: map[string]string{idA: slice + "crio-" + idA + ".scope"}},
		{name: "cgroupfs driver", dirs: []string{"kubepods/burstable/pod1/" + idA, "kubepods/pod2/" + idB},
			want: map[string]string{idA: "kubepods/burstable/pod1/" + idA, idB: "kubepods/pod2/" + idB}},
		{name: "kubelet below another slice", dirs: []string{"kubelet.slice/kubelet-kubepods.slice/x.slice/docker-" + idB + ".scope"},
			want: map[string]string{idB: "kubelet.slice/kubelet-kubepods.slice/x.slice/docker-" + idB + ".scope"}},
		{name: "none", dirs: []string{"system.slice/kubelet.service"}, want: map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := mkdirs(t, tt.dirs...)
			if err := os.WriteFile(filepath.Join(root, idA), nil, 0o600); err != nil { // a file is not a cgroup
				t.Fatal(err)
			}
			for id, dir := range tt.want {
				tt.want[id] = filepath.Join(root, dir)
			}
			if got := cgroups(root, map[string]bool{idA: true, idB: true}); !maps.Equal(got, tt.want) {
				t.Errorf("cgroups = %v\nwant      %v", got, tt.want)
			}
		})
	}
}

func TestContainerID(t *testing.T) {
	tests := []struct{ name, want string }{
		{name: idA, want: idA},
		{name: "cri-containerd-" + idA + ".scope", want: idA},
		{name: "crio-" + idA + ".scope", want: idA},
		{name: "crio-conmon-" + idA + ".scope", want: "conmon-" + idA},
		{name: "init.scope", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := containerID(tt.name); got != tt.want {
				t.Errorf("containerID = %q, want %q", got, tt.want)
			}
		})
	}
}
