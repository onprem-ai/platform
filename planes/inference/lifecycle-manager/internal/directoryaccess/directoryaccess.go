// Package directoryaccess answers whether this inference node can write a
// directory it depends on, and when it cannot, why, in operator words with
// the next step (docs/architecture/inference-node-file-layout.md, L7).
//
// The answer comes from a real write: a probe file is created and removed.
// A refusal is classified by its cause, because each cause has its own fix:
//
//   - wrong owner or mode: the owner and mode found, and the command that
//     gives the directory to the account the node runs as;
//   - read-only filesystem: the mount, which must be writable;
//   - no space left: the path and the free space there;
//   - permission denied although owner and mode allow the write: a security
//     policy (SELinux, AppArmor) is denying it, with the SELinux mode when
//     the machine has SELinux.
//
// Every finding is an expected failure: an operator action resolves it.
package directoryaccess

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// cause is the stable vocabulary of why a directory cannot be written; it
// travels in a finding's Context["cause"].
type cause string

const (
	// causeOwnership is the owner or the mode keeping the node's account out.
	causeOwnership cause = "ownership"
	// causeReadOnlyFilesystem is a directory on a read-only mount.
	causeReadOnlyFilesystem cause = "read-only-filesystem"
	// causeNoSpace is a full filesystem (or the account's quota).
	causeNoSpace cause = "no-space"
	// causeSecurityPolicy is a write owner and mode allow, refused anyway:
	// a mandatory access control policy denies it.
	causeSecurityPolicy cause = "security-policy"
	// causeOther is a reason none of the above names; the system's own
	// words carry it.
	causeOther cause = "other"
)

// Code is the stable error code every finding carries.
const Code = "inference-node-directory-not-writable"

// Finding is one directory the node cannot write, with the operator's next
// step in Message and the facts behind it in Context.
type Finding struct {
	// Path is the directory the node needs to write.
	Path string
	// Purpose names the directory in operator words ("data directory").
	Purpose string
	Cause   cause
	// Message is the complete operator-facing text: what cannot be written,
	// why, and the next step.
	Message string
	// Context carries the facts the message was built from (owner, mode,
	// mount, free bytes, the system's error), for the error report.
	Context map[string]string
}

func (f *Finding) Error() string { return f.Message }

// account is the identity the node runs as, by name, for the fix command.
type account struct {
	UID       uint32
	GID       uint32
	User      string
	Group     string
	GroupIDs  []uint32
	Supported bool
}

// seams the tests replace; production reads the machine.
var (
	currentAccount  = processAccount
	ownerOf         = statOwner
	mountPointOf    = mountPoint
	freeBytesAt     = freeBytes
	selinuxModeRead = readSELinuxMode
	lookupUserName  = userName
	lookupGroupName = groupName
)

// probeName is the probe file's name prefix: an impossible name for anything
// the node stores, so a probe left behind by a crash is recognizable.
const probeName = ".onprem-ai-write-probe-"

// Probe checks that directory can be written by creating and removing a
// probe file in it; a directory that does not exist yet is created first,
// the way the node creates it on first use. Nil means writable.
func Probe(directory, purpose string) *Finding {
	if err := os.MkdirAll(directory, 0o750); err != nil {
		return classify(nearestExisting(directory), purpose, err)
	}
	probe, err := os.CreateTemp(directory, probeName+"*")
	if err != nil {
		return classify(directory, purpose, err)
	}
	name := probe.Name()
	_, writeErr := probe.Write([]byte("probe"))
	closeErr := probe.Close()
	removeErr := os.Remove(name)
	for _, err := range []error{writeErr, closeErr, removeErr} {
		if err != nil {
			return classify(directory, purpose, err)
		}
	}
	return nil
}

// ForeignEntries lists the entries directly inside directory that are not
// owned by the account the node runs as: a file root left there (a database
// journal written by a command run as root, say) is not writable by the node
// even when the directory itself is. Each is one ownership finding naming
// the directory. A directory that cannot be listed answers no entries: the
// probe of the directory itself reports that.
func ForeignEntries(directory, purpose string) *Finding {
	node := currentAccount()
	if !node.Supported {
		return nil
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil //nolint:nilerr // an unlistable directory is the probe's finding, reported there with its reason
	}
	var foreign []string
	for _, entry := range entries {
		owner, ok := ownerOf(filepath.Join(directory, entry.Name()))
		if ok && owner.uid != node.UID {
			foreign = append(foreign, fmt.Sprintf("%s (owned by %s)", entry.Name(), describeOwner(owner)))
		}
	}
	if len(foreign) == 0 {
		return nil
	}
	sort.Strings(foreign)
	return &Finding{
		Path: directory, Purpose: purpose, Cause: causeOwnership,
		Message: fmt.Sprintf(
			"This inference node cannot change everything in its %s %s: %s belong to another account than %s, "+
				"the account the inference node runs as. Run on the inference node: %s, then restart the inference node service.",
			purpose, directory, strings.Join(foreign, ", "), node.User, chownCommand(node, directory)),
		Context: map[string]string{"path": directory, "cause": string(causeOwnership), "foreign_entries": strings.Join(foreign, ", ")},
	}
}

// classify explains why writing in directory failed with err. The caller
// names the directory the write went to, never the file, because the fix is
// on the directory.
func classify(directory, purpose string, err error) *Finding {
	finding := &Finding{
		Path:    directory,
		Purpose: purpose,
		Context: map[string]string{"path": directory, "error": err.Error()},
	}
	node := currentAccount()
	owner, ownerKnown := ownerOf(directory)
	if ownerKnown {
		finding.Context["owner"] = describeOwner(owner)
		finding.Context["mode"] = fmt.Sprintf("%04o", owner.mode.Perm())
	}
	switch {
	case errors.Is(err, syscall.EROFS):
		finding.Cause = causeReadOnlyFilesystem
		mount := mountPointOf(directory)
		finding.Context["mount"] = mount
		finding.Message = fmt.Sprintf(
			"This inference node cannot write its %s %s: it is on the read-only filesystem mounted at %s. "+
				"Mount that filesystem writable (or set the directory to one on a writable filesystem), then restart the inference node service.",
			purpose, directory, mount)
	case isNoSpace(err):
		finding.Cause = causeNoSpace
		free, freeKnown := freeBytesAt(directory)
		freeText := "an unknown amount"
		if freeKnown {
			freeText = humanBytes(free)
			finding.Context["free_bytes"] = fmt.Sprint(free)
		}
		finding.Message = fmt.Sprintf(
			"This inference node cannot write its %s %s: the filesystem is full (%s free there). "+
				"Free space on that filesystem, then retry.",
			purpose, directory, freeText)
	case errors.Is(err, fs.ErrPermission) && node.Supported && ownerKnown && modeAllows(owner, node):
		finding.Cause = causeSecurityPolicy
		policy := "a security policy such as SELinux or AppArmor"
		if mode, known := selinuxModeRead(); known {
			finding.Context["selinux_mode"] = mode
			policy = fmt.Sprintf("a security policy such as SELinux (in %s mode on this machine) or AppArmor", mode)
		}
		finding.Message = fmt.Sprintf(
			"This inference node cannot write its %s %s although its owner (%s) and mode (%04o) allow it: %s is denying the write. "+
				"Check the policy's denials on the inference node (for SELinux: sudo ausearch -m avc -ts recent), "+
				"restore the directory's expected label or allow the access, then restart the inference node service.",
			purpose, directory, describeOwner(owner), owner.mode.Perm(), policy)
	case errors.Is(err, fs.ErrPermission) && node.Supported:
		finding.Cause = causeOwnership
		found := "an owner and mode that could not be read"
		if ownerKnown {
			found = fmt.Sprintf("owner %s and mode %04o", describeOwner(owner), owner.mode.Perm())
		}
		finding.Message = fmt.Sprintf(
			"This inference node cannot write its %s %s: it has %s, and the inference node runs as %s. "+
				"Run on the inference node: %s, then restart the inference node service.",
			purpose, directory, found, node.User, chownCommand(node, directory))
	default:
		finding.Cause = causeOther
		finding.Message = fmt.Sprintf(
			"This inference node cannot write its %s %s: %v. Make the directory writable for the account the inference node runs as, then restart the inference node service.",
			purpose, directory, err)
	}
	finding.Context["cause"] = string(finding.Cause)
	return finding
}

// AsFinding returns the finding a failed write in directory amounts to, or
// nil when the failure is not one a directory fix resolves (a defect keeps
// its own classification).
func AsFinding(directory, purpose string, err error) *Finding {
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrPermission) && !errors.Is(err, syscall.EROFS) && !isNoSpace(err) {
		return nil
	}
	return classify(directory, purpose, err)
}

func isNoSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || isQuotaExceeded(err)
}

// fileOwner is what a stat says about a path's owner and mode.
type fileOwner struct {
	uid  uint32
	gid  uint32
	mode fs.FileMode
}

func describeOwner(owner fileOwner) string {
	return lookupUserName(owner.uid) + ":" + lookupGroupName(owner.gid)
}

// modeAllows says whether owner and mode grant the account write and search
// on the directory, the way the kernel's discretionary check reads them.
func modeAllows(owner fileOwner, node account) bool {
	perm := owner.mode.Perm()
	switch {
	case owner.uid == node.UID:
		return perm&0o300 == 0o300
	case owner.gid == node.GID || containsID(node.GroupIDs, owner.gid):
		return perm&0o030 == 0o030
	default:
		return perm&0o003 == 0o003
	}
}

func containsID(ids []uint32, id uint32) bool {
	for _, candidate := range ids {
		if candidate == id {
			return true
		}
	}
	return false
}

func chownCommand(node account, directory string) string {
	return fmt.Sprintf("sudo chown -R %s:%s %s", node.User, node.Group, directory)
}

// nearestExisting is the deepest ancestor of path that exists: where the
// creation of a missing directory was refused.
func nearestExisting(path string) string {
	current := path
	for {
		if _, err := os.Lstat(current); err == nil {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			return current
		}
		current = parent
	}
}

func humanBytes(size uint64) string {
	const unit = 1000
	if size < unit {
		return fmt.Sprintf("%d bytes", size)
	}
	value := float64(size)
	for _, suffix := range []string{"kB", "MB", "GB", "TB"} {
		value /= unit
		if value < unit || suffix == "TB" {
			return fmt.Sprintf("%.1f %s", value, suffix)
		}
	}
	return fmt.Sprintf("%d bytes", size)
}

// readSELinuxMode reads the kernel's SELinux enforcement switch; unknown on
// a machine without SELinux.
func readSELinuxMode() (string, bool) {
	content, err := os.ReadFile("/sys/fs/selinux/enforce")
	if err != nil {
		return "", false
	}
	switch strings.TrimSpace(string(content)) {
	case "1":
		return "enforcing", true
	case "0":
		return "permissive", true
	default:
		return "", false
	}
}

// mountPoint is the mount point holding path, from /proc/self/mountinfo:
// the longest mount point that is path or one of its ancestors. Without a
// mount table (macOS) the path itself is named.
func mountPoint(path string) string {
	content, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return path
	}
	return longestMountPoint(string(content), path)
}

func longestMountPoint(mountinfo, path string) string {
	best := ""
	for _, line := range strings.Split(mountinfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mount := unescapeMountField(fields[4])
		if mount == path || mount == "/" || strings.HasPrefix(path, strings.TrimSuffix(mount, "/")+"/") {
			if len(mount) > len(best) {
				best = mount
			}
		}
	}
	if best == "" {
		return path
	}
	return best
}

// unescapeMountField undoes mountinfo's octal escapes for space, tab,
// newline and backslash.
func unescapeMountField(field string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(field)
}
