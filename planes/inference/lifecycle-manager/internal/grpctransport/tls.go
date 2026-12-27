package grpctransport

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"

	transport "github.com/onprem-ai/platform/contracts/transport/go"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

// The encryption policy of every connection this node opens to the control
// plane (docs/architecture/certificate-management.md, "Encryption"): the
// inference node transport (transport.go), TLS 1.3 on both of its layers.
// The key exchange is Go's default on the outer layer, which offers
// X25519MLKEM768 (hybrid post-quantum) first and X25519 after it, and the
// transport's fixed preference inside.

// clientTLSConfig is the TLS of a plain connection to the control-plane
// machine at address (host:port), presenting the node's certificate: the
// reachability check below. The server name is the dialled host name (none
// for an IP address), so a router in front of several control planes can
// pass the connection to the one it is meant for without decrypting it
// (docs/architecture/network-requirements.md, R1). The standard verification
// is replaced by nodeidentity.VerifyServerCertificate: the certificate names
// the dialled address and chains to the system's roots or to the trust
// bundle (the control plane's own roots).
//
// When the connection runs through the node's forward proxy, a refused
// certificate is explained as the proxy's TLS inspection
// (outboundproxy.InspectedError): the one way a certificate that verifies on
// a direct connection fails through a proxy.
func clientTLSConfig(material *nodeidentity.Material, address string, proxy *outboundproxy.Proxy) *tls.Config {
	return &tls.Config{ // NOSONAR go:S4830 - VerifyConnection verifies the chain and the dialled name on every handshake
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{material.Certificate},
		ServerName:   nodeidentity.ServerName(address),
		// Replaced, not skipped: VerifyConnection runs on every handshake,
		// and the handshake fails when it refuses.
		InsecureSkipVerify: true, //nolint:gosec // verification happens in VerifyConnection: the dialled address, and the system roots or the trust bundle
		VerifyConnection: func(state tls.ConnectionState) error {
			return proxy.ExplainServerCertificateRefusal(address,
				nodeidentity.VerifyServerCertificate(state.PeerCertificates, address, material.TrustBundle))
		},
	}
}

// Credentials are what one connection of this node proves itself with: its
// membership and its forward proxy.
type Credentials struct {
	Material *nodeidentity.Material
	Proxy    *outboundproxy.Proxy
}

// Dialer is the transport dialer of one logical connection with these
// credentials.
func (c Credentials) Dialer(connection transport.Connection) Dialer {
	return materialDialer(connection, c.Material, c.Proxy)
}

// CredentialsSource answers the credentials of one connection to the
// control-plane machine at address (host:port). Every dial asks again, so a
// renewed certificate or a changed trust bundle is what the next connection
// presents and verifies with.
type CredentialsSource func(address string) (Credentials, error)

// FromDirectory is the production source: the node's membership material,
// read from its data directory at every dial. A node without a certificate
// answers nodeidentity.ErrNoCertificate. proxy is the node's forward proxy
// (nil for none).
func FromDirectory(directory nodeidentity.Directory, proxy *outboundproxy.Proxy) CredentialsSource {
	return func(string) (Credentials, error) {
		material, err := directory.Load()
		if err != nil {
			return Credentials{}, err
		}
		return Credentials{Material: material, Proxy: proxy}, nil
	}
}

// FromMaterial is a source over material already loaded.
func FromMaterial(material *nodeidentity.Material, proxy *outboundproxy.Proxy) CredentialsSource {
	return func(string) (Credentials, error) {
		return Credentials{Material: material, Proxy: proxy}, nil
	}
}

// CheckControlPlaneReachable opens one connection to the control-plane
// machine at address the way every connection of the node opens it (through
// the forward proxy when it applies, TLS 1.3, the one server rule), and
// answers nil once the handshake succeeded, or the complete reason in the
// operator's words: an unreachable proxy, a proxy refusing the tunnel, a
// proxy decrypting TLS, or the address itself not answering. material may
// be nil for a node that has not joined: the server is then verified against
// this machine's trusted roots alone. After the handshake it asks whether the
// port takes inference nodes (portTakesInferenceNodes), and sends nothing else.
func CheckControlPlaneReachable(
	ctx context.Context, material *nodeidentity.Material, address string, proxy *outboundproxy.Proxy,
) error {
	connection, err := proxy.DialContext(ctx, address)
	if err != nil {
		return err
	}
	defer func() { _ = connection.Close() }()
	var config *tls.Config
	if material != nil {
		config = clientTLSConfig(material, address, proxy)
	} else {
		config = &tls.Config{ // NOSONAR go:S4830 - VerifyConnection verifies the chain and the dialled name on every handshake
			MinVersion:         tls.VersionTLS13,
			ServerName:         nodeidentity.ServerName(address),
			InsecureSkipVerify: true, //nolint:gosec // verification happens in VerifyConnection: the dialled address and this machine's roots
			VerifyConnection: func(state tls.ConnectionState) error {
				return proxy.ExplainServerCertificateRefusal(address,
					nodeidentity.VerifyServerCertificate(state.PeerCertificates, address, nil))
			},
		}
	}
	client := tls.Client(connection, config)
	if err := client.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("the TLS connection to the control plane at %s did not complete: %w", address, err)
	}
	return portTakesInferenceNodes(ctx, client, address)
}

// portTakesInferenceNodes asks the machine behind an open TLS connection for the
// enrollment path without the WebSocket upgrade, and answers the refusal of a port
// that is not for inference nodes (421 Misdirected Request), which names the right
// one. The certificate cannot tell: a control plane with a port of its own for
// inference nodes presents the same one on the API's port. No other answer says
// that the port is wrong, so every other one passes, and so does none.
func portTakesInferenceNodes(ctx context.Context, connection net.Conn, address string) error {
	if deadline, ok := ctx.Deadline(); ok {
		if err := connection.SetDeadline(deadline); err != nil {
			return fmt.Errorf("the connection to the control plane at %s took no time limit: %w", address, err)
		}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+address+transport.ConnectionEnrollment.Path(), nil)
	if err != nil {
		return fmt.Errorf("the control plane address %s makes no request: %w", address, err)
	}
	request.Close = true
	if err := request.Write(connection); err != nil {
		return nil //nolint:nilerr // the control plane proved itself; a closed connection says nothing about the port
	}
	response, err := http.ReadResponse(bufio.NewReader(connection), request)
	if err != nil {
		return nil //nolint:nilerr // as above: no answer is not the refusal of this port
	}
	defer func() { _ = response.Body.Close() }()
	return transport.PortRefusal(address, transport.ConnectionEnrollment, response)
}

// CheckControlPlaneAgainstPinnedRoot opens the outer TLS connection of a join
// to the control-plane machine at address, and nothing more: TCP (through the
// forward proxy when it applies), TLS 1.3 to the edge, and the one server rule
// with the root the install command pinned as the control plane's own root,
// the way the join verifies it. Then it asks whether the port takes inference
// nodes (portTakesInferenceNodes). It sends no join token and no hello, and
// answers nil once the handshake succeeded, or the complete reason:
// nodeidentity.AnotherRootOf reads a chain issued by a root the server
// presents itself, and whether that root is another control plane's, from it.
func CheckControlPlaneAgainstPinnedRoot(
	ctx context.Context, address, pinnedRootFingerprint string, proxy *outboundproxy.Proxy,
) error {
	connection, err := proxy.DialContext(ctx, address)
	if err != nil {
		return err
	}
	defer func() { _ = connection.Close() }()
	client := tls.Client(connection, outerTLSConfig(address, nil, pinnedRootFingerprint, proxy))
	if err := client.HandshakeContext(ctx); err != nil {
		return fmt.Errorf("the TLS connection to the control plane at %s did not complete: %w", address, err)
	}
	return portTakesInferenceNodes(ctx, client, address)
}
