package controlplane

import (
	"context"
	"fmt"
	"strings"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// doctorConfigFile reports the administrator's config file: missing (the
// machine runs with the settings in effect), a mistake or a warning with its
// line, and the edits that wait for onprem-ai-ctl config apply.
func doctorConfigFile(machine Machine, layout Layout) Check {
	check := Check{Name: "config file"}
	report, err := machine.ReadSettingsReport(layout, true)
	if err != nil {
		check.Detail = err.Error()
		check.Fix = fmt.Sprintf("Check %s, then run onprem-ai-ctl doctor again.", layout.AdministratorConfigFile())
		return check
	}
	if !report.ConfigFileExists {
		check.OK = true
		check.Detail = fmt.Sprintf("%s does not exist; the control plane runs with the settings in %s and %s",
			report.ConfigFile, layout.EnvironmentFile(), layout.SettingsFile())
		return check
	}
	if len(report.Mistakes) > 0 {
		check.Detail = fmt.Sprintf("%s cannot be applied: %s", report.ConfigFile, strings.Join(report.Mistakes, "; "))
		check.Fix = fmt.Sprintf("Correct the lines in %s, then run sudo onprem-ai-ctl config apply.", report.ConfigFile)
		return check
	}
	waiting := report.NotAppliedNames()
	check.OK = len(report.SkippedLines) == 0 && len(waiting) == 0
	set := 0
	for _, setting := range report.Settings {
		if setting.Source == SettingFromConfigFile {
			set++
		}
	}
	check.Detail = fmt.Sprintf("%s, %d settings in effect", report.ConfigFile, set)
	for _, renamed := range report.RenamedLines {
		check.Detail += "; " + renamed
	}
	var fixes []string
	if len(report.SkippedLines) > 0 {
		check.Detail += "; skipped: " + strings.Join(report.SkippedLines, "; ")
		fixes = append(fixes, fmt.Sprintf("Correct or remove the skipped lines in %s.", report.ConfigFile))
	}
	if len(waiting) > 0 {
		check.Detail += "; edits not applied yet: " + strings.Join(waiting, ", ")
		fixes = append(fixes, "Run sudo onprem-ai-ctl config apply to apply them.")
	}
	check.Fix = strings.Join(fixes, " ")
	return check
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

// doctorEngineProxy compares the container engine's own proxy, which it
// downloads the images through, with the control plane's: an engine without
// a proxy on a machine whose control plane uses one cannot download an image
// that is not on the machine yet.
func doctorEngineProxy(ctx context.Context, stack engine.Stack, environment map[string]string) Check {
	check := Check{Name: "container engine proxy"}
	platform := environment["HTTPS_PROXY"]
	setting, err := stack.EngineProxy(ctx)
	if err != nil {
		check.OK = true
		check.Detail = fmt.Sprintf("the container engine's own proxy could not be read (%v)", err)
		return check
	}
	engineProxy := setting.HTTPSProxy
	if engineProxy == "" {
		engineProxy = setting.HTTPProxy
	}
	switch {
	case platform == "" && engineProxy == "":
		check.OK = true
		check.Detail = "none, as the control plane's"
	case platform == "":
		check.OK = true
		check.Detail = fmt.Sprintf("%s; the control plane uses none", redactProxySetting(engineProxy))
	case engineProxy == "":
		check.Detail = fmt.Sprintf("none, but the control plane uses %s: the container engine cannot download an image that is not on this machine", redactProxySetting(platform))
		check.Fix = "Give the container engine the proxy too (guide \"Outbound proxy\", step 2), then run onprem-ai-ctl doctor again."
	default:
		check.OK = true
		check.Detail = redactProxySetting(engineProxy)
		if redactProxySetting(engineProxy) != redactProxySetting(platform) {
			check.Detail += fmt.Sprintf("; the control plane uses %s (both work when each reaches the internet)", redactProxySetting(platform))
		}
	}
	return check
}
