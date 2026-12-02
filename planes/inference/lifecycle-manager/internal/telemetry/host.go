package telemetry

import (
	"fmt"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

// filesystemUsageUnreadableCode names a filesystem the node could not
// measure; its message carries the mount point and the operating system's
// reason (typically a mount point the node's account may not read).
const filesystemUsageUnreadableCode = "inference-node-filesystem-usage-unreadable"

// filesystemUsages is the storage usage seam, injectable for tests.
var filesystemUsages = hardware.FilesystemUsages

// collectHostTelemetry samples the host: cpu.Percent(0, false) is a
// non-blocking delta since the previous call (zero on the first call of a
// process), the memory numbers come from the operating system's view of this
// node, and every local filesystem's usage is measured now. A filesystem the
// node cannot measure is reported with its reason; the mount table itself
// failing fails the sample, like the CPU and memory reads.
func collectHostTelemetry() (*platformv1.HostTelemetry, error) {
	percentages, err := cpu.Percent(0, false)
	if err != nil {
		return nil, fmt.Errorf("could not sample the inference node's CPU utilization: %w", err)
	}
	cpuUtilization := 0.0
	if len(percentages) > 0 {
		cpuUtilization = percentages[0]
	}
	virtualMemory, err := mem.VirtualMemory()
	if err != nil {
		return nil, fmt.Errorf("could not sample the inference node's memory: %w", err)
	}
	usages, err := filesystemUsages()
	if err != nil {
		return nil, fmt.Errorf("could not sample the inference node's storage: %w", err)
	}
	host := &platformv1.HostTelemetry{
		CpuUtilizationPercent:    cpuUtilization,
		MemoryTotalBytes:         virtualMemory.Total,
		MemoryUsedBytes:          virtualMemory.Used,
		MemoryUtilizationPercent: virtualMemory.UsedPercent,
	}
	// Swap in use; left absent when the operating system will not say.
	if swap, err := mem.SwapMemory(); err == nil {
		used := swap.Used
		host.SwapUsedBytes = &used
	}
	for _, usage := range usages {
		entry := &platformv1.FilesystemUsage{
			Device:         usage.Device,
			TotalBytes:     usage.TotalBytes,
			UsedBytes:      usage.UsedBytes,
			AvailableBytes: usage.AvailableBytes,
			UsedPercent:    usage.UsedPercent,
			InodesTotal:    usage.InodesTotal,
			InodesFree:     usage.InodesFree,
		}
		if usage.Error != "" {
			entry.Error = &platformv1.ErrorDetail{
				Code:      filesystemUsageUnreadableCode,
				Message:   usage.Error,
				Retryable: true,
			}
		}
		host.FilesystemUsage = append(host.FilesystemUsage, entry)
	}
	return host, nil
}
