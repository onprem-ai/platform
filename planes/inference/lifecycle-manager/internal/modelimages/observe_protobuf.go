// The observation→protobuf builders for the model-image loop: the observed
// images, transfer progress, and resource results the node snapshot and
// progress events carry. Enum fields map
// by name through the generated value maps, so a wrong name fails loudly
// instead of silently mapping to zero.

package modelimages

import (
	"fmt"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ToProtobufModelImage maps one observed image, refusing a phase the
// contract does not define the way every sibling mapper refuses: with an
// error the caller logs and skips. A panic once lived here instead — one
// future non-contract phase name from any observation path would have
// killed the whole node process, every replica it supervises with it,
// over a message it could simply have omitted.
func ToProtobufModelImage(image observedImage) (*platformv1.ModelImage, error) {
	phase, err := resourcePhaseValue(image.Phase)
	if err != nil {
		// The observation carries contract names by construction; a wrong
		// name here is a defect in the node's own software, named in full.
		return nil, fmt.Errorf("model image %q carries phase %q: %w", image.ResourceID, image.Phase, err)
	}
	var lastUsedAt *timestamppb.Timestamp
	if image.LastUsedAt != nil {
		lastUsedAt = timestamppb.New(*image.LastUsedAt)
	}
	return &platformv1.ModelImage{
		LastUsedAt:     lastUsedAt,
		ResourceId:     image.ResourceID,
		ImageReference: image.ImageReference,
		Digest:         image.Digest,
		SizeBytes:      image.SizeBytes,
		Phase:          phase,
		Error:          toProtobufErrorDetail(image.Error),
	}, nil
}

// ToProtobufTransferProgress maps one observed transfer.
func ToProtobufTransferProgress(transfer imageTransferObservation) (*platformv1.TransferProgress, error) {
	phase, err := transferPhaseValue(transfer.Phase)
	if err != nil {
		return nil, fmt.Errorf("could not map the transfer %q phase: %w", transfer.TransferID, err)
	}
	resourceKind, err := resourceKindValue(transfer.ResourceKind)
	if err != nil {
		return nil, fmt.Errorf("could not map the transfer %q resource kind: %w", transfer.TransferID, err)
	}
	message := &platformv1.TransferProgress{
		TransferId:      transfer.TransferID,
		ResourceId:      transfer.ResourceID,
		ResourceKind:    resourceKind,
		Phase:           phase,
		CompletedBytes:  transfer.CompletedBytes,
		TotalBytes:      transfer.TotalBytes,
		ProgressPercent: transfer.ProgressPercent,
		Error:           toProtobufErrorDetail(transfer.Error),
		StatusMessage:   transfer.StatusMessage,
		BytesPerSecond:  transfer.BytesPerSecond,
		UpdatedAt:       timestamppb.New(transfer.UpdatedAt),
	}
	if transfer.StartedAt != nil {
		message.StartedAt = timestamppb.New(*transfer.StartedAt)
	}
	return message, nil
}

// ToProtobufResourceResult maps one observed resource result.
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

// ToProtobufStorageInventory maps the image store's storage inventory onto
// the contract's StorageInventory, carried by the node snapshot next to
// the model-weights one.
func ToProtobufStorageInventory(storage *StorageObservation) (*platformv1.StorageInventory, error) {
	if storage == nil {
		return nil, nil
	}
	kind, ok := platformv1.StorageKind_value[storage.Kind]
	if !ok {
		return nil, fmt.Errorf("%q is not a StorageKind name the contract defines", storage.Kind)
	}
	return &platformv1.StorageInventory{
		Kind:           platformv1.StorageKind(kind),
		StorageId:      storage.StorageID,
		CapacityBytes:  uint64(storage.CapacityBytes),  //nolint:gosec // non-negative kernel statfs measurement; fits int64, so the conversion cannot wrap
		UsedBytes:      uint64(storage.UsedBytes),      //nolint:gosec // non-negative kernel statfs measurement; fits int64, so the conversion cannot wrap
		AvailableBytes: uint64(storage.AvailableBytes), //nolint:gosec // non-negative kernel statfs measurement; fits int64, so the conversion cannot wrap
		Writable:       storage.Writable,
		Error:          toProtobufErrorDetail(storage.Error),
	}, nil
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
