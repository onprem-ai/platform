package replicajobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"google.golang.org/protobuf/proto"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

const (
	replicaID = "3b4eaaee-9469-44e5-b644-a604fcb7be4f"
	image     = "platform.registry.onprem.ai/platform/control-plane/load-generator:v5.3.0@sha256:0000000000000000000000000000000000000000000000000000000000000000"
)

// jobCompose is a job plan as the control plane renders it.
const jobCompose = `name: replica-job
services:
  load-generator:
    image: ` + image + `
    command: ["--base-url", "http://inference:8080/v1", "--workload", "mixed-load/1.0.0"]
    environment:
      B: "2"
      A: "1"
    networks:
      replica: {}
networks:
  replica:
    external: true
    name: onprem-ai-replica-` + replicaID + `
`

func sha256Hex(content []byte) string {
	digest := sha256.Sum256(content)
	return hex.EncodeToString(digest[:])
}

// planReference is the reference the control plane sends for a job plan.
func planReference(compose string) *platformv1.DeploymentPlanReference {
	content := []byte(compose)
	listed := []deploymentplans.File{{RelativePath: "compose.yaml", SHA256: sha256Hex(content)}}
	return &platformv1.DeploymentPlanReference{
		DeploymentPlanDigest:        deploymentplans.TreeDigest(listed),
		DeploymentPlanFormatVersion: deploymentplans.JobFormatVersion,
		Files: []*platformv1.DeploymentPlanFile{{
			RelativePath: "compose.yaml", SizeBytes: uint64(len(content)), Sha256: sha256Hex(content),
		}},
	}
}

// heldStore is a plan store that already holds the job plan, the way it
// does once the file transfer delivered it.
func heldStore(t *testing.T, compose string) *deploymentplans.Store {
	t.Helper()
	store := deploymentplans.NewStore(t.TempDir())
	reference := planReference(compose)
	content := []byte(compose)
	download, err := store.BeginDownload(reference.GetDeploymentPlanDigest(), "compose.yaml", uint64(len(content)), sha256Hex(content))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := download.Write(content); err != nil {
		t.Fatal(err)
	}
	if _, _, err := download.Commit(); err != nil {
		t.Fatal(err)
	}
	return store
}

// fakeEngine plays the job container: each container started writes the
// queued lines, then exits with the queued code. A blocked container runs
// until it is stopped.
type fakeEngine struct {
	mu       sync.Mutex
	scripts  []containerScript
	created  []containers.ContainerCreateRequest
	removed  int
	started  chan struct{}
	stopping chan struct{}
	running  *containerScript
}

type containerScript struct {
	lines       []containers.LogLine
	exitCode    int
	block       bool
	linesOnStop []containers.LogLine
}

func newFakeEngine(scripts ...containerScript) *fakeEngine {
	return &fakeEngine{scripts: scripts, started: make(chan struct{}, 8), stopping: make(chan struct{})}
}

func (f *fakeEngine) InspectImage(context.Context, string) (containers.ImageRecord, error) {
	return containers.ImageRecord{}, nil
}
func (f *fakeEngine) PullImage(context.Context, string) ([]containers.ImagePullEvent, error) {
	return nil, nil
}
func (f *fakeEngine) DaemonFacts(context.Context) (containers.DaemonFacts, error) {
	return containers.DaemonFacts{LogDriver: "local"}, nil
}
func (f *fakeEngine) CreateContainer(_ context.Context, request containers.ContainerCreateRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, request)
	script := f.scripts[0]
	f.scripts = f.scripts[1:]
	f.running = &script
	return "container-id", nil
}
func (f *fakeEngine) StartContainer(context.Context, string) error {
	f.started <- struct{}{}
	return nil
}
func (f *fakeEngine) StopContainer(context.Context, string, float64) error {
	close(f.stopping)
	return nil
}
func (f *fakeEngine) RemoveContainer(context.Context, string, bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed++
	return nil
}
func (f *fakeEngine) InspectContainer(context.Context, string) (containers.ContainerInspection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	code := f.running.exitCode
	return containers.ContainerInspection{ExitCode: &code, StateWord: "exited"}, nil
}
func (f *fakeEngine) FollowContainerLogs(_ context.Context, _ string, _ int, onLine func(containers.LogLine)) error {
	f.mu.Lock()
	script := *f.running
	f.mu.Unlock()
	for _, line := range script.lines {
		onLine(line)
	}
	if script.block {
		<-f.stopping
		for _, line := range script.linesOnStop {
			onLine(line)
		}
	}
	return nil
}

func stdout(text string) containers.LogLine {
	return containers.LogLine{Stream: containers.LogStreamStdout, Text: text}
}

func startRequest() *platformv1.InferenceServiceReplicaJobRequest {
	return &platformv1.InferenceServiceReplicaJobRequest{
		RequestId: "request-1",
		Command: &platformv1.InferenceServiceReplicaJobRequest_Start{Start: &platformv1.StartInferenceServiceReplicaJob{
			InferenceServiceReplicaId: replicaID,
			DeploymentPlan:            planReference(jobCompose),
		}},
	}
}

func readRequest(firstLine uint32) *platformv1.InferenceServiceReplicaJobRequest {
	return &platformv1.InferenceServiceReplicaJobRequest{
		RequestId: "request-read",
		Command: &platformv1.InferenceServiceReplicaJobRequest_Read{
			Read: &platformv1.ReadInferenceServiceReplicaJob{InferenceServiceReplicaId: replicaID, FirstOutputLine: firstLine},
		},
	}
}

func cancelRequest() *platformv1.InferenceServiceReplicaJobRequest {
	return &platformv1.InferenceServiceReplicaJobRequest{
		RequestId: "request-cancel",
		Command: &platformv1.InferenceServiceReplicaJobRequest_Cancel{
			Cancel: &platformv1.CancelInferenceServiceReplicaJob{InferenceServiceReplicaId: replicaID},
		},
	}
}

func runningReplica(string) reconciliation.ReplicaOutputSources {
	return reconciliation.ReplicaOutputSources{
		Tracked:    true,
		Containers: []reconciliation.ReplicaContainerOutput{{ContainerName: "inference", ContainerID: "abc"}},
	}
}

func newRunner(t *testing.T, engine containers.ReplicaJobEngine) *Runner {
	t.Helper()
	return New(Dependencies{
		InferenceNodeID: "node-1", ReplicaOutputSources: runningReplica, Engine: engine,
		DeploymentPlans: heldStore(t, jobCompose),
	})
}

func TestAJobRunsToItsEndAndKeepsItsOutput(t *testing.T) {
	engine := newFakeEngine(containerScript{lines: []containers.LogLine{
		stdout(`{"type":"start"}`),
		{Stream: containers.LogStreamStderr, Text: "concurrency 1: decode 30 tok/s"},
		stdout(`{"type":"end","stop_reason":"plateau"}`),
	}})
	runner := newRunner(t, engine)

	started := runner.Handle(context.Background(), startRequest())
	if started.GetError() != nil || started.GetRequestId() != "request-1" ||
		started.GetJob().GetState() != platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING {
		t.Fatalf("the start answered %v", started)
	}
	runner.Wait()

	job := runner.Handle(context.Background(), readRequest(0)).GetJob()
	if job.GetState() != platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_SUCCEEDED ||
		job.ExitCode == nil || job.GetExitCode() != 0 || job.GetFinishedAt() == nil {
		t.Fatalf("job %v", job)
	}
	if len(job.GetOutputLines()) != 3 || job.GetOutputLines()[1].GetStream() != "stderr" {
		t.Fatalf("output %v", job.GetOutputLines())
	}
	// A reader that follows the job asks only for what is new.
	later := runner.Handle(context.Background(), readRequest(2)).GetJob()
	if later.GetFirstOutputLine() != 2 || len(later.GetOutputLines()) != 1 || !strings.Contains(later.GetOutputLines()[0].GetText(), `"end"`) {
		t.Fatalf("from line 2: %v", later.GetOutputLines())
	}
	if engine.removed != 1 {
		t.Fatalf("removed %d containers", engine.removed)
	}
}

func TestTheJobContainerRunsOnTheReplicaNetworkWithItsCommandAndEnvironment(t *testing.T) {
	engine := newFakeEngine(containerScript{})
	runner := newRunner(t, engine)
	runner.Handle(context.Background(), startRequest())
	runner.Wait()
	body, err := json.Marshal(engine.created[0])
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	for _, expected := range []string{
		`"NetworkMode":"onprem-ai-replica-` + replicaID + `"`,
		`"Cmd":["--base-url","http://inference:8080/v1","--workload","mixed-load/1.0.0"]`,
		`"Image":"` + image + `"`,
		`"Env":["A=1","B=2"]`,
		`"ai.onprem.inference-node-id":"node-1"`,
	} {
		if !strings.Contains(text, expected) {
			t.Errorf("the create request %s lacks %s", text, expected)
		}
	}
	// The replica label is left off on purpose: the startup sweep would read a
	// job container as a mismatched container of the replica.
	if strings.Contains(text, containers.LabelInferenceServiceReplicaID) {
		t.Errorf("the create request carries the replica label: %s", text)
	}
}

func TestANonZeroExitFailsTheJobWithItsCodeAndLastOutput(t *testing.T) {
	engine := newFakeEngine(containerScript{exitCode: 1, lines: []containers.LogLine{
		stdout(`{"type":"error","message":"could not reach http://inference:8080/v1/models"}`),
	}})
	runner := newRunner(t, engine)
	runner.Handle(context.Background(), startRequest())
	runner.Wait()
	job := runner.Handle(context.Background(), readRequest(0)).GetJob()
	if job.GetState() != platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_FAILED || job.GetExitCode() != 1 {
		t.Fatalf("job %v", job)
	}
	for _, expected := range []string{"exited with code 1", "could not reach http://inference:8080/v1/models"} {
		if !strings.Contains(job.GetFailure().GetMessage(), expected) {
			t.Errorf("the failure %q lacks %q", job.GetFailure().GetMessage(), expected)
		}
	}
}

func TestCancelStopsTheJobKeepsItsOutputAndAnswersItEnded(t *testing.T) {
	engine := newFakeEngine(containerScript{
		block:       true,
		lines:       []containers.LogLine{stdout("level 1")},
		linesOnStop: []containers.LogLine{stdout("stopping")},
	})
	runner := newRunner(t, engine)
	runner.Handle(context.Background(), startRequest())
	<-engine.started

	second := runner.Handle(context.Background(), startRequest())
	if second.GetError().GetCode() != codeAlreadyRunning {
		t.Fatalf("a second start was not refused: %v", second)
	}
	cancelled := runner.Handle(context.Background(), cancelRequest()).GetJob()
	if cancelled.GetState() != platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_CANCELLED {
		t.Fatalf("the cancel answered state %s", cancelled.GetState())
	}
	if len(cancelled.GetOutputLines()) != 2 || cancelled.GetOutputLines()[1].GetText() != "stopping" || engine.removed != 1 {
		t.Fatalf("output %v, removed %d", cancelled.GetOutputLines(), engine.removed)
	}
}

func TestAReplicaThatIsReleasedEndsItsJobFirst(t *testing.T) {
	engine := newFakeEngine(containerScript{block: true})
	runner := newRunner(t, engine)
	runner.Handle(context.Background(), startRequest())
	<-engine.started
	runner.EndForReplica(replicaID, reconciliation.ReplicaReleaseReplaced)
	job := runner.Handle(context.Background(), readRequest(0)).GetJob()
	if job.GetState() != platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_CANCELLED || engine.removed != 1 {
		t.Fatalf("job %v, removed %d", job.GetState(), engine.removed)
	}
	if job.GetCancellation().GetCode() != CancellationReplicaReplaced {
		t.Fatalf("cancellation = %v, want %s", job.GetCancellation(), CancellationReplicaReplaced)
	}
}

func TestEveryCancelledJobSaysWhy(t *testing.T) {
	cases := map[string]func(runner *Runner){
		CancellationCancelRequested: func(runner *Runner) {
			runner.Handle(context.Background(), &platformv1.InferenceServiceReplicaJobRequest{
				Command: &platformv1.InferenceServiceReplicaJobRequest_Cancel{
					Cancel: &platformv1.CancelInferenceServiceReplicaJob{InferenceServiceReplicaId: replicaID}}})
		},
		CancellationReplicaStopped: func(runner *Runner) {
			runner.EndForReplica(replicaID, reconciliation.ReplicaReleaseNoLongerDesired)
		},
		CancellationStoppedForMaintenance: func(runner *Runner) {
			_ = runner.StopAll(context.Background(), MaintenanceCancellation("operator-requested"))
		},
		CancellationStoppedForRestart: func(runner *Runner) {
			_ = runner.StopAll(context.Background(), RestartCancellation())
		},
	}
	for want, stop := range cases {
		engine := newFakeEngine(containerScript{block: true})
		runner := newRunner(t, engine)
		runner.Handle(context.Background(), startRequest())
		<-engine.started
		stop(runner)
		job := runner.Handle(context.Background(), readRequest(0)).GetJob()
		if job.GetState() != platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_CANCELLED ||
			job.GetCancellation().GetCode() != want || job.GetCancellation().GetMessage() == "" {
			t.Fatalf("%s: job %v with cancellation %v", want, job.GetState(), job.GetCancellation())
		}
		if err := runner.WaitForRunningJobs(context.Background()); err != nil {
			t.Fatalf("%s: wait = %v", want, err)
		}
	}
}

func TestWaitingForRunningJobsEndsWithTheJobOrTheDeadline(t *testing.T) {
	engine := newFakeEngine(containerScript{block: true})
	runner := newRunner(t, engine)
	runner.Handle(context.Background(), startRequest())
	<-engine.started
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runner.WaitForRunningJobs(expired); err == nil {
		t.Fatal("the wait for a running job ended without the job ending")
	}
	_ = runner.StopAll(context.Background(), MaintenanceCancellation(""))
	if err := runner.WaitForRunningJobs(context.Background()); err != nil {
		t.Fatalf("wait after the stop = %v", err)
	}
}

func TestTheOldestOutputLinesGoPastTheBound(t *testing.T) {
	current := &job{message: &platformv1.InferenceServiceReplicaJob{}}
	for index := range maximumOutputLines + 5 {
		current.append(stdout(strings.Repeat("x", index%3)))
	}
	if current.dropped != 5 || len(current.lines) != maximumOutputLines {
		t.Fatalf("dropped %d, kept %d", current.dropped, len(current.lines))
	}
	answer := current.snapshot(0)
	if answer.GetFirstOutputLine() != 5 || answer.GetOutputLinesDropped() != 5 || len(answer.GetOutputLines()) != maximumAnswerLines {
		t.Fatalf("answer from %d, dropped %d, %d lines", answer.GetFirstOutputLine(), answer.GetOutputLinesDropped(), len(answer.GetOutputLines()))
	}
}

func TestStartRefusalsNameTheReason(t *testing.T) {
	cases := map[string]struct {
		mutate  func(*platformv1.StartInferenceServiceReplicaJob)
		runner  *Runner
		code    string
		message string
	}{
		"no plan": {
			mutate: func(start *platformv1.StartInferenceServiceReplicaJob) { start.DeploymentPlan = nil },
			code:   codeInvalidRequest, message: "the deployment plan reference is missing",
		},
		"a replica's plan format": {
			mutate: func(start *platformv1.StartInferenceServiceReplicaJob) {
				start.DeploymentPlan.DeploymentPlanFormatVersion = 5
			},
			code: codeInvalidRequest, message: "a job plan is format version 6",
		},
		"a node without a container runtime": {
			runner: New(Dependencies{ReplicaOutputSources: runningReplica}),
			code:   codeRuntimeUnreachable, message: "no container runtime",
		},
		"a replica this node does not run": {
			runner: New(Dependencies{
				Engine: newFakeEngine(), DeploymentPlans: deploymentplans.NewStore(t.TempDir()),
				ReplicaOutputSources: func(string) reconciliation.ReplicaOutputSources {
					return reconciliation.ReplicaOutputSources{}
				},
			}),
			code: codeReplicaNotFound, message: "runs no replica",
		},
		"a replica that runs no container": {
			runner: New(Dependencies{
				Engine: newFakeEngine(), DeploymentPlans: deploymentplans.NewStore(t.TempDir()),
				ReplicaOutputSources: func(string) reconciliation.ReplicaOutputSources {
					return reconciliation.ReplicaOutputSources{Tracked: true}
				},
			}),
			code: codeReplicaNotFound, message: "runs no container right now",
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			request := proto.CloneOf(startRequest())
			if testCase.mutate != nil {
				testCase.mutate(request.GetStart())
			}
			runner := testCase.runner
			if runner == nil {
				runner = newRunner(t, newFakeEngine())
			}
			result := runner.Handle(context.Background(), request)
			if result.GetError().GetCode() != testCase.code || !strings.Contains(result.GetError().GetMessage(), testCase.message) {
				t.Fatalf("answered %v", result.GetError())
			}
			if result.GetJob() != nil {
				t.Fatalf("a refused start answered a job: %v", result.GetJob())
			}
		})
	}
}

func TestReadingAReplicaWithNoJobAnswersNoJobAndNoError(t *testing.T) {
	result := newRunner(t, newFakeEngine()).Handle(context.Background(), readRequest(0))
	if result.GetJob() != nil || result.GetError() != nil || result.GetRequestId() != "request-read" {
		t.Fatalf("answered %v", result)
	}
}

func TestAPlanOutsideTheJobSubsetFailsTheJobWithTheReason(t *testing.T) {
	compose := strings.Replace(jobCompose, "external: true", "external: false", 1)
	engine := newFakeEngine()
	runner := New(Dependencies{
		InferenceNodeID: "node-1", ReplicaOutputSources: runningReplica, Engine: engine,
		DeploymentPlans: heldStore(t, compose),
	})
	request := startRequest()
	request.GetStart().DeploymentPlan = planReference(compose)
	runner.Handle(context.Background(), request)
	runner.Wait()
	job := runner.Handle(context.Background(), readRequest(0)).GetJob()
	if job.GetState() != platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_FAILED ||
		!strings.Contains(job.GetFailure().GetMessage(), "is not external") || len(engine.created) != 0 {
		t.Fatalf("job %v, created %d containers", job, len(engine.created))
	}
}

func TestACancelWhileTheJobWaitsForItsPlanEndsItCancelled(t *testing.T) {
	engine := newFakeEngine()
	runner := New(Dependencies{
		InferenceNodeID: "node-1", ReplicaOutputSources: runningReplica, Engine: engine,
		DeploymentPlans: deploymentplans.NewStore(t.TempDir()),
	})
	runner.Handle(context.Background(), startRequest())
	cancelled := runner.Handle(context.Background(), cancelRequest()).GetJob()
	if cancelled.GetState() != platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_CANCELLED || len(engine.created) != 0 {
		t.Fatalf("job %v, created %d containers", cancelled, len(engine.created))
	}
}

func TestANodeInMaintenanceStartsNoJob(t *testing.T) {
	engine := newFakeEngine(containerScript{block: true})
	runner := newRunner(t, engine)
	runner.dependencies.TakesWork = func() string { return "___probe___ the node is in maintenance" }
	result := runner.Handle(context.Background(), startRequest())
	if result.GetError().GetCode() != codeInMaintenance || result.GetJob() != nil {
		t.Fatalf("a start during maintenance = %v", result)
	}
}

func TestAMaintenanceCancellationSaysTheReasonInOperatorWords(t *testing.T) {
	message := MaintenanceCancellation("operator-requested").GetMessage()
	if !strings.Contains(message, "requested by an operator") || strings.Contains(message, "operator-requested") {
		t.Fatalf("message = %q", message)
	}
	if MaintenanceCancellation("").GetMessage() == "" {
		t.Fatal("a maintenance with no reason has no message")
	}
}

const benchmarkSet = "onprem-ai/probe---pages"

// jobComposeWithMount is a format 7 job plan that reads one cached file set.
const jobComposeWithMount = `name: replica-job
services:
  load-generator:
    image: ` + image + `
    command: ["--base-url", "http://inference:8080/v1", "--workload", "ocr-pages/1.0.0"]
    networks:
      replica: {}
    volumes:
      - {type: volume, source: benchmark-files, target: /benchmark-files, read_only: true}
networks:
  replica:
    external: true
    name: onprem-ai-replica-` + replicaID + `
volumes:
  benchmark-files:
    x-ai-deploy:
      cached_file_set_path: ` + benchmarkSet + `
`

// fakeCachedFileSets answers a cached file set's phase, which a test changes.
type fakeCachedFileSets struct {
	mu      sync.Mutex
	phase   string
	message string
}

func (f *fakeCachedFileSets) set(phase, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.phase, f.message = phase, message
}

func (f *fakeCachedFileSets) readiness(context.Context) (reconciliation.ArtifactReadiness, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	readiness := reconciliation.ArtifactReadiness{ModelWeightDirectories: map[string]string{}, ModelWeightMessages: map[string]string{}}
	if f.phase != "" {
		readiness.ModelWeightDirectories[benchmarkSet] = f.phase
		readiness.ModelWeightMessages[benchmarkSet] = f.message
	}
	return readiness, nil
}

func mountingStart() *platformv1.InferenceServiceReplicaJobRequest {
	reference := planReference(jobComposeWithMount)
	reference.DeploymentPlanFormatVersion = deploymentplans.JobMountsFormatVersion
	return &platformv1.InferenceServiceReplicaJobRequest{
		RequestId: "request-1",
		Command: &platformv1.InferenceServiceReplicaJobRequest_Start{Start: &platformv1.StartInferenceServiceReplicaJob{
			InferenceServiceReplicaId: replicaID,
			DeploymentPlan:            reference,
			CachedFileSetMounts:       []string{benchmarkSet},
		}},
	}
}

func newMountingRunner(t *testing.T, engine containers.ReplicaJobEngine, sets *fakeCachedFileSets) *Runner {
	t.Helper()
	return New(Dependencies{
		InferenceNodeID: "node-1", ReplicaOutputSources: runningReplica, Engine: engine,
		DeploymentPlans:    heldStore(t, jobComposeWithMount),
		CachedFileSets:     sets.readiness,
		CachedFileSetsRoot: func() string { return "/___probe___/cached-file-sets" },
	})
}

// A job waits for the cached file sets it reads, says so, and mounts each
// read-only from the node's cache once it is ready.
func TestAJobWaitsForItsCachedFileSetsAndMountsThemReadOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine := newFakeEngine(containerScript{lines: []containers.LogLine{stdout("measured")}})
		sets := &fakeCachedFileSets{phase: "RESOURCE_PHASE_DOWNLOADING"}
		runner := newMountingRunner(t, engine, sets)
		if answer := runner.Handle(context.Background(), mountingStart()); answer.GetError() != nil {
			t.Fatalf("the start answered %v", answer.GetError())
		}
		synctest.Wait()
		if len(engine.created) != 0 {
			t.Fatal("the job started before its cached file set was ready")
		}
		waiting := runner.Handle(context.Background(), readRequest(0)).GetJob().GetOutputLines()
		if len(waiting) != 1 || !strings.Contains(waiting[0].GetText(), benchmarkSet+" (downloading)") {
			t.Fatalf("the waiting job said %v", waiting)
		}
		sets.set("RESOURCE_PHASE_READY", "")
		runner.Wait()
		body, err := json.Marshal(engine.created[0])
		if err != nil {
			t.Fatal(err)
		}
		if want := `"Mounts":[{"ReadOnly":true,"Source":"/___probe___/cached-file-sets/` + benchmarkSet + `","Target":"/benchmark-files","Type":"bind"}]`; !strings.Contains(string(body), want) {
			t.Fatalf("the create request %s lacks %s", body, want)
		}
		job := runner.Handle(context.Background(), readRequest(0)).GetJob()
		if job.GetState() != platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_SUCCEEDED {
			t.Fatalf("job %v", job)
		}
	})
}

// A cached file set whose download failed ends the job FAILED with the
// download's own reason, and no container starts.
func TestAFailedCachedFileSetFailsTheJobWithTheDownloadsReason(t *testing.T) {
	engine := newFakeEngine(containerScript{})
	sets := &fakeCachedFileSets{phase: "RESOURCE_PHASE_FAILED", message: "___probe___ the repository answered 404"}
	runner := newMountingRunner(t, engine, sets)
	runner.Handle(context.Background(), mountingStart())
	runner.Wait()
	job := runner.Handle(context.Background(), readRequest(0)).GetJob()
	if job.GetState() != platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_FAILED ||
		!strings.Contains(job.GetFailure().GetMessage(), "___probe___ the repository answered 404") || len(engine.created) != 0 {
		t.Fatalf("job %v, created %d", job, len(engine.created))
	}
}

// A plan that mounts a set the start does not list, or a start that lists a
// set the plan does not mount, fails the job with the reason; a node without
// a cache refuses a start that lists one.
func TestAMountMismatchIsRefusedByName(t *testing.T) {
	sets := &fakeCachedFileSets{phase: "RESOURCE_PHASE_READY"}
	t.Run("a set the start does not list", func(t *testing.T) {
		engine := newFakeEngine(containerScript{})
		runner := newMountingRunner(t, engine, sets)
		start := mountingStart()
		start.GetStart().CachedFileSetMounts = []string{"onprem-ai/probe---other"}
		runner.Handle(context.Background(), start)
		runner.Wait()
		job := runner.Handle(context.Background(), readRequest(0)).GetJob()
		if !strings.Contains(job.GetFailure().GetMessage(), "which the job's start does not list") {
			t.Fatalf("job %v", job)
		}
	})
	t.Run("a format 6 plan with a listed set", func(t *testing.T) {
		engine := newFakeEngine(containerScript{})
		start := startRequest()
		start.GetStart().CachedFileSetMounts = []string{benchmarkSet}
		runner := New(Dependencies{
			InferenceNodeID: "node-1", ReplicaOutputSources: runningReplica, Engine: engine,
			DeploymentPlans: heldStore(t, jobCompose), CachedFileSets: sets.readiness,
			CachedFileSetsRoot: func() string { return "/___probe___/cached-file-sets" },
		})
		runner.Handle(context.Background(), start)
		runner.Wait()
		job := runner.Handle(context.Background(), readRequest(0)).GetJob()
		if !strings.Contains(job.GetFailure().GetMessage(), "which mounts none") {
			t.Fatalf("job %v", job)
		}
	})
	t.Run("a node without a cache", func(t *testing.T) {
		runner := newRunner(t, newFakeEngine(containerScript{}))
		answer := runner.Handle(context.Background(), mountingStart())
		if !strings.Contains(answer.GetError().GetMessage(), "keeps no cached file sets") {
			t.Fatalf("answer %v", answer)
		}
	})
}
