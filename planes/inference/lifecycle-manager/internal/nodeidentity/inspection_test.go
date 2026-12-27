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

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy/connectproxy"
)

// The case the inference node transport exists for
// (docs/architecture/inference-node-transport.md, R2 and R3): the
// node's network decrypts every TLS connection with a certificate authority
// this machine trusts, as company machines do. The node's call still reaches
// the control plane, authenticated by its own certificate inside, because
// the inner TLS trusts only the control plane's own root.

// inspectingNetwork is a TLS-inspecting forward proxy whose root this
// machine trusts, and the node's proxy setting for it.
func inspectingNetwork(t *testing.T) (*connectproxy.Proxy, *outboundproxy.Proxy) {
	t.Helper()
	inspector, err := testpki.NewAuthority("___probe___ corporate inspection root")
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := inspector.ServerCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	machineRoots := x509.NewCertPool()
	machineRoots.AddCert(inspector.Certificate)
	nodeidentity.UseSystemRootsForTest(t, machineRoots)
	proxy, err := connectproxy.Start(connectproxy.WithTLSInspection(&tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{certificate},
		NextProtos:   []string{"http/1.1"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.Stop)
	outbound, err := outboundproxy.New(outboundproxy.ConfigurationFile, proxy.URL("", ""), "")
	if err != nil {
		t.Fatal(err)
	}
	return proxy, outbound
}

// proxied is the fake's port on "localhost." (the trailing dot), which Go's
// proxy rules send through the proxy, unlike localhost itself.
func proxied(t *testing.T, address string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	return net.JoinHostPort("localhost.", port)
}

func TestTheManagementConnectionWorksThroughAnInspectingProxy(t *testing.T) {
	fake, err := fakecontrolplane.Start("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Stop)
	proxy, outbound := inspectingNetwork(t)
	identity, err := fake.Authority().NodeIdentity(t.TempDir(), "00000000-0000-4000-8000-0000000000a7")
	if err != nil {
		t.Fatal(err)
	}
	address := proxied(t, fake.Address())
	dialer := grpctransport.ConnectionDialer(transport.ConnectionManagement, identity, outbound)
	connection, err := grpc.NewClient(grpctransport.Target(address), dialer.DialOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// Leaving is one unary call on the management connection, carrying the
	// node's certificate: the fake answers it from the identity the inner
	// TLS presented.
	if _, err := platformv1.NewInferenceNodeEnrollmentServiceClient(connection).
		LeaveInferenceNode(ctx, &platformv1.LeaveInferenceNodeRequest{}); err != nil {
		t.Fatalf("the call through the inspecting proxy failed: %v", err)
	}
	if tunnels := proxy.Tunnels(); len(tunnels) == 0 {
		t.Fatal("the connection did not go through the proxy")
	}
	handshakes := fake.Handshakes()
	if len(handshakes) == 0 || handshakes[0].PresentedInferenceNodeID != "00000000-0000-4000-8000-0000000000a7" {
		t.Fatalf("handshakes = %+v, want the node authenticated inside the inspected connection", handshakes)
	}
}

// Something other than the control plane answers inside the connection:
// the endpoint's certificate is not from the root the node's trust bundle
// holds. The outer layer passes (this machine trusts the inspecting proxy),
// so the inner layer is what refuses, and the refusal names the proxy and
// the exemption to make.
func TestAProxyThatAnswersInsideTheConnectionIsRefused(t *testing.T) {
	fake, err := fakecontrolplane.Start("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Stop)
	_, outbound := inspectingNetwork(t)
	stranger, err := testpki.NewAuthority("___probe___ not the control plane's root")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := stranger.NodeIdentity(t.TempDir(), "00000000-0000-4000-8000-0000000000a8")
	if err != nil {
		t.Fatal(err)
	}
	address := proxied(t, fake.Address())
	material, err := identity.Load()
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := grpctransport.FromMaterial(material, outbound)(address)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err = credentials.Dialer(transport.ConnectionManagement).DialContext(ctx, address)
	var inner *transport.InnerHandshakeError
	if !errors.As(err, &inner) || !inner.Untrusted {
		t.Fatalf("got %v, want the inner TLS to refuse the endpoint", err)
	}
	for _, want := range []string{"exempt the control plane's address from TLS inspection", "through the proxy"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the refusal %q does not contain %q", err, want)
		}
	}
	if len(fake.Handshakes()) != 0 {
		t.Fatal("the fake accepted a connection the node refused")
	}
}
