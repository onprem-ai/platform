package controlplane

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// GeneratedSettings is what GenerateFromAdministratorConfig did.
type GeneratedSettings struct {
	// Found says whether the administrator's config file exists. Without
	// it nothing is generated from it: the machine runs with the settings in
	// effect.
	Found bool
	// Settings is the file as read.
	Settings AdministratorConfig
	// Changed says whether a generated file changed.
	Changed bool
	// Previous holds each generated file's content before, to put back.
	Previous map[string][]byte
}

// GenerateFromAdministratorConfig writes the generated files from the
// administrator's config file: config.generated.env (the compose file's
// variables, ComposeEnvironmentFor) and backend.generated.env (the services'
// settings). Without the config file the settings in effect stay: the
// previous config.generated.env gives them, and backend.generated.env is
// kept. A machine installed before 5.7.0 first gets its generated files from
// its legacy files. A file with a mistake writes nothing. onTheMachine is
// false in the update job's container, which cannot see the machine's own
// facts (ComposeEnvironmentFor). say gets each warning.
func (m Machine) GenerateFromAdministratorConfig(layout Layout, onTheMachine bool, say func(format string, arguments ...any)) (GeneratedSettings, error) {
	result := GeneratedSettings{Previous: map[string][]byte{}}
	if _, err := m.AdoptLegacyFiles(layout); err != nil {
		return result, err
	}
	settings, found, err := m.ReadAdministratorConfig(layout)
	result.Settings, result.Found = settings, found
	for _, warning := range settings.Warnings {
		say("Warning: %s: %s", settings.Path, warning)
	}
	if err != nil {
		return result, ConfigFileRefusal(err)
	}
	if !found {
		say("%s does not exist: the control plane keeps the settings in effect, in %s and %s. To change a setting, write it in %s.",
			settings.Path, layout.EnvironmentFile(), layout.SettingsFile(), settings.Path)
	}
	environment, err := m.ComposeEnvironmentFor(layout, onTheMachine)
	if err != nil {
		return result, err
	}
	if found {
		if err := settings.ApplyToCompose(&environment, DefaultDistributionBaseURL); err != nil {
			return result, ConfigFileRefusal(err)
		}
	}
	for _, path := range []string{layout.EnvironmentFile(), layout.SettingsFile()} {
		content, err := m.ReadFile(path)
		if err != nil {
			return result, fmt.Errorf("could not read %s: %w", path, err)
		}
		result.Previous[path] = content
	}
	if err := m.WriteFile(layout.EnvironmentFile(), environment.Render(), 0o600); err != nil {
		return result, err
	}
	if found {
		if err := m.ApplyToServices(layout, settings); err != nil {
			return result, err
		}
	}
	for path, before := range result.Previous {
		after, err := m.ReadFile(path)
		if err != nil {
			return result, fmt.Errorf("could not read %s: %w", path, err)
		}
		if !bytes.Equal(before, after) {
			result.Changed = true
		}
	}
	return result, m.SyncLegacyFiles(layout)
}

// ComposeEnvironmentFor is config.generated.env as this run writes it, whole:
//   - the layout's folders: the install directory and the folder the data
//     belongs in (Layout.Home);
//   - the machine's own facts: the container engine the machine records, the
//     trusted-certificate-authorities folder, and the machine's trust store,
//     looked up now on the machine; the update job's container sees only its
//     own file system, so there they are the previous file's;
//   - the settings as the previous file has them (ports, distribution
//     service, router addresses, forward proxy, update job hosts), each with
//     its default when the file has none. The administrator's config file,
//     when it exists, replaces them (ApplyToCompose).
//
// Nothing of the previous file is patched: a file written by an older
// release, with fewer lines or older names, gives the same file.
func (m Machine) ComposeEnvironmentFor(layout Layout, onTheMachine bool) (ComposeEnvironment, error) {
	previous, err := m.ReadEnvironment(layout.EnvironmentFile())
	if err != nil {
		return ComposeEnvironment{}, err
	}
	engineInUse, _, err := RecordedContainerEngine(previous)
	if err != nil {
		return ComposeEnvironment{}, err
	}
	port := func(name string, fallback int) int {
		if number, err := strconv.Atoi(previous[name]); err == nil && number >= 1 && number <= 65535 {
			return number
		}
		return fallback
	}
	environment := ComposeEnvironment{
		InstallDirectory:    layout.Directory,
		DataDirectory:       layout.Home(),
		DistributionBaseURL: DefaultDistributionBaseURL,
		InferencePort:       port("INFERENCE_PORT", DefaultInferencePort),
		ControlPlanePort:    port("CONTROL_PLANE_PORT", DefaultControlPlanePort),
		ContainerEngine:     engineInUse,
	}
	if value := strings.TrimRight(previous["DISTRIBUTION_BASE_URL"], "/"); value != "" {
		environment.DistributionBaseURL = value
	}
	environment.KeepMachineValues(previous)
	if err := m.ensureMachineTrustStoreAbsentDirectory(layout); err != nil {
		return ComposeEnvironment{}, err
	}
	if onTheMachine {
		environment.TrustedCertificateAuthoritiesDirectory = layout.TrustedCertificateAuthoritiesDirectory()
		environment.MachineTrustStoreDirectory, environment.MachineTrustStoreFile = machineTrustStoreEnvironment(m.MachineTrustStore())
	} else {
		environment.TrustedCertificateAuthoritiesDirectory = previous[TrustedCertificateAuthoritiesDirectoryVariable]
		if environment.TrustedCertificateAuthoritiesDirectory == "" {
			environment.TrustedCertificateAuthoritiesDirectory = hostTrustedCertificateAuthoritiesDirectory(layout)
		}
		if file := previous[MachineTrustStoreFileVariable]; file != "" {
			environment.MachineTrustStoreDirectory, environment.MachineTrustStoreFile = previous[MachineTrustStoreDirectoryVariable], file
		}
	}
	return environment, nil
}

// WriteComposeEnvironment writes config.generated.env whole
// (ComposeEnvironmentFor) and keeps the legacy file in step for the release
// before. It answers whether the file changed.
func (m Machine) WriteComposeEnvironment(layout Layout, onTheMachine bool) (bool, error) {
	if _, err := m.AdoptLegacyFiles(layout); err != nil {
		return false, err
	}
	environment, err := m.ComposeEnvironmentFor(layout, onTheMachine)
	if err != nil {
		return false, err
	}
	before, err := m.ReadFile(layout.EnvironmentFile())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	content := environment.Render()
	if bytes.Equal(before, content) {
		return false, nil
	}
	if err := m.WriteFile(layout.EnvironmentFile(), content, 0o600); err != nil {
		return false, err
	}
	return true, m.SyncLegacyFiles(layout)
}

// savedGeneratedFiles is the content of each generated file, and of each
// legacy file a release before 5.7.0 reads, by name; nil is a file that did
// not exist.
type savedGeneratedFiles map[string][]byte

// saveGeneratedFiles reads the generated files of layout as they are: an
// update writes them for the new release, and going back puts them back
// unchanged, because the generated files belong to the release that wrote
// them, as the data folder does.
func (m Machine) saveGeneratedFiles(layout Layout) (savedGeneratedFiles, error) {
	saved := savedGeneratedFiles{}
	for generated, legacy := range legacyNames {
		for _, name := range []string{generated, legacy} {
			content, err := m.ReadFile(filepath.Join(layout.DataDirectory(), name))
			switch {
			case errors.Is(err, fs.ErrNotExist):
				saved[name] = nil
			case err != nil:
				return nil, err
			default:
				saved[name] = content
			}
		}
	}
	return saved, nil
}

// putBackGeneratedFiles writes the saved files into layout's data folder and
// removes the ones that did not exist.
func (m Machine) putBackGeneratedFiles(layout Layout, saved savedGeneratedFiles) error {
	for name, content := range saved {
		path := filepath.Join(layout.DataDirectory(), name)
		if content == nil {
			if err := os.Remove(m.path(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			continue
		}
		if err := m.WriteFile(path, content, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// PutBack writes the generated files as they were before.
func (m Machine) PutBack(layout Layout, generated GeneratedSettings) error {
	for path, content := range generated.Previous {
		if err := m.WriteFile(path, content, 0o600); err != nil {
			return err
		}
	}
	return m.SyncLegacyFiles(layout)
}

// ConfigFileRefusal is the operator's message for a config file that
// cannot be applied.
func ConfigFileRefusal(err error) error {
	refusal, isRefusal := err.(*ConfigFileError)
	if !isRefusal {
		return err
	}
	message := fmt.Sprintf("The config file %s was not applied. Nothing was changed.\nCause:\n", refusal.Path)
	for _, mistake := range refusal.Mistakes {
		message += "  - " + mistake + "\n"
	}
	message += fmt.Sprintf("Fix:\n  1. Correct the lines above in %s.\n  2. Run sudo onprem-ai-ctl apply.", refusal.Path)
	return Expected("config-file-invalid", message)
}
