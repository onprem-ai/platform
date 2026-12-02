// Package testsigning builds real Sigstore test signers for the download
// tests: a virtual Sigstore — a Fulcio root and intermediate plus a Rekor
// signing key — whose leaf certificates sign bundles over artifacts, and
// the trusted root that verifies them. It is test infrastructure, never a
// deployment mode: no network, no real provider, no real Sigstore service.
package testsigning

import (
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/secure-systems-lab/go-securesystemslib/dsse"
	sigstoreroot "github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"
	sigdsse "github.com/sigstore/sigstore/pkg/signature/dsse"
	"google.golang.org/protobuf/encoding/protojson"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protodsse "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
)

// The dsse-kind Rekor entry's kind and version.
const (
	dsseEntryKind    = "dsse"
	dsseEntryVersion = "0.0.1"
)

// Signer is one test signing environment.
type Signer struct {
	virtual      *virtualSigstore
	trustedRoot  sigstoreroot.TrustedMaterial
	intermediate *x509.Certificate
}

// New builds a signer with its own virtual Sigstore.
func New(t *testing.T) *Signer {
	t.Helper()
	virtual, err := newVirtualSigstore()
	if err != nil {
		t.Fatalf("newVirtualSigstore() error = %v", err)
	}
	trustedRoot, err := sigstoreroot.NewTrustedRoot(
		sigstoreroot.TrustedRootMediaType01,
		virtual.fulcioCertificateAuthorities(),
		map[string]*sigstoreroot.TransparencyLog{},
		nil,
		virtual.rekorLogs(),
	)
	if err != nil {
		t.Fatalf("NewTrustedRoot() error = %v", err)
	}
	return &Signer{
		virtual:      virtual,
		trustedRoot:  trustedRoot,
		intermediate: virtual.fulcioCA.Intermediates[0],
	}
}

// TrustedRoot is the trusted material that verifies this signer's bundles.
func (s *Signer) TrustedRoot() sigstoreroot.TrustedMaterial { return s.trustedRoot }

// SignedBundle signs the artifact with the given identity and issuer and
// returns the Sigstore bundle JSON over it — the bundle version
// sigstore-python emits (v0.1, whose transparency log entry carries an
// inclusion promise), with the certificate chain and the Rekor-signed
// entry — the same materials sigstore-go's own tests generate.
func (s *Signer) SignedBundle(t *testing.T, identity, issuer string, artifact []byte) []byte {
	t.Helper()
	leafCert, leafKey, err := s.virtual.generateLeafCert(identity, issuer)
	if err != nil {
		t.Fatalf("generateLeafCert() error = %v", err)
	}

	// The in-toto statement over the artifact: the subject digest binds the
	// signature to exactly these bytes.
	digest := sha256.Sum256(artifact)
	payload, err := json.Marshal(map[string]any{
		"_type":         "https://in-toto.io/Statement/v1",
		"predicateType": "https://sigstore.dev/signature/v1",
		"subject": []map[string]any{{
			"name":   "SHA256SUMS",
			"digest": map[string]string{"sha256": hex.EncodeToString(digest[:])},
		}},
	})
	if err != nil {
		t.Fatalf("marshalling the statement: %v", err)
	}

	signerVerifier, err := signature.LoadECDSASignerVerifier(leafKey, crypto.SHA256)
	if err != nil {
		t.Fatalf("loading the leaf signer: %v", err)
	}
	envelopeSigner, err := dsse.NewEnvelopeSigner(&sigdsse.SignerAdapter{
		SignatureSigner: signerVerifier,
		Pub:             &leafKey.PublicKey,
	})
	if err != nil {
		t.Fatalf("building the envelope signer: %v", err)
	}
	envelope, err := envelopeSigner.SignPayload(context.Background(), "application/vnd.in-toto+json", payload)
	if err != nil {
		t.Fatalf("signing the envelope: %v", err)
	}
	signatureBytes, err := base64.StdEncoding.DecodeString(envelope.Signatures[0].Sig)
	if err != nil {
		t.Fatalf("decoding the envelope signature: %v", err)
	}

	// The transparency log entry: the dsse-kind Rekor body, its inclusion
	// promise signed by the virtual Rekor key.
	envelopeJSON, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshalling the envelope for Rekor: %v", err)
	}
	rekorBody, err := canonicalRekorDSSEEntry(envelopeJSON, payload, leafCert, envelope.Signatures[0].Sig)
	if err != nil {
		t.Fatalf("building the Rekor entry: %v", err)
	}
	logID, err := s.virtual.rekorLogID()
	if err != nil {
		t.Fatalf("rekorLogID() error = %v", err)
	}
	logIDRaw, err := hex.DecodeString(logID)
	if err != nil {
		t.Fatalf("decoding the log id: %v", err)
	}
	// Attest one minute into the leaf certificate's validity window, as
	// sigstore-go's own tests do.
	integratedTime := time.Now().Add(time.Minute).Unix()
	signedEntryTimestamp, err := s.virtual.rekorSignPayload(tlog.RekorPayload{
		LogID:          logID,
		IntegratedTime: integratedTime,
		LogIndex:       0,
		Body:           rekorBody,
	})
	if err != nil {
		t.Fatalf("signing the transparency log payload: %v", err)
	}
	rekorBodyRaw, err := base64.StdEncoding.DecodeString(rekorBody)
	if err != nil {
		t.Fatalf("decoding the Rekor body: %v", err)
	}

	bundleProto := &protobundle.Bundle{
		MediaType: "application/vnd.dev.sigstore.bundle+json;version=0.1",
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_X509CertificateChain{
				X509CertificateChain: &protocommon.X509CertificateChain{
					Certificates: []*protocommon.X509Certificate{
						{RawBytes: leafCert.Raw},
						{RawBytes: s.intermediate.Raw},
					},
				},
			},
			TlogEntries: []*protorekor.TransparencyLogEntry{{
				LogIndex:          0,
				LogId:             &protocommon.LogId{KeyId: logIDRaw},
				IntegratedTime:    integratedTime,
				CanonicalizedBody: rekorBodyRaw,
				InclusionPromise: &protorekor.InclusionPromise{
					SignedEntryTimestamp: signedEntryTimestamp,
				},
				KindVersion: &protorekor.KindVersion{
					Kind:    dsseEntryKind,
					Version: dsseEntryVersion,
				},
			}},
		},
		Content: &protobundle.Bundle_DsseEnvelope{DsseEnvelope: &protodsse.Envelope{
			Payload:     payload,
			PayloadType: "application/vnd.in-toto+json",
			Signatures:  []*protodsse.Signature{{Sig: signatureBytes}},
		}},
	}
	bundleJSON, err := protojson.Marshal(bundleProto)
	if err != nil {
		t.Fatalf("marshalling the bundle: %v", err)
	}
	return bundleJSON
}

// The canonical dsse-kind Rekor entry body, spelled as the entry's own
// JSON shape (the same fields the Rekor v1 entry type emits when it
// canonicalizes a proposed dsse entry): the signature with its verifying
// certificate, and the SHA-256 of the envelope and of the decoded payload.
// Built by hand rather than through the Rekor packages because the Rekor
// v1 server code's pki package loads golang.org/x/crypto/openpgp in its
// init chain — the vulnerability scanner refuses that package outright
// (GO-2026-5932) — and a test fixture does not need the server's
// validation machinery to produce the exact bytes its own canonicalize
// step produces for one envelope, one signer, one certificate.
type rekorDSSEHash struct {
	Algorithm string `json:"algorithm"`
	Value     string `json:"value"`
}

type rekorDSSESignature struct {
	// The envelope's own base64 signature string.
	Signature string `json:"signature"`
	// The verifying certificate, PEM-encoded, base64-encoded.
	Verifier string `json:"verifier"`
}

type rekorDSSEV001Schema struct {
	EnvelopeHash *rekorDSSEHash        `json:"envelopeHash,omitempty"`
	PayloadHash  *rekorDSSEHash        `json:"payloadHash,omitempty"`
	Signatures   []*rekorDSSESignature `json:"signatures"`
}

type rekorDSSEEntry struct {
	APIVersion string `json:"apiVersion"`
	// The polymorphic type tag the entry parser dispatches on.
	Kind string               `json:"kind"`
	Spec *rekorDSSEV001Schema `json:"spec"`
}

// canonicalRekorDSSEEntry builds the canonical dsse-kind Rekor entry body,
// base64-encoded: the same bytes the Rekor entry type's canonicalize step
// emits for this envelope (its signature, the signing certificate, the
// envelope and payload digests — the server-side fields, never the
// proposed content), matched field for field.
func canonicalRekorDSSEEntry(envelopeJSON, payload []byte, leafCert *x509.Certificate, envelopeSignature string) (string, error) {
	certPEM, err := cryptoutils.MarshalCertificateToPEM(leafCert)
	if err != nil {
		return "", fmt.Errorf("marshalling the verifying certificate: %w", err)
	}
	payloadDigest := sha256.Sum256(payload)
	envelopeDigest := sha256.Sum256(envelopeJSON)
	entry := rekorDSSEEntry{
		APIVersion: dsseEntryVersion,
		Kind:       dsseEntryKind,
		Spec: &rekorDSSEV001Schema{
			EnvelopeHash: &rekorDSSEHash{
				Algorithm: "sha256",
				Value:     hex.EncodeToString(envelopeDigest[:]),
			},
			PayloadHash: &rekorDSSEHash{
				Algorithm: "sha256",
				Value:     hex.EncodeToString(payloadDigest[:]),
			},
			Signatures: []*rekorDSSESignature{{
				Signature: envelopeSignature,
				Verifier:  base64.StdEncoding.EncodeToString(certPEM),
			}},
		},
	}
	entryBytes, err := json.Marshal(entry)
	if err != nil {
		return "", fmt.Errorf("marshalling the dsse entry: %w", err)
	}
	return base64.StdEncoding.EncodeToString(entryBytes), nil
}
