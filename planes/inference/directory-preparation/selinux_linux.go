//go:build linux

package directorypreparation

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"unsafe"
)

// selinuxContextAttribute is the extended attribute that holds a file's SELinux
// context, user:role:type:level.
const selinuxContextAttribute = "security.selinux"

// MachineSELinux reads and sets labels on this machine, through the extended
// attribute: no SELinux library and no command is needed.
type MachineSELinux struct {
	// AreaRoot is the directory whose label tells whether SELinux is on: the
	// area every entry is inside.
	AreaRoot string
}

// Enabled reports whether SELinux labels the area's files: the area's root
// carries a security.selinux context. Inside a container, selinuxfs is hidden
// (Podman masks /sys/fs/selinux), so the label itself is the one signal that
// works there and on the host alike.
func (m MachineSELinux) Enabled() bool {
	if m.AreaRoot == "" {
		return false
	}
	context, err := readContext(m.AreaRoot)
	return err == nil && context != ""
}

// Type answers path's label type, or "" when it carries no context.
func (m MachineSELinux) Type(path string) (string, error) {
	context, err := readContext(path)
	if err != nil || context == "" {
		return "", err
	}
	parts := strings.Split(context, ":")
	if len(parts) < 3 {
		return "", fmt.Errorf("the SELinux context %q of %s is not user:role:type:level", context, path)
	}
	return parts[2], nil
}

// SetType replaces the type in path's context and keeps its user, role and
// level; a path without a context gets system_u:object_r:<type>:s0.
func (m MachineSELinux) SetType(path, labelType string) error {
	context, err := readContext(path)
	if err != nil {
		return err
	}
	next := "system_u:object_r:" + labelType + ":s0"
	if parts := strings.SplitN(context, ":", 4); len(parts) == 4 {
		parts[2] = labelType
		next = strings.Join(parts, ":")
	}
	// Lsetxattr labels the path itself, never a link's target.
	if err := lsetxattr(path, selinuxContextAttribute, append([]byte(next), 0)); err != nil {
		return fmt.Errorf("could not set the context %s: %w", next, err)
	}
	return nil
}

func readContext(path string) (string, error) {
	buffer := make([]byte, 256)
	for {
		size, err := lgetxattr(path, selinuxContextAttribute, buffer)
		if errors.Is(err, syscall.ENODATA) || errors.Is(err, syscall.ENOTSUP) {
			return "", nil
		}
		if errors.Is(err, syscall.ERANGE) && len(buffer) < 64*1024 {
			buffer = make([]byte, len(buffer)*4)
			continue
		}
		if err != nil {
			return "", fmt.Errorf("could not read the SELinux context of %s: %w", path, err)
		}
		return strings.TrimRight(string(buffer[:size]), "\x00"), nil
	}
}

// lsetxattr and lgetxattr are the l-variants of the extended attribute calls:
// they act on the path itself and never on a link's target. The syscall
// package has only the variants that follow links (Setxattr, Getxattr), and
// golang.org/x/sys/unix, which has both, is third-party code a program that
// runs as root does not carry, so they are the raw system calls here.
func lsetxattr(path, attribute string, value []byte) error {
	pathPointer, err := syscall.BytePtrFromString(path)
	if err != nil {
		return err
	}
	attributePointer, err := syscall.BytePtrFromString(attribute)
	if err != nil {
		return err
	}
	var valuePointer unsafe.Pointer
	if len(value) > 0 {
		valuePointer = unsafe.Pointer(&value[0])
	}
	_, _, errno := syscall.Syscall6(syscall.SYS_LSETXATTR,
		uintptr(unsafe.Pointer(pathPointer)), uintptr(unsafe.Pointer(attributePointer)),
		uintptr(valuePointer), uintptr(len(value)), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func lgetxattr(path, attribute string, buffer []byte) (int, error) {
	pathPointer, err := syscall.BytePtrFromString(path)
	if err != nil {
		return 0, err
	}
	attributePointer, err := syscall.BytePtrFromString(attribute)
	if err != nil {
		return 0, err
	}
	var bufferPointer unsafe.Pointer
	if len(buffer) > 0 {
		bufferPointer = unsafe.Pointer(&buffer[0])
	}
	size, _, errno := syscall.Syscall6(syscall.SYS_LGETXATTR,
		uintptr(unsafe.Pointer(pathPointer)), uintptr(unsafe.Pointer(attributePointer)),
		uintptr(bufferPointer), uintptr(len(buffer)), 0, 0)
	if errno != 0 {
		return 0, errno
	}
	return int(size), nil
}
