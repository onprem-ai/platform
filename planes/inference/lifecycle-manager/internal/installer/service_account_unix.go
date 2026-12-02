//go:build !windows

package installer

import "syscall"

// stepProcessAttributes runs the step under the service account: its uid,
// the service group as its gid, and the service group as its only
// supplementary group, so the step never keeps one of root's groups.
func stepProcessAttributes(credential stepCredential) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid:    credential.uid,
		Gid:    credential.gid,
		Groups: []uint32{credential.gid},
	}}
}
