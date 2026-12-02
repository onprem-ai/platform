package hardware

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// MachineMemory is the machine's RAM and swap at one moment, as the kernel
// states them in /proc/meminfo.
type MachineMemory struct {
	// AvailableBytes is MemAvailable: what the kernel can hand to a new
	// allocation without swapping, page cache it would drop included.
	AvailableBytes uint64
	// TotalBytes is MemTotal.
	TotalBytes uint64
	// SwapFreeBytes and SwapTotalBytes are SwapFree and SwapTotal; a machine
	// with no swap configured reports zero for both, which is a real reading.
	SwapFreeBytes  uint64
	SwapTotalBytes uint64
}

// ReadMachineMemory reads the machine's RAM and swap now from the running
// kernel. /proc/meminfo is kernel memory: the read cannot block, so it runs
// inline wherever it is called.
func ReadMachineMemory() (MachineMemory, error) {
	return readMachineMemory("/proc")
}

// readMachineMemory is ReadMachineMemory over an explicit /proc root, so
// tests fabricate the kernel's answer. A line the kernel did not write is
// an error naming it, never an estimate: a kernel older than 3.14 has no
// MemAvailable, and a figure computed in its place would read as the
// kernel's own.
func readMachineMemory(procRoot string) (MachineMemory, error) {
	path := filepath.Join(procRoot, "meminfo")
	content, err := os.ReadFile(path) //nolint:gosec // a fixed file under a configured /proc root
	if err != nil {
		return MachineMemory{}, fmt.Errorf("could not read %s: %w", path, err)
	}
	values := map[string]uint64{}
	scanner := bufio.NewScanner(bytes.NewReader(content))
	for scanner.Scan() {
		name, rest, found := strings.Cut(scanner.Text(), ":")
		if !found {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		value, parseErr := strconv.ParseUint(fields[0], 10, 64)
		if parseErr != nil {
			continue
		}
		if len(fields) > 1 && fields[1] == "kB" {
			value *= 1024
		}
		values[name] = value
	}
	memory := MachineMemory{}
	for _, field := range []struct {
		name  string
		value *uint64
	}{
		{"MemAvailable", &memory.AvailableBytes},
		{"MemTotal", &memory.TotalBytes},
		{"SwapFree", &memory.SwapFreeBytes},
		{"SwapTotal", &memory.SwapTotalBytes},
	} {
		value, present := values[field.name]
		if !present {
			return MachineMemory{}, fmt.Errorf("%s names no %s line", path, field.name)
		}
		*field.value = value
	}
	return memory, nil
}
