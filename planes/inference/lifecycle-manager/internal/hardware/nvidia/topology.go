package nvidia

// How the GPUs are attached to the machine and to each other, read through
// NVML once with the inventory (issue #343). Every value is a fact the driver
// answers without loading the GPUs; a value the driver does not report stays
// nil, never a zero.
//
// The pitfalls each read guards against are written at the read; the short
// list:
//   - The NUMA node is NVML's memory affinity, never nvmlDeviceGetNumaNodeId
//     (the GPU's own NUMA node, which exists only on Grace systems) and never
//     sysfs numa_node (-1 on machines whose firmware publishes no
//     PCIe-to-NUMA table).
//   - A link the driver answers a state for is not a link in use: a PCIe
//     card that takes an NVLink bridge answers for its bridge links with no
//     bridge fitted. Only links in state enabled count as active.
//   - The link index range is the driver's: NVML answers INVALID_ARGUMENT
//     past the GPU's last link, which ends the walk.
//   - On NVSwitch boards a link's remote end is the switch, not the peer
//     GPU, so pairs through the switch come from the remote device type on
//     both GPUs, never from matching PCI addresses.
//   - The fabric call is versioned and newer than some supported drivers; a
//     driver without it is not supported, not a failure.
//   - P2P "ok" is the driver's view only: the IOMMU mode is read beside it.

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// nvlinkLinkState is one NVLink link as the driver reports it.
type nvlinkLinkState struct {
	// Active is NVML's link state: enabled means the link is trained and up.
	Active bool
	// Version is NVML's nvmlNvlinkVersion_t of the link, 0 when unread.
	Version uint32
	// RemoteType is where the link leads; remoteUnknown when unread.
	RemoteType nvlinkRemoteType
	// RemoteBusID is the remote end's PCI bus id: the peer GPU over a
	// bridge, the switch on an NVSwitch board. Empty when unread.
	RemoteBusID string
}

// nvlinkRemoteType is NVML's nvmlIntNvLinkDeviceType_t, by meaning.
type nvlinkRemoteType int

const (
	nvlinkRemoteUnknown nvlinkRemoteType = iota
	nvlinkRemoteGPU
	nvlinkRemoteSwitch
	nvlinkRemoteOther
)

// nvlinkFabricState is the NVLink fabric's registration as the driver reports
// it, already in the contract's words.
type nvlinkFabricState struct {
	// State is "not-started", "in-progress" or "completed".
	State string
	// Health is "healthy", "unhealthy" or "limited-capacity"; empty when the
	// driver reports none (v2 of the call, or a registration not completed).
	Health string
	// Error is the driver's error once completed with one; empty otherwise.
	Error string
}

// pciePathLevel is NVML's nvmlGpuTopologyLevel_t, by meaning.
type pciePathLevel int

const (
	pciePathSameBoard pciePathLevel = iota
	pciePathSinglePcieSwitch
	pciePathMultiplePcieSwitches
	pciePathHostBridge
	pciePathNumaNodeInterconnect
	pciePathCPUInterconnect
)

// pciePathName is the contract's word for each level, nvidia-smi topo's
// legend in the comment.
var pciePathName = map[pciePathLevel]string{
	pciePathSameBoard:            "same-board",             // one board, two GPUs
	pciePathSinglePcieSwitch:     "single-pcie-switch",     // PIX
	pciePathMultiplePcieSwitches: "multiple-pcie-switches", // PXB
	pciePathHostBridge:           "host-bridge",            // PHB
	pciePathNumaNodeInterconnect: "numa-node-interconnect", // NODE
	pciePathCPUInterconnect:      "cpu-interconnect",       // SYS
}

// p2pKind is one kind of direct copy NVML answers separately: NVLink present
// does not imply read allowed, so each is read on its own.
type p2pKind int

const (
	p2pRead p2pKind = iota
	p2pWrite
	p2pAtomics
	p2pNvlink
	p2pPcie
)

// nvlinkVersionName is NVML's nvmlNvlinkVersion_t as the version an operator
// reads. The enum is not the version number (6 is NVLink 4.0).
var nvlinkVersionName = map[uint32]string{
	1: "1.0", 2: "2.0", 3: "2.2", 4: "3.0", 5: "3.1", 6: "4.0", 7: "5.0", 8: "6.0",
}

// nvlinkMaxLinks bounds the link walk: NVML's NVLINK_MAX_LINKS in the header
// this binary is built against. The driver's own maximum may be lower, which
// nvlinkLink reports as the end of the links.
const nvlinkMaxLinks = 36

// readTopology reads how one GPU is attached to the machine. A value the
// driver does not report stays nil; a failed read is logged with its cause
// and leaves only that value nil, never the GPU out of the inventory.
func readTopology(device nvmlDevice, busID string) (topology domain.ComputeDeviceTopology, links []nvlinkLinkState, linksRead bool) {
	if nodes, err := device.numaNodeIDs(); err == nil && len(nodes) > 0 {
		topology.NumaNodeIDs = nodes
	} else if err != nil && !notSupported(err) {
		logTopologyReadFailure("NUMA nodes", err)
	}
	if cpus, err := device.cpuAffinity(); err == nil && len(cpus) > 0 {
		list := cpuListString(cpus)
		topology.CPUAffinityList = &list
	} else if err != nil && !notSupported(err) {
		logTopologyReadFailure("CPU affinity", err)
	}
	links, linksRead = readNvlinkLinks(device, true)
	if linksRead {
		summarizeNvlinkLinks(&topology, links)
	}
	if fabric, err := device.nvlinkFabric(); err == nil {
		topology.NvlinkFabricState = stringPointer(fabric.State)
		if fabric.Health != "" {
			topology.NvlinkFabricHealth = stringPointer(fabric.Health)
		}
		if fabric.Error != "" {
			topology.NvlinkFabricError = stringPointer(fabric.Error)
		}
	} else if !notSupported(err) {
		logTopologyReadFailure("NVLink fabric", err)
	}
	topology.IommuMode = readIommuMode(busID)
	return topology, links, linksRead
}

// readNvlinkLinks walks the GPU's NVLink links until the driver's last one.
// read is false when link 0 could not be read at all: nothing is known. A GPU
// without NVLink answers not supported for link 0: read, with no links, which
// the inventory reports as zero links.
func readNvlinkLinks(device nvmlDevice, details bool) (links []nvlinkLinkState, read bool) {
	for index := range nvlinkMaxLinks {
		link, ok, err := device.nvlinkLink(index, details)
		if err != nil {
			if index == 0 {
				if notSupported(err) {
					return nil, true
				}
				logTopologyReadFailure("NVLink link 0", err)
				return nil, false
			}
			// A later link that fails or is not supported (a link fused
			// off) is skipped; the others still count.
			if !notSupported(err) {
				logTopologyReadFailure(fmt.Sprintf("NVLink link %d", index), err)
			}
			continue
		}
		if !ok {
			break
		}
		links = append(links, link)
	}
	return links, true
}

// summarizeNvlinkLinks fills the per-GPU NVLink facts from its links.
func summarizeNvlinkLinks(topology *domain.ComputeDeviceTopology, links []nvlinkLinkState) {
	var active, toSwitch, toGPU uint32
	versions := map[string]struct{}{}
	for _, link := range links {
		if !link.Active {
			continue
		}
		active++
		switch link.RemoteType {
		case nvlinkRemoteSwitch:
			toSwitch++
		case nvlinkRemoteGPU:
			toGPU++
		case nvlinkRemoteUnknown, nvlinkRemoteOther:
		}
		if name, known := nvlinkVersionName[link.Version]; known {
			versions[name] = struct{}{}
		}
	}
	topology.NvlinkLinkCount = uint32Pointer(uint32(len(links))) //nolint:gosec // at most nvlinkMaxLinks links
	if len(links) == 0 {
		// No NVLink: the count is the fact, the rest has nothing to say.
		return
	}
	topology.NvlinkActiveLinkCount = uint32Pointer(active)
	topology.NvlinkActiveLinksToNvswitch = uint32Pointer(toSwitch)
	topology.NvlinkActiveLinksToGPU = uint32Pointer(toGPU)
	// One version for the GPU when its active links agree; links of two
	// versions are listed both, never one picked.
	if len(versions) > 0 {
		names := make([]string, 0, len(versions))
		for name := range versions {
			names = append(names, name)
		}
		sort.Strings(names)
		joined := strings.Join(names, ", ")
		topology.NvlinkVersion = &joined
	}
}

// collectNvlinkLiveState reads the two NVLink facts that change while the
// machine runs into one telemetry sample: the active links (a link that goes
// down) and the fabric's state and health. The inventory reads them once when
// the node starts; this is the live reading the alert rules evaluate. A GPU
// without NVLink, or without a fabric, leaves them nil.
func collectNvlinkLiveState(sample *domain.ComputeDeviceTelemetry, device nvmlDevice) {
	if links, read := readNvlinkLinks(device, false); read && len(links) > 0 {
		var active uint32
		for _, link := range links {
			if link.Active {
				active++
			}
		}
		sample.NvlinkActiveLinkCount = uint32Pointer(active)
	}
	if fabric, err := device.nvlinkFabric(); err == nil {
		sample.NvlinkFabricState = stringPointer(fabric.State)
		if fabric.Health != "" {
			sample.NvlinkFabricHealth = stringPointer(fabric.Health)
		}
	} else if !notSupported(err) {
		logTopologyReadFailure("NVLink fabric", err)
	}
}

// gpuTopologyEntry is one GPU's handle, id and links, kept for the pair reads.
type gpuTopologyEntry struct {
	device nvmlDevice
	uuid   string
	busID  string
	links  []nvlinkLinkState
	// linksRead is false when the GPU's links could not be read at all.
	linksRead bool
}

// readPeerConnections reads every pair of GPUs once, in the driver's order:
// each GPU's connections to the GPUs after it.
func readPeerConnections(entries []gpuTopologyEntry) map[string][]domain.GpuPeerConnection {
	connections := map[string][]domain.GpuPeerConnection{}
	for first := range entries {
		for second := first + 1; second < len(entries); second++ {
			a, b := entries[first], entries[second]
			connections[a.uuid] = append(connections[a.uuid], readPeerConnection(a, b))
		}
	}
	return connections
}

// readPeerConnection reads how GPU a connects to GPU b.
func readPeerConnection(a, b gpuTopologyEntry) domain.GpuPeerConnection {
	connection := domain.GpuPeerConnection{PeerComputeDeviceID: b.uuid}
	if level, err := a.device.commonAncestor(b.device); err == nil {
		if name, known := pciePathName[level]; known {
			connection.PciePath = &name
		}
	} else if !notSupported(err) {
		logTopologyReadFailure("PCIe path between two GPUs", err)
	}
	// Known only when both GPUs' links were read; two GPUs without NVLink
	// are joined by zero links, a fact.
	if a.linksRead && b.linksRead {
		direct := nvlinkDirectLinks(a.links, b.busID) + nvlinkDirectLinks(b.links, a.busID)
		// A bridge link is seen from both GPUs; count it once.
		direct /= 2
		connection.NvlinkDirectLinkCount = uint32Pointer(direct)
		through := activeLinksTo(a.links, nvlinkRemoteSwitch) > 0 && activeLinksTo(b.links, nvlinkRemoteSwitch) > 0
		connection.NvlinkThroughNvswitch = &through
	}
	read := func(kind p2pKind, what string) *string {
		status, err := a.device.p2pStatus(b.device, kind)
		if err != nil {
			if !notSupported(err) {
				logTopologyReadFailure(what, err)
			}
			return nil
		}
		return &status
	}
	connection.P2PRead = read(p2pRead, "P2P read status")
	connection.P2PWrite = read(p2pWrite, "P2P write status")
	connection.P2PAtomics = read(p2pAtomics, "P2P atomics status")
	connection.P2PNvlink = read(p2pNvlink, "P2P NVLink status")
	connection.P2PPcie = read(p2pPcie, "P2P PCIe status")
	return connection
}

// nvlinkDirectLinks counts the active links whose remote end is the GPU at
// busID. Bus ids are compared normalized: NVML pads the domain differently in
// its legacy and current spellings.
func nvlinkDirectLinks(links []nvlinkLinkState, busID string) uint32 {
	want := normalizedBusID(busID)
	if want == "" {
		return 0
	}
	var count uint32
	for _, link := range links {
		if link.Active && link.RemoteType == nvlinkRemoteGPU && normalizedBusID(link.RemoteBusID) == want {
			count++
		}
	}
	return count
}

func activeLinksTo(links []nvlinkLinkState, remote nvlinkRemoteType) int {
	count := 0
	for _, link := range links {
		if link.Active && link.RemoteType == remote {
			count++
		}
	}
	return count
}

// normalizedBusID lowercases a PCI bus id and drops the domain's leading
// zeros: "00000000:1B:00.0" and "0000:1b:00.0" are the same device.
func normalizedBusID(busID string) string {
	trimmed := strings.ToLower(strings.TrimSpace(busID))
	if trimmed == "" {
		return ""
	}
	domainPart, rest, found := strings.Cut(trimmed, ":")
	if !found {
		return trimmed
	}
	if value, err := strconv.ParseUint(domainPart, 16, 32); err == nil {
		return fmt.Sprintf("%x:%s", value, rest)
	}
	return trimmed
}

// sysfsBusID is the kernel's spelling of an NVML bus id: NVML writes an
// eight-digit domain ("00000000:01:00.0"), sysfs a four-digit one.
func sysfsBusID(busID string) string {
	trimmed := strings.ToLower(strings.TrimSpace(busID))
	domainPart, rest, found := strings.Cut(trimmed, ":")
	if !found {
		return trimmed
	}
	value, err := strconv.ParseUint(domainPart, 16, 32)
	if err != nil {
		return trimmed
	}
	return fmt.Sprintf("%04x:%s", value, rest)
}

// iommuReadFile and iommuReadLink are the sysfs seams, injectable for tests.
var (
	iommuReadFile = os.ReadFile
	iommuReadLink = os.Readlink
)

// readIommuMode reads the IOMMU mode of the GPU's PCI device from sysfs. A
// device without an IOMMU group sits on a machine with the IOMMU off. The
// group's type is the kernel's DMA domain: identity is passthrough, DMA and
// DMA-FQ are translated, unmanaged is a device given to VFIO. Nil off Linux,
// without a bus id, and when sysfs cannot be read.
func readIommuMode(busID string) *string {
	if busID == "" {
		return nil
	}
	device := filepath.Join("/sys/bus/pci/devices", sysfsBusID(busID))
	if _, err := iommuReadLink(filepath.Join(device, "iommu_group")); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logTopologyReadFailure("IOMMU group", err)
			return nil
		}
		// The device exists but has no group: the IOMMU is off. A missing
		// device directory is no reading at all.
		if _, statErr := iommuReadFile(filepath.Join(device, "vendor")); statErr != nil {
			return nil
		}
		return stringPointer("off")
	}
	content, err := iommuReadFile(filepath.Join(device, "iommu_group", "type"))
	if err != nil {
		logTopologyReadFailure("IOMMU group type", err)
		return nil
	}
	return stringPointer(iommuModeName(strings.TrimSpace(string(content))))
}

// iommuModeName is the contract's word for a kernel IOMMU domain type.
func iommuModeName(kernelType string) string {
	switch strings.ToUpper(kernelType) {
	case "IDENTITY":
		return "passthrough"
	case "DMA", "DMA-FQ":
		return "translated"
	default:
		return strings.ToLower(kernelType)
	}
}

// bitIndexes lists the set bits of NVML's affinity masks, 64 per word on a
// 64-bit machine, in ascending order.
func bitIndexes(words []uint, bitsPerWord int) []uint32 {
	var indexes []uint32
	for wordIndex, word := range words {
		for bit := range bitsPerWord {
			if word&(uint(1)<<uint(bit)) != 0 { //nolint:gosec // bit is below bitsPerWord, at most 64
				indexes = append(indexes, uint32(wordIndex*bitsPerWord+bit)) //nolint:gosec // CPU and NUMA indexes are far below uint32's bounds
			}
		}
	}
	return indexes
}

// cpuListString writes ascending CPU indexes as the kernel's CPU list:
// "0-23,48-71".
func cpuListString(cpus []uint32) string {
	var parts []string
	for start := 0; start < len(cpus); {
		end := start
		for end+1 < len(cpus) && cpus[end+1] == cpus[end]+1 {
			end++
		}
		if start == end {
			parts = append(parts, strconv.FormatUint(uint64(cpus[start]), 10))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", cpus[start], cpus[end]))
		}
		start = end + 1
	}
	return strings.Join(parts, ",")
}

// logTopologyReadFailure logs one topology read's failure with its complete
// reason: the inventory keeps the GPU and its other values.
func logTopologyReadFailure(what string, err error) {
	slog.Warn("GPU topology read failed", "value", what, "error", err.Error())
}

func stringPointer(value string) *string { return &value }
