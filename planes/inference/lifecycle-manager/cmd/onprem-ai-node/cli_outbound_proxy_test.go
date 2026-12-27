package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy/connectproxy"
)

// runFromShell runs install the way a typed command does: the settings are read
// from the shell's variables and the machine's configuration file.
func (f *installFixture) runFromShell(t *testing.T, shell map[string]string, args ...string) int {
	t.Helper()
	f.shell = func(name string) string {
		if name == "DISTRIBUTION_BASE_URL" {
			return f.distribution.URL
		}
		return shell[name]
	}
	settings, err := loadCLISettingsFrom("linux", f.root, f.shell, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return f.runWith(t, settings, args...)
}

func (f *installFixture) configuration(t *testing.T) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(f.root, f.layout.EnvFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// TestAFirstInstallUsesAndSavesTheShellsProxy: the join goes through the proxy
// the shell names, and the service finds the same proxy in its configuration
// file, whichever spelling the shell used.
func TestAFirstInstallUsesAndSavesTheShellsProxy(t *testing.T) {
	for _, spelling := range []func(string) string{strings.ToUpper, strings.ToLower} {
		fake := startJoinFake(t)
		fake.AddJoinToken("___probe___join-token")
		tunnel, err := connectproxy.Start()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tunnel.Stop)
		_, port, err := net.SplitHostPort(fake.Address())
		if err != nil {
			t.Fatal(err)
		}
		fixture := newInstallFixture(t, "3.2.0")
		fixture.node.set(true, true)
		proxy := tunnel.URL("proxyuser", "___probe___secret")
		code := fixture.runFromShell(t, map[string]string{spelling("HTTPS_PROXY"): proxy, spelling("NO_PROXY"): "10.0.0.0/8"},
			// "localhost." is not the loopback address the proxy rules always exempt.
			"--control-plane-gateway-address", net.JoinHostPort("localhost.", port),
			"--join-token", "___probe___join-token", "--control-plane-root-certificate-sha256", fake.Authority().Fingerprint())
		if code != 0 {
			t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, fixture.stdout.String(), fixture.stderr.String())
		}
		if len(tunnel.Tunnels()) == 0 {
			t.Fatal("the join did not go through the proxy")
		}
		if content := fixture.configuration(t); !strings.Contains(content, "HTTPS_PROXY="+proxy+"\nNO_PROXY=10.0.0.0/8\n") {
			t.Fatalf("the proxy was not saved:\n%s", content)
		}
		out := fixture.stdout.String() + fixture.stderr.String()
		if !strings.Contains(out, "==> Outbound proxy: http://[REDACTED]@") ||
			!strings.Contains(out, "not for 10.0.0.0/8 (from your shell, saved in /etc/onprem-ai/inference-node/config.env)") {
			t.Fatalf("the install does not say which proxy it took:\n%s", out)
		}
		if strings.Contains(out, "___probe___secret") {
			t.Fatalf("the proxy password was printed:\n%s", out)
		}
	}
}

func TestAnInstallWithoutAProxySaysSo(t *testing.T) {
	fixture := newJoinedInstallFixture(t, "3.2.0")
	fixture.node.set(true, true)
	if code := fixture.runFromShell(t, nil); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if want := "==> Outbound proxy: none, every connection goes directly (HTTPS_PROXY is not set in your shell)\n"; !strings.Contains(fixture.stdout.String(), want) {
		t.Fatalf("stdout lacks %q:\n%s", want, fixture.stdout.String())
	}
	if strings.Contains(fixture.configuration(t), "PROXY=") {
		t.Fatalf("a proxy nobody gave was saved:\n%s", fixture.configuration(t))
	}
}

// TestOnlyHTTPProxyIsAWarning: the node's connections are HTTPS, so
// HTTP_PROXY alone leaves them without a proxy.
func TestOnlyHTTPProxyIsAWarning(t *testing.T) {
	fixture := newJoinedInstallFixture(t, "3.2.0")
	fixture.node.set(true, true)
	if code := fixture.runFromShell(t, map[string]string{"http_proxy": "http://10.0.0.9:3128"}); code != 0 {
		t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
	}
	if want := "Warning: HTTP_PROXY is set in your shell and HTTPS_PROXY is not."; !strings.Contains(fixture.stderr.String(), want) {
		t.Fatalf("stderr lacks %q:\n%s", want, fixture.stderr.String())
	}
	if !strings.Contains(fixture.configuration(t), "\nHTTP_PROXY=http://10.0.0.9:3128\n") {
		t.Fatalf("HTTP_PROXY was not saved:\n%s", fixture.configuration(t))
	}
}

// TestAnInstalledNodeKeepsItsProxyAndSaysSo: a restart and a reinstall keep
// the configuration file's proxy, or its absence, and name the shell's as not
// used; the same proxy spelled differently is no difference.
func TestAnInstalledNodeKeepsItsProxyAndSaysSo(t *testing.T) {
	const notUsed = "==> The proxy in your shell, http://10.0.0.8:3128, is not used: this inference node keeps the proxy saved in " +
		"/etc/onprem-ai/inference-node/config.env"
	for _, action := range []string{"restart", "reinstall"} {
		for saved, shell := range map[string]map[string]string{
			"":                                {"HTTPS_PROXY": "http://10.0.0.8:3128"},
			"https_proxy=http://10.0.0.9:80/": {"HTTPS_PROXY": "10.0.0.8:3128"},
		} {
			fixture := installedNodeScenario(t, "3.2.0", "3.2.0")
			before := fixture.configuration(t) + saved + "\n"
			path := filepath.Join(fixture.root, fixture.layout.EnvFile)
			if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			if code := fixture.runFromShell(t, shell, "--if-installed", action); code != 0 {
				t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
			}
			if !strings.Contains(fixture.stdout.String(), notUsed) || !strings.Contains(fixture.stdout.String(), "sudo systemctl restart onprem-ai-inference-node") {
				t.Fatalf("%s: stdout lacks %q:\n%s", action, notUsed, fixture.stdout.String())
			}
			if after := fixture.configuration(t); after != before {
				t.Fatalf("%s changed the configuration:\n%s", action, after)
			}
			if saved == "" {
				continue
			}
			fixture.stdout.Reset()
			if code := fixture.runFromShell(t, map[string]string{"HTTPS_PROXY": "http://10.0.0.9"}, "--if-installed", action); code != 0 {
				t.Fatalf("exit %d\n%s", code, fixture.stderr.String())
			}
			if strings.Contains(fixture.stdout.String(), "is not used") {
				t.Fatalf("%s: the same proxy was called another one:\n%s", action, fixture.stdout.String())
			}
		}
	}
}

// TestTheProxyOptionsAreRefusedAndNameTheVariables.
func TestTheProxyOptionsAreRefusedAndNameTheVariables(t *testing.T) {
	for option, variable := range map[string]string{
		"--outbound-proxy-url": "HTTPS_PROXY=http://HOST:PORT", "--https-proxy": "HTTPS_PROXY=http://HOST:PORT",
		"--outbound-proxy-exceptions": "NO_PROXY=LIST", "--no-proxy": "NO_PROXY=LIST",
	} {
		fixture := installedNodeScenario(t, "3.1.0", "3.2.0")
		if code := fixture.run(t, option, "x"); code != 2 {
			t.Fatalf("%s: exit %d, want 2", option, code)
		}
		if want := "no longer takes " + option + ": set the variable " + variable; !strings.Contains(fixture.stderr.String(), want) {
			t.Fatalf("the refusal lacks %q:\n%s", want, fixture.stderr.String())
		}
		fixture.assertNothingChanged(t, "3.1.0")
	}
}

// TestAFirstInstallThroughAProxyChecksTheEnginesOwn: the container engine
// downloads the models' images itself, so an engine without a proxy stops the
// install before anything changes, with the setting to paste; another proxy is
// said, and an engine that does not answer or does not say is left to its own
// messages.
func TestAFirstInstallThroughAProxyChecksTheEnginesOwn(t *testing.T) {
	const proxy = "http://operator:___probe___@proxy.example.test:3128"
	for _, scenario := range []struct {
		name        string
		facts       containers.DaemonFacts
		factsErr    error
		wantRefused bool
		wantSaid    string
	}{
		{name: "the engine has none", facts: containers.DaemonFacts{ProxySettingsReported: true}, wantRefused: true},
		{name: "the engine has the same", facts: containers.DaemonFacts{ProxySettingsReported: true, HTTPSProxy: "http://xxxxx:xxxxx@proxy.example.test:3128"}},
		{name: "the engine has another", facts: containers.DaemonFacts{ProxySettingsReported: true, HTTPSProxy: "http://other.example.test:3128"},
			wantSaid: "==> Docker downloads the images through its own proxy, http://other.example.test:3128. This install uses http://[REDACTED]@proxy.example.test:3128. Both must reach the internet.\n"},
		{name: "the engine does not say", facts: containers.DaemonFacts{}},
		{name: "the engine does not answer", factsErr: errors.New("___probe___ no answer")},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture := newJoinedInstallFixture(t, "3.2.0")
			fixture.node.set(true, true)
			fixture.engineFacts = func(_ context.Context, socket string) (containers.DaemonFacts, error) {
				if socket != "/var/run/docker.sock" {
					t.Errorf("asked the engine on %s", socket)
				}
				return scenario.facts, scenario.factsErr
			}
			code := fixture.runFromShell(t, map[string]string{"HTTPS_PROXY": proxy}, "--control-plane-gateway-address", "cp.example.com:8451")
			said, refused := fixture.stdout.String(), fixture.stderr.String()
			if strings.Contains(said+refused, "___probe___@") {
				t.Fatalf("the sign-in is shown:\n%s%s", said, refused)
			}
			if !scenario.wantRefused {
				if code != 0 || !strings.Contains(said, scenario.wantSaid) {
					t.Fatalf("exit %d\n%s%s", code, said, refused)
				}
				return
			}
			if code != 1 || !strings.Contains(refused, "Docker has no outbound proxy, so it cannot download the images.") ||
				!strings.Contains(refused, "sudo tee /etc/systemd/system/docker.service.d/http-proxy.conf") {
				t.Fatalf("exit %d\n%s", code, refused)
			}
			if fixture.downloads.Load() != 0 {
				t.Fatal("the refused install downloaded the release")
			}
		})
	}
}
