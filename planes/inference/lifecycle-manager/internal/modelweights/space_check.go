// The disk space check before a download: the bytes still to download
// (not the snapshot's total: files the node holds are linked, and a
// partly downloaded file needs only its rest) against the free space of the
// cached file set directory.

package modelweights

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
)

// spaceMargin is the free space the check keeps beyond the downloads: the
// SHA256SUMS, the signature, the queue database's growth.
const spaceMargin = 64 * 1024 * 1024

// ensureSpaceFor answers whether the files still to download fit on the
// disk of the staging directory. Space already taken by a partly downloaded
// file counts as its own. Short of space, it is a retryable failure with the
// amount missing: the node retries on its own, and the current files keep
// serving. Before it says so, it removes what no model uses any more. A Location's free-space reader of zero (Windows, where statfs
// arrives with the platform work) skips the check.
func ensureSpaceFor(location *Location, staging string, pending []File) error {
	if len(pending) == 0 {
		return nil
	}
	needed := bytesToDownload(staging, pending)
	available, known := availableBytes(staging)
	if !known || available >= needed+spaceMargin {
		return nil
	}
	// Short of space: first remove what no model uses any more (previous
	// directories no replica runs from, unused blobs), then check again.
	var cleanupErr error
	if location != nil {
		if _, err := location.runCleanUp(); err != nil {
			cleanupErr = err
		}
		available, known = availableBytes(staging)
		if !known || available >= needed+spaceMargin {
			return nil
		}
	}
	where := staging
	if location != nil {
		where = location.Root()
	}
	return WithFailureEvidence(&transferError{
		Message: fmt.Sprintf("the disk of the cached file set directory %s has %s free, and the download needs %s more "+
			"(%s to download). Free that much there, for example by removing model weights this inference node no longer needs in the control plane; "+
			"the download continues on its own once the space is there",
			where, byteWords(available), byteWords(needed+spaceMargin-available), byteWords(needed)) +
			joinedDetail(cleanupErr),
		Retryable: true,
	}, map[string]string{knownerrors.DiskSpace: diskSpaceEvidence(staging, available, needed+spaceMargin)})
}

// bytesToDownload is what the pending files still need on disk: each
// file's size less what a partly downloaded copy in the staging directory
// already holds.
func bytesToDownload(staging string, pending []File) int64 {
	var needed int64
	for _, file := range pending {
		needed += file.ExpectedSize
		if info, err := os.Lstat(filepath.Join(staging, file.RelativePath)); err == nil && info.Mode().IsRegular() {
			needed -= min(info.Size(), file.ExpectedSize)
		}
	}
	return needed
}

// withDiskSpaceEvidence adds the disk_space evidence to a write that failed
// for want of space (ENOSPC, or the quota's EDQUOT): the staging
// directory's free bytes and what the pending downloads still need. Any
// other failure is returned unchanged.
func withDiskSpaceEvidence(err error, staging string, pending []File) error {
	if !errors.Is(err, syscall.ENOSPC) && !errors.Is(err, syscall.EDQUOT) {
		return err
	}
	available, known := availableBytes(staging)
	if !known {
		return err
	}
	return WithFailureEvidence(err, map[string]string{
		knownerrors.DiskSpace: diskSpaceEvidence(staging, available, bytesToDownload(staging, pending)),
	})
}

// availableBytes is the free space for an unprivileged writer on the
// filesystem of path; known is false where the platform cannot say.
func availableBytes(path string) (int64, bool) {
	var stat syscallStatT
	if err := statDiskUsage(path, &stat); err != nil {
		return 0, false
	}
	if stat.Bsize == 0 {
		return 0, false
	}
	return int64(stat.Bavail) * int64(stat.Bsize), true //nolint:gosec // kernel statfs block counts fit int64; no supported filesystem reports 2^63 blocks
}
