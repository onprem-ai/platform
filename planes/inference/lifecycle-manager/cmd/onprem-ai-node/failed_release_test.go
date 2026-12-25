package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// TestAStopThatHangsEndsTheProcess: a part that does not stop must not keep the old
// release alive after the switch.
func TestAStopThatHangsEndsTheProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exited := make(chan int, 1)
		exitWhenTheStopHangs(slog.New(slog.DiscardHandler), restartStopLimit, func(code int) { exited <- code })
		time.Sleep(restartStopLimit - time.Second)
		synctest.Wait()
		if len(exited) != 0 {
			t.Fatal("the process ended while its stop still had time")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(exited) != 1 {
			t.Fatal("the process did not end")
		}
	})
}

func TestACrashingReleaseEndsItsStartOnceRolledBack(t *testing.T) {
	installRoot := t.TempDir()
	for _, release := range []string{"3.1.0", "3.2.0"} {
		if err := os.MkdirAll(filepath.Join(installRoot, release), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(installRoot, "3.1.0"), filepath.Join(installRoot, "current")); err != nil {
		t.Fatal(err)
	}
	target, err := version.ParseReleaseVersion("3.2.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := (&updater.Executor{InstallRoot: installRoot}).Switch(target); err != nil {
		t.Fatal(err)
	}
	for start := 1; start < updater.MaximumUnprovenStarts; start++ {
		if err := rollBackCrashingRelease(installRoot); err != nil {
			t.Fatalf("start %d ended: %v", start, err)
		}
	}
	err = rollBackCrashingRelease(installRoot)
	if err == nil || !strings.Contains(err.Error(), "3.2.0") || !strings.Contains(err.Error(), "goes back to 3.1.0") {
		t.Fatalf("the last start = %v, want it ended with both releases named", err)
	}
	if err := rollBackCrashingRelease(installRoot); err != nil {
		t.Fatalf("the previous release's start ended: %v", err)
	}
}
