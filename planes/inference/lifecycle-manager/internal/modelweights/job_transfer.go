package modelweights

import (
	"context"
	"fmt"
	"net/http"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
)

// jobTransferStore is the persistence needed to snapshot and transfer bytes.
// Lease ownership and terminal decisions belong to Manager, not this adapter.
type jobTransferStore interface {
	storeOperations
	SaveSnapshot(jobID, token string, snapshot SnapshotData) error
}

// JobTransferConfig contains only the transfer's byte/range execution limits.
// Worker leases and job settlement policy belong to ManagerConfig.
type JobTransferConfig struct {
	ChunkSize      int64
	RangeWorkers   int
	RequestRetries int
}

// JobTransferDependencies configures a finite transfer before it can run.
// HTTPClient is caller-owned and is reused for the lifetime of the stack.
//
// The OnPrem AI functions serve jobs that pull from OnPrem AI model storage;
// HuggingFace serves jobs that pull a Hugging Face snapshot. A job whose
// provider has no source configured fails with the reason.
type JobTransferDependencies struct {
	Store            jobTransferStore
	HTTPClient       *http.Client
	FetchSnapshot    func(context.Context, string, *providers.Selection) (*SnapshotData, error)
	FetchAccess      func(context.Context, string, string) (*AccessGrant, error)
	ReadSmall        func(context.Context, string, string) ([]byte, error)
	VerifySignature  func([]byte, []byte, string, string) error
	VerifyChecksums  bool
	VerifySignatures bool
	SigstoreIdentity string
	SigstoreIssuer   string
	HuggingFace      HuggingFaceSourceClient
	// Location is the cached file set directory the destinations live in: a
	// replacement of a directory waits for the replica starts it holds,
	// and its content store links the files the node already holds. Nil
	// pulls without either (tests of the transfer alone).
	Location *Location
}

// HuggingFaceSourceClient is the Hugging Face side of a transfer: the
// snapshot of one repository at a pinned commit, and the access grant for
// one file of it. Hugging Face publishes a SHA-256 per file, so a Hugging
// Face download is always checksum-verified; it carries no Sigstore bundle.
//
// The client owns the Hugging Face access token: it reads it at every
// request and sends it to the hub alone. An access grant names the token
// in its headers only when its URL is on the hub itself; the transfer
// sends a grant's headers to that URL, follows no redirect from it, and
// stores neither the grant nor its headers with the job.
type HuggingFaceSourceClient interface {
	FetchHuggingFaceSnapshot(ctx context.Context, source JobSource) (*SnapshotData, error)
	FetchHuggingFaceAccess(ctx context.Context, source JobSource, objectPath string) (*AccessGrant, error)
}

// JobTransfer owns the synchronous snapshot/download/verification operation.
// Execute returns only after its chunk workers and file operations finish.
type JobTransfer struct {
	config JobTransferConfig
	deps   JobTransferDependencies
}

// NewJobTransfer validates dependencies without starting work or opening I/O.
func NewJobTransfer(config JobTransferConfig, deps JobTransferDependencies) (*JobTransfer, error) {
	if deps.Store == nil || deps.HTTPClient == nil || deps.FetchSnapshot == nil || deps.FetchAccess == nil {
		return nil, fmt.Errorf("download transfer requires a store, HTTP client, snapshot provider, and access provider")
	}
	if deps.VerifySignatures && (deps.VerifySignature == nil || deps.SigstoreIdentity == "") {
		return nil, fmt.Errorf("download signature verification requires a verifier and an identity")
	}
	if config.ChunkSize <= 0 || config.RangeWorkers <= 0 || config.RequestRetries < 0 {
		return nil, fmt.Errorf("invalid download transfer configuration: chunk size %d, range workers %d, request retries %d", config.ChunkSize, config.RangeWorkers, config.RequestRetries)
	}
	return &JobTransfer{config: config, deps: deps}, nil
}

// Execute transfers one claimed job. Cancellation interrupts requests through
// ctx; the callback also permits the transfer's cooperative filesystem checks.
func (t *JobTransfer) Execute(ctx context.Context, job Job, token string, shouldCancel func() bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if job.Source.IsHuggingFace() {
		return t.executeHuggingFace(ctx, job, token, shouldCancel)
	}
	if job.SnapshotSHA256 == nil || *job.SnapshotSHA256 == "" {
		snapshot, err := t.deps.FetchSnapshot(ctx, job.Source.Repository, job.Source.Selection)
		if err != nil {
			return fmt.Errorf("fetching the download snapshot: %w", err)
		}
		if snapshot == nil {
			return fmt.Errorf("the download snapshot provider returned no snapshot")
		}
		if err := t.deps.Store.SaveSnapshot(job.ID, token, *snapshot); err != nil {
			return fmt.Errorf("persisting the download snapshot: %w", err)
		}
	}
	return PullJob(ctx, t.deps.HTTPClient, t.deps.Store, job.ID, token, job.Destination,
		t.deps.FetchAccess, t.deps.ReadSmall, t.deps.VerifyChecksums, t.deps.VerifySignatures,
		&t.deps.SigstoreIdentity, &t.deps.SigstoreIssuer, t.deps.VerifySignature,
		t.config.ChunkSize, t.config.RangeWorkers, t.config.RequestRetries, shouldCancel, t.pullOptions())
}

// executeHuggingFace transfers one job that pulls a Hugging Face snapshot
// through the same durable pull as every other job: the snapshot is the
// repository's file list at the pinned commit with a SHA-256 per file,
// checksums are always verified, and no Sigstore bundle exists to verify.
func (t *JobTransfer) executeHuggingFace(ctx context.Context, job Job, token string, shouldCancel func() bool) error {
	client := t.deps.HuggingFace
	if client == nil {
		return &transferError{Message: fmt.Sprintf(
			"the download of Hugging Face repository %s at commit %s was asked of a downloader "+
				"started without a Hugging Face source; this is a defect in the node's software",
			job.Source.Repository, job.Source.Revision)}
	}
	if job.SnapshotSHA256 == nil || *job.SnapshotSHA256 == "" {
		snapshot, err := client.FetchHuggingFaceSnapshot(ctx, job.Source)
		if err != nil {
			return fmt.Errorf("fetching the Hugging Face snapshot: %w", err)
		}
		snapshot.Repository = job.Source.Repository
		if err := t.deps.Store.SaveSnapshot(job.ID, token, *snapshot); err != nil {
			return fmt.Errorf("persisting the download snapshot: %w", err)
		}
	}
	fetchAccess := func(ctx context.Context, _ string, objectPath string) (*AccessGrant, error) {
		return client.FetchHuggingFaceAccess(ctx, job.Source, objectPath)
	}
	return PullJob(ctx, t.deps.HTTPClient, t.deps.Store, job.ID, token, job.Destination,
		fetchAccess, nil, true, false, nil, nil, nil,
		t.config.ChunkSize, t.config.RangeWorkers, t.config.RequestRetries, shouldCancel, t.pullOptions())
}

// pullOptions is the Location and the content store of the model weights
// directory this transfer writes into.
func (t *JobTransfer) pullOptions() PullOptions {
	if t.deps.Location == nil {
		return PullOptions{}
	}
	return PullOptions{Location: t.deps.Location, Blobs: newBlobStore(t.deps.Location.Root())}
}
