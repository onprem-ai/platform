package controlplane

import (
	"errors"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
)

// Where a setting's value in effect comes from.
const (
	// SettingFromConfigFile: a line of the config file.
	SettingFromConfigFile = "config-file"
	// SettingFromDefault: no line names it.
	SettingFromDefault = "default"
	// SettingFromBefore: it was set before, and the config file does not give
	// this value now: the line was changed or removed since, or the machine
	// was installed before the config file existed.
	SettingFromBefore = "set-before"
)

// SettingInEffect is one setting as the control plane runs with it. Values are
// shown with a sign-in in an address removed.
type SettingInEffect struct {
	Name string `json:"name"`
	// Value is the value in effect; nil when none is set and the setting has
	// no default.
	Value *string `json:"value"`
	// Source is where the value in effect comes from.
	Source string `json:"source"`
	// NotApplied says that the config file gives another value than the one in
	// effect: an edit that waits for onprem-ai-ctl config apply, or for the
	// next start. ValueAfterApply is the value then; nil when none is set.
	NotApplied      bool    `json:"edit_not_applied"`
	ValueAfterApply *string `json:"value_after_config_apply"`
}

// SettingsReport is what onprem-ai-ctl config show and config check answer.
type SettingsReport struct {
	ConfigFile string `json:"config_file"`
	// ConfigFileExists is false on a machine that was installed before the
	// config file existed: it runs with the settings it has.
	ConfigFileExists bool `json:"config_file_exists"`
	// Mistakes are why the config file cannot be applied, each with its line.
	Mistakes []string `json:"mistakes"`
	// SkippedLines are the lines that are not a setting.
	SkippedLines []string `json:"skipped_lines"`
	// RenamedLines name each line with a setting's earlier name, which works.
	RenamedLines []string `json:"renamed_lines"`
	// LinesWithoutEffect name each line whose setting changes nothing as the
	// file is, with what it needs.
	LinesWithoutEffect []string          `json:"lines_without_effect"`
	Settings           []SettingInEffect `json:"settings"`
}

// NotApplied are the settings whose value in the config file is not in effect.
func (r SettingsReport) NotApplied() []SettingInEffect {
	var waiting []SettingInEffect
	for _, setting := range r.Settings {
		if setting.NotApplied {
			waiting = append(waiting, setting)
		}
	}
	return waiting
}

// NotAppliedNames are the names of NotApplied.
func (r SettingsReport) NotAppliedNames() []string {
	names := []string{}
	for _, setting := range r.NotApplied() {
		names = append(names, setting.Name)
	}
	return names
}

// ReadSettingsReport compares the settings in effect, in the generated files,
// with the ones the config file gives. It changes nothing. A config file with
// a mistake gives no edits: nothing of it can be applied. onTheMachine is
// false in the update job's container, which cannot read the certificate files
// that the config file names.
func (m Machine) ReadSettingsReport(layout Layout, onTheMachine bool) (SettingsReport, error) {
	settings, found, err := m.ReadAdministratorConfig(layout)
	report := SettingsReport{ConfigFile: settings.Path, ConfigFileExists: found, Mistakes: []string{},
		SkippedLines: append([]string{}, settings.Warnings...), RenamedLines: append([]string{}, settings.Renamed...),
		LinesWithoutEffect: append([]string{}, settings.WithoutEffect...)}
	if err == nil && found && onTheMachine {
		_, err = m.checkConfigFile(layout, settings)
	} else if err == nil && found {
		err = settings.Check()
	}
	var refusal *ConfigFileError
	if errors.As(err, &refusal) {
		report.Mistakes = refusal.Mistakes
	} else if err != nil {
		return report, err
	}
	compose, err := m.ReadEnvironment(layout.EnvironmentFile())
	if err != nil {
		return report, err
	}
	services, err := m.ReadEnvironment(layout.SettingsFile())
	if err != nil {
		return report, err
	}
	certificate, err := m.ReadEnvironment(filepath.Join(layout.TLSDirectory(), certificateSourcePathsFileName))
	if err != nil {
		return report, err
	}
	inEffect := map[SettingScope]map[string]string{ScopeCompose: compose, ScopeServices: services, ScopeInstall: certificate}
	for _, section := range configFileSections {
		for _, name := range section.names {
			value, fallback, fallbackInFile := inEffect[AdministratorConfigNames[name]][name], settingDefaults[name], settingDefaults[name]
			inFile := settings
			switch name {
			case "NODE_CONNECT_HTTPS_PORT":
				fallback = strconv.Itoa(portOr(compose["API_HTTPS_PORT"], DefaultAPIHTTPSPort))
				fallbackInFile = strconv.Itoa(settings.apiPort())
			case "API_TLS_MODE":
				value, fallback = apiHTTPInEffect(name, compose)
			case "API_HTTP_PORT":
				value, fallback = apiHTTPInEffect(name, compose)
				if settings.apiHTTPPort() != 0 {
					fallbackInFile = strconv.Itoa(DefaultAPIHTTPPort)
				} else {
					// A line that opens no port is no value and no edit.
					inFile.Values = maps.Clone(settings.Values)
					delete(inFile.Values, name)
				}
			}
			report.Settings = append(report.Settings, settingInEffect(name, value, fallback, inFile, fallbackInFile, found && len(report.Mistakes) == 0))
		}
	}
	return report, nil
}

// settingInEffect compares one setting's value in effect with the config
// file's, each with its default. comparable is false when the file does not
// exist or cannot be applied: then no edit waits.
func settingInEffect(name, value, fallback string, settings AdministratorConfig, fallbackInFile string, comparable bool) SettingInEffect {
	fromFile, named := settings.Values[name]
	// HTTPS_PROXY carries ALL_PROXY's address when the file names only
	// ALL_PROXY (ApplyToCompose).
	carried := name == "HTTPS_PROXY" && fromFile == "" && settings.Values["ALL_PROXY"] != ""
	if carried {
		fromFile, named = settings.Values["ALL_PROXY"], true
	}
	setting := SettingInEffect{Name: name, Value: shownSetting(value, fallback)}
	same := sameSettingValue(name, orDefault(value, fallback), orDefault(fromFile, fallbackInFile))
	switch {
	case named && fromFile != "" && same:
		setting.Source = SettingFromConfigFile
	case orDefault(value, fallback) == fallback:
		setting.Source = SettingFromDefault
	default:
		setting.Source = SettingFromBefore
	}
	// The lines that name the certificate's files hand a certificate over.
	// Without them the control plane keeps the one it has: the source of the
	// certificate is chosen in the control plane.
	if AdministratorConfigNames[name] == ScopeInstall && !named {
		return setting
	}
	if comparable && !same {
		setting.NotApplied, setting.ValueAfterApply = true, shownSetting(fromFile, fallbackInFile)
	}
	return setting
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// shownSetting is a value as an operator sees it: with its default when it is
// not set, without a sign-in, and nil when there is no value.
func shownSetting(value, fallback string) *string {
	value = strings.TrimSpace(orDefault(value, fallback))
	if value == "" {
		return nil
	}
	value = RedactProxySetting(value)
	return &value
}
