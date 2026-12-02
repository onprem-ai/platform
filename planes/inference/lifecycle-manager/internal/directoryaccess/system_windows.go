//go:build windows

package directoryaccess

import "strconv"

// processAccount is unsupported on Windows, where no service account
// layout exists: findings fall back to the system's own words.
func processAccount() account { return account{} }

func statOwner(string) (fileOwner, bool) { return fileOwner{}, false }

func freeBytes(string) (uint64, bool) { return 0, false }

func isQuotaExceeded(error) bool { return false }

func userName(uid uint32) string { return strconv.FormatUint(uint64(uid), 10) }

func groupName(gid uint32) string { return strconv.FormatUint(uint64(gid), 10) }
