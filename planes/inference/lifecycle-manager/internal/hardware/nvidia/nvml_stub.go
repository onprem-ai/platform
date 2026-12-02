//go:build !linux

// Package nvidia reports NVML as unavailable on platforms without the
// NVIDIA userspace library.
package nvidia

import "fmt"

type stubBinding struct{}

func defaultBinding() nvmlBinding { return &stubBinding{} }

func (b *stubBinding) initialize() error {
	return fmt.Errorf("NVML is unavailable on this operating system")
}

func (b *stubBinding) shutdown() {}

func (b *stubBinding) deviceCount() (int, error) {
	return 0, fmt.Errorf("NVML is unavailable on this operating system")
}

func (b *stubBinding) deviceByIndex(int) (nvmlDevice, error) {
	return nil, fmt.Errorf("NVML is unavailable on this operating system")
}

func (b *stubBinding) systemDriverVersion() (string, error) {
	return "", fmt.Errorf("NVML is unavailable on this operating system")
}

func (b *stubBinding) systemNVMLVersion() (string, error) {
	return "", fmt.Errorf("NVML is unavailable on this operating system")
}

func (b *stubBinding) systemCudaDriverVersion() (uint32, error) {
	return 0, fmt.Errorf("NVML is unavailable on this operating system")
}
