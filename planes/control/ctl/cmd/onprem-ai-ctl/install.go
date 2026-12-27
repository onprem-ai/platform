package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/version"
)

const installUsage = `Usage: onprem-ai-ctl install [--container-engine docker|podman]
                           [--release-manifest-sha256 DIGEST]

  Install the control plane on this machine, as root. It runs in Docker or
  Podman, as one release, from the install directory
  (/opt/onprem-ai/control-plane; /Users/Shared/onprem-ai/control-plane on
  macOS). The install downloads the release and checks every file against the
  release manifest. The first time, it creates the secrets, the config file
  and the control plane's root certificate. It starts the control plane and
  waits until every service is healthy. It places this program in the install
  directory, linked as /usr/local/bin/onprem-ai-ctl, and prints the address to
  open.

  The release: this program installs itself, and only itself. It takes no
  release. The release is chosen in the one-line installer, which downloads
  that release's own program and runs it:
    curl -fsSL https://get.onprem.ai/control-plane | sh -s -- --release X.Y.Z
  On a machine where the control plane is installed, or where an uninstall
  kept its data, the install puts the same release back and starts it: the
  data, the secrets and the settings stay. It refuses data that a release of
  another version wrote, and it never changes the release: update from the
  Updates page or with onprem-ai-ctl update, which takes the steps the release
  server names, keeps the data and goes back one step when the new release
  fails; or run onprem-ai-ctl uninstall --remove-data and then the one-line
  installer, which starts again with no data.

  Settings: the config file /etc/onprem-ai/control-plane/config.env is the
  only source of the control plane's settings (the ports, the outbound proxy,
  the software release URL, the certificate files, the sign-in settings). No
  setting is an option of this command. A new install on a machine without
  the file writes it: it takes each setting that the environment names, as a
  variable with the setting's own name. With the one-line installer, write
  the variables before sh:
    curl -fsSL https://get.onprem.ai/control-plane | CONTROL_PLANE_PORT=8443 sh
  On an installed machine the file is the settings, and a variable changes
  nothing: edit the file and run sudo onprem-ai-ctl apply. config-help.env in
  the same folder lists every setting with its explanation and an example.
  A new outbound proxy (HTTPS_PROXY) is tested before the install continues:
  one request to the software release URL through it. A proxy that fails the
  request stops the install with the reason.

  The control plane listens on two ports of this machine: INFERENCE_PORT (443)
  for inference nodes and inference API clients, and CONTROL_PLANE_PORT (3443)
  for the admin UI, the API and MCP. Each port is the port other machines
  dial: a router or firewall in front of this machine must forward it
  unchanged, to the same port number.

  It installs no inference node: install one with the command from the control
  plane's Servers page, Add Inference Node, or on this machine together with
  the control plane with the one-line installer of both
  (curl -fsSL https://get.onprem.ai/platform | sh).

Options:
  --container-engine docker|podman
      The container engine the control plane runs on, chosen at the first
      install and kept by every later one. Default: Podman when its socket
      (/run/podman/podman.sock, from systemctl enable --now podman.socket) is
      here and Docker's daemon does not run; Docker otherwise. Podman is driven
      by the docker command line and its compose plugin, which the machine needs.

  --release-manifest-sha256 DIGEST
      The SHA-256 of the release manifest, as the one-line installer passes it.
      The install checks the manifest against it and stops when they differ.
      When left out, the install checks the digest published beside the manifest.

  The install checks the config file and every option before it writes
  anything else: a refused value changes nothing.
`

// installScriptOptionPrefix starts the name of each variable in which the
// one-line installer (release/install.sh) hands one of its own options over to
// "install --print-settings-from-environment". These variables are the
// script's hand-over, not settings: nothing else reads them, and no config
// file takes them.
const installScriptOptionPrefix = "INSTALL_SCRIPT_OPTION_"

// installScriptSettingsFromOptions names the variable in which "install
// --print-settings-from-environment" tells the install which of the settings
// it printed came from an option of the one-line installer, as
// NAME:--option pairs separated by commas. It is part of the same hand-over,
// not a setting. The install needs it on a machine where the config file
// exists: a variable changes nothing there, but an option that differs from
// the file is refused, because the script acts on its options too (it gives
// the gateway address to the inference node of the same machine).
const installScriptSettingsFromOptions = "INSTALL_SCRIPT_SETTINGS_FROM_OPTIONS"

// newInstallSettingsLocation says where a setting goes, in every refusal that
// names a setting.
const newInstallSettingsLocation = "as a variable before sh at a new install, or as a line in /etc/onprem-ai/control-plane/config.env"

func runInstallCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) (code int) {
	flags := flag.NewFlagSet("onprem-ai-ctl install", flag.ContinueOnError)
	manifestSHA256 := flags.String("release-manifest-sha256", "", "")
	containerEngine := flags.String("container-engine", "", "")
	printSettingsFromEnvironment := flags.Bool("print-settings-from-environment", false, "")
	if refuseRemovedFlags("install", args, installRemovedFlags, stderr) {
		_, _ = fmt.Fprint(stderr, "\n"+installUsage)
		return 2
	}
	if code, proceed := parseFlags(flags, args, installUsage, stdout, stderr); !proceed {
		return code
	}
	// The settings the environment names, as lines of the config file: the
	// one-line installer asks for them before it becomes root (root's
	// environment does not hold them) and hands them back to the install.
	getenv := environment.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	lookup := func(name string) (string, bool) {
		value := getenv(name)
		return value, value != ""
	}
	fromEnvironment := controlplane.SettingsFromEnvironment(lookup)
	if *printSettingsFromEnvironment {
		settings, options, err := withInstallScriptOptions(fromEnvironment, getenv)
		if err != nil {
			return machineResult(err, "onprem-ai-ctl install", environment, stderr)
		}
		for _, name := range controlplane.SortedNames(settings) {
			_, _ = fmt.Fprintf(stdout, "%s=%s\n", name, settings[name])
		}
		if len(options) > 0 {
			pairs := []string{}
			for _, name := range controlplane.SortedNames(options) {
				pairs = append(pairs, name+":"+options[name])
			}
			_, _ = fmt.Fprintf(stdout, "%s=%s\n", installScriptSettingsFromOptions, strings.Join(pairs, ","))
		}
		return 0
	}
	if !requireMachine(environment, "install", stderr) {
		return 1
	}
	if *containerEngine != "" {
		engine, err := controlplane.ParseContainerEngine(*containerEngine)
		if err != nil {
			return machineResult(err, "onprem-ai-ctl install", environment, stderr)
		}
		recorded, err := environment.machine.machine.ReadEnvironment(environment.machine.layout.EnvironmentFile())
		if err != nil {
			return machineResult(err, "onprem-ai-ctl install", environment, stderr)
		}
		if installed, wasRecorded, _ := controlplane.RecordedContainerEngine(recorded); wasRecorded && installed.Name != engine.Name {
			return machineResult(controlplane.Expected("container-engine-installed-already", fmt.Sprintf(
				"This control plane runs on %s, so --container-engine %s is not applied and nothing was changed. "+
					"Run the install again without the option to keep %s.", installed.Words(), engine.Name, installed.Words())),
				"onprem-ai-ctl install", environment, stderr)
		}
		environment.machine.engine = engine
	}
	machine, layout := environment.machine.machine, environment.machine.layout
	// The settings in effect, as the generated file holds them.
	inEffect, err := machine.ReadEnvironment(layout.EnvironmentFile())
	if err != nil {
		return machineResult(err, "onprem-ai-ctl install", environment, stderr)
	}
	// A new install on a machine without the config file writes it first,
	// from the settings the environment names. From here on the file is the
	// machine's settings, as on every later run. An install that fails removes
	// the file it wrote, so the next run writes it again from its own
	// variables.
	notWritten := false
	switch {
	case machine.Exists(layout.AdministratorConfigFile()), !machine.IsNewInstall(layout):
		notWritten = true
	default:
		if err := controlplane.RefuseTwoProxyVariables(lookup); err != nil {
			return machineResult(err, "onprem-ai-ctl install", environment, stderr)
		}
		active, err := newInstallSettings(fromEnvironment, environment.machine.distribution)
		if err != nil {
			return machineResult(err, "onprem-ai-ctl install", environment, stderr)
		}
		if err := machine.WriteNewAdministratorConfigFile(layout, active); err != nil {
			return machineResult(err, "onprem-ai-ctl install", environment, stderr)
		}
		defer func() {
			// The file goes only while the machine is still a new install:
			// once a release is recorded, the next run writes no file, so
			// this one is the only home of the settings.
			if code == 0 || !machine.IsNewInstall(layout) {
				return
			}
			if err := machine.RemoveAdministratorConfigFile(layout); err != nil {
				_, _ = fmt.Fprintf(stderr, "Warning: the config file %s of this install could not be removed (%v). Remove it before you run the install again.\n", layout.AdministratorConfigFile(), err)
			}
		}()
		_, _ = fmt.Fprintf(stdout, "==> Wrote the config file %s", layout.AdministratorConfigFile())
		if names := controlplane.SortedNames(active); len(names) > 0 {
			_, _ = fmt.Fprintf(stdout, " with %s", strings.Join(names, ", "))
		}
		_, _ = fmt.Fprintf(stdout, ": edit it and run sudo onprem-ai-ctl apply to change a setting\n")
	}
	// The administrator's config file, when it exists, is the machine's
	// settings: the install reads them from it. A machine without the file
	// (installed before the file existed) keeps the settings in effect.
	settings, settingsFound, err := machine.ReadAdministratorConfig(layout)
	if err != nil {
		return machineResult(controlplane.ConfigFileRefusal(err), "onprem-ai-ctl install", environment, stderr)
	}
	if notWritten {
		// An option of the one-line installer that gives another value than
		// the config file is refused. A variable changes nothing, and the
		// install says which ones it did not use.
		fromOptions := map[string]string{}
		if settingsFound {
			for pair := range strings.SplitSeq(getenv(installScriptSettingsFromOptions), ",") {
				if name, option, isPair := strings.Cut(pair, ":"); isPair {
					fromOptions[name] = option
				}
			}
		}
		unused := []string{}
		for _, name := range controlplane.SortedNames(fromEnvironment) {
			option, fromOption := fromOptions[name]
			if !fromOption {
				if !settingsFound || !settings.Holds(name, fromEnvironment[name]) {
					unused = append(unused, name)
				}
				continue
			}
			if err := settings.RefuseDifferingOption(option, fromEnvironment[name], name); err != nil {
				return machineResult(err, "onprem-ai-ctl install", environment, stderr)
			}
		}
		if len(unused) > 0 {
			_, _ = fmt.Fprintf(stdout, "==> The variables %s were not written to %s: only a new install writes that file. To change a setting, edit the file and run sudo onprem-ai-ctl apply.\n",
				strings.Join(unused, ", "), layout.AdministratorConfigFile())
		}
	}
	previous := inEffect
	options := controlplane.InstallOptions{ManifestSHA256: *manifestSHA256}
	// Running the install again downloads from where the machine was
	// installed from (a mirror stays the mirror).
	softwareReleaseURL := controlplane.CurrentDistributionBaseURL(inEffect["DISTRIBUTION_BASE_URL"])
	if softwareReleaseURL == "" {
		softwareReleaseURL = environment.machine.distribution
	}
	if settingsFound {
		for _, warning := range settings.Warnings {
			_, _ = fmt.Fprintf(stdout, "==> Warning: %s: %s\n", settings.Path, warning)
		}
		// The file is checked whole before anything is written.
		if err := settings.ApplyToCompose(&controlplane.ComposeEnvironment{}, controlplane.DefaultDistributionBaseURL); err != nil {
			return machineResult(controlplane.ConfigFileRefusal(err), "onprem-ai-ctl install", environment, stderr)
		}
		previous = settings.OverlayCompose(inEffect)
		softwareReleaseURL = controlplane.DefaultDistributionBaseURL
		if value, set := settings.Value("DISTRIBUTION_BASE_URL"); set && value != "" {
			softwareReleaseURL = value
		}
		options.TLSCertificateFile, _ = settings.Value("TLS_CERTIFICATE_FILE")
		options.TLSPrivateKeyFile, _ = settings.Value("TLS_PRIVATE_KEY_FILE")
		options.GatewayAddress, options.AdminAddress = addressesOf(settings)
	}
	// The proxy of this run is the config file's, or on a machine without
	// the file the one in effect. It is validated before anything runs, it
	// carries this run's own downloads, and the install proves it with one
	// request when it differs from the one in effect.
	proxySource := layout.EnvironmentFile()
	if settingsFound {
		proxySource = settings.Path
	}
	outboundProxy, err := controlplane.ResolveOutboundProxy(previous, proxySource)
	if err != nil {
		return machineResult(err, "onprem-ai-ctl install", environment, stderr)
	}
	options.OutboundProxy = outboundProxy
	savedIn := ""
	if !notWritten {
		savedIn = layout.AdministratorConfigFile()
	}
	_, _ = fmt.Fprintf(stdout, "==> %s\n", outboundProxy.Describe(proxySource, savedIn))
	if !outboundProxy.InUse() && previous["HTTP_PROXY"] != "" {
		_, _ = fmt.Fprintf(stdout, "==> Warning: HTTP_PROXY is set and HTTPS_PROXY is not. The control plane connects with HTTPS, "+
			"so its connections do not go through that proxy. If they must, set HTTPS_PROXY too.\n")
	}
	installer := newInstaller(environment, softwareReleaseURL, outboundProxy, stdout)
	installed, err := controlplane.InstalledRelease(machine, layout)
	if err != nil {
		return machineResult(err, "onprem-ai-ctl install", environment, stderr)
	}
	if installed.Release == "" {
		// A new machine: the release server's published manifests say which
		// of this program's two release names is installed. The requests go
		// through the proxy, so a new proxy is proven first.
		if err := installer.CheckOutboundProxy(ctx, controlplane.InstallOptions{Release: programVersion, OutboundProxy: options.OutboundProxy}, inEffect); err != nil {
			return machineResult(err, "onprem-ai-ctl install", environment, stderr)
		}
		options.OutboundProxyProven = true
	}
	options.Release, err = releaseToInstall(ctx, installer.Distribution, installed, *manifestSHA256)
	if err != nil {
		return machineResult(err, "onprem-ai-ctl install", environment, stderr)
	}
	if options.ManifestSHA256 == "" && installed.Release == options.Release {
		options.ManifestSHA256 = installed.ManifestSHA256
	}
	address, err := installer.Install(ctx, options)
	if code := machineResult(err, "onprem-ai-ctl install", environment, stderr); code != 0 {
		return code
	}
	_, _ = fmt.Fprintf(stdout, "==> The control plane %s is running. Open %s to create the first administrator. "+
		"Your browser warns about the certificate until you install the control plane's root certificate "+
		"(Configuration → Security → Certificates, Download Root CA).\n", options.Release, address)
	return 0
}

// addressesOf are the two addresses of the config file, as InstallOptions
// takes them. The file is the settings, so a port it does not name is the
// default. The gateway address is the inference port alone: the address other
// machines use reaches the control plane's first start as the settings
// API_GATEWAY_PUBLIC_BASE_URL and CONTROL_PLANE_ADDRESS themselves. The admin
// address is the control plane port, with the host the install prints at its
// end when the file names the address other machines reach this machine at
// (CONTROL_PLANE_ADDRESS); without it, or with a value that is not one host,
// the install prints this machine's own address.
func addressesOf(settings controlplane.AdministratorConfig) (gateway, admin string) {
	port := func(name string, fallback int) string {
		if value, _ := settings.Value(name); value != "" {
			return value
		}
		return strconv.Itoa(fallback)
	}
	gateway = ":" + port("INFERENCE_PORT", controlplane.DefaultInferencePort)
	admin = ":" + port("CONTROL_PLANE_PORT", controlplane.DefaultControlPlanePort)
	if host, _ := settings.Value("CONTROL_PLANE_ADDRESS"); host != "" {
		named := net.JoinHostPort(host, strings.TrimPrefix(admin, ":"))
		if parsed, err := controlplane.ParseAdminAddress(named); err == nil && parsed != nil && parsed.Host != "" {
			admin = named
		}
	}
	return gateway, admin
}

func newInstaller(environment controlPlaneEnvironmentValues, softwareReleaseURL string, outboundProxy *controlplane.OutboundProxy, stdout io.Writer) controlplane.Installer {
	return controlplane.Installer{
		Layout:  environment.machine.layout,
		Machine: environment.machine.machine,
		Stack:   environment.machine.stackOn(false),
		StackForLayout: func(layout controlplane.Layout) engine.Stack {
			return environment.machine.stackFor(layout, false)
		},
		Engine:       environment.machine.engine,
		Keeper:       environment.machine.keeper(),
		Firewall:     controlplane.FirewallCommand{},
		Dial:         environment.machine.dial,
		Distribution: controlplane.Distribution{BaseURL: softwareReleaseURL, Client: environment.httpClient(outboundProxy)},
		Target:       environment.machine.target,
		Addresses:    environment.machine.addresses,
		Say:          func(format string, arguments ...any) { _, _ = fmt.Fprintf(stdout, "==> "+format+"\n", arguments...) },
		Output:       stdout,
	}
}

const joinTokenUsage = `Usage: onprem-ai-ctl join-token

  Make a join token for an inference node on this same machine, as root, and
  print it as the two lines onprem-ai-node install --join-token-file reads. The
  token is a credential: write it into a file only root reads, for example

    sudo sh -c 'umask 077; onprem-ai-ctl join-token > /root/join-token'
    sudo onprem-ai-node install --join-token-file /root/join-token --control-plane-gateway-address 127.0.0.1

  The token works once, within 15 minutes; the control plane's audit log
  records it. onprem-ai-node deletes the file once it read it. The one-line
  installer does all of this when it installs both on one machine. For an
  inference node on another machine, use Servers, Add Inference Node instead.
`

func runJoinTokenCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl join-token", flag.ContinueOnError)
	if code, proceed := parseFlags(flags, args, joinTokenUsage, stdout, stderr); !proceed {
		return code
	}
	if !requireMachine(environment, "join-token", stderr) {
		return 1
	}
	token, err := controlplane.JoinToken(ctx, environment.machine.stackOn(false))
	if code := machineResult(err, "onprem-ai-ctl join-token", environment, stderr); code != 0 {
		return code
	}
	return machineResult(controlplane.WriteJoinToken(stdout, token), "onprem-ai-ctl join-token", environment, stderr)
}

// newInstallSettings are the lines of a new install's config file: the
// settings the environment names. They are checked here, so a value that
// cannot be applied is refused as the variable it came from, before it
// becomes a line of the file. softwareReleaseURL is this program's own
// software release URL: when it is not the default and the environment names
// none, it becomes a line too, so later runs and updates download from the
// same place.
func newInstallSettings(fromEnvironment map[string]string, softwareReleaseURL string) (map[string]string, error) {
	if _, err := controlplane.NewOutboundProxy(fromEnvironment["HTTPS_PROXY"], fromEnvironment["NO_PROXY"], "The variable HTTPS_PROXY",
		[]string{"Run the one-line installer again with HTTPS_PROXY=http://<host>:<port> before sh"}); err != nil {
		return nil, err
	}
	active := map[string]string{}
	for name, value := range fromEnvironment {
		active[name] = value
	}
	if base := strings.TrimRight(softwareReleaseURL, "/"); active["DISTRIBUTION_BASE_URL"] == "" && base != "" && base != controlplane.DefaultDistributionBaseURL {
		active["DISTRIBUTION_BASE_URL"] = base
	}
	file, err := controlplane.ParseAdministratorConfig("the variables of this install", string(controlplane.AdministratorConfigFileContent(active)))
	if err == nil {
		err = file.ApplyToCompose(&controlplane.ComposeEnvironment{}, controlplane.DefaultDistributionBaseURL)
	}
	var mistakes *controlplane.ConfigFileError
	if errors.As(err, &mistakes) {
		cause := []string{}
		for _, mistake := range mistakes.Mistakes {
			// The line numbers are the ones of a file that is not written.
			cause = append(cause, lineNumberPrefix.ReplaceAllString(mistake, ""))
		}
		return nil, controlplane.ExpectedLayout("install-settings-invalid", controlplane.OperatorMessage{
			What:  "The settings of this install cannot be applied.",
			Cause: append(cause, "Nothing was changed."),
			Fix:   []string{"Run the one-line installer again with the corrected variables before sh"},
		})
	}
	if err != nil {
		return nil, err
	}
	return active, nil
}

// lineNumberPrefix starts each mistake of a config file.
var lineNumberPrefix = regexp.MustCompile(`^line [0-9]+: `)

// withInstallScriptOptions are the settings the environment names together
// with the settings that the one-line installer's own options give, and for
// each setting an option gave, that option. The script hands each option over
// in a variable (installScriptOptionPrefix and the option's name), and this is
// the one place that turns an option into its setting. An option that implies
// a default gives that value too (a gateway address without a port is port
// 443). A setting that a variable and an option name with two values is
// refused, because nothing says which one is meant.
func withInstallScriptOptions(fromEnvironment map[string]string, getenv func(string) string) (settings, options map[string]string, err error) {
	fromOptions := map[string]string{}
	options = map[string]string{}
	handedOver := func(flagName string) string {
		return strings.TrimSpace(getenv(installScriptOptionPrefix + strings.ToUpper(strings.ReplaceAll(flagName, "-", "_"))))
	}
	give := func(name, value, flagName string) {
		if value != "" {
			fromOptions[name], options[name] = value, "--"+flagName
		}
	}
	give("DISTRIBUTION_BASE_URL", strings.TrimRight(handedOver("software-release-url"), "/"), "software-release-url")
	give("TLS_CERTIFICATE_FILE", handedOver("tls-certificate-file"), "tls-certificate-file")
	give("TLS_PRIVATE_KEY_FILE", handedOver("tls-private-key-file"), "tls-private-key-file")
	// HOST[:PORT] names the address other machines use and the port; :PORT
	// names only the port, and they keep this machine's own address.
	gateway, err := controlplane.ParseGatewayAddress(handedOver("control-plane-gateway-address"))
	if err != nil {
		return nil, nil, err
	}
	if gateway != nil {
		if gateway.Host != "" {
			give("API_GATEWAY_PUBLIC_BASE_URL", gateway.PublicBaseURL(), "control-plane-gateway-address")
			give("CONTROL_PLANE_ADDRESS", gateway.Host, "control-plane-gateway-address")
		}
		give("INFERENCE_PORT", strconv.Itoa(gateway.Port), "control-plane-gateway-address")
	}
	admin, err := controlplane.ParseAdminAddress(handedOver("control-plane-admin-address"))
	if err != nil {
		return nil, nil, err
	}
	if admin != nil {
		give("CONTROL_PLANE_PORT", strconv.Itoa(admin.Port), "control-plane-admin-address")
	}
	settings = map[string]string{}
	for name, value := range fromEnvironment {
		settings[name] = value
	}
	for _, name := range controlplane.SortedNames(fromOptions) {
		value := fromOptions[name]
		if fromVariable, both := fromEnvironment[name]; both && strings.TrimRight(fromVariable, "/") != strings.TrimRight(value, "/") {
			return nil, nil, controlplane.ExpectedLayout("install-option-differs-from-variable", controlplane.OperatorMessage{
				What:  fmt.Sprintf("The option %s and the variable %s name two values for one setting.", options[name], name),
				Cause: []string{"The option of the one-line installer and the variable differ.", "Nothing was changed."},
				Fix:   []string{fmt.Sprintf("Run the one-line installer again with only the variable %s before sh", name)},
			})
		}
		settings[name] = value
	}
	return settings, options, nil
}

// programVersion is the version this program belongs to, and the name of its
// stable release: it installs only releases of it; the tests replace it.
var programVersion = version.StableReleaseVersion

// programCandidateVersion is the release candidate this program was built as,
// empty in a build that is not a release candidate; the tests replace it.
var programCandidateVersion = version.ReleaseCandidateVersion

// versionNumberOf is a release's version number, without its candidate suffix
// (5.8.0 for 5.8.0-rc.2).
func versionNumberOf(release string) string {
	number, _, _ := strings.Cut(release, "-")
	return number
}
