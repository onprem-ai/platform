package reconciliation

// The scenario runner: drives the replica reconciler through the files under
// testdata/scenarios (their format is that directory's README) and asserts
// what the reconciler does at its boundary. The runner is the one place in
// this package that knows how a scenario maps onto this implementation's
// seams; the files themselves name no internal field, lock, or goroutine.
//
// Every scenario runs in a testing/synctest bubble: the reconciler's waits
// read the system clock, which the bubble makes virtual, so `advance` moves
// time exactly and settling is synctest.Wait — the point at which every
// goroutine of the reconciler is durably blocked on time or on an input.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.yaml.in/yaml/v4"
	"google.golang.org/protobuf/types/known/durationpb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

const (
	scenarioPhasePrefix          = "INFERENCE_SERVICE_REPLICA_PHASE_"
	scenarioContainerStatePrefix = "CONTAINER_STATE_"
	scenarioHealthPrefix         = "CONTAINER_HEALTH_"
	scenarioResourcePhasePrefix  = "RESOURCE_PHASE_"
	scenarioExposurePrefix       = "INGRESS_EXPOSURE_"
	scenarioProtocolPrefix       = "TRANSPORT_PROTOCOL_"
	scenarioWeightProviderPrefix = "onprem-ai/"
	scenarioFirstHostPort        = 41000
	// scenarioEngineProbeName is the one probe target a direct-process
	// replica has: the contract's name for "the one engine process" (the
	// same name the observation's output source and the failure counter
	// carry), so a set_probe answer names it exactly as the reconciler
	// probes it.
	scenarioEngineProbeName = "engine"
	// scenarioEngineReplicaMarker is the environment variable the runner
	// adds to every engine replica's spec: the engine runtime's boundary
	// (Launch) carries no replica identity of its own — the adapter holds
	// it — so the marker names the replica the spec belongs to. The probe
	// value prefix keeps it unmistakably a test value; the launch call
	// record does not carry the environment, so the marker never shows in
	// an assertion.
	scenarioEngineReplicaMarker = "___probe___scenario_replica_id"
	// The fake engine processes' identity: the Nth process a scenario's
	// engine runtime mints (a launch, or the stranger a reused pid lands
	// on) carries pid 6000000+N and start ticks 100*N, both deterministic
	// so a scenario can assert the row's engine_pid and engine_start_ticks
	// exactly. The pids sit above any Linux pid (pid_max tops out at
	// 4194304), so no fake value can be mistaken for a real process id.
	scenarioFirstEnginePID     = 6000000
	scenarioEngineTicksPerMint = 100
	// The stop grace the runner's reconciler hands its stops: short enough
	// for a scenario's advance to cross in one step, and what the engine
	// call record's "stop grace=" line pins.
	scenarioStopGraceSeconds = 10.0
	// scenarioEngineLineBound mirrors the engines package's own line bound
	// (outputLineMaximumBytes, pinned by that package's own tests): the
	// package's line writer is package-private, so the fake keeps the same
	// cut itself — a line longer than the bound is cut into lines of its
	// size, exactly as the package's own writer cuts what a real engine
	// prints.
	scenarioEngineLineBound = 4096
)

// scenarioEngineStderrLimit is the bound on the standard error a scripted
// engine's exit diagnostics cite: the engines executor's own output limit,
// the same bound a real engine's diagnostics keep (the newest bytes of what
// the process wrote).
var scenarioEngineStderrLimit = engines.DefaultExecutorConfig().OutputLimitBytes

// ---------------------------------------------------------------------------
// The file format.

type scenarioFile struct {
	Plans     map[string]scenarioPlan `yaml:"plans"`
	Scenarios []scenarioDefinition    `yaml:"scenarios"`
}

type scenarioPlan struct {
	// GatewayUpstream is the container and port the replica's spec names for
	// client requests; engine:8080 when the plan states none.
	GatewayUpstream *scenarioGatewayUpstream `yaml:"gateway_upstream"`
	Compose         string                   `yaml:"compose"`
	Marker          *string                  `yaml:"marker"`
	Images          []scenarioImage          `yaml:"images"`
	Weights         []string                 `yaml:"weights"`
	Held            *bool                    `yaml:"held"`
}

type scenarioGatewayUpstream struct {
	Container string `yaml:"container"`
	Port      uint32 `yaml:"port"`
}

type scenarioImage struct {
	ID     string `yaml:"id"`
	Digest string `yaml:"digest"`
}

type scenarioDefinition struct {
	Name string `yaml:"name"`
	// KnownDefect names the issue of a defect the scenario pins: it states
	// the intended behavior, which the reconciler does not meet yet. The
	// runner skips it unless KNOWN_DEFECTS=1, where it runs and
	// fails until the fix lands; the fix removes the key in the same change.
	KnownDefect string         `yaml:"known_defect"`
	Node        scenarioNode   `yaml:"node"`
	Steps       []scenarioStep `yaml:"steps"`
}

type scenarioNode struct {
	ContainerRuntime *bool         `yaml:"container_runtime"`
	HardwareSample   *bool         `yaml:"hardware_sample"`
	GPUs             []scenarioGPU `yaml:"gpus"`
	// Engines names the engines this node answers for (the fake adapters
	// behind them), as the contract engine names. Omitted means the node
	// offers every registered direct-process engine, which is what a real
	// node's registry holds.
	Engines []string `yaml:"engines"`
}

type scenarioGPU struct {
	UUID      string  `yaml:"uuid"`
	UsedBytes *uint64 `yaml:"used_bytes"`
}

// scenarioStep is one step: exactly one field is set.
type scenarioStep struct {
	Apply              *scenarioApply          `yaml:"apply"`
	Advance            *float64                `yaml:"advance"`
	Observe            *scenarioObservation    `yaml:"observe"`
	Expect             *scenarioExpectation    `yaml:"expect"`
	SetArtifacts       *scenarioArtifacts      `yaml:"set_artifacts"`
	SetContainer       *scenarioContainerState `yaml:"set_container"`
	AppendLogs         *scenarioLogs           `yaml:"append_logs"`
	SetProbe           *scenarioProbeAnswer    `yaml:"set_probe"`
	Fail               *scenarioFailure        `yaml:"fail"`
	ClearFailure       *scenarioFailure        `yaml:"clear_failure"`
	SetMissingImages   []string                `yaml:"set_missing_images"`
	HoldPlan           *string                 `yaml:"hold_plan"`
	SetGPUs            []scenarioGPU           `yaml:"set_gpus"`
	Hold               *scenarioHoldTarget     `yaml:"hold"`
	Release            *scenarioHoldTarget     `yaml:"release"`
	StartObserve       *string                 `yaml:"start_observe"`
	AwaitObserve       *scenarioAwaitObserve   `yaml:"await_observe"`
	Restart            *scenarioRestart        `yaml:"restart"`
	SetEngine          *scenarioEngineState    `yaml:"set_engine"`
	AppendEngineOutput *scenarioEngineOutput   `yaml:"append_engine_output"`
	SetEngines         []string                `yaml:"set_engines"`
	ReuseEnginePID     *scenarioEngineReuse    `yaml:"reuse_engine_pid"`
	Watch              *bool                   `yaml:"watch"`
}

// scenarioEngineState is what the node's engine process of one replica
// reports from now on: running or exited, and, once it has exited, its exit
// code and its own last standard error, the actionable reason it died. A
// process that ended cannot run again (a new launch starts a new process,
// with a new identity); ignores_graceful_stop scripts an engine that
// survives the graceful stop, so the next stop of it completes only after
// the grace has passed (the forced stop), exactly as the
// SIGTERM-then-grace-then-SIGKILL escalation behaves.
type scenarioEngineState struct {
	Replica             string `yaml:"replica"`
	State               string `yaml:"state"`
	ExitCode            int32  `yaml:"exit_code"`
	Stderr              string `yaml:"stderr"`
	IgnoresGracefulStop *bool  `yaml:"ignores_graceful_stop"`
}

// scenarioEngineOutput is text the engine process writes to its captured
// output (one or more lines), which a console log follow reads.
type scenarioEngineOutput struct {
	Replica string `yaml:"replica"`
	Text    string `yaml:"text"`
}

// scenarioEngineReuse hands the replica's recorded engine pid to a
// different identity: the engine died and the kernel reused its pid for an
// unrelated process, so the pid is alive again carrying a different start
// identity — the shape the restart adoption's identity gate refuses.
type scenarioEngineReuse struct {
	Replica string `yaml:"replica"`
}

// scenarioAwaitObserve awaits one started observation and asserts it: the
// same keys the observe step asserts, beside the name that started it.
type scenarioAwaitObserve struct {
	Name                string `yaml:"name"`
	scenarioObservation `yaml:",inline"`
}

// scenarioRestart ends the process and, when the step names rows, asserts
// the rows the ended process left behind — read before the new process's
// startup sweep adopts or tears down what they name, so what a writer
// still held when the process ended is visible exactly here.
type scenarioRestart struct {
	Store map[string]*scenarioStoreRow `yaml:"store"`
}

// scenarioHoldTarget names one call a hold blocks: an operation, narrowed
// to one replica (an empty replica matches any).
type scenarioHoldTarget struct {
	Operation string `yaml:"operation"`
	Replica   string `yaml:"replica"`
}

type scenarioApply struct {
	Revision     uint64            `yaml:"revision"`
	Replicas     []scenarioReplica `yaml:"replicas"`
	ModelWeights *[]string         `yaml:"model_weights"`
	ModelImages  *[]string         `yaml:"model_images"`
	ExpectError  *string           `yaml:"expect_error"`
}

type scenarioReplica struct {
	ID             string         `yaml:"id"`
	Service        string         `yaml:"service"`
	Plan           string         `yaml:"plan"`
	GPUs           []string       `yaml:"gpus"`
	Drain          *scenarioDrain `yaml:"drain"`
	Weights        *[]string      `yaml:"weights"`
	ExclusiveGroup string         `yaml:"exclusive_group"`
	GPUMode        string         `yaml:"gpu_mode"`
	// Engine runs this replica as a host process instead of a deployment
	// plan: the contract engine name (INFERENCE_ENGINE_LLAMA_SERVER, ...).
	// A replica carries a plan or an engine, never both; an engine replica
	// carries its own model weight directory (weights, exactly one, which
	// validation enforces), the engine's arguments, its plain environment,
	// and its required health check.
	Engine      string               `yaml:"engine"`
	Args        []string             `yaml:"args"`
	Environment map[string]string    `yaml:"environment"`
	HealthCheck *scenarioHealthCheck `yaml:"health_check"`
}

// scenarioHealthCheck is an engine replica's health check: the probe (an
// HTTP path, or no path for TCP) on the port the spec declares, and the
// timing the waits honor. An omitted timing keeps the node's own floors
// and defaults (the interval and timeout floored at one second, three
// retries).
type scenarioHealthCheck struct {
	Path        string  `yaml:"path"`
	Port        uint32  `yaml:"port"`
	Interval    float64 `yaml:"interval"`
	Timeout     float64 `yaml:"timeout"`
	StartPeriod float64 `yaml:"start_period"`
	Retries     uint32  `yaml:"retries"`
}

type scenarioDrain struct {
	MaxUsedVRAMBytes uint64  `yaml:"max_used_vram_bytes"`
	StableFor        float64 `yaml:"stable_for"`
	Timeout          float64 `yaml:"timeout"`
	PollInterval     float64 `yaml:"poll_interval"`
}

type scenarioArtifacts struct {
	Weights  map[string]string `yaml:"weights"`
	Images   map[string]string `yaml:"images"`
	Messages map[string]string `yaml:"messages"`
}

type scenarioContainerState struct {
	Replica      string `yaml:"replica"`
	Container    string `yaml:"container"`
	State        string `yaml:"state"`
	ExitCode     int32  `yaml:"exit_code"`
	RestartCount uint32 `yaml:"restart_count"`
}

type scenarioLogs struct {
	Replica   string `yaml:"replica"`
	Container string `yaml:"container"`
	Stream    string `yaml:"stream"`
	Text      string `yaml:"text"`
}

type scenarioProbeAnswer struct {
	Replica   string `yaml:"replica"`
	Container string `yaml:"container"`
	Healthy   bool   `yaml:"healthy"`
	Detail    string `yaml:"detail"`
}

type scenarioFailure struct {
	Operation string                 `yaml:"operation"`
	Replica   string                 `yaml:"replica"`
	Error     *scenarioInjectedError `yaml:"error"`
}

type scenarioInjectedError struct {
	Code    string            `yaml:"code"`
	Message string            `yaml:"message"`
	Context map[string]string `yaml:"context"`
}

type scenarioObservation struct {
	Revision        *uint64                   `yaml:"revision"`
	Replicas        []scenarioObservedReplica `yaml:"replicas"`
	ResourceResults *[]scenarioResourceResult `yaml:"resource_results"`
}

type scenarioObservedReplica struct {
	ID              string                       `yaml:"id"`
	Phase           string                       `yaml:"phase"`
	Progress        *int                         `yaml:"progress"`
	Message         *string                      `yaml:"message"`
	MessageContains []string                     `yaml:"message_contains"`
	Error           *scenarioObservedError       `yaml:"error"`
	Containers      *[]scenarioObservedContainer `yaml:"containers"`
	Ports           *[]scenarioObservedPort      `yaml:"ports"`
}

type scenarioObservedError struct {
	Code            string            `yaml:"code"`
	Retryable       *bool             `yaml:"retryable"`
	MessageContains []string          `yaml:"message_contains"`
	Context         map[string]string `yaml:"context"`
	Report          *bool             `yaml:"report"`
}

type scenarioObservedContainer struct {
	Name   string `yaml:"name"`
	State  string `yaml:"state"`
	Health string `yaml:"health"`
}

type scenarioObservedPort struct {
	Container     string `yaml:"container"`
	ContainerPort uint32 `yaml:"container_port"`
	Exposure      string `yaml:"exposure"`
	Protocol      string `yaml:"protocol"`
}

type scenarioResourceResult struct {
	ID        string `yaml:"id"`
	Phase     string `yaml:"phase"`
	ErrorCode string `yaml:"error_code"`
}

type scenarioExpectation struct {
	Events                map[string][]string          `yaml:"events"`
	ContainerRuntimeCalls map[string][]string          `yaml:"container_runtime_calls"`
	EngineCalls           map[string][]string          `yaml:"engine_calls"`
	ImagePulls            *[]string                    `yaml:"image_pulls"`
	Store                 map[string]*scenarioStoreRow `yaml:"store"`
	ErrorReports          map[string][]string          `yaml:"error_reports"`
	Held                  *[]string                    `yaml:"held"`
}

// scenarioStoreRow is one replica's persisted row: its phase, the presence
// of its network handle, its container names, and — for a replica that runs
// an engine process — the engine pid and the start ticks recorded beside
// it, the identity a restart adoption re-attaches by (0: no engine process
// is recorded).
type scenarioStoreRow struct {
	Phase            string   `yaml:"phase"`
	Network          *bool    `yaml:"network"`
	Containers       []string `yaml:"containers"`
	EnginePID        *int     `yaml:"engine_pid"`
	EngineStartTicks *int64   `yaml:"engine_start_ticks"`
}

// ---------------------------------------------------------------------------
// The test entry.

func TestReplicaReconcilerScenarios(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "scenarios", "*.yaml"))
	if err != nil {
		t.Fatalf("listing the scenario files: %v", err)
	}
	if len(paths) == 0 {
		t.Fatal("no scenario files under testdata/scenarios")
	}
	for _, path := range paths {
		file := loadScenarioFile(t, path)
		for _, definition := range file.Scenarios {
			t.Run(strings.TrimSuffix(filepath.Base(path), ".yaml")+"/"+definition.Name, func(t *testing.T) {
				if definition.KnownDefect != "" && os.Getenv("KNOWN_DEFECTS") != "1" {
					t.Skipf("pins the known defect %s; run with KNOWN_DEFECTS=1", definition.KnownDefect)
				}
				synctest.Test(t, func(t *testing.T) {
					runScenario(t, file.Plans, definition)
				})
			})
		}
	}
}

func loadScenarioFile(t *testing.T, path string) scenarioFile {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	decoder := yaml.NewDecoder(strings.NewReader(string(content)))
	decoder.KnownFields(true)
	var file scenarioFile
	if err := decoder.Decode(&file); err != nil {
		t.Fatalf("decoding %s: %v", path, err)
	}
	return file
}

// ---------------------------------------------------------------------------
// One scenario.

type scenarioHarness struct {
	t          *testing.T
	plans      map[string]scenarioPlan
	planStore  *deploymentplans.Store
	planHeld   map[string]bool
	reconciler *ReplicaReconciler
	runtime    *scenarioContainerRuntime
	engines    *scenarioEngineRuntime
	store      *scenarioReplicaStore
	probe      *scenarioHealthProbe
	recorder   *scenarioRecorder
	artifacts  *scenarioArtifactLoops
	hardware   *scenarioHardware
	holds      *scenarioHolds
	// process is the running lifecycle manager's view of the node; a
	// restart ends it and starts a new one over the same node.
	process          *scenarioProcess
	ended            []*ReplicaReconciler
	containerRuntime bool
	hardwareSample   bool
	revision         uint64
	// applying is the in-flight application of the desired states, one at a
	// time in order, the way the management stream applies them.
	applying chan *platformv1.DesiredState
	applied  chan struct{}
	pending  int
	// observations are the started observations awaiting their reply, by
	// the name that started them: start_observe begins one without
	// awaiting it, await_observe receives and asserts it.
	observations map[string]chan ReplicaObservation
}

func runScenario(t *testing.T, plans map[string]scenarioPlan, definition scenarioDefinition) {
	harness := &scenarioHarness{
		t:         t,
		plans:     plans,
		planStore: deploymentplans.NewStore(t.TempDir()),
		planHeld:  map[string]bool{},
		runtime:   newScenarioContainerRuntime(),
		store:     &scenarioReplicaStore{rows: map[string]*scenarioStoredReplica{}},
		recorder:  &scenarioRecorder{events: map[string][]string{}, errorReports: map[string][]string{}},
		artifacts: &scenarioArtifactLoops{weights: map[string]string{}, images: map[string]string{}, messages: map[string]string{}},
		hardware:  &scenarioHardware{gpus: definition.Node.GPUs},
	}
	harness.holds = newScenarioHolds()
	harness.runtime.holds = harness.holds
	harness.store.holds = harness.holds
	harness.store.failures = harness.runtime
	harness.recorder.failures = harness.runtime
	// The engine runtime is the node's engine processes, harness-level like
	// the container runtime: a fake engine was spawned in its own process
	// group, so it survives a restart of the lifecycle manager, and the
	// new process's startup sweep adopts it by its recorded identity.
	harness.engines = newScenarioEngineRuntime(definition.Node.Engines)
	harness.engines.holds = harness.holds
	harness.engines.failures = harness.runtime
	harness.engines.store = harness.store
	harness.probe = &scenarioHealthProbe{runtime: harness.runtime, engines: harness.engines}
	for name, plan := range plans {
		if plan.Held == nil || *plan.Held {
			harness.holdPlan(name)
		}
	}
	harness.containerRuntime = definition.Node.ContainerRuntime == nil || *definition.Node.ContainerRuntime
	harness.hardwareSample = definition.Node.HardwareSample == nil || *definition.Node.HardwareSample
	harness.startProcess()

	for index, step := range definition.Steps {
		harness.runStep(index, step)
		if t.Failed() {
			break
		}
	}
	harness.tearDown()
}

func (h *scenarioHarness) runStep(index int, step scenarioStep) {
	t := h.t
	set := 0
	for _, isSet := range []bool{
		step.Apply != nil, step.Advance != nil, step.Observe != nil, step.Expect != nil,
		step.SetArtifacts != nil, step.SetContainer != nil, step.AppendLogs != nil,
		step.SetProbe != nil, step.Fail != nil, step.ClearFailure != nil,
		step.SetMissingImages != nil, step.HoldPlan != nil, step.SetGPUs != nil,
		step.Hold != nil, step.Release != nil, step.StartObserve != nil,
		step.AwaitObserve != nil, step.Restart != nil,
		step.SetEngine != nil, step.AppendEngineOutput != nil,
		step.SetEngines != nil, step.ReuseEnginePID != nil, step.Watch != nil,
	} {
		if isSet {
			set++
		}
	}
	if set != 1 {
		t.Fatalf("step %d sets %d keys; a step is exactly one", index+1, set)
	}
	switch {
	case step.Apply != nil:
		h.apply(index, *step.Apply)
	case step.Advance != nil:
		time.Sleep(time.Duration(*step.Advance * float64(time.Second)))
	case step.Observe != nil:
		h.observe(index, *step.Observe)
	case step.Expect != nil:
		h.expect(index, *step.Expect)
		return
	case step.SetArtifacts != nil:
		h.artifacts.set(*step.SetArtifacts)
	case step.SetContainer != nil:
		h.runtime.setContainerState(t, *step.SetContainer)
	case step.AppendLogs != nil:
		h.runtime.appendLogs(t, *step.AppendLogs)
	case step.SetProbe != nil:
		h.probe.setAnswer(*step.SetProbe)
	case step.Fail != nil:
		h.runtime.setFailure(*step.Fail)
	case step.ClearFailure != nil:
		h.runtime.clearFailure(*step.ClearFailure)
	case step.SetMissingImages != nil:
		h.runtime.setMissingImages(step.SetMissingImages)
	case step.HoldPlan != nil:
		h.holdPlan(*step.HoldPlan)
	case step.SetGPUs != nil:
		h.hardware.set(step.SetGPUs)
	case step.Hold != nil:
		h.holds.arm(*step.Hold)
	case step.Release != nil:
		h.holds.release(*step.Release)
	case step.StartObserve != nil:
		h.startObserve(index, *step.StartObserve)
	case step.AwaitObserve != nil:
		h.awaitObserve(index, *step.AwaitObserve)
	case step.Restart != nil:
		h.restart(*step.Restart)
		return
	case step.SetEngine != nil:
		h.engines.setState(t, *step.SetEngine)
	case step.AppendEngineOutput != nil:
		h.engines.appendOutput(t, *step.AppendEngineOutput)
	case step.SetEngines != nil:
		h.engines.setEngines(step.SetEngines)
	case step.ReuseEnginePID != nil:
		h.engines.reusePID(t, *step.ReuseEnginePID)
	case step.Watch != nil:
		// One round of the node's own watch: it observes, applies the
		// demotions, and starts a replica whose automatic start is due.
		h.reconciler.checkReplicas(context.Background())
	}
	synctest.Wait()
	h.collectApplied()
}

// startProcess starts one lifecycle manager over the node: a fresh
// reconciler wired through a fresh process view, its startup sweep run,
// and its applier ready for desired states.
func (h *scenarioHarness) startProcess() {
	h.process = &scenarioProcess{}
	process := h.process
	dependencies := ReplicaReconcilerDependencies{
		ModelWeightsRoot: func() string { return "/model-weights" },
		Store:            &scenarioProcessStore{process: process, store: h.store},
		HealthProbe:      &scenarioProcessProbe{process: process, probe: h.probe},
		ArtifactReadiness: func(ctx context.Context) (ArtifactReadiness, error) {
			if err := process.check(); err != nil {
				return ArtifactReadiness{}, err
			}
			return h.artifacts.readiness(ctx)
		},
		RecordEventSink: func(ctx context.Context, event ReplicaEvent) error {
			if err := process.check(); err != nil {
				return err
			}
			return h.recorder.recordEvent(ctx, event)
		},
		ErrorReportRecorder: func(code, message string, retryable bool, errorContext map[string]string) string {
			if process.check() != nil {
				return ""
			}
			return h.recorder.recordErrorReport(code, message, retryable, errorContext)
		},
		DeploymentPlans:               h.planStore,
		TransitionPollIntervalSeconds: 1,
		// The engine executor factory: one fake engine executor per
		// replica, from the node's engine runtime, over this process's
		// view of the node (an ended process's calls fail before they
		// reach it).
		NewExecutor: func(provider engines.EngineProvider, _ *slog.Logger) engineExecutor {
			return h.engines.newExecutor(process, provider.EngineName())
		},
		// The stop grace the engine call record pins, short enough for a
		// scenario's advance to cross in one step.
		StopTimeoutSeconds: scenarioStopGraceSeconds,
	}
	if h.containerRuntime {
		dependencies.ContainerExecutor = &scenarioProcessRuntime{process: process, runtime: h.runtime}
	}
	if h.hardwareSample {
		dependencies.HardwareSample = func(ctx context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
			if err := process.check(); err != nil {
				return nil, nil, err
			}
			return h.hardware.sample(ctx)
		}
	}
	h.reconciler = NewReplicaReconciler(dependencies)
	if err := h.reconciler.Initialize(context.Background()); err != nil {
		h.t.Errorf("the lifecycle manager's startup sweep failed: %v", err)
	}
	h.startApplier()
}

// restart ends the running lifecycle manager and starts a new one over the
// same node. The old process's goroutines keep running until they reach a
// call, which then fails; nothing they do reaches the node again. When the
// step names rows, they are read and asserted between the two: the rows the
// ended process left behind, before the new process's startup sweep adopts
// or tears down what they name.
func (h *scenarioHarness) restart(step scenarioRestart) {
	h.ended = append(h.ended, h.reconciler)
	h.process.end()
	h.holds.withdrawAll()
	close(h.applying)
	h.pending = 0
	synctest.Wait()
	if step.Store != nil {
		h.checkStoreRows("the restart", step.Store)
	}
	h.startProcess()
	synctest.Wait()
}

// tearDown removes every replica so no transition outlives the bubble.
func (h *scenarioHarness) tearDown() {
	h.holds.withdrawAll()
	h.runtime.clearAllFailures()
	synctest.Wait()
	// Every started observation is awaited so none outlives the scenario;
	// one still in flight completes on the withdrawn holds, and its reply
	// (buffered) is dropped with it.
	for name, reply := range h.observations {
		delete(h.observations, name)
		<-reply
	}
	h.revision++
	h.applying <- &platformv1.DesiredState{DesiredStateRevision: h.revision}
	h.pending++
	for h.pending > 0 {
		<-h.applied
		h.pending--
	}
	close(h.applying)
	synctest.Wait()
	if err := h.reconciler.WaitForTransitions(context.Background()); err != nil {
		h.t.Errorf("tearing down: %v", err)
	}
	if err := h.reconciler.WaitForDemotions(context.Background()); err != nil {
		h.t.Errorf("tearing down: %v", err)
	}
	// An ended process's goroutines end at their next call, which fails;
	// joining them lets virtual time run to that call.
	for _, ended := range h.ended {
		if err := ended.WaitForTransitions(context.Background()); err != nil {
			h.t.Errorf("tearing down an ended process: %v", err)
		}
		if err := ended.WaitForDemotions(context.Background()); err != nil {
			h.t.Errorf("tearing down an ended process: %v", err)
		}
	}
}

// ---------------------------------------------------------------------------
// Inputs.

func (h *scenarioHarness) planFiles(name string) map[string][]byte {
	plan, ok := h.plans[name]
	if !ok {
		h.t.Fatalf("no plan named %q", name)
	}
	files := map[string][]byte{planComposePath: []byte(plan.Compose)}
	if plan.Marker != nil {
		files[planMarkerPath] = []byte(*plan.Marker)
	}
	return files
}

func (h *scenarioHarness) holdPlan(name string) {
	if h.planHeld[name] {
		return
	}
	files := h.planFiles(name)
	reference, _ := planReference(files)
	holdPlan(h.t, h.planStore, reference, files)
	h.planHeld[name] = true
}

func (h *scenarioHarness) apply(index int, apply scenarioApply) {
	t := h.t
	desired := &platformv1.DesiredState{DesiredStateRevision: apply.Revision}
	weights := map[string]bool{}
	images := map[string]scenarioImage{}
	for _, replica := range apply.Replicas {
		if replica.Engine != "" && replica.Plan != "" {
			t.Fatalf("step %d: replica %q carries both a plan (%q) and an engine (%q); a replica runs one", index+1, replica.ID, replica.Plan, replica.Engine)
		}
		if replica.Engine == "" && replica.Plan == "" {
			t.Fatalf("step %d: replica %q carries neither a plan nor an engine", index+1, replica.ID)
		}
		var replicaWeights []string
		if replica.Engine != "" {
			if replica.Weights != nil {
				replicaWeights = *replica.Weights
			}
		} else {
			plan, ok := h.plans[replica.Plan]
			if !ok {
				t.Fatalf("step %d: replica %q runs unknown plan %q", index+1, replica.ID, replica.Plan)
			}
			replicaWeights = plan.Weights
			if replica.Weights != nil {
				replicaWeights = *replica.Weights
			}
			for _, image := range plan.Images {
				images[image.ID] = image
			}
		}
		for _, weight := range replicaWeights {
			weights[weight] = true
		}
		spec := &platformv1.InferenceServiceReplicaSpec{
			InferenceServiceReplicaId: replica.ID,
			InferenceServiceId:        replica.Service,
			ModelWeightDirectories:    replicaWeights,
			Gpu:                       &platformv1.GpuRequest{Mode: platformv1.GpuMode_GPU_MODE_FULL, DeviceIds: replica.GPUs},
			Transition:                &platformv1.ReplicaTransitionPolicy{ExclusiveResourceGroup: replica.ExclusiveGroup},
		}
		if replica.Engine != "" {
			spec.Execution = h.engineExecution(t, index, replica)
		} else {
			_, message := planReference(h.planFiles(replica.Plan))
			spec.Execution = &platformv1.InferenceServiceReplicaSpec_DeploymentPlan{DeploymentPlan: message}
			upstream := &platformv1.GatewayUpstream{Container: "engine", Port: 8080}
			if declared := h.plans[replica.Plan].GatewayUpstream; declared != nil {
				upstream = &platformv1.GatewayUpstream{Container: declared.Container, Port: declared.Port}
			}
			spec.ApiFamilyUpstreams = []*platformv1.ApiFamilyUpstream{{
				ApiProtocol: platformv1.ApiProtocol_API_PROTOCOL_OPENAI, GatewayUpstream: upstream,
			}}
		}
		if replica.GPUMode == "MIG" {
			spec.Gpu.Mode = platformv1.GpuMode_GPU_MODE_MIG
		}
		if replica.Drain != nil {
			spec.Transition.GpuDrain = &platformv1.GpuDrainPolicy{
				MaximumUsedVramBytes: replica.Drain.MaxUsedVRAMBytes,
				StableFor:            scenarioSeconds(replica.Drain.StableFor),
				Timeout:              scenarioSeconds(replica.Drain.Timeout),
				PollInterval:         scenarioSeconds(replica.Drain.PollInterval),
			}
		}
		desired.InferenceServiceReplicas = append(desired.InferenceServiceReplicas, spec)
	}
	weightList := slices.Sorted(maps.Keys(weights))
	if apply.ModelWeights != nil {
		weightList = *apply.ModelWeights
	}
	for _, weight := range weightList {
		desired.ModelWeights = append(desired.ModelWeights, desiredTestWeight(strings.TrimPrefix(weight, scenarioWeightProviderPrefix)))
	}
	imageIDs := slices.Sorted(maps.Keys(images))
	if apply.ModelImages != nil {
		imageIDs = *apply.ModelImages
	}
	for _, imageID := range imageIDs {
		image, known := images[imageID]
		if !known {
			for _, plan := range h.plans {
				for _, candidate := range plan.Images {
					if candidate.ID == imageID {
						image, known = candidate, true
					}
				}
			}
		}
		if !known {
			t.Fatalf("step %d: model image %q is in no plan", index+1, imageID)
		}
		desired.ModelImages = append(desired.ModelImages, &platformv1.ModelImageSpec{
			ModelImageId:   image.ID,
			ImageReference: image.ID,
			ExpectedDigest: image.Digest,
			Retention:      platformv1.RetentionPolicy_RETENTION_POLICY_RETAIN,
		})
	}
	h.artifacts.desire(weightList, imageIDs)
	if apply.Revision > h.revision {
		h.revision = apply.Revision
	}
	if apply.ExpectError != nil {
		t.Fatalf("step %d: expect_error is not supported: the reconciler never fails a revision", index+1)
	}
	h.applying <- desired
	h.pending++
}

// engineExecution builds one engine replica's direct-process execution spec:
// the contract engine name the scenario spelled, the spec's arguments, the
// plain environment plus the runner's own replica marker (the one identity
// the engine runtime's boundary carries; the launch call record does not
// render the environment, so the marker never shows in an assertion), and
// the health check the scenario declared.
func (h *scenarioHarness) engineExecution(t *testing.T, index int, replica scenarioReplica) *platformv1.InferenceServiceReplicaSpec_DirectProcess {
	t.Helper()
	engine, known := platformv1.InferenceEngine_value[replica.Engine]
	if !known {
		t.Fatalf("step %d: replica %q names unknown engine %q", index+1, replica.ID, replica.Engine)
	}
	environment := make([]*platformv1.EnvironmentVariable, 0, len(replica.Environment)+1)
	for _, name := range slices.Sorted(maps.Keys(replica.Environment)) {
		environment = append(environment, &platformv1.EnvironmentVariable{
			Name:   name,
			Source: &platformv1.EnvironmentVariable_Value{Value: replica.Environment[name]},
		})
	}
	environment = append(environment, &platformv1.EnvironmentVariable{
		Name:   scenarioEngineReplicaMarker,
		Source: &platformv1.EnvironmentVariable_Value{Value: replica.ID},
	})
	direct := &platformv1.DirectProcessExecutionSpec{
		Engine:      platformv1.InferenceEngine(engine),
		Args:        replica.Args,
		Environment: environment,
	}
	if replica.HealthCheck != nil {
		health := replica.HealthCheck
		probe := &platformv1.HealthCheckSpec{
			Interval:    scenarioSeconds(health.Interval),
			Timeout:     scenarioSeconds(health.Timeout),
			StartPeriod: scenarioSeconds(health.StartPeriod),
			Retries:     health.Retries,
		}
		if health.Path != "" {
			probe.Probe = &platformv1.HealthCheckSpec_Http{
				Http: &platformv1.HttpHealthCheck{Path: health.Path, Port: health.Port},
			}
		} else {
			probe.Probe = &platformv1.HealthCheckSpec_Tcp{
				Tcp: &platformv1.TcpHealthCheck{Port: health.Port},
			}
		}
		direct.HealthCheck = probe
	}
	return &platformv1.InferenceServiceReplicaSpec_DirectProcess{DirectProcess: direct}
}

// startApplier applies the desired states one at a time, in order: a
// desired state whose application blocks on a held call stays in flight
// while the scenario goes on, and the next one queues behind it.
func (h *scenarioHarness) startApplier() {
	applying := make(chan *platformv1.DesiredState, 16)
	applied := make(chan struct{}, 16)
	h.applying, h.applied = applying, applied
	reconciler, process := h.reconciler, h.process
	go func() {
		for desired := range applying {
			if err := reconciler.Reconcile(context.Background(), desired); err != nil && process.check() == nil {
				h.t.Errorf("Reconcile(revision %d) error = %v; the reconciler never fails a revision", desired.GetDesiredStateRevision(), err)
			}
			applied <- struct{}{}
		}
	}()
}

// collectApplied counts the applications that finished since the last step.
func (h *scenarioHarness) collectApplied() {
	for {
		select {
		case <-h.applied:
			h.pending--
		default:
			return
		}
	}
}

func scenarioSeconds(seconds float64) *durationpb.Duration {
	return durationpb.New(time.Duration(seconds * float64(time.Second)))
}

// ---------------------------------------------------------------------------
// Assertions.

func (h *scenarioHarness) observe(index int, want scenarioObservation) {
	h.checkObservation(index, h.reconciler.ObserveDetailed(), want)
}

// startObserve begins one observation by name and does not await it: the
// scenario goes on while it is in flight (this is how a scenario holds a
// probe mid-inspect and lets something change underneath), and a later
// await_observe receives and asserts it.
func (h *scenarioHarness) startObserve(index int, name string) {
	if _, exists := h.observations[name]; exists {
		h.t.Fatalf("step %d: an observation named %q is already awaiting its reply", index+1, name)
	}
	if h.observations == nil {
		h.observations = map[string]chan ReplicaObservation{}
	}
	// The reply is buffered, so an observation a scenario never awaits
	// still completes and the teardown drains it without blocking on it.
	reply := make(chan ReplicaObservation, 1)
	h.observations[name] = reply
	reconciler := h.reconciler
	go func() {
		reply <- reconciler.ObserveDetailed()
	}()
}

// awaitObserve receives one started observation and asserts it. A started
// observation that can no longer reply fails the scenario, naming the step,
// the way a step that never finishes does.
func (h *scenarioHarness) awaitObserve(index int, want scenarioAwaitObserve) {
	reply, started := h.observations[want.Name]
	if !started {
		h.t.Fatalf("step %d: no observation named %q was started", index+1, want.Name)
	}
	delete(h.observations, want.Name)
	h.checkObservation(index, <-reply, want.scenarioObservation)
}

func (h *scenarioHarness) checkObservation(index int, got ReplicaObservation, want scenarioObservation) {
	t := h.t
	where := fmt.Sprintf("step %d (observe)", index+1)
	if want.Revision != nil && got.DesiredStateRevision != *want.Revision {
		t.Errorf("%s: revision = %d, want %d", where, got.DesiredStateRevision, *want.Revision)
	}
	gotIDs := make([]string, 0, len(got.Replicas))
	for _, status := range got.Replicas {
		gotIDs = append(gotIDs, status.InferenceServiceReplicaID)
	}
	wantIDs := make([]string, 0, len(want.Replicas))
	for _, replica := range want.Replicas {
		wantIDs = append(wantIDs, replica.ID)
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Errorf("%s: replicas = %v, want %v", where, gotIDs, wantIDs)
		return
	}
	for position, wantReplica := range want.Replicas {
		checkObservedReplica(t, where+" replica "+wantReplica.ID, got.Replicas[position], wantReplica)
	}
	if want.ResourceResults != nil {
		gotResults := make([]string, 0, len(got.ResourceResults))
		for _, result := range got.ResourceResults {
			code := ""
			if result.Error != nil {
				code = result.Error.Code
			}
			gotResults = append(gotResults, fmt.Sprintf("%s %s %s", result.ResourceID,
				strings.TrimPrefix(result.Phase, scenarioResourcePhasePrefix), code))
		}
		wantResults := make([]string, 0, len(*want.ResourceResults))
		for _, result := range *want.ResourceResults {
			wantResults = append(wantResults, fmt.Sprintf("%s %s %s", result.ID, result.Phase, result.ErrorCode))
		}
		if !slices.Equal(gotResults, wantResults) {
			t.Errorf("%s: resource results = %q, want %q", where, gotResults, wantResults)
		}
	}
}

func checkObservedReplica(t *testing.T, where string, got StatusObservation, want scenarioObservedReplica) {
	t.Helper()
	if phase := strings.TrimPrefix(got.Phase, scenarioPhasePrefix); phase != want.Phase {
		t.Errorf("%s: phase = %s, want %s (message %q)", where, phase, want.Phase, got.StatusMessage)
	}
	if want.Progress != nil && got.ProgressPercent != *want.Progress {
		t.Errorf("%s: progress = %d, want %d", where, got.ProgressPercent, *want.Progress)
	}
	if want.Message != nil && got.StatusMessage != *want.Message {
		t.Errorf("%s: message = %q, want %q", where, got.StatusMessage, *want.Message)
	}
	for _, fragment := range want.MessageContains {
		if !strings.Contains(got.StatusMessage, fragment) {
			t.Errorf("%s: message = %q, want it to contain %q", where, got.StatusMessage, fragment)
		}
	}
	// An omitted error leaves a FAILED replica's error unchecked (the
	// observation that demotes a replica reports the phase before the
	// failure's detail has landed); every other phase carries none.
	if want.Error != nil || want.Phase != "FAILED" {
		checkObservedError(t, where, got.Error, want.Error)
	}
	if want.Containers != nil {
		gotContainers := make([]string, 0, len(got.Containers))
		for _, container := range got.Containers {
			gotContainers = append(gotContainers, fmt.Sprintf("%s %s %s", container.Name,
				strings.TrimPrefix(container.State, scenarioContainerStatePrefix),
				strings.TrimPrefix(container.Health, scenarioHealthPrefix)))
		}
		wantContainers := make([]string, 0, len(*want.Containers))
		for _, container := range *want.Containers {
			wantContainers = append(wantContainers, fmt.Sprintf("%s %s %s", container.Name, container.State, container.Health))
		}
		if !slices.Equal(gotContainers, wantContainers) {
			t.Errorf("%s: containers = %q, want %q", where, gotContainers, wantContainers)
		}
	}
	if want.Ports != nil {
		gotPorts := make([]string, 0, len(got.PortAllocations))
		for _, port := range got.PortAllocations {
			gotPorts = append(gotPorts, fmt.Sprintf("%s %d %s %s", port.ContainerName, port.ContainerPort,
				strings.TrimPrefix(port.Exposure, scenarioExposurePrefix),
				strings.TrimPrefix(port.Protocol, scenarioProtocolPrefix)))
		}
		wantPorts := make([]string, 0, len(*want.Ports))
		for _, port := range *want.Ports {
			wantPorts = append(wantPorts, fmt.Sprintf("%s %d %s %s", port.Container, port.ContainerPort, port.Exposure, port.Protocol))
		}
		if !slices.Equal(gotPorts, wantPorts) {
			t.Errorf("%s: ports = %q, want %q", where, gotPorts, wantPorts)
		}
	}
}

func checkObservedError(t *testing.T, where string, got *replicaError, want *scenarioObservedError) {
	t.Helper()
	switch {
	case want == nil && got == nil:
		return
	case want == nil:
		t.Errorf("%s: error = %+v, want none", where, *got)
		return
	case got == nil:
		t.Errorf("%s: no error, want code %s", where, want.Code)
		return
	}
	if got.Code != want.Code {
		t.Errorf("%s: error code = %s, want %s (message %q)", where, got.Code, want.Code, got.Message)
	}
	if want.Retryable != nil && got.Retryable != *want.Retryable {
		t.Errorf("%s: error retryable = %t, want %t", where, got.Retryable, *want.Retryable)
	}
	for _, fragment := range want.MessageContains {
		if !strings.Contains(got.Message, fragment) {
			t.Errorf("%s: error message = %q, want it to contain %q", where, got.Message, fragment)
		}
	}
	for key, value := range want.Context {
		if got.Context[key] != value {
			t.Errorf("%s: error context[%s] = %q, want %q (context %v)", where, key, got.Context[key], value, got.Context)
		}
	}
	if want.Report != nil {
		_, hasReport := got.Context[errorReportIDContextKey]
		if hasReport != *want.Report {
			t.Errorf("%s: error names an error report = %t, want %t (context %v)", where, hasReport, *want.Report, got.Context)
		}
	}
}

func (h *scenarioHarness) expect(index int, want scenarioExpectation) {
	t := h.t
	where := fmt.Sprintf("step %d (expect)", index+1)
	for _, replicaID := range slices.Sorted(maps.Keys(want.Events)) {
		got := h.recorder.eventsOf(replicaID)
		if !slices.Equal(got, want.Events[replicaID]) {
			t.Errorf("%s: events of %s =\n  %s\nwant\n  %s", where, replicaID,
				strings.Join(got, "\n  "), strings.Join(want.Events[replicaID], "\n  "))
		}
	}
	for _, replicaID := range slices.Sorted(maps.Keys(want.ContainerRuntimeCalls)) {
		got := h.runtime.callsOf(replicaID)
		if !slices.Equal(got, want.ContainerRuntimeCalls[replicaID]) {
			t.Errorf("%s: container runtime calls of %s = %q, want %q", where, replicaID, got, want.ContainerRuntimeCalls[replicaID])
		}
	}
	for _, replicaID := range slices.Sorted(maps.Keys(want.EngineCalls)) {
		got := h.engines.callsOf(replicaID)
		if !slices.Equal(got, want.EngineCalls[replicaID]) {
			t.Errorf("%s: engine calls of %s = %q, want %q", where, replicaID, got, want.EngineCalls[replicaID])
		}
	}
	if want.ImagePulls != nil {
		got := h.runtime.imagePulls()
		if !slices.Equal(got, *want.ImagePulls) {
			t.Errorf("%s: image pulls = %q, want %q", where, got, *want.ImagePulls)
		}
	}
	h.checkStoreRows(where, want.Store)
	for _, replicaID := range slices.Sorted(maps.Keys(want.ErrorReports)) {
		got := h.recorder.errorReportsOf(replicaID)
		if !slices.Equal(got, want.ErrorReports[replicaID]) {
			t.Errorf("%s: error reports of %s = %q, want %q", where, replicaID, got, want.ErrorReports[replicaID])
		}
	}
	if want.Held != nil {
		got := h.holds.held()
		if !slices.Equal(got, *want.Held) {
			t.Errorf("%s: held calls = %q, want %q", where, got, *want.Held)
		}
	}
}

// checkStoreRows asserts the store's rows for every replica the
// expectation names: the row's phase, the presence of its network handle,
// and its container names. Every listed replica is checked exactly; a
// replica a map leaves out is not checked.
func (h *scenarioHarness) checkStoreRows(where string, want map[string]*scenarioStoreRow) {
	t := h.t
	for _, replicaID := range slices.Sorted(maps.Keys(want)) {
		got := h.store.snapshot(replicaID)
		wantRow := want[replicaID]
		switch {
		case wantRow == nil && got == nil:
		case wantRow == nil:
			t.Errorf("%s: store holds a row for %s (%+v), want none", where, replicaID, *got)
		case got == nil:
			t.Errorf("%s: store holds no row for %s, want phase %s", where, replicaID, wantRow.Phase)
		default:
			if phase := strings.TrimPrefix(got.phase, scenarioPhasePrefix); phase != wantRow.Phase {
				t.Errorf("%s: stored phase of %s = %s, want %s", where, replicaID, phase, wantRow.Phase)
			}
			if wantRow.Network != nil && (got.networkID != nil) != *wantRow.Network {
				t.Errorf("%s: stored network of %s = %v, want present = %t", where, replicaID, got.networkID, *wantRow.Network)
			}
			if wantRow.Containers != nil && !slices.Equal(got.containerNames(), wantRow.Containers) {
				t.Errorf("%s: stored containers of %s = %q, want %q", where, replicaID, got.containerNames(), wantRow.Containers)
			}
			if wantRow.EnginePID != nil && got.enginePID != *wantRow.EnginePID {
				t.Errorf("%s: stored engine pid of %s = %d, want %d", where, replicaID, got.enginePID, *wantRow.EnginePID)
			}
			if wantRow.EngineStartTicks != nil && got.engineStartTicks != *wantRow.EngineStartTicks {
				t.Errorf("%s: stored engine start ticks of %s = %d, want %d", where, replicaID, got.engineStartTicks, *wantRow.EngineStartTicks)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Holds: one call of an operation, blocked until the scenario releases it.

type scenarioHold struct {
	target   scenarioHoldTarget
	released chan struct{}
	// blocked is the call the hold caught, "<operation> <replica>"; empty
	// until a call begins.
	blocked string
}

type scenarioHolds struct {
	mu    sync.Mutex
	holds []*scenarioHold
}

func newScenarioHolds() *scenarioHolds { return &scenarioHolds{} }

func (h *scenarioHolds) arm(target scenarioHoldTarget) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.holds = append(h.holds, &scenarioHold{target: target, released: make(chan struct{})})
}

func (h *scenarioHolds) release(target scenarioHoldTarget) {
	h.mu.Lock()
	defer h.mu.Unlock()
	kept := h.holds[:0]
	for _, hold := range h.holds {
		if hold.target == target {
			close(hold.released)
			continue
		}
		kept = append(kept, hold)
	}
	h.holds = kept
}

// withdrawAll ends every hold. A call it had caught proceeds; one whose
// process has ended then fails at the process view's next check.
func (h *scenarioHolds) withdrawAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, hold := range h.holds {
		close(hold.released)
	}
	h.holds = nil
}

func (h *scenarioHolds) held() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	held := []string{}
	for _, hold := range h.holds {
		if hold.blocked != "" {
			held = append(held, hold.blocked)
		}
	}
	sort.Strings(held)
	return held
}

// wait blocks one call while a hold catches it. A container runtime call
// passes its context, so a call the reconciler gives up ends early with the
// context's error; a store write passes giveUp nil and never ends early.
func (h *scenarioHolds) wait(giveUp <-chan struct{}, giveUpErr func() error, operation, replicaID string) error {
	h.mu.Lock()
	var caught *scenarioHold
	for _, hold := range h.holds {
		if hold.blocked == "" && hold.target.Operation == operation &&
			(hold.target.Replica == "" || hold.target.Replica == replicaID) {
			caught = hold
			hold.blocked = operation + " " + replicaID
			break
		}
	}
	h.mu.Unlock()
	if caught == nil {
		return nil
	}
	select {
	case <-caught.released:
		return nil
	case <-giveUp:
		h.mu.Lock()
		h.holds = slices.DeleteFunc(h.holds, func(hold *scenarioHold) bool { return hold == caught })
		h.mu.Unlock()
		return giveUpErr()
	}
}

// waitCall holds one container runtime call, which ends early when the
// reconciler gives the call's context up.
func (h *scenarioHolds) waitCall(ctx context.Context, operation, replicaID string) error {
	return h.wait(ctx.Done(), ctx.Err, operation, replicaID)
}

// ---------------------------------------------------------------------------
// The process: one lifecycle manager's view of the node. Every call the
// reconciler makes goes through it; once the process has ended, every call
// fails before and after it reaches the node, so an old process's
// goroutines leave no trace on the node the new process runs.

type scenarioProcess struct {
	mu    sync.Mutex
	ended bool
}

var errScenarioProcessEnded = errors.New("this lifecycle manager process has ended")

func (p *scenarioProcess) end() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ended = true
}

func (p *scenarioProcess) check() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ended {
		return errScenarioProcessEnded
	}
	return nil
}

// scenarioProcessRuntime is the container runtime as one process sees it.
type scenarioProcessRuntime struct {
	process *scenarioProcess
	runtime *scenarioContainerRuntime
}

func (r *scenarioProcessRuntime) Start(ctx context.Context, spec *ReplicaSpec, revision uint64) (*ContainerRuntime, error) {
	if err := r.process.check(); err != nil {
		return nil, err
	}
	return r.runtime.start(ctx, r.process, spec, revision)
}

func (r *scenarioProcessRuntime) Stop(ctx context.Context, runtime *ContainerRuntime, grace float64) error {
	if err := r.process.check(); err != nil {
		return err
	}
	return r.runtime.stop(ctx, r.process, runtime, grace)
}

func (r *scenarioProcessRuntime) Remove(ctx context.Context, runtime *ContainerRuntime) error {
	if err := r.process.check(); err != nil {
		return err
	}
	return r.runtime.remove(ctx, r.process, runtime)
}

func (r *scenarioProcessRuntime) Inspect(ctx context.Context, runtime *ContainerRuntime) ([]ContainerStatusObservation, error) {
	if err := r.process.check(); err != nil {
		return nil, err
	}
	return r.runtime.inspect(ctx, r.process, runtime)
}

func (r *scenarioProcessRuntime) MissingImages(ctx context.Context, pinned map[string]string) ([]string, error) {
	if err := r.process.check(); err != nil {
		return nil, err
	}
	return r.runtime.MissingImages(ctx, pinned)
}

func (r *scenarioProcessRuntime) PullMissingImage(ctx context.Context, reference string, report func(string)) error {
	if err := r.process.check(); err != nil {
		return err
	}
	return r.runtime.pull(ctx, r.process, reference, report)
}

func (r *scenarioProcessRuntime) InspectPortAllocations(ctx context.Context, runtime *ContainerRuntime) (map[string][]PortAllocationBoundary, error) {
	if err := r.process.check(); err != nil {
		return nil, err
	}
	return r.runtime.InspectPortAllocations(ctx, runtime)
}

func (r *scenarioProcessRuntime) ReadContainerLogs(ctx context.Context, containerID string, since int64) ([]containers.LogLine, error) {
	if err := r.process.check(); err != nil {
		return nil, err
	}
	return r.runtime.ReadContainerLogs(ctx, containerID, since)
}

func (r *scenarioProcessRuntime) ContainerEvents(context.Context, string, time.Time, time.Time) ([]containers.RuntimeEvent, error) {
	return nil, nil
}

func (r *scenarioProcessRuntime) ReadContainerLogTail(ctx context.Context, containerID string, lineCount int) ([]containers.LogLine, error) {
	if err := r.process.check(); err != nil {
		return nil, err
	}
	return r.runtime.ReadContainerLogTail(ctx, containerID, lineCount)
}

func (r *scenarioProcessRuntime) ListOwnedContainers(ctx context.Context) ([]containers.OwnedContainer, error) {
	if err := r.process.check(); err != nil {
		return nil, err
	}
	return r.runtime.ListOwnedContainers(ctx)
}

func (r *scenarioProcessRuntime) ListOwnedNetworks(ctx context.Context) ([]containers.OwnedNetwork, error) {
	if err := r.process.check(); err != nil {
		return nil, err
	}
	return r.runtime.ListOwnedNetworks(ctx)
}

// scenarioProcessStore is the replica store as one process sees it.
type scenarioProcessStore struct {
	process *scenarioProcess
	store   *scenarioReplicaStore
}

func (s *scenarioProcessStore) UpsertInferenceServiceReplica(ctx context.Context, row state.InferenceServiceReplicaRow, ports []state.PortAllocation) error {
	if err := s.process.check(); err != nil {
		return err
	}
	return s.store.upsertRow(ctx, s.process, row)
}

func (s *scenarioProcessStore) UpdateInferenceServiceReplicaPhase(ctx context.Context, replicaID, phase string) error {
	if err := s.process.check(); err != nil {
		return err
	}
	return s.store.updatePhase(ctx, s.process, replicaID, phase)
}

func (s *scenarioProcessStore) DeleteInferenceServiceReplica(ctx context.Context, replicaID string) error {
	if err := s.process.check(); err != nil {
		return err
	}
	return s.store.deleteRow(ctx, s.process, replicaID)
}

func (s *scenarioProcessStore) ListInferenceServiceReplicas(ctx context.Context) ([]state.InferenceServiceReplicaRow, error) {
	if err := s.process.check(); err != nil {
		return nil, err
	}
	return s.store.ListInferenceServiceReplicas(ctx)
}

func (s *scenarioProcessStore) SetInferenceServiceReplicaRuntime(ctx context.Context, replicaID string, networkID *string, ports []state.PortAllocation) error {
	if err := s.process.check(); err != nil {
		return err
	}
	return s.store.setRuntime(ctx, s.process, replicaID, networkID, ports)
}

func (s *scenarioProcessStore) UpsertInferenceServiceReplicaContainer(ctx context.Context, replicaID, name, id string, order int) error {
	if err := s.process.check(); err != nil {
		return err
	}
	return s.store.UpsertInferenceServiceReplicaContainer(ctx, replicaID, name, id, order)
}

func (s *scenarioProcessStore) DeleteInferenceServiceReplicaContainer(ctx context.Context, replicaID, name string) error {
	if err := s.process.check(); err != nil {
		return err
	}
	return s.store.DeleteInferenceServiceReplicaContainer(ctx, replicaID, name)
}

func (s *scenarioProcessStore) ListInferenceServiceReplicaContainers(ctx context.Context, replicaID string) ([]state.InferenceServiceReplicaContainerRow, error) {
	if err := s.process.check(); err != nil {
		return nil, err
	}
	return s.store.ListInferenceServiceReplicaContainers(ctx, replicaID)
}

// scenarioProcessProbe is the health probe as one process sees it: an
// ended process probes nothing.
type scenarioProcessProbe struct {
	process *scenarioProcess
	probe   *scenarioHealthProbe
}

func (p *scenarioProcessProbe) check(ctx context.Context, kind, host string, port int, path string, timeout time.Duration) (bool, string) {
	if err := p.process.check(); err != nil {
		return false, err.Error()
	}
	return p.probe.check(ctx, kind, host, port, path, timeout)
}

// ---------------------------------------------------------------------------
// The recorder: events and error reports.

type scenarioRecorder struct {
	failures     *scenarioContainerRuntime
	mu           sync.Mutex
	events       map[string][]string
	errorReports map[string][]string
	nextReport   int
}

func (r *scenarioRecorder) recordEvent(_ context.Context, event ReplicaEvent) error {
	var line string
	switch event.Kind {
	case eventKindCancelledByNewerRevision:
		line = "cancelled"
	case eventKindPhaseChanged:
		line = strings.TrimPrefix(*event.PhaseFrom, scenarioPhasePrefix) + "->" + strings.TrimPrefix(*event.PhaseTo, scenarioPhasePrefix)
		if event.Error != nil {
			line += " " + event.Error.Code
		}
	default:
		line = event.Kind
	}
	if err := r.failures.injected("record_event", event.InferenceServiceReplicaID); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events[event.InferenceServiceReplicaID] = append(r.events[event.InferenceServiceReplicaID], line)
	return nil
}

func (r *scenarioRecorder) recordErrorReport(code, _ string, _ bool, errorContext map[string]string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextReport++
	replicaID := errorContext["inference_service_replica_id"]
	r.errorReports[replicaID] = append(r.errorReports[replicaID], code)
	return fmt.Sprintf("___probe___error-report-%d", r.nextReport)
}

func (r *scenarioRecorder) eventsOf(replicaID string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events[replicaID])
}

func (r *scenarioRecorder) errorReportsOf(replicaID string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.errorReports[replicaID])
}

// ---------------------------------------------------------------------------
// The artifact loops and the hardware sample.

type scenarioArtifactLoops struct {
	mu       sync.Mutex
	weights  map[string]string
	images   map[string]string
	messages map[string]string
}

// desire marks every newly desired artifact READY, the scenario's default.
func (a *scenarioArtifactLoops) desire(weights, images []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, weight := range weights {
		if _, known := a.weights[weight]; !known {
			a.weights[weight] = resourcePhaseReady
		}
	}
	for _, image := range images {
		if _, known := a.images[image]; !known {
			a.images[image] = resourcePhaseReady
		}
	}
}

func (a *scenarioArtifactLoops) set(artifacts scenarioArtifacts) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for weight, phase := range artifacts.Weights {
		a.weights[weight] = scenarioResourcePhasePrefix + phase
	}
	for image, phase := range artifacts.Images {
		a.images[image] = scenarioResourcePhasePrefix + phase
	}
	maps.Copy(a.messages, artifacts.Messages)
}

func (a *scenarioArtifactLoops) readiness(context.Context) (ArtifactReadiness, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	readiness := ArtifactReadiness{
		ModelWeightDirectories: maps.Clone(a.weights),
		ModelWeightMessages:    map[string]string{},
		ModelImages:            maps.Clone(a.images),
		ModelImageMessages:     map[string]string{},
	}
	for key, message := range a.messages {
		if _, isWeight := a.weights[key]; isWeight {
			readiness.ModelWeightMessages[key] = message
		} else {
			readiness.ModelImageMessages[key] = message
		}
	}
	return readiness, nil
}

type scenarioHardware struct {
	mu   sync.Mutex
	gpus []scenarioGPU
}

func (h *scenarioHardware) set(gpus []scenarioGPU) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gpus = gpus
}

func (h *scenarioHardware) sample(context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	devices := make([]domain.ComputeDevice, 0, len(h.gpus))
	telemetry := make([]domain.ComputeDeviceTelemetry, 0, len(h.gpus))
	for _, gpu := range h.gpus {
		providerDeviceID := gpu.UUID
		devices = append(devices, domain.ComputeDevice{ComputeDeviceID: "compute-device-" + gpu.UUID, ProviderDeviceID: &providerDeviceID})
		entry := domain.ComputeDeviceTelemetry{ComputeDeviceID: "compute-device-" + gpu.UUID}
		if gpu.UsedBytes != nil {
			used := *gpu.UsedBytes
			entry.MemoryUsedBytes = &used
		}
		telemetry = append(telemetry, entry)
	}
	return devices, telemetry, nil
}

// ---------------------------------------------------------------------------
// The health probe: every published port answers for its container, and
// every engine's assigned port for its engine process (the one probe target
// a direct-process replica has, the contract's "engine").

type scenarioHealthProbe struct {
	mu      sync.Mutex
	runtime *scenarioContainerRuntime
	engines *scenarioEngineRuntime
	answers map[string]scenarioProbeAnswer
}

func (p *scenarioHealthProbe) setAnswer(answer scenarioProbeAnswer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.answers == nil {
		p.answers = map[string]scenarioProbeAnswer{}
	}
	p.answers[answer.Replica+"/"+answer.Container] = answer
}

func (p *scenarioHealthProbe) check(
	_ context.Context, kind string, hostAddress string, hostPort int, path string, _ time.Duration,
) (bool, string) {
	target := fmt.Sprintf("%s://%s:%d%s", kind, hostAddress, hostPort, path)
	owner, published := p.runtime.portOwner(hostPort)
	if !published {
		owner, published = p.engines.portOwner(hostPort)
	}
	if !published {
		return false, "GET " + target + " failed: connection refused"
	}
	p.mu.Lock()
	answer, scripted := p.answers[owner]
	p.mu.Unlock()
	if !scripted {
		return true, "GET " + target + " returned HTTP 200"
	}
	return answer.Healthy, answer.Detail
}

// ---------------------------------------------------------------------------
// The container runtime: the Docker daemon's model, per replica.

type scenarioRunningContainer struct {
	replicaID    string
	name         string
	networkID    string
	fingerprint  string
	startOrder   int
	state        string
	exitCode     int32
	restartCount uint32
	ports        []PortAllocationBoundary
	logs         []fakeLogWrite
}

type scenarioContainerRuntime struct {
	holds            *scenarioHolds
	mu               sync.Mutex
	serial           int
	nextHostPort     int
	replicaByNetwork map[string]string
	containersByID   map[string]*scenarioRunningContainer
	currentByReplica map[string]map[string]string // replica -> container name -> container id
	portOwners       map[int]string               // host port -> replica/container
	failures         map[string]error             // operation/replica (or operation/)
	missing          map[string]bool
	calls            map[string][]string
	pulls            []string
}

func newScenarioContainerRuntime() *scenarioContainerRuntime {
	return &scenarioContainerRuntime{
		nextHostPort:     scenarioFirstHostPort,
		replicaByNetwork: map[string]string{},
		containersByID:   map[string]*scenarioRunningContainer{},
		currentByReplica: map[string]map[string]string{},
		portOwners:       map[int]string{},
		failures:         map[string]error{},
		missing:          map[string]bool{},
		calls:            map[string][]string{},
	}
}

func (r *scenarioContainerRuntime) setFailure(failure scenarioFailure) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var err error
	switch {
	case failure.Error == nil:
		err = errors.New("the container runtime refused the call")
	case failure.Error.Code != "":
		err = &containers.ExecutorError{Code: failure.Error.Code, Message: failure.Error.Message, Context: maps.Clone(failure.Error.Context)}
	default:
		err = errors.New(failure.Error.Message)
	}
	r.failures[failure.Operation+"/"+failure.Replica] = err
}

func (r *scenarioContainerRuntime) clearFailure(failure scenarioFailure) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.failures, failure.Operation+"/"+failure.Replica)
}

func (r *scenarioContainerRuntime) clearAllFailures() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.failures)
}

// failureLocked is the injected failure of one operation for one replica.
func (r *scenarioContainerRuntime) failureLocked(operation, replicaID string) error {
	if err, ok := r.failures[operation+"/"+replicaID]; ok {
		return err
	}
	return r.failures[operation+"/"]
}

// injected is the injected failure of one operation outside the container
// runtime (the store, the event sink).
func (r *scenarioContainerRuntime) injected(operation, replicaID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failureLocked(operation, replicaID)
}

func (r *scenarioContainerRuntime) setMissingImages(references []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.missing)
	for _, reference := range references {
		r.missing[reference] = true
	}
}

func (r *scenarioContainerRuntime) currentContainer(t *testing.T, replicaID, name string) *scenarioRunningContainer {
	t.Helper()
	id, ok := r.currentByReplica[replicaID][name]
	if !ok {
		t.Fatalf("replica %q runs no container %q", replicaID, name)
	}
	return r.containersByID[id]
}

func (r *scenarioContainerRuntime) setContainerState(t *testing.T, change scenarioContainerState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	container := r.currentContainer(t, change.Replica, change.Container)
	container.state = scenarioContainerStatePrefix + change.State
	container.exitCode = change.ExitCode
	container.restartCount = change.RestartCount
}

func (r *scenarioContainerRuntime) appendLogs(t *testing.T, logs scenarioLogs) {
	r.mu.Lock()
	defer r.mu.Unlock()
	container := r.currentContainer(t, logs.Replica, logs.Container)
	container.logs = append(container.logs, fakeLogWrite{
		writtenAtUnixNanoseconds: time.Now().UnixNano(),
		stream:                   containers.LogStream(logs.Stream),
		text:                     logs.Text,
	})
}

func (r *scenarioContainerRuntime) portOwner(hostPort int) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	owner, ok := r.portOwners[hostPort]
	return owner, ok
}

func (r *scenarioContainerRuntime) callsOf(replicaID string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls[replicaID])
}

func (r *scenarioContainerRuntime) imagePulls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.pulls)
}

func (r *scenarioContainerRuntime) start(ctx context.Context, process *scenarioProcess, spec *ReplicaSpec, _ uint64) (*ContainerRuntime, error) {
	replicaID := spec.InferenceServiceReplicaID
	r.mu.Lock()
	r.calls[replicaID] = append(r.calls[replicaID], "start")
	r.mu.Unlock()
	if err := r.holds.waitCall(ctx, "start", replicaID); err != nil {
		return nil, err
	}
	if err := process.check(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.failureLocked("start", replicaID); err != nil {
		return nil, err
	}
	r.serial++
	runtime := &ContainerRuntime{NetworkID: fmt.Sprintf("network-%d", r.serial)}
	r.replicaByNetwork[runtime.NetworkID] = replicaID
	current := map[string]string{}
	for order, container := range specContainers(spec) {
		containerID := fmt.Sprintf("%s-%s-%d", replicaID, container.Name, r.serial)
		running := &scenarioRunningContainer{
			replicaID: replicaID, name: container.Name, state: ContainerStateRunning,
			networkID: runtime.NetworkID, fingerprint: spec.SpecFingerprint, startOrder: order,
		}
		for _, port := range container.Ports {
			allocation := PortAllocationBoundary{
				ContainerPort: int(port.containerPort),
				HostPort:      r.nextHostPort,
				HostAddress:   "127.0.0.1",
				Protocol:      port.Protocol,
				Exposure:      port.Exposure,
			}
			r.portOwners[r.nextHostPort] = replicaID + "/" + container.Name
			r.nextHostPort++
			running.ports = append(running.ports, allocation)
			runtime.PortAllocations = append(runtime.PortAllocations, allocation)
		}
		r.containersByID[containerID] = running
		current[container.Name] = containerID
		runtime.Containers = append(runtime.Containers, containerRecordBoundary{
			ContainerName: container.Name, ContainerID: containerID, StartOrder: order,
		})
	}
	r.currentByReplica[replicaID] = current
	return runtime, nil
}

func (r *scenarioContainerRuntime) stop(ctx context.Context, process *scenarioProcess, runtime *ContainerRuntime, _ float64) error {
	r.mu.Lock()
	replicaID := r.replicaOfLocked(runtime)
	r.calls[replicaID] = append(r.calls[replicaID], "stop")
	r.mu.Unlock()
	if err := r.holds.waitCall(ctx, "stop", replicaID); err != nil {
		return err
	}
	if err := process.check(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.failureLocked("stop", replicaID); err != nil {
		return err
	}
	for _, record := range runtime.Containers {
		if container, ok := r.containersByID[record.ContainerID]; ok {
			container.state = scenarioContainerStatePrefix + "EXITED"
		}
	}
	return nil
}

func (r *scenarioContainerRuntime) remove(ctx context.Context, process *scenarioProcess, runtime *ContainerRuntime) error {
	r.mu.Lock()
	replicaID := r.replicaOfLocked(runtime)
	r.calls[replicaID] = append(r.calls[replicaID], "remove")
	r.mu.Unlock()
	if err := r.holds.waitCall(ctx, "remove", replicaID); err != nil {
		return err
	}
	if err := process.check(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.failureLocked("remove", replicaID); err != nil {
		return err
	}
	for _, record := range runtime.Containers {
		if container, ok := r.containersByID[record.ContainerID]; ok {
			for _, port := range container.ports {
				delete(r.portOwners, port.HostPort)
			}
		}
		delete(r.containersByID, record.ContainerID)
		if r.currentByReplica[replicaID][record.ContainerName] == record.ContainerID {
			delete(r.currentByReplica[replicaID], record.ContainerName)
		}
	}
	if runtime.NetworkID != "" {
		delete(r.replicaByNetwork, runtime.NetworkID)
	}
	return nil
}

// replicaOfLocked is the replica a runtime belongs to: its network's, or,
// for an orphan whose network is gone, its first container's.
func (r *scenarioContainerRuntime) replicaOfLocked(runtime *ContainerRuntime) string {
	if replicaID, ok := r.replicaByNetwork[runtime.NetworkID]; ok {
		return replicaID
	}
	for _, record := range runtime.Containers {
		if container, ok := r.containersByID[record.ContainerID]; ok {
			return container.replicaID
		}
	}
	return ""
}

// inspect answers one inspect of a runtime's containers. A hold catches it
// mid-flight (a probe the scenario wants to hold while something changes
// underneath) and an ended process refuses it before it reads the node; an
// inspect changes nothing on the node, so it is not recorded as a call, and
// the reconciler repeats it while it waits.
func (r *scenarioContainerRuntime) inspect(ctx context.Context, process *scenarioProcess, runtime *ContainerRuntime) ([]ContainerStatusObservation, error) {
	r.mu.Lock()
	replicaID := r.replicaOfLocked(runtime)
	r.mu.Unlock()
	if err := r.holds.waitCall(ctx, "inspect", replicaID); err != nil {
		return nil, err
	}
	if err := process.check(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.failureLocked("inspect", replicaID); err != nil {
		return nil, err
	}
	statuses := make([]ContainerStatusObservation, 0, len(runtime.Containers))
	for _, record := range runtime.Containers {
		container, ok := r.containersByID[record.ContainerID]
		if !ok {
			statuses = append(statuses, ContainerStatusObservation{Name: record.ContainerName, State: containerStateDead,
				StatusMessage: "Container no longer exists"})
			continue
		}
		status := ContainerStatusObservation{
			Name:            record.ContainerName,
			State:           container.state,
			RestartCount:    container.restartCount,
			PortAllocations: slices.Clone(container.ports),
			StatusMessage:   "Docker state " + strings.ToLower(strings.TrimPrefix(container.state, scenarioContainerStatePrefix)),
		}
		if container.state == containerStateExited || container.state == containerStateDead || container.state == ContainerStateRestarting {
			status.ExitCode = container.exitCode
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

func (r *scenarioContainerRuntime) MissingImages(_ context.Context, pinnedReferences map[string]string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.failureLocked("missing_images", ""); err != nil {
		return nil, err
	}
	var missing []string
	for _, reference := range pinnedReferences {
		if r.missing[reference] {
			missing = append(missing, reference)
		}
	}
	sort.Strings(missing)
	return missing, nil
}

func (r *scenarioContainerRuntime) pull(ctx context.Context, process *scenarioProcess, pinnedReference string, reportStatus func(string)) error {
	r.mu.Lock()
	r.pulls = append(r.pulls, pinnedReference)
	r.mu.Unlock()
	if err := r.holds.waitCall(ctx, "pull", ""); err != nil {
		return err
	}
	if err := process.check(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.failureLocked("pull", ""); err != nil {
		return err
	}
	reportStatus("Pulling " + pinnedReference)
	delete(r.missing, pinnedReference)
	return nil
}

func (r *scenarioContainerRuntime) InspectPortAllocations(_ context.Context, runtime *ContainerRuntime) (map[string][]PortAllocationBoundary, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	allocations := map[string][]PortAllocationBoundary{}
	for _, record := range runtime.Containers {
		if container, ok := r.containersByID[record.ContainerID]; ok {
			allocations[record.ContainerName] = slices.Clone(container.ports)
		}
	}
	return allocations, nil
}

func (r *scenarioContainerRuntime) ReadContainerLogs(_ context.Context, containerID string, sinceUnixNanoseconds int64) ([]containers.LogLine, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	container, ok := r.containersByID[containerID]
	if !ok {
		return nil, nil
	}
	var lines []containers.LogLine
	for _, write := range container.logs {
		if write.writtenAtUnixNanoseconds < sinceUnixNanoseconds {
			continue
		}
		for line := range strings.SplitSeq(strings.TrimSuffix(write.text, "\n"), "\n") {
			if line != "" {
				lines = append(lines, containers.LogLine{Stream: write.stream, Text: line})
			}
		}
	}
	return lines, nil
}

func (r *scenarioContainerRuntime) ContainerEvents(context.Context, string, time.Time, time.Time) ([]containers.RuntimeEvent, error) {
	return nil, nil
}

func (r *scenarioContainerRuntime) ReadContainerLogTail(ctx context.Context, containerID string, lineCount int) ([]containers.LogLine, error) {
	lines, err := r.ReadContainerLogs(ctx, containerID, 0)
	if err != nil {
		return nil, err
	}
	return lines[max(0, len(lines)-lineCount):], nil
}

// ListOwnedContainers answers the way Docker's list endpoint does: every
// container (running or not) with this node's labels, its State the list
// endpoint's own lowercase word.
func (r *scenarioContainerRuntime) ListOwnedContainers(context.Context) ([]containers.OwnedContainer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := slices.Sorted(maps.Keys(r.containersByID))
	entries := make([]containers.OwnedContainer, 0, len(ids))
	for _, id := range ids {
		container := r.containersByID[id]
		entries = append(entries, containers.OwnedContainer{
			ContainerID:               id,
			InferenceServiceReplicaID: container.replicaID,
			ContainerName:             container.name,
			SpecFingerprint:           container.fingerprint,
			Running:                   strings.ToLower(strings.TrimPrefix(container.state, scenarioContainerStatePrefix)) == "running",
		})
	}
	return entries, nil
}

func (r *scenarioContainerRuntime) ListOwnedNetworks(context.Context) ([]containers.OwnedNetwork, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := slices.Sorted(maps.Keys(r.replicaByNetwork))
	entries := make([]containers.OwnedNetwork, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, containers.OwnedNetwork{
			NetworkID:                 id,
			InferenceServiceReplicaID: r.replicaByNetwork[id],
		})
	}
	return entries, nil
}

// ---------------------------------------------------------------------------
// The engine runtime: the node's engine processes as the scenarios see
// them, in the Docker fake's own style. The registry of the engines the
// node answers for sits here, with the fake adapters behind them; the
// processes are the node's, not the lifecycle manager's — a fake engine was
// spawned in its own process group, so it survives a restart of the
// lifecycle manager (as a real one does), and the new process's startup
// sweep adopts it by its recorded identity. The executor the reconciler's
// factory builds is one handle onto this table: the same style the
// engines.Executor keeps, one handle per replica per process, adopted or
// launched.

// scenarioEngineProcess is one engine process on the node: its identity
// (the pid and the start ticks beside it, what a restart adoption
// re-attaches by), its state, its standard error tail (the newest bytes of
// what it wrote, what the exit diagnostics cite), whether it survives the
// graceful stop, and its captured output.
type scenarioEngineProcess struct {
	pid                 int
	startTicks          int64
	running             bool
	exitCode            *int
	stderrTail          string
	ignoresGracefulStop bool
	output              *engines.OutputCapture
}

// kill ends the process — its state and its output (the capture ends, so
// every follower learns the output ended). The engine runtime's mutex is
// held: the caller clears the process's port with the same hold.
func (p *scenarioEngineProcess) kill(exitCode int32) {
	p.running = false
	code := int(exitCode)
	p.exitCode = &code
	if p.output != nil {
		p.output.End()
	}
}

// endLocked ends a running process and frees its port. The engine runtime's
// mutex is held.
func (r *scenarioEngineRuntime) endLocked(process *scenarioEngineProcess, pid int, port uint32, exitCode int32) {
	process.kill(exitCode)
	delete(r.portOwners, int(port))
	delete(r.portByPID, pid)
}

type scenarioEngineRuntime struct {
	holds    *scenarioHolds
	failures *scenarioContainerRuntime
	store    *scenarioReplicaStore
	mu       sync.Mutex
	// minted counts every process identity this runtime has minted (a
	// launch, or the stranger a reused pid lands on): the Nth carries pid
	// 6000000+N and start ticks 100*N.
	minted int
	// offered is the engine registry: the engines this node answers for,
	// by contract engine name.
	offered map[string]bool
	// processes is the node's process table, by pid: engines and the
	// strangers that inherited their pids alike.
	processes map[int]*scenarioEngineProcess
	// replicaOf names the replica a pid's process serves; empty for a
	// stranger that inherited the pid after the engine died.
	replicaOf map[int]string
	// pidByReplica is the replica's engine process, recorded at the
	// launch and re-recorded at a restart adoption.
	pidByReplica map[string]int
	// calls are the engine runtime calls per replica, in order: the
	// launch record with its arguments and port, the stop with its grace.
	calls map[string][]string
	// portOwners maps an engine's assigned port to its probe owner
	// ("<replica>/engine"), so a health probe of that port answers for
	// the engine process.
	portOwners map[int]string
	// portByPID maps a running engine process to the port it listens on,
	// so a kill can free it.
	portByPID map[int]uint32
}

// newScenarioEngineRuntime builds the node's engine registry: the engines
// named, or every registered direct-process engine when none is (which is
// what a real node's registry holds).
func newScenarioEngineRuntime(enginesOffered []string) *scenarioEngineRuntime {
	if len(enginesOffered) == 0 {
		enginesOffered = engines.RegisteredEngines()
	}
	offered := make(map[string]bool, len(enginesOffered))
	for _, engine := range enginesOffered {
		offered[engine] = true
	}
	return &scenarioEngineRuntime{
		offered:      offered,
		processes:    map[int]*scenarioEngineProcess{},
		replicaOf:    map[int]string{},
		pidByReplica: map[string]int{},
		calls:        map[string][]string{},
		portOwners:   map[int]string{},
		portByPID:    map[int]uint32{},
	}
}

// setEngines is the node-level engine registry step: from now on the node
// answers for exactly these engines.
func (r *scenarioEngineRuntime) setEngines(names []string) {
	offered := make(map[string]bool, len(names))
	for _, name := range names {
		offered[name] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.offered = offered
}

// callsOf returns the engine runtime calls recorded for one replica.
func (r *scenarioEngineRuntime) callsOf(replicaID string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls[replicaID])
}

func (r *scenarioEngineRuntime) recordCallLocked(replicaID, call string) {
	r.calls[replicaID] = append(r.calls[replicaID], call)
}

// portOwner names the probe owner of an engine's assigned port.
func (r *scenarioEngineRuntime) portOwner(port int) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	owner, ok := r.portOwners[port]
	return owner, ok
}

// setState is the set_engine step: what the replica's engine process
// reports from now on. A process that ended cannot run again; a new launch
// starts a new process with a new identity.
func (r *scenarioEngineRuntime) setState(t *testing.T, change scenarioEngineState) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	pid, ok := r.pidByReplica[change.Replica]
	if !ok {
		t.Fatalf("replica %q runs no engine process", change.Replica)
	}
	process, ok := r.processes[pid]
	if !ok || r.replicaOf[pid] != change.Replica {
		t.Fatalf("replica %q runs no engine process (its recorded pid %d names no engine of its)", change.Replica, pid)
	}
	switch change.State {
	case "RUNNING":
		if !process.running {
			t.Fatalf("the engine process %d of replica %q has exited; a process that ended cannot run again (a new launch starts a new process)", pid, change.Replica)
		}
		if change.IgnoresGracefulStop != nil {
			process.ignoresGracefulStop = *change.IgnoresGracefulStop
		}
	case "EXITED":
		// The engine's last standard error write lands in its captured
		// output and its standard error tail before the process and its
		// capture end, exactly as a real engine's last write does.
		publishEngineOutput(process, change.Stderr)
		writeEngineStderr(process, change.Stderr)
		if process.running {
			r.endLocked(process, pid, r.portByPID[pid], change.ExitCode)
		} else {
			code := int(change.ExitCode)
			process.exitCode = &code
		}
	default:
		t.Fatalf("unknown engine process state %q (RUNNING or EXITED)", change.State)
	}
}

// publishEngineOutput publishes what the engine process wrote to its
// captured output: each line cut at the line bound, exactly as the engines
// package's own writer cuts a real engine's stream before its capture keeps
// it. The engine runtime's mutex is held.
func publishEngineOutput(process *scenarioEngineProcess, text string) {
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
		if line == "" {
			continue
		}
		for len(line) > scenarioEngineLineBound {
			process.output.Publish(line[:scenarioEngineLineBound])
			line = line[scenarioEngineLineBound:]
		}
		process.output.Publish(line)
	}
}

// writeEngineStderr appends what the engine process wrote to its standard
// error tail, keeping the newest bytes the exit diagnostics cite (the
// engines executor's own output limit, the same bound a real engine's
// diagnostics keep). The engine runtime's mutex is held.
func writeEngineStderr(process *scenarioEngineProcess, text string) {
	process.stderrTail += text
	if limit := scenarioEngineStderrLimit; limit > 0 && len(process.stderrTail) > limit {
		process.stderrTail = process.stderrTail[len(process.stderrTail)-limit:]
	}
}

// appendOutput is the append_engine_output step: the engine process writes
// text to its captured output, which a console log follow reads, and —
// because the vocabulary's one stream is the standard error the exit
// diagnostics cite — to its standard error tail, exactly as its own
// readers capture a real engine's writes.
func (r *scenarioEngineRuntime) appendOutput(t *testing.T, output scenarioEngineOutput) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	pid, ok := r.pidByReplica[output.Replica]
	if !ok {
		t.Fatalf("replica %q runs no engine process", output.Replica)
	}
	process, ok := r.processes[pid]
	if !ok || process.output == nil {
		t.Fatalf("the engine process %d of replica %q captures no output", pid, output.Replica)
	}
	if !process.running {
		t.Fatalf("the engine process %d of replica %q has exited; a process that ended writes no output", pid, output.Replica)
	}
	publishEngineOutput(process, output.Text)
	writeEngineStderr(process, output.Text)
}

// reusePID is the reuse_engine_pid step: the replica's engine died and the
// kernel handed its pid to a different process, which is alive carrying a
// different start identity — the shape the restart adoption's identity
// gate refuses, because the engine this row recorded did not survive.
func (r *scenarioEngineRuntime) reusePID(t *testing.T, reuse scenarioEngineReuse) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	pid, ok := r.pidByReplica[reuse.Replica]
	if !ok {
		t.Fatalf("replica %q runs no engine process", reuse.Replica)
	}
	process, ok := r.processes[pid]
	if !ok || !process.running {
		t.Fatalf("the engine process %d of replica %q is not running; the kernel reuses a pid after its process died", pid, reuse.Replica)
	}
	r.endLocked(process, pid, r.portByPID[pid], 137)
	// The stranger: the same pid, a different identity, nobody's engine.
	r.minted++
	stranger := &scenarioEngineProcess{
		pid:        pid,
		startTicks: int64(r.minted * scenarioEngineTicksPerMint),
		running:    true,
		output:     engines.NewOutputCapture(),
	}
	r.processes[pid] = stranger
	r.replicaOf[pid] = ""
	delete(r.pidByReplica, reuse.Replica)
}

// newExecutor builds one handle onto the node's engine processes: the
// engine the factory was asked for, over this process's view of the node.
// The handle binds its replica at its launch (the marker the runner adds
// to the spec's environment, the one identity the boundary carries) or at
// its adoption (the row that named the pid).
func (r *scenarioEngineRuntime) newExecutor(process *scenarioProcess, engine string) engineExecutor {
	return &scenarioEngineExecutor{engines: r, process: process, engine: engine}
}

// scenarioEngineExecutor is one engine-process handle, the fake the
// reconciler's factory builds per replica: the engines.Executor's own
// shape, scripted by the scenario's steps.
type scenarioEngineExecutor struct {
	engines *scenarioEngineRuntime
	process *scenarioProcess
	engine  string
	// replica, pid, and startTicks bind at the launch or the adoption;
	// until then the handle answers as an executor without a process.
	replica    string
	pid        int
	startTicks int64
	adopted    bool
	// launchRecord is the launch the handle served, rendered for the
	// engine call record; empty until a launch bound it.
	launchRecord string
}

// bindLocked binds the handle to its replica's process. Called with the
// engine runtime's mutex held.
func (e *scenarioEngineExecutor) bindLocked(replicaID string, pid int, startTicks int64, adopted bool) {
	e.replica = replicaID
	e.pid = pid
	e.startTicks = startTicks
	e.adopted = adopted
	e.engines.pidByReplica[replicaID] = pid
}

// Launch starts the replica's engine process: the call is recorded (the
// port, the resolved model weight path, the spec's arguments, the GPUs)
// before anything can refuse it, then the hold, the process boundary, the
// injected failure, the registry's refusal, and the process itself.
func (e *scenarioEngineExecutor) Launch(
	ctx context.Context, specArgs []string, port uint32, modelWeightPath string, environment map[string]string, gpuUUIDs []string,
) error {
	replicaID, marked := environment[scenarioEngineReplicaMarker]
	if !marked {
		return fmt.Errorf("the scenario runner adds %q to every engine replica's spec; a launch without it is a defect in the runner", scenarioEngineReplicaMarker)
	}
	record := fmt.Sprintf("launch port=%d model=%s", port, modelWeightPath)
	if len(specArgs) > 0 {
		record += " args=" + strings.Join(specArgs, " ")
	}
	if len(gpuUUIDs) > 0 {
		record += " gpus=" + strings.Join(gpuUUIDs, ",")
	}
	e.engines.mu.Lock()
	e.engines.recordCallLocked(replicaID, record)
	e.engines.mu.Unlock()
	if err := e.engines.holds.waitCall(ctx, "launch", replicaID); err != nil {
		return err
	}
	if err := e.process.check(); err != nil {
		return err
	}
	e.engines.mu.Lock()
	defer e.engines.mu.Unlock()
	if err := e.engines.failures.injected("launch", replicaID); err != nil {
		return err
	}
	if !e.engines.offered[e.engine] {
		// The registry's refusal, the launch-time answer to "is this
		// engine one this node can start as a plain process": the
		// complete reason an operator needs — the engine asked for, the
		// engines this node offers, and the next step.
		return fmt.Errorf(
			"unsupported inference engine %q; the engines this node can start as plain node processes are %v. "+
				"Choose one of those engines, or deploy this service to an inference node that runs model containers",
			e.engine, engines.RegisteredEngines())
	}
	e.engines.minted++
	pid := scenarioFirstEnginePID + e.engines.minted
	process := &scenarioEngineProcess{
		pid:        pid,
		startTicks: int64(e.engines.minted * scenarioEngineTicksPerMint),
		running:    true,
		output:     engines.NewOutputCapture(),
	}
	e.engines.processes[pid] = process
	e.engines.replicaOf[pid] = replicaID
	e.bindLocked(replicaID, pid, process.startTicks, false)
	e.launchRecord = record
	e.engines.portOwners[int(port)] = replicaID + "/" + scenarioEngineProbeName
	e.engines.portByPID[pid] = port
	return nil
}

// Running reports the identified liveness of the bound process: a pid the
// kernel reused names a different process now, which is not this engine.
func (e *scenarioEngineExecutor) Running() bool {
	e.engines.mu.Lock()
	defer e.engines.mu.Unlock()
	process, ok := e.engines.processes[e.pid]
	return ok && process.running && process.startTicks == e.startTicks
}

func (e *scenarioEngineExecutor) ExitCode() *int {
	e.engines.mu.Lock()
	defer e.engines.mu.Unlock()
	if process, ok := e.engines.processes[e.pid]; ok && process.startTicks == e.startTicks {
		return process.exitCode
	}
	return nil
}

// Stderr is the engine's last standard error: the newest bytes of what it
// wrote, up to the output limit, what the exit diagnostics cite. The pipe
// this handle holds, never an adopted process's (this process holds no pipe
// to one).
func (e *scenarioEngineExecutor) Stderr() string {
	if e.adopted {
		return ""
	}
	e.engines.mu.Lock()
	defer e.engines.mu.Unlock()
	if process, ok := e.engines.processes[e.pid]; ok && process.startTicks == e.startTicks {
		return process.stderrTail
	}
	return ""
}

// FollowOutput returns the engine's captured output for a console log
// follow: the newest lines, then every later one. An adopted engine
// answers ErrOutputNotCaptured: this process holds no pipe to it.
func (e *scenarioEngineExecutor) RecentOutput() ([]engines.OutputLine, error) {
	return nil, engines.ErrOutputNotCaptured
}

func (e *scenarioEngineExecutor) FollowOutput(historyLineCount int) ([]string, *engines.OutputSubscription, error) {
	if e.adopted {
		return nil, nil, engines.ErrOutputNotCaptured
	}
	e.engines.mu.Lock()
	process, ok := e.engines.processes[e.pid]
	e.engines.mu.Unlock()
	if !ok || process.output == nil {
		return nil, nil, engines.ErrOutputNotCaptured
	}
	history, subscription := process.output.Subscribe(historyLineCount)
	return history, subscription, nil
}

func (e *scenarioEngineExecutor) CommandLine() string { return "scenario-engine" }

func (e *scenarioEngineExecutor) PID() int {
	e.engines.mu.Lock()
	defer e.engines.mu.Unlock()
	if process, ok := e.engines.processes[e.pid]; ok && process.running && process.startTicks == e.startTicks {
		return e.pid
	}
	return 0
}

func (e *scenarioEngineExecutor) StartTicks() int64 {
	e.engines.mu.Lock()
	defer e.engines.mu.Unlock()
	if process, ok := e.engines.processes[e.pid]; ok && process.running && process.startTicks == e.startTicks {
		return e.startTicks
	}
	return 0
}

// Stop terminates the engine process under the caller's grace: the call is
// recorded (the grace the reconciler handed it), then the hold, the
// process boundary, and the injected failure. An engine that honors the
// graceful stop ends at once; one that ignores it ends only after the
// grace has passed (the forced stop), and a stop whose wait the caller's
// cancellation cuts answers the cancellation — the SIGTERM stands, the
// forced stop never ran, and the caller classifies the rollback.
func (e *scenarioEngineExecutor) Stop(ctx context.Context, timeoutSeconds float64) error {
	e.engines.mu.Lock()
	replicaID := e.replica
	e.engines.recordCallLocked(replicaID, fmt.Sprintf("stop grace=%v", timeoutSeconds))
	e.engines.mu.Unlock()
	if err := e.engines.holds.waitCall(ctx, "stop", replicaID); err != nil {
		return err
	}
	if err := e.process.check(); err != nil {
		return err
	}
	e.engines.mu.Lock()
	if err := e.engines.failures.injected("stop", replicaID); err != nil {
		e.engines.mu.Unlock()
		return err
	}
	process, ok := e.engines.processes[e.pid]
	if !ok || !process.running {
		e.engines.mu.Unlock()
		return nil // already stopped
	}
	if process.startTicks != e.startTicks {
		pid, recorded, found := e.pid, e.startTicks, process.startTicks
		e.engines.mu.Unlock()
		return fmt.Errorf(
			"pid %d now names a different process than the engine recorded for this replica "+
				"(the recorded start identity is %d, the current one is %d): the kernel reused the pid "+
				"after the engine died, so a stop was refused before any signal",
			pid, recorded, found)
	}
	port := e.engines.portByPID[e.pid]
	ignoresGracefulStop := process.ignoresGracefulStop
	e.engines.mu.Unlock()
	if !ignoresGracefulStop {
		e.engines.mu.Lock()
		e.engines.endLocked(process, e.pid, port, 0)
		e.engines.mu.Unlock()
		return nil
	}
	// The engine survives the graceful stop: the forced stop comes only
	// after the grace, and the caller's cancellation before it is a
	// rollback (the graceful signal stands, the forced one never ran).
	timer := time.NewTimer(time.Duration(timeoutSeconds * float64(time.Second)))
	defer timer.Stop()
	select {
	case <-timer.C:
		e.engines.mu.Lock()
		e.engines.endLocked(process, e.pid, port, 137)
		e.engines.mu.Unlock()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Adopt re-attaches to a running engine process by its recorded identity,
// the restart adoption's gate: a live pid whose current start ticks equal
// the persisted ones adopts, and so does a live pid whose persisted ticks
// are 0 (existence only); a dead pid, and a live pid whose ticks differ
// from the persisted ones — a pid the kernel reused after the engine died
// — are both refused, because neither is this replica's engine. The handle
// names its replica either way (the row that drove the adoption named it),
// so its calls attribute to the replica; only a successful adoption binds
// the process.
func (e *scenarioEngineExecutor) Adopt(pid int, expectedStartTicks int64, _ string) error {
	e.engines.mu.Lock()
	defer e.engines.mu.Unlock()
	// The replica the row that drove this adoption names; an adoption
	// without one is a defect in the runner (the sweep adopts rows).
	replicaID := ""
	for candidate, rowPID := range e.engines.store.rowsSnapshotForAdoption() {
		if rowPID == pid {
			replicaID = candidate
			break
		}
	}
	e.replica = replicaID
	process, ok := e.engines.processes[pid]
	if !ok || !process.running {
		return fmt.Errorf("the engine process %d is not running: no such process", pid)
	}
	if expectedStartTicks != 0 && process.startTicks != expectedStartTicks {
		return fmt.Errorf(
			"pid %d now names a different process than the engine recorded for this replica "+
				"(the recorded start identity is %d, the current one is %d): the kernel reused the pid "+
				"after the engine died, so the engine did not survive the restart of the inference node's software",
			pid, expectedStartTicks, process.startTicks)
	}
	e.bindLocked(replicaID, pid, process.startTicks, true)
	return nil
}

// rowsSnapshotForAdoption is the store's rows as the adoption binding reads
// them: each replica's recorded engine pid, under the store's own lock.
func (s *scenarioReplicaStore) rowsSnapshotForAdoption() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	pids := make(map[string]int, len(s.rows))
	for replicaID, stored := range s.rows {
		pids[replicaID] = stored.enginePID
	}
	return pids
}

// ---------------------------------------------------------------------------
// The replica store: the rows the reconciler persists.

type scenarioStoredReplica struct {
	phase            string
	networkID        *string
	containers       map[string]int
	serviceID        string
	fingerprint      string
	revision         int64
	gpuUUIDs         []string
	ports            []state.PortAllocation
	enginePID        int
	engineStartTicks int64
}

func (r *scenarioStoredReplica) containerNames() []string {
	names := slices.Collect(maps.Keys(r.containers))
	sort.Slice(names, func(left, right int) bool { return r.containers[names[left]] < r.containers[names[right]] })
	return names
}

type scenarioReplicaStore struct {
	holds    *scenarioHolds
	failures *scenarioContainerRuntime
	mu       sync.Mutex
	rows     map[string]*scenarioStoredReplica
}

func (s *scenarioReplicaStore) snapshot(replicaID string) *scenarioStoredReplica {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[replicaID]
	if !ok {
		return nil
	}
	return &scenarioStoredReplica{
		phase: row.phase, networkID: row.networkID, containers: maps.Clone(row.containers),
		enginePID: row.enginePID, engineStartTicks: row.engineStartTicks,
	}
}

// write passes the gates every store write passes before its work. The
// caller's context first, the way the store's own ExecContext passes it: a
// caller that already cancelled is refused before any work begins, and one
// that cancelled while the write was held is refused when it proceeds (the
// context interrupts the query mid-flight). Then the hold — a write's work
// in flight; a store write is never given up halfway, so there is no
// give-up channel. Then the process boundary — a call the ended process
// had begun fails before it lands — and the injected failure.
func (s *scenarioReplicaStore) write(ctx context.Context, process *scenarioProcess, operation, replicaID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.holds.wait(nil, nil, operation, replicaID); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := process.check(); err != nil {
		return err
	}
	return s.failures.injected(operation, replicaID)
}

// upsertRow is the row's upsert: the PENDING row a revision writes before
// a transition starts, and a direct-process replica's engine row beside its
// runtime.
func (s *scenarioReplicaStore) upsertRow(ctx context.Context, process *scenarioProcess, row state.InferenceServiceReplicaRow) error {
	if err := s.write(ctx, process, "upsert_row", row.InferenceServiceReplicaID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.rows[row.InferenceServiceReplicaID]
	if !ok {
		stored = &scenarioStoredReplica{containers: map[string]int{}}
		s.rows[row.InferenceServiceReplicaID] = stored
	}
	stored.phase = row.Phase
	stored.serviceID = row.InferenceServiceID
	stored.fingerprint = row.SpecFingerprint
	stored.revision = row.DesiredStateRevision
	stored.gpuUUIDs = slices.Clone(row.GPUUUIDs)
	stored.enginePID = row.EnginePID
	stored.engineStartTicks = row.EngineStartTicks
	return nil
}

func (s *scenarioReplicaStore) updatePhase(ctx context.Context, process *scenarioProcess, replicaID, phase string) error {
	if err := s.write(ctx, process, "update_phase", replicaID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if stored, ok := s.rows[replicaID]; ok {
		stored.phase = phase
	}
	return nil
}

// deleteRow is the row's deletion at a removal's end.
func (s *scenarioReplicaStore) deleteRow(ctx context.Context, process *scenarioProcess, replicaID string) error {
	if err := s.write(ctx, process, "delete_row", replicaID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, replicaID)
	return nil
}

// setRuntime is the runtime rows' write: the network handle and the
// published ports of a started replica.
func (s *scenarioReplicaStore) setRuntime(ctx context.Context, process *scenarioProcess, replicaID string, networkID *string, ports []state.PortAllocation) error {
	if err := s.write(ctx, process, "set_runtime", replicaID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.rows[replicaID]
	if !ok {
		return &state.UnknownInferenceServiceReplicaError{
			InferenceServiceReplicaID: replicaID,
			Message:                   fmt.Sprintf("Cannot record the runtime of inference service replica %q: this inference node does not track it.", replicaID),
		}
	}
	stored.networkID = networkID
	stored.ports = slices.Clone(ports)
	return nil
}

func (s *scenarioReplicaStore) ListInferenceServiceReplicas(context.Context) ([]state.InferenceServiceReplicaRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := make([]state.InferenceServiceReplicaRow, 0, len(s.rows))
	for _, replicaID := range slices.Sorted(maps.Keys(s.rows)) {
		stored := s.rows[replicaID]
		rows = append(rows, state.InferenceServiceReplicaRow{
			InferenceServiceReplicaID: replicaID,
			InferenceServiceID:        stored.serviceID,
			SpecFingerprint:           stored.fingerprint,
			DesiredStateRevision:      stored.revision,
			GPUUUIDs:                  slices.Clone(stored.gpuUUIDs),
			PortAllocations:           slices.Clone(stored.ports),
			NetworkID:                 stored.networkID,
			EnginePID:                 stored.enginePID,
			EngineStartTicks:          stored.engineStartTicks,
			Phase:                     stored.phase,
		})
	}
	return rows, nil
}

func (s *scenarioReplicaStore) UpsertInferenceServiceReplicaContainer(_ context.Context, replicaID, containerName, _ string, startOrder int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.rows[replicaID]
	if !ok {
		return fmt.Errorf("could not upsert the container %q of inference service replica %q: the replica has no row", containerName, replicaID)
	}
	stored.containers[containerName] = startOrder
	return nil
}

func (s *scenarioReplicaStore) DeleteInferenceServiceReplicaContainer(_ context.Context, replicaID, containerName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stored, ok := s.rows[replicaID]; ok {
		delete(stored.containers, containerName)
	}
	return nil
}

func (s *scenarioReplicaStore) ListInferenceServiceReplicaContainers(_ context.Context, replicaID string) ([]state.InferenceServiceReplicaContainerRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.rows[replicaID]
	if !ok {
		return nil, nil
	}
	rows := make([]state.InferenceServiceReplicaContainerRow, 0, len(stored.containers))
	for _, name := range stored.containerNames() {
		rows = append(rows, state.InferenceServiceReplicaContainerRow{InferenceServiceReplicaID: replicaID, ContainerName: name, StartOrder: stored.containers[name]})
	}
	return rows, nil
}
