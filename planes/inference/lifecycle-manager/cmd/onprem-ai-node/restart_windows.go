//go:build windows

// The restart-by-exit seam, the Windows half: POSIX signals do not exist
// here, so the restart is the exit itself — the service's supervisor
// (the Windows service control manager or a task) restarts a process that
// exits, and the nonzero exit says "restart me" rather than "I finished".
package main

import (
	"log/slog"
	"os"
)

func terminateSelfForRestart(logger *slog.Logger) {
	logger.Info("restarting for a software update: this process exits and its supervisor starts the new version")
	os.Exit(1)
}
