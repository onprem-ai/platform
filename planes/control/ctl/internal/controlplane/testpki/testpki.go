// Package testpki mints the certificate authorities and server certificates
// the tests of the control plane's outbound trust need: an authority whose
// PEM text is what an operator's trusted-certificate-authorities folder
// holds, and the leaf a TLS server presents, so every connection a test
// opens through a forward proxy is real TLS with real verification, never an
// insecure channel. It is test infrastructure. The inference node mints the
// same shapes for its own tests (internal/nodeidentity/testpki); the two
// programs are separate Go modules and no shared one exists between them, so
// the minting is restated here, read from that one.
package testpki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"sync"
	"time"
)

// serialCounter names every minted certificate with a serial of its own.
var serialCounter = struct {
	sync.Mutex
	next int64
}{next: 1}

// serial is one serial number, never handed out twice.
func serial() *big.Int {
	serialCounter.Lock()
	defer serialCounter.Unlock()
	number := serialCounter.next
	serialCounter.next++
	return big.NewInt(number)
}

// Authority is one test root certificate and its key: the certificate
// authority an operator copies into trusted-certificate-authorities, and the
// signer of the server certificates a test's TLS servers present.
type Authority struct {
	Certificate *x509.Certificate
	Key         *ecdsa.PrivateKey
	// PEM is the authority's certificate as the PEM text the operator's
	// trusted-certificate-authorities folder holds.
	PEM string
}

// NewAuthority mints a root certificate valid from an hour ago for ten
// years. The common name belongs to a test: it starts with the ___probe___
// prefix, so nothing can mistake the authority for a real one.
func NewAuthority(commonName string) (*Authority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial(),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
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

// ServerCertificate issues a server certificate for the names (DNS names and
// IP addresses) and returns it ready to serve, the chain carrying the root
// after the leaf the way a server presents it.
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

// pemOf is a certificate as the PEM text a certificate file holds.
func pemOf(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
