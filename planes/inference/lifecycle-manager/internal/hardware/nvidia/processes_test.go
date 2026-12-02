// The per-device process seam over NVML and nvidia-smi. Every test fakes
// the binding or the nvidia-smi output, so no test depends on this
// machine's real GPU state.
package nvidia

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/computedeviceprocesses"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

// processDevice is a fake NVML device with the three process tables but no
// per-process utilization sample — the shape a binding without
// nvmlDeviceGetProcessUtilization exposes. Devices with the sample are
// utilizationProcessDevice, because each capability is a separate
// interface the binding's devices may or may not implement.
type processDevice struct {
	noHealthCounters
	uuid       string
	name       string
	compute    []deviceProcessEntry
	mps        []deviceProcessEntry
	graphics   []deviceProcessEntry
	computeErr error
	mpsErr     error
}

// noHealthCounters is the health-counter surface the process-table fakes
// share: a device that reports none of them, which is the honest shape for
// fakes whose tests never exercise the counters. It reports no topology
// either.
type noHealthCounters struct{}

func (noHealthCounters) numaNodeIDs() ([]uint32, error) { return nil, errCounterNotSupported }
func (noHealthCounters) cpuAffinity() ([]uint32, error) { return nil, errCounterNotSupported }
func (noHealthCounters) nvlinkLink(int, bool) (nvlinkLinkState, bool, error) {
	return nvlinkLinkState{}, false, errCounterNotSupported
}
func (noHealthCounters) nvlinkFabric() (nvlinkFabricState, error) {
	return nvlinkFabricState{}, errCounterNotSupported
}
func (noHealthCounters) commonAncestor(nvmlDevice) (pciePathLevel, error) {
	return 0, errCounterNotSupported
}
func (noHealthCounters) p2pStatus(nvmlDevice, p2pKind) (string, error) {
	return "", errCounterNotSupported
}

func (noHealthCounters) eccErrorCounter(bool, bool) (uint64, error) { return 0, errCounterNotSupported }
func (noHealthCounters) remappedRows() (uint32, uint32, bool, bool, error) {
	return 0, 0, false, false, errCounterNotSupported
}
func (noHealthCounters) totalEnergyMillijoules() (uint64, error) { return 0, errCounterNotSupported }
func (noHealthCounters) smClockMegaHertz() (uint32, error)       { return 0, errCounterNotSupported }
func (noHealthCounters) memoryClockMegaHertz() (uint32, error)   { return 0, errCounterNotSupported }
func (noHealthCounters) currentThrottleReasons() (uint64, error) { return 0, errCounterNotSupported }
func (noHealthCounters) cudaComputeCapability() (int, int, error) {
	return 0, 0, errCounterNotSupported
}

func (d *processDevice) Name() (string, error)     { return d.name, nil }
func (d *processDevice) UUID() (string, error)     { return d.uuid, nil }
func (d *processDevice) pciBusID() (string, error) { return "", nil }
func (d *processDevice) memoryInfo() (memoryInfo, error) {
	return memoryInfo{}, nil
}
func (d *processDevice) utilizationRates() (nvmlUtilization, error) { return nvmlUtilization{}, nil }
func (d *processDevice) TemperatureCelsius() (float64, error)       { return 0, nil }
func (d *processDevice) powerUsageMilliwatts() (uint64, error)      { return 0, nil }

func (d *processDevice) computeRunningProcesses() ([]deviceProcessEntry, error) {
	return d.compute, d.computeErr
}

func (d *processDevice) mpsComputeRunningProcesses() ([]deviceProcessEntry, error) {
	return d.mps, d.mpsErr
}

func (d *processDevice) graphicsRunningProcesses() ([]deviceProcessEntry, error) {
	return d.graphics, nil
}

// utilizationProcessDevice adds the per-process utilization sample to the
// three tables, the shape the real Linux binding's devices expose.
type utilizationProcessDevice struct {
	processDevice
	utilization []deviceProcessUtilizationEntry
	utilErr     error
}

func (d *utilizationProcessDevice) processUtilization() ([]deviceProcessUtilizationEntry, error) {
	return d.utilization, d.utilErr
}

// tablelessDevice implements only the device seam — the shape a binding
// without the process capability exposes, which is what the real Linux
// binding's devices are until the tables are implemented on them.
type tablelessDevice struct {
	noHealthCounters
	uuid string
	name string
}

func (d *tablelessDevice) Name() (string, error)     { return d.name, nil }
func (d *tablelessDevice) UUID() (string, error)     { return d.uuid, nil }
func (d *tablelessDevice) pciBusID() (string, error) { return "", nil }
func (d *tablelessDevice) memoryInfo() (memoryInfo, error) {
	return memoryInfo{}, nil
}
func (d *tablelessDevice) utilizationRates() (nvmlUtilization, error) { return nvmlUtilization{}, nil }
func (d *tablelessDevice) TemperatureCelsius() (float64, error)       { return 0, nil }
func (d *tablelessDevice) powerUsageMilliwatts() (uint64, error)      { return 0, nil }

// processBinding is the fake NVML library seam.
type processBinding struct {
	devices  []nvmlDevice
	countErr error
	openErr  error
}

func (b *processBinding) systemDriverVersion() (string, error) { return "", nil }

func (b *processBinding) systemNVMLVersion() (string, error) { return "", nil }

func (b *processBinding) systemCudaDriverVersion() (uint32, error) { return 0, nil }

func (b *processBinding) initialize() error { return nil }
func (b *processBinding) shutdown()         {}
func (b *processBinding) deviceCount() (int, error) {
	if b.countErr != nil {
		return 0, b.countErr
	}
	return len(b.devices), nil
}

func (b *processBinding) deviceByIndex(index int) (nvmlDevice, error) {
	if b.openErr != nil {
		return nil, b.openErr
	}
	return b.devices[index], nil
}

func nvmlProbe() hardware.ProviderDetection {
	return hardware.ProviderDetection{
		ProviderName:  "nvidia",
		Overall:       hardware.DetectionStatusFullyCapable,
		AccessBackend: backendNVML,
	}
}

func smiProbe() hardware.ProviderDetection {
	return hardware.ProviderDetection{
		ProviderName:  "nvidia",
		Overall:       hardware.DetectionStatusPartiallyCapable,
		AccessBackend: backendSMI,
	}
}

func memoryPointer(value uint64) *uint64 { return &value }

func TestInspectDeviceProcessesWithNVMLListsEveryTable(t *testing.T) {
	// One table is not enough: an MPS client holds memory but appears in the
	// MPS table only, and a desktop context is neither.
	device := &utilizationProcessDevice{
		processDevice: processDevice{
			uuid:     "GPU-a",
			name:     "NVIDIA H100",
			compute:  []deviceProcessEntry{{ProcessID: 4124, UsedMemoryBytes: memoryPointer(1 << 30)}},
			mps:      []deviceProcessEntry{{ProcessID: 4125, UsedMemoryBytes: nil}},
			graphics: []deviceProcessEntry{{ProcessID: 4126, UsedMemoryBytes: memoryPointer(0)}},
		},
		utilization: []deviceProcessUtilizationEntry{
			{ProcessID: 4124, TimeStamp: 500, SMUtilizationPercent: 61, MemoryBandwidthUtilizationPercent: 22, EncoderUtilizationPercent: 0, DecoderUtilizationPercent: 4},
		},
	}
	provider := NewProvider(&processBinding{devices: []nvmlDevice{device}}, nil)

	scan, err := provider.InspectDeviceProcesses(context.Background(), nvmlProbe())
	if err != nil {
		t.Fatalf("InspectDeviceProcesses: %v", err)
	}
	if len(scan.SourceNotes) != 0 {
		t.Fatalf("source notes = %v, want none", scan.SourceNotes)
	}
	if len(scan.Processes) != 3 {
		t.Fatalf("processes = %v, want the three tables' occupants", scan.Processes)
	}
	seen := map[string]computedeviceprocesses.ComputeDeviceProcessObservation{}
	for _, observation := range scan.Processes {
		seen[string(observation.Attribution)] = observation
	}
	compute := seen["compute"]
	if compute.ProcessID != 4124 || compute.UsedDeviceMemoryBytes == nil || *compute.UsedDeviceMemoryBytes != 1<<30 {
		t.Fatalf("compute observation = %v, want pid 4124 holding 1 GiB", compute)
	}
	// The utilization sample attaches to the table entry by pid: the
	// compute occupant's own shares ride its observation.
	if compute.SMUtilizationPercent == nil || *compute.SMUtilizationPercent != 61 {
		t.Fatalf("compute sm utilization = %v, want 61", compute.SMUtilizationPercent)
	}
	if compute.MemoryBandwidthUtilizationPercent == nil || *compute.MemoryBandwidthUtilizationPercent != 22 {
		t.Fatalf("compute memory bandwidth utilization = %v, want 22", compute.MemoryBandwidthUtilizationPercent)
	}
	if compute.DecoderUtilizationPercent == nil || *compute.DecoderUtilizationPercent != 4 {
		t.Fatalf("compute decoder utilization = %v, want 4", compute.DecoderUtilizationPercent)
	}
	if compute.EncoderUtilizationPercent == nil || *compute.EncoderUtilizationPercent != 0 {
		t.Fatalf("compute encoder utilization = %v, want a real zero sample", compute.EncoderUtilizationPercent)
	}
	mps := seen["mps_compute"]
	if mps.ProcessID != 4125 || mps.UsedDeviceMemoryBytes != nil {
		t.Fatalf("mps observation = %v, want pid 4125 with the driver silent on memory", mps)
	}
	// No utilization sample for the MPS occupant: nil, not zero.
	if mps.SMUtilizationPercent != nil || mps.MemoryBandwidthUtilizationPercent != nil ||
		mps.EncoderUtilizationPercent != nil || mps.DecoderUtilizationPercent != nil {
		t.Fatalf("mps utilization = %v, want nil for a process the sample carries nothing for", mps)
	}
	graphics := seen["graphics"]
	if graphics.ProcessID != 4126 || graphics.UsedDeviceMemoryBytes == nil || *graphics.UsedDeviceMemoryBytes != 0 {
		t.Fatalf("graphics observation = %v, want pid 4126 holding a real zero", graphics)
	}
}

// TestInspectDeviceProcessesWithNVMLKeepsEachPIDsNewestUtilizationSample:
// the driver retains a window of samples; the walk reports the newest one
// per pid, not the oldest and not both.
func TestInspectDeviceProcessesWithNVMLKeepsEachPIDsNewestUtilizationSample(t *testing.T) {
	device := &utilizationProcessDevice{
		processDevice: processDevice{
			uuid:    "GPU-a",
			name:    "NVIDIA H100",
			compute: []deviceProcessEntry{{ProcessID: 4124, UsedMemoryBytes: memoryPointer(1)}},
		},
		utilization: []deviceProcessUtilizationEntry{
			{ProcessID: 4124, TimeStamp: 100, SMUtilizationPercent: 11},
			{ProcessID: 4124, TimeStamp: 900, SMUtilizationPercent: 77},
			{ProcessID: 4124, TimeStamp: 500, SMUtilizationPercent: 44},
		},
	}
	provider := NewProvider(&processBinding{devices: []nvmlDevice{device}}, nil)

	scan, err := provider.InspectDeviceProcesses(context.Background(), nvmlProbe())
	if err != nil {
		t.Fatalf("InspectDeviceProcesses: %v", err)
	}
	if got := scan.Processes[0].SMUtilizationPercent; got == nil || *got != 77 {
		t.Fatalf("sm utilization = %v, want the newest sample's 77", got)
	}
}

// TestInspectDeviceProcessesWithNVMLNotesABindingWithoutUtilization: a
// binding without nvmlDeviceGetProcessUtilization produces a note, never
// silence that would read as a zero sample.
func TestInspectDeviceProcessesWithNVMLNotesABindingWithoutUtilization(t *testing.T) {
	device := &processDevice{
		uuid:    "GPU-a",
		name:    "NVIDIA H100",
		compute: []deviceProcessEntry{{ProcessID: 4124, UsedMemoryBytes: memoryPointer(1 << 30)}},
	}
	provider := NewProvider(&processBinding{devices: []nvmlDevice{device}}, nil)

	scan, err := provider.InspectDeviceProcesses(context.Background(), nvmlProbe())
	if err != nil {
		t.Fatalf("InspectDeviceProcesses: %v", err)
	}
	want := "per-process utilization on GPU-a: this NVML binding has no nvmlDeviceGetProcessUtilization, so utilization was not sampled"
	if len(scan.SourceNotes) != 1 || scan.SourceNotes[0] != want {
		t.Fatalf("source notes = %v, want [%s]", scan.SourceNotes, want)
	}
	if scan.Processes[0].SMUtilizationPercent != nil {
		t.Fatalf("sm utilization = %v, want nil", scan.Processes[0].SMUtilizationPercent)
	}
}

// TestInspectDeviceProcessesWithNVMLNotesAnIdleCardWithNoUtilizationSamples:
// the driver's empty answer — asked successfully, no process sampled, the
// idle card's shape (the live card's answer between requests, and what
// nvidia-smi pmon renders as dashes) — is its own note, never a failure
// note and never silence, and the tables' occupants are still listed with
// nil utilization.
func TestInspectDeviceProcessesWithNVMLNotesAnIdleCardWithNoUtilizationSamples(t *testing.T) {
	device := &utilizationProcessDevice{
		processDevice: processDevice{
			uuid:    "GPU-a",
			name:    "NVIDIA H100",
			compute: []deviceProcessEntry{{ProcessID: 4124, UsedMemoryBytes: memoryPointer(1 << 30)}},
		},
		utilization: nil,
	}
	provider := NewProvider(&processBinding{devices: []nvmlDevice{device}}, nil)

	scan, err := provider.InspectDeviceProcesses(context.Background(), nvmlProbe())
	if err != nil {
		t.Fatalf("InspectDeviceProcesses: %v", err)
	}
	want := "per-process utilization on GPU-a: the driver retained no utilization sample for any process at sample time (an idle card's answer; nvidia-smi pmon shows dashes for the same), so utilization was not sampled"
	if len(scan.SourceNotes) != 1 || scan.SourceNotes[0] != want {
		t.Fatalf("source notes = %v, want [%s]", scan.SourceNotes, want)
	}
	if len(scan.Processes) != 1 || scan.Processes[0].SMUtilizationPercent != nil {
		t.Fatalf("processes = %v, want the occupant listed with nil utilization", scan.Processes)
	}
}

// TestInspectDeviceProcessesWithNVMLNotesUtilizationSamplesThatNameNoProcess:
// samples carrying pid 0 are the driver not knowing who ran the kernels —
// the tables' own rule for the same shape, as a note.
func TestInspectDeviceProcessesWithNVMLNotesUtilizationSamplesThatNameNoProcess(t *testing.T) {
	device := &utilizationProcessDevice{
		processDevice: processDevice{
			uuid:    "GPU-a",
			name:    "NVIDIA H100",
			compute: []deviceProcessEntry{{ProcessID: 4124, UsedMemoryBytes: memoryPointer(1 << 30)}},
		},
		utilization: []deviceProcessUtilizationEntry{
			{ProcessID: 0, TimeStamp: 100, SMUtilizationPercent: 61},
			{ProcessID: 0, TimeStamp: 200, SMUtilizationPercent: 44},
		},
	}
	provider := NewProvider(&processBinding{devices: []nvmlDevice{device}}, nil)

	scan, err := provider.InspectDeviceProcesses(context.Background(), nvmlProbe())
	if err != nil {
		t.Fatalf("InspectDeviceProcesses: %v", err)
	}
	want := "per-process utilization on GPU-a: NVML reported 2 utilization samples with pid 0, which name no process; the driver does not always know who ran the kernels, so utilization was not sampled"
	if len(scan.SourceNotes) != 1 || scan.SourceNotes[0] != want {
		t.Fatalf("source notes = %v, want [%s]", scan.SourceNotes, want)
	}
	if len(scan.Processes) != 1 || scan.Processes[0].SMUtilizationPercent != nil {
		t.Fatalf("processes = %v, want the occupant listed with nil utilization", scan.Processes)
	}
}

// TestInspectDeviceProcessesWithNVMLNotesAUtilizationSampleThatFailed: a
// driver that refuses the query is a note, and the tables' occupants are
// still listed with nil utilization.
func TestInspectDeviceProcessesWithNVMLNotesAUtilizationSampleThatFailed(t *testing.T) {
	device := &utilizationProcessDevice{
		processDevice: processDevice{
			uuid:    "GPU-a",
			name:    "NVIDIA H100",
			compute: []deviceProcessEntry{{ProcessID: 4124, UsedMemoryBytes: memoryPointer(1 << 30)}},
		},
		utilErr: errors.New("NVML_ERROR_NOT_SUPPORTED"),
	}
	provider := NewProvider(&processBinding{devices: []nvmlDevice{device}}, nil)

	scan, err := provider.InspectDeviceProcesses(context.Background(), nvmlProbe())
	if err != nil {
		t.Fatalf("InspectDeviceProcesses: %v", err)
	}
	want := "per-process utilization on GPU-a: nvmlDeviceGetProcessUtilization failed: NVML_ERROR_NOT_SUPPORTED"
	if len(scan.SourceNotes) != 1 || scan.SourceNotes[0] != want {
		t.Fatalf("source notes = %v, want [%s]", scan.SourceNotes, want)
	}
	if len(scan.Processes) != 1 || scan.Processes[0].SMUtilizationPercent != nil {
		t.Fatalf("processes = %v, want the occupant listed with nil utilization", scan.Processes)
	}
}

func TestInspectDeviceProcessesWithNVMLNotesABindingWithoutTheTables(t *testing.T) {
	// A binding whose devices do not implement the process tables produces
	// one note per table, rather than silence that would read as
	// an idle GPU.
	device := &tablelessDevice{uuid: "GPU-a", name: "NVIDIA H100"}
	provider := NewProvider(&processBinding{devices: []nvmlDevice{device}}, nil)

	scan, err := provider.InspectDeviceProcesses(context.Background(), nvmlProbe())
	if err != nil {
		t.Fatalf("InspectDeviceProcesses: %v", err)
	}
	if len(scan.Processes) != 0 {
		t.Fatalf("processes = %v, want none", scan.Processes)
	}
	want := []string{
		"per-process utilization on GPU-a: this NVML binding has no nvmlDeviceGetProcessUtilization, so utilization was not sampled",
		"compute on GPU-a: this NVML binding has no nvmlDeviceGetComputeRunningProcesses, so those occupants were not sampled",
		"mps_compute on GPU-a: this NVML binding has no nvmlDeviceGetMPSComputeRunningProcesses, so those occupants were not sampled",
		"graphics on GPU-a: this NVML binding has no nvmlDeviceGetGraphicsRunningProcesses, so those occupants were not sampled",
	}
	if strings.Join(scan.SourceNotes, "\n") != strings.Join(want, "\n") {
		t.Fatalf("source notes = %v\nwant %v", scan.SourceNotes, want)
	}
}

func TestInspectDeviceProcessesWithNVMLNotesATableThatFailed(t *testing.T) {
	// Not supported, insufficient buffer, or a driver that refuses the query:
	// each is a reason the list is incomplete, and incomplete has to be
	// visible — a missing MPS client looks exactly like no client.
	device := &processDevice{
		uuid:       "GPU-a",
		name:       "NVIDIA H100",
		computeErr: errors.New("NVML_ERROR_NOT_SUPPORTED"),
	}
	provider := NewProvider(&processBinding{devices: []nvmlDevice{device}}, nil)

	scan, err := provider.InspectDeviceProcesses(context.Background(), nvmlProbe())
	if err != nil {
		t.Fatalf("InspectDeviceProcesses: %v", err)
	}
	want := strings.Join([]string{
		"per-process utilization on GPU-a: this NVML binding has no nvmlDeviceGetProcessUtilization, so utilization was not sampled",
		"compute on GPU-a: nvmlDeviceGetComputeRunningProcesses failed: NVML_ERROR_NOT_SUPPORTED",
	}, "\n")
	if strings.Join(scan.SourceNotes, "\n") != want {
		t.Fatalf("source notes = %v\nwant %s", scan.SourceNotes, want)
	}
}

func TestInspectDeviceProcessesWithNVMLNotesAnEntryThatNamesNoProcess(t *testing.T) {
	device := &processDevice{
		uuid:    "GPU-a",
		name:    "NVIDIA H100",
		compute: []deviceProcessEntry{{ProcessID: 0, UsedMemoryBytes: memoryPointer(1 << 30)}},
	}
	provider := NewProvider(&processBinding{devices: []nvmlDevice{device}}, nil)

	scan, err := provider.InspectDeviceProcesses(context.Background(), nvmlProbe())
	if err != nil {
		t.Fatalf("InspectDeviceProcesses: %v", err)
	}
	want := strings.Join([]string{
		"per-process utilization on GPU-a: this NVML binding has no nvmlDeviceGetProcessUtilization, so utilization was not sampled",
		"compute on GPU-a: NVML reported an entry with pid 0, which names no process; the driver does not always know who opened the context",
	}, "\n")
	if strings.Join(scan.SourceNotes, "\n") != want {
		t.Fatalf("source notes = %v\nwant %s", scan.SourceNotes, want)
	}
	if len(scan.Processes) != 0 {
		t.Fatalf("processes = %v, want none", scan.Processes)
	}
}

func TestInspectDeviceProcessesWithNVMLReportsBindingFailures(t *testing.T) {
	provider := NewProvider(&processBinding{countErr: errors.New("NVML could not count devices")}, nil)

	_, err := provider.InspectDeviceProcesses(context.Background(), nvmlProbe())
	if err == nil || !strings.Contains(err.Error(), "could not count NVIDIA GPUs through NVML") {
		t.Fatalf("error = %v, want the count failure wrapped", err)
	}
}

func TestInspectDeviceProcessesRefusesAnUnprobedBackend(t *testing.T) {
	provider := NewProvider(&processBinding{}, nil)

	_, err := provider.InspectDeviceProcesses(context.Background(), hardware.ProviderDetection{})
	want := "the NVIDIA provider reports no accessible device, so it cannot report the processes holding them; `node hardware list` shows why the provider itself failed"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want the verbatim unprobed-backend refusal", err)
	}
}

func withSmiOutput(t *testing.T, output []byte, err error) {
	t.Helper()
	real := execSmiComputeAppsOutput
	execSmiComputeAppsOutput = func() ([]byte, error) { return output, err }
	t.Cleanup(func() { execSmiComputeAppsOutput = real })
}

func TestInspectDeviceProcessesWithSMIParsesTheComputeAppsQuery(t *testing.T) {
	output := []byte(strings.Join([]string{
		"GPU-a, 4124, \"python3, train.py\", 1024",
		"GPU-a, 4125, [N/A], 0",
		"GPU-b, 4126, nvidia-smi, N/A",
	}, "\n"))
	withSmiOutput(t, output, nil)
	provider := NewProvider(&processBinding{}, nil)

	scan, err := provider.InspectDeviceProcesses(context.Background(), smiProbe())
	if err != nil {
		t.Fatalf("InspectDeviceProcesses: %v", err)
	}
	if len(scan.Processes) != 3 {
		t.Fatalf("processes = %v, want the three rows", scan.Processes)
	}
	first := scan.Processes[0]
	if first.ComputeDeviceID != "GPU-a" || first.ProcessID != 4124 {
		t.Fatalf("first observation = %v, want GPU-a pid 4124", first)
	}
	if first.ReportedProcessName == nil || *first.ReportedProcessName != "python3, train.py" {
		t.Fatalf("reported process name = %v, want the quoted name with its comma intact", first.ReportedProcessName)
	}
	if first.UsedDeviceMemoryBytes == nil || *first.UsedDeviceMemoryBytes != 1024*1024*1024 {
		t.Fatalf("used memory = %v, want 1024 MiB in bytes", first.UsedDeviceMemoryBytes)
	}
	second := scan.Processes[1]
	if second.ReportedProcessName != nil {
		t.Fatalf("second reported process name = %v, want nil for [N/A]", second.ReportedProcessName)
	}
	if second.UsedDeviceMemoryBytes == nil || *second.UsedDeviceMemoryBytes != 0 {
		t.Fatalf("second used memory = %v, want a real zero", second.UsedDeviceMemoryBytes)
	}
	third := scan.Processes[2]
	if third.UsedDeviceMemoryBytes != nil {
		t.Fatalf("third used memory = %v, want nil for N/A", third.UsedDeviceMemoryBytes)
	}
	if third.Attribution != computedeviceprocesses.AttributionCompute {
		t.Fatalf("third attribution = %q, want compute: nvidia-smi sees compute contexts only", third.Attribution)
	}
	// The answer always carries the notes that this backend is blind to MPS
	// and desktop clients and reports no per-process utilization.
	notes := strings.Join(scan.SourceNotes, "\n")
	if !strings.Contains(notes, "nvidia-smi reports compute contexts only: MPS clients and desktop clients were not sampled") {
		t.Fatalf("source notes = %v, want the compute-contexts-only note", scan.SourceNotes)
	}
	if !strings.Contains(notes, "nvidia-smi reports no per-process utilization, so those samples were not taken") {
		t.Fatalf("source notes = %v, want the no-utilization note", scan.SourceNotes)
	}
}

func TestInspectDeviceProcessesWithSMINotesARowItCannotRead(t *testing.T) {
	withSmiOutput(t, []byte("GPU-a, 4124, engine, 512, extra\n"), nil)
	provider := NewProvider(&processBinding{}, nil)

	scan, err := provider.InspectDeviceProcesses(context.Background(), smiProbe())
	if err != nil {
		t.Fatalf("InspectDeviceProcesses: %v", err)
	}
	if len(scan.Processes) != 0 {
		t.Fatalf("processes = %v, want none", scan.Processes)
	}
	if len(scan.SourceNotes) != 3 {
		t.Fatalf("source notes = %v, want the unreadable row and both backend notes", scan.SourceNotes)
	}
	if !strings.HasPrefix(scan.SourceNotes[0], "nvidia-smi reported a row this tool cannot read: ") {
		t.Fatalf("first source note = %q, want the unreadable-row note", scan.SourceNotes[0])
	}
}

func TestInspectDeviceProcessesWithSMINotesAProcessThatNamesNoPID(t *testing.T) {
	withSmiOutput(t, []byte("GPU-a, not-a-pid, engine, 512\n"), nil)
	provider := NewProvider(&processBinding{}, nil)

	scan, err := provider.InspectDeviceProcesses(context.Background(), smiProbe())
	if err != nil {
		t.Fatalf("InspectDeviceProcesses: %v", err)
	}
	want := "GPU-a: nvidia-smi reported process \"not-a-pid\", which names no pid"
	if scan.SourceNotes[0] != want {
		t.Fatalf("first source note = %q, want %q", scan.SourceNotes[0], want)
	}
}

func TestInspectDeviceProcessesWithSMIReportsTheExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the exit-error fabrication needs a POSIX shell")
	}
	// A real exit error from a real failing command, so the seam carries the
	// same *exec.ExitError nvidia-smi itself would.
	failing := exec.CommandContext(t.Context(), "sh", "-c", "echo 'Unable to determine the device handle' >&2; exit 9")
	_, err := failing.Output()
	if err == nil {
		t.Fatalf("the fabricated nvidia-smi failure did not fail")
	}
	withSmiOutput(t, nil, err)
	provider := NewProvider(&processBinding{}, nil)

	_, err = provider.InspectDeviceProcesses(context.Background(), smiProbe())
	want := "nvidia-smi --query-compute-apps exited with code 9: Unable to determine the device handle"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

func TestInspectDeviceProcessesWithSMIReportsAMissingBinary(t *testing.T) {
	withSmiOutput(t, nil, errors.New("exec: nvidia-smi: executable file not found in $PATH"))
	provider := NewProvider(&processBinding{}, nil)

	_, err := provider.InspectDeviceProcesses(context.Background(), smiProbe())
	if err == nil || !strings.Contains(err.Error(), "nvidia-smi is not installed") {
		t.Fatalf("error = %v, want the not-installed reason", err)
	}
}

func (noHealthCounters) enforcedPowerLimitMilliwatts() (uint32, error) {
	return 0, errCounterNotSupported
}
func (noHealthCounters) pcieLinkGeneration(bool) (uint32, error) { return 0, errCounterNotSupported }
func (noHealthCounters) pcieLinkWidth(bool) (uint32, error)      { return 0, errCounterNotSupported }
func (noHealthCounters) fanSpeedPercent() (uint32, error)        { return 0, errCounterNotSupported }
func (noHealthCounters) performanceState() (uint32, error)       { return 0, errCounterNotSupported }
func (noHealthCounters) powerLimitDefaultMilliwatts() (uint32, error) {
	return 0, errCounterNotSupported
}
func (noHealthCounters) powerLimitRangeMilliwatts() (uint32, uint32, error) {
	return 0, 0, errCounterNotSupported
}
func (noHealthCounters) temperatureThresholdCelsius(bool) (uint32, error) {
	return 0, errCounterNotSupported
}
func (noHealthCounters) vbiosVersion() (string, error)          { return "", errCounterNotSupported }
func (noHealthCounters) maxClockMegaHertz(bool) (uint32, error) { return 0, errCounterNotSupported }
