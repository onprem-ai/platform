package nodeidentity

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/machineroots"
)

// The control plane's server certificate is verified by one rule on every
// connection this node opens -- joining, the management stream, the file
// transfers, leaving, the inference API tunnel -- and vmagent's metrics
// writes apply the same rule with its own TLS client
// (docs/architecture/certificate-management.md, "Server identity"):
//
//   - the certificate names the address the node dialled: the host name as
//     a DNS name, or the IP address as an IP address;
//   - it chains to the system's trusted roots (a public certificate the
//     control plane's machine was provisioned with), or to the control
//     plane's own root (the one the install command pinned by --control-plane-root-certificate-sha256,
//     kept in the trust bundle).
//
// The host name is also the TLS server name (SNI) the node sends, so a router
// in front of several control planes can pass each connection to the one it
// was meant for without decrypting it. An IP address sends no server name:
// the edge proxy serves it as its default site.

// ServerName is the TLS server name the node sends for an address (host:port
// or a bare host): the host name, or empty for an IP address, which TLS
// never carries as a server name.
func ServerName(address string) string {
	host := DialedHost(address)
	if net.ParseIP(host) != nil {
		return ""
	}
	return host
}

// DialedHost is the host of an address (host:port or a bare host), without
// the brackets of an IPv6 address: the name the server certificate must
// carry.
func DialedHost(address string) string {
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	return strings.TrimSuffix(strings.TrimPrefix(address, "["), "]")
}

// trustItsRoot is the step for a control plane that serves a certificate of the
// company's own certificate authority. The machine's trusted roots are read once per
// process, so the service restarts.
const trustItsRoot = "add that root certificate to " + trustedauthorities.LinuxDirectory +
	"/ on this machine and run: sudo systemctl restart onprem-ai-inference-node"

// ServerCertificateRefusal is a server certificate this node refused: an
// expected failure, whose message says which address was dialled, what the
// certificate names, and what the operator does next.
type ServerCertificateRefusal struct {
	Address string
	Message string
	// AnotherRootFingerprint is the SHA-256 fingerprint of the root the
	// presented chain is issued by when the server presents that root itself
	// and it is neither trusted nor the control plane's own (anotherRoot);
	// empty for every other refusal.
	AnotherRootFingerprint string
	// AnotherRootIsAControlPlanes is whether that root is named as a control
	// plane's root is (IsControlPlaneRoot): the address belongs to a different
	// control plane, not to some other server.
	AnotherRootIsAControlPlanes bool
}

// ControlPlaneRootNamePrefix begins the common name of every root a control
// plane makes for itself ("onprem.ai control plane root 2026-10-27",
// control_plane/certificate_authority.py). Only a name: it decides the words
// of a refusal, never whether a certificate is trusted.
const ControlPlaneRootNamePrefix = "onprem.ai control plane root "

// IsControlPlaneRoot is whether a root is named as a control plane's root is.
func IsControlPlaneRoot(root *x509.Certificate) bool {
	return strings.HasPrefix(root.Subject.CommonName, ControlPlaneRootNamePrefix)
}

func (r *ServerCertificateRefusal) Error() string { return r.Message }

// AnotherRootOf answers, from anywhere in err's chain, the refusal of a
// server certificate whose chain is issued by a root the server presents
// itself that is neither trusted nor this control plane's own: the root's
// fingerprint, and whether it is named as another control plane's root. A
// caller whose connection went through a forward proxy that may decrypt TLS
// decides first whether the refusal is the proxy's
// (outboundproxy.InspectedError).
func AnotherRootOf(err error) (fingerprint string, isAControlPlanes bool, ok bool) {
	var refusal *ServerCertificateRefusal
	if !errors.As(err, &refusal) || refusal.AnotherRootFingerprint == "" {
		return "", false, false
	}
	return refusal.AnotherRootFingerprint, refusal.AnotherRootIsAControlPlanes, true
}

// systemRoots answers the machine's trusted roots: the system roots plus
// the trusted certificate authorities folder, read once per process
// (machineroots.Machine). A machine whose system roots cannot be read trusts
// the folder alone, and the error says so. A variable so a test can stand in
// a root of its own for a public certificate authority.
var systemRoots = func() (*x509.CertPool, error) {
	roots := machineroots.Machine()
	return roots.Pool, roots.SystemErr
}

// VerifyServerCertificate applies the rule above to the chain a server
// presented. ownRoots are the control plane's own roots this node trusts (the
// trust bundle, or during joining the pinned root); the machine's trusted
// roots are read here. The refusal names the address the way the operator
// wrote it.
func VerifyServerCertificate(presented []*x509.Certificate, address string, ownRoots *x509.CertPool) error {
	host := DialedHost(address)
	if len(presented) == 0 {
		return &ServerCertificateRefusal{Address: address, Message: fmt.Sprintf(
			"The control plane at %s presented no certificate, so this inference node did not trust the connection. "+
				"Check that the address in the install command is the control plane's inference port.", address)}
	}
	leaf := presented[0]
	if err := leaf.VerifyHostname(host); err != nil {
		return &ServerCertificateRefusal{Address: address, Message: fmt.Sprintf(
			"The certificate presented by %s does not name %s (it names %s), so this inference node did not trust "+
				"the connection. The control plane's certificate must name the address in the install command: add %s "+
				"under Configuration, Security, Certificates, Edit names, or use an address the certificate names.",
			address, host, certificateNames(leaf), host)}
	}
	intermediates := x509.NewCertPool()
	for _, certificate := range presented[1:] {
		intermediates.AddCert(certificate)
	}
	var reasons []string
	machineRoots, err := systemRoots()
	if err != nil {
		reasons = append(reasons, fmt.Sprintf("this machine's trusted certificate authorities could not be read: %v", err))
	}
	for _, roots := range []*x509.CertPool{machineRoots, ownRoots} {
		if roots == nil {
			continue
		}
		_, err := leaf.Verify(x509.VerifyOptions{
			Roots:         roots,
			Intermediates: intermediates,
			DNSName:       host,
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		})
		if err == nil {
			return nil
		}
		reasons = append(reasons, err.Error())
	}
	if root := anotherRoot(leaf, intermediates, presented, host); root != nil {
		fingerprint := Fingerprint(root)
		refusal := &ServerCertificateRefusal{Address: address, AnotherRootFingerprint: fingerprint,
			AnotherRootIsAControlPlanes: IsControlPlaneRoot(root)}
		if refusal.AnotherRootIsAControlPlanes {
			refusal.Message = fmt.Sprintf(
				"%s belongs to a different control plane (its certificate is issued by another root, SHA-256 %s), so this "+
					"inference node did not trust the connection. Remove or correct this address: copy a fresh connect command "+
					"from Servers, Add Inference Node, or check the addresses the control plane announces under Configuration, "+
					"Network, Inference node endpoints.", address, fingerprint)
		} else {
			refusal.Message = fmt.Sprintf(
				"This machine does not trust the certificate of %s (it is issued by another root, %q, SHA-256 %s), so this "+
					"inference node did not trust the connection. If it is your company's certificate authority, "+trustItsRoot+
					". If not, the address is not this control plane: copy a fresh connect command from Servers, Add Inference "+
					"Node, or correct the address under Configuration, Network, Inference node endpoints.",
				address, root.Subject.CommonName, fingerprint)
		}
		return refusal
	}
	reason := "no trusted root to verify it with"
	if len(reasons) > 0 {
		reason = strings.Join(reasons, "; ")
	}
	return &ServerCertificateRefusal{Address: address, Message: fmt.Sprintf(
		"The certificate presented by %s names it but is issued neither by a certificate authority this machine "+
			"trusts nor by the control plane's own root certificate (%s), so this inference node did not trust the "+
			"connection. If your company's certificate authority issued it, "+trustItsRoot+". If not, check that the "+
			"address in the install command reaches this control plane, or copy a fresh install command from Servers, "+
			"Add Inference Node.", address, reason)}
}

// anotherRoot classifies a chain that verified neither to this machine's
// trusted roots nor to the control plane's own roots: it answers the root the
// chain presents (a self-signed certificate authority after the leaf) when the
// leaf verifies to it for the dialled host; nil when no presented root issues
// the chain (a missing root, an expired chain, a certificate that is not a
// server certificate), which stays the generic refusal. It is called only
// after the trusted and own roots refused the chain, so the root it answers is
// neither. Its name (IsControlPlaneRoot) then tells another control plane's
// machine from another server with its own certificate authority. The one rule
// for the install command's check of every address and for every connection at
// runtime alike.
func anotherRoot(leaf *x509.Certificate, intermediates *x509.CertPool, presented []*x509.Certificate, host string) *x509.Certificate {
	for _, candidate := range presented[1:] {
		if !candidate.IsCA || candidate.CheckSignatureFrom(candidate) != nil {
			continue
		}
		roots := x509.NewCertPool()
		roots.AddCert(candidate)
		if _, err := leaf.Verify(x509.VerifyOptions{
			Roots:         roots,
			Intermediates: intermediates,
			DNSName:       host,
			KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}); err == nil {
			return candidate
		}
	}
	return nil
}

// PresentedPinnedRoots are the presented certificate authorities whose
// fingerprint is the pinned one: the control plane's own root while joining.
// A root found by fingerprint is trusted only as the anchor of a chain that
// verifies, never on its own.
func PresentedPinnedRoots(presented []*x509.Certificate, pinnedRootFingerprint string) *x509.CertPool {
	roots := x509.NewCertPool()
	for _, certificate := range presented {
		if certificate.IsCA && Fingerprint(certificate) == pinnedRootFingerprint {
			roots.AddCert(certificate)
		}
	}
	return roots
}

// certificateNames lists the DNS names and IP addresses a certificate names,
// for a refusal.
func certificateNames(certificate *x509.Certificate) string {
	names := make([]string, 0, len(certificate.DNSNames)+len(certificate.IPAddresses))
	names = append(names, certificate.DNSNames...)
	for _, ip := range certificate.IPAddresses {
		names = append(names, ip.String())
	}
	if len(names) == 0 {
		return "no address"
	}
	return strings.Join(names, ", ")
}
