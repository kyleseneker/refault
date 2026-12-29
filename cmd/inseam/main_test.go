package main

import (
	"os"
	"testing"
)

func TestCommand(t *testing.T) {
	defer func(args []string, f func(int)) { os.Args, exit = args, f }(os.Args, exit)
	tests := []struct {
		name string
		args []string
		want int
	}{
		{name: "success", args: []string{"inseam", "version"}},
		{name: "usage", args: []string{"inseam"}, want: 2},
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
