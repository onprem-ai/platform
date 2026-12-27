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
	// Changed says whether a generated file or the certificate changed.
	Changed bool
	// Before and After are the compose file's variables before and after: a
	// start opens and closes the machine's ports by them.
	Before, After ComposeEnvironment
	// Previous holds each generated file's content before, to put back; nil is
	// a file that did not exist.
	Previous map[string][]byte
	// CertificateCopied says whether the certificate files the config file
	// names were copied, because they are others than the ones copied before.
	CertificateCopied bool
	// PreviousCertificate holds the copied files' content before, by name; nil
	// is a file that did not exist.
	PreviousCertificate map[string][]byte
}

// GenerateFromAdministratorConfig writes the generated files from the
// administrator's config file: config.generated.env (the compose file's
// variables, ComposeEnvironmentFor) and backend.generated.env (the services'
// settings). Without the config file the settings in effect stay: the
// previous config.generated.env gives them, and backend.generated.env is
// kept. A machine installed before 5.7.0 first gets its generated files from
// its legacy files. A file with a mistake writes nothing: the answer is then a
// *ConfigFileError. onTheMachine is false in the update job's container, which
// cannot see the machine's own facts (ComposeEnvironmentFor), and no
// certificate files. say gets each warning.
func (m Machine) GenerateFromAdministratorConfig(layout Layout, onTheMachine bool, say func(format string, arguments ...any)) (GeneratedSettings, error) {
	return m.generate(layout, onTheMachine, keepAdminPortBefore, say)
}

func (m Machine) generate(layout Layout, onTheMachine bool, adminPort adminPortBefore, say func(format string, arguments ...any)) (GeneratedSettings, error) {
	result := GeneratedSettings{Previous: map[string][]byte{}}
	if _, err := m.AdoptLegacyFiles(layout); err != nil {
		return result, err
	}
	if onTheMachine {
		m.writeWaitingAddresses(layout, say)
	}
	settings, found, err := m.ReadAdministratorConfig(layout)
	settings.adminPortBefore = adminPort
	result.Settings, result.Found = settings, found
	for _, warning := range settings.Warnings {
		say("Warning: %s: %s", settings.Path, warning)
	}
	if err != nil {
		return result, err
	}
	var certificate map[string][]byte
	if found && onTheMachine {
		if certificate, err = m.checkConfigFile(layout, settings); err != nil {
			return result, err
		}
	}
	if !found {
		say("%s does not exist: the control plane keeps the settings in effect, in %s and %s. To change a setting, write it in %s.",
			settings.Path, layout.EnvironmentFile(), layout.SettingsFile(), settings.Path)
	}
	environment, err := m.ComposeEnvironmentFor(layout, onTheMachine)
	if err != nil {
		return result, err
	}
	result.Before = environment
	if found {
		if err := settings.ApplyToCompose(&environment); err != nil {
			return result, err
		}
	}
	result.After = environment
	if err := m.ensureMachineTrustStoreAbsentDirectory(layout); err != nil {
		return result, err
	}
	for _, path := range []string{layout.EnvironmentFile(), layout.SettingsFile()} {
		content, err := m.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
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
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return result, fmt.Errorf("could not read %s: %w", path, err)
		}
		if !bytes.Equal(before, after) {
			result.Changed = true
		}
	}
	if certificate != nil {
		say("Copying the certificate from %s and %s", settings.Values["TLS_CERTIFICATE_FILE"], settings.Values["TLS_PRIVATE_KEY_FILE"])
		if result.PreviousCertificate, err = m.replaceCertificateFiles(layout, certificate); err != nil {
			return result, err
		}
		result.CertificateCopied, result.Changed = true, true
	}
	return result, m.SyncLegacyFiles(layout)
}

// GenerateForStart writes the generated files for a start of the control
// plane. A config file that cannot be applied does not stop a start: the
// settings in effect stay, and notApplied is the message that says what to
// correct.
func (m Machine) GenerateForStart(layout Layout, say func(format string, arguments ...any)) (generated GeneratedSettings, notApplied, err error) {
	generated, err = m.GenerateFromAdministratorConfig(layout, true, say)
	var refusal *ConfigFileError
	if !errors.As(err, &refusal) {
		return generated, nil, err
	}
	_, err = m.WriteComposeEnvironment(layout, true)
	return GeneratedSettings{Found: true, Settings: generated.Settings}, configFileNotAppliedAtStart(refusal), err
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
// release, with fewer lines or older names, gives the same file. It writes
// nothing.
func (m Machine) ComposeEnvironmentFor(layout Layout, onTheMachine bool) (ComposeEnvironment, error) {
	previous, err := m.ReadEnvironment(layout.EnvironmentFile())
	if err != nil {
		return ComposeEnvironment{}, err
	}
	engineInUse, _, err := RecordedContainerEngine(previous)
	if err != nil {
		return ComposeEnvironment{}, err
	}
	environment := ComposeEnvironment{
		InstallDirectory:   layout.Directory,
		DataDirectory:      layout.Home(),
		SoftwareReleaseURL: DefaultSoftwareReleaseURL,
		APIHTTPSPort:       portOr(previous["API_HTTPS_PORT"], DefaultAPIHTTPSPort),
		AdminHTTPSPort:     portOr(previous["ADMIN_HTTPS_PORT"], DefaultAdminHTTPSPort),
		ContainerEngine:    engineInUse,
	}
	if value := strings.TrimRight(previous["SOFTWARE_RELEASE_URL"], "/"); value != "" {
		environment.SoftwareReleaseURL = value
	}
	environment.KeepMachineValues(previous)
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

// portOr is the port text gives, or fallback when it gives none.
func portOr(text string, fallback int) int {
	if number, err := strconv.Atoi(text); err == nil && number >= 1 && number <= 65535 {
		return number
	}
	return fallback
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
	if err := m.ensureMachineTrustStoreAbsentDirectory(layout); err != nil {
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

// PutBack writes the generated files and the certificate as they were before.
func (m Machine) PutBack(layout Layout, generated GeneratedSettings) error {
	for path, content := range generated.Previous {
		if content == nil {
			if err := removeIfPresent(m.path(path)); err != nil {
				return err
			}
			continue
		}
		if err := m.WriteFile(path, content, 0o600); err != nil {
			return err
		}
	}
	if generated.CertificateCopied {
		if _, err := m.replaceCertificateFiles(layout, generated.PreviousCertificate); err != nil {
			return err
		}
	}
	return m.SyncLegacyFiles(layout)
}

// ConfigFileRefusal is the operator's message for a config file that
// cannot be applied, when the command changes nothing for it.
func ConfigFileRefusal(err error) error {
	var refusal *ConfigFileError
	if !errors.As(err, &refusal) {
		return err
	}
	return Expected("config-file-invalid", configFileMessage(
		fmt.Sprintf("The config file %s was not applied. Nothing was changed.", refusal.Path), refusal))
}

// NewInstallRefusal is ConfigFileRefusal on a machine without a control plane,
// where there is nothing to apply the file to.
func NewInstallRefusal(err error) error {
	var refusal *ConfigFileError
	if !errors.As(err, &refusal) {
		return err
	}
	return Expected("config-file-invalid", configFileMessageWith(
		fmt.Sprintf("The control plane was not installed: the config file %s cannot be used. Nothing was changed.", refusal.Path), refusal,
		"Run the install again."))
}

// configFileNotAppliedAtStart is the message of a start that a config file
// with a mistake did not stop.
func configFileNotAppliedAtStart(refusal *ConfigFileError) error {
	return ExpectedAndReported("config-file-invalid", configFileMessage(
		fmt.Sprintf("The control plane runs with the settings it had before: the config file %s has a mistake and was not applied.", refusal.Path), refusal))
}

func configFileMessage(what string, refusal *ConfigFileError) string {
	return configFileMessageWith(what, refusal, "Run sudo onprem-ai-ctl config apply.")
}

func configFileMessageWith(what string, refusal *ConfigFileError, lastStep string) string {
	message := what + "\nCause:\n"
	for _, mistake := range refusal.Mistakes {
		message += "  - " + mistake + "\n"
	}
	return message + fmt.Sprintf("Fix:\n  1. Correct the lines above in %s.\n  2. %s", refusal.Path, lastStep)
}
