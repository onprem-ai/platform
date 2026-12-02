// The container image store's storage inventory: the filesystem holding
// Docker's image store, read from GET /info's DockerRootDir once and
// cached, measured with real disk usage (the root may sit on a network
// mount), reported writable because the Docker daemon — not this
// process's service account — writes the store.

package modelimages

import (
	"context"
	"fmt"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// StorageObservation is the image store's storage inventory, the observed
// counterpart of the contract's StorageInventory message. An inventory
// that could not be measured carries zeros, writable=false, and the
// complete reason.
type StorageObservation struct {
	Kind           string
	StorageID      string
	CapacityBytes  int64
	UsedBytes      int64
	AvailableBytes int64
	Writable       bool
	Error          *ResourceError
}

// storageInventory measures the image store. A direct-process node
// reports no inventory at all. DockerRootDir is
// fetched once and cached on the reconciler; a daemon that does not report
// it, and any failure to measure the filesystem, yields the inventory with
// the complete reason under model-images-storage-unavailable.
func (r *Reconciler) storageInventory(ctx context.Context) *StorageObservation {
	if r.directProcess {
		return nil
	}

	r.mu.Lock()
	dockerRootDir, rootRead := r.dockerRootDir, r.dockerRootRead
	r.mu.Unlock()
	if !rootRead {
		facts, err := r.client.DaemonFacts(ctx)
		if err != nil {
			return imagesStorageUnavailable(dockerRootDir, err)
		}
		reported := facts.DataRootDirectory
		if reported == "" {
			// The refusal carries the received value in the message; an
			// untypeable value renders its Go representation.
			return imagesStorageUnavailable(dockerRootDir, fmt.Errorf( //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
				"Docker API GET /info did not report DockerRootDir; received %s", facts.DataRootDirectoryAnswer))
		}
		dockerRootDir = reported
		r.mu.Lock()
		r.dockerRootDir, r.dockerRootRead = dockerRootDir, true
		r.mu.Unlock()
	}

	// statfs on a hung data-root mount never returns; the same bound as the
	// pull failure's evidence keeps the inventory from hanging with it.
	statContext, cancel := context.WithTimeout(ctx, pullEvidenceReadTimeout)
	stat, err := boundedStatfs(statContext, statDiskUsage, dockerRootDir)
	cancel()
	if err != nil {
		if statContext.Err() != nil {
			err = fmt.Errorf("statfs on Docker's data root did not answer within %s; the mount may hang: %w",
				pullEvidenceReadTimeout, err)
		}
		return imagesStorageUnavailable(dockerRootDir, err)
	}
	// The Docker daemon writes the store, not this process's service
	// account — writable is true by construction.
	return &StorageObservation{
		Kind:           storageKindModelRegistry,
		StorageID:      modelImagesStorageID,
		CapacityBytes:  int64(stat.Blocks) * int64(stat.Bsize),            //nolint:gosec // kernel statfs block counts fit int64; no supported filesystem reports 2^63 blocks
		UsedBytes:      int64(stat.Blocks-stat.Bfree) * int64(stat.Bsize), //nolint:gosec // kernel statfs block counts fit int64; no supported filesystem reports 2^63 blocks
		AvailableBytes: int64(stat.Bavail) * int64(stat.Bsize),            //nolint:gosec // kernel statfs block counts fit int64; no supported filesystem reports 2^63 blocks
		Writable:       true,
	}
}

// imagesStorageUnavailable builds the failed inventory: zeros,
// writable=false, the complete reason naming the root directory when one
// is known, and the root in the error context. The operator-message
// policy drops type-name prefixes, and the complete reason carries the
// same detail without them.
func imagesStorageUnavailable(dockerRootDir string, err error) *StorageObservation {
	at := ""
	if dockerRootDir != "" {
		at = " at " + dockerRootDir
	}
	message := redaction.RedactSensitiveText(fmt.Sprintf(
		"Could not inspect the Docker image store%s: %s. "+
			"The node's images panel shows no storage numbers until the container runtime "+
			"answers; if it keeps failing, check the node's container runtime",
		at, err.Error()), redaction.DefaultTextLimit)
	return &StorageObservation{
		Kind:      storageKindModelRegistry,
		StorageID: modelImagesStorageID,
		Writable:  false,
		Error: &ResourceError{
			Code:      reasonImagesStorageUnavailable,
			Message:   message,
			Retryable: true,
			Context:   map[string]string{"docker_root_dir": dockerRootDir},
		},
	}
}
