package kube

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kyleseneker/refault/internal/agent"
)

var started = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func status(name, id string, running bool) corev1.ContainerStatus {
	s := corev1.ContainerStatus{Name: name, ContainerID: id}
	if running {
		s.State.Running = &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(started)}
	}
	return s
}

func pod(name string, containers ...corev1.ContainerStatus) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, Labels: map[string]string{"measure": "true"}},
		Status:     corev1.PodStatus{ContainerStatuses: containers},
	}
}

func TestTargets(t *testing.T) {
	root := mkdirs(t, idA, idB)
	sidecar := pod("cart", status("app", "containerd://"+idA, true))
	sidecar.Status.InitContainerStatuses = []corev1.ContainerStatus{status("proxy", "cri-o://"+idB, true)}
	target := func(container, id string) agent.Target {
		return agent.Target{Namespace: "shop", Pod: "cart", Container: container, ID: id, Dir: filepath.Join(root, id), Started: started}
	}
	tests := []struct {
		name string
		pods []any
		want []agent.Target
	}{
		{name: "running", pods: []any{pod("cart", status("app", "containerd://"+idA, true))}, want: []agent.Target{target("app", idA)}},
		{name: "with a sidecar", pods: []any{sidecar}, want: []agent.Target{target("proxy", idB), target("app", idA)}},
		{name: "ended", pods: []any{pod("cart", status("app", "containerd://"+idA, false))}},
		{name: "not created yet", pods: []any{pod("cart", status("app", "", true))}},
		{name: "without a cgroup", pods: []any{pod("cart", status("app", "containerd://gone", true))}},
		{name: "no pods"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := targets(tt.pods, root); !slices.Equal(got, tt.want) {
				t.Errorf("targets = %+v\nwant      %+v", got, tt.want)
			}
		})
	}
}

func TestWatch(t *testing.T) {
	root := mkdirs(t, idA, idB)
	tests := []struct {
		name   string
		empty  bool // no pods at the start
		change func(context.Context, *fake.Clientset) error
		want   []string // IDs after the change
	}{
		{name: "first pod", empty: true, change: func(ctx context.Context, c *fake.Clientset) error {
			_, err := c.CoreV1().Pods("shop").Create(ctx, pod("till", status("app", "containerd://"+idB, true)), metav1.CreateOptions{})
			return err
		}, want: []string{idB}},
		{name: "pod appears", change: func(ctx context.Context, c *fake.Clientset) error {
			_, err := c.CoreV1().Pods("shop").Create(ctx, pod("till", status("app", "containerd://"+idB, true)), metav1.CreateOptions{})
			return err
		}, want: []string{idA, idB}},
		{name: "container restarts", change: func(ctx context.Context, c *fake.Clientset) error {
			_, err := c.CoreV1().Pods("shop").Update(ctx, pod("cart", status("app", "containerd://"+idB, true)), metav1.UpdateOptions{})
			return err
		}, want: []string{idB}},
		{name: "pod goes", change: func(ctx context.Context, c *fake.Clientset) error {
			return c.CoreV1().Pods("shop").Delete(ctx, "cart", metav1.DeleteOptions{})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			client, before := fake.NewClientset(), []string(nil)
			if !tt.empty {
				client, before = fake.NewClientset(pod("cart", status("app", "containerd://"+idA, true))), []string{idA}
			}
			got := make(chan []string, 100)
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				Watch(ctx, client, Options{Node: "node1", Selector: "measure=true", Root: root}, func(targets []agent.Target) {
					var ids []string
					for _, target := range targets {
						ids = append(ids, target.ID)
					}
					slices.Sort(ids)
					got <- ids
				})
			}()
			await := func(want []string) {
				t.Helper()
				for {
					select {
					case ids := <-got:
						if slices.Equal(ids, want) {
							return
						}
					case <-ctx.Done():
						t.Fatalf("containers never became %v", want)
					}
				}
			}
			await(before)
			if err := tt.change(ctx, client); err != nil {
				t.Fatal(err)
			}
			await(tt.want)
			for _, a := range client.Actions() {
				if l, ok := a.(k8stesting.ListActionImpl); ok {
					if f := l.ListRestrictions.Fields.String(); f != "spec.nodeName=node1" {
						t.Errorf("lists pods with fields %q, not only those of the node", f)
					}
					if s := l.ListRestrictions.Labels.String(); s != "measure=true" {
						t.Errorf("lists pods with labels %q", s)
					}
				}
			}
			stop()
			<-ended
		})
	}
}
