//go:build !windows

package controlplane

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

// sharedFileMaximumBytes is more than any request holds.
const sharedFileMaximumBytes = 64 << 10

// readSharedFile reads a file of the folder that the control plane writes. The
// reader is root and the writer is not, so nothing about the file is believed:
// a link is not followed, a pipe does not make the keeper wait, and a large
// file is not read whole.
func (m Machine) readSharedFile(path string) (content []byte, err error) {
	file, err := os.OpenFile(m.path(path), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // a path of the state folder
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	information, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !information.Mode().IsRegular() {
		return nil, errors.New("it is not a regular file")
	}
	content, err = io.ReadAll(io.LimitReader(file, sharedFileMaximumBytes+1))
	if err == nil && len(content) > sharedFileMaximumBytes {
		return nil, fmt.Errorf("it is larger than %d bytes", sharedFileMaximumBytes)
	}
	return content, err
}
