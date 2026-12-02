package nodeidentity_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
)

// serveHandshakes accepts TLS handshakes with the certificate until the
// listener closes; every handshake's outcome and the server name it carried
// are sent on the returned channels. The answered address is the loopback
// IP and port.
func serveHandshakes(t *testing.T, authority *testpki.Authority, certificate tls.Certificate) (string, <-chan error, <-chan string) {
	t.Helper()
	config := authority.ServerTLSConfig(certificate, false)
	config.NextProtos = []string{"h2"}
	plain, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := tls.NewListener(plain, config)
	t.Cleanup(func() { _ = listener.Close() })
	outcomes := make(chan error, 16)
	serverNames := make(chan string, 16)
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			outcomes <- connection.(*tls.Conn).HandshakeContext(context.Background())
			serverNames <- connection.(*tls.Conn).ConnectionState().ServerName
			_ = connection.Close()
		}
	}()
	return listener.Addr().String(), outcomes, serverNames
}

// localhostAddress is the same listener dialled by host name.
func localhostAddress(t *testing.T, address string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	return net.JoinHostPort("localhost", port)
}

// enroll joins over a connection that is only the outer TLS with the join's
// own server rule: these tests are about that rule, and their server speaks
// TLS and nothing after it. The call itself fails once the handshake is
// done (the server closes); a refusal of the server's certificate is what
// they assert. The bounded context ends the call's wait either way.
func enroll(address string, authority *testpki.Authority) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := nodeidentity.Enroll(ctx, nodeidentity.EnrollRequest{
		ControlPlaneAddress:   address,
		JoinToken:             "___probe___join-token",
		PinnedRootFingerprint: authority.Fingerprint(),
		Dial: func(verifyOuter func(tls.ConnectionState) error) []grpc.DialOption {
			config := &tls.Config{
				MinVersion:         tls.VersionTLS13,
				ServerName:         nodeidentity.ServerName(address),
				InsecureSkipVerify: true, //nolint:gosec // the join's server rule replaces the standard verification
				VerifyConnection:   verifyOuter,
				NextProtos:         []string{"h2"},
			}
			return []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(config))}
		},
	})
	return err
}

func serverCertificateRefusal(err error) (*nodeidentity.Failure, bool) {
	var failure *nodeidentity.Failure
	if errors.As(err, &failure) && failure.Code == "server-certificate-refused" {
		return failure, true
	}
	return nil, false
}

// TestEnrollmentVerifiesTheDialledIPThroughThePinnedRoot: dialling a plain
// IP address, a certificate from the pinned root naming that IP passes, and
// the node sends no server name (TLS carries none for an IP address).
func TestEnrollmentVerifiesTheDialledIPThroughThePinnedRoot(t *testing.T) {
	nodeidentity.UseSystemRootsForTest(t, x509.NewCertPool())
	authority, err := testpki.NewAuthority("root")
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := authority.ServerCertificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	address, outcomes, serverNames := serveHandshakes(t, authority, certificate)
	if failure, refused := serverCertificateRefusal(enroll(address, authority)); refused {
		t.Fatalf("a certificate naming the dialled IP was refused: %s", failure.Message)
	}
	if handshake := <-outcomes; handshake != nil {
		t.Fatalf("the handshake failed: %v", handshake)
	}
	if serverName := <-serverNames; serverName != "" {
		t.Fatalf("the node sent server name %q for an IP address, want none", serverName)
	}
}

// TestEnrollmentSendsTheDialledHostNameAndVerifiesIt: dialling a host name,
// the node sends it as the server name, and a certificate from the pinned
// root naming it passes.
func TestEnrollmentSendsTheDialledHostNameAndVerifiesIt(t *testing.T) {
	nodeidentity.UseSystemRootsForTest(t, x509.NewCertPool())
	authority, err := testpki.NewAuthority("root")
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := authority.ServerCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	address, outcomes, serverNames := serveHandshakes(t, authority, certificate)
	if failure, refused := serverCertificateRefusal(enroll(localhostAddress(t, address), authority)); refused {
		t.Fatalf("a certificate naming the dialled host name was refused: %s", failure.Message)
	}
	if handshake := <-outcomes; handshake != nil {
		t.Fatalf("the handshake failed: %v", handshake)
	}
	if serverName := <-serverNames; serverName != "localhost" {
		t.Fatalf("the node sent server name %q, want the dialled host name localhost", serverName)
	}
}

// TestEnrollmentAcceptsAPublicCertificateWithoutThePinnedRoot: a control
// plane serving a certificate from a certificate authority this machine
// trusts verifies through the system roots; it need not present the pinned
// root at all.
func TestEnrollmentAcceptsAPublicCertificateWithoutThePinnedRoot(t *testing.T) {
	public, err := testpki.NewAuthority("___probe___ public certificate authority")
	if err != nil {
		t.Fatal(err)
	}
	own, err := testpki.NewAuthority("root")
	if err != nil {
		t.Fatal(err)
	}
	systemRoots := x509.NewCertPool()
	systemRoots.AddCert(public.Certificate)
	nodeidentity.UseSystemRootsForTest(t, systemRoots)
	certificate, err := public.ServerCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	certificate.Certificate = certificate.Certificate[:1] // the leaf alone
	address, outcomes, _ := serveHandshakes(t, public, certificate)
	if failure, refused := serverCertificateRefusal(enroll(localhostAddress(t, address), own)); refused {
		t.Fatalf("a public certificate naming the address was refused: %s", failure.Message)
	}
	if handshake := <-outcomes; handshake != nil {
		t.Fatalf("the handshake failed: %v", handshake)
	}
}

// TestEnrollmentRefusesACertificateThatDoesNotNameTheDialledAddress: a
// certificate from the pinned root naming other addresses is refused before
// the join token is sent, with the operator's message: the address, what the
// certificate names, and the next step.
func TestEnrollmentRefusesACertificateThatDoesNotNameTheDialledAddress(t *testing.T) {
	nodeidentity.UseSystemRootsForTest(t, x509.NewCertPool())
	authority, err := testpki.NewAuthority("root")
	if err != nil {
		t.Fatal(err)
	}
	elsewhere, err := authority.ServerCertificate("control-plane.___probe___.example", "192.0.2.7")
	if err != nil {
		t.Fatal(err)
	}
	address, outcomes, _ := serveHandshakes(t, authority, elsewhere)
	err = enroll(address, authority)
	failure, refused := serverCertificateRefusal(err)
	if !refused {
		t.Fatalf("Enroll() = %v, want the server-certificate-refused refusal", err)
	}
	if !failure.Expected {
		t.Fatal("a certificate that does not name the address is an expected failure")
	}
	for _, want := range []string{address, "control-plane.___probe___.example, 192.0.2.7",
		"must name the address in the install command", "Configuration, Security, Certificates"} {
		if !strings.Contains(failure.Message, want) {
			t.Fatalf("the refusal %q must contain %q", failure.Message, want)
		}
	}
	if strings.Contains(failure.Message, "___probe___join-token") {
		t.Fatal("the join token reached the refusal")
	}
	if handshake := <-outcomes; handshake == nil {
		t.Fatal("the server saw a completed handshake for a certificate without the dialled address")
	}
}

// TestEnrollmentRefusesACertificateFromAnUnpinnedRoot: a certificate naming
// the address from a root that is neither trusted by this machine nor the
// pinned one is refused, with the next step.
func TestEnrollmentRefusesACertificateFromAnUnpinnedRoot(t *testing.T) {
	nodeidentity.UseSystemRootsForTest(t, x509.NewCertPool())
	stranger, err := testpki.NewAuthority("___probe___ stranger root")
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := testpki.NewAuthority("root")
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := stranger.ServerCertificate("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	address, outcomes, _ := serveHandshakes(t, stranger, certificate)
	failure, refused := serverCertificateRefusal(enroll(address, pinned))
	if !refused {
		t.Fatal("a certificate from an unpinned root was not refused")
	}
	for _, want := range []string{address, "Servers, Add Inference Node"} {
		if !strings.Contains(failure.Message, want) {
			t.Fatalf("the refusal %q must contain %q", failure.Message, want)
		}
	}
	if handshake := <-outcomes; handshake == nil {
		t.Fatal("the server saw a completed handshake for a certificate from an unpinned root")
	}
}
