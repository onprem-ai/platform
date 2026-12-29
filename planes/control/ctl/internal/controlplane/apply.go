package controlplane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/errorreports"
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
	o.Machine.refreshConfigHelpFile(o.Layout, o.say)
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
	generated, err := o.Machine.generate(o.Layout, true, closeAdminPortBefore, o.say)
	if err != nil {
		return ApplyResult{}, ConfigFileRefusal(err)
	}
	for _, note := range generated.Settings.Notes() {
		o.say("%s: %s.", generated.Settings.Path, note)
	}
	if !generated.Changed {
		o.say("No setting changed. Nothing was restarted.")
		return ApplyResult{}, nil
	}
	o.say("Starting the services whose settings changed (this waits until every service is healthy)")
	start := o.settingsStart()
	notApplied, err := start.run(ctx, generated)
	if err != nil {
		return ApplyResult{}, err
	}
	if notApplied != nil {
		return ApplyResult{}, notApplied
	}
	if err := start.installer.followPorts(ctx, generated); err != nil {
		return ApplyResult{}, err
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
	// requested says that the settings come from the web UI or MCP, whose user
	// has no config file at hand.
	requested bool
	// stopped says that the program itself is being stopped. Its service manager
	// ends what it runs too, so a start that fails then says nothing about the
	// settings. nil is never.
	stopped func() bool
}

// errStopped is a start that ended because the program is being stopped. The
// generated files are the ones before, so the next start applies the settings
// again, and can go back.
var errStopped = errors.New("onprem-ai-ctl was stopped before the control plane had started")

func (o Operator) settingsStart() settingsStart {
	return settingsStart{
		installer: Installer{Layout: o.Layout, Machine: o.Machine, Stack: o.Stack, Firewall: o.Firewall, Say: o.Say, Output: o.Output},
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
	interrupted := s.stopped != nil && s.stopped()
	if !generated.Changed && interrupted {
		return nil, errStopped
	}
	if !generated.Changed {
		return nil, notHealthyFailure(why, startErr)
	}
	if err := machine.PutBack(layout, generated); err != nil {
		return nil, Unexpected("settings-not-put-back", fmt.Sprintf(
			"The control plane did not become healthy with the new settings (%v), and the previous settings could not be put back (%v). Report this message.", startErr, err))
	}
	if interrupted {
		return nil, errStopped
	}
	s.installer.say("The control plane did not become healthy with the new settings: starting it with the previous settings")
	if err := s.start(ctx); err != nil {
		return nil, notHealthyFailure(notHealthyMessage(release, err, stack), err)
	}
	return s.settingsDoNotWork(startErr), nil
}

// settingsDoNotWork is the failure of settings the control plane did not become
// healthy with. Its cause is each service's own reason: going back replaces the
// container, and its log with it.
func (s settingsStart) settingsDoNotWork(startErr error) *Failure {
	what := fmt.Sprintf("The settings in %s were not applied: the control plane did not become healthy with them. It runs with the settings it had before.", s.installer.Layout.AdministratorConfigFile())
	fix := []string{"Correct what the cause names", "Run sudo onprem-ai-ctl config apply"}
	if s.requested {
		what = "The settings were not changed: the control plane did not become healthy with them. It runs with the settings it had before."
		fix = []string{"Correct what the cause names", "Change the settings again"}
	}
	var causes []string
	reasoned := false
	var notHealthy *engine.NotHealthyError
	if errors.As(startErr, &notHealthy) {
		logs := map[string]string{}
		for _, file := range notHealthy.Diagnostics {
			logs[file.Name] = file.Text
		}
		names, engineSays := notHealthy.Names(), engineReason(startErr)
		for _, name := range names[:min(3, len(names))] {
			cause := "the service " + name + " failed"
			reason := serviceReason(logs["service-"+name+".log"])
			if reason == "" && engineSays != "" {
				cause, reason = "the service "+name+" did not start", engineSays
			}
			if reason != "" {
				cause += ": " + errorreports.RedactText(reason, 450/min(3, len(names)))
				reasoned = true
			}
			causes = append(causes, cause)
		}
		if len(names) > 3 {
			causes = append(causes, errorreports.Crop("failed too: "+strings.Join(names[3:], ", "), 200))
		}
	}
	// Without a service's own reason, the start's error is the evidence.
	if !reasoned {
		limit := 500
		if len(causes) > 0 {
			limit = 300
		}
		causes = append(causes, strings.Split(errorreports.RedactText(strings.TrimSpace(startErr.Error()), limit), "\n")...)
	}
	failure := ExpectedLayout("control-plane-not-healthy", OperatorMessage{
		What:  what,
		Cause: causes,
		Fix:   fix,
	})
	failure.Diagnostics = notHealthyDiagnostics(startErr)
	return failure
}

var (
	logTimePattern   = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\S+ ?`)
	exceptionPattern = regexp.MustCompile(`^(?:\w+\.)*\w*(?:Error|Exception): (.+)$`)
)

var (
	engineRefusalPattern = regexp.MustCompile(`(?m)^.*Error response from daemon: (.+)$`)
	usedPortPattern      = regexp.MustCompile(`:(\d+)(?:/tcp)?(?:: bind)?(?:: address already in use| failed: port is already allocated)`)
)

// engineReason is why the engine could not start a container. Such a container
// writes no log, so nothing else says it. Empty when a container started and
// then failed: its own log has the reason.
func engineReason(err error) string {
	var notHealthy *engine.NotHealthyError
	if !errors.As(err, &notHealthy) {
		return ""
	}
	refusals := engineRefusalPattern.FindAllStringSubmatch(notHealthy.Err.Error(), -1)
	if len(refusals) == 0 {
		return ""
	}
	reason := strings.TrimSpace(refusals[len(refusals)-1][1])
	if port := usedPortPattern.FindStringSubmatch(reason); port != nil {
		return "port " + port[1] + " is in use: another program on this machine listens on it"
	}
	return reason
}

// serviceReason is why a service ended, from its log: the message of the last
// exception (the web server under the control plane writes a line of its own
// after it), or the last line of a service that writes no exception.
func serviceReason(log string) string {
	last, exception := "", ""
	for line := range strings.SplitSeq(log, "\n") {
		line = strings.TrimRight(logTimePattern.ReplaceAllString(line, ""), " \r")
		if match := exceptionPattern.FindStringSubmatch(line); match != nil {
			exception = match[1]
		}
		if line != "" {
			last = line
		}
	}
	return cmp.Or(exception, last)
}

func configFileMissing(layout Layout) error {
	return Expected("config-file-missing", fmt.Sprintf(
		"There is no config file to apply. Nothing was changed.\nCause: %s does not exist. This control plane runs with the settings in %s and %s.\nFix:\n  1. Write the settings in %s. Every setting with an example is in %s.\n  2. Run sudo onprem-ai-ctl config apply.",
		layout.AdministratorConfigFile(), layout.EnvironmentFile(), layout.SettingsFile(), layout.AdministratorConfigFile(), layout.AdministratorConfigHelpFile()))
}
