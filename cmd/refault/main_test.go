package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const mainEnv = "REFAULT_TEST_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(mainEnv) != "" {
		main()
	}
	os.Exit(m.Run())
}

func TestCommand(t *testing.T) {
	defer func(args []string, f func(int)) { os.Args, exit = args, f }(os.Args, exit)
	tests := []struct {
		name string
		args []string
		want int
	}{
		{name: "success", args: []string{"refault", "version"}},
		{name: "usage", args: []string{"refault"}, want: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := -1
			os.Args, exit = tt.args, func(code int) { got = code }
			if main(); got != tt.want {
				t.Errorf("exit code = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestClientLog runs the agent as a process of its own, because the Kubernetes client's logger is global.
func TestClientLog(t *testing.T) {
	tests := []struct {
		name   string
		code   int
		answer string // of the cluster
		want   string
	}{
		{name: "no permission", code: http.StatusForbidden,
			answer: `{"kind": "Status", "apiVersion": "v1", "status": "Failure", "message": "pods is forbidden", "reason": "Forbidden", "code": 403}`,
			want:   "pods is forbidden"},
		{name: "broken cluster", code: http.StatusInternalServerError, want: "an error on the server"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.code)
				_, _ = io.WriteString(w, tt.answer)
			}))
			defer s.Close()
			kubeconfig := filepath.Join(t.TempDir(), "config")
			content := fmt.Sprintf(`{clusters: [{name: test, cluster: {server: "%s"}}], contexts: [{name: test, context: {cluster: test}}], `+
				`current-context: test}`, s.URL)
			if err := os.WriteFile(kubeconfig, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "agent", "-node", "node1", "-kubeconfig", kubeconfig,
				"-listen", "127.0.0.1:0", "-without-pressure")
			cmd.Env = append(os.Environ(), mainEnv+"=1")
			stderr, err := cmd.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() }).Stop()
			found := false
			for lines := bufio.NewScanner(stderr); lines.Scan(); {
				var line struct{ Level, Err string }
				if err := json.Unmarshal(lines.Bytes(), &line); err != nil {
					t.Errorf("%v: %s", err, lines.Text())
				}
				if !found && line.Level == "ERROR" && strings.Contains(line.Err, tt.want) {
					found = true
					_ = cmd.Process.Signal(syscall.SIGTERM)
				}
			}
			if err := cmd.Wait(); err != nil || !found {
				t.Errorf("found %q = %v, exit = %v", tt.want, found, err)
			}
		})
	}
}
