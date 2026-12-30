// Package diskuse measures what the inference node's container engine and its
// own console logs hold on disk, by type, for the snapshot the control plane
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
	"sync"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// Interval is how often the node measures.
	Interval = 10 * time.Minute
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
	engine              Engine
	consoleLogDirectory string
	deviceOf            func(path string) (string, error)
	now                 func() time.Time
	logger              *slog.Logger
	recordFailure       func(ctx context.Context, failure errorreports.ReconciliationFailure) string
	countOccurrence     func(errorReportID string)

	mu     sync.Mutex
	latest *Measurement
	// streakReportID is the error report of the failures in a row; empty
	// while measurements succeed.
	streakReportID string
}

// Dependencies are what the sampler measures with. Engine nil: the node has
// no container engine and reports only its console logs.
type Dependencies struct {
	Engine              Engine
	ConsoleLogDirectory string
	DeviceOf            func(path string) (string, error)
	Logger              *slog.Logger
	Now                 func() time.Time
	RecordFailure       func(ctx context.Context, failure errorreports.ReconciliationFailure) string
	CountOccurrence     func(errorReportID string)
}

// New builds a sampler; it measures nothing until Run or Measure.
func New(deps Dependencies) *Sampler {
	sampler := &Sampler{
		engine:              deps.Engine,
		consoleLogDirectory: deps.ConsoleLogDirectory,
		deviceOf:            deps.DeviceOf,
		now:                 deps.Now,
		logger:              deps.Logger,
		recordFailure:       deps.RecordFailure,
		countOccurrence:     deps.CountOccurrence,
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

// Run measures at once and then every Interval until ctx ends.
func (s *Sampler) Run(ctx context.Context) {
	ticker := time.NewTicker(Interval)
	defer ticker.Stop()
	for {
		s.Measure(ctx)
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

// Measure measures once and keeps the result as the latest.
func (s *Sampler) Measure(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, measureTimeout)
	defer cancel()
	measuredAt := s.now().UTC()
	measurement := &Measurement{MeasuredAt: measuredAt}
	var failures []string

	if s.engine != nil {
		uses, images, err := s.measureEngine(ctx, measuredAt)
		measurement.Uses = append(measurement.Uses, uses...)
		measurement.Images = images
		if err != nil {
			failures = append(failures, err.Error())
		}
	}
	consoleLogs, err := s.measureConsoleLogs(measuredAt)
	measurement.Uses = append(measurement.Uses, consoleLogs)
	if err != nil {
		failures = append(failures, err.Error())
	}
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		return // the node is stopping; the half measurement is not kept
	}
	s.mu.Lock()
	s.latest = measurement
	s.mu.Unlock()
	s.reportStreak(ctx, failures)
}

func (s *Sampler) measureEngine(ctx context.Context, measuredAt time.Time) ([]*platformv1.DiskUse, []containers.EngineImageUsage, error) {
	engineTypes := []platformv1.DiskUseType{
		platformv1.DiskUseType_DISK_USE_TYPE_CONTAINER_IMAGES,
		platformv1.DiskUseType_DISK_USE_TYPE_CONTAINERS,
		platformv1.DiskUseType_DISK_USE_TYPE_CONTAINER_VOLUMES,
		platformv1.DiskUseType_DISK_USE_TYPE_CONTAINER_BUILD_CACHE,
	}
	device := ""
	if facts, err := s.engine.DaemonFacts(ctx); err == nil && facts.DataRootDirectory != "" && s.deviceOf != nil {
		// The engine's stores live under its data root; a failed trace leaves
		// the device empty, which the contract reads as not traced.
		device, _ = s.deviceOf(facts.DataRootDirectory)
	}
	usage, err := s.engine.DiskUsage(ctx)
	if err != nil {
		reason := fmt.Sprintf("Container disk use not measured.\n"+
			"Cause: the container engine did not answer what its images, containers, volumes and build cache hold (GET /system/df): %s\n"+
			"Fix: none needed if it passes; the inference node measures again within %s.", err.Error(), Interval)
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

func (s *Sampler) measureConsoleLogs(measuredAt time.Time) (*platformv1.DiskUse, error) {
	use := &platformv1.DiskUse{
		Type:       platformv1.DiskUseType_DISK_USE_TYPE_CONSOLE_LOGS,
		MeasuredAt: timestamppb.New(measuredAt),
	}
	if s.deviceOf != nil {
		use.Device, _ = s.deviceOf(s.consoleLogDirectory)
	}
	var total int64
	err := filepath.WalkDir(s.consoleLogDirectory, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		// No replica has written a console log yet.
		return use, nil
	}
	if err != nil {
		reason := fmt.Sprintf("Console log disk use not measured.\n"+
			"Cause: the inference node could not read %s: %s\n"+
			"Fix: check that the folder is readable by the inference node's service; it measures again within %s.",
			s.consoleLogDirectory, err.Error(), Interval)
		use.Error = &platformv1.ErrorDetail{Code: unreadableCode, Message: reason, Retryable: true}
		return use, errors.New(reason)
	}
	use.SizeBytes = uint64(total) //nolint:gosec // a sum of file sizes, never negative
	return use, nil
}

// reportStreak writes one error report for a streak of failed measurements
// and counts every later failure of the streak on it; a measurement without
// failure ends the streak.
func (s *Sampler) reportStreak(ctx context.Context, failures []string) {
	s.mu.Lock()
	reportID := s.streakReportID
	s.mu.Unlock()
	if len(failures) == 0 {
		s.mu.Lock()
		s.streakReportID = ""
		s.mu.Unlock()
		return
	}
	message := failures[0]
	for _, failure := range failures[1:] {
		message += "\n" + failure
	}
	s.logger.Error("could not measure what this inference node holds on disk", "error", message)
	if reportID != "" {
		s.countOccurrence(reportID)
		return
	}
	reportID = s.recordFailure(context.WithoutCancel(ctx), errorreports.ReconciliationFailure{
		Domain:    "disk-use",
		Operation: "measure",
		Error: errorreports.ErrorDetail{
			Code:      unreadableCode,
			Message:   message,
			Retryable: true,
		},
	})
	s.mu.Lock()
	s.streakReportID = reportID
	s.mu.Unlock()
}
