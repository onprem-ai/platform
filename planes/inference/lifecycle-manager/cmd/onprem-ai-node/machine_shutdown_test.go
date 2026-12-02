package main

import (
	"context"
	"errors"
	"runtime"
	"testing"
)

func TestOnlyStoppingIsAMachineShutdown(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux under systemd tells a machine shutdown apart")
	}
	cases := map[string]bool{"stopping": true, "running": false, "degraded": false, "starting": false, "": false}
	for answer, want := range cases {
		got := machineShuttingDown(context.Background(), func(context.Context) (string, error) { return answer, nil })
		if got != want {
			t.Errorf("%q read as a shutdown = %v, want %v", answer, got, want)
		}
	}
	unreadable := machineShuttingDown(context.Background(), func(context.Context) (string, error) {
		return "", errors.New("___probe___ systemctl not found")
	})
	if unreadable {
		t.Error("an unreadable answer was read as a shutdown")
	}
}
