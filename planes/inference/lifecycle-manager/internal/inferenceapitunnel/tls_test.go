// The inference API tunnel's transport: the inference node transport, its
// inner TLS 1.3 carrying the node's certificate, asserted from the fake
// machine's own side of the handshake, never from the configuration.

package inferenceapitunnel

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"strings"
	"sync"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/grpctransport"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/inferenceapitunnel/fakegateway"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy/connectproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

var (
	testAuthorityOnce sync.Once
	testAuthority     *testpki.Authority
	testAuthorityErr  error
)

// tunnelTestAuthority is the test root every fake API gateway in this
// package serves from and every node identity is issued by.
func tunnelTestAuthority(t *testing.T) *testpki.Authority {
	t.Helper()
	testAuthorityOnce.Do(func() {
		testAuthority, testAuthorityErr = testpki.NewAuthority("___probe___ inference API tunnel test root")
	})
	if testAuthorityErr != nil {
		t.Fatalf("minting the test root: %v", testAuthorityErr)
	}
	return testAuthority
}

// testNodeID is the inference node every test identity names.
const testNodeID = "6f1c2a7e-0000-4000-8000-00000000a1b2"

// nodeCredentials writes a node identity from the test root and answers
// the production credentials source over it.
func nodeCredentials(t *testing.T) grpctransport.CredentialsSource {
	t.Helper()
	identity, err := tunnelTestAuthority(t).NodeIdentity(t.TempDir(), testNodeID)
	if err != nil {
		t.Fatalf("writing the node identity: %v", err)
	}
	return grpctransport.FromDirectory(identity, nil)
}

// gatewayMachine is the inference port as the tests run it: an edge
// certificate naming the loopback addresses the tests dial and the transport
// endpoint's certificate, both from the test root, the node's certificate
// required and verified inside, and every inner TLS session handed to record.
func gatewayMachine(t *testing.T, record func(tls.ConnectionState)) *fakegateway.Machine {
	t.Helper()
	authority := tunnelTestAuthority(t)
	return machineFrom(t, authority, authority, record, "127.0.0.1", "localhost")
}

// machineFrom is a machine whose edge certificate (naming names) comes from
// edgeAuthority and whose endpoint certificate comes from endpointAuthority.
func machineFrom(t *testing.T, edgeAuthority, endpointAuthority *testpki.Authority,
	record func(tls.ConnectionState), names ...string,
) *fakegateway.Machine {
	t.Helper()
	certificate, err := edgeAuthority.ServerCertificate(names...)
	if err != nil {
		t.Fatalf("issuing the fake machine's edge certificate: %v", err)
	}
	endpointCertificate, err := endpointAuthority.ServerCertificate(transport.TransportEndpointURI)
	if err != nil {
		t.Fatalf("issuing the fake machine's endpoint certificate: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(tunnelTestAuthority(t).Certificate)
	return &fakegateway.Machine{Certificate: certificate, EndpointCertificate: endpointCertificate,
		ClientRoots: roots, OnHandshake: record}
}

type recordedHandshakes struct {
	mu     sync.Mutex
	states []tls.ConnectionState
}

func (r *recordedHandshakes) record(state tls.ConnectionState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.states = append(r.states, state)
}

func (r *recordedHandshakes) snapshot() []tls.ConnectionState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]tls.ConnectionState(nil), r.states...)
}

func TestTheTunnelNegotiatesTLS13WithTheHybridPostQuantumKeyExchange(t *testing.T) {
	handshakes := &recordedHandshakes{}
	fake, err := fakegateway.Start("tcp", "127.0.0.1:0", gatewayMachine(t, handshakes.record))
	if err != nil {
		t.Fatalf("could not start the fake API gateway: %v", err)
	}
	t.Cleanup(fake.Stop)
	client := NewTunnelClient(testNodeID, "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	runTunnel(t, client)
	client.Reconcile(&GatewayEndpoint{URL: "grpcs://" + fake.Target(), GRPCTarget: fake.Target()})

	testwait.Eventually(t, func() bool {
		return client.ConnectionStatus().GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED
	}, "the tunnel to connect over mutual TLS")
	states := handshakes.snapshot()
	if len(states) == 0 {
		t.Fatal("the fake API gateway recorded no handshake")
	}
	for _, state := range states {
		if state.Version != tls.VersionTLS13 {
			t.Fatalf("negotiated TLS version %x, want TLS 1.3", state.Version)
		}
		if state.CurveID != tls.X25519MLKEM768 {
			t.Fatalf("negotiated key exchange %s, want X25519MLKEM768", state.CurveID)
		}
		if len(state.PeerCertificates) == 0 {
			t.Fatal("the node presented no certificate")
		}
		presented, err := nodeidentity.InferenceNodeIDOf(state.PeerCertificates[0])
		if err != nil || presented != testNodeID {
			t.Fatalf("the presented certificate names %q (%v), want %q", presented, err, testNodeID)
		}
	}
}

func TestAGatewayCertificateFromAnotherRootIsRefused(t *testing.T) {
	// The node verifies the control-plane machine against its trust bundle
	// (and this machine's roots): a server certificate from a root it does
	// not trust never gets a hello.
	stranger, err := testpki.NewAuthority("___probe___ untrusted root")
	if err != nil {
		t.Fatal(err)
	}
	fake, err := fakegateway.Start("tcp", "127.0.0.1:0", machineFrom(t, stranger, stranger, nil, "127.0.0.1"))
	if err != nil {
		t.Fatalf("could not start the fake API gateway: %v", err)
	}
	t.Cleanup(fake.Stop)
	client := NewTunnelClient(testNodeID, "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	runTunnel(t, client)
	client.Reconcile(&GatewayEndpoint{URL: "grpcs://" + fake.Target(), GRPCTarget: fake.Target()})

	testwait.Eventually(t, func() bool {
		return client.ConnectionStatus().GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED
	}, "the connection to fail on the untrusted certificate")
	if message := client.ConnectionStatus().GetError().GetMessage(); !strings.Contains(message, "certificate") {
		t.Fatalf("failure = %q, want the certificate verification's own reason", message)
	}
	if hellos := fake.Hellos(); len(hellos) != 0 {
		t.Fatalf("the untrusted gateway received %d hellos, want none", len(hellos))
	}
}

func TestANodeWithoutCredentialsNeverDialsAndSaysWhy(t *testing.T) {
	// A node that has not joined has no certificate: the source answers
	// nodeidentity.ErrNoCertificate, and the failure carries it whole.
	client := NewTunnelClient(testNodeID, "v1", func() []ReplicaForRoutes { return nil }, nil,
		grpctransport.FromDirectory(nodeidentity.In(t.TempDir()), nil))
	runTunnel(t, client)
	client.Reconcile(&GatewayEndpoint{URL: "grpcs://127.0.0.1:8452", GRPCTarget: "127.0.0.1:8452"})

	testwait.Eventually(t, func() bool {
		return client.ConnectionStatus().GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED
	}, "the connection to fail without credentials")
	if message := client.ConnectionStatus().GetError().GetMessage(); !strings.Contains(message, nodeidentity.ErrNoCertificate.Error()) {
		t.Fatalf("failure = %q, want the missing certificate named", message)
	}
}

func TestACertificateThatDoesNotNameTheDialledAddressIsRefused(t *testing.T) {
	// The certificate chains to the trusted root but names another address
	// than the one the tunnel dials: no hello, and the failure names the
	// address, what the certificate names, and the next step.
	authority := tunnelTestAuthority(t)
	fake, err := fakegateway.Start("tcp", "127.0.0.1:0",
		machineFrom(t, authority, authority, nil, "control-plane.___probe___.example"))
	if err != nil {
		t.Fatalf("could not start the fake API gateway: %v", err)
	}
	t.Cleanup(fake.Stop)
	client := NewTunnelClient(testNodeID, "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	runTunnel(t, client)
	client.Reconcile(&GatewayEndpoint{URL: "grpcs://" + fake.Target(), GRPCTarget: fake.Target()})

	testwait.Eventually(t, func() bool {
		return client.ConnectionStatus().GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_FAILED
	}, "the connection to fail on a certificate without the dialled address")
	message := client.ConnectionStatus().GetError().GetMessage()
	for _, want := range []string{fake.Target(), "it names control-plane.___probe___.example", "must name the address in the install command"} {
		if !strings.Contains(message, want) {
			t.Fatalf("failure = %q, want it to contain %q", message, want)
		}
	}
	if hellos := fake.Hellos(); len(hellos) != 0 {
		t.Fatalf("a server with a certificate for another address received %d hellos, want none", len(hellos))
	}
}

// TestTheTunnelRunsThroughTheProxy: the inference API tunnel dials through
// the node's forward proxy like every other connection, with its mutual TLS
// end to end inside the proxy's tunnel.
func TestTheTunnelRunsThroughTheProxy(t *testing.T) {
	handshakes := &recordedHandshakes{}
	fake, err := fakegateway.Start("tcp", "127.0.0.1:0", gatewayMachine(t, handshakes.record))
	if err != nil {
		t.Fatalf("could not start the fake API gateway: %v", err)
	}
	t.Cleanup(fake.Stop)
	tunnel, err := connectproxy.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tunnel.Stop)
	proxy, err := outboundproxy.New(outboundproxy.ConfigurationFile, tunnel.URL("", ""), "")
	if err != nil {
		t.Fatal(err)
	}
	// "localhost." is not a loopback name to the proxy rules, so the
	// connection takes the proxy, and the certificate names localhost.
	_, port, _ := net.SplitHostPort(fake.Target())
	target := net.JoinHostPort("localhost.", port)
	client := NewTunnelClient(testNodeID, "v1", func() []ReplicaForRoutes { return nil }, nil, nodeCredentials(t))
	client.SetOutboundProxy(proxy)
	runTunnel(t, client)
	client.Reconcile(&GatewayEndpoint{URL: "grpcs://" + target, GRPCTarget: target})

	testwait.Eventually(t, func() bool {
		return client.ConnectionStatus().GetPhase() == platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED
	}, "the tunnel to connect through the proxy")
	if tunnels := tunnel.Tunnels(); len(tunnels) == 0 || tunnels[0] != target {
		t.Fatalf("proxy tunnels = %v, want one to %s", tunnels, target)
	}
	if len(handshakes.snapshot()) == 0 {
		t.Fatal("the fake API gateway recorded no handshake: the mutual TLS did not reach it")
	}
}
