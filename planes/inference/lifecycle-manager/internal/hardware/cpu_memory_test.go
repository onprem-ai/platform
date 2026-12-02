package hardware

import (
	"errors"
	"testing"
)

func TestCPUAndMemoryTotalsReadEachAndLeaveAnUnreadableOneAbsent(t *testing.T) {
	originalCounts, originalMemory, originalSwap := cpuCounts, virtualTotal, swapTotal
	t.Cleanup(func() { cpuCounts, virtualTotal, swapTotal = originalCounts, originalMemory, originalSwap })

	cpuCounts = func(logical bool) (int, error) {
		if logical {
			return 32, nil
		}
		return 16, nil
	}
	virtualTotal = func() (uint64, error) { return 128 << 30, nil }
	swapTotal = func() (uint64, error) { return 0, nil }
	threads, cores, memory, swap := cpuAndMemoryTotals()
	if *threads != 32 || *cores != 16 || *memory != 128<<30 {
		t.Fatalf("threads=%v cores=%v memory=%v", *threads, *cores, *memory)
	}
	// No swap configured is a real zero, not an absence.
	if swap == nil || *swap != 0 {
		t.Fatalf("swap = %v, want a reading of 0", swap)
	}

	cpuCounts = func(bool) (int, error) { return 0, errors.New("not readable") }
	virtualTotal = func() (uint64, error) { return 0, errors.New("not readable") }
	swapTotal = func() (uint64, error) { return 0, errors.New("not readable") }
	threads, cores, memory, swap = cpuAndMemoryTotals()
	if threads != nil || cores != nil || memory != nil || swap != nil {
		t.Fatalf("an unreadable count must be absent, got %v %v %v %v", threads, cores, memory, swap)
	}
}
