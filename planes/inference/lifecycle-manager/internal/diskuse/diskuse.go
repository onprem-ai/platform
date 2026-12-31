// Package diskuse measures what the inference node's container engine, its
// own console logs and its data directory hold on disk, by type, for the
// snapshot the control plane
// reads. The engine computes its sizes on every call, which takes long on a
// large store, so the node measures every 10 minutes and the snapshot carries
// the latest measurement.
package diskuse

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// interval is how often the node measures.
	interval = 10 * time.Minute
	// measureTimeout bounds one measurement: the engine's sizes of a store of
	// thousands of images take minutes, never this long on a working engine.
	measureTimeout = 5 * time.Minute
	// unreadableCode names a type the node could not measure.
	unreadableCode = "inference-node-disk-use-unreadable"
)

// Engine is the container engine the node measures; nil on a node without one.
type Engine interface {
	DiskUsage(ctx context.Context) (containers.EngineDiskUsage, error)
	DaemonFacts(ctx context.Context) (containers.DaemonFacts, error)
}

// Measurement is one measurement: one entry per type, and the engine's images
// (nil when the engine could not be read or the node has none).
type Measurement struct {
	MeasuredAt time.Time
	Uses       []*platformv1.DiskUse
	Images     []containers.EngineImageUsage
}

// Sampler measures and keeps the latest measurement.
type Sampler struct {
	engine                 Engine
	consoleLogDirectory    string
	dataDirectory          string
	cachedFileSetDirectory func() string
	deviceOf               func(path string) (string, error)
	now                    func() time.Time
	logger                 *slog.Logger
	recordFailure          func(ctx context.Context, failure errorreports.ReconciliationFailure) string
	countOccurrence        func(errorReportID string)

	mu     sync.Mutex
	latest *Measurement
	// streakReportIDs is the error report of each source's failures in a
	// row (the engine, the console logs); a source that measures again
	// without failure has none.
	streakReportIDs map[string]string
}

// The sources a measurement reads, each with its own streak of failures.
const (
	sourceEngine      = "container engine"
	sourceConsoleLogs = "console logs"
	sourceData        = "data directory"
)

// Dependencies are what the sampler measures with. Engine nil: the node has
// no container engine and reports only its console logs.
type Dependencies struct {
	Engine              Engine
	ConsoleLogDirectory string
	// DataDirectory is the node's data directory; its cached filesets and
	// console logs are left out of it, as types of their own.
	DataDirectory string
	// CachedFileSetDirectory answers where the cached filesets are now: the
	// operator may move them, into the data directory or out of it.
	CachedFileSetDirectory func() string
	DeviceOf               func(path string) (string, error)
	Logger                 *slog.Logger
	Now                    func() time.Time
	RecordFailure          func(ctx context.Context, failure errorreports.ReconciliationFailure) string
	CountOccurrence        func(errorReportID string)
}

// New builds a sampler; it measures nothing until Run or measure.
func New(deps Dependencies) *Sampler {
	sampler := &Sampler{
		engine:                 deps.Engine,
		consoleLogDirectory:    deps.ConsoleLogDirectory,
		dataDirectory:          deps.DataDirectory,
		cachedFileSetDirectory: deps.CachedFileSetDirectory,
		deviceOf:               deps.DeviceOf,
		now:                    deps.Now,
		logger:                 deps.Logger,
		recordFailure:          deps.RecordFailure,
		countOccurrence:        deps.CountOccurrence,
		streakReportIDs:        map[string]string{},
	}
	if sampler.now == nil {
		sampler.now = time.Now
	}
	if sampler.logger == nil {
		sampler.logger = slog.New(slog.DiscardHandler)
	}
	if sampler.recordFailure == nil {
		sampler.recordFailure = errorreports.RecordReconciliationFailure
	}
	if sampler.countOccurrence == nil {
		sampler.countOccurrence = errorreports.CountErrorReportOccurrence
	}
	return sampler
}

// Run measures at once and then every interval until ctx ends.
func (s *Sampler) Run(ctx context.Context) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s.measure(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Latest is the newest measurement; nil before the first one ends.
func (s *Sampler) Latest() *Measurement {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latest
}

// measure measures once and keeps the result as the latest. A failed
// source carries the id of its streak's error report on its types.
func (s *Sampler) measure(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, measureTimeout)
	defer cancel()
	measuredAt := s.now().UTC()
	measurement := &Measurement{MeasuredAt: measuredAt}

	if s.engine != nil {
		uses, images, err := s.measureEngine(ctx, measuredAt)
		measurement.Images = images
		s.attachStreakReport(ctx, sourceEngine, err, uses)
		measurement.Uses = append(measurement.Uses, uses...)
	}
	consoleLogs, err := s.measureDirectory(measuredAt, platformv1.DiskUseType_DISK_USE_TYPE_CONSOLE_LOGS,
		"Console log", s.consoleLogDirectory, nil)
	s.attachStreakReport(ctx, sourceConsoleLogs, err, []*platformv1.DiskUse{consoleLogs})
	measurement.Uses = append(measurement.Uses, consoleLogs)
	if s.dataDirectory != "" {
		skipped := []string{s.consoleLogDirectory}
		if s.cachedFileSetDirectory != nil {
			skipped = append(skipped, s.cachedFileSetDirectory())
		}
		data, err := s.measureDirectory(measuredAt, platformv1.DiskUseType_DISK_USE_TYPE_INFERENCE_NODE_DATA,
			"Inference node data", s.dataDirectory, skipped)
		s.attachStreakReport(ctx, sourceData, err, []*platformv1.DiskUse{data})
		measurement.Uses = append(measurement.Uses, data)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return // the node is stopping; the half measurement is not kept
	}
	s.mu.Lock()
	s.latest = measurement
	s.mu.Unlock()
}

func (s *Sampler) measureEngine(ctx context.Context, measuredAt time.Time) ([]*platformv1.DiskUse, []containers.EngineImageUsage, error) {
	engineTypes := []platformv1.DiskUseType{
		platformv1.DiskUseType_DISK_USE_TYPE_CONTAINER_IMAGES,
		platformv1.DiskUseType_DISK_USE_TYPE_CONTAINERS,
		platformv1.DiskUseType_DISK_USE_TYPE_CONTAINER_VOLUMES,
		platformv1.DiskUseType_DISK_USE_TYPE_CONTAINER_BUILD_CACHE,
	}
	device := ""
	if facts, err := s.engine.DaemonFacts(ctx); err == nil && facts.DataRootDirectory != "" && s.deviceOf != nil &&
		!strings.Contains(facts.StorageDriverType, "containerd") {
		// The engine's stores live under its data root, except with Docker's
		// containerd image store, which keeps images and container layers in
		// containerd's own folder: there, and when the trace fails, the
		// device stays empty, which the contract reads as not traced.
		device, _ = s.deviceOf(facts.DataRootDirectory)
	}
	usage, err := s.engine.DiskUsage(ctx)
	if err != nil {
		reason := fmt.Sprintf("Container disk use not measured.\n"+
			"Cause: the container engine did not answer what its images, containers, volumes and build cache hold (GET /system/df): %s\n"+
			"Fix: none needed if it passes; the inference node measures again within %s.", err.Error(), interval)
		uses := make([]*platformv1.DiskUse, 0, len(engineTypes))
		for _, useType := range engineTypes {
			uses = append(uses, &platformv1.DiskUse{
				Type:       useType,
				Device:     device,
				MeasuredAt: timestamppb.New(measuredAt),
				Error:      &platformv1.ErrorDetail{Code: unreadableCode, Message: reason, Retryable: true},
			})
		}
		return uses, nil, errors.New(reason)
	}
	stores := map[platformv1.DiskUseType]containers.EngineStoreUsage{
		platformv1.DiskUseType_DISK_USE_TYPE_CONTAINER_IMAGES:      usage.ImageStore,
		platformv1.DiskUseType_DISK_USE_TYPE_CONTAINERS:            usage.Containers,
		platformv1.DiskUseType_DISK_USE_TYPE_CONTAINER_VOLUMES:     usage.Volumes,
		platformv1.DiskUseType_DISK_USE_TYPE_CONTAINER_BUILD_CACHE: usage.BuildCache,
	}
	uses := make([]*platformv1.DiskUse, 0, len(engineTypes))
	for _, useType := range engineTypes {
		store := stores[useType]
		uses = append(uses, &platformv1.DiskUse{
			Type:             useType,
			Device:           device,
			SizeBytes:        uint64(store.SizeBytes),        //nolint:gosec // non-negative: measured() drops the engine's -1
			ReclaimableBytes: uint64(store.ReclaimableBytes), //nolint:gosec // non-negative, at most SizeBytes
			MeasuredAt:       timestamppb.New(measuredAt),
		})
	}
	return uses, usage.Images, nil
}

// measureDirectory adds up the files under root, leaving out the folders in
// skipped (each a type of its own).
func (s *Sampler) measureDirectory(measuredAt time.Time, useType platformv1.DiskUseType, what, root string, skipped []string) (*platformv1.DiskUse, error) {
	use := &platformv1.DiskUse{
		Type:       useType,
		MeasuredAt: timestamppb.New(measuredAt),
	}
	if s.deviceOf != nil {
		use.Device, _ = s.deviceOf(root)
	}
	left := map[string]bool{}
	for _, each := range skipped {
		if each != "" {
			left[filepath.Clean(each)] = true
		}
	}
	var total int64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		// A file removed during the walk (a log the retention sweep took) is
		// simply gone; only the folder itself missing means nothing was
		// written yet.
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && path != root {
				return nil
			}
			return err
		}
		if entry.IsDir() && path != root && left[filepath.Clean(path)] {
			return filepath.SkipDir
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		// Nothing was written there yet.
		return use, nil
	}
	if err != nil {
		reason := fmt.Sprintf("%s disk use not measured.\n"+
			"Cause: the inference node could not read %s: %s\n"+
			"Fix: check that the folder is readable by the inference node's service; it measures again within %s.",
			what, root, err.Error(), interval)
		use.Error = &platformv1.ErrorDetail{Code: unreadableCode, Message: reason, Retryable: true}
		return use, errors.New(reason)
	}
	use.SizeBytes = uint64(total) //nolint:gosec // a sum of file sizes, never negative
	return use, nil
}

// attachStreakReport writes one error report for a source's streak of
// failed measurements, counts every later failure of the streak on it, and
// puts its id on the failed types; a measurement of the source without
// failure ends the streak.
func (s *Sampler) attachStreakReport(ctx context.Context, source string, failure error, uses []*platformv1.DiskUse) {
	s.mu.Lock()
	reportID := s.streakReportIDs[source]
	if failure == nil {
		delete(s.streakReportIDs, source)
	}
	s.mu.Unlock()
	if failure == nil {
		return
	}
	s.logger.Error("could not measure what this inference node holds on disk",
		"source", source, "error", failure.Error())
	if reportID != "" {
		s.countOccurrence(reportID)
	} else {
		reportID = s.recordFailure(context.WithoutCancel(ctx), errorreports.ReconciliationFailure{
			Domain:    "disk-use",
			Operation: "measure " + source,
			Error: errorreports.ErrorDetail{
				Code:      unreadableCode,
				Message:   failure.Error(),
				Retryable: true,
			},
		})
		s.mu.Lock()
		s.streakReportIDs[source] = reportID
		s.mu.Unlock()
	}
	if reportID == "" {
		return // no error report writer: nothing to point at
	}
	for _, use := range uses {
		if use.GetError() == nil {
			continue
		}
		if use.Error.Context == nil {
			use.Error.Context = map[string]string{}
		}
		use.Error.Context["error_report_id"] = reportID
	}
}
