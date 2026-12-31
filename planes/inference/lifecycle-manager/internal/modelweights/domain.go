// Package modelweights is the model-weight domain and reconciliation: safe
// path validation with frozen, test-pinned refusal messages, the spec and
// storage-policy models, the download queue, and the desired-state
// reconciler that drives it.
package modelweights

import (
	"fmt"
	"slices"
	"strings"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
)

// Providers, exactly as persisted and reported.
const (
	onpremAiProvider    = providers.OnpremAi
	huggingFaceProvider = providers.HuggingFace
)

// job states, exactly the nine opai-models strings, persisted in the queue
// database and compared as text.
const (
	JobStateQueued          = "queued"
	JobStateSnapshotting    = "snapshotting"
	jobStateDownloading     = "downloading"
	JobStateRetryWait       = "retry_wait"
	JobStateVerifying       = "verifying"
	jobStateCompleted       = "completed"
	jobStateFailed          = "failed"
	jobStateCancelRequested = "cancel_requested"
	jobStateCancelled       = "cancelled"
)

// isTerminalJobState is the terminal job-state set: completed, failed,
// and cancelled.
func isTerminalJobState(state string) bool {
	switch state {
	case jobStateCompleted, jobStateFailed, jobStateCancelled:
		return true
	default:
		return false
	}
}

// validateModelWeightsCacheKey validates the model weight's identity, which is
// also its directory name under the provider directory.
func validateModelWeightsCacheKey(modelWeightsCacheKey string) error {
	return providers.ValidatePathComponent(modelWeightsCacheKey, "model_weights_cache_key")
}

// ValidateTrackedDirectory checks one tracked model weight directory as the
// node's database records it, before anything acts on the path it names: the
// provider must be one of the two provider directories, and the model weight
// id a single safe path component. The uninstall and the wipe run as root and
// remove these directories, and the database is writable by the service
// account, so a row naming anything else is refused, never removed.
func ValidateTrackedDirectory(provider, modelWeightsCacheKey string) error {
	if !providers.Known(provider) {
		return fmt.Errorf("provider %q is not one of %s", provider, strings.Join(providers.Names(), ", "))
	}
	return validateModelWeightsCacheKey(modelWeightsCacheKey)
}

// Providers lists the provider directories under the model weights
// directory.
func Providers() []string { return providers.Names() }

// JobSource is where one download job pulls from, as the provider seam
// validated it: the provider, its repository and pinned revision, and the
// file selection (nil downloads the whole repository, an empty one nothing).
type JobSource struct {
	Provider   string
	Repository string
	Revision   string
	Selection  *providers.Selection
}

// IsHuggingFace reports whether the job pulls a Hugging Face snapshot.
func (s JobSource) IsHuggingFace() bool { return s.Provider == huggingFaceProvider }

// SelectedFiles is the file selection and whether there is one: false
// downloads every file of the repository.
func (s JobSource) SelectedFiles() ([]string, bool) {
	if s.Selection == nil {
		return nil, false
	}
	return slices.Clone(s.Selection.Files), true
}

// Spec is one desired model weight.
type Spec struct {
	ModelWeightsCacheKey string
	// ContentKind is what the cached file set's files are used for, the
	// contract's ContentKind value name; it decides nothing about the
	// download, and the record keeps it for the snapshot.
	ContentKind string
	// Paused: an operator paused the download; its job keeps its files and
	// runs only once this is false again.
	Paused bool
	source JobSource
}

// Provider is the provider directory the weight lives under.
func (s Spec) Provider() string { return s.source.Provider }

// RelativeDestination is the directory under the model-weights root.
func (s Spec) RelativeDestination() string {
	return relativeDestination(s.source.Provider, s.ModelWeightsCacheKey)
}

// jobSource is the source the download queue persists for this spec.
func (s Spec) jobSource() JobSource { return s.source }

// repository is what the job pulls: the provider's repository name.
func (s Spec) repository() string { return s.source.Repository }

// relativeDestination builds the destination below the model-weights root:
// the provider directory, then the model weights cache key.
func relativeDestination(provider, modelWeightsCacheKey string) string {
	return provider + "/" + modelWeightsCacheKey
}

// SpecFromProtobuf converts and validates one desired model weight through
// the provider seam, refusing an id the provider's own rule does not derive;
// an invalid spec is a per-spec failure, never a revision abort.
func SpecFromProtobuf(spec *platformv1.ModelWeightSpec) (Spec, error) {
	modelWeightsCacheKey := spec.GetModelWeightsCacheKey()
	if err := validateModelWeightsCacheKey(modelWeightsCacheKey); err != nil {
		return Spec{}, err
	}
	var source providers.Source
	source, expected, err := providers.FromProtobuf(spec.GetSource())
	if err != nil {
		return Spec{}, err
	}
	if modelWeightsCacheKey != expected {
		return Spec{}, fmt.Errorf(
			"model_weights_cache_key %q must be %q for the %s repository %q; the id of a model weight is derived "+
				"from its source, and the control plane and this node derive different ones",
			modelWeightsCacheKey, expected, source.Provider, source.Repository)
	}
	return Spec{ModelWeightsCacheKey: modelWeightsCacheKey, ContentKind: platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS.String(), source: JobSource{
		Provider: source.Provider, Repository: source.Repository, Revision: source.Revision, Selection: source.Selection,
	}}, nil
}

// StoragePolicy is the desired state's model-storage verification policy.
type StoragePolicy struct {
	VerifySignatures bool
	SigstoreIdentity *string
	SigstoreIssuer   *string
}

// storagePolicyFromDesiredState reads the policy out of the desired state: a
// revision without model_storage verifies signatures with no identity —
// deliberately incomplete, so the operator sees the missing configuration on
// every desired model weight instead of a node that silently downloads
// unverified weights.
func storagePolicyFromDesiredState(desiredState *platformv1.DesiredState) StoragePolicy {
	spec := desiredState.GetModelStorage()
	if spec == nil {
		return StoragePolicy{VerifySignatures: true}
	}
	return StoragePolicy{
		VerifySignatures: spec.GetVerifySignatures(),
		SigstoreIdentity: stringOrNone(spec.GetSigstoreIdentity()),
		SigstoreIssuer:   stringOrNone(spec.GetSigstoreIssuer()),
	}
}

// isComplete reports whether the policy can back signature verification:
// with verification on, the Sigstore identity must be configured. The
// issuer is optional: a certificate from our own certificate authority
// carries none, and the identity alone is pinned then.
func (p StoragePolicy) isComplete() bool {
	return !p.VerifySignatures || p.SigstoreIdentity != nil
}

func stringOrNone(value string) *string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// Reason codes: contract vocabulary, frozen and pinned by tests.
const (
	ReasonDownloadQueueUnavailable = "model-weights-download-queue-unavailable"
	ReasonSigningPolicyIncomplete  = "model-storage-signing-policy-incomplete"
	reasonInvalidSpec              = "invalid-model-weight-spec"
	reasonReconciliationFailed     = "model-weight-reconciliation-failed"
	reasonDownloadFailed           = "download-failed"
	reasonStorageUnavailable       = "model-weights-storage-unavailable"
)

// hiddenDirectoryPrefix marks staging directories, excluded from the
// operator-facing disk scan.
const hiddenDirectoryPrefix = "."
