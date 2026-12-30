// The Observation→protobuf builders for the model-weight loop: the
// directory statuses, transfer progress, and the storage inventory the
// node snapshot carries. Enum fields map by name through the generated
// value maps, so a wrong name fails loudly instead of silently mapping to
// zero.

package modelweights

import (
	"fmt"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ToProtobufModelWeightDirectory maps one observed directory: the identity
// fields, size, phase, and the error when one is present. The Files field
// stays unset, pinned by tests.
func ToProtobufModelWeightDirectory(directory directoryObservation) (*platformv1.ModelWeightDirectory, error) {
	phase, err := resourcePhaseValue(directory.Phase)
	if err != nil {
		return nil, fmt.Errorf("could not map the model weight directory %q phase: %w", directory.DirectoryName, err)
	}
	message := &platformv1.ModelWeightDirectory{
		ResourceId:    directory.ResourceID,
		DirectoryName: directory.DirectoryName,
		Provider:      directory.Provider,
		SizeBytes:     uint64(directory.SizeBytes), //nolint:gosec // non-negative tree size measured from the filesystem; fits int64, so the conversion cannot wrap
		Phase:         phase,
		Error:         toProtobufErrorDetail(directory.Error),
	}
	return message, nil
}

// ToProtobufCachedFileSet maps one observed directory as a cached file set:
// the same identity, size, phase and error as ToProtobufModelWeightDirectory,
// and its content kind (unspecified for a directory the lifecycle manager did
// not create).
func ToProtobufCachedFileSet(directory directoryObservation) (*platformv1.CachedFileSet, error) {
	phase, err := resourcePhaseValue(directory.Phase)
	if err != nil {
		return nil, fmt.Errorf("could not map the cached file set %q phase: %w", directory.DirectoryName, err)
	}
	contentKind := platformv1.ContentKind_CONTENT_KIND_UNSPECIFIED
	if directory.ContentKind != "" {
		value, known := platformv1.ContentKind_value[directory.ContentKind]
		if !known {
			return nil, fmt.Errorf("could not map the cached file set %q content kind %q: not a ContentKind value",
				directory.DirectoryName, directory.ContentKind)
		}
		contentKind = platformv1.ContentKind(value)
	}
	var lastUsedAt *timestamppb.Timestamp
	if directory.LastUsedAt != nil {
		lastUsedAt = timestamppb.New(*directory.LastUsedAt)
	}
	return &platformv1.CachedFileSet{
		LastUsedAt:        lastUsedAt,
		Provider:          directory.Provider,
		CacheKey:          directory.ResourceID,
		DirectoryName:     directory.DirectoryName,
		ContentKind:       contentKind,
		SizeBytes:         uint64(directory.SizeBytes),                       //nolint:gosec // non-negative tree size measured from the filesystem; fits int64, so the conversion cannot wrap
		UnsharedSizeBytes: proto.Uint64(uint64(directory.UnsharedSizeBytes)), //nolint:gosec // non-negative, at most SizeBytes
		Phase:             phase,
		Error:             toProtobufErrorDetail(directory.Error),
	}, nil
}

// IsModelWeights reports whether an observed directory is reported in the
// model_weights field of the snapshot, the one a control plane of an
// earlier release reads: every directory but a cached file set of another
// content kind (an untracked directory has no kind and was always reported).
func IsModelWeights(directory directoryObservation) bool {
	return directory.ContentKind == "" ||
		directory.ContentKind == platformv1.ContentKind_CONTENT_KIND_MODEL_WEIGHTS.String()
}

// ToProtobufTransferProgress maps one observed transfer: every progress
// field rides, started_at and next_retry_at only when the Observation
// carries them, and updated_at always set — the mapping time stands in
// for an Observation without one.
func ToProtobufTransferProgress(transfer TransferObservation) (*platformv1.TransferProgress, error) {
	phase, err := transferPhaseValue(transfer.Phase)
	if err != nil {
		return nil, fmt.Errorf("could not map the transfer %q phase: %w", transfer.TransferID, err)
	}
	resourceKind, err := resourceKindValue(transfer.ResourceKind)
	if err != nil {
		return nil, fmt.Errorf("could not map the transfer %q resource kind: %w", transfer.TransferID, err)
	}
	updatedAt := transfer.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	message := &platformv1.TransferProgress{
		TransferId:      transfer.TransferID,
		ResourceId:      transfer.ResourceID,
		ResourceKind:    resourceKind,
		Phase:           phase,
		CompletedBytes:  uint64(transfer.CompletedBytes), //nolint:gosec // non-negative byte count from the durable store; fits int64, so the conversion cannot wrap
		TotalBytes:      uint64(transfer.TotalBytes),     //nolint:gosec // non-negative byte count from the durable store; fits int64, so the conversion cannot wrap
		ProgressPercent: transfer.ProgressPercent,
		UpdatedAt:       timestamppb.New(updatedAt),
		Error:           toProtobufErrorDetail(transfer.Error),
		StatusMessage:   transfer.StatusMessage,
		BytesPerSecond:  uint64(transfer.BytesPerSecond), //nolint:gosec // non-negative measured rate; fits int64, so the conversion cannot wrap
	}
	if transfer.StartedAt != nil {
		message.StartedAt = timestamppb.New(*transfer.StartedAt)
	}
	if transfer.NextRetryAt != nil {
		message.NextRetryAt = timestamppb.New(*transfer.NextRetryAt)
	}
	return message, nil
}

// ToProtobufStorage maps the model-weights storage inventory.
func ToProtobufStorage(storage storageObservation) (*platformv1.StorageInventory, error) {
	kind, err := storageKindValue(storage.Kind)
	if err != nil {
		return nil, fmt.Errorf("could not map the storage inventory kind: %w", err)
	}
	return &platformv1.StorageInventory{
		Kind:           kind,
		StorageId:      storage.storageID,
		CapacityBytes:  uint64(storage.CapacityBytes),  //nolint:gosec // non-negative kernel statfs measurement; fits int64, so the conversion cannot wrap
		UsedBytes:      uint64(storage.UsedBytes),      //nolint:gosec // non-negative kernel statfs measurement; fits int64, so the conversion cannot wrap
		AvailableBytes: uint64(storage.AvailableBytes), //nolint:gosec // non-negative kernel statfs measurement; fits int64, so the conversion cannot wrap
		Writable:       storage.Writable,
		Error:          toProtobufErrorDetail(storage.Error),
	}, nil
}

// ToProtobufResourceResult maps one observed resource result. The
// DesiredStateResult path has its own builder in desired_state_result.go;
// this one serves the Observation consumers that want the same mapping with
// the resource kind from the Observation rather than the fixed kind.
func ToProtobufResourceResult(result resourceResultObservation) (*platformv1.ResourceResult, error) {
	kind, err := resourceKindValue(result.ResourceKind)
	if err != nil {
		return nil, fmt.Errorf("could not map the resource result %q kind: %w", result.ResourceID, err)
	}
	phase, err := resourcePhaseValue(result.Phase)
	if err != nil {
		return nil, fmt.Errorf("could not map the resource result %q phase: %w", result.ResourceID, err)
	}
	return &platformv1.ResourceResult{
		ResourceId: result.ResourceID,
		Kind:       kind,
		Phase:      phase,
		Error:      toProtobufErrorDetail(result.Error),
	}, nil
}

func toProtobufErrorDetail(err *ResourceError) *platformv1.ErrorDetail {
	if err == nil {
		return nil
	}
	return &platformv1.ErrorDetail{
		Code:      err.Code,
		Message:   err.Message,
		Retryable: err.Retryable,
		Context:   err.Context,
	}
}

func resourcePhaseValue(name string) (platformv1.ResourcePhase, error) {
	value, ok := platformv1.ResourcePhase_value[name]
	if !ok {
		return 0, fmt.Errorf("%q is not a ResourcePhase name the contract defines", name)
	}
	return platformv1.ResourcePhase(value), nil
}

func transferPhaseValue(name string) (platformv1.TransferPhase, error) {
	value, ok := platformv1.TransferPhase_value[name]
	if !ok {
		return 0, fmt.Errorf("%q is not a TransferPhase name the contract defines", name)
	}
	return platformv1.TransferPhase(value), nil
}

func resourceKindValue(name string) (platformv1.ResourceKind, error) {
	value, ok := platformv1.ResourceKind_value[name]
	if !ok {
		return 0, fmt.Errorf("%q is not a ResourceKind name the contract defines", name)
	}
	return platformv1.ResourceKind(value), nil
}

func storageKindValue(name string) (platformv1.StorageKind, error) {
	value, ok := platformv1.StorageKind_value[name]
	if !ok {
		return 0, fmt.Errorf("%q is not a StorageKind name the contract defines", name)
	}
	return platformv1.StorageKind(value), nil
}
