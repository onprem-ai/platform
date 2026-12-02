// The Sigstore re-verification of an existing destination: a destination
// that already exists is re-verified on every pull, over the destination's
// own SHA256SUMS, pinned to the job's snapshot digest, with the real
// VerifySigstoreBundle seam and a real signed bundle from the virtual
// Sigstore. A bundle on disk that is missing or does not verify is local
// damage the update repairs from the source; a source bundle that does not
// verify stops the pull with the complete reason and leaves the current
// directory as it was. No network, no real provider: the trusted root is
// injected.

package modelweights_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sigstoreroot "github.com/sigstore/sigstore-go/pkg/root"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelstorage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/opaimodels"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/opaimodels/testsigning"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
)

// fastPathIdentity is the signing policy this suite trusts.
const (
	fastPathIdentity = "release@onprem.ai"
	fastPathIssuer   = "https://accounts.google.com"
)

// verificationClient builds the provider client whose VerifySigstoreBundle
// is the seam the fast path calls, with the given trusted material
// injected — the way the composition injects nothing (production verifies
// against the OnPrem AI trusted root the release carries).
func verificationClient(t *testing.T, trustedMaterial sigstoreroot.TrustedMaterial) *opaimodels.Client {
	t.Helper()
	client, err := opaimodels.NewClient(modelstorage.NewChannel(nil, 0), opaimodels.Options{
		VerifySignatures: true,
		SigstoreIdentity: fastPathIdentity,
		SigstoreIssuer:   fastPathIssuer,
		TrustedMaterial:  trustedMaterial,
	})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	t.Cleanup(client.Close)
	return client
}

// fastPathFixture is one existing destination: the model files and the
// canonical SHA256SUMS (pinned by the job's snapshot
// digest) — everything a completed, promoted pull leaves behind except the
// Sigstore bundle, which each test signs and writes itself.
type fastPathFixture struct {
	destination    string
	files          []modelweights.File
	snapshotDigest string
	sums           []byte
}

// buildFastPathDestination writes the destination without its bundle and
// returns the fixture with the job's file rows and snapshot digest.
func buildFastPathDestination(t *testing.T) fastPathFixture {
	t.Helper()
	destination := t.TempDir()
	payload := []byte("the model weights bytes")
	configJSON := []byte(`{"model_type":"test"}`)
	configDigest := sha256.Sum256(configJSON)
	payloadDigest := sha256.Sum256(payload)
	// The canonical sums, sorted by relative path (config.json first).
	sums := fmt.Sprintf("%s  config.json\n%s  model.safetensors\n",
		hex.EncodeToString(configDigest[:]), hex.EncodeToString(payloadDigest[:]))
	sumsDigest := sha256.Sum256([]byte(sums))
	snapshotDigest := "sha256:" + hex.EncodeToString(sumsDigest[:])
	write := func(name string, content []byte) {
		if err := os.WriteFile(filepath.Join(destination, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("config.json", configJSON)
	write("model.safetensors", payload)
	write("SHA256SUMS", []byte(sums))
	configSum := hex.EncodeToString(configDigest[:])
	payloadSum := hex.EncodeToString(payloadDigest[:])
	return fastPathFixture{
		destination: destination,
		files: []modelweights.File{
			{ID: "file-config", ObjectPath: "config.json", RelativePath: "config.json",
				State: "completed", ExpectedSize: int64(len(configJSON)), SourceID: "src", ExpectedSHA256: &configSum},
			{ID: "file-payload", ObjectPath: "model.safetensors", RelativePath: "model.safetensors",
				State: "downloading", ExpectedSize: int64(len(payload)), SourceID: "src", ExpectedSHA256: &payloadSum},
		},
		snapshotDigest: snapshotDigest,
		sums:           []byte(sums),
	}
}

// writeBundle installs the destination's Sigstore bundle.
func (f fastPathFixture) writeBundle(t *testing.T, bundle []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.destination, "SHA256SUMS.sigstore.json"), bundle, 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeFastPathStore is the durable queue the fast path runs against.
type fakeFastPathStore struct {
	job           modelweights.Job
	files         []modelweights.File
	updatedFiles  []string
	markVerifying bool
}

func (s *fakeFastPathStore) Get(ctx context.Context, jobID string) (modelweights.Job, error) {
	return s.job, nil
}

func (s *fakeFastPathStore) Files(ctx context.Context, jobID string) ([]modelweights.File, error) {
	return s.files, nil
}

func (s *fakeFastPathStore) PrepareChunks(ctx context.Context, fileID, token string, size, chunkSize int64) error {
	return nil
}

func (s *fakeFastPathStore) CompletedChunks(ctx context.Context, fileID string) (map[int64]bool, error) {
	return map[int64]bool{}, nil
}

func (s *fakeFastPathStore) RecordProgress(ctx context.Context, fileID, token string, chunkIndex, completedBytes int64, bytesPerSecond *int64) error {
	return nil
}

func (s *fakeFastPathStore) RecordError(ctx context.Context, jobID, token string, fileID *string, chunkIndex *int64, errorType, message string, retryable bool, httpStatus, requestAttempt *int64, backoffSeconds *float64) error {
	return nil
}

func (s *fakeFastPathStore) ResetFile(ctx context.Context, fileID, token, errorCode, errorMessage string) error {
	return nil
}

func (s *fakeFastPathStore) UpdateFile(ctx context.Context, fileID, token string, state string, completedBytes int64, sha256 *string) error {
	s.updatedFiles = append(s.updatedFiles, fileID+":"+state)
	return nil
}

func (s *fakeFastPathStore) MarkVerifying(ctx context.Context, jobID, token string) error {
	s.markVerifying = true
	return nil
}

// runFastPathPull drives one verifying pull over the fixture through the
// real verification seam.
func runFastPathPull(t *testing.T, fixture fastPathFixture, client *opaimodels.Client,
	identity, issuer *string, snapshotDigest string) (*fakeFastPathStore, error) {
	t.Helper()
	store := &fakeFastPathStore{
		job: modelweights.Job{
			ID: "job-1", Source: modelweights.JobSource{Provider: providers.OnpremAi, Repository: "m"}, Destination: fixture.destination,
			State: "downloading", SnapshotSHA256: &snapshotDigest,
		},
		files: append([]modelweights.File(nil), fixture.files...),
	}
	err := modelweights.PullJob(
		context.Background(), nil, store, "job-1", "token", fixture.destination,
		nil, nil, true, true, identity, issuer, client.VerifySigstoreBundle,
		64*1024, 2, 8, func() bool { return false }, modelweights.PullOptions{},
	)
	return store, err
}

// tamperBundle flips one character inside the bundle's base64 signature,
// staying inside the alphabet: the bundle parses, the signature no longer
// verifies over its own envelope.
func tamperBundle(bundle []byte) []byte {
	tampered := append([]byte(nil), bundle...)
	marker := `"sig":"`
	index := strings.Index(string(tampered), marker)
	if index < 0 {
		panic("the test bundle carries no signature field")
	}
	position := index + len(marker) + 5
	if position >= len(tampered) {
		panic("the test bundle's signature is too short to tamper")
	}
	if tampered[position] == 'A' {
		tampered[position] = 'B'
	} else {
		tampered[position] = 'A'
	}
	return tampered
}

// TestPullJobFastPathReverifiesTheSignatureAndPromotes: a destination whose
// bundle verifies over its pinned sums takes the fast path — every file row
// is completed, the job moves to verifying, and the pull succeeds without
// re-downloading.
func TestPullJobFastPathReverifiesTheSignatureAndPromotes(t *testing.T) {
	signer := testsigning.New(t)
	client := verificationClient(t, signer.TrustedRoot())
	fixture := buildFastPathDestination(t)
	fixture.writeBundle(t, signer.SignedBundle(t, fastPathIdentity, fastPathIssuer, fixture.sums))
	store, err := runFastPathPull(t, fixture, client,
		ptr(fastPathIdentity), ptr(fastPathIssuer), fixture.snapshotDigest)
	if err != nil {
		t.Fatalf("PullJob() error = %v, want the fast path to promote", err)
	}
	if !store.markVerifying {
		t.Fatal("the job was not moved to verifying on the fast path")
	}
	if len(store.updatedFiles) != 1 || store.updatedFiles[0] != "file-payload:completed" {
		t.Fatalf("updated files = %v, want only the non-completed row completed", store.updatedFiles)
	}
}

// TestPullJobRepairsATamperedBundleOnDisk: a bundle on disk whose bytes
// were changed after signing is local damage (E4): the pull fetches the
// bundle again from the source, verifies it, and swaps in the repaired
// directory. Nothing is downloaded: every file verifies and is linked.
func TestPullJobRepairsATamperedBundleOnDisk(t *testing.T) {
	signer := testsigning.New(t)
	client := verificationClient(t, signer.TrustedRoot())
	fixture := buildFastPathDestination(t)
	good := signer.SignedBundle(t, fastPathIdentity, fastPathIssuer, fixture.sums)
	fixture.writeBundle(t, tamperBundle(good))
	store, err := runUpdatePull(t, fixture, client, fastPathIdentity, fastPathIssuer, fixture.snapshotDigest, good)
	if err != nil {
		t.Fatalf("PullJob() error = %v, want the bundle on disk repaired", err)
	}
	if !store.markVerifying {
		t.Fatal("the repair did not reach verifying")
	}
	onDisk, err := os.ReadFile(filepath.Join(fixture.destination, "SHA256SUMS.sigstore.json"))
	if err != nil || string(onDisk) != string(good) {
		t.Fatalf("the bundle on disk after the repair = %q (%v), want the source's bundle", onDisk, err)
	}
}

// TestPullJobStopsWhenTheSourceBundleFails: a bundle from the source that
// does not verify (tampered, or from a signer the policy does not trust)
// stops the pull with the complete reason, and the current directory is
// left exactly as it was (E3).
func TestPullJobStopsWhenTheSourceBundleFails(t *testing.T) {
	for name, sign := range map[string]func(t *testing.T, sums []byte) []byte{
		"tampered": func(t *testing.T, sums []byte) []byte {
			signer := testsigning.New(t)
			return tamperBundle(signer.SignedBundle(t, fastPathIdentity, fastPathIssuer, sums))
		},
		"untrusted signer": func(t *testing.T, sums []byte) []byte {
			return testsigning.New(t).SignedBundle(t, fastPathIdentity, fastPathIssuer, sums)
		},
	} {
		t.Run(name, func(t *testing.T) {
			trusting := testsigning.New(t)
			client := verificationClient(t, trusting.TrustedRoot())
			fixture := buildFastPathDestination(t)
			_, err := runUpdatePull(t, fixture, client, fastPathIdentity, fastPathIssuer,
				fixture.snapshotDigest, sign(t, fixture.sums))
			if err == nil || !strings.Contains(err.Error(), "model signature verification failed") {
				t.Fatalf("error = %v, want the signature-verification failure", err)
			}
			if _, err := os.Stat(filepath.Join(fixture.destination, "SHA256SUMS.sigstore.json")); !os.IsNotExist(err) {
				t.Fatalf("the current directory changed after a failed update: %v", err)
			}
			if _, err := os.Stat(filepath.Join(fixture.destination, "model.safetensors")); err != nil {
				t.Fatalf("the current directory lost a file after a failed update: %v", err)
			}
		})
	}
}

// TestPullJobFastPathMismatchCasesAreUpdates: a missing signature file and
// sums that do not digest to the job's snapshot are no longer refusals: the
// destination is an older or incomplete copy, and the pull stages the
// snapshot again, reusing every file that verifies (here: all of them, so
// nothing is downloaded and no HTTP client is needed), and swaps it into
// place with its signature. An unconfigured identity still stops the pull
// with its reason.
func TestPullJobFastPathMismatchCasesAreUpdates(t *testing.T) {
	signer := testsigning.New(t)
	client := verificationClient(t, signer.TrustedRoot())

	// A missing signature file: restaged, every file linked, the bundle
	// fetched and verified again.
	fixture := buildFastPathDestination(t)
	bundle := signer.SignedBundle(t, fastPathIdentity, fastPathIssuer, fixture.sums)
	store, err := runUpdatePull(t, fixture, client, fastPathIdentity, fastPathIssuer, fixture.snapshotDigest, bundle)
	if err != nil {
		t.Fatalf("missing-bundle pull error = %v, want the update to restore the signature", err)
	}
	if !store.markVerifying {
		t.Fatal("the update did not reach verifying")
	}
	if _, err := os.Stat(filepath.Join(fixture.destination, "SHA256SUMS.sigstore.json")); err != nil {
		t.Fatalf("the signature is not in place after the update: %v", err)
	}

	// An unconfigured identity: the snapshot cannot be verified, the pull
	// stops with the reason and the current directory stays as it was.
	fixture = buildFastPathDestination(t)
	fixture.writeBundle(t, signer.SignedBundle(t, fastPathIdentity, fastPathIssuer, fixture.sums))
	_, err = runFastPathPull(t, fixture, client, nil, nil, fixture.snapshotDigest)
	if err == nil || !strings.Contains(err.Error(), "Sigstore trusted identity is required") {
		t.Fatalf("unconfigured-identity error = %v, want the identity named", err)
	}
	if _, err := os.Stat(filepath.Join(fixture.destination, "SHA256SUMS.sigstore.json")); err != nil {
		t.Fatalf("the current directory changed after a failed update: %v", err)
	}
}

// runUpdatePull is runFastPathPull for a destination that needs staging:
// the signature is read from the source through readSmall.
func runUpdatePull(t *testing.T, fixture fastPathFixture, client *opaimodels.Client,
	identity, issuer, snapshotDigest string, bundle []byte) (*fakeFastPathStore, error) {
	t.Helper()
	store := &fakeFastPathStore{
		job: modelweights.Job{
			ID: "job-1", Source: modelweights.JobSource{Provider: providers.OnpremAi, Repository: "m"}, Destination: fixture.destination,
			State: "downloading", SnapshotSHA256: &snapshotDigest,
		},
		files: append([]modelweights.File(nil), fixture.files...),
	}
	readSmall := func(_ context.Context, _, relativePath string) ([]byte, error) {
		if relativePath == "SHA256SUMS.sigstore.json" {
			return bundle, nil
		}
		return nil, fmt.Errorf("no such file %s", relativePath)
	}
	err := modelweights.PullJob(
		context.Background(), nil, store, "job-1", "token", fixture.destination,
		nil, readSmall, true, true, &identity, &issuer, client.VerifySigstoreBundle,
		64*1024, 2, 8, func() bool { return false }, modelweights.PullOptions{},
	)
	return store, err
}

func ptr(value string) *string { return &value }
