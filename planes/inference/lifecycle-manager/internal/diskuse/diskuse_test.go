package diskuse

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
)

type fakeEngine struct {
	usage containers.EngineDiskUsage
	err   error
}

func (f *fakeEngine) DiskUsage(context.Context) (containers.EngineDiskUsage, error) {
	return f.usage, f.err
}

func (f *fakeEngine) DaemonFacts(context.Context) (containers.DaemonFacts, error) {
	return containers.DaemonFacts{DataRootDirectory: "/var/lib/docker"}, nil
}

type reports struct {
	written     []errorreports.ReconciliationFailure
	occurrences []string
}

func newSampler(t *testing.T, engine Engine, consoleLogs string, recorded *reports) *Sampler {
	t.Helper()
	return New(Dependencies{
		Engine:              engine,
		ConsoleLogDirectory: consoleLogs,
		DeviceOf: func(path string) (string, error) {
			if path == "/var/lib/docker" {
				return "/dev/nvme0n1p2", nil
			}
			return "/dev/nvme0n1p3", nil
		},
		Now: func() time.Time { return time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC) },
		RecordFailure: func(_ context.Context, failure errorreports.ReconciliationFailure) string {
			recorded.written = append(recorded.written, failure)
			return "report-1"
		},
		CountOccurrence: func(id string) { recorded.occurrences = append(recorded.occurrences, id) },
	})
}

func usesByType(measurement *Measurement) map[platformv1.DiskUseType]*platformv1.DiskUse {
	byType := map[platformv1.DiskUseType]*platformv1.DiskUse{}
	for _, use := range measurement.Uses {
		byType[use.GetType()] = use
	}
	return byType
}

// TestEveryTypeIsMeasuredOnItsFilesystem: the engine's types on the engine's
// data root, the console logs on their folder, each with its own sizes.
func TestEveryTypeIsMeasuredOnItsFilesystem(t *testing.T) {
	consoleLogs := t.TempDir()
	if err := os.WriteFile(filepath.Join(consoleLogs, "replica-1-stdout.log"), []byte(strings.Repeat("x", 300)), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := &fakeEngine{usage: containers.EngineDiskUsage{
		ImageStore: containers.EngineStoreUsage{SizeBytes: 1000, ReclaimableBytes: 300},
		Containers: containers.EngineStoreUsage{SizeBytes: 70, ReclaimableBytes: 20},
		Images:     []containers.EngineImageUsage{{ImageID: "sha256:a"}},
	}}
	recorded := &reports{}
	sampler := newSampler(t, engine, consoleLogs, recorded)
	sampler.measure(context.Background())

	latest := sampler.Latest()
	byType := usesByType(latest)
	if len(byType) != 5 || len(latest.Images) != 1 {
		t.Fatalf("measured %d types and %d images, want 5 and 1", len(byType), len(latest.Images))
	}
	images := byType[platformv1.DiskUseType_DISK_USE_TYPE_CONTAINER_IMAGES]
	if images.GetSizeBytes() != 1000 || images.GetReclaimableBytes() != 300 || images.GetDevice() != "/dev/nvme0n1p2" {
		t.Fatalf("images = %v", images)
	}
	logs := byType[platformv1.DiskUseType_DISK_USE_TYPE_CONSOLE_LOGS]
	if logs.GetSizeBytes() != 300 || logs.GetReclaimableBytes() != 0 || logs.GetDevice() != "/dev/nvme0n1p3" {
		t.Fatalf("console logs = %v", logs)
	}
	if len(recorded.written) != 0 {
		t.Fatalf("a measurement without failure wrote %v", recorded.written)
	}
}

// TestAFailingEngineWritesOneReportPerStreak: the engine's types carry the
// reason, never zero sizes as if measured; the first failure writes a report,
// each repeat counts on it, and a measurement that works ends the streak.
func TestAFailingEngineWritesOneReportPerStreak(t *testing.T) {
	engine := &fakeEngine{err: errors.New("Docker API GET /system/df failed: context deadline exceeded")}
	recorded := &reports{}
	sampler := newSampler(t, engine, t.TempDir(), recorded)

	sampler.measure(context.Background())
	sampler.measure(context.Background())
	containersUse := usesByType(sampler.Latest())[platformv1.DiskUseType_DISK_USE_TYPE_CONTAINERS]
	if containersUse.GetError() == nil || !strings.Contains(containersUse.GetError().GetMessage(), "context deadline exceeded") {
		t.Fatalf("containers = %v, want the engine's reason", containersUse)
	}
	if containersUse.GetError().GetContext()["error_report_id"] != "report-1" {
		t.Fatalf("containers' error = %v, want the streak's error report id", containersUse.GetError())
	}
	if len(recorded.written) != 1 || len(recorded.occurrences) != 1 {
		t.Fatalf("reports written %d, repeats %d; want 1 and 1", len(recorded.written), len(recorded.occurrences))
	}

	engine.err = nil
	sampler.measure(context.Background())
	engine.err = errors.New("failed again")
	sampler.measure(context.Background())
	if len(recorded.written) != 2 {
		t.Fatalf("a failure after a working measurement wrote %d reports in all, want a second one", len(recorded.written))
	}
}

// TestANodeWithoutAnEngineMeasuresItsConsoleLogs: a direct-process node and a
// node that has written no console log yet.
func TestANodeWithoutAnEngineMeasuresItsConsoleLogs(t *testing.T) {
	recorded := &reports{}
	sampler := newSampler(t, nil, filepath.Join(t.TempDir(), "not-yet-written"), recorded)
	sampler.measure(context.Background())
	latest := sampler.Latest()
	if len(latest.Uses) != 1 || latest.Uses[0].GetType() != platformv1.DiskUseType_DISK_USE_TYPE_CONSOLE_LOGS ||
		latest.Uses[0].GetSizeBytes() != 0 || latest.Uses[0].GetError() != nil {
		t.Fatalf("uses = %v, want console logs of 0 bytes", latest.Uses)
	}
	if len(recorded.written) != 0 {
		t.Fatalf("a missing console log folder wrote %v", recorded.written)
	}
}

// TestEachSourceKeepsItsOwnStreak: a console log failure during an engine
// streak writes its own report, never a count on the engine's.
func TestEachSourceKeepsItsOwnStreak(t *testing.T) {
	engine := &fakeEngine{err: errors.New("engine down")}
	recorded := &reports{}
	notAFolder := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notAFolder, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sampler := newSampler(t, engine, filepath.Join(notAFolder, "logs"), recorded)
	sampler.measure(context.Background())
	if len(recorded.written) != 2 || len(recorded.occurrences) != 0 {
		t.Fatalf("reports written %v, repeats %v; want one per source", recorded.written, recorded.occurrences)
	}
}

// TestTheDataDirectoryLeavesOutTheTypesOfTheirOwn: the node's data directory
// counts its database and other files once; the cached filesets and console
// logs inside it are types of their own and stay out of it.
func TestTheDataDirectoryLeavesOutTheTypesOfTheirOwn(t *testing.T) {
	data := t.TempDir()
	consoleLogs := filepath.Join(data, "console-logs")
	cachedFileSets := filepath.Join(data, "cached-file-sets")
	for path, size := range map[string]int{
		filepath.Join(data, "inference-node.sqlite"):           100,
		filepath.Join(data, "error-reports", "report.tar"):     20,
		filepath.Join(consoleLogs, "replica.log"):              7,
		filepath.Join(cachedFileSets, "org--Model", "weights"): 5000,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	recorded := &reports{}
	sampler := New(Dependencies{
		ConsoleLogDirectory:    consoleLogs,
		DataDirectory:          data,
		CachedFileSetDirectory: func() string { return cachedFileSets },
		Now:                    func() time.Time { return time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC) },
		RecordFailure: func(_ context.Context, failure errorreports.ReconciliationFailure) string {
			recorded.written = append(recorded.written, failure)
			return "report-1"
		},
	})
	sampler.measure(context.Background())
	byType := usesByType(sampler.Latest())
	if got := byType[platformv1.DiskUseType_DISK_USE_TYPE_INFERENCE_NODE_DATA].GetSizeBytes(); got != 120 {
		t.Fatalf("data directory = %d bytes, want 120 (database and error report only)", got)
	}
	if got := byType[platformv1.DiskUseType_DISK_USE_TYPE_CONSOLE_LOGS].GetSizeBytes(); got != 7 {
		t.Fatalf("console logs = %d bytes, want 7", got)
	}
	if len(recorded.written) != 0 {
		t.Fatalf("a readable data directory wrote %v", recorded.written)
	}
}
