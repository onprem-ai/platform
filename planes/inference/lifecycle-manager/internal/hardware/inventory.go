// Package hardware discovers and samples this inference node's host and
// compute devices. Platform-specific files carry build tags and hold no
// discovery policy.
package hardware

import (
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// inventorySchemaVersion is the current inventory blob's schema version.
// Version 3 adds the hardware fingerprint's machine-identity signals (the
// TPM endorsement key, the MAC addresses, the disk serials, the DMI UUID and
// serials, the machine id).
const inventorySchemaVersion = 3

// operatingSystemIdentity is the host's operating system, with every field
// optional.
type operatingSystemIdentity struct {
	ID            *string `json:"id"`
	Name          *string `json:"name"`
	Version       *string `json:"version"`
	BuildID       *string `json:"build_id"`
	Architecture  *string `json:"architecture"`
	Description   *string `json:"description"`
	KernelName    *string `json:"kernel_name"`
	KernelVersion *string `json:"kernel_version"`
	LibcName      *string `json:"libc_name"`
	LibcVersion   *string `json:"libc_version"`
	// The operating system installation's identity (/etc/machine-id), a
	// hardware fingerprint signal: survives a node reinstall, changes on an
	// operating system reinstall.
	MachineID *string `json:"machine_id"`
}

// systemIdentity is the host's system identity, with every field optional.
type systemIdentity struct {
	Vendor            *string                 `json:"vendor"`
	Model             *string                 `json:"model"`
	ModelIdentifier   *string                 `json:"model_identifier"`
	DisplayName       *string                 `json:"display_name"`
	SKU               *string                 `json:"sku"`
	EnvironmentType   *domain.EnvironmentType `json:"environment_type"`
	IdentitySource    *domain.IdentitySource  `json:"identity_source"`
	VendorDisplayName *string                 `json:"vendor_display_name"`
	ProductName       *string                 `json:"product_name"`
	ProductVersion    *string                 `json:"product_version"`
	ProductFamily     *string                 `json:"product_family"`
	// The DMI identity facts of the hardware fingerprint: they identify one
	// machine, not just its model. Root-only reads; nil without the grant.
	ProductUUID   *string `json:"product_uuid"`
	Serial        *string `json:"serial"`
	ChassisSerial *string `json:"chassis_serial"`
}

// baseboardIdentity is the host's baseboard, with every field optional.
type baseboardIdentity struct {
	Vendor            *string `json:"vendor"`
	VendorDisplayName *string `json:"vendor_display_name"`
	Model             *string `json:"model"`
	ModelIdentifier   *string `json:"model_identifier"`
	Version           *string `json:"version"`
	// The board serial, a hardware fingerprint signal.
	Serial *string `json:"serial"`
}

// firmwareIdentity is the host's firmware, with every field optional.
type firmwareIdentity struct {
	Vendor            *string `json:"vendor"`
	VendorDisplayName *string `json:"vendor_display_name"`
	Version           *string `json:"version"`
	ReleaseDate       *string `json:"release_date"`
}

// processorIdentity is one processor, with every field optional.
type processorIdentity struct {
	ProcessorID    *string                `json:"processor_id"`
	Kind           *string                `json:"kind"`
	Vendor         *string                `json:"vendor"`
	Model          *string                `json:"model"`
	DisplayName    *string                `json:"display_name"`
	Architecture   *string                `json:"architecture"`
	InstructionSet *string                `json:"instruction_set"`
	IdentitySource *domain.IdentitySource `json:"identity_source"`
}

// Inventory is one observation of this node's hardware. OperatingSystem and
// System are always present on the wire; the rest is presence-only.
type Inventory struct {
	SchemaVersion   uint32                  `json:"schema_version"`
	ObservedAt      time.Time               `json:"observed_at"`
	OperatingSystem operatingSystemIdentity `json:"operating_system"`
	System          systemIdentity          `json:"system"`
	Processors      []processorIdentity     `json:"processors"`
	ComputeDevices  []domain.ComputeDevice  `json:"compute_devices"`
	Baseboard       *baseboardIdentity      `json:"baseboard"`
	Firmware        *firmwareIdentity       `json:"firmware"`
	// The hardware fingerprint's machine-identity signals: the TPM
	// endorsement key's public half (one opaque string), the physical network
	// interfaces' MAC addresses, and the local disks' serial numbers with
	// removable disks excluded. Each sorted, each an honest absence.
	TpmEkPublicKey               *string  `json:"tpm_ek_public_key"`
	NetworkInterfaceMacAddresses []string `json:"network_interface_mac_addresses"`
	DiskSerialNumbers            []string `json:"disk_serial_numbers"`
	// The machine's local disks and the filesystems on them; how full each
	// filesystem is travels with host telemetry.
	Disks       []diskIdentity       `json:"disks"`
	Filesystems []filesystemIdentity `json:"filesystems"`
	// The machine's CPUs and memory as installed; nil when not readable.
	LogicalCPUCount      *uint32 `json:"logical_cpu_count"`
	PhysicalCPUCoreCount *uint32 `json:"physical_cpu_core_count"`
	MemoryTotalBytes     *uint64 `json:"memory_total_bytes"`
	SwapTotalBytes       *uint64 `json:"swap_total_bytes"`
	// The addresses on the machine's physical interfaces that are up, in
	// canonical text form, sorted, loopback and link-local excluded; empty
	// when none can be read.
	NetworkInterfaceAddresses []string `json:"network_interface_addresses"`
}

// ToProtobuf converts the inventory to the wire message: operating_system
// and system are always emitted;
// baseboard, firmware, pci, and memory only when a field within is set; the
// string enums go over as plain strings.
func (inventory Inventory) ToProtobuf() *platformv1.NodeHardwareInventory {
	message := &platformv1.NodeHardwareInventory{
		SchemaVersion: inventory.SchemaVersion,
		ObservedAt:    timestamppb.New(inventory.ObservedAt),
		OperatingSystem: &platformv1.OperatingSystemIdentity{
			Id:            inventory.OperatingSystem.ID,
			Name:          inventory.OperatingSystem.Name,
			Version:       inventory.OperatingSystem.Version,
			BuildId:       inventory.OperatingSystem.BuildID,
			Architecture:  inventory.OperatingSystem.Architecture,
			Description:   inventory.OperatingSystem.Description,
			KernelName:    inventory.OperatingSystem.KernelName,
			KernelVersion: inventory.OperatingSystem.KernelVersion,
			LibcName:      inventory.OperatingSystem.LibcName,
			LibcVersion:   inventory.OperatingSystem.LibcVersion,
			MachineId:     inventory.OperatingSystem.MachineID,
		},
		System: &platformv1.SystemIdentity{
			Vendor:            inventory.System.Vendor,
			Model:             inventory.System.Model,
			ModelIdentifier:   inventory.System.ModelIdentifier,
			DisplayName:       inventory.System.DisplayName,
			Sku:               inventory.System.SKU,
			EnvironmentType:   environmentTypeToProtobuf(inventory.System.EnvironmentType),
			IdentitySource:    identitySourceToProtobuf(inventory.System.IdentitySource),
			VendorDisplayName: inventory.System.VendorDisplayName,
			ProductName:       inventory.System.ProductName,
			ProductVersion:    inventory.System.ProductVersion,
			ProductFamily:     inventory.System.ProductFamily,
			ProductUuid:       inventory.System.ProductUUID,
			Serial:            inventory.System.Serial,
			ChassisSerial:     inventory.System.ChassisSerial,
		},
		TpmEkPublicKey:               inventory.TpmEkPublicKey,
		NetworkInterfaceMacAddresses: inventory.NetworkInterfaceMacAddresses,
		DiskSerialNumbers:            inventory.DiskSerialNumbers,
		LogicalCpuCount:              inventory.LogicalCPUCount,
		PhysicalCpuCoreCount:         inventory.PhysicalCPUCoreCount,
		MemoryTotalBytes:             inventory.MemoryTotalBytes,
		SwapTotalBytes:               inventory.SwapTotalBytes,
		NetworkInterfaceAddresses:    inventory.NetworkInterfaceAddresses,
	}
	for _, entry := range inventory.Disks {
		message.Disks = append(message.Disks, &platformv1.DiskIdentity{
			Name:      entry.Name,
			Model:     entry.Model,
			Vendor:    entry.Vendor,
			SizeBytes: entry.SizeBytes,
			Media:     entry.Media,
			Removable: entry.Removable,
		})
	}
	for _, filesystem := range inventory.Filesystems {
		message.Filesystems = append(message.Filesystems, &platformv1.FilesystemIdentity{
			Device:               filesystem.Device,
			Type:                 filesystem.Type,
			MountPoint:           filesystem.MountPoint,
			OtherMountPoints:     filesystem.OtherMountPoints,
			ReadOnly:             filesystem.ReadOnly,
			DiskName:             filesystem.DiskName,
			KubernetesVolumeName: filesystem.KubernetesVolumeName,
		})
	}
	for _, processor := range inventory.Processors {
		message.Processors = append(message.Processors, &platformv1.ProcessorIdentity{
			ProcessorId:    processor.ProcessorID,
			Kind:           processor.Kind,
			Vendor:         processor.Vendor,
			Model:          processor.Model,
			DisplayName:    processor.DisplayName,
			Architecture:   processor.Architecture,
			InstructionSet: processor.InstructionSet,
			IdentitySource: identitySourceToProtobuf(processor.IdentitySource),
		})
	}
	for _, device := range inventory.ComputeDevices {
		message.ComputeDevices = append(message.ComputeDevices, computeDeviceToProtobuf(device))
		// Each GPU carries its connections to the GPUs after it, so every
		// pair goes over once, the first GPU in the driver's order as a.
		for _, peer := range device.PeerConnections {
			message.GpuPairConnections = append(message.GpuPairConnections, &platformv1.GpuPairConnection{
				ComputeDeviceIdA:      device.ComputeDeviceID,
				ComputeDeviceIdB:      peer.PeerComputeDeviceID,
				PciePath:              peer.PciePath,
				NvlinkDirectLinkCount: peer.NvlinkDirectLinkCount,
				NvlinkThroughNvswitch: peer.NvlinkThroughNvswitch,
				P2PRead:               peer.P2PRead,
				P2PWrite:              peer.P2PWrite,
				P2PAtomics:            peer.P2PAtomics,
				P2PNvlink:             peer.P2PNvlink,
				P2PPcie:               peer.P2PPcie,
			})
		}
	}
	if baseboard := inventory.Baseboard; baseboard != nil && anyStringSet(
		baseboard.Vendor, baseboard.VendorDisplayName, baseboard.Model,
		baseboard.ModelIdentifier, baseboard.Version, baseboard.Serial,
	) {
		message.Baseboard = &platformv1.BaseboardIdentity{
			Vendor:            baseboard.Vendor,
			VendorDisplayName: baseboard.VendorDisplayName,
			Model:             baseboard.Model,
			ModelIdentifier:   baseboard.ModelIdentifier,
			Version:           baseboard.Version,
			Serial:            baseboard.Serial,
		}
	}
	if firmware := inventory.Firmware; firmware != nil && anyStringSet(
		firmware.Vendor, firmware.VendorDisplayName, firmware.Version, firmware.ReleaseDate,
	) {
		message.Firmware = &platformv1.FirmwareIdentity{
			Vendor:            firmware.Vendor,
			VendorDisplayName: firmware.VendorDisplayName,
			Version:           firmware.Version,
			ReleaseDate:       firmware.ReleaseDate,
		}
	}
	return message
}

func computeDeviceToProtobuf(device domain.ComputeDevice) *platformv1.ComputeDevice {
	message := &platformv1.ComputeDevice{
		ComputeDeviceId:       device.ComputeDeviceID,
		Kind:                  kindToProtobuf(device.Kind),
		Vendor:                device.Vendor,
		Model:                 device.Model,
		DisplayName:           device.DisplayName,
		Provider:              device.Provider,
		ProviderDeviceId:      device.ProviderDeviceID,
		ParentComputeDeviceId: device.ParentComputeDeviceID,
		PartitionProfile:      device.PartitionProfile,
		Capabilities:          device.Capabilities,
		IdentitySource:        identitySourceToProtobuf(device.IdentitySource),
		ComputeCapability:     device.ComputeCapability,
		// The GPU's fixed limits; each stays absent when it was not read.
		PowerLimitDefaultWatts:     device.Limits.PowerLimitDefaultWatts,
		PowerLimitSettableMinWatts: device.Limits.PowerLimitSettableMinWatts,
		PowerLimitSettableMaxWatts: device.Limits.PowerLimitSettableMaxWatts,
		TemperatureSlowdownCelsius: device.Limits.TemperatureSlowdownCelsius,
		TemperatureShutdownCelsius: device.Limits.TemperatureShutdownCelsius,
		VbiosVersion:               device.Limits.VbiosVersion,
		SmClockMaxMegahertz:        device.Limits.SMClockMaxMegaHertz,
		MemoryClockMaxMegahertz:    device.Limits.MemoryClockMaxMegaHertz,
		// How the GPU is attached; each stays absent when it was not read.
		NumaNodeIds:                 device.Topology.NumaNodeIDs,
		CpuAffinityList:             device.Topology.CPUAffinityList,
		NvlinkLinkCount:             device.Topology.NvlinkLinkCount,
		NvlinkActiveLinkCount:       device.Topology.NvlinkActiveLinkCount,
		NvlinkVersion:               device.Topology.NvlinkVersion,
		NvlinkActiveLinksToNvswitch: device.Topology.NvlinkActiveLinksToNvswitch,
		NvlinkActiveLinksToGpu:      device.Topology.NvlinkActiveLinksToGPU,
		NvlinkFabricState:           device.Topology.NvlinkFabricState,
		NvlinkFabricHealth:          device.Topology.NvlinkFabricHealth,
		NvlinkFabricError:           device.Topology.NvlinkFabricError,
		IommuMode:                   device.Topology.IommuMode,
	}
	if device.Pci != nil && anyStringSet(
		device.Pci.Address, device.Pci.VendorID, device.Pci.DeviceID,
		device.Pci.SubsystemVendorID, device.Pci.SubsystemDeviceID,
	) {
		message.Pci = &platformv1.PciIdentity{
			Address:           device.Pci.Address,
			VendorId:          device.Pci.VendorID,
			DeviceId:          device.Pci.DeviceID,
			SubsystemVendorId: device.Pci.SubsystemVendorID,
			SubsystemDeviceId: device.Pci.SubsystemDeviceID,
		}
	}
	if device.Memory != nil && (device.Memory.Model != nil || device.Memory.CapacityBytes != nil) {
		message.Memory = &platformv1.ComputeDeviceMemory{
			Model:               memoryModelToProtobuf(device.Memory.Model),
			CapacityBytes:       device.Memory.CapacityBytes,
			DriverReservedBytes: device.Memory.DriverReservedBytes,
		}
	}
	for _, backend := range device.AccessBackends {
		message.AccessBackends = append(message.AccessBackends, &platformv1.ComputeDeviceAccessBackend{
			Id:      backend.ID,
			Status:  string(backend.Status),
			Version: backend.Version,
		})
	}
	return message
}

func identitySourceToProtobuf(source *domain.IdentitySource) *platformv1.IdentitySource {
	if source == nil {
		return nil
	}
	return &platformv1.IdentitySource{Provider: source.Provider, Confidence: string(source.Confidence)}
}

func kindToProtobuf(value *domain.ComputeDeviceKind) *string {
	if value == nil {
		return nil
	}
	kind := string(*value)
	return &kind
}

func environmentTypeToProtobuf(value *domain.EnvironmentType) *string {
	if value == nil {
		return nil
	}
	environmentType := string(*value)
	return &environmentType
}

func memoryModelToProtobuf(value *domain.MemoryModel) *string {
	if value == nil {
		return nil
	}
	memoryModel := string(*value)
	return &memoryModel
}

func anyStringSet(values ...*string) bool {
	for _, value := range values {
		if value != nil {
			return true
		}
	}
	return false
}
