package controlplane

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// The administrator's config file for the control plane on this machine,
// /etc/onprem-ai/control-plane/config.env (docs/architecture/installation.md,
// Where a setting lives). Its syntax is a systemd EnvironmentFile's, with two differences: a line systemd
// would skip silently is skipped with a warning, and a name set twice is
// refused. onprem-ai-ctl reads it at install, config apply and every start.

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

// AdministratorConfigNames are every setting of the config file, with its
// scope. The file takes the earlier names of some of them too
// (renamedSettings).
var AdministratorConfigNames = map[string]SettingScope{
	"API_HTTPS_PORT":                                ScopeCompose,
	"API_TLS_MODE":                                  ScopeCompose,
	"API_HTTP_PORT":                                 ScopeCompose,
	"NODE_CONNECT_HTTPS_PORT":                       ScopeCompose,
	"ADMIN_HTTPS_PORT":                              ScopeCompose,
	"SOFTWARE_RELEASE_URL":                          ScopeCompose,
	"UPDATE_JOB_EXTRA_HOSTS":                        ScopeCompose,
	"API_TRUSTED_PROXY_ADDRESSES":                   ScopeCompose,
	"ADMIN_TRUSTED_PROXY_ADDRESSES":                 ScopeCompose,
	"HTTPS_PROXY":                                   ScopeCompose,
	"HTTP_PROXY":                                    ScopeCompose,
	"NO_PROXY":                                      ScopeCompose,
	"ALL_PROXY":                                     ScopeCompose,
	"TLS_CERTIFICATE_FILE":                          ScopeInstall,
	"TLS_PRIVATE_KEY_FILE":                          ScopeInstall,
	"API_MINIMUM_TLS_VERSION":                       ScopeServices,
	"ADMIN_MINIMUM_TLS_VERSION":                     ScopeServices,
	"LOGIN_METHODS":                                 ScopeServices,
	"AUTH_FORCE_LOCAL_LOGIN":                        ScopeServices,
	"OIDC_ISSUER_URL":                               ScopeServices,
	"OIDC_CLIENT_ID":                                ScopeServices,
	"OIDC_CLIENT_SECRET_FILE":                       ScopeServices,
	"OIDC_ALLOWED_GROUP":                            ScopeServices,
	"OIDC_ADMINISTRATOR_GROUP":                      ScopeServices,
	"OIDC_OPERATOR_GROUP":                           ScopeServices,
	"OIDC_VIEWER_GROUP":                             ScopeServices,
	"OIDC_DISPLAY_NAME":                             ScopeServices,
	"OIDC_GROUPS_CLAIM":                             ScopeServices,
	"OIDC_USERNAME_CLAIM":                           ScopeServices,
	"OIDC_ACCOUNT_URL":                              ScopeServices,
	"SECURE_COOKIES":                                ScopeServices,
	"SESSION_MAX_AGE":                               ScopeServices,
	"PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE": ScopeServices,
	"PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME":    ScopeServices,
	"PROVISIONED_CONTROL_PLANE_API_KEY_NAME":        ScopeServices,
	"PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES":      ScopeServices,
	"PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR": ScopeServices,
	"CATALOG_GIT_TIMEOUT_SECONDS":                            ScopeServices,
	"CATALOG_UPDATE_CHECK_INTERVAL_SECONDS":                  ScopeServices,
	"OBJECT_STORAGE_ENDPOINT_URL":                            ScopeServices,
	"OBJECT_STORAGE_BUCKET":                                  ScopeServices,
	"OBJECT_STORAGE_REGION":                                  ScopeServices,
	"API_ADDRESS":                                            ScopeServices,
	"NODE_CONNECT_ADDRESS":                                   ScopeServices,
	"ADMIN_ADDRESS":                                          ScopeServices,
}

// proxyNames are the proxy variables, taken in upper and lower case.
var proxyNames = []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "ALL_PROXY"}

// AdministratorConfig is the config file as read.
type AdministratorConfig struct {
	// Path is the file read.
	Path string
	// Values are the settings it sets, by name: proxy names in upper case, and
	// a setting under an earlier name by its name of today.
	Values map[string]string
	// Lines are the line number of each value.
	Lines map[string]int
	// Warnings name each line skipped or read differently: an unknown name, a
	// line that is not NAME=value. They never stop the file.
	Warnings []string
	// WithoutEffect names each line whose setting changes nothing as the file is.
	WithoutEffect []string
	// Renamed names each line with a setting's earlier name, and the name to
	// write in its place. The line works as it is.
	Renamed []string
	// adminPortBefore is what applying the file does with the port that the web
	// UI had before.
	adminPortBefore adminPortBefore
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
// Addresses that an update took from the database count until a run on the
// machine has written them into the file (addresses_from_update.go).
func (m Machine) ReadAdministratorConfig(layout Layout) (settings AdministratorConfig, found bool, err error) {
	path := layout.AdministratorConfigFile()
	content, err := m.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return AdministratorConfig{Path: path}, false, nil
	}
	if err != nil {
		return AdministratorConfig{Path: path}, true, &ConfigFileError{Path: path, Mistakes: []string{fmt.Sprintf("the file cannot be read: %v", err)}}
	}
	settings, err = ParseAdministratorConfig(path, string(content))
	if err != nil {
		return settings, true, err
	}
	settings, err = m.withWaitingAddresses(layout, settings)
	return settings, true, err
}

// settingNameShape is what a name before the equals sign looks like. Anything else is
// a line somebody wrote another way, and it can hold the password of a proxy: no
// message repeats it.
var settingNameShape = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// settingNamedBy says which setting a line that is not NAME=value begins with.
func settingNamedBy(line string) string {
	name := line
	if end := strings.IndexFunc(line, func(r rune) bool { return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }); end >= 0 {
		name = line[:end]
	}
	if _, known := AdministratorConfigNames[settingOf(name)]; known {
		return fmt.Sprintf(": write %s=...", name)
	}
	return ""
}

// ParseAdministratorConfig reads a config file's content.
func ParseAdministratorConfig(path, content string) (AdministratorConfig, error) {
	settings := AdministratorConfig{Path: path, Values: map[string]string{}, Lines: map[string]int{}}
	var mistakes []string
	written := map[string]int{}      // the name as written, to its line
	spelledAs := map[string]string{} // the setting to the name first seen for it
	earlierPort := 0                 // the port of earlierPublicBaseURL
	renamed := []string{}            // the earlier names seen, in the file's order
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
		if exported, isExported := strings.CutPrefix(name, "export "); hasEquals && isExported && settingNameShape.MatchString(strings.TrimSpace(exported)) {
			settings.Warnings = append(settings.Warnings, fmt.Sprintf("line %d starts with \"export\", which this file does not use: it is skipped. Write %s=... without export.", number, strings.TrimSpace(exported)))
			continue
		}
		if !hasEquals || !settingNameShape.MatchString(name) {
			settings.Warnings = append(settings.Warnings, fmt.Sprintf("line %d is not NAME=value and is skipped%s", number, settingNamedBy(trimmed)))
			continue
		}
		value = unquote(strings.TrimSpace(value))
		if earlier, twice := written[name]; twice {
			mistakes = append(mistakes, fmt.Sprintf("line %d sets %s again (first on line %d): remove one of the two lines", number, name, earlier))
			continue
		}
		written[name] = number
		canonical := settingOf(name)
		if _, known := AdministratorConfigNames[canonical]; !known {
			settings.Warnings = append(settings.Warnings, unknownNameWarning(number, name))
			continue
		}
		if name == earlierPublicBaseURL {
			host, port, err := hostOfEarlierPublicBaseURL(value)
			if err != nil {
				mistakes = append(mistakes, fmt.Sprintf("line %d: %v", number, err))
				continue
			}
			value, earlierPort = host, port
		}
		if isAddressSetting(canonical) {
			value = bareAddress(value)
		}
		if _, isEarlier := renamedSettings[name]; isEarlier {
			renamed = append(renamed, name)
		}
		if previous, set := settings.Values[canonical]; set {
			if !sameSettingValue(canonical, previous, value) {
				mistakes = append(mistakes, twoValues(canonical, spelledAs[canonical], settings.Lines[canonical], name, number))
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
	for _, name := range renamed {
		settings.Renamed = append(settings.Renamed, renamedNote(name, written[name], settings, earlierPort))
	}
	if note := settings.apiHTTPPortWithoutEffect(); note != "" {
		settings.WithoutEffect = append(settings.WithoutEffect, note)
	}
	if len(mistakes) > 0 {
		return settings, &ConfigFileError{Path: path, Mistakes: mistakes}
	}
	return settings, nil
}

// Notes are the lines that work, or change nothing, and are worth a word: every
// command that applies the file says them.
func (s AdministratorConfig) Notes() []string {
	return append(append([]string{}, s.Renamed...), s.WithoutEffect...)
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

// port is the port a setting gives, or its default when the file does not
// name one. A value that is not a port is a mistake (Check).
func (s AdministratorConfig) port(name string, fallback int) int {
	return portOr(s.Values[name], fallback)
}

// Check checks every value of the file and changes nothing. It answers all
// mistakes at once, each with its line and what to write.
func (s AdministratorConfig) Check() error {
	var mistakes []string
	mistake := func(name, text string) {
		mistakes = append(mistakes, fmt.Sprintf("line %d: %s", s.Lines[name], text))
	}
	if text := s.apiTLSModeMistake(); text != "" {
		mistake("API_TLS_MODE", text)
	}
	for _, name := range []string{"API_HTTPS_PORT", "NODE_CONNECT_HTTPS_PORT", "ADMIN_HTTPS_PORT", "API_HTTP_PORT"} {
		if value := s.Values[name]; value != "" && s.port(name, 0) == 0 {
			mistake(name, fmt.Sprintf("%s=%s is not a port: write a number from 1 to 65535", name, value))
		}
	}
	adminPort := s.port("ADMIN_HTTPS_PORT", DefaultAdminHTTPSPort)
	switch {
	case len(mistakes) > 0:
	case s.apiPort() == adminPort:
		mistakes = append(mistakes, fmt.Sprintf("API_HTTPS_PORT and ADMIN_HTTPS_PORT are both %d: give them two ports, because each port carries its own site", adminPort))
	case s.nodePort() == adminPort:
		mistakes = append(mistakes, fmt.Sprintf("NODE_CONNECT_HTTPS_PORT and ADMIN_HTTPS_PORT are both %d: give them two ports, because each port carries its own site", adminPort))
	default:
		for _, other := range []struct {
			name string
			port int
		}{{"API_HTTPS_PORT", s.apiPort()}, {"NODE_CONNECT_HTTPS_PORT", s.nodePort()}, {"ADMIN_HTTPS_PORT", adminPort}} {
			if other.port == s.apiHTTPPort() {
				mistakes = append(mistakes, fmt.Sprintf("API_HTTP_PORT and %s are both %d: give them two ports, because one is plain HTTP and the other HTTPS", other.name, other.port))
				break
			}
		}
	}
	for _, name := range SortedNames(addressPortSettings) {
		if text := addressMistake(name, s.Values[name]); text != "" {
			mistake(name, text)
		}
	}
	if value := s.Values["SOFTWARE_RELEASE_URL"]; value != "" {
		parsed, err := url.Parse(value)
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			mistake("SOFTWARE_RELEASE_URL", fmt.Sprintf("SOFTWARE_RELEASE_URL=%s is not an address: write https://HOST", redactProxySetting(value)))
		}
	}
	for _, name := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY"} {
		value := s.Values[name]
		if value == "" {
			continue
		}
		parsed, err := url.Parse(value)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			mistake(name, fmt.Sprintf("%s=%s is not a proxy address: write http://HOST:PORT", name, redactProxySetting(value)))
		}
	}
	for _, name := range []string{"API_MINIMUM_TLS_VERSION", "ADMIN_MINIMUM_TLS_VERSION"} {
		if value := s.Values[name]; value != "" && value != "1.2" && value != "1.3" {
			mistake(name, fmt.Sprintf("%s=%s is not a version this port takes: write 1.2 or 1.3", name, value))
		}
	}
	for _, name := range []string{"API_TRUSTED_PROXY_ADDRESSES", "ADMIN_TRUSTED_PROXY_ADDRESSES"} {
		for _, address := range strings.FieldsFunc(s.Values[name], func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
			if !isAddressOrRange(address) {
				mistake(name, fmt.Sprintf("%s: %s is not an IP address or a range: write for example 10.0.0.10 or 10.0.0.0/24", name, address))
			}
		}
	}
	if len(mistakes) > 0 {
		return &ConfigFileError{Path: s.Path, Mistakes: mistakes}
	}
	return nil
}

func isAddressOrRange(value string) bool {
	if _, err := netip.ParsePrefix(value); err == nil {
		return true
	}
	address, err := netip.ParseAddr(value)
	return err == nil && address.Zone() == ""
}

// CheckWith answers the mistakes another check finds as the file's.
func (s AdministratorConfig) CheckWith(check func(AdministratorConfig) ([]string, error)) error {
	mistakes, err := check(s)
	if err != nil || len(mistakes) == 0 {
		return err
	}
	return &ConfigFileError{Path: s.Path, Mistakes: mistakes}
}

// ApplyToCompose sets the compose file's variables that the config file names;
// a compose setting the file does not name gets its default. A file with a
// mistake sets nothing.
func (s AdministratorConfig) ApplyToCompose(environment *ComposeEnvironment) error {
	if err := s.Check(); err != nil {
		return err
	}
	withPorts, mistake := environment.withPorts(s.apiPort(), s.nodePort())
	if mistake != "" {
		return &ConfigFileError{Path: s.Path, Mistakes: []string{s.atLine("NODE_CONNECT_HTTPS_PORT", "API_HTTPS_PORT") + mistake}}
	}
	*environment = withPorts
	*environment = environment.withAdminPort(s.port("ADMIN_HTTPS_PORT", DefaultAdminHTTPSPort), s.adminPortBefore)
	environment.APIHTTPPort = s.apiHTTPPort()
	if slices.Contains([]int{environment.APIHTTPSPort, environment.NodeConnectHTTPSPort, environment.APIHTTPPort}, environment.PreviousAdminHTTPSPort) {
		environment.PreviousAdminHTTPSPort = 0
	}
	environment.SoftwareReleaseURL = DefaultSoftwareReleaseURL
	if value := s.Values["SOFTWARE_RELEASE_URL"]; value != "" {
		environment.SoftwareReleaseURL = strings.TrimRight(value, "/")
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
	environment.APITrustedProxies = s.Values["API_TRUSTED_PROXY_ADDRESSES"]
	environment.AdminTrustedProxies = s.Values["ADMIN_TRUSTED_PROXY_ADDRESSES"]
	return nil
}

// ApplyToServices writes the services' settings the file names into
// backend.generated.env, and removes the lines of the services' settings it
// does not name (they get their defaults), under their earlier names too. The
// platform's own lines (DATABASE_URL) stay.
func (m Machine) ApplyToServices(layout Layout, settings AdministratorConfig) error {
	content, err := m.ReadFile(layout.SettingsFile())
	if err != nil {
		return fmt.Errorf("could not read %s: %w", layout.SettingsFile(), err)
	}
	wanted := settings.Scoped(ScopeServices)
	var lines []string
	for line := range strings.Lines(string(content)) {
		line = strings.TrimRight(line, "\n")
		if name, _, isSetting := strings.Cut(line, "="); isSetting {
			if scope, known := AdministratorConfigNames[settingOf(name)]; known && scope == ScopeServices {
				continue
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
	"API_HTTPS_PORT":       strconv.Itoa(DefaultAPIHTTPSPort),
	"ADMIN_HTTPS_PORT":     strconv.Itoa(DefaultAdminHTTPSPort),
	"API_TLS_MODE":         apiTLSModeHTTPSOnly,
	"SOFTWARE_RELEASE_URL": DefaultSoftwareReleaseURL,
	// The control plane's own default (control_plane/config.py).
	"API_MINIMUM_TLS_VERSION":   "1.2",
	"ADMIN_MINIMUM_TLS_VERSION": "1.2",
}

// RefuseDifferingOption refuses an option of the install whose setting the
// config file gives another value: the file is the machine's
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
		What: fmt.Sprintf("The option %s differs from the config file.", option),
		Cause: []string{
			fmt.Sprintf("The option gives %s=%s.", settingName, redactProxySetting(optionValue)),
			fmt.Sprintf("In %s, %s is %s.", s.Path, settingName, fileWords),
			"The config file is the settings of this machine. Nothing was changed.",
		},
		Fix: []string{
			fmt.Sprintf("To keep the config file's value, run the install again without %s", option),
			fmt.Sprintf("To change the setting, write %s in %s, then run the install again without %s", settingName, s.Path, option),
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
	return sameSettingValue(name, fileValue, value)
}

// sameSettingValue says whether two values of one setting mean the same.
func sameSettingValue(name, first, second string) bool {
	if slices.Contains(proxyNames, name) {
		return sameProxySetting(name, first, second)
	}
	if isAddressSetting(name) {
		return bareAddress(strings.TrimSpace(first)) == bareAddress(strings.TrimSpace(second))
	}
	return strings.TrimRight(strings.TrimSpace(first), "/") == strings.TrimRight(strings.TrimSpace(second), "/")
}

// twoValues is the mistake of a file that gives one setting two values, in
// two spellings of a proxy variable or under its earlier and its current name.
func twoValues(setting, firstName string, firstLine int, secondName string, secondLine int) string {
	text := fmt.Sprintf("line %d sets %s and line %d sets %s to another value", firstLine, firstName, secondLine, secondName)
	for _, name := range []string{firstName, secondName} {
		if _, isEarlier := renamedSettings[name]; isEarlier {
			return text + fmt.Sprintf(". %s is the earlier name of %s: keep only the line with %s", name, setting, setting)
		}
	}
	return text + ": give both lines the same value, or remove one"
}

// renamedNote says which name to write in place of the earlier one of a line.
// The port of the earlier public base URL has a setting of its own: the note
// says when the two are not the same port.
func renamedNote(earlier string, line int, settings AdministratorConfig, urlPort int) string {
	name := renamedSettings[earlier]
	note := fmt.Sprintf("line %d: %s is named %s now. The line works as it is", line, earlier, name)
	if earlier != earlierPublicBaseURL || urlPort == 0 {
		return note
	}
	note += fmt.Sprintf(", as %s=%s", name, settings.Values[name])
	if port := settings.port("API_HTTPS_PORT", DefaultAPIHTTPSPort); port != urlPort {
		note += fmt.Sprintf(". Its port %d is not used: the API is on API_HTTPS_PORT, %d", urlPort, port)
	}
	return note
}

// SettingsFromEnvironment are the config file's settings that the process
// environment names with a value: the one-line install passes a setting as a
// variable of the same name. The proxy names are taken in upper and in lower
// case, the upper case first. An earlier name of a setting is taken too, when
// the setting is not named by its name of today.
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
	for earlier, name := range renamedSettings {
		value, set := lookup(earlier)
		value = strings.TrimSpace(value)
		if _, named := found[name]; !set || named || value == "" {
			continue
		}
		if earlier == earlierPublicBaseURL {
			// A URL without a host is refused as the address it becomes.
			if host, _, err := hostOfEarlierPublicBaseURL(value); err == nil {
				value = host
			}
		}
		found[name] = value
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
// waits for apply. The addresses are none either: an update writes them into
// the config file itself.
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
	if compose["API_TRUSTED_PROXY_ADDRESSES"] == "" {
		compose["API_TRUSTED_PROXY_ADDRESSES"] = compose["EDGE_TRUSTED_ROUTER_ADDRESSES"]
	}
	found := map[string]bool{}
	fromCompose, fromServices := false, false
	for name, scope := range AdministratorConfigNames {
		if scope != ScopeCompose || named(name) {
			continue
		}
		value := strings.TrimRight(compose[name], "/")
		if value == "" || value == settingDefaults[name] {
			continue
		}
		// The port that plain HTTP has without a line of its own, and the port of a
		// plain HTTP that the file switches off.
		if name == "API_HTTP_PORT" && (value == strconv.Itoa(settings.apiHTTPPort()) || named("API_TLS_MODE") && settings.apiHTTPPort() == 0) {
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
		if AdministratorConfigNames[name] != ScopeServices || named(name) || value == "" || isAddressSetting(name) {
			continue
		}
		if _, known := AdministratorConfigNames[name]; !known {
			continue
		}
		found[name], fromServices = true, true
	}
	if fromCompose {
		files = append(files, layout.EnvironmentFile())
	}
	if fromServices {
		files = append(files, layout.SettingsFile())
	}
	written, err := m.namesWrittenIn(files)
	if err != nil {
		return nil, nil, err
	}
	for name := range found {
		names = append(names, cmp.Or(written[name], name))
	}
	sort.Strings(names)
	return names, files, nil
}

// namesWrittenIn gives each setting of the generated files the name it stands
// there under, when that is an earlier one only: the release that wrote it knows
// no other name, neither in these files nor in the config file.
func (m Machine) namesWrittenIn(files []string) (map[string]string, error) {
	written := map[string]string{}
	for _, file := range files {
		content, err := m.ReadFile(file)
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(string(content)) {
			name, _, isSetting := strings.Cut(strings.TrimSpace(line), "=")
			if setting := settingOf(name); isSetting && (setting == name || written[setting] == "") {
				written[setting] = name
			}
		}
	}
	return written, nil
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
	keepPlainHTTP := ""
	if slices.Contains(names, "API_HTTP_PORT") {
		// The port alone opens nothing, and the mode is in no generated file.
		keepPlainHTTP = " To keep plain HTTP, write API_TLS_MODE=" + apiTLSModeAllowHTTP + " beside API_HTTP_PORT."
	}
	return Expected("settings-outside-config-file", fmt.Sprintf(
		"The update to %s was not started. Nothing was changed.\n"+
			"Cause: these settings are in effect on this machine and are not in %s: %s. From %s on, that file is the only place of the settings, so the update would reset them to their defaults.\n"+
			"Fix:\n"+
			"  1. Print the lines: sudo grep -hE '^(%s)=' %s\n"+
			"  2. Write the lines you want to keep into %s (owner root, mode 0600). A line you leave out gets its default.%s\n"+
			"  3. Run "+applyOnTheReleaseBefore+".\n"+
			"  4. Start the update again.",
		release, file, strings.Join(names, ", "), release, strings.Join(names, "|"), strings.Join(files, " "), file, keepPlainHTTP))
}
