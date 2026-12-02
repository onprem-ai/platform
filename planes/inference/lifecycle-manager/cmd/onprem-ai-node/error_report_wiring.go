// The composition root of the lifecycle manager's error-report
// machinery — the wiring of every landed seam into the running node.
//
// What lives here, in binding order:
//
//   - the three rings, for the life of the process, and the log ring
//     installed over the node's own stderr sink;
//   - the writer over the durable rows and the event outbox, with the
//     collector launcher bound as its one collector start, installed
//     process-wide;
//   - the startup bookkeeping, every step guarded: sweep what a previous
//     run left staged, mark the reports it left half-written PARTIAL,
//     report its unclean shutdown, then write this run's start marker;
//   - the file-transfer client reading the same settings source the writer
//     reads, and the compute-device process command handler;
//   - the attachment to the node's connection to the control plane: the
//     two dispatch handlers, the rejection recorder and the replay site
//     recorder, the command handler's own capture, the rings' connection
//     feed, and the telemetry ring;
//   - the replica reconciler's failure recorder, bound to the process's
//     writer with the report's domain, operation and involved ids;
//   - the shutdown order: the writer's bounded drain, the start marker's
//     removal, the process writer cleared, the log ring uninstalled.
//
// Every binding is a landed seam; nothing here implements error-report
// behavior, it composes it. A failure to compose names the seam it could
// not bind.
package main

import (
	"context"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelimages"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"log/slog"
	"maps"
	"os"
	"strings"
	"sync"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/computedeviceprocesses"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/dcgm"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/filetransfers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware/nvidia"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeevents"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/telemetry"
)

// errorReportWiring is the composition root: the pieces the node's start
// binds, in bind order, and the teardown that unbinds them. It is built in
// stages — the rings exist before the identity does, the writer before the
// management client — so the teardown must tolerate a start that failed
// partway, which is also why every field after the rings is nil until its
// bind step ran.
type errorReportWiring struct {
	dataDirectory string
	databasePath  string
	bootID        string
	version       string
	logger        *slog.Logger
	// sink is the stderr sink the node owns; the log ring is installed by
	// wrapping it, and uninstalling is restoring it.
	sink  slog.Handler
	rings *errorreports.Rings
	// nodeSettings is the configuration this wiring was built from, written
	// once at construction and read only at bind time — the reconnect
	// bounds and the Docker probe timeout are the two fields the
	// composition needs after the rings exist.
	nodeSettings config.Settings

	// Bound by bindState, once the identity, the durable state and the
	// outbox exist.
	store           *state.Store
	outbox          *nodeevents.Outbox
	inferenceNodeID string
	launcher        *errorreports.Launcher
	writer          *errorreports.Writer
	transferClient  *filetransfers.Client
	// deploymentPlans is the node's one deployment plan store: the transfer
	// client fetches plan files into it, and the workload observer reports
	// the plans it holds.
	deploymentPlans *deploymentplans.Store
	commandHandler  *computedeviceprocesses.CommandHandler
	// auditRecorder writes the node's audit ledger rows through the same
	// state store; bound by bindState, used by the startup bookkeeping to
	// record a detected unclean shutdown.
	auditRecorder *audit.Recorder

	mu sync.Mutex
	// desiredStateInForce is the desired state the node is currently
	// running — the answer the error-report settings source reads, never a
	// database lookup. Seeded from the persisted state at startup,
	// refreshed by every accepted revision.
	desiredStateInForce *platformv1.DesiredState
	// client is the node's connection, once it exists; the observed
	// revision source reads it, 0 before.
	client *managementstream.Client
	// waitingReplicas answers which replicas wait for a model weight or a
	// model image, for their reports; nil until setWaitingReplicaSource.
	waitingReplicas waitingReplicaSource
	// machineRestartStops are the replicas the start found stopped after
	// repeated machine restarts, handed to the replica reconciler.
	machineRestartStops []errorreports.MachineRestartStop
}

// installErrorReportRings builds the three rings and installs the log ring
// over a sink this node owns — the first error-report act of the node's
// start, so every line the node logs from here on is in the ring a package
// copies, for the life of the process and not the life of a connection: a
// failure at second zero of a reconnect still has the fifteen minutes
// before it.
//
// The sink is built here rather than taken from slog.Default() because
// wrapping the default handler routes every line back through the log
// package's default output and around into the ring forever — the trap the
// ring's own doc names. The returned logger is what the node logs through;
// the returned sink is what shutdown restores.
func installErrorReportRings() (rings *errorreports.Rings, logger *slog.Logger, sink slog.Handler) {
	sink = slog.NewTextHandler(os.Stderr, nil)
	rings = errorreports.NewRings()
	logger = slog.New(rings.Log.WrapHandler(sink))
	slog.SetDefault(logger)
	return rings, logger, sink
}

// newErrorReportWiring builds the composition root around rings the caller
// installed over sink (see installErrorReportRings). Only the process-wide
// pieces exist afterwards; bindState builds the durable-state pieces.
func newErrorReportWiring(
	settings config.Settings, logger *slog.Logger, sink slog.Handler, rings *errorreports.Rings,
) *errorReportWiring {
	return &errorReportWiring{
		dataDirectory: settings.InferenceNodeDataDirectory,
		databasePath:  settings.InferenceNodeDatabasePath,
		bootID:        settings.BootID,
		version:       settings.Version,
		logger:        logger,
		sink:          sink,
		rings:         rings,
		nodeSettings:  settings,
	}
}

// bindState builds everything that needs the node's identity, durable
// state and event outbox: the collector launcher, the writer installed
// process-wide, the file-transfer client, and the compute-device process
// command handler.
func (w *errorReportWiring) bindState(
	store *state.Store,
	outbox *nodeevents.Outbox,
	inferenceNodeID string,
	auditRecorder *audit.Recorder,
	deploymentPlans *deploymentplans.Store,
) {
	w.store = store
	w.deploymentPlans = deploymentPlans
	w.outbox = outbox
	w.inferenceNodeID = inferenceNodeID
	w.auditRecorder = auditRecorder

	// The collector launcher, constructed once per writer and bound as its
	// CollectorLauncher — the one place a collector can be started. The
	// writer guards the launch; the launcher awaits the child under the
	// collector concurrency slots.
	w.launcher = errorreports.NewLauncher(errorreports.LauncherDependencies{
		DataDirectory: w.dataDirectory,
		DatabasePath:  w.databasePath,
		Store:         store,
		Outbox:        outbox,
		Log:           w.logger,
	})

	// The writer over the same settings source, rows and outbox the rest of
	// this composition reads.
	w.writer = errorreports.BuildErrorReportWriter(errorreports.WriterDependencies{
		Store:                 store,
		Settings:              w.resolveSettings,
		Outbox:                outbox,
		Rings:                 w.rings,
		InferenceNodeID:       inferenceNodeID,
		InferenceNodeRelease:  w.version,
		Collector:             w.launcher.Launch,
		ObservedStateRevision: w.observedDesiredStateRevision,
		Log:                   w.logger,
	})
	// Installed process-wide, without displacing a writer that is already
	// there: the triggers read it from anywhere on this node.
	errorreports.SetErrorReportWriter(w.writer, false)

	// The file-transfer client: the same settings source the writer uses,
	// so it looks for a package exactly where the collector put it,
	// including after a desired state moved the directory; the node's
	// reconnect bounds as its backoff bounds; and the process-wide
	// unexpected-exception wrapper as its defect capture (spec §8.2). Its
	// per-connection attach — the completion sender and the control-plane
	// address to dial — happens inside the management client, on every
	// connection.
	nodeSettings := w.nodeSettings
	w.transferClient = filetransfers.NewClient(filetransfers.Dependencies{
		PackageUploadBytesPerSecond: w.nodeSettings.ErrorReportPackageUploadBytesPerSecond,
		DeploymentPlans:             deploymentPlans,
		Packages:                    store,
		ErrorReportSettings:         w.resolveSettings,
		InferenceNodeID:             inferenceNodeID,
		// The deployment console logs' directory, where a finished stream's
		// file is found for its archive; a directory that could not be
		// created holds no file, and every archive request is answered as
		// unavailable.
		ConsoleLogDirectory:   consoleLogDirectoryOf(w.dataDirectory),
		InitialBackoffSeconds: nodeSettings.ReconnectInitialSeconds,
		MaximumBackoffSeconds: nodeSettings.ReconnectMaxSeconds,
		// The node's own certificate and trust bundle, read at every dial:
		// the transfer channel presents the node's certificate like the
		// management stream.
		Credentials:   grpctransport.FromDirectory(nodeidentity.In(w.dataDirectory), nodeSettings.OutboundProxy),
		OutboundProxy: nodeSettings.OutboundProxy,
		CaptureUnexpectedException: func(
			ctx context.Context,
			site filetransfers.CaptureSite,
			work func(ctx context.Context) error,
		) error {
			// The capture-site fields are the trigger Site's fields; the
			// copy exists because the transfer package must stay buildable
			// beside the error-report package it is wired to.
			return errorreports.CaptureUnexpectedException(ctx, errorreports.Site{
				Domain:            site.Domain,
				Operation:         site.Operation,
				InvolvedObjectIDs: site.InvolvedObjectIDs,
			}, work)
		},
		Log: w.logger,
	})

	// The compute-device process command handler over the same state the
	// service reads and the same providers the node's hardware loop
	// samples with — one implementation, two callers, so an operator at a
	// shell and an operator in the UI can never read two answers.
	w.commandHandler = computedeviceprocesses.NewCommandHandler(
		computedeviceprocesses.ServiceDependencies{
			Settings: computedeviceprocesses.Settings{
				InferenceNodeDatabasePath: w.databasePath,
				DockerProbeTimeoutSeconds: nodeSettings.DockerProbeTimeoutSeconds,
				Getenv:                    os.Getenv,
			},
			State: store,
			Providers: func() []hardware.Provider {
				_, providers := hardwareProviders(nodeSettings)
				return providers
			},
		},
		w.logger,
	)
}

// startBookkeeping runs the node's error-report bookkeeping at start, in
// this order and guarded step by step:
//
//  1. sweep what a previous run left staged for transfer — housekeeping
//     for disk, deliberately first, so a package directory this service
//     account cannot read costs none of the steps an operator learns a
//     death from;
//  2. mark the error reports a stopped run left PENDING PARTIAL, before
//     this run writes any of its own;
//  3. report the previous process's unclean shutdown, if it left a marker;
//  4. write this run's start marker, after the previous marker was
//     consumed, so the marker being replaced is never mistaken for the one
//     being reported.
//
// Every failure is logged with its complete reason and the node starts
// anyway: capture bookkeeping never stops the node it exists to explain,
// and a node that refuses to start over its own error reporting cannot be
// diagnosed from the control plane at all.
func (w *errorReportWiring) startBookkeeping(ctx context.Context) {
	resolved, settingsErr := w.resolveSettings(ctx)
	if settingsErr != nil {
		w.logger.Error(fmt.Sprintf(
			"This inference node could not resolve where its error report packages go, "+
				"so it could not delete the ones a previous run left staged for transfer; "+
				"they occupy disk until a later start deletes them (%T): %v",
			settingsErr, settingsErr))
	} else {
		// The sweep lives in the transfer package beside the staging
		// directory it sweeps: guarded on its own, and first — housekeeping
		// for disk, never a reason a node refuses to start.
		filetransfers.SweepStagedTransfers(ctx, resolved.PackageDirectory, w.logger)
	}
	if _, err := errorreports.MarkInterruptedErrorReportsPartial(
		ctx, w.store, w.outbox, w.observedDesiredStateRevision(),
	); err != nil {
		w.logBookkeepingFailure("mark the error report packages a stopped run left incomplete PARTIAL", err)
	}
	// The unclean-shutdown report removes the previous marker itself and
	// logs its own reasons; it never fails the node start. A detection is
	// one audit ledger row (the node.unclean-shutdown-detected action of
	// docs/architecture/audit-log.md), attributed to the detecting code and naming the error
	// report that carries the detail; a row that cannot be written is
	// logged with its complete reason and the node still starts — the
	// bookkeeping rule this whole function runs under.
	outcome := errorreports.ReportUncleanShutdownIfMarked(w.dataDirectory, w.replicasStarting(ctx))
	w.mu.Lock()
	w.machineRestartStops = outcome.MachineRestartStops
	w.mu.Unlock()
	if errorReportID := outcome.ErrorReportID; errorReportID != "" && w.auditRecorder != nil {
		if err := w.auditRecorder.RecordNodeUncleanShutdownDetected(ctx, w.inferenceNodeID, errorReportID); err != nil {
			w.logger.Error(fmt.Sprintf(
				"This inference node detected that its previous process did not shut down cleanly, "+
					"but could not record the detection in its audit log (%T): %v; the error report "+
					"itself was written and reaches the control plane",
				err, err))
		}
	}
	if err := errorreports.WriteStartMarker(w.dataDirectory, os.Getpid(), w.bootID, w.version); err != nil {
		w.logBookkeepingFailure("write this run's start marker", err)
	}
}

// replicasStarting are the replicas the previous process was starting when
// it ended, read from the replica rows before the adoption sweep removes the
// ones whose start was interrupted, each with the model name the desired
// state in force gives it. A failed read is logged with its consequence and
// names no replica: the death is still reported, and no replica is stopped
// for it.
func (w *errorReportWiring) replicasStarting(ctx context.Context) []errorreports.ReplicaAtMachineRestart {
	if w.store == nil {
		return nil
	}
	rows, err := w.store.ListInferenceServiceReplicas(ctx)
	if err != nil {
		w.logger.Error(fmt.Sprintf(
			"This inference node could not read which replicas were starting when its previous "+
				"process ended, so a restart streak cannot name them or stop one (%T): %v", err, err))
		return nil
	}
	routingModelIDs := map[string]string{}
	w.mu.Lock()
	for _, spec := range w.desiredStateInForce.GetInferenceServiceReplicas() {
		routingModelIDs[spec.GetInferenceServiceReplicaId()] = spec.GetRoutingModelId()
	}
	w.mu.Unlock()
	var starting []errorreports.ReplicaAtMachineRestart
	for _, row := range rows {
		if !errorreports.IsStartingPhase(row.Phase) {
			continue
		}
		starting = append(starting, errorreports.ReplicaAtMachineRestart{
			InferenceServiceReplicaID: row.InferenceServiceReplicaID,
			InferenceServiceID:        row.InferenceServiceID,
			RoutingModelID:            routingModelIDs[row.InferenceServiceReplicaID],
			SpecFingerprint:           row.SpecFingerprint,
			Phase:                     row.Phase,
		})
	}
	return starting
}

// startMachineRestartStops are the replicas the start does not start again
// after repeated machine restarts; nil until startBookkeeping ran.
func (w *errorReportWiring) startMachineRestartStops() []errorreports.MachineRestartStop {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.machineRestartStops
}

// logBookkeepingFailure is the guard's one message for a failed startup
// step: the node starts anyway, and the consequence — an unclean shutdown
// may go unreported — is the thing an operator must be told.
func (w *errorReportWiring) logBookkeepingFailure(step string, err error) {
	w.logger.Error(fmt.Sprintf(
		"This inference node could not %s at start; it is starting anyway and an "+
			"unclean shutdown may go unreported until the next start (%T): %v",
		step, err, err))
}

// setDesiredState moves the desired state in force. The persisted state
// seeds it at startup — before the first connection, this node considers
// the revision it remembers in force, and the previous run's staged
// transfers and interrupted packages live under the directory that state
// configured — and every accepted revision refreshes it from the
// desired-state observer.
func (w *errorReportWiring) setDesiredState(desiredState *platformv1.DesiredState) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.desiredStateInForce = desiredState
}

// resolveSettings is the error-report settings source the writer, the
// transfer client and the startup sweep share: where packages go and how
// many bytes this node may keep, read from the desired state in force —
// never the database. Resolution never fails: a nil
// desired state means both defaults, so the first failure of a
// never-connected node still writes a package, and a configured relative
// directory is refused and logged by the resolver itself.
func (w *errorReportWiring) resolveSettings(
	ctx context.Context,
) (errorreports.ResolvedSettings, error) {
	w.mu.Lock()
	desiredState := w.desiredStateInForce
	w.mu.Unlock()
	return errorreports.ResolveErrorReportSettings(desiredState, w.dataDirectory), nil
}

// observedDesiredStateRevision is the revision the node currently reports,
// 0 before the client exists or when it cannot be read — an event stamped
// 0 is worth far more than no event.
func (w *errorReportWiring) observedDesiredStateRevision() uint64 {
	w.mu.Lock()
	client := w.client
	w.mu.Unlock()
	if client == nil {
		return 0
	}
	return client.Status().DesiredStateRevision
}

// attachToClient binds the composition to the node's connection to the
// control plane: the two dispatch handlers — their
// per-connection attach, and their ordered drain at shutdown, happen
// inside the client — the unexpected-exception capture around every
// control-plane message's handling and the recorder for the client's own
// loop failures, the recorder rejected desired states are durably
// recorded through, the recorder the startup replay's whole failure
// sites are reported through, the command handler's own capture for the
// compute-device process commands that run outside this client's receive
// loop, the rings' connection feed, and the telemetry ring,
// which records every telemetry message into the rings before it is sent,
// so a package's metrics_history.prom holds the fifteen minutes before a
// failure.
func (w *errorReportWiring) attachToClient(client *managementstream.Client, metrics *telemetry.Metrics) {
	w.mu.Lock()
	w.client = client
	w.mu.Unlock()
	// The adapters exist because Go interface satisfaction needs identical
	// parameter types: the landed transfer client and command handler spell
	// their attach seams with their own named function types
	// (filetransfers.CompletionSender, computedeviceprocesses.Deliver),
	// and the management client's structural interfaces spell plain
	// function types so they import neither package. The conversions are
	// the whole adapter — no behavior, one boundary each way.
	client.SetFileTransferHandler(transferHandlerAdapter{client: w.transferClient})
	client.SetComputeDeviceProcessHandler(commandHandlerAdapter{handler: w.commandHandler})
	client.SetConnectionRecorder(w.rings.Connection)
	// The process-wide unexpected-exception machinery on this client's own
	// two report sites: the capture that wraps the handling of every
	// control-plane message, and the recorder for the first failure of a
	// delivery streak — both with the inference-nodes domain and the
	// operation the client spells, and both no-ops for a client built
	// without them.
	client.SetUnexpectedExceptionCapture(func(
		ctx context.Context, operation string, work func(ctx context.Context) error,
	) error {
		return errorreports.CaptureUnexpectedException(ctx, errorreports.Site{
			Domain:    errorreports.DomainInferenceNodes,
			Operation: operation,
		}, work)
	})
	client.SetUnexpectedExceptionRecorder(func(
		ctx context.Context, err error, operation string,
	) string {
		return errorreports.RecordUnexpectedException(ctx, err, errorreports.Site{
			Domain:    errorreports.DomainInferenceNodes,
			Operation: operation,
		})
	})
	// The recorder rejected desired states are durably recorded through: a
	// state this node refused is a handled failure an operator must see, so
	// the same code and reason the REJECTED result carries reach one error
	// report naming this node and the refused revision — the copy of the
	// failure detail exists because the client's seam shape must stay
	// buildable beside the error-report package it is wired to, like every
	// adapter above.
	client.SetReconciliationFailureRecorder(func(
		ctx context.Context, failure managementstream.ReconciliationFailure,
	) string {
		return errorreports.RecordReconciliationFailure(ctx, errorreports.ReconciliationFailure{
			Domain:    failure.Domain,
			Operation: failure.Operation,
			Error: errorreports.ErrorDetail{
				Code:      failure.Code,
				Message:   failure.Message,
				Retryable: failure.Retryable,
			},
			InvolvedObjectIDs: failure.InvolvedObjectIDs,
		})
	})
	// The recorder the startup replay's failures are reported through —
	// whole sites, spelled by the client (replay.go): the report's domain,
	// operation and involved ids are the replay's own; the composition adds
	// only the writer behind them.
	client.SetUnexpectedExceptionSiteRecorder(func(
		ctx context.Context, err error, site managementstream.Site,
	) string {
		return errorreports.RecordUnexpectedException(ctx, err, errorreports.Site{
			Domain:            site.Domain,
			Operation:         site.Operation,
			InvolvedObjectIDs: site.InvolvedObjectIDs,
		})
	})
	// The compute-device process command handler's own capture: a command
	// runs on its own goroutine outside this client's receive loop, so the
	// capture above never sees what a command's work raised — the handler's
	// own seam is what turns a command defect into an error report, with
	// the operation commandOperation spells in the operator's words (GPU,
	// per the debug guides' wording mapping).
	w.commandHandler.SetUnexpectedExceptionCapture(func(
		ctx context.Context, operation string, work func(ctx context.Context) error,
	) error {
		return errorreports.CaptureUnexpectedException(ctx, errorreports.Site{
			Domain:    errorreports.DomainInferenceNodes,
			Operation: operation,
		}, work)
	})
	client.SetOnTelemetry(w.telemetryObserver(metrics))
}

// telemetryObserver is the observer the node's telemetry feed runs through:
// every telemetry message is recorded into the rings before it is sent, so
// a package's metrics_history.prom holds the fifteen minutes before a
// failure, and the live metrics exposition stays current.
func (w *errorReportWiring) telemetryObserver(
	metrics *telemetry.Metrics,
) func(sample *platformv1.NodeTelemetry) {
	return func(sample *platformv1.NodeTelemetry) {
		w.rings.Telemetry.Record(sample, sample.GetObservedAt().AsTime())
		metrics.Update(sample)
	}
}

// transferHandlerAdapter binds *filetransfers.Client to the management
// client's FileTransferHandler seam.
type transferHandlerAdapter struct{ client *filetransfers.Client }

func (a transferHandlerAdapter) HandleFileTransferRequest(
	ctx context.Context, request *platformv1.FileTransferRequest,
) {
	a.client.HandleFileTransferRequest(ctx, request)
}

func (a transferHandlerAdapter) Attach(
	sender func(context.Context, *platformv1.InferenceNodeMessage) error,
	controlPlaneAddress string,
) {
	a.client.Attach(filetransfers.CompletionSender(sender), controlPlaneAddress)
}

func (a transferHandlerAdapter) Detach() { a.client.Detach() }

func (a transferHandlerAdapter) BeginShutdown() { a.client.BeginShutdown() }

func (a transferHandlerAdapter) Drain(ctx context.Context, timeout time.Duration) []string {
	return a.client.Drain(ctx, timeout)
}

// commandHandlerAdapter binds *computedeviceprocesses.CommandHandler to the
// management client's ComputeDeviceProcessHandler seam.
type commandHandlerAdapter struct {
	handler *computedeviceprocesses.CommandHandler
}

func (a commandHandlerAdapter) HandleInspection(request *platformv1.ComputeDeviceProcessRequest) {
	a.handler.HandleInspection(request)
}

func (a commandHandlerAdapter) HandleTermination(
	request *platformv1.TerminateComputeDeviceProcessRequest,
) {
	a.handler.HandleTermination(request)
}

func (a commandHandlerAdapter) Attach(
	deliver func(context.Context, *platformv1.InferenceNodeMessage) error,
) {
	a.handler.Attach(computedeviceprocesses.Deliver(deliver))
}

func (a commandHandlerAdapter) Detach() { a.handler.Detach() }

func (a commandHandlerAdapter) Drain(timeout time.Duration) { a.handler.Drain(timeout) }

// reportAdoptionFailure records the restart-adoption sweep's failure as
// this node's own defect: nothing an operator did caused it, and the report
// gives them the package to hand over. The composition root calls it when
// the reconciler's Initialize fails; the node still starts, and the next
// reconcile re-drives whatever the sweep could not classify. Returns the
// error report id ("" when no writer is installed).
func (w *errorReportWiring) reportAdoptionFailure(ctx context.Context, err error) string {
	return errorreports.RecordUnexpectedException(ctx, err, errorreports.Site{
		Domain:    errorreports.DomainInferenceNodes,
		Operation: "adopt replicas after restart",
	})
}

// bindModelWeightErrorReports binds the model-weights reconciler's failure
// recorder: a download failure (or the downloader-did-not-start defect)
// becomes one error report naming the weight directory and its provider,
// with the report's own domain and operation, and the id returned to the
// reconciler for its event. The report names the replicas that wait for
// the weights (waiting_replicas), and when one inference service waits,
// its ids are involved ids of the report, so the control plane pins the
// deployed profile to it.
func (w *errorReportWiring) bindModelWeightErrorReports(weights *modelweights.Reconciler) {
	weights.SetErrorReportRecorder(func(code, message string, retryable bool, errorContext map[string]string) string {
		involvedObjectIDs := map[string]string{}
		for _, key := range []string{"model_weight_directory", "provider"} {
			if value, ok := errorContext[key]; ok {
				involvedObjectIDs[key] = value
			}
		}
		if source := w.waitingReplicaSourceInUse(); source != nil {
			if directory := errorContext["model_weight_directory"]; directory != "" {
				errorContext = withWaitingReplicas(errorContext, involvedObjectIDs,
					source.ReplicasNeedingModelWeightDirectory(directory))
			}
		}
		return errorreports.RecordReconciliationFailure(
			context.Background(),
			errorreports.ReconciliationFailure{
				Domain:    errorreports.DomainModelWeights,
				Operation: "reconcile model weight download",
				Error: errorreports.ErrorDetail{
					Code:      code,
					Message:   message,
					Retryable: retryable,
					Context:   errorContext,
				},
				InvolvedObjectIDs: involvedObjectIDs,
			},
		)
	})
}

// bindModelImageErrorReports binds the model-images reconciler's failure
// recorder: a terminal pull failure or digest mismatch becomes one error
// report naming the image and its reference, and the replicas that wait
// for the image (waiting_replicas, and the one waiting inference service's
// ids as involved ids, as for a model weight).
func (w *errorReportWiring) bindModelImageErrorReports(images *modelimages.Reconciler) {
	images.SetErrorReportRecorder(func(code, message string, retryable bool, errorContext map[string]string) string {
		involvedObjectIDs := map[string]string{}
		for _, key := range []string{"model_image_id", "image_reference"} {
			if value, ok := errorContext[key]; ok {
				involvedObjectIDs[key] = value
			}
		}
		if source := w.waitingReplicaSourceInUse(); source != nil {
			if modelImageID := errorContext["model_image_id"]; modelImageID != "" {
				errorContext = withWaitingReplicas(errorContext, involvedObjectIDs,
					source.ReplicasNeedingModelImage(modelImageID))
			}
		}
		return errorreports.RecordReconciliationFailure(
			context.Background(),
			errorreports.ReconciliationFailure{
				Domain:    errorreports.DomainModelImages,
				Operation: "reconcile model image pull",
				Error: errorreports.ErrorDetail{
					Code:      code,
					Message:   message,
					Retryable: retryable,
					Context:   errorContext,
				},
				InvolvedObjectIDs: involvedObjectIDs,
			},
		)
	})
}

// waitingReplicaSource answers which inference service replicas need a
// model weight directory or a model image: the replica reconciler, which
// holds the replicas of the desired state with their specs.
type waitingReplicaSource interface {
	ReplicasNeedingModelWeightDirectory(modelWeightDirectory string) []reconciliation.WaitingReplica
	ReplicasNeedingModelImage(modelImageID string) []reconciliation.WaitingReplica
}

// setWaitingReplicaSource binds the replica reconciler the model weight and
// model image reports ask which replicas wait for them. Until it is bound,
// those reports carry no waiting_replicas.
func (w *errorReportWiring) setWaitingReplicaSource(source waitingReplicaSource) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.waitingReplicas = source
}

// waitingReplicaSourceInUse is the bound waiting-replica source; nil before
// setWaitingReplicaSource ran.
func (w *errorReportWiring) waitingReplicaSourceInUse() waitingReplicaSource {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.waitingReplicas
}

// withWaitingReplicas is a download's or a pull's error context with the
// replicas that wait for it (waiting_replicas): each by its full id, with
// its inference service and its phase, or "none" when no replica needs it.
// When the replicas belong to one inference service, its id joins the
// report's involved ids, and so does the replica's id when it is the only
// one: the control plane reads them to pin the deployed profile to the
// report. The caller's context is not changed.
func withWaitingReplicas(
	errorContext, involvedObjectIDs map[string]string, replicas []reconciliation.WaitingReplica,
) map[string]string {
	withReplicas := make(map[string]string, len(errorContext)+1)
	maps.Copy(withReplicas, errorContext)
	if len(replicas) == 0 {
		withReplicas[knownerrors.WaitingReplicas] = "none: no inference service replica on this inference node needs it"
		return withReplicas
	}
	described := make([]string, 0, len(replicas))
	services := map[string]bool{}
	for _, replica := range replicas {
		described = append(described, fmt.Sprintf("%s (inference service %s, %s)",
			replica.InferenceServiceReplicaID, replica.InferenceServiceID,
			strings.TrimPrefix(replica.Phase, "INFERENCE_SERVICE_REPLICA_PHASE_")))
		services[replica.InferenceServiceID] = true
	}
	withReplicas[knownerrors.WaitingReplicas] = strings.Join(described, "; ")
	if len(services) == 1 && replicas[0].InferenceServiceID != "" {
		involvedObjectIDs["inference_service_id"] = replicas[0].InferenceServiceID
		if len(replicas) == 1 {
			involvedObjectIDs["inference_service_replica_id"] = replicas[0].InferenceServiceReplicaID
		}
	}
	return withReplicas
}

// replicaErrorReportRecorder is the closure bound to the replica
// reconciler's failure seam: the reconciler's own failure detail becomes
// one error report with the report's domain, operation and involved ids
// — the inference_service_id resolved from the durable row the reconciler
// itself persists (the composition root cannot read the reconciler's
// private state, and the reconciler's public observation is not an option
// here: it probes every container on this node, from inside a failure
// path). The id it returns is the one the FAILED event carries.
func (w *errorReportWiring) replicaErrorReportRecorder() func(code, message string, retryable bool, errorContext map[string]string) string {
	return func(code, message string, retryable bool, errorContext map[string]string) string {
		involvedObjectIDs := map[string]string{}
		if replicaID, ok := errorContext["inference_service_replica_id"]; ok {
			involvedObjectIDs["inference_service_replica_id"] = replicaID
		}
		// A replica refused before it was stored has no durable row; its
		// failure names its service itself.
		if serviceID := errorContext["inference_service_id"]; serviceID != "" {
			involvedObjectIDs["inference_service_id"] = serviceID
		} else {
			w.addInferenceServiceID(context.Background(), involvedObjectIDs)
		}
		return errorreports.RecordReconciliationFailure(
			context.Background(),
			errorreports.ReconciliationFailure{
				Domain:    errorreports.DomainInferenceServices,
				Operation: "reconcile inference service replica",
				Error: errorreports.ErrorDetail{
					Code:      code,
					Message:   message,
					Retryable: retryable,
					Context:   errorContext,
				},
				InvolvedObjectIDs: involvedObjectIDs,
			},
		)
	}
}

// addInferenceServiceID resolves the service a failed replica belongs to
// from the durable row, so the report's involved ids carry both the
// replica and its service. A row that is gone — a concurrent removal
// won the race — or a read that failed leaves the replica id alone, and
// the miss is logged rather than silently dropped.
func (w *errorReportWiring) addInferenceServiceID(ctx context.Context, involvedObjectIDs map[string]string) {
	replicaID := involvedObjectIDs["inference_service_replica_id"]
	if replicaID == "" || w.store == nil {
		return
	}
	rows, err := w.store.ListInferenceServiceReplicas(ctx)
	if err != nil {
		w.logger.Warn(fmt.Sprintf(
			"Could not read which inference service the failed replica %s belongs to, "+
				"so its error report names the replica alone (%T): %v",
			replicaID, err, err))
		return
	}
	for _, row := range rows {
		if row.InferenceServiceReplicaID == replicaID {
			involvedObjectIDs["inference_service_id"] = row.InferenceServiceID
			return
		}
	}
	w.logger.Warn(fmt.Sprintf(
		"The row of the failed replica %s is no longer on this inference node, so its "+
			"error report names the replica alone",
		replicaID))
}

// shutdown runs the node's error-report teardown in order: the writer's
// bounded drain — the management client has already stopped, and its
// ordered Stop drained the compute-device commands and the file transfers
// while its stream was still up — then the start marker's removal, a
// failure logged with its exact consequence; then the process's writer is
// cleared and the log ring is uninstalled by restoring the sink the node
// owns. Every step is guarded: teardown never becomes the reason a stopped
// node cannot exit.
//
// The drain runs on a fresh context: the stopping signal has already fired
// by the time this runs, and the drain's waits are bounded by their own
// timeouts, not by the signal — a drain entitled to ten seconds gets all
// ten.
func (w *errorReportWiring) shutdown() {
	if w.writer != nil {
		w.writer.Drain(context.Background(), errorreports.ShutdownDrainTimeout)
	}
	if err := errorreports.RemoveStartMarker(w.dataDirectory); err != nil {
		w.logger.Error(fmt.Sprintf(
			"This inference node could not remove its start marker at %s, so its "+
				"next start will report an unclean shutdown that did not happen (%T): %v",
			w.dataDirectory, err, err))
	}
	errorreports.SetErrorReportWriter(nil, false)
	slog.SetDefault(slog.New(w.sink))
}

// hardwareProviders are the providers the node's own hardware loop and the
// collector child sample with — one list, both callers, so gpus.json and
// the live telemetry describe the same devices. The platform gate
// instantiates only the providers this node's platform can host (the
// platform gate of docs/architecture/hardware-detection.md): a provider
// that cannot exist here is never constructed, and `onprem-ai-node doctor` lists it
// as not applicable with the platform reason instead. The NVIDIA provider
// is returned beside the list because the replica loop's per-PID GPU seam
// samples through the same instance the registry probes; the other callers
// take the list alone. It is nil only on a platform the applicability table
// does not list NVIDIA under, which no supported platform is.
func hardwareProviders(settings config.Settings) (*nvidia.Provider, []hardware.Provider) {
	platform := hardware.CurrentPlatform()
	dockerProbeTimeout := time.Duration(settings.DockerProbeTimeoutSeconds * float64(time.Second))
	deps := &nvidia.DetectionDependencies{
		// The container gate's probe: the same shared containers.Probe, the
		// same dial timeout and minimum API version, the node's own startup
		// verdict runs — so the detection's container capability and the
		// node's registered execution class are one implementation reading
		// one configuration, never two probes that can disagree.
		DockerRuntimeProbe: func(devices []domain.ComputeDevice) containers.ProbeResult {
			return containers.Probe(
				func(socketPath string) (containers.DockerClient, error) {
					return containers.Dial(socketPath, dockerProbeTimeout)
				},
				devices,
				containers.ProbeSettings{
					Getenv:                  os.Getenv,
					DockerAPIMinimumVersion: settings.DockerAPIMinimumVersion,
				},
			)
		},
		// The health-monitoring gate's probe: the same dcgm availability
		// probe the health-monitoring manager's startup decides through,
		// over the configured (or default-pinned) exporter image.
		DcgmHealthProbe: func(ctx context.Context) dcgm.Availability {
			return dcgm.ProbeAvailability(ctx, func() (containers.DockerClient, error) {
				return containers.Dial(containers.ResolveSocket(os.Getenv), dockerProbeTimeout)
			}, dcgm.ExporterImageOrDefault(settings.DcgmExporterImage))
		},
	}
	var nvidiaProvider *nvidia.Provider
	var providers []hardware.Provider
	for _, name := range hardware.KnownProviderNames() {
		if !hardware.ProviderApplicableOn(name, platform) {
			continue
		}
		switch name {
		case "nvidia":
			nvidiaProvider = nvidia.NewProvider(nil, deps)
			providers = append(providers, nvidiaProvider)
		case "apple-metal":
			providers = append(providers, hardware.NewAppleMetalProvider())
		case "amd":
			providers = append(providers, hardware.AmdProvider())
		case "intel":
			providers = append(providers, hardware.IntelProvider())
		}
	}
	// Every known provider this platform cannot host still reports: a
	// not-applicable detection with the platform reason, so the provider
	// row set is identical on every machine and only the verdicts differ
	// (the backend-provides-the-full-picture principle).
	providers = append(providers, hardware.NotApplicableProviderStubs(platform)...)
	return nvidiaProvider, providers
}

// collectorStoreAdapter is the binding CollectorStore's doc comment spells
// (internal/errorreports/collect.go: *state.Store plus the four snapshot
// listings as JSON-marshalable values) — the conversion the import cycle
// forbids the error-reports package from naming directly, so the
// composition root binds it, verbatim as spelled there and in
// launcher_child_test.go.
type collectorStoreAdapter struct{ *state.Store }

func (a collectorStoreAdapter) ListInferenceServiceReplicas(
	ctx context.Context,
) ([]any, error) {
	rows, err := a.Store.ListInferenceServiceReplicas(ctx)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(rows))
	for index, row := range rows {
		values[index] = row
	}
	return values, nil
}

func (a collectorStoreAdapter) ListInferenceServiceReplicaContainers(
	ctx context.Context, replicaID string,
) ([]any, error) {
	rows, err := a.Store.ListInferenceServiceReplicaContainers(ctx, replicaID)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(rows))
	for index, row := range rows {
		values[index] = row
	}
	return values, nil
}

func (a collectorStoreAdapter) ListModelWeightDirectories(
	ctx context.Context,
) ([]any, error) {
	rows, err := a.Store.ListModelWeightDirectories(ctx)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(rows))
	for index, row := range rows {
		values[index] = row
	}
	return values, nil
}

func (a collectorStoreAdapter) ListModelImages(ctx context.Context) ([]any, error) {
	rows, err := a.Store.ListModelImages(ctx)
	if err != nil {
		return nil, err
	}
	values := make([]any, len(rows))
	for index, row := range rows {
		values[index] = row
	}
	return values, nil
}

// failedHardwareRegistry is the collector child's answer when its registry
// could not open its own connection to the node's database: the collector
// guards gpus.json, so the failure becomes the collection note an operator
// reads rather than a failed collection.
type failedHardwareRegistry struct{ err error }

func (r failedHardwareRegistry) Initialize(context.Context) ([]domain.ComputeDevice, error) {
	return nil, r.err
}

func (r failedHardwareRegistry) Sample(
	context.Context,
) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	return nil, nil, r.err
}

func (r failedHardwareRegistry) Close(context.Context) error { return nil }

// collectorChildDependencies is what the hidden `onprem-ai-node error-reports
// collect` subcommand runs the child with: the durable state opened read —
// never Initialize, this process observes a node that has already failed,
// and running the schema script and the identity upsert from here would
// let a collector mint an identity on an empty database — the outbox over
// the same store (the child resends the completed report itself), and the
// hardware registry the node's own loop is built from.
//
// The registry opens its own connection to the same database: the child
// seam passes no store to the registry builder, and the device-identity
// mapping is the one table the collector legitimately resolves against —
// the same cross-process SQLite discipline the launcher documents, with
// the busy timeout the state DSN already sets on every connection.
func collectorChildDependencies() errorreports.CollectorChildDependencies {
	return errorreports.CollectorChildDependencies{
		OpenStore: func(databasePath string) (errorreports.CollectorStore, error) {
			store, err := state.Open(databasePath)
			if err != nil {
				return nil, err
			}
			return collectorStoreAdapter{store}, nil
		},
		NewOutbox: func(
			store errorreports.CollectorStore, inferenceNodeID string,
		) (errorreports.Outbox, error) {
			adapter, ok := store.(collectorStoreAdapter)
			if !ok {
				return nil, fmt.Errorf(
					"the outbox binding did not receive the state-store adapter it is " +
						"built over",
				)
			}
			return nodeevents.New(adapter.Store, inferenceNodeID, nil), nil
		},
		NewHardwareRegistry: func() errorreports.HardwareRegistry {
			store, err := state.Open(collectorChildDatabasePath())
			if err != nil {
				return failedHardwareRegistry{err: err}
			}
			_, providers := hardwareProviders(collectorChildSettings())
			return hardware.NewRegistry(
				store.ResolveComputeDeviceIdentities, slog.Default(), providers...)
		},
	}
}

// collectorChildDatabasePath resolves the database path the child's
// registry connects to: the path its parent stamped into the inherited
// environment, falling back to the node's own configured path. The child
// loads its own config over the inherited environment either way.
func collectorChildDatabasePath() string {
	if path := os.Getenv("INFERENCE_NODE_DATABASE_PATH"); path != "" {
		return path
	}
	settings, err := config.Load(os.Getenv)
	if err != nil {
		return ""
	}
	return settings.InferenceNodeDatabasePath
}

// collectorChildSettings loads the configuration the child's provider list
// is built from: the same environment its database path resolves through —
// the inherited environment the parent stamped, falling back to the node's
// own — so the child's providers and the parent's hardware loop are built
// from one configuration. A load failure falls back to the defaults: the
// child's registry then probes with default settings rather than not
// probing at all, and the database path this same environment resolves is
// what the failure would have affected first.
func collectorChildSettings() config.Settings {
	settings, err := config.Load(os.Getenv)
	if err != nil {
		return config.Settings{}
	}
	return settings
}
