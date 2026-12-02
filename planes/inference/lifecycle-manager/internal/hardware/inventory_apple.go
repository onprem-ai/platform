package hardware

import (
	"encoding/json"
	"os/exec"
	"strings"
)

// runSystemProfiler runs Apple's hardware and software reporters; they only
// exist on macOS, and a failure sends the caller to the inferred fallback.
// The software section is where the macOS product version lives — the
// hardware section alone cannot answer "which macOS is this".
func runSystemProfiler() (string, error) {
	output, err := exec.Command("/usr/sbin/system_profiler", "SPHardwareDataType", "SPSoftwareDataType", "-json").Output() //nolint:noctx // the inventory collection chain (runSystemProfiler up through CollectNodeHardwareInventory) is synchronous and context-free, and its callers live outside this package; system_profiler has no context to inherit here
	if err != nil {
		return "", err
	}
	return string(output), nil
}

// parseMacOSProductVersion reads the software section's os_version line
// ("macOS 26.4.1 (25E253)", or the pre-Catalina "OS X 10.11.6 (15G22010)")
// and returns the product version alone ("26.4.1"). A missing software
// section or an unrecognized shape answers nil — never a guess.
func parseMacOSProductVersion(output string) *string {
	var parsed map[string][]map[string]any
	if err := json.Unmarshal([]byte(output), &parsed); err != nil {
		return nil
	}
	entries, ok := parsed["SPSoftwareDataType"]
	if !ok || len(entries) == 0 {
		return nil
	}
	osVersion := stringFromAny(entries[0]["os_version"])
	if osVersion == nil {
		return nil
	}
	for _, prefix := range []string{"macOS ", "OS X "} {
		if strings.HasPrefix(*osVersion, prefix) {
			if version := strings.TrimSpace(strings.TrimPrefix(*osVersion, prefix)); version != "" {
				if space := strings.IndexByte(version, ' '); space >= 0 {
					version = version[:space]
				}
				return &version
			}
		}
	}
	return nil
}

// parseSystemProfiler pulls the four keys system_profiler reports.
func parseSystemProfiler(output string) (machineModel, machineName, chipType, modelNumber *string) {
	var parsed map[string][]map[string]any
	if err := json.Unmarshal([]byte(output), &parsed); err != nil {
		return nil, nil, nil, nil
	}
	entries, ok := parsed["SPHardwareDataType"]
	if !ok || len(entries) == 0 {
		return nil, nil, nil, nil
	}
	entry := entries[0]
	return stringFromAny(entry["machine_model"]),
		stringFromAny(entry["machine_name"]),
		stringFromAny(entry["chip_type"]),
		stringFromAny(entry["model_number"])
}

// parseAppleIdentitySignals pulls the hardware fingerprint's two Apple facts
// from the same profiler report: the machine's serial number and its hardware
// UUID (the SMBIOS system UUID's Apple spelling). Either may be absent — the
// profiler's report decides, never a guess here.
func parseAppleIdentitySignals(output string) (serial, hardwareUUID *string) {
	var parsed map[string][]map[string]any
	if err := json.Unmarshal([]byte(output), &parsed); err != nil {
		return nil, nil
	}
	entries, ok := parsed["SPHardwareDataType"]
	if !ok || len(entries) == 0 {
		return nil, nil
	}
	entry := entries[0]
	return stringFromAny(entry["serial_number"]), stringFromAny(entry["platform_UUID"])
}

func stringFromAny(value any) *string {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return nil
	}
	return &text
}
