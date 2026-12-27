// The diagnosis of a release whose images the container engine could not
// download (issue #348): the engine's own answer is classified, and the two
// proxy settings the download could have taken are read, the engine's own
// (Stack.EngineProxy) and the saved outbound proxy (.env, the OutboundProxy),
// so the message names the cause in keywords and the numbered steps of
// exactly that case, in the project's message layout (DEVELOPMENT.md, "Error
// messages: layout, length and cropping"). The engine's own answer enters the
// message with its secret shapes redacted (redactPullAnswer): the message is
// printed as it is and written into the update's status file, and a pull
// error carries signed blob URLs and proxy addresses with a sign-in.
// Everything here runs after a pull failed, but for one check: before a first
// install downloads anything through an outbound proxy, the engine's own proxy
// is compared with it (checkEngineProxy). Nothing on the machine is changed.
package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/errorreports"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/enginesetup"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
)

// pullReasonLimit bounds the engine's own answer the Cause carries: as much
// of it as an operator scans, which is the whole of the engines' real pull
// errors and the marker when one is longer. The answer enters the message
// redacted (redactPullAnswer), never as the engine wrote it.
const pullReasonLimit = 400

// pullKeywordLimit bounds the keyword line of an answer that matches no known
// class: the answer's own first words are the keywords then.
const pullKeywordLimit = 120

// pullReadFailureLimit bounds the reason a proxy setting could not be read,
// which the Cause names instead of guessing the setting.
const pullReadFailureLimit = 160

// pullFailureClass is one class of image-download failure, read from the
// engine's own answer: each class names a different operator action.
type pullFailureClass int

const (
	pullConnectionReset pullFailureClass = iota
	pullTimeout
	pullNoSuchHost
	pullCertificateUntrusted
	pullProxyAuthenticationRequired
	pullUnclassified
)

// pullFailureVocabulary pairs each class with the words of the engines' own
// answers that name it and the keywords the operator reads. The first class
// whose words the answer carries classifies it; an answer with none of them
// is unclassified and its own first words are the keywords. The word timeout
// covers the engines' timeout shapes (i/o timeout, TLS handshake timeout,
// Client.Timeout exceeded, context deadline exceeded), and " 407" carries a
// leading space so a digest that happens to hold the digits 407 never
// classifies as a proxy that refused sign-in.
var pullFailureVocabulary = []struct {
	class    pullFailureClass
	words    []string
	keywords string
}{
	{pullConnectionReset, []string{"connection reset"}, "connection reset by peer"},
	{pullTimeout, []string{"timeout", "context deadline exceeded"}, "timeout"},
	{pullNoSuchHost, []string{"no such host"}, "no such host"},
	{pullCertificateUntrusted, []string{"x509", "certificate signed by unknown authority"}, "certificate signed by unknown authority"},
	{pullProxyAuthenticationRequired, []string{"proxy authentication required", " 407"}, "407 proxy authentication required"},
}

// classifyPullFailure reads the engine's own answer and says which class of
// failure it names. The words are the engines' own phrases, never invented
// ones: an answer that carries none of them is unclassified, and its own
// words become the message's keywords.
func classifyPullFailure(answer string) pullFailureClass {
	lower := strings.ToLower(answer)
	for _, known := range pullFailureVocabulary {
		for _, word := range known.words {
			if strings.Contains(lower, word) {
				return known.class
			}
		}
	}
	return pullUnclassified
}

// registryHost answers the registry the release's images come from: the host
// of its image references, the part before the first slash. One release
// publishes every image from one registry (its manifest names full
// references, registry and repository), so the first reference's host names
// them all; a release that names no image answers none.
func (r Release) registryHost() string {
	for _, image := range r.Manifest.Images {
		if host, _, found := strings.Cut(image.Reference, "/"); found && host != "" {
			return host
		}
	}
	return ""
}

// savedOutboundProxy answers the forward proxy this machine's control plane
// saved in .env (HTTPS_PROXY and NO_PROXY), the one its own downloads take.
// At the moment a pull failed, .env holds the proxy this install saves (it
// writes the file before it pulls), so the saved pair names the proxy this
// run uses, on the install's path and the update's alike. A pair that no
// longer validates answers no proxy and the refusal's reason, which the
// message then names instead of guessing: the pair was proven by the run
// that saved it.
func (i Installer) savedOutboundProxy() (*OutboundProxy, error) {
	settings, err := i.Machine.ReadEnvironment(i.Layout.EnvironmentFile())
	if err != nil {
		return nil, err
	}
	return NewOutboundProxy(settings["HTTPS_PROXY"], settings["NO_PROXY"],
		"HTTPS_PROXY in "+i.Layout.EnvironmentFile(), savedOutboundProxyFixSteps())
}

// checkEngineProxy compares the engine's own proxy with the saved outbound
// proxy before a first install downloads its images: an engine without one
// cannot reach the registry, and waiting for its timeouts says nothing more.
// The install stops with the setting to paste. Another proxy than the saved
// one can work, so it is said and the download goes ahead. An installed
// control plane's images came through the engine's setting before, so only a
// first install asks. A setting that cannot be read here stops nothing: the
// download is tried, and its failure names the reason (imagesNotDownloaded).
func (i Installer) checkEngineProxy(ctx context.Context, release Release) error {
	if i.Machine.Exists(i.Layout.ComposeFile()) || i.Machine.operatingSystem() != "linux" {
		return nil
	}
	saved, err := i.savedOutboundProxy()
	if err != nil || !saved.InUse() || !saved.carries(&url.URL{Scheme: "https", Host: release.registryHost()}) {
		return nil
	}
	setting, err := i.Stack.EngineProxy(ctx)
	if err != nil || !setting.Reported {
		return nil
	}
	own := enginesetup.Engine{
		Podman: i.containerEngine().Name == EnginePodman, HTTPSProxy: setting.HTTPSProxy, HTTPProxy: setting.HTTPProxy,
	}
	switch enginesetup.CompareProxy(own, saved.HTTPSProxySetting()) {
	case enginesetup.ProxyMissing:
		message := enginesetup.MissingProxy(own, saved.HTTPSProxySetting(), saved.NoProxy(), "install")
		return ExpectedAndReported("engine-has-no-proxy",
			OperatorMessage{What: message.What, Cause: message.Cause, Fix: message.Fix}.Render())
	case enginesetup.ProxyDiffers:
		i.say("%s", enginesetup.DifferentProxy(own, saved.HTTPSProxySetting(), "install"))
	case enginesetup.ProxyAgrees:
	}
	return nil
}

// imagesNotDownloaded is the failure a release's image download answers when
// the container engine could not download its images (issue #348): an
// expected failure that also writes an error report (the message names the
// operator's next step, the report the machine's own answer), classified from
// the engine's words, with the engine's own proxy setting and the saved
// outbound proxy read only now, after the failure. run is the run that
// pulled, install or update: the message names it and its command to run
// again. The installed release stays as it was; the caller removes what it
// staged.
func (i Installer) imagesNotDownloaded(ctx context.Context, release Release, pullFailure error, run string) *Failure {
	answer := pullFailure.Error()
	// The class is read from the answer as the engine wrote it: what the
	// redaction removes (a query, a sign-in) never names a failure class.
	class := classifyPullFailure(answer)
	engineProxy, engineProxyErr := i.Stack.EngineProxy(ctx)
	saved, savedErr := i.savedOutboundProxy()
	diagnosis := imagePullDiagnosis{
		words:                  i.Stack.Words(),
		podman:                 i.containerEngine().Name == EnginePodman,
		release:                release.Name,
		registry:               pullRegistry(answer, release.registryHost()),
		trustedFolder:          i.Layout.TrustedCertificateAuthoritiesDirectory(),
		operatingSystem:        i.Machine.operatingSystem(),
		answer:                 redactPullAnswer(answer),
		class:                  class,
		engineProxy:            engineProxySettingDisplay(engineProxy),
		engineProxyReadFailure: readFailureWords(engineProxyErr),
		savedProxy:             savedOutboundProxyDisplay(saved, savedErr),
		savedProxyReadFailure:  readFailureWords(savedErr),
		proxyHostPort:          proxyHostPort(engineProxy.HTTPSProxy, engineProxy.HTTPProxy, savedOutboundProxyAddress(saved)),
	}
	if class == pullCertificateUntrusted && !diagnosis.podman {
		diagnosis.unreadTrustStore = enginesetup.TrustStoreDockerHasNotRead(i.Machine.path("/"))
	}
	return ExpectedAndReported("images-not-downloaded", diagnosis.message(run))
}

// redactPullAnswer is the engine's own answer as the operator reads it: every
// secret shape in it redacted (errorreports.RedactText: a signed blob URL's
// query, a proxy address with its sign-in, a password assignment), its
// whitespace collapsed to the one line the message layout scans, and cropped
// to pullReasonLimit. The redaction runs on the complete answer before any
// crop, so a secret a crop would split in half never shows as a half; what
// the engine said about the connection itself stays, word for word.
func redactPullAnswer(answer string) string {
	return errorreportsCrop(errorreports.RedactText(answer, pullReasonLimit), pullReasonLimit)
}

// engineProxySettingDisplay answers the engine's own proxy setting as the
// operator reads it: its HTTPS setting when it has one, else its HTTP one,
// each with its sign-in redacted; empty when the engine has none.
func engineProxySettingDisplay(setting engine.EngineProxySetting) string {
	value := strings.TrimSpace(setting.HTTPSProxy)
	if value == "" {
		value = strings.TrimSpace(setting.HTTPProxy)
	}
	if value == "" {
		return ""
	}
	return redactProxySetting(value)
}

// savedOutboundProxyDisplay answers the saved outbound proxy as the operator reads
// it, its sign-in redacted; empty when none is saved or the saved pair could
// not be read (readFailureWords carries that reason instead).
func savedOutboundProxyDisplay(proxy *OutboundProxy, err error) string {
	if err != nil || !proxy.InUse() {
		return ""
	}
	return redactProxySetting(proxy.HTTPSProxySetting())
}

// savedOutboundProxyAddress answers the saved outbound proxy's address as saved,
// sign-in included: for building the host and port a Fix step's example
// shows, never for a line a person reads.
func savedOutboundProxyAddress(proxy *OutboundProxy) string {
	if proxy == nil {
		return ""
	}
	return proxy.HTTPSProxySetting()
}

// readFailureWords answers why a proxy setting could not be read, cropped to
// the Cause's line, so the message names the reason instead of guessing the
// setting; empty when it was read. A refusal that carries its message in the
// layout answers its What line: a whole layout never enters another
// message's line.
func readFailureWords(err error) string {
	if err == nil {
		return ""
	}
	var failure *Failure
	if errors.As(err, &failure) && failure.Layout() != nil {
		return errorreportsCrop(strings.TrimSuffix(failure.Layout().What, "."), pullReadFailureLimit)
	}
	return errorreportsCrop(err.Error(), pullReadFailureLimit)
}

// proxyHostPort answers the host and port of the first address that is one:
// the engine's own proxy (its HTTPS one, else its HTTP one), else the saved
// outbound proxy. It is the part of the address a Fix step keeps when it
// shows where the proxy's sign-in goes; no address answers the placeholder.
func proxyHostPort(addresses ...string) string {
	for _, address := range addresses {
		address = strings.TrimSpace(address)
		if address == "" {
			continue
		}
		if !strings.Contains(address, "://") {
			address = "http://" + address
		}
		if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
			return parsed.Host
		}
	}
	return "<host>:<port>"
}

// imagePullDiagnosis is what a failed image download is diagnosed with: the
// engine's own answer, the registry the images come from, and the two proxy
// settings the download could have taken, the engine's own and the saved
// outbound proxy, each as the operator reads it (a proxy's sign-in
// redacted). A setting that could not be read is named with its reason,
// never guessed as absent silently.
type imagePullDiagnosis struct {
	words    string // the engine's name as an operator reads it (Docker or Podman)
	podman   bool   // the machine's engine is Podman
	release  string // the release whose images were not downloaded
	registry string // the registry they come from, empty when the release names none
	// trustedFolder is the machine's trusted-certificate-authorities folder,
	// operatingSystem the system the machine runs (runtime.GOOS).
	trustedFolder   string
	operatingSystem string
	// answer is the engine's own answer as the operator reads it: its secret
	// shapes redacted, one line, bounded (redactPullAnswer); the words that
	// name the failure itself stay.
	answer string
	class  pullFailureClass
	// engineProxy is the engine's own proxy setting as the operator reads
	// it, empty when the engine has none.
	engineProxy string
	// engineProxyReadFailure names why the engine's own proxy setting could
	// not be read, empty when it was.
	engineProxyReadFailure string
	// savedProxy is the saved outbound proxy as the operator reads it,
	// empty when none is saved.
	savedProxy string
	// savedProxyReadFailure names why the saved outbound proxy could not be
	// read, empty when it was.
	savedProxyReadFailure string
	// unreadTrustStore is the machine's trust store when it changed after
	// Docker started, nil when it did not or this machine does not say.
	unreadTrustStore *enginesetup.UnreadTrustStore
	// proxyHostPort is the host:port of the proxy a Fix step's example
	// shows the sign-in in: the engine's own proxy's, else the saved one's,
	// else the placeholder.
	proxyHostPort string
}

// message lays the diagnosis out in the project's message layout, through
// the one builder every operator message uses: one line saying what failed,
// Cause: with the reason in keywords and the engine's own answer, Fix: with
// numbered steps, one exact command, path or setting each. The error report
// the failure also writes is printed by the command that answers it, with
// its id.
func (d imagePullDiagnosis) message(run string) string {
	return OperatorMessage{
		What:  d.firstLine(),
		Cause: append([]string{d.keywords()}, d.causeLines(run)...),
		Fix:   d.fixSteps(run),
	}.Render()
}

// firstLine says what failed, in one short sentence.
func (d imagePullDiagnosis) firstLine() string {
	if d.registry == "" {
		return fmt.Sprintf("Could not download the images of %s.", d.release)
	}
	return fmt.Sprintf("Could not download the images of %s from %s.", d.release, d.registry)
}

// keywords is the reason in the engine's own vocabulary, one scanned line;
// an answer that matches no known class keeps its own first words.
func (d imagePullDiagnosis) keywords() string {
	for _, known := range pullFailureVocabulary {
		if known.class == d.class {
			return known.keywords
		}
	}
	return errorreportsCrop(d.answer, pullKeywordLimit)
}

// causeLines are the lines under Cause: which way the download went, the two
// proxy settings it could have taken, and the engine's own answer. run is
// the run that pulled, install or update, whose saved proxy the line names.
func (d imagePullDiagnosis) causeLines(run string) []string {
	var setting string
	switch {
	case d.engineProxyReadFailure != "":
		setting = fmt.Sprintf("%s's own proxy setting could not be read (%s).", d.words, d.engineProxyReadFailure)
	case d.engineProxy != "" && d.savedProxy != "":
		setting = fmt.Sprintf("%s's proxy setting is %s. This %s uses the proxy %s.", d.words, d.engineProxy, run, d.savedProxy)
	case d.engineProxy != "":
		setting = fmt.Sprintf("%s's proxy setting is %s.", d.words, d.engineProxy)
	case d.savedProxyReadFailure != "":
		setting = fmt.Sprintf("%s has no proxy setting. The saved outbound proxy could not be read (%s).", d.words, d.savedProxyReadFailure)
	case d.savedProxy != "":
		setting = fmt.Sprintf("%s has no proxy setting. This %s uses the proxy %s.", d.words, run, d.savedProxy)
	default:
		setting = fmt.Sprintf("%s has no proxy setting. No outbound proxy is saved.", d.words)
	}
	lines := []string{setting, fmt.Sprintf("%s said: %s", d.words, d.answer)}
	if d.unreadTrustStore != nil {
		return append([]string{d.unreadTrustStore.Cause()}, lines...)
	}
	return lines
}

// fixSteps answers the numbered steps of the case, one exact command, path
// or setting each, the last one the run again.
func (d imagePullDiagnosis) fixSteps(run string) []string {
	var steps []string
	switch d.class {
	case pullProxyAuthenticationRequired:
		steps = append(steps, fmt.Sprintf("Add the proxy's user name and password to %s's proxy setting in %s",
			d.words, d.proxySettingPlace("http://user:password@"+d.proxyHostPort)))
		steps = append(steps, d.applySettingSteps()...)
	case pullCertificateUntrusted:
		steps = append(steps, d.certificateAuthoritySteps()...)
	default:
		steps = append(steps, d.networkSteps(run)...)
	}
	return append(steps, fmt.Sprintf("Run the %s again.", run))
}

// networkSteps are the steps of the classes the network on the way to the
// registry broke: what to check depends on which proxy, if any, the engine
// used for the download. The install run again applies the config file; an update
// applies no edit of it.
func (d imagePullDiagnosis) networkSteps(run string) []string {
	registry := d.registryWords()
	switch {
	case d.engineProxy != "":
		steps := []string{fmt.Sprintf("Check the proxy address in %s's proxy setting in %s", d.words, d.proxySettingPlace(d.engineProxy))}
		if d.savedProxy != "" && d.savedProxy != d.engineProxy {
			steps = append(steps, fmt.Sprintf("Compare it with the control plane's proxy %s (HTTPS_PROXY in /etc/onprem-ai/control-plane/config.env): both must reach the internet", d.savedProxy))
		}
		return append(steps, fmt.Sprintf("If the proxy answers but refuses %s, ask the network team to allow connections to %s:443 through it", registry, registry))
	case d.savedProxy != "":
		steps := []string{fmt.Sprintf("Set %s's proxy in %s", d.words, d.proxySettingPlace(d.savedProxy))}
		return append(steps, d.applySettingSteps()...)
	default:
		setProxy := "Or set a proxy: HTTPS_PROXY=http://<host>:<port> in /etc/onprem-ai/control-plane/config.env"
		if run == "update" {
			setProxy += ", then " + applyOnTheReleaseBefore
		}
		return []string{
			fmt.Sprintf("Allow outbound HTTPS from this machine to %s:443", registry),
			setProxy,
			fmt.Sprintf("And set the same proxy in %s", d.proxySettingPlace("http://<host>:<port>")),
		}
	}
}

// proxySettingPlace names where the operator sets the engine's own proxy,
// with the line that writes it: value is the setting as the operator reads
// it (a proxy's sign-in redacted) or the example a step shows.
func (d imagePullDiagnosis) proxySettingPlace(value string) string {
	if d.podman {
		return fmt.Sprintf("the [engine] env list in /etc/containers/containers.conf (env = [\"HTTPS_PROXY=%s\"])", value)
	}
	return fmt.Sprintf("/etc/systemd/system/docker.service.d/http-proxy.conf (HTTPS_PROXY=%s)", value)
}

// applySettingSteps make the engine take a changed proxy setting.
func (d imagePullDiagnosis) applySettingSteps() []string {
	if d.podman {
		return []string{d.restartStep()}
	}
	return []string{"systemctl daemon-reload", d.restartStep()}
}

// restartStep makes the engine start again, which applies a changed proxy
// setting and a changed trust store.
func (d imagePullDiagnosis) restartStep() string {
	if d.podman {
		return "systemctl restart podman.socket podman.service"
	}
	return "systemctl restart docker"
}

// certificateAuthoritySteps are the certificate class's steps before the run
// again: make the engine trust the certificate authority it does not. A
// proxy the engine uses and that inspects the TLS connection has signed the
// certificate the engine saw, so its authority is the one to trust; without
// a proxy it is the registry's own. On Linux the authority goes into the
// machine's trusted-certificate-authorities folder, which onprem-ai-ctl
// writes into the engine's certs.d before every download, so no restart is
// needed -- except for Docker Hub on Docker, for which Docker never reads
// certs.d (D1-c of docs/proposals/trusted-certificate-authorities-per-machine.md).
// Docker Desktop on a Mac trusts the System keychain. An authority Docker has
// not read yet needs only the restart.
func (d imagePullDiagnosis) certificateAuthoritySteps() []string {
	if d.unreadTrustStore != nil {
		return []string{enginesetup.RestartDockerStep}
	}
	whose := fmt.Sprintf("that signed the certificate of %s", d.registryWords())
	if d.engineProxy != "" {
		whose = "of the TLS-inspecting proxy"
	}
	switch {
	case d.operatingSystem == "darwin":
		return []string{
			fmt.Sprintf("Add the certificate authority %s to this Mac's System keychain", whose),
			"Restart Docker Desktop",
		}
	case !d.podman && d.registry == trustedauthorities.DockerHub:
		return []string{
			fmt.Sprintf("Docker does not read certs.d for Docker Hub: add the certificate authority %s to this machine's system trust store", whose),
			d.restartStep(),
		}
	case d.trustedFolder == "":
		return []string{fmt.Sprintf("Copy the certificate authority %s into the machine's system trust store", whose), d.restartStep()}
	}
	into := ""
	if d.registry != "" {
		into = fmt.Sprintf(" (it is written into %s/%s/ before each download)", d.registryCertificatesRoot(), d.registry)
	}
	return []string{
		fmt.Sprintf("Add the certificate authority %s to this machine's system trust store (%s), then %s", whose, d.trustStoreCommand(), d.restartStep()),
		fmt.Sprintf("Or copy it into %s/%s: it is trusted for the control plane's own downloads only", d.trustedFolder, into),
	}
}

// pullRegistry answers the registry a failed download came from: Docker Hub
// when the engine's answer names it (the release's third-party images come
// from there), else the release's own registry.
func pullRegistry(answer, releaseRegistry string) string {
	if strings.Contains(answer, "docker.io") {
		return trustedauthorities.DockerHub
	}
	return releaseRegistry
}

// registryWords is the registry as a sentence names it.
func (d imagePullDiagnosis) registryWords() string {
	if d.registry == "" {
		return "the image registry"
	}
	return d.registry
}

// registryCertificatesRoot is where the engine reads a registry's own
// certificate authorities from.
func (d imagePullDiagnosis) registryCertificatesRoot() string {
	if d.podman {
		return trustedauthorities.PodmanCertificatesDirectory
	}
	return trustedauthorities.DockerCertificatesDirectory
}

// trustStoreCommand names how a certificate authority enters the operating
// system's trust store: the Debian family's and the Red Hat family's way.
func (d imagePullDiagnosis) trustStoreCommand() string {
	return "update-ca-certificates or update-ca-trust"
}
