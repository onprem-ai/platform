package controlplane

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane/connectproxy"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane/testpki"
)

// testProxySource is where the tests' proxy settings come from, as a refusal
// names it.
const testProxySource = "HTTPS_PROXY in /etc/onprem-ai/control-plane/config.env"

// resolveProxyForTest is the shape every test here resolves a proxy in: a
// value the config file holds.
func resolveProxyForTest(httpsProxy string) (*OutboundProxy, error) {
	return NewOutboundProxy(httpsProxy, "", testProxySource, savedOutboundProxyFixSteps())
}

func TestNewOutboundProxyReadsTheAddressAsTheInferenceNodeDoes(t *testing.T) {
	for name, scenario := range map[string]struct {
		httpsProxy  string
		noProxy     string
		wantSetting string
		wantNoProxy string
	}{
		"no proxy at all":              {"", "", "", ""},
		"exceptions without a proxy":   {"", "10.0.0.1,.internal.example.test", "", "10.0.0.1,.internal.example.test"},
		"an address without a scheme":  {"10.0.0.9:3128", "", "http://10.0.0.9:3128", ""},
		"an address with its sign-in":  {"http://___probe___user:___probe___password@10.0.0.9:3128", "", "http://___probe___user:___probe___password@10.0.0.9:3128", ""},
		"a sign-in without a scheme":   {"___probe___user:___probe___password@10.0.0.9:3128", "10.0.0.1", "http://___probe___user:___probe___password@10.0.0.9:3128", "10.0.0.1"},
		"an IPv6 proxy in brackets":    {"http://[fd00::9]:3128", "", "http://[fd00::9]:3128", ""},
		"a scheme in capitals is http": {"HTTP://10.0.0.9:3128", "", "http://10.0.0.9:3128", ""},
		"the settings are trimmed":     {"  http://10.0.0.9:3128  ", " 10.0.0.1 ", "http://10.0.0.9:3128", "10.0.0.1"},
	} {
		t.Run(name, func(t *testing.T) {
			proxy, err := NewOutboundProxy(scenario.httpsProxy, scenario.noProxy, testProxySource, savedOutboundProxyFixSteps())
			if err != nil {
				t.Fatal(err)
			}
			if setting := proxy.HTTPSProxySetting(); setting != scenario.wantSetting {
				t.Errorf("the HTTPS_PROXY setting is %q, want %q", setting, scenario.wantSetting)
			}
			if noProxy := proxy.NoProxy(); noProxy != scenario.wantNoProxy {
				t.Errorf("the NO_PROXY setting is %q, want %q", noProxy, scenario.wantNoProxy)
			}
		})
	}
}

// TestAnOutboundProxyThatIsNotAProxyAddressIsRefusedWithTheNextStep pins the
// classification: an unusable proxy address is an expected failure, its
// message is the project's layout and names where the value came from, the
// way to write a valid one, and the install command that sets it; the value
// itself is shown with its credentials removed.
func TestAnOutboundProxyThatIsNotAProxyAddressIsRefusedWithTheNextStep(t *testing.T) {
	for name, scenario := range map[string]struct {
		httpsProxy string
		want       []string
	}{
		"no host at all": {
			"not a proxy address",
			[]string{"is not a proxy address", "user:password@ before the host"},
		},
		"a sign-in but no host": {
			"___probe___user:___probe___password@",
			[]string{"is not a proxy address", "user:password@ before the host", "[REDACTED]@"},
		},
		"a scheme but no host": {
			"http://",
			[]string{"is not a proxy address", "user:password@ before the host"},
		},
		"an https:// proxy": {
			"https://___probe___user:___probe___password@10.0.0.9:3128",
			[]string{"names a https:// proxy", "plain HTTP CONNECT", "https://[REDACTED]@10.0.0.9:3128"},
		},
		"a socks5:// proxy": {
			"socks5://10.0.0.9:1080",
			[]string{"names a socks5:// proxy", "plain HTTP CONNECT"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			proxy, err := resolveProxyForTest(scenario.httpsProxy)
			if proxy != nil {
				t.Fatalf("the address was accepted: %+v", proxy)
			}
			var failure *Failure
			if !errors.As(err, &failure) || !failure.IsExpected || failure.Code != "outbound-proxy-url-invalid" {
				t.Fatalf("want the expected refusal outbound-proxy-url-invalid, got %v", err)
			}
			if assertOperatorMessageLayout(t, failure.Message) {
				t.Errorf("a refusal that writes no error report names one:\n%s", failure.Message)
			}
			for _, want := range append([]string{testProxySource, "Nothing was changed.",
				"Write HTTPS_PROXY=http://<host>:<port> in /etc/onprem-ai/control-plane/config.env"}, scenario.want...) {
				if !strings.Contains(failure.Message, want) {
					t.Errorf("the refusal lacks %q:\n%s", want, failure.Message)
				}
			}
			if strings.Contains(failure.Message, "___probe___password") {
				t.Errorf("the refusal shows the proxy password:\n%s", failure.Message)
			}
		})
	}
}

// TestASavedProxyThatIsNotAProxyAddressIsRefusedNamingTheFileAndTheCommand:
// a value .env holds is refused naming the file and the one command that
// sets or removes it, in the project's message layout, with the credentials
// removed.
func TestASavedProxyThatIsNotAProxyAddressIsRefusedNamingTheFileAndTheCommand(t *testing.T) {
	proxy, err := ResolveOutboundProxy(map[string]string{
		"HTTPS_PROXY": "___probe___user:___probe___password@",
	}, "/opt/onprem-ai/control-plane/.env")
	if proxy != nil {
		t.Fatalf("the saved address was accepted: %+v", proxy)
	}
	var failure *Failure
	if !errors.As(err, &failure) || !failure.IsExpected {
		t.Fatalf("want an expected refusal, got %v", err)
	}
	if assertOperatorMessageLayout(t, failure.Message) {
		t.Errorf("a refusal that writes no error report names one:\n%s", failure.Message)
	}
	for _, want := range []string{
		"HTTPS_PROXY in /opt/onprem-ai/control-plane/.env is not a proxy address",
		"[REDACTED]@",
		"Write HTTPS_PROXY=http://<host>:<port> in /etc/onprem-ai/control-plane/config.env",
		"remove the line to go without a proxy",
		"Run sudo onprem-ai-ctl config apply",
	} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, failure.Message)
		}
	}
	if strings.Contains(failure.Message, "___probe___password") {
		t.Errorf("the refusal shows the proxy password:\n%s", failure.Message)
	}
}

// TestTheProxyIsTheSettingsPair: the proxy a run uses is the HTTPS_PROXY and
// NO_PROXY of the machine's settings, and nothing else; without HTTPS_PROXY
// there is no proxy, whatever the exceptions say.
func TestTheProxyIsTheSettingsPair(t *testing.T) {
	for name, scenario := range map[string]struct {
		settings    map[string]string
		wantSetting string
		wantNoProxy string
		wantInUse   bool
	}{
		"both settings": {
			map[string]string{"HTTPS_PROXY": "http://10.0.0.9:3128", "NO_PROXY": "10.0.0.1"}, "http://10.0.0.9:3128", "10.0.0.1", true,
		},
		"the address alone": {
			map[string]string{"HTTPS_PROXY": "http://10.0.0.9:3128"}, "http://10.0.0.9:3128", "", true,
		},
		"the exceptions alone are no proxy": {
			map[string]string{"NO_PROXY": "10.0.0.1"}, "", "10.0.0.1", false,
		},
		"no setting": {map[string]string{}, "", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			proxy, err := ResolveOutboundProxy(scenario.settings, "/etc/onprem-ai/control-plane/config.env")
			if err != nil {
				t.Fatal(err)
			}
			if setting := proxy.HTTPSProxySetting(); setting != scenario.wantSetting {
				t.Errorf("the HTTPS_PROXY setting is %q, want %q", setting, scenario.wantSetting)
			}
			if noProxy := proxy.NoProxy(); noProxy != scenario.wantNoProxy {
				t.Errorf("the NO_PROXY setting is %q, want %q", noProxy, scenario.wantNoProxy)
			}
			if proxy.InUse() != scenario.wantInUse {
				t.Errorf("InUse is %v, want %v", proxy.InUse(), scenario.wantInUse)
			}
		})
	}
}

// TestTheExceptionsListDecidesWhichRequestsTakeTheProxy: the transport's
// proxy is the saved setting, never the shell's; the destinations the
// exceptions list names, and localhost and loopback addresses, go direct,
// and so does every plain HTTP request, which HTTPS_PROXY does not cover.
func TestTheExceptionsListDecidesWhichRequestsTakeTheProxy(t *testing.T) {
	proxy, err := NewOutboundProxy("http://10.0.0.9:3128",
		"mirror.internal.example.test,.corp.example.test,10.0.0.0/8,192.0.2.10", testProxySource, savedOutboundProxyFixSteps())
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{}
	proxy.ConfigureTransport(transport)
	for name, scenario := range map[string]struct {
		target    string
		wantProxy bool
	}{
		"an address outside the list":       {"https://get.onprem.ai/v1/downloads/platform/latest.json", true},
		"a host name in the list":           {"https://mirror.internal.example.test/v1/downloads/platform/latest.json", false},
		"a domain suffix in the list":       {"https://releases.corp.example.test/v1/downloads/platform/latest.json", false},
		"the domain itself, not only below": {"https://corp.example.test/v1/downloads/platform/latest.json", false},
		"a CIDR range in the list":          {"https://10.0.0.5/v1/downloads/platform/latest.json", false},
		"an IP address in the list":         {"https://192.0.2.10/v1/downloads/platform/latest.json", false},
		"localhost never takes the proxy":   {"https://localhost/v1/downloads/platform/latest.json", false},
		"a loopback address":                {"https://127.0.0.1:8443/v1/downloads/platform/latest.json", false},
		"a plain HTTP request goes direct":  {"http://get.onprem.ai/v1/downloads/platform/latest.json", false},
		"a sibling of a listed host name":   {"https://other.internal.example.test/v1/downloads/platform/latest.json", true},
	} {
		t.Run(name, func(t *testing.T) {
			target, err := url.Parse(scenario.target)
			if err != nil {
				t.Fatal(err)
			}
			got, err := transport.Proxy(&http.Request{URL: target})
			if err != nil {
				t.Fatal(err)
			}
			if scenario.wantProxy && (got == nil || got.String() != "http://10.0.0.9:3128") {
				t.Errorf("the request must go through the proxy, got %v", got)
			}
			if !scenario.wantProxy && got != nil {
				t.Errorf("the request must go direct, got the proxy %v", got)
			}
		})
	}
}

// TestTheShellEnvironmentNeverReachesTheDownloads is the point of issue
// #348's first gap: a run with no proxy goes direct whatever the shell says,
// because the transport's proxy is the saved setting or none, never
// ProxyFromEnvironment.
func TestTheShellEnvironmentNeverReachesTheDownloads(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://10.0.0.9:3128")
	t.Setenv("NO_PROXY", "")
	for name, proxy := range map[string]*OutboundProxy{
		"no proxy at all":          nil,
		"an exceptions-only proxy": {},
	} {
		t.Run(name, func(t *testing.T) {
			transport := &http.Transport{}
			proxy.ConfigureTransport(transport)
			request := &http.Request{URL: &url.URL{Scheme: "https", Host: "get.onprem.ai"}}
			if got, err := transport.Proxy(request); err != nil || got != nil {
				t.Errorf("the request must go direct whatever the shell says, got %v (%v)", got, err)
			}
		})
	}
}

// TestTheProgramsOwnDownloadsGoThroughTheProxy proves the wiring end to end:
// an HTTPS request from the client HTTPClient builds dials the proxy and
// asks it, in plain HTTP CONNECT, for a tunnel to the destination; the
// sign-in the address carries travels as the proxy's own authorization. The
// proxy in the test answers nothing and closes, so the request fails; what
// the test joins on is the line the proxy received.
func TestTheProgramsOwnDownloadsGoThroughTheProxy(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	proxy, err := NewOutboundProxy(
		fmt.Sprintf("http://___probe___user:___probe___password@%s", listener.Addr().String()), "", testProxySource, savedOutboundProxyFixSteps())
	if err != nil {
		t.Fatal(err)
	}
	client := proxy.HTTPClient(time.Minute, nil)
	request, err := http.NewRequest(http.MethodGet, "https://distribution.example.test/v1/downloads/platform/latest.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
		}
		done <- err
	}()
	connection, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	var header strings.Builder
	reader := bufio.NewReader(connection)
	for {
		line, readErr := reader.ReadString('\n')
		header.WriteString(line)
		if line == "\r\n" || readErr != nil {
			break
		}
	}
	_ = connection.Close()
	if err := <-done; err == nil {
		t.Fatal("the request through a proxy that closes the connection succeeded")
	}
	received := header.String()
	if !strings.Contains(received, "CONNECT distribution.example.test:443 HTTP/1.1") {
		t.Errorf("the proxy received no CONNECT request for the destination:\n%s", received)
	}
	if !strings.Contains(received, "Proxy-Authorization: Basic") {
		t.Errorf("the proxy received no sign-in for the request:\n%s", received)
	}
}

// TestTheProgramsOwnDownloadsTrustTheFolderThroughAnInspectingProxy pins
// issue #350 for the downloads themselves, not only the proxy check: the
// client HTTPClient builds over TrustPool carries a download through a proxy
// that decrypts and inspects TLS once the proxy's certificate authority is in
// the folder, and refuses the proxy's certificate without it.
func TestTheProgramsOwnDownloadsTrustTheFolderThroughAnInspectingProxy(t *testing.T) {
	distribution := newFakeTLSDistribution(t, newTestAuthority(t, "___probe___ distribution authority"))
	inspector := newTestAuthority(t, "___probe___ proxy inspection authority")
	inspectingCertificate, err := inspector.ServerCertificate(proxiedHost)
	if err != nil {
		t.Fatal(err)
	}
	inspecting := startConnectProxy(t, connectproxy.WithTLSInspection(&tls.Config{
		Certificates: []tls.Certificate{inspectingCertificate}, MinVersion: tls.VersionTLS12,
	}))
	proxy, err := NewOutboundProxy(inspecting.URL("", ""), "", testProxySource, savedOutboundProxyFixSteps())
	if err != nil {
		t.Fatal(err)
	}
	download := func(folder string) error {
		client := proxy.HTTPClient(time.Minute, TrustPool(folder, nil))
		defer client.CloseIdleConnections()
		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, checkTarget(t, distribution.baseURL).String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
		}
		return err
	}

	if err := download(operatorTrustFolder(t, inspector)); err != nil {
		t.Fatalf("the download through the inspecting proxy failed with its authority in the folder: %v", err)
	}
	err = download(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "x509: certificate signed by unknown authority") {
		t.Fatalf("without the proxy's authority in the folder the download must refuse its certificate, got %v", err)
	}
}

// newTestAuthority mints one certificate authority for the tests: the one an
// operator's trusted-certificate-authorities folder holds.
func newTestAuthority(t *testing.T, name string) *testpki.Authority {
	t.Helper()
	authority, err := testpki.NewAuthority(name)
	if err != nil {
		t.Fatal(err)
	}
	return authority
}

// startConnectProxy starts one in-process CONNECT forward proxy.
func startConnectProxy(t *testing.T, options ...connectproxy.Option) *connectproxy.Proxy {
	t.Helper()
	proxy, err := connectproxy.Start(options...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.Stop)
	return proxy
}

// operatorTrustFolder is a folder with one certificate authority's PEM text
// in it, as the operator's trusted-certificate-authorities is filled: what
// the install's proxy check reads in addition to the machine's system roots.
func operatorTrustFolder(t *testing.T, authority *testpki.Authority) string {
	t.Helper()
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "operator-ca.pem"), []byte(authority.PEM), 0o644); err != nil {
		t.Fatal(err)
	}
	return folder
}

// checkTarget is the https URL of one request the install itself makes next,
// the release manifest's, on the distribution service at baseURL.
func checkTarget(t *testing.T, baseURL string) *url.URL {
	t.Helper()
	target, err := url.Parse(baseURL + "/v1/downloads/platform/releases/v4.5.0/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	return target
}

// checkForTest runs the proxy check the install runs, over the distribution
// service at baseURL with the given operator trust folder.
func checkForTest(t *testing.T, httpsProxy, noProxy, baseURL, folder string) error {
	t.Helper()
	proxy, err := NewOutboundProxy(httpsProxy, noProxy, testProxySource, savedOutboundProxyFixSteps())
	if err != nil {
		t.Fatal(err)
	}
	return proxy.Check(context.Background(), checkTarget(t, baseURL), TrustPool(folder, nil), folder)
}

// assertProxyCheckFailure pins one classified check failure: the expected
// refusal with its code, in the project's message layout (the failure's own
// message carries no Report line; the command that answers it fills that
// with the id of the report it writes), every wanted part of its message,
// the sign-in never shown, and the error report the failure also writes.
func assertProxyCheckFailure(t *testing.T, err error, code string, want ...string) {
	t.Helper()
	var failure *Failure
	if !errors.As(err, &failure) || !failure.IsExpected || !failure.AlsoReported || failure.Code != code {
		t.Fatalf("want the expected, reported refusal %s, got %v", code, err)
	}
	if assertOperatorMessageLayout(t, failure.Message) {
		t.Errorf("the message names an error report before the command wrote one:\n%s", failure.Message)
	}
	for _, part := range append(want, "Nothing was changed and nothing was saved.") {
		if !strings.Contains(failure.Message, part) {
			t.Errorf("the message lacks %q:\n%s", part, failure.Message)
		}
	}
	assertNoProxySecret(t, failure.Message)
}

// assertNoProxySecret fails when text carries the proxy password.
func assertNoProxySecret(t *testing.T, text string) {
	t.Helper()
	if strings.Contains(text, proxyTestPassword) {
		t.Fatalf("the text carries the proxy password:\n%s", text)
	}
}

// proxyTestPassword is the sign-in of every test proxy, unmistakably not a
// real one.
const proxyTestPassword = "___probe___proxy-secret"

// TestTheProxyCheckCarriesTheRequestThroughTheProxyAndTheOperatorsAuthorities
// is the success of decision E2 end to end: the one request the install
// itself makes next, the release manifest's, goes through the new proxy with
// the run's sign-in, and the operator's own certificate authority in the
// trust folder is what makes the machine trust the answer, because no system
// root holds it. A proxy that decrypts and inspects TLS is carried the same
// way once its own certificate authority is in the folder.
func TestTheProxyCheckCarriesTheRequestThroughTheProxyAndTheOperatorsAuthorities(t *testing.T) {
	authority := newTestAuthority(t, "___probe___ distribution authority")
	distribution := newFakeTLSDistribution(t, authority)

	tunnel := startConnectProxy(t, connectproxy.WithBasicAuth("proxyuser", proxyTestPassword))
	folder := operatorTrustFolder(t, authority)
	target := checkTarget(t, distribution.baseURL)

	if err := checkForTest(t, tunnel.URL("proxyuser", proxyTestPassword), "", distribution.baseURL, folder); err != nil {
		t.Fatalf("the check through the tunneling proxy failed: %v", err)
	}
	if tunnels := tunnel.Tunnels(); len(tunnels) != 1 || tunnels[0] != target.Host {
		t.Fatalf("the proxy tunneled %v, want one tunnel to %s", tunnels, target.Host)
	}
	if authorizations := tunnel.Authorizations(); len(authorizations) != 1 || !strings.HasPrefix(authorizations[0], "Basic ") {
		t.Fatalf("the proxy saw the sign-in of the address: %v", authorizations)
	}

	// A proxy that decrypts and inspects TLS presents its own certificate:
	// the check carries it once the proxy's authority is in the folder.
	inspector := newTestAuthority(t, "___probe___ proxy inspection authority")
	inspectingCertificate, err := inspector.ServerCertificate(proxiedHost)
	if err != nil {
		t.Fatal(err)
	}
	inspecting := startConnectProxy(t, connectproxy.WithTLSInspection(&tls.Config{
		Certificates: []tls.Certificate{inspectingCertificate}, MinVersion: tls.VersionTLS12,
	}))
	if err := checkForTest(t, inspecting.URL("", ""), "", distribution.baseURL, operatorTrustFolder(t, inspector)); err != nil {
		t.Fatalf("the check through the inspecting proxy failed: %v", err)
	}
	if tunnels := inspecting.Tunnels(); len(tunnels) != 1 || tunnels[0] != target.Host {
		t.Fatalf("the proxy tunneled %v, want one tunnel to %s", tunnels, target.Host)
	}
}

// TestTheProxyCheckStopsWithTheReasonAndTheNextStepForEachCase pins the
// classification of decision E2: a proxy that cannot be reached, one that
// answers 407 without sign-in, one that does not accept the sign-in it was
// given, and one that refuses the connection with its status each stop the
// install with the proxy named (its sign-in never shown), what the proxy
// answered or why it could not be reached, and the next step of the case,
// the inference node's wording for the same cases.
func TestTheProxyCheckStopsWithTheReasonAndTheNextStepForEachCase(t *testing.T) {
	authority := newTestAuthority(t, "___probe___ distribution authority")
	distribution := newFakeTLSDistribution(t, authority)
	folder := operatorTrustFolder(t, authority)
	target := checkTarget(t, distribution.baseURL)
	refusing := startConnectProxy(t, connectproxy.WithRefusal(http.StatusForbidden, "destination blocked by policy 7"))
	askingForSignIn := startConnectProxy(t, connectproxy.WithBasicAuth("proxyuser", proxyTestPassword))
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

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
				"at a new install the one-line installer with the corrected variable before sh",
				"sudo onprem-ai-ctl install, after you corrected /etc/onprem-ai/control-plane/config.env",
			},
		},
		"a proxy that requires sign-in": {
			askingForSignIn.URL("", ""),
			"outbound-proxy-authentication-required",
			[]string{
				"The proxy server at http://" + askingForSignIn.Address() + " refused to open a connection to " + target.Host + ".",
				"407 Proxy Authentication Required",
				"It answered: \"sign in to the test proxy\".",
				"The proxy requires sign-in.",
				"Write the proxy's user name and password into the setting HTTPS_PROXY (http://user:password@<host>:<port>)",
			},
		},
		"a proxy that did not accept the sign-in": {
			askingForSignIn.URL("proxyuser", "___probe___wrong"),
			"outbound-proxy-authentication-required",
			[]string{
				"refused to open a connection to " + target.Host + ".",
				"407 Proxy Authentication Required",
				"The proxy did not accept the user name and password in the setting HTTPS_PROXY.",
				"Correct the user name and password in the setting HTTPS_PROXY (http://user:password@<host>:<port>)",
			},
		},
		"a proxy that refuses the connection with its status": {
			refusing.URL("", ""),
			"outbound-proxy-refused",
			[]string{
				"The proxy server at http://" + refusing.Address() + " refused to open a connection to " + target.Host + ".",
				"403 Forbidden",
				"It answered: \"destination blocked by policy 7\".",
				"Ask the network team to allow connections to " + target.Host + " through the proxy",
				"If this machine reaches " + target.Host + " directly, name it in the setting NO_PROXY instead: NO_PROXY=" + target.Hostname(),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			assertProxyCheckFailure(t, checkForTest(t, scenario.httpsProxy, "", distribution.baseURL, folder), scenario.code, scenario.want...)
		})
	}
}

// TestTheProxyCheckNamesAnUntrustedCertificateWithTheFoldersNextStep pins the
// certificate case of decision E2: a proxy that decrypts and inspects TLS
// with a certificate authority the trust folder does not hold fails the
// request's verification, and the message says the certificate did not arrive
// intact, names the proxy, and says to copy the proxy's certificate authority
// into the folder.
func TestTheProxyCheckNamesAnUntrustedCertificateWithTheFoldersNextStep(t *testing.T) {
	distributionAuthority := newTestAuthority(t, "___probe___ distribution authority")
	distribution := newFakeTLSDistribution(t, distributionAuthority)
	inspector := newTestAuthority(t, "___probe___ proxy inspection authority")
	inspectingCertificate, err := inspector.ServerCertificate(proxiedHost)
	if err != nil {
		t.Fatal(err)
	}
	inspecting := startConnectProxy(t, connectproxy.WithTLSInspection(&tls.Config{
		Certificates: []tls.Certificate{inspectingCertificate}, MinVersion: tls.VersionTLS12,
	}))
	// An empty folder: the machine's system roots alone, which hold neither
	// the proxy's authority nor the distribution service's.
	folder := t.TempDir()

	err = checkForTest(t, inspecting.URL("", ""), "", distribution.baseURL, folder)

	assertProxyCheckFailure(t, err, "outbound-proxy-certificate-untrusted",
		"The certificate of "+checkTarget(t, distribution.baseURL).Host+" did not arrive intact through the proxy server at http://"+inspecting.Address()+".",
		"the proxy decrypts and inspects TLS connections with a certificate authority this machine does not trust",
		"Copy the proxy's certificate authority into "+folder,
		"tls: failed to verify certificate: x509: certificate signed by unknown authority",
	)
}

// TestTheProxyCheckSkipsATargetTheProxyDoesNotCarry pins what the check does
// not do: a plain HTTP software release URL and a destination the exceptions
// list names are never requested through the proxy, because the install's
// own downloads take that path without the proxy.
func TestTheProxyCheckSkipsATargetTheProxyDoesNotCarry(t *testing.T) {
	authority := newTestAuthority(t, "___probe___ distribution authority")
	distribution := newFakeTLSDistribution(t, authority)
	tunnel := startConnectProxy(t, connectproxy.WithBasicAuth("proxyuser", proxyTestPassword))
	folder := operatorTrustFolder(t, authority)

	plainHTTP := strings.Replace(distribution.baseURL, "https://", "http://", 1)
	if err := checkForTest(t, tunnel.URL("proxyuser", proxyTestPassword), "", plainHTTP, folder); err != nil {
		t.Fatalf("a plain HTTP mirror must not be checked through the proxy: %v", err)
	}
	if err := checkForTest(t, tunnel.URL("proxyuser", proxyTestPassword), proxiedHost, distribution.baseURL, folder); err != nil {
		t.Fatalf("an exempt destination must not be checked through the proxy: %v", err)
	}
	if tunnels := tunnel.Tunnels(); len(tunnels) != 0 {
		t.Fatalf("the proxy tunneled %v, want no request at all", tunnels)
	}
}

// TestAProxySettingIsShownWithoutItsSignInWhateverThePasswordHolds, the scheme
// staying in front only when it is one.
func TestAProxySettingIsShownWithoutItsSignInWhateverThePasswordHolds(t *testing.T) {
	for setting, want := range map[string]string{
		"http://user:___probe___@proxy:3128":     "http://[REDACTED]@proxy:3128",
		"http://user:a/b@___probe___@proxy:3128": "http://[REDACTED]@proxy:3128",
		"user:___probe___@proxy:3128":            "[REDACTED]@proxy:3128",
		"user:___probe___://cd@proxy:3128":       "[REDACTED]@proxy:3128",
		"user:ab://___probe___@proxy:3128":       "[REDACTED]@proxy:3128",
		"http://proxy:3128":                      "http://proxy:3128",
	} {
		if got := redactProxySetting(setting); got != want {
			t.Errorf("redactProxySetting(%q) = %q, want %q", setting, got, want)
		}
	}
}
