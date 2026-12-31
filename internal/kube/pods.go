// Package kube finds the containers to measure on a Kubernetes node.
package kube

import (
	"context"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/kyleseneker/refault/internal/agent"
)

// resync is how often to look again without a change to a pod, for a cgroup that was not there the last time.
const resync = time.Minute

// Options say which pods to measure.
type Options struct {
	Node     string // name of this node
	Selector string // label selector that a pod opts in with
	Root     string // where the node's cgroup hierarchy is mounted
}

// Watch calls sync with the running containers of the selected pods on the node, once it has listed them and after every
// change. It returns when ctx is done.
func Watch(ctx context.Context, client kubernetes.Interface, o Options, sync func([]agent.Target)) {
	pods := client.CoreV1().Pods(metav1.NamespaceAll)
	selected := func(l metav1.ListOptions) metav1.ListOptions {
		l.FieldSelector = "spec.nodeName=" + o.Node
		l.LabelSelector = o.Selector
		return l
	}
	changed := make(chan struct{}, 1)
	notify := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	store, controller := cache.NewInformerWithOptions(cache.InformerOptions{
		ListerWatcher: cache.ToListWatcherWithWatchListSemantics(&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, l metav1.ListOptions) (runtime.Object, error) {
				return pods.List(ctx, selected(l))
			},
			WatchFuncWithContext: func(ctx context.Context, l metav1.ListOptions) (watch.Interface, error) {
				return pods.Watch(ctx, selected(l))
			},
		}, client),
		ObjectType:   &corev1.Pod{},
		ResyncPeriod: resync,
		Handler: cache.ResourceEventHandlerFuncs{
			AddFunc:    func(any) { notify() },
			UpdateFunc: func(any, any) { notify() },
			DeleteFunc: func(any) { notify() },
		},
	})
	go controller.RunWithContext(ctx)
	go func() { // a node without such pods brings no event
		if cache.WaitForCacheSync(ctx.Done(), controller.HasSynced) {
			notify()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
			sync(targets(store.List(), o.Root))
		}
	}
}

// targets returns the running containers of pods that have a cgroup below root.
func targets(pods []any, root string) []agent.Target {
	var found []agent.Target
	ids := map[string]bool{}
	for _, o := range pods {
		p := o.(*corev1.Pod)
		for _, c := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
			_, id, ok := strings.Cut(c.ContainerID, "://")
			if !ok || c.State.Running == nil {
				continue
			}
			ids[id] = true
			found = append(found, agent.Target{
				Namespace: p.Namespace, Pod: p.Name, Container: c.Name, ID: id, Started: c.State.Running.StartedAt.Time,
			})
		}
	}
	dirs := cgroups(root, ids)
	for i := range found {
		found[i].Dir = dirs[found[i].ID]
	}
	return slices.DeleteFunc(found, func(t agent.Target) bool { return t.Dir == "" })
}
