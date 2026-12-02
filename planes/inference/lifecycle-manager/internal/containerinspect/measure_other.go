//go:build !linux

package containerinspect

import (
	"context"
	"errors"
)

// measureHostFilesystem is measured from the kernel's mount table, which
// only Linux has in the form this node reads.
func measureHostFilesystem(_ context.Context, _ string) (hostFilesystem, error) {
	return hostFilesystem{}, errors.New("this inference node measures a mount's filesystem only on Linux")
}
