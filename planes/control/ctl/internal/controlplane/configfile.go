package controlplane

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// The administrator's config file for the control plane on this machine,
// /etc/onprem-ai/control-plane/config.env (docs/proposals/
// control-plane-configuration.md, Step 1). It holds today's variable names. Its
// syntax is a systemd EnvironmentFile's, with two differences: a line systemd
// would skip silently is skipped with a warning, and a name set twice is
// refused. onprem-ai-ctl reads it at install, apply, restart and update on the
// machine; a reboot and onprem-ai-ctl start run the generated files.

// SettingScope says where a setting goes: the compose file's variables
// (config.generated.env), the control plane's services
// (backend.generated.env), or the install alone.
type SettingScope int

const (
	// ScopeCompose settings go into config.generated.env.
	ScopeCompose SettingScope = iota
	// ScopeServices settings go into backend.generated.env.
	ScopeServices
	// ScopeInstall settings are read by the install and apply only.
	ScopeInstall
)

// AdministratorConfigNames are every name the config file takes, with its
// scope: the administrator settings of the inventory, today's names.
var AdministratorConfigNames = map[string]SettingScope{
	"INFERENCE_PORT":                                         ScopeCompose,
	"CONTROL_PLANE_PORT":                                     ScopeCompose,
	"DISTRIBUTION_BASE_URL":                                  ScopeCompose,
	"UPDATE_JOB_EXTRA_HOSTS":                                 ScopeCompose,
	"TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT":                 ScopeCompose,
	"TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT":             ScopeCompose,
	"HTTPS_PROXY":                                            ScopeCompose,
	"HTTP_PROXY":                                             ScopeCompose,
	"NO_PROXY":                                               ScopeCompose,
	"ALL_PROXY":                                              ScopeCompose,
	"TLS_CERTIFICATE_FILE":                                   ScopeInstall,
	"TLS_PRIVATE_KEY_FILE":                                   ScopeInstall,
	"MINIMUM_TLS_VERSION_INFERENCE_PORT":                     ScopeServices,
	"MINIMUM_TLS_VERSION_CONTROL_PLANE_PORT":                 ScopeServices,
	"LOGIN_METHODS":                                          ScopeServices,
	"AUTH_FORCE_LOCAL_LOGIN":                                 ScopeServices,
	"OIDC_ISSUER_URL":                                        ScopeServices,
	"OIDC_CLIENT_ID":                                         ScopeServices,
	"OIDC_CLIENT_SECRET_FILE":                                ScopeServices,
	"OIDC_ALLOWED_GROUP":                                     ScopeServices,
	"OIDC_ADMINISTRATOR_GROUP":                               ScopeServices,
	"OIDC_OPERATOR_GROUP":                                    ScopeServices,
	"OIDC_VIEWER_GROUP":                                      ScopeServices,
	"OIDC_DISPLAY_NAME":                                      ScopeServices,
	"OIDC_GROUPS_CLAIM":                                      ScopeServices,
	"OIDC_USERNAME_CLAIM":                                    ScopeServices,
	"OIDC_ACCOUNT_URL":                                       ScopeServices,
	"SECURE_COOKIES":                                         ScopeServices,
	"SESSION_MAX_AGE":                                        ScopeServices,
	"PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE":          ScopeServices,
	"PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME":             ScopeServices,
	"PROVISIONED_CONTROL_PLANE_API_KEY_NAME":                 ScopeServices,
	"PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES":               ScopeServices,
	"PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR": ScopeServices,
	"CATALOG_GIT_TIMEOUT_SECONDS":                            ScopeServices,
	"CATALOG_UPDATE_CHECK_INTERVAL_SECONDS":                  ScopeServices,
	"OBJECT_STORAGE_ENDPOINT_URL":                            ScopeServices,
	"OBJECT_STORAGE_BUCKET":                                  ScopeServices,
	"OBJECT_STORAGE_REGION":                                  ScopeServices,
	"API_GATEWAY_PUBLIC_BASE_URL":                            ScopeServices,
	"CONTROL_PLANE_ADDRESS":                                  ScopeServices,
}

// firstStartSettings are the services' settings the control plane adopts at
// its first start only. A config file that does not name one keeps the line
// the generated file holds: a machine installed with a gateway address has
// its address there and in no other file.
var firstStartSettings = []string{"API_GATEWAY_PUBLIC_BASE_URL", "CONTROL_PLANE_ADDRESS"}

// proxyNames are the proxy variables, taken in upper and lower case.
var proxyNames = []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "ALL_PROXY"}

// AdministratorConfig is the config file as read.
type AdministratorConfig struct {
	// Path is the file read.
	Path string
	// Values are the settings it sets, by name (proxy names in upper case).
	Values map[string]string
	// Lines are the line number of each value.
	Lines map[string]int
	// Warnings name each line skipped or read differently: an unknown name, a
	// line that is not NAME=value. They never stop the file.
	Warnings []string
}

// Value is the file's value for name and whether it sets it.
func (s AdministratorConfig) Value(name string) (string, bool) {
	value, set := s.Values[name]
	return value, set
}

// Scoped are the values of one scope.
func (s AdministratorConfig) Scoped(scope SettingScope) map[string]string {
	scoped := map[string]string{}
	for name, value := range s.Values {
		if AdministratorConfigNames[name] == scope {
			scoped[name] = value
		}
	}
	return scoped
}

// ConfigFileError is a config file that cannot be applied: each mistake
// with its line and its fix.
type ConfigFileError struct {
	Path     string
	Mistakes []string
}

func (e *ConfigFileError) Error() string {
	return fmt.Sprintf("the settings in %s cannot be applied:\n  %s", e.Path, strings.Join(e.Mistakes, "\n  "))
}

// ReadAdministratorConfig reads and checks the config file. found is false
// when the file does not exist: the machine then runs with the settings in
// effect (a machine installed before 5.7.0, whose values are in the old files).
func (m Machine) ReadAdministratorConfig(layout Layout) (settings AdministratorConfig, found bool, err error) {
	path := layout.AdministratorConfigFile()
	content, err := m.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return AdministratorConfig{Path: path}, false, nil
	}
	if err != nil {
		return AdministratorConfig{Path: path}, false, fmt.Errorf("could not read the config file %s: %w", path, err)
	}
	settings, err = ParseAdministratorConfig(path, string(content))
	return settings, true, err
}

// ParseAdministratorConfig reads a config file's content.
func ParseAdministratorConfig(path, content string) (AdministratorConfig, error) {
	settings := AdministratorConfig{Path: path, Values: map[string]string{}, Lines: map[string]int{}}
	var mistakes []string
	written := map[string]int{}      // the name as written, to its line
	spelledAs := map[string]string{} // canonical proxy name to the spelling first seen
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for index := 0; index < len(lines); index++ {
		number := index + 1
		line := lines[index]
		// A trailing backslash continues the line, as in systemd.
		for strings.HasSuffix(line, "\\") && index+1 < len(lines) {
			index++
			line = strings.TrimSuffix(line, "\\") + lines[index]
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		name, value, hasEquals := strings.Cut(trimmed, "=")
		name = strings.TrimSpace(name)
		if !hasEquals || name == "" {
			settings.Warnings = append(settings.Warnings, fmt.Sprintf("line %d is not NAME=value and is skipped: %q", number, trimmed))
			continue
		}
		if strings.HasPrefix(name, "export ") {
			settings.Warnings = append(settings.Warnings, fmt.Sprintf("line %d starts with \"export\", which this file does not use: it is skipped. Write %s=... without export.", number, strings.TrimSpace(strings.TrimPrefix(name, "export "))))
			continue
		}
		value = unquote(strings.TrimSpace(value))
		if earlier, twice := written[name]; twice {
			mistakes = append(mistakes, fmt.Sprintf("line %d sets %s again (first on line %d): remove one of the two lines", number, name, earlier))
			continue
		}
		written[name] = number
		canonical := name
		if upper := strings.ToUpper(name); slices.Contains(proxyNames, upper) {
			canonical = upper
		}
		if _, known := AdministratorConfigNames[canonical]; !known {
			settings.Warnings = append(settings.Warnings, unknownNameWarning(number, name))
			continue
		}
		if previous, set := settings.Values[canonical]; set {
			if !sameProxySetting(canonical, previous, value) {
				mistakes = append(mistakes, fmt.Sprintf("line %d sets %s and line %d sets %s to another value: give both lines the same value, or remove one",
					settings.Lines[canonical], spelledAs[canonical], number, name))
			}
			continue
		}
		settings.Values[canonical] = value
		settings.Lines[canonical] = number
		spelledAs[canonical] = name
	}
	if all, set := settings.Values["ALL_PROXY"]; set && isSOCKSAddress(all) {
		mistakes = append(mistakes, fmt.Sprintf("line %d: ALL_PROXY=%s is a SOCKS proxy, which no part of the control plane speaks: use an http:// proxy in HTTPS_PROXY, or remove the line",
			settings.Lines["ALL_PROXY"], redactProxySetting(all)))
	}
	if len(mistakes) > 0 {
		return settings, &ConfigFileError{Path: path, Mistakes: mistakes}
	}
	return settings, nil
}

// unquote removes one pair of matching double or single quotes, as systemd
// does.
func unquote(value string) string {
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		return value[1 : len(value)-1]
	}
	return value
}

func isSOCKSAddress(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	return err == nil && strings.HasPrefix(strings.ToLower(parsed.Scheme), "socks")
}

// unknownNameWarning names an unknown name's line and the closest known name.
func unknownNameWarning(number int, name string) string {
	closest, distance := "", -1
	for known := range AdministratorConfigNames {
		if d := editDistance(strings.ToUpper(name), known); distance < 0 || d < distance || (d == distance && known < closest) {
			closest, distance = known, d
		}
	}
	if distance >= 0 && distance <= 3 {
		return fmt.Sprintf("line %d: %s is not a setting of this file and is skipped. Did you mean %s?", number, name, closest)
	}
	return fmt.Sprintf("line %d: %s is not a setting of this file and is skipped.", number, name)
}

func editDistance(a, b string) int {
	previous := make([]int, len(b)+1)
	for j := range previous {
		previous[j] = j
	}
	for i := 1; i <= len(a); i++ {
		current := make([]int, len(b)+1)
		current[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			current[j] = min(previous[j]+1, current[j-1]+1, previous[j-1]+cost)
		}
		previous = current
	}
	return previous[len(b)]
}

// SortedNames are the names a map holds, sorted.
func SortedNames(values map[string]string) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ApplyToCompose sets the compose file's variables the config file names;
// a compose setting the file does not name gets its default.
func (s AdministratorConfig) ApplyToCompose(environment *ComposeEnvironment, defaultDistribution string) error {
	var mistakes []string
	port := func(name string, fallback int) int {
		value, set := s.Values[name]
		if !set || value == "" {
			return fallback
		}
		number, err := strconv.Atoi(value)
		if err != nil || number < 1 || number > 65535 {
			mistakes = append(mistakes, fmt.Sprintf("line %d: %s=%s is not a port: write a number from 1 to 65535", s.Lines[name], name, value))
			return fallback
		}
		return number
	}
	environment.InferencePort = port("INFERENCE_PORT", DefaultInferencePort)
	environment.ControlPlanePort = port("CONTROL_PLANE_PORT", DefaultControlPlanePort)
	if len(mistakes) == 0 && environment.InferencePort == environment.ControlPlanePort {
		mistakes = append(mistakes, fmt.Sprintf("INFERENCE_PORT and CONTROL_PLANE_PORT are both %d: give them two ports, because each port carries its own site", environment.InferencePort))
	}
	environment.DistributionBaseURL = defaultDistribution
	if value := s.Values["DISTRIBUTION_BASE_URL"]; value != "" {
		parsed, err := url.Parse(value)
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			mistakes = append(mistakes, fmt.Sprintf("line %d: DISTRIBUTION_BASE_URL=%s is not an address: write https://HOST", s.Lines["DISTRIBUTION_BASE_URL"], value))
		}
		environment.DistributionBaseURL = strings.TrimRight(value, "/")
	}
	for _, name := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY"} {
		value := s.Values[name]
		if value == "" {
			continue
		}
		parsed, err := url.Parse(value)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			mistakes = append(mistakes, fmt.Sprintf("line %d: %s=%s is not a proxy address: write http://HOST:PORT", s.Lines[name], name, redactProxySetting(value)))
		}
	}
	// ALL_PROXY is the proxy for every scheme when HTTPS_PROXY is not set,
	// as curl reads it: the services' libraries and the update job read
	// HTTPS_PROXY, so it carries ALL_PROXY's address then.
	environment.HTTPSProxy = s.Values["HTTPS_PROXY"]
	if environment.HTTPSProxy == "" {
		environment.HTTPSProxy = s.Values["ALL_PROXY"]
	}
	environment.HTTPProxy = s.Values["HTTP_PROXY"]
	environment.AllProxy = s.Values["ALL_PROXY"]
	environment.NoProxy = s.Values["NO_PROXY"]
	environment.UpdateJobExtraHosts = s.Values["UPDATE_JOB_EXTRA_HOSTS"]
	environment.TrustedProxiesInference = s.Values["TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT"]
	environment.TrustedProxiesControl = s.Values["TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT"]
	if len(mistakes) > 0 {
		return &ConfigFileError{Path: s.Path, Mistakes: mistakes}
	}
	return nil
}

// ApplyToServices writes the services' settings the file names into
// backend.generated.env, and removes the lines of the services' settings it
// does not name (they get their defaults). The platform's own lines
// (DATABASE_URL) and a first-start setting the file does not name stay.
func (m Machine) ApplyToServices(layout Layout, settings AdministratorConfig) error {
	content, err := m.ReadFile(layout.SettingsFile())
	if err != nil {
		return fmt.Errorf("could not read %s: %w", layout.SettingsFile(), err)
	}
	wanted := settings.Scoped(ScopeServices)
	var lines []string
	for line := range strings.Lines(string(content)) {
		line = strings.TrimRight(line, "\n")
		name, _, isSetting := strings.Cut(line, "=")
		if isSetting && AdministratorConfigNames[name] == ScopeServices {
			if _, known := AdministratorConfigNames[name]; known {
				_, set := wanted[name]
				// The file's line replaces it below; a name the file
				// does not set gets its default, except a first-start one.
				if set || !slices.Contains(firstStartSettings, name) {
					continue
				}
			}
		}
		lines = append(lines, line)
	}
	for _, name := range SortedNames(wanted) {
		lines = append(lines, name+"="+wanted[name])
	}
	updated := strings.Join(lines, "\n") + "\n"
	if updated == string(content) {
		return nil
	}
	return m.WriteFile(layout.SettingsFile(), []byte(updated), 0o600)
}

// OverlayCompose is previous with the compose settings of the file in place
// of the generated ones: a compose setting the file does not set is removed,
// so it gets its default. The install reads the machine's values from it when
// the file exists.
func (s AdministratorConfig) OverlayCompose(previous map[string]string) map[string]string {
	overlaid := map[string]string{}
	for name, value := range previous {
		overlaid[name] = value
	}
	for name, scope := range AdministratorConfigNames {
		if scope != ScopeCompose {
			continue
		}
		delete(overlaid, name)
		if value := s.Values[name]; value != "" {
			overlaid[name] = value
		}
	}
	if overlaid["HTTPS_PROXY"] == "" && s.Values["ALL_PROXY"] != "" {
		overlaid["HTTPS_PROXY"] = s.Values["ALL_PROXY"]
	}
	return overlaid
}

// settingDefaults are the values of the settings whose missing line is not
// "no value": a file that does not name one has this value.
var settingDefaults = map[string]string{
	"INFERENCE_PORT":        strconv.Itoa(DefaultInferencePort),
	"CONTROL_PLANE_PORT":    strconv.Itoa(DefaultControlPlanePort),
	"DISTRIBUTION_BASE_URL": DefaultDistributionBaseURL,
}

// RefuseDifferingOption refuses an option of the one-line installer whose
// setting the config file gives another value: the file is the machine's
// settings, and the option would be lost. A line the file does not hold means
// the setting's default. The values are shown with an address's sign-in removed.
func (s AdministratorConfig) RefuseDifferingOption(option, optionValue, settingName string) error {
	fileValue := s.Values[settingName]
	fileWords := redactProxySetting(fileValue)
	if fileValue == "" {
		fileWords = "not set"
		if fallback := settingDefaults[settingName]; fallback != "" {
			fileWords = "not set, so it is the default " + fallback
		}
	}
	if s.Holds(settingName, optionValue) {
		return nil
	}
	return ExpectedLayout("install-option-differs-from-settings-file", OperatorMessage{
		What: fmt.Sprintf("The option %s of the one-line installer differs from the config file.", option),
		Cause: []string{
			fmt.Sprintf("The option gives %s=%s.", settingName, redactProxySetting(optionValue)),
			fmt.Sprintf("In %s, %s is %s.", s.Path, settingName, fileWords),
			"The config file is the settings of this machine. Nothing was changed.",
		},
		Fix: []string{
			fmt.Sprintf("To keep the config file's value, run the one-line installer again without %s", option),
			fmt.Sprintf("To change the setting, write %s in %s, then run the one-line installer again without %s", settingName, s.Path, option),
		},
	})
}

// Holds says whether the file gives the setting name this value already, in
// these or in equivalent words.
func (s AdministratorConfig) Holds(name, value string) bool {
	fileValue := s.Values[name]
	if fileValue == "" {
		fileValue = settingDefaults[name]
	}
	if slices.Contains(proxyNames, name) {
		return sameProxySetting(name, fileValue, value)
	}
	return strings.TrimRight(strings.TrimSpace(fileValue), "/") == strings.TrimRight(strings.TrimSpace(value), "/")
}

// SettingsFromEnvironment are the config file's settings that the process
// environment names with a value: the one-line install passes a setting as a
// variable of the same name. The proxy names are taken in upper and in lower
// case, the upper case first.
func SettingsFromEnvironment(lookup func(name string) (string, bool)) map[string]string {
	found := map[string]string{}
	for name := range AdministratorConfigNames {
		spellings := []string{name}
		if slices.Contains(proxyNames, name) {
			spellings = append(spellings, strings.ToLower(name))
		}
		for _, spelling := range spellings {
			if value, set := lookup(spelling); set && strings.TrimSpace(value) != "" {
				found[name] = strings.TrimSpace(value)
				break
			}
		}
	}
	return found
}

// IsNewInstall says whether no control plane was installed on this machine
// with this layout: there is no record of a release. A caller that wrote its
// settings into the install directory's .env before the install is not a new
// install either: the config file would reset the settings it wrote there.
func (m Machine) IsNewInstall(layout Layout) bool {
	return !m.Exists(layout.ReleaseFile()) && !m.Exists(layout.LegacyReleaseFile()) && !m.Exists(layout.LegacyEnvironmentFile())
}

// WriteNewAdministratorConfigFile writes the config file of a new install
// with the settings in active as lines, readable by root alone.
func (m Machine) WriteNewAdministratorConfigFile(layout Layout, active map[string]string) error {
	directory := layout.AdministratorConfigDirectory()
	for _, folder := range []string{filepath.Dir(directory), directory} {
		if !m.Exists(folder) {
			if err := m.Directory(folder, 0o755); err != nil {
				return err
			}
		}
	}
	if err := m.WriteFile(layout.AdministratorConfigFile(), AdministratorConfigFileContent(active), 0o600); err != nil {
		return Unexpected("config-file-not-written", fmt.Sprintf(
			"The config file %s could not be written (%v). The control plane was not started. Report this message.", layout.AdministratorConfigFile(), err))
	}
	return nil
}

// RemoveAdministratorConfigFile removes the config file an install wrote and
// then failed with, so the next run's options are not compared with it.
func (m Machine) RemoveAdministratorConfigFile(layout Layout) error {
	if err := os.Remove(m.path(layout.AdministratorConfigFile())); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// SettingsOutsideTheConfigFile are the administrator's settings that are in
// effect on this machine, in the generated files, and that the config file
// does not name: an earlier release, the account server or a hand edit wrote
// them into a file of a release before the config file was the settings'
// only place. It answers their names, sorted, and the generated files that
// hold them. A setting with its default value is none, and neither is a
// setting the config file names with another value: that one is an edit that
// waits for apply.
func (m Machine) SettingsOutsideTheConfigFile(layout Layout) (names []string, files []string, err error) {
	settings, _, err := m.ReadAdministratorConfig(layout)
	var refusal *ConfigFileError
	if err != nil && !errors.As(err, &refusal) {
		return nil, nil, err
	}
	named := func(name string) bool {
		_, set := settings.Values[name]
		return set
	}
	compose, err := m.ReadEnvironment(layout.EnvironmentFile())
	if err != nil {
		return nil, nil, err
	}
	// The router's address under the name releases before 4.1.0 wrote.
	if compose["TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT"] == "" {
		compose["TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT"] = compose["EDGE_TRUSTED_ROUTER_ADDRESSES"]
	}
	defaults := map[string]string{
		"INFERENCE_PORT":        strconv.Itoa(DefaultInferencePort),
		"CONTROL_PLANE_PORT":    strconv.Itoa(DefaultControlPlanePort),
		"DISTRIBUTION_BASE_URL": DefaultDistributionBaseURL,
	}
	found := map[string]bool{}
	fromCompose, fromServices := false, false
	for name, scope := range AdministratorConfigNames {
		if scope != ScopeCompose || named(name) {
			continue
		}
		value := strings.TrimRight(compose[name], "/")
		if value == "" || value == defaults[name] {
			continue
		}
		// HTTPS_PROXY carries ALL_PROXY's address when the file names only
		// ALL_PROXY (ApplyToCompose).
		if name == "HTTPS_PROXY" && named("ALL_PROXY") {
			continue
		}
		found[name], fromCompose = true, true
	}
	services, err := m.ReadEnvironment(layout.SettingsFile())
	if err != nil {
		return nil, nil, err
	}
	for name, value := range services {
		if AdministratorConfigNames[name] != ScopeServices || named(name) || value == "" || slices.Contains(firstStartSettings, name) {
			continue
		}
		if _, known := AdministratorConfigNames[name]; !known {
			continue
		}
		found[name], fromServices = true, true
	}
	for name := range found {
		names = append(names, name)
	}
	sort.Strings(names)
	if fromCompose {
		files = append(files, layout.EnvironmentFile())
	}
	if fromServices {
		files = append(files, layout.SettingsFile())
	}
	return names, files, nil
}

// RefuseSettingsOutsideTheConfigFile stops an update before it changes
// anything when settings are in effect that the config file does not name:
// the config file is the only place of the settings, so the release would
// run without them. The message names each setting and how to keep it.
func (m Machine) RefuseSettingsOutsideTheConfigFile(layout Layout, release string) error {
	names, files, err := m.SettingsOutsideTheConfigFile(layout)
	if err != nil {
		return Unexpected("settings-in-effect-not-read", fmt.Sprintf(
			"The update to %s was not started, because the settings in effect on this machine could not be read (%v). Nothing was changed. Report this message.", release, err))
	}
	if len(names) == 0 {
		return nil
	}
	file := layout.AdministratorConfigFile()
	return Expected("settings-outside-config-file", fmt.Sprintf(
		"The update to %s was not started. Nothing was changed.\n"+
			"Cause: these settings are in effect on this machine and are not in %s: %s. From %s on, that file is the only place of the settings, so the update would reset them to their defaults.\n"+
			"Fix:\n"+
			"  1. Print the lines: sudo grep -hE '^(%s)=' %s\n"+
			"  2. Write the lines you want to keep into %s (owner root, mode 0600). A line you leave out gets its default.\n"+
			"  3. Run sudo onprem-ai-ctl apply.\n"+
			"  4. Start the update again.",
		release, file, strings.Join(names, ", "), release, strings.Join(names, "|"), strings.Join(files, " "), file))
}
