// The cleanup of what a model weight update leaves behind: the previous
// directory of a replaced model weight, once no running replica can still
// use it, and the blobs of the content store no model weight directory
// names any more.

package modelweights

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// cleanupInterval is how often the observation starts a cleanup: a replica
// that stops frees the previous directory it used within this time.
const cleanupInterval = time.Minute

// replacedDirectoryInUse reports whether a running replica may still use a
// replaced directory: one that uses the same model weight directory and
// resolved it before the swap, or one whose start this process cannot date.
// A use that names no directory (an adopted replica before its real spec
// arrived) may use any.
func replacedDirectoryInUse(uses []DirectoryUse, modelWeightDirectory string, replacedAt time.Time) bool {
	for _, use := range uses {
		if use.ModelWeightDirectory != "" && use.ModelWeightDirectory != modelWeightDirectory {
			continue
		}
		if use.StartedAt == nil || !use.StartedAt.After(replacedAt) {
			return true
		}
	}
	return false
}

// CleanupResult is what one cleanup pass removed and what it kept.
type CleanupResult struct {
	// RemovedDirectories are the replaced directories removed, relative to
	// the cached file set directory.
	RemovedDirectories []string
	// KeptDirectories are the replaced directories a running replica may
	// still use.
	KeptDirectories []string
	// FreedBytes is what the removed blobs held.
	FreedBytes int64
}

// CleanUp removes every replaced directory no running replica can still
// use, then every blob no model weight directory names any more. Without a
// source of directory uses (the CLI, a test without one) no replaced
// directory is removed: the node cannot tell whether a replica still uses
// it. Every failure is returned with its path; the next pass tries again.
func (r *Reconciler) CleanUp() (CleanupResult, error) {
	root := r.location.Root()
	uses, known := r.location.directoryUsers()
	var result CleanupResult
	var problems []error
	for _, provider := range Providers() {
		providerDirectory := filepath.Join(root, provider)
		entries, err := os.ReadDir(providerDirectory)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("could not read %s: %w", providerDirectory, err))
			continue
		}
		for _, entry := range entries {
			id, _, ok := parseReplacedName(entry.Name())
			if !ok || !entry.IsDir() {
				continue
			}
			relative := provider + "/" + entry.Name()
			info, err := entry.Info()
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					problems = append(problems, fmt.Errorf("could not inspect %s: %w", relative, err))
				}
				continue
			}
			if !known || replacedDirectoryInUse(uses, provider+"/"+id, info.ModTime()) {
				result.KeptDirectories = append(result.KeptDirectories, relative)
				continue
			}
			if err := os.RemoveAll(filepath.Join(providerDirectory, entry.Name())); err != nil {
				problems = append(problems, fmt.Errorf("could not remove the previous model weights %s: %w", relative, err))
				continue
			}
			result.RemovedDirectories = append(result.RemovedDirectories, relative)
		}
	}
	if blobs := newBlobStore(root); blobs != nil {
		freed, err := blobs.removeUnused()
		result.FreedBytes = freed
		if err != nil {
			problems = append(problems, err)
		}
	}
	if len(result.RemovedDirectories) > 0 || result.FreedBytes > 0 {
		r.logger.Info("removed model weights no model uses any more",
			"removed_directories", strings.Join(result.RemovedDirectories, ", "),
			"freed_blob_bytes", result.FreedBytes)
	}
	return result, errors.Join(problems...)
}

// cleanUpInBackground starts a cleanup when none runs and the last one is
// older than cleanupInterval. The observation calls it on every pass; the
// cleanup removes directory trees, which can take seconds, so it never
// runs on the observation's own goroutine. The goroutine holds
// cleanupRunning until it ends, which is what Close joins on.
func (r *Reconciler) cleanUpInBackground() {
	if !r.cleanupRunning.TryLock() {
		return
	}
	if r.cleanupClosed || r.now().Sub(r.cleanupAt) < cleanupInterval {
		r.cleanupRunning.Unlock()
		return
	}
	r.cleanupAt = r.now()
	go func() {
		defer r.cleanupRunning.Unlock()
		if _, err := r.CleanUp(); err != nil {
			r.logger.Error("could not remove model weights no model uses any more; the next pass tries again",
				"error", err.Error())
		}
	}()
}
