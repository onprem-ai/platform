package config

import (
	"fmt"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/controlplaneaddress"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

// renamedSettings maps the earlier name of a setting to its name. A
// configuration file with an earlier name keeps working for good, so an update
// never needs an edit; onprem-ai-node config names the new name.
var renamedSettings = map[string]string{
	"BOOTSTRAP_CONTROL_PLANE_ADDRESSES": "CONTROL_PLANE_ADDRESSES",
	"DISTRIBUTION_BASE_URL":             "SOFTWARE_RELEASE_URL",
}

// SettingOf is the setting that a name of the configuration file means, in the
// name this release uses.
func SettingOf(name string) string {
	if current, renamed := renamedSettings[name]; renamed {
		return current
	}
	return name
}

// withEarlierNames is getenv that also finds a setting under its earlier name.
// The service manager hands the service the file's names as they are written.
// The current name wins: with the older configuration file beside the current
// one, the service gets the lines of both.
func withEarlierNames(getenv func(string) string) func(string) string {
	return func(name string) string {
		if value := getenv(name); strings.TrimSpace(value) != "" {
			return value
		}
		for earlier, current := range renamedSettings {
			if current == name {
				return getenv(earlier)
			}
		}
		return ""
	}
}

// EarlierNameConflicts names each setting that getenv gives two values, under
// its earlier and its current name. The service runs with the current name's
// value and says so; a command refuses the file.
func EarlierNameConflicts(getenv func(string) string) []string {
	var conflicts []string
	for _, setting := range fileSettings {
		for earlier, current := range renamedSettings {
			if current != setting.name {
				continue
			}
			first, second := strings.TrimSpace(getenv(earlier)), strings.TrimSpace(getenv(current))
			if first != "" && second != "" && !sameSettingValue(current, first, second) {
				conflicts = append(conflicts, fmt.Sprintf("%s and %s name different values. %s is the earlier name of %s: "+
					"the inference node uses %s. Keep only the line with %s", earlier, current, earlier, current, current, current))
			}
		}
	}
	return conflicts
}

// sameSettingValue says whether two values of one setting mean the same.
func sameSettingValue(name, first, second string) bool {
	switch strings.ToUpper(name) {
	case "CONTROL_PLANE_ADDRESSES":
		firstList, firstErr := controlplaneaddress.ParseList(first)
		secondList, secondErr := controlplaneaddress.ParseList(second)
		if firstErr == nil && secondErr == nil {
			return strings.Join(firstList, ",") == strings.Join(secondList, ",")
		}
	case "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY":
		return outboundproxy.SameAddress(first, second)
	case "NO_PROXY":
		return outboundproxy.SameExceptions(first, second)
	}
	return strings.TrimRight(strings.TrimSpace(first), "/") == strings.TrimRight(strings.TrimSpace(second), "/")
}
