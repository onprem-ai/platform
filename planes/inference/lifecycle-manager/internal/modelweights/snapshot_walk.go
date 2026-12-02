// The snapshot walk: the prefix-walking, checksum-validating, signature
// verifying model inventory creation.

package modelweights

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
)

// metadataFileNames lists the files that are inventory metadata, not model
// payloads.
var metadataFileNames = map[string]bool{
	"SHA256SUMS":               true,
	"SHA256SUMS.sigstore.json": true,
}

// SnapshotModel walks the model storage listing, validates the checksum
// inventory, verifies the Sigstore bundle over the
// checksum inventory, and creates the immutable snapshot; the error
// messages are pinned by tests.
//
// A selection (non-nil) downloads exactly its paths, none for an empty one.
// The repository's SHA256SUMS is then required, every selected path must be
// one it names, and the signature is still verified over the complete
// published inventory. The snapshot holds only the selected files, and its
// digest is the published SHA256SUMS's own, so the download keeps that file
// unchanged beside its signature. Without a selection the whole repository
// is downloaded.
func SnapshotModel(
	ctx context.Context,
	listAll func(ctx context.Context, repository, prefix string) (*ListAllResult, error),
	readSmall func(ctx context.Context, repository, relativePath string) ([]byte, error),
	accessFile func(ctx context.Context, repository, objectPath string) (*AccessGrant, error),
	repository string,
	selection *providers.Selection,
	verifyChecksums bool,
	verifySignatures bool,
	sigstoreIdentity *string,
	sigstoreIssuer *string,
	verifySignature func(artifact, signature []byte, identity, issuer string) error,
) (*SnapshotData, error) {
	// The prefix walk: breadth-first through the listing's prefixes.
	type listingResult struct {
		objects  []ListedObject
		prefixes []string
		prefix   string
	}
	var listings []listingResult
	pending := []string{""}
	visited := map[string]bool{}
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if visited[current] {
			continue
		}
		visited[current] = true
		result, err := listAll(ctx, repository, current)
		if err != nil {
			return nil, fmt.Errorf("could not list the model directory: %w", err)
		}
		listings = append(listings, listingResult{
			objects: result.Objects, prefixes: result.Prefixes, prefix: current,
		})
		for _, child := range result.Prefixes {
			if current != "" && !strings.HasPrefix(child, current) {
				return nil, fmt.Errorf("model listing returned a prefix outside the requested prefix")
			}
			pending = append(pending, child)
		}
	}

	// Collect the listed objects, separating metadata from payloads.
	listed := map[string]int64{}
	metadata := map[string]bool{}
	for _, listing := range listings {
		for _, object := range listing.objects {
			relativePath := object.RelativePath
			listingPrefix := listing.prefix
			if listingPrefix != "" && !strings.HasPrefix(relativePath, listingPrefix) {
				return nil, fmt.Errorf("model listing returned an object outside the requested prefix")
			}
			if metadataFileNames[relativePath] {
				metadata[relativePath] = true
			} else if relativePath != "" {
				if _, duplicate := listed[relativePath]; duplicate {
					return nil, fmt.Errorf("model listing contains a duplicate object")
				}
				listed[relativePath] = object.Size
			}
		}
	}

	if len(listed) == 0 && len(metadata) == 0 {
		return nil, fmt.Errorf("remote model directory does not exist or is empty: %s", repository)
	}
	readsChecksums := verifyChecksums || verifySignatures || selection != nil
	if readsChecksums && !metadata["SHA256SUMS"] {
		return nil, fmt.Errorf("model requires SHA256SUMS")
	}

	// The checksum inventory.
	var checksumBytes []byte
	checksums := map[string]*string{}
	if readsChecksums {
		var err error
		checksumBytes, err = readSmall(ctx, repository, "SHA256SUMS")
		if err != nil {
			return nil, fmt.Errorf("could not read SHA256SUMS: %w", err)
		}
		parsed, err := parseSHA256SUMS(checksumBytes)
		if err != nil {
			return nil, fmt.Errorf("could not parse SHA256SUMS: %w", err)
		}
		if len(parsed) != len(listed) {
			return nil, fmt.Errorf("SHA256SUMS inventory does not match model objects")
		}
		for path := range listed {
			if _, ok := parsed[path]; !ok {
				return nil, fmt.Errorf("SHA256SUMS inventory does not match model objects")
			}
		}
		checksums = parsed
	} else {
		for path := range listed {
			checksums[path] = nil
		}
	}

	// The signature verification: a verifying snapshot proves the provider's
	// Sigstore bundle over the checksum inventory BEFORE any per-file access
	// is requested. The trusted identity is required (the issuer is
	// optional; empty pins the identity alone), the bundle must be
	// among the listed metadata, and a bundle that fails verification fails
	// the snapshot with its complete reason.
	if verifySignatures {
		if sigstoreIdentity == nil || *sigstoreIdentity == "" {
			return nil, fmt.Errorf("Sigstore trusted identity is required") //nolint:staticcheck // Sigstore is a proper noun leading the message
		}
		if !metadata["SHA256SUMS.sigstore.json"] {
			return nil, fmt.Errorf("model signature is required")
		}
		bundle, err := readSmall(ctx, repository, "SHA256SUMS.sigstore.json")
		if err != nil {
			return nil, fmt.Errorf("could not fetch the model signature: %w", err)
		}
		if checksumBytes == nil {
			return nil, fmt.Errorf("model signature requires SHA256SUMS")
		}
		if err := verifySignature(checksumBytes, bundle, *sigstoreIdentity, issuerOrEmpty(sigstoreIssuer)); err != nil {
			return nil, fmt.Errorf("model signature verification failed: %w", err)
		}
	}

	// The file selection: every selected path must be one the published
	// inventory names; only those are downloaded.
	selected := checksums
	if selection != nil {
		selected = map[string]*string{}
		for _, relativePath := range selection.Files {
			expectedSHA, ok := checksums[relativePath]
			if !ok {
				return nil, fmt.Errorf(
					"the selected file %s is not in the model directory %s: its SHA256SUMS does not name it; "+
						"correct the deploy profile's file list", relativePath, repository)
			}
			selected[relativePath] = expectedSHA
		}
	}

	// Per-file access grants: verify size and checksum stability.
	var snapshotFiles []SnapshotFile
	for relativePath, expectedSHA := range selected {
		objectPath := relativePath
		access, err := accessFile(ctx, repository, objectPath)
		if err != nil {
			return nil, fmt.Errorf("could not access %s: %w", objectPath, err)
		}
		if listed[relativePath] != 0 && access.Size != listed[relativePath] {
			return nil, fmt.Errorf("model file size changed while snapshotting")
		}
		// The provider's checksum must match the inventory when both are known.
		if verifyChecksums && expectedSHA != nil && access.SHA256 != nil {
			supplied, _ := parseExpectedSHA256(*expectedSHA)
			current, _ := parseExpectedSHA256(*access.SHA256)
			if current != nil && supplied != nil && *current != *supplied {
				return nil, fmt.Errorf("model file checksum changed while snapshotting")
			}
		}
		snapshotFiles = append(snapshotFiles, SnapshotFile{
			ObjectPath:   objectPath,
			RelativePath: relativePath,
			Size:         access.Size,
			SourceID:     access.SourceID,
			SHA256:       expectedSHA,
		})
	}

	snapshot := NewSnapshot(repository, snapshotFiles)
	if selection != nil {
		snapshot.SnapshotSHA256 = checksumInventoryDigest(checksumBytes)
	}
	return snapshot, nil
}

// checksumInventoryDigest is the snapshot digest of a checksum inventory's
// exact bytes.
func checksumInventoryDigest(sums []byte) string {
	digest := sha256.Sum256(sums)
	return "sha256:" + hex.EncodeToString(digest[:])
}

// NewSnapshot builds the immutable snapshot over one model's files: sorted
// by relative path, with the snapshot digest and the total size. Every
// provider's snapshot is built here, so the digest a download writes as its
// SHA256SUMS is computed one way for all of them.
func NewSnapshot(repository string, files []SnapshotFile) *SnapshotData {
	files = slices.Clone(files)
	// Sort by relative path: the snapshot digest is computed over the files
	// in this order.
	slices.SortFunc(files, func(left, right SnapshotFile) int {
		return cmp.Compare(left.RelativePath, right.RelativePath)
	})

	// The snapshot digest: the canonical SHA256SUMS when all digests are
	// known; otherwise the path/size/source-id digest.
	var snapshotDigest string
	allDigestsKnown := true
	for _, file := range files {
		if file.SHA256 == nil {
			allDigestsKnown = false
			break
		}
	}
	if allDigestsKnown {
		var sums strings.Builder
		for _, file := range files {
			fmt.Fprintf(&sums, "%s  %s\n", *file.SHA256, file.RelativePath)
		}
		digest := sha256.Sum256([]byte(sums.String()))
		snapshotDigest = "sha256:" + hex.EncodeToString(digest[:])
	} else {
		var parts strings.Builder
		for _, file := range files {
			fmt.Fprintf(&parts, "%s\x00%d\x00%s\n", file.RelativePath, file.Size, file.SourceID)
		}
		digest := sha256.Sum256([]byte(parts.String()))
		snapshotDigest = "sha256:" + hex.EncodeToString(digest[:])
	}

	var totalBytes int64
	for _, file := range files {
		totalBytes += file.Size
	}

	return &SnapshotData{
		Repository:     repository,
		Files:          files,
		TotalBytes:     totalBytes,
		SnapshotSHA256: snapshotDigest,
	}
}

// ListedObject is one object in a listing result.
type ListedObject struct {
	RelativePath string
	Size         int64
}

// ListAllResult is one listing call's result.
type ListAllResult struct {
	Objects  []ListedObject
	Prefixes []string
}

// parseSHA256SUMS parses the canonical checksum inventory format, returning
// a map from relative path to the expected sha256 (as a *string, nil when
// absent).
func parseSHA256SUMS(data []byte) (map[string]*string, error) {
	result := map[string]*string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Format: "<digest>  <path>" (two spaces).
		parts := strings.SplitN(line, "  ", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid SHA256SUMS line: %q", line)
		}
		digest := strings.TrimSpace(parts[0])
		path := strings.TrimSpace(parts[1])
		if path == "" {
			return nil, fmt.Errorf("invalid SHA256SUMS line: %q", line)
		}
		digestPtr := digest
		result[path] = &digestPtr
	}
	return result, nil
}

// issuerOrEmpty is the signing policy's issuer as the verifier takes it:
// empty when the policy names none, which pins the identity alone.
func issuerOrEmpty(issuer *string) string {
	if issuer == nil {
		return ""
	}
	return *issuer
}
