// Removing a directory of the cached file set directory that the node does
// not track: files copied in by hand, or kept from an earlier installation.
// The control plane's prune decides which; the node checks, at the moment of
// the removal, that nothing of its own depends on the directory.

package modelweights

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// The refusal and failure codes, exactly as the contract's
// RemoveUntrackedCachedFilesetDirectoryResult names them. Contract
// vocabulary: frozen.
const (
	RemoveUntrackedInvalid        = "untracked-directory-invalid"
	RemoveUntrackedTracked        = "untracked-directory-tracked"
	RemoveUntrackedInUse          = "untracked-directory-in-use"
	RemoveUntrackedDownloadActive = "untracked-directory-download-active"
	RemoveUntrackedFailed         = "untracked-directory-removal-failed"
)

// lostAndFound is the directory a filesystem keeps at its root for fsck; a
// cached file set directory that is a mount point has one, and it is never
// the node's.
const lostAndFound = "lost+found"

// RemoveUntrackedError is a refusal or failure of RemoveUntrackedDirectory.
// Code is contract vocabulary; Message is complete and names the directory.
type RemoveUntrackedError struct {
	Code    string
	Message string
}

func (e *RemoveUntrackedError) Error() string { return e.Code + ": " + e.Message }

// RemoveUntrackedDirectory deletes one untracked directory: provider is the
// provider directory it is in, empty for one directly in the cached file set
// directory. It refuses a directory the node tracks, one a running replica
// mounts and one a download writes to; one already gone counts as removed.
// Under the reconciler's lock the directory is renamed to a hidden name,
// which the scan and every lookup skip, and it is deleted after the lock is
// released, so a slow deletion holds no observation or download. A deletion
// that fails renames what is left back, so the node reports it again.
func (r *Reconciler) RemoveUntrackedDirectory(ctx context.Context, provider, directoryName string) error {
	if err := validateUntrackedPath(provider, directoryName); err != nil {
		return err
	}
	// As the scan names it: "<provider>/<name>", or "<name>" directly in the
	// cached file set directory.
	relative := directoryName
	if provider != "" {
		relative = relativeDestination(provider, directoryName)
	}
	parent := filepath.Join(r.location.Root(), provider)
	aside := filepath.Join(parent, hiddenDirectoryPrefix+directoryName+".removing."+uuid.NewString())

	r.mu.Lock()
	moved, err := r.moveUntrackedAsideLocked(ctx, relative, filepath.Join(parent, directoryName), aside)
	r.mu.Unlock()
	if err != nil || !moved {
		return err
	}

	if removeErr := os.RemoveAll(aside); removeErr != nil {
		message := fmt.Sprintf("Could not delete %s from the cached file set directory %s: %v.",
			relative, r.location.Root(), removeErr)
		if restoreErr := os.Rename(aside, filepath.Join(parent, directoryName)); restoreErr != nil {
			message += fmt.Sprintf(" What is left stays at %s: renaming it back failed: %v.", aside, restoreErr)
		}
		r.mu.Lock()
		r.diskScanResult = nil
		r.mu.Unlock()
		return &RemoveUntrackedError{Code: RemoveUntrackedFailed, Message: message}
	}
	if _, cleanupErr := r.CleanUp(); cleanupErr != nil {
		r.logger.Error("removed an untracked directory, but the cleanup of files no model uses failed; the next pass tries again",
			"directory", relative, "error", cleanupErr.Error())
	}
	r.logger.Info("removed an untracked directory of the cached file set directory", "directory", relative)
	return nil
}

// moveUntrackedAsideLocked checks that nothing of the node's own uses the
// directory and renames it aside; false when it is gone already.
func (r *Reconciler) moveUntrackedAsideLocked(ctx context.Context, relative, directory, aside string) (bool, error) {
	records, err := r.store.ListModelWeightDirectories(ctx)
	if err != nil {
		return false, &RemoveUntrackedError{Code: RemoveUntrackedFailed,
			Message: fmt.Sprintf("Could not read which directories this node tracks, so %s was not deleted: %v.", relative, err)}
	}
	for _, record := range records {
		if relativeDestination(record.Provider, record.ModelWeightsCacheKey) == relative {
			return false, &RemoveUntrackedError{Code: RemoveUntrackedTracked,
				Message: fmt.Sprintf("%s is a cached file set this node tracks now; it is removed by taking it out of the node's desired state.", relative)}
		}
	}
	uses, known := r.location.directoryUsers()
	if !known {
		return false, &RemoveUntrackedError{Code: RemoveUntrackedInUse,
			Message: fmt.Sprintf("This node cannot tell which directories its running replicas use, so %s was not deleted.", relative)}
	}
	for _, use := range uses {
		if use.ModelWeightDirectory == "" || use.ModelWeightDirectory == relative {
			return false, &RemoveUntrackedError{Code: RemoveUntrackedInUse,
				Message: fmt.Sprintf("A replica running on this node may use %s, so it was not deleted.", relative)}
		}
	}
	if r.queue != nil {
		jobs, err := r.queue.ListByDestination(ctx, relative)
		if err != nil {
			return false, &RemoveUntrackedError{Code: RemoveUntrackedFailed,
				Message: fmt.Sprintf("Could not read the downloads into %s, so it was not deleted: %v.", relative, err)}
		}
		for _, job := range jobs {
			if !isTerminalJobState(job.State) {
				return false, &RemoveUntrackedError{Code: RemoveUntrackedDownloadActive,
					Message: fmt.Sprintf("Download %s writes into %s, so it was not deleted.", job.ID, relative)}
			}
		}
	}
	moved := true
	err = r.location.replaceDirectory(func() error {
		renameErr := os.Rename(directory, aside)
		if errors.Is(renameErr, os.ErrNotExist) {
			moved = false
			return nil
		}
		return renameErr
	})
	if err != nil {
		return false, &RemoveUntrackedError{Code: RemoveUntrackedFailed,
			Message: fmt.Sprintf("Could not move %s aside to delete it: %v.", relative, err)}
	}
	r.diskScanResult = nil
	return moved, nil
}

func validateUntrackedPath(provider, directoryName string) error {
	invalid := func(why string) error {
		return &RemoveUntrackedError{Code: RemoveUntrackedInvalid,
			Message: fmt.Sprintf("provider %q, directory %q: %s.", provider, directoryName, why)}
	}
	if provider != "" && !isKnownProvider(provider) {
		return invalid("the provider is not one this node keeps cached file sets for")
	}
	if directoryName == "" || directoryName == "." || directoryName == ".." ||
		strings.ContainsAny(directoryName, `/\`) || strings.HasPrefix(directoryName, hiddenDirectoryPrefix) {
		return invalid("the directory is not one visible path component")
	}
	if provider == "" && (isKnownProvider(directoryName) || directoryName == lostAndFound) {
		return invalid("the directory is a provider directory or the filesystem's own lost+found")
	}
	return nil
}
