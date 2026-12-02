package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
)

// TestTheStartUpCheckReportsAnUnwritableCacheAsTheUpdateReason: a cache
// directory the node cannot write lets the node start, writes one
// expected-class error report naming the directory, and becomes the reason
// a software update cannot run, with the path and the fix; a writable
// machine reports no reason.
func TestTheStartUpCheckReportsAnUnwritableCacheAsTheUpdateReason(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only directory anyway")
	}
	node := newWiredNode(t)
	root := t.TempDir()
	settings := config.Settings{
		InferenceNodeDataDirectory:  filepath.Join(root, "data"),
		InferenceNodeCacheDirectory: filepath.Join(root, "cache"),
	}
	if err := checkDataDirectory(settings); err != nil {
		t.Fatalf("a writable data directory refused the start: %v", err)
	}
	if reason := checkNodeDirectories(settings, filepath.Join(root, "versions")).softwareUpdateUnavailableReason(); reason != "" {
		t.Fatalf("a writable machine reports %q", reason)
	}
	cache := filepath.Join(settings.InferenceNodeCacheDirectory, "distribution-cache")
	if err := os.Chmod(cache, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cache, 0o700) })

	check := checkNodeDirectories(settings, "")
	reason := check.softwareUpdateUnavailableReason()
	for _, want := range []string{"update cache " + cache, "mode 0500", "sudo chown -R ", "restart the inference node service"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("the update reason lacks %q:\n%s", want, reason)
		}
	}
	for _, internal := range []string{"lifecycle manager", "management stream", "reconciler"} {
		if strings.Contains(reason, internal) {
			t.Fatalf("the operator text names %q:\n%s", internal, reason)
		}
	}
	check.report(context.Background(), slog.New(slog.DiscardHandler))
	node.wiring.writer.Drain(context.Background(), errorreports.ShutdownDrainTimeout)
	rows, err := node.store.ListErrorReports(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Report.Error.Code != errorreports.CodeDirectoryNotWritable || !rows[0].Report.Error.Retryable ||
		rows[0].Report.Error.Message != check.findings[0].Message || rows[0].Report.InvolvedObjectIDs["directory"] != cache {
		t.Fatalf("error reports = %+v, want one expected-class report naming the cache", rows)
	}
}

// TestADataDirectoryTheNodeCannotWriteStopsTheStartWithTheFix: nothing works
// without the database, so the start stops with the reason.
func TestADataDirectoryTheNodeCannotWriteStopsTheStartWithTheFix(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only directory anyway")
	}
	data := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(data, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(data, 0o700) })
	err := checkDataDirectory(config.Settings{InferenceNodeDataDirectory: data})
	if err == nil || !strings.Contains(err.Error(), "data directory "+data) || !strings.Contains(err.Error(), "sudo chown -R") {
		t.Fatalf("checkDataDirectory() = %v", err)
	}
}
