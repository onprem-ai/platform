// Telling a machine shutdown from the node's own stop. The node's service
// stops for every software update and every restart, and then its replicas
// keep running and are adopted by the next start; only when the machine
// itself shuts down does the node stop them first, for its machine-shutdown
// maintenance. systemd says which: while the machine shuts down,
// `systemctl is-system-running` answers "stopping". An answer that cannot be
// read is not a shutdown, so a node never stops its models on a guess.
package main

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// machineShutdownCheckLimit bounds the systemctl call.
const machineShutdownCheckLimit = 5 * time.Second

// machineShutdownStopLimit bounds the stop of every replica and job when the
// machine shuts down, inside systemd's default stop timeout (90 seconds).
const machineShutdownStopLimit = 60 * time.Second

// systemRunState answers `systemctl is-system-running`; it exits non-zero for
// every state but "running", so only its output is read.
type systemRunState func(ctx context.Context) (string, error)

func systemctlRunState(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, machineShutdownCheckLimit)
	defer cancel()
	output, err := exec.CommandContext(ctx, "systemctl", "is-system-running").Output()
	if len(output) == 0 && err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

// machineShuttingDown reports whether the machine shuts down now. Only Linux
// under systemd can tell; everywhere else the stop is the node's own.
func machineShuttingDown(ctx context.Context, read systemRunState) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	state, err := read(ctx)
	return err == nil && state == "stopping"
}
