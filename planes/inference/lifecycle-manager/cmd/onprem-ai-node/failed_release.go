package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
)

// rollBackCrashingRelease counts this start of a release an update switched to and
// answers an error once the release was rolled back: the process ends, and the
// service manager starts the previous release. A count that failed never stops the
// start; it is said on stderr, which the service's log keeps, because nothing else
// exists yet.
func rollBackCrashingRelease(installRoot string) error {
	if installRoot == "" {
		return nil
	}
	from, to, err := updater.RollBackCrashingRelease(installRoot)
	if err != nil {
		fmt.Fprintf(os.Stderr, "could not check whether the updated release keeps crashing; the start goes on: %v\n", err)
	}
	if from.IsZero() {
		return nil
	}
	return fmt.Errorf("release %s started %d times after its software update without becoming healthy; "+
		"this inference node goes back to %s and starts again",
		from.Exact(), updater.MaximumUnprovenStarts, to.Exact())
}

// restoreAfterFailedRelease restores the database the failed release migrated,
// when this process took over from one. It answers that release and whether the
// database was restored. The rollback's notice went with the replaced database, so
// it is due again.
func restoreAfterFailedRelease(ctx context.Context, installRoot, databasePath string) (string, bool, error) {
	failed, err := updater.FailedRelease(installRoot)
	if err != nil || failed.IsZero() {
		return "", false, err
	}
	restored, err := state.RestoreFromNewerRelease(ctx, databasePath)
	if restored {
		err = errors.Join(err, updater.MarkRollbackNoticeDue(installRoot))
	}
	return failed.Exact(), restored, err
}

// restartStopLimit bounds the stop that ends in the switched-to release. The
// process ends itself, so the service manager's stop timeout does not apply; each
// part that may take long (jobs, a machine shutdown) bounds itself well below it.
const restartStopLimit = 3 * time.Minute

// exitWhenTheStopHangs ends the process when its graceful stop did not: the
// service manager then starts the switched-to release, and what was left open is
// what a power loss leaves, which every start handles.
func exitWhenTheStopHangs(logger *slog.Logger, limit time.Duration, exit func(code int)) {
	time.AfterFunc(limit, func() {
		logger.Error("the inference node did not stop in time for its software update; it exits now, and its service starts the new release",
			"limit", limit.String())
		exit(1)
	})
}
