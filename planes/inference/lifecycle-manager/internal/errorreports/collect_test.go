// Stage 2, the collector's tests: every source under its own guard, the
// package still AVAILABLE when a source is gone, and the notes saying exactly
// why. The store, outbox, Docker client and hardware registry are fakes —
// the row operations and the durable append are state's and nodeevents' own
// tested behavior.
package errorreports

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// fakeCollectorStore is the writer tests' row fake plus the reads the
// collector adds: the desired state, the persisted replica events, the
// hardware inventory, and the four snapshot listings as JSON-marshalable
// values the way the composition root's adapter hands the state rows over.
type fakeCollectorStore struct {
	*fakeSeedStore

	desiredState      *platformv1.DesiredState
	desiredErr        error
	replicaEvents     [][]byte
	eventsKind        string
	eventsWindow      [2]time.Time
	hardwareInventory []byte

	replicas          []any
	replicaContainers map[string][]any
	weightDirectories []any
	modelImages       []any

	evictionListErr error
}

func newFakeCollectorStore() *fakeCollectorStore {
	return &fakeCollectorStore{
		fakeSeedStore:     newFakeSeedStore(),
		replicaContainers: map[string][]any{},
	}
}

func (s *fakeCollectorStore) LoadDesiredState(
	context.Context,
) (*platformv1.DesiredState, error) {
	if s.desiredErr != nil {
		return nil, s.desiredErr
	}
	return s.desiredState, nil
}

func (s *fakeCollectorStore) ListNodeEventsBetween(
	_ context.Context, payloadKind string, windowStart, windowEnd time.Time,
) ([][]byte, error) {
	s.eventsKind = payloadKind
	s.eventsWindow = [2]time.Time{windowStart, windowEnd}
	return s.replicaEvents, nil
}

func (s *fakeCollectorStore) LoadHardwareInventory(context.Context) ([]byte, error) {
	return s.hardwareInventory, nil
}

func (s *fakeCollectorStore) ListInferenceServiceReplicas(context.Context) ([]any, error) {
	return s.replicas, nil
}

func (s *fakeCollectorStore) ListInferenceServiceReplicaContainers(
	_ context.Context, replicaID string,
) ([]any, error) {
	return s.replicaContainers[replicaID], nil
}

func (s *fakeCollectorStore) ListModelWeightDirectories(context.Context) ([]any, error) {
	return s.weightDirectories, nil
}

func (s *fakeCollectorStore) ListModelImages(context.Context) ([]any, error) {
	return s.modelImages, nil
}

func (s *fakeCollectorStore) ListErrorReportsForEviction(ctx context.Context) ([]LocalRecord, error) {
	if s.evictionListErr != nil {
		return nil, s.evictionListErr
	}
	return s.fakeSeedStore.ListErrorReportsForEviction(ctx)
}

// fakeCollectorDockerClient is a label-filtered container listing over a
// map, with failure knobs for the guarded-step paths.
type fakeCollectorDockerClient struct {
	mu           sync.Mutex
	containers   map[string]map[string]any
	logs         map[string][]byte
	daemonEvents []containers.RuntimeEvent
	listErr      error
	eventsErr    error
	labels       []string
	closes       int
}

func (c *fakeCollectorDockerClient) ListContainers(
	_ context.Context, label string,
) ([]containers.ListedContainer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.labels = append(c.labels, label)
	if c.listErr != nil {
		return nil, c.listErr
	}
	key, value, _ := strings.Cut(label, "=")
	listed := []containers.ListedContainer{}
	for _, container := range c.containers {
		inspection, err := inspectionOfFixture(container)
		if err != nil {
			return nil, err
		}
		if inspection.Labels[key] == value {
			listed = append(listed, containers.ListedContainer{
				ContainerID: inspection.ContainerID, Labels: inspection.Labels,
			})
		}
	}
	return listed, nil
}

// inspectionOfFixture decodes one Docker inspect document of the fixture the
// way the engine client decodes the daemon's answer.
func inspectionOfFixture(document map[string]any) (containers.ContainerInspection, error) {
	encoded, err := json.Marshal(document)
	if err != nil {
		return containers.ContainerInspection{}, err
	}
	return containers.DecodeDockerContainerInspection(encoded)
}

func (c *fakeCollectorDockerClient) InspectContainer(
	_ context.Context, containerID string,
) (containers.ContainerInspection, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return inspectionOfFixture(c.containers[containerID])
}

func (c *fakeCollectorDockerClient) ContainerLogsTail(
	_ context.Context, containerID string, tail int,
) ([]byte, error) {
	if tail != containerLogTailLines {
		return nil, fmt.Errorf("tail = %d, want %d", tail, containerLogTailLines)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	log, ok := c.logs[containerID]
	if !ok {
		// A non-nil empty payload, so an empty log is distinguishable from a
		// failed one, exactly as the real client's bounded read is.
		return []byte{}, nil
	}
	return log, nil
}

func (c *fakeCollectorDockerClient) DaemonEvents(
	context.Context, int64, int64,
) ([]containers.RuntimeEvent, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.daemonEvents, c.eventsErr
}

func (c *fakeCollectorDockerClient) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closes++
}

// fakeHardwareRegistry stands in for the provider registry without touching
// NVML or Metal.
type fakeHardwareRegistry struct {
	initializeErr error
	sampleErr     error
	closeErr      error
	initialized   int
	sampled       int
	closed        int
}

func (r *fakeHardwareRegistry) Initialize(context.Context) ([]domain.ComputeDevice, error) {
	r.initialized++
	return nil, r.initializeErr
}

func (r *fakeHardwareRegistry) Sample(
	context.Context,
) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	r.sampled++
	return nil, nil, r.sampleErr
}

func (r *fakeHardwareRegistry) Close(context.Context) error {
	r.closed++
	return r.closeErr
}

// collectorFixture is one seeded error report plus every collaborator a
// collection needs.
type collectorFixture struct {
	store            *fakeCollectorStore
	outbox           *recordingEventOutbox
	docker           *fakeCollectorDockerClient
	dockerErr        error
	registry         *fakeHardwareRegistry
	log              *recordingLog
	dataDirectory    string
	packageDirectory string
	errorReportID    string
	occurredAt       time.Time
	packageSizeLimit int64
}

const seededDescription = "SEED TIMELINE DESCRIPTION"

func newCollectorFixture(t *testing.T) *collectorFixture {
	t.Helper()
	dataDirectory := t.TempDir()
	errorReportID := "6f1d2a34-5678-7abc-9def-0a1b2c3d4e5f"
	packageDirectory := filepath.Join(dataDirectory, "error-reports", errorReportID)
	if err := os.MkdirAll(packageDirectory, 0o755); err != nil {
		t.Fatalf("creating the package directory: %v", err)
	}
	occurredAt := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	seedFiles := map[string]string{
		"stack_trace.txt":      "boom\n",
		"log_tail.txt":         "a line before the failure\n",
		"metrics_history.prom": "# TYPE onprem_ai_inference_node_cpu_utilization_percent gauge\n",
	}
	timelineSeed := fmt.Sprintf(
		`{"window_seconds":%d,"occurred_at":%q,"complete":false,"entries":[{"occurred_at":%q,`+
			`"source":"node connection to the control plane","summary":"connected to control-plane:9451"}]}`,
		CaptureWindowSeconds, timestampISOFormat(occurredAt), timestampISOFormat(occurredAt.Add(-time.Second)),
	)
	seedFiles[timelineFileName] = timelineSeed
	packageFiles := []PackageFile{}
	for _, name := range []string{
		"stack_trace.txt", "log_tail.txt", "metrics_history.prom", timelineFileName,
	} {
		path := filepath.Join(packageDirectory, name)
		if err := os.WriteFile(path, []byte(seedFiles[name]), 0o644); err != nil {
			t.Fatalf("writing the seed file %s: %v", name, err)
		}
		information, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stating the seed file %s: %v", name, err)
		}
		description := "seed file"
		if name == timelineFileName {
			description = seededDescription
		}
		packageFiles = append(packageFiles, PackageFile{
			Path: name, ByteSize: information.Size(), Description: description,
		})
	}
	store := newFakeCollectorStore()
	store.rows[errorReportID] = LocalRecord{
		Report: Report{
			ErrorReportID:   errorReportID,
			OccurredAt:      occurredAt,
			InferenceNodeID: "",
			Domain:          DomainInferenceServices,
			Operation:       "reconcile inference service replica",
			Error: ErrorDetail{
				Code: "container-exited", Message: "Container vllm exited with code 1",
				Retryable: true, Context: map[string]string{},
			},
			InvolvedObjectIDs: map[string]string{"inference_service_replica_id": "r-1"},
			OccurrenceCount:   1,
			LastOccurredAt:    occurredAt,
			PackageState:      PackageStatePending,
			PackageFiles:      packageFiles,
			PackageSizeBytes:  0,
		},
		CoalescingKey: "fixture-key",
		PackagePath:   packageDirectory,
	}
	outbox := &recordingEventOutbox{}
	// Send 1 of up to 4 already happened: the seed appended the PENDING report
	// before it launched the collector, so the collector's resend is a new
	// outbox row, not a rewrite of the first. The seed stamps this node's id
	// onto what it sends — the row itself never persists it.
	seedSend := store.rows[errorReportID].Report
	seedSend.InferenceNodeID = inferenceNodeID
	if _, err := AppendErrorReportEvent(context.Background(), outbox, seedSend, 7); err != nil {
		t.Fatalf("seeding the first outbox append: %v", err)
	}
	return &collectorFixture{
		store:  store,
		outbox: outbox,
		docker: &fakeCollectorDockerClient{
			containers: map[string]map[string]any{},
			logs:       map[string][]byte{},
		},
		registry:         &fakeHardwareRegistry{},
		log:              &recordingLog{},
		dataDirectory:    dataDirectory,
		packageDirectory: packageDirectory,
		errorReportID:    errorReportID,
		occurredAt:       occurredAt,
	}
}

// deps builds the collector dependencies over the fixture, with the Docker
// factory the caller chose: the fake client, a refusal, or nothing wired.
func (f *collectorFixture) deps() collectorDependencies {
	dockerClient := func(context.Context) (dockerEvidenceClient, error) {
		if f.dockerErr != nil {
			return nil, f.dockerErr
		}
		return f.docker, nil
	}
	return collectorDependencies{
		errorReportStore:      f.store,
		Outbox:                f.outbox,
		InferenceNodeID:       inferenceNodeID,
		DataDirectory:         f.dataDirectory,
		DockerClient:          dockerClient,
		HardwareRegistry:      func() HardwareRegistry { return f.registry },
		packageSizeLimitBytes: f.packageSizeLimit,
		Log:                   slog.New(f.log),
	}
}

// collect runs one collection and fails the test if it returns an error.
func (f *collectorFixture) collect(t *testing.T) {
	t.Helper()
	if err := collectErrorReportPackage(context.Background(), f.deps(), f.errorReportID); err != nil {
		t.Fatalf("collectErrorReportPackage() error = %v", err)
	}
}

func (f *collectorFixture) row() LocalRecord { return f.store.row(f.errorReportID) }

func (f *collectorFixture) packageFile(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(f.packageDirectory, name))
	if err != nil {
		t.Fatalf("reading the package file %s: %v", name, err)
	}
	return string(content)
}

func (f *collectorFixture) manifest(t *testing.T) map[string]any {
	t.Helper()
	manifest := map[string]any{}
	if err := json.Unmarshal([]byte(f.packageFile(t, "manifest.json")), &manifest); err != nil {
		t.Fatalf("decoding manifest.json: %v", err)
	}
	return manifest
}

// manifestNumber reads one manifest number: protojson emits 64-bit integers
// as strings, and a reader of manifest.json should not care which spelling it
// met.
func manifestNumber(manifest map[string]any, key string) int64 {
	switch value := manifest[key].(type) {
	case float64:
		return int64(value)
	case string:
		parsed, _ := strconv.ParseInt(value, 10, 64)
		return parsed
	default:
		return 0
	}
}

func manifestFiles(manifest map[string]any) map[string]map[string]any {
	files := map[string]map[string]any{}
	for _, entry := range manifest["packageFiles"].([]any) {
		file := entry.(map[string]any)
		files[file["path"].(string)] = file
	}
	return files
}

func TestTheSpecValuesAreTheOnesTheCollectorUses(t *testing.T) {
	if collectorTimeout != 60*time.Second {
		t.Fatalf("collectorTimeout = %v, want 60s", collectorTimeout)
	}
	if collectorAddressSpaceLimitBytes != 512*1024*1024 {
		t.Fatalf("collectorAddressSpaceLimitBytes = %d, want 512 MiB", collectorAddressSpaceLimitBytes)
	}
	if collectorConcurrency != 2 {
		t.Fatalf("collectorConcurrency = %d, want 2", collectorConcurrency)
	}
	if packageSizeLimitBytes != 200*1024*1024 {
		t.Fatalf("packageSizeLimitBytes = %d, want 200 MiB", packageSizeLimitBytes)
	}
	if trimFloorBytes != 4096 {
		t.Fatalf("trimFloorBytes = %d, want 4096", trimFloorBytes)
	}
	// Pins the spelling this package cannot import from nodeevents (the
	// import cycle wire.go documents); nodeevents' own test keeps the two in
	// step from its side.
	if payloadKindReplicaEvent != "inference-service-replica-event" {
		t.Fatalf("payloadKindReplicaEvent = %q", payloadKindReplicaEvent)
	}
}

func TestItAddsTheNodeFilesAndMarksTheRowAvailable(t *testing.T) {
	fixture := newCollectorFixture(t)
	fixture.docker.containers["c1"] = map[string]any{
		"Id":   "c1",
		"Name": "/onprem-ai-r-1-vllm",
		"Config": map[string]any{
			"Env":    []any{"HF_TOKEN=hf_zzz", "VLLM_PORT=8000"},
			"Image":  "vllm:1",
			"Labels": map[string]any{containers.LabelInferenceNodeID: inferenceNodeID},
		},
		"State": map[string]any{"Status": "exited", "ExitCode": float64(1)},
	}
	fixture.docker.logs["c1"] = []byte("line one\nline two\n")
	dieAt := time.Unix(fixture.occurredAt.Add(-time.Minute).Unix(), 0).UTC()
	fixture.docker.daemonEvents = []containers.RuntimeEvent{{
		Type: "container", Action: "die", ActorName: "vllm", OccurredAt: &dieAt,
	}}
	fixture.collect(t)

	for _, name := range []string{"state_snapshot.json", "gpus.json", "host.json"} {
		if _, err := os.Stat(filepath.Join(fixture.packageDirectory, name)); err != nil {
			t.Fatalf("the package has no %s: %v", name, err)
		}
	}
	if got := fixture.packageFile(t, "containers/onprem-ai-r-1-vllm.log"); got != "line one\nline two\n" {
		t.Fatalf("the container log = %q", got)
	}
	inspect := map[string]any{}
	if err := json.Unmarshal([]byte(fixture.packageFile(t, "containers/onprem-ai-r-1-vllm.inspect.json")), &inspect); err != nil {
		t.Fatalf("decoding the inspect output: %v", err)
	}
	config := inspect["Config"].(map[string]any)
	env := []string{}
	for _, entry := range config["Env"].([]any) {
		env = append(env, entry.(string))
	}
	if strings.Join(env, "|") != "HF_TOKEN=[REDACTED]|VLLM_PORT=8000" {
		t.Fatalf("the inspect Env = %v, want the secret redacted and the rest kept", env)
	}
	timeline := map[string]any{}
	if err := json.Unmarshal([]byte(fixture.packageFile(t, timelineFileName)), &timeline); err != nil {
		t.Fatalf("decoding the timeline: %v", err)
	}
	if timeline["complete"] != true {
		t.Fatalf("timeline complete = %v, want true", timeline["complete"])
	}
	sawDocker := false
	for _, entry := range timeline["entries"].([]any) {
		if entry.(map[string]any)["source"] == "docker" {
			sawDocker = true
			if summary := entry.(map[string]any)["summary"]; summary != "container die vllm" {
				t.Fatalf("the docker entry's summary = %v", summary)
			}
		}
	}
	if !sawDocker {
		t.Fatalf("the timeline carries no docker entry: %v", timeline["entries"])
	}

	row := fixture.row()
	if row.PackageState() != PackageStateAvailable {
		t.Fatalf("the row's package state = %q, want AVAILABLE", row.PackageState())
	}
	if row.Report.PackageSizeBytes <= 0 {
		t.Fatalf("the row's package size = %d, want the summed files", row.Report.PackageSizeBytes)
	}
	manifest := fixture.manifest(t)
	files := manifestFiles(manifest)
	for _, path := range []string{
		"stack_trace.txt", "log_tail.txt", "metrics_history.prom", timelineFileName,
		"state_snapshot.json", "gpus.json", "host.json",
		"containers/onprem-ai-r-1-vllm.log", "containers/onprem-ai-r-1-vllm.inspect.json",
	} {
		if _, ok := files[path]; !ok {
			t.Fatalf("the manifest does not list %s: %v", path, files)
		}
	}
	if manifestNumber(manifest, "packageSizeBytes") != row.Report.PackageSizeBytes {
		t.Fatalf("manifest packageSizeBytes = %v, want the row's %d",
			manifest["packageSizeBytes"], row.Report.PackageSizeBytes)
	}
	// The timeline keeps the description the seed gave it.
	if files[timelineFileName]["description"] != seededDescription {
		t.Fatalf("the completed timeline's description = %v, want the seed's",
			files[timelineFileName]["description"])
	}

	// Send 3 of up to 4: the complete package reaches the control plane's row
	// without an operator asking for anything.
	reports := fixture.outbox.errorReports()
	if len(reports) != 2 {
		t.Fatalf("the outbox holds %d error reports, want the seed's send and the resend", len(reports))
	}
	resent := reports[len(reports)-1]
	if resent.GetPackageState() != platformv1.ErrorReportPackageState_ERROR_REPORT_PACKAGE_STATE_AVAILABLE {
		t.Fatalf("the resend's package state = %v", resent.GetPackageState())
	}
	if resent.GetPackageStateReason() != "" {
		t.Fatalf("the resend's reason = %q, want empty", resent.GetPackageStateReason())
	}
	if resent.GetPackageSizeBytes() != uint64(row.Report.PackageSizeBytes) {
		t.Fatalf("the resend's size = %d, want %d", resent.GetPackageSizeBytes(), row.Report.PackageSizeBytes)
	}
	if resent.GetInferenceNodeId() != inferenceNodeID {
		t.Fatalf("the resend's node id = %q", resent.GetInferenceNodeId())
	}
}

func TestAReplicaFailureCarriesTheReplicaSpecAsRedactedProtobufJSON(t *testing.T) {
	fixture := newCollectorFixture(t)
	directProcess := &platformv1.DirectProcessExecutionSpec{
		Engine: platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER,
		Environment: []*platformv1.EnvironmentVariable{
			{Name: "HF_TOKEN", Source: &platformv1.EnvironmentVariable_Value{Value: "hf_zzz"}},
			{Name: "LLAMA_PORT", Source: &platformv1.EnvironmentVariable_Value{Value: "8000"}},
		},
	}
	fixture.store.desiredState = &platformv1.DesiredState{
		InferenceNodeId:      inferenceNodeID,
		DesiredStateRevision: 7,
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{{
			InferenceServiceReplicaId: "r-1",
			InferenceServiceId:        "s-1",
			Execution:                 &platformv1.InferenceServiceReplicaSpec_DirectProcess{DirectProcess: directProcess},
		}},
	}
	fixture.dockerErr = errors.New("no Docker on this host")
	fixture.collect(t)

	written := map[string]any{}
	if err := json.Unmarshal([]byte(fixture.packageFile(t, "replica_spec.json")), &written); err != nil {
		t.Fatalf("decoding replica_spec.json: %v", err)
	}
	if written["inferenceServiceReplicaId"] != "r-1" {
		t.Fatalf("inferenceServiceReplicaId = %v", written["inferenceServiceReplicaId"])
	}
	environment := map[string]string{}
	execution := written["directProcess"].(map[string]any)
	for _, variable := range execution["environment"].([]any) {
		variableMap := variable.(map[string]any)
		value, _ := variableMap["value"].(string)
		environment[variableMap["name"].(string)] = value
	}
	if environment["LLAMA_PORT"] != "8000" {
		t.Fatalf("LLAMA_PORT = %q, want 8000", environment["LLAMA_PORT"])
	}
	if environment["HF_TOKEN"] != redaction.Redacted {
		t.Fatalf("HF_TOKEN = %q, want %q", environment["HF_TOKEN"], redaction.Redacted)
	}
	if strings.Contains(fixture.packageFile(t, "replica_spec.json"), "hf_zzz") {
		t.Fatal("replica_spec.json carries the secret value")
	}
}

func TestADockerDaemonThatRefusesLeavesThePackageAvailableAndSaysWhy(t *testing.T) {
	fixture := newCollectorFixture(t)
	fixture.dockerErr = errors.New(
		"Cannot connect to the Docker daemon at unix:///var/run/docker.sock",
	)
	fixture.collect(t)

	row := fixture.row()
	if row.PackageState() != PackageStateAvailable {
		t.Fatalf("the row's package state = %q, want AVAILABLE", row.PackageState())
	}
	files := manifestFiles(fixture.manifest(t))
	notes, ok := files[collectionNotesFileName]
	if !ok {
		t.Fatalf("the manifest does not list the collection notes: %v", files)
	}
	if !strings.Contains(notes["description"].(string), "Cannot connect to the Docker daemon") {
		t.Fatalf("the notes' description = %q, want the refusal's own words", notes["description"])
	}
	if !strings.Contains(fixture.packageFile(t, collectionNotesFileName), "docker.sock") {
		t.Fatalf("the notes file does not say which socket: %q",
			fixture.packageFile(t, collectionNotesFileName))
	}
}

// deploymentPlanReferenceFor builds the deployment plan reference the
// control plane would send for the given files, and lays the files out in the
// node's plan directory, exactly as a completed download would have left them.
func deploymentPlanReferenceFor(t *testing.T, dataDirectory string, files map[string][]byte) *platformv1.DeploymentPlanReference {
	t.Helper()
	listed := make([]deploymentplans.File, 0, len(files))
	message := &platformv1.DeploymentPlanReference{DeploymentPlanFormatVersion: deploymentplans.FormatVersion}
	for relativePath, content := range files {
		sha := sha256.Sum256(content)
		digest := hex.EncodeToString(sha[:])
		listed = append(listed, deploymentplans.File{
			RelativePath: relativePath, SizeBytes: uint64(len(content)), SHA256: digest,
		})
		message.Files = append(message.Files, &platformv1.DeploymentPlanFile{
			RelativePath: relativePath, SizeBytes: uint64(len(content)), Sha256: digest,
		})
	}
	message.DeploymentPlanDigest = deploymentplans.TreeDigest(listed)
	for relativePath, content := range files {
		diskPath := filepath.Join(dataDirectory, "deployment-plans", message.DeploymentPlanDigest, filepath.FromSlash(relativePath))
		if err := os.MkdirAll(filepath.Dir(diskPath), 0o750); err != nil {
			t.Fatalf("laying out the plan file %s: %v", relativePath, err)
		}
		if err := os.WriteFile(diskPath, content, 0o600); err != nil {
			t.Fatalf("writing the plan file %s: %v", relativePath, err)
		}
	}
	return message
}

// planFiles is the plan one failed replica ran: the compose file the launch
// command came from, the profile beside it, and a container file in a subdirectory.
var planFiles = map[string][]byte{
	"compose.yaml":                        []byte("services:\n  vllm:\n    entrypoint: [\"vllm\", \"serve\"]\n"),
	"ai-deploy.yaml":                      []byte("model:\n  format: onnx\n"),
	"container-files/chat_template.jinja": []byte("{% for message in messages %}\n"),
}

func TestAReplicaFailureCarriesTheDeploymentPlanFilesItWasToldToRun(t *testing.T) {
	fixture := newCollectorFixture(t)
	reference := deploymentPlanReferenceFor(t, fixture.dataDirectory, planFiles)
	fixture.store.desiredState = &platformv1.DesiredState{
		InferenceNodeId:      inferenceNodeID,
		DesiredStateRevision: 7,
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{{
			InferenceServiceReplicaId: "r-1",
			InferenceServiceId:        "s-1",
			Execution: &platformv1.InferenceServiceReplicaSpec_DeploymentPlan{
				DeploymentPlan: reference,
			},
		}},
	}
	fixture.dockerErr = errors.New("no Docker on this host")
	fixture.collect(t)

	row := fixture.row()
	listed := map[string]PackageFile{}
	for _, file := range row.Report.PackageFiles {
		listed[file.Path] = file
	}
	for relativePath, content := range planFiles {
		packagePath := "deployment-plans/" + reference.DeploymentPlanDigest + "/" + relativePath
		file, present := listed[packagePath]
		if !present {
			t.Fatalf("the package lists no %s: %v", packagePath, row.Report.PackageFiles)
		}
		if file.ByteSize != int64(len(content)) {
			t.Fatalf("the package's %s is %d bytes, want %d", packagePath, file.ByteSize, len(content))
		}
		if !strings.Contains(file.Description, "exactly the bytes the failed replica was told to run") {
			t.Fatalf("the description of %s = %q", packagePath, file.Description)
		}
		if got := fixture.packageFile(t, packagePath); got != string(content) {
			t.Fatalf("the package's %s is not the plan's bytes:\n%s", packagePath, got)
		}
	}
}

func TestAMissingPlanDirectoryIsANotedAbsenceNeverAPresentEmptyFile(t *testing.T) {
	fixture := newCollectorFixture(t)
	// The reference is valid; the node no longer holds the plan (it was
	// removed after the replica failed), so the reads find nothing.
	listed := []deploymentplans.File{}
	message := &platformv1.DeploymentPlanReference{DeploymentPlanFormatVersion: deploymentplans.FormatVersion}
	for relativePath, content := range planFiles {
		sha := sha256.Sum256(content)
		digest := hex.EncodeToString(sha[:])
		listed = append(listed, deploymentplans.File{
			RelativePath: relativePath, SizeBytes: uint64(len(content)), SHA256: digest,
		})
		message.Files = append(message.Files, &platformv1.DeploymentPlanFile{
			RelativePath: relativePath, SizeBytes: uint64(len(content)), Sha256: digest,
		})
	}
	message.DeploymentPlanDigest = deploymentplans.TreeDigest(listed)
	fixture.store.desiredState = &platformv1.DesiredState{
		InferenceNodeId:      inferenceNodeID,
		DesiredStateRevision: 7,
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{{
			InferenceServiceReplicaId: "r-1",
			InferenceServiceId:        "s-1",
			Execution: &platformv1.InferenceServiceReplicaSpec_DeploymentPlan{
				DeploymentPlan: message,
			},
		}},
	}
	fixture.dockerErr = errors.New("no Docker on this host")
	fixture.collect(t)

	row := fixture.row()
	for _, file := range row.Report.PackageFiles {
		if strings.HasPrefix(file.Path, "deployment-plans/") {
			t.Fatalf("a plan file landed without the plan being held: %v", file)
		}
	}
	notes := fixture.packageFile(t, "collection_notes.txt")
	if !strings.Contains(notes, "no deployment plan files") ||
		!strings.Contains(notes, "replica_spec.json") {
		t.Fatalf("the absence note does not say what the package still identifies:\n%s", notes)
	}
	// The digest is still identifiable: the spec rode beside the absence.
	if !strings.Contains(fixture.packageFile(t, "replica_spec.json"), message.DeploymentPlanDigest) {
		t.Fatal("replica_spec.json lost the plan digest")
	}
}

func TestThePackageCapHoldsAndThePlanFilesStayWhole(t *testing.T) {
	fixture := newCollectorFixture(t)
	// A cap no trim of the seed files can reach: the trimmer cuts what it
	// may (the seeds), notes that the rest is evidence it will not cut, and
	// the plan file rides whole -- it is evidence, not bulk.
	fixture.packageSizeLimit = 16 * 1024
	reference := deploymentPlanReferenceFor(t, fixture.dataDirectory, planFiles)
	fixture.store.desiredState = &platformv1.DesiredState{
		InferenceNodeId:      inferenceNodeID,
		DesiredStateRevision: 7,
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{{
			InferenceServiceReplicaId: "r-1",
			InferenceServiceId:        "s-1",
			Execution: &platformv1.InferenceServiceReplicaSpec_DeploymentPlan{
				DeploymentPlan: reference,
			},
		}},
	}
	fixture.dockerErr = errors.New("no Docker on this host")
	fixture.collect(t)

	packagePath := "deployment-plans/" + reference.DeploymentPlanDigest + "/compose.yaml"
	if got := fixture.packageFile(t, packagePath); got != string(planFiles["compose.yaml"]) {
		t.Fatalf("the plan file was cut or dropped:\n%s", got)
	}
}

func TestContainerLogsAreTrimmedFirstWhenThePackageExceedsTheCap(t *testing.T) {
	fixture := newCollectorFixture(t)
	fixture.packageSizeLimit = 64 * 1024
	fixture.docker.containers["c1"] = map[string]any{
		"Id":   "c1",
		"Name": "/onprem-ai-r-1-vllm",
		"Config": map[string]any{
			"Env": []any{}, "Image": "vllm:1", "Labels": map[string]any{containers.LabelInferenceNodeID: inferenceNodeID},
		},
		"State": map[string]any{"Status": "exited", "ExitCode": float64(1)},
	}
	big := strings.Builder{}
	for index := 0; index < 32_000; index++ {
		fmt.Fprintf(&big, "line %d of a very chatty engine\n", index)
	}
	fixture.docker.logs["c1"] = []byte(big.String())
	fixture.collect(t)

	row := fixture.row()
	if row.Report.PackageSizeBytes > 64*1024 {
		t.Fatalf("the row's package size = %d, want at most the 64 KiB cap", row.Report.PackageSizeBytes)
	}
	var logFile *PackageFile
	for index, file := range row.Report.PackageFiles {
		if strings.HasSuffix(file.Path, ".log") {
			logFile = &row.Report.PackageFiles[index]
		}
	}
	if logFile == nil {
		t.Fatalf("the row lists no container log: %v", row.Report.PackageFiles)
	}
	description := strings.ToLower(logFile.Description)
	if !strings.Contains(description, "trimmed") ||
		!strings.Contains(logFile.Description, "oldest lines first") ||
		!strings.Contains(description, "cap") {
		t.Fatalf("the trimmed log's description = %q", logFile.Description)
	}
	trimmed := fixture.packageFile(t, "containers/onprem-ai-r-1-vllm.log")
	if len(trimmed) < trimFloorBytes {
		t.Fatalf("the trimmed log is %d bytes, below the floor", len(trimmed))
	}
	if !strings.HasSuffix(trimmed, "line 31999 of a very chatty engine\n") {
		t.Fatal("the tail is where the failure is; the last line must survive")
	}
	if strings.Contains(trimmed, "line 0 of a very chatty engine") {
		t.Fatal("the trimmed log still carries its oldest lines")
	}
	// Never trimmed, whatever the cap says.
	if _, err := os.Stat(filepath.Join(fixture.packageDirectory, "stack_trace.txt")); err != nil {
		t.Fatalf("the stack trace was trimmed or dropped: %v", err)
	}
	if fixture.manifest(t)["errorReportId"] != fixture.errorReportID {
		t.Fatal("the manifest does not name the error report")
	}
}

func TestTheCollectionNotesFileIsRedactedAndNotOnlyItsDescription(t *testing.T) {
	fixture := newCollectorFixture(t)
	fixture.dockerErr = errors.New(
		"Docker API GET /info returned HTTP 401: proxy rejected " +
			"'Authorization: Bearer sk-live-SECRET' for " +
			"https://docker-proxy.example/info?token=sk-live-SECRET",
	)
	fixture.collect(t)

	notes := fixture.packageFile(t, collectionNotesFileName)
	if strings.Contains(notes, "sk-live-SECRET") {
		t.Fatal("the collection notes carry the secret")
	}
	if !strings.Contains(notes, "[REDACTED]") {
		t.Fatal("the collection notes do not show the redaction")
	}
	// Everything non-secret survives, or the note stops being actionable.
	if !strings.Contains(notes, "HTTP 401") {
		t.Fatalf("the notes dropped the status: %q", notes)
	}
	for _, file := range fixture.row().Report.PackageFiles {
		if file.Path == collectionNotesFileName && strings.Contains(file.Description, "sk-live-SECRET") {
			t.Fatal("the notes' description carries the secret")
		}
	}
}

func TestAPayloadDeeperThanTheRedactionLimitSaysSoInsteadOfPassingThrough(t *testing.T) {
	fixture := newCollectorFixture(t)
	deep := map[string]any{"HF_TOKEN": "hf_zzz"}
	for level := 0; level < 30; level++ {
		deep = map[string]any{"nested": deep}
	}
	container := map[string]any{
		"Id":   "c1",
		"Name": "/onprem-ai-r-1-vllm",
		"Config": map[string]any{
			"Env": []any{}, "Image": "vllm:1", "Labels": map[string]any{containers.LabelInferenceNodeID: inferenceNodeID},
		},
		"State":       map[string]any{"Status": "exited", "ExitCode": float64(1)},
		"GraphDriver": deep,
	}
	fixture.docker.containers["c1"] = container
	fixture.collect(t)

	written := fixture.packageFile(t, "containers/onprem-ai-r-1-vllm.inspect.json")
	if strings.Contains(written, "hf_zzz") {
		t.Fatal("the inspect output carries the secret below the depth limit")
	}
	if !strings.Contains(written, "[depth limit reached]") {
		t.Fatal("the inspect output does not say the walk stopped walking")
	}
}

func TestTheStateSnapshotCarriesThisHostsUptime(t *testing.T) {
	fixture := newCollectorFixture(t)
	fixture.dockerErr = errors.New("no Docker on this host")
	fixture.collect(t)

	snapshot := map[string]any{}
	if err := json.Unmarshal([]byte(fixture.packageFile(t, "state_snapshot.json")), &snapshot); err != nil {
		t.Fatalf("decoding state_snapshot.json: %v", err)
	}
	if uptime, ok := snapshot["uptime_seconds"].(float64); ok {
		if uptime <= 0 {
			t.Fatalf("uptime_seconds = %v, want a positive number", uptime)
		}
	} else if snapshot["uptime_seconds"] != nil {
		t.Fatalf("uptime_seconds = %v, want a number or null", snapshot["uptime_seconds"])
	} else {
		notes := fixture.packageFile(t, collectionNotesFileName)
		if !strings.Contains(notes, "uptime") {
			t.Fatalf("the notes do not say the uptime could not be read: %q", notes)
		}
	}
	if snapshot["host_operating_system"] == "" {
		t.Fatal("the snapshot carries no operating system")
	}
	if snapshot["boot_id"] == "" {
		t.Fatal("the snapshot carries no boot id")
	}
}

func TestAContainerOfAnotherInferenceNodeOnThisDaemonIsLeftAlone(t *testing.T) {
	fixture := newCollectorFixture(t)
	fixture.store.desiredState = &platformv1.DesiredState{
		InferenceNodeId:      inferenceNodeID,
		DesiredStateRevision: 3,
	}
	owned := map[string]any{containers.LabelInferenceNodeID: inferenceNodeID}
	foreign := map[string]any{containers.LabelInferenceNodeID: "11111111-2222-3333-4444-555555555555"}
	fixture.docker.containers["ours"] = map[string]any{
		"Id": "ours", "Name": "/onprem-ai-r-1-vllm",
		"Config": map[string]any{"Env": []any{}, "Image": "vllm:1", "Labels": owned},
		"State":  map[string]any{"Status": "exited", "ExitCode": float64(1)},
	}
	fixture.docker.containers["theirs"] = map[string]any{
		"Id": "theirs", "Name": "/onprem-ai-r-9-vllm",
		"Config": map[string]any{"Env": []any{}, "Image": "vllm:1", "Labels": foreign},
		"State":  map[string]any{"Status": "running", "ExitCode": float64(0)},
	}
	fixture.collect(t)

	if _, err := os.Stat(filepath.Join(fixture.packageDirectory, "containers", "onprem-ai-r-1-vllm.log")); err != nil {
		t.Fatalf("this node's container log is missing: %v", err)
	}
	for _, name := range []string{"onprem-ai-r-9-vllm.log", "onprem-ai-r-9-vllm.inspect.json"} {
		if _, err := os.Stat(filepath.Join(fixture.packageDirectory, "containers", name)); err == nil {
			t.Fatalf("another inference node's %s was collected", name)
		}
	}
	if fixture.docker.labels[0] != containers.LabelInferenceNodeID+"="+inferenceNodeID {
		t.Fatalf("the listing label = %q, want the desired state's node id", fixture.docker.labels[0])
	}
}

func TestContainersAreFilteredByThisNodesIdWhenNoDesiredStateExists(t *testing.T) {
	fixture := newCollectorFixture(t)
	if fixture.store.desiredState != nil {
		t.Fatal("the fixture should hold no desired state for this test")
	}
	owned := map[string]any{containers.LabelInferenceNodeID: inferenceNodeID}
	foreign := map[string]any{containers.LabelInferenceNodeID: "11111111-2222-3333-4444-555555555555"}
	fixture.docker.containers["ours"] = map[string]any{
		"Id": "ours", "Name": "/onprem-ai-r-1-vllm",
		"Config": map[string]any{"Env": []any{}, "Image": "vllm:1", "Labels": owned},
		"State":  map[string]any{"Status": "exited", "ExitCode": float64(1)},
	}
	fixture.docker.containers["theirs"] = map[string]any{
		"Id": "theirs", "Name": "/onprem-ai-r-9-vllm",
		"Config": map[string]any{"Env": []any{}, "Image": "vllm:1", "Labels": foreign},
		"State":  map[string]any{"Status": "running", "ExitCode": float64(0)},
	}
	fixture.collect(t)

	if fixture.docker.labels[0] != containers.LabelInferenceNodeID+"="+inferenceNodeID {
		t.Fatalf("the listing label = %q, want this node's own id", fixture.docker.labels[0])
	}
	if _, err := os.Stat(filepath.Join(fixture.packageDirectory, "containers", "onprem-ai-r-1-vllm.log")); err != nil {
		t.Fatalf("this node's container log is missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fixture.packageDirectory, "containers", "onprem-ai-r-9-vllm.inspect.json")); err == nil {
		t.Fatal("another inference node's inspect output was collected")
	}
}

func TestTheTimelineCarriesTheReplicaEventsThisNodePersisted(t *testing.T) {
	fixture := newCollectorFixture(t)
	event := &platformv1.InferenceServiceReplicaEvent{
		InferenceServiceReplicaId: "r-1",
		Kind:                      "docker-call-failed",
		// Inside the fifteen-minute window that ends at the failure: an event
		// the node recorded *after* the failure is not what led to it.
		OccurredAt: timestamppb.New(fixture.occurredAt.Add(-5 * time.Second)),
		Error: &platformv1.ErrorDetail{
			Code: "docker-call-failed", Message: "exit 1", Retryable: true,
		},
	}
	encoded, err := proto.Marshal(&platformv1.NodeEvent{
		Payload: &platformv1.NodeEvent_InferenceServiceReplicaEvent{
			InferenceServiceReplicaEvent: event,
		},
	})
	if err != nil {
		t.Fatalf("encoding the replica event: %v", err)
	}
	fixture.store.replicaEvents = [][]byte{encoded}
	fixture.dockerErr = errors.New("no Docker on this host")
	fixture.collect(t)

	if fixture.store.eventsKind != payloadKindReplicaEvent {
		t.Fatalf("the events query's payload kind = %q", fixture.store.eventsKind)
	}
	windowStart := fixture.occurredAt.Add(-CaptureWindowSeconds * time.Second)
	if !fixture.store.eventsWindow[0].Equal(windowStart) || !fixture.store.eventsWindow[1].Equal(fixture.occurredAt) {
		t.Fatalf("the events query's window = %v..%v", fixture.store.eventsWindow[0], fixture.store.eventsWindow[1])
	}
	timeline := map[string]any{}
	if err := json.Unmarshal([]byte(fixture.packageFile(t, timelineFileName)), &timeline); err != nil {
		t.Fatalf("decoding the timeline: %v", err)
	}
	replicaEntries := []map[string]any{}
	for _, entry := range timeline["entries"].([]any) {
		if entry.(map[string]any)["source"] == "inference service replica" {
			replicaEntries = append(replicaEntries, entry.(map[string]any))
		}
	}
	if len(replicaEntries) == 0 {
		t.Fatalf("the timeline carries no replica entries: %v", timeline["entries"])
	}
	summary := replicaEntries[0]["summary"].(string)
	if !strings.Contains(summary, "docker-call-failed") || !strings.Contains(summary, "r-1") {
		t.Fatalf("the replica entry's summary = %q", summary)
	}
	if !strings.Contains(summary, "exit 1") {
		t.Fatalf("the replica entry's summary carries no error: %q", summary)
	}
}

func TestContainerLogsAreDecodedOutOfDockersMultiplexedFraming(t *testing.T) {
	fixture := newCollectorFixture(t)
	fixture.docker.containers["c1"] = map[string]any{
		"Id": "c1", "Name": "/onprem-ai-r-1-vllm",
		"Config": map[string]any{"Env": []any{}, "Image": "vllm:1", "Labels": map[string]any{containers.LabelInferenceNodeID: inferenceNodeID}},
		"State":  map[string]any{"Status": "exited", "ExitCode": float64(1)},
	}
	first := []byte("engine started\n")
	second := []byte("engine died\n")
	framed := append([]byte{1, 0, 0, 0}, byte(len(first)>>24), byte(len(first)>>16), byte(len(first)>>8), byte(len(first)))
	framed = append(append(framed, first...), 2, 0, 0, 0, 0, 0, 0, byte(len(second)))
	framed = append(framed, second...)
	fixture.docker.logs["c1"] = framed
	fixture.collect(t)

	if got := fixture.packageFile(t, "containers/onprem-ai-r-1-vllm.log"); got != "engine started\nengine died\n" {
		t.Fatalf("the decoded log = %q, want the framing gone", got)
	}
}

func TestTheCompletedManifestNamesThisInferenceNode(t *testing.T) {
	fixture := newCollectorFixture(t)
	fixture.collect(t)
	if manifest := fixture.manifest(t); manifest["inferenceNodeId"] != inferenceNodeID {
		t.Fatalf("the manifest's node id = %v, want %q", manifest["inferenceNodeId"], inferenceNodeID)
	}
}

func TestTheCollectorsOwnLogLinesCarryNoSecrets(t *testing.T) {
	fixture := newCollectorFixture(t)
	fixture.docker.listErr = errors.New("docker refused: api_key=sk-live-supersecret")
	fixture.docker.eventsErr = errors.New("docker refused: api_key=sk-live-supersecret")
	fixture.collect(t)

	logged := fixture.log.text()
	if strings.Contains(logged, "sk-live-supersecret") {
		t.Fatalf("the collector's own log carries the secret: %q", logged)
	}
	if !strings.Contains(logged, "docker refused") {
		t.Fatalf("the reason itself must survive redaction: %q", logged)
	}
	notes := fixture.packageFile(t, collectionNotesFileName)
	if strings.Contains(notes, "sk-live-supersecret") {
		t.Fatalf("the collection notes carry the secret: %q", notes)
	}
	if fixture.docker.closes != 1 {
		t.Fatalf("the Docker client was closed %d times, want once", fixture.docker.closes)
	}
}

func TestADockerClientThatCannotBeReachedIsReportedRedacted(t *testing.T) {
	fixture := newCollectorFixture(t)
	fixture.dockerErr = errors.New("no socket: docker_token=sk-live-supersecret")
	fixture.collect(t)

	logged := fixture.log.text()
	if strings.Contains(logged, "sk-live-supersecret") {
		t.Fatalf("the collector's log carries the secret: %q", logged)
	}
	if !strings.Contains(logged, "no socket") {
		t.Fatalf("the collector's log dropped the reason: %q", logged)
	}
}

func TestNoJournalIsReadWhenTheStartMarkerNamedNoProcess(t *testing.T) {
	fixture := newCollectorFixture(t)
	previous := readJournalForProcess
	reads := []int{}
	readJournalForProcess = func(pid int, since, until time.Time) (string, error) {
		reads = append(reads, pid)
		return "", nil
	}
	t.Cleanup(func() { readJournalForProcess = previous })

	// The seeded row carries no previous_process_id, exactly as an
	// unclean-shutdown report built from an unreadable start marker does.
	c := &collector{
		ctx:  context.Background(),
		deps: fixture.deps(),
		log:  slog.New(fixture.log),
	}
	written, err := c.writeLogTailFromJournal(fixture.packageDirectory, &LocalRecord{
		Report: fixture.row().Report,
	}, fixture.occurredAt.Add(-CaptureWindowSeconds*time.Second))
	if err != nil {
		t.Fatalf("writeLogTailFromJournal() error = %v", err)
	}
	if len(reads) != 0 {
		t.Fatalf("the journal was read %d times, want none", len(reads))
	}
	if len(written) != 0 {
		t.Fatalf("writeLogTailFromJournal() wrote %v, want nothing", written)
	}
	if !anyStringContains(c.notes, "process id") {
		t.Fatalf("the notes do not say why the journal was not read: %v", c.notes)
	}
}

// TestThePackageAndTheMessageAgreeOnTheDeadProcesssLogLines (#349 G1): the
// start reads the dead process's lines once and its message says whether it
// did; the collector neither reads them again nor drops what the start read,
// so the package says what the message says.
func TestThePackageAndTheMessageAgreeOnTheDeadProcesssLogLines(t *testing.T) {
	fixture := newCollectorFixture(t)
	previous := readJournalForProcess
	t.Cleanup(func() { readJournalForProcess = previous })
	readJournalForProcess = func(int, time.Time, time.Time) (string, error) {
		t.Error("the collector read the dead process's journal again, and its answer could disagree with the message")
		return "", errors.New("not expected")
	}
	marker := &StartMarker{PID: 4242, Version: "5.10.0", StartedAt: time.Date(2026, 9, 6, 11, 0, 0, 0, time.UTC)}

	t.Run("a refused read", func(t *testing.T) {
		reason := "No journal reader on this host could return the previous inference node process's log lines: " +
			"`journalctl _PID=4242` returned no log line of process 4242"
		row := fixture.row()
		row.Report.Error = ErrorDetail{
			Code:    CodeUncleanShutdown,
			Message: uncleanShutdownMessage(marker, errors.New(reason)),
			Context: map[string]string{knownerrors.PreviousProcessLogReadError: reason},
		}
		row.Report.InvolvedObjectIDs = map[string]string{"previous_process_id": "4242"}
		kept := []PackageFile{}
		for _, file := range row.Report.PackageFiles {
			if file.Path != "log_tail.txt" {
				kept = append(kept, file)
			}
		}
		row.Report.PackageFiles = kept
		if err := os.Remove(filepath.Join(fixture.packageDirectory, "log_tail.txt")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		fixture.store.rows[fixture.errorReportID] = row
		fixture.collect(t)
		if _, err := os.Stat(filepath.Join(fixture.packageDirectory, "log_tail.txt")); !os.IsNotExist(err) {
			t.Fatalf("the package holds a log_tail.txt the message says could not be read (%v)", err)
		}
		notes := fixture.packageFile(t, collectionNotesFileName)
		if !strings.Contains(notes, reason) || !strings.Contains(row.Report.Error.Message, reason) {
			t.Fatalf("the notes and the message do not give the same reason:\nnotes: %s\nmessage: %s", notes, row.Report.Error.Message)
		}
	})

	t.Run("lines the start read", func(t *testing.T) {
		const lines = "2026-09-06T11:59:59+0000 node onprem-ai-node[4242]: the last line\n"
		if err := os.WriteFile(filepath.Join(fixture.packageDirectory, "log_tail.txt"), []byte(lines), 0o644); err != nil {
			t.Fatal(err)
		}
		row := fixture.row()
		row.Report.Error = ErrorDetail{
			Code: CodeUncleanShutdown, Message: uncleanShutdownMessage(marker, nil), Context: map[string]string{},
		}
		row.Report.InvolvedObjectIDs = map[string]string{"previous_process_id": "4242"}
		row.Report.PackageFiles = append(row.Report.PackageFiles, PackageFile{
			Path: "log_tail.txt", ByteSize: int64(len(lines)), Description: previousProcessLogDescription(4242),
		})
		fixture.store.rows[fixture.errorReportID] = row
		fixture.collect(t)
		if logTail := fixture.packageFile(t, "log_tail.txt"); logTail != lines {
			t.Fatalf("log_tail.txt = %q, want the lines the start read and the message promises", logTail)
		}
	})
}

func TestAnUnreadableJournalNeverFailsTheErrorReport(t *testing.T) {
	fixture := newCollectorFixture(t)
	makeUnclean := func(t *testing.T, previousProcessID string) {
		row := fixture.row()
		row.Report.Error.Code = CodeUncleanShutdown
		row.Report.InvolvedObjectIDs = map[string]string{}
		if previousProcessID != "" {
			row.Report.InvolvedObjectIDs["previous_process_id"] = previousProcessID
		}
		// The seed of a release before the start's own read wrote no
		// log_tail.txt for an unclean-shutdown report; a subtest that runs
		// after its sibling finds it already gone.
		kept := []PackageFile{}
		for _, file := range row.Report.PackageFiles {
			if file.Path != "log_tail.txt" {
				kept = append(kept, file)
			}
		}
		row.Report.PackageFiles = kept
		fixture.store.rows[fixture.errorReportID] = row
		path := filepath.Join(fixture.packageDirectory, "log_tail.txt")
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatalf("removing the seed's log tail: %v", err)
		}
	}
	previous := readJournalForProcess
	t.Cleanup(func() { readJournalForProcess = previous })

	t.Run("when the journal cannot be read", func(t *testing.T) {
		makeUnclean(t, "4242")
		readJournalForProcess = func(int, time.Time, time.Time) (string, error) {
			return "", errors.New("No journal reader on this host could return the previous " +
				"inference node process's log lines: `journalctl --user _PID=4242` failed: " +
				"exit status 1: no journal files were found")
		}
		fixture.collect(t)
		row := fixture.row()
		if row.PackageState() != PackageStateAvailable {
			t.Fatalf("the row's package state = %q, want AVAILABLE", row.PackageState())
		}
		if _, err := os.Stat(filepath.Join(fixture.packageDirectory, "log_tail.txt")); err == nil {
			t.Fatal("an unreadable journal left a log_tail.txt behind")
		}
		notes := fixture.packageFile(t, collectionNotesFileName)
		if !strings.Contains(notes, "no journal files were found") {
			t.Fatalf("the notes do not carry the journal's own reason: %q", notes)
		}
	})

	t.Run("when the journal answers", func(t *testing.T) {
		makeUnclean(t, "4242")
		readJournalForProcess = func(int, time.Time, time.Time) (string, error) {
			return "the dead process said: api_key=sk-live-supersecret\nline two\n", nil
		}
		fixture.collect(t)
		row := fixture.row()
		if row.PackageState() != PackageStateAvailable {
			t.Fatalf("the row's package state = %q, want AVAILABLE", row.PackageState())
		}
		logTail := fixture.packageFile(t, "log_tail.txt")
		if strings.Contains(logTail, "sk-live-supersecret") {
			t.Fatalf("the journal log tail carries the secret: %q", logTail)
		}
		if !strings.Contains(logTail, "line two") {
			t.Fatalf("the journal log tail dropped the non-secret lines: %q", logTail)
		}
		for _, file := range row.Report.PackageFiles {
			if file.Path == "log_tail.txt" && !strings.Contains(file.Description, "process id 4242") {
				t.Fatalf("the journal log tail's description = %q", file.Description)
			}
		}
	})
}

func TestAnOutOfMemoryRestartPackageHoldsTheKernelLogAndTheLogTail(t *testing.T) {
	fixture := newCollectorFixture(t)
	row := fixture.row()
	row.Report.Error.Code = CodeInferenceNodeRestartedOutOfMemory
	row.Report.InvolvedObjectIDs = map[string]string{}
	row.Report.Error.Context = map[string]string{
		"previous_process_id": "3301",
		"previous_boot_id":    deadBootID,
		"previous_started_at": "2026-11-29T10:00:00+00:00",
	}
	// A report an older release wrote: its start seeded no log_tail.txt and
	// recorded no reason, so the collector reads the dead process's lines.
	seeded := []PackageFile{}
	for _, packageFile := range row.Report.PackageFiles {
		if packageFile.Path != "log_tail.txt" {
			seeded = append(seeded, packageFile)
		}
	}
	row.Report.PackageFiles = seeded
	fixture.store.rows[fixture.errorReportID] = row
	previousJournal, previousKernel := readJournalForProcess, readPreviousBootKernelLog
	t.Cleanup(func() {
		readJournalForProcess, readPreviousBootKernelLog = previousJournal, previousKernel
	})
	journalPIDs := []int{}
	readJournalForProcess = func(pid int, _, _ time.Time) (string, error) {
		journalPIDs = append(journalPIDs, pid)
		return "the dead process's last line\n", nil
	}

	t.Run("when the kernel log is read again", func(t *testing.T) {
		readPreviousBootKernelLog = func(previousBootID string, previousStartedAt time.Time) (previousBootKernelLog, error) {
			if previousBootID != deadBootID || !previousStartedAt.Equal(time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)) {
				t.Errorf("read boot %q started %s", previousBootID, previousStartedAt)
			}
			return previousBootKernelLog{
				Text:   outOfMemoryPanicJournal + "\n2026-11-29T10:01:38.000000Z kernel: token=sk-live-supersecret",
				Source: "the journal of boot " + previousBootID,
			}, nil
		}
		fixture.collect(t)
		kernelLog := fixture.packageFile(t, previousBootKernelLogFileName)
		if !strings.Contains(kernelLog, "systemd-udevd") || strings.Contains(kernelLog, "sk-live-supersecret") {
			t.Fatalf("%s = %q, want the whole table, redacted", previousBootKernelLogFileName, kernelLog)
		}
		if len(journalPIDs) == 0 || journalPIDs[len(journalPIDs)-1] != 3301 {
			t.Fatalf("the log tail was read for %v, want the context's previous process 3301", journalPIDs)
		}
		if fixture.packageFile(t, "log_tail.txt") == "" {
			t.Fatal("the out-of-memory restart package has no log_tail.txt")
		}
	})

	t.Run("when the kernel log cannot be read again", func(t *testing.T) {
		if err := os.Remove(filepath.Join(fixture.packageDirectory, previousBootKernelLogFileName)); err != nil {
			t.Fatal(err)
		}
		readPreviousBootKernelLog = func(string, time.Time) (previousBootKernelLog, error) {
			return previousBootKernelLog{}, errors.New("`journalctl -k -b` failed: Permission denied")
		}
		fixture.collect(t)
		if fixture.row().PackageState() != PackageStateAvailable {
			t.Fatalf("the row's package state = %q, want AVAILABLE", fixture.row().PackageState())
		}
		notes := fixture.packageFile(t, collectionNotesFileName)
		if !strings.Contains(notes, "Permission denied") || !strings.Contains(notes, previousBootKernelLogFileName) {
			t.Fatalf("the notes do not say why the kernel log is missing: %q", notes)
		}
	})
}

func TestAnEvictionThatFailsNeverDemotesACompletePackage(t *testing.T) {
	fixture := newCollectorFixture(t)
	fixture.store.evictionListErr = errors.New("the error report directory is not writable")
	fixture.dockerErr = errors.New("no Docker on this host")
	fixture.collect(t)

	row := fixture.row()
	if row.PackageState() != PackageStateAvailable {
		t.Fatalf("the row's package state = %q, want AVAILABLE", row.PackageState())
	}
	if row.PackageStateReason() != "" {
		t.Fatalf("the row's reason = %q, want empty", row.PackageStateReason())
	}
	if !strings.Contains(fixture.log.text(), "could not evict") {
		t.Fatalf("the eviction failure was not logged in full: %q", fixture.log.text())
	}
}

func TestTheRowAndPackagePathRefusals(t *testing.T) {
	fixture := newCollectorFixture(t)
	deps := fixture.deps()

	err := collectErrorReportPackage(context.Background(), deps, "01020304-0506-0708-0910-112233344556")
	if err == nil || !strings.Contains(err.Error(),
		"has no row on this inference node; the collector has nothing to complete") {
		t.Fatalf("a missing row's refusal = %v", err)
	}
	row := fixture.row()
	row.PackagePath = ""
	fixture.store.rows[fixture.errorReportID] = row
	err = collectErrorReportPackage(context.Background(), deps, fixture.errorReportID)
	if err == nil || !strings.Contains(err.Error(),
		"has no error report package directory on this inference node") {
		t.Fatalf("an unresolvable package path's refusal = %v", err)
	}
}

func anyStringContains(values []string, part string) bool {
	for _, value := range values {
		if strings.Contains(value, part) {
			return true
		}
	}
	return false
}

// TestAnEmptyUserJournalIsNoAnswer: a system service's account has no user
// journal of its own, and journalctl --user answers that with success and
// "-- No entries --". That is no log line of the dead process, so the system
// journal is asked next, and a journal that holds none of its lines either is
// said, never returned as an empty log.
func TestAnEmptyUserJournalIsNoAnswer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the journal readers are Linux's")
	}
	previous := readJournal
	t.Cleanup(func() { readJournal = previous })
	since := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	systemAnswer := []string{"2026-12-01T10:14:59.000000Z onprem-ai-node[4242]: the last line"}
	var systemErr error
	readJournal = func(_ context.Context, query hostlog.JournalQuery) (hostlog.JournalLines, error) {
		if !slices.Contains(query.Selection, "_PID=4242") || !query.Since.Equal(since) {
			t.Errorf("query = %+v, want the process over the window", query)
		}
		if slices.Contains(query.Selection, "--user") {
			return hostlog.JournalLines{}, nil
		}
		return hostlog.JournalLines{Lines: systemAnswer}, systemErr
	}
	text, err := readJournalForProcessFromServiceManager(4242, since, since.Add(15*time.Minute))
	if err != nil || text != systemAnswer[0] {
		t.Fatalf("read = %q, %v; want the system journal's lines after an empty user journal", text, err)
	}

	systemAnswer = nil
	_, err = readJournalForProcessFromServiceManager(4242, since, since.Add(15*time.Minute))
	if err == nil || !strings.Contains(err.Error(), "the user journal holds no log line of process 4242; "+
		"the system journal holds no log line of process 4242") {
		t.Fatalf("two empty journals: err = %v, want the empty answers said", err)
	}

	// A refused system journal stays the refusal it is, for the fix.
	systemErr = &hostlog.JournalAccessDeniedError{Account: "onprem-ai", Notice: "insufficient permissions"}
	_, err = readJournalForProcessFromServiceManager(4242, since, since.Add(15*time.Minute))
	var denied *hostlog.JournalAccessDeniedError
	if !errors.As(err, &denied) {
		t.Fatalf("a refused journal: err = %v, want the refusal kept", err)
	}
}
