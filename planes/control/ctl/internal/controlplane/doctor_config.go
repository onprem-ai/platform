package controlplane

import (
	"context"
	"fmt"
	"strings"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// doctorConfigFile reports the administrator's config file: missing (the
// machine runs with the settings in effect), a mistake or a warning with its
// line, and the edits that wait for onprem-ai-ctl apply.
func doctorConfigFile(machine Machine, layout Layout) Check {
	check := Check{Name: "config file"}
	settings, found, err := machine.ReadAdministratorConfig(layout)
	if !found && err == nil {
		check.OK = true
		check.Detail = fmt.Sprintf("%s does not exist; the control plane runs with the settings in %s and %s",
			settings.Path, layout.EnvironmentFile(), layout.SettingsFile())
		return check
	}
	if err == nil {
		err = settings.ApplyToCompose(&ComposeEnvironment{}, DefaultDistributionBaseURL)
	}
	if refusal, isRefusal := err.(*ConfigFileError); isRefusal {
		check.Detail = fmt.Sprintf("%s cannot be applied: %s", settings.Path, strings.Join(refusal.Mistakes, "; "))
		check.Fix = fmt.Sprintf("Correct the lines in %s, then run sudo onprem-ai-ctl apply.", settings.Path)
		return check
	}
	if err != nil {
		check.Detail = err.Error()
		check.Fix = fmt.Sprintf("Check %s, then run onprem-ai-ctl doctor again.", settings.Path)
		return check
	}
	waiting := configWaiting(machine, layout, settings)
	check.OK = len(settings.Warnings) == 0 && len(waiting) == 0
	check.Detail = fmt.Sprintf("%s, %d settings set", settings.Path, len(settings.Values))
	var fixes []string
	if len(settings.Warnings) > 0 {
		check.Detail += "; skipped: " + strings.Join(settings.Warnings, "; ")
		fixes = append(fixes, fmt.Sprintf("Correct or remove the skipped lines in %s.", settings.Path))
	}
	if len(waiting) > 0 {
		check.Detail += "; edits not applied yet: " + strings.Join(waiting, ", ")
		fixes = append(fixes, "Run sudo onprem-ai-ctl apply to apply them.")
	}
	check.Fix = strings.Join(fixes, " ")
	return check
}

// configWaiting are the names whose value in the config file differs from
// the value in effect.
func configWaiting(machine Machine, layout Layout, settings AdministratorConfig) []string {
	compose, _ := machine.ReadEnvironment(layout.EnvironmentFile())
	services, _ := machine.ReadEnvironment(layout.SettingsFile())
	wanted := settings.OverlayCompose(map[string]string{})
	var waiting []string
	for _, name := range sortedSettingNames() {
		switch AdministratorConfigNames[name] {
		case ScopeCompose:
			want, have := wanted[name], compose[name]
			if name == "INFERENCE_PORT" || name == "CONTROL_PLANE_PORT" || name == "DISTRIBUTION_BASE_URL" {
				if want == "" {
					continue // the default; compared when set
				}
			}
			if strings.TrimRight(want, "/") != strings.TrimRight(have, "/") {
				waiting = append(waiting, name)
			}
		case ScopeServices:
			want, set := settings.Values[name]
			if !set && contains(firstStartSettings, name) {
				continue
			}
			if want != services[name] {
				waiting = append(waiting, name)
			}
		}
	}
	return waiting
}

func sortedSettingNames() []string {
	names := map[string]string{}
	for name := range AdministratorConfigNames {
		names[name] = ""
	}
	return SortedNames(names)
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
