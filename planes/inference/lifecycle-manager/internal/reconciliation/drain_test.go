package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

const gib = int64(1024 * 1024 * 1024)

func drainTestPolicy() gpuDrainPolicy {
	return gpuDrainPolicy{
		MaximumUsedVRAMBytes: 1024,
		StableForSeconds:     2,
		TimeoutSeconds:       10,
		PollIntervalSeconds:  1,
	}
}

// drainTestInputs assembles the drain's inputs for one released-GPU set,
// samplers, and reporting seams, so each test names only what it varies.
// The requested UUIDs are exactly the released ones: a GPU no predecessor
// held is not among them unless the test adds it.
func drainTestInputs(
	released map[string]bool,
	sampler gpuMemorySampler,
	processSampler GPUProcessSampler,
	survivors map[int]bool,
	clock *scriptedReplicaClock,
	reported *[]string,
) drainInputs {
	return drainInputs{
		InferenceServiceReplicaID: "replica-1",
		GPUUUIDs:                  releasedGPUUUIDsForTest(released),
		Policy:                    drainTestPolicy(),
		PreviouslyHeld:            released,
		SurvivorProcessIDs:        survivors,
		Sampler:                   sampler,
		ProcessSampler:            processSampler,
		Clock:                     clock,
		ReportStatus: func(message string) {
			if reported != nil {
				*reported = append(*reported, message)
			}
		},
	}
}

// drainTestInputsForGPUUUIDs is drainTestInputs for an explicit request
// list, for the tests whose request names GPUs beyond the released ones.
func drainTestInputsForGPUUUIDs(
	gpuUUIDs []string,
	released map[string]bool,
	sampler gpuMemorySampler,
	clock *scriptedReplicaClock,
) drainInputs {
	inputs := drainTestInputs(released, sampler, nil, nil, clock, nil)
	inputs.GPUUUIDs = gpuUUIDs
	return inputs
}

func releasedGPUUUIDsForTest(released map[string]bool) []string {
	uuids := make([]string, 0, len(released))
	for gpuUUID := range released {
		uuids = append(uuids, gpuUUID)
	}
	sort.Strings(uuids)
	return uuids
}

// wholeGPUSampler answers one fixed used-bytes map.
func wholeGPUSampler(used map[string]int64) gpuMemorySampler {
	return func(ctx context.Context) (map[string]int64, error) {
		return used, nil
	}
}

// processTableSampler answers one fixed per-PID table.
func processTableSampler(processes map[string][]GPUProcessUsage) GPUProcessSampler {
	return func(ctx context.Context) (map[string][]GPUProcessUsage, error) {
		return processes, nil
	}
}

func usedBytesOf(value int64) *uint64 {
	bytes := uint64(value) //nolint:gosec // a test fixture's byte count
	return &bytes
}

func utilizationOf(value float64) *float64 {
	return &value
}

func TestDrainGPUsReturnsImmediatelyWithoutGPUs(t *testing.T) {
	called := false
	sampler := func(ctx context.Context) (map[string]int64, error) {
		called = true
		return map[string]int64{}, nil
	}
	if err := drainGPUs(context.Background(),
		drainTestInputs(map[string]bool{}, sampler, nil, nil, &scriptedReplicaClock{}, nil)); err != nil {
		t.Fatalf("drainGPUs() = %v, want nil with no GPUs", err)
	}
	if called {
		t.Fatal("the sampler was called although no GPU was requested")
	}
}

// TestDrainGPUsDoesNotWaitOnGPUsNoPredecessorHeld is the drain's rule under
// stacking: a GPU no predecessor of this replica released is not waited on
// at all, however much memory other processes — a surviving co-tenant
// replica or a foreign process — hold on it. The admission rule's
// live-free check already measured that memory against the ask; a busy card
// is a room-mate under stacking, not an obstacle.
func TestDrainGPUsDoesNotWaitOnGPUsNoPredecessorHeld(t *testing.T) {
	called := false
	sampler := func(ctx context.Context) (map[string]int64, error) {
		called = true
		return map[string]int64{"GPU-abc": 10 * gib}, nil
	}
	clock := &scriptedReplicaClock{}
	if err := drainGPUs(context.Background(),
		drainTestInputs(map[string]bool{}, sampler, nil, nil, clock, nil)); err != nil {
		t.Fatalf("drainGPUs() = %v, want nil (nothing to drain)", err)
	}
	if called {
		t.Fatal("the sampler was called although no GPU was released")
	}
	if len(clock.sleeps) != 0 {
		t.Fatalf("sleeps = %v, want none", clock.sleeps)
	}
}

// TestDrainGPUsWaitsOnlyOnTheReleasedGPUsOfAMixedRequest: a request naming
// a released GPU and a co-tenant's GPU drains only the released one.
func TestDrainGPUsWaitsOnlyOnTheReleasedGPUsOfAMixedRequest(t *testing.T) {
	sampler := wholeGPUSampler(map[string]int64{"GPU-tenant": 5 * gib, "GPU-released": 5 * gib})
	err := drainGPUs(context.Background(), drainTestInputsForGPUUUIDs(
		[]string{"GPU-tenant", "GPU-released"},
		map[string]bool{"GPU-released": true}, sampler, &scriptedReplicaClock{}))
	var expired *replicaReconciliationError
	ok := errors.As(err, &expired)
	if !ok || expired.Code != drainTimeoutCode {
		t.Fatalf("error = %+v, want the drain-timeout code for the released GPU", err)
	}
	if _, tenantHeld := expired.Context["vram_used_bytes.GPU-tenant"]; tenantHeld {
		t.Fatalf("context = %v, want only the released GPU's measurement", expired.Context)
	}
	if _, releasedMeasured := expired.Context["vram_used_bytes.GPU-released"]; !releasedMeasured {
		t.Fatalf("context = %v, want the released GPU's measurement", expired.Context)
	}
}

// TestDrainGPUsSparesTheSurvivorsShare is the per-PID rule: a released GPU
// a surviving co-tenant shares is drained when everything EXCEPT the
// survivor's processes is at or below the threshold — the co-tenant's
// memory is a legitimate room-mate, not the predecessor's release the
// drain waits for. Without the survivor set the same card never drains.
func TestDrainGPUsSparesTheSurvivorsShare(t *testing.T) {
	processes := map[string][]GPUProcessUsage{
		"GPU-abc": {
			{ProcessID: 101, UsedMemoryBytes: usedBytesOf(7 * 1024 * 1024 * 1024)}, // the surviving co-tenant
			{ProcessID: 202, UsedMemoryBytes: usedBytesOf(512)},                    // the predecessor's remnant
		},
	}
	wholeGPU := map[string]int64{"GPU-abc": 7*gib + 512}
	survivors := map[int]bool{101: true}
	var reported []string
	clock := &scriptedReplicaClock{}
	if err := drainGPUs(context.Background(), drainTestInputs(
		map[string]bool{"GPU-abc": true}, wholeGPUSampler(wholeGPU),
		processTableSampler(processes), survivors, clock, &reported)); err != nil {
		t.Fatalf("drainGPUs() = %v, want nil (the survivor's share is spared)", err)
	}
	if len(reported) == 0 {
		t.Fatal("no status line was reported")
	}
	if !strings.Contains(reported[len(reported)-1], "GPU GPU-abc: 0.0 GiB used by other processes, need <= 0.0 GiB") {
		t.Fatalf("reported = %v, want the other-processes line", reported)
	}

	// Without the survivor set nothing is spared: the co-tenant's share
	// counts as other processes' and the drain times out naming it.
	err := drainGPUs(context.Background(), drainTestInputs(
		map[string]bool{"GPU-abc": true}, wholeGPUSampler(wholeGPU),
		processTableSampler(processes), nil, &scriptedReplicaClock{}, &reported))
	var expired *replicaReconciliationError
	if !errors.As(err, &expired) || expired.Code != drainTimeoutCode {
		t.Fatalf("error = %+v, want the drain-timeout code", err)
	}
	if !strings.Contains(expired.Message, "GPU GPU-abc: 7.0 GiB used by other processes, need <= 0.0 GiB") {
		t.Fatalf("message = %q, want the nothing-spared line", expired.Message)
	}
}

// TestDrainGPUsTimesOutWhenOtherProcessesExceedTheThreshold: a foreign
// holder beside the survivor keeps the released GPU over the threshold
// through the timeout, and the reason carries the other-processes bytes —
// the memory the drain actually waits for.
func TestDrainGPUsTimesOutWhenOtherProcessesExceedTheThreshold(t *testing.T) {
	processes := map[string][]GPUProcessUsage{
		"GPU-abc": {
			{ProcessID: 101, UsedMemoryBytes: usedBytesOf(7 * 1024 * 1024 * 1024)}, // the surviving co-tenant
			{ProcessID: 303, UsedMemoryBytes: usedBytesOf(5 * gib)},                // a foreign process
		},
	}
	var reported []string
	err := drainGPUs(context.Background(), drainTestInputs(
		map[string]bool{"GPU-abc": true},
		wholeGPUSampler(map[string]int64{"GPU-abc": 12 * gib}),
		processTableSampler(processes), map[int]bool{101: true},
		&scriptedReplicaClock{}, &reported))
	var expired *replicaReconciliationError
	ok := errors.As(err, &expired)
	if !ok || expired.Code != drainTimeoutCode {
		t.Fatalf("error = %+v, want the drain-timeout code", err)
	}
	if !strings.Contains(expired.Message, "GPU GPU-abc: 5.0 GiB used by other processes, need <= 0.0 GiB") {
		t.Fatalf("message = %q, want the other-processes last-measurement line", expired.Message)
	}
	if expired.Context["vram_used_bytes.GPU-abc"] != fmt.Sprintf("%d", 5*gib) {
		t.Fatalf("context = %v, want the other-processes bytes", expired.Context)
	}
	if len(reported) == 0 || !strings.Contains(reported[0], "5.0 GiB used by other processes") {
		t.Fatalf("reported = %v, want the other-processes status line", reported)
	}
}

// TestDrainGPUsFallsBackToTheWholeGPURuleWhenTheProcessTableFails: a
// failing per-PID sampler is a fallback, not a failure — the whole-GPU
// reading still drains, and the reason is logged once through the warn
// seam.
func TestDrainGPUsFallsBackToTheWholeGPURuleWhenTheProcessTableFails(t *testing.T) {
	failing := func(ctx context.Context) (map[string][]GPUProcessUsage, error) {
		return nil, errors.New("NVML is gone")
	}
	var warnings []string
	inputs := drainTestInputs(map[string]bool{"GPU-abc": true},
		wholeGPUSampler(map[string]int64{"GPU-abc": 0}), failing, nil,
		&scriptedReplicaClock{}, nil)
	inputs.LogWarn = func(message string, keys ...any) {
		warnings = append(warnings, message+" "+fmt.Sprint(keys...))
	}
	if err := drainGPUs(context.Background(), inputs); err != nil {
		t.Fatalf("drainGPUs() = %v, want nil (the fallback still drains)", err)
	}
	if len(warnings) == 0 || !strings.Contains(warnings[0], "falls back to the whole-GPU reading") {
		t.Fatalf("warnings = %v, want the fallback reason logged", warnings)
	}
	if !strings.Contains(warnings[0], "NVML is gone") {
		t.Fatalf("warnings = %v, want the complete sampler reason kept", warnings)
	}
}

// TestDrainGPUsSparesNothingWithoutATable: with no per-PID table for the
// GPU at all, the whole-GPU reading is compared — no process is spared.
func TestDrainGPUsSparesNothingWithoutATable(t *testing.T) {
	var reported []string
	err := drainGPUs(context.Background(), drainTestInputs(
		map[string]bool{"GPU-abc": true},
		wholeGPUSampler(map[string]int64{"GPU-abc": 5 * gib}),
		processTableSampler(map[string][]GPUProcessUsage{"GPU-other": {}}),
		map[int]bool{101: true}, &scriptedReplicaClock{}, &reported))
	var expired *replicaReconciliationError
	ok := errors.As(err, &expired)
	if !ok || expired.Code != drainTimeoutCode {
		t.Fatalf("error = %+v, want the drain-timeout code", err)
	}
	if !strings.Contains(expired.Message, "GPU GPU-abc: 5.0 GiB used, need <= 0.0 GiB") {
		t.Fatalf("message = %q, want the whole-GPU line", expired.Message)
	}
}

func TestDrainGPUsReleasedUnmeasuredCountsAsBusy(t *testing.T) {
	// "The node reports what it measured, never an assumption that an
	// unmeasured GPU is free": a released GPU with no sample never goes
	// stable, so the drain times out.
	var reported []string
	err := drainGPUs(context.Background(), drainTestInputs(
		map[string]bool{"GPU-abc": true}, wholeGPUSampler(map[string]int64{}), nil, nil,
		&scriptedReplicaClock{}, &reported))
	if err == nil {
		t.Fatal("an unmeasured released GPU drained successfully")
	}
	var expired *replicaReconciliationError
	ok := errors.As(err, &expired)
	if !ok || expired.Code != drainTimeoutCode {
		t.Fatalf("error = %+v, want the drain-timeout code", err)
	}
	if !strings.Contains(expired.Message, "last measured GPU GPU-abc: no memory sample, need <= 0.0 GiB.") {
		t.Fatalf("message = %q, want the unmeasured last-measurement line", expired.Message)
	}
	// An unmeasured GPU contributes no vram_used_bytes context entry.
	if _, present := expired.Context["vram_used_bytes.GPU-abc"]; present {
		t.Fatalf("context = %v, want no measurement for an unmeasured GPU", expired.Context)
	}
	if len(reported) == 0 || !strings.Contains(reported[0], "GPU GPU-abc: no memory sample, need <= 0.0 GiB (stable 0 of 2 s)") {
		t.Fatalf("reported = %v, want the no-memory-sample status line", reported)
	}
}

func TestDrainGPUsPassesAfterStableWindow(t *testing.T) {
	var reported []string
	clock := &scriptedReplicaClock{}
	if err := drainGPUs(context.Background(), drainTestInputs(
		map[string]bool{"GPU-abc": true}, wholeGPUSampler(map[string]int64{"GPU-abc": 0}),
		nil, nil, clock, &reported)); err != nil {
		t.Fatalf("drainGPUs() = %v, want nil after the stable window", err)
	}
	want := []string{
		"GPU GPU-abc: 0.0 GiB used, need <= 0.0 GiB (stable 0 of 2 s)",
		"GPU GPU-abc: 0.0 GiB used, need <= 0.0 GiB (stable 1 of 2 s)",
		"GPU GPU-abc: 0.0 GiB used, need <= 0.0 GiB (stable 2 of 2 s)",
	}
	if len(reported) != len(want) {
		t.Fatalf("reported = %v, want %v", reported, want)
	}
	for index, line := range want {
		if reported[index] != line {
			t.Fatalf("reported[%d] = %q, want %q", index, reported[index], line)
		}
	}
	if len(clock.sleeps) != 2 {
		t.Fatalf("sleeps = %v, want two poll intervals", clock.sleeps)
	}
}

func TestDrainGPUsStableWindowStartsOnFirstAllBelowSample(t *testing.T) {
	// Two over-threshold samples, then all below: the window must start on
	// the first all-below sample (t=2), not at loop entry, so the drain
	// passes at t=4, not t=2.
	samples := []map[string]int64{
		{"GPU-abc": 5 * gib},
		{"GPU-abc": 5 * gib},
		{"GPU-abc": 0},
		{"GPU-abc": 0},
		{"GPU-abc": 0},
	}
	calls := 0
	sampler := func(ctx context.Context) (map[string]int64, error) {
		used := samples[calls]
		calls++
		return used, nil
	}
	var reported []string
	clock := &scriptedReplicaClock{}
	if err := drainGPUs(context.Background(), drainTestInputs(
		map[string]bool{"GPU-abc": true}, sampler, nil, nil, clock, &reported)); err != nil {
		t.Fatalf("drainGPUs() = %v, want nil after the stable window", err)
	}
	// t=0 and t=1 are over threshold; the window starts at t=2 and completes
	// at t=4 (stable 2 of 2).
	if len(reported) != 5 {
		t.Fatalf("reported = %v, want five polls", reported)
	}
	if !strings.Contains(reported[0], "5.0 GiB used") || !strings.Contains(reported[0], "(stable 0 of 2 s)") {
		t.Fatalf("reported[0] = %q, want the over-threshold line", reported[0])
	}
	if !strings.Contains(reported[2], "(stable 0 of 2 s)") {
		t.Fatalf("reported[2] = %q, want the window starting at zero", reported[2])
	}
	if !strings.Contains(reported[4], "(stable 2 of 2 s)") {
		t.Fatalf("reported[4] = %q, want the completed window", reported[4])
	}
	if clock.monotonic != 4 {
		t.Fatalf("clock = %f, want the drain to pass at t=4", clock.monotonic)
	}
}

func TestDrainGPUsReportsOnlyOverThresholdGPUsWhileBusy(t *testing.T) {
	// While any GPU is over the threshold, the status line lists only the
	// over-threshold GPUs, not every released one.
	var reported []string
	inputs := drainTestInputs(
		map[string]bool{"GPU-abc": true, "GPU-def": true},
		wholeGPUSampler(map[string]int64{"GPU-abc": 0, "GPU-def": 5 * gib}),
		nil, nil, &scriptedReplicaClock{}, &reported)
	err := drainGPUs(context.Background(), inputs)
	if err == nil {
		t.Fatal("a busy GPU drained successfully")
	}
	if len(reported) == 0 {
		t.Fatal("no status line was reported")
	}
	if reported[0] != "GPU GPU-def: 5.0 GiB used, need <= 0.0 GiB (stable 0 of 2 s)" {
		t.Fatalf("reported[0] = %q, want only the over-threshold GPU", reported[0])
	}
	var expired *replicaReconciliationError
	ok := errors.As(err, &expired)
	if !ok || expired.Code != drainTimeoutCode {
		t.Fatalf("error = %+v, want the drain-timeout code", err)
	}
	// The timeout line carries every released GPU's last measurement.
	if !strings.Contains(expired.Message,
		"last measured GPU GPU-abc: 0.0 GiB used, need <= 0.0 GiB, GPU GPU-def: 5.0 GiB used, need <= 0.0 GiB.") {
		t.Fatalf("message = %q, want both GPUs' last measurements", expired.Message)
	}
	if expired.Context["vram_used_bytes.GPU-abc"] != "0" || expired.Context["vram_used_bytes.GPU-def"] != fmt.Sprintf("%d", 5*gib) {
		t.Fatalf("context = %v, want both GPUs' bytes", expired.Context)
	}
	if !strings.Contains(expired.Message, "waited 10s for GPU memory to fall to 0.0 GiB and stay there for 2s") {
		t.Fatalf("message = %q, want the waited time and threshold", expired.Message)
	}
	if !strings.Contains(expired.Message, "The previous replica stayed stopped and nothing new was started.") {
		t.Fatalf("message = %q, want the no-rollback clause", expired.Message)
	}
}

func TestDrainGPUsSamplerFailureCarriesTheCompleteReason(t *testing.T) {
	sampler := func(ctx context.Context) (map[string]int64, error) {
		return nil, errors.New("NVML is gone")
	}
	err := drainGPUs(context.Background(), drainTestInputs(
		map[string]bool{"GPU-abc": true}, sampler, nil, nil, &scriptedReplicaClock{}, nil))
	if err == nil {
		t.Fatal("a sampling failure was swallowed")
	}
	var failed *replicaReconciliationError
	ok := errors.As(err, &failed)
	if !ok || failed.Code != gpuMemorySampleFailedCode {
		t.Fatalf("error = %+v, want the sample-failed code", err)
	}
	if !strings.Contains(failed.Message, "could not sample GPU memory") || !strings.Contains(failed.Message, "NVML is gone") {
		t.Fatalf("message = %q, want the complete reason kept", failed.Message)
	}
	if failed.Context["inference_service_replica_id"] != "replica-1" {
		t.Fatalf("context = %v, want the replica id", failed.Context)
	}
}

func TestDrainGPUsPropagatesCancellation(t *testing.T) {
	// A cancelled context is the transition being torn down, not a sampler
	// failure: it propagates unchanged.
	sampler := func(ctx context.Context) (map[string]int64, error) {
		return nil, context.Canceled
	}
	err := drainGPUs(context.Background(), drainTestInputs(
		map[string]bool{"GPU-abc": true}, sampler, nil, nil, &scriptedReplicaClock{}, nil))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled unchanged", err)
	}
}

func TestGPUMemorySamplerFromSample(t *testing.T) {
	memory := uint64(2048)
	devices := []domain.ComputeDevice{
		{ComputeDeviceID: "dev-1", ProviderDeviceID: ptrToString("GPU-abc")},
		{ComputeDeviceID: "dev-2"}, // no provider device id: the compute device id is the UUID
	}
	telemetry := []domain.ComputeDeviceTelemetry{
		{ComputeDeviceID: "dev-1", MemoryUsedBytes: &memory},
		{ComputeDeviceID: "dev-2", MemoryUsedBytes: &memory},
		{ComputeDeviceID: "dev-1", MemoryUsedBytes: nil},     // no sample: absent from the map
		{ComputeDeviceID: "dev-9", MemoryUsedBytes: &memory}, // no such device: dropped
	}
	sampler := gpuMemorySamplerFromSample(func(ctx context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
		return devices, telemetry, nil
	})
	used, err := sampler(context.Background())
	if err != nil {
		t.Fatalf("sampler() = %v, want nil", err)
	}
	// A nil memory sample is skipped, an unknown device is dropped, and the
	// map is keyed by GPU UUID: the provider's device id where it has one,
	// the compute device id where it does not.
	if len(used) != 2 || used["GPU-abc"] != 2048 || used["dev-2"] != 2048 {
		t.Fatalf("used = %v, want the GPU-UUID-keyed map", used)
	}
}

func TestGPUMemorySamplerFromSamplePropagatesTheSampleError(t *testing.T) {
	sampler := gpuMemorySamplerFromSample(func(ctx context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
		return nil, nil, errors.New("the provider is gone")
	})
	if _, err := sampler(context.Background()); err == nil || !strings.Contains(err.Error(), "the provider is gone") {
		t.Fatalf("sampler() = %v, want the sample error unchanged", err)
	}
}

func ptrToString(value string) *string { return &value }

// A drain that times out names every process still holding memory on the
// released GPUs: GPU, PID, process name, whose it is (the previous
// replica's container, a replica that stays, or no replica of this node)
// and GiB; the Cause line names the ones the drain waited on, largest first.
func TestDrainTimeoutNamesTheProcessesHoldingGPUMemory(t *testing.T) {
	names := map[int]string{4242: "python3", 5151: "vllm"}
	previous := processNameOf
	processNameOf = func(processID int) string { return names[processID] }
	t.Cleanup(func() { processNameOf = previous })

	predecessorBytes, survivorBytes, foreignBytes := uint64(30)*uint64(gib), uint64(20)*uint64(gib), uint64(gib)
	processSampler := func(context.Context) (map[string][]GPUProcessUsage, error) {
		return map[string][]GPUProcessUsage{"GPU-abc": {
			{ProcessID: 6161, UsedMemoryBytes: &foreignBytes},
			{ProcessID: 5151, UsedMemoryBytes: &survivorBytes},
			{ProcessID: 4242, UsedMemoryBytes: &predecessorBytes},
		}}, nil
	}
	inputs := drainTestInputs(map[string]bool{"GPU-abc": true},
		wholeGPUSampler(map[string]int64{"GPU-abc": 51 * gib}), processSampler,
		map[int]bool{5151: true}, &scriptedReplicaClock{}, nil)
	inputs.ProcessOwners = map[int]string{
		4242: "container engine of the previous replica replica-0",
		5151: "container engine of replica replica-2",
	}
	var expired *replicaReconciliationError
	if !errors.As(drainGPUs(context.Background(), inputs), &expired) || expired.Code != drainTimeoutCode {
		t.Fatalf("error = %+v, want the drain timeout", expired)
	}
	wantHolders := strings.Join([]string{
		"GPU-abc: PID 4242 (python3), container engine of the previous replica replica-0, 30.00 GiB",
		"GPU-abc: PID 5151 (vllm), container engine of replica replica-2, 20.00 GiB (stays on the GPU; not waited on)",
		"GPU-abc: PID 6161 (name not readable), no replica of this inference node, 1.00 GiB",
	}, "\n")
	if got := expired.Context[knownerrors.GPUMemoryHolders]; got != wantHolders {
		t.Fatalf("gpu_memory_holders = %q, want %q", got, wantHolders)
	}
	wantCause := "\nCause: GPU memory still held by " +
		"GPU-abc: PID 4242 (python3), container engine of the previous replica replica-0, 30.00 GiB; " +
		"GPU-abc: PID 6161 (name not readable), no replica of this inference node, 1.00 GiB"
	if !strings.HasSuffix(expired.Message, wantCause) {
		t.Fatalf("message = %q, want the cause %q", expired.Message, wantCause)
	}
	assertNoGenericAdvice(t, expired.Message)
}

// Without a per-process reading the evidence says why it names no process.
func TestDrainTimeoutSaysWhyItNamesNoProcess(t *testing.T) {
	inputs := drainTestInputs(map[string]bool{"GPU-abc": true},
		wholeGPUSampler(map[string]int64{"GPU-abc": 5 * gib}), nil, nil, &scriptedReplicaClock{}, nil)
	var expired *replicaReconciliationError
	if !errors.As(drainGPUs(context.Background(), inputs), &expired) {
		t.Fatal("a busy GPU drained")
	}
	if got := expired.Context[knownerrors.GPUMemoryHolders]; got != "this inference node has no per-process GPU memory reading" {
		t.Fatalf("gpu_memory_holders = %q", got)
	}
}
