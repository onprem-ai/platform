// The update of a model weight directory to a new snapshot: the files the
// node already holds are reused, only new or changed files are downloaded,
// and the verified new directory replaces the current one in one swap.
//
// A model weight directory `<provider>/<model weights cache key>` is always a plain
// directory of ordinary files, the path every replica mount names. An update
// builds the new snapshot in the job's hidden staging directory beside it
// (`.<id>.<job id>.partial`), filling each file from the first place that
// holds its SHA-256 (the content store `.blobs`, then the current directory),
// downloading only what no place holds, and verifying everything. The swap
// then moves the previous directory to `.<id>.replaced.<job id>` in the same
// provider directory and the verified new snapshot to the path. A running container keeps the directory it
// mounted (a bind mount holds the directory, not the path), so the previous
// directory stays until no running replica started before the swap; it is
// then removed.
//
// Hard links make a reused file cost nothing: the staged file and the file
// it came from are the same file on disk. On a filesystem without hard
// links, a reused file is copied (the content store is not used there).

package modelweights

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// replacedDirectoryMarker is the infix of a replaced directory's name:
// `.<model weights cache key>.replaced.<job id>` in the same provider directory.
const replacedDirectoryMarker = ".replaced."

// replacedDirectory is where a swap moves the previous directory of one
// destination: hidden, beside the destination, named by the job that
// replaced it.
func replacedDirectory(destination, jobID string) string {
	return filepath.Join(filepath.Dir(destination),
		"."+filepath.Base(destination)+replacedDirectoryMarker+jobID)
}

// fileReuse is what the update knows about the files the node holds for
// one destination: every regular file of the current directory by its
// relative path, and the content store. A candidate is hashed before it is
// used, once per pull; one that does not match its expected SHA-256 is
// never used (a damaged blob is removed from the store) and its file is
// downloaded instead.
type fileReuse struct {
	current  string
	present  map[string]os.FileInfo
	blobs    *blobStore
	hashed   map[string]string // absolute path -> SHA-256, hashed once per pull
	repaired []string          // files that did not match their checksum
	// staged maps a digest to a staged file this pull already holds with
	// it, so two files of one content in one snapshot are one file.
	staged map[string]string
}

// newFileReuse indexes the current directory of one destination. A
// destination that is not a directory has nothing to reuse.
func newFileReuse(current string, blobs *blobStore) (*fileReuse, error) {
	reuse := &fileReuse{current: current, present: map[string]os.FileInfo{}, blobs: blobs,
		hashed: map[string]string{}, staged: map[string]string{}}
	info, err := os.Lstat(current)
	if errors.Is(err, os.ErrNotExist) {
		return reuse, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not inspect the current model weight directory %s: %w", current, err)
	}
	if !info.IsDir() {
		return reuse, nil
	}
	err = filepath.WalkDir(current, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(current, path)
		if err != nil {
			return err
		}
		reuse.present[filepath.ToSlash(relative)] = info
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("could not read the current model weight directory %s: %w", current, err)
	}
	return reuse, nil
}

// sourceFor finds a place holding one file's content, verified by its
// SHA-256: the content store's blob of the digest, then the same path in
// the current directory, then any other file of the current directory of
// the same size (a rename). "" when no place holds it.
func (r *fileReuse) sourceFor(file File) (string, error) {
	if file.ExpectedSHA256 == nil {
		return "", nil
	}
	expected := *file.ExpectedSHA256
	var candidates []string
	if staged, ok := r.staged[expected]; ok {
		candidates = append(candidates, staged)
	}
	if r.blobs != nil {
		if path, ok := r.blobs.lookup(expected, file.ExpectedSize); ok {
			candidates = append(candidates, path)
		}
	}
	if info, ok := r.present[file.RelativePath]; ok && info.Size() == file.ExpectedSize {
		candidates = append(candidates, filepath.Join(r.current, filepath.FromSlash(file.RelativePath)))
	}
	for relative, info := range r.present {
		if relative != file.RelativePath && info.Size() == file.ExpectedSize {
			candidates = append(candidates, filepath.Join(r.current, filepath.FromSlash(relative)))
		}
	}
	for _, path := range candidates {
		digest, known := r.hashed[path]
		if !known {
			computed, err := fileSHA256(path)
			if err != nil {
				return "", fmt.Errorf("could not read %s, which the node holds for %s: %w", path, file.RelativePath, err)
			}
			digest = computed
			r.hashed[path] = digest
		}
		if digest == expected {
			return path, nil
		}
		// The store's blob, or the file at the same path, holds other
		// content than its name or the snapshot says: local damage. It is
		// never used; the file comes from the next place or the source.
		if r.blobs != nil && r.blobs.path(expected) == path {
			if err := r.blobs.remove(expected); err != nil {
				return "", err
			}
			r.repaired = append(r.repaired, file.RelativePath)
		} else if path == filepath.Join(r.current, filepath.FromSlash(file.RelativePath)) {
			r.repaired = append(r.repaired, file.RelativePath)
		}
	}
	return "", nil
}

// recordStaged remembers a staged file that holds a digest, verified: a
// later file of the same content in this snapshot is linked to it.
func (r *fileReuse) recordStaged(file File, path string) {
	if file.ExpectedSHA256 == nil {
		return
	}
	if _, known := r.staged[*file.ExpectedSHA256]; !known {
		r.staged[*file.ExpectedSHA256] = path
		r.hashed[path] = *file.ExpectedSHA256
	}
}

// repairedMessage is the job history's note for files the node held that
// did not match their checksum and were downloaded again.
func repairedMessage(paths []string) string {
	unique := map[string]bool{}
	var names []string
	for _, path := range paths {
		if !unique[path] {
			unique[path] = true
			names = append(names, path)
		}
	}
	return fmt.Sprintf("Repaired model weights: %d file(s) on this inference node did not match their checksums "+
		"and were downloaded again: %s", len(names), nameSome(names))
}

// linkOrCopy places the content of source at target: a hard link where the
// filesystem supports one, a copy otherwise. A copy is written to a
// temporary name and renamed, so a crash never leaves a partial file under
// the target's name.
func linkOrCopy(source, target string) (linked bool, err error) {
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("could not replace %s: %w", target, err)
	}
	linkErr := os.Link(source, target)
	if linkErr == nil {
		return true, nil
	}
	if !isLinkUnsupported(linkErr) {
		return false, fmt.Errorf("could not link %s to %s: %w", source, target, linkErr)
	}
	if err := copyFile(source, target); err != nil {
		return false, err
	}
	return false, nil
}

// isLinkUnsupported reports whether a hard link failed because the
// filesystem cannot make one there (no hard links, another filesystem, the
// link limit), the cases a copy answers. Any other failure (permissions, a
// missing source) is a real error.
func isLinkUnsupported(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case syscall.EXDEV, syscall.EPERM, syscall.EMLINK, syscall.ENOTSUP, syscall.ENOSYS:
		return true
	}
	return errno == syscall.EOPNOTSUPP
}

// copyFile copies one file to target through a temporary name in the
// target's directory, flushed before the rename.
func copyFile(source, target string) error {
	input, err := os.Open(source) //nolint:gosec // a file of the node's own cached file set directory
	if err != nil {
		return fmt.Errorf("could not read %s to copy it: %w", source, err)
	}
	defer func() { _ = input.Close() }()
	temporary := target + ".copying"
	output, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, cachedFileSetFileMode) //nolint:gosec // a staging path the pull job constructed
	if err != nil {
		return fmt.Errorf("could not create %s: %w", temporary, err)
	}
	if _, err := io.Copy(output, input); err != nil {
		_ = output.Close()
		return fmt.Errorf("could not copy %s to %s: %w", source, temporary, err)
	}
	if err := output.Sync(); err != nil {
		_ = output.Close()
		return fmt.Errorf("could not flush %s: %w", temporary, err)
	}
	if err := output.Close(); err != nil {
		return fmt.Errorf("could not close %s: %w", temporary, err)
	}
	if err := os.Rename(temporary, target); err != nil {
		return fmt.Errorf("could not move %s into place: %w", temporary, err)
	}
	return nil
}

// swapIntoPlace makes the staged directory the destination. Without a
// current directory it is one rename. With one, it is two renames: the
// current directory moves to its replaced name, the staged snapshot takes
// the destination's path. Both run while no replica start holds the
// directories, so a start never meets the moment between them; a crash
// between them is finished by RecoverInterruptedSwaps before any replica
// starts. The replaced directory's modification time is set to the moment
// of the swap: the cleanup keeps it while a replica that started before
// that moment still runs.
func swapIntoPlace(location *Location, staging, destination, replaced string) error {
	if err := refuseSwapUnderAnEngineProcess(location, destination); err != nil {
		return err
	}
	swap := func() error {
		info, err := os.Lstat(destination)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Rename(staging, destination); err != nil {
				return fmt.Errorf("could not move the verified model weights into %s: %w", destination, err)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("could not inspect %s before replacing it: %w", destination, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory, so the node does not replace it", destination)
		}
		if err := os.Rename(destination, replaced); err != nil {
			return fmt.Errorf("could not move the previous model weights at %s aside: %w", destination, err)
		}
		if err := os.Rename(staging, destination); err != nil {
			return fmt.Errorf("could not move the verified new snapshot into %s (the previous files are at %s, and the node puts them back at its next start): %w",
				destination, replaced, err)
		}
		now := time.Now()
		if err := os.Chtimes(replaced, now, now); err != nil {
			return fmt.Errorf("the new snapshot is in place at %s, but the time of the replacement could not be recorded on %s: %w",
				destination, replaced, err)
		}
		return nil
	}
	if location == nil {
		return swap()
	}
	return location.replaceDirectory(swap)
}

// refuseSwapUnderAnEngineProcess holds an update back while an engine
// process on the host runs from the directory: unlike a container, which
// keeps the directory it mounted, a process reads its files by path and
// could open files of the new snapshot beside files of the old one. The
// update stays staged and verified, and the swap happens on its own once
// the engine stops.
func refuseSwapUnderAnEngineProcess(location *Location, destination string) error {
	if location == nil {
		return nil
	}
	relative, err := filepath.Rel(location.Root(), destination)
	if err != nil {
		return fmt.Errorf("the download destination %s is not inside the cached file set directory %s: %w",
			destination, location.Root(), err)
	}
	relative = filepath.ToSlash(relative)
	uses, _ := location.directoryUsers()
	for _, use := range uses {
		if use.DirectProcess && (use.ModelWeightDirectory == relative || use.ModelWeightDirectory == "") {
			return &transferError{
				Message: fmt.Sprintf("the new snapshot of %s is downloaded and verified, but an engine running directly on "+
					"this inference node uses the current files; the node switches to the new snapshot on its own once "+
					"that engine stops, and the current files serve until then", relative),
				Retryable: true,
			}
		}
	}
	return nil
}

// RecoverInterruptedSwaps finishes a swap a crash interrupted between its
// two renames: a destination that is missing while a replaced directory and
// the staged directory of the same job exist gets the staged one (a swap
// starts only once the staged directory is complete and verified); without
// a staged directory it gets the replaced one back. It runs at start, before
// any replica starts.
func RecoverInterruptedSwaps(root string) error {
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
			name := entry.Name()
			id, jobID, ok := parseReplacedName(name)
			if !ok || !entry.IsDir() {
				continue
			}
			destination := filepath.Join(providerDirectory, id)
			if _, err := os.Lstat(destination); err == nil || !errors.Is(err, os.ErrNotExist) {
				continue
			}
			staging := stagingDirectory(destination, jobID)
			if info, err := os.Lstat(staging); err == nil && info.IsDir() {
				if err := os.Rename(staging, destination); err != nil {
					problems = append(problems, fmt.Errorf("could not finish the interrupted update of %s: %w", destination, err))
				}
				continue
			}
			if err := os.Rename(filepath.Join(providerDirectory, name), destination); err != nil {
				problems = append(problems, fmt.Errorf("could not restore %s after an interrupted update: %w", destination, err))
			}
		}
	}
	return errors.Join(problems...)
}

// parseReplacedName splits `.<id>.replaced.<job id>` into its id and job id.
func parseReplacedName(name string) (id, jobID string, ok bool) {
	if !strings.HasPrefix(name, ".") {
		return "", "", false
	}
	index := strings.LastIndex(name, replacedDirectoryMarker)
	if index <= 1 {
		return "", "", false
	}
	id, jobID = name[1:index], name[index+len(replacedDirectoryMarker):]
	if id == "" || jobID == "" || validateModelWeightsCacheKey(id) != nil {
		return "", "", false
	}
	return id, jobID, true
}

// parseStagingName returns the model weights cache key of a staging directory's
// name `.<id>.<job id>.partial`.
func parseStagingName(name string) (id string, ok bool) {
	if !strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".partial") {
		return "", false
	}
	trimmed := strings.TrimSuffix(strings.TrimPrefix(name, "."), ".partial")
	index := strings.LastIndex(trimmed, ".")
	if index <= 0 {
		return "", false
	}
	id = trimmed[:index]
	if validateModelWeightsCacheKey(id) != nil {
		return "", false
	}
	return id, true
}
