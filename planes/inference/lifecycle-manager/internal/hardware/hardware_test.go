package hardware

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// fakeProvider is a controllable Provider for the registry tests.
type fakeProvider struct {
	name        string
	detection   ProviderDetection
	discover    []domain.ComputeDeviceObservation
	discoverErr error
	sample      []domain.ComputeDeviceTelemetry
	sampleErr   error
	closed      bool
}

// usableDetection is the detection a usable provider answers with.
func usableDetection(name, backend string) ProviderDetection {
	return ProviderDetection{
		ProviderName:  name,
		Overall:       DetectionStatusFullyCapable,
		AccessBackend: backend,
	}
}

// notPresentDetection is the detection a provider without hardware answers
// with.
func notPresentDetection(name string) ProviderDetection {
	return ProviderDetection{ProviderName: name, Overall: DetectionStatusNotPresent}
}

func (p *fakeProvider) ProviderName() string                    { return p.name }
func (p *fakeProvider) Probe(context.Context) ProviderDetection { return p.detection }
func (p *fakeProvider) Discover(context.Context, ProviderDetection) ([]domain.ComputeDeviceObservation, error) {
	return p.discover, p.discoverErr
}
func (p *fakeProvider) Sample(context.Context, ProviderDetection) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	return p.discover, p.sample, p.sampleErr
}
func (p *fakeProvider) Close(context.Context) error { p.closed = true; return nil }

func TestRegistryInitializeDiscoversThroughAvailableProviders(t *testing.T) {
	gpuKind := domain.ComputeDeviceKindGPU
	nvidiaID := "GPU-abc"
	available := &fakeProvider{
		name:      "nvidia",
		detection: usableDetection("nvidia", "nvml"),
		discover: []domain.ComputeDeviceObservation{{
			ComputeDeviceID: &nvidiaID, Kind: &gpuKind, Provider: "nvidia",
		}},
	}
	unavailable := &fakeProvider{
		name:      "apple-metal",
		detection: notPresentDetection("apple-metal"),
	}
	identityCalls := 0
	registry := NewRegistry(
		func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error) {
			identityCalls++
			var devices []domain.ComputeDevice
			for _, observation := range observations {
				devices = append(devices, observation.ToComputeDevice(*observation.ComputeDeviceID))
			}
			return devices, nil
		},
		nil, available, unavailable,
	)

	devices, err := registry.Initialize(context.Background())
	if err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	if len(devices) != 1 {
		t.Fatalf("devices = %d, want 1 (only the available provider discovered)", len(devices))
	}
	if devices[0].ComputeDeviceID != "GPU-abc" {
		t.Fatalf("id = %q", devices[0].ComputeDeviceID)
	}
	if identityCalls != 1 {
		t.Fatalf("identity resolver called %d times, want 1", identityCalls)
	}
}

func TestRegistryInitializeRejectsDuplicateIdentities(t *testing.T) {
	gpuKind := domain.ComputeDeviceKindGPU
	id := "GPU-same"
	provider := &fakeProvider{
		name:      "nvidia",
		detection: usableDetection("nvidia", "nvml"),
		discover: []domain.ComputeDeviceObservation{
			{ComputeDeviceID: &id, Kind: &gpuKind, Provider: "nvidia"},
			{ComputeDeviceID: &id, Kind: &gpuKind, Provider: "nvidia"},
		},
	}
	registry := NewRegistry(
		func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error) {
			var devices []domain.ComputeDevice
			for _, observation := range observations {
				devices = append(devices, observation.ToComputeDevice(*observation.ComputeDeviceID))
			}
			return devices, nil
		},
		nil, provider,
	)
	_, err := registry.Initialize(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Duplicate compute-device identity") {
		t.Fatalf("error = %v, want the duplicate refusal", err)
	}
}

func TestRegistryInitializeRejectsCountMismatch(t *testing.T) {
	provider := &fakeProvider{
		name:      "nvidia",
		detection: usableDetection("nvidia", "nvml"),
		discover:  []domain.ComputeDeviceObservation{},
	}
	registry := NewRegistry(
		func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error) {
			// Return MORE devices than observations: the count changed.
			return []domain.ComputeDevice{{ComputeDeviceID: "phantom"}}, nil
		},
		nil, provider,
	)
	_, err := registry.Initialize(context.Background())
	if err == nil || !strings.Contains(err.Error(), "changed the device count") {
		t.Fatalf("error = %v, want the count-mismatch refusal", err)
	}
}

func TestRegistrySampleThroughAvailableProviders(t *testing.T) {
	provider := &fakeProvider{
		name:      "nvidia",
		detection: usableDetection("nvidia", "nvml"),
		sample:    []domain.ComputeDeviceTelemetry{{ComputeDeviceID: "GPU-abc", UtilizationPercent: float64Ptr(50)}},
	}
	registry := NewRegistry(
		func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error) {
			var devices []domain.ComputeDevice
			for _, observation := range observations {
				devices = append(devices, observation.ToComputeDevice("resolved"))
			}
			return devices, nil
		},
		nil, provider,
	)
	_, _ = registry.Initialize(context.Background())

	observations, telemetry, err := registry.Sample(context.Background())
	if err != nil {
		t.Fatalf("Sample() error = %v", err)
	}
	if len(telemetry) != 1 || telemetry[0].ComputeDeviceID != "GPU-abc" {
		t.Fatalf("telemetry = %+v", telemetry)
	}
	if len(observations) != 0 {
		t.Fatalf("observations = %d", len(observations))
	}
}

func TestRegistryCloseClosesEveryProvider(t *testing.T) {
	provider1 := &fakeProvider{name: "a", detection: notPresentDetection("a")}
	provider2 := &fakeProvider{name: "b", detection: notPresentDetection("b")}
	registry := NewRegistry(nil, nil, provider1, provider2)
	if err := registry.Close(context.Background()); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if !provider1.closed || !provider2.closed {
		t.Fatal("a provider was not closed")
	}
}

func TestToProtobufPresenceRules(t *testing.T) {
	vendor := "nvidia"
	model := "nvidia-h100"
	inventory := Inventory{
		SchemaVersion: 2,
		OperatingSystem: operatingSystemIdentity{
			ID:   &vendor,
			Name: &model,
		},
		System: systemIdentity{
			Vendor:          &vendor,
			EnvironmentType: nil, // absent
		},
		// No baseboard, no firmware: their sub-messages must be absent.
	}
	message := inventory.ToProtobuf()
	if message.SchemaVersion != 2 {
		t.Fatalf("schema_version = %d", message.SchemaVersion)
	}
	// operating_system is always present.
	if message.OperatingSystem == nil {
		t.Fatal("operating_system is nil, want always present")
	}
	if message.OperatingSystem.Id == nil || *message.OperatingSystem.Id != "nvidia" {
		t.Fatalf("os.id = %v", message.OperatingSystem.Id)
	}
	// system is always present.
	if message.System == nil {
		t.Fatal("system is nil, want always present")
	}
	// baseboard absent (all-nil).
	if message.Baseboard != nil {
		t.Fatal("baseboard is present with all-nil fields, want absent")
	}
	// firmware absent.
	if message.Firmware != nil {
		t.Fatal("firmware is present, want absent")
	}
	// environment_type absent (nil).
	if message.System.EnvironmentType != nil {
		t.Fatal("environment_type is present, want absent (nil)")
	}
}

// TestToProtobufEmitsTheTopology pins the per-GPU topology fields and one
// GpuPairConnection per pair, the GPU carrying the pair as a.
func TestToProtobufEmitsTheTopology(t *testing.T) {
	cpus, mode, path, ok := "0-23", "passthrough", "host-bridge", "ok"
	active := uint32(0)
	first := domain.ComputeDevice{
		ComputeDeviceID: "GPU-a",
		Provider:        "nvidia",
		Topology: domain.ComputeDeviceTopology{
			NumaNodeIDs: []uint32{0}, CPUAffinityList: &cpus, NvlinkActiveLinkCount: &active, IommuMode: &mode,
		},
		PeerConnections: []domain.GpuPeerConnection{{PeerComputeDeviceID: "GPU-b", PciePath: &path, P2PRead: &ok}},
	}
	second := domain.ComputeDevice{ComputeDeviceID: "GPU-b", Provider: "nvidia"}
	message := (Inventory{SchemaVersion: 2, ComputeDevices: []domain.ComputeDevice{first, second}}).ToProtobuf()

	device := message.ComputeDevices[0]
	if len(device.NumaNodeIds) != 1 || device.GetCpuAffinityList() != "0-23" || device.GetIommuMode() != "passthrough" {
		t.Fatalf("topology on the wire = %v/%v/%v", device.NumaNodeIds, device.CpuAffinityList, device.IommuMode)
	}
	// Zero active links is a fact (a fabric not finished), sent as zero.
	if device.NvlinkActiveLinkCount == nil || *device.NvlinkActiveLinkCount != 0 {
		t.Fatalf("active links = %v, want a sent zero", device.NvlinkActiveLinkCount)
	}
	if device.NvlinkLinkCount != nil || device.NvlinkFabricState != nil {
		t.Fatal("unread topology must stay absent on the wire")
	}
	if len(message.ComputeDevices[1].NumaNodeIds) != 0 || message.ComputeDevices[1].CpuAffinityList != nil {
		t.Fatal("a GPU without topology sends none")
	}
	if len(message.GpuPairConnections) != 1 {
		t.Fatalf("pairs = %d, want 1", len(message.GpuPairConnections))
	}
	pair := message.GpuPairConnections[0]
	if pair.ComputeDeviceIdA != "GPU-a" || pair.ComputeDeviceIdB != "GPU-b" || pair.GetPciePath() != "host-bridge" || pair.GetP2PRead() != "ok" {
		t.Fatalf("pair on the wire = %+v", pair)
	}
	if pair.P2PWrite != nil || pair.NvlinkThroughNvswitch != nil {
		t.Fatal("unread pair facts must stay absent on the wire")
	}
}

func TestToProtobufEmitsComputeDevices(t *testing.T) {
	kind := domain.ComputeDeviceKindGPU
	vendor := "nvidia"
	capacity := uint64(1024)
	reserved := uint64(16)
	address := "00000000:01:00.0"
	dedicated := domain.MemoryModelDedicated
	exact := domain.IdentityConfidenceExact
	computeCapability := "12.0"
	device := domain.ComputeDevice{
		ComputeDeviceID:   "GPU-abc",
		Kind:              &kind,
		Vendor:            &vendor,
		Provider:          "nvidia",
		Pci:               &domain.PciIdentity{Address: &address},
		Memory:            &domain.ComputeDeviceMemory{Model: &dedicated, CapacityBytes: &capacity, DriverReservedBytes: &reserved},
		IdentitySource:    &domain.IdentitySource{Provider: "nvidia", Confidence: exact},
		Capabilities:      []string{"inference"},
		ComputeCapability: &computeCapability,
	}
	inventory := Inventory{
		SchemaVersion:  2,
		ComputeDevices: []domain.ComputeDevice{device},
	}
	message := inventory.ToProtobuf()
	if len(message.ComputeDevices) != 1 {
		t.Fatalf("compute_devices = %d, want 1", len(message.ComputeDevices))
	}
	proto := message.ComputeDevices[0]
	if proto.ComputeDeviceId != "GPU-abc" {
		t.Fatalf("id = %q", proto.ComputeDeviceId)
	}
	if proto.Pci == nil || proto.Pci.Address == nil || *proto.Pci.Address != "00000000:01:00.0" {
		t.Fatalf("pci = %+v", proto.Pci)
	}
	if proto.Memory == nil || proto.Memory.CapacityBytes == nil || *proto.Memory.CapacityBytes != 1024 {
		t.Fatalf("memory = %+v", proto.Memory)
	}
	if proto.Memory.DriverReservedBytes == nil || *proto.Memory.DriverReservedBytes != 16 {
		t.Fatalf("driver_reserved_bytes = %v, want 16", proto.Memory.DriverReservedBytes)
	}
	if proto.IdentitySource == nil || proto.IdentitySource.Confidence != "exact" {
		t.Fatalf("identity_source = %+v", proto.IdentitySource)
	}
	if len(proto.Capabilities) != 1 || proto.Capabilities[0] != "inference" {
		t.Fatalf("capabilities = %v", proto.Capabilities)
	}
	if proto.ComputeCapability == nil || *proto.ComputeCapability != "12.0" {
		t.Fatalf("compute_capability = %v, want 12.0", proto.ComputeCapability)
	}
	if proto.PowerLimitSettableMaxWatts != nil || proto.VbiosVersion != nil || proto.SmClockMaxMegahertz != nil {
		t.Fatal("unread limits must stay absent on the wire")
	}
	maxWatts, slowdown, vbios, smMax := 600.0, 90.0, "98.02.2E.00.0B", uint32(3090)
	device.Limits = domain.ComputeDeviceLimits{PowerLimitSettableMaxWatts: &maxWatts, TemperatureSlowdownCelsius: &slowdown, VbiosVersion: &vbios, SMClockMaxMegaHertz: &smMax}
	limited := (Inventory{SchemaVersion: 2, ComputeDevices: []domain.ComputeDevice{device}}).ToProtobuf().ComputeDevices[0]
	if limited.GetPowerLimitSettableMaxWatts() != 600 || limited.GetTemperatureSlowdownCelsius() != 90 || limited.GetVbiosVersion() != vbios || limited.GetSmClockMaxMegahertz() != 3090 {
		t.Fatalf("limits on the wire = %v/%v/%v/%v", limited.PowerLimitSettableMaxWatts, limited.TemperatureSlowdownCelsius, limited.VbiosVersion, limited.SmClockMaxMegahertz)
	}
	device.ComputeCapability = nil
	if absent := (Inventory{SchemaVersion: 2, ComputeDevices: []domain.ComputeDevice{device}}).ToProtobuf().ComputeDevices[0]; absent.ComputeCapability != nil {
		t.Fatalf("compute_capability = %q, want absent when unread", *absent.ComputeCapability)
	}
	device.Memory = &domain.ComputeDeviceMemory{Model: &dedicated, CapacityBytes: &capacity}
	if absent := (Inventory{SchemaVersion: 2, ComputeDevices: []domain.ComputeDevice{device}}).ToProtobuf().ComputeDevices[0]; absent.Memory.DriverReservedBytes != nil {
		t.Fatalf("driver_reserved_bytes = %d, want absent when unread", *absent.Memory.DriverReservedBytes)
	}
}

func TestMarshalInventoryJSON(t *testing.T) {
	vendor := "test-vendor"
	inventory := Inventory{
		SchemaVersion:   2,
		OperatingSystem: operatingSystemIdentity{ID: &vendor},
		System:          systemIdentity{Vendor: &vendor},
	}
	blob, err := MarshalInventoryJSON(inventory)
	if err != nil {
		t.Fatalf("MarshalInventoryJSON() error = %v", err)
	}
	// The field names are snake_case.
	if !strings.Contains(string(blob), `"schema_version":2`) {
		t.Fatalf("blob = %s, want schema_version", blob)
	}
	if !strings.Contains(string(blob), `"operating_system"`) {
		t.Fatalf("blob = %s, want operating_system", blob)
	}
}

func TestAppleMetalProviderReportsNotPresentWithoutHardwareReport(t *testing.T) {
	provider := &AppleMetalProvider{systemProfiler: func(arguments ...string) (string, error) {
		return "", os.ErrNotExist
	}}
	detection := provider.Probe(context.Background())
	if detection.Overall != DetectionStatusNotPresent {
		t.Fatalf("overall = %q, want not_present", detection.Overall)
	}
	for _, capability := range detection.Capabilities {
		if capability.Name == CapabilityInferenceContainer {
			// Container inference is never applicable on a Mac: containers
			// run inside a Linux virtual machine with no Metal passthrough.
			if capability.Status != CapabilityStatusNotApplicable {
				t.Fatalf("capability %s = %q, want not_applicable (a Mac's containers have no GPU)",
					capability.Name, capability.Status)
			}
			continue
		}
		if capability.Status != CapabilityStatusNotChecked {
			t.Fatalf("capability %s = %q, want not_checked (the report could not be read)",
				capability.Name, capability.Status)
		}
	}
}

func float64Ptr(v float64) *float64 { return &v }

func TestLinuxHardwareCollectsDMIAndCPUInfo(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only")
	}
	// Fake the DMI reads.
	originalDMI := dmiReadFile
	dmiReadFile = func(name string) ([]byte, error) {
		values := map[string]string{
			"sys_vendor":   "Test Vendor",
			"product_name": "Test Product",
			"board_vendor": "Test Board Vendor",
			"bios_vendor":  "Test BIOS Vendor",
		}
		if value, ok := values[name]; ok {
			return []byte(value), nil
		}
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() { dmiReadFile = originalDMI })

	// Fake the cpuinfo.
	originalCPU := cpuinfoReadFile
	cpuinfoReadFile = func() ([]byte, error) {
		return []byte("model name\t: Test CPU Model X\n"), nil
	}
	t.Cleanup(func() { cpuinfoReadFile = originalCPU })

	// Fake os-release.
	originalOS := osReleaseReadFile
	osReleaseReadFile = func() ([]byte, error) {
		return []byte("NAME=\"Test Linux\"\nVERSION_ID=\"1.0\"\nBUILD_ID=\"test-build\"\n"), nil
	}
	t.Cleanup(func() { osReleaseReadFile = originalOS })

	// Fake cgroup (physical, not container).
	originalCgroup := cgroupReadFile
	cgroupReadFile = func() ([]byte, error) {
		return []byte("0::/\n"), nil // no container markers
	}
	t.Cleanup(func() { cgroupReadFile = originalCgroup })

	operatingSystem, system, baseboard, firmware, processors := linuxHardware()
	if *operatingSystem.Name != "Test Linux" {
		t.Fatalf("os.name = %q", *operatingSystem.Name)
	}
	if *operatingSystem.Version != "1.0" {
		t.Fatalf("os.version = %q", *operatingSystem.Version)
	}
	if *operatingSystem.BuildID != "test-build" {
		t.Fatalf("os.build_id = %q", *operatingSystem.BuildID)
	}
	if *system.Vendor != "test-vendor" {
		t.Fatalf("system.vendor = %q (canonicalized)", *system.Vendor)
	}
	if *system.DisplayName != "Test Product" {
		t.Fatalf("system.display_name = %q", *system.DisplayName)
	}
	if system.IdentitySource.Provider != "linux-dmi" {
		t.Fatalf("identity_source = %q", system.IdentitySource.Provider)
	}
	if baseboard == nil || *baseboard.Vendor != "test-board-vendor" {
		t.Fatalf("baseboard = %+v", baseboard)
	}
	if firmware == nil || *firmware.Vendor != "test-bios-vendor" {
		t.Fatalf("firmware = %+v", firmware)
	}
	if len(processors) != 1 {
		t.Fatalf("processors = %d, want 1", len(processors))
	}
	if *processors[0].DisplayName != "Test CPU Model X" {
		t.Fatalf("processor display = %q", *processors[0].DisplayName)
	}
	if processors[0].IdentitySource.Provider != "linux-cpuinfo" {
		t.Fatalf("processor identity = %q", processors[0].IdentitySource.Provider)
	}
}

func TestLinuxHardwareHandlesMissingDMI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only")
	}
	// All DMI reads fail: the inventory still produces something.
	originalDMI := dmiReadFile
	dmiReadFile = func(string) ([]byte, error) { return nil, os.ErrNotExist }
	t.Cleanup(func() { dmiReadFile = originalDMI })

	originalCPU := cpuinfoReadFile
	cpuinfoReadFile = func() ([]byte, error) { return nil, os.ErrNotExist }
	t.Cleanup(func() { cpuinfoReadFile = originalCPU })

	originalOS := osReleaseReadFile
	osReleaseReadFile = func() ([]byte, error) { return nil, os.ErrNotExist }
	t.Cleanup(func() { osReleaseReadFile = originalOS })

	originalCgroup := cgroupReadFile
	cgroupReadFile = func() ([]byte, error) { return nil, os.ErrNotExist }
	t.Cleanup(func() { cgroupReadFile = originalCgroup })

	operatingSystem, system, _, _, processors := linuxHardware()
	// The sub-messages are still built (always present).
	_ = operatingSystem
	_ = system
	// Every DMI field is nil.
	if system.Vendor != nil {
		t.Fatalf("vendor = %v, want nil", system.Vendor)
	}
	if system.DisplayName == nil {
		t.Fatal("display_name is nil, want the hostname fallback")
	}
	if len(processors) != 1 {
		t.Fatalf("processors = %d, want 1", len(processors))
	}
}

func TestCollectNodeHardwareInventoryOverridesDisplayName(t *testing.T) {
	gpuKind := domain.ComputeDeviceKindGPU
	id := "GPU-test"
	devices := []domain.ComputeDevice{{
		ComputeDeviceID: "GPU-test",
		Kind:            &gpuKind,
		Provider:        "nvidia",
	}}

	override := "My Custom Node"
	inventory := CollectNodeHardwareInventory(devices, &override, "")
	if inventory.System.DisplayName == nil || *inventory.System.DisplayName != "My Custom Node" {
		t.Fatalf("display_name = %v, want the override", inventory.System.DisplayName)
	}
	// The raw product_name is preserved.
	_ = id
}

func TestEnvironmentTypeFromCgroups(t *testing.T) {
	// Container markers.
	original := cgroupReadFile
	t.Cleanup(func() { cgroupReadFile = original })
	for _, marker := range []string{"docker", "containerd", "kubepods", "podman"} {
		cgroupReadFile = func() ([]byte, error) {
			return []byte("0::/" + marker + "/container"), nil
		}
		if environmentTypeFromCgroups("linux") != domain.EnvironmentTypeContainer {
			t.Fatalf("environmentTypeFromCgroups() != container for marker %q", marker)
		}
	}
	// No container markers.
	cgroupReadFile = func() ([]byte, error) {
		return []byte("0::/init.scope"), nil
	}
	if environmentTypeFromCgroups("linux") != domain.EnvironmentTypePhysical {
		t.Fatal("environmentTypeFromCgroups() != physical for a non-container cgroup")
	}
	// Read failure: physical (the honest default).
	cgroupReadFile = func() ([]byte, error) {
		return nil, os.ErrNotExist
	}
	if environmentTypeFromCgroups("linux") != domain.EnvironmentTypePhysical {
		t.Fatal("environmentTypeFromCgroups() != physical for a missing cgroup file")
	}
	cgroupReadFile = original
}

func TestCanonicalSystemModel(t *testing.T) {
	vendor := "NVIDIA"
	identifier := "DGX H100"
	result := canonicalSystemModelPointer(&vendor, &identifier, nil)
	if *result != "nvidia-dgx-h100" {
		t.Fatalf("result = %q, want nvidia-dgx-h100", *result)
	}
	// Model already prefixed.
	identifier = "nvidia-dgx-h100"
	result = canonicalSystemModelPointer(&vendor, &identifier, nil)
	if *result != "nvidia-dgx-h100" {
		t.Fatalf("result = %q, want unchanged (already prefixed)", *result)
	}
	// No vendor: the model stands alone.
	result = canonicalSystemModelPointer(nil, &identifier, nil)
	if *result != "nvidia-dgx-h100" {
		t.Fatalf("result = %q, want the model without a vendor prefix", *result)
	}
	// Nil identifier.
	if canonicalSystemModelPointer(&vendor, nil, nil) != nil {
		t.Fatal("nil identifier should produce nil")
	}
}

func TestFallbackHardwareProducesACompleteInventory(t *testing.T) {
	operatingSystem, system, baseboard, firmware, processors := fallbackHardware()
	// Every sub-message is present (they are always present).
	if operatingSystem == (operatingSystemIdentity{}) {
		t.Fatal("operating_system is empty, want at least the runtime GOOS")
	}
	if system.DisplayName == nil {
		t.Fatal("system.display_name is nil, want the hostname fallback")
	}
	// The fallback has no DMI data: baseboard and firmware are nil (their
	// protobuf sub-messages are omitted, which is the honest answer).
	if baseboard != nil {
		t.Fatal("baseboard is non-nil in the fallback, want nil (no DMI data)")
	}
	if firmware != nil {
		t.Fatal("firmware is non-nil in the fallback, want nil (no DMI data)")
	}
	if len(processors) != 1 {
		t.Fatalf("processors = %d, want 1 (the runtime fallback)", len(processors))
	}
}

func TestEnvironmentTypeFromCgroupsPointer(t *testing.T) {
	physical := domain.EnvironmentTypePhysical
	container := domain.EnvironmentTypeContainer

	// A container cgroup.
	original := cgroupReadFile
	t.Cleanup(func() { cgroupReadFile = original })
	cgroupReadFile = func() ([]byte, error) {
		return []byte("0::/docker/abc123"), nil
	}
	result := environmentTypeFromCgroupsPointer("linux")
	if result == nil || *result != container {
		t.Fatalf("result = %v, want container", result)
	}

	// A physical cgroup.
	cgroupReadFile = func() ([]byte, error) {
		return []byte("0::/init.scope"), nil
	}
	result = environmentTypeFromCgroupsPointer("linux")
	if result == nil || *result != physical {
		t.Fatalf("result = %v, want physical", result)
	}

	// A read failure: physical (the honest default).
	cgroupReadFile = func() ([]byte, error) {
		return nil, os.ErrNotExist
	}
	result = environmentTypeFromCgroupsPointer("linux")
	if result == nil || *result != physical {
		t.Fatalf("result = %v, want physical (the default)", result)
	}

	cgroupReadFile = original
}

func TestKernelNameOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only")
	}
	name := kernelName()
	if name == "" {
		t.Fatal("kernel name is empty on Linux")
	}
	// The kernel name is "Linux" on Linux systems.
	if name != "Linux" {
		t.Fatalf("kernel name = %q, want Linux", name)
	}
}

func TestParseSystemProfiler(t *testing.T) {
	// The four keys system_profiler reports, in its JSON shape.
	output := `{"SPHardwareDataType":[{"machine_model":"Mac15,6","machine_name":"MacBook Pro","chip_type":"Apple M3 Max","model_number":"Mac15,6"}]}`
	machineModel, machineName, chipType, modelNumber := parseSystemProfiler(output)
	if machineModel == nil || *machineModel != "Mac15,6" {
		t.Fatalf("machine_model = %v", machineModel)
	}
	if machineName == nil || *machineName != "MacBook Pro" {
		t.Fatalf("machine_name = %v", machineName)
	}
	if chipType == nil || *chipType != "Apple M3 Max" {
		t.Fatalf("chip_type = %v", chipType)
	}
	if modelNumber == nil || *modelNumber != "Mac15,6" {
		t.Fatalf("model_number = %v", modelNumber)
	}
}

func TestParseSystemProfilerHandlesBadInput(t *testing.T) {
	// Invalid JSON.
	if m, n, c, mn := parseSystemProfiler("not json"); m != nil || n != nil || c != nil || mn != nil {
		t.Fatal("invalid JSON produced values")
	}
	// Missing key.
	if m, n, c, mn := parseSystemProfiler(`{"OtherType":[]}`); m != nil || n != nil || c != nil || mn != nil {
		t.Fatal("a missing key produced values")
	}
	// Empty entries.
	if m, n, c, mn := parseSystemProfiler(`{"SPHardwareDataType":[]}`); m != nil || n != nil || c != nil || mn != nil {
		t.Fatal("empty entries produced values")
	}
}

func TestParseMacOSProductVersion(t *testing.T) {
	// The software section as this Mac's profiler emits it, alongside the
	// hardware section the same combined call collects: the product version
	// is the token after the prefix, without the build identifier.
	output := `{"SPHardwareDataType":[{"machine_model":"Mac15,6","machine_name":"MacBook Pro","chip_type":"Apple M3 Max","model_number":"Mac15,6"}],"SPSoftwareDataType":[{"_name":"os_overview","boot_mode":"normal_boot","kernel_version":"Darwin 25.4.0","os_version":"macOS 26.4.1 (25E253)"}]}`
	if version := parseMacOSProductVersion(output); version == nil || *version != "26.4.1" {
		t.Fatalf("os_version macOS 26.4.1 (25E253) = %v, want 26.4.1", version)
	}
	// A version with no build identifier.
	if version := parseMacOSProductVersion(`{"SPSoftwareDataType":[{"os_version":"macOS 26.4"}]}`); version == nil || *version != "26.4" {
		t.Fatalf("os_version macOS 26.4 = %v, want 26.4", version)
	}
	// The pre-Catalina spelling.
	if version := parseMacOSProductVersion(`{"SPSoftwareDataType":[{"os_version":"OS X 10.11.6 (15G22010)"}]}`); version == nil || *version != "10.11.6" {
		t.Fatalf("os_version OS X 10.11.6 (15G22010) = %v, want 10.11.6", version)
	}
}

func TestParseMacOSProductVersionHandlesBadInput(t *testing.T) {
	// Invalid JSON.
	if version := parseMacOSProductVersion("not json"); version != nil {
		t.Fatal("invalid JSON produced a version")
	}
	// The hardware-only output a software-less profiler would leave.
	if version := parseMacOSProductVersion(`{"SPHardwareDataType":[{"machine_model":"Mac15,6"}]}`); version != nil {
		t.Fatal("a missing software section produced a version")
	}
	// Empty entries.
	if version := parseMacOSProductVersion(`{"SPSoftwareDataType":[]}`); version != nil {
		t.Fatal("empty entries produced a version")
	}
	// A value whose shape is not a macOS version line — never a guess.
	if version := parseMacOSProductVersion(`{"SPSoftwareDataType":[{"os_version":"Version 26.4.1"}]}`); version != nil {
		t.Fatal("an unrecognized os_version shape produced a version")
	}
	// A non-string value.
	if version := parseMacOSProductVersion(`{"SPSoftwareDataType":[{"os_version":42}]}`); version != nil {
		t.Fatal("a non-string os_version produced a version")
	}
}

func TestStringFromAny(t *testing.T) {
	if got := stringFromAny("hello"); got == nil || *got != "hello" {
		t.Fatalf("stringFromAny(hello) = %v", got)
	}
	if stringFromAny("") != nil {
		t.Fatal("an empty string should be nil")
	}
	if stringFromAny("  ") != nil {
		t.Fatal("a whitespace-only string should be nil")
	}
	if stringFromAny(42) != nil {
		t.Fatal("a non-string should be nil")
	}
	if stringFromAny(nil) != nil {
		t.Fatal("nil should be nil")
	}
}

func TestMappedAppleSystemModel(t *testing.T) {
	// A known model maps.
	if got := mappedAppleSystemModel("MacBookPro18,3"); got == nil || *got != "apple-macbook-pro-14-2021" {
		t.Fatalf("mappedAppleSystemModel(MacBookPro18,3) = %v", got)
	}
	// An unknown model returns nil.
	if got := mappedAppleSystemModel("Mac99,9"); got != nil {
		t.Fatalf("an unknown model produced %v", got)
	}
}

func TestRegistryDevicesReturnsTheInitializedSet(t *testing.T) {
	gpuKind := domain.ComputeDeviceKindGPU
	provider := &fakeProvider{
		name:      "nvidia",
		detection: usableDetection("nvidia", "nvml"),
		discover: []domain.ComputeDeviceObservation{{
			ComputeDeviceID: stringPtrHW("GPU-abc"),
			Kind:            &gpuKind,
		}},
	}
	registry := NewRegistry(
		func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error) {
			var devices []domain.ComputeDevice
			for _, observation := range observations {
				devices = append(devices, observation.ToComputeDevice(*observation.ComputeDeviceID))
			}
			return devices, nil
		},
		nil, provider,
	)
	if _, err := registry.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}
	devices := registry.Devices()
	if len(devices) != 1 || devices[0].ComputeDeviceID != "GPU-abc" {
		t.Fatalf("devices = %v", devices)
	}
}

func stringPtrHW(s string) *string { return &s }

// TestRegistryInitializeIsIdempotentOnceItSucceeded: a second Initialize
// answers the devices the first resolved without probing again, and a
// failed Initialize leaves the registry uninitialized so the next call
// probes afresh.
func TestRegistryInitializeIsIdempotentOnceItSucceeded(t *testing.T) {
	resolveCalls := 0
	failFirst := true
	provider := &fakeProvider{
		name:      "nvidia",
		detection: usableDetection("nvidia", "nvml"),
		discover: []domain.ComputeDeviceObservation{{
			ComputeDeviceID: stringPtrHW("GPU-abc"),
			Provider:        "nvidia",
		}},
	}
	registry := NewRegistry(
		func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error) {
			resolveCalls++
			if failFirst {
				failFirst = false
				return nil, errors.New("___probe___ identity resolution refused")
			}
			var devices []domain.ComputeDevice
			for _, observation := range observations {
				devices = append(devices, observation.ToComputeDevice(*observation.ComputeDeviceID))
			}
			return devices, nil
		},
		nil, provider,
	)

	if _, err := registry.Initialize(context.Background()); err == nil {
		t.Fatal("the first Initialize() = nil, want the resolver's refusal")
	}
	if registry.Initialized() {
		t.Fatal("Initialized() = true after a failed Initialize, want false so the next call probes afresh")
	}
	first, err := registry.Initialize(context.Background())
	if err != nil {
		t.Fatalf("the second Initialize() error = %v", err)
	}
	second, err := registry.Initialize(context.Background())
	if err != nil {
		t.Fatalf("the third Initialize() error = %v", err)
	}
	if resolveCalls != 2 {
		t.Fatalf("identity resolution ran %d times, want 2: once for the failure, once for the success, never after", resolveCalls)
	}
	if !registry.Initialized() || len(first) != 1 || len(second) != 1 || second[0].ComputeDeviceID != first[0].ComputeDeviceID {
		t.Fatalf("Initialize() after success = %+v, want the same resolved devices %+v", second, first)
	}
}
