//go:build linux

package directorypreparation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/readergroup"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/systemtrees"
)

// Owner is the service account the inference node policy gives a directory
// to. The unit names it; a request never does.
type Owner struct {
	UID int
	GID int
	// Name is the account's name, for the messages.
	Name string
}

// FileContextRules records and removes the persistent SELinux rule for a
// directory and applies it. It is an interface so the tests run on any
// machine; MachineFileContextRules runs semanage and restorecon.
type FileContextRules interface {
	// Enabled reports whether this machine runs SELinux at all.
	Enabled() bool
	// Record makes the rule for directory map it to the container label, and
	// answers whether it changed a rule.
	Record(ctx context.Context, directory string) (bool, error)
	// Apply labels directory itself as its rule says, never what is inside.
	Apply(ctx context.Context, directory string) error
}

// refusal is a request root does not act on: an operator action resolves it.
type refusal struct {
	cause string
	fix   string
}

func (r *refusal) Error() string { return r.cause }

func refuse(fix, format string, arguments ...any) error {
	return &refusal{cause: fmt.Sprintf(format, arguments...), fix: fix}
}

// The next steps a refusal names: the operator chooses another path, in the
// control plane, where the change was made.
const (
	fixChooseAnotherPath = "Under Servers, on the inference node, Model weights directory, enter a path that does not exist yet, for example /data/onprem.ai/model-weights. The inference node creates it."
	fixEmptyOrChoose     = "Empty the directory on the inference node, or choose a path that does not exist yet under Servers, on the inference node, Model weights directory."
)

// ReadCachedFileSetDirectoryRequest reads a request file without following a
// link: the file lives in a directory the service account writes, so a link
// there could point root at any file of the machine.
func ReadCachedFileSetDirectoryRequest(path string) (CachedFileSetDirectoryRequest, error) {
	descriptor, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return CachedFileSetDirectoryRequest{}, fmt.Errorf("the request %s is a symbolic link; a request is a regular file the inference node writes", path)
	}
	if err != nil {
		return CachedFileSetDirectoryRequest{}, fmt.Errorf("could not open the request %s: %w", path, err)
	}
	file := os.NewFile(uintptr(descriptor), path)
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return CachedFileSetDirectoryRequest{}, fmt.Errorf("could not read the request %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return CachedFileSetDirectoryRequest{}, fmt.Errorf("the request %s is not a regular file", path)
	}
	content, err := io.ReadAll(io.LimitReader(file, maximumRequestBytes+1))
	if err != nil {
		return CachedFileSetDirectoryRequest{}, fmt.Errorf("could not read the request %s: %w", path, err)
	}
	if len(content) > maximumRequestBytes {
		return CachedFileSetDirectoryRequest{}, fmt.Errorf("the request %s is larger than %d bytes; a request is two paths and an id", path, maximumRequestBytes)
	}
	// The inference node writes the request and this program reads it, and
	// an update replaces the two at different moments: the programs that run
	// as root first, and they stay when the node's software goes back. So the
	// node of another release can ask, and a field this program does not know
	// is ignored (docs/architecture/updates.md, "What more than one release
	// reads is read tolerantly"). It reaches nothing: the owner, the mode and
	// the label are the policy's.
	var request CachedFileSetDirectoryRequest
	if err := json.NewDecoder(bytes.NewReader(content)).Decode(&request); err != nil {
		return CachedFileSetDirectoryRequest{}, fmt.Errorf("the request %s is not a request to prepare a cached file set directory: %w", path, err)
	}
	if request.RequestID == "" || len(request.RequestID) > maximumRequestIDLength {
		return CachedFileSetDirectoryRequest{}, fmt.Errorf("the request %s names no request_id of at most %d characters", path, maximumRequestIDLength)
	}
	return request, nil
}

// WriteCachedFileSetDirectoryResult writes the answer beside its final path
// and renames it there, so a reader sees a whole answer or none. The staging
// file is created exclusively and never through a link, and handed to root and
// the service account's group (groupID) before the rename: the runtime
// directory is root's, so a file created there is root's group's, and the
// inference node could not read an answer root wrote for it. A negative
// groupID (the account could not be read) leaves the answer root's alone; the
// waiting node then reports that no answer came.
func WriteCachedFileSetDirectoryResult(path string, result CachedFileSetDirectoryResult, groupID int) error {
	content, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("could not render the answer: %w", err)
	}
	staging := path + ".writing"
	if err := os.Remove(staging); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not remove the unfinished answer %s an earlier run left: %w", staging, err)
	}
	file, err := os.OpenFile(staging, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o640)
	if err != nil {
		return fmt.Errorf("could not create the answer %s: %w", staging, err)
	}
	if groupID >= 0 {
		// The owner stays the one that created the file (root, in the unit);
		// only the group changes.
		if err := file.Chown(-1, groupID); err != nil {
			_ = file.Close()
			return fmt.Errorf("could not hand the answer %s to root and the group %d the inference node reads it with: %w", staging, groupID, err)
		}
	}
	if _, err := file.Write(append(content, '\n')); err != nil {
		_ = file.Close()
		return fmt.Errorf("could not write the answer %s: %w", staging, err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("could not write the answer %s to disk: %w", staging, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("could not write the answer %s: %w", staging, err)
	}
	if err := os.Rename(staging, path); err != nil {
		return fmt.Errorf("could not move the answer into place at %s: %w", path, err)
	}
	return nil
}

// PrepareCachedFileSetDirectory acts on one request and answers it. Every
// outcome is an answer: refused for a request root does not act on, failed for
// one it acted on and could not finish, prepared otherwise.
//
// The directory is the service account's, with the reader group
// (readerGroupID) and ReaderGroupDirectoryMode, and what the account already
// keeps inside it is shared with the group (shareContents), so the node's
// containers read the model weights whatever user their image runs as.
func PrepareCachedFileSetDirectory(ctx context.Context, request CachedFileSetDirectoryRequest, owner Owner, readerGroupID int, rules FileContextRules) CachedFileSetDirectoryResult {
	directory := request.CachedFileSetDirectory
	result := CachedFileSetDirectoryResult{RequestID: request.RequestID, CachedFileSetDirectory: directory}
	done, err := prepareCachedFileSetDirectory(ctx, request, owner, readerGroupID, rules)
	result.FinishedAt = time.Now().UTC()
	headline := fmt.Sprintf("Could not prepare %s as the model weights directory.", directory)
	var refused *refusal
	switch {
	case errors.As(err, &refused):
		result.Outcome = OutcomeRefused
		result.Message = headline + "\nCause: " + refused.cause + "\nFix:\n  1. " + refused.fix
	case err != nil:
		result.Outcome = OutcomeFailed
		result.Message = headline + "\nCause: " + err.Error() + "\nFix:\n  1. This is a defect, not a setting. Send the error report to support."
	default:
		result.Outcome = OutcomePrepared
		result.Message = done
	}
	return result
}

func prepareCachedFileSetDirectory(ctx context.Context, request CachedFileSetDirectoryRequest, owner Owner, readerGroupID int, rules FileContextRules) (string, error) {
	directory := request.CachedFileSetDirectory
	if err := checkCachedFileSetDirectoryPath(directory); err != nil {
		return "", err
	}
	file, created, parentDevice, err := openOrCreateDirectory(directory, owner)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	handedOver, changed, err := takeOver(file, directory, created, parentDevice, owner, readerGroupID)
	if err != nil {
		return "", err
	}
	var status syscall.Stat_t
	if err := syscall.Fstat(int(file.Fd()), &status); err != nil {
		return "", fmt.Errorf("could not read %s: %w", directory, err)
	}
	shared, err := shareContents(int(file.Fd()), directory, contentsSharing{
		Owner: owner.UID, Group: readerGroupID, Device: uint64(status.Dev), //nolint:unconvert // as in openOrCreateDirectory
	}, false)
	if err != nil {
		return "", err
	}
	label := ""
	if rules.Enabled() {
		ruleChanged, err := rules.Record(ctx, directory)
		if err != nil {
			return "", err
		}
		// The previous directory's rule is not deleted: the change is not
		// committed when root answers (the node may still refuse it, or stop
		// waiting), and a deleted rule would take the label from the weights
		// the node keeps using at the next relabel. A rule left for a directory
		// no longer used labels nothing anyone mounts.
		if err := rules.Apply(ctx, directory); err != nil {
			return "", err
		}
		if ruleChanged {
			label = " and recorded the SELinux label " + ContainerLabelType + " for it"
		} else {
			label = "; its SELinux label rule " + ContainerLabelType + " was recorded already"
		}
	} else {
		label = "; this machine runs no SELinux, so it needs no label"
	}
	modes := fmt.Sprintf("(%04o, group %s)", readerGroupDirectoryModeBits, readergroup.Name)
	inside := ""
	if shared > 0 {
		inside = fmt.Sprintf("; the group %s may now read %d path(s) inside", readergroup.Name, shared)
	}
	switch {
	case created:
		return fmt.Sprintf("Created %s for %s %s%s%s.", directory, owner.Name, modes, label, inside), nil
	case handedOver:
		return fmt.Sprintf("Gave the empty directory %s to %s %s%s%s.", directory, owner.Name, modes, label, inside), nil
	case changed:
		return fmt.Sprintf("Prepared %s for %s %s%s%s.", directory, owner.Name, modes, label, inside), nil
	default:
		return fmt.Sprintf("%s already belongs to %s %s%s%s.", directory, owner.Name, modes, label, inside), nil
	}
}

// readerGroupDirectoryModeBits is ReaderGroupDirectoryMode as the system calls
// take it (02750).
const readerGroupDirectoryModeBits = 0o750 | syscall.S_ISGID

// checkCachedFileSetDirectoryPath refuses what no request may name, before
// anything on the machine is opened.
func checkCachedFileSetDirectoryPath(directory string) error {
	if directory == "" {
		return refuse(fixChooseAnotherPath, "the request names no directory")
	}
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return refuse(fixChooseAnotherPath, "%q is not an absolute, clean path", directory)
	}
	if tree, found := systemtrees.Find(systemtrees.Linux, directory); found {
		if tree == directory {
			return refuse(fixChooseAnotherPath, "%s is one of the machine's own system directories", directory)
		}
		return refuse(fixChooseAnotherPath, "%s is inside the machine's own system directory %s", directory, tree)
	}
	for _, top := range topDirectories {
		if directory == top {
			return refuse(fixChooseAnotherPath, "%s is a top directory other programs share; a directory below it, such as %s/models, can be used", directory, top)
		}
	}
	return nil
}

// openOrCreateDirectory opens the directory one component at a time, each
// relative to the one before and never through a link, so no link can be put
// on the path between the check and the change. A missing component is
// created as root's, 0755; created says whether the directory itself was, and
// parentDevice is the file system its parent is on.
func openOrCreateDirectory(directory string, owner Owner) (*os.File, bool, uint64, error) {
	parent, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, false, 0, fmt.Errorf("could not open the root directory: %w", err)
	}
	components := strings.Split(strings.TrimPrefix(directory, "/"), "/")
	walked := ""
	created := false
	insideAccountTree := false
	var parentDevice uint64
	for index, name := range components {
		var parentStatus syscall.Stat_t
		if err := syscall.Fstat(parent, &parentStatus); err != nil {
			_ = syscall.Close(parent)
			return nil, false, 0, fmt.Errorf("could not read %s: %w", parentPath(walked), err)
		}
		parentDevice = uint64(parentStatus.Dev) //nolint:unconvert // Dev is uint64 on amd64 and arm64 alike; the conversion keeps other architectures building
		// Every directory on the path belongs to root or to the service account:
		// a directory created inside another account's tree would put the
		// service account's files where that account, or a program it runs,
		// reads them.
		if int(parentStatus.Uid) == owner.UID {
			insideAccountTree = true
		}
		if parentStatus.Uid != 0 && int(parentStatus.Uid) != owner.UID {
			_ = syscall.Close(parent)
			return nil, false, 0, refuse(fixChooseAnotherPath, "%s belongs to %s; the model weights directory is on a path only root and the inference node own",
				parentPath(walked), accountName(int(parentStatus.Uid)))
		}
		walked += "/" + name
		last := index == len(components)-1
		next, err := openDirectoryAt(parent, name)
		if errors.Is(err, syscall.ENOENT) {
			// Inside this product's own root trees a directory is created only
			// below one the account owns (its data directory), never beside
			// root's record, cache or programs.
			if tree, found := systemtrees.Find(rootOwnedProductTrees, walked); found && !insideAccountTree {
				_ = syscall.Close(parent)
				return nil, false, 0, refuse(fixChooseAnotherPath, "%s is inside %s, where root keeps this product's own files; a directory there is created only inside the inference node's data directory", directory, tree)
			}
			mkdirErr := syscall.Mkdirat(parent, name, 0o755)
			if mkdirErr != nil && !errors.Is(mkdirErr, syscall.EEXIST) {
				_ = syscall.Close(parent)
				return nil, false, 0, fmt.Errorf("could not create %s: %w", walked, mkdirErr)
			}
			createdHere := mkdirErr == nil
			created = createdHere && last
			next, err = openDirectoryAt(parent, name)
			if err == nil && createdHere {
				// The mode is set on the descriptor: the process's umask must
				// not decide whether the engine processes can traverse it.
				// Only a component this run created: one another process made
				// at the same moment keeps what it was given.
				if chmodErr := syscall.Fchmod(next, 0o755); chmodErr != nil {
					_ = syscall.Close(next)
					_ = syscall.Close(parent)
					return nil, false, 0, fmt.Errorf("could not set the mode of %s: %w", walked, chmodErr)
				}
			}
		}
		_ = syscall.Close(parent)
		switch {
		case errors.Is(err, syscall.ELOOP):
			return nil, false, 0, refuse(fixChooseAnotherPath, "%s is a symbolic link; the model weights directory is a path without links", walked)
		case errors.Is(err, syscall.ENOTDIR):
			return nil, false, 0, refuse(fixChooseAnotherPath, "%s exists and is not a directory", walked)
		case err != nil:
			return nil, false, 0, fmt.Errorf("could not open %s: %w", walked, err)
		}
		parent = next
	}
	return os.NewFile(uintptr(parent), directory), created, parentDevice, nil
}

// openDirectoryAt opens one component without following a link. O_DIRECTORY
// is left out on purpose: with it, Linux answers a link with ENOTDIR, the same
// answer as for a file, and the two need their own reasons. Without it a link
// answers ELOOP, and the type of what opened is read from the descriptor;
// O_NONBLOCK keeps a FIFO on the path from holding the open.
// parentPath is the path walked so far, "/" before the first component.
func parentPath(walked string) string {
	if walked == "" {
		return "/"
	}
	return walked
}

func openDirectoryAt(parent int, name string) (int, error) {
	descriptor, err := syscall.Openat(parent, name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	var status syscall.Stat_t
	if err := syscall.Fstat(descriptor, &status); err != nil {
		_ = syscall.Close(descriptor)
		return -1, err
	}
	if status.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		_ = syscall.Close(descriptor)
		return -1, syscall.ENOTDIR
	}
	return descriptor, nil
}

// takeOver gives the directory to the service account, on the descriptor
// already open. Root never gives away another account's data: a directory the
// account owns already, or one this run created, is the account's; an existing
// directory owned by root is taken only when it is empty and the top of a
// mounted file system (an empty disk at /data or /mnt/models); anything else is
// refused. The container admission control lets a container mount what the
// account owns, so a directory handed over is handed to every model container,
// and an empty directory root owns elsewhere is often one a root service reads
// (/var/spool/cron), which the account must never be able to fill.
//
// The directory gets the reader group and ReaderGroupDirectoryMode. It answers
// whether root's empty directory was handed over, and whether anything changed.
func takeOver(file *os.File, directory string, created bool, parentDevice uint64, owner Owner, readerGroupID int) (bool, bool, error) {
	var status syscall.Stat_t
	if err := syscall.Fstat(int(file.Fd()), &status); err != nil {
		return false, false, fmt.Errorf("could not read the owner of %s: %w", directory, err)
	}
	alreadyRight := int(status.Uid) == owner.UID && int(status.Gid) == readerGroupID && status.Mode&0o7777 == readerGroupDirectoryModeBits
	if alreadyRight {
		return false, false, nil
	}
	handedOver := false
	if !created && int(status.Uid) != owner.UID {
		if int(status.Uid) != 0 {
			return false, false, refuse(fixEmptyOrChoose, "%s belongs to %s; the inference node takes only a new directory, or an empty one root or the inference node owns", directory, accountName(int(status.Uid)))
		}
		names, err := file.Readdirnames(1)
		if err != nil && !errors.Is(err, io.EOF) {
			return false, false, fmt.Errorf("could not read whether %s is empty: %w", directory, err)
		}
		if len(names) > 0 {
			return false, false, refuse(fixEmptyOrChoose, "%s is not empty; the inference node takes only a new directory, or an empty one", directory)
		}
		if uint64(status.Dev) == parentDevice { //nolint:unconvert // as above
			return false, false, refuse(fixChooseAnotherPath, "%s is an existing directory of the machine's own; the inference node takes a new directory, or the empty top directory of a mounted disk", directory)
		}
		handedOver = true
	}
	if err := syscall.Fchown(int(file.Fd()), owner.UID, readerGroupID); err != nil {
		return false, false, fmt.Errorf("could not give %s to %s and the group %s (%d:%d): %w", directory, owner.Name, readergroup.Name, owner.UID, readerGroupID, err)
	}
	if err := syscall.Fchmod(int(file.Fd()), readerGroupDirectoryModeBits); err != nil {
		return false, false, fmt.Errorf("could not set the mode of %s to %04o: %w", directory, readerGroupDirectoryModeBits, err)
	}
	return handedOver, true, nil
}

// accountName names a user id the way an operator knows it: its name and id,
// or the id alone for an id no account of the machine has.
func accountName(uid int) string {
	account, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return "the user id " + strconv.Itoa(uid)
	}
	return "the account " + account.Username + " (user id " + strconv.Itoa(uid) + ")"
}

// MachineFileContextRules runs semanage and restorecon, as the installer does
// for the default directory.
type MachineFileContextRules struct{}

// Enabled reports whether this machine runs SELinux: the root directory
// carries a security context.
func (MachineFileContextRules) Enabled() bool {
	return MachineSELinux{AreaRoot: "/"}.Enabled()
}

// Record asks the machine's policy for the rule first, and adds or changes it
// only when it is missing or names another label: semanage answers an existing
// rule differently from one release to the next, and its list reads the same
// in all of them.
func (MachineFileContextRules) Record(ctx context.Context, directory string) (bool, error) {
	spec := ContainerFileContextSpec(directory)
	action := "-a"
	for _, candidate := range ContainerFileContextSpecs(directory) {
		labelType, recorded, err := localFileContextRule(ctx, candidate)
		if err != nil {
			return false, err
		}
		if recorded && labelType == ContainerLabelType {
			return false, nil
		}
		if recorded && candidate == spec {
			action = "-m"
		}
	}
	if output, err := run(ctx, "semanage", "fcontext", action, "-t", ContainerLabelType, spec); err != nil {
		return false, fmt.Errorf("could not record the SELinux label rule for %s: %s", directory, commandReason(output, err))
	}
	return true, nil
}

// Apply labels the directory itself, never what is inside it.
func (MachineFileContextRules) Apply(ctx context.Context, directory string) error {
	if output, err := run(ctx, "restorecon", directory); err != nil {
		return fmt.Errorf("the SELinux label rule for %s was recorded, but the label could not be applied: %s", directory, commandReason(output, err))
	}
	return nil
}

// localFileContextRule finds the persistent rule recorded for spec in
// `semanage fcontext -l -C -n`: one rule per line, the spec, the file type,
// and the label ("<spec>  all files  system_u:object_r:<type>:s0").
func localFileContextRule(ctx context.Context, spec string) (string, bool, error) {
	output, err := run(ctx, "semanage", "fcontext", "-l", "-C", "-n")
	if errors.Is(err, exec.ErrNotFound) {
		return "", false, refuse("Install the package policycoreutils-python-utils on the inference node (sudo dnf install policycoreutils-python-utils), then change the directory again.",
			"this machine runs SELinux, so the model weights need a label rule, and it has no semanage to record one")
	}
	if err != nil {
		return "", false, fmt.Errorf("could not list the SELinux label rules: %s", commandReason(output, err))
	}
	for _, line := range strings.Split(output, "\n") {
		if !strings.HasPrefix(line, spec+" ") {
			continue
		}
		fields := strings.Fields(line)
		label := strings.Split(fields[len(fields)-1], ":")
		if len(label) >= 3 {
			return label[2], true, nil
		}
		return "", true, nil
	}
	return "", false, nil
}

func run(ctx context.Context, name string, arguments ...string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	output, err := exec.CommandContext(ctx, path, arguments...).CombinedOutput()
	return string(output), err
}

// commandReason is a command's own words, or its error when it said nothing.
func commandReason(output string, err error) string {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return err.Error()
	}
	return trimmed + " (" + err.Error() + ")"
}
