package controlplane

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
)

// Check is one finding of the doctor: what was checked, whether it holds,
// and the next step when it does not.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	// Fix is the next step; empty when the check holds. For a check whose
	// finding is an operator message in the project's layout, it holds the
	// message's numbered Fix steps, one per line.
	Fix string `json:"fix,omitempty"`
	// Report is the id of the error report the failure also wrote, so
	// support can read what the machine saw; empty when it wrote none. The
	// command that ran the doctor writes the report and fills this in, the
	// way every command answers a failure that wrote one.
	Report string `json:"report,omitempty"`
	// Message is the finding's operator message in the project's layout,
	// set for the checks whose wording is more than one sentence: what
	// failed, the cause in keywords, the numbered Fix steps, and, when the
	// command that ran the doctor wrote the failure's error report, the
	// Report lines. The human-readable output prints it under the check
	// line; --json does not carry it, holding the same facts as Detail
	// (the Cause lines) and Fix (the steps) above. Nil for the checks
	// whose wording is one sentence, which print as they always did.
	Message *OperatorMessage `json:"-"`
}

// TrustedCertificateAuthority is one file of the operator's own certificate
// authorities as the doctor reports it (issue #350, C7): the file's name,
// and either the certificate it holds, with its subject and its expiry, or
// the reason the file cannot be used, by the folder's own rules.
type TrustedCertificateAuthority struct {
	// File is the file's name in trusted-certificate-authorities/.
	File string `json:"file"`
	// Subject and Expiry are the certificate the file holds: the first
	// CERTIFICATE block of the file. Empty when the file cannot be used.
	Subject string `json:"subject,omitempty"`
	Expiry  string `json:"expiry,omitempty"`
	// Reason is why the file cannot be used, the folder reader's own
	// sentence; empty when the file is trusted.
	Reason string `json:"reason,omitempty"`
}

// DoctorReport is everything the doctor found: the checks, with the saved
// forward proxy (issue #348, E5) and the operator's own certificate
// authorities (issue #350, C7) beside them, the same facts as fields of
// their own for a script. A field the doctor could not read is nil, and a
// section it never reached (a machine without the control plane, a container
// engine that does not answer) is left nil too, never filled with a value it
// did not see.
type DoctorReport struct {
	Checks []Check `json:"checks"`
	// OutboundProxyURL is the saved forward proxy with its password
	// redacted; nil when none is saved.
	OutboundProxyURL *string `json:"outbound_proxy_url"`
	// OutboundProxyExceptions is the saved list of destinations reached
	// without the proxy; nil when none is saved.
	OutboundProxyExceptions *string `json:"outbound_proxy_exceptions"`
	// OutboundProxyCheck is the result of the doctor's one request through
	// the saved proxy to the software release URL; nil when the doctor
	// never reached the saved settings.
	OutboundProxyCheck *Check `json:"outbound_proxy_check"`
	// TrustedCertificateAuthorities is every file of the operator's folder,
	// in name order; empty when the folder holds none.
	TrustedCertificateAuthorities []TrustedCertificateAuthority `json:"trusted_certificate_authorities"`
	// OutboundProxyFailure is the failure of the one request through the
	// proxy, nil when it was answered or not made: the failure also keeps
	// an error report for support, so the command that ran the doctor
	// writes it and names its id on the check. Never part of the JSON: the
	// check carries the same failure's message.
	OutboundProxyFailure error `json:"-"`
}

// OutboundProxyCheckName is the name of the doctor's check of the one
// request through the saved forward proxy: the one finding whose failure
// also writes an error report, so the command that writes the report names
// the check that carries its id.
const OutboundProxyCheckName = "outbound proxy check"

// doctorFixAsSaid ends a failing check whose detail already names the next
// step in its own words, the way the container engine check's does.
const doctorFixAsSaid = "Fix it as said above, then run sudo onprem-ai-ctl doctor again."

// doctorAgainStep ends the Fix steps of a failing check whose finding is an
// operator message in the project's layout: the doctor is the command that
// proves the fix.
const doctorAgainStep = "Run sudo onprem-ai-ctl doctor again."

// trustedFileRestartStep ends the Fix steps of the finding on one file of
// the operator's own certificate authorities that cannot be used: a change
// to the folder takes effect at a restart of the control plane (issue #350,
// C6).
const trustedFileRestartStep = "Run sudo onprem-ai-ctl restart so the control plane reads the folder again."

// failingCheck is one finding that does not hold, built from the operator
// message of its cause with the doctor's own step after the message's steps:
// the check line says what failed (the message's first line), the
// human-readable output prints the message's layout under it, and --json
// carries the same facts as Detail (the message's Cause lines) and Fix (its
// numbered steps, one per line).
func failingCheck(name string, message OperatorMessage, lastStep string) Check {
	message.Fix = append(append([]string{}, message.Fix...), lastStep)
	numbered := make([]string, len(message.Fix))
	for index, step := range message.Fix {
		numbered[index] = fmt.Sprintf("%d. %s", index+1, step)
	}
	return Check{
		Name:    name,
		Detail:  strings.Join(message.Cause, "\n"),
		Fix:     strings.Join(numbered, "\n"),
		Message: &message,
	}
}

// checkFromFailure is a failing check from a failure's operator message,
// with the doctor's own step after the message's steps; a failure without a
// laid-out message (none of the doctor's own findings answers here) keeps
// its text as the check's detail.
func checkFromFailure(name string, err error, lastStep string) Check {
	var failure *Failure
	if errors.As(err, &failure) && failure.Layout() != nil {
		return failingCheck(name, *failure.Layout(), lastStep)
	}
	return Check{Name: name, Detail: err.Error(), Fix: doctorFixAsSaid}
}

// Doctor checks the installed control plane without changing anything.
func Doctor(ctx context.Context, stack engine.Stack, machine Machine, layout Layout, firewall Firewall, keeper KeeperUnit) DoctorReport {
	report := DoctorReport{}
	var checks []Check
	if !machine.Exists(layout.ComposeFile()) {
		report.Checks = append(checks, Check{Name: "installation", Detail: fmt.Sprintf("no control plane is installed in %s", layout.Directory),
			Fix: "Install it with sudo onprem-ai-ctl install."})
		return report
	}
	var installedRelease string
	if record, err := machine.ReadFile(layout.ReleaseFile()); err == nil {
		var installed ReleaseRecord
		if json.Unmarshal(record, &installed) == nil {
			installedRelease = installed.Release
			checks = append(checks, Check{Name: "release", OK: true, Detail: "release " + installed.Release + " is installed"})
		}
	} else {
		checks = append(checks, Check{Name: "release", Detail: fmt.Sprintf("the installed release is not recorded (%v)", err),
			Fix: "Run curl -fsSL https://get.onprem.ai/control-plane | sh -s -- --release X.Y.Z with the release this machine runs, to record it again; the data is kept."})
	}
	if err := CheckEngine(ctx, stack); err != nil {
		report.Checks = append(checks, Check{Name: "container engine", Detail: err.Error(), Fix: "Fix it as said, then run onprem-ai-ctl doctor again."})
		return report
	}
	checks = append(checks, Check{Name: "container engine", OK: true, Detail: stack.Words() + " and Docker's compose program answer"})
	checks = append(checks, secretChecks(machine, layout)...)
	checks = append(checks, doctorConfigFile(machine, layout))
	var portChange *NodePortChange
	if environment, err := machine.ReadEnvironment(layout.EnvironmentFile()); err == nil {
		engine, _, _ := RecordedContainerEngine(environment)
		if inEffect, err := machine.ComposeEnvironmentFor(layout, true); err == nil {
			checks = append(checks, firewallChecks(ctx, firewall, engine, inEffect.PublishedPorts())...)
			portChange = readNodePortChange(ctx, stack, inEffect)
		}
		checks = append(checks, doctorRegistryCertificates(machine, engine)...)
		// The saved forward proxy (issue #348, E5), proved the way the
		// install proves a new one (E2): one request to the software
		// release URL through it.
		proxy := readDoctorOutboundProxy(ctx, machine, layout, environment, installedRelease)
		checks = append(checks, proxy.check, proxy.request)
		checks = append(checks, doctorEngineProxy(ctx, stack, environment))
		report.OutboundProxyURL, report.OutboundProxyExceptions = proxy.url, proxy.exceptions
		report.OutboundProxyCheck, report.OutboundProxyFailure = &proxy.request, proxy.failure
	}
	// The operator's own certificate authorities (issue #350, C7): every
	// file of the folder, whatever the services' state and whatever .env
	// says, as the folder is the machine's own.
	trustChecks, trustedFiles := doctorTrustedCertificateAuthorities(machine, layout)
	checks = append(checks, trustChecks...)
	report.TrustedCertificateAuthorities = trustedFiles

	stop, stopErr := machine.ReadOperatorStop(layout)
	switch {
	case stopErr != nil:
		checks = append(checks, Check{Name: "stopped by an operator", Detail: stopErr.Error(), Fix: "Run sudo onprem-ai-ctl start to keep the control plane running, or sudo onprem-ai-ctl stop to keep it stopped."})
	case stop != nil:
		report.Checks = append(checks, Check{Name: "stopped by an operator", Detail: fmt.Sprintf("%s stopped the control plane at %s; it stays stopped, also after a reboot", stop.Command, clock(stop.StoppedAt)),
			Fix: "Start it with sudo onprem-ai-ctl start; the data is kept."})
		return report
	default:
		checks = append(checks, keeperCheck(ctx, keeper))
	}
	if held, err := machine.LockHeld(layout); err == nil && held {
		holder := machine.ReadLockHolder(layout)
		checks = append(checks, Check{Name: "running command", OK: true, Detail: holder.Describe(time.Now()) + " is running now; the services may change while it runs"})
	}
	services, err := stack.ListServices(ctx)
	if err != nil {
		report.Checks = append(checks, Check{Name: "services", Detail: fmt.Sprintf("the services cannot be listed (%v)", err),
			Fix: "Check that the container engine runs, then run sudo onprem-ai-ctl start to start the control plane again; the data is kept."})
		return report
	}
	if len(services) == 0 {
		report.Checks = append(checks, Check{Name: "services", Detail: "no service of the control plane runs",
			Fix: "Start it with sudo onprem-ai-ctl start; the data is kept."})
		return report
	}
	checks = append(checks, nodePortChangeChecks(portChange)...)
	for _, service := range services {
		check := Check{Name: "service " + service.Service, Detail: strings.TrimSpace(service.State + " " + service.Status)}
		switch {
		case service.Finished():
			// A one-shot step (the database migration, the object storage setup)
			// that finished.
			check.OK = true
		case !service.Running():
			check.Fix = fmt.Sprintf("Read why: %s. Then run sudo onprem-ai-ctl start to start it again.", stack.ServiceLogHint(service.Service))
		case service.Health != "" && service.Health != "healthy":
			check.Fix = fmt.Sprintf("Read why: %s.", stack.ServiceLogHint(service.Service))
		default:
			check.OK = true
		}
		checks = append(checks, check)
	}
	report.Checks = checks
	return report
}

// nodePortChangeChecks are doctor's findings on a change of the port inference
// nodes connect to: one for each inference node that has not moved. None when no
// change is under way.
func nodePortChangeChecks(change *NodePortChange) []Check {
	const name = "port for inference nodes"
	switch {
	case change == nil:
		return nil
	case change.ReadingProblem != "":
		return []Check{{Name: name, Detail: change.Summary(),
			Fix: "Run sudo onprem-ai-ctl doctor again in a few minutes, when the control plane has started."}}
	case len(change.NotMoved) == 0:
		return []Check{{Name: name, OK: true, Detail: change.Summary()}}
	}
	var checks []Check
	for _, node := range change.NotMoved {
		check := Check{Name: "inference node " + node.Name, OK: node.movesByItself(), Detail: fmt.Sprintf("has not moved from port %d to port %d: %s", change.PreviousPort, change.NewPort, node.Why())}
		if !check.OK {
			check.Fix = strings.Join(change.WhatToDo(), "\n")
		}
		checks = append(checks, check)
	}
	return checks
}

// doctorOutboundProxy is the saved forward proxy as the doctor reports it
// (issue #348, E5): the address and its exceptions as saved in .env (the
// password never shown), or that none is set; the result of the doctor's one
// request through it to the software release URL; and that request's
// failure, which also keeps an error report for support, for the command
// that ran the doctor to write.
type doctorOutboundProxy struct {
	// check says the saved address and its exceptions, or that none is set.
	check Check
	// request says what the doctor's one request through the proxy showed.
	request Check
	// url is the saved address with its password redacted; nil when none is
	// saved.
	url *string
	// exceptions is the saved list of destinations reached without the
	// proxy; nil when none is saved.
	exceptions *string
	// failure is the one request's failure, nil when it was answered or not
	// made.
	failure error
}

// readDoctorOutboundProxy reads the forward proxy saved in .env, the pair
// every command resolves the same way, and proves it the way the install
// proves a new one (issue #348, E2): one request to the software release
// URL through it, with the operator's own certificate authorities from the
// machine's trusted-certificate-authorities folder trusted on it
// the way every control plane container trusts them (issue #350). A saved
// address that is not valid is refused with the file and the command that
// sets or removes it, as every command refuses it. A destination the proxy
// does not carry is not requested at all, as the install's own downloads
// take that path without the proxy.
func readDoctorOutboundProxy(ctx context.Context, machine Machine, layout Layout, environment map[string]string, installedRelease string) doctorOutboundProxy {
	saved := doctorOutboundProxy{
		check:   Check{Name: "outbound proxy", OK: true, Detail: "none, every connection goes directly"},
		request: Check{Name: OutboundProxyCheckName, OK: true, Detail: "not made: no forward proxy is set"},
	}
	if noProxy := environment["NO_PROXY"]; noProxy != "" {
		saved.exceptions = &noProxy
	}
	proxy, err := ResolveOutboundProxy(environment, layout.EnvironmentFile())
	if err != nil {
		// The refusal names the file and the one command that sets or
		// removes the value, as every command's refusal does; the value is
		// shown with its credentials removed, also as the report's field.
		shown := redactProxySetting(environment["HTTPS_PROXY"])
		saved.url = &shown
		saved.check = checkFromFailure("outbound proxy", err, doctorAgainStep)
		saved.request = Check{Name: OutboundProxyCheckName, OK: true, Detail: "not made: the saved proxy address is not valid"}
		return saved
	}
	if !proxy.InUse() {
		return saved
	}
	shown := redactProxySetting(proxy.HTTPSProxySetting())
	saved.url = &shown
	saved.check.Detail = shown
	if exceptions := proxy.NoProxy(); exceptions != "" {
		saved.check.Detail = fmt.Sprintf("%s (not for: %s)", shown, exceptions)
	}
	if installedRelease == "" {
		// The release finding already says the record is missing and how to
		// write it again; the request has no release to name.
		saved.request = Check{Name: OutboundProxyCheckName, OK: true, Detail: "not made: the installed release is not recorded"}
		return saved
	}
	saved.request, saved.failure = doctorOutboundProxyRequest(ctx, machine, layout, environment, proxy, installedRelease)
	return saved
}

// doctorOutboundProxyRequest makes the doctor's one request through the
// saved proxy: the release manifest of the installed release on the machine
// distribution service, the request the install itself makes next, with the
// install's own check and its messages (issue #348, E2), so a proxy the
// doctor refuses is refused with the install's words, laid out as the
// project's message under the check line, with the doctor's own step after
// the install's. It answers the check of the request and the failure it
// answered, nil when the request was answered, whatever its status is.
func doctorOutboundProxyRequest(ctx context.Context, machine Machine, layout Layout, environment map[string]string, proxy *OutboundProxy, installedRelease string) (Check, error) {
	base := CurrentSoftwareReleaseURL(environment["SOFTWARE_RELEASE_URL"])
	if base == "" {
		base = DefaultSoftwareReleaseURL
	}
	target, err := url.Parse(Distribution{BaseURL: base}.url(releaseManifestKey(installedRelease)))
	if err != nil {
		return Check{Name: OutboundProxyCheckName, Detail: fmt.Sprintf("the saved software release URL %s cannot be used (%v)", base, err),
			Fix: "Write a valid SOFTWARE_RELEASE_URL in /etc/onprem-ai/control-plane/config.env, or remove the line for the default, then run sudo onprem-ai-ctl config apply. " + NewConfigFileHoldsEverySetting + "."}, nil
	}
	if !proxy.carries(target) {
		// A plain HTTP software release URL, or a destination the saved
		// exceptions list names: the install's own downloads take that path
		// without the proxy, so there is nothing to prove.
		return Check{Name: OutboundProxyCheckName, OK: true,
			Detail: fmt.Sprintf("not made: %s is reached without the proxy, so there is nothing to prove", target.Host)}, nil
	}
	folder := layout.TrustedCertificateAuthoritiesDirectory()
	if err := proxy.Check(ctx, target, TrustPool(machine.Path(folder), nil), folder); err != nil {
		return checkFromFailure(OutboundProxyCheckName, err, doctorAgainStep), err
	}
	return Check{Name: OutboundProxyCheckName, OK: true,
		Detail: fmt.Sprintf("one request to %s through the proxy was answered", target.Host)}, nil
}

// doctorTrustedCertificateAuthorities reports the operator's own
// certificate authorities (issue #350, C7): every file of the machine's
// trusted-certificate-authorities folder, read with the rules every reader
// of the folder shares (trustedauthorities.Read) -- each file the folder
// trusts with its certificate's subject and expiry, and each file it cannot
// use with its refusal laid out as the project's message under the check
// line, with the restart as the last Fix step -- and the folder's own state
// when it holds no file or cannot be used. It answers the checks and the
// same facts as the report's list.
func doctorTrustedCertificateAuthorities(machine Machine, layout Layout) (checks []Check, trusted []TrustedCertificateAuthority) {
	store := doctorMachineTrustStore(machine)
	folder := trustedauthorities.Read(machine.Path(layout.TrustedCertificateAuthoritiesDirectory()))
	switch {
	case folder.Absent:
		return []Check{store, {Name: "trusted certificate authorities", OK: true,
			Detail: "the folder does not exist, so the control plane trusts the public certificate authorities and the machine's trust store"}}, []TrustedCertificateAuthority{}
	case folder.Refusal != nil:
		return []Check{store, failingCheck("trusted certificate authorities", refusalMessage(*folder.Refusal), doctorAgainStep)}, []TrustedCertificateAuthority{}
	case len(folder.Files) == 0:
		return []Check{store, {Name: "trusted certificate authorities", OK: true,
			Detail: "the folder is empty, so the control plane trusts the public certificate authorities and the machine's trust store"}}, []TrustedCertificateAuthority{}
	}
	checks = append(checks, store)
	trusted = []TrustedCertificateAuthority{}
	for _, file := range folder.Files {
		if file.Refusal != nil {
			checks = append(checks, failingCheck("trusted certificate authority "+file.Name, refusalMessage(*file.Refusal), trustedFileRestartStep))
			trusted = append(trusted, TrustedCertificateAuthority{File: file.Name, Reason: strings.Join(file.Refusal.Cause, "\n")})
			continue
		}
		entry := TrustedCertificateAuthority{File: file.Name}
		detail := "trusted"
		if certificate := firstTrustedCertificate(file.Content); certificate != nil {
			entry.Subject, entry.Expiry = certificate.Subject.String(), certificate.NotAfter.Format(time.RFC3339)
			detail = fmt.Sprintf("subject %s, expires %s", entry.Subject, entry.Expiry)
		}
		checks = append(checks, Check{Name: "trusted certificate authority " + file.Name, OK: true, Detail: detail})
		trusted = append(trusted, entry)
	}
	return checks, trusted
}

// doctorMachineTrustStore reports the machine's own trust store, which the
// control plane trusts beside the public certificate authorities and the
// folder (issue #350): its path and how many certificate authorities it holds
// now, or that the machine has none the control plane can read.
func doctorMachineTrustStore(machine Machine) Check {
	store := machine.MachineTrustStore()
	if !store.Found {
		return Check{Name: "machine trust store", OK: true,
			Detail: "this machine has no trust store file the control plane can read; put your certificate authorities into the folder"}
	}
	content, err := machine.ReadFile(store.Path())
	if err != nil {
		return failingCheck("machine trust store", OperatorMessage{
			What:  store.Path() + " cannot be read.",
			Cause: []string{err.Error()},
			Fix:   []string{"Give it mode 0644, as the operating system writes it: sudo chmod 0644 " + store.Path()},
		}, doctorAgainStep)
	}
	count := strings.Count(string(content), "-----BEGIN CERTIFICATE-----")
	return Check{Name: "machine trust store", OK: true,
		Detail: fmt.Sprintf("%s, %d certificate authorities, trusted by the control plane from its last start", store.Path(), count)}
}

// doctorRegistryCertificates names the registries whose certs.d folder holds
// the file onprem-ai-ctl wrote from the trusted folder (registry_certificates.go),
// on a Linux machine; a Mac's Docker Desktop has none.
func doctorRegistryCertificates(machine Machine, containerEngine ContainerEngine) []Check {
	if machine.operatingSystem() != "linux" {
		return nil
	}
	const name = "image download certificates"
	root := RegistryCertificatesRoot(containerEngine)
	registries, err := trustedauthorities.RegistriesWithFile(machine.Path(root))
	switch {
	case err != nil:
		return []Check{{Name: name, Detail: fmt.Sprintf("%s cannot be read (%v)", root, err),
			Fix: "Make " + root + " a folder root may read, then run sudo onprem-ai-ctl start."}}
	case len(registries) == 0:
		return []Check{{Name: name, OK: true, Detail: "none in " + root + ": image downloads trust the system certificate authorities alone"}}
	}
	return []Check{{Name: name, OK: true, Detail: fmt.Sprintf("%s in %s/<registry>/ for %s", trustedauthorities.RegistryFileName, root, strings.Join(registries, ", "))}}
}

// firstTrustedCertificate is the file's first PEM certificate, the one whose
// subject and expiry the doctor shows. The folder's rules proved that a
// CERTIFICATE block in a usable file parses (trustedauthorities.CertificateProblem), so a nil
// answer would mean the two readers of the folder disagree, and the tests
// that run them on the same files would fail first; the doctor then says
// only that the file is trusted, without its certificate.
func firstTrustedCertificate(content []byte) *x509.Certificate {
	for rest := content; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return nil
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil
		}
		return certificate
	}
}

// keeperCheck checks that the unit that keeps the control plane running is
// installed, enabled and running.
func keeperCheck(ctx context.Context, keeper KeeperUnit) Check {
	const name = "start after a reboot"
	if keeper == nil {
		return Check{Name: name, OK: true, Detail: "not checked here"}
	}
	state, err := keeper.State(ctx)
	switch {
	case err != nil:
		return Check{Name: name, Detail: fmt.Sprintf("systemd did not say whether %s is enabled and running (%v)", KeeperUnitName, err),
			Fix: "Check systemd with systemctl status " + KeeperUnitName + ", then run onprem-ai-ctl doctor again."}
	case !state.Available:
		return Check{Name: name, Detail: "this machine has no systemd, so nothing starts the control plane after a restart of the machine or of the container engine",
			Fix: "Run sudo onprem-ai-ctl start after each restart of the machine or of Docker Desktop."}
	case state.Enabled && state.Active:
		return Check{Name: name, OK: true, Detail: KeeperUnitName + " is enabled and running: the control plane starts after a reboot, and a stopped service is started again"}
	case state.Enabled && state.Starting:
		return Check{Name: name, OK: true, Detail: KeeperUnitName + " is starting the control plane now: this lasts until every service is healthy"}
	case !state.Installed:
		return Check{Name: name, Detail: KeeperUnitName + " is not installed, so the control plane does not start after a reboot, and a stopped service is not started again",
			Fix: "Run sudo onprem-ai-ctl start; it installs, enables and starts it."}
	case !state.Enabled:
		return Check{Name: name, Detail: KeeperUnitName + " is not enabled, so the control plane does not start after a reboot",
			Fix: "Run sudo onprem-ai-ctl start; it enables and starts it."}
	}
	return Check{Name: name, Detail: KeeperUnitName + " is enabled but not running, so a stopped service is not started again until the next reboot",
		Fix: "Run sudo onprem-ai-ctl start; it starts it. If it stops again, read why with journalctl -u " + KeeperUnitName + "."}
}

// secretChecks checks every secret is there, owned by its reader, mode 0400.
func secretChecks(machine Machine, layout Layout) []Check {
	var problems []string
	for _, secret := range Secrets {
		path := filepath.Join(layout.SecretsDirectory(), secret.Name)
		info, err := os.Stat(machine.path(path))
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s: %v", secret.Name, err))
		case secret.Generate != nil && info.Size() == 0:
			problems = append(problems, secret.Name+" is empty")
		case info.Mode().Perm() != 0o400:
			problems = append(problems, fmt.Sprintf("%s is mode %o, not 400", secret.Name, info.Mode().Perm()))
		default:
			if owner, known := ownerOf(info); known && owner != secret.Owner {
				problems = append(problems, fmt.Sprintf("%s belongs to user id %d, not %d", secret.Name, owner, secret.Owner))
			}
		}
	}
	if len(problems) == 0 {
		return []Check{{Name: "secrets", OK: true, Detail: "every secret is present, owned by the service that reads it, mode 0400"}}
	}
	return []Check{{Name: "secrets", Detail: strings.Join(problems, "; "),
		Fix: "Run sudo onprem-ai-ctl install again to give them their owner and mode back; existing values are kept."}}
}
