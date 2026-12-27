package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
)

// The states of the config files in the doctor's report.
const (
	// doctorConfigFilesCurrent: the config file is where the node keeps
	// it today, and no older file beside it.
	doctorConfigFilesCurrent = "current"
	// doctorConfigFilesRedirect: only the older file exists; the unit still
	// reads it, as a redirect.
	doctorConfigFilesRedirect = "redirect"
	// doctorConfigFilesBoth: both exist; the new file wins for every name it
	// sets, so the older file is shadowed for those.
	doctorConfigFilesBoth = "both"
	// doctorConfigFilesNone: neither exists (an install has not run).
	doctorConfigFilesNone = "none"
)

// doctorConfigFilesRow is the inference node's config file in the
// doctor's report: which of the two places holds it and what that means.
type doctorConfigFilesRow struct {
	// Path is the config file; LegacyPath the older place that is now a
	// redirect (empty on macOS, which has one place).
	Path       string `json:"path"`
	LegacyPath string `json:"legacy_path"`
	State      string `json:"state"`
	// ShadowedNames are the names both files set (State "both"): the older
	// file's value for each is ignored. Names only, never values.
	ShadowedNames []string `json:"shadowed_names"`
	// Finding is what the operator should know and do; null when the file is
	// in its place and no older file is left.
	Finding *operatormessage.Message `json:"finding"`
}

// doctorConfigFiles looks at the config file places of goos under fsRoot
// (empty means "/"). It reads names, never values, and a file it cannot read
// (the doctor ran without root, the file is 0600) is said, not skipped.
func doctorConfigFiles(goos, fsRoot string) (doctorConfigFilesRow, error) {
	layout, err := installer.LayoutFor(goos)
	if err != nil {
		return doctorConfigFilesRow{}, err
	}
	row := doctorConfigFilesRow{
		Path:          layout.EnvFile,
		LegacyPath:    layout.LegacyEnvFile,
		State:         doctorConfigFilesCurrent,
		ShadowedNames: []string{},
	}
	if layout.LegacyEnvFile == "" {
		return row, nil
	}
	current, err := settingsFileExists(filepath.Join(fsRoot, layout.EnvFile))
	if err != nil {
		return row, err
	}
	legacy, err := settingsFileExists(filepath.Join(fsRoot, layout.LegacyEnvFile))
	if err != nil {
		return row, err
	}
	switch {
	case current && legacy:
		row.State = doctorConfigFilesBoth
		row.ShadowedNames, row.Finding = doctorBothSettingsFiles(layout, fsRoot)
	case legacy:
		row.State = doctorConfigFilesRedirect
		row.Finding = &operatormessage.Message{
			What: fmt.Sprintf("The settings are read from the older file %s, a redirect.", layout.LegacyEnvFile),
			Cause: []string{fmt.Sprintf("%s does not exist; the service still reads the older file, so the node works, "+
				"and a later release stops reading it.", layout.EnvFile)},
			Fix: []string{
				fmt.Sprintf("Move the settings: sudo install -D -m 0600 %s %s", layout.LegacyEnvFile, layout.EnvFile),
				fmt.Sprintf("Remove the older file: sudo rm %s", layout.LegacyEnvFile),
				"Apply the settings: " + operatormessage.ConfigApplyCommand,
			},
		}
	case !current:
		row.State = doctorConfigFilesNone
	}
	return row, nil
}

// settingsFileExists says whether a config file is there; any answer but
// "not there" or "there" is returned with the path.
func settingsFileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("could not look for the config file %s: %w", path, err)
	}
}

// doctorBothSettingsFiles names what the two files share and says what to do.
func doctorBothSettingsFiles(layout installer.Layout, fsRoot string) ([]string, *operatormessage.Message) {
	finding := &operatormessage.Message{
		What: fmt.Sprintf("Two config files exist: %s and the older %s.", layout.EnvFile, layout.LegacyEnvFile),
		Fix: []string{
			fmt.Sprintf("Move any setting only the older file has into %s", layout.EnvFile),
			fmt.Sprintf("Remove the older file: sudo rm %s", layout.LegacyEnvFile),
			"Apply the settings: " + operatormessage.ConfigApplyCommand,
		},
	}
	shadowed, err := sharedSettingNames(filepath.Join(fsRoot, layout.EnvFile), filepath.Join(fsRoot, layout.LegacyEnvFile))
	if err != nil {
		finding.Cause = []string{
			"The service reads the older file first and the new one second, so the new file wins for every name it sets.",
			"Which names both set could not be listed (run the doctor with sudo): " + err.Error(),
		}
		return []string{}, finding
	}
	if len(shadowed) == 0 {
		finding.Cause = []string{
			"The service reads the older file first and the new one second; the new file sets none of the older file's names, " +
				"so the older file still decides them."}
		return shadowed, finding
	}
	finding.Cause = []string{
		"The service reads the older file first and the new one second, so the new file wins for every name it sets.",
		"The older file's value is ignored for: " + strings.Join(shadowed, ", "),
	}
	return shadowed, finding
}

// sharedSettingNames are the names both files set, sorted.
func sharedSettingNames(path, legacyPath string) ([]string, error) {
	current, err := config.ReadConfigurationFile(path)
	if err != nil {
		return nil, err
	}
	legacy, err := config.ReadConfigurationFile(legacyPath)
	if err != nil {
		return nil, err
	}
	shared := []string{}
	for name := range legacy {
		if _, found := current[name]; found {
			shared = append(shared, name)
		}
	}
	sort.Strings(shared)
	return shared, nil
}

// doctorConfigFilesOf is the row for this machine: a look that failed is a
// finding of its own, never a missing row. An operating system with no
// install layout has no config file to report.
func doctorConfigFilesOf(goos, fsRoot string) doctorConfigFilesRow {
	if _, err := installer.LayoutFor(goos); err != nil {
		return doctorConfigFilesRow{ShadowedNames: []string{}}
	}
	row, err := doctorConfigFiles(goos, fsRoot)
	if err != nil {
		row.Finding = &operatormessage.Message{
			What:  "The config files could not be checked.",
			Cause: []string{err.Error()},
			Fix:   []string{"Run the check again with root rights: sudo onprem-ai-node doctor"},
		}
	}
	return row
}

// doctorConfigFilesLines render the config file for the operator.
func doctorConfigFilesLines(row doctorConfigFilesRow) []string {
	if row.Path == "" {
		return nil
	}
	if row.Finding == nil {
		if row.State == doctorConfigFilesNone {
			return []string{fmt.Sprintf("Config file: %s does not exist; every setting has its default.", row.Path)}
		}
		return []string{fmt.Sprintf("Config file: %s.", row.Path)}
	}
	return row.Finding.Lines("Config file: ")
}
