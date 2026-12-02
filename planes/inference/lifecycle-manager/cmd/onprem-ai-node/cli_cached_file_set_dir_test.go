package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
)

// noRootPreparer keeps a test off the machine's own directory-preparation: a
// development machine with an inference node installed has one, and a test must
// not depend on what the machine holds.
func noRootPreparer() modelweights.RootPreparer { return nil }

func stoppedNode() cachedFileSetDirSeams {
	return cachedFileSetDirSeams{
		runningNode:  func(config.Settings) (bool, string, error) { return false, "", nil },
		rootPreparer: noRootPreparer,
	}
}

func runCachedFileSetDir(t *testing.T, settings config.Settings, seams cachedFileSetDirSeams, args ...string) (int, string, string) {
	t.Helper()
	var code int
	stdout, stderr := captureCLIOutput(t, func() {
		code = runCachedFileSetDirCommandWith(settings, args, seams)
	})
	return code, stdout, stderr
}

func TestModelDirShowsTheDefaultUnderTheDataDirectory(t *testing.T) {
	settings := wiringTestSettings(t)
	code, stdout, stderr := runCachedFileSetDir(t, settings, stoppedNode(), "get")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if strings.TrimSpace(stdout) != filepath.Join(settings.InferenceNodeDataDirectory, modelweights.DirectoryName) {
		t.Fatalf("get printed %q", stdout)
	}
}

func TestModelDirSetMovesTheEmptyDirectoryAndGetReadsItBack(t *testing.T) {
	settings := wiringTestSettings(t)
	current := filepath.Join(settings.InferenceNodeDataDirectory, modelweights.DirectoryName)
	// The node's download records with only finished downloads.
	records, err := downloadqueue.Open(filepath.Join(current, modelweights.QueueDatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	_ = records.Close()
	target := filepath.Join(t.TempDir(), "fast", "model-weights")

	code, stdout, stderr := runCachedFileSetDir(t, settings, stoppedNode(), "set", target)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, target) || !strings.Contains(stdout, current) {
		t.Fatalf("set printed %q, want both paths", stdout)
	}
	if _, statErr := os.Stat(current); !os.IsNotExist(statErr) {
		t.Fatalf("the previous directory still exists: %v", statErr)
	}
	code, stdout, _ = runCachedFileSetDir(t, settings, stoppedNode(), "get")
	if code != 0 || strings.TrimSpace(stdout) != target {
		t.Fatalf("get after set = %d %q", code, stdout)
	}
	persisted, err := openCLIStore(t, settings).CachedFileSetDirectory(context.Background())
	if err != nil || persisted != target {
		t.Fatalf("persisted = %q, %v", persisted, err)
	}
}

func TestModelDirSetRefusesWhileTheServiceRuns(t *testing.T) {
	settings := wiringTestSettings(t)
	running := cachedFileSetDirSeams{
		runningNode: func(config.Settings) (bool, string, error) {
			return true, "PID 4242, user onprem-ai", nil
		},
		rootPreparer: noRootPreparer,
	}
	code, _, stderr := runCachedFileSetDir(t, settings, running, "set", filepath.Join(t.TempDir(), "x"))
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(stderr, "PID 4242") || !strings.Contains(stderr, "Config") {
		t.Fatalf("the refusal must name the running process and the control plane path: %s", stderr)
	}
}

func TestModelDirSetRefusesWhileModelWeightsAreHeld(t *testing.T) {
	settings := wiringTestSettings(t)
	held := filepath.Join(settings.InferenceNodeDataDirectory, modelweights.DirectoryName, "onprem-ai", "org--model")
	if err := os.MkdirAll(held, 0o755); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runCachedFileSetDir(t, settings, stoppedNode(), "set", filepath.Join(t.TempDir(), "x"))
	if code != 1 || !strings.Contains(stderr, "Remove the models") {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if _, err := os.Stat(held); err != nil {
		t.Fatal("a refused change touched the held model weights")
	}
}

func TestModelDirUsageErrors(t *testing.T) {
	settings := wiringTestSettings(t)
	for _, args := range [][]string{{}, {"set"}, {"frobnicate"}, {"get", "extra"}} {
		if code, _, _ := runCachedFileSetDir(t, settings, stoppedNode(), args...); code != 2 {
			t.Fatalf("args %v exit %d, want 2", args, code)
		}
	}
}
