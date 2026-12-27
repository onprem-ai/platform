package managementstream

import (
	"crypto/tls"
	"net"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy/connectproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// The node's connection to the control plane through a forward proxy: the
// mutual TLS runs end to end inside the proxy's tunnel, and a proxy that
// decrypts TLS is named with the exemption the site has to make.

// proxiedControlPlaneAddress is the fake's port on "localhost." (the
// trailing dot): Go's proxy rules never send localhost or a loopback address
// through a proxy, and the absolute name is neither while it still resolves
// here and is named by the fake's certificate (localhost).
func proxiedControlPlaneAddress(t *testing.T, fake *fakecontrolplane.Server) string {
	t.Helper()
	_, port, err := net.SplitHostPort(fake.Address())
	if err != nil {
		t.Fatal(err)
	}
	return net.JoinHostPort("localhost.", port)
}

func startConnectProxy(t *testing.T, options ...connectproxy.Option) *connectproxy.Proxy {
	t.Helper()
	proxy, err := connectproxy.Start(options...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.Stop)
	return proxy
}

func TestTheConnectionToTheControlPlaneRunsThroughTheProxy(t *testing.T) {
	fake := startFake(t)
	proxy := startConnectProxy(t, connectproxy.WithBasicAuth("proxyuser", "___probe___proxy-secret"))
	address := proxiedControlPlaneAddress(t, fake)
	store, nodeID, _ := openStoreWithEndpoints(t, address)
	outbound, err := outboundproxy.New(outboundproxy.ConfigurationFile, proxy.URL("proxyuser", "___probe___proxy-secret"), "")
	if err != nil {
		t.Fatal(err)
	}
	settings := testSettings(nodeID)
	settings.OutboundProxy = outbound
	client, _, _ := startClient(t, store, settings)

	testwait.Eventually(t, func() bool { return client.Status().Connected }, "the connection through the proxy")
	if len(fake.SessionIDs()) == 0 {
		t.Fatal("the fake admitted no session")
	}
	tunnels := proxy.Tunnels()
	if len(tunnels) == 0 || tunnels[0] != address {
		t.Fatalf("tunnels = %v, want the control plane's address %s", tunnels, address)
	}
}

func TestADecryptingProxyIsNamedWhenTheControlPlaneCertificateIsRefused(t *testing.T) {
	fake := startFake(t)
	inspector, err := testpki.NewAuthority("___probe___ inspecting proxy")
	if err != nil {
		t.Fatal(err)
	}
	inspectorCertificate, err := inspector.ServerCertificate("localhost")
	if err != nil {
		t.Fatal(err)
	}
	proxy := startConnectProxy(t, connectproxy.WithTLSInspection(&tls.Config{Certificates: []tls.Certificate{inspectorCertificate}}))
	address := proxiedControlPlaneAddress(t, fake)
	store, nodeID, databasePath := openStoreWithEndpoints(t, address)
	outbound, err := outboundproxy.New(outboundproxy.ConfigurationFile, proxy.URL("", ""), "")
	if err != nil {
		t.Fatal(err)
	}
	settings := testSettings(nodeID)
	settings.OutboundProxy = outbound
	startClient(t, store, settings)

	inspection := openInspection(t, databasePath)
	var recorded string
	testwait.Eventually(t, func() bool {
		recorded, _ = endpointColumn(t, inspection, address, "last_connection_error")
		return recorded != ""
	}, "the refused connection's recorded reason")
	for _, want := range []string{"decrypts and inspects TLS connections", "exempt the control plane's address localhost. from TLS inspection"} {
		if !strings.Contains(recorded, want) {
			t.Fatalf("recorded reason = %q, want it to contain %q", recorded, want)
		}
	}
	if len(fake.SessionIDs()) != 0 {
		t.Fatalf("sessions = %v, want none through a decrypting proxy", fake.SessionIDs())
	}
}
