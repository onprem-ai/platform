// The ownership model the root commands' tests run under
// (docs/architecture/inference-node-file-layout.md, L1 and L2). The tests
// run unprivileged, so every file belongs to the test user whoever "wrote"
// it; the model therefore records who each file would belong to on a real
// machine, by the identity of the write that created it:
//
//   - a write inside a step run as the service account (the in-process
//     service account below runs the real step functions) creates files the
//     service account owns;
//   - `chown -h <account>:<group> <path>` through the command runner gives
//     that one path to the account (the installer's empty top directories);
//   - every other new file in a service-owned tree was created by root.
//
// A file is identified by its device and inode, the way the kernel keeps an
// owner: a rename keeps it, a new file (an atomic write's temporary file
// renamed into place) is a new identity. The fixture's own setup stands for
// what the service account wrote before the command ran (adoptExisting).
package main

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
)

const (
	ownerServiceAccount = "service-account"
	ownerRoot           = "root"
)

type fileIdentity struct {
	device uint64
	inode  uint64
}

// ownershipLedger is the model: who owns every file identity it has seen.
type ownershipLedger struct {
	mu      sync.Mutex
	root    string
	account string
	trees   []string
	owner   map[fileIdentity]string
	// steps lists the steps run as the service account, in order.
	steps []string
}

func newOwnershipLedger(root string, layout installer.Layout) *ownershipLedger {
	return &ownershipLedger{
		root:    root,
		account: layout.ServiceAccount + ":" + layout.ServiceGroup,
		trees:   layout.ServiceOwnedTrees(),
		owner:   map[fileIdentity]string{},
	}
}

func identityOf(info fs.FileInfo) (fileIdentity, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileIdentity{}, false
	}
	return fileIdentity{device: uint64(stat.Dev), inode: stat.Ino}, true //nolint:unconvert,gosec // Dev is uint64 on linux and int32 on darwin
}

// walk visits every path in every service-owned tree, the tree's top
// directory included, never following a link.
func (l *ownershipLedger) walk(visit func(path string, identity fileIdentity)) {
	for _, tree := range l.trees {
		top := filepath.Join(l.root, tree)
		_ = filepath.WalkDir(top, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // a tree that does not exist yet has nothing to own
			}
			info, infoErr := os.Lstat(path)
			if infoErr != nil {
				return nil //nolint:nilerr // removed while walking: nothing to own
			}
			if identity, ok := identityOf(info); ok {
				visit(path, identity)
			}
			return nil
		})
	}
}

// adoptExisting records everything in the service trees now as the service
// account's: the fixture's setup stands for what the node wrote before.
func (l *ownershipLedger) adoptExisting() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.walk(func(_ string, identity fileIdentity) { l.owner[identity] = ownerServiceAccount })
}

// attributeUnseenToRoot is a checkpoint: identities that are gone are
// forgotten (so a reused inode number is a new file), and every file not
// seen before is recorded as root's: it appeared outside a step and
// outside a chown. Checkpoints run around every step and every command the
// installer runs, which keeps the window for an inode reuse between two of
// them to one root operation.
func (l *ownershipLedger) attributeUnseenToRoot() {
	present := l.snapshot()
	for identity := range l.owner {
		if !present[identity] {
			delete(l.owner, identity)
		}
	}
	for identity := range present {
		if _, seen := l.owner[identity]; !seen {
			l.owner[identity] = ownerRoot
		}
	}
}

func (l *ownershipLedger) snapshot() map[fileIdentity]bool {
	seen := map[fileIdentity]bool{}
	l.walk(func(_ string, identity fileIdentity) { seen[identity] = true })
	return seen
}

// RunStep runs the real step in this process and records every file it
// created as the service account's.
func (l *ownershipLedger) RunStep(ctx context.Context, step string, input []byte, stdout, _ io.Writer) ([]byte, error) {
	l.mu.Lock()
	l.attributeUnseenToRoot()
	before := l.snapshot()
	l.steps = append(l.steps, step)
	l.mu.Unlock()
	envelope := installer.ExecuteStep(ctx, step, input, stdout, serviceAccountSteps, classifyStepFailure)
	l.mu.Lock()
	for identity := range l.snapshot() {
		if !before[identity] {
			l.owner[identity] = ownerServiceAccount
		}
	}
	l.mu.Unlock()
	return envelope.Answer()
}

// ranStep says whether a step ran as the service account.
func (l *ownershipLedger) ranStep(step string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, ran := range l.steps {
		if ran == step {
			return true
		}
	}
	return false
}

// ownershipRunner sees every command the installer runs and applies a
// non-recursive chown to the model. A recursive chown is recorded too, and
// the invariant refuses it: no handover may remain.
type ownershipRunner struct {
	inner          installer.Runner
	ledger         *ownershipLedger
	recursiveChown []string
}

func (r *ownershipRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	r.ledger.mu.Lock()
	r.ledger.attributeUnseenToRoot()
	r.ledger.mu.Unlock()
	output, err := r.inner.Run(ctx, name, args...)
	if err != nil || name != "chown" || len(args) < 2 {
		return output, err
	}
	for _, arg := range args {
		if arg == "-R" {
			r.ledger.mu.Lock()
			r.recursiveChown = append(r.recursiveChown, strings.Join(args, " "))
			r.ledger.mu.Unlock()
			return output, err
		}
	}
	if args[len(args)-2] != r.ledger.account {
		return output, err
	}
	if info, statErr := os.Lstat(args[len(args)-1]); statErr == nil {
		if identity, ok := identityOf(info); ok {
			r.ledger.mu.Lock()
			r.ledger.owner[identity] = ownerServiceAccount
			r.ledger.mu.Unlock()
		}
	}
	return output, err
}

// rootPrograms are the programs that run as root; none may live in a
// service-owned tree.
var rootPrograms = []string{"container-admission-control", "collect-machine-identity", "directory-preparation", "update-root-programs"}

// violations lists every break of one owner per tree: a path in a
// service-owned tree that is not the service account's, a recursive
// ownership change, a program that runs as root stored in a service-owned
// tree. The list of allowed exceptions is empty.
func (l *ownershipLedger) violations(runner *ownershipRunner) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.attributeUnseenToRoot()
	var found []string
	l.walk(func(path string, identity fileIdentity) {
		relative := strings.TrimPrefix(path, l.root)
		if owner := l.owner[identity]; owner != ownerServiceAccount {
			found = append(found, relative+" is owned by "+owner)
		}
		for _, program := range rootPrograms {
			if filepath.Base(path) == program {
				found = append(found, relative+" is a program that runs as root, stored in a tree the service account owns")
			}
		}
	})
	for _, call := range runner.recursiveChown {
		found = append(found, "a recursive ownership change ran: chown "+call)
	}
	sort.Strings(found)
	return found
}

// assertOneOwnerPerTree fails the test on any violation.
func (l *ownershipLedger) assertOneOwnerPerTree(t *testing.T, runner *ownershipRunner, command string) {
	t.Helper()
	if found := l.violations(runner); len(found) > 0 {
		t.Fatalf("after %s, the service-owned trees break one owner per tree:\n  %s", command, strings.Join(found, "\n  "))
	}
}

// assertServiceOwned checks the positive half of the same rule: a directory the
// layout gives to the service account really is its account's, and not because
// root wrote something in it and called it even. A directory the installer
// created and handed over empty counts; one root filled does not, because the
// files inside it keep their own identities and stay in the walk above.
func (l *ownershipLedger) assertServiceOwned(t *testing.T, path, why string) {
	t.Helper()
	full := filepath.Join(l.root, path)
	info, err := os.Lstat(full)
	if err != nil {
		t.Fatalf("%s, %s, is not there: %v", path, why, err)
	}
	identity, ok := identityOf(info)
	if !ok {
		t.Fatalf("%s has no device and inode to record an owner under", path)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.attributeUnseenToRoot()
	if owner := l.owner[identity]; owner != ownerServiceAccount {
		t.Fatalf("%s is owned by %s, want the service account: %s", path, owner, why)
	}
}
