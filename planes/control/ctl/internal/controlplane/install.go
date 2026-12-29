package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// Default ports (docs/architecture/network-requirements.md, R2): the API port
// carries the inference API and every inference node connection; the admin port
// the web UI, the control plane API and MCP.
const (
	DefaultAPIHTTPSPort   = 443
	DefaultAdminHTTPSPort = 3443
)

// HealthTimeout is how long the stack may take to report healthy.
const HealthTimeout = 10 * time.Minute

// InstallOptions are one install run's choices; empty certificate files mean
// none. The settings are not here: they are the config file's, which the
// command writes before a new install.
type InstallOptions struct {
	Release        string
	ManifestSHA256 string
	// TLSCertificateFile and TLSPrivateKeyFile name a certificate this
	// machine's own tooling manages (paths on this machine, never PEM content).
	TLSCertificateFile string
	TLSPrivateKeyFile  string
	// OutboundProxy is the forward proxy this run saves, as HTTPS_PROXY and
	// NO_PROXY: nil keeps the settings the generated file already holds. The
	// caller resolves it from the machine's settings (ResolveOutboundProxy),
	// so the proxy an install saves is the one its own downloads took. A
	// value that differs from the saved one, or a first one, is proven by one
	// request through it before anything is written (CheckOutboundProxy).
	OutboundProxy *OutboundProxy
	// OutboundProxyProven says that the caller proved OutboundProxy with
	// CheckOutboundProxy already, because it needed the proxy before the
	// install (to read which release the release server publishes): the
	// install does not make the request a second time.
	OutboundProxyProven bool
}

// Installer installs the control plane, or installs it again over itself.
type Installer struct {
	Layout  Layout
	Machine Machine
	// Stack is the control plane's stack on this machine's container engine,
	// the one way to the engine (internal/engine).
	Stack        engine.Stack
	Distribution Distribution
	// Target is this machine's build target, linux-amd64 by default.
	Target string
	// Addresses answers this machine's addresses, for the address the install
	// prints; nil is MachineAddresses. The running control plane reads them
	// from the machine-address-detector service, never from the installer.
	Addresses func() []string
	// Say prints a progress line; Output receives the engine's own output.
	Say    func(format string, arguments ...any)
	Output io.Writer
	// StackForLayout is the stack for another layout of this machine: the
	// one an update goes back to after moving the data back into the install
	// directory. Nil uses Stack.
	StackForLayout func(Layout) engine.Stack
	// Engine is the container engine the machine records (.env).
	Engine ContainerEngine
	// InJob is true in the update job's container.
	InJob bool
	// Keeper is the systemd unit that keeps the control plane running; the
	// install writes and enables it. nil leaves units alone (the tests).
	Keeper KeeperUnit
	// Labels records the SELinux label rules of the folders containers read;
	// nil records none (the tests).
	Labels ContainerLabels
	// Firewall opens the published ports where the engine does not (Podman
	// with firewalld); nil leaves the firewall as it is.
	Firewall Firewall
	// Dial connects to one address, for the check that the published ports
	// answer; nil is a TCP connection with a short timeout.
	Dial func(ctx context.Context, address string) error
	// SaysOnlyWhatLasts is true when what Say gets is kept and read later: it
	// then leaves out which inference nodes have not moved to a new port yet.
	SaysOnlyWhatLasts bool
}

// BuildTarget is this machine's GOOS-GOARCH.
func BuildTarget() string { return runtime.GOOS + "-" + runtime.GOARCH }

func (i Installer) say(format string, arguments ...any) {
	if i.Say != nil {
		i.Say(format, arguments...)
	}
}

// installed is the installed release's stack definition, the install
// directory's own compose files.
var installed = engine.Release{}

// installKeeper writes and enables the unit that keeps the control plane
// running. Install starts it after it released its lock: started here, it
// would wait for the lock this install holds.
func (i Installer) installKeeper(ctx context.Context) error {
	if i.Keeper == nil {
		return nil
	}
	if err := i.Keeper.Install(ctx, i.Layout, i.containerEngine()); err != nil {
		return Expected("keeper-not-installed", fmt.Sprintf(
			"The control plane runs, but the unit that keeps it running after a reboot (%s) could not be installed (%v). Run sudo onprem-ai-ctl install again; your data is kept.",
			KeeperUnitName, err))
	}
	return nil
}

// nextRelease is the staged release's compose file with the machine's own
// compose.override.yaml when it has one.
func (i Installer) nextRelease() engine.Release {
	files := []string{i.Layout.NextComposeFile()}
	if i.Machine.Exists(i.Layout.OverrideFile()) {
		files = append(files, i.Layout.OverrideFile())
	}
	return engine.Release{Files: files}
}

// lock takes the control plane's lock for command, saying whom it waits for.
// The directories it lives in are created first: a first install has none.
func (i Installer) lock(ctx context.Context, command string) (*Lock, error) {
	waitCtx, cancel := context.WithTimeout(ctx, CommandLockWait)
	defer cancel()
	lock, err := i.Machine.AcquireLock(waitCtx, i.Layout, LockHolder{Command: command, Place: PlaceHere(i.InJob)},
		func(holder LockHolder) {
			i.say("Waiting until %s has finished; %s starts then. Let that command finish: do not stop it.", holder.Describe(time.Now()), command)
		})
	if err != nil {
		holder := i.Machine.ReadLockHolder(i.Layout)
		reason := fmt.Sprintf("%s was still running after %s", holder.Describe(time.Now()), words(CommandLockWait))
		if !errors.Is(err, context.DeadlineExceeded) {
			reason = err.Error()
		}
		return nil, Expected("control-plane-busy", fmt.Sprintf(
			"%s did not run, because %s. Nothing was changed. Let that command finish: stopping it can leave the control plane half updated. If it seems stuck, read what it does with sudo onprem-ai-ctl status. Run sudo %s again when status no longer shows it.",
			command, reason, command))
	}
	return lock, nil
}

// CommandLockWait is how long a command waits for another onprem-ai-ctl
// command on this control plane to finish: longer than an update.
const CommandLockWait = 30 * time.Minute

// containerEngine is the engine the machine records: the installer's own
// when it was given one (a first install), else .env's.
func (i Installer) containerEngine() ContainerEngine {
	if i.Engine.Name != "" {
		return i.Engine
	}
	if environment, err := i.Machine.ReadEnvironment(i.Layout.EnvironmentFile()); err == nil {
		if recorded, wasRecorded, err := RecordedContainerEngine(environment); err == nil && wasRecorded {
			return recorded
		}
	}
	return ContainerEngine{Name: EngineDocker}
}

// EnableEngine enables the engine's socket where this program may (Podman's,
// through systemd, which starts it at every boot from then on), then checks
// the engine (CheckEngine). Only the install takes it; every other command
// only checks.
func EnableEngine(ctx context.Context, stack engine.Stack) error {
	if err := stack.EnableEngine(ctx); err != nil {
		var refusal *engine.CheckError
		if errors.As(err, &refusal) {
			return Expected(refusal.Code, refusal.Message)
		}
		return Expected("container-engine-not-started", fmt.Sprintf("The container engine could not be started (%v). Start it and run the command again.", err))
	}
	return CheckEngine(ctx, stack)
}

// CheckEngine refuses a machine whose container engine cannot run the control
// plane, with what is missing and how to get it. It changes nothing.
func CheckEngine(ctx context.Context, stack engine.Stack) error {
	if err := stack.Check(ctx); err != nil {
		var refusal *engine.CheckError
		if errors.As(err, &refusal) {
			return Expected(refusal.Code, refusal.Message)
		}
		return Expected("container-engine-not-answering", fmt.Sprintf("The container engine does not answer (%v). Check it and run the command again.", err))
	}
	return nil
}

// Install installs the release, or installs the installed release again over
// itself: the data and the secrets stay. Every choice is checked before
// anything is written.
func (i Installer) Install(ctx context.Context, options InstallOptions) (string, error) {
	var move DataMove
	address, err := i.install(ctx, options, &move)
	// The lock of the release before (moveDataFor) stays held until the unit
	// below runs this release's program.
	started := false
	defer func() {
		if left := i.releaseInstallFolderLock(move, started); left != "" {
			i.say("%s was not removed: it holds files this install did not put there. No program of this release reads it.", left)
		}
	}()
	if err != nil {
		return "", err
	}
	// The unit that keeps the control plane running starts once the install
	// released the lock (it takes the lock itself, and finds the stack
	// healthy): from now on the control plane is kept running.
	if i.Keeper != nil {
		if err := i.Keeper.Start(ctx); err != nil {
			return "", Expected("keeper-not-started", fmt.Sprintf(
				"The control plane runs, but the unit that keeps it running (%s) did not start (%v). Read why with journalctl -u %s, then run sudo onprem-ai-ctl start.",
				KeeperUnitName, err, KeeperUnitName))
		}
	}
	started = true
	return address, nil
}

// install is Install up to the start of the unit that keeps the control
// plane running; it holds the lock while it writes. move gets what it moved
// and the lock the move keeps (moveDataFor).
func (i Installer) install(ctx context.Context, options InstallOptions, move *DataMove) (string, error) {
	if err := ValidateRelease(options.Release, options.ManifestSHA256); err != nil {
		return "", err
	}
	if err := i.refuseAnotherRelease(options.Release); err != nil {
		return "", err
	}
	// A release that keeps its data in the data folder takes the machine's
	// data out of the install directory first.
	moved, dataMove, err := i.moveDataFor(ctx, options.Release, "onprem-ai-ctl install")
	if err != nil {
		return "", err
	}
	*move = dataMove
	i = moved
	previous, err := i.Machine.ReadEnvironment(i.Layout.EnvironmentFile())
	if err != nil {
		return "", err
	}
	settings, configFound, err := i.Machine.ReadAdministratorConfig(i.Layout)
	switch {
	case err != nil:
	case configFound && !i.InJob && (len(previous) > 0 || !i.Machine.Exists(i.Layout.ComposeFile())):
		_, err = i.Machine.checkConfigFile(i.Layout, settings)
	default:
		// The update job's container sees no port and no certificate file of
		// the machine, and a machine installed before 5.7.0 has no record of
		// its ports yet.
		err = settings.Check()
	}
	if err != nil {
		return "", ConfigFileRefusal(err)
	}
	inEffect := previous
	if configFound {
		inEffect = settings.OverlayCompose(previous)
	}
	environment, err := i.ports(inEffect)
	if err != nil {
		return "", err
	}
	if err := i.checkCertificateFiles(options); err != nil {
		return "", err
	}
	if err := EnableEngine(ctx, i.Stack); err != nil {
		return "", err
	}
	i.say("Running the control plane on %s", i.Stack.Words())

	// The machine's trusted-certificate-authorities folder exists from the
	// first install on, root's and 0755, so the operator knows where a
	// certificate authority goes; one that exists is left as it is. An empty
	// folder trusts nothing more than the system roots, so creating it before
	// the checks changes nothing the checks read.
	if err := i.ensureTrustedCertificateAuthoritiesDirectory(); err != nil {
		return "", err
	}
	// A proxy this run saves new, or with a value that differs from the saved
	// one, is proven before anything is written: one request to the software
	// release URL through it. The saved value was proven by the run that
	// saved it, and a run that removes the proxy saves nothing to prove.
	if !options.OutboundProxyProven {
		if err := i.CheckOutboundProxy(ctx, options, previous); err != nil {
			return "", err
		}
	}
	i.say("Reading the release manifest of %s", options.Release)
	release, err := i.Distribution.FetchRelease(ctx, options.Release, options.ManifestSHA256)
	if err != nil {
		return "", err
	}
	i.say("Downloading the control plane of %s", release.Name)
	composeFile, err := i.Distribution.ComposeFile(ctx, release)
	if err != nil {
		return "", err
	}
	program, err := i.Distribution.Program(ctx, release, i.target())
	if err != nil {
		return "", err
	}

	// Everything above only read and checked; from here on the install
	// writes, so it holds the control plane's lock.
	lock, err := i.lock(ctx, "onprem-ai-ctl install")
	if err != nil {
		return "", err
	}
	defer lock.Release()

	// The install directory's parent is shared with this machine's inference
	// node (/opt/onprem-ai holds both planes), whose service account passes
	// through it: a parent created here is 0755, and one that exists is left as
	// it is. The install directory itself is 0755, so a person runs the program
	// and signs in without root; the secrets keep their own 0700 and 0400.
	parent := filepath.Dir(i.Layout.Directory)
	if !i.Machine.Exists(parent) {
		if err := i.Machine.Directory(parent, 0o755); err != nil {
			return "", err
		}
	}
	if err := i.Machine.Directory(i.Layout.Directory, 0o755); err != nil {
		return "", err
	}
	// The state directory is read by the update-sidecar, which runs
	// unprivileged: the installed release and the update's status, no secret.
	for _, directory := range []string{i.Layout.StateDirectory(), i.Layout.UpdatesDirectory()} {
		if err := i.Machine.Directory(directory, 0o755); err != nil {
			return "", err
		}
	}
	// A machine installed before 5.7.0 gets its generated files from the
	// files of that release first; those stay for the previous release.
	if _, err := i.Machine.AdoptLegacyFiles(i.Layout); err != nil {
		return "", err
	}
	i.say("Preparing the secrets (existing ones are kept)")
	created, err := i.Machine.EnsureSecrets(i.Layout, true)
	if err != nil {
		return "", err
	}
	for _, name := range created {
		i.say("    created %s", name)
	}
	if generated, err := i.Machine.EnsureSettings(i.Layout); err != nil {
		return "", err
	} else if generated {
		i.say("    created settings.env")
	}
	if generated, err := i.Machine.EnsureMachineIdentity(i.Layout); err != nil {
		return "", err
	} else if generated {
		i.say("    created machine.env")
	}
	if err := i.writeCertificateFiles(options); err != nil {
		return "", err
	}
	if written, err := i.Machine.EnsureEnvironmentPlaceholder(i.Layout); err != nil {
		return "", err
	} else if written {
		i.say("    created .env (a notice only: settings belong in %s)", i.Layout.AdministratorConfigFile())
	}
	if written, err := i.Machine.EnsureOverrideNotice(i.Layout); err != nil {
		return "", err
	} else if written {
		i.say("    created compose.override.yaml (a notice only: settings belong elsewhere)")
	}
	environment.KeepMachineValues(previous)
	if len(previous) > 0 {
		// The ports in effect: the config file moves them below, which keeps
		// the port inference nodes use now open.
		environment.APIHTTPSPort = portOr(previous["API_HTTPS_PORT"], DefaultAPIHTTPSPort)
		environment.AdminHTTPSPort = portOr(previous["ADMIN_HTTPS_PORT"], DefaultAdminHTTPSPort)
	} else {
		// No inference node knows a port of a new control plane, so the port of
		// the config file moves none and keeps no port before it open.
		environment.NodeConnectHTTPSPort = portOr(inEffect["NODE_CONNECT_HTTPS_PORT"], 0)
	}
	generated := GeneratedSettings{Before: environment, After: environment}
	// The run's proxy choice replaces the saved one; a run that passed no
	// flag gives nil and keeps it, which KeepMachineValues carried over.
	if options.OutboundProxy != nil {
		environment.HTTPSProxy = options.OutboundProxy.HTTPSProxySetting()
		environment.NoProxy = options.OutboundProxy.NoProxy()
	}
	environment.ContainerEngine = i.containerEngine()
	environment.TrustedCertificateAuthoritiesDirectory = i.Layout.TrustedCertificateAuthoritiesDirectory()
	if err := i.Machine.ensureMachineTrustStoreAbsentDirectory(i.Layout); err != nil {
		return "", err
	}
	store := i.Machine.MachineTrustStore()
	environment.MachineTrustStoreDirectory, environment.MachineTrustStoreFile = machineTrustStoreEnvironment(store)
	if store.Found {
		i.say("The control plane trusts this machine's trust store %s, beside the folder %s.", store.Path(), i.Layout.TrustedCertificateAuthoritiesDirectory())
	}
	if err := i.Machine.WriteFile(i.Layout.EnvironmentFile(), environment.Render(), 0o600); err != nil {
		return "", err
	}
	// The administrator's config file, when it exists, is the machine's
	// settings: the generated files are written from it. The command writes
	// it for a new install before it calls the installer
	// (cmd/onprem-ai-ctl, newInstallSettings). The update job's container
	// cannot write the administrator's folder.
	if !i.InJob {
		if written, err := i.Machine.WriteConfigHelpFile(i.Layout); err != nil {
			return "", err
		} else if written {
			i.say("Wrote %s: every setting with its explanation and an example", i.Layout.AdministratorConfigHelpFile())
		}
	}
	if i.Machine.Exists(i.Layout.AdministratorConfigFile()) {
		if generated, err = i.Machine.GenerateFromAdministratorConfig(i.Layout, !i.InJob, i.say); err != nil {
			return "", ConfigFileRefusal(err)
		}
		for _, note := range generated.Settings.Notes() {
			i.say("%s: %s.", generated.Settings.Path, note)
		}
	} else if err := i.Machine.SyncLegacyFiles(i.Layout); err != nil {
		return "", err
	}

	if err := i.Machine.PrepareInstalledReleaseDirectory(i.Layout); err != nil {
		return "", err
	}
	if err := i.Machine.PrepareSettingsRequestDirectories(i.Layout); err != nil {
		return "", err
	}
	if err := i.labelForContainers(ctx); err != nil {
		return "", err
	}

	if err := i.checkEngineProxy(ctx, release); err != nil {
		return "", err
	}

	// The release's images are downloaded with its compose file staged as
	// compose.next.yaml, before it becomes the installed one: a download that
	// fails leaves the installed compose file and its record as they were, so
	// the machine never records a release whose images it does not have.
	if err := i.Machine.WriteFile(i.Layout.NextComposeFile(), composeFile, 0o644); err != nil {
		return "", err
	}
	next := i.nextRelease()
	if err := i.Stack.Validate(ctx, next); err != nil {
		return "", errors.Join(Unexpected("release-does-not-fit", fmt.Sprintf(
			"The control plane of %s does not fit this machine's settings (%v). The installed release was not changed. Report this message.", release.Name, err)),
			removeIfPresent(i.Machine.path(i.Layout.NextComposeFile())))
	}
	if err := i.registryCertificates("install", i.say).Sync(ctx, next); err != nil {
		return "", errors.Join(err, removeIfPresent(i.Machine.path(i.Layout.NextComposeFile())))
	}
	i.say("Downloading the images of %s", release.Name)
	if err := i.Stack.PullImages(ctx, next, i.Output); err != nil {
		// The failed download is diagnosed only now: the
		// engine's own answer is classified and the two proxy settings the
		// download could have taken are read, so a working install pays
		// nothing for the diagnosis. The installed release stays as it was.
		return "", errors.Join(i.imagesNotDownloaded(ctx, release, err, "install"),
			removeIfPresent(i.Machine.path(i.Layout.NextComposeFile())))
	}
	current, err := i.Machine.ReadFile(i.Layout.ComposeFile())
	switch {
	case errors.Is(err, fs.ErrNotExist) || (err == nil && !bytes.Equal(current, composeFile)):
		// A first install, or a release file that changed: the pair switches
		// in one step, the one before kept as the previous pair.
		if err := i.Machine.SwitchRelease(i.Layout, composeFile, i.releaseRecord(release)); err != nil {
			return "", err
		}
	case err != nil:
		return "", fmt.Errorf("could not read %s: %w", i.Layout.ComposeFile(), err)
	default:
		if err := removeIfPresent(i.Machine.path(i.Layout.NextComposeFile())); err != nil {
			return "", fmt.Errorf("could not remove %s: %w", i.Layout.NextComposeFile(), err)
		}
	}
	if options.TLSCertificateFile != "" {
		if err := i.checkCertificate(ctx, options.TLSCertificateFile, options.TLSPrivateKeyFile); err != nil {
			return "", err
		}
	}
	i.say("Starting the control plane (this waits until every service is healthy)")
	if err := i.Stack.StartAndWaitHealthy(ctx, installed, nil, HealthTimeout, i.Output); err != nil {
		return "", notHealthyFailure(fmt.Sprintf(
			"The control plane did not become healthy within %s (%v). A service's log is '%s'. Run the install again once it is fixed; your data is kept.",
			HealthTimeout, err, i.Stack.ServiceLogHint("<service>")), err)
	}
	if err := i.OpenPublishedPorts(ctx, i.Firewall, generated.After.PublishedPorts()); err != nil {
		return "", err
	}
	if err := i.followPorts(ctx, generated); err != nil {
		return "", err
	}
	i.CheckPublishedPorts(ctx, generated.After.PublishedPorts())
	if err := i.placeProgram(program); err != nil {
		return "", err
	}
	i.placeLinks()
	// The record again, also when the compose file was the same: a machine
	// whose record was lost gets it back with the repair.
	if err := i.recordRelease(release); err != nil {
		return "", err
	}
	// An install is also a start: an operator's stop is over, and the unit
	// keeps the control plane running from now on, also after a reboot.
	if err := i.Machine.RemoveOperatorStop(i.Layout); err != nil {
		return "", err
	}
	if err := i.installKeeper(ctx); err != nil {
		return "", err
	}
	return i.addressToOpen(settings.AdminAddress(), generated.After.AdminHTTPSPort), nil
}

// CheckOutboundProxy proves the forward proxy this run would save with a new
// value, or the first one, before anything is written. The
// one request is the request the install itself makes next, the release
// manifest's, through the new proxy with the run's exceptions applied, and
// with the operator's own certificate authorities from the
// machine's trusted-certificate-authorities folder trusted the way every
// control plane container trusts them, in addition to the machine's system
// roots. A proxy that fails the request stops the install with
// the reason and the next step, and nothing is changed and nothing is saved;
// a destination the proxy does not carry (a plain HTTP mirror, one the
// exceptions list names) is not checked at all.
func (i Installer) CheckOutboundProxy(ctx context.Context, options InstallOptions, previous map[string]string) error {
	proxy := options.OutboundProxy
	if proxy == nil || !proxy.InUse() || proxy.HTTPSProxySetting() == previous["HTTPS_PROXY"] {
		return nil
	}
	target, err := url.Parse(i.Distribution.url(releaseManifestKey(options.Release)))
	if err != nil {
		return fmt.Errorf("could not build the release manifest's address: %w", err)
	}
	if !proxy.carries(target) {
		// A plain HTTP mirror, or a destination the new exceptions list
		// names: the install's own request to it never takes the proxy, so
		// there is nothing to prove.
		return nil
	}
	i.say("Testing the forward proxy %s with one request to %s", RedactProxySetting(proxy.HTTPSProxySetting()), target.Host)
	folder := i.Layout.TrustedCertificateAuthoritiesDirectory()
	return proxy.Check(ctx, target, TrustPool(i.Machine.Path(folder), i.say), folder)
}

// ensureTrustedCertificateAuthoritiesDirectory creates the machine's
// trusted-certificate-authorities folder, root's and 0755, when it does not
// exist. One that exists is the operator's and is left as it is: the shared
// reader refuses it when others may write it.
func (i Installer) ensureTrustedCertificateAuthoritiesDirectory() error {
	folder := i.Layout.TrustedCertificateAuthoritiesDirectory()
	if folder == "" || i.Machine.Exists(folder) {
		return nil
	}
	if err := i.Machine.Directory(folder, 0o755); err != nil {
		return err
	}
	if err := i.Machine.chown(folder, 0); err != nil {
		return err
	}
	i.say("    created %s for your own certificate authorities", folder)
	return nil
}

// registryCertificates writes the machine's certificate authorities into the
// engine's certs.d for this run (registry_certificates.go).
func (i Installer) registryCertificates(run string, say func(format string, arguments ...any)) registryCertificates {
	return registryCertificates{
		Machine: i.Machine, Layout: i.Layout, Stack: i.Stack, Engine: i.containerEngine(), Run: run, Say: say,
	}
}

// addressToOpen is the web UI's address, which the install prints: the
// address the config file names, else this machine's own.
func (i Installer) addressToOpen(admin string, port int) string {
	if admin != "" {
		return adminURL(admin, port)
	}
	addresses := i.Addresses
	if addresses == nil {
		addresses = MachineAddresses
	}
	return adminURL(AddressToOpen(addresses()), port)
}

// refuseAnotherRelease refuses to install a release over a control plane, or over
// the kept data of one, that another release wrote. Installing it would replace
// that release without the database update and the automatic return to the
// previous release that an update gives; an older release on a database a newer
// one updated can misread records it does not know. So the refusal names the two
// ways that work, and no other: the update the release server names, or a fresh
// start.
func (i Installer) refuseAnotherRelease(release string) error {
	installed, err := InstalledRelease(i.Machine, i.Layout)
	if err != nil {
		return err
	}
	if installed.Release == "" || installed.Release == release {
		return nil
	}
	return Expected("another-release-installed", fmt.Sprintf(
		"The control plane data on this machine was written by release %s, so this program of release %s does not install over it, and nothing was changed. "+
			"To keep the data: put release %s back with curl -fsSL https://get.onprem.ai/control-plane | sh -s -- --release %s, "+
			"then update it from the Updates page or with onprem-ai-ctl update, which takes the steps the release server names. "+
			"To start again with no data: onprem-ai-ctl uninstall --remove-data, then the same one-line installer; "+
			"this deletes all of the control plane's data (accounts, inference nodes, deployments, history and its root certificate).",
		installed.Release, release, installed.Release, installed.Release))
}

func (i Installer) target() string {
	if i.Target != "" {
		return i.Target
	}
	return BuildTarget()
}

// ports are the two ports in effect, each its default when it is not set; they
// must differ, because each carries its own site.
func (i Installer) ports(inEffect map[string]string) (ComposeEnvironment, error) {
	port := func(name string, fallback int) (int, error) {
		value := inEffect[name]
		if value == "" {
			return fallback, nil
		}
		port, err := strconv.Atoi(value)
		if err != nil || port < 1 || port > 65535 {
			return 0, Expected("port-invalid", fmt.Sprintf(
				"%s names the port %q, which is not a number from 1 to 65535. Nothing was changed. "+
					"Set %s in %s and run the install again. %s.",
				i.Layout.EnvironmentFile(), value, name, i.Layout.AdministratorConfigFile(), NewConfigFileHoldsEverySetting))
		}
		return port, nil
	}
	api, err := port("API_HTTPS_PORT", DefaultAPIHTTPSPort)
	if err != nil {
		return ComposeEnvironment{}, err
	}
	admin, err := port("ADMIN_HTTPS_PORT", DefaultAdminHTTPSPort)
	if err != nil {
		return ComposeEnvironment{}, err
	}
	if api == admin {
		return ComposeEnvironment{}, Expected("ports-equal", fmt.Sprintf(
			"API_HTTPS_PORT and ADMIN_HTTPS_PORT are both %d; they must be two ports, "+
				"because each port carries its own site. Nothing was changed. Set two ports in %s. %s.",
			api, i.Layout.AdministratorConfigFile(), NewConfigFileHoldsEverySetting))
	}
	return ComposeEnvironment{
		InstallDirectory:   i.Layout.Directory,
		DataDirectory:      i.Layout.Home(),
		SoftwareReleaseURL: strings.TrimRight(i.Distribution.BaseURL, "/"),
		APIHTTPSPort:       api,
		AdminHTTPSPort:     admin,
	}, nil
}

// checkCertificateFiles refuses certificate files that cannot be the pair.
func (i Installer) checkCertificateFiles(options InstallOptions) error {
	_, err := readCertificateFiles(options.TLSCertificateFile, options.TLSPrivateKeyFile)
	return err
}

// writeCertificateFiles copies the certificate files into tls/ (every install
// does, so it hands over a renewed certificate). A run that names no files
// leaves what is in it.
func (i Installer) writeCertificateFiles(options InstallOptions) error {
	if err := i.Machine.ensureTLSDirectory(i.Layout); err != nil {
		return err
	}
	files, err := readCertificateFiles(options.TLSCertificateFile, options.TLSPrivateKeyFile)
	if err != nil || files == nil {
		return err
	}
	i.say("Copying the certificate from %s and %s", options.TLSCertificateFile, options.TLSPrivateKeyFile)
	_, err = i.Machine.replaceCertificateFiles(i.Layout, files)
	return err
}

// checkCertificate has the control plane check the certificate before the stack
// serves anything: one it refuses stops the install with the reason, so the
// stack never starts on its built-in certificate in place of the one named.
func (i Installer) checkCertificate(ctx context.Context, certificateFile, privateKeyFile string) error {
	i.say("Checking the certificate")
	if err := i.Stack.StartAndWaitHealthy(ctx, installed, []string{"postgres"}, HealthTimeout, i.Output); err != nil {
		failure := Expected("database-not-started", fmt.Sprintf("The control plane's database did not start (%v). Run the install again once it is fixed; your data is kept.", err))
		failure.Diagnostics = notHealthyDiagnostics(err)
		return failure
	}
	if _, err := i.Stack.RunOnce(ctx, installed, "init", nil, i.Output); err != nil {
		return Unexpected("database-not-prepared", fmt.Sprintf("Preparing the control plane's database failed (%v). Run the install again; if it fails the same way, report this message. Your data is kept.", err))
	}
	// The check compares the certificate with this machine's addresses, which
	// the machine-address-detector service detects and writes.
	if err := i.Stack.StartAndWaitHealthy(ctx, installed, []string{"machine-address-detector"}, HealthTimeout, i.Output); err != nil {
		failure := Expected("machine-addresses-not-detected", fmt.Sprintf(
			"The control plane could not detect this machine's network addresses, which it compares the certificate with (%v). "+
				"Its log is '%s'. Run the install again once it is fixed; your data is kept.",
			err, i.Stack.ServiceLogHint("machine-address-detector")))
		failure.Diagnostics = notHealthyDiagnostics(err)
		return failure
	}
	answer, err := i.Stack.RunOnce(ctx, installed, "edge-certificate-writer",
		[]string{"python", "-m", "control_plane.edge_certificate_writer", "check-provisioned"}, nil)
	if err != nil {
		return Expected("certificate-refused", fmt.Sprintf(
			"The control plane cannot use the certificate in %s with the key in %s (%v). Fix the files, then run the command again.",
			certificateFile, privateKeyFile, err))
	}
	i.say("    %s", engine.LastLines(answer, 1))
	return nil
}

// placeProgram puts this release's onprem-ai-ctl into the install directory,
// staged and renamed into place, keeping the one it replaces for a rollback.
// A running program replacing its own file is safe: the running copy keeps its
// open file.
func (i Installer) placeProgram(program []byte) error {
	if err := i.Machine.Directory(i.Layout.ProgramDirectory(), 0o755); err != nil {
		return err
	}
	if current, err := i.Machine.ReadFile(i.Layout.Program()); err == nil && !bytes.Equal(current, program) {
		if err := i.Machine.WriteFile(i.Layout.PreviousProgram(), current, 0o755); err != nil {
			return err
		}
	}
	return i.Machine.WriteFile(i.Layout.Program(), program, 0o755)
}

// placeLinks links the program where the operator's shell finds it. A link that
// is not this installation's is left alone, with the reason; where none can be
// placed, the program runs from the install directory.
func (i Installer) placeLinks() {
	for _, link := range PathLinks[runtime.GOOS] {
		if err := i.Machine.PlaceLink(link, i.Layout.Program(), i.Layout.Directory); err != nil {
			i.say("    %v; run %s instead", err, i.Layout.Program())
		}
	}
}

func (i Installer) releaseRecord(release Release) ReleaseRecord {
	return ReleaseRecord{
		Release: release.Name, ManifestSHA256: release.ManifestSHA256, ProgramTarget: i.target(),
		OnDemandImages: release.Manifest.OnDemandImages(),
	}
}

func (i Installer) recordRelease(release Release) error {
	content, err := json.MarshalIndent(i.releaseRecord(release), "", "  ")
	if err != nil {
		return err
	}
	return i.Machine.WriteFile(i.Layout.ReleaseFile(), append(content, '\n'), 0o644)
}

// PlaceLink points link at target, replacing a link into owned (this
// installation's tree) and leaving anything else alone with the reason.
func (m Machine) PlaceLink(link, target, owned string) error {
	full := m.path(link)
	if existing, err := os.Readlink(full); err == nil {
		if !strings.HasPrefix(existing, owned+"/") {
			return fmt.Errorf("left %s alone: it points to %s, which is not this installation's", link, existing)
		}
		if err := os.Remove(full); err != nil {
			return fmt.Errorf("could not replace %s: %w", link, err)
		}
	} else if _, statErr := os.Lstat(full); statErr == nil {
		return fmt.Errorf("left %s alone: it is a file, not this installation's link", link)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return fmt.Errorf("could not create %s for the command link: %w", filepath.Dir(link), err)
	}
	if err := os.Symlink(target, full); err != nil {
		return fmt.Errorf("could not link %s to %s: %w", link, target, err)
	}
	return nil
}

// ProgramTarget is the build target of the onprem-ai-ctl this machine runs.
func (i Installer) ProgramTarget() string { return i.target() }
