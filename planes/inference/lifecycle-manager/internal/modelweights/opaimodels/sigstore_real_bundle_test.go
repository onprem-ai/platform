// The verification tests over real bundles: bundles made by the license
// server's signer with a certificate from a certificate authority of our
// own, logged in the public Rekor v2 log and timestamped by
// timestamp.sigstore.dev, the shape every stored model's
// SHA256SUMS.sigstore.json has. No network: the trusted roots are files.
//
// testdata/real-bundle comes from the license server repository's
// signer/testdata: a throwaway "SPIKE TEST" certificate authority
// (spike-trusted-root.json), an unrelated one (other-trusted-root.json),
// and spike.sigstore.json over SHA256SUMS, signed for the identity
// https://onprem.ai/spike/model-signing.
//
// testdata/production-bundle is a stored model's own SHA256SUMS and
// SHA256SUMS.sigstore.json, downloaded from OnPrem AI model storage without
// a license key on 2026-11-02 (Qwen--Qwen3-Embedding-8B--model): signed by
// the license server's model signing certificate under the OnPrem AI
// Signing Root CA, the root the release carries
// (trust/onprem-ai-trusted-root.json).

package opaimodels

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sigstoreroot "github.com/sigstore/sigstore-go/pkg/root"
)

const realBundleIdentity = "https://onprem.ai/spike/model-signing"

// realBundleFixture reads the real bundle, the artifact it signs, and the
// named trusted root.
func realBundleFixture(t *testing.T, rootFile string) (sigstoreroot.TrustedMaterial, []byte, []byte) {
	t.Helper()
	read := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join("testdata", "real-bundle", name)) //nolint:gosec // a fixed test fixture path
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	trustedRoot, err := sigstoreroot.NewTrustedRootFromJSON(read(rootFile))
	if err != nil {
		t.Fatalf("the %s fixture does not load: %v", rootFile, err)
	}
	return trustedRoot, read("SHA256SUMS"), read("spike.sigstore.json")
}

func TestOnpremAITrustedRootLoadsWithOurCertificateAuthority(t *testing.T) {
	trustedRoot, err := OnpremAITrustedRoot()
	if err != nil {
		t.Fatalf("OnpremAITrustedRoot() error = %v", err)
	}
	authorities := trustedRoot.FulcioCertificateAuthorities()
	if len(authorities) != 1 {
		t.Fatalf("certificate authorities = %d, want exactly the OnPrem AI Signing Root CA", len(authorities))
	}
	if len(trustedRoot.RekorLogs()) == 0 || len(trustedRoot.TimestampingAuthorities()) == 0 {
		t.Fatal("the OnPrem AI trusted root carries no transparency log or no timestamp authority")
	}
	// Only public material: a private key in the trusted root would be a
	// leaked signing key.
	if bytes.Contains(onpremAITrustedRootJSON, []byte("PRIVATE")) {
		t.Fatal("the trusted root the release carries contains private key material")
	}
}

func TestNewClientWithoutTrustedMaterialVerifiesAgainstTheOnpremAIRoot(t *testing.T) {
	// The production client: no injected root. A bundle from another
	// certificate authority is refused as untrusted, never fetched-for.
	client, err := NewClient(newFakeChannel(t), Options{
		VerifySignatures: true, SigstoreIdentity: realBundleIdentity,
	})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	_, artifact, bundleJSON := realBundleFixture(t, "spike-trusted-root.json")
	err = client.VerifySigstoreBundle(artifact, bundleJSON, realBundleIdentity, "")
	if err == nil || !strings.Contains(err.Error(), "model signature verification failed") {
		t.Fatalf("error = %v, want the untrusted-signer refusal under the OnPrem AI root", err)
	}
}

// productionBundle reads the stored model's SHA256SUMS and its bundle.
func productionBundle(t *testing.T) ([]byte, []byte) {
	t.Helper()
	read := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join("testdata", "production-bundle", name)) //nolint:gosec // a fixed test fixture path
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	return read("Qwen--Qwen3-Embedding-8B--model.SHA256SUMS"),
		read("Qwen--Qwen3-Embedding-8B--model.SHA256SUMS.sigstore.json")
}

// productionClient is the client exactly as the node builds it: no
// injected trusted root, the built-in catalog's identity, no issuer.
func productionClient(t *testing.T) *Client {
	t.Helper()
	client, err := NewClient(newFakeChannel(t), Options{
		VerifySignatures: true, SigstoreIdentity: "https://onprem.ai/signing/model-weights",
	})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	return client
}

func TestAStoredModelVerifiesAgainstTheOnpremAIRootTheReleaseCarries(t *testing.T) {
	artifact, bundleJSON := productionBundle(t)
	err := productionClient(t).VerifySigstoreBundle(
		artifact, bundleJSON, "https://onprem.ai/signing/model-weights", "")
	if err != nil {
		t.Fatalf("VerifySigstoreBundle() error = %v, want the stored model verified", err)
	}
}

func TestAStoredModelRefusesWhatItDidNotSign(t *testing.T) {
	artifact, bundleJSON := productionBundle(t)
	client := productionClient(t)
	cases := map[string]struct {
		artifact []byte
		identity string
		issuer   string
		want     string
	}{
		"a tampered SHA256SUMS": {
			artifact: append(append([]byte{}, artifact...), []byte("0000  injected.safetensors\n")...),
			identity: "https://onprem.ai/signing/model-weights",
			want:     "signature",
		},
		"another identity": {
			artifact: artifact, identity: "https://onprem.ai/signing/updates",
			want: "https://onprem.ai/signing/updates",
		},
		"an issuer our certificates do not carry": {
			artifact: artifact, identity: "https://onprem.ai/signing/model-weights",
			issuer: "https://accounts.google.com", want: "issuer",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := client.VerifySigstoreBundle(tc.artifact, bundleJSON, tc.identity, tc.issuer)
			if err == nil {
				t.Fatal("VerifySigstoreBundle() = nil, want a refusal")
			}
			if !strings.Contains(err.Error(), "model signature verification failed") ||
				!strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want the verifier's reason naming %q", err.Error(), tc.want)
			}
		})
	}
}

func TestVerifySigstoreBundleAcceptsARealBundleWithoutAnIssuer(t *testing.T) {
	trustedRoot, artifact, bundleJSON := realBundleFixture(t, "spike-trusted-root.json")
	client := newVerificationClient(t, trustedRoot)

	if err := client.VerifySigstoreBundle(artifact, bundleJSON, realBundleIdentity, ""); err != nil {
		t.Fatalf("VerifySigstoreBundle() error = %v, want the real bundle verified", err)
	}
}

func TestVerifySigstoreBundleRefusesARealBundleWithTheVerifierReason(t *testing.T) {
	cases := map[string]struct {
		rootFile string
		identity string
		issuer   string
		artifact func([]byte) []byte
		want     string
	}{
		"tampered checksums": {
			rootFile: "spike-trusted-root.json", identity: realBundleIdentity,
			artifact: func(data []byte) []byte { return append([]byte("x"), data...) },
			want:     "signature",
		},
		"untrusted certificate authority": {
			rootFile: "other-trusted-root.json", identity: realBundleIdentity,
			want: "certificate",
		},
		"another identity": {
			rootFile: "spike-trusted-root.json", identity: "https://onprem.ai/spike/update-signing",
			want: "https://onprem.ai/spike/update-signing",
		},
		"an issuer the certificate does not carry": {
			rootFile: "spike-trusted-root.json", identity: realBundleIdentity,
			issuer: "https://accounts.google.com",
			want:   "issuer",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			trustedRoot, artifact, bundleJSON := realBundleFixture(t, tc.rootFile)
			if tc.artifact != nil {
				artifact = tc.artifact(artifact)
			}
			client := newVerificationClient(t, trustedRoot)
			err := client.VerifySigstoreBundle(artifact, bundleJSON, tc.identity, tc.issuer)
			if err == nil {
				t.Fatal("VerifySigstoreBundle() = nil, want a refusal")
			}
			if !strings.Contains(err.Error(), "model signature verification failed") ||
				!strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want the verifier's reason naming %q", err.Error(), tc.want)
			}
		})
	}
}
