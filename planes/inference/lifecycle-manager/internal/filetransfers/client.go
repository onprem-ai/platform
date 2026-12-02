// The inference node file transfer, node half (docs/architecture/error-reports.md, "Inference node file transfer"). The node is always the gRPC
// client, so this package dials the control plane and never listens. It opens
// its own channel to the same address the management stream is connected to —
// a separate logical connection, so a 200 MiB package never delays desired
// state or telemetry — and answers one `FileTransferCompleted` on the
// management stream's outbound queue. Two directions:
//
//   - node to control plane: an error report package, zipped and uploaded
//     with `Write`, or a finished console log stream's log file, uploaded as
//     it is; an interrupted upload resumes from the committed size
//     `QueryWriteStatus` reports.
//   - control plane to node: one file of a deployment plan, fetched with
//     `Read` into the deployment plan store; an interrupted fetch resumes at
//     the bytes already held, and a file whose size or SHA-256 is not the
//     announced one is deleted, never kept.
//
// The resource-name grammar is implemented here and, separately, on the
// control plane. That is deliberate: the two planes ship separately, and the
// contract is what keeps them agreeing. The archive itself is built by
// errorreports.ZipPackage, the one place on this node that knows what a
// package looks like as a single file.
//
// Nothing here can reach a reconciliation loop: each transfer is its own
// goroutine, bounded by a semaphore and by the control plane's own deadline,
// and every failure — including a defect in this module — becomes a
// completion with a complete, redacted reason rather than a panic or a
// silence.

package filetransfers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	bytestream "github.com/onprem-ai/platform/contracts/gen/go/google/bytestream"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// writeChunkBytes is one WriteRequest.Data. The contract permits 256 KiB to
// 1 MiB; the smaller end keeps a retry after a dropped channel cheap.
const writeChunkBytes = 256 * (1 << 10)

// transferConcurrency is the packages in flight at once on one inference node.
const transferConcurrency = 2

// transferAttemptLimit is the attempts at one upload before the node reports
// it could not deliver the package.
const transferAttemptLimit = 5

// stagingDirectoryName is where a transfer's zip is built, inside the
// directory this node keeps its error report packages in. A staged zip is
// deleted whatever the transfer's outcome, and it counts against no cap: the
// cap is the sum of the package sizes this node's rows record.
const stagingDirectoryName = ".transfers"

// fallbackDeadlineSeconds is what a request whose deadline is unset still
// gets, so no attempt can wait forever on a half-open connection. The
// contract's own deadline is ten minutes, and a control plane that sent none
// is not asking for more than that.
const fallbackDeadlineSeconds = 600.0

// minimumRPCTimeoutSeconds is how little of the deadline is left, one attempt
// is still given at least, rather than a timeout too short to finish a
// handshake in.
const minimumRPCTimeoutSeconds = 5.0

// fileTransferOperation is what the operation of a transfer's own error
// report is called (error-reports.md, "Triggers on the inference node").
const fileTransferOperation = "file transfer"

// The reason codes, stable contract vocabulary.
// The message the control plane operator reads travels with each one.
const (
	codeResourceUnknown       = "file-transfer-resource-unknown"
	codePackageEvicted        = "error-report-package-evicted"
	codePackageMissing        = "error-report-package-missing"
	codePackagePending        = "error-report-package-pending"
	codeDirectionNotSupported = "file-transfer-direction-not-supported"
	codeDeadlineExceeded      = "file-transfer-deadline-exceeded"
	codeTransferFailed        = "file-transfer-failed"
	codeShuttingDown          = "inference-node-shutting-down"
	codeRequestInvalid        = "file-transfer-request-invalid"
	codePlanFileMismatch      = "deployment-plan-file-mismatch"
	// codeConsoleLogArchiveUnavailable answers a console log archive this
	// node does not hold (swept by its retention, or never written).
	codeConsoleLogArchiveUnavailable = "console-log-archive-unavailable"
)

// consoleLogRetainedDeployments is the number the missing-archive message
// names: the deployment console log files one inference service replica
// keeps on this node (reconciliation's consoleLogRetentionCount; this
// package names the number rather than importing the reconciler for it).
const consoleLogRetainedDeployments = 20

// resourceNamePattern matches the resource names this client accepts. The
// segments are matched loosely and parsed as UUIDs, so a resource that is
// nearly a resource name is refused with the parse error rather than with
// "does not match". The grammar is parsed, never
// built: the control plane builds the name, and both segments are compared as
// UUID values so neither plane can be defeated by a spelling that names the
// very same node.
var resourceNamePattern = regexp.MustCompile(
	`^inference-nodes/(?P<inference_node_id>[^/]+)` +
		`/error-reports/(?P<error_report_id>[^/]+)/package\.zip$`,
)

// consoleLogArchiveResourceNamePattern matches one finished console log
// stream's log file, a resource of the node-to-control-plane direction.
// Both segments are parsed as UUIDs after the match, like the error report
// grammar's, so a near miss is refused with the parse error.
var consoleLogArchiveResourceNamePattern = regexp.MustCompile(
	`^inference-nodes/(?P<inference_node_id>[^/]+)` +
		`/console-log-archives/(?P<console_log_stream_id>[^/]+)/console\.log$`,
)

// planFileResourceNamePattern matches one deployment plan file, the resource
// of the control-plane-to-node direction. The digest and the relative path
// are checked by the deployment plan store's own rules after the match, so
// a near miss is refused with the rule it broke.
var planFileResourceNamePattern = regexp.MustCompile(
	`^inference-nodes/(?P<inference_node_id>[^/]+)` +
		`/deployment-plans/(?P<deployment_plan_digest>[^/]+)/(?P<relative_path>.+)$`,
)

// sha256HexPattern is an announced file's lowercase hex SHA-256.
var sha256HexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// channelMessageByteLimit is the same 4 MiB bound the management stream uses.
// The per-RPC timeout below bounds an attempt, so a dead path costs at most
// that attempt.
const channelMessageByteLimit = 4 * 1024 * 1024

// settingsSource is the error report settings source the error report writer
// itself uses (spec §3.1): the desired state in force, never the database.
type settingsSource func(ctx context.Context) (errorreports.ResolvedSettings, error)

// packageLookup is the error-report row source this client consults, satisfied
// unchanged by the landed state rows (*state.Store's GetErrorReport,
// state/errorreports.go).
type packageLookup interface {
	// GetErrorReport returns one error report row, or nil when no row carries
	// the id — never an error for a missing report.
	GetErrorReport(ctx context.Context, errorReportID string) (*errorreports.LocalRecord, error)
}

// CompletionSender is the management stream's outbound queue: it puts one
// InferenceNodeMessage on the connection that is carrying the stream, so the
// completion is ordered with the rest of this node's messages and dies with
// the connection rather than being replayed against a transfer the control
// plane has already failed at its deadline. The composition root wires the
// stream's own queue send here when it attaches the client.
type CompletionSender func(ctx context.Context, message *platformv1.InferenceNodeMessage) error

// CaptureSite names where an unexpected exception happened, for the report's
// domain, operation and the ids that decide coalescing — the same fields
// errorreports' trigger Site carries (spec §4.2).
type CaptureSite struct {
	Domain            string
	Operation         string
	InvolvedObjectIDs map[string]string
}

// captureUnexpectedExceptionFunc is the process-wide unexpected-exception
// wrapper (errorreports.CaptureUnexpectedException, spec §4.3): it runs work,
// records one "unexpected-exception" error report when the work fails, and
// returns the failure unchanged — the failure still propagates and still ends
// what it ended; only a report is added. A cancellation passes through
// unreported. It is a dependency rather than a direct call so this package
// stays buildable beside the error report package it will be wired to; the
// composition root passes errorreports.CaptureUnexpectedException here.
type captureUnexpectedExceptionFunc func(
	ctx context.Context,
	site CaptureSite,
	work func(ctx context.Context) error,
) error

// byteStreamConnection is the control plane's ByteStream service as this node
// reaches it over one attempt's own channel, plus the close that ends that
// channel. The vendored generated client's surface (contracts/gen/go/google/
// bytestream) is embedded whole so this interface cannot drift from it.
type byteStreamConnection interface {
	bytestream.ByteStreamClient
	// Close ends the attempt's channel.
	Close() error
}

// byteStreamDialer dials one attempt's channel to the control plane's
// ByteStream service at the attached address. Each attempt dials its own
// channel rather than holding one channel for the
// transfer, so a dropped connection costs one attempt, not the transfer.
type byteStreamDialer func(controlPlaneAddress string) (byteStreamConnection, error)

// tlsDialer dials with the node's own certificate, verifying the
// control-plane machine by the one server rule (grpctransport, read at every
// dial so a renewed certificate is presented), the same 4 MiB message-length
// bounds the management stream uses, and the shared transport policy.
func tlsDialer(credentialsSource grpctransport.CredentialsSource, proxy *outboundproxy.Proxy) byteStreamDialer {
	return func(controlPlaneAddress string) (byteStreamConnection, error) {
		return dialByteStream(credentialsSource, proxy, controlPlaneAddress)
	}
}

func dialByteStream(
	credentialsSource grpctransport.CredentialsSource, proxy *outboundproxy.Proxy, controlPlaneAddress string,
) (byteStreamConnection, error) {
	credentials, err := credentialsSource(controlPlaneAddress)
	if err != nil {
		return nil, fmt.Errorf(
			"could not prepare this inference node's file transfer connection to the control plane at %s: %w",
			controlPlaneAddress, err,
		)
	}
	// The node's forward proxy is the transfer's own setting, whatever the
	// credentials source carries.
	credentials.Proxy = proxy
	dialer := credentials.Dialer(transport.ConnectionFileTransfers)
	connection, err := grpc.NewClient(
		grpctransport.Target(controlPlaneAddress),
		append(dialer.DialOptions(),
			grpc.WithDefaultCallOptions(
				grpc.MaxCallRecvMsgSize(channelMessageByteLimit),
				grpc.MaxCallSendMsgSize(channelMessageByteLimit),
			),
		)...,
	)
	if err != nil {
		return nil, fmt.Errorf(
			"could not prepare this inference node's file transfer connection to the control plane at %s: %w",
			controlPlaneAddress, err,
		)
	}
	return &dialedByteStream{
		ByteStreamClient: bytestream.NewByteStreamClient(connection),
		connection:       connection,
	}, nil
}

// dialedByteStream is one dialed channel's ByteStream client.
type dialedByteStream struct {
	bytestream.ByteStreamClient
	connection *grpc.ClientConn
}

// Close ends the channel this client was built over.
func (d *dialedByteStream) Close() error { return d.connection.Close() }

// Dependencies are the seams the transfer client is constructed with.
type Dependencies struct {
	// Packages looks error report rows up in the landed state rows.
	Packages packageLookup
	// DeploymentPlans is where a fetched deployment plan file is kept; nil
	// means this node fetches none and refuses the control-plane-to-node
	// direction.
	DeploymentPlans *deploymentplans.Store
	// ErrorReportSettings is the same settings source the error report writer
	// uses, so this client looks for a package exactly where the collector was
	// told to put it, including after a desired state moved the directory.
	ErrorReportSettings settingsSource
	// InferenceNodeID is this node's own id, as it is asked for by name in
	// every resource name.
	InferenceNodeID string
	// ConsoleLogDirectory is where the deployment console log files are
	// written, one `<inference_service_replica_id>-<console_log_stream_id>.log`
	// per deployment run; empty means this node keeps none, and every
	// console log archive request is answered as unavailable.
	ConsoleLogDirectory string
	// Credentials are the node's TLS credentials for the control plane,
	// asked at every dial; the dialer uses them when Dialer is nil.
	Credentials grpctransport.CredentialsSource
	// OutboundProxy is the node's forward proxy the TLS dialer dials
	// through when it applies (nil for none).
	OutboundProxy *outboundproxy.Proxy
	// Dialer opens one attempt's channel; nil means the TLS dialer over
	// Credentials.
	Dialer byteStreamDialer
	// Concurrency bounds the packages in flight at once on one node; zero or
	// less means transferConcurrency.
	Concurrency int
	// PackageUploadBytesPerSecond caps this node's error report package
	// uploads, all of them together; zero leaves them unpaced (a test's
	// client). Console log archives are not paced: a person waits for them.
	PackageUploadBytesPerSecond int64
	// AttemptLimit bounds the attempts at one upload before the node reports it
	// could not deliver the package; zero or less means transferAttemptLimit.
	AttemptLimit int
	// InitialBackoffSeconds and MaximumBackoffSeconds are the backoff bounds
	// between failed attempts: the management stream's own reconnect settings
	// (the node's defaults are 1 second doubling to 30), overridable so a test
	// can make five attempts take milliseconds rather than a minute. Zero or
	// less means those defaults.
	InitialBackoffSeconds float64
	MaximumBackoffSeconds float64
	// minimumRPCTimeoutSeconds is the floor on one attempt's timeout however
	// little of the deadline is left (a deadline in a test is tenths of a
	// second away, so one attempt may not insist on the five seconds a real
	// transfer is given); zero or less means minimumRPCTimeoutSeconds.
	minimumRPCTimeoutSeconds float64
	// CaptureUnexpectedException writes the error report for a defect in this
	// module; nil means no error report writer is installed, in which case the
	// wrapper is inert — it records nothing and returns the failure
	// unchanged.
	CaptureUnexpectedException captureUnexpectedExceptionFunc
	// Log receives this module's own log lines; nil means the process's
	// default logger. Nothing here is ever silently discarded.
	Log *slog.Logger
}

// inFlightTransfer is one transfer this node is running, so a bounded drain
// can name what it gave up on rather than report a number.
type inFlightTransfer struct {
	fileTransferID string
	cancel         context.CancelFunc
	done           chan struct{}
}

// Client owns the file transfers: one FileTransferRequest in, one
// FileTransferCompleted out.
type Client struct {
	packages          packageLookup
	deploymentPlans   *deploymentplans.Store
	consoleLogs       string
	errorReports      settingsSource
	dialer            byteStreamDialer
	concurrency       chan struct{}
	packagePacer      *uploadPacer
	attemptLimit      int
	minimumRPCSeconds float64
	initialBackoff    float64
	maximumBackoff    float64
	capture           captureUnexpectedExceptionFunc
	log               *slog.Logger

	// inferenceNodeID is this node's own id as a UUID value, and
	// inferenceNodeIDText is what a refusal names it as (the canonical
	// spelling once parsed).
	inferenceNodeID      uuid.UUID
	inferenceNodeIDText  string
	inferenceNodeIDValid bool

	mutex sync.Mutex
	// connectionStatus is the latest attempt's connection to the control
	// plane, reported as CONNECTION_KIND_FILE_TRANSFERS: CONNECTED when an
	// attempt reached it, FAILED with the attempt's complete reason when it
	// did not. Nil before the first attempt. Guarded by mutex.
	connectionStatus    *platformv1.ConnectionStatus
	sender              CompletionSender
	controlPlaneAddress string
	transfers           map[*inFlightTransfer]struct{}
	accepting           bool
}

// NewClient creates the transfer client. The required dependencies (Packages,
// ErrorReportSettings, InferenceNodeID) are the ones the caller must supply;
// every other zero value takes the documented default.
func NewClient(deps Dependencies) *Client {
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}
	concurrency := deps.Concurrency
	if concurrency <= 0 {
		concurrency = transferConcurrency
	}
	attemptLimit := deps.AttemptLimit
	if attemptLimit <= 0 {
		attemptLimit = transferAttemptLimit
	}
	minimumRPCSeconds := deps.minimumRPCTimeoutSeconds
	if minimumRPCSeconds <= 0 {
		minimumRPCSeconds = minimumRPCTimeoutSeconds
	}
	initialBackoff := deps.InitialBackoffSeconds
	if initialBackoff <= 0 {
		initialBackoff = 1
	}
	maximumBackoff := deps.MaximumBackoffSeconds
	if maximumBackoff <= 0 {
		maximumBackoff = 30
	}
	dialer := deps.Dialer
	if dialer == nil {
		credentialsSource := deps.Credentials
		if credentialsSource == nil {
			credentialsSource = func(string) (grpctransport.Credentials, error) {
				return grpctransport.Credentials{}, errors.New("this inference node runs without TLS credentials for the control plane")
			}
		}
		dialer = tlsDialer(credentialsSource, deps.OutboundProxy)
	}
	capture := deps.CaptureUnexpectedException
	if capture == nil {
		capture = func(ctx context.Context, site CaptureSite, work func(ctx context.Context) error) error {
			// No error report writer is installed: the wrapper is
			// inert then, recording nothing and returning the failure
			// unchanged.
			return work(ctx)
		}
	}
	inferenceNodeID, parseErr := uuid.Parse(deps.InferenceNodeID)
	inferenceNodeIDText := deps.InferenceNodeID
	inferenceNodeIDValid := parseErr == nil
	if inferenceNodeIDValid {
		inferenceNodeIDText = inferenceNodeID.String()
	} else {
		log.Error(fmt.Sprintf(
			"The inference node id %q given to the file transfer client is not a "+
				"UUID (%T): %v; every file transfer resource name will be refused "+
				"as naming another inference node",
			deps.InferenceNodeID, parseErr, parseErr))
	}
	return &Client{
		packagePacer:         newUploadPacer(deps.PackageUploadBytesPerSecond),
		packages:             deps.Packages,
		deploymentPlans:      deps.DeploymentPlans,
		consoleLogs:          deps.ConsoleLogDirectory,
		errorReports:         deps.ErrorReportSettings,
		dialer:               dialer,
		concurrency:          make(chan struct{}, concurrency),
		attemptLimit:         attemptLimit,
		minimumRPCSeconds:    minimumRPCSeconds,
		initialBackoff:       initialBackoff,
		maximumBackoff:       maximumBackoff,
		capture:              capture,
		log:                  log,
		inferenceNodeID:      inferenceNodeID,
		inferenceNodeIDText:  inferenceNodeIDText,
		inferenceNodeIDValid: inferenceNodeIDValid,
		transfers:            map[*inFlightTransfer]struct{}{},
		accepting:            true,
	}
}

// Attach installs the connection that will carry completions, and the address
// to dial. The composition root calls this when
// the node's connection to the control plane is established, with the
// connection's own outbound queue as the sender.
func (c *Client) Attach(sender CompletionSender, controlPlaneAddress string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.sender = sender
	c.controlPlaneAddress = controlPlaneAddress
}

// Detach is the connection ended: cancel what is in flight; its completion
// cannot arrive. A cancelled transfer costs the
// control plane its deadline and nothing else: that deadline returns the row
// to available with the reason, and an operator can ask again on the next
// connection.
func (c *Client) Detach() {
	c.mutex.Lock()
	c.sender = nil
	c.controlPlaneAddress = ""
	transfers := make([]*inFlightTransfer, 0, len(c.transfers))
	for transfer := range c.transfers {
		transfers = append(transfers, transfer)
	}
	c.mutex.Unlock()
	for _, transfer := range transfers {
		transfer.cancel()
	}
}

// BeginShutdown takes on no further transfers; the ones already running are
// left to finish. Called before the drain, while
// the node's connection to the control plane is still up, so a package that
// finishes during the drain still has a queue to answer on and a request that
// arrives during it is answered rather than dropped.
//
// The accepting flag is deliberately not a shutdown context. A context
// carries cancellation to work already running, and here nothing running
// is cancelled — the refusal applies only to requests that arrive later,
// and it is a positive answer to the operator with its own stable code and
// next step (codeShuttingDown), not a cancellation that would surface as
// a bare context error. The latch is terminal by design: nothing re-opens
// it, because the node is exiting, so there is no second lifecycle point
// for a copy of the fact to drift from.
func (c *Client) BeginShutdown() {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.accepting = false
}

// HandleFileTransferRequest starts one transfer. Returns as soon as it is
// running, and never fails the request path.
func (c *Client) HandleFileTransferRequest(ctx context.Context, request *platformv1.FileTransferRequest) {
	c.mutex.Lock()
	sender := c.sender
	accepting := c.accepting
	c.mutex.Unlock()
	if sender == nil {
		c.log.Warn(fmt.Sprintf(
			"Ignoring file transfer %s for %s: this inference node holds no "+
				"connection to the control plane to answer on",
			request.GetFileTransferId(), request.GetResourceName()))
		return
	}
	if !accepting {
		// Answered now rather than left to the deadline: the operator who asked
		// is waiting, and ten minutes of silence would say nothing about why.
		c.log.Info(fmt.Sprintf(
			"Refusing file transfer %s for %s: this inference node is shutting down",
			request.GetFileTransferId(), request.GetResourceName()))
		c.complete(ctx, request, 0, "", &platformv1.ErrorDetail{
			Code: codeShuttingDown,
			Message: fmt.Sprintf("This inference node is shutting down and did not start "+
				"transferring %s. It is transferred once the node is back.", transferSubject(request)),
			Retryable: true,
		})
		return
	}
	// The transfer's own context is cancelled only by Detach: the request's
	// own context ends
	// when the receive loop moves on to the next message, long before the
	// transfer does.
	transferContext, cancel := context.WithCancel(context.WithoutCancel(ctx))
	transfer := &inFlightTransfer{
		fileTransferID: request.GetFileTransferId(),
		cancel:         cancel,
		done:           make(chan struct{}),
	}
	c.mutex.Lock()
	c.transfers[transfer] = struct{}{}
	c.mutex.Unlock()
	go func() {
		defer close(transfer.done)
		defer cancel()
		defer c.forget(transfer)
		c.run(transferContext, request)
	}()
}

// Drain waits for the transfers in flight and answers with the ones still
// running, by file_transfer_id. Nothing is
// cancelled here, however long it took: a package halfway to the control
// plane is worth the wait its caller allowed, and what to do about the rest is
// the caller's decision. A timeout of zero or less waits for all of them,
// which is what a test needs before it asserts.
func (c *Client) Drain(ctx context.Context, timeout time.Duration) []string {
	c.mutex.Lock()
	transfers := make([]*inFlightTransfer, 0, len(c.transfers))
	for transfer := range c.transfers {
		transfers = append(transfers, transfer)
	}
	c.mutex.Unlock()
	if len(transfers) == 0 {
		return nil
	}
	// The wait's bound is one deadline context over the caller's: the
	// timeout, when positive, and the caller's own cancellation end the
	// same select, so the deadline is never copied into time arithmetic.
	waitCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	for _, transfer := range transfers {
		select {
		case <-transfer.done:
		case <-waitCtx.Done():
			// The wait ended first: what has not finished is still running,
			// and saying so is the answer.
			return c.stillRunning(transfers)
		}
	}
	return nil
}

// stillRunning names the transfers whose goroutine has not finished.
func (c *Client) stillRunning(transfers []*inFlightTransfer) []string {
	var stillRunning []string
	for _, transfer := range transfers {
		select {
		case <-transfer.done:
		default:
			stillRunning = append(stillRunning, transfer.fileTransferID)
		}
	}
	return stillRunning
}

// forget drops one finished transfer from the in-flight map, so a later drain
// reports only what is really still running.
func (c *Client) forget(transfer *inFlightTransfer) {
	c.mutex.Lock()
	delete(c.transfers, transfer)
	c.mutex.Unlock()
}

// run is one transfer, from request to completion.
// Two guards, one inside the other: the inner one — the process-wide
// unexpected-exception wrapper — writes an error report for a defect in this
// module and lets the failure through, exactly as every other unexpected
// exception on this node is reported; the outer one turns that same defect
// into a completion carrying its complete reason, because without it the
// control plane would wait ten minutes for a deadline to learn that this node
// has a bug. A refusal is neither — it is this module answering a request it
// understands — so it is caught inside the inner guard. An unreachable
// control plane or an error report this node never wrote is not a defect on
// this node either, and reporting one would both mislead an operator and, for
// a failing transfer, make error reports out of error reports.
func (c *Client) run(ctx context.Context, request *platformv1.FileTransferRequest) {
	defer func() {
		// The outer guard catches a panic, which is a defect in this
		// module, and it still
		// becomes one completion — after the inner guard has had the error
		// report — rather than a stopped node.
		if recovered := recover(); recovered != nil {
			panicFailure := fmt.Errorf("%v", recovered)
			err := c.capture(ctx, captureSite(request), func(context.Context) error {
				return panicFailure
			})
			if errors.Is(err, context.Canceled) {
				return
			}
			c.completeFailure(ctx, request, recovered)
		}
	}()
	var byteSize int64
	var sha256Digest string
	answered := false
	err := c.capture(ctx, captureSite(request), func(ctx context.Context) error {
		size, digest, writeErr := c.transfer(ctx, request)
		if writeErr == nil {
			byteSize, sha256Digest = size, digest
			return nil
		}
		var refused *fileTransferRefused
		if errors.As(writeErr, &refused) {
			// A refusal this node can explain is answered inside the inner
			// guard, not reported as a defect — and nothing is answered after
			// it: the return ends the transfer.
			c.complete(ctx, request, 0, "", refused.detail)
			answered = true
			return nil
		}
		return writeErr
	})
	if answered {
		return
	}
	if err == nil {
		//nolint:gosec // byteSize counts bytes read from the archive, so it is never negative and the conversion is lossless.
		c.complete(ctx, request, uint64(byteSize), sha256Digest, nil)
		return
	}
	if errors.Is(err, context.Canceled) {
		// Cancellation is shutdown, not failure: no completion.
		return
	}
	c.completeFailure(ctx, request, err)
}

// captureSite is where a defect in this module is reported as having
// happened: domain inference-nodes, operation "file transfer", and the ids
// that decide coalescing.
func captureSite(request *platformv1.FileTransferRequest) CaptureSite {
	return CaptureSite{
		Domain:    errorreports.DomainInferenceNodes,
		Operation: fileTransferOperation,
		InvolvedObjectIDs: map[string]string{
			"file_transfer_id": request.GetFileTransferId(),
			"resource_name":    request.GetResourceName(),
		},
	}
}

// completeFailure is the outer guard's answer: one completion carrying the
// complete, redacted reason the module failed with.
func (c *Client) completeFailure(
	ctx context.Context,
	request *platformv1.FileTransferRequest,
	failure any,
) {
	c.complete(ctx, request, 0, "", &platformv1.ErrorDetail{
		Code: codeTransferFailed,
		Message: redaction.RedactSensitiveText(
			fmt.Sprintf(
				"This inference node failed while transferring %s (%s): %v",
				transferSubject(request), classNameOf(failure), failure),
			redaction.DefaultTextLimit),
		Retryable: true,
	})
}

// transferSubject names what a request transfers, for the messages that
// speak of it before its resource name has been checked.
func transferSubject(request *platformv1.FileTransferRequest) string {
	if request.GetDirection() == platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_CONTROL_PLANE_TO_INFERENCE_NODE {
		return fmt.Sprintf("the deployment plan file %s", request.GetResourceName())
	}
	if consoleLogArchiveResourceNamePattern.MatchString(request.GetResourceName()) {
		return "the console log"
	}
	return "the error report package"
}

// transfer runs one request in its direction, under one of the concurrency
// slots, held across the whole transfer.
func (c *Client) transfer(
	ctx context.Context,
	request *platformv1.FileTransferRequest,
) (int64, string, error) {
	select {
	case c.concurrency <- struct{}{}:
		defer func() { <-c.concurrency }()
	case <-ctx.Done():
		return 0, "", ctx.Err()
	}
	switch request.GetDirection() {
	case platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE:
		if consoleLogArchiveResourceNamePattern.MatchString(request.GetResourceName()) {
			return c.writeConsoleLogArchive(ctx, request)
		}
		return c.writePackage(ctx, request)
	case platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_CONTROL_PLANE_TO_INFERENCE_NODE:
		if c.deploymentPlans != nil {
			return c.readPlanFile(ctx, request)
		}
	}
	return 0, "", refuse(codeDirectionNotSupported, fmt.Sprintf(
		"This inference node does not transfer %s (direction %s): it sends its own "+
			"error report packages and console logs and fetches the deployment plans "+
			"its inference services run.",
		request.GetResourceName(), request.GetDirection().String()), false)
}

// writePackage zips the package and puts it on the control plane's
// ByteStream server.
func (c *Client) writePackage(
	ctx context.Context,
	request *platformv1.FileTransferRequest,
) (int64, string, error) {
	deadline := deadlineOf(request)
	remainingSeconds := time.Until(deadline).Seconds()
	if remainingSeconds <= 0 {
		return 0, "", refuse(codeDeadlineExceeded, fmt.Sprintf(
			"The control plane's deadline for this file transfer, %s, passed %.1f "+
				"seconds before this inference node started sending the error report "+
				"package, so it sent nothing. Ask for the package again.",
			isoformat(deadline), -remainingSeconds), true)
	}
	settings, err := c.errorReports(ctx)
	if err != nil {
		return 0, "", err
	}
	packageDirectory, err := c.resolvePackageDirectory(
		ctx, request.GetResourceName(), settings.PackageDirectory)
	if err != nil {
		return 0, "", err
	}
	staging, err := createStagingDirectory(settings.PackageDirectory)
	if err != nil {
		return 0, "", err
	}
	// The staged zip is deleted whatever the transfer's outcome.
	defer c.removeStagingDirectory(staging)
	archivePath := filepath.Join(staging, "package.zip")
	if err := errorreports.ZipPackage(packageDirectory, archivePath); err != nil {
		return 0, "", err
	}
	sha256Digest, byteSize, err := sha256AndSize(archivePath)
	if err != nil {
		return 0, "", err
	}
	if err := c.fitsUploadRate(byteSize, deadline); err != nil {
		return 0, "", err
	}
	if err := c.writeWithResume(
		ctx, request.GetResourceName(), archivePath, byteSize, deadline,
		"send the error report package", c.packagePacer); err != nil {
		return 0, "", err
	}
	return byteSize, sha256Digest, nil
}

// fitsUploadRate refuses, before the first chunk, a package that cannot pass
// at this node's error report upload rate before the control plane's
// deadline: every attempt would run out waiting for its turn, and the
// operator learns the figures and the setting now rather than after the
// attempts. Not retryable: a request with the same deadline does not fit
// either until the setting changes.
func (c *Client) fitsUploadRate(byteSize int64, deadline time.Time) error {
	if c.packagePacer == nil {
		return nil
	}
	needed := c.packagePacer.duration(byteSize)
	remaining := time.Until(deadline)
	if needed <= remaining {
		return nil
	}
	return refuse(codeTransferFailed, fmt.Sprintf(
		"Could not send the error report package to the control plane.\n"+
			"Cause: the package is %d bytes; at this inference node's upload rate of "+
			"%.0f bytes per second it takes %.1f seconds, and the control plane's "+
			"deadline for this file transfer, %s, leaves %.1f seconds.\n"+
			"Fix: 1. Raise ERROR_REPORT_PACKAGE_UPLOAD_BYTES_PER_SECOND in the inference "+
			"node's environment and restart it. 2. Ask for the package again.",
		byteSize, c.packagePacer.bytesPerSecond, needed.Seconds(),
		isoformat(deadline), remaining.Seconds()), false)
}

// writeConsoleLogArchive puts one finished console log stream's log file on
// the control plane's ByteStream server as it is: the file is already the
// archive's form (redacted, ANSI stripped, plain text), so nothing is staged
// or zipped. The size and digest are taken first and exactly that many bytes
// are sent; the control plane asks only once the stream has finished, so the
// file no longer grows, and the digest is what it verifies either way.
func (c *Client) writeConsoleLogArchive(
	ctx context.Context,
	request *platformv1.FileTransferRequest,
) (int64, string, error) {
	deadline := deadlineOf(request)
	remainingSeconds := time.Until(deadline).Seconds()
	if remainingSeconds <= 0 {
		return 0, "", refuse(codeDeadlineExceeded, fmt.Sprintf(
			"The control plane's deadline for this file transfer, %s, passed %.1f "+
				"seconds before this inference node started sending the console log, "+
				"so it sent nothing. Ask for the console log again.",
			isoformat(deadline), -remainingSeconds), true)
	}
	logPath, err := c.resolveConsoleLogArchive(request.GetResourceName())
	if err != nil {
		return 0, "", err
	}
	sha256Digest, byteSize, err := sha256AndSize(logPath)
	if err != nil {
		return 0, "", err
	}
	if err := c.writeWithResume(
		ctx, request.GetResourceName(), logPath, byteSize, deadline, "send the console log", nil); err != nil {
		return 0, "", err
	}
	return byteSize, sha256Digest, nil
}

// resolveConsoleLogArchive is the log file the control plane is asking for,
// or a refusal saying why not: the grammar, both identifier segments, this
// node's own id, then the file itself. The deployment console log files are
// named `<inference_service_replica_id>-<console_log_stream_id>.log`, so the
// file is the one entry of the console log directory ending in
// `-<console_log_stream_id>.log`; the stream id is compared in its canonical
// UUID spelling, the one the producer named the file with.
func (c *Client) resolveConsoleLogArchive(resourceName string) (string, error) {
	match := consoleLogArchiveResourceNamePattern.FindStringSubmatch(resourceName)
	if match == nil {
		return "", refuse(codeResourceUnknown, fmt.Sprintf(
			"This inference node does not recognize the resource %q. It sends console "+
				"logs named inference-nodes/<inference_node_id>/console-log-archives/"+
				"<console_log_stream_id>/console.log.",
			resourceName), false)
	}
	namedInferenceNodeID, err := parseIdentifier(match[1], "inference node id", resourceName)
	if err != nil {
		return "", err
	}
	consoleLogStreamID, err := parseIdentifier(match[2], "console log stream id", resourceName)
	if err != nil {
		return "", err
	}
	if !c.inferenceNodeIDValid || namedInferenceNodeID != c.inferenceNodeID {
		return "", refuse(codeResourceUnknown, fmt.Sprintf(
			"The resource %q names inference node %s; this inference node is %s.",
			resourceName, namedInferenceNodeID.String(), c.inferenceNodeIDText), false)
	}
	unavailable := refuse(codeConsoleLogArchiveUnavailable, fmt.Sprintf(
		"This inference node no longer holds the console log %s, so it cannot be "+
			"archived: the node keeps the console logs of the newest %d deployments "+
			"of each model and deletes older ones as new deployments start. Nothing "+
			"is left to retrieve; the next deployment's console log is archived when "+
			"it finishes.",
		consoleLogStreamID.String(), consoleLogRetainedDeployments), false)
	if c.consoleLogs == "" {
		return "", unavailable
	}
	entries, err := os.ReadDir(c.consoleLogs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", unavailable
		}
		return "", fmt.Errorf("could not list the console log directory %s: %w", c.consoleLogs, err)
	}
	suffix := "-" + consoleLogStreamID.String() + ".log"
	var matches []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), suffix) {
			matches = append(matches, entry.Name())
		}
	}
	switch len(matches) {
	case 0:
		return "", unavailable
	case 1:
		return filepath.Join(c.consoleLogs, matches[0]), nil
	default:
		// A stream id is minted fresh per run, so two files naming it is a
		// broken invariant on this node: a defect, reported, not a choice
		// this module makes silently.
		return "", fmt.Errorf(
			"the console log directory %s holds %d files for console log stream %s (%s); a stream writes exactly one",
			c.consoleLogs, len(matches), consoleLogStreamID.String(), strings.Join(matches, ", "))
	}
}

// deadlineOf is when the control plane stops waiting for this transfer:
// the request's own deadline, or one fallback
// deadline from now when the request sent none.
func deadlineOf(request *platformv1.FileTransferRequest) time.Time {
	if request.GetDeadline() != nil {
		return request.GetDeadline().AsTime()
	}
	return time.Now().Add(time.Duration(fallbackDeadlineSeconds * float64(time.Second)))
}

// resolvePackageDirectory is the directory the control plane is asking for,
// or a refusal saying why not: the grammar, both
// identifier segments, this node's own id, the row, its state, and the path
// rules — in that order.
func (c *Client) resolvePackageDirectory(
	ctx context.Context,
	resourceName string,
	errorReportPackageDirectory string,
) (string, error) {
	match := resourceNamePattern.FindStringSubmatch(resourceName)
	if match == nil {
		return "", refuse(codeResourceUnknown, fmt.Sprintf(
			"This inference node does not recognize the resource %q. It sends "+
				"error report packages named inference-nodes/<inference_node_id>/"+
				"error-reports/<error_report_id>/package.zip.",
			resourceName), false)
	}
	namedInferenceNodeID, err := parseIdentifier(
		match[1], "inference node id", resourceName)
	if err != nil {
		return "", err
	}
	errorReportID, err := parseIdentifier(
		match[2], "error report id", resourceName)
	if err != nil {
		return "", err
	}
	if !c.inferenceNodeIDValid || namedInferenceNodeID != c.inferenceNodeID {
		return "", refuse(codeResourceUnknown, fmt.Sprintf(
			"The resource %q names inference node %s; this inference node is %s.",
			resourceName, namedInferenceNodeID.String(), c.inferenceNodeIDText), false)
	}
	record, err := c.packages.GetErrorReport(ctx, errorReportID.String())
	if err != nil {
		// The row could not be read: a defect on this node, reported, not a
		// refusal this module can explain.
		return "", err
	}
	if record == nil {
		return "", refuse(codeResourceUnknown, fmt.Sprintf(
			"This inference node has no error report %s, so it cannot send %q.",
			errorReportID.String(), resourceName), false)
	}
	if record.PackageState() == errorreports.PackageStateEvicted {
		return "", refuse(codePackageEvicted, fmt.Sprintf(
			"This inference node no longer holds the files for error report %s: %s",
			errorReportID.String(), record.PackageStateReason()), false)
	}
	if record.PackageState() == errorreports.PackageStatePending {
		return "", refuse(codePackagePending, fmt.Sprintf(
			"This inference node is still collecting the files for error report "+
				"%s, so there is nothing complete to send yet. Ask again once the "+
				"error report says its package is available.",
			errorReportID.String()), true)
	}
	// The same rules eviction applies before deleting a package
	// directory: the path was resolved at all, it is absolute, its last
	// component is an error report id, and it lies in the directory this node
	// keeps packages in. The resolved-at-all rule names the never-resolved
	// case outright, so a row whose package path stage 1 never resolved can
	// never be interpreted as a directory this node would zip and upload.
	if refusalReason := errorreports.UnevictablePackagePathReason(
		record.PackagePath, errorReportPackageDirectory); refusalReason != "" {
		return "", refuse(codePackageMissing, fmt.Sprintf(
			"This inference node cannot send the files for error report %s because %s.",
			errorReportID.String(), refusalReason), false)
	}
	packageDirectory := record.PackagePath
	if info, statErr := os.Stat(packageDirectory); statErr != nil || !info.IsDir() {
		return "", refuse(codePackageMissing, fmt.Sprintf(
			"The files for error report %s are no longer at %s on this inference "+
				"node, so there is nothing to send.",
			errorReportID.String(), packageDirectory), false)
	}
	return packageDirectory, nil
}

// parseIdentifier parses one resource-name segment as a UUID.
// Both segments of a resource name are UUIDs,
// and are compared as UUIDs: the control plane builds the name from UUID
// values too, so comparing the parsed values rather than the text means
// neither plane can be defeated by a spelling — an upper-case group, or the
// braced form — that names the very same node.
func parseIdentifier(value, what, resourceName string) (uuid.UUID, error) {
	parsed, err := uuid.Parse(value)
	if err != nil {
		return uuid.UUID{}, refuse(codeResourceUnknown, fmt.Sprintf(
			"The %s %q in the resource %q is not a valid identifier (%T): %v",
			what, value, resourceName, err, err), false)
	}
	return parsed, nil
}

// createStagingDirectory creates a private directory for this transfer's zip,
// beside the packages themselves. Not the system
// temporary directory (controller ruling, 2026-09-07): a node's /tmp is often
// small, often in RAM, and never the volume an operator sized for error
// report packages, so staging a package there can fail while the directory
// the package came from has room. `.transfers` is never mistaken for a
// package: eviction works from the rows in this node's database rather than
// from the directories on disk, and the path rule those rows are checked
// against requires the last component to be an error report id, which
// `.transfers` is not. Nothing else on this node lists the package directory.
func createStagingDirectory(errorReportPackageDirectory string) (string, error) {
	transfersDirectory := stagingDirectory(errorReportPackageDirectory)
	//nolint:gosec // 0o755 opens only the .transfers staging root beside the packages, which holds no package content; every staged zip itself lives in a private MkdirTemp.
	if err := os.MkdirAll(transfersDirectory, 0o755); err != nil {
		return "", err
	}
	// os.MkdirTemp creates the staging directory itself: private to this
	// transfer, named with the file-transfer- prefix, beside the packages.
	return os.MkdirTemp(transfersDirectory, "file-transfer-")
}

// removeStagingDirectory deletes the staged zip. A failure here must not
// replace the transfer's own outcome, so it is logged with its complete
// reason rather than returned.
func (c *Client) removeStagingDirectory(staging string) {
	if err := os.RemoveAll(staging); err != nil {
		c.log.Error(fmt.Sprintf(
			"Could not delete the staged error report package archive at %s (%T): "+
				"%v; this inference node's next start sweeps what is left behind",
			staging, err, err))
	}
}

// writeWithResume writes the file with ByteStream.Write and, after a
// dropped channel, continues from the committed size QueryWriteStatus
// reports. action is what a final refusal says this node could not do.
func (c *Client) writeWithResume(
	ctx context.Context,
	resourceName string,
	archivePath string,
	byteSize int64,
	deadline time.Time,
	action string,
	pacer *uploadPacer,
) error {
	return c.withAttempts(ctx, resourceName, action, deadline,
		func(timeoutSeconds float64, attempt int) (bool, string, error) {
			done, responseCommitted, failure := c.writeAttempt(
				ctx, resourceName, archivePath, byteSize, timeoutSeconds, attempt, pacer)
			if done || failure != nil {
				return done, "", failure
			}
			// A response committing less than the size is a retryable failure
			// naming both numbers.
			return false, fmt.Sprintf(
				"the control plane committing %d of %d bytes", responseCommitted, byteSize), nil
		})
}

// transferAttempt is one attempt at a transfer, given what is left of the
// deadline as its timeout: done, or the reason it fell short without a gRPC
// failure, or the failure itself.
type transferAttempt func(timeoutSeconds float64, attempt int) (done bool, shortfall string, failure error)

// withAttempts runs attempts until one is done, the attempt limit is spent,
// or the control plane's deadline passes, backing off between them. Every
// attempt carries a timeout derived from what is left of the deadline, so a
// half-open connection costs this transfer one attempt rather than its
// goroutine and its concurrency slot forever. A failure that is not a gRPC
// status is a defect in this module and ends the transfer at once; the
// transfer's own cancellation ends it with no completion. action is what
// the final refusal says this node could not do.
func (c *Client) withAttempts(
	ctx context.Context,
	resourceName string,
	action string,
	deadline time.Time,
	run transferAttempt,
) error {
	backoffSeconds := c.initialBackoff
	lastFailure := "no attempt being made"
	attemptsMade := 0
	gaveUpOn := ""
	remainingSeconds := 0.0
	for attempt := 1; attempt <= c.attemptLimit; attempt++ {
		remainingSeconds = time.Until(deadline).Seconds()
		if remainingSeconds <= 0 {
			gaveUpOn = fmt.Sprintf(
				"the control plane's deadline passing; the last attempt ended with %s",
				lastFailure)
			break
		}
		attemptsMade = attempt
		timeoutSeconds := max(remainingSeconds, c.minimumRPCSeconds)
		done, shortfall, failure := run(timeoutSeconds, attempt)
		if done {
			c.recordConnection(platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED, "")
			return nil
		}
		if ctx.Err() != nil {
			// The transfer itself was cancelled (Detach ends the
			// connection): it ends the transfer now
			// with no completion.
			return ctx.Err()
		}
		if failure == nil {
			lastFailure = shortfall
			// The connection reached the control plane; it ended the stream
			// short, which is no connection failure.
			c.recordConnection(platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED, "")
		} else {
			reason, isGRPCFailure := grpcFailureReason(failure)
			if !isGRPCFailure {
				// Not a gRPC status: a defect in this module, which the outer
				// guard reports rather than retries on.
				return failure
			}
			lastFailure = reason
			if connectionFailure(failure) {
				c.recordConnection(platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED, reason)
			} else {
				c.recordConnection(platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED, "")
			}
		}
		if attempt < c.attemptLimit {
			c.log.Warn(fmt.Sprintf(
				"Attempt %d of %d to transfer %s failed (%s); retrying",
				attempt, c.attemptLimit, resourceName, lastFailure))
			sleepSeconds := min(
				backoffSeconds*jitter(),
				max(remainingSeconds, 0.0),
			)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(sleepSeconds * float64(time.Second))):
			}
			backoffSeconds = min(backoffSeconds*2, c.maximumBackoff)
		}
	}
	deadlineNote := fmt.Sprintf("%.1f seconds of it remained", remainingSeconds)
	if remainingSeconds <= 0 {
		deadlineNote = fmt.Sprintf("it passed %.1f seconds ago", -remainingSeconds)
	}
	// With no attempt made there is nothing to have given up on: preparing
	// the transfer outlasted what the deadline had left, and saying so is
	// the whole story. Every other ending names what the last attempt ended
	// with.
	gaveUp := ""
	if attemptsMade == 0 {
		gaveUp = "the control plane's deadline had already passed before the first attempt"
	} else {
		reason := gaveUpOn
		if reason == "" {
			reason = lastFailure
		}
		gaveUp = fmt.Sprintf("it gave up on %s", reason)
	}
	return refuse(codeTransferFailed, fmt.Sprintf(
		"This inference node could not %s after %d of "+
			"%d attempts; %s. The control plane's deadline for this file transfer "+
			"is %s and %s.",
		action, attemptsMade, c.attemptLimit, gaveUp, isoformat(deadline), deadlineNote), true)
}

// writeAttempt is one attempt: dial the address, resume from the committed
// size the control plane reports (on every attempt after the first — the
// first has nothing to resume), and send the archive from there.
func (c *Client) writeAttempt(
	ctx context.Context,
	resourceName string,
	archivePath string,
	byteSize int64,
	timeoutSeconds float64,
	attempt int,
	pacer *uploadPacer,
) (done bool, responseCommitted int64, failure error) {
	controlPlaneAddress, _ := c.attachedAddress()
	connection, err := c.dialer(controlPlaneAddress)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = connection.Close() }()
	// One timeout spans the attempt's calls, so the attempt is bounded by what
	// is left of the control plane's deadline.
	rpcContext, cancel := context.WithTimeout(
		ctx, time.Duration(timeoutSeconds*float64(time.Second)))
	defer cancel()
	committedSize := int64(0)
	if attempt > 1 {
		queried, err := connection.QueryWriteStatus(
			rpcContext,
			&bytestream.QueryWriteStatusRequest{ResourceName: resourceName})
		if err != nil {
			return false, 0, err
		}
		if queried.GetComplete() {
			// The control plane already holds the whole package: the transfer
			// is done, and nothing more is sent.
			return true, 0, nil
		}
		committedSize = queried.GetCommittedSize()
	}
	//nolint:gosec // archivePath is this node's own staged zip or console log file, resolved under its own directories — nothing operator-supplied.
	archive, err := os.Open(archivePath)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = archive.Close() }()
	stream, err := connection.Write(rpcContext)
	if err != nil {
		return false, 0, err
	}
	sendErr := sendWriteRequests(stream, resourceName, archive, committedSize, byteSize, pacer)
	if sendErr != nil && !errors.Is(sendErr, io.EOF) {
		return false, 0, sendErr
	}
	// grpc-go's SendMsg contract: an error generated beyond this client — the
	// control plane dropped the stream — is returned as io.EOF, and the
	// stream's real status is then discovered on the receive side.
	// CloseAndRecv returns that status here, so the attempt is retried on it
	// rather than
	// misread as a defect in this module.
	response, err := stream.CloseAndRecv()
	if err != nil {
		return false, 0, err
	}
	if response.GetCommittedSize() == byteSize {
		return true, response.GetCommittedSize(), nil
	}
	return false, response.GetCommittedSize(), nil
}

// sendWriteRequests drives one Write stream: the resource name on the first
// request, write_offset on every request, finish_write on the last chunk, so
// a transfer of byteSize bytes is ceil(byteSize / writeChunkBytes) messages
// and an empty archive is one. One open file for
// the whole attempt, positioned once and then read forward, rather than an
// open and a seek per 256 KiB.
func sendWriteRequests(
	stream grpc.ClientStreamingClient[bytestream.WriteRequest, bytestream.WriteResponse],
	resourceName string,
	archive *os.File,
	startOffset int64,
	byteSize int64,
	pacer *uploadPacer,
) error {
	if _, err := archive.Seek(startOffset, io.SeekStart); err != nil {
		return err
	}
	offset := startOffset
	first := true
	buffer := make([]byte, writeChunkBytes)
	for offset < byteSize {
		read, readErr := archive.Read(buffer)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		if read == 0 {
			break
		}
		nextOffset := offset + int64(read)
		request := &bytestream.WriteRequest{
			WriteOffset: offset,
			Data:        buffer[:read],
			FinishWrite: nextOffset >= byteSize,
		}
		if first {
			request.ResourceName = resourceName
		}
		if err := pacer.wait(stream.Context(), read); err != nil {
			// The attempt's context ended while the chunk waited for its
			// turn: the same outcome as a call the context ended, so it is
			// classified, retried and answered as one, never taken for a
			// defect in this module.
			waited := status.FromContextError(err)
			return status.Error(waited.Code(), fmt.Sprintf(
				"the attempt ended while a chunk waited for its turn at this node's "+
					"error report upload rate (ERROR_REPORT_PACKAGE_UPLOAD_BYTES_PER_SECOND): %s",
				waited.Message()))
		}
		if err := stream.Send(request); err != nil {
			return err
		}
		first = false
		offset = nextOffset
	}
	if first {
		// Nothing was sent — an empty archive, or one the control plane
		// already holds in full: the name, the offset, and the finish, as one
		// request.
		return stream.Send(&bytestream.WriteRequest{
			ResourceName: resourceName,
			WriteOffset:  offset,
			FinishWrite:  true,
		})
	}
	return nil
}

// grpcFailureReason renders one failed attempt's reason: the gRPC status an
// operator can look up —
// UNAVAILABLE, DEADLINE_EXCEEDED — and its details, not Go's rendering of the
// code ("Unavailable") nor the error's class name. ok is false when the error
// is not a gRPC status: that is a defect in this module, not an attempt
// outcome, and the caller lets it escape to the outer guard.
// codeConnectionFailed is the code a FILE_TRANSFERS connection status
// carries while new connections to the control plane fail. Contract
// vocabulary.
const codeConnectionFailed = "file-transfer-connection-failed"

// connectionFailure tells a connection that never reached the control plane
// (UNAVAILABLE: the dial, the outer TLS with its certificate check, the
// WebSocket upgrade, the inner TLS) from an answer the control plane gave
// on a connection that worked.
func connectionFailure(err error) bool {
	failureStatus, ok := status.FromError(err)
	return ok && failureStatus.Code() == codes.Unavailable
}

// recordConnection keeps the latest attempt's connection status.
func (c *Client) recordConnection(phase platformv1.ConnectionPhase, reason string) {
	controlPlaneAddress, _ := c.attachedAddress()
	connection := &platformv1.ConnectionStatus{
		Kind:      platformv1.ConnectionKind_CONNECTION_KIND_FILE_TRANSFERS,
		Phase:     phase,
		Endpoint:  controlPlaneAddress,
		ChangedAt: timestamppb.Now(),
	}
	if reason != "" {
		connection.Error = &platformv1.ErrorDetail{
			Code: codeConnectionFailed,
			Message: redaction.RedactSensitiveText(fmt.Sprintf(
				"This inference node could not open a new connection to the control "+
					"plane at %s for a file transfer, although the connection it "+
					"already holds works: %s",
				controlPlaneAddress, reason), redaction.DefaultTextLimit),
			Retryable: true,
		}
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.connectionStatus = connection
}

// ConnectionStatus is the file transfers' connection status for the node's
// snapshot: the latest attempt's, or DISCONNECTED before the first.
func (c *Client) ConnectionStatus() *platformv1.ConnectionStatus {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.connectionStatus == nil {
		return &platformv1.ConnectionStatus{
			Kind:  platformv1.ConnectionKind_CONNECTION_KIND_FILE_TRANSFERS,
			Phase: platformv1.ConnectionPhase_CONNECTION_PHASE_DISCONNECTED,
		}
	}
	return proto.Clone(c.connectionStatus).(*platformv1.ConnectionStatus)
}

func grpcFailureReason(err error) (string, bool) {
	if errors.Is(err, io.EOF) {
		// RecvMsg's io.EOF is the stream completing without the control
		// plane's WriteResponse — an outcome of the attempt on the control
		// plane's side, not a defect in this module, so it is retried like
		// any other attempt failure and named as io.EOF, never misread.
		return "the control plane ended the write stream without its response (io.EOF)", true
	}
	failureStatus, ok := status.FromError(err)
	if !ok {
		return "", false
	}
	return fmt.Sprintf(
		"%s: %s", statusCodeName(failureStatus.Code()), failureStatus.Message()), true
}

// statusCodeName is the status code as the enum member's own
// SCREAMING_SNAKE_CASE name, not Go's
// CamelCase rendering of the same code
// ("DeadlineExceeded"). The CANCELED spelling is Go's own for that enum
// member.
func statusCodeName(code codes.Code) string {
	rendered := code.String()
	var name strings.Builder
	for index, r := range rendered {
		if index > 0 && r >= 'A' && r <= 'Z' {
			name.WriteByte('_')
		}
		name.WriteRune(r)
	}
	return strings.ToUpper(name.String())
}

// attachedAddress is the address to dial, read under the same lock as the
// sender it is paired with.
func (c *Client) attachedAddress() (string, bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.controlPlaneAddress, c.sender != nil
}

// complete sends one FileTransferCompleted on the management stream's
// outbound queue. Not the durable outbox: a
// completion is an answer to one request on one connection, and a stale one
// delivered after a reconnect would name a transfer the control plane has
// already failed by deadline (controller ruling, 2026-09-07). If the
// connection ended first, the deadline is what closes the transfer, which is
// the contract's own rule.
func (c *Client) complete(
	ctx context.Context,
	request *platformv1.FileTransferRequest,
	byteSize uint64,
	sha256Digest string,
	errDetail *platformv1.ErrorDetail,
) {
	c.mutex.Lock()
	sender := c.sender
	c.mutex.Unlock()
	if sender == nil {
		c.log.Warn(fmt.Sprintf(
			"File transfer %s finished after this inference node's connection to "+
				"the control plane ended; the control plane will fail it at its deadline",
			request.GetFileTransferId()))
		return
	}
	completed := &platformv1.FileTransferCompleted{
		FileTransferId: request.GetFileTransferId(),
		ResourceName:   request.GetResourceName(),
		ByteSize:       byteSize,
		Sha256:         sha256Digest,
		Error:          errDetail,
	}
	message := &platformv1.InferenceNodeMessage{
		MessageId: uuid.NewString(),
		SentAt:    timestamppb.Now(),
		Payload: &platformv1.InferenceNodeMessage_FileTransferCompleted{
			FileTransferCompleted: completed,
		},
	}
	if err := sender(ctx, message); err != nil {
		// A Go sender carries an error, and the
		// honest answer is the complete reason, logged, with the deadline left
		// to close the transfer exactly as a detached connection does.
		c.log.Error(fmt.Sprintf(
			"Could not send the completion of file transfer %s on this inference "+
				"node's connection to the control plane (%T): %v; the control plane "+
				"will fail it at its deadline",
			request.GetFileTransferId(), err, err))
	}
}

// fileTransferRefused is a request this node can answer but not fulfil; it
// carries the completion's error. The message is
// redacted once, where the refusal is built.
type fileTransferRefused struct {
	detail *platformv1.ErrorDetail
}

// Error is the refusal's reason, so a refusal flows through the failure
// paths, and errors.As finds it.
func (r *fileTransferRefused) Error() string { return r.detail.GetMessage() }

// refuse builds one refusal with its code, its complete reason, and whether
// the control plane may usefully ask again.
func refuse(code, message string, retryable bool) *fileTransferRefused {
	return &fileTransferRefused{
		detail: &platformv1.ErrorDetail{
			Code:      code,
			Message:   redaction.RedactSensitiveText(message, redaction.DefaultTextLimit),
			Retryable: retryable,
		},
	}
}

// classNameOf is %T with the leading pointer marker trimmed, the same rule
// errorreports.ExceptionClassName implements for error values (spec §4.4).
// This call site receives the recovered defect as an `any`, which is not
// necessarily an error, so the rule is applied directly.
func classNameOf(failure any) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", failure), "*")
}

// isoformat renders a time as UTC, microseconds when there
// are any and no fraction when there are none, "+00:00" as the offset. The
// completion's message names the deadline an operator can match against the
// control plane's own record of it.
func isoformat(t time.Time) string {
	t = t.UTC().Truncate(time.Microsecond)
	if t.Nanosecond() == 0 {
		return t.Format("2006-01-02T15:04:05+00:00")
	}
	return t.Format("2006-01-02T15:04:05.000000+00:00")
}

// sha256AndSize is the digest and size of the file to send, in one pass.
// A read that fails partway through the file is
// an error, never a digest of half the archive.
func sha256AndSize(path string) (string, int64, error) {
	//nolint:gosec // path is this node's own staged zip or console log file, resolved under its own directories — nothing operator-supplied.
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	// Nothing actionable remains: the archive was read to EOF (or the read
	// failure was already returned); a Close error adds nothing actionable.
	defer func() { _ = file.Close() }()
	digest := sha256.New()
	var size int64
	buffer := make([]byte, writeChunkBytes)
	for {
		read, err := file.Read(buffer)
		if read > 0 {
			digest.Write(buffer[:read])
			size += int64(read)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return hex.EncodeToString(digest.Sum(nil)), size, nil
			}
			return "", 0, fmt.Errorf(
				"could not read the whole file at %s to digest it: %w",
				path, err)
		}
	}
}

// stagingDirectory is where this node stages error report package archives
// for transfer, inside the directory it keeps the packages in.
func stagingDirectory(packageDirectory string) string {
	return filepath.Join(packageDirectory, stagingDirectoryName)
}

// SweepStagedTransfers deletes what a lifecycle manager that stopped
// mid-transfer left staged, at node start, beside
// this node's other error report bookkeeping. A transfer removes its own
// staging directory whatever its outcome, so what is left in `.transfers`
// after the fallback deadline belongs to a process that is gone: no transfer
// outlives the control plane's deadline, so nothing that old can still be
// written to. Anything younger may belong to a transfer running right now and
// is left where it is. Never fails node start: an entry that cannot be read
// or deleted is logged with its complete reason and the sweep goes on to the
// next one. Returns the entries it deleted, so the caller can say so.
//
// The context is carried for the composition root's uniform call shape; the
// sweep itself is startup bookkeeping that runs to completion — there is
// nothing in it an operator would want half-done.
func SweepStagedTransfers(
	ctx context.Context,
	errorReportPackageDirectory string,
	log *slog.Logger,
) []string {
	if log == nil {
		log = slog.Default()
	}
	transfersDirectory := stagingDirectory(errorReportPackageDirectory)
	stagedEntries, listingErr := listStagingEntries(transfersDirectory)
	if listingErr != nil {
		log.Error(fmt.Sprintf(
			"Could not list the error report packages staged for transfer in %s (%T): "+
				"%v; any left by an earlier run stay on this inference node's disk",
			transfersDirectory, listingErr, listingErr))
		return nil
	}
	oldestKept := time.Now().Add(-time.Duration(fallbackDeadlineSeconds * float64(time.Second)))
	var removed []string
	for _, entry := range stagedEntries {
		info, statErr := os.Stat(entry)
		if statErr != nil {
			log.Error(fmt.Sprintf(
				"Could not read when the staged error report package %s was last "+
					"written (%T): %v; it stays on this inference node's disk",
				entry, statErr, statErr))
			continue
		}
		if !info.ModTime().Before(oldestKept) {
			continue
		}
		if removalErr := removeStagingEntry(entry); removalErr != nil {
			log.Error(fmt.Sprintf(
				"Could not delete the staged error report package %s left by an "+
					"earlier run of this inference node (%T): %v; it stays on disk "+
					"and the next start tries again",
				entry, removalErr, removalErr))
			continue
		}
		removed = append(removed, entry)
	}
	if len(removed) > 0 {
		log.Info(fmt.Sprintf(
			"Deleted %d error report package archive(s) staged for transfer by an "+
				"earlier run of this inference node",
			len(removed)))
	}
	return removed
}

// listStagingEntries lists the staging directory's entries, sorted. A node
// that has never sent a package has no staging directory, which is not a
// failure and is reported as nothing to sweep.
func listStagingEntries(transfersDirectory string) ([]string, error) {
	entries, err := os.ReadDir(transfersDirectory)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, filepath.Join(transfersDirectory, entry.Name()))
	}
	return names, nil
}

// removeStagingEntry deletes one staged entry. Every staged entry this module
// makes is a directory, and a stray file is deleted rather than left as a
// puzzle.
func removeStagingEntry(entry string) error {
	return os.RemoveAll(entry)
}

// jitter is the backoff factor: a uniform draw between zero and one, the
// full jitter every connection of the node retries with (transport.Backoff),
// so one node retries one way.
func jitter() float64 {
	return rand.Float64() //nolint:gosec // backoff jitter needs only a uniform distribution, not unpredictability.
}
