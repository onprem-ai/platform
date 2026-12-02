// The content store: every model weight file the node holds, stored once by
// its SHA-256, so a file that two snapshots or two models share takes its
// disk space once.
//
//	<cached file set directory>/.blobs/sha256/<first two hex characters>/<sha256>
//
// A blob is a hard link to the same file a model weight directory names:
// the directory holds an ordinary file, the store holds a second name for
// it. A file is added to the store only after the pull verified its SHA-256,
// and the store is only ever read by hard-linking a blob into a staged
// snapshot, which the pull verifies again before the swap. A blob whose last
// other name is gone (link count 1) holds nothing a model uses and is
// removed by the cleanup.
//
// Deleting the store by hand loses nothing: every model weight directory
// still holds its files, and the next pull of each model adds them back. On
// a filesystem without hard links the store is not used at all.

package modelweights

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// blobDirectoryName is the content store's directory inside the model
// weights directory: hidden, so the disk scan and every listing of model
// weights skip it.
const blobDirectoryName = ".blobs"

// readmeName is the note in the cached file set directory that explains the
// layout to an operator who looks at the disk.
const readmeName = "README.txt"

var sha256HexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// blobStore is the content store under one cached file set directory.
type blobStore struct {
	root string
}

// newBlobStore opens the content store of one cached file set directory; nil
// when the root is empty.
func newBlobStore(modelWeightsRoot string) *blobStore {
	if modelWeightsRoot == "" {
		return nil
	}
	return &blobStore{root: filepath.Join(modelWeightsRoot, blobDirectoryName, "sha256")}
}

// path is where one digest's blob lives; "" for a digest that is not a
// lowercase hex SHA-256 (never stored).
func (s *blobStore) path(digest string) string {
	if !sha256HexPattern.MatchString(digest) {
		return ""
	}
	return filepath.Join(s.root, digest[:2], digest)
}

// lookup is the blob of one digest when the store holds one of the expected
// size. A blob is trusted by its name: it was verified when it was added,
// and the staged snapshot it is linked into is verified again before use.
func (s *blobStore) lookup(digest string, size int64) (string, bool) {
	path := s.path(digest)
	if path == "" {
		return "", false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return "", false
	}
	return path, true
}

// add makes the verified file at path a blob of its digest: a hard link, so
// the store and the model weight directory name one file. A store that
// already holds the digest keeps its blob. A filesystem without hard links
// adds nothing (linked=false), and the node works without the store.
func (s *blobStore) add(path, digest string) (linked bool, err error) {
	target := s.path(digest)
	if target == "" {
		return false, nil
	}
	if _, err := os.Lstat(target); err == nil {
		return true, nil
	}
	if err := os.MkdirAll(filepath.Dir(target), cachedFileSetDirectoryMode); err != nil {
		return false, fmt.Errorf("could not create the content store directory %s: %w", filepath.Dir(target), err)
	}
	if err := os.Link(path, target); err != nil {
		if errors.Is(err, os.ErrExist) {
			return true, nil
		}
		if isLinkUnsupported(err) {
			return false, nil
		}
		return false, fmt.Errorf("could not add %s to the content store: %w", path, err)
	}
	return true, nil
}

// remove drops the blob of one digest, used when a verification proved its
// content wrong: every model weight directory keeps its own name for the
// file, and its next pull hashes it and downloads it again.
func (s *blobStore) remove(digest string) error {
	target := s.path(digest)
	if target == "" {
		return nil
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not remove the damaged blob %s from the content store: %w", target, err)
	}
	return nil
}

// removeUnused removes every blob no model weight directory names any more
// (link count 1) and every file in the store that is not a blob, and
// returns the bytes it freed. It never touches a blob with another name.
// The walk and every removal run inside the store (os.Root): a symbolic
// link placed in it cannot carry a removal outside.
func (s *blobStore) removeUnused() (int64, error) {
	store, err := os.OpenRoot(s.root)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("could not open the content store %s: %w", s.root, err)
	}
	defer func() { _ = store.Close() }()
	var freed int64
	var problems []error
	err = fs.WalkDir(store.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if !errors.Is(walkErr, fs.ErrNotExist) {
				problems = append(problems, walkErr)
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, err := store.Lstat(path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				problems = append(problems, err)
			}
			return nil
		}
		isBlob := info.Mode().IsRegular() && sha256HexPattern.MatchString(entry.Name()) &&
			filepath.Base(filepath.Dir(path)) == entry.Name()[:2]
		if isBlob && linkCount(info) != 1 {
			return nil
		}
		if err := store.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			problems = append(problems, fmt.Errorf("could not remove the unused blob %s: %w", filepath.Join(s.root, path), err))
			return nil
		}
		freed += info.Size()
		return nil
	})
	if err != nil {
		problems = append(problems, err)
	}
	return freed, errors.Join(problems...)
}

// layoutReadme is the README.txt text: what the hidden directories are, why
// deleting them frees no disk space, and the one supported way to free it.
const layoutReadme = `This directory holds the model weights of this inference node.

<provider>/<model weights cache key>/
    One directory per model weight, with ordinary files. This is the path
    the models read.

.blobs/sha256/
    Every file of the directories above, stored once by its SHA-256. A file
    here and the file in a model weight directory are the same file on disk
    (a hard link), so a file that several models share takes its space once.

.<model weights cache key>.<job>.partial/ and .<model weights cache key>.replaced.<job>/
    A model weight update in progress, and the previous files a running model
    still uses. The node removes them itself.

Notes:
- Deleting a directory here frees no space while another name for the same
  files remains. Removing the model weights in the control plane is the way
  to free disk space: the node removes every file no other model uses.
- "du" over one model weight directory counts files other models share, so
  the sum of all models can be larger than the disk usage.
- A copy or backup tool without hard-link support writes every shared file
  once per name.
`

// writeLayoutReadme writes README.txt into the cached file set directory when
// it is missing or out of date.
func writeLayoutReadme(modelWeightsRoot string) error {
	path := filepath.Join(modelWeightsRoot, readmeName)
	existing, err := os.ReadFile(path) //nolint:gosec // the node's own cached file set directory
	if err == nil && string(existing) == layoutReadme {
		return nil
	}
	if err := os.WriteFile(path, []byte(layoutReadme), cachedFileSetFileMode); err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	return nil
}

// NodeEntriesOf names the node's own entries in a cached file set directory
// beside the tracked directories, out of the names listed in it (relative
// paths: "<name>" at the top, "<provider>/<name>" below a provider): the
// content store, the layout note, and each tracked directory's hidden
// staging and replaced directories. The uninstall of a model weights
// directory the operator chose removes these with the tracked directories
// and nothing else.
func NodeEntriesOf(trackedDirectories, names []string) []string {
	tracked := map[string]bool{}
	for _, directory := range trackedDirectories {
		tracked[filepath.ToSlash(directory)] = true
	}
	var entries []string
	for _, name := range names {
		switch {
		case name == blobDirectoryName || name == readmeName:
			entries = append(entries, name)
		case strings.Contains(name, "/"):
			provider, base := filepath.Dir(name), filepath.Base(name)
			if !strings.HasPrefix(base, ".") {
				continue
			}
			if id, _, ok := parseReplacedName(base); ok && tracked[provider+"/"+id] {
				entries = append(entries, name)
				continue
			}
			if id, ok := parseStagingName(base); ok && tracked[provider+"/"+id] {
				entries = append(entries, name)
			}
		}
	}
	return entries
}
