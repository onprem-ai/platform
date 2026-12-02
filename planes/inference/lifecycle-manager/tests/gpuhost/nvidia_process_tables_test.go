//go:build gpuhost && linux

// The live proof that the node's NVML per-process read sees every process
// the driver's own CLI reports: the provider's InspectDeviceProcesses
// (three tables plus the per-process utilization sample) cross-checked
// against nvidia-smi --query-compute-apps on the same machine, in the same
// PID namespace, at the same moment. The trigger for this test was the
// one-process read (the API server's 552 MiB share alone while the CLI
// reported three holders): whatever the join layer does with the table,
// the table itself must never be the reason a holder is invisible.
package gpuhost

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/computedeviceprocesses"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware/nvidia"
)

// smiComputeApp is one row of nvidia-smi's compute-apps listing on this
// machine right now: the CLI's own view of who holds the card.
type smiComputeApp struct {
	GPUUUID string
	Pid     int
	UsedMiB uint64
}

// querySmiComputeApps runs the same query the provider's nvidia-smi backend
// uses, so the cross-check compares two readers of one driver at one
// moment.
func querySmiComputeApps(t *testing.T) []smiComputeApp {
	t.Helper()
	output, err := exec.Command("nvidia-smi",
		"--query-compute-apps=gpu_uuid,pid,used_memory",
		"--format=csv,noheader,nounits").Output() //nolint:gosec // fixed nvidia-smi invocation with a constant query, the same one the provider's fallback backend uses
	if err != nil {
		t.Fatalf("nvidia-smi --query-compute-apps failed on this opted-in GPU host: %v", err)
	}
	var apps []smiComputeApp
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		columns := strings.Split(line, ",")
		if len(columns) != 3 {
			t.Fatalf("nvidia-smi compute-apps row %q does not have the three columns this test parses", line)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(columns[1]))
		if err != nil {
			t.Fatalf("nvidia-smi compute-apps row %q carries an unreadable pid: %v", line, err)
		}
		usedMiB, err := strconv.ParseUint(strings.TrimSpace(columns[2]), 10, 64)
		if err != nil {
			// "[N/A]" and friends: the CLI's honest unknown. It still names
			// the holder, so the cross-check keeps the pid with memory 0.
			usedMiB = 0
		}
		apps = append(apps, smiComputeApp{
			GPUUUID: strings.TrimSpace(columns[0]),
			Pid:     pid,
			UsedMiB: usedMiB,
		})
	}
	return apps
}

// TestNVIDIAProcessTablesSeeEveryComputeApp proves the per-process read is
// complete on live hardware: every holder nvidia-smi reports must appear in
// the provider's scan with the same memory, no table may have failed, and
// the scan's own notes are logged whole so a partial read can never hide
// behind a passing assertion.
func TestNVIDIAProcessTablesSeeEveryComputeApp(t *testing.T) {
	requireGPUHost(t)
	provider := nvidia.NewProvider(nil, nil)
	detection := provider.Probe(context.Background())
	if !detection.Usable() {
		t.Skipf("the NVIDIA provider is not usable on this opted-in GPU host: %s",
			hardware.DetectionHeadline(detection))
	}
	defer func() { _ = provider.Close(context.Background()) }()
	if detection.AccessBackend != "nvml" {
		t.Skipf("this machine's NVIDIA provider probed the %s backend; the NVML cross-check needs the nvml backend", detection.AccessBackend)
	}

	scan, err := provider.InspectDeviceProcesses(context.Background(), detection)
	if err != nil {
		t.Fatalf("InspectDeviceProcesses failed on live hardware: %v", err)
	}

	// The scan, logged whole: every holder with its table, memory, and
	// utilization sample, plus every note the driver's tables produced.
	byTable := map[string][]computedeviceprocesses.ComputeDeviceProcessObservation{}
	for _, observation := range scan.Processes {
		byTable[string(observation.Attribution)] = append(byTable[string(observation.Attribution)], observation)
		t.Logf("scan entry: gpu=%s attribution=%s pid=%d usedBytes=%s sm=%s mem=%s enc=%s dec=%s",
			observation.ComputeDeviceID, observation.Attribution, observation.ProcessID,
			memoryOrUnknown(observation.UsedDeviceMemoryBytes),
			percentOrUnsampled(observation.SMUtilizationPercent),
			percentOrUnsampled(observation.MemoryBandwidthUtilizationPercent),
			percentOrUnsampled(observation.EncoderUtilizationPercent),
			percentOrUnsampled(observation.DecoderUtilizationPercent))
	}
	for _, note := range scan.SourceNotes {
		t.Logf("scan note: %s", note)
	}

	// No table may have failed and no entry may name no process: either
	// would be a partial read hiding a holder.
	for _, note := range scan.SourceNotes {
		if strings.Contains(note, "failed") || strings.Contains(note, "names no process") {
			t.Fatalf("the live scan reported an incomplete table: %s", note)
		}
	}

	apps := querySmiComputeApps(t)
	for _, app := range apps {
		t.Logf("nvidia-smi compute app: gpu=%s pid=%d usedMiB=%d", app.GPUUUID, app.Pid, app.UsedMiB)
	}
	if len(apps) == 0 {
		t.Skip("no process holds a compute context on this machine right now; the cross-check needs a live workload")
	}

	// The cross-check itself: every CLI holder must be in the scan with the
	// same memory (the driver reports whole MiB to both readers, so the
	// tolerance only absorbs a rounding boundary).
	seen := map[int]computedeviceprocesses.ComputeDeviceProcessObservation{}
	for _, observation := range scan.Processes {
		if observation.Attribution == computedeviceprocesses.AttributionCompute {
			seen[observation.ProcessID] = observation
		}
	}
	sampled := 0
	for _, app := range apps {
		observation, ok := seen[app.Pid]
		if !ok {
			t.Fatalf("nvidia-smi reports pid %d holding %s (used %d MiB) but the provider's NVML scan does not name it: the per-process table read is partial",
				app.Pid, app.GPUUUID, app.UsedMiB)
		}
		if observation.UsedDeviceMemoryBytes == nil {
			t.Fatalf("the scan names pid %d but its used-memory field is nil: the driver would not say how much it holds", app.Pid)
		}
		scanMiB := *observation.UsedDeviceMemoryBytes / (1024 * 1024)
		if scanMiB != app.UsedMiB && scanMiB+1 != app.UsedMiB && scanMiB != app.UsedMiB+1 {
			t.Fatalf("pid %d holds %d MiB per nvidia-smi but %d MiB per the provider's NVML scan", app.Pid, app.UsedMiB, scanMiB)
		}
		if observation.SMUtilizationPercent != nil {
			sampled++
		}
	}
	// The per-process utilization answer is honest in both shapes: an idle
	// card names no sampled process and must carry the idle-card note, a
	// busy card samples its active processes and must not.
	idleNote := "the driver retained no utilization sample for any process at sample time"
	carriesIdleNote := false
	for _, note := range scan.SourceNotes {
		if strings.Contains(note, idleNote) {
			carriesIdleNote = true
		}
	}
	if sampled == 0 && !carriesIdleNote {
		t.Fatalf("no compute app carries a utilization sample and the scan does not carry the idle-card note: an empty utilization answer must be explained, not silent")
	}
	if sampled > 0 && carriesIdleNote {
		t.Fatalf("%d compute apps carry utilization samples but the scan also carries the idle-card note: the note and the samples contradict each other", sampled)
	}
	t.Logf("cross-check passed: all %d nvidia-smi compute apps appear in the provider's NVML scan with matching memory (%d with a utilization sample)",
		len(apps), sampled)
}

func memoryOrUnknown(bytes *uint64) string {
	if bytes == nil {
		return "unknown"
	}
	return strconv.FormatUint(*bytes, 10)
}

func percentOrUnsampled(value *float64) string {
	if value == nil {
		return "unsampled"
	}
	return strconv.FormatFloat(*value, 'f', 1, 64)
}
