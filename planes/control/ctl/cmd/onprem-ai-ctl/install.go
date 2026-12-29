package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/version"
)

const installUsage = `Usage: onprem-ai-ctl install [options]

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
  only source of this machine's settings. A new install writes it, with the
  options below as its lines. A file that exists is read and never changed by
  an install: an option that differs from it is refused. For an unattended
  install, write the file first, then install without options. To change a
  setting later, edit the file and run sudo onprem-ai-ctl config apply.
  config-help.env in the same folder explains every setting.

  Outbound proxy: a new install takes HTTPS_PROXY, HTTP_PROXY, NO_PROXY and
  ALL_PROXY from the environment and saves them in the config file. It tests
  the proxy with one request before it changes anything.

Options for the addresses and ports of this machine:
  An address is a host name or an IP address, without https:// and without a
  port. A router or firewall in front of this machine must forward each port
  to the same port number.
  --api-address HOST
      The address that API clients use. Default: this machine's own addresses,
      which are detected.
  --api-https-port PORT
      The port for API clients, and for inference nodes when they have no port
      of their own. Default: 443
  --api-tls-mode https-only|allow-http
      allow-http opens a second port, on which the API answers over plain HTTP,
      for API clients that cannot use HTTPS. API keys, prompts and answers then
      cross the network without encryption. HTTPS stays on. Default: https-only
  --api-http-port PORT
      The port for plain HTTP. It opens only with --api-tls-mode allow-http.
      Default: 80
  --node-connect-address HOST
      The address that inference nodes connect to. Default: this machine's
      own address, which is detected.
  --node-connect-https-port PORT
      The port that inference nodes connect to. Default: the API port
  --admin-address HOST
      The address of the web UI, the control plane API and MCP, in every link
      the platform makes. Default: the API address, or this machine's own.
  --admin-https-port PORT
      The port of the web UI, the control plane API and MCP. Default: 3443

Options for your own TLS certificate:
  --tls-certificate-file PATH
      The certificate with its chain, in PEM format. Default: a certificate
      that the control plane makes itself.
  --tls-private-key-file PATH
      The private key of that certificate, in PEM format.

Other options:
  --software-release-url URL
      The server that releases and updates are downloaded from.
      Default: https://get.onprem.ai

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
  anything else: a refused value changes nothing. It installs no inference
  node: use the command from the control plane's Servers page, Add Inference
  Node, or install both on this machine with
  curl -fsSL https://get.onprem.ai/platform | sh
`

// installSettingOptions are the options of install that become a line of the
// config file, each with its setting.
var installSettingOptions = []struct{ option, setting string }{
	{"api-address", "API_ADDRESS"},
	{"api-https-port", "API_HTTPS_PORT"},
	{"api-tls-mode", "API_TLS_MODE"},
	{"api-http-port", "API_HTTP_PORT"},
	{"node-connect-address", "NODE_CONNECT_ADDRESS"},
	{"node-connect-https-port", "NODE_CONNECT_HTTPS_PORT"},
	{"admin-address", "ADMIN_ADDRESS"},
	{"admin-https-port", "ADMIN_HTTPS_PORT"},
	{"tls-certificate-file", "TLS_CERTIFICATE_FILE"},
	{"tls-private-key-file", "TLS_PRIVATE_KEY_FILE"},
	{"software-release-url", "SOFTWARE_RELEASE_URL"},
}

// handOverOfAnEarlierInstaller are the variables in which a one-line installer
// of a release before 5.10.9 hands its options over. A saved copy of it would
// lose the options with this program, so the install refuses it. It sets every
// one of them at each run, empty when the option was not given.
var handOverOfAnEarlierInstaller = []string{
	"INSTALL_SCRIPT_OPTION_CONTROL_PLANE_GATEWAY_ADDRESS", "INSTALL_SCRIPT_OPTION_CONTROL_PLANE_ADMIN_ADDRESS",
	"INSTALL_SCRIPT_OPTION_TLS_CERTIFICATE_FILE", "INSTALL_SCRIPT_OPTION_TLS_PRIVATE_KEY_FILE", "INSTALL_SCRIPT_OPTION_SOFTWARE_RELEASE_URL",
	"INSTALL_SCRIPT_OPTION_OUTBOUND_PROXY_URL", "INSTALL_SCRIPT_OPTION_OUTBOUND_PROXY_EXCEPTIONS",
}

func refuseAnEarlierInstaller(isSet func(string) bool) error {
	for _, name := range handOverOfAnEarlierInstaller {
		if !isSet(name) {
			continue
		}
		return controlplane.ExpectedLayout("one-line-installer-too-old", controlplane.OperatorMessage{
			What:  "This copy of the one-line installer is too old for this release.",
			Cause: []string{"It passes its options in a way this release does not read: it set " + name + ".", "Nothing was changed."},
			Fix:   []string{"Run the current installer: curl -fsSL https://get.onprem.ai/control-plane | sh"},
		})
	}
	return nil
}

func runInstallCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) (code int) {
	flags := flag.NewFlagSet("onprem-ai-ctl install", flag.ContinueOnError)
	manifestSHA256 := flags.String("release-manifest-sha256", "", "")
	containerEngine := flags.String("container-engine", "", "")
	printSettingsFromEnvironment := flags.Bool("print-settings-from-environment", false, "")
	for _, one := range installSettingOptions {
		flags.String(one.option, "", "")
	}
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
	getenv, isSet := environment.getenv, environment.isSet
	if getenv == nil {
		getenv = os.Getenv
	}
	if isSet == nil {
		isSet = func(name string) bool { return getenv(name) != "" }
	}
	lookup := func(name string) (string, bool) {
		value := getenv(name)
		return value, value != ""
	}
	fromEnvironment := controlplane.SettingsFromEnvironment(lookup)
	if err := refuseAnEarlierInstaller(isSet); err != nil {
		return machineResult(err, "onprem-ai-ctl install", environment, stderr)
	}
	// The settings the options name, and the option of each.
	fromOptions, optionOf := map[string]string{}, map[string]string{}
	for _, one := range installSettingOptions {
		if value := strings.TrimSpace(flags.Lookup(one.option).Value.String()); value != "" {
			fromOptions[one.setting], optionOf[one.setting] = value, "--"+one.option
		}
	}
	if *printSettingsFromEnvironment {
		// A mistyped option is refused here too, before the installer asks for root.
		if len(fromOptions) > 0 {
			if _, err := newInstallSettings(fromEnvironment, fromOptions, "", nil); err != nil {
				return machineResult(err, "onprem-ai-ctl install", environment, stderr)
			}
		}
		for _, name := range controlplane.SortedNames(fromEnvironment) {
			_, _ = fmt.Fprintf(stdout, "%s=%s\n", name, fromEnvironment[name])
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
	notWritten, newInstall := false, machine.IsNewInstall(layout)
	portMistakes := func(settings controlplane.AdministratorConfig) ([]string, error) {
		return machine.PortMistakes(layout, settings)
	}
	refusal := controlplane.ConfigFileRefusal
	if newInstall {
		refusal = controlplane.NewInstallRefusal
	}
	switch {
	case machine.Exists(layout.AdministratorConfigFile()), !newInstall:
		notWritten = true
	default:
		if err := controlplane.RefuseTwoProxyVariables(lookup); err != nil {
			return machineResult(err, "onprem-ai-ctl install", environment, stderr)
		}
		active, err := newInstallSettings(fromEnvironment, fromOptions, environment.machine.distribution, portMistakes)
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
		_, _ = fmt.Fprintf(stdout, ": edit it and run sudo onprem-ai-ctl config apply to change a setting\n")
	}
	// The administrator's config file, when it exists, is the machine's
	// settings: the install reads them from it. A machine without the file
	// (installed before the file existed) keeps the settings in effect.
	settings, settingsFound, err := machine.ReadAdministratorConfig(layout)
	if err != nil {
		return machineResult(refusal(err), "onprem-ai-ctl install", environment, stderr)
	}
	if notWritten {
		// An option that gives another value than the config file is refused.
		// A variable changes nothing, and the install says which ones it did
		// not use.
		for _, name := range controlplane.SortedNames(fromOptions) {
			if err := settings.RefuseDifferingOption(optionOf[name], fromOptions[name], name); err != nil {
				return machineResult(err, "onprem-ai-ctl install", environment, stderr)
			}
		}
		unused := []string{}
		for _, name := range controlplane.SortedNames(fromEnvironment) {
			if !settingsFound || !settings.Holds(name, fromEnvironment[name]) {
				unused = append(unused, name)
			}
		}
		if len(unused) > 0 {
			_, _ = fmt.Fprintf(stdout, "==> The variables %s were not written to %s: only a new install writes that file. To change a setting, edit the file and run sudo onprem-ai-ctl config apply.\n",
				strings.Join(unused, ", "), layout.AdministratorConfigFile())
		}
	}
	previous := inEffect
	options := controlplane.InstallOptions{ManifestSHA256: *manifestSHA256}
	// Running the install again downloads from where the machine was
	// installed from (a mirror stays the mirror).
	softwareReleaseURL := controlplane.CurrentSoftwareReleaseURL(inEffect["SOFTWARE_RELEASE_URL"])
	if softwareReleaseURL == "" {
		softwareReleaseURL = environment.machine.distribution
	}
	if settingsFound {
		for _, warning := range settings.Warnings {
			_, _ = fmt.Fprintf(stdout, "==> Warning: %s: %s\n", settings.Path, warning)
		}
		// The file is checked whole before anything is written.
		err := settings.Check()
		if err == nil && newInstall {
			err = settings.CheckWith(portMistakes)
		}
		if err != nil {
			return machineResult(refusal(err), "onprem-ai-ctl install", environment, stderr)
		}
		previous = settings.OverlayCompose(inEffect)
		softwareReleaseURL = controlplane.DefaultSoftwareReleaseURL
		if value, set := settings.Value("SOFTWARE_RELEASE_URL"); set && value != "" {
			softwareReleaseURL = value
		}
		options.TLSCertificateFile, _ = settings.Value("TLS_CERTIFICATE_FILE")
		options.TLSPrivateKeyFile, _ = settings.Value("TLS_PRIVATE_KEY_FILE")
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
		Labels:       environment.machine.containerLabels(),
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
    sudo onprem-ai-node install --join-token-file /root/join-token --control-plane-addresses 127.0.0.1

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
// settings the options and the environment name. They are checked here, so a
// value that cannot be applied is refused before it becomes a line of the
// file. An option and a variable with two values for one setting are refused:
// nothing says which one is meant. softwareReleaseURL is this program's own
// software release URL: when it is not the default and nothing names another,
// it becomes a line too, so later runs and updates download from the same
// place. portMistakes names the ports that another program has; nil before the
// install runs as root, because an installed control plane has ports itself.
func newInstallSettings(
	fromEnvironment, fromOptions map[string]string, softwareReleaseURL string,
	portMistakes func(controlplane.AdministratorConfig) ([]string, error),
) (map[string]string, error) {
	if _, err := controlplane.NewOutboundProxy(fromEnvironment["HTTPS_PROXY"], fromEnvironment["NO_PROXY"], "The variable HTTPS_PROXY",
		[]string{"Run the one-line installer again with HTTPS_PROXY=http://<host>:<port> before sh"}); err != nil {
		return nil, err
	}
	active := map[string]string{}
	for name, value := range fromEnvironment {
		active[name] = value
	}
	for _, one := range installSettingOptions {
		value, given := fromOptions[one.setting]
		if !given {
			continue
		}
		if variable, both := fromEnvironment[one.setting]; both && strings.TrimRight(variable, "/") != strings.TrimRight(value, "/") {
			return nil, controlplane.ExpectedLayout("install-option-differs-from-variable", controlplane.OperatorMessage{
				What: fmt.Sprintf("The option --%s and the variable %s give two values for one setting.", one.option, one.setting),
				Cause: []string{
					fmt.Sprintf("The option gives %s, the variable %s.", controlplane.RedactProxySetting(value), controlplane.RedactProxySetting(variable)),
					"Nothing was changed.",
				},
				Fix: []string{fmt.Sprintf("Run the install again without the variable %s", one.setting)},
			})
		}
		active[one.setting] = strings.TrimRight(value, "/")
	}
	if base := strings.TrimRight(softwareReleaseURL, "/"); active["SOFTWARE_RELEASE_URL"] == "" && base != "" && base != controlplane.DefaultSoftwareReleaseURL {
		active["SOFTWARE_RELEASE_URL"] = base
	}
	file, err := controlplane.ParseAdministratorConfig("the settings of this install", string(controlplane.AdministratorConfigFileContent(active)))
	if err == nil {
		err = file.Check()
	}
	fix := []string{"Run the install again with the corrected options"}
	if err == nil && portMistakes != nil {
		if err = file.CheckWith(portMistakes); err != nil {
			fix = []string{"Stop the program, or choose another port: --api-https-port, --node-connect-https-port, --admin-https-port or --api-http-port", "Run the install again"}
		}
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
			Fix:   fix,
		})
	}
	if err != nil {
		return nil, err
	}
	// The values as the file is read: an IPv6 address without its brackets.
	return file.Values, nil
}

// lineNumberPrefix starts each mistake of a config file.
var lineNumberPrefix = regexp.MustCompile(`^line [0-9]+: `)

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
