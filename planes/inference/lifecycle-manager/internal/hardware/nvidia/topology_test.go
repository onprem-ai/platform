package nvidia

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// discoverTopology runs NVML discovery over the fake GPUs, in index order.
func discoverTopology(t *testing.T, devices ...fakeDevice) []domain.ComputeDeviceObservation {
	t.Helper()
	withSmiAbsent(t)
	withNoIommuSysfs(t)
	binding := &fakeBinding{deviceTotal: len(devices), devices: map[int]fakeDevice{}}
	for index, device := range devices {
		binding.devices[index] = device
	}
	provider := nvmlDetectionProvider(binding)
	detection := provider.Probe(context.Background())
	observations, err := provider.Discover(context.Background(), detection)
	if err != nil {
		t.Fatalf("Discover() error = %v", err)
	}
	return observations
}

// withNoIommuSysfs makes the IOMMU reads find no PCI device, as off Linux.
func withNoIommuSysfs(t *testing.T) {
	t.Helper()
	readFile, readLink := iommuReadFile, iommuReadLink
	iommuReadFile = func(string) ([]byte, error) { return nil, fs.ErrNotExist }
	iommuReadLink = func(string) (string, error) { return "", fs.ErrNotExist }
	t.Cleanup(func() { iommuReadFile, iommuReadLink = readFile, readLink })
}

func allP2P(status string) map[p2pKind]string {
	return map[p2pKind]string{p2pRead: status, p2pWrite: status, p2pAtomics: status, p2pNvlink: status, p2pPcie: status}
}

// TestTwoPcieGPUsOnOneCPU is the dev machine's shape: two RTX PRO 6000 without
// NVLink behind the CPU's host bridge, direct copies over PCIe allowed.
func TestTwoPcieGPUsOnOneCPU(t *testing.T) {
	first := fakeDevice{name: "NVIDIA RTX PRO 6000 Blackwell", uuid: "GPU-a", busID: "00000000:01:00.0", memory: memoryInfo{Total: 1}, topology: &fakeTopology{
		numaNodes: []uint32{0}, cpus: []uint32{0, 1, 2, 3, 8, 9}, noNvlink: true,
		paths: map[string]pciePathLevel{"GPU-b": pciePathHostBridge},
		p2p:   map[string]map[p2pKind]string{"GPU-b": {p2pRead: "ok", p2pWrite: "ok", p2pAtomics: "not-supported", p2pNvlink: "not-supported", p2pPcie: "ok"}},
	}}
	second := fakeDevice{name: "NVIDIA RTX PRO 6000 Blackwell", uuid: "GPU-b", busID: "00000000:03:00.0", memory: memoryInfo{Total: 1}, topology: &fakeTopology{
		numaNodes: []uint32{0}, cpus: []uint32{0, 1, 2, 3, 8, 9}, noNvlink: true,
	}}
	observations := discoverTopology(t, first, second)

	topology := observations[0].Topology
	if !reflect.DeepEqual(topology.NumaNodeIDs, []uint32{0}) {
		t.Fatalf("NUMA nodes = %v, want [0]", topology.NumaNodeIDs)
	}
	if topology.CPUAffinityList == nil || *topology.CPUAffinityList != "0-3,8-9" {
		t.Fatalf("CPU list = %v, want the kernel's list 0-3,8-9", topology.CPUAffinityList)
	}
	// No NVLink is a fact: zero links. The per-link facts have nothing to say.
	if topology.NvlinkLinkCount == nil || *topology.NvlinkLinkCount != 0 {
		t.Fatalf("NVLink links = %v, want a reported zero", topology.NvlinkLinkCount)
	}
	if topology.NvlinkActiveLinkCount != nil || topology.NvlinkVersion != nil || topology.NvlinkFabricState != nil {
		t.Fatalf("a GPU without NVLink reports link facts: %+v", topology)
	}

	if len(observations[0].PeerConnections) != 1 || len(observations[1].PeerConnections) != 0 {
		t.Fatalf("pairs = %d and %d, want the one pair on the first GPU only",
			len(observations[0].PeerConnections), len(observations[1].PeerConnections))
	}
	pair := observations[0].PeerConnections[0]
	if pair.PeerComputeDeviceID != "GPU-b" || pair.PciePath == nil || *pair.PciePath != "host-bridge" {
		t.Fatalf("pair = %+v, want GPU-b over the host bridge", pair)
	}
	if pair.NvlinkDirectLinkCount == nil || *pair.NvlinkDirectLinkCount != 0 || pair.NvlinkThroughNvswitch == nil || *pair.NvlinkThroughNvswitch {
		t.Fatalf("a pair without NVLink = %+v, want zero direct links and not through a switch", pair)
	}
	if *pair.P2PRead != "ok" || *pair.P2PAtomics != "not-supported" || *pair.P2PPcie != "ok" {
		t.Fatalf("P2P = read %v atomics %v pcie %v", *pair.P2PRead, *pair.P2PAtomics, *pair.P2PPcie)
	}
}

// hgxGPU is one GPU of an HGX board: 18 NVLink 4.0 links to the NVSwitches, the
// remote end of each the switch's bus id, never the peer GPU's.
func hgxGPU(uuid, busID string, peers map[string]pciePathLevel, fabric nvlinkFabricState) fakeDevice {
	links := make([]nvlinkLinkState, 18)
	for index := range links {
		links[index] = nvlinkLinkState{Active: true, Version: 6, RemoteType: nvlinkRemoteSwitch, RemoteBusID: "00000000:05:00.0"}
	}
	p2p := map[string]map[p2pKind]string{}
	for peer := range peers {
		p2p[peer] = allP2P("ok")
	}
	return fakeDevice{name: "NVIDIA H200", uuid: uuid, busID: busID, memory: memoryInfo{Total: 1}, topology: &fakeTopology{
		numaNodes: []uint32{0}, cpus: []uint32{0}, links: links, fabric: &fabric, paths: peers, p2p: p2p,
	}}
}

// TestNvswitchPairsComeFromTheRemoteType pins pitfall 8: on HGX the links lead
// to the switch, so no pair matches by PCI address, and the pair is through
// the NVSwitch because both GPUs reach one.
func TestNvswitchPairsComeFromTheRemoteType(t *testing.T) {
	completed := nvlinkFabricState{State: "completed", Health: "healthy"}
	observations := discoverTopology(t,
		hgxGPU("GPU-0", "00000000:18:00.0", map[string]pciePathLevel{"GPU-1": pciePathCPUInterconnect}, completed),
		hgxGPU("GPU-1", "00000000:2A:00.0", nil, completed),
	)
	topology := observations[0].Topology
	if *topology.NvlinkLinkCount != 18 || *topology.NvlinkActiveLinkCount != 18 || *topology.NvlinkActiveLinksToNvswitch != 18 || *topology.NvlinkActiveLinksToGPU != 0 {
		t.Fatalf("links = %d/%d active, %d to switch, %d to GPU; want 18/18, 18, 0",
			*topology.NvlinkLinkCount, *topology.NvlinkActiveLinkCount, *topology.NvlinkActiveLinksToNvswitch, *topology.NvlinkActiveLinksToGPU)
	}
	if topology.NvlinkVersion == nil || *topology.NvlinkVersion != "4.0" {
		t.Fatalf("NVLink version = %v, want 4.0 (NVML's enum 6 is not the version number)", topology.NvlinkVersion)
	}
	if *topology.NvlinkFabricState != "completed" || *topology.NvlinkFabricHealth != "healthy" || topology.NvlinkFabricError != nil {
		t.Fatalf("fabric = %v/%v/%v", *topology.NvlinkFabricState, *topology.NvlinkFabricHealth, topology.NvlinkFabricError)
	}
	pair := observations[0].PeerConnections[0]
	if *pair.NvlinkDirectLinkCount != 0 || !*pair.NvlinkThroughNvswitch {
		t.Fatalf("pair = %d direct links, through switch %v; want 0 and true", *pair.NvlinkDirectLinkCount, *pair.NvlinkThroughNvswitch)
	}
	// The PCIe path is the PCIe path, even with NVLink between them.
	if *pair.PciePath != "cpu-interconnect" {
		t.Fatalf("PCIe path = %v, want cpu-interconnect", *pair.PciePath)
	}
}

// TestFabricInProgressIsReported pins pitfall 9: an SXM GPU whose fabric
// manager did not finish has no active links and says so.
func TestFabricInProgressIsReported(t *testing.T) {
	stuck := nvlinkFabricState{State: "in-progress"}
	device := hgxGPU("GPU-0", "00000000:18:00.0", nil, stuck)
	for index := range device.topology.links {
		device.topology.links[index] = nvlinkLinkState{}
	}
	topology := discoverTopology(t, device)[0].Topology
	if *topology.NvlinkFabricState != "in-progress" || topology.NvlinkFabricHealth != nil {
		t.Fatalf("fabric = %v/%v, want in-progress without health", *topology.NvlinkFabricState, topology.NvlinkFabricHealth)
	}
	if *topology.NvlinkLinkCount != 18 || *topology.NvlinkActiveLinkCount != 0 || topology.NvlinkVersion != nil {
		t.Fatalf("links = %d, %d active, version %v; want 18, 0, none", *topology.NvlinkLinkCount, *topology.NvlinkActiveLinkCount, topology.NvlinkVersion)
	}
}

// TestBridgeLinksCountOnlyWhenActive pins pitfalls 6 and 7: a bridge-capable
// PCIe card answers a state for its links with no bridge fitted, and the walk
// ends where the driver's links end.
func TestBridgeLinksCountOnlyWhenActive(t *testing.T) {
	unbridged := fakeDevice{name: "NVIDIA H100 PCIe", uuid: "GPU-x", busID: "00000000:01:00.0", memory: memoryInfo{Total: 1}, topology: &fakeTopology{
		links: []nvlinkLinkState{{}, {}, {}, {}},
	}}
	topology := discoverTopology(t, unbridged)[0].Topology
	if *topology.NvlinkLinkCount != 4 || *topology.NvlinkActiveLinkCount != 0 {
		t.Fatalf("links = %d, %d active; want 4 links, none active", *topology.NvlinkLinkCount, *topology.NvlinkActiveLinkCount)
	}
}

// TestBridgedPairCountsEachLinkOnce: two H200 NVL joined by a bridge see the
// same links from both ends; the pair counts them once.
func TestBridgedPairCountsEachLinkOnce(t *testing.T) {
	bridge := func(remote string) []nvlinkLinkState {
		return []nvlinkLinkState{
			{Active: true, Version: 6, RemoteType: nvlinkRemoteGPU, RemoteBusID: remote},
			{Active: true, Version: 6, RemoteType: nvlinkRemoteGPU, RemoteBusID: remote},
			{Active: false},
		}
	}
	// The remote bus ids are spelled with the legacy four-digit domain and
	// upper case: the match is on the normalized id.
	first := fakeDevice{name: "NVIDIA H200 NVL", uuid: "GPU-a", busID: "00000000:1b:00.0", memory: memoryInfo{Total: 1}, topology: &fakeTopology{
		links: bridge("0000:2C:00.0"), paths: map[string]pciePathLevel{"GPU-b": pciePathCPUInterconnect},
	}}
	second := fakeDevice{name: "NVIDIA H200 NVL", uuid: "GPU-b", busID: "00000000:2c:00.0", memory: memoryInfo{Total: 1}, topology: &fakeTopology{
		links: bridge("0000:1B:00.0"),
	}}
	observations := discoverTopology(t, first, second)
	if *observations[0].Topology.NvlinkActiveLinksToGPU != 2 {
		t.Fatalf("links to GPU = %d, want 2", *observations[0].Topology.NvlinkActiveLinksToGPU)
	}
	pair := observations[0].PeerConnections[0]
	if *pair.NvlinkDirectLinkCount != 2 || *pair.NvlinkThroughNvswitch {
		t.Fatalf("pair = %d direct links, through switch %v; want 2, false", *pair.NvlinkDirectLinkCount, *pair.NvlinkThroughNvswitch)
	}
}

// TestFailedTopologyReadsStayAbsent: a failed read leaves only its value
// absent, and the GPU and the pair stay in the inventory.
func TestFailedTopologyReadsStayAbsent(t *testing.T) {
	broken := errors.New("NVML could not read the NUMA nodes: ERROR_UNKNOWN")
	first := fakeDevice{name: "GPU", uuid: "GPU-a", memory: memoryInfo{Total: 1}, topology: &fakeTopology{
		readError: broken, nvlinkError: errors.New("NVML could not read the state of NVLink link 0: ERROR_UNKNOWN"),
		pairsError: errors.New("NVML could not read the PCIe path between two GPUs: ERROR_UNKNOWN"),
	}}
	second := fakeDevice{name: "GPU", uuid: "GPU-b", memory: memoryInfo{Total: 1}}
	observations := discoverTopology(t, first, second)
	if len(observations) != 2 {
		t.Fatalf("observations = %d, want both GPUs", len(observations))
	}
	topology := observations[0].Topology
	if topology.NumaNodeIDs != nil || topology.CPUAffinityList != nil || topology.NvlinkLinkCount != nil {
		t.Fatalf("failed reads produced values: %+v", topology)
	}
	pair := observations[0].PeerConnections[0]
	if pair.PciePath != nil || pair.P2PRead != nil {
		t.Fatalf("failed pair reads produced values: %+v", pair)
	}
}

// TestSampleReadsTheLiveNvlinkState: every telemetry sample carries the
// active links and the fabric now, so a link that drops after the node
// started is seen; a GPU without NVLink carries neither.
func TestSampleReadsTheLiveNvlinkState(t *testing.T) {
	withSmiAbsent(t)
	withNoIommuSysfs(t)
	degraded := nvlinkFabricState{State: "completed", Health: "limited-capacity"}
	hgx := hgxGPU("GPU-0", "00000000:18:00.0", nil, degraded)
	hgx.topology.links[3] = nvlinkLinkState{}
	plain := fakeDevice{name: "NVIDIA RTX PRO 6000 Blackwell", uuid: "GPU-1", memory: memoryInfo{Total: 1}, topology: &fakeTopology{noNvlink: true}}
	binding := &fakeBinding{deviceTotal: 2, devices: map[int]fakeDevice{0: hgx, 1: plain}}
	provider := nvmlDetectionProvider(binding)
	_, telemetry, err := provider.Sample(context.Background(), provider.Probe(context.Background()))
	if err != nil {
		t.Fatalf("Sample() error = %v", err)
	}
	sample := telemetry[0]
	if sample.NvlinkActiveLinkCount == nil || *sample.NvlinkActiveLinkCount != 17 {
		t.Fatalf("active links = %v, want 17 of 18", sample.NvlinkActiveLinkCount)
	}
	if *sample.NvlinkFabricState != "completed" || *sample.NvlinkFabricHealth != "limited-capacity" {
		t.Fatalf("fabric = %v/%v", *sample.NvlinkFabricState, *sample.NvlinkFabricHealth)
	}
	if telemetry[1].NvlinkActiveLinkCount != nil || telemetry[1].NvlinkFabricState != nil {
		t.Fatalf("a GPU without NVLink sampled NVLink facts: %+v", telemetry[1])
	}
}

func TestCPUListString(t *testing.T) {
	for _, tc := range []struct {
		cpus []uint32
		want string
	}{
		{[]uint32{0}, "0"},
		{[]uint32{0, 1, 2, 3}, "0-3"},
		{[]uint32{0, 1, 2, 3, 48, 49, 50, 96}, "0-3,48-50,96"},
	} {
		if got := cpuListString(tc.cpus); got != tc.want {
			t.Fatalf("cpuListString(%v) = %q, want %q", tc.cpus, got, tc.want)
		}
	}
}

func TestBitIndexesReadsEveryWord(t *testing.T) {
	got := bitIndexes([]uint{0b101, 1}, 64)
	if want := []uint32{0, 2, 64}; !reflect.DeepEqual(got, want) {
		t.Fatalf("bitIndexes = %v, want %v", got, want)
	}
}

func TestBusIDSpellings(t *testing.T) {
	if normalizedBusID("00000000:1B:00.0") != normalizedBusID("0000:1b:00.0") {
		t.Fatal("NVML's and the legacy spelling of one bus id differ")
	}
	if got := sysfsBusID("00000000:01:00.0"); got != "0000:01:00.0" {
		t.Fatalf("sysfsBusID = %q, want the kernel's 0000:01:00.0", got)
	}
}

// TestIommuMode pins pitfall 3's companion fact: the kernel's domain type of
// the GPU's IOMMU group, and "off" for a device without a group.
func TestIommuMode(t *testing.T) {
	cases := []struct {
		name      string
		groupType string
		noGroup   bool
		noDevice  bool
		want      *string
	}{
		{name: "passthrough", groupType: "identity\n", want: stringPointer("passthrough")},
		{name: "translated", groupType: "DMA-FQ\n", want: stringPointer("translated")},
		{name: "vfio", groupType: "unmanaged\n", want: stringPointer("unmanaged")},
		{name: "off", noGroup: true, want: stringPointer("off")},
		{name: "no device", noGroup: true, noDevice: true, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			readFile, readLink := iommuReadFile, iommuReadLink
			t.Cleanup(func() { iommuReadFile, iommuReadLink = readFile, readLink })
			iommuReadLink = func(path string) (string, error) {
				if !strings.HasPrefix(path, "/sys/bus/pci/devices/0000:01:00.0/") {
					t.Fatalf("read link %s, want the GPU's sysfs device", path)
				}
				if tc.noGroup {
					return "", os.ErrNotExist
				}
				return "../../../kernel/iommu_groups/14", nil
			}
			iommuReadFile = func(path string) ([]byte, error) {
				if strings.HasSuffix(path, "/vendor") {
					if tc.noDevice {
						return nil, os.ErrNotExist
					}
					return []byte("0x10de\n"), nil
				}
				return []byte(tc.groupType), nil
			}
			got := readIommuMode("00000000:01:00.0")
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("readIommuMode = %v, want %v", got, tc.want)
			}
		})
	}
}
