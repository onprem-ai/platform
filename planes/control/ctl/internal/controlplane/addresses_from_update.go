package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// This machine's addresses are settings of its config file. A release before
// this one kept them in the database, where the Configuration page changed
// them. The update to a release that reads them from the file moves them:
//
//  1. Before the database update it asks the new release for the addresses the
//     database holds for this machine (storedAddressesModule).
//  2. Before the switch it writes them into backend.generated.env, so the new
//     release starts with them, and into addresses-from-update.env in the data
//     folder.
//  3. A run on the machine writes them from there into the config file
//     (WriteAddressesIntoConfigFile): the update itself when it runs there,
//     otherwise the new release's keeper, which starts right after. The update
//     job's container cannot write the config file.
//
// The database's address wins over a line of the file: it was the address in
// effect. An update that goes back removes addresses-from-update.env.

// storedAddressesModule answers storedAddresses as one line of JSON
// (planes/control/backend/control_plane/addresses_for_config_file.py).
const storedAddressesModule = "control_plane.addresses_for_config_file"

// storedAddresses are the addresses the database holds for this machine.
type storedAddresses struct {
	// FromConfigFile says that this machine's addresses come from its config
	// file already: there is nothing to move.
	FromConfigFile         bool   `json:"addresses_come_from_config_file"`
	ControlPlaneAddress    string `json:"control_plane_address"`
	APIGatewayPublicURL    string `json:"api_gateway_public_base_url"`
	APIGatewayManualLANURL string `json:"api_gateway_lan_base_url"`
}

// settings are the config file's settings for the stored addresses, an empty
// value for one that is not set, and a note for each part of a URL that has
// no place in them. port is API_HTTPS_PORT.
func (s storedAddresses) settings(port int) (values map[string]string, notes []string, err error) {
	source, sourceWords := s.APIGatewayPublicURL, "public base URL"
	if source == "" {
		source, sourceWords = s.APIGatewayManualLANURL, "LAN base URL"
	} else if s.APIGatewayManualLANURL != "" {
		notes = append(notes, fmt.Sprintf("the LAN base URL %s is not shown any more: this machine's own addresses are detected and always shown. The certificate the control plane makes keeps its host name; with a certificate of your own, nothing changes", redactProxySetting(s.APIGatewayManualLANURL)))
	}
	host, urlPort := "", 0
	if source != "" {
		if host, urlPort, err = hostOfEarlierPublicBaseURL(source); err != nil {
			return nil, nil, fmt.Errorf("the API gateway's %s %s names no host", sourceWords, redactProxySetting(source))
		}
		if parsed, err := url.Parse(source); err == nil && (parsed.Scheme == "http" || urlPort != port || strings.Trim(parsed.Path, "/") != "") {
			notes = append(notes, fmt.Sprintf("the API gateway's %s was %s; the API's address is shown as https://%s now",
				sourceWords, redactProxySetting(source), hostWithPort(host, port)))
		}
	}
	return map[string]string{"API_ADDRESS": host, "NODE_CONNECT_ADDRESS": bareAddress(s.ControlPlaneAddress)}, notes, nil
}

// hostWithPort is HOST, with :PORT when it is not 443, as a URL names it.
func hostWithPort(host string, port int) string {
	if port != DefaultAPIHTTPSPort {
		return net.JoinHostPort(host, strconv.Itoa(port))
	}
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

// takeAddressesFromDatabase carries out the steps 1 and 2.
func (u *Updater) takeAddressesFromDatabase(ctx context.Context, next engine.Release) error {
	failed := func(err error) error {
		return Unexpected("addresses-not-read", fmt.Sprintf(
			"The update to %s was stopped before the database update, because this machine's addresses could not be moved from the database to the config file (%v). %s keeps serving. Report this message.",
			u.request.Release, err, u.previousOr("The running release")))
	}
	answer, err := u.Stack.RunOnce(ctx, next, "edge-certificate-writer", []string{"python", "-m", storedAddressesModule}, nil)
	if err != nil {
		return failed(err)
	}
	var stored *storedAddresses
	for line := range strings.Lines(answer) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "{") {
			stored = &storedAddresses{}
			if err := json.Unmarshal([]byte(line), stored); err != nil {
				return failed(fmt.Errorf("the new release answered %q: %w", errorreportsCrop(line, 200), err))
			}
		}
	}
	if stored == nil {
		return failed(fmt.Errorf("the new release answered no addresses: %q", errorreportsCrop(answer, 200)))
	}
	if stored.FromConfigFile {
		return nil
	}
	environment, err := u.Machine.ReadEnvironment(u.Layout.EnvironmentFile())
	if err != nil {
		return failed(err)
	}
	port, err := strconv.Atoi(environment["API_HTTPS_PORT"])
	if err != nil {
		port = DefaultAPIHTTPSPort
	}
	values, notes, err := stored.settings(port)
	if err != nil {
		return failed(err)
	}
	linesWithoutEffect, err := u.addressLinesWithoutEffect(values)
	if err != nil {
		return failed(err)
	}
	notes = append(notes, linesWithoutEffect...)
	if err := u.Machine.setGeneratedServiceSettings(u.Layout, values); err != nil {
		return failed(err)
	}
	if err := u.Machine.writeAddressesFromUpdate(u.Layout, values); err != nil {
		return failed(err)
	}
	u.addressNotes = notes
	for _, name := range SortedNames(values) {
		if value := values[name]; value != "" {
			u.log("Took %s=%s from the database for %s.", name, value, u.Layout.AdministratorConfigFile())
			u.movedAddresses = append(u.movedAddresses, name+"="+value)
		}
	}
	for _, note := range notes {
		u.log("Note: %s.", note)
	}
	return nil
}

// addressLinesWithoutEffect are a note for each address line of the config
// file that another address replaces or that is removed. The release before
// read these lines at its first start only: a line written later had no
// effect, and the update does not bring it into effect.
func (u *Updater) addressLinesWithoutEffect(values map[string]string) ([]string, error) {
	settings, _, err := u.Machine.ReadAdministratorConfig(u.Layout)
	var mistake *ConfigFileError
	if err != nil && !errors.As(err, &mistake) { // waitingEditsWords says that the file has a mistake
		return nil, err
	}
	var notes []string
	for _, name := range SortedNames(values) {
		line := redactProxySetting(settings.Values[name])
		switch value := values[name]; {
		case line == "" || line == value:
		case value == "":
			notes = append(notes, fmt.Sprintf("%s=%s in the config file had no effect and was removed. To use that address, set it again and run sudo onprem-ai-ctl config apply", name, line))
		default:
			notes = append(notes, fmt.Sprintf("%s=%s in the config file had no effect and was replaced", name, line))
		}
	}
	return notes, nil
}

// addressesMovedWords is the sentence for the update's outcome that says where
// this machine's addresses are now; empty when there is nothing to say.
func (u *Updater) addressesMovedWords() string {
	words := ""
	if len(u.movedAddresses) > 0 {
		words = fmt.Sprintf(" This machine's addresses are now settings of its config file %s: %s.", u.Layout.AdministratorConfigFile(), strings.Join(u.movedAddresses, ", "))
	}
	for _, note := range u.addressNotes {
		words += " Note: " + note + "."
	}
	return words
}

// addCurrentServiceNames gives each setting that backend.generated.env holds
// under its earlier name a line with its name of today: the services of this
// release read only that one. The earlier lines stay for the release before.
func (m Machine) addCurrentServiceNames(layout Layout) error {
	content, err := m.ReadFile(layout.SettingsFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	values, current := map[string]string{}, map[string]bool{}
	for line := range strings.Lines(string(content)) {
		name, value, isSetting := strings.Cut(strings.TrimSpace(line), "=")
		if !isSetting || AdministratorConfigNames[settingOf(name)] != ScopeServices || isAddressSetting(settingOf(name)) {
			continue
		}
		if settingOf(name) == name {
			current[name] = true
		} else {
			values[settingOf(name)] = value
		}
	}
	for name := range current {
		delete(values, name)
	}
	if len(values) == 0 {
		return nil
	}
	return m.setGeneratedServiceSettings(layout, values)
}

// setGeneratedServiceSettings gives backend.generated.env one line for each of
// values, under its name of today, and keeps every other line.
func (m Machine) setGeneratedServiceSettings(layout Layout, values map[string]string) error {
	content, err := m.ReadFile(layout.SettingsFile())
	if err != nil {
		return fmt.Errorf("could not read %s: %w", layout.SettingsFile(), err)
	}
	var lines []string
	for line := range strings.Lines(string(content)) {
		name, _, _ := strings.Cut(line, "=")
		if _, replaced := values[name]; !replaced {
			lines = append(lines, strings.TrimRight(line, "\n"))
		}
	}
	for _, name := range SortedNames(values) {
		lines = append(lines, name+"="+values[name])
	}
	return m.WriteFile(layout.SettingsFile(), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

const addressesFromUpdateHeader = `# This machine's addresses, which the update took from the database. The control
# plane writes them into the config file and then removes this file.
`

func (m Machine) writeAddressesFromUpdate(layout Layout, values map[string]string) error {
	content := addressesFromUpdateHeader
	for _, name := range SortedNames(values) {
		content += name + "=" + values[name] + "\n"
	}
	return m.WriteFile(layout.AddressesFromUpdateFile(), []byte(content), 0o600)
}

// addressesFromUpdate are the addresses that wait for a run on the machine to
// write them into the config file, an empty value for one that is not set;
// nil when none wait.
func (m Machine) addressesFromUpdate(layout Layout) (map[string]string, error) {
	content, err := m.ReadFile(layout.AddressesFromUpdateFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", layout.AddressesFromUpdateFile(), err)
	}
	values := map[string]string{}
	for line := range strings.Lines(string(content)) {
		if name, value, isSetting := strings.Cut(strings.TrimSpace(line), "="); isSetting && isAddressSetting(name) {
			values[name] = value
		}
	}
	return values, nil
}

// removeAddressesFromUpdate removes what an update left that went back.
func (m Machine) removeAddressesFromUpdate(layout Layout) error {
	return removeIfPresent(m.path(layout.AddressesFromUpdateFile()))
}

// WriteAddressesIntoConfigFile writes the addresses an update took from the
// database into the config file and answers the names of the settings it wrote;
// none when none wait. A machine without a config file gets one.
func (m Machine) WriteAddressesIntoConfigFile(layout Layout) ([]string, error) {
	values, err := m.addressesFromUpdate(layout)
	if err != nil || values == nil {
		return nil, err
	}
	path := layout.AdministratorConfigFile()
	before, err := m.ReadFile(path)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return nil, fmt.Errorf("could not read %s: %w", path, err)
	}
	set := map[string]string{}
	for name, value := range values {
		if value != "" {
			set[name] = value
		}
	}
	switch after := []byte(configFileWithSettings(string(before), values)); {
	case missing && len(set) > 0:
		if err := m.WriteNewAdministratorConfigFile(layout, set); err != nil {
			return nil, err
		}
	case !missing && !bytes.Equal(before, after):
		if err := m.changeConfigFile(layout, values); err != nil {
			return nil, err
		}
	default:
		set = nil
	}
	return SortedNames(set), m.removeAddressesFromUpdate(layout)
}

// writeWaitingAddresses is WriteAddressesIntoConfigFile for a run that goes on
// when it fails: the addresses stay in effect (ReadAdministratorConfig), and
// the next run on the machine tries again.
func (m Machine) writeWaitingAddresses(layout Layout, say func(format string, arguments ...any)) {
	names, err := m.WriteAddressesIntoConfigFile(layout)
	if err != nil {
		say("Warning: this machine's addresses, which the update took from the database, could not be written into %s (%v). They stay in effect, and the next start or onprem-ai-ctl config apply tries again.",
			layout.AdministratorConfigFile(), err)
		return
	}
	if len(names) > 0 {
		say("Wrote this machine's addresses, which the update took from the database, into %s: %s.", layout.AdministratorConfigFile(), strings.Join(names, ", "))
	}
}

// withWaitingAddresses are the config file's settings with the addresses that
// still wait to be written into it.
func (m Machine) withWaitingAddresses(layout Layout, settings AdministratorConfig) (AdministratorConfig, error) {
	waiting, err := m.addressesFromUpdate(layout)
	if err != nil {
		return settings, err
	}
	for name, value := range waiting {
		if value == "" {
			delete(settings.Values, name)
			continue
		}
		settings.Values[name] = value
	}
	if len(waiting) > 0 {
		// The lines the addresses replace are no longer worth a note.
		settings.Renamed = slices.DeleteFunc(settings.Renamed, func(note string) bool {
			return strings.Contains(note, earlierPublicBaseURL+" ") || strings.Contains(note, ": CONTROL_PLANE_ADDRESS ")
		})
	}
	return settings, nil
}
