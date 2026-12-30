package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		code           int
		stdout, stderr string
	}{
		{name: "no command", code: 2, stderr: "refault measure"},
		{name: "unknown command", args: []string{"guess"}, code: 2, stderr: "refault measure"},
		{name: "version", args: []string{"version"}, stdout: "dev\n"},
		{name: "help", args: []string{"measure", "-h"}, stderr: "-horizon"},
		{name: "wrong flag", args: []string{"measure", "-depth", "3"}, code: 2, stderr: "-depth"},
		{name: "failure", args: []string{"measure", t.TempDir()}, code: 1, stderr: "refault: not a cgroup v2 directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), tt.args, &stdout, &stderr); code != tt.code {
				t.Errorf("exit code = %d, want %d", code, tt.code)
			}
			if stdout.String() != tt.stdout || !strings.Contains(stderr.String(), tt.stderr) {
				t.Errorf("stdout %q, stderr %q; want %q and %q", &stdout, &stderr, tt.stdout, tt.stderr)
			}
		})
	}
}

func TestParse(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want int
		err  error
	}{
		{name: "flags and arguments", args: []string{"-horizon", "5s", "dir"}, want: 1},
		{name: "too few arguments", want: 1, err: errUsage},
		{name: "too many arguments", args: []string{"dir"}, err: errUsage},
		{name: "wrong value", args: []string{"-horizon", "soon"}, err: errUsage},
		{name: "help", args: []string{"-h"}, err: flag.ErrHelp},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			cfg, _, _ := meterFlags(fs)
			if err := parse(fs, tt.args, new(bytes.Buffer), tt.want); !errors.Is(err, tt.err) {
				t.Errorf("error = %v, want %v", err, tt.err)
			}
			if tt.err == nil && cfg.Horizon.String() != "5s" {
				t.Errorf("horizon = %s", cfg.Horizon)
			}
		})
	}
}
