package hardware

import (
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/mem"
)

// cpuCounts and memoryTotals are the reads, injectable for tests.
var (
	cpuCounts    = cpu.Counts
	virtualTotal = func() (uint64, error) {
		memory, err := mem.VirtualMemory()
		if err != nil {
			return 0, err
		}
		return memory.Total, nil
	}
	swapTotal = func() (uint64, error) {
		swap, err := mem.SwapMemory()
		if err != nil {
			return 0, err
		}
		return swap.Total, nil
	}
)

// cpuAndMemoryTotals reads the machine's hardware threads, physical cores,
// memory, and swap space as installed. A count the operating system does not
// report is nil, never zero; a machine with no swap configured reports a swap
// total of zero, which is a real reading.
func cpuAndMemoryTotals() (logicalCPUs, physicalCores *uint32, memoryTotal, swapTotalBytes *uint64) {
	if count, err := cpuCounts(true); err == nil && count > 0 {
		value := uint32(count) //nolint:gosec // a CPU count is small and positive
		logicalCPUs = &value
	}
	if count, err := cpuCounts(false); err == nil && count > 0 {
		value := uint32(count) //nolint:gosec // a core count is small and positive
		physicalCores = &value
	}
	if total, err := virtualTotal(); err == nil && total > 0 {
		memoryTotal = &total
	}
	if total, err := swapTotal(); err == nil {
		swapTotalBytes = &total
	}
	return logicalCPUs, physicalCores, memoryTotal, swapTotalBytes
}
