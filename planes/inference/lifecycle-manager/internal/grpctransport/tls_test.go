package grpctransport

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy/connectproxy"
)

// ownMaterial is a node's membership under own.
func ownMaterial(t *testing.T, own *testpki.Authority) *nodeidentity.Material {
	t.Helper()
	identity, err := own.NodeIdentity(t.TempDir(), "00000000-0000-4000-8000-0000000000e2")
	if err != nil {
		t.Fatal(err)
	}
	material, err := identity.Load()
	if err != nil {
		t.Fatal(err)
	}
	return material
}

// handshakeWith runs one TLS handshake from the node's configuration for the
// dialled host ("127.0.0.1" or "localhost") against a server presenting a
// certificate from issuer naming the names, the node trusting own, and
// answers the server name the server saw and the client's outcome.
func handshakeWith(t *testing.T, issuer, own *testpki.Authority, dialledHost string, names ...string) (string, error) {
	t.Helper()
	identity, err := own.NodeIdentity(t.TempDir(), "00000000-0000-4000-8000-0000000000e1")
	if err != nil {
		t.Fatal(err)
	}
	material, err := identity.Load()
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := issuer.ServerCertificate(names...)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serverTLS := issuer.ServerTLSConfig(certificate, false)
	listener := tls.NewListener(plain, serverTLS)
	t.Cleanup(func() { _ = listener.Close() })
	served := make(chan string, 1)
	go func() {
		accepted, err := listener.Accept()
		if err != nil {
			served <- ""
			return
		}
		_ = accepted.(*tls.Conn).HandshakeContext(context.Background())
		served <- accepted.(*tls.Conn).ConnectionState().ServerName
		_ = accepted.Close()
	}()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	address := net.JoinHostPort(dialledHost, port)
	config := clientTLSConfig(material, address, nil)
	dialled, err := (&tls.Dialer{Config: config}).DialContext(context.Background(), "tcp", address)
	if err == nil {
		_ = dialled.Close()
	}
	return <-served, err
}

// TestEveryConnectionSendsTheDialledHostAndVerifiesTheDialledAddress: the
// connection's server name is the dialled host name (none for an IP), and
// the certificate must name the dialled address and chain to the trust
// bundle (or this machine's roots, which nodeidentity's own tests cover).
func TestEveryConnectionSendsTheDialledHostAndVerifiesTheDialledAddress(t *testing.T) {
	own, err := testpki.NewAuthority("___probe___ own root")
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := testpki.NewAuthority("onprem.ai control plane root ___probe___ stranger")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		issuer     *testpki.Authority
		host       string
		presented  []string
		serverName string
		refused    string
	}{
		{"an IP address is verified as an IP and sends no server name", own, "127.0.0.1", []string{"127.0.0.1"}, "", ""},
		{"a host name is sent and verified", own, "localhost", []string{"localhost"}, "localhost", ""},
		{"a certificate without the dialled IP is refused", own, "127.0.0.1", []string{"localhost"}, "", "does not name 127.0.0.1 (it names localhost)"},
		{"a certificate without the dialled host name is refused", own, "localhost", []string{"127.0.0.1"}, "localhost", "does not name localhost (it names 127.0.0.1)"},
		{"another control plane's root is refused by name", stranger, "127.0.0.1", []string{"127.0.0.1"}, "", "belongs to a different control plane (its certificate is issued by another root, SHA-256 " + stranger.Fingerprint() + ")"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			serverName, err := handshakeWith(t, testCase.issuer, own, testCase.host, testCase.presented...)
			if serverName != testCase.serverName {
				t.Fatalf("the server saw server name %q, want %q", serverName, testCase.serverName)
			}
			if testCase.refused == "" {
				if err != nil {
					t.Fatalf("the handshake was refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), testCase.refused) {
				t.Fatalf("handshake = %v, want a refusal containing %q", err, testCase.refused)
			}
		})
	}
}

// TestTheReachabilityCheckGoesThroughTheProxyAndNamesADecryptingOne: the
// doctor's check dials the way every connection dials: through the proxy,
// verifying the control plane by the one server rule; a proxy that presents
// its own certificate is named as decrypting.
func TestTheReachabilityCheckGoesThroughTheProxyAndNamesADecryptingOne(t *testing.T) {
	own, err := testpki.NewAuthority("___probe___ own root")
	if err != nil {
		t.Fatal(err)
	}
	material := ownMaterial(t, own)
	certificate, err := own.ServerCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := tls.NewListener(plain, own.ServerTLSConfig(certificate, false))
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			accepted, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_ = accepted.(*tls.Conn).HandshakeContext(context.Background())
				_ = accepted.Close()
			}()
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	address := net.JoinHostPort("localhost.", port)

	tunnel, err := connectproxy.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tunnel.Stop)
	proxy, err := outboundproxy.New(outboundproxy.ConfigurationFile, tunnel.URL("", ""), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckControlPlaneReachable(context.Background(), material, address, proxy); err != nil {
		t.Fatalf("the check through the proxy failed: %v", err)
	}
	if len(tunnel.Tunnels()) != 1 {
		t.Fatalf("tunnels = %v, want the check to go through the proxy", tunnel.Tunnels())
	}

	inspector, err := testpki.NewAuthority("___probe___ inspecting proxy")
	if err != nil {
		t.Fatal(err)
	}
	inspectorCertificate, err := inspector.ServerCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	decrypting, err := connectproxy.Start(connectproxy.WithTLSInspection(&tls.Config{Certificates: []tls.Certificate{inspectorCertificate}}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(decrypting.Stop)
	inspected, err := outboundproxy.New(outboundproxy.ConfigurationFile, decrypting.URL("", ""), "")
	if err != nil {
		t.Fatal(err)
	}
	err = CheckControlPlaneReachable(context.Background(), material, address, inspected)
	var named *outboundproxy.InspectedError
	if !errors.As(err, &named) {
		t.Fatalf("the check through a decrypting proxy = %v, want the decrypting proxy named", err)
	}
}

// TestTheChecksNameThePortForInferenceNodes: a control plane with a port of its
// own for inference nodes refuses them on the API's port. The certificate there is
// the right one, so only the answer to a request says that the port is wrong.
func TestTheChecksNameThePortForInferenceNodes(t *testing.T) {
	own, err := testpki.NewAuthority("___probe___ own root")
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := own.ServerCertificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	material := ownMaterial(t, own)
	const refusal = "This is the port for API clients. Inference nodes connect to port 9443 of this control plane machine."
	for _, testCase := range []struct {
		name    string
		status  int
		refused bool
	}{
		{"the API's port", http.StatusMisdirectedRequest, true},
		{"the port for inference nodes", http.StatusBadRequest, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			edge := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path != "/inference-node/v1/connect/enrollment" {
					t.Errorf("the check asked for %s", request.URL.Path)
				}
				http.Error(writer, refusal, testCase.status)
			}))
			edge.TLS = own.ServerTLSConfig(certificate, false)
			edge.StartTLS()
			t.Cleanup(edge.Close)
			address := edge.Listener.Addr().String()

			for check, err := range map[string]error{
				"CheckControlPlaneAgainstPinnedRoot": CheckControlPlaneAgainstPinnedRoot(context.Background(), address, own.Fingerprint(), nil),
				"CheckControlPlaneReachable":         CheckControlPlaneReachable(context.Background(), material, address, nil),
			} {
				if (err != nil) != testCase.refused {
					t.Errorf("%s = %v, want refused %v", check, err, testCase.refused)
				}
				if testCase.refused && !strings.Contains(fmt.Sprint(err), address+" takes no inference nodes on this port: "+refusal) {
					t.Errorf("%s does not name the right port: %v", check, err)
				}
			}
		})
	}
}
