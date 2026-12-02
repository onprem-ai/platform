package nodeidentity_test

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
)

func TestStoredMaterialLoadsBackWithTheKeyPrivate(t *testing.T) {
	authority, err := testpki.NewAuthority("root")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := authority.NodeIdentity(t.TempDir(), "00000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	material, err := identity.Load()
	if err != nil {
		t.Fatal(err)
	}
	if material.InferenceNodeID != "00000000-0000-4000-8000-000000000001" {
		t.Fatalf("id = %s", material.InferenceNodeID)
	}
	info, err := os.Stat(identity.CredentialsPath())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials mode = %v (%v), want 0600", info.Mode().Perm(), err)
	}
	directoryInfo, err := os.Stat(identity.Path())
	if err != nil || directoryInfo.Mode().Perm() != 0o700 {
		t.Fatalf("directory mode = %v (%v), want 0700", directoryInfo.Mode().Perm(), err)
	}
	pinned, err := identity.PinnedRootFingerprint()
	if err != nil || pinned != authority.Fingerprint() {
		t.Fatalf("pinned = %q (%v)", pinned, err)
	}
}

func TestAMissingCertificateIsNamed(t *testing.T) {
	_, err := nodeidentity.In(t.TempDir()).Load()
	if !errors.Is(err, nodeidentity.ErrNoCertificate) {
		t.Fatalf("Load() = %v, want ErrNoCertificate", err)
	}
}

func TestACertificateForAnotherKeyIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	authority, err := testpki.NewAuthority("root")
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	identity, err := authority.NodeIdentity(directory, "00000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(identity.CredentialsPath())
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := nodeidentity.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	certificatePEM := string(before[:strings.Index(string(before), "-----BEGIN EC PRIVATE KEY")])
	if err := identity.StoreCredentials(stranger, certificatePEM); err == nil {
		t.Fatal("a certificate for another key was stored")
	}
	after, _ := os.ReadFile(identity.CredentialsPath())
	if string(after) != string(before) {
		t.Fatal("the stored pair changed")
	}
}

func TestFingerprintsAreNormalized(t *testing.T) {
	canonical := strings.Repeat("ab", 32)
	for _, spelling := range []string{canonical, strings.ToUpper(canonical), "AB:" + strings.Repeat("ab:", 30) + "AB"} {
		normalized, err := nodeidentity.NormalizeFingerprint(spelling)
		if err != nil || normalized != canonical {
			t.Fatalf("NormalizeFingerprint(%q) = %q, %v", spelling, normalized, err)
		}
	}
	if _, err := nodeidentity.NormalizeFingerprint("abc"); err == nil || !strings.Contains(err.Error(), "Servers, Add Inference Node") {
		t.Fatalf("a short fingerprint: %v", err)
	}
}

func TestRenewalIsDueAtTwoThirdsOfTheLifetime(t *testing.T) {
	authority, err := testpki.NewAuthority("root")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	identity, err := authority.NodeIdentityValid(t.TempDir(), "00000000-0000-4000-8000-000000000001", start, start.Add(30*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	material, err := identity.Load()
	if err != nil {
		t.Fatal(err)
	}
	if due := nodeidentity.RenewalDueAt(material.Leaf()); !due.Equal(start.Add(20 * 24 * time.Hour)) {
		t.Fatalf("due = %s, want day 20", due)
	}
}

// TestARejoinProofVerifiesOnlyForItsTokenAndKey: the signature by the kept
// key verifies over the message for this join token and this new key, and
// for no other token or key.
func TestARejoinProofVerifiesOnlyForItsTokenAndKey(t *testing.T) {
	authority, err := testpki.NewAuthority("root")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := authority.NodeIdentity(t.TempDir(), "00000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	material, err := identity.Load()
	if err != nil {
		t.Fatal(err)
	}
	newKey, err := nodeidentity.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	certificatePEM, proof, err := material.RejoinProof("___probe___token", &newKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	certificates, err := nodeidentity.ParseCertificates(certificatePEM)
	if err != nil || len(certificates) != 1 || !certificates[0].Equal(material.Leaf()) {
		t.Fatalf("the proof's certificate is not the node's: %v", err)
	}
	oldKey := material.Leaf().PublicKey.(*ecdsa.PublicKey)
	otherKey, err := nodeidentity.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	verifies := func(token string, key *ecdsa.PublicKey) bool {
		message, err := nodeidentity.RejoinProofMessage(token, key)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(message)
		return ecdsa.VerifyASN1(oldKey, digest[:], proof)
	}
	if !verifies("___probe___token", &newKey.PublicKey) {
		t.Fatal("the proof does not verify for its own token and key")
	}
	if verifies("___probe___another-token", &newKey.PublicKey) || verifies("___probe___token", &otherKey.PublicKey) {
		t.Fatal("the proof verifies for another token or key")
	}
	if !strings.HasPrefix(string(mustMessage(t, "x", &newKey.PublicKey)), "onprem-ai inference node rejoin v1") {
		t.Fatal("the message lacks its domain")
	}
}

func mustMessage(t *testing.T, token string, key *ecdsa.PublicKey) []byte {
	t.Helper()
	message, err := nodeidentity.RejoinProofMessage(token, key)
	if err != nil {
		t.Fatal(err)
	}
	return message
}

// TestALinkedIdentityDirectoryIsNotRead: root reads the identity of a node
// whose data directory the service account owns, so a link there is
// refused, never followed.
func TestALinkedIdentityDirectoryIsNotRead(t *testing.T) {
	authority, err := testpki.NewAuthority("root")
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	if _, err := authority.NodeIdentity(elsewhere, "00000000-0000-4000-8000-000000000001"); err != nil {
		t.Fatal(err)
	}
	dataDirectory := t.TempDir()
	if err := os.Symlink(filepath.Join(elsewhere, nodeidentity.DirectoryName), filepath.Join(dataDirectory, nodeidentity.DirectoryName)); err != nil {
		t.Fatal(err)
	}
	if _, err := nodeidentity.In(dataDirectory).Load(); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("Load() through a link = %v, want a refusal naming the link", err)
	}
}
