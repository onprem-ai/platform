// Package installer is the first-install surface of the inference node: the
// steps that cannot come from the control plane because the node is not
// installed yet. It creates the service account and the directories the
// account owns, installs the programs that run as root, writes the
// configuration file and the service definitions, loads the service, and
// judges the result through the node's
// own health and readiness endpoints, rolling back to a kept previous
// version when the new one never becomes healthy.
//
// GPUs are not the installer's concern, and must not become it. Machines run
// the node with NVIDIA, AMD or Intel GPUs, Apple silicon, or no GPU at all;
// each needs its own drivers and container tooling (the NVIDIA Container
// Toolkit and its CDI file, AMD's ROCm devices, ...), and those change after
// the install: a driver update, a GPU added, a toolkit installed later. So
// the installer never installs, configures or requires GPU drivers or GPU
// container tooling (no nvidia-ctk, no CDI generation, no vendor package),
// and never refuses an install over them. The running inference node detects
// the hardware and checks its drivers and tooling every time it starts
// (internal/hardware and the container runtime probe in internal/containers),
// and reports what is missing, with the next step, to the control plane,
// where the operator sees it on the inference node.
//
// The release mechanics (download by digest, unpack beside the running
// version, the current symlink, rollback) are not here: they are the
// updater's, and the install command drives the same updater.Executor the
// update command and the desired-state consumer drive. This package owns
// only what an installed node cannot do for itself.
//
// The layout and its ownership rules are
// docs/architecture/inference-node-file-layout.md: one owner per directory
// tree, and root does only what needs root. Every write into a tree the
// service account owns runs as the service account (ServiceAccount.RunStep),
// so nothing there is ever handed over afterwards.
//
// Every external command runs through the injected Runner and every
// endpoint probe through the injected HTTP client, so the tests replay the
// failure modes install-compatibility.md catalogs (a dscl write that exits
// 0 and does not persist, a launchd teardown that outlives bootout) without
// a privileged machine.
package installer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/readergroup"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/diagnostics"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// Runner executes one external command and returns its combined output.
// A non-nil error carries the command's own words through Output so an
// operator message never reduces a refusal to an exit code.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (output string, err error)
}

// Layout is where one platform installs the node: the version root with
// its current symlink, the state, data and cache directories, the programs
// that run as root, the configuration file, and the service definitions.
type Layout struct {
	OS string
	// InstallRoot holds the release versions, current and vmagent; the
	// service account owns it.
	InstallRoot   string
	StateRoot     string
	DataDirectory string
	// CacheDirectory holds what the node may lose and download again (the
	// update cache); the service account owns it.
	CacheDirectory string
	// LibexecDirectory holds the programs that run as root (Linux): root
	// owns it, so the service account can never replace one. Its name is
	// libexec on purpose: the SELinux policy labels /opt/<name>/libexec
	// bin_t, the label systemd needs to start a program.
	LibexecDirectory string
	// RuntimeDirectory is root's runtime directory the service account's
	// group may read (Linux): the machine identity file and the
	// container-admission-control socket. One tmpfiles.d rule creates it at every boot.
	RuntimeDirectory string
	// TmpfilesFile is that tmpfiles.d rule.
	TmpfilesFile string
	// EnvFile is the node's config file. On Linux it sits in a folder of its
	// own (root's, 0755), the file root's, 0600.
	EnvFile string
	// LegacyEnvFile is where earlier releases kept the settings (Linux): a
	// redirect now. The unit reads it before EnvFile, the install copies its
	// values into EnvFile and leaves it as it is, and a command that finds no
	// EnvFile reads it. Empty where no earlier place exists (macOS).
	LegacyEnvFile string
	// TrustedCertificateAuthoritiesDirectory is the machine's one folder of
	// the operator's own certificate authorities (Linux): root's, 0755. The
	// install creates it when missing and never changes it; uninstall leaves
	// it, because it is the operator's and the control plane on the same
	// machine reads it too.
	TrustedCertificateAuthoritiesDirectory string
	ServiceFile                            string
	MacOSLogDir                            string
	ServiceAccount                         string
	ServiceGroup                           string
	// ReaderGroup is the group the inference node adds to its containers so
	// they read the files it mounts (readergroup.Name, Linux): a system group
	// nobody is a member of, created by the install and by directory-preparation.
	// Empty where the containers need none (macOS).
	ReaderGroup    string
	ServiceLabel   string
	RestartCommand string
	// StartCommand starts the stopped inference node service, the services
	// installed beside it, and the watcher that starts the root updater at a
	// request — a node started without it answers no request to replace a
	// program that runs as root until its next boot. As an operator types it
	// (after sudo).
	StartCommand             string
	IdentityHelper           string
	IdentityUnitFile         string
	AdmissionControlUnitFile string
	// RootProgramsPathUnitFile is the unit that watches the request file below:
	// writing a request is what starts the root updater, so the service account
	// triggers a run by writing data and never by asking root to run anything.
	RootProgramsPathUnitFile string
	// RootProgramsUnitFile is the root updater's own unit: the one run at a time
	// that installs the programs that run as root.
	RootProgramsUnitFile string
	// RootProgramsPreviousUnitFile is what a run that wrote no answer falls back
	// to: the same updater run from the version kept beside the one that failed.
	RootProgramsPreviousUnitFile string
	// RootProgramsRequestFile is where the inference node asks for its
	// root-run programs to be brought to one release: a file the service
	// account writes, in a directory it owns that it creates for the purpose,
	// so the request stays data root reads and never something root runs (L1).
	// The root program paths and the units of the root updater are empty on a
	// system with no program that runs as root.
	RootProgramsRequestFile string
	// RootProgramsResultFile is that request's answer: written by the root
	// updater into the runtime directory root owns and the service account's
	// group may read.
	RootProgramsResultFile string
	// RootProgramsRecordFile is root's own record of the release its programs
	// were last installed from, the fact that makes a downgrade refuseable.
	RootProgramsRecordFile string
	// RootProgramsCacheDirectory is the cache the root updater keeps for its
	// own downloads (Linux): the release manifest and the build it verified
	// before installing them. It is a cache of root's, beside the service
	// account's and never inside it (L1): a root process reading or writing
	// through a directory an account it does not trust owns is the ownership
	// handover L1 forbids, and the release bytes are only evidence once root
	// has hashed them itself.
	RootProgramsCacheDirectory string
	// DirectoryPreparationPathUnitFile watches the request below: writing a
	// request is what starts directory-preparation, so the service account
	// asks root to prepare its model weights directory by writing data, never
	// by asking root to run anything (L1).
	DirectoryPreparationPathUnitFile string
	// DirectoryPreparationUnitFile is the oneshot unit that runs
	// directory-preparation under its inference-node policy.
	DirectoryPreparationUnitFile string
	// DirectoryPreparationRequestFile is where the inference node asks root to
	// prepare one directory as its model weights directory: a file the service
	// account writes, in a directory it owns.
	DirectoryPreparationRequestFile string
	// DirectoryPreparationResultFile is the answer, written by root into the
	// runtime directory root owns and the service account's group may read.
	DirectoryPreparationResultFile string
	// ContainerDirectoriesUnitFile is the oneshot unit that runs
	// directory-preparation before every start of the inference node, for the
	// directories the node's containers read (ContainerReadDirectories): each
	// is the service account's and carries the label containers may read when
	// the node starts, whatever made it since (L6).
	ContainerDirectoriesUnitFile string
	// CrashKernelLogUnitFile is the oneshot unit that copies the end of the
	// newest kdump kernel log (/var/crash/*/vmcore-dmesg.txt, root's, 0600)
	// into the runtime directory for the service account's group, before
	// every start of the inference node: the node reads the cause of a
	// kernel panic from that copy at the start that follows the panic.
	CrashKernelLogUnitFile string
	// JournaldDropInFile is the journald drop-in that keeps the system
	// journal across restarts of the machine (Storage=persistent): the
	// previous boot's kernel lines name the cause of a restart the node
	// reports. Empty where there is no journald (macOS).
	JournaldDropInFile string
}

// LayoutFor is the platform's installation layout; only linux and darwin
// have one.
func LayoutFor(goos string) (Layout, error) {
	switch goos {
	case "linux":
		// The root program paths sit in the trees their owners write: the
		// request in the directory the service account owns (it is the
		// requester), the answer and the record in root's. Deriving them keeps
		// one place where each tree is named.
		dataDirectory := config.SystemServiceDataDirectory("linux")
		runtimeDirectory := filepath.Dir(config.SystemMachineIdentityFilePath("linux"))
		stateRoot := "/var/lib/onprem-ai"
		serviceCacheDirectory := config.SystemServiceCacheDirectory("linux")
		return Layout{
			OS:                                     goos,
			InstallRoot:                            "/opt/onprem-ai/inference-node",
			StateRoot:                              stateRoot,
			DataDirectory:                          dataDirectory,
			CacheDirectory:                         serviceCacheDirectory,
			LibexecDirectory:                       "/opt/onprem-ai/libexec",
			RuntimeDirectory:                       runtimeDirectory,
			TmpfilesFile:                           "/etc/tmpfiles.d/onprem-ai.conf",
			EnvFile:                                config.LinuxConfigFile,
			LegacyEnvFile:                          config.LegacyLinuxConfigFile,
			TrustedCertificateAuthoritiesDirectory: trustedauthorities.LinuxDirectory,
			ServiceFile:                            "/etc/systemd/system/onprem-ai-inference-node.service",
			ServiceAccount:                         "onprem-ai",
			ServiceGroup:                           "onprem-ai",
			ReaderGroup:                            readergroup.Name,
			ServiceLabel:                           "onprem-ai-inference-node.service",
			RestartCommand:                         "systemctl restart onprem-ai-inference-node",
			StartCommand: "systemctl enable --now onprem-ai-container-admission-control.service onprem-ai-machine-identity.service " +
				"onprem-ai-root-programs.path onprem-ai-directory-preparation.path onprem-ai-crash-kernel-log.service onprem-ai-inference-node.service",
			IdentityHelper:           "/opt/onprem-ai/libexec/collect-machine-identity",
			IdentityUnitFile:         "/etc/systemd/system/onprem-ai-machine-identity.service",
			AdmissionControlUnitFile: "/etc/systemd/system/onprem-ai-container-admission-control.service",
			// The root updater's units are root's own, beside the root-run
			// services' and in the directory only root may write (L1): the
			// account that triggers a run cannot edit the unit it triggers.
			RootProgramsPathUnitFile:     "/etc/systemd/system/onprem-ai-root-programs.path",
			RootProgramsUnitFile:         "/etc/systemd/system/onprem-ai-root-programs.service",
			RootProgramsPreviousUnitFile: "/etc/systemd/system/onprem-ai-root-programs-previous.service",
			RootProgramsRequestFile:      filepath.Join(dataDirectory, "root-programs", "request.json"),
			RootProgramsResultFile:       filepath.Join(runtimeDirectory, "root-programs-result.json"),
			RootProgramsRecordFile:       filepath.Join(stateRoot, "root-programs.json"),
			// directory-preparation's units and files follow the root
			// updater's layout, so the two request and answer pairs read alike.
			DirectoryPreparationPathUnitFile: "/etc/systemd/system/onprem-ai-directory-preparation.path",
			DirectoryPreparationUnitFile:     "/etc/systemd/system/onprem-ai-directory-preparation.service",
			// The request directory is not named directory-preparation: a
			// directory in a service-owned tree named like a program that runs
			// as root reads as that program, there and in the ownership check.
			DirectoryPreparationRequestFile: filepath.Join(dataDirectory, "directory-preparation-request", "request.json"),
			DirectoryPreparationResultFile:  filepath.Join(runtimeDirectory, "directory-preparation-result.json"),
			ContainerDirectoriesUnitFile:    "/etc/systemd/system/onprem-ai-container-directories.service",
			CrashKernelLogUnitFile:          filepath.Join("/etc/systemd/system", config.CrashKernelLogUnit),
			// A drop-in of our own, never an edit of the operator's
			// journald.conf: the uninstall removes exactly this file.
			JournaldDropInFile: "/etc/systemd/journald.conf.d/60-onprem-ai-inference-node.conf",
			// A sibling of the service account's cache, never a directory
			// inside it: the two caches have two owners.
			RootProgramsCacheDirectory: filepath.Join(filepath.Dir(serviceCacheDirectory), "root-programs"),
		}, nil
	case "darwin":
		return Layout{
			OS:             goos,
			InstallRoot:    "/Library/Application Support/onprem.ai/versions",
			StateRoot:      "/Library/Application Support/onprem.ai/state",
			DataDirectory:  config.SystemServiceDataDirectory("darwin"),
			CacheDirectory: config.SystemServiceCacheDirectory("darwin"),
			EnvFile:        "/Library/Application Support/onprem.ai/inference-node.env",
			ServiceFile:    "/Library/LaunchDaemons/ai.onprem.inference-node.plist",
			MacOSLogDir:    "/Library/Logs/onprem-ai",
			ServiceAccount: "_onprem-ai",
			ServiceGroup:   "staff",
			ServiceLabel:   "ai.onprem.inference-node",
			RestartCommand: "launchctl kickstart -k system/ai.onprem.inference-node",
			StartCommand:   "launchctl bootstrap system /Library/LaunchDaemons/ai.onprem.inference-node.plist",
		}, nil
	default:
		return Layout{}, &Failure{Code: "unsupported-operating-system", Expected: true, Message: fmt.Sprintf(
			"no inference-node install exists for %s. The supported operating systems are Linux (systemd) and macOS.", goos)}
	}
}

// CurrentLink is the active-version symlink.
func (l Layout) CurrentLink() string { return filepath.Join(l.InstallRoot, "current") }

// RootProgram is where one program that runs as root lives (Linux).
func (l Layout) RootProgram(name string) string {
	return filepath.Join(l.LibexecDirectory, name)
}

// PreviousRootProgram is where the version of one root-run program that the
// one in place replaced is kept: beside it, under its name plus ".previous"
// (Linux). It is the version a failed run falls back to, so it is a path the
// units name as well as the updater that writes it.
func (l Layout) PreviousRootProgram(name string) string {
	return l.RootProgram(name) + ".previous"
}

// RootProgramsRequestDirectory is the directory the inference node writes its
// request into (Linux): a directory of the service account inside the data
// directory. The installer creates it and never fills it: the request is the
// inference node's to write and root's to read. A layout with no root programs
// has no request to make, so it has no such directory.
func (l Layout) RootProgramsRequestDirectory() string {
	if l.RootProgramsRequestFile == "" {
		return ""
	}
	return filepath.Dir(l.RootProgramsRequestFile)
}

// DirectoryPreparationRequestDirectory is the directory the inference node
// writes its request to prepare a model weights directory into (Linux): a
// directory of the service account inside the data directory, like the root
// updater's. A layout with no root programs has none.
func (l Layout) DirectoryPreparationRequestDirectory() string {
	if l.DirectoryPreparationRequestFile == "" {
		return ""
	}
	return filepath.Dir(l.DirectoryPreparationRequestFile)
}

// AdmissionControlSocket is the container-admission-control's socket (Linux).
func (l Layout) AdmissionControlSocket() string {
	return filepath.Join(l.RuntimeDirectory, "container-admission-control.sock")
}

// MachineIdentityFile is the machine identity helper's output (Linux).
func (l Layout) MachineIdentityFile() string {
	return filepath.Join(l.RuntimeDirectory, "machine-identity.json")
}

// CrashKernelLogFile is where the crash kernel log unit puts its copy of the
// newest kdump kernel log (Linux): the path the inference node reads.
func (l Layout) CrashKernelLogFile() string {
	return filepath.Join(l.RuntimeDirectory, filepath.Base(config.SystemCrashKernelLogFilePath("linux")))
}

// CrashKernelLogResultFile is that unit's answer (Linux), written last.
func (l Layout) CrashKernelLogResultFile() string {
	return filepath.Join(l.RuntimeDirectory, filepath.Base(config.SystemCrashKernelLogResultFilePath("linux")))
}

// ServiceOwnedTrees are the directory trees the service account owns, all
// the way down: nothing root writes lives in them.
func (l Layout) ServiceOwnedTrees() []string {
	return []string{l.InstallRoot, l.DataDirectory, l.CacheDirectory}
}

// VersionDir is one release's directory.
func (l Layout) VersionDir(release version.ReleaseVersion) string {
	return filepath.Join(l.InstallRoot, release.Exact())
}

// Failure is a classified installer failure. Expected failures name the
// operator's next step; a defect says so and asks for the output to be
// reported, and the CLI generates the error report for it.
type Failure struct {
	Code     string
	Message  string
	Expected bool
}

func (f *Failure) Error() string { return f.Message }

func expected(code, format string, args ...any) *Failure {
	return &Failure{Code: code, Message: fmt.Sprintf(format, args...), Expected: true}
}

func defect(code, format string, args ...any) *Failure {
	return &Failure{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Options is one install's operator input.
type Options struct {
	// ControlPlaneAddresses are the control plane machines the operator named
	// (--control-plane-addresses), host:port, in the given order.
	ControlPlaneAddresses []string
	// Arguments is the command line exactly as invoked, for the run header.
	Arguments string
	// BaseURL is the download source, for the run header.
	BaseURL string
	// Target is the build target the release was resolved for.
	Target string
}

// Dependencies are the installer's external effects.
type Dependencies struct {
	Runner Runner
	// HTTP reaches the node's health and status endpoints; nil dials the
	// node's socket (ConfiguredHealthEndpoint), which is what a real run does.
	HTTP *http.Client
	// Say prints one operator-facing progress line.
	Say func(format string, args ...any)
	// Now is the clock the polls read; tests inject a virtual one.
	Now func() time.Time
	// Sleep waits between poll attempts; tests inject a virtual one.
	Sleep func(context.Context, time.Duration) error
	// FS roots every path the installer writes under a prefix, so the tests
	// exercise the real writes inside a temporary directory. Empty means "/".
	FSRoot string
	// ServiceAccount acts in the trees the service account owns; nil is the
	// real account of the layout (SystemServiceAccount).
	ServiceAccount ServiceAccount
	// SELinuxEnabled answers whether the machine runs SELinux, the fact that
	// decides whether the programs root runs need their labels restoring at
	// all. Nil asks the machine, which is what a real run does; a caller
	// standing in for a machine it is not answers here.
	SELinuxEnabled func() bool
	// LookPath finds one command on the machine's PATH, the fact the snap
	// check resolves the docker command with (the PATH is the machine's, so
	// it is never this process's PATH the answer should come from). Nil is
	// exec.LookPath; a caller standing in for a machine it is not answers
	// here, like SELinuxEnabled.
	LookPath func(name string) (string, error)
	// SocketExists answers whether a path on the machine is a socket, the
	// fact the first install chooses the container engine by (Podman's
	// socket). Nil is config.SocketExists.
	SocketExists func(path string) bool
	// ChosenEngine is the engine the operator named for a first install
	// (--container-engine); empty leaves the choice to the machine. A
	// configuration that already records an engine keeps it.
	ChosenEngine config.ContainerEngine
}

// Installer performs the first-install surface for one layout.
type Installer struct {
	layout Layout
	deps   Dependencies
}

// New constructs an installer over its layout and dependencies.
func New(layout Layout, deps Dependencies) (*Installer, error) {
	if deps.Runner == nil {
		return nil, fmt.Errorf("the installer requires a command runner")
	}
	if deps.Say == nil {
		deps.Say = func(string, ...any) {}
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Sleep == nil {
		deps.Sleep = sleepContext
	}
	if deps.ServiceAccount == nil {
		deps.ServiceAccount = NewSystemServiceAccount(layout.ServiceAccount, layout.ServiceGroup)
	}
	if deps.LookPath == nil {
		deps.LookPath = exec.LookPath
	}
	if deps.SocketExists == nil {
		deps.SocketExists = config.SocketExists
	}
	return &Installer{layout: layout, deps: deps}, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// path roots a layout path under the dependency's filesystem root.
func (i *Installer) path(p string) string {
	if i.deps.FSRoot == "" {
		return p
	}
	return filepath.Join(i.deps.FSRoot, p)
}

func (i *Installer) say(format string, args ...any) { i.deps.Say(format, args...) }

// run executes one command through the runner.
func (i *Installer) run(ctx context.Context, name string, args ...string) (string, error) {
	return i.deps.Runner.Run(ctx, name, args...)
}

// PreviousVersion is the release the current symlink names, or zero.
func (i *Installer) PreviousVersion() (version.ReleaseVersion, error) {
	resolved, err := os.Readlink(i.path(i.layout.CurrentLink()))
	if err != nil {
		if os.IsNotExist(err) {
			return version.ReleaseVersion{}, nil
		}
		return version.ReleaseVersion{}, fmt.Errorf("could not read the active version symlink at %s: %w", i.layout.CurrentLink(), err)
	}
	previous, err := version.ParseReleaseVersion(filepath.Base(resolved))
	if err != nil {
		return version.ReleaseVersion{}, fmt.Errorf("the active version symlink at %s names %q, which is not a release version: %w", i.layout.CurrentLink(), filepath.Base(resolved), err)
	}
	return previous, nil
}

// HealthEndpoint is the Unix socket the health gate probes: the node's
// health and status socket in the data directory the configuration names,
// so a node whose data directory was moved is judged on the socket it
// actually serves.
type HealthEndpoint struct {
	SocketPath string
}

// ConfiguredHealthEndpoint is the health and status socket in the data
// directory the configuration file names (INFERENCE_NODE_DATA_DIRECTORY),
// falling back to the layout's data directory.
func (i *Installer) ConfiguredHealthEndpoint() HealthEndpoint {
	dataDirectory := i.layout.DataDirectory
	if configured := strings.TrimSpace(readEnvFile(i.readableConfigurationPath())["INFERENCE_NODE_DATA_DIRECTORY"]); configured != "" {
		dataDirectory = configured
	}
	return HealthEndpoint{SocketPath: i.path(diagnostics.SocketPath(dataDirectory))}
}

// client is the HTTP client that reaches the endpoint's socket, or the
// injected one (tests serve the endpoints from a fake).
func (i *Installer) client(endpoint HealthEndpoint) *http.Client {
	if i.deps.HTTP != nil {
		return i.deps.HTTP
	}
	return diagnostics.Client(endpoint.SocketPath, 2*time.Second)
}

// readEnvFile is the configuration file's values, through the one parser
// the node's own configuration loading uses. Its callers have a correct
// fallback for an unreadable file: the health probe falls back to the
// layout's data directory (and a wrong guess shows as a failed health
// gate with the service log), and the plist is written by root, who can
// read the file it wrote moments before.
func readEnvFile(path string) map[string]string {
	values, err := config.ReadConfigurationFile(path)
	if err != nil {
		return map[string]string{}
	}
	return values
}

// NodeIsHealthy is the bounded probe of the health endpoint: true when it
// answers at all. It recognizes an already-running node before any
// download; the post-install health gate is the authoritative judgment.
func (i *Installer) NodeIsHealthy(ctx context.Context, endpoint HealthEndpoint) bool {
	for attempt := 1; attempt <= 3; attempt++ {
		if i.probeOK(ctx, endpoint) {
			return true
		}
		if attempt < 3 && i.deps.Sleep(ctx, time.Second) != nil {
			return false
		}
	}
	return false
}

func (i *Installer) probeOK(ctx context.Context, endpoint HealthEndpoint) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, diagnostics.URL("/healthz"), nil)
	if err != nil {
		return false
	}
	response, err := i.client(endpoint).Do(request)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	return response.StatusCode >= 200 && response.StatusCode < 300
}

// WaitHealthy polls the health endpoint for up to attempts seconds.
func (i *Installer) WaitHealthy(ctx context.Context, endpoint HealthEndpoint, attempts int) bool {
	for attempt := 1; attempt <= attempts; attempt++ {
		if i.probeOK(ctx, endpoint) {
			return true
		}
		if attempt < attempts && i.deps.Sleep(ctx, time.Second) != nil {
			return false
		}
	}
	return false
}

// Readiness is what the node's readiness endpoint reports about its
// connection to the control plane.
type Readiness struct {
	ManagementConnected bool   `json:"management_connected"`
	ControlPlaneAddress string `json:"control_plane_address"`
	// Membership is why the control plane does not take this node as its member,
	// nil otherwise. The node cannot connect until the operator acts.
	Membership *diagnostics.Membership `json:"membership"`
}

// WaitControlPlaneConnection polls the readiness endpoint for up to
// attempts seconds and returns the last reported state. The install never
// fails here: the node retries the connection on its own. A not-ready node
// answers 503 and that body is exactly what is read, so no status filter.
func (i *Installer) WaitControlPlaneConnection(ctx context.Context, endpoint HealthEndpoint, attempts int) Readiness {
	var last Readiness
	for attempt := 1; attempt <= attempts; attempt++ {
		if readiness, ok := i.readReadiness(ctx, endpoint); ok {
			last = readiness
			if readiness.ManagementConnected {
				return readiness
			}
		}
		if attempt < attempts && i.deps.Sleep(ctx, time.Second) != nil {
			return last
		}
	}
	return last
}

func (i *Installer) readReadiness(ctx context.Context, endpoint HealthEndpoint) (Readiness, bool) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, diagnostics.URL("/readyz"), nil)
	if err != nil {
		return Readiness{}, false
	}
	response, err := i.client(endpoint).Do(request)
	if err != nil {
		return Readiness{}, false
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024))
	if err != nil {
		return Readiness{}, false
	}
	var readiness Readiness
	if err := json.Unmarshal(body, &readiness); err != nil {
		return Readiness{}, false
	}
	return readiness, true
}

// ContainerEngine is the engine this inference node runs its containers on:
// the one its configuration file records, or, before the first install records
// one, the one this machine offers (Podman when its socket is here, else
// Docker). A configuration written before the choice was recorded runs on
// Docker.
func (i *Installer) ContainerEngine() (config.ContainerEngine, error) {
	values, err := config.ReadConfigurationFile(i.readableConfigurationPath())
	if err == nil && len(values) > 0 {
		return config.ResolveContainerEngine(func(name string) string { return values[name] })
	}
	if i.deps.ChosenEngine != "" {
		return i.deps.ChosenEngine, nil
	}
	return config.DetectContainerEngine(func(path string) bool { return i.deps.SocketExists(i.path(path)) },
		func(name string) bool { found, err := i.deps.LookPath(name); return err == nil && found != "" }), nil
}
