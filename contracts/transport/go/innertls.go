package transport

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// TransportEndpointURI is the one URI subject alternative name of the
// certificate the transport endpoint answers the inner TLS with, issued by
// the control plane's own root for server authentication. It is a name, not
// an address: the inner TLS runs end to end inside a connection the outer
// TLS already routed, so the address the operator wrote (an IP address, a
// host name behind a router) is the outer layer's business, and the inner
// certificate never needs reissuing when that address changes. It is a URN,
// like the inference node certificates' names, so nothing resolves it.
const TransportEndpointURI = "urn:onprem-ai:inference-node-transport-endpoint"

// The inner TLS policy (WireGuard's lesson: no negotiation). TLS 1.3 only;
// its cipher suites are fixed by crypto/tls and need no list here. The key
// exchange is X25519MLKEM768 (hybrid post-quantum), the same first choice
// the outer connection makes, and P-256 for a peer without it.
var innerCurvePreferences = []tls.CurveID{tls.X25519MLKEM768, tls.CurveP256}

// clientInnerTLSConfig is the inner TLS of a connection the inference node
// opens. The control plane is verified against its own roots only, never the
// machine's system roots: a TLS inspection proxy installs its certificate
// authority among exactly those, and trusting them here would let it read
// the inner connection too.
func clientInnerTLSConfig(credentials Credentials) (*tls.Config, error) {
	if credentials.ControlPlaneRoots == nil && credentials.PinnedRootFingerprint == "" {
		return nil, errors.New("no control plane root to verify the control plane with; join the inference node first")
	}
	roots := credentials.ControlPlaneRoots
	pin := credentials.PinnedRootFingerprint
	config := &tls.Config{
		MinVersion:       tls.VersionTLS13,
		MaxVersion:       tls.VersionTLS13,
		CurvePreferences: innerCurvePreferences,
		NextProtos:       []string{"h2"},
		// Session tickets would let a later connection resume without a
		// full handshake, and so without fresh ephemeral keys: every
		// connection performs the full handshake.
		SessionTicketsDisabled: true,
		// The standard verification checks a host name; the endpoint is
		// named by a URI, so it is replaced, not skipped: VerifyConnection
		// runs on every handshake and the handshake fails when it refuses.
		InsecureSkipVerify: true, //nolint:gosec // verification happens in VerifyConnection: the control plane's own roots and the endpoint's URI
		VerifyConnection: func(state tls.ConnectionState) error {
			anchors := roots
			if anchors == nil {
				anchors = pinnedRoot(state.PeerCertificates, pin)
			}
			return verifyTransportEndpointCertificate(state.PeerCertificates, anchors)
		},
	}
	if credentials.Certificate != nil {
		config.Certificates = []tls.Certificate{*credentials.Certificate}
	}
	return config, nil
}

// pinnedRoot is the presented root certificate whose SHA-256 is the pin, as
// the only anchor: a root found by fingerprint is trusted only as the anchor
// of a chain that verifies, never on its own. An empty pool when none
// matches, which refuses the chain.
func pinnedRoot(presented []*x509.Certificate, fingerprint string) *x509.CertPool {
	pool := x509.NewCertPool()
	for _, certificate := range presented {
		sum := sha256.Sum256(certificate.Raw)
		if certificate.IsCA && hex.EncodeToString(sum[:]) == fingerprint {
			pool.AddCert(certificate)
		}
	}
	return pool
}

// verifyTransportEndpointCertificate is the inner server rule: the chain
// ends in one of the control plane's own roots, the leaf is for server
// authentication, and it names the transport endpoint.
func verifyTransportEndpointCertificate(presented []*x509.Certificate, roots *x509.CertPool) error {
	if len(presented) == 0 {
		return &untrustedEndpointError{reason: "it presented no certificate"}
	}
	intermediates := x509.NewCertPool()
	for _, certificate := range presented[1:] {
		intermediates.AddCert(certificate)
	}
	if _, err := presented[0].Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return &untrustedEndpointError{reason: "its certificate is not issued by the control plane's own root: " + err.Error()}
	}
	for _, uri := range presented[0].URIs {
		if uri.String() == TransportEndpointURI {
			return nil
		}
	}
	return &untrustedEndpointError{reason: "its certificate does not name " + TransportEndpointURI}
}

// untrustedEndpointError is the inner server rule's refusal.
type untrustedEndpointError struct{ reason string }

func (e *untrustedEndpointError) Error() string { return e.reason }

// serverInnerTLSConfig is the inner TLS the transport endpoint answers with.
// An inference node certificate is required for every connection but
// enrollment, and verified against the trust bundle; revocation and removed
// nodes are checked by the service the connection reaches, as today.
func serverInnerTLSConfig(identity ServerIdentity, connection Connection) *tls.Config {
	config := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		CurvePreferences:       innerCurvePreferences,
		NextProtos:             []string{"h2"},
		SessionTicketsDisabled: true,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return identity.Certificate()
		},
	}
	if connection.requiresClientCertificate() {
		config.ClientAuth = tls.RequireAndVerifyClientCert
		config.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
			// The trust bundle is read per handshake, so a root rotation
			// reaches the next connection without a restart.
			perConnection := config.Clone()
			perConnection.GetConfigForClient = nil
			perConnection.ClientCAs = identity.InferenceNodeRoots()
			return perConnection, nil
		}
		// VerifyConnection, not VerifyPeerCertificate: it runs on every
		// handshake, so no path can skip it.
		config.VerifyConnection = func(state tls.ConnectionState) error {
			return verifyInferenceNodeCertificate(state.VerifiedChains)
		}
	}
	return config
}

// verifyInferenceNodeCertificate checks what chain verification does not:
// the leaf is for client authentication and names one inference node.
func verifyInferenceNodeCertificate(verifiedChains [][]*x509.Certificate) error {
	if len(verifiedChains) == 0 || len(verifiedChains[0]) == 0 {
		return errors.New("the inference node presented no certificate that chains to the trust bundle")
	}
	leaf := verifiedChains[0][0]
	if _, err := InferenceNodeIDOf(leaf); err != nil {
		return err
	}
	return nil
}

// InferenceNodeURIPrefix is how an inference node certificate names its
// node: one URI subject alternative name, this prefix and the node's id.
const InferenceNodeURIPrefix = "urn:onprem-ai:inference-node:"

// InferenceNodeIDOf is the inference node a certificate names.
func InferenceNodeIDOf(certificate *x509.Certificate) (string, error) {
	var found string
	for _, uri := range certificate.URIs {
		text := uri.String()
		if len(text) > len(InferenceNodeURIPrefix) && text[:len(InferenceNodeURIPrefix)] == InferenceNodeURIPrefix {
			if found != "" {
				return "", errors.New("the certificate names more than one inference node")
			}
			found = text[len(InferenceNodeURIPrefix):]
		}
	}
	if found == "" {
		return "", fmt.Errorf("the certificate names no inference node (no %s subject alternative name)", InferenceNodeURIPrefix)
	}
	return found, nil
}

// connectionAge is the random age at which the inference node reopens a
// connection, between the minimum and the maximum age; sample is a uniform
// draw in [0, 1).
func (t timing) connectionAge(sample float64) time.Duration {
	return t.minAge + time.Duration(sample*float64(t.maxAge-t.minAge))
}
