// The snapshot phase's Sigstore verification tests: a verifying snapshot
// proves the provider's bundle over the checksum inventory BEFORE any
// per-file access is requested, the trusted identity and the bundle's
// presence are required first, and a bundle that fails verification fails
// the snapshot with its complete reason. The seams are fakes here; the
// real VerifySigstoreBundle over a real signed bundle is exercised by the
// opaimodels client tests and the fast-path suite.

package modelweights

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
)

// snapshotSignatureFixture builds the listing, reads, and policy for one
// verifying snapshot over a single payload file. The access seam records
// every call so the tests can prove verification precedes the access loop.
type snapshotSignatureFixture struct {
	sums        []byte
	bundle      []byte
	configJSON  []byte
	accessCalls []string
}

func newSnapshotSignatureFixture() *snapshotSignatureFixture {
	payload := []byte("payload bytes")
	configJSON := []byte(`{"model_type":"test"}`)
	configDigest := sha256.Sum256(configJSON)
	payloadDigest := sha256.Sum256(payload)
	sums := fmt.Sprintf("%s  config.json\n%s  file.bin\n",
		hex.EncodeToString(configDigest[:]), hex.EncodeToString(payloadDigest[:]))
	return &snapshotSignatureFixture{
		sums:       []byte(sums),
		bundle:     []byte(`{"mediaType":"application/vnd.dev.sigstore.bundle+json;version=0.1"}`),
		configJSON: configJSON,
	}
}

func (f *snapshotSignatureFixture) listAll(ctx context.Context, repository, prefix string) (*ListAllResult, error) {
	return &ListAllResult{Objects: []ListedObject{
		{RelativePath: "config.json", Size: int64(len(f.configJSON))},
		{RelativePath: "file.bin", Size: 13},
		{RelativePath: "SHA256SUMS", Size: int64(len(f.sums))},
		{RelativePath: "SHA256SUMS.sigstore.json", Size: int64(len(f.bundle))},
	}}, nil
}

func (f *snapshotSignatureFixture) readSmall(ctx context.Context, repository, relativePath string) ([]byte, error) {
	switch relativePath {
	case "SHA256SUMS":
		return f.sums, nil
	case "SHA256SUMS.sigstore.json":
		return f.bundle, nil
	}
	return nil, fmt.Errorf("no such metadata file: %s", relativePath)
}

func (f *snapshotSignatureFixture) accessFile(ctx context.Context, repository, objectPath string) (*AccessGrant, error) {
	f.accessCalls = append(f.accessCalls, objectPath)
	// The grant's size must match the listing for every object, the way a
	// real provider's does — the snapshot refuses a size that changed.
	switch objectPath {
	case "config.json":
		return &AccessGrant{SourceID: "src", Size: int64(len(f.configJSON))}, nil
	case "file.bin":
		return &AccessGrant{SourceID: "src", Size: 13}, nil
	}
	return nil, fmt.Errorf("no such object: %s", objectPath)
}

func snapshotIdentity() (*string, *string) {
	identity, issuer := "release@onprem.ai", "https://accounts.google.com"
	return &identity, &issuer
}

// TestSnapshotModelVerifiesTheSigstoreBundle: a verifying snapshot calls
// the verification seam over the exact checksum bytes and the provider's
// bundle, then completes the inventory.
func TestSnapshotModelVerifiesTheSigstoreBundle(t *testing.T) {
	fixture := newSnapshotSignatureFixture()
	var verifiedArtifact, verifiedBundle []byte
	var verifiedIdentity, verifiedIssuer string
	identity, issuer := snapshotIdentity()
	snapshot, err := SnapshotModel(
		context.Background(), fixture.listAll, fixture.readSmall, fixture.accessFile,
		"m", nil, true, true, identity, issuer,
		func(artifact, signature []byte, id, iss string) error {
			verifiedArtifact, verifiedBundle = artifact, signature
			verifiedIdentity, verifiedIssuer = id, iss
			return nil
		},
	)
	if err != nil {
		t.Fatalf("SnapshotModel() error = %v, want nil", err)
	}
	if string(verifiedArtifact) != string(fixture.sums) {
		t.Fatalf("verified artifact = %q, want the checksum inventory bytes", verifiedArtifact)
	}
	if string(verifiedBundle) != string(fixture.bundle) {
		t.Fatalf("verified bundle = %q, want the provider's bundle bytes", verifiedBundle)
	}
	if verifiedIdentity != *identity || verifiedIssuer != *issuer {
		t.Fatalf("verified policy = %q/%q, want %q/%q", verifiedIdentity, verifiedIssuer, *identity, *issuer)
	}
	if snapshot == nil || len(snapshot.Files) != 2 {
		t.Fatalf("snapshot files = %v, want the two model files", snapshot)
	}
}

// TestSnapshotModelRefusesAnUnverifiedBundleBeforeAccess: a bundle that
// fails verification fails the snapshot with its complete reason, and no
// per-file access is requested first — the verification runs between the
// checksum inventory checks and the access loop.
func TestSnapshotModelRefusesAnUnverifiedBundleBeforeAccess(t *testing.T) {
	fixture := newSnapshotSignatureFixture()
	identity, issuer := snapshotIdentity()
	_, err := SnapshotModel(
		context.Background(), fixture.listAll, fixture.readSmall, fixture.accessFile,
		"m", nil, true, true, identity, issuer,
		func(artifact, signature []byte, id, iss string) error {
			return fmt.Errorf("the signature does not verify over this inventory")
		},
	)
	if err == nil || !strings.Contains(err.Error(), "model signature verification failed") ||
		!strings.Contains(err.Error(), "the signature does not verify over this inventory") {
		t.Fatalf("error = %v, want the verification failure with its complete reason", err)
	}
	if len(fixture.accessCalls) > 0 {
		t.Fatalf("access grants requested before verification: %v", fixture.accessCalls)
	}
}

// TestSnapshotModelRequiresTheSignatureFile: a verifying snapshot over a
// model whose listing carries no bundle is refused with the
// signature-required message.
func TestSnapshotModelRequiresTheSignatureFile(t *testing.T) {
	fixture := newSnapshotSignatureFixture()
	listing := func(ctx context.Context, repository, prefix string) (*ListAllResult, error) {
		return &ListAllResult{Objects: []ListedObject{
			{RelativePath: "config.json", Size: int64(len(fixture.configJSON))},
			{RelativePath: "file.bin", Size: 13},
			{RelativePath: "SHA256SUMS", Size: int64(len(fixture.sums))},
		}}, nil
	}
	identity, issuer := snapshotIdentity()
	_, err := SnapshotModel(
		context.Background(), listing, fixture.readSmall, fixture.accessFile,
		"m", nil, true, true, identity, issuer,
		func(artifact, signature []byte, id, iss string) error { return nil },
	)
	if err == nil || !strings.Contains(err.Error(), "model signature is required") {
		t.Fatalf("error = %v, want the signature-file requirement", err)
	}
}

// TestSnapshotModelRequiresTheTrustedIdentity: a verifying snapshot without
// the trusted identity is refused with the identity-required message,
// before any bundle read.
func TestSnapshotModelRequiresTheTrustedIdentity(t *testing.T) {
	fixture := newSnapshotSignatureFixture()
	readAttempts := 0
	readSmall := func(ctx context.Context, repository, relativePath string) ([]byte, error) {
		if relativePath == "SHA256SUMS.sigstore.json" {
			readAttempts++
		}
		return fixture.readSmall(ctx, repository, relativePath)
	}
	_, err := SnapshotModel(
		context.Background(), fixture.listAll, readSmall, fixture.accessFile,
		"m", nil, true, true, nil, nil,
		func(artifact, signature []byte, id, iss string) error { return nil },
	)
	if err == nil || !strings.Contains(err.Error(), "Sigstore trusted identity is required") {
		t.Fatalf("error = %v, want the identity requirement", err)
	}
	if readAttempts != 0 {
		t.Fatal("the bundle was fetched before the identity was checked")
	}
}

// TestSnapshotModelSelectsFilesAndVerifiesTheWholePublishedInventory: a
// file selection still verifies the signature over the complete published
// SHA256SUMS, asks access for the selected files only, and pins the
// published inventory's own digest, which a download writes back unchanged.
func TestSnapshotModelSelectsFilesAndVerifiesTheWholePublishedInventory(t *testing.T) {
	fixture := newSnapshotSignatureFixture()
	identity, issuer := snapshotIdentity()
	var verifiedArtifact []byte
	snapshot, err := SnapshotModel(
		context.Background(), fixture.listAll, fixture.readSmall, fixture.accessFile,
		"m", &providers.Selection{Files: []string{"config.json"}}, true, true, identity, issuer,
		func(artifact, signature []byte, id, iss string) error {
			verifiedArtifact = artifact
			return nil
		},
	)
	if err != nil {
		t.Fatalf("SnapshotModel() error = %v, want nil", err)
	}
	if string(verifiedArtifact) != string(fixture.sums) {
		t.Fatalf("verified artifact = %q, want the complete published inventory", verifiedArtifact)
	}
	if len(snapshot.Files) != 1 || snapshot.Files[0].RelativePath != "config.json" {
		t.Fatalf("files = %+v, want only the selected config.json", snapshot.Files)
	}
	if strings.Join(fixture.accessCalls, ",") != "config.json" {
		t.Fatalf("access calls = %v, want the selected file only", fixture.accessCalls)
	}
	want := sha256.Sum256(fixture.sums)
	if snapshot.SnapshotSHA256 != "sha256:"+hex.EncodeToString(want[:]) {
		t.Fatalf("snapshot digest = %s, want the published SHA256SUMS's digest", snapshot.SnapshotSHA256)
	}
}

// TestSnapshotModelRefusesASelectedFileThePublishedInventoryDoesNotName: a
// listed path the signed inventory lacks fails before any access, naming
// the path and the deploy profile's file list as the fix.
func TestSnapshotModelRefusesASelectedFileThePublishedInventoryDoesNotName(t *testing.T) {
	fixture := newSnapshotSignatureFixture()
	identity, issuer := snapshotIdentity()
	_, err := SnapshotModel(
		context.Background(), fixture.listAll, fixture.readSmall, fixture.accessFile,
		"m", &providers.Selection{Files: []string{"config.json", "missing.safetensors"}}, true, true, identity, issuer,
		func(artifact, signature []byte, id, iss string) error { return nil },
	)
	if err == nil || !strings.Contains(err.Error(), "missing.safetensors is not in the model directory m") ||
		!strings.Contains(err.Error(), "correct the deploy profile's file list") {
		t.Fatalf("error = %v, want the refusal naming the file and the fix", err)
	}
	if len(fixture.accessCalls) != 0 {
		t.Fatalf("access calls = %v, want none before the refusal", fixture.accessCalls)
	}
}

// TestSnapshotModelRequiresTheInventoryForASelectionEvenWithoutVerification:
// a selection is checked against SHA256SUMS whatever the policy says, so
// a directory without one cannot be narrowed.
func TestSnapshotModelRequiresTheInventoryForASelectionEvenWithoutVerification(t *testing.T) {
	listAll := func(ctx context.Context, repository, prefix string) (*ListAllResult, error) {
		return &ListAllResult{Objects: []ListedObject{{RelativePath: "config.json", Size: 2}}}, nil
	}
	readSmall := func(ctx context.Context, repository, relativePath string) ([]byte, error) {
		return nil, fmt.Errorf("unexpected read of %s", relativePath)
	}
	accessFile := func(ctx context.Context, repository, objectPath string) (*AccessGrant, error) {
		return nil, fmt.Errorf("unexpected access to %s", objectPath)
	}
	_, err := SnapshotModel(context.Background(), listAll, readSmall, accessFile,
		"m", &providers.Selection{Files: []string{"config.json"}}, false, false, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "model requires SHA256SUMS") {
		t.Fatalf("error = %v, want the SHA256SUMS requirement", err)
	}
}
