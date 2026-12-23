// The attribution join's host-process-tree pins: the live defect's exact
// scenario — a container replica whose VRAM holder is a CHILD of the
// container's init process (vLLM's VLLM::EngineCore under a python3
// parent), which the State.Pid-only join attributed as the init's 552 MiB
// while the multi-GiB sat in the residual — and the direct-process path's
// counterpart, an engine process whose device memory is held by the
// children it spawned. The tree walk itself is pinned in internal/containers
// (the fabricated /proc fixtures and the real kernel children files); these
// tests pin that the join consumes the whole tree and that the residual
// stays honest around it.
package reconciliation

import (
	"context"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/processgroup"
)

// directProcessTreeSpec is one direct-process replica on GPU-abc: the
// same GPU and drain policy the container stacking spec carries, with a
// llama-server engine whose health check the scripted probe answers.
func directProcessTreeSpec(replicaID string) *platformv1.InferenceServiceReplicaSpec {
	spec := gpuSpec()
	spec.InferenceServiceReplicaId = replicaID
	spec.Execution = &platformv1.InferenceServiceReplicaSpec_DirectProcess{
		DirectProcess: &platformv1.DirectProcessExecutionSpec{
			Engine: platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER,
			Args:   []string{"--model", "model-a"},
			HealthCheck: &platformv1.HealthCheckSpec{
				Probe: &platformv1.HealthCheckSpec_Http{
					Http: &platformv1.HttpHealthCheck{Path: "/health", Port: 8080},
				},
				Interval: durationpbSeconds(1),
				Timeout:  durationpbSeconds(1),
				Retries:  3,
			},
		},
	}
	return spec
}

// waitForPIDFile polls for a process id file a spawned shell writes:
// command.Start returns before the shell has forked anything, so the
// reader waits for the writer instead of racing it.
func waitForPIDFile(t *testing.T, path string) int {
	t.Helper()
	// The writer publishes the file by rename, so its presence means the
	// record is complete: a malformed record is the writer's defect, not a
	// read that came too early, and fails with what was read.
	var content []byte
	testwait.Eventually(t, func() bool {
		read, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		content = read
		return true
	}, "the spawned process id file "+path)
	processID, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil {
		t.Fatalf("the spawned process id file %s holds %q, not a process id: %v", path, content, err)
	}
	return processID
}

// realTreeEngineExecutor is a direct-process engine whose process really
// runs on this host and really spawns children — the shape the tree walk
// exists for: the engine process (the root) plus the runner children that
// hold the device memory, the way an ollama server's runners do. The
// children write their process ids where the test reads them.
type realTreeEngineExecutor struct {
	mu      sync.Mutex
	pidsDir string
	command *exec.Cmd
	stopped bool
}

func (e *realTreeEngineExecutor) Launch(
	ctx context.Context,
	specArgs []string,
	port uint32,
	modelWeightPath string,
	environment map[string]string,
	gpuUUIDs []string,
) error {
	publish := func(name string) string {
		final := filepath.Join(e.pidsDir, name)
		return "echo $! > " + final + ".tmp && mv " + final + ".tmp " + final
	}
	// Each process id is written to a temporary name and renamed into place:
	// a reader sees either no file or a complete record, never a partial one.
	script := "sleep 30 & " + publish("runner-1") + "; sleep 30 & " + publish("runner-2") + "; wait"
	//nolint:gosec,noctx // the test's own fixed script over /bin/sh; the engine tree deliberately outlives any launch context and is torn down by the process-group kill in Stop
	command := exec.Command("sh", "-c", script)
	command.SysProcAttr = processgroup.Attr()
	if err := command.Start(); err != nil {
		return err
	}
	e.mu.Lock()
	e.command = command
	e.stopped = false
	e.mu.Unlock()
	return nil
}

func (e *realTreeEngineExecutor) Running() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.command != nil && !e.stopped
}

func (e *realTreeEngineExecutor) ExitCode() *int {
	return nil // running, or already reaped by Stop
}

func (e *realTreeEngineExecutor) Stderr() string      { return "" }
func (e *realTreeEngineExecutor) CommandLine() string { return "engine-tree" }

func (e *realTreeEngineExecutor) RecentOutput() ([]engines.OutputLine, error) {
	return nil, engines.ErrOutputNotCaptured
}

func (e *realTreeEngineExecutor) FollowOutput(int) ([]string, *engines.OutputSubscription, error) {
	return nil, nil, engines.ErrOutputNotCaptured
}

func (e *realTreeEngineExecutor) StartTicks() int64 { return 0 }

func (e *realTreeEngineExecutor) PID() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.command == nil || e.command.Process == nil || e.stopped {
		return 0
	}
	return e.command.Process.Pid
}

func (e *realTreeEngineExecutor) Stop(context.Context, float64) error {
	e.mu.Lock()
	command := e.command
	e.stopped = true
	e.mu.Unlock()
	if command == nil || command.Process == nil {
		return nil
	}
	_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	return command.Wait()
}

// runnerPIDs reads the two spawned children's process ids.
func (e *realTreeEngineExecutor) runnerPIDs(t *testing.T) (int, int) {
	t.Helper()
	return waitForPIDFile(t, filepath.Join(e.pidsDir, "runner-1")),
		waitForPIDFile(t, filepath.Join(e.pidsDir, "runner-2"))
}

// TestGPUAttributionJoinsTheContainersWholeHostProcessTree is the live
// defect's exact scenario, pinned: a deployed replica's container init
// (State.Pid) spawned a python3 child and a VLLM::EngineCore child, and
// the engine core spawned a worker grandchild — the per-PID table names
// all of them plus a foreign process. The join must attribute the WHOLE
// tree's sum — the init's 552 MiB beside the engine core's multi-GiB and
// the grandchild's share — with the residual naming only the foreign
// memory; and with the tree withdrawn (the best-effort degradation to the
// root alone, which is what the State.Pid-only join did), the same table
// attributes only the init's 552 MiB and the missing GiB fall to the
// residual — the panel line the operator actually saw.
func TestGPUAttributionJoinsTheContainersWholeHostProcessTree(t *testing.T) {
	const (
		mib        = uint64(1024 * 1024)
		gib        = uint64(1024 * mib)
		initUsed   = 552 * mib                       // the container init's own context
		parentUsed = 128 * mib                       // the python3 child
		coreUsed   = uint64(6)*gib + uint64(512)*mib // the VLLM::EngineCore child, the real VRAM holder
		workerUsed = 64 * mib                        // the engine core's spawned worker, depth two
		foreign    = 300 * mib                       // a process this inference node did not start
	)
	hardware := &mutableHardwareSample{}
	processes := &mutableProcessSample{}
	executor := &fakeContainerExecutor{}
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:               testPlanStore,
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		HealthProbe:                   scriptedProbe(true, "200 OK"),
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                hardware.sample,
		GPUProcessSampler:             processes.sample,
	})

	spec := stackingSpec("live-replica")
	if err := reconciler.Reconcile(context.Background(), recoveryDesiredState(1, spec)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the replica to reach READY")

	// The live tree: the init (the fake's State.Pid) with its python3 and
	// engine-core children, the engine core itself holding a worker
	// grandchild.
	initPID := executor.pidOfContainerIndex(1)
	parentPID, corePID, workerPID := initPID+100, initPID+200, initPID+300
	executor.setHostProcessTree("container-1", []int{initPID, parentPID, corePID, workerPID})
	// The per-PID table the driver reported for the card, plus a foreign
	// process; the whole-GPU sample counts all of it.
	processes.set("GPU-abc", []GPUProcessUsage{
		{ProcessID: initPID, UsedMemoryBytes: usedBytesOf(int64(initUsed)),
			SMUtilizationPercent: utilizationOf(3), MemoryBandwidthUtilizationPercent: utilizationOf(1)},
		{ProcessID: parentPID, UsedMemoryBytes: usedBytesOf(int64(parentUsed))},
		{ProcessID: corePID, UsedMemoryBytes: usedBytesOf(int64(coreUsed)),
			SMUtilizationPercent: utilizationOf(62), MemoryBandwidthUtilizationPercent: utilizationOf(28)},
		{ProcessID: workerPID, UsedMemoryBytes: usedBytesOf(int64(workerUsed)),
			SMUtilizationPercent: utilizationOf(5), MemoryBandwidthUtilizationPercent: utilizationOf(2)},
		{ProcessID: 4242, UsedMemoryBytes: usedBytesOf(int64(foreign))},
	})
	wholeUsed := initUsed + parentUsed + coreUsed + workerUsed + foreign
	hardware.setUsed(wholeUsed)

	observation := reconciler.ObserveDetailed()
	if len(observation.Replicas) != 1 || len(observation.Replicas[0].GPUAllocations) != 1 {
		t.Fatalf("the observation = %+v, want one replica with one GPU allocation", observation.Replicas)
	}
	allocation := observation.Replicas[0].GPUAllocations[0]
	wantAttributed := initUsed + parentUsed + coreUsed + workerUsed
	if allocation.VRAMUsedBytes != wantAttributed {
		t.Fatalf("the attributed used = %d, want the whole tree's %d (init %d + parent %d + engine core %d + worker %d)",
			allocation.VRAMUsedBytes, wantAttributed, initUsed, parentUsed, coreUsed, workerUsed)
	}
	if allocation.VRAMUsedByOtherProcessesBytes != foreign {
		t.Fatalf("the residual = %d, want the honest other %d", allocation.VRAMUsedByOtherProcessesBytes, foreign)
	}
	// The utilization samples sum over the replica's distinct processes:
	// 3 + 62 + 5 = 70 SM, 1 + 28 + 2 = 31 memory bandwidth.
	if allocation.SMUtilizationPercent != 70 || allocation.MemoryBandwidthUtilizationPercent != 31 {
		t.Fatalf("the attributed utilization = %v/%v, want 70/31 over the tree's processes",
			allocation.SMUtilizationPercent, allocation.MemoryBandwidthUtilizationPercent)
	}

	// The tree withdrawn — the best-effort degradation to the root alone,
	// which is exactly what the State.Pid-only join attributed: the init's
	// 552 MiB, and the missing GiB in the residual.
	executor.setHostProcessTree("container-1", nil)
	observation = reconciler.ObserveDetailed()
	allocation = observation.Replicas[0].GPUAllocations[0]
	if allocation.VRAMUsedBytes != initUsed {
		t.Fatalf("the root-only attributed used = %d, want the init's %d (the live defect's shape)",
			allocation.VRAMUsedBytes, initUsed)
	}
	if allocation.VRAMUsedByOtherProcessesBytes != wholeUsed-initUsed {
		t.Fatalf("the root-only residual = %d, want the missing %d in the residual",
			allocation.VRAMUsedByOtherProcessesBytes, wholeUsed-initUsed)
	}
}

// TestDirectProcessAttributionJoinsTheEngineProcessTree is the
// direct-process path's counterpart: an engine process that spawned
// runner children — the children hold the device memory — is attributed
// through its whole host process tree, the same unit its stop signals as
// one process group, mirroring the container path's tree. The engine
// process really runs and really spawns the children here, so the walk
// reads the real kernel children files; the per-PID table names the
// engine and both runners.
func TestDirectProcessAttributionJoinsTheEngineProcessTree(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("this integration test reads Linux kernel /proc children files; the fixture-based join tests run on every platform")
	}
	const (
		mib     = uint64(1024 * 1024)
		gib     = uint64(1024 * mib)
		ownUsed = 552 * mib // the engine process's own context
		runOne  = uint64(4) * gib
		runTwo  = uint64(2)*gib + uint64(512)*mib
		foreign = 300 * mib
	)
	hardware := &mutableHardwareSample{}
	processes := &mutableProcessSample{}
	engine := &realTreeEngineExecutor{pidsDir: t.TempDir()}
	t.Cleanup(func() { _ = engine.Stop(context.Background(), 0) })
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/mw" },
		NewExecutor: func(provider engines.EngineProvider, logger *slog.Logger) engineExecutor {
			return engine
		},
		HealthProbe:                   scriptedProbe(true, "200 OK"),
		TransitionPollIntervalSeconds: 0.01,
		HardwareSample:                hardware.sample,
		GPUProcessSampler:             processes.sample,
	})

	spec := directProcessTreeSpec("direct-tree-replica")
	if err := reconciler.Reconcile(context.Background(), recoveryDesiredState(1, spec)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the direct-process replica to reach READY")

	enginePID := engine.PID()
	runnerOne, runnerTwo := engine.runnerPIDs(t)
	processes.set("GPU-abc", []GPUProcessUsage{
		{ProcessID: enginePID, UsedMemoryBytes: usedBytesOf(int64(ownUsed)),
			SMUtilizationPercent: utilizationOf(3), MemoryBandwidthUtilizationPercent: utilizationOf(1)},
		{ProcessID: runnerOne, UsedMemoryBytes: usedBytesOf(int64(runOne)),
			SMUtilizationPercent: utilizationOf(40), MemoryBandwidthUtilizationPercent: utilizationOf(18)},
		{ProcessID: runnerTwo, UsedMemoryBytes: usedBytesOf(int64(runTwo)),
			SMUtilizationPercent: utilizationOf(22), MemoryBandwidthUtilizationPercent: utilizationOf(10)},
		{ProcessID: 4242, UsedMemoryBytes: usedBytesOf(int64(foreign))},
	})
	wholeUsed := ownUsed + runOne + runTwo + foreign
	hardware.setUsed(wholeUsed)

	observation := reconciler.ObserveDetailed()
	if len(observation.Replicas) != 1 || len(observation.Replicas[0].GPUAllocations) != 1 {
		t.Fatalf("the observation = %+v, want one replica with one GPU allocation", observation.Replicas)
	}
	allocation := observation.Replicas[0].GPUAllocations[0]
	wantAttributed := ownUsed + runOne + runTwo
	if allocation.VRAMUsedBytes != wantAttributed {
		t.Fatalf("the attributed used = %d, want the engine tree's %d (engine %d + runners %d/%d)",
			allocation.VRAMUsedBytes, wantAttributed, ownUsed, runOne, runTwo)
	}
	if allocation.VRAMUsedByOtherProcessesBytes != foreign {
		t.Fatalf("the residual = %d, want the honest other %d", allocation.VRAMUsedByOtherProcessesBytes, foreign)
	}
	if allocation.SMUtilizationPercent != 65 || allocation.MemoryBandwidthUtilizationPercent != 29 {
		t.Fatalf("the attributed utilization = %v/%v, want 65/29 over the engine tree's processes",
			allocation.SMUtilizationPercent, allocation.MemoryBandwidthUtilizationPercent)
	}

	// The metrics path reads the same join: one share per engine-tree
	// process the table named, each carrying its own bytes.
	snapshot := reconciler.GetReplicaGPUAttribution()
	shareBytesByPID := map[int]uint64{}
	for _, share := range snapshot.ProcessShares {
		if share.InferenceServiceReplicaID != "direct-tree-replica" || share.GPUUUID != "GPU-abc" {
			t.Fatalf("a share for another replica or GPU = %+v", share)
		}
		shareBytesByPID[share.ProcessID] += share.UsedMemoryBytes
	}
	if len(shareBytesByPID) != 3 ||
		shareBytesByPID[enginePID] != ownUsed ||
		shareBytesByPID[runnerOne] != runOne ||
		shareBytesByPID[runnerTwo] != runTwo {
		t.Fatalf("the engine tree's per-process shares = %+v, want one share each for %d/%d/%d",
			shareBytesByPID, enginePID, runnerOne, runnerTwo)
	}
	if len(snapshot.OtherProcessesMemory) != 1 ||
		snapshot.OtherProcessesMemory[0].VRAMUsedByOtherProcessesBytes != foreign {
		t.Fatalf("the snapshot's residual = %+v, want the foreign %d on GPU-abc",
			snapshot.OtherProcessesMemory, foreign)
	}
}
