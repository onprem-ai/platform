// Wait until the GPUs a predecessor released are actually free of what it
// held — free under stacking: several replicas may share one GPU, so
// "free" no longer means empty, it means free of everything except what
// the surviving co-tenants hold. The per-PID tables decide: a released GPU
// is drained when the memory attributed to processes OTHER than the
// survivors' has fallen to or below the policy's threshold and stayed
// there for the stable window, bounded by the timeout. Without a per-PID
// table the whole-GPU reading is compared against the same threshold —
// counting the survivors' share too, so it can only wait longer, never
// less.
//
// GPUs no predecessor held are not waited on at all: under stacking a
// co-tenant or a foreign process holding memory there is a legitimate
// room-mate, not an obstacle, and the engine sizes itself to what it finds. An unmeasured GPU counts as
// busy: the node reports what it measured, never an assumption that an
// unmeasured GPU is free. The status message carries the live numbers; on
// timeout the error carries the last measured bytes per GPU, the
// predecessor stays stopped, and nothing is rolled back.

package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// drainInputs is everything one drain needs, so the transition's call site
// reads as the policy it is. survivorProcessIDs are the process ids of the
// tracked replicas that stay on the released GPUs — the co-tenants whose
// share the per-PID rule spares; processSampler may be nil, which selects
// the whole-GPU rule. ProcessOwners names, by process id, the replica and
// container each known process belongs to (the predecessors', read before
// they were stopped, and the survivors'), for the timeout's
// gpu_memory_holders evidence; a process it does not name belongs to no
// replica of this inference node, unless ProcessOwnerFailures says a
// replica's processes could not be named (its containers could not be
// inspected), which the evidence then carries.
type drainInputs struct {
	InferenceServiceReplicaID string
	GPUUUIDs                  []string
	Policy                    gpuDrainPolicy
	PreviouslyHeld            map[string]bool
	SurvivorProcessIDs        map[int]bool
	ProcessOwners             map[int]string
	ProcessOwnerFailures      []string
	Sampler                   gpuMemorySampler
	ProcessSampler            GPUProcessSampler
	Clock                     replicaClock
	ReportStatus              func(message string)
	LogWarn                   func(message string, keys ...any)
}

// drainGPUs blocks until every GPU a predecessor of this replica released
// is free of what the predecessor held: the per-PID tables' non-survivor
// memory at or below the policy's threshold, stable for the policy's
// window. GPUs no predecessor held return at once.
func drainGPUs(ctx context.Context, in drainInputs) error {
	if in.Clock == nil {
		in.Clock = systemReplicaClock{}
	}
	var released []string
	for _, gpuUUID := range in.GPUUUIDs {
		if in.PreviouslyHeld[gpuUUID] {
			released = append(released, gpuUUID)
		}
	}
	if len(released) == 0 {
		return nil
	}
	threshold := int64(in.Policy.MaximumUsedVRAMBytes) //nolint:gosec // a VRAM byte budget from desired state; no GPU approaches int64 bytes

	start := in.Clock.Monotonic()
	deadline := start + in.Policy.TimeoutSeconds
	// The stable window starts on the first all-below sample, never at loop
	// entry: nil means no all-below sample has been seen yet.
	var stableSince *float64
	// Why the last poll had no per-PID table, for the timeout's evidence.
	processSampleFailure := ""
	for {
		used, err := sampleGPUs(ctx, in.Sampler, in.InferenceServiceReplicaID)
		if err != nil {
			return err
		}
		var processes map[string][]GPUProcessUsage
		if in.ProcessSampler != nil {
			sampled, sampleErr := in.ProcessSampler(ctx)
			if sampleErr != nil &&
				!errors.Is(sampleErr, context.Canceled) && !errors.Is(sampleErr, context.DeadlineExceeded) {
				// The per-PID table is what spares the survivors' share;
				// without it the whole-GPU rule below still drains, it just
				// cannot tell the survivors' memory from the rest.
				if in.LogWarn != nil {
					in.LogWarn("sampling the per-PID GPU memory table failed; the drain falls back to the whole-GPU reading",
						"inference_service_replica_id", in.InferenceServiceReplicaID, "error", sampleErr.Error())
				}
				processSampleFailure = "the per-process GPU memory reading failed: " + sampleErr.Error()
			} else {
				processes = sampled
				processSampleFailure = ""
			}
		} else {
			processSampleFailure = "this inference node has no per-process GPU memory reading"
		}
		// A GPU the sampler said nothing about counts as still busy; a GPU
		// whose per-PID entries cannot all be sized falls back to the
		// whole-GPU reading for the same poll.
		var overThreshold []drainMeasurement
		for _, gpuUUID := range released {
			measurement := measureDrainGPU(gpuUUID, used, processes, in.SurvivorProcessIDs)
			if measurement.ComparedBytes == nil || *measurement.ComparedBytes > threshold {
				overThreshold = append(overThreshold, measurement)
			}
		}
		now := in.Clock.Monotonic()
		if len(overThreshold) == 0 {
			if stableSince == nil {
				stableSince = &now
			}
			stableSeconds := now - *stableSince
			in.ReportStatus(drainStatusLines(released, used, processes, in.SurvivorProcessIDs, threshold) +
				fmt.Sprintf(" (stable %.0f of %.0f s)", stableSeconds, in.Policy.StableForSeconds))
			if stableSeconds >= in.Policy.StableForSeconds {
				return nil
			}
		} else {
			stableSince = nil
			lines := make([]string, 0, len(overThreshold))
			for _, measurement := range overThreshold {
				lines = append(lines, drainStatusLine(measurement, threshold))
			}
			in.ReportStatus(strings.Join(lines, ", ") +
				fmt.Sprintf(" (stable 0 of %.0f s)", in.Policy.StableForSeconds))
		}
		if now >= deadline {
			holders := gpuMemoryHolders(released, processes, in.SurvivorProcessIDs, in.ProcessOwners)
			message := fmt.Sprintf(
				"Inference service replica %q waited %.0fs for GPU memory to fall to %s and "+
					"stay there for %.0fs; last measured %s. The previous replica stayed stopped "+
					"and nothing new was started.",
				in.InferenceServiceReplicaID, now-start, formatGiB(threshold),
				in.Policy.StableForSeconds,
				drainStatusLines(released, used, processes, in.SurvivorProcessIDs, threshold))
			if cause := gpuMemoryHoldersCause(holders); cause != "" {
				message += "\nCause: " + cause
			}
			failureContext := vramUsedContext(in.InferenceServiceReplicaID, released, used, processes, in.SurvivorProcessIDs)
			failureContext[knownerrors.GPUMemoryHolders] = gpuMemoryHoldersEvidence(released, processes, holders, processSampleFailure, in.ProcessOwnerFailures)
			return &replicaReconciliationError{
				Code:    drainTimeoutCode,
				Message: message,
				Context: failureContext,
			}
		}
		if err := in.Clock.Sleep(ctx, secondsDuration(in.Policy.PollIntervalSeconds)); err != nil {
			return err
		}
	}
}

// drainMeasurement is one released GPU's reading for the drain: which rule
// produced the bytes and the bytes the threshold is compared against. Nil
// ComparedBytes means unmeasured, which counts as busy.
type drainMeasurement struct {
	GPUUUID        string
	OtherProcesses bool // the per-PID rule: the survivors' share is spared
	ComparedBytes  *int64
}

// measureDrainGPU measures one released GPU. With a per-PID table for the
// GPU whose non-survivor entries are all sized, the compared bytes are the
// sum over the processes that are not the survivors' — the predecessor's
// remnants and any foreign holder. Otherwise the whole-GPU sample is
// compared.
func measureDrainGPU(
	gpuUUID string,
	used map[string]int64,
	processes map[string][]GPUProcessUsage,
	survivorProcessIDs map[int]bool,
) drainMeasurement {
	whole := measuredBytes(used, gpuUUID)
	entries, sampled := processes[gpuUUID]
	if !sampled {
		return drainMeasurement{GPUUUID: gpuUUID, ComparedBytes: whole}
	}
	otherBytes := int64(0)
	for _, entry := range entries {
		if survivorProcessIDs[entry.ProcessID] {
			continue
		}
		if entry.UsedMemoryBytes == nil {
			// An entry the table would not size cannot be spared or counted;
			// the whole-GPU reading is the honest bound for this poll.
			return drainMeasurement{GPUUUID: gpuUUID, ComparedBytes: whole}
		}
		otherBytes += int64(*entry.UsedMemoryBytes) //nolint:gosec // a measured VRAM byte count; non-negative and fits int64
	}
	return drainMeasurement{GPUUUID: gpuUUID, OtherProcesses: true, ComparedBytes: &otherBytes}
}

// HardwareSample is the hardware provider registry's sample:
// identity-resolved devices and their telemetry.
type HardwareSample func(ctx context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error)

// gpuUsedByUUID maps one hardware sample's devices and telemetry to the
// GPU-UUID-keyed used-memory map the drain, the status, and every log line
// speak. Telemetry is keyed by compute device id; everything else speaks
// GPU UUIDs, so the mapping happens here, once, for every caller of the
// same sample.
func gpuUsedByUUID(devices []domain.ComputeDevice, telemetry []domain.ComputeDeviceTelemetry) map[string]int64 {
	gpuUUIDByComputeDeviceID := map[string]string{}
	for _, device := range devices {
		providerDeviceID := ""
		if device.ProviderDeviceID != nil {
			providerDeviceID = *device.ProviderDeviceID
		}
		gpuUUIDByComputeDeviceID[device.ComputeDeviceID] = gpuUUIDOf(computeDeviceForGPU{
			ComputeDeviceID:  device.ComputeDeviceID,
			ProviderDeviceID: providerDeviceID,
		})
	}
	used := map[string]int64{}
	for _, entry := range telemetry {
		gpuUUID, known := gpuUUIDByComputeDeviceID[entry.ComputeDeviceID]
		if !known || entry.MemoryUsedBytes == nil {
			continue
		}
		used[gpuUUID] = int64(*entry.MemoryUsedBytes) //nolint:gosec // a byte count from the node's own telemetry; cannot exceed int64
	}
	return used
}

// gpuMemorySamplerFromSample wraps the hardware provider registry's sample
// as the used-memory sampler over the same mapping.
func gpuMemorySamplerFromSample(sample HardwareSample) gpuMemorySampler {
	return func(ctx context.Context) (map[string]int64, error) {
		devices, telemetry, err := sample(ctx)
		if err != nil {
			return nil, err
		}
		return gpuUsedByUUID(devices, telemetry), nil
	}
}

// sampleGPUs runs the sampler, converting any failure into the one error the
// replica loop understands, with the complete reason. context.Canceled and
// context.DeadlineExceeded mean the transition itself is being torn down;
// they propagate unchanged rather than becoming sampler failures.
func sampleGPUs(ctx context.Context, sampler gpuMemorySampler, inferenceServiceReplicaID string) (map[string]int64, error) {
	used, err := sampler(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, &replicaReconciliationError{
			Code: gpuMemorySampleFailedCode,
			Message: redactSensitiveText(fmt.Sprintf(
				"Inference service replica %q could not sample GPU memory (%T): %s",
				inferenceServiceReplicaID, err, err.Error())),
			Context: map[string]string{
				"inference_service_replica_id": inferenceServiceReplicaID,
			},
		}
	}
	return used, nil
}

// measuredBytes is the GPU's sampled used bytes, nil when the sampler said
// nothing about it.
func measuredBytes(used map[string]int64, gpuUUID string) *int64 {
	if value, ok := used[gpuUUID]; ok {
		return &value
	}
	return nil
}

// drainStatusLine is the per-GPU status line: the bytes the rule compared
// (or "no memory sample") against the threshold, naming which rule — the
// per-PID one says whose share was spared.
func drainStatusLine(measurement drainMeasurement, threshold int64) string {
	usedText := "no memory sample"
	if measurement.ComparedBytes != nil {
		usedText = formatGiB(*measurement.ComparedBytes) + " used"
	}
	if measurement.OtherProcesses {
		return fmt.Sprintf("GPU %s: %s by other processes, need <= %s",
			measurement.GPUUUID, usedText, formatGiB(threshold))
	}
	return fmt.Sprintf("GPU %s: %s, need <= %s", measurement.GPUUUID, usedText, formatGiB(threshold))
}

// drainStatusLines is every released GPU's status line, joined.
func drainStatusLines(
	gpuUUIDs []string,
	used map[string]int64,
	processes map[string][]GPUProcessUsage,
	survivorProcessIDs map[int]bool,
	threshold int64,
) string {
	lines := make([]string, 0, len(gpuUUIDs))
	for _, gpuUUID := range gpuUUIDs {
		lines = append(lines, drainStatusLine(measureDrainGPU(gpuUUID, used, processes, survivorProcessIDs), threshold))
	}
	return strings.Join(lines, ", ")
}

// vramUsedContext is the drain timeout's context: the replica id plus every
// released GPU's last measured bytes — the bytes the rule compared against
// the threshold.
func vramUsedContext(
	inferenceServiceReplicaID string,
	gpuUUIDs []string,
	used map[string]int64,
	processes map[string][]GPUProcessUsage,
	survivorProcessIDs map[int]bool,
) map[string]string {
	contextMap := map[string]string{
		"inference_service_replica_id": inferenceServiceReplicaID,
	}
	for _, gpuUUID := range gpuUUIDs {
		measurement := measureDrainGPU(gpuUUID, used, processes, survivorProcessIDs)
		if measurement.ComparedBytes != nil {
			contextMap["vram_used_bytes."+gpuUUID] = fmt.Sprintf("%d", *measurement.ComparedBytes)
		}
	}
	return contextMap
}

// gpuMemoryHolder is one process holding memory on a GPU the drain waits
// on: its GPU, process id and name, what it belongs to, and its bytes (nil
// when the per-PID table would not size it). Survivor marks a co-tenant
// replica that stays on the GPU, whose share the drain spares.
type gpuMemoryHolder struct {
	GPUUUID     string
	ProcessID   int
	ProcessName string
	Owner       string
	UsedBytes   *uint64
	Survivor    bool
}

// processNameOf is the process's name as the kernel holds it
// (/proc/<pid>/comm, kernel memory: no blocking read); empty when it cannot
// be read (the process is gone, or another namespace hides it).
var processNameOf = func(processID int) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(processID) + "/comm")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// gpuMemoryHolders is every process of the per-PID tables on the released
// GPUs, by GPU then process id, with its owner: the replica and container
// ProcessOwners names, else no replica of this inference node.
func gpuMemoryHolders(
	gpuUUIDs []string,
	processes map[string][]GPUProcessUsage,
	survivorProcessIDs map[int]bool,
	owners map[int]string,
) []gpuMemoryHolder {
	var holders []gpuMemoryHolder
	for _, gpuUUID := range gpuUUIDs {
		entries := slices.Clone(processes[gpuUUID])
		slices.SortFunc(entries, func(a, b GPUProcessUsage) int { return a.ProcessID - b.ProcessID })
		for _, entry := range entries {
			owner, known := owners[entry.ProcessID]
			if !known {
				owner = "no replica of this inference node"
			}
			holders = append(holders, gpuMemoryHolder{
				GPUUUID:     gpuUUID,
				ProcessID:   entry.ProcessID,
				ProcessName: processNameOf(entry.ProcessID),
				Owner:       owner,
				UsedBytes:   entry.UsedMemoryBytes,
				Survivor:    survivorProcessIDs[entry.ProcessID],
			})
		}
	}
	return holders
}

// line is one holder in the evidence's words.
func (h gpuMemoryHolder) line() string {
	name := h.ProcessName
	if name == "" {
		name = "name not readable"
	}
	size := "size not reported"
	if h.UsedBytes != nil {
		size = gibibytes(*h.UsedBytes) + " GiB"
	}
	line := fmt.Sprintf("%s: PID %d (%s), %s, %s", h.GPUUUID, h.ProcessID, name, h.Owner, size)
	if h.Survivor {
		line += " (stays on the GPU; not waited on)"
	}
	return line
}

// gpuMemoryHoldersEvidence is the gpu_memory_holders evidence: one line per
// process holding memory on the released GPUs at the last poll. A GPU the
// per-PID table said nothing about, or a poll without the table, says so,
// and so does each replica whose processes could not be named.
func gpuMemoryHoldersEvidence(
	gpuUUIDs []string,
	processes map[string][]GPUProcessUsage,
	holders []gpuMemoryHolder,
	processSampleFailure string,
	ownerFailures []string,
) string {
	if processes == nil && processSampleFailure != "" {
		return processSampleFailure
	}
	var lines []string
	for _, gpuUUID := range gpuUUIDs {
		entries, sampled := processes[gpuUUID]
		switch {
		case !sampled:
			lines = append(lines, gpuUUID+": the per-process GPU memory reading said nothing about this GPU")
		case len(entries) == 0:
			lines = append(lines, gpuUUID+": no process holds memory")
		}
	}
	for _, holder := range holders {
		lines = append(lines, holder.line())
	}
	lines = append(lines, ownerFailures...)
	return strings.Join(lines, "\n")
}

// gpuMemoryHoldersCause is the drain timeout's Cause line: the processes the
// drain waited on (every holder but the survivors), largest first, at most
// three; empty when the per-PID table named none.
func gpuMemoryHoldersCause(holders []gpuMemoryHolder) string {
	var waited []gpuMemoryHolder
	for _, holder := range holders {
		if !holder.Survivor {
			waited = append(waited, holder)
		}
	}
	if len(waited) == 0 {
		return ""
	}
	slices.SortStableFunc(waited, func(a, b gpuMemoryHolder) int {
		var aBytes, bBytes uint64
		if a.UsedBytes != nil {
			aBytes = *a.UsedBytes
		}
		if b.UsedBytes != nil {
			bBytes = *b.UsedBytes
		}
		switch {
		case aBytes > bBytes:
			return -1
		case aBytes < bBytes:
			return 1
		}
		return 0
	})
	const shown = 3
	parts := make([]string, 0, shown)
	for _, holder := range waited[:min(shown, len(waited))] {
		parts = append(parts, holder.line())
	}
	cause := "GPU memory still held by " + strings.Join(parts, "; ")
	if more := len(waited) - shown; more > 0 {
		cause += fmt.Sprintf("; and %d more processes", more)
	}
	return cause
}
