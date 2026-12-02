// The host process tree walk: from one root process id, every descendant
// process the kernel's children files name. A container replica's VRAM
// holder is usually a CHILD of the container's init process — vLLM's
// VLLM::EngineCore under a python3 parent — not the init itself, which is
// all Docker's State.Pid names; the GPU attribution join therefore reads
// the whole tree, and this walk is how it is collected.

package containers

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	// defaultProcRoot is the running kernel's process tree.
	defaultProcRoot = "/proc"
	// hostProcessTreeDepthLimit bounds how deep the walk descends. A real
	// container tree is a handful of levels (init → engine → workers); a
	// tree deeper than this is a pathology such as a fork bomb, and the
	// walk stops rather than spend an operator's status poll in /proc.
	hostProcessTreeDepthLimit = 64
	// hostProcessTreeProcessLimit bounds how many processes one walk
	// collects, for the same reason: a bounded walk, never an unbounded
	// one, whatever the tree looks like.
	hostProcessTreeProcessLimit = 4096
)

// HostProcessTree returns the host process tree rooted at rootPID — the
// root itself plus every descendant process the kernel's children files
// name — sorted ascending. nil when rootPID is not a running process id
// (0 is "not running" in Docker's State.Pid).
//
// The children files are per thread (/proc/<pid>/task/<tid>/children), so
// a child spawned by a worker thread is caught the same as one spawned by
// the main thread. The walk is bounded — a visited set plus a depth and a
// process cap — and best-effort: a branch whose /proc read failed is
// logged (through logger, or the process-wide default logger when nil)
// and skipped, never zeroing the rest of the tree, and a process that
// exited while the walk ran simply contributes no descendants. When
// nothing beyond the root could be read, the tree is the root alone,
// which is exactly the single-process attribution the join had before
// this walk existed.
func HostProcessTree(rootPID int, logger *slog.Logger) []int {
	return hostProcessTree(defaultProcRoot, rootPID, logger)
}

// hostProcessTree is HostProcessTree over an explicit /proc root, so tests
// fabricate the kernel's process tree instead of depending on the host's.
func hostProcessTree(procRoot string, rootPID int, logger *slog.Logger) []int {
	if rootPID <= 0 {
		return nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	tree := []int{rootPID}
	visited := map[int]bool{rootPID: true}
	// pendingProcess is one process whose children are not read yet, at
	// its depth in the tree (the root is depth 0).
	type pendingProcess struct {
		processID int
		depth     int
	}
	frontier := []pendingProcess{{processID: rootPID, depth: 0}}
	depthBoundLogged := false
	for len(frontier) > 0 {
		next := frontier[0]
		frontier = frontier[1:]
		if next.depth >= hostProcessTreeDepthLimit {
			if !depthBoundLogged {
				depthBoundLogged = true
				logger.Warn("the host process tree walk reached its depth bound; deeper descendants are not attributed",
					"root_pid", rootPID, "depth_bound", hostProcessTreeDepthLimit)
			}
			continue
		}
		children, failures := childProcessIDs(procRoot, next.processID)
		for _, failure := range failures {
			logger.Warn("could not read one branch of the host process tree; the walk continues without it",
				"root_pid", rootPID, "process_id", next.processID, "error", failure.Error())
		}
		for _, child := range children {
			if visited[child] {
				continue
			}
			visited[child] = true
			if len(tree) >= hostProcessTreeProcessLimit {
				logger.Warn("the host process tree walk reached its process bound; the processes beyond it are not attributed",
					"root_pid", rootPID, "process_bound", hostProcessTreeProcessLimit)
				sort.Ints(tree)
				return tree
			}
			tree = append(tree, child)
			frontier = append(frontier, pendingProcess{processID: child, depth: next.depth + 1})
		}
	}
	sort.Ints(tree)
	return tree
}

// childProcessIDs reads one process's children from the kernel's children
// files — one file per thread under /proc/<pid>/task, because a child's
// real parent is the thread that spawned it, which is not necessarily the
// process's main thread. A file the kernel no longer has (the process or
// the thread exited while the walk ran) is a branch that went with it, not
// a failure: it is skipped, since no operator action depends on the
// reason a vanished process has no children. Every other read failure, and
// every children-file field that is not a process id, is returned for the
// caller to log while the walk continues without that one branch.
func childProcessIDs(procRoot string, processID int) ([]int, []error) {
	taskDirectory := filepath.Join(procRoot, strconv.Itoa(processID), "task")
	entries, err := os.ReadDir(taskDirectory) //nolint:gosec // a /proc path built from a configured root, a numeric pid, and a fixed file name — the kernel owns every component
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, []error{fmt.Errorf("could not read the thread list %s: %w", taskDirectory, err)}
	}
	var children []int
	var failures []error
	for _, entry := range entries {
		childrenPath := filepath.Join(taskDirectory, entry.Name(), "children")
		content, err := os.ReadFile(childrenPath) //nolint:gosec // a /proc path built from a configured root, a numeric pid, and a fixed thread id and file name — the kernel owns every component
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			failures = append(failures, fmt.Errorf("could not read the children file %s: %w", childrenPath, err))
			continue
		}
		for _, field := range strings.Fields(string(content)) {
			child, err := strconv.Atoi(field)
			if err != nil || child <= 0 {
				failures = append(failures, fmt.Errorf("the children file %s carried %q, which is not a process id", childrenPath, field))
				continue
			}
			children = append(children, child)
		}
	}
	return children, failures
}
