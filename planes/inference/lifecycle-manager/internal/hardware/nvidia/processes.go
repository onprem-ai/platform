// The per-device process observation over NVML and nvidia-smi: who holds
// each NVIDIA GPU right now. Available through both access backends,
// because a node whose NVML binding is broken still has nvidia-smi, and an
// operator running this tool is usually standing in front of the one machine
// where the usual path is not working.

package nvidia

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/computedeviceprocesses"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

// deviceProcessEntry is one entry NVML reported from one per-device process
// table. UsedMemoryBytes is nil when the driver would not say how much
// device memory the process holds; zero is a real reading, and the two are
// different facts on the wire.
type deviceProcessEntry struct {
	ProcessID       uint32
	UsedMemoryBytes *uint64
}

// deviceProcessTables is the per-device NVML process seam: the three tables
// NVML keeps — compute, MPS compute, and graphics — each naming the
// processes holding a context on one device. One table is not enough: an
// MPS client holds memory but appears in the MPS table only, and a desktop
// context is neither, which is how a monitor plugged into an inference node
// becomes visible. The real NVML binding's devices implement it; tests
// provide fakes, and a device that does not implement it produces the
// "this NVML binding has no <call>" note rather than silence.
type deviceProcessTables interface {
	computeRunningProcesses() ([]deviceProcessEntry, error)
	mpsComputeRunningProcesses() ([]deviceProcessEntry, error)
	graphicsRunningProcesses() ([]deviceProcessEntry, error)
}

// deviceProcessUtilization is the per-device utilization seam: NVML's
// per-process utilization samples — the share of the sample period each
// process's kernels kept the SMs, the memory bus, and the encode and decode
// engines busy. The same PIDs the three tables name are the ones the sample
// scores, so the two are asked side by side; a device that does not
// implement it and a driver that holds no sample for anyone right now each
// produce their own note rather than silence, the same rule the tables
// follow.
type deviceProcessUtilization interface {
	processUtilization() ([]deviceProcessUtilizationEntry, error)
}

// deviceProcessUtilizationEntry is one process's utilization sample on one
// device, the per-process counterpart of the device-level utilization
// rates. TimeStamp is the sample's own clock, used to keep each PID's
// newest sample when the driver retains a window of them.
type deviceProcessUtilizationEntry struct {
	ProcessID                         uint32
	TimeStamp                         uint64
	SMUtilizationPercent              float64
	MemoryBandwidthUtilizationPercent float64
	EncoderUtilizationPercent         float64
	DecoderUtilizationPercent         float64
}

// nvmlProcessTables lists the three NVML process tables in order, each with
// the attribution its occupants carry and the NVML call the notes name when
// a table could not be asked.
var nvmlProcessTables = []struct {
	attribution computedeviceprocesses.DeviceProcessAttribution
	nvmlCall    string
	entries     func(device deviceProcessTables) ([]deviceProcessEntry, error)
}{
	{
		attribution: computedeviceprocesses.AttributionCompute,
		nvmlCall:    "nvmlDeviceGetComputeRunningProcesses",
		entries: func(device deviceProcessTables) ([]deviceProcessEntry, error) {
			return device.computeRunningProcesses()
		},
	},
	{
		attribution: computedeviceprocesses.AttributionMPSCompute,
		nvmlCall:    "nvmlDeviceGetMPSComputeRunningProcesses",
		entries: func(device deviceProcessTables) ([]deviceProcessEntry, error) {
			return device.mpsComputeRunningProcesses()
		},
	},
	{
		attribution: computedeviceprocesses.AttributionGraphics,
		nvmlCall:    "nvmlDeviceGetGraphicsRunningProcesses",
		entries: func(device deviceProcessTables) ([]deviceProcessEntry, error) {
			return device.graphicsRunningProcesses()
		},
	},
}

// InspectDeviceProcesses lists the processes holding each NVIDIA GPU
// through the probed backend: NVML's three per-device tables when NVML is the
// backend, nvidia-smi's compute-apps query otherwise. The provider must
// have been probed (the probe initializes the backend) — the same contract
// Discover and Sample hold.
func (p *Provider) InspectDeviceProcesses(
	ctx context.Context,
	detection hardware.ProviderDetection,
) (computedeviceprocesses.ComputeDeviceProcessScan, error) {
	switch detection.AccessBackend {
	case backendNVML:
		return p.deviceProcessesWithNVML()
	case backendSMI:
		return deviceProcessesWithSmi()
	default:
		return computedeviceprocesses.ComputeDeviceProcessScan{}, fmt.Errorf(
			"the NVIDIA provider reports no accessible device, so it cannot report the processes holding them; `node hardware list` shows why the provider itself failed")
	}
}

// deviceProcessesWithNVML walks every device's three process tables and the
// per-process utilization sample: a table the binding cannot answer and an
// entry that names no process both become notes, because incomplete has to
// be visible — a missing MPS client looks exactly like no client. The
// utilization sample is asked once per device and attached to the table
// entries by PID; a process the sample carries nothing for keeps nil
// utilization, which is a different fact from a zero one.
func (p *Provider) deviceProcessesWithNVML() (computedeviceprocesses.ComputeDeviceProcessScan, error) {
	count, err := p.binding.deviceCount()
	if err != nil {
		return computedeviceprocesses.ComputeDeviceProcessScan{}, fmt.Errorf("could not count NVIDIA GPUs through NVML: %w", err)
	}
	var processes []computedeviceprocesses.ComputeDeviceProcessObservation
	var notes []string
	for index := range count {
		device, err := p.binding.deviceByIndex(index)
		if err != nil {
			return computedeviceprocesses.ComputeDeviceProcessScan{}, fmt.Errorf("could not open NVIDIA GPU %d through NVML: %w", index, err)
		}
		computeDeviceID, err := device.UUID()
		if err != nil {
			return computedeviceprocesses.ComputeDeviceProcessScan{}, fmt.Errorf("could not read the UUID of NVIDIA GPU %d: %w", index, err)
		}
		utilizationByPID, err := deviceProcessUtilizationByPID(device, computeDeviceID, &notes)
		if err != nil {
			return computedeviceprocesses.ComputeDeviceProcessScan{}, err
		}
		tables, hasTables := device.(deviceProcessTables)
		for _, table := range nvmlProcessTables {
			if !hasTables {
				notes = append(notes, fmt.Sprintf(
					"%s on %s: this NVML binding has no %s, so those occupants were not sampled",
					table.attribution, computeDeviceID, table.nvmlCall))
				continue
			}
			entries, err := table.entries(tables)
			if err != nil {
				// Not supported, insufficient buffer, or a driver that
				// refuses the query: each is a reason the list is incomplete.
				notes = append(notes, fmt.Sprintf(
					"%s on %s: %s failed: %v", table.attribution, computeDeviceID, table.nvmlCall, err))
				continue
			}
			for _, entry := range entries {
				if entry.ProcessID <= 0 {
					notes = append(notes, fmt.Sprintf(
						"%s on %s: NVML reported an entry with pid %d, which names no process; the driver does not always know who opened the context",
						table.attribution, computeDeviceID, entry.ProcessID))
					continue
				}
				observation := computedeviceprocesses.ComputeDeviceProcessObservation{
					ComputeDeviceID:       computeDeviceID,
					Attribution:           table.attribution,
					ProcessID:             int(entry.ProcessID),
					UsedDeviceMemoryBytes: entry.UsedMemoryBytes,
				}
				if sample, sampled := utilizationByPID[entry.ProcessID]; sampled {
					sm := sample.SMUtilizationPercent
					memory := sample.MemoryBandwidthUtilizationPercent
					encoder := sample.EncoderUtilizationPercent
					decoder := sample.DecoderUtilizationPercent
					observation.SMUtilizationPercent = &sm
					observation.MemoryBandwidthUtilizationPercent = &memory
					observation.EncoderUtilizationPercent = &encoder
					observation.DecoderUtilizationPercent = &decoder
				}
				processes = append(processes, observation)
			}
		}
	}
	return computedeviceprocesses.ComputeDeviceProcessScan{
		Processes:   processes,
		SourceNotes: dedupeProcessNotes(notes),
	}, nil
}

// deviceProcessUtilizationByPID asks one device's per-process utilization
// sample and keys it by PID, keeping each PID's newest sample — the driver
// retains a window of samples, and the newest one is the point sample this
// walk reports. A binding without the call, a driver that refuses it, and
// a driver that simply holds no sample for anyone right now (the idle
// card's answer, which nvidia-smi pmon renders as dashes) each become
// their own note, never silence.
func deviceProcessUtilizationByPID(
	device nvmlDevice,
	computeDeviceID string,
	notes *[]string,
) (map[uint32]deviceProcessUtilizationEntry, error) {
	sampler, canSample := device.(deviceProcessUtilization)
	if !canSample {
		*notes = append(*notes, fmt.Sprintf(
			"per-process utilization on %s: this NVML binding has no nvmlDeviceGetProcessUtilization, so utilization was not sampled",
			computeDeviceID))
		return map[uint32]deviceProcessUtilizationEntry{}, nil
	}
	samples, err := sampler.processUtilization()
	if err != nil {
		*notes = append(*notes, fmt.Sprintf(
			"per-process utilization on %s: nvmlDeviceGetProcessUtilization failed: %v",
			computeDeviceID, err))
		return map[uint32]deviceProcessUtilizationEntry{}, nil
	}
	byPID := map[uint32]deviceProcessUtilizationEntry{}
	timestampByPID := map[uint32]uint64{}
	namelessSamples := 0
	for _, sample := range samples {
		if sample.ProcessID <= 0 {
			namelessSamples++
			continue
		}
		if _, seen := byPID[sample.ProcessID]; !seen || sample.TimeStamp >= timestampByPID[sample.ProcessID] {
			byPID[sample.ProcessID] = sample
			timestampByPID[sample.ProcessID] = sample.TimeStamp
		}
	}
	// A successful ask that names no process is a fact the operator must be
	// able to tell apart from a failed one: nobody being sampled while the
	// card sits idle is the driver's normal answer, while samples that
	// carry pid 0 are the driver not knowing who ran the kernels — the
	// tables' own rule for the same shape.
	if len(byPID) == 0 {
		if namelessSamples > 0 {
			*notes = append(*notes, fmt.Sprintf(
				"per-process utilization on %s: NVML reported %d utilization samples with pid 0, which name no process; the driver does not always know who ran the kernels, so utilization was not sampled",
				computeDeviceID, namelessSamples))
		} else {
			*notes = append(*notes, fmt.Sprintf(
				"per-process utilization on %s: the driver retained no utilization sample for any process at sample time (an idle card's answer; nvidia-smi pmon shows dashes for the same), so utilization was not sampled",
				computeDeviceID))
		}
	}
	return byPID, nil
}

// deviceProcessesWithSmi parses nvidia-smi's compute-apps query: every
// occupant carries the compute attribution, the process name survives when
// nvidia-smi gave one,
// and the answer always carries the note that compute contexts are all this
// backend can see.
func deviceProcessesWithSmi() (computedeviceprocesses.ComputeDeviceProcessScan, error) {
	rows, err := queryComputeApps()
	if err != nil {
		return computedeviceprocesses.ComputeDeviceProcessScan{}, err
	}
	var processes []computedeviceprocesses.ComputeDeviceProcessObservation
	var notes []string
	for _, row := range rows {
		if len(row) != 4 {
			notes = append(notes, fmt.Sprintf("nvidia-smi reported a row this tool cannot read: %q", row))
			continue
		}
		computeDeviceID := strings.TrimSpace(row[0])
		processText := strings.TrimSpace(row[1])
		processName := strings.TrimSpace(row[2])
		memoryText := strings.TrimSpace(row[3])
		if !allDigits(processText) {
			notes = append(notes, fmt.Sprintf(
				"%s: nvidia-smi reported process %q, which names no pid", computeDeviceID, processText))
			continue
		}
		processID, _ := strconv.Atoi(processText)
		var reportedName *string
		if processName != "" && processName != "[N/A]" {
			reportedName = &processName
		}
		processes = append(processes, computedeviceprocesses.ComputeDeviceProcessObservation{
			ComputeDeviceID:       computeDeviceID,
			Attribution:           computedeviceprocesses.AttributionCompute,
			ProcessID:             processID,
			UsedDeviceMemoryBytes: smiMebibytes(memoryText),
			ReportedProcessName:   reportedName,
		})
	}
	notes = append(notes,
		"nvidia-smi reports compute contexts only: MPS clients and desktop clients were not sampled",
		"nvidia-smi reports no per-process utilization, so those samples were not taken")
	return computedeviceprocesses.ComputeDeviceProcessScan{
		Processes:   processes,
		SourceNotes: dedupeProcessNotes(notes),
	}, nil
}

// execSmiComputeAppsOutput is the nvidia-smi compute-apps seam, injectable
// for tests, in the style of the existing execSmiOutput seam; it is separate
// because the compute-apps query is a different flag from --query-gpu.
var execSmiComputeAppsOutput = func() ([]byte, error) {
	return exec.Command("nvidia-smi", "--query-compute-apps="+smiProcessQuery, smiQueryArgs).Output()
}

// queryComputeApps runs nvidia-smi's compute-apps query and parses its CSV
// rows: quoted fields are
// honoured (a process name may contain a comma), and an unreadable row is
// noted by the caller rather than silently skipped.
func queryComputeApps() ([][]string, error) {
	output, err := execSmiComputeAppsOutput()
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return nil, fmt.Errorf("nvidia-smi --query-compute-apps exited with code %d: %s",
				exitError.ExitCode(), strings.TrimSpace(string(exitError.Stderr)))
		}
		return nil, fmt.Errorf("nvidia-smi is not installed: %w", err)
	}
	reader := csv.NewReader(bytes.NewReader(output))
	// Variable column counts: a malformed row is the caller's note, not a
	// parse failure. TrimLeadingSpace skips the space after each comma in
	// nvidia-smi's output.
	reader.FieldsPerRecord = -1
	reader.TrimLeadingSpace = true
	return reader.ReadAll()
}

// smiMebibytes converts a MiB column to bytes; a column that is not a plain
// digit count means the tool would not say, which is nil, not zero.
func smiMebibytes(column string) *uint64 {
	if !allDigits(column) {
		return nil
	}
	value, err := strconv.ParseUint(column, 10, 64)
	if err != nil {
		return nil
	}
	bytes := value * 1024 * 1024
	return &bytes
}

func allDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

// dedupeProcessNotes keeps the first occurrence of each note, in order.
func dedupeProcessNotes(notes []string) []string {
	seen := map[string]bool{}
	var result []string
	for _, note := range notes {
		if !seen[note] {
			seen[note] = true
			result = append(result, note)
		}
	}
	return result
}
