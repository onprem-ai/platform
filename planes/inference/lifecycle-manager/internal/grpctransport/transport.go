package grpctransport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	transport "github.com/onprem-ai/platform/contracts/transport/go"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

// Every connection this node opens to the control plane is carried by the
// inference node transport (contracts/inference-node-transport.md): a
// WebSocket on the control plane's inference port at the connection's own
// path, and inside it a TLS 1.3 session with the node's certificate that only
// the control plane's own root can answer. gRPC runs over that session in
// plaintext HTTP/2: the security is the inner TLS, so the gRPC credentials
// are insecure by design, never by omission.

// identity is what one connection proves the node with and verifies the
// control plane by, asked again at every dial so a renewed certificate or a
// changed trust bundle is what the next connection uses.
type identity func() (transport.Credentials, error)

// identityFromDirectory is the production identity: the node's membership,
// read from its data directory at every dial. A node without a certificate
// answers nodeidentity.ErrNoCertificate.
func identityFromDirectory(directory nodeidentity.Directory) identity {
	return func() (transport.Credentials, error) {
		material, err := directory.Load()
		if err != nil {
			return transport.Credentials{}, err
		}
		return identityFromMaterial(material)()
	}
}

// identityFromMaterial is an identity over material already loaded.
func identityFromMaterial(material *nodeidentity.Material) identity {
	return func() (transport.Credentials, error) {
		return transport.Credentials{Certificate: &material.Certificate, ControlPlaneRoots: material.TrustBundle}, nil
	}
}

// joiningIdentity is the identity of the enrollment connection: no
// certificate yet, and the control plane verified by the root the install
// command pinned.
func joiningIdentity(pinnedRootFingerprint string) identity {
	return func() (transport.Credentials, error) {
		return transport.Credentials{PinnedRootFingerprint: pinnedRootFingerprint}, nil
	}
}

// outerTLSConfig is the TLS to the control-plane machine's edge proxy: TLS
// 1.3, the dialled host name as the server name (none for an IP address, so a
// router in front of several control planes can pass the connection on
// unread, docs/architecture/network-requirements.md R1), and the one server
// rule for the edge's certificate (it names the dialled address and chains to
// the system's roots or to the control plane's own roots). The node presents
// no certificate here: it proves itself inside, on the inner TLS.
//
// When the connection runs through the node's forward proxy, a refused
// certificate is explained as the proxy's TLS inspection
// (outboundproxy.InspectedError).
func outerTLSConfig(address string, ownRoots *nodeidentity.Material, pinnedRoot string, proxy *outboundproxy.Proxy) *tls.Config {
	return &tls.Config{ // NOSONAR go:S4830 - VerifyConnection verifies the chain and the dialled name on every handshake
		MinVersion: tls.VersionTLS13,
		ServerName: nodeidentity.ServerName(address),
		// Replaced, not skipped: VerifyConnection runs on every handshake,
		// and the handshake fails when it refuses.
		InsecureSkipVerify: true, //nolint:gosec // verification happens in VerifyConnection: the dialled address, and the system roots or the control plane's own roots
		VerifyConnection: func(state tls.ConnectionState) error {
			roots := pinnedRootPool(state, pinnedRoot)
			if ownRoots != nil {
				roots = ownRoots.TrustBundle
			}
			return proxy.ExplainServerCertificateRefusal(address,
				nodeidentity.VerifyServerCertificate(state.PeerCertificates, address, roots))
		},
	}
}

// pinnedRootPool is the presented root the install command pinned, as the
// only own root of a node that has not joined yet; nil without a pin, so the
// system roots alone verify.
func pinnedRootPool(state tls.ConnectionState, fingerprint string) *x509.CertPool {
	if fingerprint == "" {
		return nil
	}
	return nodeidentity.PresentedPinnedRoots(state.PeerCertificates, fingerprint)
}

// Dialer opens one logical connection to the control-plane machine at an
// address: what every gRPC client of this node dials with.
type Dialer struct {
	// Connection is the logical connection the dialer opens.
	Connection transport.Connection
	// identity is asked at every dial.
	identity identity
	// Proxy is the node's forward proxy, nil for none.
	Proxy *outboundproxy.Proxy
	// OuterRoots verifies the edge's certificate by the control plane's own
	// roots besides the system's; nil while joining, when PinnedRoot does.
	OuterRoots func() (*nodeidentity.Material, error)
	// PinnedRoot is the root fingerprint the install command pinned, while
	// joining.
	PinnedRoot string
	// VerifyOuter, when set, is the outer TLS server rule instead of the
	// default: the join's pin, which remembers its refusal in the
	// operator's words.
	VerifyOuter func(tls.ConnectionState) error
	// NetworkDial, when set, replaces the TCP dial (and the forward proxy):
	// a test routes the connection in memory, with the transport's layers
	// unchanged on top. Nil in production.
	NetworkDial func(ctx context.Context, address string) (net.Conn, error)
}

// DialContext is a grpc.WithContextDialer dialer: the address is the gRPC
// target's (host:port, without the passthrough scheme).
func (d Dialer) DialContext(ctx context.Context, target string) (net.Conn, error) {
	address := strings.TrimPrefix(target, "passthrough:///")
	var own *nodeidentity.Material
	if d.OuterRoots != nil {
		material, err := d.OuterRoots()
		if err != nil {
			return nil, err
		}
		own = material
	}
	networkDial := d.Proxy.DialContext
	if d.NetworkDial != nil {
		networkDial = d.NetworkDial
	}
	outer := outerTLSConfig(address, own, d.PinnedRoot, d.Proxy)
	if d.VerifyOuter != nil {
		outer.VerifyConnection = d.VerifyOuter
	}
	dialer := &transport.Dialer{
		Address:     address,
		DialContext: networkDial,
		OuterTLS:    outer,
		Credentials: d.identity,
	}
	conn, err := dialer.Dial(ctx, d.Connection)
	if err != nil {
		return nil, explainTransportFailure(address, d.Proxy, err)
	}
	return conn, nil
}

// explainTransportFailure keeps the transport's own operator messages, and
// adds the forward proxy's view when the connection ran through one: a
// device that answered inside the connection with another certificate is the
// proxy decrypting it.
func explainTransportFailure(address string, proxy *outboundproxy.Proxy, err error) error {
	var handshake *transport.InnerHandshakeError
	if errors.As(err, &handshake) && handshake.Untrusted && proxy.InUse() {
		return fmt.Errorf("%w (this inference node reaches the control plane through the proxy %s)", err, proxy.Address())
	}
	return err
}

// DialOptions is the complete transport policy of one logical connection,
// before the caller adds its message-size call options: the inference node
// transport as the dialer, and gRPC's own policy over it.
func (d Dialer) DialOptions() []grpc.DialOption {
	return append(policyOptions(),
		grpc.WithContextDialer(d.DialContext),
		// The inner TLS is the security layer: gRPC runs over it in
		// plaintext HTTP/2.
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
}

// ConnectionDialer is the production dialer of one logical connection from
// the node's data directory: the node's certificate inside, the trust bundle
// for both layers.
func ConnectionDialer(connection transport.Connection, directory nodeidentity.Directory, proxy *outboundproxy.Proxy) Dialer {
	return Dialer{
		Connection: connection,
		identity:   identityFromDirectory(directory),
		Proxy:      proxy,
		OuterRoots: directory.Load,
	}
}

// materialDialer is ConnectionDialer over material already loaded.
func materialDialer(connection transport.Connection, material *nodeidentity.Material, proxy *outboundproxy.Proxy) Dialer {
	return Dialer{
		Connection: connection,
		identity:   identityFromMaterial(material),
		Proxy:      proxy,
		OuterRoots: func() (*nodeidentity.Material, error) { return material, nil },
	}
}

// EnrollmentDialer is the dialer of the join: no certificate, and the
// control plane verified on both layers by the root the install command
// pinned.
func EnrollmentDialer(pinnedRootFingerprint string, proxy *outboundproxy.Proxy) Dialer {
	return Dialer{
		Connection: transport.ConnectionEnrollment,
		identity:   joiningIdentity(pinnedRootFingerprint),
		Proxy:      proxy,
		PinnedRoot: pinnedRootFingerprint,
	}
}
