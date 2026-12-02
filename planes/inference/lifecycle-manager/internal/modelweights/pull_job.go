// The staging and atomic promotion of one model weight download: a hidden
// staging directory, a symlink-safe walk, files the node already holds
// linked instead of downloaded, per-file resumable downloads through the
// durable queue, SHA256SUMS and Sigstore verification, and the swap into
// place (snapshot_update.go).

package modelweights

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The modes of what the node writes into a cached file set: the service
// account's, readable by the reader group, nothing for others. The cached file
// set directory is setgid with the reader group (directory-preparation), so
// every directory and file created below it carries that group; the node's
// containers get the group and read the files whatever user their image runs
// as, and no other user of the machine reads them (model weights can be
// licensed or private).
const (
	cachedFileSetDirectoryMode os.FileMode = 0o750
	cachedFileSetFileMode      os.FileMode = 0o640
)

// restrictDirectory brings a directory the node created to
// cachedFileSetDirectoryMode when the umask left it otherwise, and leaves one
// that has it alone. Leaving it alone is what keeps the setgid bit the
// cached file set directory hands down: the kernel clears setgid on a chmod by
// an account that is not a member of the directory's group, which the service
// account is not, and a directory without it would give what is written below
// it the service account's own group, unreadable to the containers.
func restrictDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm() == cachedFileSetDirectoryMode {
		return nil
	}
	return os.Chmod(path, cachedFileSetDirectoryMode|info.Mode()&os.ModeSetgid)
}

// secureParent creates the parent directories for one file inside the
// staging directory, refusing symlinks at every step.
func secureParent(root, relativePath string) (string, error) {
	current := root
	parent := filepath.Dir(relativePath)
	if parent != "." {
		for _, part := range strings.Split(parent, "/") {
			current = filepath.Join(current, part)
			if info, err := os.Lstat(current); err == nil && info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("staging path must not contain symbolic links")
			}
			if err := os.MkdirAll(current, cachedFileSetDirectoryMode); err != nil {
				return "", fmt.Errorf("could not create the staging directory %s: %w", current, err)
			}
			if err := restrictDirectory(current); err != nil {
				return "", fmt.Errorf("could not set the mode of the staging directory %s: %w", current, err)
			}
		}
	}
	return filepath.Join(root, relativePath), nil
}

// stagingDirectory is where one download job stages its files beside its
// destination: the hidden .<name>.<job_id>.partial, the one place the name is
// built, so the download and the removal that cleans up after it agree.
func stagingDirectory(destination, jobID string) string {
	return filepath.Join(filepath.Dir(destination),
		fmt.Sprintf(".%s.%s.partial", filepath.Base(destination), jobID))
}

// prepareStaging creates the hidden staging directory
// .<name>.<job_id>.partial with mode 0750 (cachedFileSetDirectoryMode): it
// becomes the cached file set's directory at the swap, as it is.
func prepareStaging(destination, jobID string) (string, error) {
	staging := stagingDirectory(destination, jobID)
	if info, err := os.Lstat(staging); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("staging path must not be a symbolic link")
	}
	if err := os.MkdirAll(staging, cachedFileSetDirectoryMode); err != nil {
		return "", fmt.Errorf("could not create the staging directory at %s: %w", staging, err)
	}
	if err := restrictDirectory(staging); err != nil {
		return "", fmt.Errorf("could not set the mode of the staging directory at %s: %w", staging, err)
	}
	return staging, nil
}

// writeBytes writes one file's bytes atomically: O_WRONLY|O_CREAT|O_TRUNC,
// 0640 (cachedFileSetFileMode), write, flush, fsync.
func writeBytes(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, cachedFileSetFileMode) //nolint:gosec // path is a staging-tree path the pull job constructed, not operator input
	if err != nil {
		return fmt.Errorf("could not create %s: %w", path, err)
	}
	// Nothing actionable remains: the file was fsynced above; a close
	// failure has no operator consequence after a successful sync.
	defer func() { _ = file.Close() }()
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("could not flush %s: %w", path, err)
	}
	return nil
}

// fileSHA256 hashes one file in 8 MiB blocks.
func fileSHA256(path string) (string, error) {
	file, err := os.Open(path) //nolint:gosec // path is a staging-tree or destination path the pull job constructed, not operator input
	if err != nil {
		return "", err
	}
	// Nothing actionable remains: a read-only handle's close failure has no
	// operator consequence.
	defer func() { _ = file.Close() }()
	digest := sha256.New()
	buffer := make([]byte, 8*1024*1024)
	for {
		read, err := file.Read(buffer)
		if read > 0 {
			digest.Write(buffer[:read])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// candidateMatches checks whether a staging candidate for one file can be
// reused: exists and size matches, or with checksum verification, the full
// sha256 matches.
func candidateMatches(path string, expectedSize int64, expectedSHA256 *string, verifyChecksum bool) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if info.Size() != expectedSize {
		return false
	}
	if !verifyChecksum || expectedSHA256 == nil {
		return true
	}
	digest, err := fileSHA256(path)
	if err != nil {
		return false
	}
	return digest == *expectedSHA256
}

// PullOptions is where one pull's model weights live beyond its
// destination: the Location whose replica starts the swap waits for, and
// the content store of the cached file set directory. The zero value pulls
// without either (tests of the transfer alone): the swap then runs without
// waiting, and no file is reused from or added to a store.
type PullOptions struct {
	Location *Location
	Blobs    *blobStore
}

// PullJob downloads one model weight through the durable queue and publishes
// it atomically.
//
// A destination that already holds exactly the snapshot (its SHA256SUMS is
// the job's, every file verifies, its signature verifies) completes at once.
// Anything else is staged: every file the node already holds with the
// expected SHA-256 (in the content store or in the current directory, under
// any path) is linked into the staged directory, only the rest is
// downloaded, and the complete, verified staged directory replaces the
// current one with swapIntoPlace. A file of the current directory that does
// not match its checksum is never used, never a reason to stop: it is
// downloaded again. The current directory serves until the swap.
func PullJob(
	ctx context.Context,
	client *http.Client,
	store storeOperations,
	jobID string,
	claimToken string,
	destination string,
	fetchAccess func(ctx context.Context, repository, objectPath string) (*AccessGrant, error),
	readSmall func(ctx context.Context, repository, relativePath string) ([]byte, error),
	verifyChecksums bool,
	verifySignatures bool,
	sigstoreIdentity *string,
	sigstoreIssuer *string,
	verifySignature func(artifact, signature []byte, identity, issuer string) error,
	chunkSize int64,
	workers int,
	requestRetries int,
	shouldCancel func() bool,
	options PullOptions,
) error {
	job, err := store.Get(ctx, jobID)
	if err != nil {
		return fmt.Errorf("could not read the download job: %w", err)
	}
	files, err := store.Files(ctx, jobID)
	if err != nil {
		return fmt.Errorf("could not read the download job's files: %w", err)
	}
	// A snapshot of no files is the snapshot of an explicitly empty file
	// selection: it completes as an empty directory, the meaning the format
	// gives `files: []`. Only a job with no snapshot at all is refused.
	if job.SnapshotSHA256 == nil || *job.SnapshotSHA256 == "" {
		return fmt.Errorf("job has no immutable model snapshot")
	}

	// The destination already holds exactly this snapshot: nothing to
	// download. Anything short of an exact match (another snapshot, a
	// damaged or incomplete file, a directory placed by hand) is not an
	// error: it is the update below, which reuses every verified file.
	if info, err := os.Stat(destination); err == nil && info.IsDir() {
		if _, statErr := os.Lstat(filepath.Join(destination, "SHA256SUMS")); statErr == nil {
			err := completedDestinationMatches(destination, job, files, verifyChecksums,
				verifySignatures, sigstoreIdentity, sigstoreIssuer, verifySignature)
			if err == nil {
				if err := addDirectoryToStore(options.Blobs, destination, files); err != nil {
					return err
				}
				return markDestinationCompleted(ctx, store, jobID, claimToken, files)
			}
			// A bundle that exists and fails verification, unreadable
			// metadata, a filesystem failure: these carry their own reason
			// and stop the pull. Only an ordinary difference is an update.
			var mismatch *destinationMismatch
			if !errors.As(err, &mismatch) {
				return err
			}
		}
	}

	// Staging.
	staging, err := prepareStaging(destination, jobID)
	if err != nil {
		return err
	}
	reuse, err := newFileReuse(destination, options.Blobs)
	if err != nil {
		return err
	}
	// verified names the staged files whose content this pull has already
	// hashed (linked from a place it had just hashed, or a staged file it
	// checked on resume); every other staged file is hashed before the swap.
	verified := map[string]bool{}

	// The first pass places every file the node already holds: a staged
	// file that is complete stays, a file held elsewhere is linked (or
	// copied). What is left is what the update downloads, so the progress
	// and the space check below count it alone.
	var pending []File
	for _, file := range files {
		if shouldCancel() || ctx.Err() != nil {
			return fmt.Errorf("download cancelled")
		}

		// A completed file whose staging candidate is reusable: skip.
		candidate := filepath.Join(staging, file.RelativePath)
		if file.State == "completed" {
			if candidateMatches(candidate, file.ExpectedSize, file.ExpectedSHA256, verifyChecksums) {
				verified[file.RelativePath] = verifyChecksums && file.ExpectedSHA256 != nil
				if verified[file.RelativePath] {
					reuse.recordStaged(file, candidate)
				}
				continue
			}
			// Not reusable: reset and fill again.
			if err := store.ResetFile(ctx, file.ID, claimToken,
				"staging_mismatch", "the staged file does not match the snapshot's size or checksum"); err != nil {
				return fmt.Errorf("download lease was lost: %w", err)
			}
		}

		// Create the parent directories, refusing symlinks.
		target, err := secureParent(staging, file.RelativePath)
		if err != nil {
			return err
		}
		if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("staging file must not be a symbolic link")
		}

		source, err := reuse.sourceFor(file)
		if err != nil {
			return err
		}
		if source == "" {
			pending = append(pending, file)
			continue
		}
		wasLinked, err := linkOrCopy(source, target)
		if err != nil {
			return err
		}
		verified[file.RelativePath] = wasLinked
		if wasLinked {
			reuse.recordStaged(file, target)
		}
		if err := store.UpdateFile(ctx, file.ID, claimToken, "completed", file.ExpectedSize, file.ExpectedSHA256); err != nil {
			return fmt.Errorf("download lease was lost: %w", err)
		}
	}

	// The space the downloads need, after the node removed what no model
	// uses any more. A shortfall waits with the amount and retries on its
	// own; the current directory keeps serving.
	if err := ensureSpaceFor(options.Location, staging, pending); err != nil {
		return err
	}

	// The second pass downloads what no place held. A file whose content
	// an earlier file of this pass already downloaded is linked to it.
	for pendingIndex, file := range pending {
		if shouldCancel() || ctx.Err() != nil {
			return fmt.Errorf("download cancelled")
		}
		target := filepath.Join(staging, file.RelativePath)
		if file.ExpectedSHA256 != nil {
			if staged, ok := reuse.staged[*file.ExpectedSHA256]; ok {
				wasLinked, err := linkOrCopy(staged, target)
				if err != nil {
					return err
				}
				verified[file.RelativePath] = wasLinked
				if err := store.UpdateFile(ctx, file.ID, claimToken, "completed", file.ExpectedSize, file.ExpectedSHA256); err != nil {
					return fmt.Errorf("download lease was lost: %w", err)
				}
				continue
			}
		}

		// Prepare the chunk ranges.
		if err := store.PrepareChunks(ctx, file.ID, claimToken, file.ExpectedSize, chunkSize); err != nil {
			return fmt.Errorf("could not prepare the chunks for %s: %w", file.RelativePath, err)
		}
		completedChunks, err := store.CompletedChunks(ctx, file.ID)
		if err != nil {
			return fmt.Errorf("could not read the completed chunks for %s: %w", file.RelativePath, err)
		}

		// A partial file is written in place; it must never be a second
		// name of a file the node holds elsewhere (a reused file whose row
		// was reset), or the download would write into that file.
		if info, statErr := os.Lstat(target); statErr == nil && linkCount(info) > 1 {
			if err := os.Remove(target); err != nil {
				return fmt.Errorf("could not replace the staged file %s: %w", target, err)
			}
		}

		// If chunks are persisted but the partial file doesn't match: reset.
		if len(completedChunks) > 0 {
			info, statErr := os.Stat(target)
			if statErr != nil || info.Size() != file.ExpectedSize {
				if err := store.ResetFile(ctx, file.ID, claimToken,
					"staging_mismatch", "the staged file does not match its persisted chunks"); err != nil {
					return fmt.Errorf("download lease was lost: %w", err)
				}
				completedChunks = map[int64]bool{}
			}
		}

		// The access provider for this file.
		provider := newAccessProvider(func(ctx context.Context) (*AccessGrant, error) {
			return fetchAccess(ctx, job.Source.Repository, file.ObjectPath)
		})

		// Download.
		digest, err := downloadFile(
			ctx, client, provider, target,
			file.SourceID, file.ExpectedSize, file.ExpectedSHA256,
			completedChunks,
			func(chunkIndex int64, completedBytes int64, rate int64) {
				_ = store.RecordProgress(ctx, file.ID, claimToken, chunkIndex, completedBytes, &rate)
			},
			chunkSize, workers, requestRetries, shouldCancel,
			func(chunkIndex int64, attempt int, err error, retryable bool, httpStatus int, backoff float64) {
				var statusPtr *int64
				if httpStatus > 0 {
					s := int64(httpStatus)
					statusPtr = &s
				}
				_ = store.RecordError(ctx, jobID, claimToken, &file.ID, &chunkIndex,
					"DownloadError", err.Error(), retryable, statusPtr, nil, &backoff)
			},
		)
		if err != nil {
			// A checksum mismatch resets the file and propagates: the
			// failure class is the error's own flag, never its wording —
			// matching the message once made the reset hinge on prose any
			// refactor could reword.
			var transferErr *transferError
			if errors.As(err, &transferErr) && transferErr.ResetFile {
				_ = store.ResetFile(ctx, file.ID, claimToken,
					"checksum_mismatch", "Final SHA-256 verification failed")
			}
			return withDiskSpaceEvidence(fmt.Errorf("could not download %s: %w", file.RelativePath, err), staging, pending[pendingIndex:])
		}

		// Post-hash verification.
		if verifyChecksums && file.ExpectedSHA256 != nil {
			if digest != *file.ExpectedSHA256 {
				_ = store.ResetFile(ctx, file.ID, claimToken,
					"checksum_mismatch", "Final SHA-256 verification failed")
				return fmt.Errorf("final SHA-256 verification failed for %s", file.RelativePath)
			}
		}

		// Mark the file completed.
		if err := store.UpdateFile(ctx, file.ID, claimToken, "completed", file.ExpectedSize, &digest); err != nil {
			return fmt.Errorf("download lease was lost: %w", err)
		}
		if verifyChecksums && file.ExpectedSHA256 != nil {
			verified[file.RelativePath] = true
			reuse.recordStaged(file, target)
		}
	}

	// Files the node held that did not match their checksum were repaired
	// by downloading them again; the job's history says so.
	if len(reuse.repaired) > 0 {
		if err := store.RecordError(ctx, jobID, claimToken, nil, nil, "LocalFileRepaired",
			repairedMessage(reuse.repaired), false, nil, nil, nil); err != nil {
			return fmt.Errorf("could not record the repaired files in the download's history: %w", err)
		}
	}

	// Mark the job verifying (the guard requires full byte and file progress).
	if err := store.MarkVerifying(ctx, jobID, claimToken); err != nil {
		return fmt.Errorf("download lease was lost: %w", err)
	}

	// Every staged file is verified, whatever filled it: a downloaded or
	// copied file is hashed here; a linked one was hashed at its source by
	// this pull.
	if err := verifyStagedFiles(staging, files, verified); err != nil {
		return err
	}

	// The verified files join the content store before SHA256SUMS is
	// written: a new name changes a file's status time, and SHA256SUMS
	// must be the last thing that changed in a verified directory.
	if err := addDirectoryToStore(options.Blobs, staging, files); err != nil {
		return err
	}

	// SHA256SUMS: when checksums or signatures are verified, and always for
	// a file selection, whose directory keeps the published inventory.
	if _, selected := job.Source.SelectedFiles(); verifyChecksums || verifySignatures || (selected && !job.Source.IsHuggingFace()) {
		if err := writeChecksumInventory(ctx, staging, job, files, readSmall); err != nil {
			return err
		}
	}

	// Sigstore verification.
	if verifySignatures {
		if sigstoreIdentity == nil || *sigstoreIdentity == "" {
			return fmt.Errorf("Sigstore trusted identity is required") //nolint:staticcheck // Sigstore is a proper noun leading the message
		}
		signature, err := readSmall(ctx, job.Source.Repository, "SHA256SUMS.sigstore.json")
		if err != nil {
			return fmt.Errorf("could not fetch the model signature: %w", err)
		}
		sums, err := os.ReadFile(filepath.Join(staging, "SHA256SUMS")) //nolint:gosec // staging is the pull job's hidden staging directory, not operator input
		if err != nil {
			return fmt.Errorf("could not read the staged SHA256SUMS: %w", err)
		}
		if err := verifySignature(sums, signature, *sigstoreIdentity, issuerOrEmpty(sigstoreIssuer)); err != nil {
			return fmt.Errorf("model signature verification failed: %w", err)
		}
		if err := writeBytes(filepath.Join(staging, "SHA256SUMS.sigstore.json"), signature); err != nil {
			return err
		}
	}

	// Final cancel check, then the swap.
	if shouldCancel() || ctx.Err() != nil {
		return fmt.Errorf("download cancelled")
	}
	return swapIntoPlace(options.Location, staging, destination, replacedDirectory(destination, jobID))
}

// verifyStagedFiles hashes every staged file against its expected SHA-256,
// except a file whose content this pull already hashed (verified). A file
// that does not match is removed, and the pull fails with the file named and
// retries on its own, downloading it.
func verifyStagedFiles(staging string, files []File, verified map[string]bool) error {
	for _, file := range files {
		if file.ExpectedSHA256 == nil {
			continue
		}
		path := filepath.Join(staging, file.RelativePath)
		if verified[file.RelativePath] {
			continue
		}
		digest, err := fileSHA256(path)
		if err != nil {
			return &transferError{Message: fmt.Sprintf("could not verify the staged file %s: %v", file.RelativePath, err), Retryable: true}
		}
		if digest == *file.ExpectedSHA256 {
			continue
		}
		return &transferError{
			Message: fmt.Sprintf("the file %s the node already held did not match its checksum when it was checked again "+
				"(SHA-256 %s, expected %s); the node downloads it again%s",
				file.RelativePath, digest, *file.ExpectedSHA256, joinedDetail(os.Remove(path))),
			Retryable: true,
		}
	}
	return nil
}

// joinedDetail is a trailing clause for a cleanup failure inside a message,
// empty when there was none.
func joinedDetail(err error) string {
	if err == nil {
		return ""
	}
	return " (cleanup: " + err.Error() + ")"
}

// addDirectoryToStore adds every verified file of a model weight directory
// to the content store. It runs after the directory was verified (the swap,
// or the exact match), so nothing unverified enters the store. A filesystem
// without hard links adds nothing and is not an error. Any other failure is
// returned: the model weights are in place and serve, and the pull retries
// on its own with the reason.
func addDirectoryToStore(blobs *blobStore, directory string, files []File) error {
	if blobs == nil {
		return nil
	}
	for _, file := range files {
		if file.ExpectedSHA256 == nil {
			continue
		}
		linked, err := blobs.add(filepath.Join(directory, file.RelativePath), *file.ExpectedSHA256)
		if err != nil {
			return &transferError{Message: fmt.Sprintf(
				"the model weights at %s are in place, but %v", directory, err), Retryable: true}
		}
		if !linked {
			return nil
		}
	}
	return nil
}

// markDestinationCompleted is the fast path's bookkeeping for a destination
// that already holds the snapshot: every non-completed file row completed,
// then verifying, then the caller finishes.
func markDestinationCompleted(ctx context.Context, store storeOperations, jobID, claimToken string, files []File) error {
	for _, file := range files {
		if file.State != "completed" {
			if err := store.UpdateFile(ctx, file.ID, claimToken, "completed", file.ExpectedSize, file.ExpectedSHA256); err != nil {
				return fmt.Errorf("download lease was lost: %w", err)
			}
		}
	}
	if err := store.MarkVerifying(ctx, jobID, claimToken); err != nil {
		return fmt.Errorf("download lease was lost: %w", err)
	}
	return nil
}

// destinationMismatch is the exact-match check's verdict that the
// destination differs from the snapshot: the caller updates it. The detail
// names the first difference.
type destinationMismatch struct {
	detail string
}

func (e *destinationMismatch) Error() string { return e.detail }

func mismatchf(format string, args ...any) error {
	return &destinationMismatch{detail: fmt.Sprintf(format, args...)}
}

// completedDestinationMatches checks whether an existing destination is
// exactly the model snapshot: the SHA256SUMS pinned to the job's snapshot
// digest, the Sigstore bundle re-verified over those sums, the exact file
// set, and every file's checksum. A *destinationMismatch names the first
// difference, and the caller answers it with an update; any other error
// (an unreadable file, a missing identity) stops the pull with its reason.
func completedDestinationMatches(
	destination string,
	job Job,
	files []File,
	verifyChecksums bool,
	verifySignatures bool,
	sigstoreIdentity *string,
	sigstoreIssuer *string,
	verifySignature func(artifact, signature []byte, identity, issuer string) error,
) error {
	// The file set must match exactly.
	expectedPaths := map[string]bool{
		"SHA256SUMS": true,
	}
	for _, file := range files {
		expectedPaths[file.RelativePath] = true
	}

	// The destination's SHA256SUMS is pinned to the job's snapshot digest:
	// a directory of another snapshot is an update, whatever its files.
	sums, err := os.ReadFile(filepath.Join(destination, "SHA256SUMS")) //nolint:gosec // the destination the pull job was sent to, not operator input
	if err != nil {
		return mismatchf("the existing SHA256SUMS cannot be read (%v)", err)
	}
	if job.SnapshotSHA256 == nil {
		return mismatchf("the job has no immutable model snapshot digest")
	}
	sumsDigest := sha256.Sum256(sums)
	sumsPinned := "sha256:"+hex.EncodeToString(sumsDigest[:]) == *job.SnapshotSHA256

	// The signature re-verification: every pull whose destination already
	// exists re-verifies the Sigstore bundle over the destination's own
	// SHA256SUMS, pinned to the job's snapshot digest above, so the bundle
	// is verified over exactly the inventory the job's immutable snapshot
	// pinned. A missing bundle or sums that digest elsewhere is an update;
	// an unconfigured identity stops the pull with its reason.
	if verifySignatures {
		if !sumsPinned {
			return mismatchf("the existing SHA256SUMS does not match the model snapshot")
		}
		if sigstoreIdentity == nil || *sigstoreIdentity == "" {
			return fmt.Errorf("Sigstore trusted identity is required") //nolint:staticcheck // Sigstore is a proper noun leading the message
		}
		signaturePath := filepath.Join(destination, "SHA256SUMS.sigstore.json")
		info, err := os.Stat(signaturePath)
		if err != nil || !info.Mode().IsRegular() {
			return mismatchf("the model signature file SHA256SUMS.sigstore.json is missing from the existing destination")
		}
		signature, err := os.ReadFile(signaturePath) //nolint:gosec // the destination the pull job was sent to, not operator input
		if err != nil {
			return fmt.Errorf("could not read the existing destination's model signature: %w", err)
		}
		// A local bundle that no longer verifies (damaged on disk, or
		// signed under a trust root this node no longer trusts) is local
		// state, not the source: the update fetches the bundle again and
		// verifies it, and only a source bundle that fails stops the pull.
		if err := verifySignature(sums, signature, *sigstoreIdentity, issuerOrEmpty(sigstoreIssuer)); err != nil {
			return mismatchf("the model signature on disk does not verify (%v)", err)
		}
		expectedPaths["SHA256SUMS.sigstore.json"] = true
	}

	actualPaths := map[string]bool{}
	err = filepath.Walk(destination, func(path string, info os.FileInfo, err error) error {
		// A walk error skips that entry: returning it would abort the walk
		// and fail the whole match, while a missing entry only fails the
		// file-set comparison below.
		if err == nil && !info.IsDir() {
			relative, _ := filepath.Rel(destination, path)
			actualPaths[filepath.ToSlash(relative)] = true
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("could not walk the existing destination: %w", err)
	}
	if len(actualPaths) != len(expectedPaths) {
		return mismatchf("file set mismatch: %d files on disk, %d expected", len(actualPaths), len(expectedPaths))
	}
	for path := range expectedPaths {
		if !actualPaths[path] {
			return mismatchf("missing file %s in the existing destination", path)
		}
	}

	// Every file's checksum must match. When the directory's SHA256SUMS is
	// this snapshot's, a file whose status has not changed since it was
	// written (its ctime is not later) is the file the pull verified:
	// SHA256SUMS is written after every file is in place and verified, and
	// any later write, truncate or new name moves the file's ctime past it.
	// Such a file is not read again, so the check of an unchanged snapshot
	// costs a stat per file, the way git and rsync skip unchanged files.
	// Any other file is hashed.
	if verifyChecksums {
		var verifiedAt time.Time
		if info, err := os.Lstat(filepath.Join(destination, "SHA256SUMS")); err == nil && sumsPinned {
			verifiedAt = statusChangedAt(info)
		}
		for _, file := range files {
			if file.ExpectedSHA256 == nil {
				return mismatchf("the snapshot lacks a checksum for %s", file.RelativePath)
			}
			path := filepath.Join(destination, file.RelativePath)
			info, err := os.Lstat(path)
			if err != nil {
				return mismatchf("%s cannot be read in the existing destination (%v)", file.RelativePath, err)
			}
			if !info.Mode().IsRegular() || info.Size() != file.ExpectedSize {
				return mismatchf("%s has %d bytes, the snapshot has %d", file.RelativePath, info.Size(), file.ExpectedSize)
			}
			if !verifiedAt.IsZero() && !statusChangedAt(info).After(verifiedAt) {
				continue
			}
			digest, err := fileSHA256(path)
			if err != nil {
				return fmt.Errorf("could not hash %s: %w", file.RelativePath, err)
			}
			if digest != *file.ExpectedSHA256 {
				return mismatchf("checksum mismatch for %s", file.RelativePath)
			}
		}
	}
	return nil
}

// writeChecksumInventory writes the directory's SHA256SUMS. A whole
// directory gets the inventory rendered from its files. A file selection
// gets the model directory's published SHA256SUMS byte for byte, so its
// signature still verifies: it names more files than the directory holds,
// and the snapshot pinned its exact bytes by digest.
func writeChecksumInventory(
	ctx context.Context,
	directory string,
	job Job,
	files []File,
	readSmall func(ctx context.Context, repository, relativePath string) ([]byte, error),
) error {
	if _, selected := job.Source.SelectedFiles(); !selected || job.Source.IsHuggingFace() {
		return writeSHA256SUMS(directory, files, *job.SnapshotSHA256)
	}
	if readSmall == nil {
		return fmt.Errorf("the download of %s selects files of a model directory, but no reader for its SHA256SUMS was given; "+
			"this is a defect in the node's software", job.Source.Repository)
	}
	sums, err := readSmall(ctx, job.Source.Repository, "SHA256SUMS")
	if err != nil {
		return fmt.Errorf("could not read SHA256SUMS: %w", err)
	}
	if checksumInventoryDigest(sums) != *job.SnapshotSHA256 {
		return fmt.Errorf("the model directory's SHA256SUMS changed since the download started")
	}
	published, err := parseSHA256SUMS(sums)
	if err != nil {
		return fmt.Errorf("could not parse SHA256SUMS: %w", err)
	}
	for _, file := range files {
		expected, ok := published[file.RelativePath]
		if !ok || file.ExpectedSHA256 == nil || *expected != *file.ExpectedSHA256 {
			return fmt.Errorf("persisted model snapshot is inconsistent")
		}
	}
	return writeBytes(filepath.Join(directory, "SHA256SUMS"), sums)
}

// writeSHA256SUMS renders and writes the canonical checksum inventory,
// verifying it against the job's snapshot digest.
func writeSHA256SUMS(staging string, files []File, snapshotSHA256 string) error {
	var builder strings.Builder
	for _, file := range files {
		if file.ExpectedSHA256 == nil {
			return fmt.Errorf("persisted model snapshot lacks checksums")
		}
		fmt.Fprintf(&builder, "%s  %s\n", *file.ExpectedSHA256, file.RelativePath)
	}
	sums := builder.String()
	digest := sha256.Sum256([]byte(sums))
	if "sha256:"+hex.EncodeToString(digest[:]) != snapshotSHA256 {
		return fmt.Errorf("persisted model snapshot is inconsistent")
	}
	return writeBytes(filepath.Join(staging, "SHA256SUMS"), []byte(sums))
}

// storeOperations is the queue interface PullJob consumes.
type storeOperations interface {
	Get(ctx context.Context, jobID string) (Job, error)
	Files(ctx context.Context, jobID string) ([]File, error)
	PrepareChunks(ctx context.Context, fileID, token string, size, chunkSize int64) error
	CompletedChunks(ctx context.Context, fileID string) (map[int64]bool, error)
	RecordProgress(ctx context.Context, fileID, token string, chunkIndex, completedBytes int64, bytesPerSecond *int64) error
	RecordError(ctx context.Context, jobID, token string, fileID *string, chunkIndex *int64, errorType, message string, retryable bool, httpStatus, requestAttempt *int64, backoffSeconds *float64) error
	ResetFile(ctx context.Context, fileID, token, errorCode, errorMessage string) error
	UpdateFile(ctx context.Context, fileID, token string, state string, completedBytes int64, sha256 *string) error
	MarkVerifying(ctx context.Context, jobID, token string) error
}
