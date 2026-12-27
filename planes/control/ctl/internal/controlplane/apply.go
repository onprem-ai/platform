package controlplane

import (
	"context"
	"fmt"
)

// ApplyResult is what Apply did.
type ApplyResult struct {
	// Changed says whether a setting changed, and so whether the services
	// were started again.
	Changed bool
}

// Apply applies the administrator's config file: it checks the whole file,
// writes the generated files from it, and brings up every service whose
// settings changed, waiting until each is healthy. A file with a mistake
// changes nothing. A start that fails puts the previous generated files back
// and starts the control plane with them again.
func (o Operator) Apply(ctx context.Context) (ApplyResult, error) {
	if err := o.requireInstalled(); err != nil {
		return ApplyResult{}, err
	}
	o.writeConfigHelpFile()
	if !o.Machine.Exists(o.Layout.AdministratorConfigFile()) {
		return ApplyResult{}, configFileMissing(o.Layout)
	}
	if stop, err := o.Machine.ReadOperatorStop(o.Layout); err != nil {
		return ApplyResult{}, err
	} else if stop != nil {
		return ApplyResult{}, ExpectedLayout("control-plane-stopped", OperatorMessage{
			What:  "The settings were not applied, because the control plane is stopped.",
			Cause: []string{fmt.Sprintf("%s stopped it at %s. Nothing was changed.", stop.Command, clock(stop.StoppedAt))},
			Fix:   []string{"Run sudo onprem-ai-ctl start: it applies the config file and starts the control plane"},
		})
	}
	if err := CheckEngine(ctx, o.Stack); err != nil {
		return ApplyResult{}, err
	}
	lock, err := o.lock(ctx, "onprem-ai-ctl config apply")
	if err != nil {
		return ApplyResult{}, err
	}
	defer lock.Release()
	generated, err := o.Machine.GenerateFromAdministratorConfig(o.Layout, true, o.say)
	if err != nil {
		return ApplyResult{}, ConfigFileRefusal(err)
	}
	for _, note := range generated.Settings.Renamed {
		o.say("%s: %s.", generated.Settings.Path, note)
	}
	if !generated.Changed {
		o.say("No setting changed. Nothing was restarted.")
		return ApplyResult{}, nil
	}
	o.say("Starting the services whose settings changed (this waits until every service is healthy)")
	notApplied, err := o.settingsStart().run(ctx, generated)
	if err != nil {
		return ApplyResult{}, err
	}
	if notApplied != nil {
		return ApplyResult{}, notApplied
	}
	return ApplyResult{Changed: true}, o.recordKeeperActivity("kept", "settings applied by onprem-ai-ctl config apply")
}

// CheckConfigFile refuses a config file with a mistake and changes nothing:
// onprem-ai-ctl restart runs it before it stops the control plane, so a file
// with a mistake stops nothing. A machine without the file keeps the settings
// in effect.
func (o Operator) CheckConfigFile() error {
	if err := o.requireInstalled(); err != nil {
		return err
	}
	settings, found, err := o.Machine.ReadAdministratorConfig(o.Layout)
	if err == nil && found {
		_, err = o.Machine.checkConfigFile(o.Layout, settings)
	}
	return ConfigFileRefusal(err)
}

// ReadSettings compares the settings in effect with the config file and
// changes nothing.
func (o Operator) ReadSettings() (SettingsReport, error) {
	if err := o.requireInstalled(); err != nil {
		return SettingsReport{}, err
	}
	return o.Machine.ReadSettingsReport(o.Layout, true)
}

// settingsStart starts the control plane on the generated files that were just
// written, and on the ones before when it does not become healthy with them.
// onprem-ai-ctl config apply, onprem-ai-ctl start and the keeper's start run it.
type settingsStart struct {
	installer Installer
	// start starts every service and waits until each is healthy.
	start func(ctx context.Context) error
}

func (o Operator) settingsStart() settingsStart {
	return settingsStart{
		installer: Installer{Layout: o.Layout, Machine: o.Machine, Stack: o.Stack, Say: o.Say, Output: o.Output},
		start: func(ctx context.Context) error {
			return o.Stack.StartAndWaitHealthy(ctx, installed, nil, HealthTimeout, o.Output)
		},
	}
}

// run answers notApplied when the control plane runs with the settings it had
// before, and err when it does not run.
func (s settingsStart) run(ctx context.Context, generated GeneratedSettings) (notApplied, err error) {
	machine, layout, stack := s.installer.Machine, s.installer.Layout, s.installer.Stack
	release := "the installed release"
	if record, err := InstalledRelease(machine, layout); err == nil && record.Release != "" {
		release = record.Release
	}
	var startErr error
	if generated.CertificateCopied {
		// The control plane checks a new certificate before it serves with it.
		startErr = s.installer.checkCertificate(ctx, generated.Settings.Values["TLS_CERTIFICATE_FILE"], generated.Settings.Values["TLS_PRIVATE_KEY_FILE"])
	}
	why := ""
	if startErr != nil {
		why = startErr.Error()
	} else if startErr = s.start(ctx); startErr == nil {
		return nil, nil
	} else {
		why = notHealthyMessage(release, startErr, stack)
	}
	if !generated.Changed {
		return nil, notHealthyFailure(why, startErr)
	}
	if err := machine.PutBack(layout, generated); err != nil {
		return nil, Unexpected("settings-not-put-back", fmt.Sprintf(
			"The control plane did not become healthy with the new settings (%v), and the previous settings could not be put back (%v). Report this message.", startErr, err))
	}
	s.installer.say("The control plane did not become healthy with the new settings: starting it with the previous settings")
	if err := s.start(ctx); err != nil {
		return nil, notHealthyFailure(notHealthyMessage(release, err, stack), err)
	}
	return notHealthyFailure(errorreportsCrop(fmt.Sprintf(
		"The settings in %s were not applied: the control plane did not become healthy with them. It runs with the settings it had before.\nCause: %v\nFix:\n  1. Read why: %s\n  2. Correct %s, then run sudo onprem-ai-ctl config apply.",
		layout.AdministratorConfigFile(), startErr, why, layout.AdministratorConfigFile()), 1000), startErr), nil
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
		"There is no config file to apply. Nothing was changed.\nCause: %s does not exist. This control plane runs with the settings in %s and %s.\nFix:\n  1. Write the settings in %s. Every setting with an example is in %s.\n  2. Run sudo onprem-ai-ctl config apply.",
		layout.AdministratorConfigFile(), layout.EnvironmentFile(), layout.SettingsFile(), layout.AdministratorConfigFile(), layout.AdministratorConfigHelpFile()))
}
