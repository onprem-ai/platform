// The inference node's half of the inference node file transfer (docs/architecture/error-reports.md, "Inference node file transfer").
// Everything here runs against a real in-process gRPC server, because the
// parts worth testing are wire behaviour: the chunk size, the offsets, the
// resume after a dropped channel, and the completion message the control
// plane acts on.
package filetransfers

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/google/uuid"
	bytestream "github.com/onprem-ai/platform/contracts/gen/go/google/bytestream"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy/connectproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testedge"

	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// inferenceNodeID is the one node every test here is.
var inferenceNodeID = uuid.MustParse("f1ff3c16-cd5b-460d-8816-e3cb9a15a18b")

// discardLogger is a logger that keeps a test's own output clean; the log
// lines themselves are asserted through capturingLog where a test is about
// them.
func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// capturingLog records this module's own log lines so a test can assert what
// an operator would have read.
type capturingLog struct {
	mu    sync.Mutex
	lines []string
}

func (c *capturingLog) logger() *slog.Logger { return slog.New(c) }

func (c *capturingLog) Enabled(context.Context, slog.Level) bool { return true }

func (c *capturingLog) Handle(_ context.Context, record slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, record.Message)
	return nil
}

func (c *capturingLog) WithAttrs([]slog.Attr) slog.Handler { return c }

func (c *capturingLog) WithGroup(string) slog.Handler { return c }

// linesContaining returns the recorded lines holding the fragment.
func (c *capturingLog) linesContaining(fragment string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var found []string
	for _, line := range c.lines {
		if strings.Contains(line, fragment) {
			found = append(found, line)
		}
	}
	return found
}

// recordingCapture stands in for the process-wide unexpected-exception
// wrapper: it records the error report it would write — a cancellation is
// never one, the wrapper's own rule — and returns the failure unchanged, so a
// test can assert the two guards separately. This is exactly the seam the
// composition root wires to errorreports.CaptureUnexpectedException.
type recordingCapture struct {
	mu      sync.Mutex
	reports []capturedReport
}

type capturedReport struct {
	site    CaptureSite
	errText string
}

func (r *recordingCapture) capture(
	ctx context.Context,
	site CaptureSite,
	work func(ctx context.Context) error,
) error {
	err := work(ctx)
	if err != nil && !errors.Is(err, context.Canceled) {
		r.mu.Lock()
		r.reports = append(r.reports, capturedReport{site: site, errText: err.Error()})
		r.mu.Unlock()
	}
	return err
}

func (r *recordingCapture) written() []capturedReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]capturedReport(nil), r.reports...)
}

// recordingSender is the outbound queue of one connection, in the shape the
// client is handed.
type recordingSender struct {
	mu       sync.Mutex
	messages []*platformv1.InferenceNodeMessage
}

func (r *recordingSender) send(_ context.Context, message *platformv1.InferenceNodeMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.messages = append(r.messages, message)
	return nil
}

func (r *recordingSender) sent() []*platformv1.InferenceNodeMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*platformv1.InferenceNodeMessage(nil), r.messages...)
}

// fakePackageLookup stands in for the landed state rows: the rows a test is
// about, and the calls the client made, so a test can assert both what was
// answered and what was asked.
type fakePackageLookup struct {
	mu    sync.Mutex
	rows  map[string]*errorreports.LocalRecord
	calls []string
}

func (f *fakePackageLookup) GetErrorReport(
	_ context.Context, errorReportID string,
) (*errorreports.LocalRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, errorReportID)
	return f.rows[errorReportID], nil
}

func (f *fakePackageLookup) put(record *errorreports.LocalRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[record.Report.ErrorReportID] = record
}

func (f *fakePackageLookup) row(errorReportID string) *errorreports.LocalRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rows[errorReportID]
}

// recordingByteStreamServer is the control plane's half, in as much detail as
// these tests need. One buffer per
// resource_name, because that is what the control plane stages and what makes
// a resume mean anything: a second Write for a resource appends to the bytes
// the first one committed. failAfterBytes drops the stream once,
// mid-transfer. Held writes stay open until the test releases them or the
// caller cancels; their overlap never depends on how quickly CI runs.
type recordingByteStreamServer struct {
	bytestream.UnimplementedByteStreamServer

	mu                      sync.Mutex
	uploads                 map[string][]byte
	chunkSizes              []int
	writeOffsets            []int64
	queryWriteStatusCalls   int
	concurrentWrites        int
	highestConcurrentWrites int
	failAfterBytes          int64
	writeRelease            chan struct{}
	writeReleaseOnce        sync.Once
	writeOpened             chan struct{}
	queryComplete           bool
	// planFiles is what Read serves, by resource name; readOffsets records
	// every Read's read_offset, and dropReadAfterBytes ends the first Read
	// of a resource with UNAVAILABLE after that many bytes (-1 never).
	planFiles          map[string][]byte
	readOffsets        []int64
	dropReadAfterBytes int64
	readDropped        bool
}

func newRecordingByteStreamServer(failAfterBytes int64) *recordingByteStreamServer {
	return &recordingByteStreamServer{
		uploads:            map[string][]byte{},
		failAfterBytes:     failAfterBytes,
		writeOpened:        make(chan struct{}, 16),
		planFiles:          map[string][]byte{},
		dropReadAfterBytes: -1,
	}
}

// Read serves a plan file from read_offset in 4-byte chunks, so a resume and
// a drop mid-file are both visible in the offsets.
func (s *recordingByteStreamServer) Read(
	request *bytestream.ReadRequest, stream bytestream.ByteStream_ReadServer,
) error {
	s.mu.Lock()
	content, ok := s.planFiles[request.GetResourceName()]
	s.readOffsets = append(s.readOffsets, request.GetReadOffset())
	dropAfter := int64(-1)
	if !s.readDropped && s.dropReadAfterBytes >= 0 {
		dropAfter = s.dropReadAfterBytes
		s.readDropped = true
	}
	s.mu.Unlock()
	if !ok {
		return status.Errorf(codes.NotFound, "no open transfer for %s", request.GetResourceName())
	}
	if request.GetReadOffset() > int64(len(content)) {
		return status.Errorf(codes.OutOfRange, "read_offset %d is past %d bytes", request.GetReadOffset(), len(content))
	}
	sent := int64(0)
	for offset := request.GetReadOffset(); offset < int64(len(content)); offset += 4 {
		if dropAfter >= 0 && sent >= dropAfter {
			return status.Error(codes.Unavailable, "the test dropped the read")
		}
		end := min(offset+4, int64(len(content)))
		if err := stream.Send(&bytestream.ReadResponse{Data: content[offset:end]}); err != nil {
			return err
		}
		sent += end - offset
	}
	return nil
}

func (s *recordingByteStreamServer) serve(resourceName string, content []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.planFiles[resourceName] = content
}

func (s *recordingByteStreamServer) reads() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.readOffsets...)
}

// Write is the ByteStream method name.
// releaseWrites lets every held Write proceed; it is safe to call more than
// once and when no writes were ever held.
func (s *recordingByteStreamServer) releaseWrites() {
	if s.writeRelease == nil {
		return
	}
	s.writeReleaseOnce.Do(func() { close(s.writeRelease) })
}

func (s *recordingByteStreamServer) Write(stream bytestream.ByteStream_WriteServer) error {
	s.mu.Lock()
	s.concurrentWrites++
	if s.concurrentWrites > s.highestConcurrentWrites {
		s.highestConcurrentWrites = s.concurrentWrites
	}
	s.mu.Unlock()
	select {
	case s.writeOpened <- struct{}{}:
	default:
	}
	defer func() {
		s.mu.Lock()
		s.concurrentWrites--
		s.mu.Unlock()
	}()
	if s.writeRelease != nil {
		select {
		case <-s.writeRelease:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
	resourceName := ""
	started := false
	for {
		request, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		s.mu.Lock()
		if !started {
			// Only the first request of a Write carries the resource name.
			resourceName = request.GetResourceName()
			started = true
		}
		s.writeOffsets = append(s.writeOffsets, request.GetWriteOffset())
		if len(request.GetData()) > 0 {
			received := s.uploads[resourceName]
			if s.failAfterBytes >= 0 &&
				int64(len(received))+int64(len(request.GetData())) > s.failAfterBytes {
				s.failAfterBytes = -1
				s.mu.Unlock()
				return status.Error(codes.Unavailable, "connection reset")
			}
			s.chunkSizes = append(s.chunkSizes, len(request.GetData()))
			s.uploads[resourceName] = append(received, request.GetData()...)
		}
		s.mu.Unlock()
		if request.GetFinishWrite() {
			break
		}
	}
	s.mu.Lock()
	committed := int64(0)
	if started {
		committed = int64(len(s.uploads[resourceName]))
	}
	s.mu.Unlock()
	return stream.SendAndClose(&bytestream.WriteResponse{CommittedSize: committed})
}

// QueryWriteStatus is ditto.
func (s *recordingByteStreamServer) QueryWriteStatus(
	_ context.Context, request *bytestream.QueryWriteStatusRequest,
) (*bytestream.QueryWriteStatusResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queryWriteStatusCalls++
	return &bytestream.QueryWriteStatusResponse{
		CommittedSize: int64(len(s.uploads[request.GetResourceName()])),
		Complete:      s.queryComplete,
	}, nil
}

func (s *recordingByteStreamServer) writesInProgress() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.concurrentWrites
}

func (s *recordingByteStreamServer) highestConcurrent() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.highestConcurrentWrites
}

func (s *recordingByteStreamServer) queries() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queryWriteStatusCalls
}

func (s *recordingByteStreamServer) uploadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.uploads)
}

func (s *recordingByteStreamServer) uploadBytes(resourceName string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.uploads[resourceName]...)
}

func (s *recordingByteStreamServer) offsets() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.writeOffsets...)
}

func (s *recordingByteStreamServer) chunks() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.chunkSizes...)
}

// digestFailedError stands in for a defect inside this module's own steps,
// raised through the settings source — the seam a test can reach from
// outside.
type digestFailedError struct{}

func (digestFailedError) Error() string { return "the digest could not be computed" }

// nodeTransfer is one node, one error report row, and a control plane that
// accepts uploads.
type nodeTransfer struct {
	client         *Client
	server         *recordingByteStreamServer // nil in the no-server case
	packages       *fakePackageLookup
	sender         *recordingSender
	capture        *recordingCapture
	log            *capturingLog
	dataDirectory  string
	errorReportIDs []string
}

// transferHarnessOptions are the knobs the harness builder takes.
type transferHarnessOptions struct {
	dialer           byteStreamDialer
	failAfterBytes   int64 // -1 never drops the stream
	withServer       bool
	concurrency      int
	errorReportCount int
	holdWrites       bool
	settingsFailure  error
	queryComplete    bool
	// withDeploymentPlans gives the client a deployment plan store under the
	// harness's data directory, so it fetches plan files.
	withDeploymentPlans bool
	// withoutConsoleLogs gives the client no console log directory, the
	// node whose directory could not be created.
	withoutConsoleLogs bool
	// throughProxy sends the transfer channel through an in-process forward
	// proxy, the control plane reached by a name the proxy rules apply to.
	throughProxy *connectproxy.Proxy
}

// buildNodeTransfer builds the harness: one package row per error report,
// a real in-process control plane unless the test is about there being none,
// and a client whose backoff and minimum timeout are small enough that five
// attempts take milliseconds rather than a minute — the behaviour under test
// is the retry, not the wait.
func buildNodeTransfer(t *testing.T, options transferHarnessOptions) *nodeTransfer {
	t.Helper()
	dataDirectory := t.TempDir()
	packageDirectory := filepath.Join(dataDirectory, "error-reports")
	errorReportCount := options.errorReportCount
	if errorReportCount == 0 {
		errorReportCount = 1
	}
	if options.failAfterBytes == 0 {
		options.failAfterBytes = -1
	}
	packages := &fakePackageLookup{rows: map[string]*errorreports.LocalRecord{}}
	errorReportIDs := make([]string, 0, errorReportCount)
	for index := range errorReportCount {
		errorReportID := fmt.Sprintf("01930f2a-6c1a-7c3f-9b0e-2b8f3d1a4c%02d", index)
		errorReportIDs = append(errorReportIDs, errorReportID)
		packagePath := filepath.Join(packageDirectory, errorReportID)
		if err := os.MkdirAll(packagePath, 0o755); err != nil {
			t.Fatal(err)
		}
		packages.put(newLocalRecord(errorReportID, packagePath, errorreports.PackageStateAvailable, ""))
	}
	server := newRecordingByteStreamServer(options.failAfterBytes)
	if options.holdWrites {
		server.writeRelease = make(chan struct{})
	}
	server.queryComplete = options.queryComplete
	// Nothing listens here: the no-server case.
	address := "127.0.0.1:1"
	// The node's real membership material from a test root: the transfer
	// channel is mutual TLS, exactly as against the control plane.
	authority, err := testpki.NewAuthority("file transfer test root")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := authority.NodeIdentity(dataDirectory, inferenceNodeID.String())
	if err != nil {
		t.Fatal(err)
	}
	if options.withServer {
		listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		// The ByteStream service behind the edge: plain HTTP/2, as the
		// control plane serves it.
		grpcServer := grpc.NewServer()
		bytestream.RegisterByteStreamServer(grpcServer, server)
		go func() { _ = grpcServer.Serve(listener) }()
		t.Cleanup(func() { grpcServer.Stop() })
		// The control-plane machine's edge: it terminates TLS with a
		// certificate naming the dialled address and routes the file
		// transfer's path, the inference node certificate required.
		serverCertificate, err := authority.ServerCertificate("127.0.0.1", "localhost")
		if err != nil {
			t.Fatal(err)
		}
		clientRoots := x509.NewCertPool()
		clientRoots.AddCert(authority.Certificate)
		endpointCertificate, err := authority.ServerCertificate(transport.TransportEndpointURI)
		if err != nil {
			t.Fatal(err)
		}
		edge, err := testedge.Start(testedge.Config{Certificate: serverCertificate,
			EndpointCertificate: endpointCertificate, ClientRoots: clientRoots})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(edge.Close)
		edge.Route(testedge.PathByteStream, listener.Addr().String(), true)
		address = edge.Address()
		if options.throughProxy != nil {
			// "localhost." is no loopback name to the proxy rules, so the
			// channel takes the proxy; the certificate names localhost.
			_, port, _ := net.SplitHostPort(address)
			address = net.JoinHostPort("localhost.", port)
		}
	} else {
		server = nil
	}
	settings := func(context.Context) (errorreports.ResolvedSettings, error) {
		if options.settingsFailure != nil {
			return errorreports.ResolvedSettings{}, options.settingsFailure
		}
		// The same answer the composition root gives the error report writer.
		return errorreports.ResolvedSettings{
			PackageDirectory: packageDirectory,
			PackageCapBytes:  2 * 1024 * 1024 * 1024,
		}, nil
	}
	sender := &recordingSender{}
	capture := &recordingCapture{}
	log := &capturingLog{}
	concurrency := options.concurrency
	if concurrency == 0 {
		concurrency = transferConcurrency
	}
	var deploymentPlans *deploymentplans.Store
	if options.withDeploymentPlans {
		deploymentPlans = deploymentplans.NewStore(dataDirectory)
	}
	consoleLogDirectory := filepath.Join(dataDirectory, "console-logs")
	if err := os.MkdirAll(consoleLogDirectory, 0o750); err != nil {
		t.Fatal(err)
	}
	if options.withoutConsoleLogs {
		consoleLogDirectory = ""
	}
	client := NewClient(Dependencies{
		DeploymentPlans:     deploymentPlans,
		ConsoleLogDirectory: consoleLogDirectory,
		Dialer:              options.dialer,
		Credentials:         grpctransport.FromDirectory(identity, nil),
		OutboundProxy:       harnessProxy(t, options.throughProxy),
		Packages:            packages,
		ErrorReportSettings: settings,
		InferenceNodeID:     inferenceNodeID.String(),
		Concurrency:         concurrency,
		// A deadline in the test is tenths of a second away, so one attempt
		// may not insist on the five seconds a real transfer is given.
		minimumRPCTimeoutSeconds: 0.2,
		// Real backoff bounds are 1 s doubling to 30 s; five attempts of that
		// would make this suite take a minute.
		InitialBackoffSeconds:      0.01,
		MaximumBackoffSeconds:      0.01,
		CaptureUnexpectedException: capture.capture,
		Log:                        log.logger(),
	})
	client.Attach(sender.send, address)
	t.Cleanup(func() {
		// A failed assertion may leave the server holding writes and the
		// client mid-transfer: release, cancel, then drain, so the cleanup
		// cannot wait on a transfer nothing will ever finish.
		if server != nil {
			server.releaseWrites()
		}
		client.Detach()
		client.Drain(context.Background(), 0)
	})
	return &nodeTransfer{
		client:         client,
		server:         server,
		packages:       packages,
		sender:         sender,
		capture:        capture,
		log:            log,
		dataDirectory:  dataDirectory,
		errorReportIDs: errorReportIDs,
	}
}

// newLocalRecord is one error_reports row, in whichever of its states a test
// is about.
func newLocalRecord(
	errorReportID, packagePath string,
	packageState errorreports.PackageState,
	packageStateReason string,
) *errorreports.LocalRecord {
	occurredAt := time.Now().UTC()
	return &errorreports.LocalRecord{
		Report: errorreports.Report{
			ErrorReportID:   errorReportID,
			OccurredAt:      occurredAt,
			InferenceNodeID: inferenceNodeID.String(),
			Domain:          "inference-services",
			Operation:       "reconcile inference service replica",
			Error: errorreports.ErrorDetail{
				Code:      "container-exited",
				Message:   "The container exited with status 1.",
				Retryable: false,
				Context:   map[string]string{},
			},
			OccurrenceCount:    1,
			LastOccurredAt:     occurredAt,
			PackageState:       packageState,
			PackageStateReason: packageStateReason,
		},
		PackagePath: packagePath,
	}
}

func (h *nodeTransfer) errorReportID() string { return h.errorReportIDs[0] }

func (h *nodeTransfer) packageDirectory() string {
	return h.packageDirectoryOf(h.errorReportID())
}

func (h *nodeTransfer) packageDirectoryOf(errorReportID string) string {
	return filepath.Join(h.dataDirectory, "error-reports", errorReportID)
}

func (h *nodeTransfer) resourceNameOf(errorReportID string) string {
	return fmt.Sprintf(
		"inference-nodes/%s/error-reports/%s/package.zip",
		inferenceNodeID, errorReportID)
}

func (h *nodeTransfer) resourceName() string {
	return h.resourceNameOf(h.errorReportID())
}

func (h *nodeTransfer) requestFor(errorReportID string) *platformv1.FileTransferRequest {
	return &platformv1.FileTransferRequest{
		FileTransferId: uuid.NewString(),
		Direction:      platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE,
		ResourceName:   h.resourceNameOf(errorReportID),
	}
}

func (h *nodeTransfer) request() *platformv1.FileTransferRequest {
	return h.requestFor(h.errorReportID())
}

// handle starts one transfer and waits for it, the shape most tests take.
func (h *nodeTransfer) handle(t *testing.T, request *platformv1.FileTransferRequest) {
	t.Helper()
	h.client.HandleFileTransferRequest(context.Background(), request)
	h.drain(t)
}

func (h *nodeTransfer) drain(t *testing.T) {
	t.Helper()
	stillRunning := h.client.Drain(context.Background(), 0)
	if len(stillRunning) > 0 {
		t.Fatalf("transfers were still running after the drain: %v", stillRunning)
	}
}

// completions is every FileTransferCompleted the control plane received.
func (h *nodeTransfer) completions(t *testing.T) []*platformv1.FileTransferCompleted {
	t.Helper()
	var completions []*platformv1.FileTransferCompleted
	for _, message := range h.sender.sent() {
		completed := message.GetFileTransferCompleted()
		if completed == nil {
			t.Fatalf("a message that is not a file transfer completion: %v", message)
		}
		completions = append(completions, completed)
	}
	return completions
}

// completion is the one answer the single-package tests are about.
func (h *nodeTransfer) completion(t *testing.T) *platformv1.FileTransferCompleted {
	t.Helper()
	completions := h.completions(t)
	if len(completions) != 1 {
		t.Fatalf("got %d completion(s), want 1", len(completions))
	}
	return completions[0]
}

func (h *nodeTransfer) writePackage(t *testing.T, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(h.packageDirectory(), name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// writeIncompressiblePackageFile writes a package file whose zip is about as
// large as the file itself. A package of repeated characters deflates to a
// few hundred bytes, and then the chunking, the offsets and the resume this
// suite is about would never happen. The bytes are seeded by name, so a
// failure here reproduces.
func (h *nodeTransfer) writeIncompressiblePackageFile(
	t *testing.T, name string, byteSize int, errorReportID string,
) {
	t.Helper()
	if errorReportID == "" {
		errorReportID = h.errorReportID()
	}
	packageDirectory := h.packageDirectoryOf(errorReportID)
	if err := os.MkdirAll(packageDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	var seed int64
	for _, r := range packageDirectory + "/" + name {
		seed = seed*31 + int64(r)
	}
	random := rand.New(rand.NewSource(seed))
	content := make([]byte, byteSize)
	for index := range content {
		content[index] = byte(random.Intn(256))
	}
	if err := os.WriteFile(filepath.Join(packageDirectory, name), content, 0o644); err != nil {
		t.Fatal(err)
	}
}

// received is the bytes of the one upload the single-package tests make.
func (h *nodeTransfer) received(t *testing.T) []byte {
	t.Helper()
	if h.server == nil {
		t.Fatal("no server was started for this harness")
	}
	return h.server.uploadBytes(h.resourceName())
}

// setPackageState moves one row to whichever state a test is about, the
// fake-lookup spelling of the store's package-state mutations.
func (h *nodeTransfer) setPackageState(
	errorReportID string,
	packageState errorreports.PackageState,
	packageStateReason string,
) {
	record := newLocalRecord(errorReportID, h.packageDirectoryOf(errorReportID), packageState, packageStateReason)
	if existing := h.packages.row(errorReportID); existing != nil {
		record.PackagePath = existing.PackagePath
	}
	h.packages.put(record)
}

// waitForWriteOpen waits until the server holds the Write of the transfer
// under way, so a test can act while the transfer is mid-flight.
func (h *nodeTransfer) waitForWriteOpen(t *testing.T) {
	t.Helper()
	select {
	case <-h.server.writeOpened:
	case <-time.After(30 * time.Second):
		t.Fatal("the control plane never saw the transfer's Write open")
	}
}

func TestResourceNameGrammar(t *testing.T) {
	node := inferenceNodeID.String()
	report := "01930f2a-6c1a-7c3f-9b0e-2b8f3d1a4c00"
	match := resourceNamePattern.FindStringSubmatch(
		"inference-nodes/" + node + "/error-reports/" + report + "/package.zip")
	if match == nil {
		t.Fatal("the contract's resource name grammar did not match")
	}
	if match[1] != node || match[2] != report {
		t.Fatalf("segments = %q, %q", match[1], match[2])
	}
	// The grammar this module used to build, before the port, is refused.
	for _, wrong := range []string{
		"error_reports/" + node + "/" + report,
		"inference-nodes/" + node + "/error-reports/" + report + "/package.tar",
		"inference-nodes/" + node + "/error-reports/" + report + "/package.zip/",
		"inference-nodes/" + node + "/error-reports/" + report,
		"inference-nodes/" + node + "/error-reports/" + report + "/extra/package.zip",
	} {
		if resourceNamePattern.MatchString(wrong) {
			t.Fatalf("the resource name %q should not match the grammar", wrong)
		}
	}
}

func TestSHA256AndSize(t *testing.T) {
	content := []byte("hello world")
	path := filepath.Join(t.TempDir(), "package.zip")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	digest, size, err := sha256AndSize(path)
	if err != nil {
		t.Fatalf("sha256AndSize() error = %v", err)
	}
	if size != int64(len(content)) {
		t.Fatalf("size = %d", size)
	}
	sum := sha256.Sum256(content)
	if digest != hex.EncodeToString(sum[:]) {
		t.Fatalf("digest = %q, want %q", digest, hex.EncodeToString(sum[:]))
	}
}

func TestStagingDirectory(t *testing.T) {
	if got := stagingDirectory("/data/error-reports"); got != "/data/error-reports/.transfers" {
		t.Fatalf("stagingDirectory = %q", got)
	}
}

// harnessProxy is the node's forward proxy over the in-process proxy, or
// none.
func harnessProxy(t *testing.T, proxy *connectproxy.Proxy) *outboundproxy.Proxy {
	t.Helper()
	if proxy == nil {
		return nil
	}
	outbound, err := outboundproxy.New(outboundproxy.ConfigurationFile, proxy.URL("", ""), "")
	if err != nil {
		t.Fatal(err)
	}
	return outbound
}

// TestAPackageIsUploadedThroughTheProxy: the file transfer channel dials
// through the node's forward proxy like the management stream.
func TestAPackageIsUploadedThroughTheProxy(t *testing.T) {
	proxy, err := connectproxy.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.Stop)
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true, throughProxy: proxy})
	h.writePackage(t, map[string]string{"manifest.json": "{}"})

	h.handle(t, h.request())

	if completed := h.completion(t); completed.GetError() != nil {
		t.Fatalf("the completion carries an error: %+v", completed.GetError())
	}
	if len(proxy.Tunnels()) == 0 {
		t.Fatal("the transfer did not go through the proxy")
	}
}

func TestThePackageIsZippedAndWrittenInBoundedChunks(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	h.writePackage(t, map[string]string{"manifest.json": "{}"})
	h.writeIncompressiblePackageFile(t, "log_tail.txt", 600*1024, "")

	h.handle(t, h.request())

	completed := h.completion(t)
	if completed.GetError() != nil {
		t.Fatalf("the completion carries an error: %+v", completed.GetError())
	}
	received := h.received(t)
	if completed.GetResourceName() != h.resourceName() {
		t.Fatalf("resource name = %q", completed.GetResourceName())
	}
	if completed.GetByteSize() != uint64(len(received)) {
		t.Fatalf("byte size = %d, want %d", completed.GetByteSize(), len(received))
	}
	sum := sha256.Sum256(received)
	if completed.GetSha256() != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha256 = %q, want %q", completed.GetSha256(), hex.EncodeToString(sum[:]))
	}
	chunkSizes := h.server.chunks()
	if len(chunkSizes) <= 1 {
		t.Fatalf("the archive was sent in %d chunk(s)", len(chunkSizes))
	}
	for _, size := range chunkSizes {
		if size > writeChunkBytes {
			t.Fatalf("a chunk of %d bytes exceeds the %d-byte bound", size, writeChunkBytes)
		}
	}
	offsets := h.server.offsets()
	if offsets[0] != 0 {
		t.Fatalf("the first write offset = %d, want 0", offsets[0])
	}
	archive, err := zip.NewReader(bytes.NewReader(received), int64(len(received)))
	if err != nil {
		t.Fatalf("the received bytes are not the zip of the package: %v", err)
	}
	var names []string
	manifest := ""
	for _, file := range archive.File {
		names = append(names, file.Name)
		if file.Name == "manifest.json" {
			reader, err := file.Open()
			if err != nil {
				t.Fatal(err)
			}
			content, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			manifest = string(content)
		}
	}
	sort.Strings(names)
	if len(names) != 2 || names[0] != "log_tail.txt" || names[1] != "manifest.json" {
		t.Fatalf("the received zip holds %v", names)
	}
	if manifest != "{}" {
		t.Fatalf("manifest.json = %q", manifest)
	}
}

func TestADroppedChannelResumesFromTheCommittedSize(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{
		withServer:     true,
		failAfterBytes: 300 * 1024,
	})
	h.writeIncompressiblePackageFile(t, "log_tail.txt", 900*1024, "")

	h.handle(t, h.request())

	if queries := h.server.queries(); queries != 1 {
		t.Fatalf("QueryWriteStatus was called %d time(s), want 1", queries)
	}
	offsets := h.server.offsets()
	// The second attempt continues from the committed size rather than
	// restarting at zero. The chunk the abort cut off is legitimately sent
	// again — the control plane never committed it — so the offsets never
	// decrease and never return to zero.
	if offsets[len(offsets)-1] <= 0 {
		t.Fatalf("the last write offset = %d, want a resumed offset", offsets[len(offsets)-1])
	}
	sorted := append([]int64(nil), offsets...)
	slices.Sort(sorted)
	for index := range offsets {
		if offsets[index] != sorted[index] {
			t.Fatalf("the write offsets regressed: %v", offsets)
		}
	}
	zeros := 0
	for _, offset := range offsets {
		if offset == 0 {
			zeros++
		}
	}
	if zeros != 1 {
		t.Fatalf("the write offsets started from zero %d time(s), want 1: %v", zeros, offsets)
	}
	completed := h.completion(t)
	if completed.GetError() != nil {
		t.Fatalf("the completion carries an error: %+v", completed.GetError())
	}
	if completed.GetByteSize() != uint64(len(h.received(t))) {
		t.Fatalf("byte size = %d, want %d", completed.GetByteSize(), len(h.received(t)))
	}
}

func TestQueryWriteStatusReportingCompleteEndsTheTransfer(t *testing.T) {
	// The control plane reports the write complete: nothing more is sent, and
	// the transfer is answered as done.
	h := buildNodeTransfer(t, transferHarnessOptions{
		withServer:     true,
		failAfterBytes: 300 * 1024,
		queryComplete:  true,
	})
	h.writeIncompressiblePackageFile(t, "log_tail.txt", 900*1024, "")

	h.handle(t, h.request())

	if queries := h.server.queries(); queries != 1 {
		t.Fatalf("QueryWriteStatus was called %d time(s), want 1", queries)
	}
	completed := h.completion(t)
	if completed.GetError() != nil {
		t.Fatalf("the completion carries an error: %+v", completed.GetError())
	}
	received := h.received(t)
	// The completion describes the whole archive — its size is what the node
	// hashed — while only the first attempt's committed bytes ever arrived.
	if completed.GetByteSize() < 900*1024 {
		t.Fatalf("byte size = %d, want the whole archive's size", completed.GetByteSize())
	}
	if uint64(len(received)) >= completed.GetByteSize() {
		t.Fatalf("received %d bytes after complete, want only the first attempt's",
			len(received))
	}
	if len(received) != 256*1024 {
		t.Fatalf("received = %d bytes, want the first committed chunk only", len(received))
	}
}

func TestAResourceNameAcceptsAnotherSpellingOfThisNodesID(t *testing.T) {
	// Both segments are parsed as UUIDs and compared as values, so a spelling
	// that names the very same node — an upper-case group — is this node.
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	h.writePackage(t, map[string]string{"manifest.json": "{}"})
	request := &platformv1.FileTransferRequest{
		FileTransferId: uuid.NewString(),
		Direction:      platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE,
		ResourceName: fmt.Sprintf(
			"inference-nodes/%s/error-reports/%s/package.zip",
			strings.ToUpper(inferenceNodeID.String()), h.errorReportID()),
	}

	h.handle(t, request)

	if completed := h.completion(t); completed.GetError() != nil {
		t.Fatalf("the completion carries an error: %+v", completed.GetError())
	}
}

func TestAnUnknownErrorReportIsAnsweredWithACompleteReason(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	request := &platformv1.FileTransferRequest{
		FileTransferId: uuid.NewString(),
		Direction:      platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE,
		ResourceName: fmt.Sprintf(
			"inference-nodes/%s/error-reports/%s/package.zip",
			inferenceNodeID, uuid.NewString()),
	}

	h.handle(t, request)

	completed := h.completion(t)
	errDetail := completed.GetError()
	if errDetail == nil {
		t.Fatal("an unknown error report was uploaded")
	}
	if errDetail.GetCode() != codeResourceUnknown {
		t.Fatalf("code = %q, want %q", errDetail.GetCode(), codeResourceUnknown)
	}
	if !strings.Contains(errDetail.GetMessage(), request.GetResourceName()) {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
	if errDetail.GetRetryable() {
		t.Fatal("an unknown error report should not be retryable")
	}
}

func TestAnEvictedPackageSaysTheNodeNoLongerHasIt(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	h.setPackageState(h.errorReportID(), errorreports.PackageStateEvicted, "The node needed the disk.")

	h.handle(t, h.request())

	errDetail := h.completion(t).GetError()
	if errDetail == nil {
		t.Fatal("an evicted package was uploaded")
	}
	if errDetail.GetCode() != codePackageEvicted {
		t.Fatalf("code = %q, want %q", errDetail.GetCode(), codePackageEvicted)
	}
	if !strings.Contains(errDetail.GetMessage(), "The node needed the disk.") {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
}

func TestTheReverseDirectionIsNotSupportedWithoutAPlanStore(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	request := &platformv1.FileTransferRequest{
		FileTransferId: uuid.NewString(),
		Direction:      platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_CONTROL_PLANE_TO_INFERENCE_NODE,
		ResourceName:   h.resourceName(),
	}

	h.handle(t, request)

	errDetail := h.completion(t).GetError()
	if errDetail == nil {
		t.Fatal("a control-plane-to-node transfer was started")
	}
	if errDetail.GetCode() != codeDirectionNotSupported {
		t.Fatalf("code = %q, want %q", errDetail.GetCode(), codeDirectionNotSupported)
	}
	if !strings.Contains(errDetail.GetMessage(), "does not transfer "+h.resourceName()) {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
}

func TestAResourceNameForAnotherNodeIsRefused(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	request := &platformv1.FileTransferRequest{
		FileTransferId: uuid.NewString(),
		Direction:      platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE,
		ResourceName: fmt.Sprintf(
			"inference-nodes/%s/error-reports/%s/package.zip",
			uuid.NewString(), h.errorReportID()),
	}

	h.handle(t, request)

	errDetail := h.completion(t).GetError()
	if errDetail == nil {
		t.Fatal("another node's package was uploaded")
	}
	if errDetail.GetCode() != codeResourceUnknown {
		t.Fatalf("code = %q, want %q", errDetail.GetCode(), codeResourceUnknown)
	}
	if !strings.Contains(errDetail.GetMessage(), inferenceNodeID.String()) {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
}

func TestAnUploadThatNeverSucceedsEndsInOneCompletionWithTheStatus(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: false})
	h.writePackage(t, map[string]string{"manifest.json": "{}"})

	h.handle(t, h.request())

	completions := h.completions(t)
	if len(completions) != 1 {
		t.Fatalf("got %d completion(s), want 1", len(completions))
	}
	errDetail := completions[0].GetError()
	if errDetail == nil {
		t.Fatal("an upload that never succeeded was reported as done")
	}
	if errDetail.GetCode() != codeTransferFailed {
		t.Fatalf("code = %q, want %q", errDetail.GetCode(), codeTransferFailed)
	}
	if !strings.Contains(errDetail.GetMessage(), fmt.Sprintf("%d attempts", transferAttemptLimit)) {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
	// The gRPC status and its details, not a class name (AGENTS.md). The
	// status is the code an operator can look up — UNAVAILABLE — not Go's
	// rendering of the enum member that holds it.
	if !strings.Contains(errDetail.GetMessage(), "UNAVAILABLE:") {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
	if strings.Contains(errDetail.GetMessage(), "StatusCode.") {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
	if !errDetail.GetRetryable() {
		t.Fatal("a failed upload should be retryable")
	}
	// Five failed attempts still leave nothing staged behind.
	transfersDirectory := stagingDirectory(filepath.Join(h.dataDirectory, "error-reports"))
	entries, err := os.ReadDir(transfersDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("the staging directory still holds %v", entries)
	}
}

func TestTwoTransfersRunAtATime(t *testing.T) {
	// transferConcurrency is 2: however many an operator clicks, a node under
	// load never has more than two packages in flight. The control plane here
	// holds writes until two have actually opened, then releases them.
	h := buildNodeTransfer(t, transferHarnessOptions{
		withServer:       true,
		errorReportCount: 4,
		holdWrites:       true,
	})
	for _, errorReportID := range h.errorReportIDs {
		h.writeIncompressiblePackageFile(t, "log_tail.txt", 64*1024, errorReportID)
	}
	for _, errorReportID := range h.errorReportIDs {
		h.client.HandleFileTransferRequest(context.Background(), h.requestFor(errorReportID))
	}
	h.waitForWriteOpen(t)
	h.waitForWriteOpen(t)
	if active := h.server.writesInProgress(); active != 2 {
		t.Fatalf("held writes = %d, want exactly two", active)
	}
	h.server.releaseWrites()
	h.drain(t)

	completions := h.completions(t)
	if len(completions) != 4 {
		t.Fatalf("got %d completion(s), want 4", len(completions))
	}
	for _, completed := range completions {
		if completed.GetError() != nil {
			t.Fatalf("a completion carries an error: %+v", completed.GetError())
		}
	}
	if highest := h.server.highestConcurrent(); highest != 2 {
		t.Fatalf("the control plane saw %d concurrent writes, want 2", highest)
	}
}

func TestARowWithoutAPackagePathIsRefusedAndNothingIsUploaded(t *testing.T) {
	// `Path("")` is the working directory and is_dir() on it is true. Stage 1
	// leaves package_path empty when it could not resolve a package directory,
	// and such a row is PARTIAL, which the control plane may ask for. Without
	// this check the node would zip and upload whatever directory it happens
	// to be running in.
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	errorReportID := "01930f2a-6c1a-7c3f-9b0e-2b8f3d1a4cff"
	record := newLocalRecord(
		errorReportID, "",
		errorreports.PackageStatePartial,
		"This inference node could not resolve a package directory.")
	h.packages.put(record)

	h.handle(t, h.requestFor(errorReportID))

	errDetail := h.completion(t).GetError()
	if errDetail == nil {
		t.Fatal("a row without a package path was uploaded")
	}
	if errDetail.GetCode() != codePackageMissing {
		t.Fatalf("code = %q, want %q", errDetail.GetCode(), codePackageMissing)
	}
	if !strings.Contains(errDetail.GetMessage(), "never resolved an error report package path") {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
	if errDetail.GetRetryable() {
		t.Fatal("a missing package should not be retryable")
	}
	if h.server.uploadCount() != 0 {
		t.Fatal("something was uploaded")
	}
	if reports := h.capture.written(); len(reports) != 0 {
		t.Fatalf("a refusal was reported as a defect: %+v", reports)
	}
}

func TestAPackagePathOutsideThisNodesPackageDirectoryIsRefused(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	errorReportID := "01930f2a-6c1a-7c3f-9b0e-2b8f3d1a4cfe"
	elsewhere := filepath.Join(h.dataDirectory, "somewhere-else", errorReportID)
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(elsewhere, "manifest.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.packages.put(newLocalRecord(errorReportID, elsewhere, errorreports.PackageStateAvailable, ""))

	h.handle(t, h.requestFor(errorReportID))

	errDetail := h.completion(t).GetError()
	if errDetail == nil {
		t.Fatal("a package outside this node's package directory was uploaded")
	}
	if errDetail.GetCode() != codePackageMissing {
		t.Fatalf("code = %q, want %q", errDetail.GetCode(), codePackageMissing)
	}
	if !strings.Contains(errDetail.GetMessage(), elsewhere) {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
	if !strings.Contains(errDetail.GetMessage(), filepath.Join(h.dataDirectory, "error-reports")) {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
	if h.server.uploadCount() != 0 {
		t.Fatal("something was uploaded")
	}
}

func TestAPackageStillBeingCollectedIsRefused(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	errorReportID := "01930f2a-6c1a-7c3f-9b0e-2b8f3d1a4cfd"
	packageDirectory := h.packageDirectoryOf(errorReportID)
	if err := os.MkdirAll(packageDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	h.packages.put(newLocalRecord(
		errorReportID, packageDirectory, errorreports.PackageStatePending, ""))

	h.handle(t, h.requestFor(errorReportID))

	errDetail := h.completion(t).GetError()
	if errDetail == nil {
		t.Fatal("a package still being collected was uploaded")
	}
	if errDetail.GetCode() != codePackagePending {
		t.Fatalf("code = %q, want %q", errDetail.GetCode(), codePackagePending)
	}
	if !strings.Contains(errDetail.GetMessage(), "still collecting") {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
	if !errDetail.GetRetryable() {
		t.Fatal("a pending package should be retryable")
	}
	if h.server.uploadCount() != 0 {
		t.Fatal("something was uploaded")
	}
}

func TestADeadlineThatHasAlreadyPassedSendsNothing(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	h.writePackage(t, map[string]string{"manifest.json": "{}"})
	request := h.request()
	deadline := time.Now().Add(-30 * time.Second)
	request.Deadline = timestamppb.New(deadline)

	h.handle(t, request)

	errDetail := h.completion(t).GetError()
	if errDetail == nil {
		t.Fatal("an expired deadline was ignored")
	}
	if errDetail.GetCode() != codeDeadlineExceeded {
		t.Fatalf("code = %q, want %q", errDetail.GetCode(), codeDeadlineExceeded)
	}
	if !strings.Contains(errDetail.GetMessage(), isoformat(deadline)) {
		t.Fatalf("message = %q, want the deadline %s in it",
			errDetail.GetMessage(), isoformat(deadline))
	}
	if h.server.uploadCount() != 0 {
		t.Fatal("something was uploaded")
	}
}

type deadlineByteStream struct {
	bytestream.ByteStreamClient
	closed bool
}

func (s *deadlineByteStream) Write(ctx context.Context, _ ...grpc.CallOption) (grpc.ClientStreamingClient[bytestream.WriteRequest, bytestream.WriteResponse], error) {
	<-ctx.Done()
	return nil, status.FromContextError(ctx.Err()).Err()
}

func (s *deadlineByteStream) QueryWriteStatus(ctx context.Context, _ *bytestream.QueryWriteStatusRequest, _ ...grpc.CallOption) (*bytestream.QueryWriteStatusResponse, error) {
	<-ctx.Done()
	return nil, status.FromContextError(ctx.Err()).Err()
}

func (s *deadlineByteStream) Close() error { s.closed = true; return nil }

func TestAControlPlaneThatNeverAnswersIsGivenUpOnAtTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A half-open connection must not hold a transfer, or its concurrency
		// slot, forever. The injected transport keeps this deadline test wholly
		// in-process; filesystem setup cannot consume its virtual-time budget.
		connection := &deadlineByteStream{}
		h := buildNodeTransfer(t, transferHarnessOptions{
			dialer: func(string) (byteStreamConnection, error) { return connection, nil },
		})
		h.writePackage(t, map[string]string{"manifest.json": "{}"})
		request := h.request()
		deadline := time.Now().Add(500 * time.Millisecond)
		request.Deadline = timestamppb.New(deadline)

		h.handle(t, request)

		completions := h.completions(t)
		if len(completions) != 1 {
			t.Fatalf("got %d completion(s), want 1", len(completions))
		}
		errDetail := completions[0].GetError()
		if errDetail == nil {
			t.Fatal("a control plane that never answered was waited for forever")
		}
		if errDetail.GetCode() != codeTransferFailed {
			t.Fatalf("code = %q, want %q", errDetail.GetCode(), codeTransferFailed)
		}
		if !strings.Contains(errDetail.GetMessage(), "DEADLINE_EXCEEDED") {
			t.Fatalf("message = %q", errDetail.GetMessage())
		}
		if !strings.Contains(errDetail.GetMessage(), isoformat(deadline)) {
			t.Fatalf("message = %q, want the deadline %s in it",
				errDetail.GetMessage(), isoformat(deadline))
		}
		if !errDetail.GetRetryable() {
			t.Fatal("a failed upload should be retryable")
		}
		if !connection.closed {
			t.Fatal("the failed attempt did not close its connection")
		}
	})
}

// acceptingByteStream is an in-process control plane that takes every chunk
// at once and counts the Write streams opened, so a paced test runs wholly
// in synctest's virtual time.
type acceptingByteStream struct {
	bytestream.ByteStreamClient
	mu      sync.Mutex
	streams int
}

func (s *acceptingByteStream) Write(ctx context.Context, _ ...grpc.CallOption) (grpc.ClientStreamingClient[bytestream.WriteRequest, bytestream.WriteResponse], error) {
	s.mu.Lock()
	s.streams++
	s.mu.Unlock()
	return &acceptingWriteStream{ctx: ctx}, nil
}

func (s *acceptingByteStream) QueryWriteStatus(context.Context, *bytestream.QueryWriteStatusRequest, ...grpc.CallOption) (*bytestream.QueryWriteStatusResponse, error) {
	return &bytestream.QueryWriteStatusResponse{}, nil
}

func (s *acceptingByteStream) Close() error { return nil }

func (s *acceptingByteStream) opened() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streams
}

type acceptingWriteStream struct {
	grpc.ClientStream
	ctx       context.Context
	committed int64
}

func (s *acceptingWriteStream) Context() context.Context { return s.ctx }

func (s *acceptingWriteStream) Send(request *bytestream.WriteRequest) error {
	s.committed = request.GetWriteOffset() + int64(len(request.GetData()))
	return nil
}

func (s *acceptingWriteStream) CloseAndRecv() (*bytestream.WriteResponse, error) {
	return &bytestream.WriteResponse{CommittedSize: s.committed}, nil
}

// An attempt whose time runs out while its chunk waits for its turn at the
// node's upload rate is an attempt failure like any other: retried while the
// deadline allows, answered with the expected transfer-failed code, and never
// an error report about uploading an error report.
func TestAnAttemptThatRunsOutWaitingForTheUploadRateIsRetriedNotReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		connection := &acceptingByteStream{}
		h := buildNodeTransfer(t, transferHarnessOptions{
			dialer: func(string) (byteStreamConnection, error) { return connection, nil },
		})
		h.writePackage(t, map[string]string{"manifest.json": "{}"})
		// Other uploads hold the shared schedule for the next minute.
		h.client.packagePacer = &uploadPacer{bytesPerSecond: 1_000_000, now: time.Now}
		h.client.packagePacer.reserve(60_000_000)
		request := h.request()
		deadline := time.Now().Add(500 * time.Millisecond)
		request.Deadline = timestamppb.New(deadline)

		h.handle(t, request)

		if reports := h.capture.written(); len(reports) != 0 {
			t.Fatalf("waiting for the upload rate was reported as a defect: %+v", reports)
		}
		errDetail := h.completion(t).GetError()
		if errDetail == nil {
			t.Fatal("an upload that never got its turn was answered as a success")
		}
		if errDetail.GetCode() != codeTransferFailed {
			t.Fatalf("code = %q, want %q", errDetail.GetCode(), codeTransferFailed)
		}
		for _, fragment := range []string{
			"DEADLINE_EXCEEDED", "ERROR_REPORT_PACKAGE_UPLOAD_BYTES_PER_SECOND", isoformat(deadline),
		} {
			if !strings.Contains(errDetail.GetMessage(), fragment) {
				t.Fatalf("message = %q, want %q in it", errDetail.GetMessage(), fragment)
			}
		}
		if !errDetail.GetRetryable() {
			t.Fatal("a failed upload should be retryable")
		}
	})
}

// A package that cannot pass at the node's upload rate before the control
// plane's deadline is refused before the first chunk, with the figures and
// the setting that decides them, rather than half sent.
func TestAPackageTooLargeForTheUploadRateBeforeTheDeadlineIsRefusedUpFront(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		connection := &acceptingByteStream{}
		h := buildNodeTransfer(t, transferHarnessOptions{
			dialer: func(string) (byteStreamConnection, error) { return connection, nil },
		})
		h.writePackage(t, map[string]string{"manifest.json": "{}"})
		h.writeIncompressiblePackageFile(t, "log_tail.txt", 200*1024, "")
		h.client.packagePacer = &uploadPacer{bytesPerSecond: 100_000, now: time.Now}
		request := h.request()
		request.Deadline = timestamppb.New(time.Now().Add(time.Second))

		h.handle(t, request)

		if reports := h.capture.written(); len(reports) != 0 {
			t.Fatalf("the refusal was reported as a defect: %+v", reports)
		}
		errDetail := h.completion(t).GetError()
		if errDetail == nil {
			t.Fatal("a package that cannot pass in time was answered as a success")
		}
		if errDetail.GetCode() != codeTransferFailed {
			t.Fatalf("code = %q, want %q", errDetail.GetCode(), codeTransferFailed)
		}
		for _, fragment := range []string{
			"ERROR_REPORT_PACKAGE_UPLOAD_BYTES_PER_SECOND", "100000 bytes per second",
		} {
			if !strings.Contains(errDetail.GetMessage(), fragment) {
				t.Fatalf("message = %q, want %q in it", errDetail.GetMessage(), fragment)
			}
		}
		if errDetail.GetRetryable() {
			t.Fatal("a request with the same deadline cannot fit either; want not retryable")
		}
		if connection.opened() != 0 {
			t.Fatalf("%d write stream(s) were opened, want none", connection.opened())
		}
	})
}

func TestADefectInThisModuleIsBothAnErrorReportAndACompletion(t *testing.T) {
	// The two guards: the inner one reports the defect, the outer one answers
	// the request. Without the outer guard the control plane would wait ten
	// minutes for its deadline to learn that this node has a bug.
	h := buildNodeTransfer(t, transferHarnessOptions{
		withServer:      true,
		settingsFailure: digestFailedError{},
	})
	h.writePackage(t, map[string]string{"manifest.json": "{}"})
	request := h.request()

	h.handle(t, request)

	reports := h.capture.written()
	if len(reports) != 1 {
		t.Fatalf("%d error report(s) were written, want 1", len(reports))
	}
	report := reports[0]
	if report.site.Domain != errorreports.DomainInferenceNodes {
		t.Fatalf("domain = %q", report.site.Domain)
	}
	if report.site.Operation != fileTransferOperation {
		t.Fatalf("operation = %q", report.site.Operation)
	}
	if report.site.InvolvedObjectIDs["file_transfer_id"] != request.GetFileTransferId() {
		t.Fatalf("involved ids = %v", report.site.InvolvedObjectIDs)
	}
	if report.site.InvolvedObjectIDs["resource_name"] != request.GetResourceName() {
		t.Fatalf("involved ids = %v", report.site.InvolvedObjectIDs)
	}
	if !strings.Contains(report.errText, "the digest could not be computed") {
		t.Fatalf("the recorded failure = %q", report.errText)
	}
	errDetail := h.completion(t).GetError()
	if errDetail == nil {
		t.Fatal("a defect in the module was not answered")
	}
	if errDetail.GetCode() != codeTransferFailed {
		t.Fatalf("code = %q, want %q", errDetail.GetCode(), codeTransferFailed)
	}
	if !strings.Contains(errDetail.GetMessage(), "digestFailedError") {
		t.Fatalf("message = %q, want the failure's class in it", errDetail.GetMessage())
	}
	if !strings.Contains(errDetail.GetMessage(), "the digest could not be computed") {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
	if h.server.uploadCount() != 0 {
		t.Fatal("something was uploaded")
	}
}

func TestARefusalThisNodeCanExplainIsNotAnErrorReport(t *testing.T) {
	// An unknown resource or an evicted package is an answer, not a defect.
	// Reporting one would put a misleading unexpected-exception row in front
	// of an operator, and — for a transfer that keeps failing — would make
	// error reports out of error reports (error-reports.md, "Design rules").
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	h.setPackageState(h.errorReportID(), errorreports.PackageStateEvicted, "The node needed the disk.")
	unknown := &platformv1.FileTransferRequest{
		FileTransferId: uuid.NewString(),
		Direction:      platformv1.FileTransferDirection_FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE,
		ResourceName: fmt.Sprintf(
			"inference-nodes/%s/error-reports/%s/package.zip",
			inferenceNodeID, uuid.NewString()),
	}

	h.handle(t, h.request())
	h.handle(t, unknown)

	completions := h.completions(t)
	if len(completions) != 2 {
		t.Fatalf("got %d completion(s), want 2", len(completions))
	}
	for _, completed := range completions {
		if completed.GetError() == nil {
			t.Fatal("a refusal was answered as a success")
		}
	}
	if reports := h.capture.written(); len(reports) != 0 {
		t.Fatalf("a refusal was reported as a defect: %+v", reports)
	}
}

func TestDetachingMidTransferCancelsItAndSendsNoCompletion(t *testing.T) {
	// The connection ended, so the completion has nowhere to go and the
	// deadline closes the transfer on the control plane.
	h := buildNodeTransfer(t, transferHarnessOptions{
		withServer: true,
		holdWrites: true,
	})
	h.writePackage(t, map[string]string{"manifest.json": "{}"})
	h.client.HandleFileTransferRequest(context.Background(), h.request())
	h.waitForWriteOpen(t)

	h.client.Detach()
	h.drain(t)

	if messages := h.sender.sent(); len(messages) != 0 {
		t.Fatalf("%d completion(s) were sent after the detach", len(messages))
	}
}

func TestATransferStartedWhileDetachedReportsItAndWritesNothing(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	h.writePackage(t, map[string]string{"manifest.json": "{}"})
	h.client.Detach()

	h.handle(t, h.request())

	if messages := h.sender.sent(); len(messages) != 0 {
		t.Fatalf("%d completion(s) were sent with no connection attached", len(messages))
	}
	if h.server.uploadCount() != 0 {
		t.Fatal("something was uploaded")
	}
	// The ignored request is logged, because ten minutes of silence
	// would say nothing about why.
	warnings := h.log.linesContaining("Ignoring file transfer")
	if len(warnings) != 1 {
		t.Fatalf("the ignored file transfer was logged %d time(s): %v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0], h.resourceName()) {
		t.Fatalf("the warning = %q", warnings[0])
	}
}

func TestTheZipIsStagedBesideThePackagesAndRemovedAfterwards(t *testing.T) {
	// The zip is built in <error report package directory>/.transfers/. Not
	// the system temporary directory (controller ruling, 2026-09-07): a
	// node's /tmp is often small, often in RAM, and never the volume an
	// operator sized for error report packages, so staging a 200 MiB package
	// there can fail while the directory the package came from has room.
	// Whatever the outcome, the staged zip is gone afterwards.
	h := buildNodeTransfer(t, transferHarnessOptions{
		withServer: true,
		holdWrites: true,
	})
	h.writePackage(t, map[string]string{"manifest.json": "{}"})
	transfersDirectory := stagingDirectory(filepath.Join(h.dataDirectory, "error-reports"))
	h.client.HandleFileTransferRequest(context.Background(), h.request())

	// Opening Write happens after staging. Hold the stream so the archive
	// cannot disappear between the directory listing and the assertion.
	h.waitForWriteOpen(t)
	stagedEntries, err := os.ReadDir(transfersDirectory)
	if err != nil || len(stagedEntries) != 1 {
		t.Fatalf("staged entries = %v, error = %v; want one archive directory", stagedEntries, err)
	}
	staged := stagedEntries[0].Name()
	if !strings.HasPrefix(staged, "file-transfer-") {
		t.Fatalf("the staged directory = %q", staged)
	}
	if _, err := os.Stat(filepath.Join(transfersDirectory, staged, "package.zip")); err != nil {
		t.Fatalf("the staged archive is missing: %v", err)
	}

	h.server.releaseWrites()
	h.drain(t)

	entries, err := os.ReadDir(transfersDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("the staging directory still holds %v", entries)
	}
	if completed := h.completion(t); completed.GetError() != nil {
		t.Fatalf("the completion carries an error: %+v", completed.GetError())
	}
}

func TestARequestThatArrivesAfterShutdownBeganIsAnsweredAtOnce(t *testing.T) {
	// BeginShutdown stops this node taking on work it cannot finish. The
	// answer is immediate and complete, so the operator who clicked learns
	// why within seconds instead of waiting out the control plane's
	// ten-minute deadline.
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	h.writePackage(t, map[string]string{"manifest.json": "{}"})
	h.client.BeginShutdown()

	h.handle(t, h.request())

	completions := h.completions(t)
	if len(completions) != 1 {
		t.Fatalf("got %d completion(s), want 1", len(completions))
	}
	errDetail := completions[0].GetError()
	if errDetail == nil {
		t.Fatal("a request after shutdown began was started")
	}
	if errDetail.GetCode() != codeShuttingDown {
		t.Fatalf("code = %q, want %q", errDetail.GetCode(), codeShuttingDown)
	}
	if !strings.Contains(errDetail.GetMessage(), "shutting down") {
		t.Fatalf("message = %q", errDetail.GetMessage())
	}
	if !errDetail.GetRetryable() {
		t.Fatal("a shutdown refusal should be retryable")
	}
	if h.server.uploadCount() != 0 {
		t.Fatal("no transfer was started")
	}
}

func TestDrainWithATimeoutNamesTheTransfersStillRunning(t *testing.T) {
	// What Drain returns is what the node reports it gave up on, by
	// file_transfer_id.
	h := buildNodeTransfer(t, transferHarnessOptions{
		withServer: true,
		holdWrites: true,
	})
	h.writePackage(t, map[string]string{"manifest.json": "{}"})
	request := h.request()
	h.client.HandleFileTransferRequest(context.Background(), request)
	h.waitForWriteOpen(t)

	stillRunning := h.client.Drain(context.Background(), 50*time.Millisecond)

	if len(stillRunning) != 1 || stillRunning[0] != request.GetFileTransferId() {
		t.Fatalf("still running = %v, want [%s]", stillRunning, request.GetFileTransferId())
	}
	if messages := h.sender.sent(); len(messages) != 0 {
		t.Fatalf("%d completion(s) were sent for a transfer still running", len(messages))
	}
	h.client.Detach()
}

// TestACancelledCallerEndsABoundedDrainAndNamesWhatIsStillRunning pins the
// other exit of the drain's one deadline context: the caller's own
// cancellation ends a bounded wait just as the deadline does, naming the
// transfer still running. The timeout is an hour, so only the
// cancellation can have ended this wait.
func TestACancelledCallerEndsABoundedDrainAndNamesWhatIsStillRunning(t *testing.T) {
	h := buildNodeTransfer(t, transferHarnessOptions{
		withServer: true,
		holdWrites: true,
	})
	h.writePackage(t, map[string]string{"manifest.json": "{}"})
	request := h.request()
	h.client.HandleFileTransferRequest(context.Background(), request)
	h.waitForWriteOpen(t)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	stillRunning := h.client.Drain(cancelled, time.Hour)

	if len(stillRunning) != 1 || stillRunning[0] != request.GetFileTransferId() {
		t.Fatalf("still running = %v, want [%s]", stillRunning, request.GetFileTransferId())
	}
	h.client.Detach()
}

func TestTheStartupSweepDeletesWhatAStoppedProcessLeftStaged(t *testing.T) {
	// A lifecycle manager killed mid-transfer leaves its staging directory
	// behind. Nothing older than the control plane's own deadline can still
	// be in use, because no transfer outlives that deadline; anything younger
	// may belong to a transfer running right now and is left alone.
	packageDirectory := filepath.Join(t.TempDir(), "error-reports")
	transfersDirectory := stagingDirectory(packageDirectory)
	abandoned := filepath.Join(transfersDirectory, "file-transfer-abandoned")
	if err := os.MkdirAll(abandoned, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(abandoned, "package.zip"), []byte("half a package"), 0o644); err != nil {
		t.Fatal(err)
	}
	longAgo := time.Now().Add(
		-time.Duration(fallbackDeadlineSeconds*float64(time.Second)) - 60*time.Second)
	if err := os.Chtimes(abandoned, longAgo, longAgo); err != nil {
		t.Fatal(err)
	}
	running := filepath.Join(transfersDirectory, "file-transfer-running")
	if err := os.MkdirAll(running, 0o755); err != nil {
		t.Fatal(err)
	}

	removed := SweepStagedTransfers(context.Background(), packageDirectory, discardLogger())

	if len(removed) != 1 || removed[0] != abandoned {
		t.Fatalf("removed = %v, want [%s]", removed, abandoned)
	}
	if _, err := os.Stat(abandoned); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the abandoned staging directory was not deleted")
	}
	if info, err := os.Stat(running); err != nil || !info.IsDir() {
		t.Fatal("the staging directory of a running transfer was deleted")
	}
}

func TestTheStartupSweepIsNotAnErrorWhenNothingWasEverStaged(t *testing.T) {
	// A node that has never sent a package has no .transfers directory, and a
	// sweep that reported that as a failure would put a false error in front
	// of an operator.
	removed := SweepStagedTransfers(
		context.Background(), filepath.Join(t.TempDir(), "error-reports"), discardLogger())
	if len(removed) != 0 {
		t.Fatalf("removed = %v, want nothing", removed)
	}
}

func TestADeadlineThatPassesBeforeTheFirstAttemptSaysExactlyThat(t *testing.T) {
	// Zipping a large package can outlast what was left of the deadline, and
	// then no attempt is ever made. "it gave up on the control plane's
	// deadline passing; the last attempt ended with no attempt being made" is
	// what that used to read as; an operator reading it must be told the
	// plain thing that happened.
	h := buildNodeTransfer(t, transferHarnessOptions{withServer: true})
	archivePath := filepath.Join(t.TempDir(), "package.zip")
	packageDirectory := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(packageDirectory, "manifest.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := errorreports.ZipPackage(packageDirectory, archivePath); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(-42 * time.Second)

	refused := h.client.writeWithResume(
		context.Background(), h.resourceName(), archivePath, info.Size(), deadline,
		"send the error report package", nil)

	var transferRefused *fileTransferRefused
	if !errors.As(refused, &transferRefused) {
		t.Fatalf("writeWithResume() = %v, want a refusal", refused)
	}
	message := transferRefused.detail.GetMessage()
	if !strings.Contains(message, "before the first attempt") {
		t.Fatalf("message = %q", message)
	}
	if !strings.Contains(message, fmt.Sprintf("0 of %d attempts", transferAttemptLimit)) {
		t.Fatalf("message = %q", message)
	}
	if !strings.Contains(message, isoformat(deadline)) {
		t.Fatalf("message = %q, want the deadline %s in it", message, isoformat(deadline))
	}
	if !strings.Contains(message, "42") {
		t.Fatalf("message = %q", message)
	}
	// The sentence that only made sense after an attempt had been made is
	// gone.
	if strings.Contains(message, "no attempt being made") {
		t.Fatalf("message = %q", message)
	}
}
