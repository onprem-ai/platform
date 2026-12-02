//go:build !windows

package main

import (
	"fmt"
	"os"
	"syscall"
)

// fileOwner is the owner of path (the path itself, links already resolved).
func fileOwner(path string) (int, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("the operating system reports no owner for %s", path)
	}
	return int(stat.Uid), nil
}
