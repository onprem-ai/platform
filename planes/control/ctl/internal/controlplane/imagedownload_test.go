package controlplane

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

// The saved outbound proxy and the engine's own proxy setting the tests give
// a machine behind a forward proxy, each with a sign-in whose password must
// never reach a message.
const (
	savedProxyAddress  = "http://___probe___user:___probe___password@proxy.example.com:3128"
	savedProxyDisplay  = "http://[REDACTED]@proxy.example.com:3128"
	engineProxyAddress = "http://___probe___engine-user:___probe___engine-password@engine-proxy.example.com:3128"
	engineProxyDisplay = "http://[REDACTED]@engine-proxy.example.com:3128"
)

// engineProxyPasswordsAreAbsent fails when a proxy's password reached the
// message; the addresses are shown, the sign-ins never.
func engineProxyPasswordsAreAbsent(t *testing.T, message string) {
	t.Helper()
	for _, password := range []string{"___probe___password", "___probe___engine-password", "___probe___user", "___probe___engine-user"} {
		if strings.Contains(message, password) {
			t.Errorf("the message shows the proxy's sign-in (%s):\n%s", password, message)
		}
	}
}

// pullAnswerSecretsAreAbsent fails when a secret shape of the engine's own
// answer reached the message: the engines' pull errors carry signed blob URLs
// and proxy addresses with a sign-in, and the message is printed as it is and
// written into the update's status file, so the answer is redacted where it
// enters the message and neither the query nor the sign-in ever appears.
func pullAnswerSecretsAreAbsent(t *testing.T, message string) {
	t.Helper()
	for _, secret := range []string{"___probe___credential", "___probe___signature", "___probe___answer-user", "___probe___answer-password"} {
		if strings.Contains(message, secret) {
			t.Errorf("the message shows a secret of the engine's own answer (%s):\n%s", secret, message)
		}
	}
}

// TestTheFailedImageDownloadAnswersItsClassInCauseAndFixLines: the engine's
// own answer is classified, not guessed, and each class with the proxy
// settings the download could have taken answers its own Cause and Fix
// lines, in the project's message layout (issue #348). The first scenario is
// the case of the issue, spelled out letter for letter; the others assert
// the lines each class and proxy state adds.
func TestTheFailedImageDownloadAnswersItsClassInCauseAndFixLines(t *testing.T) {
	trustedFolder := Layout{}.TrustedCertificateAuthoritiesDirectory()
	scenarios := []struct {
		name       string
		podman     bool
		pullAnswer string
		// engineProxy is the engine's own proxy setting; zero when it has none.
		engineProxy engine.EngineProxySetting
		// engineProxyUnreadable makes the engine's own setting unreadable.
		engineProxyUnreadable bool
		// savedProxy gives the install an outbound proxy to save.
		savedProxy bool
		wantFirst  string
		// wantKeywords is the Cause's keyword line.
		wantKeywords string
		// wantSetting is the Cause's line about the two proxy settings.
		wantSetting string
		// wantAnswer is the engine's own answer as the message carries it,
		// its secret shapes redacted; empty wants the answer as the engine
		// wrote it, which the redaction leaves when it holds no secret
		// shape.
		wantAnswer string
		// wantFix are the numbered Fix steps.
		wantFix []string
	}{
		{
			name: "a connection reset with the saved proxy and none in the engine",
			pullAnswer: `docker compose pull --quiet exited with 1: Error response from daemon: failed to resolve reference "r/platform/control-plane/backend@sha256:d9abda62": ` +
				`failed to do request: Head "https://r/v2/": read tcp 10.2.3.195:47796->203.0.113.43:443: read: connection reset by peer`,
			savedProxy:   true,
			wantFirst:    "Could not download the images of 4.5.0 from r.",
			wantKeywords: "connection reset by peer",
			wantSetting:  "Docker has no proxy setting. This install uses the proxy " + savedProxyDisplay + ".",
			wantFix: []string{
				"Set Docker's proxy in /etc/systemd/system/docker.service.d/http-proxy.conf (HTTPS_PROXY=" + savedProxyDisplay + ")",
				"systemctl daemon-reload",
				"systemctl restart docker",
				"Run the install again.",
			},
		},
		{
			name: "an answer with a signed blob URL and a proxy address with a sign-in",
			pullAnswer: `docker compose pull --quiet exited with 1: Error response from daemon: failed to do request: Head "https://r/v2/platform/control-plane/backend/blobs/sha256:d9abda62?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=___probe___credential&X-Amz-Signature=___probe___signature": ` +
				`proxyconnect tcp: dial tcp http://___probe___answer-user:___probe___answer-password@10.2.3.195:3128: connect: connection reset by peer`,
			savedProxy:   true,
			wantFirst:    "Could not download the images of 4.5.0 from r.",
			wantKeywords: "connection reset by peer",
			wantSetting:  "Docker has no proxy setting. This install uses the proxy " + savedProxyDisplay + ".",
			wantAnswer: `docker compose pull --quiet exited with 1: Error response from daemon: failed to do request: Head "https://r/v2/platform/control-plane/backend/blobs/sha256:d9abda62?[REDACTED]": ` +
				`proxyconnect tcp: dial tcp http://[REDACTED]@10.2.3.195:3128: connect: connection reset by peer`,
			wantFix: []string{
				"Set Docker's proxy in /etc/systemd/system/docker.service.d/http-proxy.conf (HTTPS_PROXY=" + savedProxyDisplay + ")",
				"systemctl daemon-reload",
				"systemctl restart docker",
				"Run the install again.",
			},
		},
		{
			name:         "a connection reset on Podman",
			podman:       true,
			pullAnswer:   `docker compose pull --quiet exited with 1: Error response from daemon: read tcp 10.2.3.195:47796->203.0.113.43:443: read: connection reset by peer`,
			savedProxy:   true,
			wantFirst:    "Could not download the images of 4.5.0 from r.",
			wantKeywords: "connection reset by peer",
			wantSetting:  "Podman has no proxy setting. This install uses the proxy " + savedProxyDisplay + ".",
			wantFix: []string{
				"Set Podman's proxy in the [engine] env list in /etc/containers/containers.conf (env = [\"HTTPS_PROXY=" + savedProxyDisplay + "\"])",
				"systemctl restart podman.socket podman.service",
				"Run the install again.",
			},
		},
		{
			name:         "a timeout with no proxy anywhere",
			pullAnswer:   `docker compose pull --quiet exited with 1: Error response from daemon: Get "https://r/v2/": net/http: TLS handshake timeout`,
			wantFirst:    "Could not download the images of 4.5.0 from r.",
			wantKeywords: "timeout",
			wantSetting:  "Docker has no proxy setting. No outbound proxy is saved.",
			wantFix: []string{
				"Allow outbound HTTPS from this machine to r:443",
				"Or set a proxy: HTTPS_PROXY=http://<host>:<port> in /etc/onprem-ai/control-plane/config.env",
				"And set the same proxy in /etc/systemd/system/docker.service.d/http-proxy.conf (HTTPS_PROXY=http://<host>:<port>)",
				"Run the install again.",
			},
		},
		{
			name:         "no such host through the engine's own proxy",
			pullAnswer:   `docker compose pull --quiet exited with 1: Error response from daemon: Get "https://r/v2/": dial tcp: lookup r: no such host`,
			engineProxy:  engine.EngineProxySetting{HTTPSProxy: engineProxyAddress},
			wantFirst:    "Could not download the images of 4.5.0 from r.",
			wantKeywords: "no such host",
			wantSetting:  "Docker's proxy setting is " + engineProxyDisplay + ".",
			wantFix: []string{
				"Check the proxy address in Docker's proxy setting in /etc/systemd/system/docker.service.d/http-proxy.conf (HTTPS_PROXY=" + engineProxyDisplay + ")",
				"If the proxy answers but refuses r, ask the network team to allow connections to r:443 through it",
				"Run the install again.",
			},
		},
		{
			name:         "an untrusted certificate through the engine's own proxy",
			pullAnswer:   `docker compose pull --quiet exited with 1: Error response from daemon: Get "https://r/v2/": x509: certificate signed by unknown authority`,
			engineProxy:  engine.EngineProxySetting{HTTPSProxy: engineProxyAddress},
			wantFirst:    "Could not download the images of 4.5.0 from r.",
			wantKeywords: "certificate signed by unknown authority",
			wantSetting:  "Docker's proxy setting is " + engineProxyDisplay + ".",
			wantFix: []string{
				"Add the certificate authority of the TLS-inspecting proxy to this machine's system trust store (update-ca-certificates or update-ca-trust), then systemctl restart docker",
				"Or copy it into " + trustedFolder + "/ (it is written into /etc/docker/certs.d/r/ before each download): it is trusted for the control plane's own downloads only",
				"Run the install again.",
			},
		},
		{
			name:         "an untrusted certificate with no proxy at all",
			pullAnswer:   `docker compose pull --quiet exited with 1: Error response from daemon: Get "https://r/v2/": x509: certificate signed by unknown authority`,
			wantFirst:    "Could not download the images of 4.5.0 from r.",
			wantKeywords: "certificate signed by unknown authority",
			wantSetting:  "Docker has no proxy setting. No outbound proxy is saved.",
			wantFix: []string{
				"Add the certificate authority that signed the certificate of r to this machine's system trust store (update-ca-certificates or update-ca-trust), then systemctl restart docker",
				"Or copy it into " + trustedFolder + "/ (it is written into /etc/docker/certs.d/r/ before each download): it is trusted for the control plane's own downloads only",
				"Run the install again.",
			},
		},
		{
			name:         "an untrusted certificate on Podman",
			podman:       true,
			pullAnswer:   `docker compose pull --quiet exited with 1: Error response from daemon: Get "https://r/v2/": x509: certificate signed by unknown authority`,
			wantFirst:    "Could not download the images of 4.5.0 from r.",
			wantKeywords: "certificate signed by unknown authority",
			wantSetting:  "Podman has no proxy setting. No outbound proxy is saved.",
			wantFix: []string{
				"Add the certificate authority that signed the certificate of r to this machine's system trust store (update-ca-certificates or update-ca-trust), then systemctl restart podman.socket podman.service",
				"Or copy it into " + trustedFolder + "/ (it is written into /etc/containers/certs.d/r/ before each download): it is trusted for the control plane's own downloads only",
				"Run the install again.",
			},
		},
		{
			name:         "an untrusted certificate of Docker Hub on Docker",
			pullAnswer:   `docker compose pull --quiet exited with 1: Error response from daemon: Get "https://registry-1.docker.io/v2/": x509: certificate signed by unknown authority`,
			engineProxy:  engine.EngineProxySetting{HTTPSProxy: engineProxyAddress},
			wantFirst:    "Could not download the images of 4.5.0 from docker.io.",
			wantKeywords: "certificate signed by unknown authority",
			wantSetting:  "Docker's proxy setting is " + engineProxyDisplay + ".",
			wantFix: []string{
				"Docker does not read certs.d for Docker Hub: add the certificate authority of the TLS-inspecting proxy to this machine's system trust store",
				"systemctl restart docker",
				"Run the install again.",
			},
		},
		{
			name:         "a proxy that requires sign-in",
			pullAnswer:   `docker compose pull --quiet exited with 1: Error response from daemon: proxyconnect tcp: StatusCode 407 Proxy Authentication Required`,
			engineProxy:  engine.EngineProxySetting{HTTPSProxy: engineProxyAddress},
			wantFirst:    "Could not download the images of 4.5.0 from r.",
			wantKeywords: "407 proxy authentication required",
			wantSetting:  "Docker's proxy setting is " + engineProxyDisplay + ".",
			wantFix: []string{
				"Add the proxy's user name and password to Docker's proxy setting in /etc/systemd/system/docker.service.d/http-proxy.conf (HTTPS_PROXY=http://user:password@engine-proxy.example.com:3128)",
				"systemctl daemon-reload",
				"systemctl restart docker",
				"Run the install again.",
			},
		},
		{
			name:         "a digest holding the digits 407 is not a sign-in refusal",
			pullAnswer:   `docker compose pull --quiet exited with 1: manifest unknown for sha256:1a407b`,
			wantFirst:    "Could not download the images of 4.5.0 from r.",
			wantKeywords: "docker compose pull --quiet exited with 1: manifest unknown for sha256:1a407b",
			wantSetting:  "Docker has no proxy setting. No outbound proxy is saved.",
			wantFix: []string{
				"Allow outbound HTTPS from this machine to r:443",
				"Or set a proxy: HTTPS_PROXY=http://<host>:<port> in /etc/onprem-ai/control-plane/config.env",
				"And set the same proxy in /etc/systemd/system/docker.service.d/http-proxy.conf (HTTPS_PROXY=http://<host>:<port>)",
				"Run the install again.",
			},
		},
		{
			name:                  "an engine whose own setting cannot be read",
			pullAnswer:            `docker compose pull --quiet exited with 1: Error response from daemon: read tcp 10.2.3.195:47796->203.0.113.43:443: read: connection reset by peer`,
			engineProxyUnreadable: true,
			savedProxy:            true,
			wantFirst:             "Could not download the images of 4.5.0 from r.",
			wantKeywords:          "connection reset by peer",
			wantSetting:           "Docker's own proxy setting could not be read (___probe___ the engine did not answer).",
			wantFix: []string{
				"Set Docker's proxy in /etc/systemd/system/docker.service.d/http-proxy.conf (HTTPS_PROXY=" + savedProxyDisplay + ")",
				"systemctl daemon-reload",
				"systemctl restart docker",
				"Run the install again.",
			},
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			installer, machine, docker, distribution := newTestInstaller(t)
			sha := distribution.publish(t, "4.5.0")
			words := "Docker"
			if scenario.podman {
				installer.Engine = ContainerEngine{Name: EnginePodman, SocketPath: PodmanSocketPath}
				docker.Name = engine.Podman
				words = "Podman"
			}
			docker.ProxySetting = scenario.engineProxy
			docker.Fail = func(operation string) error {
				if strings.HasPrefix(operation, "pull") {
					return errors.New(scenario.pullAnswer)
				}
				if scenario.engineProxyUnreadable && operation == "engine-proxy" {
					return errors.New("___probe___ the engine did not answer")
				}
				return nil
			}
			options := InstallOptions{Release: "4.5.0", ManifestSHA256: sha}
			if scenario.savedProxy {
				options.OutboundProxy = proxyForInstall(t, savedProxyAddress, "")
			}

			_, err := installer.Install(context.Background(), options)

			var failure *Failure
			if !errors.As(err, &failure) || failure.Code != "images-not-downloaded" || !failure.IsExpected || !failure.AlsoReported {
				t.Fatalf("want the expected, reported images-not-downloaded, got %v", err)
			}
			message := failure.Message
			engineProxyPasswordsAreAbsent(t, message)
			pullAnswerSecretsAreAbsent(t, message)
			if len(message) > 1000 {
				t.Errorf("the message is %d characters, over the 1000 an operator message is written for:\n%s", len(message), message)
			}
			lines := strings.Split(message, "\n")
			if lines[0] != scenario.wantFirst {
				t.Errorf("the first line is %q, want %q", lines[0], scenario.wantFirst)
			}
			if lines[1] != keywordLine("Cause:", scenario.wantKeywords) {
				t.Errorf("the keywords line:\n%s\nwant:\n%s", lines[1], keywordLine("Cause:", scenario.wantKeywords))
			}
			if lines[2] != continuationLine(scenario.wantSetting) {
				t.Errorf("the proxy-setting line:\n%s\nwant:\n%s", lines[2], continuationLine(scenario.wantSetting))
			}
			wantAnswer := scenario.wantAnswer
			if wantAnswer == "" {
				wantAnswer = scenario.pullAnswer
			}
			if lines[3] != continuationLine(words+" said: "+wantAnswer) {
				t.Errorf("the engine's own answer was not kept in the Cause with its secrets redacted:\n%s\nwant:\n%s",
					lines[3], continuationLine(words+" said: "+wantAnswer))
			}
			var wantFix []string
			for index, step := range scenario.wantFix {
				numbered := fmt.Sprintf("%d. %s", index+1, step)
				if index == 0 {
					wantFix = append(wantFix, keywordLine("Fix:", numbered))
				} else {
					wantFix = append(wantFix, continuationLine(numbered))
				}
			}
			if got := strings.Join(lines[4:], "\n"); got != strings.Join(wantFix, "\n") {
				t.Errorf("the Fix steps:\n%s\nwant:\n%s", got, strings.Join(wantFix, "\n"))
			}
			// The failed download left no release installed: nothing was
			// switched and nothing staged is left.
			if machine.Exists(installer.Layout.ComposeFile()) || machine.Exists(installer.Layout.ReleaseFile()) ||
				machine.Exists(installer.Layout.NextComposeFile()) {
				t.Error("the failed download changed the installed release or left the staged one")
			}
		})
	}
}

// TestTheEngineOwnProxySettingIsReadOnlyAfterADownloadFailed: the diagnosis
// costs a working install nothing (the engine's own setting is never read
// before a pull failed), and a failed one reads it after the pull, so the
// message states what the machine itself reported.
func TestTheEngineOwnProxySettingIsReadOnlyAfterADownloadFailed(t *testing.T) {
	installer, _, docker, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")

	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	if docker.Ran("engine-proxy") {
		t.Fatalf("a working download read the engine's own proxy setting: %v", docker.Calls)
	}

	docker.Reset()
	docker.Fail = func(operation string) error {
		if strings.HasPrefix(operation, "pull") {
			return errors.New("___probe___ connection reset by peer")
		}
		return nil
	}
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err == nil {
		t.Fatal("the failed download did not stop the install")
	}
	pull, engineProxy := docker.Index("pull"), docker.Index("engine-proxy")
	if pull < 0 || engineProxy < 0 || engineProxy < pull {
		t.Fatalf("the engine's own proxy setting must be read after the failed pull: %v", docker.Calls)
	}
}

// TestAFailedImageDownloadWritesItsDiagnosisIntoTheUpdatesStatus: the update
// pulls the new release's images with the same diagnosis, and its status
// file, which the Configuration page shows, carries the same message with
// the update's own last step. The engine's own answer reaches that file as
// it reaches the install's error line: with its secret shapes (a signed blob
// URL's query, a proxy address's sign-in) redacted, never as the engine
// wrote them.
func TestAFailedImageDownloadWritesItsDiagnosisIntoTheUpdatesStatus(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	first := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: first,
		OutboundProxy: proxyForInstall(t, savedProxyAddress, "")}); err != nil {
		t.Fatal(err)
	}
	machine.withCompleteConfigFile(t, installer.Layout)
	docker.Calls = nil
	next := distribution.publish(t, "4.5.1")
	updater := &Updater{Installer: installer, Now: func() time.Time { return time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC) }}
	docker.Fail = func(operation string) error {
		if strings.HasPrefix(operation, "pull") {
			return errors.New(`___probe___ Get "https://r/v2/platform/control-plane/backend/blobs/sha256:d9abda62?X-Amz-Signature=___probe___signature": ` +
				`proxyconnect tcp: dial tcp http://___probe___answer-user:___probe___answer-password@10.2.3.195:3128: connection reset by peer`)
		}
		return nil
	}

	err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: next, UpdateRequestID: testRequestID})

	var failure *UpdateFailure
	if !errors.As(err, &failure) || failure.Phase != PhaseFailed || failure.Cause != CauseExpected {
		t.Fatalf("want a failed update of the expected class, got %v", err)
	}
	for _, message := range []string{failure.Message, readStatus(t, machine, updater.Layout).Message} {
		if !strings.HasPrefix(message, "Could not download the images of 4.5.1 from r.") {
			t.Errorf("the message does not say what failed:\n%s", message)
		}
		if !strings.Contains(message, "Cause:   connection reset by peer") {
			t.Errorf("the message does not carry the cause in keywords:\n%s", message)
		}
		if !strings.Contains(message, "This update uses the proxy "+savedProxyDisplay+".") {
			t.Errorf("the message does not name the proxy this update uses:\n%s", message)
		}
		if !strings.Contains(message, `Docker said: ___probe___ Get "https://r/v2/platform/control-plane/backend/blobs/sha256:d9abda62?[REDACTED]": proxyconnect tcp: dial tcp http://[REDACTED]@10.2.3.195:3128: connection reset by peer`) {
			t.Errorf("the message does not keep the engine's own answer with its secrets redacted:\n%s", message)
		}
		if !strings.Contains(message, "Fix:     1. Set Docker's proxy in /etc/systemd/system/docker.service.d/http-proxy.conf (HTTPS_PROXY="+savedProxyDisplay+")") {
			t.Errorf("the message does not carry the numbered fix:\n%s", message)
		}
		if !strings.Contains(message, "Run the update again.") {
			t.Errorf("the message does not end with the update's own step:\n%s", message)
		}
		engineProxyPasswordsAreAbsent(t, message)
		pullAnswerSecretsAreAbsent(t, message)
	}
	if status := readStatus(t, machine, updater.Layout); status.Phase != PhaseFailed || status.Cause != CauseExpected {
		t.Errorf("status %+v", status)
	}
	// The failed download changed nothing: the running release keeps serving.
	if !strings.Contains(machine.read(t, updater.Layout.ComposeFile()), "4.5.0") || machine.Exists(updater.Layout.NextComposeFile()) {
		t.Error("the failed download changed the installed release or left the staged one")
	}
}

// An update whose download failed leaves the release before, whose program may
// not know config apply: 5.10.8 answers "Unknown command".
func TestTheFixOfAFailedUpdateNamesACommandTheReleaseBeforeHas(t *testing.T) {
	steps := strings.Join(imagePullDiagnosis{words: "Docker", registry: "r"}.fixSteps("update"), "\n")
	if !strings.Contains(steps, "config.env, then sudo onprem-ai-ctl restart\n") || strings.Contains(steps, "config apply") {
		t.Errorf("the steps:\n%s", steps)
	}
}

// TestAFirstInstallThroughAProxyChecksTheEnginesOwnBeforeItDownloads: the
// engine downloads the images itself. Without a proxy of its own the install
// stops before the download, with the setting to paste; another proxy is said
// and tried; an engine that does not say is tried.
func TestAFirstInstallThroughAProxyChecksTheEnginesOwnBeforeItDownloads(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		setting     engine.EngineProxySetting
		exceptions  string
		system      string
		wantRefused bool
		wantSaid    string
	}{
		{name: "the engine has none", setting: engine.EngineProxySetting{Reported: true}, wantRefused: true},
		{name: "the engine has the same", setting: engine.EngineProxySetting{Reported: true, HTTPSProxy: "http://xxxxx:xxxxx@proxy.example.com:3128"}},
		{name: "the engine has another", setting: engine.EngineProxySetting{Reported: true, HTTPSProxy: engineProxyAddress},
			wantSaid: "Docker downloads the images through its own proxy, " + engineProxyDisplay + ". This install uses " + savedProxyDisplay + ". Both must reach the internet."},
		{name: "the engine does not say", setting: engine.EngineProxySetting{}},
		{name: "the registry is reached without the proxy", setting: engine.EngineProxySetting{Reported: true}, exceptions: "r"},
		{name: "a Mac", setting: engine.EngineProxySetting{Reported: true}, system: "darwin"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			installer, machine, docker, distribution := newTestInstaller(t)
			sha := distribution.publish(t, "4.5.0")
			docker.ProxySetting = scenario.setting
			installer.Machine.OperatingSystem = "linux"
			if scenario.system != "" {
				installer.Machine.OperatingSystem = scenario.system
			}
			var said []string
			installer.Say = func(format string, arguments ...any) { said = append(said, fmt.Sprintf(format, arguments...)) }
			options := InstallOptions{Release: "4.5.0", ManifestSHA256: sha,
				OutboundProxy: proxyForInstall(t, savedProxyAddress, scenario.exceptions)}

			_, err := installer.Install(context.Background(), options)

			if !scenario.wantRefused {
				if err != nil {
					t.Fatal(err)
				}
				if scenario.wantSaid != "" && !slices.Contains(said, scenario.wantSaid) {
					t.Fatalf("the install did not say %q:\n%s", scenario.wantSaid, strings.Join(said, "\n"))
				}
				// Installed: the next run asks nothing before its download.
				docker.Reset()
				docker.ProxySetting = engine.EngineProxySetting{Reported: true}
				if _, err := installer.Install(context.Background(), options); err != nil {
					t.Fatal(err)
				}
				return
			}
			var failure *Failure
			if !errors.As(err, &failure) || failure.Code != "engine-has-no-proxy" || !failure.IsExpected || !failure.AlsoReported {
				t.Fatalf("want the expected, reported engine-has-no-proxy, got %v", err)
			}
			engineProxyPasswordsAreAbsent(t, failure.Message)
			if !strings.HasPrefix(failure.Message, "Docker has no outbound proxy, so it cannot download the images.\n") ||
				!strings.Contains(failure.Message, "sudo tee /etc/systemd/system/docker.service.d/http-proxy.conf") ||
				len(failure.Message) > 1000 {
				t.Fatalf("message (%d characters):\n%s", len(failure.Message), failure.Message)
			}
			if docker.Ran("pull") || machine.Exists(installer.Layout.ComposeFile()) || machine.Exists(installer.Layout.NextComposeFile()) {
				t.Fatalf("the refused install went on: %v", docker.Calls)
			}
			// The proxy set as the message says, the same command goes through.
			docker.ProxySetting.HTTPSProxy = savedProxyAddress
			if _, err := installer.Install(context.Background(), options); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestAnUntrustedCertificateSaysThatDockerWasNotRestarted: the certificate
// authority is in the machine's trust store, and Docker started before it was.
func TestAnUntrustedCertificateSaysThatDockerWasNotRestarted(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")
	started := time.Date(2026, 10, 13, 9, 0, 0, 0, time.UTC)
	for path, at := range map[string]time.Time{"/run/docker.pid": started, "/etc/ssl/certs/ca-certificates.crt": started.Add(time.Hour)} {
		path = machine.Path(path)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	docker.Fail = func(operation string) error {
		if strings.HasPrefix(operation, "pull") {
			return errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority")
		}
		return nil
	}

	_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha})

	var failure *Failure
	if !errors.As(err, &failure) || failure.Code != "images-not-downloaded" {
		t.Fatalf("want images-not-downloaded, got %v", err)
	}
	for _, want := range []string{
		"Docker was not restarted after a certificate authority was added",
		"Fix:     1. sudo systemctl restart docker (this restarts every container on this machine)\n         2. Run the install again.",
	} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the message lacks %q:\n%s", want, failure.Message)
		}
	}
}
