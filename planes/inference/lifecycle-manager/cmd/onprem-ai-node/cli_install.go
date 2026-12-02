// The operator-facing `onprem-ai-node install` command: the first install of an
// inference node, run by the one-line bootstrap after it has placed a
// digest-verified copy of this binary. The release mechanics (download by
// digest, install beside any existing version, the current symlink,
// rollback) are the updater's, the same executor the
// desired-state consumer drive (the operator-surface rule: one
// implementation). What is only here is what an installed node cannot do
// for itself: the service account and the directories it owns, the
// programs that run as root, the configuration file, the service
// definitions, loading the service, and the health gate that rolls a failed
// first start back to a kept previous version. Every write into a directory
// the service account owns (the join, the download, the unpack, the switch)
// runs as the service account (service_account_steps.go), so nothing is
// handed over afterwards (docs/architecture/inference-node-file-layout.md). Expected failures print their operator wording and exit 1;
// defects return through the wrapper and generate the error report.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/terminalcolor"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/rootprograms"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

const installUsage = "Usage: onprem-ai-node install --control-plane-gateway-address HOST[:PORT][,HOST[:PORT]...] --control-plane-root-certificate-sha256 HEX --join-token TOKEN\n" +
	"           [--release X.Y.Z[-rc.N] [--release-manifest-sha256 DIGEST]] [--software-release-url URL]\n" +
	"           [--outbound-proxy-url URL] [--outbound-proxy-exceptions LIST] [--if-installed restart|reinstall|reset] [--yes]\n" +
	"       onprem-ai-node install --control-plane-gateway-address HOST[:PORT][,HOST[:PORT]...] --join-token-file PATH [...]\n" +
	"  A run over a node that already joined a control plane needs no join token.\n" +
	"  Over an installed node it asks what to do; --if-installed answers without asking."

// installRemovedFlags are the flags install no longer takes.
var installRemovedFlags = joinRemovedFlags.with(removedFlags{
	"base-url":        replacedBySoftwareRelease,
	"version":         replacedByRelease,
	"v":               replacedByRelease,
	"manifest-sha256": replacedByReleaseManifest,
	"https-proxy":     replacedByOutboundProxy,
	"no-proxy":        replacedByProxyExceptions,
	"takeover":        replacedByIfInstalledAgain,
	"action":          replacedByIfInstalled,
})

// The help texts of the flags install, update and connect share.
const (
	releaseUsage               = "the exact release to install, X.Y.Z or X.Y.Z-rc.N; without it, the latest stable release"
	releaseManifestSHA256Usage = "the SHA-256 of that release's manifest. The manifest is checked against it, " +
		"and the command stops when it differs; without it, the digest published beside the manifest is used"
	softwareReleaseURLUsage = "where this inference node's software and its release manifests come from (a mirror); " +
		"kept in the configuration file for later updates. License checks, model weights and Docker images do not use it " +
		"(default https://get.onprem.ai)"
	gatewayAddressUsage = "the control plane's gateway addresses that this inference node dials, one per control-plane machine, " +
		"comma-separated: HOST[:PORT][,HOST[:PORT]...], port 443 when none is given, an IPv6 address in brackets. " +
		"Before joining, every address is checked against the root certificate the command pins: an address of " +
		"another control plane stops the command before anything changes, and an address that cannot be reached " +
		"is kept with a warning. The join goes through the first address that passes, and all of them are " +
		"written to the configuration file as BOOTSTRAP_CONTROL_PLANE_ADDRESSES"
)

// installSeams are the effects the install command's tests replace: the
// layout (a temporary root instead of the real one), the command runner,
// the HTTP client the health gate probes with, the clock, and the root
// check. Production leaves every field nil and gets the real thing.
type installSeams struct {
	layout   *installer.Layout
	fsRoot   string
	runner   installer.Runner
	http     *http.Client
	sleep    func(context.Context, time.Duration) error
	isRoot   func() bool
	stdout   io.Writer
	stderr   io.Writer
	executor func(baseURL, installRoot, cacheDirectory string) *updater.Executor
	// serviceAccount runs the steps that write as the service account; nil
	// is the layout's real account.
	serviceAccount installer.ServiceAccount
	// lookPath finds a command on the machine's PATH; nil is exec.LookPath.
	lookPath func(string) (string, error)
	// interactive and stdin are the terminal the installer asks on when it
	// finds an installed node; nil is the process's own.
	interactive func() bool
	stdin       io.Reader
	// resetDocker and hostname are what a reset of an installed node uses
	// (the reset's own seams); nil is the real Docker daemon and hostname.
	resetDocker func() (uninstallDocker, error)
	hostname    func() string
}

func runInstallCommand(settings config.Settings, args []string) int {
	return runInstallCommandWith(settings, args, installSeams{})
}

func runInstallCommandWith(settings config.Settings, args []string, seams installSeams) int {
	return runCLICommand("onprem-ai-node install", func() (int, error) {
		return installCommand(settings, args, seams)
	})
}

func installCommand(settings config.Settings, args []string, seams installSeams) (int, error) {
	stdout, stderr := seams.stdout, seams.stderr
	if stdout == nil {
		colored := terminalcolor.Wrap(os.Stdout)
		if writer, ok := colored.(*terminalcolor.Writer); ok {
			defer func() { _ = writer.Flush() }()
		}
		stdout = colored
	}
	if stderr == nil {
		colored := terminalcolor.Wrap(os.Stderr)
		if writer, ok := colored.(*terminalcolor.Writer); ok {
			defer func() { _ = writer.Flush() }()
		}
		stderr = colored
	}
	flags := flag.NewFlagSet("onprem-ai-node install", flag.ContinueOnError)
	flags.SetOutput(stderr)
	versionFlag := flags.String("release", "", releaseUsage)
	manifestShaFlag := flags.String("release-manifest-sha256", "", releaseManifestSHA256Usage)
	baseURLFlag := flags.String("software-release-url", "", softwareReleaseURLUsage)
	controlPlaneFlag := flags.String("control-plane-gateway-address", "", gatewayAddressUsage)
	actionFlag := flags.String("if-installed", "", "what to do when an inference node is already installed here, without asking: "+
		"restart (restart the service, change nothing else), "+
		"reinstall (install the release again over the installed one, keeping its data), or "+
		"reset (remove everything onprem-ai-node remove-data removes, then install again as the same inference node)")
	yesFlag := flags.Bool("yes", false, "confirm without asking (--if-installed reset asks for the machine's name)")
	containerEngineFlag := flags.String("container-engine", "", "the container engine this inference node runs its containers on, "+
		"docker or podman, chosen at the first install and kept by every later one. Default: Podman when its socket "+
		"(/run/podman/podman.sock) is here and Docker's is not, Docker otherwise")
	httpsProxyFlag := flags.String("outbound-proxy-url", "", "the forward proxy for every outbound connection of this inference node: "+
		"http://[USER:PASSWORD@]HOST:PORT. Docker image pulls do not use it (Docker has its own proxy settings). "+
		"Written to the configuration file as HTTPS_PROXY")
	noProxyFlag := flags.String("outbound-proxy-exceptions", "", "the destinations reached without the proxy, comma-separated: "+
		"host names, .domain suffixes, IP addresses, CIDR ranges. Written to the configuration file as NO_PROXY")
	join := registerJoinFlags(flags)
	if refuseRemovedFlags("install", args, installRemovedFlags, stderr) {
		_, _ = fmt.Fprintln(stderr, installUsage)
		return 2, nil
	}
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		_, _ = fmt.Fprintln(stderr, installUsage)
		return 2, nil //nolint:nilerr // the usage error is reported to the operator and the exit code carries it
	}
	credentials, err := join.credentials()
	if errors.Is(err, errJoinUsage) {
		_, _ = fmt.Fprintln(stderr, "Error: --join-token-file replaces --join-token and --control-plane-root-certificate-sha256; pass one or the other.")
		_, _ = fmt.Fprintln(stderr, installUsage)
		return 2, nil
	}
	if err != nil {
		return installFailureExit(stderr, err)
	}

	isRoot := seams.isRoot
	if isRoot == nil {
		isRoot = func() bool { return os.Geteuid() == 0 }
	}
	baseURL := settings.DistributionBaseURL
	if *baseURLFlag != "" {
		baseURL = *baseURLFlag
	}
	// The proxy the operator passed is validated before anything happens and
	// used for this install's own downloads and its join; it is written to
	// the configuration file with the rest. A flag not passed keeps what the
	// configuration file already says.
	forwardProxy := installer.ForwardProxy{HTTPSProxy: strings.TrimSpace(*httpsProxyFlag), NoProxy: strings.TrimSpace(*noProxyFlag)}
	outboundProxy := settings.OutboundProxy
	if forwardProxy.HTTPSProxy != "" || forwardProxy.NoProxy != "" {
		httpsProxy, noProxy := forwardProxy.HTTPSProxy, forwardProxy.NoProxy
		if httpsProxy == "" {
			httpsProxy = settings.OutboundProxy.HTTPSProxySetting()
		}
		if noProxy == "" {
			noProxy = settings.OutboundProxy.NoProxy()
		}
		outboundProxy, err = config.NewOutboundProxy(httpsProxy, noProxy)
		if err != nil {
			return installFailureExit(stderr, &installer.Failure{Code: "https-proxy-invalid", Expected: true,
				Message: strings.Replace(err.Error(), "HTTPS_PROXY in this inference node's configuration file", "--outbound-proxy-url", 1)})
		}
	}
	flagAction, actionOK := parseExistingNodeAction(*actionFlag)
	if !actionOK && strings.TrimSpace(*actionFlag) == "update" {
		_, _ = fmt.Fprintln(stderr, "Error: --if-installed update is removed: an inference node is updated only from its control plane (Updates page). "+
			"To install it again, use --if-installed reinstall. Nothing was changed.")
		return 2, nil
	}
	if !actionOK {
		_, _ = fmt.Fprintf(stderr, "Error: --if-installed %q is not one of restart, reinstall, reset.\n", *actionFlag)
		_, _ = fmt.Fprintln(stderr, installUsage)
		return 2, nil
	}
	if !isRoot() {
		_, _ = fmt.Fprintf(stderr, "Error: this installer writes the system directories and the service definition, so it must run as root: sudo onprem-ai-node install, or the one-line form, which asks for sudo itself: curl -fsSL https://get.onprem.ai/node | sh\n")
		return 1, nil
	}

	layout, err := installLayout(seams)
	if err != nil {
		return installFailureExit(stderr, err)
	}
	runner := seams.runner
	if runner == nil {
		runner = installer.OSRunner{}
	}
	chosenEngine := config.ContainerEngine("")
	if *containerEngineFlag != "" {
		engine, err := config.ResolveContainerEngine(func(string) string { return *containerEngineFlag })
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "Error: --container-engine %s\n", strings.TrimPrefix(err.Error(), "CONTAINER_ENGINE "))
			return 2, nil
		}
		chosenEngine = engine
	}
	install, err := installer.New(layout, installer.Dependencies{
		Runner:         runner,
		HTTP:           seams.http,
		Say:            func(format string, args ...any) { _, _ = fmt.Fprintf(stdout, "==> "+format+"\n", args...) },
		Sleep:          seams.sleep,
		FSRoot:         seams.fsRoot,
		ServiceAccount: seams.serviceAccount,
		LookPath:       seams.lookPath,
		ChosenEngine:   chosenEngine,
	})
	if err != nil {
		return 1, err
	}
	ctx := context.Background()
	target := updater.RuntimeTarget()
	controlPlaneAddresses, err := parseControlPlaneFlag(*controlPlaneFlag)
	if err != nil {
		return installFailureExit(stderr, err)
	}
	options := installer.Options{
		ControlPlaneAddresses: controlPlaneAddresses,
		Arguments:             strings.Join(args, " "),
		BaseURL:               baseURL,
		Target:                target,
	}
	install.RunHeader(ctx, stdout, redactedOptions(options), settings.Version)
	if err := install.LinuxPreflight(ctx); err != nil {
		return installFailureExit(stderr, err)
	}
	// The two machine kinds the layout cannot work on — Docker installed as
	// a snap, and image-based systems whose own image updates undo /opt and
	// /etc — are refused here, before the join, the service account and any
	// download, so a refused machine is left exactly as it was found
	// (docs/architecture/inference-node-file-layout.md, L6 and L8).
	if err := install.RefuseUnsupportedSystem(ctx); err != nil {
		return installFailureExit(stderr, err)
	}
	// What this machine's own settings cost the node is said here, with the
	// checks, and never refuses the install.
	install.WarnAboutMachineSettings()

	// The join comes before anything is downloaded: a mistyped or expired
	// join token fails in seconds, and a slow download can never outlast
	// the token's 15 minutes. A node that already joined (a re-run over an
	// installed node) needs no token.
	dataDirectory := filepath.Join(seams.fsRoot, layout.DataDirectory)
	joined, err := hasNodeCertificate(dataDirectory)
	if err != nil {
		return 1, err
	}
	switch {
	case joined && credentials != nil:
		// The kept identity belongs to a control plane: the one this command's
		// token pins (a re-run, which needs no token), or another one, whose
		// root this command does not pin. The second is refused before anything
		// is installed: the node would come up trusting a control plane that
		// is not this command's and fail to connect forever after a SUCCESS.
		if err := refuseIdentityOfAnotherControlPlane(dataDirectory, credentials.pinnedRootFingerprint); err != nil {
			return installFailureExit(stderr, err)
		}
		_, _ = fmt.Fprintln(stdout, "==> This machine already joined a control plane, so the join token was not used. "+
			"To join another control plane, run onprem-ai-node connect with a new join token.")
	case !joined && credentials == nil:
		return installFailureExit(stderr, notJoinedFailure("the install"))
	case !joined:
		// Every address is checked against the pinned root before anything
		// is installed: an address of another control plane stops the
		// install here.
		joinAddress, err := controlPlaneAddressesCheck{
			addresses:             options.ControlPlaneAddresses,
			pinnedRootFingerprint: credentials.pinnedRootFingerprint,
			proxy:                 outboundProxy,
			nothingChanged:        "Nothing was installed.",
			stdout:                stdout,
			stderr:                stderr,
		}.joinAddress(ctx)
		if err != nil {
			return installFailureExit(stderr, err)
		}
		// The service account and the directories it owns come before the
		// join: the join writes the node's identity and database as that
		// account, into its data directory.
		if err := prepareServiceAccount(ctx, install); err != nil {
			return installFailureExit(stderr, err)
		}
		if _, err := joinAsServiceAccount(ctx, install, joinStepInput{
			ControlPlaneAddress:   joinAddress,
			JoinToken:             credentials.joinToken,
			PinnedRootFingerprint: credentials.pinnedRootFingerprint,
			DataDirectory:         dataDirectory,
			DatabasePath:          filepath.Join(dataDirectory, "inference-node.sqlite"),
			HTTPSProxy:            outboundProxy.HTTPSProxySetting(),
			NoProxy:               outboundProxy.NoProxy(),
		}, stdout, stderr); err != nil {
			return installFailureExit(stderr, err)
		}
	}

	newExecutor := seams.executor
	if newExecutor == nil {
		newExecutor = func(baseURL, installRoot, cacheDirectory string) *updater.Executor {
			return &updater.Executor{
				OutboundProxy:       outboundProxy,
				DistributionBaseURL: baseURL,
				InstallRoot:         installRoot,
				CacheDirectory:      cacheDirectory,
				Target:              target,
				Progress:            func(stage, detail string) { _, _ = fmt.Fprintf(stdout, "==> %s: %s\n", stage, detail) },
			}
		}
	}
	// The download goes into the cache directory the node itself uses, so
	// the first update after this install finds the release already cached.
	executor := newExecutor(baseURL, filepath.Join(seams.fsRoot, layout.InstallRoot), filepath.Join(seams.fsRoot, layout.CacheDirectory))
	releases := releaseSteps{install: install, executor: executor, stdout: stdout, stderr: stderr}

	release, pin, err := resolveRelease(ctx, executor, *versionFlag, *manifestShaFlag, stdout)
	if err != nil {
		return installFailureExit(stderr, err)
	}
	previous, err := install.PreviousVersion()
	if err != nil {
		return 1, err
	}
	// A run over an installed node does not reinstall over it: it says what
	// is installed and whether a newer release exists, and the operator
	// chooses update, restart, reinstall, or reset (--if-installed answers
	// without asking; reinstall installs over the node as it is).
	if !previous.IsZero() {
		existing := existingNode{
			installed: previous,
			latest:    release,
			healthy:   install.NodeIsHealthy(ctx, install.ConfiguredHealthEndpoint()),
		}
		describeExistingNode(stdout, layout, existing)
		// One reader for the menu and the reset's confirmation, so the
		// menu's buffering never swallows the confirmation's line.
		input := seams.stdin
		if input == nil {
			input = os.Stdin
		}
		existingSeams := existingNodeSeams{interactive: seams.interactive, stdin: bufio.NewReader(input)}
		action, ok := decideExistingNodeAction(stdout, stderr, flagAction, existing, existingSeams)
		if !ok {
			return 1, nil
		}
		switch action {
		case existingNodeQuit:
			_, _ = fmt.Fprintln(stdout, "Nothing was changed.")
			return 0, nil
		case existingNodeRestart:
			return restartExistingNode(ctx, install, layout, stdout, stderr)
		case existingNodeReset:
			if code := resetExistingNode(settings, seams, existingSeams, *yesFlag); code != 0 {
				return code, nil
			}
			_, _ = fmt.Fprintf(stdout, "==> Installing %s again over the reset inference node\n", release.Exact())
		case existingNodeReinstall:
			_, _ = fmt.Fprintf(stdout, "==> Installing %s again over the installed inference node %s; its data stays\n", release.Exact(), previous.Exact())
		}
	} else if flagAction != "" {
		_, _ = fmt.Fprintf(stdout, "==> --if-installed %s was not needed: no inference node is installed here yet, so this is a first install.\n", flagAction)
	}

	_, _ = fmt.Fprintf(stdout, "==> Fetching the release manifest for %s\n", release.Exact())
	manifest, err := executor.FetchManifest(ctx, pin)
	if err != nil {
		return installFailureExit(stderr, err)
	}
	if err := prepareServiceAccount(ctx, install); err != nil {
		return installFailureExit(stderr, err)
	}
	// The model weights label comes before the release download: on a machine
	// whose container runtime enforces SELinux on containers the rule must be
	// in place, a machine without the tool that records it stops here with
	// the package to install named, and a machine whose runtime enforces
	// nothing changes nothing (docs/architecture/inference-node-file-layout.md, L6).
	if err := labelContainerReadDirectories(ctx, install, layout.DataDirectory, "the install"); err != nil {
		return installFailureExit(stderr, err)
	}
	_, _ = fmt.Fprintf(stdout, "==> Installing version %s beside any existing versions\n", release.Exact())
	if err := releases.installRelease(ctx, pin); err != nil {
		return installFailureExit(stderr, err)
	}
	if _, err := install.WriteConfiguration(options.ControlPlaneAddresses, baseURL, forwardProxy); err != nil {
		return 1, err
	}
	// The operator's own certificate authorities go into the machine's one
	// folder beside the configuration file; an existing folder stays as it is.
	if err := install.EnsureTrustedCertificateAuthoritiesDirectory(); err != nil {
		return installFailureExit(stderr, err)
	}
	// The service definitions write the machine identity helper into the
	// root program directory, so they come before the root programs, whose
	// installation labels that directory (installRootPrograms).
	if err := install.WriteServiceDefinitions(); err != nil {
		return installFailureExit(stderr, err)
	}
	// The node works without a kept journal; what it costs is in the
	// warning, and the install goes on.
	if err := install.KeepJournalAcrossRestarts(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "Warning: %v. The inference node's error report after a restart of this machine "+
			"cannot name its cause from the kernel's lines until the journal is kept on disk.\n", err)
	}
	// An install over a 4.x node removes the container admission control's
	// earlier service (docker-admission-control) before the new one starts, so
	// only one holds the machine's Docker socket.
	if err := install.RemoveRetiredAdmissionControl(ctx); err != nil {
		return installFailureExit(stderr, err)
	}
	rootSet, err := installRootPrograms(ctx, install, executor, manifest)
	if err != nil {
		return installFailureExit(stderr, err)
	}

	healthy, code, err := switchAndVerify(ctx, releaseSwitch{
		install:  install,
		releases: releases,
		layout:   layout,
		release:  release,
		previous: previous,
		start:    install.StartService,
		action:   "installation",
		stdout:   stdout,
		stderr:   stderr,
	})
	if !healthy {
		return code, err
	}
	// The services that run as root started onto the release's units; what
	// an earlier install left under names this release no longer has goes now,
	// and root's record names the release and its set.
	if err := finishRootPrograms(ctx, install, release, rootSet); err != nil {
		return installFailureExit(stderr, err)
	}
	if err := install.PlacePathLink(); err != nil {
		// The node is installed and healthy; a missing command link costs
		// only the short spelling, so it is said and the install stands.
		_, _ = fmt.Fprintf(stderr, "Warning: %v. Run the inference node commands as %s.\n", err, filepath.Join(layout.CurrentLink(), installer.ProgramName))
	}
	endpoint := install.ConfiguredHealthEndpoint()
	_, _ = fmt.Fprintln(stdout, "==> Waiting for the inference node to connect to the control plane")
	readiness := install.WaitControlPlaneConnection(ctx, endpoint, 15)
	install.SuccessSummary(stdout, release, previous, target, readiness, options.ControlPlaneAddresses)
	return 0, nil
}

// redactedOptions is the run header's copy of the options: the command line
// it prints never carries a join token.
func redactedOptions(options installer.Options) installer.Options {
	words := strings.Fields(options.Arguments)
	for index := range words {
		// The proxy address may carry its sign-in: the run header shows it
		// redacted.
		if index > 0 && words[index-1] == "--outbound-proxy-url" {
			words[index] = outboundproxy.RedactSetting(words[index])
		}
		if value, found := strings.CutPrefix(words[index], "--outbound-proxy-url="); found && value != "" {
			words[index] = "--outbound-proxy-url=" + outboundproxy.RedactSetting(value)
		}
		if index > 0 && words[index-1] == "--join-token" {
			words[index] = "<join token>"
		}
		if value, found := strings.CutPrefix(words[index], "--join-token="); found && value != "" {
			words[index] = "--join-token=<join token>"
		}
	}
	options.Arguments = strings.Join(words, " ")
	return options
}

func installLayout(seams installSeams) (installer.Layout, error) {
	if seams.layout != nil {
		return *seams.layout, nil
	}
	return installer.LayoutFor(runtime.GOOS)
}

// prepareServiceAccount creates the service account (or completes it) and
// the empty top directories it owns; both are no-ops on a machine that has
// them. The root update path's directories come here too, because they are
// created the same way: each one is given to its owner while still empty.
func prepareServiceAccount(ctx context.Context, install *installer.Installer) error {
	if err := install.EnsureServiceAccount(ctx); err != nil {
		return err
	}
	if err := install.EnsureServiceDirectories(ctx); err != nil {
		return err
	}
	return install.EnsureRootProgramDirectories(ctx)
}

// installRootPrograms installs the programs of this release that run as root
// (the container admission control and the root updater) into the directory only root may
// write. The bytes come from the release archive in the update cache, verified
// against the manifest's digest in this process: the cache belongs to the
// service account, so root trusts nothing there it did not verify itself. A
// release without them (macOS) installs none.
func installRootPrograms(ctx context.Context, install *installer.Installer, executor *updater.Executor, manifest *updater.ReleaseManifest) (installer.RootSet, error) {
	if install.Layout().LibexecDirectory == "" {
		return installer.RootSet{}, nil
	}
	set, err := rootprograms.ReleaseSet(rootProgramsDependencies(install), executor, manifest, manifest.Release)
	if err != nil {
		return installer.RootSet{}, err
	}
	for _, name := range set.Programs {
		body, found, err := executor.VerifiedFileFromRelease(manifest, "inference-node", name)
		if err != nil {
			return installer.RootSet{}, err
		}
		if !found {
			return installer.RootSet{}, fmt.Errorf("release %s names %s as a program that runs as root, but its build for %s "+
				"carries no such file; the release is broken, and a newer one fixes it", manifest.Release.Exact(), name,
				updater.RuntimeTarget())
		}
		if err := install.InstallRootProgram(name, body); err != nil {
			return installer.RootSet{}, err
		}
	}
	return set, install.RestoreRootProgramLabels(ctx)
}

// rootProgramsDependencies are the root updater's dependencies for a command run
// as root that installs the same programs: the same layout and filesystem root
// as the installer.
func rootProgramsDependencies(install *installer.Installer) rootprograms.Dependencies {
	return rootprograms.Dependencies{Layout: install.Layout(), FSRoot: install.FSRoot(), Runner: install.Runner()}
}

// finishRootPrograms removes what the earlier install put on this machine as
// root and the release no longer has, and records the release with its set in
// root's record, as the root updater does at the end of an update from the
// control plane.
func finishRootPrograms(ctx context.Context, install *installer.Installer, release version.ReleaseVersion, set installer.RootSet) error {
	if install.Layout().LibexecDirectory == "" {
		return nil
	}
	return rootprograms.FinishLocalInstall(ctx, rootProgramsDependencies(install), release, set)
}

// installFailureExit prints an expected failure's operator wording and
// exits 1 without a report; a defect returns to the wrapper for the report.
func installFailureExit(stderr io.Writer, err error) (int, error) {
	var failure *installer.Failure
	if errors.As(err, &failure) {
		if failure.Expected {
			_, _ = fmt.Fprintln(stderr, "Error: "+failure.Message)
			return 1, nil
		}
		_, _ = fmt.Fprintln(stderr, "Error: "+failure.Message)
		_, _ = fmt.Fprintln(stderr, "This is a defect, not something to fix on this machine; an error report is generated with the output above.")
		return 1, err
	}
	if updateFailure, ok := asUpdateFailure(err); ok && updateFailure.Retryable {
		_, _ = fmt.Fprintln(stderr, "Error: "+updateFailure.Message)
		return 1, nil
	}
	return 1, err
}

// labelContainerReadDirectories gives each of installer.ContainerReadDirectories the
// label containers may read, creating it for the service account first, on a
// machine whose container runtime enforces SELinux on containers; elsewhere
// it changes nothing (docs/architecture/inference-node-file-layout.md, L6).
// The install runs it, and so does every removal of the node's data, which
// empties the data directory: a directory the node makes again later under it
// takes the data directory's own label, which no container may read. rerun
// names the command the operator runs again once a missing tool is installed.
func labelContainerReadDirectories(ctx context.Context, install *installer.Installer, dataDirectory, rerun string) error {
	weightsDirectory := modelweights.DefaultDirectory(dataDirectory)
	for _, directory := range installer.ContainerReadDirectories(dataDirectory) {
		// The model weights hold terabytes and are walked only when their rule
		// is new; the other directories are small and are relabelled whole.
		if err := install.LabelCachedFileSetDirectory(ctx, directory, directory != weightsDirectory, rerun); err != nil {
			return err
		}
	}
	return nil
}

// asUpdateFailure is the classified-failure seam: expected failures carry
// their operator wording and no report; anything else returns through the
// wrapper and generates one.
func asUpdateFailure(err error) (*updater.Failure, bool) {
	var failure *updater.Failure
	if errors.As(err, &failure) {
		return failure, true
	}
	return nil, false
}
