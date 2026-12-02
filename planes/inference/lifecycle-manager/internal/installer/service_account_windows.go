//go:build windows

package installer

import "syscall"

// stepProcessAttributes carries no credential on Windows, where no
// inference-node install exists (LayoutFor refuses it).
func stepProcessAttributes(stepCredential) *syscall.SysProcAttr { return nil }
