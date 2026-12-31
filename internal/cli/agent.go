package cli

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	versioncollector "github.com/prometheus/client_golang/prometheus/collectors/version"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/version"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/kyleseneker/refault/internal/agent"
	"github.com/kyleseneker/refault/internal/cgroup"
	"github.com/kyleseneker/refault/internal/kube"
)

// nodePressure is a variable because not every machine that runs the tests has pressure accounting.
var nodePressure = cgroup.NewNode().Pressure

func runAgent(ctx context.Context, args []string, _, stderr io.Writer) error {
	fs := flag.NewFlagSet("refault agent", flag.ContinueOnError)
	m, tick, blind := meterFlags(fs)
	o := kube.Options{}
	fs.StringVar(&o.Node, "node", os.Getenv("NODE_NAME"), "name of this node (default $NODE_NAME)")
	fs.StringVar(&o.Selector, "selector", "refault/measure=true", "label selector of the pods to measure")
	fs.StringVar(&o.Root, "cgroup-root", "/sys/fs/cgroup", "where the node's cgroup hierarchy is mounted")
	every := fs.Duration("every", time.Hour, "most time between two measurements of a container, which are closer together after its start")
	parallel := fs.Int("parallel", 4, "containers under measurement at once")
	pressure := fs.Float64("max-node-pressure", 0.10, "share of time that tasks may stall while the node reclaims memory before measurements stop")
	listen := fs.String("listen", ":9743", "address for /metrics, /healthz and /readyz")
	kubeconfig := fs.String("kubeconfig", "", "path to a kubeconfig, for use outside a cluster")
	if err := parse(fs, args, stderr, 0); err != nil {
		return err
	}
	if err := checkMeter(m, *tick); err != nil {
		return err
	}
	switch {
	case o.Node == "":
		return errors.New("set -node or NODE_NAME to the name of this node")
	case *every < m.Horizon: // with hardly a pause, a container that has ended would be tried again in a tight loop
		return errors.New("-every must be at least -horizon")
	case *parallel < 1:
		return errors.New("-parallel must be at least 1")
	case math.IsNaN(*pressure) || *pressure < 0:
		return errors.New("-max-node-pressure must be at least 0")
	}
	if _, err := nodePressure(); err != nil && !*blind {
		return err
	}
	config, err := clusterConfig(*kubeconfig)
	if err != nil {
		return err
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}

	log := slog.New(slog.NewJSONHandler(stderr, nil))
	a := agent.New(agent.Config{
		Meter: *m, Tick: *tick, Every: *every, Parallel: *parallel, MaxPressure: *pressure, Blind: *blind,
	}, log)
	var ready atomic.Bool
	server := serve(l, a, ready.Load)
	log.Info("started", "node", o.Node, "selector", o.Selector, "listen", l.Addr().String(), "horizon", m.Horizon.String())
	kube.Watch(ctx, client, o, func(t []agent.Target) {
		a.Sync(ctx, t)
		ready.Store(true)
	})
	a.Wait()
	return server.Close()
}

// clusterConfig says how to reach the cluster: as the kubeconfig file does, or as one of its pods when there is none.
func clusterConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig == "" {
		return rest.InClusterConfig()
	}
	return clientcmd.BuildConfigFromFlags("", kubeconfig)
}

// serve answers on l until the returned server is closed. The agent is ready once it knows the pods of its node.
func serve(l net.Listener, c prometheus.Collector, ready func() bool) *http.Server {
	version.Version = Version
	registry := prometheus.NewRegistry()
	registry.MustRegister(c, collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		versioncollector.NewCollector("refault"))
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready() {
			http.Error(w, "the pods of this node are not known yet", http.StatusServiceUnavailable)
		}
	})
	s := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = s.Serve(l) }()
	return s
}
