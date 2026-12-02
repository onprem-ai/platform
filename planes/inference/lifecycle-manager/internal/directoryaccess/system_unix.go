//go:build !windows

package directoryaccess

import (
	"errors"
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// processAccount is the account this process runs as, with its names.
func processAccount() account {
	uid, gid := uint32(os.Geteuid()), uint32(os.Getegid()) //nolint:gosec // ids are non-negative on unix
	node := account{UID: uid, GID: gid, User: lookupUserName(uid), Group: lookupGroupName(gid), Supported: true}
	if groups, err := os.Getgroups(); err == nil {
		for _, group := range groups {
			node.GroupIDs = append(node.GroupIDs, uint32(group)) //nolint:gosec // group ids are non-negative
		}
	}
	return node
}

func statOwner(path string) (fileOwner, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return fileOwner{}, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileOwner{}, false
	}
	return fileOwner{uid: stat.Uid, gid: stat.Gid, mode: info.Mode()}, true
}

func freeBytes(path string) (uint64, bool) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, false
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), true //nolint:gosec,unconvert // block counts and sizes are non-negative; their types differ between linux and darwin
}

func isQuotaExceeded(err error) bool {
	return errors.Is(err, syscall.EDQUOT)
}

func userName(uid uint32) string {
	if entry, err := user.LookupId(strconv.FormatUint(uint64(uid), 10)); err == nil {
		return entry.Username
	}
	return strconv.FormatUint(uint64(uid), 10)
}

func groupName(gid uint32) string {
	if entry, err := user.LookupGroupId(strconv.FormatUint(uint64(gid), 10)); err == nil {
		return entry.Name
	}
	return strconv.FormatUint(uint64(gid), 10)
}
