package controlplane

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The web UI, the API and MCP change this machine's addresses and ports in its
// config file, which stays their one home (docs/architecture/control-plane-address.md).
// The control plane runs without root and answers the network, so it never
// touches the file: it writes a request with a number into a folder it shares
// with the keeper. The keeper changes the lines, applies the file as
// onprem-ai-ctl config apply does, and answers under the same number. Files, not
// a connection: the change may restart the control plane that asked.
//
// The keeper trusts nothing in the request. RequestableSettings are the only
// settings it changes this way, every value is checked as a line of the file is,
// and a change the control plane does not become healthy with is taken back.

// SettingsRequestInterval is how often the keeper looks for a request.
const SettingsRequestInterval = time.Second

// RequestableSettings are the settings that the web UI, the API and MCP change.
var RequestableSettings = []string{
	"API_ADDRESS", "API_HTTPS_PORT", "API_TLS_MODE", "API_HTTP_PORT",
	"NODE_CONNECT_ADDRESS", "NODE_CONNECT_HTTPS_PORT",
	"ADMIN_ADDRESS", "ADMIN_HTTPS_PORT",
}

// requestableValue is every character an address, a port or a mode has: none
// that ends a line, quotes, comments or continues one.
var requestableValue = regexp.MustCompile(`^[A-Za-z0-9._:\[\]-]{0,255}$`)

var requestNumber = regexp.MustCompile(`^[0-9a-f-]{36}$`)

// SettingsRequest is what the control plane asks for.
type SettingsRequest struct {
	// ChangeID is the request's number, a UUID.
	ChangeID string `json:"change_id"`
	// Settings are the settings to change; an empty value removes the line, so
	// the setting has its default.
	Settings map[string]string `json:"settings"`
	// AlsoApplyEdits are the edits of the config file that are not applied yet
	// and that the person agreed to apply, or to replace, with this change.
	AlsoApplyEdits []string `json:"also_apply_edits"`
	// TakeBefore ends the request's time: a keeper that starts days later must
	// not change a port that nobody expects to change any more.
	TakeBefore time.Time `json:"take_before"`
}

// What became of a requested change.
const (
	// ChangeApplying: the lines are written, and the services start.
	ChangeApplying = "applying"
	// ChangeApplied: the control plane runs with the settings.
	ChangeApplied = "applied"
	// ChangeRefused: nothing was changed.
	ChangeRefused = "refused"
	// ChangeTakenBack: the control plane did not become healthy with the
	// settings, and runs with the ones before.
	ChangeTakenBack = "taken-back"
)

// SettingsChange is what became of the last requested change.
type SettingsChange struct {
	ChangeID string `json:"change_id"`
	State    string `json:"state"`
	// Message is for the person or agent that asked: what moved, or why it did
	// not work.
	Message string `json:"message"`
	// ErrorReportID names the report on this machine (onprem-ai-ctl
	// error-reports); empty when none was written.
	ErrorReportID string     `json:"error_report_id"`
	StartedAt     time.Time  `json:"started_at"`
	EndedAt       *time.Time `json:"ended_at"`
	// Before are the changed settings' values before; empty for one that had no
	// line. A keeper that stopped in between goes back to them.
	Before map[string]string `json:"before"`
}

// SettingsAnswer is what the keeper tells the control plane.
type SettingsAnswer struct {
	// ReportedAt is when the keeper wrote it: every KeeperRound. An old one
	// means that no keeper runs.
	ReportedAt       time.Time `json:"reported_at"`
	ConfigFile       string    `json:"config_file"`
	ConfigFileExists bool      `json:"config_file_exists"`
	// Settings are RequestableSettings as the config file sets them; one
	// without a line, or with a value it cannot have, is absent.
	Settings map[string]string `json:"settings"`
	// Mistakes, LinesWithoutEffect and EditsNotApplied are as in SettingsReport.
	Mistakes           []string `json:"mistakes"`
	LinesWithoutEffect []string `json:"lines_without_effect"`
	EditsNotApplied    []string `json:"edits_not_applied"`
	// PreviousAdminHTTPSPort is the port the web UI had before the last change,
	// while it is open; nil when there is none.
	PreviousAdminHTTPSPort *int `json:"previous_admin_https_port"`
	// PreviousNodeConnectHTTPSPort is the port inference nodes connected to before
	// the last change, while it is open for them; nil when there is none.
	PreviousNodeConnectHTTPSPort *int            `json:"previous_node_connect_https_port"`
	Change                       *SettingsChange `json:"change"`
}

// PrepareSettingsRequestDirectories creates the folders that the control plane
// and the keeper share, before the stack mounts them.
func (m Machine) PrepareSettingsRequestDirectories(layout Layout) error {
	if err := m.Directory(layout.SettingsExchangeDirectory(), 0o700); err != nil {
		return err
	}
	if err := m.Directory(layout.SettingsAnswerDirectory(), 0o755); err != nil {
		return err
	}
	if err := m.Directory(layout.SettingsRequestDirectory(), 0o700); err != nil || m.ownedBy(layout.SettingsRequestDirectory(), ControlPlaneUID) {
		return err
	}
	return m.chown(layout.SettingsRequestDirectory(), ControlPlaneUID)
}

func (m Machine) readSettingsAnswer(layout Layout) (SettingsAnswer, error) {
	var answer SettingsAnswer
	content, err := m.ReadFile(layout.SettingsAnswerFile())
	if errors.Is(err, fs.ErrNotExist) {
		return answer, nil
	}
	if err == nil {
		err = json.Unmarshal(content, &answer)
	}
	if err != nil {
		return SettingsAnswer{}, fmt.Errorf("could not read %s: %w", layout.SettingsAnswerFile(), err)
	}
	return answer, nil
}

// AnswerSettings writes the config file's state for the control plane, with what
// became of the last requested change. It changes nothing else, and needs no lock.
func (k *Keeper) AnswerSettings() {
	last, err := k.Machine.readSettingsAnswer(k.Layout)
	if err != nil {
		k.log("%v; the web UI shows no earlier change.", err)
	}
	if err := k.answerSettings(last.Change); err != nil {
		k.log("The web UI and MCP cannot show the config file's state: %v", err)
	}
}

func (k *Keeper) answerSettings(change *SettingsChange) error {
	report, err := k.Machine.ReadSettingsReport(k.Layout, true)
	if err != nil {
		return err
	}
	settings, _, err := k.Machine.ReadAdministratorConfig(k.Layout)
	var mistake *ConfigFileError
	if err != nil && !errors.As(err, &mistake) {
		return err
	}
	environment, err := k.Machine.ComposeEnvironmentFor(k.Layout, true)
	if err != nil {
		return err
	}
	answer := SettingsAnswer{ReportedAt: k.now().UTC(), ConfigFile: report.ConfigFile, ConfigFileExists: report.ConfigFileExists,
		Settings: map[string]string{}, Mistakes: report.Mistakes, LinesWithoutEffect: report.LinesWithoutEffect,
		EditsNotApplied: report.NotAppliedNames(), Change: change}
	for _, name := range RequestableSettings {
		// A value that is none of an address, a port or a mode is a mistake, and
		// Mistakes says so: it can hold anything, also a password.
		if value := settings.Values[name]; value != "" && requestableValue.MatchString(value) {
			answer.Settings[name] = value
		}
	}
	if environment.PreviousAdminHTTPSPort != 0 {
		answer.PreviousAdminHTTPSPort = &environment.PreviousAdminHTTPSPort
	}
	if environment.PreviousNodeConnectHTTPSPort != 0 {
		answer.PreviousNodeConnectHTTPSPort = &environment.PreviousNodeConnectHTTPSPort
	}
	content, err := json.MarshalIndent(answer, "", "  ")
	if err != nil {
		return err
	}
	if err := k.Machine.Directory(k.Layout.SettingsAnswerDirectory(), 0o755); err != nil {
		return err
	}
	return k.Machine.WriteFile(k.Layout.SettingsAnswerFile(), append(content, '\n'), 0o644)
}

// TakeSettingsRequest carries out the change that the control plane asks for, if
// there is one. A change that a keeper before did not finish is finished.
func (k *Keeper) TakeSettingsRequest(ctx context.Context) {
	request, found, err := k.Machine.readSettingsRequest(k.Layout)
	if err != nil {
		// Said once: it stays until the next request replaces it.
		if k.unreadableRequest != err.Error() {
			k.unreadableRequest = err.Error()
			k.fail(KeeperFailure{Service: StackService, Code: "settings-request-unreadable", Message: fmt.Sprintf(
				"A change of the settings from the web UI or MCP could not be read (%v). Nothing was changed. Change the settings again.", err)})
		}
		return
	}
	k.unreadableRequest = ""
	if !found {
		return
	}
	last, err := k.Machine.readSettingsAnswer(k.Layout)
	if err != nil {
		k.log("%v", err)
	}
	change := SettingsChange{ChangeID: request.ChangeID, State: ChangeApplying, StartedAt: k.now().UTC()}
	// A keeper before took it, and stopped before the outcome or before it
	// removed the request.
	resumed := last.Change != nil && last.Change.ChangeID == request.ChangeID
	switch {
	case resumed && last.Change.State != ChangeApplying:
		k.removeSettingsRequest()
		return
	case resumed:
		change = *last.Change
	case k.now().After(request.TakeBefore):
		k.log("A change of the settings from the web UI or MCP waited too long and is not made: it was to be taken before %s.", clock(request.TakeBefore))
		k.removeSettingsRequest()
		return
	}
	if !k.changeSettings(ctx, request, &change, resumed) {
		return
	}
	ended := k.now().UTC()
	change.EndedAt = &ended
	if err := k.answerSettings(&change); err != nil {
		k.log("The web UI and MCP cannot show what became of the change of the settings (%s): %v", change.State, err)
		return
	}
	k.removeSettingsRequest()
}

func (k *Keeper) removeSettingsRequest() {
	if err := os.Remove(k.Machine.path(k.Layout.SettingsRequestFile())); err != nil && !errors.Is(err, fs.ErrNotExist) {
		k.log("Could not remove %s: %v", k.Layout.SettingsRequestFile(), err)
	}
}

// readSettingsRequest answers found false when there is no request.
func (m Machine) readSettingsRequest(layout Layout) (request SettingsRequest, found bool, err error) {
	content, err := m.readSharedFile(layout.SettingsRequestFile())
	if errors.Is(err, fs.ErrNotExist) {
		return request, false, nil
	}
	if err == nil {
		err = json.Unmarshal(content, &request)
	}
	if err == nil && !requestNumber.MatchString(request.ChangeID) {
		err = errors.New("it has no change_id")
	}
	if err != nil {
		return SettingsRequest{}, false, fmt.Errorf("%s: %w", layout.SettingsRequestFile(), err)
	}
	return request, true, nil
}

// changeSettings makes the change and writes into change what became of it. It
// answers false when it must be tried again: nothing was decided.
func (k *Keeper) changeSettings(ctx context.Context, request SettingsRequest, change *SettingsChange, resumed bool) bool {
	refuse := func(cause []string, fix ...string) bool {
		change.State = ChangeRefused
		change.Message = OperatorMessage{What: "The settings were not changed. Nothing was restarted.", Cause: cause, Fix: fix}.Render()
		k.log("%s", change.Message)
		return true
	}
	if mistake := request.mistake(); mistake != "" {
		return refuse([]string{mistake}, "Correct the value", "Change the settings again")
	}
	lock, held, err := k.Machine.TryLock(k.Layout, LockHolder{Command: "a change of the settings from the web UI or MCP", Place: PlaceHere(false)})
	if err != nil {
		return refuse([]string{err.Error()}, "Change the settings again")
	}
	if !held {
		if resumed {
			return false
		}
		return refuse([]string{k.Machine.ReadLockHolder(k.Layout).Describe(k.now()) + " changes the control plane now"}, "Wait until it has ended", "Change the settings again")
	}
	defer lock.Release()
	// The keeper's next round puts an update back that stopped half way, and
	// an operator's stop holds until the start; the change comes after both.
	_, updateInterrupted, err := k.Machine.interruptedUpdate(k.Layout)
	stop, stopErr := k.Machine.ReadOperatorStop(k.Layout)
	if err := errors.Join(err, stopErr); err != nil {
		k.log("A change of the settings from the web UI or MCP waits: %v", err)
		return false
	}
	if updateInterrupted || stop != nil {
		return false
	}
	if !resumed {
		k.Machine.writeWaitingAddresses(k.Layout, k.log)
		if refused := k.checkSettingsRequest(request, change, refuse); refused {
			return true
		}
		// Written before the config file, so a keeper that stops in between
		// knows the values to go back to.
		if err := k.answerSettings(change); err != nil {
			k.log("A change of the settings from the web UI or MCP is not made, because it could not be recorded: %v", err)
			return false
		}
	}
	k.log("Changing %s in %s, as asked in the web UI or through MCP.", strings.Join(SortedNames(request.Settings), ", "), k.Layout.AdministratorConfigFile())
	return k.applySettingsRequest(ctx, request, change, resumed)
}

// mistake is why the request is not one the keeper carries out; empty when it is.
func (r SettingsRequest) mistake() string {
	if len(r.Settings) == 0 {
		return "the change names no setting"
	}
	for _, name := range SortedNames(r.Settings) {
		if !slices.Contains(RequestableSettings, name) {
			return fmt.Sprintf("%s cannot be changed here, only in the config file on the machine", errorreportsCrop(fmt.Sprintf("%q", name), 80))
		}
		if !requestableValue.MatchString(r.Settings[name]) {
			return fmt.Sprintf("%s=%s is not an address, a port or a mode", name, errorreportsCrop(fmt.Sprintf("%q", r.Settings[name]), 120))
		}
	}
	return ""
}

var linePrefix = regexp.MustCompile(`^line \d+: `)

// checkSettingsRequest refuses a change that would not work, or would apply more
// than the person agreed to, before anything is written; and notes the values to
// go back to.
func (k *Keeper) checkSettingsRequest(request SettingsRequest, change *SettingsChange, refuse func(cause []string, fix ...string) bool) (refused bool) {
	path := k.Layout.AdministratorConfigFile()
	content, err := k.Machine.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return refuse([]string{fmt.Sprintf("this machine has no config file %s: the control plane runs with the settings from its first install", path)},
			fmt.Sprintf("Write the file on the machine. Every setting with an example is in %s", k.Layout.AdministratorConfigHelpFile()),
			"Run sudo onprem-ai-ctl config apply there")
	}
	if err != nil {
		return refuse([]string{err.Error()}, "Change the settings again")
	}
	report, err := k.Machine.ReadSettingsReport(k.Layout, true)
	if err != nil {
		return refuse([]string{err.Error()}, "Change the settings again")
	}
	if len(report.Mistakes) > 0 {
		return refuse(append([]string{"the config file has a mistake already, so nothing of it can be applied"}, report.Mistakes...),
			fmt.Sprintf("Correct it on the machine, in %s", path), "Run sudo onprem-ai-ctl config apply there")
	}
	waiting := slices.DeleteFunc(report.NotAppliedNames(), func(name string) bool { return slices.Contains(request.AlsoApplyEdits, name) })
	if len(waiting) > 0 {
		return refuse([]string{fmt.Sprintf("somebody edited the config file and did not apply it yet: %s. This change would apply the edits too", strings.Join(waiting, ", "))},
			"Agree to that, and change the settings again", fmt.Sprintf("Or take the edits back on the machine, in %s", path))
	}
	settings, err := ParseAdministratorConfig(path, configFileWithSettings(string(content), request.Settings))
	if err == nil {
		settings.adminPortBefore = openAdminPortBefore
		_, err = k.Machine.checkConfigFile(k.Layout, settings)
	}
	var mistakes *ConfigFileError
	if errors.As(err, &mistakes) {
		// The lines are of a file that was not written.
		causes := make([]string, len(mistakes.Mistakes))
		for index, mistake := range mistakes.Mistakes {
			causes[index] = linePrefix.ReplaceAllString(mistake, "")
		}
		return refuse(causes, "Change the settings again")
	}
	if err != nil {
		return refuse([]string{err.Error()}, "Change the settings again")
	}
	before, _, err := k.Machine.ReadAdministratorConfig(k.Layout)
	if err != nil {
		return refuse([]string{err.Error()}, "Change the settings again")
	}
	change.Before = map[string]string{}
	for name := range request.Settings {
		change.Before[name] = before.Values[name]
	}
	return false
}

// applySettingsRequest writes the lines and applies the file. When that does not
// work, the lines and the settings before are put back. It answers false when the
// keeper is being stopped: the change stays begun, and the next keeper ends it.
func (k *Keeper) applySettingsRequest(ctx context.Context, request SettingsRequest, change *SettingsChange, resumed bool) bool {
	start := k.settingsStart(ctx)
	ctx = context.WithoutCancel(ctx)
	var said []string
	start.requested = true
	undo := func() error { return k.Machine.changeConfigFile(k.Layout, change.Before) }
	if before, err := k.Machine.ReadFile(k.Layout.AdministratorConfigFile()); err == nil && !resumed {
		undo = func() error {
			return k.Machine.putConfigFileBack(k.Layout, string(before), request.Settings, change.Before)
		}
	}
	generated, err := k.writeSettings(request.Settings)
	if err == nil && (generated.Changed || resumed) {
		if k.BeforeRequestedRestart != nil && !resumed {
			k.BeforeRequestedRestart()
		}
		// A keeper before may have written the files and not started the
		// services on them.
		var notApplied error
		notApplied, err = start.run(ctx, generated)
		err = cmp.Or(err, notApplied)
	}
	if errors.Is(err, errStopped) {
		k.log("The change of the settings goes on when %s runs again: %v", KeeperUnitName, err)
		return false
	}
	if err != nil {
		k.takeSettingsBack(ctx, change, err, undo, resumed)
		return true
	}
	change.State = ChangeApplied
	if !generated.Changed && !resumed {
		change.Message = "The control plane has these settings already. Nothing was restarted."
		return true
	}
	start.installer.SaysOnlyWhatLasts = true
	start.installer.Say = func(format string, arguments ...any) {
		said = append(said, fmt.Sprintf(format, arguments...))
		k.log(format, arguments...)
	}
	if err := start.installer.followPorts(ctx, generated); err != nil {
		said = append(said, err.Error())
		change.ErrorReportID = k.fail(KeeperFailure{Service: StackService, Code: "firewall-not-changed", Message: err.Error()})
	}
	change.Message = strings.Join(append([]string{"The control plane runs with the settings."}, said...), "\n")
	if err := k.Machine.writeKeeperState(k.Layout, *k.record()); err != nil {
		k.log("%v", err)
	}
	return true
}

// writeSettings writes the settings into the config file and the generated files
// from it.
func (k *Keeper) writeSettings(settings map[string]string) (GeneratedSettings, error) {
	if err := removeIfPresent(k.Machine.path(k.Layout.WebUIReachedFile())); err != nil {
		return GeneratedSettings{}, err
	}
	if err := k.Machine.changeConfigFile(k.Layout, settings); err != nil {
		return GeneratedSettings{}, err
	}
	return k.Machine.generate(k.Layout, true, openAdminPortBefore, k.log)
}

// takeSettingsBack puts the config file back with undo; the start that failed put
// the generated files back. For a change that a keeper before began, those are of
// the change too, so they are written again.
func (k *Keeper) takeSettingsBack(ctx context.Context, change *SettingsChange, reason error, undo func() error, resumed bool) {
	change.State = ChangeTakenBack
	failure := KeeperFailure{Service: StackService, Code: "requested-settings-not-applied", Message: reason.Error()}
	var known *Failure
	if errors.As(reason, &known) {
		failure.Code, failure.Message, failure.Diagnostics = known.Code, known.Message, known.Diagnostics
	}
	err := undo()
	if err == nil && resumed {
		var generated GeneratedSettings
		if generated, err = k.Machine.generate(k.Layout, true, closeAdminPortBefore, k.log); err == nil && generated.Changed {
			start := k.settingsStart(ctx)
			var notApplied error
			notApplied, err = start.run(ctx, generated)
			err = cmp.Or(err, notApplied)
		}
	}
	if err != nil {
		failure.Message += fmt.Sprintf("\nThe settings before could not be put back: %s\nCorrect %s on the machine, then run sudo onprem-ai-ctl config apply there.",
			errorreportsCrop(err.Error(), 300), k.Layout.AdministratorConfigFile())
	}
	change.Message = failure.Message
	change.ErrorReportID = k.fail(failure)
}

// changeConfigFile writes each setting's line into the config file, or removes it
// for an empty value, and leaves every other line and the file's mode as they are.
func (m Machine) changeConfigFile(layout Layout, settings map[string]string) error {
	path := layout.AdministratorConfigFile()
	content, err := m.ReadFile(path)
	if err != nil {
		return fmt.Errorf("could not read %s: %w", path, err)
	}
	after := configFileWithSettings(string(content), settings)
	if after == string(content) {
		return nil
	}
	return m.replaceConfigFile(layout, after)
}

// putConfigFileBack undoes changeConfigFile: byte for byte, or line by line when
// somebody edited the file since.
func (m Machine) putConfigFileBack(layout Layout, before string, settings, valuesBefore map[string]string) error {
	content, err := m.ReadFile(layout.AdministratorConfigFile())
	if err == nil && string(content) == configFileWithSettings(before, settings) {
		return m.replaceConfigFile(layout, before)
	}
	return m.changeConfigFile(layout, valuesBefore)
}

// replaceConfigFile keeps the mode that the administrator gave the file.
func (m Machine) replaceConfigFile(layout Layout, content string) error {
	path := layout.AdministratorConfigFile()
	mode := fs.FileMode(0o600)
	if information, err := os.Stat(m.path(path)); err == nil {
		mode = information.Mode().Perm()
	}
	return m.WriteFile(path, []byte(content), mode)
}
