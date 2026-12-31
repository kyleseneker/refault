package cli

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/kyleseneker/refault/internal/cgroup"
)

// kubeconfig returns the path of a configuration for a cluster at url.
func kubeconfig(t *testing.T, url, extra string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config")
	content := `apiVersion: v1
kind: Config
clusters: [{name: test, cluster: {server: "` + url + `"}}]
users: [{name: test, user: {` + extra + `}}]
contexts: [{name: test, context: {cluster: test, user: test}}]
current-context: test
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// podServer answers a list of pods with one, whose container has the ID abc, and holds a watch open.
func podServer(t *testing.T) string {
	t.Helper()
	const pod = `{"metadata":{"name":"cart","namespace":"shop","resourceVersion":"1"},"status":{"containerStatuses":` +
		`[{"name":"app","containerID":"containerd://abc","state":{"running":{}}}]}}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") == "" {
			_, _ = io.WriteString(w, `{"kind":"PodList","apiVersion":"v1","metadata":{"resourceVersion":"1"},"items":[`+pod+`]}`)
			return
		}
		if r.URL.Query().Get("sendInitialEvents") != "" {
			http.Error(w, "no streaming lists here", http.StatusUnprocessableEntity)
			return
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(s.Close)
	return s.URL
}

// stopper is a log that calls stop once it contains text.
type stopper struct {
	bytes.Buffer
	text string
	stop func()
}

func (s *stopper) Write(b []byte) (int, error) {
	n, err := s.Buffer.Write(b)
	if s.text != "" && strings.Contains(s.String(), s.text) {
		s.stop()
	}
	return n, err
}

func TestRunAgent(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "") // not in a cluster
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	good := kubeconfig(t, podServer(t), "")
	root := t.TempDir()
	if err := os.Rename(cgroupDir(t), filepath.Join(root, "abc")); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		args  []string
		noPSI bool   // the node has no pressure accounting
		log   string // ends the run
		also  string // in the log by then
		err   string
	}{
		{name: "measures the pods of the node", args: []string{"-node", "node1", "-kubeconfig", good, "-listen", "127.0.0.1:0",
			"-cgroup-root", root, "-horizon", "20ms", "-tick", "5ms"}, log: `"container":"app","result":"settled"`, also: `"horizon":"20ms"`},
		{name: "measures without pressure accounting, as agreed", args: []string{"-node", "node1", "-kubeconfig", good, "-listen", "127.0.0.1:0",
			"-cgroup-root", root, "-horizon", "20ms", "-tick", "5ms", "-without-pressure"}, noPSI: true, log: `"container":"app","result":"settled"`},
		{name: "no pressure accounting", args: []string{"-node", "node1", "-kubeconfig", good}, noPSI: true, err: "psi=1"},
		{name: "wrong flag", args: []string{"-nodes", "1"}, err: "usage"},
		{name: "no node", err: "NODE_NAME"},
		{name: "no slots", args: []string{"-node", "node1", "-parallel", "0"}, err: "-parallel"},
		{name: "hardly a pause", args: []string{"-node", "node1", "-horizon", "10s", "-every", "9s"}, err: "-every must be at least -horizon"},
		{name: "node pressure below zero", args: []string{"-node", "node1", "-max-node-pressure", "-0.1"}, err: "-max-node-pressure must be at least 0"},
		{name: "node pressure that is not a number", args: []string{"-node", "node1", "-max-node-pressure", "NaN"},
			err: "-max-node-pressure must be at least 0"},
		{name: "no tick", args: []string{"-node", "node1", "-tick", "0"}, err: "-tick must be above 0"},
		{name: "neither kubeconfig nor cluster", args: []string{"-node", "node1"}, err: "in-cluster"},
		{name: "no kubeconfig", args: []string{"-node", "node1", "-kubeconfig", "missing"}, err: "missing"},
		{name: "contradicting kubeconfig", args: []string{"-node", "node1", "-kubeconfig",
			kubeconfig(t, "https://127.0.0.1:1", `client-certificate-data: eA==, client-key-data: eA==`)}, err: "PEM"},
		{name: "address in use", args: []string{"-node", "node1", "-kubeconfig", good, "-listen", taken.Addr().String()}, err: "in use"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			real := nodePressure
			defer func() { nodePressure = real }()
			nodePressure = func() (float64, error) {
				if tt.noPSI {
					return 0, cgroup.ErrPressure
				}
				return 0, nil
			}
			ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
			defer stop()
			stderr := &stopper{text: tt.log, stop: stop}
			err := runAgent(ctx, tt.args, nil, stderr)
			if (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) {
				t.Errorf("error = %v, want %q", err, tt.err)
			}
			for _, want := range []string{tt.log, tt.also} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("log = %s, want %q", &stderr.Buffer, want)
				}
			}
		})
	}
}

func TestServe(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	up := prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_up"})
	var ready atomic.Bool
	s := serve(l, up, ready.Load)
	defer func() { _ = s.Close() }()
	tests := []struct {
		name  string
		path  string
		ready bool
		code  int
		want  string
	}{
		{name: "metrics", path: "/metrics", code: http.StatusOK, want: "test_up 0"},
		{name: "version", path: "/metrics", code: http.StatusOK, want: `refault_build_info{`},
		{name: "cost of the agent", path: "/metrics", code: http.StatusOK, want: "go_goroutines"},
		{name: "alive", path: "/healthz", code: http.StatusOK},
		{name: "not ready yet", path: "/readyz", code: http.StatusServiceUnavailable, want: "not known yet"},
		{name: "ready", path: "/readyz", ready: true, code: http.StatusOK},
		{name: "nothing else", path: "/", code: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ready.Store(tt.ready)
			r, err := http.Get("http://" + l.Addr().String() + tt.path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Body.Close() }()
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			if r.StatusCode != tt.code || !strings.Contains(string(body), tt.want) {
				t.Errorf("%d %s, want %d and %q", r.StatusCode, body, tt.code, tt.want)
			}
		})
	}
}
