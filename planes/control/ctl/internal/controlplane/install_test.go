package controlplane

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane/testpki"
)

func TestTheFirstInstallWritesEverythingAndStartsTheStack(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")

	address, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha})

	if err != nil {
		t.Fatal(err)
	}
	if address != "https://10.0.4.10:3443/" {
		t.Errorf("the address to open is %q", address)
	}
	layout := installer.Layout
	if !strings.Contains(machine.read(t, layout.ComposeFile()), "the control plane of 4.5.0") {
		t.Error("the release's compose file is not in place")
	}
	if machine.read(t, layout.Program()) != "onprem-ai-ctl 4.5.0" || machine.mode(t, layout.Program()) != 0o755 {
		t.Error("the release's program is not in place, executable")
	}
	if !strings.Contains(machine.read(t, layout.ReleaseFile()), `"release": "4.5.0"`) ||
		!strings.Contains(machine.read(t, layout.ReleaseFile()), sha) {
		t.Errorf("the installed release is not recorded: %s", machine.read(t, layout.ReleaseFile()))
	}
	// The on-demand images are recorded for the control plane to start them;
	// the images every compose service runs are not.
	record, err := InstalledRelease(machine.Machine, layout)
	if err != nil {
		t.Fatal(err)
	}
	if len(record.OnDemandImages) != 1 || record.OnDemandImages[0].Component != "load-generator" ||
		record.OnDemandImages[0].Digest != "sha256:"+digest([]byte("load-generator 4.5.0")) {
		t.Errorf("the record's on-demand images are %+v", record.OnDemandImages)
	}
	for _, secret := range Secrets {
		path := filepath.Join(layout.SecretsDirectory(), secret.Name)
		if machine.mode(t, path) != 0o400 || machine.owners[path] != secret.Owner {
			t.Errorf("%s: mode %o, owner %d; want 0400 and %d", secret.Name, machine.mode(t, path), machine.owners[path], secret.Owner)
		}
		if (secret.Generate == nil) != (machine.read(t, path) == "") {
			t.Errorf("%s: generated %q", secret.Name, machine.read(t, path))
		}
	}
	key := machine.read(t, filepath.Join(layout.SecretsDirectory(), gatewayKey))
	if !strings.HasPrefix(key, "onprem-cp-") || machine.read(t, filepath.Join(layout.SecretsDirectory(), gatewayKeyDigest)) != digest([]byte(key)) {
		t.Error("the API gateway's key and its digest are not a pair")
	}
	if machine.mode(t, layout.SecretsDirectory()) != 0o700 || machine.mode(t, layout.Directory) != 0o755 ||
		machine.mode(t, layout.StateDirectory()) != 0o755 || machine.mode(t, layout.SettingsFile()) != 0o600 ||
		machine.mode(t, layout.EnvironmentFile()) != 0o600 || machine.mode(t, layout.TLSDirectory()) != 0o700 {
		t.Error("a directory or config file has the wrong mode")
	}
	settings := machine.read(t, layout.SettingsFile())
	password := machine.read(t, filepath.Join(layout.SecretsDirectory(), "postgres_password"))
	if !strings.Contains(settings, "onprem_ai:"+password+"@postgres") || strings.Contains(settings, "CONTROL_PLANE_NODE_ID=") {
		t.Errorf("settings.env does not carry the database password, or carries the machine's identity:\n%s", settings)
	}
	identity := machine.read(t, layout.MachineIdentityFile())
	if !regexp.MustCompile(`(?m)^CONTROL_PLANE_NODE_ID=[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(identity) ||
		strings.Contains(identity, password) || machine.mode(t, layout.MachineIdentityFile()) != 0o644 {
		t.Errorf("machine.env does not carry one identity and nothing secret:\n%s", identity)
	}
	environment := machine.read(t, layout.EnvironmentFile())
	for _, want := range []string{"API_HTTPS_PORT=443", "ADMIN_HTTPS_PORT=3443",
		"CONTROL_PLANE_INSTALL_DIRECTORY=" + testDirectory, "SOFTWARE_RELEASE_URL=" + distribution.server.URL} {
		if !strings.Contains(environment, want) {
			t.Errorf(".env lacks %q:\n%s", want, environment)
		}
	}
	// The running control plane detects the machine's addresses itself
	// (the machine-address-detector service); the installer only prints one.
	if strings.Contains(environment, "10.0.4.10") || strings.Contains(environment, "MACHINE_ADDRESSES") {
		t.Errorf(".env carries the machine's addresses:\n%s", environment)
	}
	if address != "https://10.0.4.10:3443/" {
		t.Errorf("the install prints %q, want the machine's first IPv4 address", address)
	}
	if !docker.Ran("pull") ||
		!docker.Ran("start") {
		t.Errorf("the stack was not pulled and started: %v", docker.Calls)
	}
	if docker.Ran("edge-certificate-writer") {
		t.Error("a certificate check ran without certificate files")
	}
}

// A machine installed before machine.env existed keeps its identity: the
// install moves CONTROL_PLANE_NODE_ID from settings.env to machine.env, and
// settings.env keeps everything else.
func TestInstallingMovesAnExistingIdentityFromTheSettingsToMachineEnv(t *testing.T) {
	installer, machine, _, distribution := newTestInstaller(t)
	first := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: first}); err != nil {
		t.Fatal(err)
	}
	layout := installer.Layout
	const earlier = "11111111-2222-4333-8444-555555555555"
	settings := machine.read(t, layout.SettingsFile())
	older := settings + "CONTROL_PLANE_NODE_ID=" + earlier + "\n"
	if err := machine.WriteFile(layout.SettingsFile(), []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := machine.WriteFile(layout.MachineIdentityFile(), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: first}); err != nil {
		t.Fatal(err)
	}
	if identity := machine.read(t, layout.MachineIdentityFile()); !strings.Contains(identity, "CONTROL_PLANE_NODE_ID="+earlier+"\n") {
		t.Errorf("machine.env does not keep the machine's earlier identity:\n%s", identity)
	}
	if after := machine.read(t, layout.SettingsFile()); after != settings {
		t.Errorf("settings.env should keep everything but the identity:\n%s", after)
	}
}

func TestInstallingAgainKeepsEverySecretTheSettingsAndTheMachinesOwnValues(t *testing.T) {
	installer, machine, _, distribution := newTestInstaller(t)
	first := distribution.publish(t, "4.5.0")
	machine.withConfigFile(t, installer.Layout, "API_HTTPS_PORT=8443\nADMIN_HTTPS_PORT=9443\n")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: first}); err != nil {
		t.Fatal(err)
	}
	layout := installer.Layout
	machine.withoutConfigFile(t, layout)
	before := map[string]string{}
	for _, secret := range Secrets {
		before[secret.Name] = machine.read(t, filepath.Join(layout.SecretsDirectory(), secret.Name))
	}
	settings := machine.read(t, layout.SettingsFile())
	identity := machine.read(t, layout.MachineIdentityFile())
	environment := machine.read(t, layout.EnvironmentFile()) + "UPDATE_JOB_EXTRA_HOSTS=registry.internal:10.0.0.9\nEDGE_TRUSTED_ROUTER_ADDRESSES=10.0.0.1\nADMIN_TRUSTED_PROXY_ADDRESSES=10.0.0.2\n"
	environment = strings.ReplaceAll(environment, "UPDATE_JOB_EXTRA_HOSTS=\n", "")
	environment = strings.ReplaceAll(environment, "API_TRUSTED_PROXY_ADDRESSES=\n", "")
	environment = strings.ReplaceAll(environment, "ADMIN_TRUSTED_PROXY_ADDRESSES=\n", "")
	if err := machine.WriteFile(layout.EnvironmentFile(), []byte(environment), 0o600); err != nil {
		t.Fatal(err)
	}
	// Installing again puts the installed release back: the same release, with
	// no address named, keeps every choice of the first install.
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: first}); err != nil {
		t.Fatal(err)
	}

	for _, secret := range Secrets {
		if after := machine.read(t, filepath.Join(layout.SecretsDirectory(), secret.Name)); after != before[secret.Name] {
			t.Errorf("%s was replaced", secret.Name)
		}
	}
	if machine.read(t, layout.SettingsFile()) != settings {
		t.Error("settings.env was replaced")
	}
	if machine.read(t, layout.MachineIdentityFile()) != identity {
		t.Error("machine.env was replaced: the machine's identity changed")
	}
	after := machine.read(t, layout.EnvironmentFile())
	for _, want := range []string{"API_HTTPS_PORT=8443", "ADMIN_HTTPS_PORT=9443", "UPDATE_JOB_EXTRA_HOSTS=registry.internal:10.0.0.9",
		"API_TRUSTED_PROXY_ADDRESSES=10.0.0.1", "ADMIN_TRUSTED_PROXY_ADDRESSES=10.0.0.2"} {
		if !strings.Contains(after, want) {
			t.Errorf("installing again lost %q:\n%s", want, after)
		}
	}
	if strings.Contains(after, "EDGE_TRUSTED_ROUTER_ADDRESSES") {
		t.Error("the v4.0.0 router setting is written again under its old name")
	}
}

// TestTheInstallWritesTheOutboundProxyAndKeepsItLikeTheMachinesOwnValues
// pins the .env rules of the two proxy flags (issue #348, E1): a run that
// resolves a proxy writes HTTPS_PROXY and NO_PROXY, a later run without the
// flags keeps both, an empty proxy removes HTTPS_PROXY alone, and a new
// exceptions list replaces the saved one, never merges into it.
func TestTheInstallWritesTheOutboundProxyAndKeepsItLikeTheMachinesOwnValues(t *testing.T) {
	installer, machine, _, distribution := newTestInstaller(t)
	first := distribution.publish(t, "4.5.0")
	install := func(options InstallOptions) string {
		t.Helper()
		if _, err := installer.Install(context.Background(), options); err != nil {
			t.Fatal(err)
		}
		// A machine without the config file: the options choose.
		machine.withoutConfigFile(t, installer.Layout)
		return machine.read(t, installer.Layout.EnvironmentFile())
	}
	proxy := func(httpsProxy, noProxy string) *OutboundProxy {
		t.Helper()
		resolved, err := NewOutboundProxy(httpsProxy, noProxy, testProxySource, savedOutboundProxyFixSteps())
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}

	firstEnvironment := install(InstallOptions{Release: "4.5.0", ManifestSHA256: first,
		OutboundProxy: proxy("http://___probe___user:___probe___password@10.0.0.9:3128", "10.0.0.1,.internal.example.test")})
	for _, want := range []string{
		"HTTPS_PROXY=http://___probe___user:___probe___password@10.0.0.9:3128\n",
		"NO_PROXY=10.0.0.1,.internal.example.test\n",
	} {
		if !strings.Contains(firstEnvironment, want) {
			t.Errorf(".env lacks %q:\n%s", want, firstEnvironment)
		}
	}

	// A run that passes no flag gives nil and keeps both settings, the way
	// it keeps UPDATE_JOB_EXTRA_HOSTS.
	if kept := install(InstallOptions{Release: "4.5.0", ManifestSHA256: first}); kept != firstEnvironment {
		t.Errorf("a run without the flags must keep the proxy settings:\n%s", kept)
	}

	// An empty proxy removes HTTPS_PROXY; the exceptions it did not name
	// stay.
	withoutProxy := install(InstallOptions{Release: "4.5.0", ManifestSHA256: first,
		OutboundProxy: proxy("", "10.0.0.1,.internal.example.test")})
	if strings.Contains(withoutProxy, "HTTPS_PROXY=") {
		t.Errorf("an empty value must remove the proxy:\n%s", withoutProxy)
	}
	if !strings.Contains(withoutProxy, "NO_PROXY=10.0.0.1,.internal.example.test\n") {
		t.Errorf("the exceptions must stay:\n%s", withoutProxy)
	}

	// A new exceptions list replaces the saved one (E1: replaced, never
	// merged).
	if replaced := install(InstallOptions{Release: "4.5.0", ManifestSHA256: first,
		OutboundProxy: proxy("", "10.0.0.2")}); !strings.Contains(replaced, "NO_PROXY=10.0.0.2\n") ||
		strings.Contains(replaced, "10.0.0.1") || strings.Contains(replaced, ".internal.example.test") {
		t.Errorf("the exceptions list must be replaced, not merged:\n%s", replaced)
	}
}

// TestInstallRefusesAnotherReleaseOverAnInstalledControlPlane is decision L1
// (docs/proposals/cli-names.md): installing another release over a running
// control plane would skip the database update and the automatic return of an
// update. The refusal names exactly the two ways that work and changes nothing.
func TestInstallRefusesAnotherReleaseOverAnInstalledControlPlane(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	first := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: first}); err != nil {
		t.Fatal(err)
	}
	compose := machine.read(t, installer.Layout.ComposeFile())
	docker.Calls = nil
	second := distribution.publish(t, "4.5.1")

	_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.1", ManifestSHA256: second})

	var failure *Failure
	if !errors.As(err, &failure) || !failure.IsExpected || failure.Code != "another-release-installed" {
		t.Fatalf("want the expected refusal another-release-installed, got %v", err)
	}
	for _, want := range []string{
		"written by release 4.5.0",
		"onprem-ai-ctl update, which takes the steps the release server names",
		"sh -s -- --release 4.5.0",
		"onprem-ai-ctl uninstall --remove-data, then the same one-line installer",
		"deletes all of the control plane's data",
		"nothing was changed",
	} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, failure.Message)
		}
	}
	if strings.Contains(failure.Message, "update --release") || strings.Contains(failure.Message, "onprem-ai-ctl install --release") {
		t.Errorf("the refusal names an update to a release of the operator's choosing:\n%s", failure.Message)
	}
	if machine.read(t, installer.Layout.ComposeFile()) != compose || len(docker.Calls) != 0 {
		t.Errorf("a refused install changed the compose file or ran docker: %v", docker.Calls)
	}
}

func TestASecretThatLostItsOwnerIsGivenItBackAndAnEmptyOneIsMadeAgain(t *testing.T) {
	installer, machine, _, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	layout := installer.Layout
	if err := machine.WriteFile(filepath.Join(layout.SecretsDirectory(), "session_key"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := machine.WriteFile(filepath.Join(layout.SecretsDirectory(), "oidc_client_secret"), []byte("the operator's"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}

	if machine.read(t, filepath.Join(layout.SecretsDirectory(), "session_key")) == "" {
		t.Error("an empty generated secret was not made again")
	}
	if machine.read(t, filepath.Join(layout.SecretsDirectory(), "oidc_client_secret")) != "the operator's" ||
		machine.mode(t, filepath.Join(layout.SecretsDirectory(), "oidc_client_secret")) != 0o400 {
		t.Error("the operator's secret was changed, or not secured")
	}
}

func TestAReleaseThatDoesNotMatchItsDigestChangesNothing(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	distribution.publish(t, "4.5.0")

	_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: strings.Repeat("0", 64)})

	var failure *Failure
	if !errors.As(err, &failure) || failure.IsExpected || failure.Code != "release-manifest-digest-mismatch" {
		t.Fatalf("want the unexpected digest mismatch, got %v", err)
	}
	if machine.Exists(installer.Layout.Directory) || docker.Ran("--project-name") {
		t.Error("something was written or started for a release that did not match")
	}
}

// TestAConfigFileWithAMistakeStopsTheInstallBeforeAnythingIsWritten: the
// refusal names each line and what to write.
func TestAConfigFileWithAMistakeStopsTheInstallBeforeAnythingIsWritten(t *testing.T) {
	for name, scenario := range map[string]struct{ content, want string }{
		"equal ports":            {"API_HTTPS_PORT=3443\n", "API_HTTPS_PORT and ADMIN_HTTPS_PORT are both 3443"},
		"a port too large":       {"ADMIN_HTTPS_PORT=70000\n", "line 1: ADMIN_HTTPS_PORT=70000 is not a port"},
		"an address with a port": {"\nADMIN_ADDRESS=192.0.2.10:3443\n", "line 2: ADMIN_ADDRESS=192.0.2.10:3443 holds a port: write ADMIN_ADDRESS=192.0.2.10 and ADMIN_HTTPS_PORT=3443"},
		"two names, two values":  {"INFERENCE_PORT=443\nAPI_HTTPS_PORT=8443\n", "keep only the line with API_HTTPS_PORT"},
	} {
		t.Run(name, func(t *testing.T) {
			installer, machine, docker, distribution := newTestInstaller(t)
			machine.withConfigFile(t, installer.Layout, scenario.content)
			_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: distribution.publish(t, "4.5.0")})
			var failure *Failure
			if !errors.As(err, &failure) || !failure.IsExpected || !strings.Contains(failure.Message, scenario.want) {
				t.Fatalf("want an expected refusal with %q, got %v", scenario.want, err)
			}
			if machine.Exists(installer.Layout.Directory) || len(docker.Calls) != 0 {
				t.Error("something was written or run before the refusal")
			}
		})
	}
}

func TestCertificateFilesAreCheckedBeforeAnythingIsWritten(t *testing.T) {
	certificate := filepath.Join(t.TempDir(), "certificate.pem")
	if err := os.WriteFile(certificate, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, options := range map[string]InstallOptions{
		"only one tls file": {TLSCertificateFile: certificate},
		"no pem":            {TLSCertificateFile: certificate, TLSPrivateKeyFile: certificate},
		"a relative path":   {TLSCertificateFile: "certificate.pem", TLSPrivateKeyFile: "key.pem"},
	} {
		t.Run(name, func(t *testing.T) {
			installer, machine, docker, distribution := newTestInstaller(t)
			options.Release, options.ManifestSHA256 = "4.5.0", distribution.publish(t, "4.5.0")
			_, err := installer.Install(context.Background(), options)
			var failure *Failure
			if !errors.As(err, &failure) || !failure.IsExpected {
				t.Fatalf("want an expected refusal, got %v", err)
			}
			if machine.Exists(installer.Layout.Directory) || len(docker.Calls) != 0 {
				t.Error("something was written or run before the refusal")
			}
		})
	}
}

func TestProvidedCertificateFilesAreCopiedAndCheckedBeforeTheStackServes(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	directory := t.TempDir()
	certificate, key := filepath.Join(directory, "certificate.pem"), filepath.Join(directory, "key.pem")
	_ = os.WriteFile(certificate, []byte("-----BEGIN CERTIFICATE-----\nAA\n-----END CERTIFICATE-----\n"), 0o600)
	_ = os.WriteFile(key, []byte("-----BEGIN PRIVATE KEY-----\nAA\n-----END PRIVATE KEY-----\n"), 0o600)
	docker.Answer = func(command string) string {
		if strings.Contains(command, "check-provisioned") {
			return "The certificate is valid for 10.0.4.10."
		}
		return ""
	}

	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha, TLSCertificateFile: certificate, TLSPrivateKeyFile: key}); err != nil {
		t.Fatal(err)
	}

	tls := installer.Layout.TLSDirectory()
	for _, name := range []string{"certificate.pem", "private-key.pem", "source-paths.env"} {
		path := filepath.Join(tls, name)
		if machine.mode(t, path) != 0o400 || machine.owners[path] != ControlPlaneUID {
			t.Errorf("%s: mode %o owner %d", name, machine.mode(t, path), machine.owners[path])
		}
	}
	if !strings.Contains(machine.read(t, filepath.Join(tls, "source-paths.env")), "TLS_CERTIFICATE_FILE="+certificate) {
		t.Error("where the files came from is not recorded")
	}
	detected, checked, started := -1, -1, -1
	for index, call := range docker.Calls {
		if call == "start machine-address-detector" {
			detected = index
		}
		if strings.Contains(call, "check-provisioned") {
			checked = index
		}
		if call == "start" {
			started = index
		}
	}
	if detected < 0 || checked < detected || started < checked {
		t.Errorf("the machine's addresses are not detected before the certificate is checked, or the check is not before the stack starts: %v", docker.Calls)
	}
}

func TestAMachineWhoseAddressesAreNotDetectedStopsTheCertificateCheckWithTheReason(t *testing.T) {
	installer, _, docker, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	directory := t.TempDir()
	certificate, key := filepath.Join(directory, "c.pem"), filepath.Join(directory, "k.pem")
	_ = os.WriteFile(certificate, []byte("-----BEGIN CERTIFICATE-----\n"), 0o600)
	_ = os.WriteFile(key, []byte("-----BEGIN PRIVATE KEY-----\n"), 0o600)
	docker.Fail = func(command string) error {
		if command == "start machine-address-detector" {
			return errors.New("container onprem-ai-control-plane-machine-address-detector-1 is unhealthy")
		}
		return nil
	}

	_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha, TLSCertificateFile: certificate, TLSPrivateKeyFile: key})

	var failure *Failure
	if !errors.As(err, &failure) || !failure.IsExpected || failure.Code != "machine-addresses-not-detected" ||
		!strings.Contains(err.Error(), "is unhealthy") || !strings.Contains(err.Error(), "logs machine-address-detector") ||
		!strings.Contains(err.Error(), "your data is kept") {
		t.Fatalf("want the expected failure with docker's reason and the next step, got %v", err)
	}
	if docker.Ran("check-provisioned") || slices.Contains(docker.Calls, "start") {
		t.Errorf("the certificate was checked or the stack started without the machine's addresses: %v", docker.Calls)
	}
}

func TestARefusedCertificateStopsTheInstallWithTheControlPlanesReason(t *testing.T) {
	installer, _, docker, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	directory := t.TempDir()
	certificate, key := filepath.Join(directory, "c.pem"), filepath.Join(directory, "k.pem")
	_ = os.WriteFile(certificate, []byte("-----BEGIN CERTIFICATE-----\n"), 0o600)
	_ = os.WriteFile(key, []byte("-----BEGIN EC PRIVATE KEY-----\n"), 0o600)
	docker.Fail = func(command string) error {
		if strings.Contains(command, "check-provisioned") {
			return errors.New("the certificate does not name 10.0.4.10")
		}
		return nil
	}

	_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha, TLSCertificateFile: certificate, TLSPrivateKeyFile: key})

	if err == nil || !strings.Contains(err.Error(), "does not name 10.0.4.10") || slices.Contains(docker.Calls, "start") {
		t.Fatalf("want the refusal with its reason and no start, got %v", err)
	}
}

func TestAStackThatDoesNotBecomeHealthySaysWhereToLookAndKeepsTheData(t *testing.T) {
	installer, _, docker, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	docker.Fail = func(command string) error {
		if command == "start" {
			return errors.New("container onprem-ai-control-plane-backend-1 is unhealthy")
		}
		return nil
	}

	_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha})

	if err == nil || !strings.Contains(err.Error(), "backend-1 is unhealthy") || !strings.Contains(err.Error(), "your data is kept") ||
		!strings.Contains(err.Error(), "logs <service>") {
		t.Fatalf("the failure must keep docker's reason and name the next step: %v", err)
	}
}

func TestTheCommandLinkIsPlacedAndAForeignOneLeftAlone(t *testing.T) {
	machine := newTestMachine(t)
	target := testDirectory + "/bin/onprem-ai-ctl"
	if err := machine.PlaceLink("/usr/local/bin/onprem-ai-ctl", target, testDirectory); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.Readlink(filepath.Join(machine.Root, "/usr/local/bin/onprem-ai-ctl")); got != target {
		t.Fatalf("link -> %q", got)
	}
	foreign := filepath.Join(machine.Root, "/usr/bin/onprem-ai-ctl")
	_ = os.MkdirAll(filepath.Dir(foreign), 0o755)
	_ = os.Symlink("/opt/somebody-else/onprem-ai-ctl", foreign)
	if err := machine.PlaceLink("/usr/bin/onprem-ai-ctl", target, testDirectory); err == nil || !strings.Contains(err.Error(), "left") {
		t.Fatalf("a foreign link must be left with the reason, got %v", err)
	}
	if got, _ := os.Readlink(foreign); got != "/opt/somebody-else/onprem-ai-ctl" {
		t.Error("the foreign link was replaced")
	}
}

// TestTheAddressesAndThePortsOfTheConfigFileReachTheServices: a config file
// written before the first install is read, and stays as it is. The addresses
// go to the control plane's services, the ports to the compose file, and the
// install prints the address of the web UI.
func TestTheAddressesAndThePortsOfTheConfigFileReachTheServices(t *testing.T) {
	for name, example := range map[string]struct {
		config, wantAddress    string
		wantPorts, wantService []string
	}{
		"every address and port": {
			"# our settings\nAPI_ADDRESS=ai.example.test\nAPI_HTTPS_PORT=8443\nNODE_CONNECT_ADDRESS=192.0.2.10\nADMIN_ADDRESS=admin.example.test\nADMIN_HTTPS_PORT=9443\n",
			"https://admin.example.test:9443/", []string{"API_HTTPS_PORT=8443", "ADMIN_HTTPS_PORT=9443"},
			[]string{"API_ADDRESS=ai.example.test", "NODE_CONNECT_ADDRESS=192.0.2.10", "ADMIN_ADDRESS=admin.example.test"}},
		"the web UI on the API's address": {
			"API_ADDRESS=[fd00::5]\n", "https://[fd00::5]:3443/", []string{"API_HTTPS_PORT=443", "ADMIN_HTTPS_PORT=3443"}, []string{"API_ADDRESS=fd00::5"}},
		"a port alone": {
			"API_HTTPS_PORT=8443\n", "https://10.0.4.10:3443/", []string{"API_HTTPS_PORT=8443", "ADMIN_HTTPS_PORT=3443"}, nil},
		"the earlier names": {
			"API_GATEWAY_PUBLIC_BASE_URL=https://ai.example.test:8443\nINFERENCE_PORT=8443\nCONTROL_PLANE_PORT=9443\nCONTROL_PLANE_ADDRESS=192.0.2.10\n",
			"https://ai.example.test:9443/", []string{"API_HTTPS_PORT=8443", "ADMIN_HTTPS_PORT=9443"},
			[]string{"API_ADDRESS=ai.example.test", "NODE_CONNECT_ADDRESS=192.0.2.10"}},
	} {
		t.Run(name, func(t *testing.T) {
			installer, machine, _, distribution := newTestInstaller(t)
			machine.withConfigFile(t, installer.Layout, example.config)
			options := InstallOptions{Release: "4.5.0", ManifestSHA256: distribution.publish(t, "4.5.0")}
			address, err := installer.Install(context.Background(), options)
			if err != nil {
				t.Fatal(err)
			}
			if address != example.wantAddress {
				t.Errorf("the install prints %q, want %q", address, example.wantAddress)
			}
			environment, services := machine.read(t, installer.Layout.EnvironmentFile()), machine.read(t, installer.Layout.SettingsFile())
			for _, want := range example.wantPorts {
				if !strings.Contains(environment, "\n"+want+"\n") {
					t.Errorf("config.generated.env lacks %s:\n%s", want, environment)
				}
			}
			for _, want := range append(example.wantService, "DATABASE_URL=") {
				if !strings.Contains(services, "\n"+want) {
					t.Errorf("backend.generated.env lacks %s:\n%s", want, services)
				}
			}
			if count := strings.Count(services, "_ADDRESS="); count != len(example.wantService) {
				t.Errorf("backend.generated.env names %d addresses, want %d:\n%s", count, len(example.wantService), services)
			}
			if after := machine.read(t, installer.Layout.AdministratorConfigFile()); after != example.config {
				t.Errorf("the install changed the config file:\n%s", after)
			}
			// Installing again changes nothing.
			if _, err := installer.Install(context.Background(), options); err != nil {
				t.Fatal(err)
			}
			if machine.read(t, installer.Layout.EnvironmentFile()) != environment || machine.read(t, installer.Layout.SettingsFile()) != services {
				t.Error("installing again changed the generated files")
			}
		})
	}
}

// TestInstallingAgainWithoutAConfigFileKeepsThePorts: a machine installed
// before the config file existed has its ports in the generated file alone.
func TestInstallingAgainWithoutAConfigFileKeepsThePorts(t *testing.T) {
	installer, machine, _, distribution := newTestInstaller(t)
	options := InstallOptions{Release: "4.5.0", ManifestSHA256: distribution.publish(t, "4.5.0")}
	machine.withConfigFile(t, installer.Layout, "API_HTTPS_PORT=8443\nSOFTWARE_RELEASE_URL="+distribution.baseURL+"\n")
	if _, err := installer.Install(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	machine.withoutConfigFile(t, installer.Layout)
	settings, environment := machine.read(t, installer.Layout.SettingsFile()), machine.read(t, installer.Layout.EnvironmentFile())
	if _, err := installer.Install(context.Background(), options); err != nil {
		t.Fatal(err)
	}
	if kept := machine.read(t, installer.Layout.SettingsFile()); kept != settings {
		t.Fatalf("installing again changed backend.generated.env:\n%s", kept)
	}
	if kept := machine.read(t, installer.Layout.EnvironmentFile()); kept != environment || !strings.Contains(kept, "API_HTTPS_PORT=8443\n") {
		t.Fatalf("installing again changed the ports:\n%s", kept)
	}
}

func TestTheInstallWritesAnOverrideNoticeAndKeepsAnOperatorsFile(t *testing.T) {
	installer, machine, _, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	layout := installer.Layout

	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	notice := machine.read(t, layout.OverrideFile())
	for _, line := range strings.Split(strings.TrimSpace(notice), "\n") {
		if !strings.HasPrefix(line, "#") {
			t.Fatalf("the notice has a line that is not a comment, which compose would read: %q", line)
		}
	}
	if !strings.Contains(notice, "Do not put settings in this file.") ||
		!strings.Contains(notice, "/etc/onprem-ai/control-plane/config.env") {
		t.Errorf("the notice does not say where settings belong:\n%s", notice)
	}

	operators := "services:\n  backend:\n    extra_hosts: [\"git.example.invalid:192.0.2.10\"]\n"
	if err := machine.WriteFile(layout.OverrideFile(), []byte(operators), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	if machine.read(t, layout.OverrideFile()) != operators {
		t.Error("the install changed an operator's compose.override.yaml")
	}
}

// TestAnInstallWhoseImagesCannotBeDownloadedChangesNothing: the release is
// staged and its images downloaded before it becomes the installed one, so a
// failed download leaves the installed compose file and its record as they
// were (D10).
func TestAnInstallWhoseImagesCannotBeDownloadedChangesNothing(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	first := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: first}); err != nil {
		t.Fatal(err)
	}
	installedCompose := machine.read(t, installer.Layout.ComposeFile())
	installedRecord := machine.read(t, installer.Layout.ReleaseFile())
	if err := machine.WriteFile(installer.Layout.ComposeFile(), []byte(installedCompose+"# changed by hand\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	docker.Reset()
	docker.Fail = func(operation string) error {
		if strings.HasPrefix(operation, "pull") {
			return errors.New("___probe___ the registry did not answer")
		}
		return nil
	}

	_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: first})

	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != "images-not-downloaded" || !failure.IsExpected || !failure.AlsoReported {
		t.Fatalf("want the expected, reported images-not-downloaded, got %v", err)
	}
	if !strings.HasPrefix(failure.Message, "Could not download the images of 4.5.0 from r.\nCause:   ___probe___ the registry did not answer\n") ||
		!strings.Contains(failure.Message, "Fix:     1. ") {
		t.Fatalf("the message is not the layout with the engine's own words:\n%s", failure.Message)
	}
	if !strings.Contains(docker.Calls[slices.IndexFunc(docker.Calls, func(c string) bool { return strings.HasPrefix(c, "pull") })], "compose.next.yaml") {
		t.Fatalf("the images were not pulled with the staged release: %v", docker.Calls)
	}
	if machine.read(t, installer.Layout.ComposeFile()) != installedCompose+"# changed by hand\n" ||
		machine.read(t, installer.Layout.ReleaseFile()) != installedRecord || machine.Exists(installer.Layout.NextComposeFile()) {
		t.Fatal("a failed download changed the installed pair, or left compose.next.yaml")
	}
}

// TestWriteFileNeverSharesAStagingFile: two writers of one path at the same
// time each stage their own file; the path holds one of the two contents
// whole, and no staging file is left (D13).
func TestWriteFileNeverSharesAStagingFile(t *testing.T) {
	machine := newTestMachine(t)
	path := "/opt/onprem-ai/control-plane/state/keeper.json"
	var group sync.WaitGroup
	for writer := range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			if err := machine.WriteFile(path, []byte(strings.Repeat(fmt.Sprint(writer), 4096)), 0o640); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	content := machine.read(t, path)
	if len(content) != 4096 || strings.Count(content, content[:1]) != 4096 {
		t.Fatal("the file holds a mix of two writes")
	}
	entries, _ := os.ReadDir(filepath.Dir(filepath.Join(machine.Root, path)))
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("a staging file was left: %s", entry.Name())
		}
	}
	if machine.mode(t, path) != 0o640 {
		t.Fatalf("mode %o", machine.mode(t, path))
	}
}

// proxyForInstall is the run's proxy as the install command resolves it from
// the flags' values.
func proxyForInstall(t *testing.T, httpsProxy, noProxy string) *OutboundProxy {
	t.Helper()
	proxy, err := NewOutboundProxy(httpsProxy, noProxy, testProxySource, savedOutboundProxyFixSteps())
	if err != nil {
		t.Fatal(err)
	}
	return proxy
}

// operatorAuthorities puts one certificate authority into the machine's
// trusted-certificate-authorities folder, as the operator does.
func operatorAuthorities(t *testing.T, machine *testMachine, authority *testpki.Authority) {
	t.Helper()
	folder := filepath.Join(machine.Root, Layout{}.TrustedCertificateAuthoritiesDirectory())
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "operator-ca.pem"), []byte(authority.PEM), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestTheInstallProvesANewProxyBeforeItWritesAnything is decision E2's stop:
// a proxy this run would save with a first value, or one that differs from
// the saved pair, is proven by one request to the software release URL
// through it before anything is written. A proxy that cannot be reached
// stops the install with the reason and the next step, and nothing is
// changed and nothing is saved.
func TestTheInstallProvesANewProxyBeforeItWritesAnything(t *testing.T) {
	authority, err := testpki.NewAuthority("___probe___ distribution authority")
	if err != nil {
		t.Fatal(err)
	}
	distribution := newFakeTLSDistribution(t, authority)
	installer, machine, docker, distribution := newTestInstallerOver(t, distribution)
	operatorAuthorities(t, machine, authority)
	sha := distribution.publish(t, "4.5.0")
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	var said []string
	installer.Say = func(format string, arguments ...any) { said = append(said, fmt.Sprintf(format, arguments...)) }

	_, err = installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha,
		OutboundProxy: proxyForInstall(t, "http://___probe___user:___probe___password@"+unreachable, "")})

	var failure *Failure
	if !errors.As(err, &failure) || !failure.IsExpected || !failure.AlsoReported || failure.Code != "outbound-proxy-unreachable" {
		t.Fatalf("want the expected, reported refusal outbound-proxy-unreachable, got %v", err)
	}
	if strings.Contains(failure.Message, "___probe___password") {
		t.Errorf("the refusal shows the proxy password:\n%s", failure.Message)
	}
	want := fmt.Sprintf("Testing the forward proxy http://[REDACTED]@%s with one request to %s",
		unreachable, strings.TrimPrefix(distribution.baseURL, "https://"))
	if !slices.Contains(said, want) {
		t.Errorf("the install does not say the one request it makes:\n%v", said)
	}
	// The stop comes before anything is written: there is no install
	// directory, and the stack never ran.
	if _, err := os.Lstat(filepath.Join(machine.Root, testDirectory)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the stopped install wrote the install directory (%v), want none", err)
	}
	if docker.Ran("pull") || docker.Ran("start") || docker.Ran("validate") {
		t.Errorf("the stopped install ran the stack: %v", docker.Calls)
	}
}

// TestTheInstallSavesAProxyThatCarriedTheRequestAndProvesANewValueAgain is
// decision E2's whole life at the install: through a proxy that carries the
// one request, and with the operator's own certificate authority trusted in
// addition to the machine's system roots, the install completes and saves
// the pair; a later run with the same value does not prove it again, because
// the run that saved it did (the proxy may since be gone); a later run with
// a new value proves that one; and a destination the new exceptions list
// names is not proven at all, because the install's own request to it never
// takes the proxy.
func TestTheInstallSavesAProxyThatCarriedTheRequestAndProvesANewValueAgain(t *testing.T) {
	authority, err := testpki.NewAuthority("___probe___ distribution authority")
	if err != nil {
		t.Fatal(err)
	}
	distribution := newFakeTLSDistribution(t, authority)
	installer, machine, _, _ := newTestInstallerOver(t, distribution)
	operatorAuthorities(t, machine, authority)
	sha := distribution.publish(t, "4.5.0")
	tunnel := startConnectProxy(t)
	var said []string
	installer.Say = func(format string, arguments ...any) { said = append(said, fmt.Sprintf(format, arguments...)) }
	install := func(proxy *OutboundProxy) error {
		t.Helper()
		said = nil
		_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha, OutboundProxy: proxy})
		// A machine without the config file: the options choose.
		machine.withoutConfigFile(t, installer.Layout)
		return err
	}

	// The proxy carries the request; the install completes and saves the pair.
	if err := install(proxyForInstall(t, tunnel.URL("", ""), "")); err != nil {
		t.Fatal(err)
	}
	saved := machine.read(t, installer.Layout.EnvironmentFile())
	if !strings.Contains(saved, "HTTPS_PROXY="+tunnel.URL("", "")+"\n") {
		t.Fatalf(".env lacks the proxy the request proved:\n%s", saved)
	}
	if !slices.Contains(said, fmt.Sprintf("Testing the forward proxy http://%s with one request to %s",
		tunnel.Address(), strings.TrimPrefix(distribution.baseURL, "https://"))) {
		t.Errorf("the install does not say the one request it makes:\n%v", said)
	}

	// The proxy dies; the same value again is not proven again.
	tunnel.Stop()
	if err := install(proxyForInstall(t, tunnel.URL("", ""), "")); err != nil {
		t.Fatalf("a run with the saved value must not prove it again: %v", err)
	}
	if slices.Contains(said, fmt.Sprintf("Testing the forward proxy http://%s", tunnel.Address())) {
		t.Errorf("a run with the saved value proved it again:\n%v", said)
	}

	// A new value is proven: the dead proxy stops the install, and .env keeps
	// the saved pair.
	err = install(proxyForInstall(t, "http://___probe___user:___probe___password@"+tunnel.Address(), ""))
	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != "outbound-proxy-unreachable" {
		t.Fatalf("want the refusal outbound-proxy-unreachable, got %v", err)
	}
	if after := machine.read(t, installer.Layout.EnvironmentFile()); after != saved {
		t.Errorf("the stopped install changed .env:\n%s", after)
	}

	// A destination the new exceptions list names is not proven at all: the
	// new value's proxy is dead, and the install completes anyway, because
	// the install's own request to the software release URL never takes it.
	if err := install(proxyForInstall(t, tunnel.URL("___probe___user", "___probe___password"), proxiedHost)); err != nil {
		t.Fatalf("an exempt destination must not be proven through the proxy: %v", err)
	}
	if after := machine.read(t, installer.Layout.EnvironmentFile()); !strings.Contains(after, "NO_PROXY="+proxiedHost+"\n") {
		t.Errorf(".env lacks the exceptions list the run replaces it with:\n%s", after)
	}
}

func TestTheWebUIsAddressNamesNoPortOnHTTPSOwn(t *testing.T) {
	for want, got := range map[string]string{
		"https://admin.example.com:3443/": adminURL("admin.example.com", 3443),
		"https://admin.example.com/":      adminURL("admin.example.com", 443),
		"https://[2001:db8::1]:3443/":     adminURL("2001:db8::1", 3443),
		"https://[2001:db8::1]/":          adminURL("2001:db8::1", 443),
	} {
		if got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}
