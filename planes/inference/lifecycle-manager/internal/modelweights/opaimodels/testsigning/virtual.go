// Package testsigning builds real Sigstore test signers for the download
// tests: a virtual Sigstore — a Fulcio root and intermediate plus a Rekor
// signing key — whose leaf certificates sign bundles over artifacts, and
// the trusted root that verifies them. It is test infrastructure, never a
// deployment mode: no network, no real provider, no real Sigstore service.
package testsigning

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"time"

	"github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"
	sigstoreroot "github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"github.com/sigstore/sigstore/pkg/signature"
)

// The virtual Sigstore, vendored here from sigstore-go's own
// pkg/testing/ca (Apache-2.0, construction at v1.3.0) rather than imported:
// the ca package imports the Rekor v1 server's pkg/pki, whose init chain
// loads golang.org/x/crypto/openpgp — a package the Go team froze in 2018
// and the vulnerability scanner rightly refuses (GO-2026-5932, fixed in
// nothing: the fix is to not import it). Only the pieces the download
// tests use are carried over — the Fulcio root and intermediate, leaf
// certificates under them, and one Rekor signing key — which is all pure
// crypto/x509 work; nothing here touches Rekor's own packages.
type virtualSigstore struct {
	fulcioCA              *sigstoreroot.FulcioCertificateAuthority
	fulcioIntermediateKey *ecdsa.PrivateKey
	rekorKey              *ecdsa.PrivateKey
}

func newVirtualSigstore() (*virtualSigstore, error) {
	rootCert, rootKey, err := generateRootCA()
	if err != nil {
		return nil, fmt.Errorf("generating the Fulcio root: %w", err)
	}
	intermediateCert, intermediateKey, err := generateFulcioIntermediate(rootCert, rootKey)
	if err != nil {
		return nil, fmt.Errorf("generating the Fulcio intermediate: %w", err)
	}
	rekorKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating the Rekor signing key: %w", err)
	}
	return &virtualSigstore{
		fulcioCA: &sigstoreroot.FulcioCertificateAuthority{
			URI:           "https://virtual.fulcio.sigstore.dev",
			Root:          rootCert,
			Intermediates: []*x509.Certificate{intermediateCert},
			// The validity window the trusted root checks leaf chains against,
			// the same backdating the ca package uses.
			ValidityPeriodStart: time.Now().Add(-5 * time.Hour),
			ValidityPeriodEnd:   time.Now().Add(time.Hour),
		},
		fulcioIntermediateKey: intermediateKey,
		rekorKey:              rekorKey,
	}, nil
}

// fulcioCertificateAuthorities is the trusted root's Fulcio answer.
func (v *virtualSigstore) fulcioCertificateAuthorities() []sigstoreroot.CertificateAuthority {
	return []sigstoreroot.CertificateAuthority{v.fulcioCA}
}

// generateLeafCert issues one code-signing leaf certificate under the
// Fulcio intermediate, carrying the identity as the email SAN and the
// issuer in the OIDC-Issuer extension — the same certificate shape the ca
// package's GenerateLeafCert builds and the identity verifier reads.
func (v *virtualSigstore) generateLeafCert(identity, issuer string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generating the leaf key: %w", err)
	}
	template := &x509.Certificate{
		SerialNumber:   big.NewInt(1),
		EmailAddresses: []string{identity},
		NotBefore:      time.Now(),
		NotAfter:       time.Now().Add(10 * time.Minute),
		KeyUsage:       x509.KeyUsageDigitalSignature,
		ExtKeyUsage:    []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		IsCA:           false,
		ExtraExtensions: []pkix.Extension{{
			// The OIDC Issuer extension, exactly as Fulcio writes it.
			Id:    asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 1},
			Value: []byte(issuer),
		}},
	}
	certBytes, err := x509.CreateCertificate(
		rand.Reader, template, v.fulcioCA.Intermediates[0], &leafKey.PublicKey, v.fulcioIntermediateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("creating the leaf certificate: %w", err)
	}
	leafCert, err := x509.ParseCertificate(certBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing the leaf certificate: %w", err)
	}
	return leafCert, leafKey, nil
}

// rekorLogID is the log's id: the SHA-256 of the Rekor key's PKIX public
// key bytes — the same derivation the real service's --log_id and the ca
// package's getLogID use.
func (v *virtualSigstore) rekorLogID() (string, error) {
	pubBytes, err := x509.MarshalPKIXPublicKey(&v.rekorKey.PublicKey)
	if err != nil {
		return "", fmt.Errorf("marshalling the Rekor public key: %w", err)
	}
	digest := sha256.Sum256(pubBytes)
	return hex.EncodeToString(digest[:]), nil
}

// rekorSignPayload signs one transparency log payload with the Rekor key
// over its canonical JSON — the signed entry timestamp the bundle carries.
func (v *virtualSigstore) rekorSignPayload(payload tlog.RekorPayload) ([]byte, error) {
	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshalling the transparency log payload: %w", err)
	}
	canonicalized, err := jsoncanonicalizer.Transform(jsonPayload)
	if err != nil {
		return nil, fmt.Errorf("canonicalizing the transparency log payload: %w", err)
	}
	signer, err := signature.LoadECDSASignerVerifier(v.rekorKey, crypto.SHA256)
	if err != nil {
		return nil, fmt.Errorf("loading the Rekor signer: %w", err)
	}
	bundleSig, err := signer.SignMessage(bytes.NewReader(canonicalized))
	if err != nil {
		return nil, fmt.Errorf("signing the transparency log payload: %w", err)
	}
	return bundleSig, nil
}

// rekorLogs is the trusted root's Rekor answer: one log, this key, the
// hostname the checkpoint origin derivation needs (the ca package's own
// comment on why BaseURL must parse).
func (v *virtualSigstore) rekorLogs() map[string]*sigstoreroot.TransparencyLog {
	logID, err := v.rekorLogID()
	if err != nil {
		// Construction just generated this key; marshalling it cannot fail.
		panic(fmt.Sprintf("testsigning: deriving the Rekor log id: %v", err))
	}
	return map[string]*sigstoreroot.TransparencyLog{
		logID: {
			// The hostname feeds url.Parse(BaseURL).Hostname(), which the
			// checkpoint's origin derivation reads — it must parse.
			BaseURL:             "https://rekor.localhost",
			ID:                  []byte(logID),
			ValidityPeriodStart: time.Now().Add(-time.Hour),
			ValidityPeriodEnd:   time.Now().Add(time.Hour),
			HashFunc:            crypto.SHA256,
			PublicKey:           &v.rekorKey.PublicKey,
			SignatureHashFunc:   crypto.SHA256,
		},
	}
}

func generateRootCA() (*x509.Certificate, *ecdsa.PrivateKey, error) {
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			CommonName:   "sigstore",
			Organization: []string{"sigstore.dev"},
		},
		NotBefore:             time.Now().Add(-5 * time.Hour),
		NotAfter:              time.Now().Add(5 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generating the root key: %w", err)
	}
	certBytes, err := x509.CreateCertificate(rand.Reader, template, template, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, fmt.Errorf("creating the root certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(certBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing the root certificate: %w", err)
	}
	return cert, priv, nil
}

func generateFulcioIntermediate(rootCert *x509.Certificate, rootKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			CommonName:   "sigstore-intermediate",
			Organization: []string{"sigstore.dev"},
		},
		NotBefore:             time.Now().Add(-2 * time.Minute),
		NotAfter:              time.Now().Add(2 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generating the intermediate key: %w", err)
	}
	certBytes, err := x509.CreateCertificate(rand.Reader, template, rootCert, &priv.PublicKey, rootKey)
	if err != nil {
		return nil, nil, fmt.Errorf("creating the intermediate certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(certBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parsing the intermediate certificate: %w", err)
	}
	return cert, priv, nil
}
