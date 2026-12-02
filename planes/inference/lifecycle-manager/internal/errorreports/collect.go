// Stage 2, the collector: everything an error report package needs that
// requires I/O or another system — the Docker daemon's evidence, this node's
// persisted state, the previous process's journal, its GPUs and its host —
// gathered in the collector child, where a crash cannot touch the lifecycle
// manager's memory, its SQLite connection or its reconciliation loops (spec
// 7.2a, the two-blast-radius rule).
//
// Each source is gathered under its own guard: a Docker daemon that is gone, a
// GPU probe that fails, a container that was already removed — each costs its
// own files and is recorded in collection_notes.txt with the complete reason,
// and the rest of the package is still written. Only a failure that leaves the
// package unusable returns an error, and returning it is how the parent learns
// to mark the row PARTIAL.

package errorreports

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/compose-spec/compose-go/v2/dotenv"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/platform"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// The collector's own bounds: a 60-second parent-side budget, at most two
// children at once, an 8 KiB captured-output tail per stream, 5000-line log
// tails, 4096-byte notes, a 10-second journal-reader budget and a 5000-line
// journal cap.
const (
	collectorTimeout                = 60 * time.Second
	collectorAddressSpaceLimitBytes = 512 << 20
	collectorConcurrency            = 2
	capturedStderrLimitBytes        = 8192
	containerLogTailLines           = 5000
	collectionNotesLimitBytes       = 4096
	journalReadTimeout              = 10 * time.Second
	journalLogLineCap               = 5000
	readerDrainTimeout              = 5 * time.Second
	trimFloorBytes                  = 4096
	pipeReadChunkBytes              = 65536
	collectionNotesFileName         = "collection_notes.txt"
	timelineFileName                = "timeline.json"
	jsonDepthLimit                  = 12
	depthLimitMarker                = "[depth limit reached]"
)

// payloadKindReplicaEvent names the NodeEvent.payload branch a persisted
// replica event travels on: the payload_kind column of the node_events table,
// and the filter of the collector's timeline query. It is the same value, and
// the same name, as nodeevents.payloadKindReplicaEvent; it is spelled here as
// well because nodeevents imports internal/state, which imports this package
// for the row models, so importing nodeevents back from here would close a
// cycle the toolchain refuses — the same reason wire.go spells
// PayloadKindErrorReport. A test in this file pins the spelling.
const payloadKindReplicaEvent = "inference-service-replica-event"

// trimmablePrefixes and trimmableNames are the trimmable package files, in the
// order they are sacrificed (docs/architecture/error-reports.md, "The package": the biggest optional files first,
// container logs before anything else). Everything absent from both —
// manifest.json, stack_trace.txt, replica_spec.json, gpus.json, host.json,
// state_snapshot.json, collection_notes.txt — is never trimmed: they are
// small, and they are what a developer reads first.
var (
	trimmablePrefixes = []string{"containers/"}
	trimmableNames    = []string{
		timelineFileName, "log_tail.txt", "metrics_history.prom", previousBootKernelLogFileName,
	}
)

// dockerEvidenceClient is the read-only Docker Engine API surface the
// collector issues, nothing more, satisfied by *containers.EngineClient
// unchanged. Collecting evidence must never change the node's state, so
// there is no write method to satisfy.
type dockerEvidenceClient interface {
	// ListContainers returns every container (running or not) carrying the
	// label, which always names this inference node by id.
	ListContainers(ctx context.Context, label string) ([]containers.ListedContainer, error)
	// InspectContainer returns what the runtime says about the container,
	// with its complete inspect document.
	InspectContainer(ctx context.Context, containerID string) (containers.ContainerInspection, error)
	// ContainerLogsTail returns the container's last tail log lines, framed
	// exactly as Docker sent them (the caller decodes).
	ContainerLogsTail(ctx context.Context, containerID string, tail int) ([]byte, error)
	// DaemonEvents returns the daemon's events in a closed time window.
	DaemonEvents(ctx context.Context, sinceUnixSeconds, untilUnixSeconds int64) ([]containers.RuntimeEvent, error)
	// Close releases the client's connection to the daemon.
	Close()
}

// dockerEvidence is what one Docker daemon could tell the collector about this
// inference node. Each container inspection keeps the runtime's complete
// inspect document (ContainerInspection.DocumentJSON): reshaping it would
// lose exactly the fields nobody anticipated needing while debugging.
type dockerEvidence struct {
	Containers    []containers.ContainerInspection
	ContainerLogs map[string][]byte
	DaemonEvents  []containers.RuntimeEvent
}

// HardwareRegistry is the GPU sampling surface gpus.json needs — initialize,
// one sample, close — satisfied by *hardware.Registry unchanged. It is an
// interface here so the collector does not import the hardware package (and
// its provider construction) to name what it samples.
type HardwareRegistry interface {
	Initialize(ctx context.Context) ([]domain.ComputeDevice, error)
	Sample(ctx context.Context) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error)
	Close(ctx context.Context) error
}

// CollectorStore is the durable state the collector reads and the rows it
// writes. Every method except the four snapshot listings is satisfied by
// *state.errorReportStore unchanged. The four listings return one JSON-marshalable value
// per row instead of the row types, because internal/state imports this
// package for the error-report row models and this package therefore cannot
// name state's row types without closing an import cycle; the composition
// root binds them over *state.errorReportStore with exactly this adapter:
//
//	type collectorStoreAdapter struct{ *state.errorReportStore }
//
//	func (a collectorStoreAdapter) ListInferenceServiceReplicas(ctx context.Context) ([]any, error) {
//		rows, err := a.errorReportStore.ListInferenceServiceReplicas(ctx)
//		if err != nil { return nil, err }
//		values := make([]any, len(rows))
//		for index, row := range rows { values[index] = row }
//		return values, nil
//	}
//
// …and the same three-line conversion for ListInferenceServiceReplicaContainers,
// ListModelWeightDirectories and ListModelImages. Each value is one row model;
// the collector renders it through the row's JSON mapping, so the snapshot's
// inner records carry the Go row models' field spellings.
type CollectorStore interface {
	// GetErrorReport returns the row the collector completes; nil when no row
	// carries the id.
	GetErrorReport(ctx context.Context, errorReportID string) (*LocalRecord, error)
	// UpdateErrorReportPackage records what the package became and hands back
	// the whole row to resend.
	UpdateErrorReportPackage(
		ctx context.Context,
		errorReportID string,
		packageState PackageState,
		packageStateReason string,
		packageSizeBytes int64,
		packageFiles []PackageFile,
	) (*LocalRecord, error)
	// ListErrorReportsForEviction, MarkErrorReportEvicted and
	// LoadInferenceNodeID are eviction's seam, which the collector runs last.
	ListErrorReportsForEviction(ctx context.Context) ([]LocalRecord, error)
	MarkErrorReportEvicted(ctx context.Context, errorReportID string, reason string) (*LocalRecord, error)
	LoadInferenceNodeID(ctx context.Context) (string, error)
	// LoadDesiredState returns the desired state in force, read once and
	// passed down; nil when none was ever accepted.
	LoadDesiredState(ctx context.Context) (*platformv1.DesiredState, error)
	// ListNodeEventsBetween returns retained events of one payload kind whose
	// occurred_at is in the closed window — the timeline's replica events.
	ListNodeEventsBetween(
		ctx context.Context, payloadKind string, windowStart, windowEnd time.Time,
	) ([][]byte, error)
	// LoadHardwareInventory returns the persisted inventory blob, nil when
	// none was ever stored.
	LoadHardwareInventory(ctx context.Context) ([]byte, error)
	// The four snapshot listings, one JSON-marshalable value per row (see the
	// adapter above).
	ListInferenceServiceReplicas(ctx context.Context) ([]any, error)
	ListInferenceServiceReplicaContainers(ctx context.Context, replicaID string) ([]any, error)
	ListModelWeightDirectories(ctx context.Context) ([]any, error)
	ListModelImages(ctx context.Context) ([]any, error)
}

// collectorDependencies is everything the collector runs against. The child
// fills it from the inherited environment (launcher.go); a test fills it with
// fakes — the store and outbox seams are interfaces for exactly that.
type collectorDependencies struct {
	// errorReportStore reads and writes the error-report rows and the node's state.
	errorReportStore CollectorStore
	// Outbox resends the completed report; nil means no resend.
	Outbox Outbox
	// InferenceNodeID is stamped onto the completed manifest and the resend —
	// the row does not persist it, but the manifest is read off a machine
	// that is not this one.
	InferenceNodeID string
	// DataDirectory resolves the error report settings when the desired state
	// could not be read, so a package still lands somewhere a failing node
	// can keep it.
	DataDirectory string
	// DockerClient builds the evidence client. An error from it is
	// evidence-missing — one note, package continues — never a failed
	// collection.
	DockerClient func(ctx context.Context) (dockerEvidenceClient, error)
	// HardwareRegistry builds the registry gpus.json samples once and closes.
	HardwareRegistry func() HardwareRegistry
	// packageSizeLimitBytes is the one-package trim cap. Zero means
	// packageSizeLimitBytes (200 MiB); a test lowers it so the
	// trim loop actually runs against a realistic oversized log.
	packageSizeLimitBytes int64
	// Log is where the collector's own step failures are logged; nil means
	// the process's default logger.
	Log *slog.Logger
}

// packageSizeLimit is the one-package trim cap this collection runs with.
func (d collectorDependencies) packageSizeLimit() int64 {
	if d.packageSizeLimitBytes > 0 {
		return d.packageSizeLimitBytes
	}
	return packageSizeLimitBytes
}

// collectErrorReportPackage adds everything that needs I/O or another system
// to one error report package. Runs in the collector process. Each source is
// guarded on its own; only a failure that leaves the package unusable
// returns an error, and that error is what makes the parent mark the row
// PARTIAL.
//
// The evidence, in order: the row; the desired state (read once); the Docker
// evidence; log_tail.txt from the previous process's journal for an
// unclean-shutdown report; the container logs and inspect output;
// state_snapshot.json; the completed timeline.json; gpus.json and host.json;
// replica_spec.json; the trim and the collection notes; the completed
// manifest; the row AVAILABLE and its resend; and eviction, last, never
// raising.
func collectErrorReportPackage(
	ctx context.Context, deps collectorDependencies, errorReportID string,
) error {
	if deps.errorReportStore == nil {
		return fmt.Errorf(
			"the collector was given no store, so it cannot read the error report %s it "+
				"was asked to complete",
			errorReportID,
		)
	}
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}
	row, err := deps.errorReportStore.GetErrorReport(ctx, errorReportID)
	if err != nil {
		return fmt.Errorf(
			"could not read the error report %s on this inference node to collect its "+
				"package: %w",
			errorReportID, err,
		)
	}
	if row == nil {
		return fmt.Errorf(
			"Error report %s has no row on this inference node; the collector has "+
				"nothing to complete",
			errorReportID,
		)
	}
	if row.PackagePath == "" {
		return fmt.Errorf(
			"Error report %s has no error report package directory on this inference "+
				"node; stage 1 could not resolve one, so there is nothing to complete",
			errorReportID,
		)
	}
	packageDirectory := row.PackagePath
	windowStart := row.Report.OccurredAt.Add(-CaptureWindowSeconds * time.Second)
	c := &collector{ctx: ctx, deps: deps, log: log, notes: []string{}}

	// The desired state, read once and passed down: the container label
	// filter, the state snapshot, the timeline and the replica spec all need
	// it, and four separate reads could disagree with each other while the
	// collector was running.
	desiredState, cancelled := collectorGuarded(c,
		"read the desired state this inference node is running",
		func(ctx context.Context) (*platformv1.DesiredState, error) {
			return deps.errorReportStore.LoadDesiredState(ctx)
		}, nil,
	)
	if cancelled != nil {
		return cancelled
	}
	evidence, err := c.collectFromDocker(desiredState, windowStart, row.Report.OccurredAt)
	if err != nil {
		return err
	}
	files := map[string]PackageFile{}
	for _, packageFile := range row.Report.PackageFiles {
		files[packageFile.Path] = packageFile
	}
	_, seededLogTail := files["log_tail.txt"]
	logReadError, logRefused := row.Report.Error.Context[knownerrors.PreviousProcessLogReadError]
	reportsADeath := reportsAnEarlierProcesssDeath(row.Report.Error.Code)
	switch {
	case reportsADeath && seededLogTail:
		// The start read the dead process's lines and the seed wrote them:
		// these are the ones it read.
	case reportsADeath && logRefused:
		// The start could not read them, and the report says why: the
		// package says the same, never a second read that might disagree.
		c.notes = append(c.notes, redaction.RedactSensitiveText(
			"The error report package has no log_tail.txt: the previous inference node process's own log "+
				"lines could not be read when this inference node started. "+logReadError,
			collectionNotesLimitBytes,
		))
	case reportsADeath:
		// Only a report written by a release before the start read the dead
		// process's lines itself: the seed wrote no log_tail.txt and no
		// reason (this process's rings hold none of the dead process's
		// lines), so this is where that file comes from instead: the
		// journal, filtered to the dead process's own pid. A stale file from
		// an earlier run of the collector is dropped too.
		delete(files, "log_tail.txt")
		journalFiles, err := c.writeLogTailFromJournal(packageDirectory, row, windowStart)
		if err != nil {
			return err
		}
		mergePackageFiles(files, journalFiles)
	}
	// The kernel log of the boot that ended, whenever the start read one: an
	// out-of-memory restart, and an unclean shutdown after which the machine
	// restarted for a reason the kernel log may name (a panic, a watchdog).
	if row.Report.Error.Code == CodeInferenceNodeRestartedOutOfMemory ||
		(row.Report.Error.Code == CodeUncleanShutdown && row.Report.Error.Context["kernel_log_source"] != "") {
		mergePackageFiles(files, c.writePreviousBootKernelLog(packageDirectory, row))
	}
	containerFiles, cancelled := collectorGuarded(c,
		"write the container logs and inspect output",
		func(context.Context) (map[string]PackageFile, error) {
			return c.writeContainerFiles(packageDirectory, evidence, envFileVariableNamesOf(desiredState))
		}, map[string]PackageFile{},
	)
	if cancelled != nil {
		return cancelled
	}
	mergePackageFiles(files, containerFiles)
	snapshotFiles, cancelled := collectorGuarded(c,
		"write state_snapshot.json",
		func(ctx context.Context) (map[string]PackageFile, error) {
			return c.writeStateSnapshot(ctx, packageDirectory, evidence, desiredState)
		}, map[string]PackageFile{},
	)
	if cancelled != nil {
		return cancelled
	}
	mergePackageFiles(files, snapshotFiles)
	timelineFiles, cancelled := collectorGuarded(c,
		"complete timeline.json",
		func(ctx context.Context) (map[string]PackageFile, error) {
			return c.writeTimeline(ctx, packageDirectory, evidence, desiredState, row, windowStart, files[timelineFileName])
		}, map[string]PackageFile{},
	)
	if cancelled != nil {
		return cancelled
	}
	mergePackageFiles(files, timelineFiles)
	gpuHostFiles, cancelled := c.writeGpusAndHost(packageDirectory)
	if cancelled != nil {
		return cancelled
	}
	mergePackageFiles(files, gpuHostFiles)
	replicaSpecFiles, cancelled := collectorGuarded(c,
		"write replica_spec.json",
		func(context.Context) (map[string]PackageFile, error) {
			return c.writeReplicaSpec(packageDirectory, desiredState, row)
		}, map[string]PackageFile{},
	)
	if cancelled != nil {
		return cancelled
	}
	mergePackageFiles(files, replicaSpecFiles)
	// The plan files the failed replica was told to run: the exact bytes,
	// copied out of the node's plan directory, so a package read off this
	// machine explains the launch without reconstructing the plan from a
	// catalog checkout that may not match the client's.
	deploymentPlanFiles, cancelled := collectorGuarded(c,
		"copy the deployment plan files the failed replica was told to run",
		func(context.Context) (map[string]PackageFile, error) {
			return c.writeDeploymentPlanFiles(packageDirectory, desiredState, row)
		}, map[string]PackageFile{},
	)
	if cancelled != nil {
		return cancelled
	}
	mergePackageFiles(files, deploymentPlanFiles)

	settings, cancelled := collectorGuarded(c,
		"resolve where this inference node keeps its error report packages and how "+
			"many bytes of them it may keep",
		func(context.Context) (ResolvedSettings, error) {
			desired := desiredState
			if desired == nil {
				// A nil desired state is resolved as an empty one here, so a
				// node that never received a revision still resolves the
				// defaults.
				desired = &platformv1.DesiredState{}
			}
			return ResolveErrorReportSettings(desired, deps.DataDirectory), nil
		}, ResolvedSettings{},
	)
	if cancelled != nil {
		return cancelled
	}
	var packageCapBytes int64 = DefaultPackageCapBytes
	if settings.PackageCapBytes != 0 {
		packageCapBytes = settings.PackageCapBytes
	}
	// Trim, then write the notes, then trim once more: the notes file is
	// written after trimming because trimming is one of the things it reports,
	// and the second pass is what keeps the bytes the notes added inside the
	// cap. The over-cap note is appended at most once, so the second pass
	// never finds anything new to say.
	for pass := 0; pass < 2; pass++ {
		files, err = c.trimToPackageCap(packageDirectory, files, deps.packageSizeLimit())
		if err != nil {
			return err
		}
		if len(c.notes) == 0 {
			break
		}
		if notesFile := c.writeCollectionNotes(packageDirectory); notesFile != nil {
			files[collectionNotesFileName] = *notesFile
		}
	}

	orderedFiles := make([]PackageFile, 0, len(files))
	for _, pathName := range sortedPackagePaths(files) {
		orderedFiles = append(orderedFiles, files[pathName])
	}
	var packageSizeBytes int64
	for _, packageFile := range orderedFiles {
		packageSizeBytes += packageFile.ByteSize
	}
	completed := row.Report
	// The row does not persist the node id — one local database belongs to one
	// inference node — but manifest.json is read off a machine that is not
	// this one, so the completed report names the node it came from.
	completed.InferenceNodeID = deps.InferenceNodeID
	completed.PackageFiles = orderedFiles
	completed.PackageSizeBytes = packageSizeBytes
	manifest, err := marshalManifestJSON(completed)
	if err != nil {
		return fmt.Errorf(
			"could not render the completed manifest of error report %s: %w", errorReportID, err,
		)
	}
	if err := os.WriteFile( //nolint:gosec // 0644 keeps the completed manifest operator-readable
		filepath.Join(packageDirectory, manifestFileName), manifest, 0o644,
	); err != nil {
		return fmt.Errorf(
			"could not write the completed manifest of error report %s into %s: %w",
			errorReportID, packageDirectory, err,
		)
	}
	updated, err := deps.errorReportStore.UpdateErrorReportPackage(
		ctx, errorReportID, PackageStateAvailable, "", packageSizeBytes, orderedFiles,
	)
	if err != nil {
		return fmt.Errorf(
			"could not mark the error report %s AVAILABLE on this inference node: %w",
			errorReportID, err,
		)
	}
	// Send 3 of up to 4: the package is complete, and the control plane's row
	// now lists every package file with its description before anyone
	// downloads anything. This append happens in the collector process, so
	// the node's in-process append signal does not fire for it; its delivery
	// loop picks the row up on its next pass (a documented ≤5 s latency —
	// the event is durable either way).
	if updated != nil && deps.Outbox != nil {
		report := updated.Report
		report.InferenceNodeID = deps.InferenceNodeID
		if _, err := AppendErrorReportEvent(ctx, deps.Outbox, report, 0); err != nil {
			return fmt.Errorf(
				"could not resend the completed error report %s on this inference node's "+
					"event outbox: %w",
				errorReportID, err,
			)
		}
	}
	// Eviction is about the node's *other* packages, and it runs after this
	// one is AVAILABLE and already resent. Letting it out of here would exit
	// the collector non-zero, and the parent would then overwrite a state
	// this package has earned with PARTIAL and a reason that has nothing to do
	// with it. So it is logged in full, never raised.
	evictionDirectory := settings.PackageDirectory
	if evictionDirectory == "" {
		evictionDirectory = filepath.Dir(packageDirectory)
	}
	if _, err := EvictErrorReportPackages(
		ctx, deps.errorReportStore, deps.Outbox, evictionDirectory, packageCapBytes, 0,
	); err != nil {
		log.Error(fmt.Sprintf(
			"The error report package of %s is complete, but this inference node could "+
				"not evict its older packages to stay under the cap of %d bytes (%T): %v",
			errorReportID, packageCapBytes, err, err,
		))
	}
	return nil
}

// collector carries one collection's context, dependencies, logger and notes.
type collector struct {
	ctx   context.Context
	deps  collectorDependencies
	log   *slog.Logger
	notes []string
}

// collectorGuarded runs one step of the collection; a failure is recorded with
// its complete reason — redacted once, here, so neither the log line nor the
// note can carry the unredacted message — and the fallback is returned so the
// rest of the package is still written. A cancelled context is shutdown, not
// failure: it is handed back and the collection stops.
//
// A free function rather than a method because Go methods cannot carry the
// type parameter the fallback needs.
func collectorGuarded[T any](
	c *collector,
	step string,
	work func(context.Context) (T, error),
	fallback T,
) (T, error) {
	result, err := work(c.ctx)
	if err == nil {
		return result, nil
	}
	if errors.Is(err, context.Canceled) {
		return fallback, err
	}
	reason := redaction.RedactSensitiveText(
		fmt.Sprintf(
			"The collector could not %s on this inference node (%T): %v", step, err, err,
		),
		collectionNotesLimitBytes,
	)
	c.log.Error("Error report stage 2 failed a step: " + reason)
	c.notes = append(c.notes, reason)
	return fallback, nil
}

// noteDockerUnreachable records that no Docker evidence could be gathered and
// why, in one note for a daemon that cannot be reached.
func (c *collector) noteDockerUnreachable(err error) {
	reason := redaction.RedactSensitiveText(
		fmt.Sprintf(
			"Docker was unreachable, so the error report package has no container logs, "+
				"no inspect output and no Docker daemon events (%T): %v",
			err, err,
		),
		collectionNotesLimitBytes,
	)
	c.log.Error("Error report stage 2: " + reason)
	c.notes = append(c.notes, reason)
}

// collectFromDocker gathers everything one Docker daemon can say, or the
// complete reason it said nothing. A node with no Docker
// daemon — a direct-process node, a daemon that died with the replica, a
// service account that may not open the socket — still gets every other file
// in the package, and the note says which evidence is missing and why.
func (c *collector) collectFromDocker(
	desiredState *platformv1.DesiredState, windowStart, occurredAt time.Time,
) (dockerEvidence, error) {
	if c.deps.DockerClient == nil {
		c.noteDockerUnreachable(seamFailure("Docker client factory"))
		return dockerEvidence{}, nil
	}
	client, err := c.deps.DockerClient(c.ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return dockerEvidence{}, err
		}
		c.noteDockerUnreachable(err)
		return dockerEvidence{}, nil
	}
	defer func() {
		// The client is closed in a deferred call: a close failure is one note
		// like any other, and never costs the evidence already gathered.
		_, _ = collectorGuarded(c,
			"close its Docker client",
			func(context.Context) (struct{}, error) {
				client.Close()
				return struct{}{}, nil
			}, struct{}{},
		)
	}()
	// One Docker daemon can hold the containers of more than one inference
	// node, so the filter always names this node by id.
	label := containerOwnershipLabel(desiredState, c.deps.InferenceNodeID)
	listed, cancelled := collectorGuarded(c,
		"list this inference node's containers",
		func(ctx context.Context) ([]containers.ListedContainer, error) {
			return client.ListContainers(ctx, label)
		}, []containers.ListedContainer(nil),
	)
	if cancelled != nil {
		return dockerEvidence{}, cancelled
	}
	inspectedContainers := []containers.ContainerInspection{}
	containerLogs := map[string][]byte{}
	for _, entry := range listed {
		containerID := entry.ContainerID
		if containerID == "" {
			c.notes = append(c.notes, fmt.Sprintf(
				"Docker listed a container of this inference node without an Id, so "+
					"neither its log nor its inspect output could be read: %+v",
				entry,
			))
			continue
		}
		inspected, cancelled := collectorGuarded(c,
			"inspect container "+containerID,
			func(ctx context.Context) (*containers.ContainerInspection, error) {
				inspection, err := client.InspectContainer(ctx, containerID)
				if err != nil {
					return nil, err
				}
				return &inspection, nil
			}, (*containers.ContainerInspection)(nil),
		)
		if cancelled != nil {
			return dockerEvidence{}, cancelled
		}
		if inspected == nil {
			continue
		}
		inspectedContainers = append(inspectedContainers, *inspected)
		containerLog, cancelled := collectorGuarded(c,
			fmt.Sprintf(
				"read the last %d log lines of container %s", containerLogTailLines, containerID,
			),
			func(ctx context.Context) ([]byte, error) {
				return client.ContainerLogsTail(ctx, containerID, containerLogTailLines)
			}, []byte(nil),
		)
		if cancelled != nil {
			return dockerEvidence{}, cancelled
		}
		if containerLog != nil {
			containerLogs[containerID] = containerLog
		}
	}
	events, cancelled := collectorGuarded(c,
		"read the Docker daemon events of the fifteen minutes before the failure",
		func(ctx context.Context) ([]containers.RuntimeEvent, error) {
			return client.DaemonEvents(ctx, windowStart.Unix(), occurredAt.Unix())
		}, []containers.RuntimeEvent(nil),
	)
	if cancelled != nil {
		return dockerEvidence{}, cancelled
	}
	return dockerEvidence{
		Containers:    inspectedContainers,
		ContainerLogs: containerLogs,
		DaemonEvents:  events,
	}, nil
}

// containerOwnershipLabel is the Docker label filter that selects this
// inference node's containers. The desired state's
// inference_node_id is preferred because it is the value the replica executor
// stamped on the containers it created. A node that has never received a
// revision has none, and then this process's own identity — read from the
// local database before the collection starts — names the node exactly, so a
// container of another inference node on the same Docker daemon is never
// collected here.
func containerOwnershipLabel(desiredState *platformv1.DesiredState, inferenceNodeID string) string {
	labelled := ""
	if desiredState != nil {
		labelled = desiredState.GetInferenceNodeId()
	}
	if labelled == "" {
		labelled = inferenceNodeID
	}
	return containers.LabelInferenceNodeID + "=" + labelled
}

// containerFileName is the package's name for one container: its Docker name,
// path-safe.
func containerFileName(inspected containers.ContainerInspection) string {
	name := inspected.ContainerName
	if name == "" {
		name = inspected.ContainerID
	}
	if name == "" {
		return "unnamed-container"
	}
	name = strings.TrimLeft(name, "/")
	name = strings.ReplaceAll(name, "/", "_")
	if name == "" {
		return "unnamed-container"
	}
	return name
}

// envFileVariableNames is every variable name the desired state's pinned env
// files define. A container's Env holds those variables' values under names
// that need not look secret, so the names come from the env files
// themselves. allValues is set when an env file could not be read for its
// names: every Env value is then redacted, because which are secret is
// unknown.
type envFileVariableNames struct {
	names     map[string]bool
	allValues bool
}

// envFileVariableNamesOf reads the variable names, and only the names, of
// every pinned env file in the desired state.
func envFileVariableNamesOf(desiredState *platformv1.DesiredState) envFileVariableNames {
	variables := envFileVariableNames{names: map[string]bool{}}
	for _, spec := range desiredState.GetInferenceServiceReplicas() {
		for _, pinnedEnvFile := range spec.GetDeploymentPlan().GetPinnedEnvFiles() {
			if pinnedEnvFile.GetContainerPath() != "" {
				// A mounted env file is a file in the container, never
				// variables of its environment.
				continue
			}
			// No lookup: an unresolved ${NAME} leaves the value empty, and
			// only the names are kept.
			parsed, err := dotenv.UnmarshalBytesWithLookup(pinnedEnvFile.GetEnvFileBytes(), nil)
			if err != nil {
				// The parse error can quote the file's text, so it is not
				// kept; the whole Env is redacted instead.
				variables.allValues = true
				continue
			}
			for variableName := range parsed {
				variables.names[variableName] = true
			}
		}
	}
	return variables
}

// withEnvFileValuesRedacted is a container's inspect document with the value
// of every env-file variable in its environment replaced. The inspection
// itself is left untouched.
func withEnvFileValuesRedacted(inspected containers.ContainerInspection, variables envFileVariableNames) (any, error) {
	document, err := inspected.DocumentJSON(func(entry string, isText bool) (string, bool) {
		if len(variables.names) == 0 && !variables.allValues {
			return "", false
		}
		variableName, _, hasValue := strings.Cut(entry, "=")
		if isText && hasValue && (variables.allValues || variables.names[variableName]) {
			return variableName + "=" + redaction.Redacted, true
		}
		return "", false
	})
	if err != nil {
		return nil, err
	}
	var decoded any
	if err := json.Unmarshal(document, &decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}

// writeContainerFiles writes containers/<name>.log and
// containers/<name>.inspect.json per container.
func (c *collector) writeContainerFiles(
	packageDirectory string, evidence dockerEvidence, envFileVariables envFileVariableNames,
) (map[string]PackageFile, error) {
	payloads := map[string]string{}
	descriptions := map[string]string{}
	for _, inspected := range evidence.Containers {
		name := containerFileName(inspected)
		document, err := withEnvFileValuesRedacted(inspected, envFileVariables)
		if err != nil {
			return nil, fmt.Errorf(
				"could not render the inspect output of container %s: %w", name, err,
			)
		}
		redactedInspect, err := redactedJSONText(document)
		if err != nil {
			return nil, fmt.Errorf(
				"could not render the inspect output of container %s: %w", name, err,
			)
		}
		inspectPath := "containers/" + name + ".inspect.json"
		payloads[inspectPath] = redactedInspect
		descriptions[inspectPath] = fmt.Sprintf(
			"Docker's inspect output for container %s, with environment values under "+
				"secret-like names and every env file's values removed",
			containerStem(inspectPath, ".inspect"),
		)
		containerLog, hasLog := evidence.ContainerLogs[inspected.ContainerID]
		if hasLog {
			// Docker frames every chunk of a non-TTY log with an 8-byte header;
			// written straight through, those bytes sit in front of every line
			// an operator reads, so the payload is decoded before it is
			// redacted and written.
			logPath := "containers/" + name + ".log"
			payloads[logPath] = redaction.RedactSensitiveText(
				containers.DecodeDockerLogs(containerLog), containers.ContainerLogLimitBytes,
			)
			descriptions[logPath] = fmt.Sprintf(
				"The last %d log lines of container %s, redacted",
				containerLogTailLines, containerStem(logPath, ""),
			)
		}
	}
	return c.writeFiles(packageDirectory, payloads, descriptions), nil
}

// containerStem is one package file path's file name without its extension,
// and then without the suffix the caller names.
func containerStem(packageFilePath, suffix string) string {
	base := path.Base(packageFilePath)
	stem := strings.TrimSuffix(base, path.Ext(base))
	return strings.TrimSuffix(stem, suffix)
}

// writeStateSnapshot writes state_snapshot.json: what this inference node
// believed about itself.
func (c *collector) writeStateSnapshot(
	ctx context.Context,
	packageDirectory string,
	evidence dockerEvidence,
	desiredState *platformv1.DesiredState,
) (map[string]PackageFile, error) {
	replicaRows, err := c.deps.errorReportStore.ListInferenceServiceReplicas(ctx)
	if err != nil {
		return nil, err
	}
	replicaEntries := make([]any, 0, len(replicaRows))
	for _, replicaRow := range replicaRows {
		entry, err := jsonObjectForRow(replicaRow)
		if err != nil {
			return nil, err
		}
		replicaID, _ := entry["InferenceServiceReplicaID"].(string)
		if replicaID == "" {
			return nil, fmt.Errorf(
				"a replica row of this inference node carries no InferenceServiceReplicaID, "+
					"so its containers could not be listed for state_snapshot.json: %v",
				replicaRow,
			)
		}
		containerRows, err := c.deps.errorReportStore.ListInferenceServiceReplicaContainers(ctx, replicaID)
		if err != nil {
			return nil, err
		}
		containersForReplica := make([]any, 0, len(containerRows))
		for _, containerRow := range containerRows {
			containerEntry, err := jsonObjectForRow(containerRow)
			if err != nil {
				return nil, err
			}
			containersForReplica = append(containersForReplica, containerEntry)
		}
		entry["containers"] = containersForReplica
		replicaEntries = append(replicaEntries, entry)
	}
	weightRows, err := c.deps.errorReportStore.ListModelWeightDirectories(ctx)
	if err != nil {
		return nil, err
	}
	weightEntries, err := jsonObjectsForRows(weightRows)
	if err != nil {
		return nil, err
	}
	imageRows, err := c.deps.errorReportStore.ListModelImages(ctx)
	if err != nil {
		return nil, err
	}
	imageEntries, err := jsonObjectsForRows(imageRows)
	if err != nil {
		return nil, err
	}
	uptimeSeconds := platform.HostUptimeSeconds()
	if uptimeSeconds == nil {
		c.notes = append(c.notes, fmt.Sprintf(
			"This inference node could not read its host's uptime, so state_snapshot.json "+
				"cannot say whether the host rebooted or only the node's own service "+
				"restarted. %s has no uptime source implemented.",
			platform.HostOS(),
		))
	}
	runningContainers := make([]any, 0, len(evidence.Containers))
	for _, inspected := range evidence.Containers {
		runningContainers = append(runningContainers, map[string]any{
			"name":          containerFileName(inspected),
			"image":         inspected.ImageReference,
			"status":        inspected.StateWord,
			"started_at":    inspected.StartedAt,
			"exit_code":     inspected.ExitCode,
			"restart_count": inspected.RestartCount,
		})
	}
	desiredStateRevision := uint64(0)
	if desiredState != nil {
		desiredStateRevision = desiredState.GetDesiredStateRevision()
	}
	bootID, bootWarning := platform.BootID()
	if bootWarning != "" {
		c.log.Warn(bootWarning)
	}
	snapshot := map[string]any{
		"desired_state_revision":     desiredStateRevision,
		"inference_service_replicas": replicaEntries,
		"model_weight_directories":   weightEntries,
		"model_images":               imageEntries,
		"running_containers":         runningContainers,
		"boot_id":                    bootID,
		"host_operating_system":      string(platform.HostOS()),
		// Alongside the boot id: the id says *which* boot, the uptime says how
		// long ago it was, which is what separates a host reboot from a
		// service restart.
		"uptime_seconds": uptimeSeconds,
	}
	snapshotText, err := redactedJSONText(snapshot)
	if err != nil {
		return nil, fmt.Errorf("could not render state_snapshot.json: %w", err)
	}
	return c.writeFiles(packageDirectory,
		map[string]string{"state_snapshot.json": snapshotText},
		map[string]string{
			"state_snapshot.json": "What this inference node believed about itself when " +
				"the failure happened: its replicas and their phases, its model weights " +
				"and model images, the desired state revision in force, its running " +
				"containers, and how long its host had been up",
		},
	), nil
}

// writeTimeline completes the seed's timeline.json with everything the node
// persisted about the window. Three sources beyond the
// seed's connection ring: the Docker daemon events, the replica events in
// this node's durable outbox, and the desired state revision in force. The
// outbox is the one that survives a restart — the rings live in the process
// that died — so a timeline without it loses exactly the run that failed.
func (c *collector) writeTimeline(
	ctx context.Context,
	packageDirectory string,
	evidence dockerEvidence,
	desiredState *platformv1.DesiredState,
	row *LocalRecord,
	windowStart time.Time,
	existing PackageFile,
) (map[string]PackageFile, error) {
	timeline, err := readTimeline(packageDirectory, row)
	if err != nil {
		return nil, err
	}
	entries, _ := timeline["entries"].([]any)
	entries = append(entries, make([]any, 0, len(evidence.DaemonEvents))...)
	for _, event := range evidence.DaemonEvents {
		entries = append(entries, map[string]any{
			"occurred_at": timestampISOFormat(runtimeEventTime(event, row.Report.OccurredAt)),
			"source":      "docker",
			"summary":     dockerEventSummary(event),
		})
	}
	replicaEntries, err := c.persistedReplicaEventEntries(ctx, windowStart, row.Report.OccurredAt)
	if err != nil {
		return nil, err
	}
	entries = append(entries, replicaEntries...)
	if desiredState != nil {
		acceptedAt := row.Report.OccurredAt
		if createdAt := desiredState.GetCreatedAt(); createdAt != nil {
			acceptedAt = createdAt.AsTime()
		}
		entries = append(entries, map[string]any{
			"occurred_at": timestampISOFormat(acceptedAt),
			"source":      "desired state",
			"summary": fmt.Sprintf(
				"This inference node was running desired state revision %d",
				desiredState.GetDesiredStateRevision(),
			),
		})
	}
	slices.SortStableFunc(entries, func(left, right any) int {
		first, _ := left.(map[string]any)
		second, _ := right.(map[string]any)
		return cmp.Compare(timelineEntryTime(first), timelineEntryTime(second))
	})
	timeline["entries"] = entries
	timeline["complete"] = true
	timelineText, err := redactedJSONText(timeline)
	if err != nil {
		return nil, fmt.Errorf(
			"could not render the completed timeline of error report %s: %w",
			row.Report.ErrorReportID, err,
		)
	}
	description := existing.Description
	if description == "" {
		description = "Everything that happened on this inference node in the fifteen " +
			"minutes before the failure, in time order"
	}
	return c.writeFiles(packageDirectory,
		map[string]string{timelineFileName: timelineText},
		map[string]string{timelineFileName: description},
	), nil
}

// timelineEntryTime is one timeline entry's occurred_at as the text it is
// sorted by.
func timelineEntryTime(entry map[string]any) string {
	text, _ := entry["occurred_at"].(string)
	return text
}

// readTimeline reads the seed's timeline, or rebuilds an empty one when the
// seed could not write it: a timeline the seed never wrote is rebuilt rather
// than skipped, because the Docker daemon events are worth having on their
// own.
func readTimeline(packageDirectory string, row *LocalRecord) (map[string]any, error) {
	content, err := os.ReadFile(filepath.Join(packageDirectory, timelineFileName)) //nolint:gosec // package-internal path the collector constructed, not operator input
	if err == nil {
		timeline := map[string]any{}
		if err := json.Unmarshal(content, &timeline); err != nil {
			return nil, fmt.Errorf(
				"the timeline.json the seed wrote for error report %s could not be decoded: %w",
				row.Report.ErrorReportID, err,
			)
		}
		return timeline, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf(
			"the timeline.json the seed wrote for error report %s could not be read: %w",
			row.Report.ErrorReportID, err,
		)
	}
	return map[string]any{
		"window_seconds": CaptureWindowSeconds,
		"occurred_at":    timestampISOFormat(row.Report.OccurredAt),
		"complete":       false,
		"entries":        []any{},
	}, nil
}

// persistedReplicaEventEntries reads one timeline entry per replica event this
// node durably recorded in the window. Both filters —
// the stored payload_kind and the stored occurred_at — are applied by the
// database, so a node holding the full retention of ten thousand events reads
// and decodes only the replica events of the fifteen minutes this package is
// about.
func (c *collector) persistedReplicaEventEntries(
	ctx context.Context, windowStart, occurredAt time.Time,
) ([]any, error) {
	retained, cancelled := collectorGuarded(c,
		"read the replica events this inference node persisted",
		func(ctx context.Context) ([][]byte, error) {
			return c.deps.errorReportStore.ListNodeEventsBetween(
				ctx, payloadKindReplicaEvent, windowStart, occurredAt,
			)
		}, [][]byte(nil),
	)
	if cancelled != nil {
		return nil, cancelled
	}
	entries := make([]any, 0, len(retained))
	for _, nodeEventProtobuf := range retained {
		nodeEvent := &platformv1.NodeEvent{}
		if err := proto.Unmarshal(nodeEventProtobuf, nodeEvent); err != nil {
			return nil, fmt.Errorf(
				"could not decode a replica event this inference node persisted: %w", err,
			)
		}
		event := nodeEvent.GetInferenceServiceReplicaEvent()
		eventTime := occurredAt
		if event.GetOccurredAt() != nil {
			eventTime = event.GetOccurredAt().AsTime()
		}
		entries = append(entries, map[string]any{
			"occurred_at": timestampISOFormat(eventTime),
			"source":      "inference service replica",
			"summary":     replicaEventSummary(event),
		})
	}
	return entries, nil
}

// replicaEventSummary is one replica event in one sentence: what happened, to
// which replica, and why.
func replicaEventSummary(event *platformv1.InferenceServiceReplicaEvent) string {
	kind := event.GetKind()
	if kind == "" {
		kind = "event"
	}
	replicaID := event.GetInferenceServiceReplicaId()
	if replicaID == "" {
		replicaID = "(no replica id)"
	}
	parts := []string{kind, replicaID}
	if event.GetPhaseFrom() != 0 || event.GetPhaseTo() != 0 {
		parts = append(parts, fmt.Sprintf(
			"%s -> %s", replicaPhaseName(event.GetPhaseFrom()), replicaPhaseName(event.GetPhaseTo()),
		))
	}
	if event.GetError().GetCode() != "" || event.GetError().GetMessage() != "" {
		parts = append(parts, fmt.Sprintf(
			"%s: %s", event.GetError().GetCode(), event.GetError().GetMessage(),
		))
	}
	return strings.Join(parts, " ")
}

// replicaPhaseName is the contract enum's own name for one phase; a value
// outside the enum is rendered as its number rather than guessed into a name
// it is not.
func replicaPhaseName(phase platformv1.InferenceServiceReplicaPhase) string {
	if name, ok := platformv1.InferenceServiceReplicaPhase_name[int32(phase)]; ok {
		return name
	}
	return strconv.Itoa(int(phase))
}

// runtimeEventTime is a runtime event's own timestamp, or the failure's time
// when it has none.
func runtimeEventTime(event containers.RuntimeEvent, fallback time.Time) time.Time {
	if event.OccurredAt == nil {
		return fallback
	}
	return *event.OccurredAt
}

// dockerEventSummary is one Docker daemon event in one sentence:
// Type Action name.
func dockerEventSummary(event containers.RuntimeEvent) string {
	parts := []string{event.Type, event.Action, event.ActorName}
	rendered := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			rendered = append(rendered, part)
		}
	}
	return strings.Join(rendered, " ")
}

// writeGpusAndHost writes gpus.json and host.json, each under its own guard.
// A GPU probe that fails costs gpus.json and nothing
// else: the host facts come from the local database and the kernel, and are
// still worth having on a node whose driver is exactly what broke.
func (c *collector) writeGpusAndHost(packageDirectory string) (map[string]PackageFile, error) {
	written := map[string]PackageFile{}
	gpuFiles, cancelled := collectorGuarded(c,
		"sample this inference node's GPUs for gpus.json",
		func(ctx context.Context) (map[string]PackageFile, error) {
			return c.writeGpus(ctx, packageDirectory)
		}, map[string]PackageFile{},
	)
	if cancelled != nil {
		return nil, cancelled
	}
	mergePackageFiles(written, gpuFiles)
	hostFiles, cancelled := collectorGuarded(c,
		"write host.json",
		func(ctx context.Context) (map[string]PackageFile, error) {
			return c.writeHost(ctx, packageDirectory)
		}, map[string]PackageFile{},
	)
	if cancelled != nil {
		return nil, cancelled
	}
	mergePackageFiles(written, hostFiles)
	return written, nil
}

// writeGpus writes gpus.json: every GPU this node could see, with one
// telemetry sample of each.
func (c *collector) writeGpus(
	ctx context.Context, packageDirectory string,
) (map[string]PackageFile, error) {
	if c.deps.HardwareRegistry == nil {
		return nil, seamFailure("hardware registry factory")
	}
	registry := c.deps.HardwareRegistry()
	devices, sampleErr := registry.Initialize(ctx)
	var sampled []domain.ComputeDeviceObservation
	var telemetry []domain.ComputeDeviceTelemetry
	if sampleErr == nil {
		sampled, telemetry, sampleErr = registry.Sample(ctx)
	}
	// The registry is closed whether the sampling succeeded or not. A close
	// failure is logged in full rather than masking the sampling's own
	// complete reason: both reasons are kept.
	closeErr := registry.Close(ctx)
	if sampleErr != nil {
		if closeErr != nil {
			c.log.Error(fmt.Sprintf(
				"Error report stage 2 could not close the hardware registry after "+
					"sampling this inference node's GPUs (%T): %v",
				closeErr, closeErr,
			))
		}
		return nil, sampleErr
	}
	if closeErr != nil {
		return nil, fmt.Errorf(
			"could not close the hardware registry after sampling this inference node's "+
				"GPUs: %w",
			closeErr,
		)
	}
	return c.renderGpus(packageDirectory, devices, sampled, telemetry)
}

func (c *collector) renderGpus(
	packageDirectory string,
	devices []domain.ComputeDevice,
	sampled []domain.ComputeDeviceObservation,
	telemetry []domain.ComputeDeviceTelemetry,
) (map[string]PackageFile, error) {
	deviceEntries := make([]any, 0, len(devices))
	for _, device := range devices {
		entry, err := jsonObjectForRow(device)
		if err != nil {
			return nil, err
		}
		deviceEntries = append(deviceEntries, entry)
	}
	telemetryEntries := make([]any, 0, len(telemetry))
	for _, sample := range telemetry {
		entry, err := jsonObjectForRow(sample)
		if err != nil {
			return nil, err
		}
		telemetryEntries = append(telemetryEntries, entry)
	}
	payload := map[string]any{
		"compute_devices":              deviceEntries,
		"telemetry":                    telemetryEntries,
		"sampled_compute_device_count": len(sampled),
	}
	gpusText, err := redactedJSONText(payload)
	if err != nil {
		return nil, fmt.Errorf("could not render gpus.json: %w", err)
	}
	return c.writeFiles(packageDirectory,
		map[string]string{"gpus.json": gpusText},
		map[string]string{
			"gpus.json": "Every GPU this inference node could see when the failure " +
				"happened, with one telemetry sample of each",
		},
	), nil
}

// writeHost writes host.json: the operating system, the virtualization, the
// boot identity, and the hardware inventory this node last recorded.
func (c *collector) writeHost(
	ctx context.Context, packageDirectory string,
) (map[string]PackageFile, error) {
	inventory, err := c.deps.errorReportStore.LoadHardwareInventory(ctx)
	if err != nil {
		return nil, err
	}
	var inventoryValue any
	if inventory != nil {
		if err := json.Unmarshal(inventory, &inventoryValue); err != nil {
			return nil, fmt.Errorf(
				"the hardware inventory this inference node persisted could not be decoded: %w",
				err,
			)
		}
	}
	environment := platform.EnvironmentType()
	bootID, bootWarning := platform.BootID()
	if bootWarning != "" {
		c.log.Warn(bootWarning)
	}
	payload := map[string]any{
		"operating_system":   string(platform.HostOS()),
		"environment_type":   environment,
		"boot_id":            bootID,
		"hardware_inventory": inventoryValue,
	}
	hostText, err := redactedJSONText(payload)
	if err != nil {
		return nil, fmt.Errorf("could not render host.json: %w", err)
	}
	return c.writeFiles(packageDirectory,
		map[string]string{"host.json": hostText},
		map[string]string{
			"host.json": "This inference node's operating system, how it is virtualized, " +
				"its boot identity, and the hardware inventory it last recorded",
		},
	), nil
}

// writeReplicaSpec writes replica_spec.json: the spec the control plane asked
// this node to run. The desired spec, not the observed
// one: an operator reading a replica failure needs what was asked for, and
// comparing it with state_snapshot.json is how the difference becomes
// visible. Environment values under secret-like names are replaced; a
// secret_id carries no secret and is left alone.
// replicaSpecOf finds the failed replica's spec in the desired state this
// node holds; nil when the row names no replica or the desired state no
// longer lists it.
func replicaSpecOf(
	desiredState *platformv1.DesiredState, row *LocalRecord,
) *platformv1.InferenceServiceReplicaSpec {
	inferenceServiceReplicaID := row.Report.InvolvedObjectIDs["inference_service_replica_id"]
	if inferenceServiceReplicaID == "" || desiredState == nil {
		return nil
	}
	for _, candidate := range desiredState.GetInferenceServiceReplicas() {
		if candidate.GetInferenceServiceReplicaId() == inferenceServiceReplicaID {
			return candidate
		}
	}
	return nil
}

// writeDeploymentPlanFiles copies the failed replica's deployment plan files
// into the package, under deployment-plans/<digest>/, exactly the bytes the
// node was told to run: the launch command a failed container ran comes from
// these files, and a package without them forced the plan to be reconstructed
// from a catalog checkout that may not match the machine that sent it (#84).
// Each read goes through the plan store's own verification, so a byte that is
// not what the plan lists never lands in a package. A replica with no
// deployment plan (a direct-process replica) and a plan the node no longer
// holds write nothing: an absence is noted, and the package keeps what it has
// -- a file is never present and empty. The pinned env files are never
// copied: they are secrets, and the spec's env_file_bytes rule keeps them out
// of every package.
func (c *collector) writeDeploymentPlanFiles(
	packageDirectory string,
	desiredState *platformv1.DesiredState,
	row *LocalRecord,
) (map[string]PackageFile, error) {
	spec := replicaSpecOf(desiredState, row)
	if spec == nil {
		return map[string]PackageFile{}, nil
	}
	reference, err := deploymentplans.ReferenceFromProtobuf(spec.GetDeploymentPlan())
	if err != nil {
		// The spec itself rides in replica_spec.json beside whatever this
		// note says: the spec's own broken plan reference is evidence, not a
		// failed collection.
		c.notes = append(c.notes, fmt.Sprintf(
			"The error report package has no deployment plan files: the failed replica's "+
				"spec names a deployment plan this inference node cannot read: %v",
			err,
		))
		return map[string]PackageFile{}, nil
	}
	store := deploymentplans.NewStore(c.deps.DataDirectory)
	payloads := map[string]string{}
	descriptions := map[string]string{}
	for _, file := range reference.Files {
		content, readErr := store.ReadFile(reference, file.RelativePath)
		if readErr != nil {
			c.notes = append(c.notes, fmt.Sprintf(
				"The error report package has no deployment plan files of %s: %v; the "+
					"digest and the file list stay in replica_spec.json, so the plan can "+
					"still be identified",
				reference.Digest, readErr,
			))
			c.log.Error("Error report stage 2: could not read a deployment plan file of " + reference.Digest +
				" for the package: " + readErr.Error())
			// The plan is one unit: a plan missing a file is not half-copied,
			// and the bytes that are there alone do not explain the launch.
			return c.writeFiles(packageDirectory, payloads, descriptions), nil
		}
		packagePath := path.Join("deployment-plans", reference.Digest, file.RelativePath)
		payloads[packagePath] = string(content)
		descriptions[packagePath] = fmt.Sprintf(
			"The deployment plan file %s of %s, exactly the bytes the failed replica was "+
				"told to run",
			file.RelativePath, reference.Digest,
		)
	}
	return c.writeFiles(packageDirectory, payloads, descriptions), nil
}

func (c *collector) writeReplicaSpec(
	packageDirectory string,
	desiredState *platformv1.DesiredState,
	row *LocalRecord,
) (map[string]PackageFile, error) {
	inferenceServiceReplicaID := row.Report.InvolvedObjectIDs["inference_service_replica_id"]
	spec := replicaSpecOf(desiredState, row)
	if spec == nil {
		c.notes = append(c.notes, fmt.Sprintf(
			"The error report package has no replica_spec.json: the desired state this "+
				"inference node holds does not name inference service replica %s, so the "+
				"specification it was asked to run is no longer available here",
			inferenceServiceReplicaID,
		))
		return map[string]PackageFile{}, nil
	}
	redactedSpec, ok := proto.Clone(spec).(*platformv1.InferenceServiceReplicaSpec)
	if !ok {
		return nil, fmt.Errorf(
			"could not copy the desired spec of inference service replica %s to redact its "+
				"environment values",
			inferenceServiceReplicaID,
		)
	}
	redactEnvironmentValues(redactedSpec)
	encoded, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(redactedSpec)
	if err != nil {
		return nil, fmt.Errorf(
			"could not render the desired spec of inference service replica %s: %w",
			inferenceServiceReplicaID, err,
		)
	}
	var payload any
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return nil, fmt.Errorf(
			"could not decode the rendered spec of inference service replica %s: %w",
			inferenceServiceReplicaID, err,
		)
	}
	specText, err := redactedJSONText(payload)
	if err != nil {
		return nil, err
	}
	return c.writeFiles(packageDirectory,
		map[string]string{"replica_spec.json": specText},
		map[string]string{
			"replica_spec.json": "The replica specification the control plane sent this " +
				"inference node, with secret environment values removed",
		},
	), nil
}

// redactEnvironmentValues replaces the value of every secret-named
// environment variable, in place. A variable sourced
// from a secret_id is left alone: the id names a secret, it is not one.
func redactEnvironmentValues(spec *platformv1.InferenceServiceReplicaSpec) {
	// A deployment plan's compose file is referenced by digest and never
	// carried; its pinned env files are, and every byte of them is a
	// secret. Each keeps its name, version and SHA-256, which identify the
	// version without revealing it.
	for _, pinnedEnvFile := range spec.GetDeploymentPlan().GetPinnedEnvFiles() {
		pinnedEnvFile.EnvFileBytes = nil
	}
	for _, variable := range spec.GetDirectProcess().GetEnvironment() {
		// The oneof source is checked by its wrapper type, because a value of
		// the empty string is a set source, not an absent one.
		if _, sourcedFromValue := variable.Source.(*platformv1.EnvironmentVariable_Value); sourcedFromValue &&
			redaction.SecretNamePattern.MatchString(variable.GetName()) {
			variable.Source = &platformv1.EnvironmentVariable_Value{Value: redaction.Redacted}
		}
	}
}

// writeLogTailFromJournal writes log_tail.txt for the report of a death
// that an older release wrote, from the dead process's journal. When no journal reader
// works on this host, the file stays absent — not empty, which would read as
// "nothing was logged" — and the complete reason for every attempt is in the
// notes. An unreadable journal never fails the error report.
func (c *collector) writeLogTailFromJournal(
	packageDirectory string, row *LocalRecord, windowStart time.Time,
) (map[string]PackageFile, error) {
	rawPreviousProcessID, hasProcessID := row.Report.InvolvedObjectIDs["previous_process_id"]
	if !hasProcessID {
		// An out-of-memory restart report carries the previous process in
		// its context, so the reboots of one streak share one report.
		rawPreviousProcessID, hasProcessID = row.Report.Error.Context["previous_process_id"]
	}
	previousProcessID := 0
	if hasProcessID && rawPreviousProcessID != "" {
		parsed, err := strconv.Atoi(rawPreviousProcessID)
		if err != nil {
			return nil, fmt.Errorf(
				"the previous inference node process id %q recorded in error report %s is "+
					"not a number, so this host's journal could not be read: %w",
				rawPreviousProcessID, row.Report.ErrorReportID, err,
			)
		}
		previousProcessID = parsed
	}
	if previousProcessID <= 0 {
		// An unreadable start marker names no process, and `journalctl
		// _PID=0` selects nothing: running it would produce an empty file
		// that reads as "nothing was logged" rather than "we do not know
		// which process died".
		c.notes = append(c.notes,
			"The previous inference node process could not be identified -- its start "+
				"marker carried no process id -- so this host's journal could not be read "+
				"and the error report package has no log_tail.txt.",
		)
		return map[string]PackageFile{}, nil
	}
	rawLog, err := readJournalForProcess(previousProcessID, windowStart, row.Report.OccurredAt)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		c.notes = append(c.notes,
			redaction.RedactSensitiveText(err.Error(), collectionNotesLimitBytes),
		)
		return map[string]PackageFile{}, nil
	}
	redacted := redaction.RedactSensitiveText(rawLog, containers.ContainerLogLimitBytes)
	return c.writeFiles(packageDirectory,
		map[string]string{"log_tail.txt": redacted},
		map[string]string{"log_tail.txt": previousProcessLogDescription(previousProcessID)},
	), nil
}

// previousProcessLogDescription is the package description of a dead
// process's log_tail.txt, whichever step read it.
func previousProcessLogDescription(previousProcessID int) string {
	return fmt.Sprintf(
		"The previous inference node process (process id %d) log lines of the "+
			"fifteen minutes before it stopped, read from this host's journal "+
			"because the process died before it could copy its own in-memory log",
		previousProcessID,
	)
}

// writePreviousBootKernelLog writes previous_boot_kernel_log.txt for a
// machine restart report: the kernel log of the boot that ended, read
// again from the source the start read it from, so the whole task table and
// memory dump the context only quotes are in the package. A log that cannot
// be read again costs the file and is recorded in the notes; it never fails
// the error report.
func (c *collector) writePreviousBootKernelLog(
	packageDirectory string, row *LocalRecord,
) map[string]PackageFile {
	previousBootID := row.Report.Error.Context["previous_boot_id"]
	previousStartedAt, err := time.Parse(time.RFC3339Nano, row.Report.Error.Context["previous_started_at"])
	if err != nil {
		c.notes = append(c.notes, fmt.Sprintf(
			"The kernel log of the boot that ended was not read again: the report's "+
				"previous_started_at %q is not a timestamp (%v), so the error report "+
				"package has no %s.",
			row.Report.Error.Context["previous_started_at"], err, previousBootKernelLogFileName,
		))
		return map[string]PackageFile{}
	}
	kernelLog, err := readPreviousBootKernelLog(previousBootID, previousStartedAt)
	if err != nil {
		c.notes = append(c.notes, redaction.RedactSensitiveText(
			"The error report package has no "+previousBootKernelLogFileName+": "+err.Error(),
			collectionNotesLimitBytes,
		))
		return map[string]PackageFile{}
	}
	return c.writeFiles(packageDirectory,
		map[string]string{
			previousBootKernelLogFileName: redaction.RedactSensitiveText(
				kernelLog.Text, containers.ContainerLogLimitBytes,
			),
		},
		map[string]string{
			previousBootKernelLogFileName: "The kernel log of the boot that ended without a shutdown, " +
				"its newest lines, read from " + kernelLog.Source,
		},
	)
}

// readJournalForProcess returns the dead process's own log lines from the
// service manager's journal. Selecting by process id
// needs no service unit name, so an operator configures nothing for this to
// work. A journal that is unavailable is reported with the complete reason
// from every reader tried; it is never silently empty.
//
// It is a package-level seam so a test can replace the journal reader
// through it.
var readJournalForProcess = readJournalForProcessFromServiceManager

func readJournalForProcessFromServiceManager(
	pid int, since, until time.Time,
) (string, error) {
	if platform.HostOS() == platform.OperatingSystemMacOS {
		ctx, cancel := context.WithTimeout(context.Background(), journalReadTimeout)
		defer cancel()
		read, err := hostlog.ReadMacOSLog(ctx, fmt.Sprintf("processID == %d", pid), since, until, journalLogLineCap, 0)
		if err != nil {
			return "", fmt.Errorf( //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
				"No log reader on this host could return the previous inference node process's log lines: %w", err)
		}
		return strings.Join(read.Lines, "\n"), nil
	}
	// The user journal first: an inference node running as an unprivileged
	// service account reads its own user journal without being in
	// systemd-journal. The system journal is the fallback for a node
	// installed as a system service. A host that allows neither is reported
	// with every reason, the journal's refusal among them, never silently
	// empty.
	processMatch := fmt.Sprintf("_PID=%d", pid)
	var failures error
	for _, journal := range []struct {
		name      string
		selection []string
	}{
		{"user journal", []string{"--user", processMatch}},
		{"system journal", []string{processMatch}},
	} {
		lines, err := readProcessJournal(journal.selection, since, until)
		if errors.Is(err, context.Canceled) {
			return "", err
		}
		if err == nil && len(lines) == 0 {
			// The service account's user journal, which a system service
			// never writes, holds no line of the process: the next journal
			// is asked.
			err = fmt.Errorf("the %s holds no log line of process %d", journal.name, pid)
		}
		if err != nil {
			// errors.Join would end each reason with a newline; the reasons
			// stay on one line, each still reachable with errors.As.
			if failures == nil {
				failures = err
			} else {
				failures = fmt.Errorf("%w; %w", failures, err)
			}
			continue
		}
		return strings.Join(lines, "\n"), nil
	}
	return "", fmt.Errorf( //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
		"No journal reader on this host could return the previous inference node process's log lines: %w", failures,
	)
}

// readProcessJournal reads one journal's lines of a process over the window,
// within the collector's journal budget.
func readProcessJournal(selection []string, since, until time.Time) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), journalReadTimeout)
	defer cancel()
	read, err := readJournal(ctx, hostlog.JournalQuery{
		Selection: selection, Since: since, Until: until, MaxLines: journalLogLineCap,
	})
	return read.Lines, err
}

// writeCollectionNotes writes collection_notes.txt: what the collector could
// not gather, and exactly why. The description carries
// the reasons rather than pointing at the file, because it is what an operator
// reads on the error report detail page without downloading anything.
func (c *collector) writeCollectionNotes(packageDirectory string) *PackageFile {
	// The file is redacted, not only its description. A note carries a
	// daemon's, a driver's or a proxy's own words, and those words are where a
	// credential ends up.
	redactedNotes := make([]string, 0, len(c.notes))
	for _, note := range c.notes {
		redactedNotes = append(redactedNotes,
			redaction.RedactSensitiveText(note, collectionNotesLimitBytes),
		)
	}
	joined := strings.Join(redactedNotes, "; ")
	written, failures := writePackageFiles(packageDirectory,
		map[string]string{
			collectionNotesFileName: strings.Join(redactedNotes, "\n") + "\n",
		},
		map[string]string{
			collectionNotesFileName: redaction.RedactSensitiveText(
				"What the collector could not gather on this inference node, and exactly "+
					"why: "+joined,
				collectionNotesLimitBytes,
			),
		},
	)
	for _, failure := range failures {
		// The one file whose failure cannot be recorded in itself, so it goes
		// to the log.
		c.log.Error(fmt.Sprintf(
			"Error report stage 2 could not write the collection notes, which were: %s (%s)",
			joined, redaction.RedactSensitiveText(failure, collectionNotesLimitBytes),
		))
	}
	if file, ok := written[collectionNotesFileName]; ok {
		return &file
	}
	return nil
}

// trimToPackageCap brings the package under its size cap by shrinking
// optional files. Container logs first, then the
// other trimmable files, largest first within each group; each is
// head-truncated, keeping its tail, because the end of a log is where the
// failure is. Nothing is ever deleted and nothing goes below trimFloorBytes:
// a file trimmed below that is no longer evidence. When no candidate is left
// and the package is still over the cap, that is recorded rather than fixed
// by deleting a stack trace.
func (c *collector) trimToPackageCap(
	packageDirectory string,
	files map[string]PackageFile,
	packageSizeLimitBytes int64,
) (map[string]PackageFile, error) {
	trimmed := make(map[string]PackageFile, len(files))
	for pathName, packageFile := range files {
		trimmed[pathName] = packageFile
	}
	// The first size and description per path, kept so a file the loop
	// revisits still advertises what it was, not what the last pass left.
	originals := map[string]PackageFile{}
	for totalPackageBytes(trimmed) > packageSizeLimitBytes {
		candidate, found := nextTrimCandidate(trimmed)
		if !found {
			reason := fmt.Sprintf(
				"The error report package is %d bytes, above the cap of %d bytes. "+
					"Nothing else could be trimmed without cutting a file below %d bytes, "+
					"where it stops being evidence, so the package was kept whole and over "+
					"the cap.",
				totalPackageBytes(trimmed), packageSizeLimitBytes, trimFloorBytes,
			)
			alreadyNoted := false
			for _, note := range c.notes {
				if note == reason {
					alreadyNoted = true
					break
				}
			}
			if !alreadyNoted {
				c.log.Warn("Error report stage 2: " + reason)
				c.notes = append(c.notes, reason)
			}
			return trimmed, nil
		}
		if _, seen := originals[candidate.Path]; !seen {
			originals[candidate.Path] = candidate
		}
		original := originals[candidate.Path]
		newSize, err := truncateKeepingTail(
			packageDiskPath(packageDirectory, candidate.Path),
			maxInt64(candidate.ByteSize/2, trimFloorBytes),
		)
		if err != nil {
			return nil, fmt.Errorf(
				"could not trim the error report package file %s: %w", candidate.Path, err,
			)
		}
		if newSize >= candidate.ByteSize {
			// A truncation that shrank nothing would loop for ever; it cannot
			// happen for a file above the floor, and if it ever did the
			// package is reported, not hung.
			trimmed[candidate.Path] = candidate
			c.notes = append(c.notes, fmt.Sprintf(
				"The error report package file %s could not be trimmed below %d bytes, so "+
					"the package stays above the cap of %d bytes.",
				candidate.Path, candidate.ByteSize, packageSizeLimitBytes,
			))
			return trimmed, nil
		}
		trimmed[candidate.Path] = PackageFile{
			Path:     candidate.Path,
			ByteSize: newSize,
			Description: fmt.Sprintf(
				"%s (trimmed from %d to %d bytes, oldest lines first, to keep the error "+
					"report package under its cap of %d bytes)",
				original.Description, original.ByteSize, newSize, packageSizeLimitBytes,
			),
		}
	}
	return trimmed, nil
}

// nextTrimCandidate is the next file to sacrifice, or false when nothing may
// be trimmed further: trimmable, above the floor, the
// lowest rank first and the largest within it.
func nextTrimCandidate(files map[string]PackageFile) (PackageFile, bool) {
	var best PackageFile
	found := false
	for _, file := range files {
		if file.ByteSize <= trimFloorBytes || !isTrimmable(file.Path) {
			continue
		}
		if !found || trimRank(file.Path) < trimRank(best.Path) ||
			(trimRank(file.Path) == trimRank(best.Path) && file.ByteSize > best.ByteSize) {
			best = file
			found = true
		}
	}
	return best, found
}

func isTrimmable(packageFilePath string) bool {
	for _, prefix := range trimmablePrefixes {
		if strings.HasPrefix(packageFilePath, prefix) {
			return true
		}
	}
	for _, name := range trimmableNames {
		if packageFilePath == name {
			return true
		}
	}
	return false
}

func trimRank(packageFilePath string) int {
	for _, prefix := range trimmablePrefixes {
		if strings.HasPrefix(packageFilePath, prefix) {
			return 0
		}
	}
	return 1
}

// truncateKeepingTail cuts a package file down to about targetBytes, keeping
// its end, and returns the new size. The tail is
// written to a temporary file in the same directory and renamed, so a package
// is never left half-written. The partial first line is dropped when doing so
// keeps the file at or above the floor; at the floor itself the bytes matter
// more than the line boundary.
func truncateKeepingTail(diskPath string, targetBytes int64) (int64, error) {
	content, err := os.ReadFile(diskPath) //nolint:gosec // diskPath is a package payload path the collector constructed
	if err != nil {
		return 0, err
	}
	if int64(len(content)) <= targetBytes {
		return int64(len(content)), nil
	}
	tail := content[int64(len(content))-targetBytes:]
	if newlineIndex := bytes.IndexByte(tail, '\n'); newlineIndex >= 0 &&
		int64(newlineIndex) < int64(len(tail))-1 &&
		int64(len(tail))-int64(newlineIndex)-1 >= trimFloorBytes {
		tail = tail[newlineIndex+1:]
	}
	temporaryPath := filepath.Join(filepath.Dir(diskPath), filepath.Base(diskPath)+".trimming")
	if err := os.WriteFile(temporaryPath, tail, 0o644); err != nil { //nolint:gosec // 0644 keeps the trimmed log operator-readable, matching the source file's mode
		return 0, err
	}
	if err := os.Rename(temporaryPath, diskPath); err != nil {
		return 0, err
	}
	return int64(len(tail)), nil
}

// writeFiles writes package files and reports what landed. A file that could
// not be written costs that one file: the others are
// still written, still listed in manifest.json, and the complete reason for
// the missing one is in collection_notes.txt. A package that advertises
// contents it does not have would be worse than one that says what is absent
// and why.
func (c *collector) writeFiles(
	packageDirectory string, payloads, descriptions map[string]string,
) map[string]PackageFile {
	written, failures := writePackageFiles(packageDirectory, payloads, descriptions)
	for _, failure := range failures {
		reason := redaction.RedactSensitiveText(
			"The error report package has no "+failure, collectionNotesLimitBytes,
		)
		c.log.Error("Error report stage 2: " + reason)
		c.notes = append(c.notes, reason)
	}
	return written
}

// writePackageFiles writes files and reports what landed. Each file is
// written in its own guard and the failures are handed back rather than
// raised.
func writePackageFiles(
	packageDirectory string, payloads, descriptions map[string]string,
) (map[string]PackageFile, []string) {
	written := map[string]PackageFile{}
	failures := []string{}
	for _, pathName := range sortedPayloadPaths(payloads) {
		diskPath := packageDiskPath(packageDirectory, pathName)
		if err := os.MkdirAll(filepath.Dir(diskPath), 0o755); err != nil { //nolint:gosec // 0755 keeps the package tree operator-readable
			failures = append(failures, fmt.Sprintf("%s (%T): %v", pathName, err, err))
			continue
		}
		if err := os.WriteFile(diskPath, []byte(payloads[pathName]), 0o644); err != nil { //nolint:gosec // 0644 keeps the package file operator-readable
			failures = append(failures, fmt.Sprintf("%s (%T): %v", pathName, err, err))
			continue
		}
		information, err := os.Stat(diskPath)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s (%T): %v", pathName, err, err))
			continue
		}
		written[pathName] = PackageFile{
			Path:        pathName,
			ByteSize:    information.Size(),
			Description: descriptions[pathName],
		}
	}
	return written, failures
}

// redactedJSON is one JSON-shaped payload with every free-text value redacted.
// Redaction is applied to the structure rather than to
// the finished text so that the file stays valid JSON whatever a value
// contained. `Env` is Docker's NAME=value list and goes through the
// environment redactor; a value under a secret-named key is replaced whole,
// because the key alone says it is a secret.
func redactedJSON(value any, depth int) any {
	if depth >= jsonDepthLimit {
		// Never the raw sub-tree: what the walk stopped walking is unredacted,
		// and writing it through would put exactly the values this walk exists
		// to find into the package. The marker says a reader is looking at a
		// bounded rendering.
		return depthLimitMarker
	}
	switch typed := value.(type) {
	case map[string]any:
		redacted := make(map[string]any, len(typed))
		for name, item := range typed {
			if name == "Env" {
				if entries, ok := item.([]any); ok {
					rendered := make([]string, 0, len(entries))
					for _, entry := range entries {
						if text, isText := entry.(string); isText {
							rendered = append(rendered, text)
						} else {
							rendered = append(rendered, fmt.Sprintf("%v", entry))
						}
					}
					redacted[name] = redaction.RedactEnvironmentEntries(rendered)
					continue
				}
			}
			if redaction.SecretNamePattern.MatchString(name) {
				redacted[name] = redaction.Redacted
				continue
			}
			redacted[name] = redactedJSON(item, depth+1)
		}
		return redacted
	case []any:
		rendered := make([]any, 0, len(typed))
		for _, item := range typed {
			rendered = append(rendered, redactedJSON(item, depth+1))
		}
		return rendered
	case string:
		return redaction.RedactSensitiveText(typed, redaction.DefaultTextLimit)
	default:
		return value
	}
}

// redactedJSONText renders one JSON-shaped payload as indented text with
// every free-text value redacted.
func redactedJSONText(value any) (string, error) {
	encoded, err := json.MarshalIndent(redactedJSON(value, 0), "", "  ")
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// jsonObjectForRow renders one row model as the JSON object its JSON tags
// spell, so the redaction walk and the snapshot
// both see plain JSON values — a row handed over as its struct would reach
// the walk's pass-through branch and none of its strings would be redacted.
func jsonObjectForRow(row any) (map[string]any, error) {
	encoded, err := json.Marshal(row)
	if err != nil {
		return nil, fmt.Errorf("could not render a state row for the snapshot: %w", err)
	}
	var object map[string]any
	if err := json.Unmarshal(encoded, &object); err != nil {
		return nil, fmt.Errorf("could not decode a rendered state row: %w", err)
	}
	return object, nil
}

// jsonObjectsForRows is jsonObjectForRow over a listing, in the store's order.
func jsonObjectsForRows(rows []any) ([]any, error) {
	rendered := make([]any, 0, len(rows))
	for _, row := range rows {
		entry, err := jsonObjectForRow(row)
		if err != nil {
			return nil, err
		}
		rendered = append(rendered, entry)
	}
	return rendered, nil
}

func mergePackageFiles(into, from map[string]PackageFile) {
	for pathName, packageFile := range from {
		into[pathName] = packageFile
	}
}

func sortedPackagePaths(files map[string]PackageFile) []string {
	paths := make([]string, 0, len(files))
	for pathName := range files {
		paths = append(paths, pathName)
	}
	sort.Strings(paths)
	return paths
}

func sortedPayloadPaths(payloads map[string]string) []string {
	paths := make([]string, 0, len(payloads))
	for pathName := range payloads {
		paths = append(paths, pathName)
	}
	sort.Strings(paths)
	return paths
}

func totalPackageBytes(files map[string]PackageFile) int64 {
	var total int64
	for _, packageFile := range files {
		total += packageFile.ByteSize
	}
	return total
}

// packageDiskPath is one package file path's location on this node's disk:
// package paths are always slash-separated (they travel in manifest.json),
// and the disk spelling follows the platform.
func packageDiskPath(packageDirectory, packageFilePath string) string {
	return filepath.Join(packageDirectory, filepath.FromSlash(packageFilePath))
}

func maxInt64(first, second int64) int64 {
	if first > second {
		return first
	}
	return second
}
