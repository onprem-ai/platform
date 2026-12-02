package controlplane

import (
	"context"
	"fmt"
)

// ApplyResult is what Apply did.
type ApplyResult struct {
	// Changed says whether a generated file changed, and so whether the
	// services were started again.
	Changed bool
}

// Apply applies the administrator's config file: it checks the whole file,
// writes the generated files from it, and brings up every service whose
// settings changed, waiting until each is healthy. A file with a mistake
// changes nothing. A start that fails puts the previous generated files back
// and starts the control plane with them again. dryRun only checks the file.
func (o Operator) Apply(ctx context.Context, dryRun bool) (ApplyResult, error) {
	if err := o.requireInstalled(); err != nil {
		return ApplyResult{}, err
	}
	o.writeConfigHelpFile()
	if dryRun {
		settings, found, err := o.Machine.ReadAdministratorConfig(o.Layout)
		for _, warning := range settings.Warnings {
			o.say("Warning: %s: %s", settings.Path, warning)
		}
		if err != nil {
			return ApplyResult{}, ConfigFileRefusal(err)
		}
		if !found {
			return ApplyResult{}, configFileMissing(o.Layout)
		}
		if err := settings.ApplyToCompose(&ComposeEnvironment{}, DefaultDistributionBaseURL); err != nil {
			return ApplyResult{}, ConfigFileRefusal(err)
		}
		o.say("The config file %s can be applied (%d settings set). Nothing was changed.", settings.Path, len(settings.Values))
		return ApplyResult{}, nil
	}
	if !o.Machine.Exists(o.Layout.AdministratorConfigFile()) {
		return ApplyResult{}, configFileMissing(o.Layout)
	}
	if err := CheckEngine(ctx, o.Stack); err != nil {
		return ApplyResult{}, err
	}
	lock, err := o.lock(ctx, "onprem-ai-ctl apply")
	if err != nil {
		return ApplyResult{}, err
	}
	defer lock.Release()
	generated, err := o.Machine.GenerateFromAdministratorConfig(o.Layout, true, o.say)
	if err != nil {
		return ApplyResult{}, err
	}
	if !generated.Changed {
		o.say("No setting changed. Nothing was restarted.")
		return ApplyResult{}, nil
	}
	o.say("Starting the services whose settings changed (this waits until every service is healthy)")
	startErr := o.Stack.StartAndWaitHealthy(ctx, installed, nil, HealthTimeout, o.Output)
	if startErr == nil {
		return ApplyResult{Changed: true}, o.recordKeeperActivity("kept", "settings applied by onprem-ai-ctl apply")
	}
	release := "the installed release"
	if record, err := InstalledRelease(o.Machine, o.Layout); err == nil && record.Release != "" {
		release = record.Release
	}
	if err := o.Machine.PutBack(o.Layout, generated); err != nil {
		return ApplyResult{}, Unexpected("settings-not-put-back", fmt.Sprintf(
			"The control plane did not become healthy with the new settings (%v), and the previous settings could not be put back (%v). Report this message.", startErr, err))
	}
	o.say("The control plane did not become healthy with the new settings: starting it with the previous settings")
	if err := o.Stack.StartAndWaitHealthy(ctx, installed, nil, HealthTimeout, o.Output); err != nil {
		return ApplyResult{}, notHealthyFailure(notHealthyMessage(release, err, o.Stack), err)
	}
	return ApplyResult{}, notHealthyFailure(fmt.Sprintf(
		"The settings in %s were not applied: the control plane did not become healthy with them. It runs again with the previous settings.\nCause: %v\nFix:\n  1. Read why: %s\n  2. Correct %s, then run sudo onprem-ai-ctl apply.",
		o.Layout.AdministratorConfigFile(), startErr, notHealthyMessage(release, startErr, o.Stack), o.Layout.AdministratorConfigFile()), startErr)
}

// ApplyConfigFile writes the generated files from the config file without
// starting anything: onprem-ai-ctl restart runs it before it stops the
// control plane, so a file with a mistake stops nothing. A machine without
// the file keeps the settings in effect.
func (o Operator) ApplyConfigFile(ctx context.Context) error {
	if err := o.requireInstalled(); err != nil {
		return err
	}
	lock, err := o.lock(ctx, "onprem-ai-ctl restart")
	if err != nil {
		return err
	}
	defer lock.Release()
	o.writeConfigHelpFile()
	_, err = o.Machine.GenerateFromAdministratorConfig(o.Layout, true, o.say)
	return err
}

// writeConfigHelpFile keeps config-help.env this release's. The file is only
// for reading, so a write that fails stops nothing.
func (o Operator) writeConfigHelpFile() {
	if _, err := o.Machine.WriteConfigHelpFile(o.Layout); err != nil {
		o.say("Warning: could not write %s (%v). The command continues.", o.Layout.AdministratorConfigHelpFile(), err)
	}
}

func configFileMissing(layout Layout) error {
	return Expected("config-file-missing", fmt.Sprintf(
		"There is no config file to apply. Nothing was changed.\nCause: %s does not exist. This control plane runs with the settings in %s and %s.\nFix:\n  1. Write the settings in %s. Every setting with an example is in %s.\n  2. Run sudo onprem-ai-ctl apply.",
		layout.AdministratorConfigFile(), layout.EnvironmentFile(), layout.SettingsFile(), layout.AdministratorConfigFile(), layout.AdministratorConfigHelpFile()))
}
