//go:build !windows

// The restart-by-exit seam, the POSIX half: the updater's Restart callback
// delivers SIGTERM to this process, and the main loop's signal handling
// shuts the node down so its supervisor restarts it into the new version.
package main

import (
	"log/slog"
	"os"
	"syscall"
)

func terminateSelfForRestart(logger *slog.Logger) {
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		logger.Error("could not trigger the restart shutdown", "error", err.Error())
	}
}
