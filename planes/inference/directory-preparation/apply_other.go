//go:build !linux

package directorypreparation

import (
	"context"
	"fmt"
	"runtime"
)

// Change is what Apply did, or found already right, for one entry.
type Change struct {
	Path    string
	Created bool
	Changed []string
}

// Area is where Apply may act.
type Area struct {
	Root string
}

// SELinux is what Apply needs to know about the machine's SELinux.
type SELinux interface {
	Enabled() bool
	Type(path string) (string, error)
	SetType(path string, labelType string) error
}

// MachineSELinux is Linux's; elsewhere it reports SELinux as absent.
type MachineSELinux struct{ AreaRoot string }

func (MachineSELinux) Enabled() bool                { return false }
func (MachineSELinux) Type(string) (string, error)  { return "", nil }
func (MachineSELinux) SetType(string, string) error { return nil }

// Check compares directories on Linux only.
func Check([]Entry, Area, SELinux) ([]Change, error) {
	return nil, fmt.Errorf("directory preparation runs on Linux only, not on %s", runtime.GOOS)
}

// Apply prepares directories on Linux only: the program runs in the control
// plane's Linux container and on Linux inference nodes.
func Apply([]Entry, Area, SELinux) ([]Change, error) {
	return nil, fmt.Errorf("directory preparation runs on Linux only, not on %s", runtime.GOOS)
}

// Owner is the service account the inference node policy gives a directory to.
type Owner struct {
	UID  int
	GID  int
	Name string
}

// PrepareCachedFileSetDirectory is Linux's; elsewhere every request fails.
func PrepareCachedFileSetDirectory(_ context.Context, request CachedFileSetDirectoryRequest, _ Owner, _ int, _ any) CachedFileSetDirectoryResult {
	return CachedFileSetDirectoryResult{
		RequestID:              request.RequestID,
		CachedFileSetDirectory: request.CachedFileSetDirectory,
		Outcome:                OutcomeFailed,
		Message:                "Preparing a model weights directory is Linux only; this is " + runtime.GOOS + ".",
	}
}

// EnsureReaderGroup is Linux's; elsewhere the inference node shares nothing
// with a group.
func EnsureReaderGroup(context.Context) (int, bool, error) {
	return 0, false, fmt.Errorf("the reader group is created on Linux only, not on %s", runtime.GOOS)
}

// MachineFileContextRules is Linux's; elsewhere there is no SELinux to record.
type MachineFileContextRules struct{}
