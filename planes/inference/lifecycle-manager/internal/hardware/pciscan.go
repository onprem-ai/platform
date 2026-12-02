// The vendor hardware-presence scan, gate 1 of every PCI-visible vendor's
// detection chain: the driver-independent evidence that hardware of this
// vendor exists in this machine. Three sources, cheapest first — the
// kernel's own PCI device list, the vendor's /dev device nodes, and lspci —
// and a scan of all of them still costs milliseconds, because /sys and /dev
// are kernel memory (they cannot block on real disk I/O or a network mount)
// and lspci is one bounded subprocess.

package hardware

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// VendorHardwareSpec is what one vendor's gate-1 scan looks for.
type VendorHardwareSpec struct {
	// Name is the vendor's canonical name, "nvidia", "amd", "intel".
	Name string
	// PciVendorID is the vendor's PCI id without the 0x prefix, "10de".
	PciVendorID string
	// DeviceNodeGlob is the vendor's device-node pattern, "/dev/nvidia*";
	// empty when the vendor has none (Intel's i915 exposes no stable
	// single-vendor node).
	DeviceNodeGlob string
}

// PciDeviceObservation is one display controller the scan found.
type PciDeviceObservation struct {
	// Address is the PCI address, "0000:01:00.0".
	Address string
	// VendorID is the vendor's PCI id, "10de".
	VendorID string
	// DeviceID is the device's PCI id, "2bb1".
	DeviceID string
}

// PciIdentifier renders the observation's PCI identifier, "10de:2bb1".
func (o PciDeviceObservation) PciIdentifier() string {
	return o.VendorID + ":" + o.DeviceID
}

// Presence is gate 1's answer: whether vendor hardware exists, the
// display controllers the scan could name, and which sources produced
// evidence — the failure reason names every place the scan looked.
type Presence struct {
	// Found says hardware of this vendor exists in this machine.
	Found bool
	// Devices are the display controllers found, in PCI address order.
	Devices []PciDeviceObservation
	// Sources that produced evidence, in probe order ("pci-scan",
	// "device-nodes", "lspci"); empty when nothing was found.
	Sources []string
}

// pciScanSysfsDirectory is the kernel's own PCI device list.
const pciScanSysfsDirectory = "/sys/bus/pci/devices"

// displayControllerClassPrefix is the PCI class of display controllers,
// normalized without the 0x prefix ("03" matches class 0x030000 VGA and
// 0x0380 display-other): a vendor scan without the class filter would count
// the same vendor's audio and USB-C controller functions as GPUs.
const displayControllerClassPrefix = "03"

// execLspciOutput is the lspci seam, injectable for tests. lspci is the
// third source, run only when the kernel's list is unreadable.
var execLspciOutput = func() ([]byte, error) {
	return exec.Command("lspci", "-mm").Output() //nolint:gosec // fixed lspci invocation with constant arguments, never operator input
}

// DetectVendorHardware runs gate 1 for one vendor: the kernel's PCI list
// filtered to this vendor's display controllers, the vendor's device nodes,
// and lspci when the kernel's list is unreadable. A vendor with no hardware
// answers Found=false with every source that was consulted, so the operator
// sees where the node looked. Every source the scan consulted is captured
// as probe evidence — what was read and what came back.
func DetectVendorHardware(spec VendorHardwareSpec) (Presence, []probeevidence.Evidence) {
	presence := Presence{}
	var evidence []probeevidence.Evidence

	// Source 1 — the kernel's own PCI device list. A read failure means the
	// list is unavailable in this environment (a container hiding /sys, an
	// unusual platform), not that no hardware exists; the scan falls through
	// to the remaining sources and the reason carries the failure.
	devices, sysfsErr := scanSysfsPciDisplayControllers(spec.PciVendorID)
	evidence = append(evidence, probeevidence.Capture(
		"read "+pciScanSysfsDirectory+" for "+spec.PciVendorID+" display controllers (the kernel's PCI device list)",
		renderSysfsScanAnswer(spec.PciVendorID, devices),
		sysfsErr))
	if sysfsErr == nil && len(devices) > 0 {
		presence.Found = true
		presence.Devices = devices
		presence.Sources = append(presence.Sources, "pci-scan")
		return presence, evidence
	}

	// Source 2 — the vendor's device nodes, which exist only when a driver
	// created them; strong evidence the hardware is present even when the
	// PCI list is unreadable.
	if spec.DeviceNodeGlob != "" {
		nodes, globErr := filepath.Glob(spec.DeviceNodeGlob)
		evidence = append(evidence, probeevidence.Capture(
			"list "+spec.DeviceNodeGlob,
			renderDeviceNodeAnswer(nodes),
			globErr))
		if globErr == nil && len(nodes) > 0 {
			presence.Found = true
			presence.Sources = append(presence.Sources, "device-nodes")
			// The nodes name no PCI device, so the device list stays as the
			// PCI scan left it; the driver gate names the devices when it
			// works.
			return presence, evidence
		}
	}

	// Source 3 — lspci, when the kernel's list could not be read at all.
	// A readable empty list already answered "none of this vendor's display
	// controllers exist", which lspci would only repeat.
	if sysfsErr != nil {
		devices, rawOutput, lspciErr := scanLspciDisplayControllers(spec.PciVendorID)
		evidence = append(evidence, probeevidence.CaptureCommand("lspci -mm", rawOutput, lspciErr))
		if lspciErr == nil && len(devices) > 0 {
			presence.Found = true
			presence.Devices = devices
			presence.Sources = append(presence.Sources, "lspci")
			return presence, evidence
		}
	}
	return presence, evidence
}

// renderSysfsScanAnswer renders source 1's answer for the evidence record:
// the display controllers the filtered read matched, one per line, or the
// explicit none-found line — never an empty string, which would read as a
// failed probe.
func renderSysfsScanAnswer(vendorID string, devices []PciDeviceObservation) string {
	if len(devices) == 0 {
		return "no " + vendorID + " display controllers in the kernel's PCI device list"
	}
	lines := make([]string, 0, len(devices))
	for _, device := range devices {
		lines = append(lines, device.Address+" "+device.PciIdentifier())
	}
	return strings.Join(lines, "\n")
}

// renderDeviceNodeAnswer renders source 2's answer for the evidence record.
func renderDeviceNodeAnswer(nodes []string) string {
	if len(nodes) == 0 {
		return "no matches"
	}
	return strings.Join(nodes, "\n")
}

// scanSysfsPciDisplayControllers reads the kernel's PCI device list and
// returns this vendor's display controllers, in address order. /sys is
// kernel memory: these reads cannot block and need no offloading.
func scanSysfsPciDisplayControllers(vendorID string) ([]PciDeviceObservation, error) {
	entries, err := os.ReadDir(pciScanSysfsDirectory)
	if err != nil {
		return nil, err
	}
	var devices []PciDeviceObservation
	for _, entry := range entries {
		address := entry.Name()
		vendor, vendorErr := readSysfsPciIDFile(filepath.Join(pciScanSysfsDirectory, address, "vendor"))
		class, classErr := readSysfsPciIDFile(filepath.Join(pciScanSysfsDirectory, address, "class"))
		device, deviceErr := readSysfsPciIDFile(filepath.Join(pciScanSysfsDirectory, address, "device"))
		if vendorErr != nil || classErr != nil || deviceErr != nil {
			// One device's ids being unreadable is that device's fact, not
			// the whole scan's: the rest of the list still answers.
			continue
		}
		if vendor != vendorID || !strings.HasPrefix(class, displayControllerClassPrefix) {
			continue
		}
		devices = append(devices, PciDeviceObservation{
			Address:  address,
			VendorID: vendor,
			DeviceID: device,
		})
	}
	return devices, nil
}

// readSysfsPciIDFile reads one /sys PCI id file ("0x10de\n") into its
// normalized form ("10de").
func readSysfsPciIDFile(path string) (string, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // a fixed path under the kernel's PCI device list; never operator input
	if err != nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(raw)), "0x"))), nil
}

// lspciMachineLine parses one `lspci -mm` line; the optional domain part
// covers both lspci spellings ("01:00.0" and "0000:01:00.0"):
//
//	01:00.0 "VGA compatible controller [0300]" "NVIDIA Corporation" "Device [10de:2bb1]" -r a1
var lspciMachineLine = regexp.MustCompile(`^((?:[0-9a-f]{4}:)?[0-9a-f]{2}:[0-9a-f]{2}\.[0-9a-f]) "(.*) \[([0-9a-f]{4})\]"`)

// scanLspciDisplayControllers parses lspci's machine-readable output for
// this vendor's display controllers, returning the raw output alongside the
// parse so the caller's evidence records what lspci actually printed.
func scanLspciDisplayControllers(vendorID string) (devices []PciDeviceObservation, rawOutput []byte, err error) {
	output, err := execLspciOutput()
	if err != nil {
		return nil, output, err
	}
	for _, line := range strings.Split(string(output), "\n") {
		match := lspciMachineLine.FindStringSubmatch(strings.TrimSpace(line))
		if match == nil {
			continue
		}
		address, classID := match[1], match[3]
		if !strings.HasPrefix(classID, displayControllerClassPrefix) {
			continue
		}
		deviceID := lspciDeviceID(line)
		if deviceID == "" {
			continue
		}
		if lspciVendorID(line) != vendorID {
			continue
		}
		devices = append(devices, PciDeviceObservation{
			Address:  address,
			VendorID: vendorID,
			DeviceID: deviceID,
		})
	}
	return devices, output, nil
}

// lspciDeviceIDs pulls every "[vendor:device]" id pair from an lspci line;
// the first is the device's own id.
var lspciDeviceIDs = regexp.MustCompile(`\[([0-9a-f]{4}):([0-9a-f]{4})\]`)

func lspciDeviceID(line string) string {
	match := lspciDeviceIDs.FindStringSubmatch(line)
	if match == nil {
		return ""
	}
	return match[2]
}

func lspciVendorID(line string) string {
	match := lspciDeviceIDs.FindStringSubmatch(line)
	if match == nil {
		return ""
	}
	return match[1]
}
