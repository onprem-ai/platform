// Package controlplane installs, updates, removes and checks the control plane on
// this machine: a docker compose deployment of one release, in one install
// directory (docs/architecture/installation.md, Two programs, one per plane).
//
// Everything a step touches lives in the install directory, so the update job,
// which mounts exactly that directory, can do what the command on the machine
// does: one implementation for both paths. The exceptions are the machine's
// trusted-certificate-authorities folder and the container engine's certs.d
// files written from it, which only a run on the machine reads and writes.
package controlplane

import (
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
)

// ProjectName is the compose project the control plane runs as.
const ProjectName = engine.ProjectName

// ProgramName is the control plane's program, kept in the install directory.
const ProgramName = "onprem-ai-ctl"

// ControlPlaneUID is the user id the control plane's, the API gateway's and
// the object storage's containers run as: the owner of the secrets they read.
const ControlPlaneUID = 1000

// PostgresUID is the database's user id (the postgres image's own user, which
// the compose file names): the owner of the database password it reads.
const PostgresUID = 70

// DefaultInstallDirectories are where the control plane is installed, by
// operating system. On macOS Docker Desktop shares /Users with its containers by
// default and not /opt.
var DefaultInstallDirectories = map[string]string{
	"linux":  "/opt/onprem-ai/control-plane",
	"darwin": "/Users/Shared/onprem-ai/control-plane",
}

// PathLinks are the command links placed for the operator's shell: /usr/bin as
// well on Linux, where sudo's secure_path on Red Hat family systems leaves
// /usr/local/bin out.
var PathLinks = map[string][]string{
	"linux":  {"/usr/local/bin/" + ProgramName, "/usr/bin/" + ProgramName},
	"darwin": {"/usr/local/bin/" + ProgramName},
}

// Layout is the installed control plane's files.
type Layout struct {
	// Directory is the install directory.
	Directory string
	// ConfigDirectory is the administrator's folder; empty is this
	// operating system's (DefaultAdministratorConfigDirectories).
	ConfigDirectory string
	// Data is the folder of what the control plane writes while it runs;
	// empty is this operating system's (DefaultDataDirectories).
	Data string
	// DataFolder is the folder the data belongs in; empty is this operating
	// system's (DefaultDataDirectories). It differs from Data only while a
	// machine installed before 5.8.0 still keeps its data in the install
	// directory (WhereTheDataIs).
	DataFolder string
}

// Home is the folder the data belongs in (DataFolder).
func (l Layout) Home() string {
	if l.DataFolder != "" {
		return l.DataFolder
	}
	return DefaultDataDirectories[runtime.GOOS]
}

// DefaultDataDirectories are the folders of what the control plane writes
// while it runs, by operating system: on Linux under /var/lib, as the
// Filesystem Hierarchy Standard places a program's changing data and as the
// inference node keeps its own (/var/lib/onprem-ai/inference-node); on macOS
// beside the install directory, which Docker Desktop shares with its
// containers.
var DefaultDataDirectories = map[string]string{
	"linux":  "/var/lib/onprem-ai/control-plane",
	"darwin": "/Users/Shared/onprem-ai/var/control-plane",
}

// DataDirectory is the folder of what the control plane writes while it
// runs: the generated settings, the machine's identity, the secrets, the
// certificate files and the state. It is the compose project's directory, so
// the compose file's relative paths (secrets/, ./state) resolve in it. Every
// release on the machine uses the same one; an update replaces the install
// directory's release and keeps this folder.
func (l Layout) DataDirectory() string {
	if l.Data != "" {
		return l.Data
	}
	return DefaultDataDirectories[runtime.GOOS]
}

// DefaultAdministratorConfigDirectories are the administrator's folders for
// the control plane, by operating system: on Linux under /etc, as the
// Filesystem Hierarchy Standard places a machine's configuration; on macOS
// beside the install directory, which Docker Desktop shares with its containers.
var DefaultAdministratorConfigDirectories = map[string]string{
	"linux":  "/etc/onprem-ai/control-plane",
	"darwin": "/Users/Shared/onprem-ai/settings/control-plane",
}

// DefaultLayout is this operating system's layout, or the reason there is none.
func DefaultLayout() (Layout, error) {
	directory, known := DefaultInstallDirectories[runtime.GOOS]
	if !known {
		return Layout{}, fmt.Errorf("the control plane is installed on Linux or macOS, not on %s", runtime.GOOS)
	}
	return Layout{Directory: directory}, nil
}

// ComposeFile is the running release's compose file.
func (l Layout) ComposeFile() string { return filepath.Join(l.Directory, "compose.yaml") }

// PreviousComposeFile is the release before it, which a rollback runs.
func (l Layout) PreviousComposeFile() string {
	return filepath.Join(l.Directory, "compose.previous.yaml")
}

// NextComposeFile is the release an update is about to switch to.
func (l Layout) NextComposeFile() string { return filepath.Join(l.Directory, "compose.next.yaml") }

// OverrideFile is the machine's own additions, which compose reads by itself.
func (l Layout) OverrideFile() string { return filepath.Join(l.Directory, "compose.override.yaml") }

// EnvironmentFile is the compose file's variables, generated by onprem-ai-ctl
// from the administrator's config file and the machine's own facts, and
// passed to compose with --env-file. Every env file the platform generates has
// ".generated" in its name (docs/architecture/control-plane-file-layout.md).
func (l Layout) EnvironmentFile() string {
	return filepath.Join(l.DataDirectory(), engine.GeneratedEnvironmentFileName)
}

// SettingsFile is what the control plane's services read (compose env_file):
// the platform's own lines, written once, and the administrator's settings the
// services read, rewritten from the administrator's config file.
func (l Layout) SettingsFile() string {
	return filepath.Join(l.DataDirectory(), "backend.generated.env")
}

// AddressesFromUpdateFile holds the addresses an update took from the database
// until a run on the machine has written them into the administrator's config
// file (addresses_from_update.go).
func (l Layout) AddressesFromUpdateFile() string {
	return filepath.Join(l.DataDirectory(), "addresses-from-update.env")
}

// MachineIdentityFile is this control-plane machine's identity
// (CONTROL_PLANE_NODE_ID), written once and read by the control plane, the edge
// certificate writer and the API gateway. It holds no secret, so the API
// gateway reads it while it never reads the services' settings.
func (l Layout) MachineIdentityFile() string {
	return filepath.Join(l.DataDirectory(), "machine-identity.generated.env")
}

// LegacyEnvironmentFile, LegacySettingsFile and LegacyMachineIdentityFile are
// where releases before 5.7.0 kept the three files. A machine installed before
// 5.7.0 has them: AdoptLegacyFiles copies each to its generated name once, and
// while a legacy file exists every write of its generated file writes it too,
// so going back to the previous release, whose compose file names the legacy
// files, runs with the same values.
func (l Layout) LegacyEnvironmentFile() string { return filepath.Join(l.Directory, ".env") }

// LegacySettingsFile is the services' settings of releases before 5.7.0.
func (l Layout) LegacySettingsFile() string { return filepath.Join(l.Directory, "settings.env") }

// LegacyMachineIdentityFile is the machine identity of releases before 5.7.0.
func (l Layout) LegacyMachineIdentityFile() string { return filepath.Join(l.Directory, "machine.env") }

// AdministratorConfigDirectory is the administrator's folder for the control
// plane: the config file and the files its lines name. Outside the install
// directory, so only a run on the machine reads it; the update job started
// from the control plane's pages runs with the settings in effect.
func (l Layout) AdministratorConfigDirectory() string {
	if l.ConfigDirectory != "" {
		return l.ConfigDirectory
	}
	return DefaultAdministratorConfigDirectories[runtime.GOOS]
}

// AdministratorConfigFile is the administrator's config file.
func (l Layout) AdministratorConfigFile() string {
	return filepath.Join(l.AdministratorConfigDirectory(), "config.env")
}

// AdministratorConfigHelpFile is every setting of the config file as a
// commented example: nothing reads it, and each release writes it again.
func (l Layout) AdministratorConfigHelpFile() string {
	return filepath.Join(l.AdministratorConfigDirectory(), "config-help.env")
}

// SecretsDirectory holds the secrets, readable by root alone.
func (l Layout) SecretsDirectory() string { return filepath.Join(l.DataDirectory(), "secrets") }

// TrustedCertificateAuthoritiesDirectory is the operator's own certificate
// authorities: the machine's one folder for them, at a fixed path per
// operating system and never in the install directory
// (docs/proposals/trusted-certificate-authorities-per-machine.md), so the
// control plane and the inference node on one machine read the same folder.
// The control plane's containers read it mounted read-only (.env names it,
// TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY), the install's proxy check and
// the doctor read it on the machine, and every pull onprem-ai-ctl runs on the
// machine writes its certificates into the engine's certs.d first
// (registry_certificates.go). Empty on an operating system the platform has
// no folder on.
func (l Layout) TrustedCertificateAuthoritiesDirectory() string {
	directory, _ := trustedauthorities.DefaultDirectory(runtime.GOOS)
	return directory
}

// hostTrustedCertificateAuthoritiesDirectory is the trusted-certificate-
// authorities folder of the operating system whose install directory layout
// has: the update job runs on Linux whatever the machine runs.
func hostTrustedCertificateAuthoritiesDirectory(layout Layout) string {
	operatingSystem := "linux"
	for system, directory := range DefaultInstallDirectories {
		if directory == layout.Directory {
			operatingSystem = system
		}
	}
	folder, _ := trustedauthorities.DefaultDirectory(operatingSystem)
	return folder
}

// TLSDirectory holds the certificate files the operator provided.
func (l Layout) TLSDirectory() string { return filepath.Join(l.DataDirectory(), "tls") }

// TLSCertificateFileName and TLSPrivateKeyFileName are the names the installer
// gives the certificate files it is handed, in TLSDirectory. The operator guide
// docs/guides/certificates-and-network/provisioned-certificates.md names them and the folder;
// TestTheProvisionedCertificatesGuideNamesTheInstallersPaths keeps it right.
const (
	TLSCertificateFileName = "certificate.pem"
	TLSPrivateKeyFileName  = "private-key.pem"
)

// StateDirectory is what the update-sidecar reads: no secret.
func (l Layout) StateDirectory() string { return filepath.Join(l.DataDirectory(), stateFolderName) }

// UpdatesDirectory holds each update's log and working files.
func (l Layout) UpdatesDirectory() string { return filepath.Join(l.StateDirectory(), "updates") }

// ReleaseFile records the installed release.
func (l Layout) ReleaseFile() string {
	return filepath.Join(l.InstalledReleaseDirectory(), "release.json")
}

// InstalledReleaseDirectory holds the installed release's record alone: the
// backend mounts it read-only to report the release it runs, and sees nothing
// else of the state directory. A directory, not the file, is mounted, because
// a bind mount of one file keeps the old file after an atomic replace.
func (l Layout) InstalledReleaseDirectory() string {
	return filepath.Join(l.StateDirectory(), "installed-release")
}

// LegacyReleaseFile is where machines installed before the record had its
// own directory keep it; PrepareInstalledReleaseDirectory moves it.
func (l Layout) LegacyReleaseFile() string { return filepath.Join(l.StateDirectory(), "release.json") }

// LockFile is the control plane's one lock (Lock), in the state directory,
// which the update job's container mounts at the same path.
func (l Layout) LockFile() string { return filepath.Join(l.StateDirectory(), lockFileName) }

// The state folder and the lock file in it, by name.
const (
	stateFolderName = "state"
	lockFileName    = "control-plane.lock"
)

// UpdateRunningFile is held, shared, by every running update (an flock), so
// RecoverInterruptedUpdate never closes an update that waits for LockFile.
func (l Layout) UpdateRunningFile() string {
	return filepath.Join(l.StateDirectory(), "update-running.lock")
}

// OperatorStopFile records that the control plane is kept stopped until
// onprem-ai-ctl start (OperatorStop); while it exists nothing starts it.
func (l Layout) OperatorStopFile() string {
	return filepath.Join(l.StateDirectory(), "operator-stop.json")
}

// EngineConfigDirectory is the container engine client's own settings
// directory on the host (the docker command line's DOCKER_CONFIG).
func (l Layout) EngineConfigDirectory() string {
	return filepath.Join(l.StateDirectory(), "engine-client")
}

// KeeperErrorReportsDirectory keeps the error reports onprem-ai-ctl run
// writes: its unit may write only the install directory. Root's
// onprem-ai-ctl error-reports list shows them.
func (l Layout) KeeperErrorReportsDirectory() string {
	return filepath.Join(l.StateDirectory(), "error-reports")
}

// SettingsExchangeDirectory holds the two folders through which the control plane
// and the keeper speak. Only root opens it: ControlPlaneUID can be the number of a
// person's account on this machine too, and the control plane sees its folders
// through its own mounts.
func (l Layout) SettingsExchangeDirectory() string {
	return filepath.Join(l.StateDirectory(), "settings-exchange")
}

// SettingsRequestDirectory is where the control plane, which runs as
// ControlPlaneUID, writes what it asks the keeper for, and the only folder it
// shares with it for writing (settings_request.go).
func (l Layout) SettingsRequestDirectory() string {
	return filepath.Join(l.SettingsExchangeDirectory(), "request")
}

// SettingsRequestFile holds the last requested change of the config file.
func (l Layout) SettingsRequestFile() string {
	return filepath.Join(l.SettingsRequestDirectory(), "request.json")
}

// WebUIReachedFile says that somebody signed in to the web UI on its new port
// (admin_port.go).
func (l Layout) WebUIReachedFile() string {
	return filepath.Join(l.SettingsRequestDirectory(), "web-ui-reached.json")
}

// SettingsAnswerDirectory is where the keeper answers: the control plane mounts
// it read-only.
func (l Layout) SettingsAnswerDirectory() string {
	return filepath.Join(l.SettingsExchangeDirectory(), "answer")
}

// SettingsAnswerFile holds the config file's state and what became of the last
// requested change.
func (l Layout) SettingsAnswerFile() string {
	return filepath.Join(l.SettingsAnswerDirectory(), "answer.json")
}

// KeeperFile records the keeper's repairs and its view of the stack, for
// status and doctor (onprem-ai-ctl run writes it).
func (l Layout) KeeperFile() string { return filepath.Join(l.StateDirectory(), "keeper.json") }

// PreviousReleaseFile records the release before it, the one
// PreviousComposeFile runs; a return to the previous release puts it back.
func (l Layout) PreviousReleaseFile() string {
	return filepath.Join(l.StateDirectory(), "release.previous.json")
}

// UpdateStatusFile is the update's status the control plane reads.
func (l Layout) UpdateStatusFile() string {
	return filepath.Join(l.StateDirectory(), "update-status.json")
}

// ProgramDirectory holds onprem-ai-ctl.
func (l Layout) ProgramDirectory() string { return filepath.Join(l.Directory, "bin") }

// Program is the installed onprem-ai-ctl.
func (l Layout) Program() string { return filepath.Join(l.ProgramDirectory(), ProgramName) }

// PreviousProgram is the onprem-ai-ctl of the release before, which a rollback
// puts back.
func (l Layout) PreviousProgram() string { return l.Program() + ".previous" }

// InstallFolderEntries are what releases from 5.7.0 to the first release with
// the data folder kept in the install directory, by the name each has in both
// folders: MoveDataOutOfInstallDirectory moves them to the data folder once.
var InstallFolderEntries = []string{
	"config.generated.env", "backend.generated.env", "machine-identity.generated.env",
	"secrets", "tls", "state",
}

// WhereTheDataIs is layout as this machine has it now: a control plane
// installed before the data folder, whose state is still in the install
// directory, keeps its data there until an install or update of a release
// that keeps it in the data folder moves it (Installer.moveDataFor).
func (m Machine) WhereTheDataIs(layout Layout) Layout {
	if layout.DataFolder == "" {
		layout.DataFolder = layout.DataDirectory()
	}
	if layout.DataDirectory() != layout.Directory &&
		!m.Exists(filepath.Join(layout.DataDirectory(), "state")) && m.Exists(filepath.Join(layout.Directory, "state")) {
		layout.Data = layout.Directory
	}
	return layout
}
