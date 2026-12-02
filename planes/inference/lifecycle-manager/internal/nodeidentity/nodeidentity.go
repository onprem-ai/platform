// Package nodeidentity keeps an inference node's membership material in its
// data directory and speaks the membership calls with it: the private key the
// node generated on the machine, the inference node certificate the control
// plane issued for it, the trust bundle (the root certificates the node
// verifies the control plane with), and the root certificate fingerprint the
// install command pinned. docs/architecture/certificate-management.md, sections
// "Encryption" and "Joining".
//
// The material lives in files, not in the node's database: the key and the
// certificate are what every TLS dial presents, and keeping them as PEM files
// lets the services that verify the node with them later (the metrics
// forwarding) read the same files. The key and the certificate share one file
// so that a renewal replaces them in a single rename: a crash can never leave
// a new certificate beside an old key.
package nodeidentity

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

// InferenceNodeURIPrefix is how an inference node certificate names its node:
// one URI subject alternative name, this prefix followed by the
// inference_node_id. The control plane's certificate authority writes the
// same prefix (control_plane/certificate_authority.py).
const InferenceNodeURIPrefix = "urn:onprem-ai:inference-node:"

// DirectoryName is the subdirectory of the node's data directory that holds
// the membership material.
const DirectoryName = "node-identity"

// The files inside the directory.
const (
	// credentialsFile holds the inference node certificate followed by its
	// private key, mode 0600.
	credentialsFile = "inference-node.pem"
	// trustBundleFile holds the root certificates the node verifies the
	// control plane with.
	trustBundleFile = "trust-bundle.pem"
	// pinnedRootFile holds the SHA-256 fingerprint of the root certificate
	// the join command named.
	pinnedRootFile = "pinned-root-certificate.sha256"
)

// ErrNoCertificate says this node has no inference node certificate: it has
// not joined a control plane (or its membership material was removed).
var ErrNoCertificate = errors.New("this inference node has no inference node certificate")

// NotJoinedMessage is the operator wording for a node without a certificate:
// what it cannot do, and where the join command comes from.
const NotJoinedMessage = "This inference node has not joined a control plane, so it cannot connect to one. " +
	"Open the control plane, go to Servers, Add Inference Node, and run the command it shows on this machine " +
	"(sudo onprem-ai-node connect --control-plane-gateway-address HOST[:PORT][,HOST[:PORT]...] --control-plane-root-certificate-sha256 HEX --join-token TOKEN)."

// Directory is the membership material of one node: the node-identity
// directory inside its data directory.
type Directory struct {
	path string
}

// In is the membership directory inside a data directory.
func In(dataDirectory string) Directory {
	return Directory{path: filepath.Join(dataDirectory, DirectoryName)}
}

// Path is the directory's location.
func (d Directory) Path() string { return d.path }

// CredentialsPath is the file holding the certificate and its key.
func (d Directory) CredentialsPath() string { return filepath.Join(d.path, credentialsFile) }

// trustBundlePath is the file holding the trust bundle.
func (d Directory) trustBundlePath() string { return filepath.Join(d.path, trustBundleFile) }

// Material is the loaded membership: what one dial presents and verifies with.
type Material struct {
	// Certificate is the inference node certificate with its key, ready for
	// tls.Config.Certificates; Certificate.Leaf is parsed.
	Certificate tls.Certificate
	// TrustBundle verifies the control plane.
	TrustBundle *x509.CertPool
	// TrustBundleCertificates are the trust bundle's roots, parsed.
	TrustBundleCertificates []*x509.Certificate
	// InferenceNodeID is the node the certificate names.
	InferenceNodeID string
}

// Leaf is the inference node certificate.
func (m *Material) Leaf() *x509.Certificate { return m.Certificate.Leaf }

// HasCertificate says whether the credentials file exists. A file that exists
// but cannot be read answers its reason.
func (d Directory) HasCertificate() (bool, error) {
	_, err := os.Stat(d.CredentialsPath())
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("could not read this inference node's certificate at %s: %w", d.CredentialsPath(), err)
	}
}

// Load reads the certificate, its key, and the trust bundle. A node without a
// certificate answers ErrNoCertificate; every other failure names the file.
//
// The files are read through an os.Root opened on the identity directory,
// which must be a real directory: root commands (`onprem-ai-node connect`,
// `onprem-ai-node remove-data`) read the identity of a node whose data directory belongs to the
// service account, and a link placed there must never make root read a file
// elsewhere.
func (d Directory) Load() (*Material, error) {
	credentials, err := d.readFile(credentialsFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoCertificate
	}
	if err != nil {
		return nil, fmt.Errorf("could not read this inference node's certificate at %s: %w", d.CredentialsPath(), err)
	}
	certificate, err := tls.X509KeyPair(credentials, credentials)
	if err != nil {
		return nil, fmt.Errorf("this inference node's certificate at %s does not hold a certificate and its matching key: %w",
			d.CredentialsPath(), err)
	}
	inferenceNodeID, err := InferenceNodeIDOf(certificate.Leaf)
	if err != nil {
		return nil, fmt.Errorf("this inference node's certificate at %s: %w", d.CredentialsPath(), err)
	}
	bundle, err := d.readFile(trustBundleFile)
	if err != nil {
		return nil, fmt.Errorf("could not read this inference node's trust bundle at %s: %w", d.trustBundlePath(), err)
	}
	roots, err := ParseCertificates(string(bundle))
	if err != nil {
		return nil, fmt.Errorf("this inference node's trust bundle at %s: %w", d.trustBundlePath(), err)
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("this inference node's trust bundle at %s holds no certificate", d.trustBundlePath())
	}
	pool := x509.NewCertPool()
	for _, root := range roots {
		pool.AddCert(root)
	}
	return &Material{
		Certificate:             certificate,
		TrustBundle:             pool,
		TrustBundleCertificates: roots,
		InferenceNodeID:         inferenceNodeID,
	}, nil
}

// readFile reads one file of the identity directory without following a
// link out of it: the directory itself must not be a link, and os.Root
// refuses every path that leaves it.
func (d Directory) readFile(name string) ([]byte, error) {
	if err := refuseLinkedDirectory(d.path); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(d.path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(name)
}

// TrustsRoot says whether the trust bundle holds the root certificate with
// this fingerprint: whether the identity belongs to the control plane that
// root names.
func (m *Material) TrustsRoot(fingerprint string) bool {
	return bundleHolds(m.TrustBundleCertificates, fingerprint)
}

// RejoinProofDomain starts the message a removed node signs with its
// previous key to come back as that node. Contract vocabulary
// (EnrollInferenceNodeRequest.previous_inference_node_proof); the control
// plane checks the same bytes.
const RejoinProofDomain = "onprem-ai inference node rejoin v1"

// RejoinProofMessage is the message a rejoin proof signs: the domain, the
// join token's SHA-256 (32 raw bytes), and the DER SubjectPublicKeyInfo of the
// new key. Bound to one token and one new key, so a captured proof serves no
// other join.
func RejoinProofMessage(joinToken string, newKey *ecdsa.PublicKey) ([]byte, error) {
	publicKeyDER, err := x509.MarshalPKIXPublicKey(newKey)
	if err != nil {
		return nil, fmt.Errorf("could not encode this inference node's new public key: %w", err)
	}
	tokenDigest := sha256.Sum256([]byte(joinToken))
	message := make([]byte, 0, len(RejoinProofDomain)+len(tokenDigest)+len(publicKeyDER))
	message = append(message, RejoinProofDomain...)
	message = append(message, tokenDigest[:]...)
	return append(message, publicKeyDER...), nil
}

// RejoinProof is the proof that this node holds the key of its previous
// certificate: the certificate (PEM) and an ECDSA signature (ASN.1 DER, over
// SHA-256) by its key over RejoinProofMessage.
func (m *Material) RejoinProof(joinToken string, newKey *ecdsa.PublicKey) (certificatePEM string, proof []byte, err error) {
	signer, ok := m.Certificate.PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		return "", nil, fmt.Errorf("this inference node's private key is not an ECDSA key, so it cannot prove it is inference node %s",
			m.InferenceNodeID)
	}
	message, err := RejoinProofMessage(joinToken, newKey)
	if err != nil {
		return "", nil, err
	}
	digest := sha256.Sum256(message)
	proof, err = ecdsa.SignASN1(rand.Reader, signer, digest[:])
	if err != nil {
		return "", nil, fmt.Errorf("could not sign with this inference node's private key: %w", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: m.Leaf().Raw})), proof, nil
}

// PinnedRootFingerprint is the fingerprint the join command pinned, or empty
// when none was stored.
func (d Directory) PinnedRootFingerprint() (string, error) {
	content, err := os.ReadFile(filepath.Join(d.path, pinnedRootFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("could not read the pinned root certificate fingerprint at %s: %w",
			filepath.Join(d.path, pinnedRootFile), err)
	}
	return strings.TrimSpace(string(content)), nil
}

// Enrollment is what one successful join stores.
type Enrollment struct {
	Key                   *ecdsa.PrivateKey
	CertificatePEM        string
	TrustBundlePEM        []string
	PinnedRootFingerprint string
}

// StoreEnrollment writes everything a join produced: the trust bundle and the
// pinned fingerprint first, the certificate with its key last, so a node that
// has a certificate always has the bundle to verify the control plane with.
func (d Directory) StoreEnrollment(enrollment Enrollment) error {
	if _, err := d.ReplaceTrustBundle(enrollment.TrustBundlePEM); err != nil {
		return err
	}
	if err := writeAtomically(filepath.Join(d.path, pinnedRootFile),
		[]byte(enrollment.PinnedRootFingerprint+"\n"), 0o644); err != nil {
		return err
	}
	return d.StoreCredentials(enrollment.Key, enrollment.CertificatePEM)
}

// StoreCredentials replaces the certificate and its key in one rename. The
// certificate must belong to the key: a pair that does not match is refused
// before anything is written.
func (d Directory) StoreCredentials(key *ecdsa.PrivateKey, certificatePEM string) error {
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return fmt.Errorf("could not encode this inference node's private key: %w", err)
	}
	var content bytes.Buffer
	content.WriteString(strings.TrimSpace(certificatePEM))
	content.WriteString("\n")
	if err := pem.Encode(&content, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}); err != nil {
		return fmt.Errorf("could not encode this inference node's private key: %w", err)
	}
	if _, err := tls.X509KeyPair(content.Bytes(), content.Bytes()); err != nil {
		return fmt.Errorf("the issued inference node certificate does not belong to the key this node generated: %w", err)
	}
	return writeAtomically(d.CredentialsPath(), content.Bytes(), 0o600)
}

// ReplaceTrustBundle replaces the trust bundle and says whether the stored
// bundle changed; an empty bundle is refused, because the node could then
// verify nothing.
func (d Directory) ReplaceTrustBundle(trustBundlePEM []string) (bool, error) {
	content := strings.Join(trimmedAll(trustBundlePEM), "\n") + "\n"
	roots, err := ParseCertificates(content)
	if err != nil {
		return false, fmt.Errorf("the trust bundle the control plane sent: %w", err)
	}
	if len(roots) == 0 {
		return false, fmt.Errorf("the trust bundle the control plane sent holds no certificate")
	}
	existing, err := os.ReadFile(d.trustBundlePath())
	if err == nil && string(existing) == content {
		return false, nil
	}
	if err := writeAtomically(d.trustBundlePath(), []byte(content), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func trimmedAll(values []string) []string {
	trimmed := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			trimmed = append(trimmed, value)
		}
	}
	return trimmed
}

// writeAtomically writes a file beside its destination and renames it over
// the destination, creating the directory (0700: it holds a private key).
//
// The write goes through an os.Root opened on the data directory, and the
// identity directory must be a real directory, never a symbolic link: the
// data directory belongs to the service account, and `onprem-ai-node connect` and
// `onprem-ai-node install` write here as root, so a link the service account placed
// would otherwise make root write the private key wherever the link points.
// os.Root refuses every path that leaves the data directory, also one a link
// swapped in after the check would open.
func writeAtomically(path string, content []byte, mode os.FileMode) error {
	directory := filepath.Dir(path)
	if err := refuseLinkedDirectory(directory); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(directory), 0o700); err != nil {
		return fmt.Errorf("could not create this inference node's data directory %s: %w", filepath.Dir(directory), err)
	}
	dataDirectory, err := os.OpenRoot(filepath.Dir(directory))
	if err != nil {
		return fmt.Errorf("could not open this inference node's data directory %s: %w", filepath.Dir(directory), err)
	}
	defer func() { _ = dataDirectory.Close() }()
	directoryName := filepath.Base(directory)
	if err := dataDirectory.Mkdir(directoryName, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("could not create this inference node's identity directory %s: %w", directory, err)
	}
	if err := refuseLinkedDirectory(directory); err != nil {
		return err
	}
	name := filepath.Join(directoryName, filepath.Base(path))
	stagingName := filepath.Join(directoryName, "."+filepath.Base(path)+"."+uuid.NewString())
	staging, err := dataDirectory.OpenFile(stagingName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = dataDirectory.Remove(stagingName)
		}
	}()
	if err := staging.Chmod(mode); err != nil {
		_ = staging.Close()
		return fmt.Errorf("could not set the mode of %s: %w", path, err)
	}
	if _, err := staging.Write(content); err != nil {
		_ = staging.Close()
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	if err := staging.Sync(); err != nil {
		_ = staging.Close()
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	if err := staging.Close(); err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	if err := dataDirectory.Rename(stagingName, name); err != nil {
		return fmt.Errorf("could not put %s in place: %w", path, err)
	}
	committed = true
	return nil
}

// refuseLinkedDirectory refuses an identity directory that is a symbolic
// link or not a directory; one that does not exist yet is created by the
// caller.
func refuseLinkedDirectory(directory string) error {
	info, err := os.Lstat(directory)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("could not inspect this inference node's identity directory %s: %w", directory, err)
	case info.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("this inference node's identity directory %s is a symbolic link, and nothing is written "+
			"through a link: remove the link (rm %s) and run the command again", directory, directory)
	case !info.IsDir():
		return fmt.Errorf("this inference node's identity directory %s is not a directory: remove it and run the command again",
			directory)
	}
	return nil
}

// NewKey generates a node key: ECDSA P-256, on this machine.
func NewKey() (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("could not generate this inference node's private key: %w", err)
	}
	return key, nil
}

// CertificateSigningRequestPEM is a PEM certificate signing request over the
// key. The subject carries no identity: the control plane decides the
// inference_node_id the certificate names.
func CertificateSigningRequestPEM(key *ecdsa.PrivateKey) (string, error) {
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "onprem.ai inference node"},
	}, key)
	if err != nil {
		return "", fmt.Errorf("could not create this inference node's certificate signing request: %w", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})), nil
}

// InferenceNodeIDOf is the inference node a certificate names in its URI
// subject alternative name.
func InferenceNodeIDOf(certificate *x509.Certificate) (string, error) {
	for _, uri := range certificate.URIs {
		text := uri.String()
		if !strings.HasPrefix(text, InferenceNodeURIPrefix) {
			continue
		}
		parsed, err := uuid.Parse(strings.TrimPrefix(text, InferenceNodeURIPrefix))
		if err != nil {
			return "", fmt.Errorf("the certificate names the inference node %q, which is not a UUID: %w", text, err)
		}
		return parsed.String(), nil
	}
	return "", fmt.Errorf("the certificate names no inference node (no %s subject alternative name)", InferenceNodeURIPrefix)
}

// ParseCertificates reads every CERTIFICATE block of a PEM text.
func ParseCertificates(pemText string) ([]*x509.Certificate, error) {
	var certificates []*x509.Certificate
	rest := []byte(pemText)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("a certificate does not parse: %w", err)
		}
		certificates = append(certificates, certificate)
	}
	return certificates, nil
}

// Fingerprint is a certificate's SHA-256 over its DER, lowercase hex: the
// spelling the control plane shows and the install command carries.
func Fingerprint(certificate *x509.Certificate) string {
	sum := sha256.Sum256(certificate.Raw)
	return hex.EncodeToString(sum[:])
}

// NormalizeFingerprint accepts a SHA-256 fingerprint as an operator may paste
// it (upper or lower case, with or without colons) and returns the canonical
// lowercase hex, or the reason it is not one.
func NormalizeFingerprint(text string) (string, error) {
	normalized := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(text), ":", ""))
	if len(normalized) != sha256.Size*2 {
		return "", fmt.Errorf("--control-plane-root-certificate-sha256 %q is not a SHA-256 fingerprint (64 hexadecimal digits, colons optional). "+
			"Copy the complete install command from Servers, Add Inference Node", text)
	}
	if _, err := hex.DecodeString(normalized); err != nil {
		return "", fmt.Errorf("--control-plane-root-certificate-sha256 %q is not a SHA-256 fingerprint (64 hexadecimal digits). "+
			"Copy the complete install command from Servers, Add Inference Node", text)
	}
	return normalized, nil
}

// RenewalDueAt is two-thirds into the certificate's lifetime.
func RenewalDueAt(certificate *x509.Certificate) time.Time {
	lifetime := certificate.NotAfter.Sub(certificate.NotBefore)
	return certificate.NotBefore.Add(lifetime * 2 / 3)
}

// NewestRoot is the trust bundle's most recently issued root: during a root
// rotation the bundle carries the retiring root and its successor, and the
// successor is the one the node's next certificate must come from.
func NewestRoot(roots []*x509.Certificate) *x509.Certificate {
	var newest *x509.Certificate
	for _, root := range roots {
		if newest == nil || root.NotBefore.After(newest.NotBefore) {
			newest = root
		}
	}
	return newest
}

// SignedBy says whether the certificate's signature verifies with the root.
func SignedBy(certificate, root *x509.Certificate) bool {
	return certificate.CheckSignatureFrom(root) == nil
}
