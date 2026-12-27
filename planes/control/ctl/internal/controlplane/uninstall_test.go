package controlplane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane/connectproxy"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

func installedForUninstall(t *testing.T) (Uninstaller, *testMachine, *engine.Fake) {
	t.Helper()
	installer, machine, docker, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	docker.Calls = nil
	return Uninstaller{Layout: installer.Layout, Machine: machine.Machine, Stack: docker}, machine, docker
}

func TestUninstallKeepsTheDataAndAnInstallComesBackToIt(t *testing.T) {
	uninstaller, machine, docker := installedForUninstall(t)
	layout := uninstaller.Layout
	password := machine.read(t, filepath.Join(layout.SecretsDirectory(), "postgres_password"))
	plan, err := uninstaller.Plan(false)
	if err != nil {
		t.Fatal(err)
	}

	if err := uninstaller.Uninstall(context.Background(), plan); err != nil {
		t.Fatal(err)
	}

	if !docker.Ran("remove") || docker.Ran("--volumes") || docker.Ran("--rmi") {
		t.Fatalf("the stack must go down without its volumes and images: %v", docker.Calls)
	}
	if machine.Exists(layout.ComposeFile()) {
		t.Errorf("%s survived", layout.ComposeFile())
	}
	// The record of the release that wrote the data stays with it: an install takes
	// the data up again only with that release.
	if !machine.Exists(layout.ReleaseFile()) {
		t.Errorf("%s was removed with the data kept", layout.ReleaseFile())
	}
	if !machine.Exists(layout.Program()) {
		t.Error("the program that installs it again or removes the data was removed")
	}
	if machine.read(t, filepath.Join(layout.SecretsDirectory(), "postgres_password")) != password || !machine.Exists(layout.SettingsFile()) {
		t.Error("the secrets or the settings were removed")
	}
	if !strings.Contains(strings.Join(plan.Kept, "\n"), "database") || strings.Contains(strings.Join(plan.Removed, "\n"), "database") {
		t.Errorf("the plan must say the database is kept: %+v", plan)
	}
}

func TestUninstallWithRemoveDataRemovesEverythingTheInstallationCreated(t *testing.T) {
	uninstaller, machine, docker := installedForUninstall(t)
	plan, _ := uninstaller.Plan(true)

	if err := uninstaller.Uninstall(context.Background(), plan); err != nil {
		t.Fatal(err)
	}

	if !docker.Ran("remove --data") {
		t.Fatalf("the volumes and images must go: %v", docker.Calls)
	}
	if machine.Exists(uninstaller.Layout.Directory) || machine.Exists(filepath.Dir(uninstaller.Layout.Directory)) {
		t.Error("the install directory or its empty parent survived")
	}
}

func TestUninstallLeavesTheSharedParentWhenTheInferenceNodeIsThere(t *testing.T) {
	uninstaller, machine, _ := installedForUninstall(t)
	if err := machine.Directory("/opt/onprem-ai/inference-node", 0o755); err != nil {
		t.Fatal(err)
	}
	plan, _ := uninstaller.Plan(true)

	if err := uninstaller.Uninstall(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if !machine.Exists("/opt/onprem-ai/inference-node") {
		t.Fatal("the inference node's directory went with the control plane")
	}
}

func TestUninstallRemovesOnlyItsOwnCommandLinks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the links are Linux's")
	}
	uninstaller, machine, _ := installedForUninstall(t)
	foreign := filepath.Join(machine.Root, "/usr/bin/onprem-ai-ctl")
	_ = os.Remove(foreign)
	_ = os.Symlink("/opt/somebody-else/onprem-ai-ctl", foreign)
	plan, _ := uninstaller.Plan(true)

	if err := uninstaller.Uninstall(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if machine.Exists("/usr/local/bin/onprem-ai-ctl") {
		t.Error("this installation's link survived the removal of its data")
	}
	if !machine.Exists("/usr/bin/onprem-ai-ctl") {
		t.Error("a link that was not this installation's was removed")
	}
}

func TestUninstallWithDockerDownStopsBeforeRemovingAnything(t *testing.T) {
	uninstaller, machine, docker := installedForUninstall(t)
	docker.Fail = func(string) error { return errors.New("Cannot connect to the Docker daemon") }
	plan, _ := uninstaller.Plan(true)

	err := uninstaller.Uninstall(context.Background(), plan)

	var failure *Failure
	if !errors.As(err, &failure) || !failure.IsExpected || !strings.Contains(failure.Message, "Cannot connect to the Docker daemon") {
		t.Fatalf("want the expected failure with docker's reason, got %v", err)
	}
	if !machine.Exists(uninstaller.Layout.SettingsFile()) {
		t.Fatal("files were removed although the stack could not be stopped")
	}
}

func TestAKeptControlPlaneCanStillHaveItsDataRemoved(t *testing.T) {
	uninstaller, machine, docker := installedForUninstall(t)
	keep, _ := uninstaller.Plan(false)
	if err := uninstaller.Uninstall(context.Background(), keep); err != nil {
		t.Fatal(err)
	}
	if _, err := uninstaller.Plan(false); err == nil {
		t.Fatal("a second plain uninstall has nothing to do and must say so")
	}

	remove, err := uninstaller.Plan(true)
	if err != nil {
		t.Fatalf("the kept data must still be removable: %v", err)
	}
	if err := uninstaller.Uninstall(context.Background(), remove); err != nil {
		t.Fatal(err)
	}
	if machine.Exists(uninstaller.Layout.Directory) || docker.Ran("remove --data") {
		t.Errorf("the data was not removed, or the stack was stopped again without its compose file: %v", docker.Calls)
	}
}

func TestUninstallRunsAgainToCompletionAndSaysWhenNothingIsInstalled(t *testing.T) {
	uninstaller, _, _ := installedForUninstall(t)
	plan, _ := uninstaller.Plan(true)
	if err := uninstaller.Uninstall(context.Background(), plan); err != nil {
		t.Fatal(err)
	}

	_, err := uninstaller.Plan(true)

	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != "not-installed" {
		t.Fatalf("want not-installed, got %v", err)
	}
}

func TestDoctorReportsEachFindingWithItsNextStep(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	docker.Calls = nil
	docker.Services = []engine.ServiceState{
		{Service: "backend", State: "running", Health: "unhealthy", Status: "Up 2 minutes (unhealthy)"},
		{Service: "init", State: "exited", ExitCode: 0, Status: "Exited (0) 3 minutes ago"},
		{Service: "edge", State: "exited", ExitCode: 1, Status: "Exited (1) 1 minute ago"},
	}

	report := Doctor(context.Background(), docker, machine.Machine, installer.Layout, nil, &FakeKeeperUnit{})

	results := doctorResults(report.Checks)
	if !results["release"].OK || !results["container engine"].OK || !results["service init"].OK {
		t.Errorf("a holding check failed: %+v", report.Checks)
	}
	if results["service backend"].OK || !strings.Contains(results["service backend"].Fix, "logs backend") {
		t.Errorf("an unhealthy service names where to read why: %+v", results["service backend"])
	}
	if results["service edge"].OK || !strings.Contains(results["service edge"].Fix, "onprem-ai-ctl start") {
		t.Errorf("a stopped service names how to start it: %+v", results["service edge"])
	}
	// The test machine cannot change owners, so the secrets' owners are the
	// test's own; only their presence and mode are checked here.
	if strings.Contains(results["secrets"].Detail, "mode") || strings.Contains(results["secrets"].Detail, "empty") {
		t.Errorf("the installed secrets are reported wrong: %+v", results["secrets"])
	}
	for name, check := range results {
		if !check.OK && check.Fix == "" {
			t.Errorf("%s fails without a next step", name)
		}
	}
	if len(docker.Calls) == 0 || strings.Contains(strings.Join(docker.Calls, "\n"), " up ") || strings.Contains(strings.Join(docker.Calls, "\n"), " down") {
		t.Errorf("the doctor changed the stack: %v", docker.Calls)
	}
}

func TestDoctorOnAMachineWithoutTheControlPlaneSaysHowToInstall(t *testing.T) {
	machine := newTestMachine(t)
	report := Doctor(context.Background(), &engine.Fake{}, machine.Machine, Layout{Directory: testDirectory}, nil, nil)
	if len(report.Checks) != 1 || report.Checks[0].OK || !strings.Contains(report.Checks[0].Fix, "onprem-ai-ctl install") {
		t.Fatalf("checks %+v", report.Checks)
	}
}

// doctorResults maps the doctor's checks by name, the way the doctor's own
// tests read them.
func doctorResults(checks []Check) map[string]Check {
	results := map[string]Check{}
	for _, check := range checks {
		results[check.Name] = check
	}
	return results
}

// doctorMachine installs a control plane on a test machine and answers what
// the doctor's own tests hold: the installer, the machine, the recording
// docker (with the install's calls cleared) and the distribution service.
func doctorMachine(t *testing.T, distribution *fakeDistribution) (Installer, *testMachine, *engine.Fake) {
	t.Helper()
	installer, machine, docker, _ := newTestInstallerOver(t, distribution)
	sha := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	docker.Calls = nil
	docker.Services = []engine.ServiceState{
		{Service: "backend", State: "running", Health: "healthy", Status: "Up 2 minutes (healthy)"},
		{Service: "init", State: "exited", ExitCode: 0, Status: "Exited (0) 3 minutes ago"},
	}
	return installer, machine, docker
}

// doctorTrustFolder fills the install directory's
// trusted-certificate-authorities folder on the test machine, as the operator
// fills it.
func doctorTrustFolder(t *testing.T, machine *testMachine, layout Layout, writes map[string][]byte) {
	t.Helper()
	folder := filepath.Join(machine.Root, layout.TrustedCertificateAuthoritiesDirectory())
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range writes {
		if err := os.WriteFile(filepath.Join(folder, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// saveDoctorProxy writes the forward proxy pair into .env, as the install
// saved it, beside the values the install wrote.
func saveDoctorProxy(t *testing.T, machine *testMachine, layout Layout, httpsProxy, noProxy string) {
	t.Helper()
	saved, err := machine.ReadFile(layout.EnvironmentFile())
	if err != nil {
		t.Fatal(err)
	}
	content := string(saved)
	if httpsProxy != "" {
		content += "HTTPS_PROXY=" + httpsProxy + "\n"
	}
	if noProxy != "" {
		content += "NO_PROXY=" + noProxy + "\n"
	}
	if err := machine.WriteFile(layout.EnvironmentFile(), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// doctorShownText is every line a report shows, so a test can assert no line
// carries a secret.
func doctorShownText(checks []Check) string {
	var shown strings.Builder
	for _, check := range checks {
		shown.WriteString(check.Name + ": " + check.Detail + " " + check.Fix + "\n")
	}
	return shown.String()
}

// assertDoctorChangedNothing pins that the doctor only read: it asked the
// container engine to check and to list, never to change the stack, the way
// the doctor's own test of the whole report asserts it.
func assertDoctorChangedNothing(t *testing.T, docker *engine.Fake) {
	t.Helper()
	calls := strings.Join(docker.Calls, "\n")
	if len(docker.Calls) == 0 || strings.Contains(calls, " up ") || strings.Contains(calls, "down") ||
		strings.Contains(calls, "start") || strings.Contains(calls, "stop") || strings.Contains(calls, "pull") {
		t.Errorf("the doctor changed the stack: %v", docker.Calls)
	}
}

// TestDoctorShowsTheSavedProxyAndOneRequestThroughItToTheSoftwareReleaseURL
// is decision E5 of issue #348 end to end, with #350's trust: the doctor
// shows the forward proxy saved in .env with its password never shown and
// its exceptions, and the result of one request to the software release URL
// through it -- the release manifest of the installed release, the request
// the install itself makes, carried by the proxy and verified with the
// operator's own certificate authority from trusted-certificate-authorities,
// which no system root holds. The same facts are the report's fields.
func TestDoctorShowsTheSavedProxyAndOneRequestThroughItToTheSoftwareReleaseURL(t *testing.T) {
	authority := newTestAuthority(t, "___probe___ distribution authority")
	distribution := newFakeTLSDistribution(t, authority)
	installer, machine, docker := doctorMachine(t, distribution)
	tunnel := startConnectProxy(t, connectproxy.WithBasicAuth("proxyuser", proxyTestPassword))
	doctorTrustFolder(t, machine, installer.Layout, map[string][]byte{"operator-ca.pem": []byte(authority.PEM)})
	saveDoctorProxy(t, machine, installer.Layout, tunnel.URL("proxyuser", proxyTestPassword), "10.0.0.1")
	target := checkTarget(t, distribution.baseURL)

	report := Doctor(context.Background(), docker, machine.Machine, installer.Layout, nil, &FakeKeeperUnit{})

	results := doctorResults(report.Checks)
	if !results["outbound proxy"].OK ||
		results["outbound proxy"].Detail != "http://[REDACTED]@"+tunnel.Address()+" (not for: 10.0.0.1)" {
		t.Errorf("the saved proxy is not shown with its sign-in removed and its exceptions: %+v", results["outbound proxy"])
	}
	if !results[OutboundProxyCheckName].OK ||
		results[OutboundProxyCheckName].Detail != "one request to "+target.Host+" through the proxy was answered" {
		t.Errorf("the request's result is not shown: %+v", results[OutboundProxyCheckName])
	}
	if tunnels := tunnel.Tunnels(); len(tunnels) != 1 || tunnels[0] != target.Host {
		t.Fatalf("the proxy tunneled %v, want the one request to the software release URL", tunnels)
	}
	if report.OutboundProxyURL == nil || *report.OutboundProxyURL != "http://[REDACTED]@"+tunnel.Address() {
		t.Errorf("the report's saved proxy address is %v", report.OutboundProxyURL)
	}
	if report.OutboundProxyExceptions == nil || *report.OutboundProxyExceptions != "10.0.0.1" {
		t.Errorf("the report's saved exceptions is %v", report.OutboundProxyExceptions)
	}
	if report.OutboundProxyFailure != nil {
		t.Errorf("an answered request kept a failure: %v", report.OutboundProxyFailure)
	}
	if results["trusted certificate authority operator-ca.pem"].Detail != fmt.Sprintf("subject %s, expires %s",
		authority.Certificate.Subject.String(), authority.Certificate.NotAfter.Format(time.RFC3339)) {
		t.Errorf("the trusted file is not shown with its certificate: %+v", results["trusted certificate authority operator-ca.pem"])
	}
	assertNoProxySecret(t, doctorShownText(report.Checks))
	assertDoctorChangedNothing(t, docker)
}

// TestDoctorAnswersAFailedRequestThroughTheSavedProxyWithTheInstallsMessage
// pins the reuse of decision E2's check and its messages in the doctor (E5):
// a proxy that cannot be reached, and one that inspects TLS with a
// certificate authority the folder does not hold, each fail the doctor's one
// request with the install's own refusal laid out as the project's message
// under the check line, with the doctor's own step after the install's, and
// the failure also keeps an error report for support, which the command that
// ran the doctor writes; the doctor itself changes nothing, and the folder's
// own file is still shown as trusted.
func TestDoctorAnswersAFailedRequestThroughTheSavedProxyWithTheInstallsMessage(t *testing.T) {
	authority := newTestAuthority(t, "___probe___ distribution authority")
	distribution := newFakeTLSDistribution(t, authority)
	installer, machine, docker := doctorMachine(t, distribution)
	doctorTrustFolder(t, machine, installer.Layout, map[string][]byte{"operator-ca.pem": []byte(authority.PEM)})
	target := checkTarget(t, distribution.baseURL)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	inspector := newTestAuthority(t, "___probe___ proxy inspection authority")
	inspectingCertificate, err := inspector.ServerCertificate(proxiedHost)
	if err != nil {
		t.Fatal(err)
	}
	inspecting := startConnectProxy(t, connectproxy.WithTLSInspection(&tls.Config{
		Certificates: []tls.Certificate{inspectingCertificate}, MinVersion: tls.VersionTLS12,
	}))

	for name, scenario := range map[string]struct {
		httpsProxy string
		code       string
		want       []string
	}{
		"an unreachable proxy": {
			"http://proxyuser:" + proxyTestPassword + "@" + unreachable,
			"outbound-proxy-unreachable",
			[]string{
				"The control plane could not reach its proxy server at http://[REDACTED]@" + unreachable + " on the way to " + target.Host + ".",
				"Check that the setting HTTPS_PROXY names the proxy this network uses and that the proxy is running",
				"If this network needs no proxy, leave HTTPS_PROXY out",
			},
		},
		"a proxy that inspects TLS with an authority the folder does not hold": {
			inspecting.URL("", ""),
			"outbound-proxy-certificate-untrusted",
			[]string{
				"The certificate of " + target.Host + " did not arrive intact through the proxy server at http://" + inspecting.Address() + ".",
				"Copy the proxy's certificate authority into " + installer.Layout.TrustedCertificateAuthoritiesDirectory(),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			saveDoctorProxy(t, machine, installer.Layout, scenario.httpsProxy, "")

			report := Doctor(context.Background(), docker, machine.Machine, installer.Layout, nil, &FakeKeeperUnit{})

			results := doctorResults(report.Checks)
			request := results[OutboundProxyCheckName]
			if request.OK || request.Fix == "" || request.Message == nil {
				t.Fatalf("the failed request must fail the check with a next step: %+v", request)
			}
			var failure *Failure
			if !errors.As(report.OutboundProxyFailure, &failure) || !failure.IsExpected ||
				!failure.AlsoReported || failure.Code != scenario.code {
				t.Fatalf("want the request's expected, reported refusal %s, got %v", scenario.code, report.OutboundProxyFailure)
			}
			shown := request.Message.Render()
			if assertOperatorMessageLayout(t, shown) {
				t.Errorf("the check names a report before the command wrote one:\n%s", shown)
			}
			for _, want := range append(scenario.want,
				"Nothing was changed and nothing was saved.", doctorAgainStep) {
				if !strings.Contains(shown, want) {
					t.Errorf("the check lacks %q:\n%s", want, shown)
				}
			}
			assertNoProxySecret(t, shown)
			if !results["trusted certificate authority operator-ca.pem"].OK {
				t.Errorf("the folder's own file is not still shown as trusted: %+v", results["trusted certificate authority operator-ca.pem"])
			}
			assertDoctorChangedNothing(t, docker)
		})
	}
}

// TestDoctorSaysWhenNoProxyIsSavedOrTheSoftwareReleaseURLNeedsNoProxy pins
// the two states in which no request is made (issue #348, E5): no forward
// proxy saved, and a saved proxy the software release URL does not go
// through -- a plain HTTP distribution service here -- which the install's
// own downloads do not take either, so no request is wasted on it.
func TestDoctorSaysWhenNoProxyIsSavedOrTheSoftwareReleaseURLNeedsNoProxy(t *testing.T) {
	distribution := newFakeDistribution(t)
	tunnel := startConnectProxy(t, connectproxy.WithBasicAuth("proxyuser", proxyTestPassword))
	plainHost := checkTarget(t, distribution.baseURL).Host
	redacted := "http://[REDACTED]@" + tunnel.Address()

	for name, scenario := range map[string]struct {
		httpsProxy string
		wantProxy  string
		wantURL    string
		wantDetail string
	}{
		"no proxy saved": {
			"", "none, every connection goes directly", "",
			"not made: no forward proxy is set",
		},
		"a proxy the software release URL does not go through": {
			tunnel.URL("proxyuser", proxyTestPassword), redacted, redacted,
			"not made: " + plainHost + " is reached without the proxy, so there is nothing to prove",
		},
	} {
		t.Run(name, func(t *testing.T) {
			// A machine of its own per scenario: one saves a proxy into
			// .env, and no scenario may see another's saved value.
			installer, machine, docker := doctorMachine(t, distribution)
			saveDoctorProxy(t, machine, installer.Layout, scenario.httpsProxy, "")

			report := Doctor(context.Background(), docker, machine.Machine, installer.Layout, nil, &FakeKeeperUnit{})

			results := doctorResults(report.Checks)
			if !results["outbound proxy"].OK || results["outbound proxy"].Detail != scenario.wantProxy {
				t.Errorf("the saved proxy is shown wrong: %+v", results["outbound proxy"])
			}
			if !results[OutboundProxyCheckName].OK || results[OutboundProxyCheckName].Detail != scenario.wantDetail {
				t.Errorf("the request is not said to be not made: %+v", results[OutboundProxyCheckName])
			}
			if scenario.wantURL == "" && report.OutboundProxyURL != nil {
				t.Errorf("no proxy is saved, the report still answers %v", report.OutboundProxyURL)
			}
			if scenario.wantURL != "" && (report.OutboundProxyURL == nil || *report.OutboundProxyURL != scenario.wantURL) {
				t.Errorf("the report's saved proxy address is %v, want %q", report.OutboundProxyURL, scenario.wantURL)
			}
			if tunnels := tunnel.Tunnels(); len(tunnels) != 0 {
				t.Fatalf("no request must go through the proxy, it tunneled %v", tunnels)
			}
			assertNoProxySecret(t, doctorShownText(report.Checks))
			assertDoctorChangedNothing(t, docker)
		})
	}
}

// TestDoctorRefusesASavedProxyThatIsNotAnAddress pins the saved-value case at
// the doctor: a value .env holds that is not a proxy address fails the check
// with the file and the one command that sets or removes it, laid out as the
// project's message under the check line with the doctor's own step after
// the install's, the value shown with its credentials removed, and no
// request is made through it; the refusal is an expected one that writes no
// report.
func TestDoctorRefusesASavedProxyThatIsNotAnAddress(t *testing.T) {
	installer, machine, docker := doctorMachine(t, newFakeDistribution(t))
	saveDoctorProxy(t, machine, installer.Layout, "___probe___user:___probe___password@", "10.0.0.1")

	report := Doctor(context.Background(), docker, machine.Machine, installer.Layout, nil, &FakeKeeperUnit{})

	results := doctorResults(report.Checks)
	check := results["outbound proxy"]
	if check.OK || check.Fix == "" || check.Message == nil {
		t.Fatalf("the saved value must fail the check with a next step: %+v", check)
	}
	shown := check.Message.Render()
	if assertOperatorMessageLayout(t, shown) {
		t.Errorf("an expected refusal that writes no report names one:\n%s", shown)
	}
	for _, want := range []string{
		"HTTPS_PROXY in " + installer.Layout.EnvironmentFile() + " is not a proxy address",
		"[REDACTED]@",
		"Write HTTPS_PROXY=http://<host>:<port> in /etc/onprem-ai/control-plane/config.env",
		"remove the line to go without a proxy",
		"Run sudo onprem-ai-ctl config apply",
		doctorAgainStep,
	} {
		if !strings.Contains(shown, want) {
			t.Errorf("the check lacks %q:\n%s", want, shown)
		}
	}
	assertNoProxySecret(t, shown)
	if !results[OutboundProxyCheckName].OK ||
		results[OutboundProxyCheckName].Detail != "not made: the saved proxy address is not valid" {
		t.Errorf("no request must be made through an invalid address: %+v", results[OutboundProxyCheckName])
	}
	if report.OutboundProxyURL == nil || *report.OutboundProxyURL != "[REDACTED]@" {
		t.Errorf("the report's saved proxy address is %v", report.OutboundProxyURL)
	}
	if report.OutboundProxyFailure != nil {
		t.Errorf("an expected refusal that writes no report kept a failure: %v", report.OutboundProxyFailure)
	}
}

// TestDoctorShowsEachTrustedCertificateAuthorityAndEachFileItCannotUse is
// decision C7 of issue #350 at the doctor: each file the folder trusts is
// shown with its certificate's subject and expiry, and each file it cannot
// use with the reason, by the folder's own rules; every failing file names
// the next step, and the same facts are the report's list, in name order.
func TestDoctorShowsEachTrustedCertificateAuthorityAndEachFileItCannotUse(t *testing.T) {
	installer, machine, docker := doctorMachine(t, newFakeDistribution(t))
	operatorCertificate := testCertificate(t, "___probe___ operator authority")
	doctorTrustFolder(t, machine, installer.Layout, map[string][]byte{
		"operator-ca.pem": operatorCertificate,
		"junk.pem":        []byte("not a certificate at all\n"),
		"notes.txt":       []byte("a note the folder must ignore\n"),
		"truncated.pem":   []byte("-----BEGIN CERTIFICATE-----\ntruncated\n"),
		".hidden.pem":     testCertificate(t, "___probe___ hidden authority"),
	})
	// A directory named like a certificate file: unreadable as a file
	// whatever the uid that runs the test.
	if err := os.Mkdir(filepath.Join(machine.Root, installer.Layout.TrustedCertificateAuthoritiesDirectory(), "unreadable.pem"), 0o755); err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(operatorCertificate)
	operatorCA, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	report := Doctor(context.Background(), docker, machine.Machine, installer.Layout, nil, &FakeKeeperUnit{})

	results := doctorResults(report.Checks)
	if !results["trusted certificate authority operator-ca.pem"].OK ||
		results["trusted certificate authority operator-ca.pem"].Detail != fmt.Sprintf("subject %s, expires %s",
			operatorCA.Subject.String(), operatorCA.NotAfter.Format(time.RFC3339)) {
		t.Errorf("the trusted file is not shown with its certificate: %+v", results["trusted certificate authority operator-ca.pem"])
	}
	trustedFolder := filepath.Join(machine.Root, installer.Layout.TrustedCertificateAuthoritiesDirectory())
	for name, want := range map[string]struct{ what, cause, fix string }{
		"trusted certificate authority junk.pem": {
			trustedFolder + "/junk.pem holds no PEM certificate.",
			"no -----BEGIN CERTIFICATE----- line in the file",
			"1. Convert it with: openssl x509 -inform der -in " + trustedFolder + "/junk.pem -out " + trustedFolder + "/junk.pem.pem",
		},
		"trusted certificate authority notes.txt": {
			trustedFolder + "/notes.txt is ignored.",
			"only files ending in .pem or .crt are read.",
			"1. Rename it to end in .pem or .crt, or take it out of the folder",
		},
		"trusted certificate authority truncated.pem": {
			trustedFolder + "/truncated.pem is not a valid certificate.",
			"bad end line: no -----END CERTIFICATE----- closes the CERTIFICATE block",
			"1. Copy the whole file again, or take it out of the folder",
		},
	} {
		check := results[name]
		if check.OK || check.Message == nil || check.Message.What != want.what || check.Detail != want.cause ||
			!strings.HasPrefix(check.Fix, want.fix) || !strings.Contains(check.Fix, "2. "+trustedFileRestartStep) {
			t.Errorf("%s is reported wrong:\n%+v\nwant %q, Cause %q and %q with the restart as the last step",
				name, check, want.what, want.cause, want.fix)
			continue
		}
		if assertOperatorMessageLayout(t, check.Message.Render()) {
			t.Errorf("%s names a report no command wrote:\n%s", name, check.Message.Render())
		}
	}
	unreadable := results["trusted certificate authority unreadable.pem"]
	if unreadable.OK || unreadable.Message == nil ||
		!strings.Contains(unreadable.Message.What, "unreadable.pem is not a regular file.") ||
		!strings.Contains(unreadable.Detail, "a link or a folder is not read") ||
		!strings.Contains(unreadable.Fix, "sudo cp --remove-destination") || !strings.Contains(unreadable.Fix, "sudo onprem-ai-ctl restart") {
		t.Errorf("the unreadable file is reported wrong: %+v", unreadable)
	}
	if strings.Contains(doctorShownText(report.Checks), ".hidden.pem") {
		t.Errorf("a dot file is named, want it skipped in silence:\n%s", doctorShownText(report.Checks))
	}
	wantFiles := []string{"junk.pem", "notes.txt", "operator-ca.pem", "truncated.pem", "unreadable.pem"}
	if len(report.TrustedCertificateAuthorities) != len(wantFiles) {
		t.Fatalf("the report lists %d files, want %d:\n%+v",
			len(report.TrustedCertificateAuthorities), len(wantFiles), report.TrustedCertificateAuthorities)
	}
	for position, want := range wantFiles {
		entry := report.TrustedCertificateAuthorities[position]
		if entry.File != want {
			t.Errorf("the report's file %d is %q, want %q (name order)", position, entry.File, want)
		}
	}
	operatorEntry := report.TrustedCertificateAuthorities[2]
	if operatorEntry.Subject != operatorCA.Subject.String() ||
		operatorEntry.Expiry != operatorCA.NotAfter.Format(time.RFC3339) || operatorEntry.Reason != "" {
		t.Errorf("the trusted file's entry is wrong: %+v", operatorEntry)
	}
	for _, entry := range append(report.TrustedCertificateAuthorities[:2], report.TrustedCertificateAuthorities[3:]...) {
		if entry.Subject != "" || entry.Expiry != "" || entry.Reason == "" {
			t.Errorf("an unusable file's entry is wrong: %+v", entry)
		}
	}
}

// TestDoctorNamesTheTrustedFoldersOwnState pins the folder's three states
// without a usable file: absent (a machine whose container engine has not
// made the mount's folder yet), empty, and one that cannot be read at all.
// Each is said as the folder's own reader says it, and the report's list is
// empty.
func TestDoctorNamesTheTrustedFoldersOwnState(t *testing.T) {
	for name, scenario := range map[string]struct {
		prepare func(t *testing.T, machine *testMachine, layout Layout)
		want    string
		fails   bool
	}{
		"the folder does not exist": {
			func(t *testing.T, machine *testMachine, layout Layout) {
				t.Helper()
				// The install made it; the operator removed it.
				if err := os.Remove(filepath.Join(machine.Root, layout.TrustedCertificateAuthoritiesDirectory())); err != nil {
					t.Fatal(err)
				}
			},
			"the folder does not exist, so the control plane trusts the public certificate authorities and the machine's trust store",
			false,
		},
		"the folder is empty": {
			nil,
			"the folder is empty, so the control plane trusts the public certificate authorities and the machine's trust store",
			false,
		},
		"the folder cannot be read": {
			func(t *testing.T, machine *testMachine, layout Layout) {
				t.Helper()
				// A regular file where the folder should be.
				if err := os.Remove(filepath.Join(machine.Root, layout.TrustedCertificateAuthoritiesDirectory())); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(machine.Root, layout.TrustedCertificateAuthoritiesDirectory()), []byte("not a folder\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			"",
			true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			// A machine of its own per state: each prepares the folder its
			// own way, and no state may see another's folder.
			installer, machine, docker := doctorMachine(t, newFakeDistribution(t))
			folder := filepath.Join(machine.Root, installer.Layout.TrustedCertificateAuthoritiesDirectory())
			if scenario.prepare != nil {
				scenario.prepare(t, machine, installer.Layout)
			}

			report := Doctor(context.Background(), docker, machine.Machine, installer.Layout, nil, &FakeKeeperUnit{})

			check := doctorResults(report.Checks)["trusted certificate authorities"]
			if check.OK != !scenario.fails {
				t.Fatalf("the folder's state is reported wrong: %+v", check)
			}
			if scenario.fails {
				shown := ""
				if check.Message != nil {
					shown = check.Message.Render()
				}
				if !strings.Contains(shown, folder+" is not a folder.") ||
					!strings.Contains(shown, "sudo install -d -m 0755 "+folder) ||
					!strings.Contains(check.Fix, doctorAgainStep) {
					t.Fatalf("the unreadable folder is reported wrong: %+v\n%s", check, shown)
				}
			} else if check.Detail != scenario.want {
				t.Fatalf("the folder's state is reported wrong: %+v", check)
			}
			if len(report.TrustedCertificateAuthorities) != 0 {
				t.Errorf("the report lists files the folder does not hold: %+v", report.TrustedCertificateAuthorities)
			}
		})
	}
}

// TestUninstallWithRemoveDataKeepsTheLockFileWhileItHoldsTheLock: a command
// that waits for the lock waits on the same file the uninstall holds; the file
// goes only after the uninstall released it (D13).
func TestUninstallWithRemoveDataKeepsTheLockFileWhileItHoldsTheLock(t *testing.T) {
	uninstaller, machine, docker := installedForUninstall(t)
	plan, _ := uninstaller.Plan(true)
	lockExisted := false
	docker.Fail = func(operation string) error {
		if operation == "remove --data" {
			lockExisted = machine.Exists(uninstaller.Layout.LockFile())
		}
		return nil
	}

	if err := uninstaller.Uninstall(context.Background(), plan); err != nil {
		t.Fatal(err)
	}

	if !lockExisted || machine.Exists(uninstaller.Layout.Directory) {
		t.Fatalf("the lock file existed during the removal: %t; the directory is gone: %t", lockExisted, !machine.Exists(uninstaller.Layout.Directory))
	}

	// The removal under the lock leaves the lock files and nothing else.
	again, machine, _ := installedForUninstall(t)
	if err := machine.WriteFile(again.Layout.LockFile(), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := again.removeAllButLock(); err != nil {
		t.Fatal(err)
	}
	if !machine.Exists(again.Layout.LockFile()) || machine.Exists(again.Layout.ComposeFile()) ||
		machine.Exists(again.Layout.ReleaseFile()) || machine.Exists(again.Layout.SecretsDirectory()) {
		t.Fatal("the removal under the lock must leave the lock file alone, and only it")
	}
}
