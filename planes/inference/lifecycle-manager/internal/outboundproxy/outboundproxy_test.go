package outboundproxy_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy/connectproxy"
)

// The tests reach their servers as "localhost." (the trailing dot): Go's
// proxy rules never send localhost or a loopback address through a proxy,
// and the absolute name is neither while it still resolves on this machine.
const proxiedHost = "localhost."

const proxyPassword = "___probe___proxy-secret"

func startProxy(t *testing.T, options ...connectproxy.Option) *connectproxy.Proxy {
	t.Helper()
	proxy, err := connectproxy.Start(options...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.Stop)
	return proxy
}

func newProxy(t *testing.T, httpsProxy, noProxy string) *outboundproxy.Proxy {
	t.Helper()
	proxy, err := outboundproxy.New(outboundproxy.ConfigurationFile, httpsProxy, noProxy)
	if err != nil {
		t.Fatal(err)
	}
	return proxy
}

// proxiedAddress is the server's port on the proxied host name.
func proxiedAddress(t *testing.T, listenerAddress string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(listenerAddress)
	if err != nil {
		t.Fatal(err)
	}
	return net.JoinHostPort(proxiedHost, port)
}

// grpcServer is a TLS gRPC server answering the health service with a
// certificate for localhost from authority.
func grpcServer(t *testing.T, authority *testpki.Authority) string {
	t.Helper()
	certificate, err := authority.ServerCertificate("localhost", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS13,
	})))
	grpc_health_v1.RegisterHealthServer(server, health.NewServer())
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String()
}

// checkHealth calls the health service once at address through proxy,
// verifying the server against roots, and answers the call's error.
func checkHealth(t *testing.T, proxy *outboundproxy.Proxy, address string, roots *x509.CertPool) error {
	t.Helper()
	connection, err := grpc.NewClient("passthrough:///"+address,
		grpc.WithContextDialer(proxy.DialContext),
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: roots, ServerName: "localhost", MinVersion: tls.VersionTLS13})))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close() }()
	_, err = grpc_health_v1.NewHealthClient(connection).Check(context.Background(), &grpc_health_v1.HealthCheckRequest{},
		grpc.WaitForReady(false))
	return err
}

func authority(t *testing.T) *testpki.Authority {
	t.Helper()
	root, err := testpki.NewAuthority("___probe___ proxy test root")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func roots(root *testpki.Authority) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(root.Certificate)
	return pool
}

func TestAGRPCConnectionGoesThroughTheProxyWithItsSignIn(t *testing.T) {
	root := authority(t)
	server := grpcServer(t, root)
	proxy := startProxy(t, connectproxy.WithBasicAuth("proxyuser", proxyPassword))
	target := proxiedAddress(t, server)

	if err := checkHealth(t, newProxy(t, proxy.URL("proxyuser", proxyPassword), ""), target, roots(root)); err != nil {
		t.Fatalf("the call through the proxy failed: %v", err)
	}
	if tunnels := proxy.Tunnels(); !slices.Equal(tunnels, []string{target}) {
		t.Fatalf("tunnels = %v, want one to %s", tunnels, target)
	}
}

func TestNoProxyAndLoopbackGoDirect(t *testing.T) {
	root := authority(t)
	server := grpcServer(t, root)
	proxy := startProxy(t)
	target := proxiedAddress(t, server)

	if err := checkHealth(t, newProxy(t, proxy.URL("", ""), "localhost."), target, roots(root)); err != nil {
		t.Fatalf("the direct call failed: %v", err)
	}
	if err := checkHealth(t, newProxy(t, proxy.URL("", ""), ""), server, roots(root)); err != nil {
		t.Fatalf("the loopback call failed: %v", err)
	}
	if err := checkHealth(t, newProxy(t, "", ""), target, roots(root)); err != nil {
		t.Fatalf("the call without a proxy failed: %v", err)
	}
	if tunnels := proxy.Tunnels(); len(tunnels) != 0 {
		t.Fatalf("tunnels = %v, want none: NO_PROXY, loopback and no proxy all go direct", tunnels)
	}
}

func TestAnUnreachableProxySaysSoWithTheNextStep(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddress := listener.Addr().String()
	_ = listener.Close()
	proxy := newProxy(t, "http://proxyuser:"+proxyPassword+"@"+closedAddress, "")

	_, err = proxy.DialContext(context.Background(), "localhost.:443")
	var unreachable *outboundproxy.UnreachableError
	if !errors.As(err, &unreachable) {
		t.Fatalf("DialContext = %v, want an UnreachableError", err)
	}
	message := err.Error()
	for _, want := range []string{
		"could not reach its proxy server at http://[REDACTED]@" + closedAddress,
		"Check that HTTPS_PROXY in the inference node's configuration file names the proxy",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("message = %q, want it to contain %q", message, want)
		}
	}
	assertNoSecretAndNoInternalName(t, message)
}

func TestAProxyRefusingTheTunnelNamesItsStatusAndReason(t *testing.T) {
	proxy := startProxy(t, connectproxy.WithRefusal(http.StatusForbidden, "destination blocked by policy 7"))
	client := newProxy(t, proxy.URL("", ""), "")

	_, err := client.DialContext(context.Background(), "localhost.:443")
	var refused *outboundproxy.RefusedError
	if !errors.As(err, &refused) || refused.StatusCode != http.StatusForbidden {
		t.Fatalf("DialContext = %v, want a 403 RefusedError", err)
	}
	message := err.Error()
	for _, want := range []string{"refused to open a connection to localhost.:443 (403 Forbidden)",
		`It answered: "destination blocked by policy 7"`, "add it to NO_PROXY"} {
		if !strings.Contains(message, want) {
			t.Fatalf("message = %q, want it to contain %q", message, want)
		}
	}
	assertNoSecretAndNoInternalName(t, message)
}

func TestAProxyAskingForSignInSaysWhereTheCredentialsGo(t *testing.T) {
	proxy := startProxy(t, connectproxy.WithBasicAuth("proxyuser", proxyPassword))

	_, err := newProxy(t, proxy.URL("", ""), "").DialContext(context.Background(), "localhost.:443")
	if err == nil || !strings.Contains(err.Error(), "407 Proxy Authentication Required") ||
		!strings.Contains(err.Error(), "write its user name and password into HTTPS_PROXY") {
		t.Fatalf("without credentials = %v", err)
	}
	_, err = newProxy(t, proxy.URL("proxyuser", "___probe___wrong"), "").DialContext(context.Background(), "localhost.:443")
	if err == nil || !strings.Contains(err.Error(), "did not accept the user name and password") {
		t.Fatalf("with wrong credentials = %v", err)
	}
	if strings.Contains(err.Error(), "___probe___wrong") {
		t.Fatalf("the message carries the password: %v", err)
	}
}

func TestAnHTTPDownloadGoesThroughTheProxy(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer, "release bytes")
	}))
	t.Cleanup(server.Close)
	proxy := startProxy(t, connectproxy.WithBasicAuth("proxyuser", proxyPassword))
	client := newProxy(t, proxy.URL("proxyuser", proxyPassword), "").HTTPClient(0)
	transport := client.Transport.(*http.Transport) //nolint:forcetypeassert // the client this package builds
	transport.TLSClientConfig = &tls.Config{RootCAs: certPoolOf(server.Certificate()), ServerName: "example.com", MinVersion: tls.VersionTLS12}
	target := "https://" + proxiedAddress(t, server.Listener.Addr().String()) + "/release"

	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("the download through the proxy failed: %v", err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if string(body) != "release bytes" || len(proxy.Tunnels()) != 1 {
		t.Fatalf("body = %q, tunnels = %v", body, proxy.Tunnels())
	}
}

func TestAnHTTPDownloadThroughARefusingProxyCarriesTheOperatorMessage(t *testing.T) {
	proxy := startProxy(t, connectproxy.WithRefusal(http.StatusForbidden, "not on the allow list"))
	client := newProxy(t, proxy.URL("", ""), "").HTTPClient(0)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://localhost.:1/release", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err == nil {
		_ = response.Body.Close()
	}
	var refused *outboundproxy.RefusedError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), `It answered: "not on the allow list"`) {
		t.Fatalf("Do = %v, want the proxy's refusal with its reason", err)
	}

	closed := newProxy(t, "http://127.0.0.1:1", "").HTTPClient(0)
	response, err = closed.Do(request)
	if err == nil {
		_ = response.Body.Close()
	}
	var unreachable *outboundproxy.UnreachableError
	if !errors.As(err, &unreachable) {
		t.Fatalf("Do through an unreachable proxy = %v, want an UnreachableError", err)
	}
}

func TestADecryptingProxyIsNamedWithTheExemptionStep(t *testing.T) {
	root := authority(t)
	server := grpcServer(t, root)
	inspector := authority(t)
	inspectorCertificate, err := inspector.ServerCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	proxy := startProxy(t, connectproxy.WithTLSInspection(&tls.Config{Certificates: []tls.Certificate{inspectorCertificate}}))
	client := newProxy(t, proxy.URL("", ""), "")
	target := proxiedAddress(t, server)

	err = checkHealth(t, client, target, roots(root))
	if err == nil {
		t.Fatal("the call through a decrypting proxy succeeded; the certificate must not verify")
	}
	explained := client.ExplainServerCertificateRefusal(target, errors.New("x509: certificate signed by unknown authority"))
	var inspected *outboundproxy.InspectedError
	if !errors.As(explained, &inspected) {
		t.Fatalf("explained = %v, want an InspectedError", explained)
	}
	for _, want := range []string{"decrypts and inspects TLS connections",
		"exempt the control plane's address localhost. from TLS inspection on the proxy",
		"sudo systemctl restart onprem-ai-inference-node"} {
		if !strings.Contains(explained.Error(), want) {
			t.Fatalf("message = %q, want %q", explained.Error(), want)
		}
	}
	assertNoSecretAndNoInternalName(t, explained.Error())
	if direct := newProxy(t, "", "").ExplainServerCertificateRefusal(target, io.EOF); !errors.Is(direct, io.EOF) {
		t.Fatalf("a direct connection's refusal must pass through unchanged, got %v", direct)
	}
}

func TestTheSettingsAreValidatedAndNeverRepeatTheCredentials(t *testing.T) {
	if proxy := newProxy(t, "", "10.0.0.0/8"); proxy.InUse() || proxy.Environment() != nil {
		t.Fatalf("an empty HTTPS_PROXY must mean no proxy: %+v", proxy)
	}
	proxy := newProxy(t, "proxyuser:"+proxyPassword+"@10.0.0.9:3128", "10.0.0.1,.corp.example")
	if proxy.Address() != "http://[REDACTED]@10.0.0.9:3128" {
		t.Fatalf("Address = %q", proxy.Address())
	}
	environment := proxy.Environment()
	if environment["HTTPS_PROXY"] != "http://proxyuser:"+proxyPassword+"@10.0.0.9:3128" ||
		environment["https_proxy"] != environment["HTTPS_PROXY"] || environment["NO_PROXY"] != "10.0.0.1,.corp.example" {
		t.Fatalf("Environment = %v", environment)
	}
	if proxy.For("10.0.0.1:443") != nil || proxy.For("cp.corp.example:443") != nil || proxy.For("203.0.113.7:443") == nil {
		t.Fatal("NO_PROXY must exempt the listed address and domain, and only them")
	}
	for _, bad := range []string{"socks5://proxyuser:" + proxyPassword + "@10.0.0.9:1080", "http://proxyuser:" + proxyPassword + "@"} {
		_, err := outboundproxy.New(outboundproxy.ConfigurationFile, bad, "")
		if err == nil || !strings.Contains(err.Error(), "HTTPS_PROXY in the inference node's configuration file") {
			t.Fatalf("New(%q) = %v, want a refusal naming the setting", bad, err)
		}
		assertNoSecretAndNoInternalName(t, err.Error())
	}
}

func TestRedactSettingRemovesTheCredentialsInEveryShape(t *testing.T) {
	for setting, want := range map[string]string{
		"http://proxyuser:" + proxyPassword + "@10.0.0.9:3128":      "http://[REDACTED]@10.0.0.9:3128",
		"proxyuser:" + proxyPassword + "@10.0.0.9:3128":             "[REDACTED]@10.0.0.9:3128",
		"http://proxyuser:" + proxyPassword + "@[2001:db8::9]:3128": "http://[REDACTED]@[2001:db8::9]:3128",
		"http://10.0.0.9:3128":                                      "http://10.0.0.9:3128",
		// Passwords with characters that end a URL's host, or that nobody encoded.
		"http://proxyuser:a/" + proxyPassword + "@10.0.0.9:3128":  "http://[REDACTED]@10.0.0.9:3128",
		"http://proxyuser:a@" + proxyPassword + "@10.0.0.9:3128":  "http://[REDACTED]@10.0.0.9:3128",
		"http://proxyuser:a " + proxyPassword + "@10.0.0.9:3128":  "http://[REDACTED]@10.0.0.9:3128",
		"HTTP://proxyuser:" + proxyPassword + "@10.0.0.9:3128":    "HTTP://[REDACTED]@10.0.0.9:3128",
		"http://proxyuser:" + strings.Repeat("x", 300) + "@proxy": "http://[REDACTED]@proxy",
		// Only a scheme stays in front: here the text before :// is a sign-in.
		"proxyuser:a://" + proxyPassword + "@10.0.0.9:3128": "[REDACTED]@10.0.0.9:3128",
	} {
		if got := outboundproxy.RedactSetting(setting); got != want {
			t.Fatalf("RedactSetting(%q) = %q, want %q", setting, got, want)
		}
	}
}

func certPoolOf(certificate *x509.Certificate) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(certificate)
	return pool
}

func assertNoSecretAndNoInternalName(t *testing.T, message string) {
	t.Helper()
	if strings.Contains(message, proxyPassword) {
		t.Fatalf("the message carries the proxy password: %q", message)
	}
	for _, internal := range []string{"management stream", "lifecycle manager", "grpc", "gRPC"} {
		if strings.Contains(message, internal) {
			t.Fatalf("the message names %q: %q", internal, message)
		}
	}
}
