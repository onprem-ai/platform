//go:build linux

package containerinspect

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestMeasureHostFilesystemMeasuresTheFilesystemAPathLivesOn(t *testing.T) {
	filesystem, err := measureHostFilesystem(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("measureHostFilesystem() error = %v", err)
	}
	if filesystem.MountPoint == "" || filesystem.Device == "" || filesystem.TotalBytes == 0 ||
		filesystem.AvailableBytes > filesystem.TotalBytes {
		t.Fatalf("filesystem = %+v", filesystem)
	}
}

func TestMeasureHostFilesystemNamesAPathItCannotMeasure(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "___probe___missing")
	filesystem, err := measureHostFilesystem(context.Background(), missing)
	if err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("error = %v, want the path named", err)
	}
	if filesystem.MountPoint == "" {
		t.Fatalf("the filesystem was found in the mount table but not reported: %+v", filesystem)
	}
}
