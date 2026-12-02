//go:build windows

package main

import "fmt"

// fileOwner has no answer on Windows, where the proxy never runs: every mount
// is refused there.
func fileOwner(path string) (int, error) {
	return 0, fmt.Errorf("the container admission control runs on Linux only; %s is refused", path)
}
