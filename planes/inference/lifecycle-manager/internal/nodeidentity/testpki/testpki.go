// Package testpki mints real certificates for tests: a root certificate, the
// control plane's server certificates, and inference node certificates, the
// shapes the control plane's certificate authority issues
// (control_plane/certificate_authority.py). It is test infrastructure: every
// connection a test opens to a fake control plane is real TLS 1.3 with real
// verification, never an insecure channel.
package testpki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
)

// Authority is one test root certificate and its key.
type Authority struct {
	Certificate *x509.Certificate
	Key         *ecdsa.PrivateKey
	PEM         string
}

// NewAuthority mints a root certificate valid from an hour ago for ten years.
func NewAuthority(commonName string) (*Authority, error) {
	return NewAuthorityValidFrom(commonName, time.Now().Add(-time.Hour))
}

// NewAuthorityValidFrom mints a root whose validity starts at notBefore: a
// test of a root rotation needs the successor to be the newer one.
func NewAuthorityValidFrom(commonName string, notBefore time.Time) (*Authority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             notBefore,
		NotAfter:              notBefore.Add(10 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &Authority{Certificate: certificate, Key: key, PEM: pemOf(der)}, nil
}

// Fingerprint is the root's SHA-256, the --control-plane-root-certificate-sha256 spelling.
func (a *Authority) Fingerprint() string { return nodeidentity.Fingerprint(a.Certificate) }

// ServerCertificate issues a server certificate for the names (DNS names, IP
// addresses, and URNs as URI names) and returns it ready to serve, the chain carrying the root
// after the leaf the way the control plane presents it.
func (a *Authority) ServerCertificate(names ...string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	template := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: names[0]},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(90 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, name := range names {
		if ip := net.ParseIP(name); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else if strings.HasPrefix(name, "urn:") {
			uri, err := url.Parse(name)
			if err != nil {
				return tls.Certificate{}, err
			}
			template.URIs = append(template.URIs, uri)
		} else {
			template.DNSNames = append(template.DNSNames, name)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.Certificate, &key.PublicKey, a.Key)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der, a.Certificate.Raw}, PrivateKey: key, Leaf: leaf}, nil
}

// IssueFromRequest issues an inference node certificate for a PEM signing
// request, naming the inference node in its URI subject alternative name,
// valid from notBefore to notAfter.
func (a *Authority) IssueFromRequest(requestPEM, inferenceNodeID string, notBefore, notAfter time.Time) (string, error) {
	block, _ := pem.Decode([]byte(requestPEM))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return "", fmt.Errorf("the certificate signing request is not PEM")
	}
	request, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return "", err
	}
	if err := request.CheckSignature(); err != nil {
		return "", err
	}
	return a.issue(request.PublicKey, inferenceNodeID, notBefore, notAfter)
}

func (a *Authority) issue(publicKey any, inferenceNodeID string, notBefore, notAfter time.Time) (string, error) {
	uri, err := url.Parse(nodeidentity.InferenceNodeURIPrefix + inferenceNodeID)
	if err != nil {
		return "", err
	}
	template := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: inferenceNodeID},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs:         []*url.URL{uri},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.Certificate, publicKey, a.Key)
	if err != nil {
		return "", err
	}
	return pemOf(der), nil
}

// NodeIdentity writes a complete membership for inferenceNodeID into the
// data directory: a new key, a certificate from this root valid from an hour
// ago for thirty days, and the trust bundle holding this root.
func (a *Authority) NodeIdentity(dataDirectory, inferenceNodeID string) (nodeidentity.Directory, error) {
	return a.NodeIdentityValid(dataDirectory, inferenceNodeID, time.Now().Add(-time.Hour), time.Now().Add(30*24*time.Hour))
}

// NodeIdentityValid is NodeIdentity with the certificate's validity given.
func (a *Authority) NodeIdentityValid(dataDirectory, inferenceNodeID string, notBefore, notAfter time.Time) (nodeidentity.Directory, error) {
	directory := nodeidentity.In(dataDirectory)
	key, err := nodeidentity.NewKey()
	if err != nil {
		return directory, err
	}
	certificatePEM, err := a.issue(&key.PublicKey, inferenceNodeID, notBefore, notAfter)
	if err != nil {
		return directory, err
	}
	return directory, directory.StoreEnrollment(nodeidentity.Enrollment{
		Key:                   key,
		CertificatePEM:        certificatePEM,
		TrustBundlePEM:        []string{a.PEM},
		PinnedRootFingerprint: a.Fingerprint(),
	})
}

// ServerTLSConfig is a control-plane TLS server as tests run it: TLS 1.3,
// the server certificate, and the inference node certificate verified
// against this root, required when requireClientCertificate.
func (a *Authority) ServerTLSConfig(certificate tls.Certificate, requireClientCertificate bool) *tls.Config {
	pool := x509.NewCertPool()
	pool.AddCert(a.Certificate)
	config := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{certificate},
		ClientCAs:    pool,
		ClientAuth:   tls.VerifyClientCertIfGiven,
	}
	if requireClientCertificate {
		config.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return config
}

func serial() *big.Int {
	value, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		panic(fmt.Sprintf("the random source failed: %v", err))
	}
	return value
}

func pemOf(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
