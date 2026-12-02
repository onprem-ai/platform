package modelweights

import (
	"sync"
	"sync/atomic"
	"time"
)

// Location is where this inference node keeps its model weights right now.
// One Location is shared by every component that builds a path under the
// cached file set directory: the model weight reconciler, the download queue
// it opens, and the replica reconciler's engine launchers. They all read it
// when they need the path, never copying it once, so ChangeDirectory
// switches all of them together.
//
// The Location also keeps the paths under it stable while a reader needs
// them: a model weight update replaces a model weight directory with two
// renames (or one atomic exchange), and a replica start holds the
// directories (HoldDirectories) while its engine resolves the path, so a
// start never meets the moment between the renames. It is an ordinary
// read-write lock: many starts hold it at once, a replacement waits for
// them and holds it for the renames only.
type Location struct {
	root atomic.Pointer[string]

	directories sync.RWMutex
	users       atomic.Pointer[func() []DirectoryUse]
	cleanUp     atomic.Pointer[func() (CleanupResult, error)]
}

// DirectoryUse is one running replica's use of one model weight directory,
// as the replica reconciler knows it: which directory
// (`<provider>/<model weights cache key>`; empty when the replica's directories are
// not known yet, which counts as every directory), when the replica's
// workload resolved the path (nil when this process did not start it and
// cannot tell), and whether the workload is an engine process on the host,
// which reads its files by path rather than through a container's bind
// mount.
type DirectoryUse struct {
	ModelWeightDirectory string
	StartedAt            *time.Time
	DirectProcess        bool
}

// NewLocation creates a Location at one absolute directory.
func NewLocation(root string) *Location {
	location := &Location{}
	location.root.Store(&root)
	return location
}

// Root is the cached file set directory in effect.
func (l *Location) Root() string {
	return *l.root.Load()
}

func (l *Location) set(root string) {
	l.root.Store(&root)
}

// HoldDirectories keeps every model weight directory at its path until the
// returned release runs: a replica start calls it before its engine
// resolves the path and releases it once the engine runs. A replacement of
// a directory waits for every hold to be released.
func (l *Location) HoldDirectories() (release func()) {
	l.directories.RLock()
	return l.directories.RUnlock
}

// replaceDirectory runs one directory replacement while no replica start
// holds the directories.
func (l *Location) replaceDirectory(replace func() error) error {
	l.directories.Lock()
	defer l.directories.Unlock()
	return replace()
}

// SetDirectoryUsers installs the source of the running replicas' directory
// uses: the composition root wires the replica reconciler's answer here.
// Without one (the CLI, most tests) the node does not know who uses a
// directory, so it removes no replaced directory and holds no update back.
func (l *Location) SetDirectoryUsers(users func() []DirectoryUse) {
	l.users.Store(&users)
}

// directoryUsers is the running replicas' directory uses; known is false
// when no source is installed.
func (l *Location) directoryUsers() (uses []DirectoryUse, known bool) {
	users := l.users.Load()
	if users == nil || *users == nil {
		return nil, false
	}
	return (*users)(), true
}

// setCleanUp installs the cleanup a download runs before it waits for disk
// space: the reconciler's CleanUp over this Location.
func (l *Location) setCleanUp(cleanUp func() (CleanupResult, error)) {
	l.cleanUp.Store(&cleanUp)
}

// runCleanUp runs the installed cleanup; nothing when none is installed.
func (l *Location) runCleanUp() (CleanupResult, error) {
	cleanUp := l.cleanUp.Load()
	if cleanUp == nil || *cleanUp == nil {
		return CleanupResult{}, nil
	}
	return (*cleanUp)()
}
