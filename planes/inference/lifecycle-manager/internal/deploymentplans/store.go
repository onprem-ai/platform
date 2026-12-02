package deploymentplans

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sync"

	directorypreparation "github.com/onprem-ai/platform/planes/inference/directory-preparation"
)

// directoryName is the store's directory inside the node's data directory.
const directoryName = "deployment-plans"

// The store's two working directories, beside the plan directories. Neither
// name is a plan digest, so neither is ever listed as a held plan.
const (
	// partialDirectoryName holds the bytes of files still being fetched,
	// kept across an interrupted Read so the next one resumes at their size.
	partialDirectoryName = ".partial"
	// stagingDirectoryName holds the verified files of plans not yet
	// complete; a complete one is renamed to its plan directory.
	stagingDirectoryName = ".staging"
)

// The modes of the plans' directories and files: the service account's,
// readable by the reader group, nothing for others. A replica reads its plan's
// container-files through a read-only mount, whatever user its image runs as:
// the deployment plan directory is setgid with the reader group
// (directory-preparation), so everything created below it carries the group,
// and the node adds the group to every replica container. Model weights and
// profile files can be licensed, so nothing here is readable by every user.
const (
	directoryMode = 0o750
	fileMode      = 0o640
)

// FileMismatchError is a fetched file whose size or SHA-256 is not the one
// the control plane announced. The bytes were deleted.
type FileMismatchError struct {
	Digest         string
	RelativePath   string
	ExpectedSize   uint64
	Size           uint64
	ExpectedSHA256 string
	SHA256         string
}

func (e *FileMismatchError) Error() string {
	return fmt.Sprintf(
		"the file %q of deployment plan %s is %d bytes with SHA-256 %s; the control plane announced %d bytes with SHA-256 %s, so the bytes were deleted",
		e.RelativePath, e.Digest, e.Size, e.SHA256, e.ExpectedSize, e.ExpectedSHA256)
}

// Store is the node's deployment plan directory. Its methods are safe for
// concurrent use within this process: the file transfers and the replicas
// waiting for their plans share one Store.
type Store struct {
	directory string

	// mutex serializes every step that moves a file between the partial,
	// staging and plan directories, so a promotion never renames a staging
	// directory a commit is writing into. It is never held across a
	// network read.
	mutex sync.Mutex

	// fetchFailures is the last reason each plan file could not be fetched,
	// by plan digest and relative path: what the file transfer that gave up
	// on it answered the control plane with. Promote names it beside the
	// missing file, so a replica waiting for its plan shows why the file is
	// not here instead of only that it is missing. In memory only: a file
	// that arrives, or a node that restarts, starts without one. Guarded by
	// mutex.
	fetchFailures map[string]string
}

// RecordFetchFailure keeps why one plan file could not be fetched; the next
// replica status that waits for it names the reason.
func (s *Store) RecordFetchFailure(digest, relativePath, reason string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.fetchFailures == nil {
		s.fetchFailures = map[string]string{}
	}
	s.fetchFailures[path.Join(digest, relativePath)] = reason
}

// clearFetchFailureLocked forgets a file's failure once it is here. The
// caller holds mutex.
func (s *Store) clearFetchFailureLocked(digest, relativePath string) {
	delete(s.fetchFailures, path.Join(digest, relativePath))
}

// NewStore is the store under the node's data directory. Nothing is created
// until a plan file arrives.
func NewStore(dataDirectory string) *Store {
	return &Store{directory: filepath.Join(dataDirectory, directoryName)}
}

// Directory is the store's own directory.
func (s *Store) Directory() string { return s.directory }

// PlanDirectory is where a held plan's files are.
func (s *Store) PlanDirectory(digest string) string { return filepath.Join(s.directory, digest) }

// HeldDigests is every plan this node holds, sorted: the directories named by
// a plan digest. A node that has never received a plan holds none.
func (s *Store) HeldDigests() ([]string, error) {
	entries, err := os.ReadDir(s.directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not list the deployment plans in %s: %w", s.directory, err)
	}
	var digests []string
	for _, entry := range entries {
		if entry.IsDir() && ValidDigest(entry.Name()) {
			digests = append(digests, entry.Name())
		}
	}
	slices.Sort(digests)
	return digests, nil
}

// openRoot opens the store's directory as an os.Root, creating it first, so
// no path below can leave it whatever a relative path contains.
func (s *Store) openRoot() (*os.Root, error) {
	if err := os.MkdirAll(s.directory, directoryMode); err != nil {
		return nil, fmt.Errorf("could not create the deployment plan directory %s: %w", s.directory, err)
	}
	root, err := os.OpenRoot(s.directory)
	if err != nil {
		return nil, fmt.Errorf("could not open the deployment plan directory %s: %w", s.directory, err)
	}
	return root, nil
}

// HeldFile reports whether the file is already here with the expected size
// and SHA-256, in the held plan or verified in staging, so a transfer the
// control plane asked for again has nothing left to fetch.
func (s *Store) HeldFile(digest, relativePath string, expectedSize uint64, expectedSHA256 string) (bool, error) {
	if err := checkFileName(digest, relativePath); err != nil {
		return false, err
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	root, err := s.openRoot()
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	for _, candidate := range []string{
		path.Join(digest, relativePath),
		path.Join(stagingDirectoryName, digest, relativePath),
	} {
		size, sha, err := digestOf(root, candidate)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if size == expectedSize && sha == expectedSHA256 {
			return true, nil
		}
	}
	return false, nil
}

// Download is one plan file being fetched: the bytes already held from an
// earlier attempt, then whatever Write appends. Close keeps the partial
// bytes for the next attempt; Commit verifies them.
type Download struct {
	store          *Store
	root           *os.Root
	file           *os.File
	digest         string
	relativePath   string
	expectedSize   uint64
	expectedSHA256 string
	offset         int64
}

// BeginDownload opens the file's partial bytes for appending, resuming at
// their size. Partial bytes longer than the announced size are discarded
// and the fetch starts again at zero.
func (s *Store) BeginDownload(digest, relativePath string, expectedSize uint64, expectedSHA256 string) (*Download, error) {
	if err := checkFileName(digest, relativePath); err != nil {
		return nil, err
	}
	root, err := s.openRoot()
	if err != nil {
		return nil, err
	}
	partialPath := path.Join(partialDirectoryName, digest, relativePath)
	if err := root.MkdirAll(path.Dir(partialPath), directoryMode); err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("could not create the directory for %q of deployment plan %s: %w", relativePath, digest, err)
	}
	file, err := root.OpenFile(partialPath, os.O_RDWR|os.O_CREATE, fileMode)
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("could not open the partial file %q of deployment plan %s: %w", relativePath, digest, err)
	}
	offset, err := file.Seek(0, io.SeekEnd)
	if err == nil && uint64(offset) > expectedSize { //nolint:gosec // a file's size is never negative.
		if err = file.Truncate(0); err == nil {
			offset, err = file.Seek(0, io.SeekStart)
		}
	}
	if err != nil {
		_ = file.Close()
		_ = root.Close()
		return nil, fmt.Errorf("could not position the partial file %q of deployment plan %s: %w", relativePath, digest, err)
	}
	return &Download{
		store:          s,
		root:           root,
		file:           file,
		digest:         digest,
		relativePath:   relativePath,
		expectedSize:   expectedSize,
		expectedSHA256: expectedSHA256,
		offset:         offset,
	}, nil
}

// Offset is the bytes held so far: where the next Read starts.
func (d *Download) Offset() int64 { return d.offset }

// Write appends fetched bytes. More bytes than announced is refused before
// they are written.
func (d *Download) Write(data []byte) (int, error) {
	if uint64(d.offset)+uint64(len(data)) > d.expectedSize { //nolint:gosec // offsets are never negative.
		return 0, fmt.Errorf(
			"the control plane sent more than the %d bytes it announced for %q of deployment plan %s",
			d.expectedSize, d.relativePath, d.digest)
	}
	written, err := d.file.Write(data)
	d.offset += int64(written)
	return written, err
}

// Discard ends this attempt and deletes the partial bytes, for a fetch whose
// bytes cannot be the announced file.
func (d *Download) Discard() error {
	closeErr := d.file.Close()
	removeErr := d.root.Remove(path.Join(partialDirectoryName, d.digest, d.relativePath))
	if errors.Is(removeErr, fs.ErrNotExist) {
		removeErr = nil
	}
	return errors.Join(closeErr, removeErr, d.root.Close())
}

// Close ends this attempt and keeps the partial bytes.
func (d *Download) Close() error {
	fileErr := d.file.Close()
	rootErr := d.root.Close()
	return errors.Join(fileErr, rootErr)
}

// Commit verifies the fetched file against the announced size and SHA-256
// and moves it into the plan's staging directory. A file that differs is
// deleted and returned as a *FileMismatchError; nothing that differs is
// kept. The download is closed either way.
func (d *Download) Commit() (uint64, string, error) {
	defer func() { _ = d.Close() }()
	if err := d.file.Sync(); err != nil {
		return 0, "", fmt.Errorf("could not flush %q of deployment plan %s to disk: %w", d.relativePath, d.digest, err)
	}
	partialPath := path.Join(partialDirectoryName, d.digest, d.relativePath)
	size, sha, err := digestOf(d.root, partialPath)
	if err != nil {
		return 0, "", err
	}
	if size != d.expectedSize || sha != d.expectedSHA256 {
		if removeErr := d.root.Remove(partialPath); removeErr != nil {
			return 0, "", errors.Join(&FileMismatchError{
				Digest: d.digest, RelativePath: d.relativePath,
				ExpectedSize: d.expectedSize, Size: size,
				ExpectedSHA256: d.expectedSHA256, SHA256: sha,
			}, fmt.Errorf("could not delete the mismatching bytes: %w", removeErr))
		}
		return 0, "", &FileMismatchError{
			Digest: d.digest, RelativePath: d.relativePath,
			ExpectedSize: d.expectedSize, Size: size,
			ExpectedSHA256: d.expectedSHA256, SHA256: sha,
		}
	}
	d.store.mutex.Lock()
	defer d.store.mutex.Unlock()
	d.store.clearFetchFailureLocked(d.digest, d.relativePath)
	if _, statErr := d.root.Stat(d.digest); statErr == nil {
		// The plan was promoted meanwhile, from another transfer of this
		// same file: nothing more to keep.
		return size, sha, d.root.Remove(partialPath)
	}
	stagedPath := path.Join(stagingDirectoryName, d.digest, d.relativePath)
	if err := d.root.MkdirAll(path.Dir(stagedPath), directoryMode); err != nil {
		return 0, "", fmt.Errorf("could not stage %q of deployment plan %s: %w", d.relativePath, d.digest, err)
	}
	if err := d.root.Rename(partialPath, stagedPath); err != nil {
		return 0, "", fmt.Errorf("could not stage %q of deployment plan %s: %w", d.relativePath, d.digest, err)
	}
	return size, sha, nil
}

// Readiness is whether a plan can run here, and when it cannot yet, why.
type Readiness struct {
	// Held is true when the plan directory holds every listed file, each
	// verified just now.
	Held bool
	// Waiting names the files still missing, or what was found wrong and
	// deleted so it is fetched again. Empty when Held.
	Waiting string
}

// Promote makes the plan ready when it can be: a held plan has every file
// verified again; a plan whose files are all staged and verified is renamed
// into place. A held file that no longer matches its reference — the disk
// changed under it — sends the whole plan back to be fetched again, and the
// Readiness says so. An error is a file system failure, never a missing
// file.
func (s *Store) Promote(reference Reference) (Readiness, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	root, err := s.openRoot()
	if err != nil {
		return Readiness{}, err
	}
	defer func() { _ = root.Close() }()
	if _, statErr := root.Stat(reference.Digest); statErr == nil {
		mismatch, err := firstMismatch(root, reference.Digest, reference)
		if err != nil {
			return Readiness{}, err
		}
		if mismatch == "" {
			return Readiness{Held: true}, nil
		}
		if err := root.RemoveAll(reference.Digest); err != nil {
			return Readiness{}, fmt.Errorf(
				"deployment plan %s on this inference node fails verification (%s) and could not be deleted: %w",
				reference.Digest, mismatch, err)
		}
		return Readiness{Waiting: fmt.Sprintf(
			"deployment plan %s on this inference node failed verification (%s); it was deleted and is fetched again",
			reference.Digest, mismatch)}, nil
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return Readiness{}, fmt.Errorf("could not read deployment plan %s: %w", reference.Digest, statErr)
	}
	staging := path.Join(stagingDirectoryName, reference.Digest)
	var missing []string
	for _, file := range reference.Files {
		stagedPath := path.Join(staging, file.RelativePath)
		size, sha, err := digestOf(root, stagedPath)
		if errors.Is(err, fs.ErrNotExist) {
			missing = append(missing, file.RelativePath)
			continue
		}
		if err != nil {
			return Readiness{}, err
		}
		if size != file.SizeBytes || sha != file.SHA256 {
			// A staged file that no longer matches — the reference is the
			// authority — is deleted and fetched again.
			if err := root.Remove(stagedPath); err != nil {
				return Readiness{}, fmt.Errorf(
					"could not delete the staged file %q of deployment plan %s that fails verification: %w",
					file.RelativePath, reference.Digest, err)
			}
			missing = append(missing, file.RelativePath)
		}
	}
	if len(missing) > 0 {
		waiting := fmt.Sprintf(
			"waiting for %d of %d files of deployment plan %s from the control plane: %s",
			len(missing), len(reference.Files), reference.Digest, quotedList(missing))
		for _, relativePath := range missing {
			if reason, failed := s.fetchFailures[path.Join(reference.Digest, relativePath)]; failed {
				// One reason is enough: every file of a plan comes the same
				// way, and the operator acts on the cause, not per file.
				waiting += fmt.Sprintf("; the last attempt to fetch %q failed: %s", relativePath, reason)
				break
			}
		}
		return Readiness{Waiting: waiting}, nil
	}
	if extra, err := unlistedFile(root, staging, reference); err != nil {
		return Readiness{}, err
	} else if extra != "" {
		// A staged file the reference does not list can only be a defect
		// of this store; the plan directory must hold exactly the plan.
		if err := root.Remove(path.Join(staging, extra)); err != nil {
			return Readiness{}, fmt.Errorf(
				"could not delete %q, which deployment plan %s does not list, from its staging directory: %w",
				extra, reference.Digest, err)
		}
	}
	if err := root.Rename(staging, reference.Digest); err != nil {
		return Readiness{}, fmt.Errorf("could not move deployment plan %s into place: %w", reference.Digest, err)
	}
	if err := root.RemoveAll(path.Join(partialDirectoryName, reference.Digest)); err != nil {
		return Readiness{}, fmt.Errorf(
			"deployment plan %s is in place, but its leftover partial files could not be deleted: %w",
			reference.Digest, err)
	}
	return Readiness{Held: true}, nil
}

// ReadFile is one file of a held plan, read through the store's root and
// checked against the size and SHA-256 the reference lists for it, so what
// the caller parses is exactly the file the control plane rendered. A file
// the reference does not list, or one that changed on disk since Promote,
// is refused.
func (s *Store) ReadFile(reference Reference, relativePath string) ([]byte, error) {
	index := slices.IndexFunc(reference.Files, func(file File) bool { return file.RelativePath == relativePath })
	if index < 0 {
		return nil, fmt.Errorf("deployment plan %s has no file %q", reference.Digest, relativePath)
	}
	listed := reference.Files[index]
	root, err := s.openRoot()
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	content, err := root.ReadFile(path.Join(reference.Digest, relativePath))
	if err != nil {
		return nil, fmt.Errorf("could not read %q of deployment plan %s: %w", relativePath, reference.Digest, err)
	}
	digest := sha256.Sum256(content)
	if sha := hex.EncodeToString(digest[:]); uint64(len(content)) != listed.SizeBytes || sha != listed.SHA256 {
		return nil, fmt.Errorf(
			"%q of deployment plan %s is %d bytes with SHA-256 %s, not the %d bytes with SHA-256 %s the plan lists",
			relativePath, reference.Digest, len(content), sha, listed.SizeBytes, listed.SHA256)
	}
	return content, nil
}

// firstMismatch names the first way a plan directory differs from its
// reference: a missing file, a file of another size or SHA-256, or a file
// the reference does not list. Empty when it matches exactly.
func firstMismatch(root *os.Root, directory string, reference Reference) (string, error) {
	for _, file := range reference.Files {
		size, sha, err := digestOf(root, path.Join(directory, file.RelativePath))
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Sprintf("%q is missing", file.RelativePath), nil
		}
		if err != nil {
			return "", err
		}
		if size != file.SizeBytes || sha != file.SHA256 {
			return fmt.Sprintf("%q is %d bytes with SHA-256 %s, not %d bytes with SHA-256 %s",
				file.RelativePath, size, sha, file.SizeBytes, file.SHA256), nil
		}
	}
	extra, err := unlistedFile(root, directory, reference)
	if err != nil || extra == "" {
		return "", err
	}
	return fmt.Sprintf("%q is not part of the plan", extra), nil
}

// unlistedFile is the first regular file under directory the reference does
// not list, or empty.
func unlistedFile(root *os.Root, directory string, reference Reference) (string, error) {
	listed := make(map[string]struct{}, len(reference.Files))
	for _, file := range reference.Files {
		listed[file.RelativePath] = struct{}{}
	}
	extra := ""
	err := fs.WalkDir(root.FS(), directory, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		relative := name[len(directory)+1:]
		if _, ok := listed[relative]; !ok {
			extra = relative
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("could not list the files of %s: %w", directory, err)
	}
	return extra, nil
}

// digestOf is a file's size and lowercase hex SHA-256, read through the root.
func digestOf(root *os.Root, name string) (uint64, string, error) {
	file, err := root.Open(name)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = file.Close() }()
	digest := sha256.New()
	size, err := io.Copy(digest, file)
	if err != nil {
		return 0, "", fmt.Errorf("could not read %s to verify it: %w", name, err)
	}
	return uint64(size), hex.EncodeToString(digest.Sum(nil)), nil //nolint:gosec // io.Copy never returns a negative count.
}

// checkFileName refuses a digest or relative path that could not have come
// from a valid reference.
func checkFileName(digest, relativePath string) error {
	if !ValidDigest(digest) {
		return fmt.Errorf("%q is not a deployment plan digest", digest)
	}
	return ValidateRelativePath(relativePath)
}

// quotedList renders names as a comma-separated list of quoted strings.
func quotedList(names []string) string {
	rendered := ""
	for index, name := range names {
		if index > 0 {
			rendered += ", "
		}
		rendered += fmt.Sprintf("%q", name)
	}
	return rendered
}

// envFilesDirectoryName holds each replica's pinned env files, one directory
// per inference service replica. Env files are pinned per replica while a
// plan directory is shared by every replica rendering the same digest and
// holds exactly the plan's listed files, so the env files live beside the
// plan directories, never in one. The name is not a plan digest, so it is
// never listed as a held plan. directory-preparation never shares it with the
// reader group, so its one definition is directory-preparation's.
const envFilesDirectoryName = directorypreparation.EnvFilesDirectoryName

// envFilesDirectoryMode keeps a replica's env files readable by the node's
// service account only; they hold secrets. The directory carries the reader
// group it inherits, and gives the group no access.
const envFilesDirectoryMode = 0o700

// envFileMode is an env file's mode when it is not mounted: the service
// account's alone.
const envFileMode = 0o600

// inferenceServiceReplicaIDPattern is a replica id that is safe as one
// directory name.
var inferenceServiceReplicaIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// EnvFilesDirectory is where a replica's pinned env files are written.
func (s *Store) EnvFilesDirectory(inferenceServiceReplicaID string) string {
	return filepath.Join(s.directory, envFilesDirectoryName, inferenceServiceReplicaID)
}

// mountedEnvFileMode is a mounted env file's mode. A bind mount keeps the
// host file's mode, and a container's process may run as any user, so the
// file is readable by all; the replica's env files directory around it is
// envFilesDirectoryMode, so no other user on the host reaches it.
const mountedEnvFileMode = 0o644

// WriteEnvFiles verifies the replica's pinned env files and writes them,
// mode 0600 (a mounted one mountedEnvFileMode), as its env files directory's
// only contents: a file a previous
// pin named and this one does not is removed. Verification comes first, so
// bytes that do not hash to their recorded SHA-256 never reach the disk;
// its errors are VerifyPinnedEnvFiles's. No error names a byte of a file.
func (s *Store) WriteEnvFiles(inferenceServiceReplicaID string, pinnedEnvFiles []PinnedEnvFile) error {
	if !inferenceServiceReplicaIDPattern.MatchString(inferenceServiceReplicaID) {
		return fmt.Errorf("the inference service replica id %q is not usable as a directory name", inferenceServiceReplicaID)
	}
	if err := VerifyPinnedEnvFiles(pinnedEnvFiles); err != nil {
		return err
	}
	root, err := s.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	directory := path.Join(envFilesDirectoryName, inferenceServiceReplicaID)
	if err := root.RemoveAll(directory); err != nil {
		return fmt.Errorf("could not clear the env files of replica %s: %w", inferenceServiceReplicaID, err)
	}
	if len(pinnedEnvFiles) == 0 {
		return nil
	}
	if err := root.MkdirAll(directory, envFilesDirectoryMode); err != nil {
		return fmt.Errorf("could not create the env files directory of replica %s: %w", inferenceServiceReplicaID, err)
	}
	for _, pinned := range pinnedEnvFiles {
		name := path.Join(directory, pinned.EnvFileNameAsRendered)
		mode := os.FileMode(envFileMode)
		if pinned.Mounted() {
			mode = mountedEnvFileMode
		}
		if err := root.WriteFile(name, pinned.EnvFileBytes, mode); err != nil {
			return fmt.Errorf("could not write %s of replica %s: %w", pinned, inferenceServiceReplicaID, err)
		}
		// WriteFile's mode passes through the umask; the file holds secrets,
		// so its mode is set exactly.
		if err := root.Chmod(name, mode); err != nil {
			return fmt.Errorf("could not set the mode of %s of replica %s: %w", pinned, inferenceServiceReplicaID, err)
		}
	}
	return nil
}

// RemoveEnvFiles deletes a replica's env files directory. A replica that
// never had one is not an error.
func (s *Store) RemoveEnvFiles(inferenceServiceReplicaID string) error {
	if !inferenceServiceReplicaIDPattern.MatchString(inferenceServiceReplicaID) {
		return fmt.Errorf("the inference service replica id %q is not usable as a directory name", inferenceServiceReplicaID)
	}
	root, err := s.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll(path.Join(envFilesDirectoryName, inferenceServiceReplicaID)); err != nil {
		return fmt.Errorf("could not remove the env files of replica %s: %w", inferenceServiceReplicaID, err)
	}
	return nil
}
