package hardware

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/host"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// dmiReadFile is the sysfs read seam, injectable for tests.
var dmiReadFile = func(name string) ([]byte, error) {
	return os.ReadFile("/sys/class/dmi/id/" + name) //nolint:gosec // the node's own sysfs DMI directory plus a constant field name from code (sys_vendor, board_vendor, ...); never operator input
}

// dmiValue reads one sysfs DMI value; a missing or unreadable value is nil and
// never prevents the remaining inventory from being published.
func dmiValue(name string) *string {
	content, err := dmiReadFile(name)
	if err != nil {
		return nil
	}
	value := strings.TrimSpace(string(content))
	if value == "" {
		return nil
	}
	return &value
}

var cpuinfoModelPattern = regexp.MustCompile(`(?m)^(?:model name|Processor)\s*:\s*(.+)$`)

// linuxProcessorDisplayName finds the processor model line in /proc/cpuinfo,
// falling back to the machine architecture.
var cpuinfoReadFile = func() ([]byte, error) {
	return os.ReadFile("/proc/cpuinfo")
}

func linuxProcessorDisplayName() string {
	cpuInfo, err := cpuinfoReadFile()
	if err == nil {
		if match := cpuinfoModelPattern.FindStringSubmatch(string(cpuInfo)); match != nil {
			return strings.TrimSpace(match[1])
		}
	}
	return architectureID()
}

// CollectNodeHardwareInventory builds this node's hardware inventory from the
// resolved compute devices: the operator-facing display name may be
// overridden, and only that; raw DMI facts stay for diagnostics. The hardware fingerprint's machine-identity signals
// ride the same inventory: the Linux branch reads the DMI UUID and serials
// (root-only, an honest absence without the install-time grant), the
// machine-id, the TPM endorsement key, the physical interfaces' MAC addresses,
// and the disks' serials; the Apple branch reads the serial and hardware UUID
// the profiler already reports; every other platform reports honest absences.
func CollectNodeHardwareInventory(
	computeDevices []domain.ComputeDevice,
	hardwareDisplayNameOverride *string,
	machineIdentityFilePath string,
) Inventory {
	return collectNodeHardwareInventory(runtime.GOOS, computeDevices, hardwareDisplayNameOverride, machineIdentityFilePath)
}

// Select the platform explicitly so fixture-backed collectors never read the
// test runner's hardware in place of the platform the fixture describes.
func collectNodeHardwareInventory(
	operatingSystem string,
	computeDevices []domain.ComputeDevice,
	hardwareDisplayNameOverride *string,
	machineIdentityFilePath string,
) Inventory {
	inventory := Inventory{
		SchemaVersion:  inventorySchemaVersion,
		ObservedAt:     time.Now().UTC(),
		ComputeDevices: computeDevices,
	}
	switch operatingSystem {
	case "linux":
		inventory.OperatingSystem, inventory.System, inventory.Baseboard, inventory.Firmware, inventory.Processors = linuxHardware()
		inventory.TpmEkPublicKey = linuxTpmEkPublicKey()
		inventory.NetworkInterfaceMacAddresses = physicalMACAddresses()
		inventory.NetworkInterfaceAddresses = networkInterfaceAddresses(observeNetworkInterfaces())
		inventory.DiskSerialNumbers = diskSerials()
		inventory.Disks = linuxDisks()
		inventory.Filesystems = linuxFilesystems(inventory.Disks)
		// The install-time helper's output fills the privileged facts the
		// direct reads could not make (the 0400 DMI files, the TPM): the
		// grant the install procedure makes, read without privilege.
		fillMachineIdentityAbsences(&inventory, machineIdentityFilePath)
	case "darwin":
		inventory.OperatingSystem, inventory.System, inventory.Baseboard, inventory.Firmware, inventory.Processors = appleHardware()
	default:
		// Windows has no collector yet; the inferred fallback reports
		// what it honestly knows.
		inventory.OperatingSystem, inventory.System, inventory.Baseboard, inventory.Firmware, inventory.Processors = fallbackHardware()
	}
	inventory.LogicalCPUCount, inventory.PhysicalCPUCoreCount, inventory.MemoryTotalBytes, inventory.SwapTotalBytes = cpuAndMemoryTotals()
	if hardwareDisplayNameOverride != nil {
		// Override only the operator-facing name; preserve raw facts.
		system := inventory.System
		system.DisplayName = hardwareDisplayNameOverride
		inventory.System = system
	}
	return inventory
}

// linuxTpmEkPublicKey reads the endorsement key's public half, an honest
// absence on a machine without a TPM, without tpm2-tools, or without the read.
func linuxTpmEkPublicKey() *string {
	key, err := tpmEkRead()
	if err != nil {
		return nil
	}
	return &key
}

func linuxHardware() (operatingSystemIdentity, systemIdentity, *baseboardIdentity, *firmwareIdentity, []processorIdentity) {
	sysVendor := dmiValue("sys_vendor")
	productName := dmiValue("product_name")
	productVersion := dmiValue("product_version")
	productSKU := dmiValue("product_sku")
	productFamily := dmiValue("product_family")
	boardVendor := dmiValue("board_vendor")
	boardName := dmiValue("board_name")
	boardVersion := dmiValue("board_version")
	biosVendor := dmiValue("bios_vendor")
	biosVersion := dmiValue("bios_version")
	biosDate := dmiValue("bios_date")
	// The hardware fingerprint's DMI identity facts. Root-only files: a node
	// without the install-time grant answers nil for each, and the
	// fingerprint's ladder degrades to the unprivileged tiers.
	productUUID := dmiValue("product_uuid")
	productSerial := dmiValue("product_serial")
	boardSerial := dmiValue("board_serial")
	chassisSerial := dmiValue("chassis_serial")

	var joinedModelIdentifier *string
	if productName != nil || productVersion != nil {
		joined := strings.Join(nonNilStrings(productName, productVersion), " ")
		joinedModelIdentifier = &joined
	}
	displayName := pointerOr(productName, hostName())
	environmentType := environmentTypeFromCgroups("linux")

	operatingSystem := operatingSystemIdentity{
		ID:            stringPointer("linux"),
		Name:          orFallback(osReleaseValue("NAME"), stringPointer("Linux")),
		Version:       orFallback(osReleaseValue("VERSION_ID"), kernelVersionPointer()),
		BuildID:       osReleaseValue("BUILD_ID"),
		Architecture:  stringPointer(architectureID()),
		Description:   hostDescription(orDefault(osReleaseValue("NAME"), "Linux"), kernelVersionPointer()),
		KernelName:    stringPointer("Linux"),
		KernelVersion: kernelVersionPointer(),
		MachineID:     linuxMachineID(),
	}
	system := systemIdentity{
		Vendor:            canonicalIDPointer(sysVendor),
		Model:             canonicalSystemModelPointer(sysVendor, joinedModelIdentifier, productName),
		ModelIdentifier:   joinedModelIdentifier,
		DisplayName:       displayName,
		SKU:               productSKU,
		EnvironmentType:   &environmentType,
		IdentitySource:    &domain.IdentitySource{Provider: "linux-dmi", Confidence: domain.IdentityConfidenceExact},
		VendorDisplayName: sysVendor,
		ProductName:       productName,
		ProductVersion:    productVersion,
		ProductFamily:     productFamily,
		ProductUUID:       productUUID,
		Serial:            productSerial,
		ChassisSerial:     chassisSerial,
	}
	baseboard := &baseboardIdentity{
		Vendor:            canonicalIDPointer(boardVendor),
		VendorDisplayName: boardVendor,
		Model:             canonicalIDPointer(boardName),
		ModelIdentifier:   boardName,
		Version:           boardVersion,
		Serial:            boardSerial,
	}
	firmware := &firmwareIdentity{
		Vendor:            canonicalIDPointer(biosVendor),
		VendorDisplayName: biosVendor,
		Version:           biosVersion,
		ReleaseDate:       biosDate,
	}
	processorName := linuxProcessorDisplayName()
	processorVendor := canonicalize(strings.Fields(processorName)[0])
	processorModel := canonicalize(processorName)
	processorDisplayName := processorName
	processors := []processorIdentity{{
		ProcessorID:    stringPointer("socket-0"),
		Kind:           stringPointer("cpu"),
		Vendor:         &processorVendor,
		Model:          &processorModel,
		DisplayName:    &processorDisplayName,
		Architecture:   stringPointer(architectureID()),
		IdentitySource: &domain.IdentitySource{Provider: "linux-cpuinfo", Confidence: domain.IdentityConfidenceExact},
	}}
	return operatingSystem, system, baseboard, firmware, processors
}

// appleHardware runs system_profiler; on any failure the caller falls back to
// the inferred identity. The macOS Metal provider is not implemented in the Go
// implementation yet, but the inventory collection is platform policy-free and
// validated by structure here.
func appleHardware() (operatingSystemIdentity, systemIdentity, *baseboardIdentity, *firmwareIdentity, []processorIdentity) {
	output, err := runSystemProfiler()
	if err != nil {
		return fallbackHardware()
	}
	machineModel, machineName, chipType, modelNumber := parseSystemProfiler(output)
	if machineModel == nil {
		return fallbackHardware()
	}
	canonicalModel := canonicalSystemModelPointer(stringPointer("Apple Inc."), machineModel, machineName)
	confidence := domain.IdentityConfidenceExact
	if mappedAppleSystemModel(*machineModel) != nil {
		canonicalModel = mappedAppleSystemModel(*machineModel)
		confidence = domain.IdentityConfidenceMapped
	}
	physical := domain.EnvironmentTypePhysical
	// The product version comes from the profiler's software section,
	// with the kernel release as the fallback.
	macOSVersion := parseMacOSProductVersion(output)
	if macOSVersion == nil {
		macOSVersion = kernelVersionPointer()
	}
	// The hardware fingerprint's Apple identity facts: the machine's serial
	// number and hardware UUID from the same profiler report.
	appleSerial, appleHardwareUUID := parseAppleIdentitySignals(output)
	operatingSystem := operatingSystemIdentity{
		ID:            stringPointer("macos"),
		Name:          stringPointer("macOS"),
		Version:       macOSVersion,
		Architecture:  stringPointer(architectureID()),
		KernelName:    stringPointer("Darwin"),
		KernelVersion: kernelVersionPointer(),
	}
	system := systemIdentity{
		Vendor:            stringPointer("apple"),
		Model:             canonicalModel,
		ModelIdentifier:   machineModel,
		DisplayName:       pointerOr(machineName, hostName()),
		EnvironmentType:   &physical,
		IdentitySource:    &domain.IdentitySource{Provider: "apple-system-profiler", Confidence: confidence},
		VendorDisplayName: stringPointer("Apple Inc."),
		ProductName:       machineName,
		SKU:               modelNumber,
		Serial:            appleSerial,
		ProductUUID:       appleHardwareUUID,
	}
	chipName := orFallback(chipType, stringPointer(architectureID()))
	processorModel := canonicalize(*chipName)
	processorDisplayName := *chipName
	processors := []processorIdentity{{
		ProcessorID:    stringPointer("socket-0"),
		Kind:           stringPointer("cpu"),
		Vendor:         stringPointer("apple"),
		Model:          &processorModel,
		DisplayName:    &processorDisplayName,
		Architecture:   stringPointer("arm64"),
		InstructionSet: stringPointer("aarch64"),
		IdentitySource: &domain.IdentitySource{Provider: "apple-system-profiler", Confidence: confidence},
	}}
	return operatingSystem, system, nil, nil, processors
}

// fallbackHardware is the inferred identity for hosts without a collector.
// The identity source names the implementation honestly: "go-platform", the
// Go lifecycle manager.
func fallbackHardware() (operatingSystemIdentity, systemIdentity, *baseboardIdentity, *firmwareIdentity, []processorIdentity) {
	// The hostname fields are present only when the hostname was
	// readable: an unreadable one is absent (nil), never an invented or
	// empty-string stand-in — the collection notes carry the fact.
	hostname := hostName()
	var displayName, productName, canonicalModel *string
	if hostname != "" {
		displayName, productName = &hostname, &hostname
		canonical := canonicalize(hostname)
		canonicalModel = &canonical
	}
	system := systemIdentity{
		Model:           canonicalModel,
		DisplayName:     displayName,
		EnvironmentType: environmentTypeFromCgroupsPointer(runtime.GOOS),
		IdentitySource:  &domain.IdentitySource{Provider: "go-platform", Confidence: domain.IdentityConfidenceInferred},
		ProductName:     productName,
	}
	operatingSystem := operatingSystemIdentity{
		ID:            stringPointer(canonicalize(kernelName())),
		Name:          stringPointer(kernelName()),
		Version:       kernelVersionPointer(),
		Architecture:  stringPointer(architectureID()),
		Description:   hostDescription(kernelName(), kernelVersionPointer()),
		KernelName:    stringPointer(kernelName()),
		KernelVersion: kernelVersionPointer(),
	}
	processorModel := canonicalize(linuxProcessorDisplayName())
	processors := []processorIdentity{{
		ProcessorID:  stringPointer("socket-0"),
		Kind:         stringPointer("cpu"),
		Model:        &processorModel,
		Architecture: stringPointer(architectureID()),
	}}
	return operatingSystem, system, nil, nil, processors
}

// environmentTypeFromCgroups runs its container check on Linux only.
var cgroupReadFile = func() ([]byte, error) {
	return os.ReadFile("/proc/1/cgroup")
}

func environmentTypeFromCgroups(operatingSystem string) domain.EnvironmentType {
	if operatingSystem != "linux" {
		return domain.EnvironmentTypePhysical
	}
	cgroup, err := cgroupReadFile()
	if err != nil {
		return domain.EnvironmentTypePhysical
	}
	for _, marker := range []string{"docker", "containerd", "kubepods", "podman"} {
		if strings.Contains(string(cgroup), marker) {
			return domain.EnvironmentTypeContainer
		}
	}
	return domain.EnvironmentTypePhysical
}

func environmentTypeFromCgroupsPointer(operatingSystem string) *domain.EnvironmentType {
	if operatingSystem != "linux" {
		return nil
	}
	environmentType := environmentTypeFromCgroups(operatingSystem)
	return &environmentType
}

var osReleaseReadFile = func() ([]byte, error) {
	return os.ReadFile("/etc/os-release")
}

func osReleaseValue(name string) *string {
	content, err := osReleaseReadFile()
	if err != nil {
		return nil
	}
	for _, line := range strings.Split(string(content), "\n") {
		if strings.HasPrefix(line, name+"=") {
			value := strings.Trim(strings.TrimPrefix(line, name+"="), `"`)
			if value != "" {
				return &value
			}
		}
	}
	return nil
}

func kernelVersionPointer() *string {
	if info, err := host.Info(); err == nil && info.KernelVersion != "" {
		return &info.KernelVersion
	}
	return nil
}

// hostDescription names the operating system for the inventory: the
// version is included when it was readable, and omitted (with the fact
// stated) when it was not — a composed "Linux-unknown-amd64" once looked
// like a real description with a bug in it.
func hostDescription(name string, version *string) *string {
	if version == nil {
		return stringPointer(fmt.Sprintf("%s (%s, kernel version unreadable)", name, runtime.GOARCH))
	}
	return stringPointer(fmt.Sprintf("%s-%s-%s", name, *version, runtime.GOARCH))
}

func kernelName() string {
	switch runtime.GOOS {
	case "linux":
		return "Linux"
	case "darwin":
		return "Darwin"
	case "windows":
		return "Windows"
	default:
		return runtime.GOOS
	}
}

func architectureID() string {
	switch runtime.GOARCH {
	case "amd64", "arm64":
		return runtime.GOARCH
	default:
		return canonicalize(runtime.GOARCH)
	}
}

func hostName() string {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		// The machine's own hostname, absent: the inventory field is
		// optional, and the collection notes state the fact rather than
		// inventing a plausible hostname.
		return ""
	}
	return hostname
}

// canonicalSystemModelPointer canonicalizes the system model: a model that
// already starts with the vendor keeps its spelling; otherwise the vendor is
// prefixed.
func canonicalSystemModelPointer(vendor *string, modelIdentifier *string, productName *string) *string {
	identifier := modelIdentifier
	if identifier == nil {
		identifier = productName
	}
	if identifier == nil {
		return nil
	}
	normalizedModel := canonicalize(*identifier)
	if normalizedModel == "" {
		return nil
	}
	if vendor == nil {
		return &normalizedModel
	}
	normalizedVendor := canonicalize(*vendor)
	if normalizedVendor == "" || strings.HasPrefix(normalizedModel, normalizedVendor+"-") {
		return &normalizedModel
	}
	prefixed := normalizedVendor + "-" + normalizedModel
	return &prefixed
}

func mappedAppleSystemModel(machineModel string) *string {
	appleSystemModels := map[string]string{
		"MacBookPro18,3": "apple-macbook-pro-14-2021",
		"MacBookPro18,4": "apple-macbook-pro-14-2021",
	}
	if mapped, ok := appleSystemModels[machineModel]; ok {
		return &mapped
	}
	return nil
}

func canonicalize(value string) string {
	return domain.CanonicalizeID(value)
}

func canonicalIDPointer(value *string) *string {
	if value == nil {
		return nil
	}
	canonical := canonicalize(*value)
	if canonical == "" {
		return nil
	}
	return &canonical
}

func stringPointer(value string) *string { return &value }

func orFallback(value *string, fallback *string) *string {
	if value != nil {
		return value
	}
	return fallback
}

func orDefault(value *string, fallback string) string {
	if value != nil {
		return *value
	}
	return fallback
}

func pointerOr(value *string, fallback string) *string {
	if value != nil {
		return value
	}
	return &fallback
}

func nonNilStrings(values ...*string) []string {
	var result []string
	for _, value := range values {
		if value != nil {
			result = append(result, *value)
		}
	}
	return result
}
