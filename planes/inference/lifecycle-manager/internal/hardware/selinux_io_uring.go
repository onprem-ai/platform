// SELinux and io_uring: where the container engine confines its containers
// with SELinux (Podman on a Red Hat family system, Docker started with
// selinux-enabled), the policy decides whether a container may have an
// io_uring at all, whatever its seccomp filter and the kernel's own setting
// say. The kernel gives an io_uring an anonymous inode, and the container
// policy allows such an inode only to unconfined domains: a container's
// engine gets "Permission denied" from io_uring_setup (measured with
// container-selinux 2.250.0).
//
// The inference node asks the kernel what the loaded policy says, through
// the files SELinux offers every process for that question, and says so
// before it starts a replica whose filter allows io_uring. It does not
// change the policy, because the machine's SELinux policy is the
// administrator's.

package hardware

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// SELinuxLabelsContainers is how a container engine says, in the security
// options of its info answer, that it confines its containers with SELinux.
const SELinuxLabelsContainers = "name=selinux"

// ioUringInodeClass is the SELinux class of an io_uring's anonymous inode,
// and ioUringInodeName the name the kernel creates it under.
const (
	ioUringInodeClass = "anon_inode"
	ioUringInodeName  = "[io_uring]"
)

// ioUringInodePermissions are what an engine does with that inode: it
// creates the ring (create), maps its queues shared and writable (map, read,
// write), and the C library reads its attributes (getattr). Measured: with
// create alone io_uring_setup succeeds and the mapping is refused.
var ioUringInodePermissions = []string{"create", "read", "write", "getattr", "map"}

// selinuxPermissive is the flag of an access answer that says the asking
// domain is permissive: the policy's refusal is logged and not enforced.
const selinuxPermissive = 1

// SELinuxIOUring is what the machine's SELinux policy says about an io_uring
// in a confined container.
type SELinuxIOUring struct {
	// ProcessContext is the context the container engines give a
	// container's processes ("process" in the policy's lxc_contexts).
	ProcessContext string
	// RingContext is the context the policy gives the anonymous inode of an
	// io_uring such a process creates.
	RingContext string
	// RefusedPermissions are the permissions on that inode, of those an engine needs,
	// that the policy does not allow; empty where it allows them all, and
	// on a machine where SELinux enforces nothing.
	RefusedPermissions []string
}

// selinuxTransaction asks one of SELinux's question files: the request is
// written and the answer read on the same open file.
type selinuxTransaction func(path, request string) (string, error)

// ReadSELinuxIOUring asks the running kernel under root ("/" on a machine).
func ReadSELinuxIOUring(root string) (SELinuxIOUring, error) {
	return readSELinuxIOUring(root, transactOnFile)
}

func transactOnFile(path, request string) (string, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // a fixed selinuxfs path under the given root
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	if _, err := file.WriteString(request); err != nil {
		return "", err
	}
	answer := make([]byte, 4096)
	read, err := file.Read(answer)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(answer[:read]), "\x00\n"), nil
}

func readSELinuxIOUring(root string, transact selinuxTransaction) (SELinuxIOUring, error) {
	selinuxfs := filepath.Join(root, "/sys/fs/selinux")
	enforcing, err := readOptionalFile(filepath.Join(selinuxfs, "enforce"))
	if err != nil {
		return SELinuxIOUring{}, err
	}
	if enforcing != "1" {
		// No SELinux on this machine, or a permissive one: nothing is refused.
		return SELinuxIOUring{}, nil
	}
	class, err := readOptionalFile(filepath.Join(selinuxfs, "class", ioUringInodeClass, "index"))
	if err != nil {
		return SELinuxIOUring{}, err
	}
	if class == "" {
		// A policy without the class: the kernel asks it nothing about an io_uring.
		return SELinuxIOUring{}, nil
	}
	process, err := containerProcessContext(root)
	if err != nil {
		return SELinuxIOUring{}, err
	}
	decision := SELinuxIOUring{ProcessContext: process}
	createPath := filepath.Join(selinuxfs, "create")
	if decision.RingContext, err = transact(createPath, strings.Join([]string{process, process, class, ioUringInodeName}, " ")); err != nil {
		return SELinuxIOUring{}, fmt.Errorf("could not ask %s which context an io_uring of %s gets: %w", createPath, process, err)
	}
	bits := map[string]uint32{}
	var requested uint32
	for _, permission := range ioUringInodePermissions {
		path := filepath.Join(selinuxfs, "class", ioUringInodeClass, "perms", permission)
		text, err := os.ReadFile(path) //nolint:gosec // a fixed selinuxfs path under the given root
		if err != nil {
			return SELinuxIOUring{}, fmt.Errorf("could not read %s: %w", path, err)
		}
		position, err := strconv.Atoi(strings.TrimSpace(string(text)))
		if err != nil || position < 1 || position > 32 {
			return SELinuxIOUring{}, fmt.Errorf("%s holds %q, which is no permission number", path, strings.TrimSpace(string(text)))
		}
		bits[permission] = 1 << (position - 1)
		requested |= bits[permission]
	}
	accessPath := filepath.Join(selinuxfs, "access")
	answer, err := transact(accessPath, fmt.Sprintf("%s %s %s %x", process, decision.RingContext, class, requested))
	if err != nil {
		return SELinuxIOUring{}, fmt.Errorf("could not ask %s what %s may do with %s: %w", accessPath, process, decision.RingContext, err)
	}
	// The answer is "allowed decided auditallow auditdeny seqno flags", the
	// first four and the last in hexadecimal.
	fields := strings.Fields(answer)
	if len(fields) < 6 {
		return SELinuxIOUring{}, fmt.Errorf("%s answered %q, which is no access decision", accessPath, answer)
	}
	allowed, errAllowed := strconv.ParseUint(fields[0], 16, 32)
	flags, errFlags := strconv.ParseUint(fields[5], 16, 32)
	if errAllowed != nil || errFlags != nil {
		return SELinuxIOUring{}, fmt.Errorf("%s answered %q, which is no access decision", accessPath, answer)
	}
	if flags&selinuxPermissive != 0 {
		return decision, nil
	}
	for _, permission := range ioUringInodePermissions {
		if uint32(allowed)&bits[permission] == 0 {
			decision.RefusedPermissions = append(decision.RefusedPermissions, permission)
		}
	}
	return decision, nil
}

// containerProcessContext is the context the container engines start a
// container's processes in: "process" in the lxc_contexts file of the policy
// the machine's SELinux configuration names. Both engines read it there.
func containerProcessContext(root string) (string, error) {
	configPath := filepath.Join(root, "/etc/selinux/config")
	policy, err := settingOf(configPath, "SELINUXTYPE")
	if err != nil {
		return "", err
	}
	contextsPath := filepath.Join(root, "/etc/selinux", policy, "contexts/lxc_contexts")
	return settingOf(contextsPath, "process")
}

// settingOf is the value of one "name = value" line of an SELinux
// configuration file, without its quotes.
func settingOf(path, name string) (string, error) {
	content, err := os.ReadFile(path) //nolint:gosec // a fixed /etc/selinux path under the given root
	if err != nil {
		return "", fmt.Errorf("could not read %s: %w", path, err)
	}
	for _, line := range strings.Split(string(content), "\n") {
		key, value, found := strings.Cut(line, "=")
		if found && strings.TrimSpace(key) == name {
			if value = strings.Trim(strings.TrimSpace(value), `"`); value != "" {
				return value, nil
			}
		}
	}
	return "", fmt.Errorf("%s names no %s", path, name)
}

// readOptionalFile is a file's trimmed content, or "" where there is none.
func readOptionalFile(path string) (string, error) {
	content, err := os.ReadFile(path) //nolint:gosec // a fixed selinuxfs path under the given root
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("could not read %s: %w", path, err)
	}
	return strings.TrimSpace(string(content)), nil
}

// RefusesReplicas says whether the policy refuses a confined container
// something an engine needs of its io_uring.
func (s SELinuxIOUring) RefusesReplicas() bool {
	return len(s.RefusedPermissions) > 0
}

// selinuxModuleFile is where the refusal tells the administrator to write
// the policy module: the platform's own configuration directory, so the rule
// that was loaded can be read there later. The module is named after the
// file.
const selinuxModuleFile = "/etc/onprem-ai/onprem-ai-container-io-uring.cil"

// PolicyRule is the one rule that allows a confined container what an engine
// needs of its io_uring, in the policy language semodule reads (CIL).
func (s SELinuxIOUring) PolicyRule() string {
	return fmt.Sprintf("(allow %s %s (%s (%s)))",
		typeOfContext(s.ProcessContext), typeOfContext(s.RingContext), ioUringInodeClass, strings.Join(ioUringInodePermissions, " "))
}

// typeOfContext is the type of an SELinux context ("user:role:type:level").
func typeOfContext(context string) string {
	if parts := strings.Split(context, ":"); len(parts) >= 3 {
		return parts[2]
	}
	return context
}

// Refusal is why a replica that needs io_uring cannot start on this machine
// and what its administrator does about it, in the operator's words.
func (s SELinuxIOUring) Refusal() string {
	return fmt.Sprintf(
		"SELinux on this machine refuses io_uring to containers (its policy does not allow the type %[1]s the permissions %[2]s on an io_uring, %[3]s), "+
			"and the deploy profile's engine needs it (the seccomp filter its security_opt names allows the io_uring system calls).\n"+
			"What to do: on this machine, as its administrator, write the line '%[4]s' into %[5]s "+
			"and run 'sudo semodule -i %[5]s', then retry the replica. The inference node does not change the machine's SELinux policy itself. "+
			"The rule holds for every container SELinux confines on this machine; the container engine's own seccomp filter still "+
			"refuses io_uring to every container whose deploy profile ships no filter for it.",
		typeOfContext(s.ProcessContext), strings.Join(s.RefusedPermissions, ", "), typeOfContext(s.RingContext), s.PolicyRule(), selinuxModuleFile)
}
