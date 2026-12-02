// The host process tree walk's own pins: the kernel children-file
// recursion (root, children, grandchildren, a child spawned by a worker
// thread), the best-effort rules (a branch whose /proc read failed is
// logged and skipped, never zeroing the tree; a vanished process is a
// branch that went with it), and the bounds (a visited set against cycles,
// a depth bound, a process bound). The walk is fabricated here over a
// temporary /proc root — the same fixture pattern the compute-device
// process inspection uses — except one test that walks the real kernel's
// children files over a process tree this test spawns, so the parser is
// pinned against what /proc actually writes.
package containers

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/processgroup"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

// writeChildrenFile fabricates one thread's children file exactly as the
// kernel writes it: a space-separated list of child process ids.
func writeChildrenFile(t *testing.T, procRoot string, processID, threadID int, children string) {
	t.Helper()
	directory := filepath.Join(procRoot, strconv.Itoa(processID), "task", strconv.Itoa(threadID))
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatalf("could not fabricate %s: %v", directory, err)
	}
	path := filepath.Join(directory, "children")
	if err := os.WriteFile(path, []byte(children), 0o644); err != nil {
		t.Fatalf("could not fabricate %s: %v", path, err)
	}
}

// capturingLogger returns a logger over a buffer the test asserts on, so
// the walk's honest-failure logs are pinned, not just tolerated.
func capturingLogger(t *testing.T) (*slog.Logger, *bytes.Buffer) {
	t.Helper()
	buffer := &bytes.Buffer{}
	return slog.New(slog.NewTextHandler(buffer, nil)), buffer
}

// waitUntilSpawnedPIDFile polls for a process id file one spawned shell
// writes: command.Start returns before the shell has forked anything, so
// the reader waits for the writer instead of racing it.
func waitUntilSpawnedPIDFile(t *testing.T, path string) int {
	t.Helper()
	// The writer publishes the file by rename, so its presence means the
	// record is complete: a malformed record is the writer's defect, not a
	// read that came too early, and fails with what was read.
	var content []byte
	testwait.Eventually(t, func() bool {
		read, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		content = read
		return true
	}, "the spawned process id file "+path)
	processID, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil {
		t.Fatalf("the spawned process id file %s holds %q, not a process id: %v", path, content, err)
	}
	return processID
}

// TestHostProcessTreeWalksTheKernelChildrenFiles pins the walk's shape
// over a fabricated /proc: the root, its children, a grandchild at depth
// two, and a child spawned by a WORKER THREAD (listed under the spawning
// thread's children file, not the main thread's) — every descendant
// collected, sorted ascending.
func TestHostProcessTreeWalksTheKernelChildrenFiles(t *testing.T) {
	root := t.TempDir()
	// The container's init (100) with two children; the engine core (300)
	// itself spawned a worker (400), and the python3 parent (200) spawned
	// its engine core through a worker thread (tid 201).
	writeChildrenFile(t, root, 100, 100, "200 300")
	writeChildrenFile(t, root, 200, 201, "400")
	writeChildrenFile(t, root, 300, 300, "500")

	tree := hostProcessTree(root, 100, nil)
	want := []int{100, 200, 300, 400, 500}
	if len(tree) != len(want) {
		t.Fatalf("tree = %v, want %v", tree, want)
	}
	for index, processID := range want {
		if tree[index] != processID {
			t.Fatalf("tree = %v, want %v", tree, want)
		}
	}
}

// TestHostProcessTreeIsTheRootAloneWhenNothingBeyondItIsReadable: a root
// whose /proc entry does not exist (it exited between the Docker inspect
// and the walk) still yields the root alone — today's single-process
// attribution — never an empty tree that would attribute nothing.
func TestHostProcessTreeIsTheRootAloneWhenNothingBeyondItIsReadable(t *testing.T) {
	root := t.TempDir()
	tree := hostProcessTree(root, 2254517, nil)
	if len(tree) != 1 || tree[0] != 2254517 {
		t.Fatalf("tree = %v, want the root alone", tree)
	}
}

// TestHostProcessTreeReturnsNothingForANonRunningRoot: Docker's State.Pid
// is 0 for a container that is not running, and the walk answers nil —
// no join keys at all.
func TestHostProcessTreeReturnsNothingForANonRunningRoot(t *testing.T) {
	if tree := hostProcessTree(t.TempDir(), 0, nil); tree != nil {
		t.Fatalf("tree = %v, want nil", tree)
	}
}

// TestHostProcessTreeAReadFailureOnOneBranchDoesNotZeroTheTree pins the
// live fix's honesty rule: the branch whose thread list could not be read
// (here /proc/300/task is a file, so ReadDir fails with something other
// than "not there") is logged with the complete reason and skipped — its
// own descendants are unknowable — while the rest of the tree is still
// collected: the failed branch's process itself (its parent's children
// file named it), the readable sibling, and that sibling's child.
func TestHostProcessTreeAReadFailureOnOneBranchDoesNotZeroTheTree(t *testing.T) {
	root := t.TempDir()
	writeChildrenFile(t, root, 100, 100, "200 300")
	writeChildrenFile(t, root, 200, 200, "250")
	// /proc/300/task is a file: reading it as a directory fails, so
	// whatever 300 spawned is lost with that one branch.
	taskAsFile := filepath.Join(root, "300", "task")
	if err := os.MkdirAll(filepath.Dir(taskAsFile), 0o755); err != nil {
		t.Fatalf("could not fabricate /proc/300: %v", err)
	}
	if err := os.WriteFile(taskAsFile, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("could not fabricate the unreadable thread list: %v", err)
	}
	logger, logBuffer := capturingLogger(t)

	tree := hostProcessTree(root, 100, logger)
	want := []int{100, 200, 250, 300}
	if len(tree) != len(want) {
		t.Fatalf("tree = %v, want %v (the failed branch's descendants lost, the rest kept)", tree, want)
	}
	for index, processID := range want {
		if tree[index] != processID {
			t.Fatalf("tree = %v, want %v", tree, want)
		}
	}
	if !strings.Contains(logBuffer.String(), strconv.Itoa(300)) ||
		!strings.Contains(logBuffer.String(), "could not read the thread list") {
		t.Fatalf("the branch failure was not logged with its reason: %q", logBuffer.String())
	}
}

// TestHostProcessTreeReportsAMalformedChildrenFileAndReadsAroundIt: a
// children file whose content is not process ids is logged and skipped
// field by field, and a well-formed field in the same file is still
// collected.
func TestHostProcessTreeReportsAMalformedChildrenFileAndReadsAroundIt(t *testing.T) {
	root := t.TempDir()
	writeChildrenFile(t, root, 100, 100, "200 not-a-pid -1")
	logger, logBuffer := capturingLogger(t)

	tree := hostProcessTree(root, 100, logger)
	if len(tree) != 2 || tree[0] != 100 || tree[1] != 200 {
		t.Fatalf("tree = %v, want the root and the well-formed child", tree)
	}
	if !strings.Contains(logBuffer.String(), "not-a-pid") ||
		!strings.Contains(logBuffer.String(), "which is not a process id") {
		t.Fatalf("the malformed field was not logged: %q", logBuffer.String())
	}
}

// TestHostProcessTreeBreaksACycleWithTheVisitedSet: a fabricated cycle
// (each process listing the other as its child) must not spin the walk —
// the visited set stops it, and the tree is the two processes once each.
func TestHostProcessTreeBreaksACycleWithTheVisitedSet(t *testing.T) {
	root := t.TempDir()
	writeChildrenFile(t, root, 100, 100, "200")
	writeChildrenFile(t, root, 200, 200, "100")

	tree := hostProcessTree(root, 100, nil)
	if len(tree) != 2 || tree[0] != 100 || tree[1] != 200 {
		t.Fatalf("tree = %v, want each cycle member once", tree)
	}
}

// TestHostProcessTreeStopsAtTheDepthBound: a chain deeper than the depth
// bound is walked only to the bound, and the stop is logged — the
// descendants beyond it fall to the residual, and an operator deserves to
// know the attribution was truncated.
func TestHostProcessTreeStopsAtTheDepthBound(t *testing.T) {
	root := t.TempDir()
	// A chain 100 → 101 → …, one process per depth, far past the bound.
	chainLength := hostProcessTreeDepthLimit + 16
	for processID := 100; processID < 100+chainLength; processID++ {
		writeChildrenFile(t, root, processID, processID, strconv.Itoa(processID+1))
	}
	logger, logBuffer := capturingLogger(t)

	tree := hostProcessTree(root, 100, logger)
	// The root is depth 0, so the tree carries the root plus one process
	// per depth level up to the bound.
	if len(tree) != hostProcessTreeDepthLimit+1 {
		t.Fatalf("tree length = %d, want the depth-bounded %d", len(tree), hostProcessTreeDepthLimit+1)
	}
	if tree[len(tree)-1] != 100+hostProcessTreeDepthLimit {
		t.Fatalf("the deepest collected process = %d, want %d",
			tree[len(tree)-1], 100+hostProcessTreeDepthLimit)
	}
	if !strings.Contains(logBuffer.String(), "depth bound") {
		t.Fatalf("the depth bound was not logged: %q", logBuffer.String())
	}
}

// TestHostProcessTreeStopsAtTheProcessBound: a tree wider than the process
// bound (one children file naming thousands of processes) is walked only
// to the bound, and the stop is logged once.
func TestHostProcessTreeStopsAtTheProcessBound(t *testing.T) {
	root := t.TempDir()
	fields := make([]string, 0, hostProcessTreeProcessLimit+512)
	for processID := 1000; processID < 1000+hostProcessTreeProcessLimit+512; processID++ {
		fields = append(fields, strconv.Itoa(processID))
	}
	writeChildrenFile(t, root, 100, 100, strings.Join(fields, " "))
	logger, logBuffer := capturingLogger(t)

	tree := hostProcessTree(root, 100, logger)
	if len(tree) != hostProcessTreeProcessLimit {
		t.Fatalf("tree length = %d, want the process-bounded %d", len(tree), hostProcessTreeProcessLimit)
	}
	if !strings.Contains(logBuffer.String(), "process bound") {
		t.Fatalf("the process bound was not logged: %q", logBuffer.String())
	}
}

// TestHostProcessTreeWalksTheRealKernelChildrenFiles pins the walk against
// the kernel itself: a real process tree this test spawns (an engine-like
// root with two children, one of which itself spawned a grandchild) is
// collected from the real /proc children files, and a vanished process
// contributes no descendants without any failure being logged.
func TestHostProcessTreeWalksTheRealKernelChildrenFiles(t *testing.T) {
	if _, err := os.Stat(defaultProcRoot); err != nil {
		t.Skipf("no %s on this platform, so the real kernel children files cannot be walked: %v", defaultProcRoot, err)
	}
	pidsDirectory := t.TempDir()
	// The root process: a shell that backgrounds a sleep (child 1), a
	// nested shell (child 2) that itself backgrounds a sleep (the
	// grandchild), writing every spawned process id where the test reads
	// it, then waits — the shape of a container init whose VRAM holder is
	// a child and a grandchild, not itself.
	script := "sleep 30 & echo $! > " + filepath.Join(pidsDirectory, "child-1.tmp") + " && mv " + filepath.Join(pidsDirectory, "child-1.tmp") + " " + filepath.Join(pidsDirectory, "child-1") +
		"; sh -c 'sleep 30 & echo $! > " + filepath.Join(pidsDirectory, "grandchild.tmp") + " && mv " + filepath.Join(pidsDirectory, "grandchild.tmp") + " " + filepath.Join(pidsDirectory, "grandchild") +
		"; wait' & echo $! > " + filepath.Join(pidsDirectory, "child-2.tmp") + " && mv " + filepath.Join(pidsDirectory, "child-2.tmp") + " " + filepath.Join(pidsDirectory, "child-2") +
		"; wait"
	//nolint:gosec,noctx // the test's own fixed script over /bin/sh; the tree deliberately outlives any launch context and is torn down by the process-group kill in the cleanup
	command := exec.Command("sh", "-c", script)
	command.SysProcAttr = processgroup.Attr()
	if err := command.Start(); err != nil {
		t.Fatalf("could not spawn the process tree: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		_ = command.Wait()
	})
	rootPID := command.Process.Pid
	firstChild := waitUntilSpawnedPIDFile(t, filepath.Join(pidsDirectory, "child-1"))
	secondChild := waitUntilSpawnedPIDFile(t, filepath.Join(pidsDirectory, "child-2"))
	grandchild := waitUntilSpawnedPIDFile(t, filepath.Join(pidsDirectory, "grandchild"))

	logger, logBuffer := capturingLogger(t)
	tree := hostProcessTree(defaultProcRoot, rootPID, logger)
	byPID := map[int]bool{}
	for _, processID := range tree {
		byPID[processID] = true
	}
	if !byPID[rootPID] || !byPID[firstChild] || !byPID[secondChild] || !byPID[grandchild] {
		t.Fatalf("tree = %v, want the root %d, children %d/%d, and grandchild %d",
			tree, rootPID, firstChild, secondChild, grandchild)
	}
	if logBuffer.Len() != 0 {
		t.Fatalf("the real walk logged failures it should not have: %q", logBuffer.String())
	}

	// A vanished branch: a process that exits before the walk contributes
	// no descendants, and its absence is not a failure to log — the branch
	// went with it.
	//nolint:gosec,noctx // the test's own fixed /bin/true, already exited by the time it is walked
	shortLived := exec.Command("true")
	if err := shortLived.Run(); err != nil {
		t.Fatalf("could not spawn the short-lived process: %v", err)
	}
	tree = hostProcessTree(defaultProcRoot, shortLived.Process.Pid, logger)
	if len(tree) == 0 || tree[0] != shortLived.Process.Pid {
		t.Fatalf("tree for a vanished root = %v, want the root alone", tree)
	}
	if logBuffer.Len() != 0 {
		t.Fatalf("a vanished process was logged as a failure: %q", logBuffer.String())
	}
}
