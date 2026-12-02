// The Sigstore verification tests: a real bundle, signed by the shared
// test signer (a virtual Sigstore whose root and transparency log key are
// injected as the trusted material), verified through the client's
// VerifySigstoreBundle exactly as the download engine calls it. No network,
// no real provider: the trusted root is injected, the bundle is built in
// memory.

package opaimodels

import (
	"strings"
	"testing"

	sigstoreroot "github.com/sigstore/sigstore-go/pkg/root"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/opaimodels/testsigning"
)

// testIdentity and testIssuer are the signing policy the fake control plane
// would carry: the library's own test values.
const (
	testIdentity = "release@onprem.ai"
	testIssuer   = "https://accounts.google.com"
)

// newVerificationClient builds the client with the test signer's trusted
// root injected, the way the composition injects nothing (production
// verifies against the OnPrem AI trusted root the release carries) and
// tests inject their own authority.
func newVerificationClient(t *testing.T, trustedMaterial sigstoreroot.TrustedMaterial) *Client {
	t.Helper()
	client, err := NewClient(newFakeChannel(t), Options{
		VerifySignatures: true,
		SigstoreIdentity: testIdentity,
		SigstoreIssuer:   testIssuer,
		TrustedMaterial:  trustedMaterial,
	})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	return client
}

func TestVerifySigstoreBundleAcceptsASignedBundle(t *testing.T) {
	signer := testsigning.New(t)
	client := newVerificationClient(t, signer.TrustedRoot())
	artifact := []byte("abc123  config.json\ndef456  model.safetensors\n")
	bundleJSON := signer.SignedBundle(t, testIdentity, testIssuer, artifact)

	if err := client.VerifySigstoreBundle(artifact, bundleJSON, testIdentity, testIssuer); err != nil {
		t.Fatalf("VerifySigstoreBundle() error = %v, want nil", err)
	}
}

func TestVerifySigstoreBundleRefusesAWrongIdentity(t *testing.T) {
	signer := testsigning.New(t)
	client := newVerificationClient(t, signer.TrustedRoot())
	artifact := []byte("abc123  config.json\n")
	bundleJSON := signer.SignedBundle(t, "someone-else@onprem.ai", testIssuer, artifact)

	err := client.VerifySigstoreBundle(artifact, bundleJSON, testIdentity, testIssuer)
	if err == nil {
		t.Fatal("VerifySigstoreBundle() = nil, want the identity refusal")
	}
	if !strings.Contains(err.Error(), "model signature verification failed") {
		t.Fatalf("error = %q, want the verification-failed framing", err.Error())
	}
}

func TestVerifySigstoreBundleRefusesATamperedArtifact(t *testing.T) {
	signer := testsigning.New(t)
	client := newVerificationClient(t, signer.TrustedRoot())
	artifact := []byte("abc123  config.json\n")
	bundleJSON := signer.SignedBundle(t, testIdentity, testIssuer, artifact)

	err := client.VerifySigstoreBundle([]byte("tampered  config.json\n"), bundleJSON, testIdentity, testIssuer)
	if err == nil || !strings.Contains(err.Error(), "model signature verification failed") {
		t.Fatalf("error = %v, want the tampered-artifact refusal", err)
	}
}

func TestVerifySigstoreBundleRefusesAnUntrustedSigner(t *testing.T) {
	// The bundle is signed by one virtual Sigstore; the client trusts a
	// different one — the wrong certificate authority is refused.
	signingSigner := testsigning.New(t)
	trustingSigner := testsigning.New(t)
	client := newVerificationClient(t, trustingSigner.TrustedRoot())
	artifact := []byte("abc123  config.json\n")
	bundleJSON := signingSigner.SignedBundle(t, testIdentity, testIssuer, artifact)

	err := client.VerifySigstoreBundle(artifact, bundleJSON, testIdentity, testIssuer)
	if err == nil || !strings.Contains(err.Error(), "model signature verification failed") {
		t.Fatalf("error = %v, want the untrusted-signer refusal", err)
	}
}

func TestVerifySigstoreBundleRefusesAnUnparseableBundle(t *testing.T) {
	signer := testsigning.New(t)
	client := newVerificationClient(t, signer.TrustedRoot())

	err := client.VerifySigstoreBundle([]byte("artifact"), []byte("not a bundle"), testIdentity, testIssuer)
	if err == nil || !strings.Contains(err.Error(), "model signature verification failed") {
		t.Fatalf("error = %v, want the unparseable-bundle refusal", err)
	}
}

func TestVerifySigstoreBundleRequiresTheIdentity(t *testing.T) {
	signer := testsigning.New(t)
	client := newVerificationClient(t, signer.TrustedRoot())
	artifact := []byte("abc123  config.json\n")
	bundleJSON := signer.SignedBundle(t, testIdentity, testIssuer, artifact)

	err := client.VerifySigstoreBundle(artifact, bundleJSON, "", testIssuer)
	if err == nil || !strings.Contains(err.Error(), "the Sigstore trusted identity is required") {
		t.Fatalf("error = %v, want the missing-identity refusal", err)
	}
}

func TestVerifySigstoreBundleWithoutAnIssuerPinsTheIdentityAlone(t *testing.T) {
	signer := testsigning.New(t)
	client := newVerificationClient(t, signer.TrustedRoot())
	artifact := []byte("abc123  config.json\n")
	bundleJSON := signer.SignedBundle(t, testIdentity, testIssuer, artifact)

	if err := client.VerifySigstoreBundle(artifact, bundleJSON, testIdentity, ""); err != nil {
		t.Fatalf("VerifySigstoreBundle() without an issuer error = %v, want nil", err)
	}
	// The identity still decides: another signer under the same root is
	// refused whatever its issuer.
	other := signer.SignedBundle(t, "someone-else@onprem.ai", testIssuer, artifact)
	if err := client.VerifySigstoreBundle(artifact, other, testIdentity, ""); err == nil {
		t.Fatal("VerifySigstoreBundle() = nil for another identity, want the identity refusal")
	}
}

func TestVerifySigstoreBundleWithAnIssuerStillPinsIt(t *testing.T) {
	signer := testsigning.New(t)
	client := newVerificationClient(t, signer.TrustedRoot())
	artifact := []byte("abc123  config.json\n")
	bundleJSON := signer.SignedBundle(t, testIdentity, "https://___probe___.issuer.example", artifact)

	err := client.VerifySigstoreBundle(artifact, bundleJSON, testIdentity, testIssuer)
	if err == nil || !strings.Contains(err.Error(), "model signature verification failed") {
		t.Fatalf("error = %v, want the issuer refusal", err)
	}
}

func TestNewClientRefusesSignatureVerificationWithoutAnIdentity(t *testing.T) {
	_, err := NewClient(newFakeChannel(t), Options{
		VerifySignatures: true,
		SigstoreIdentity: "",
		SigstoreIssuer:   testIssuer,
	})
	if err == nil || !strings.Contains(err.Error(),
		"sigstore_identity is required unless signature verification is disabled") {
		t.Fatalf("error = %v, want the constructor refusal", err)
	}
	// An identity without an issuer is a complete policy.
	if _, err := NewClient(newFakeChannel(t), Options{
		VerifySignatures: true, SigstoreIdentity: testIdentity,
	}); err != nil {
		t.Fatalf("NewClient() with an identity and no issuer error = %v", err)
	}
	// Verification off needs neither.
	if _, err := NewClient(newFakeChannel(t), Options{VerifySignatures: false}); err != nil {
		t.Fatalf("NewClient() with verification off error = %v", err)
	}
}
