package modelweights

import (
	"strings"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

func TestToProtobufModelWeightDirectoryMapsEveryField(t *testing.T) {
	directory := directoryObservation{
		ResourceID:    "mw-1",
		Provider:      "onprem-ai",
		DirectoryName: "org--model",
		SizeBytes:     1024,
		Phase:         ResourcePhaseReady,
	}
	message, err := ToProtobufModelWeightDirectory(directory)
	if err != nil {
		t.Fatalf("ToProtobufModelWeightDirectory() error = %v", err)
	}
	if message.GetResourceId() != "mw-1" || message.GetProvider() != "onprem-ai" ||
		message.GetDirectoryName() != "org--model" || message.GetSizeBytes() != 1024 {
		t.Fatalf("directory = %+v", message)
	}
	if message.GetPhase() != platformv1.ResourcePhase_RESOURCE_PHASE_READY {
		t.Fatalf("phase = %v", message.GetPhase())
	}
	if message.GetError() != nil {
		t.Fatalf("error = %+v, want unset", message.GetError())
	}
	if len(message.GetFiles()) != 0 {
		t.Fatalf("files = %+v, want unset exactly as the mapping leaves them", message.GetFiles())
	}

	failed := directory
	failed.Phase = resourcePhaseFailed
	failed.Error = &ResourceError{
		Code:      "model-weight-download-failed",
		Message:   "the origin refused the range request",
		Retryable: true,
		Context:   map[string]string{"model_weights_cache_key": "mw-1"},
	}
	message, err = ToProtobufModelWeightDirectory(failed)
	if err != nil {
		t.Fatalf("ToProtobufModelWeightDirectory() error = %v", err)
	}
	if message.GetPhase() != platformv1.ResourcePhase_RESOURCE_PHASE_FAILED {
		t.Fatalf("phase = %v", message.GetPhase())
	}
	if message.GetError().GetCode() != "model-weight-download-failed" ||
		message.GetError().GetMessage() != "the origin refused the range request" ||
		!message.GetError().GetRetryable() ||
		message.GetError().GetContext()["model_weights_cache_key"] != "mw-1" {
		t.Fatalf("error = %+v, want the complete detail", message.GetError())
	}
}

func TestToProtobufTransferProgressMapsEveryField(t *testing.T) {
	startedAt := time.Date(2026, 9, 11, 11, 34, 38, 696972000, time.UTC)
	updatedAt := time.Date(2026, 9, 11, 11, 48, 4, 982682000, time.UTC)
	nextRetryAt := time.Date(2026, 9, 11, 11, 48, 35, 250000000, time.UTC)
	transfer := TransferObservation{
		TransferID:      "transfer-1",
		ResourceID:      "mw-1",
		ResourceKind:    resourceKindModelWeight,
		Phase:           transferPhaseDownloading,
		CompletedBytes:  512,
		TotalBytes:      1024,
		ProgressPercent: 50,
		BytesPerSecond:  128,
		StatusMessage:   "Downloading 3 of 12 files",
		StartedAt:       &startedAt,
		UpdatedAt:       updatedAt,
		NextRetryAt:     &nextRetryAt,
	}
	message, err := ToProtobufTransferProgress(transfer)
	if err != nil {
		t.Fatalf("ToProtobufTransferProgress() error = %v", err)
	}
	if message.GetTransferId() != "transfer-1" || message.GetResourceId() != "mw-1" ||
		message.GetResourceKind() != platformv1.ResourceKind_RESOURCE_KIND_MODEL_WEIGHT ||
		message.GetPhase() != platformv1.TransferPhase_TRANSFER_PHASE_DOWNLOADING {
		t.Fatalf("transfer = %+v", message)
	}
	if message.GetCompletedBytes() != 512 || message.GetTotalBytes() != 1024 ||
		message.GetProgressPercent() != 50 || message.GetBytesPerSecond() != 128 {
		t.Fatalf("transfer progress = %+v", message)
	}
	if message.GetStatusMessage() != "Downloading 3 of 12 files" {
		t.Fatalf("status message = %q", message.GetStatusMessage())
	}
	if !message.GetUpdatedAt().AsTime().Equal(updatedAt) {
		t.Fatalf("updated_at = %v, want the job's progress timestamp", message.GetUpdatedAt().AsTime())
	}
	if message.GetStartedAt() == nil || !message.GetStartedAt().AsTime().Equal(startedAt) {
		t.Fatalf("started_at = %v, want the job's started timestamp", message.GetStartedAt())
	}
	if message.GetNextRetryAt() == nil || !message.GetNextRetryAt().AsTime().Equal(nextRetryAt) {
		t.Fatalf("next_retry_at = %v, want the retry backoff's deadline", message.GetNextRetryAt())
	}

	// An Observation without timestamps still sets updated_at (the mapping
	// time is the closest honest value) and leaves started_at and
	// next_retry_at unset.
	bare := transfer
	bare.StartedAt = nil
	bare.UpdatedAt = time.Time{}
	bare.NextRetryAt = nil
	message, err = ToProtobufTransferProgress(bare)
	if err != nil {
		t.Fatalf("ToProtobufTransferProgress() error = %v", err)
	}
	if message.GetUpdatedAt() == nil || message.GetUpdatedAt().AsTime().IsZero() {
		t.Fatal("updated_at is unset; the mapping time is the closest honest value")
	}
	if message.GetStartedAt() != nil {
		t.Fatal("started_at should stay unset when the Observation carries none")
	}
	if message.GetNextRetryAt() != nil {
		t.Fatal("next_retry_at should stay unset when the Observation carries none")
	}
}

func TestToProtobufStorageMapsEveryField(t *testing.T) {
	storage := storageObservation{
		Kind:           storageKindModelWeights,
		storageID:      "model-weights",
		CapacityBytes:  1000,
		UsedBytes:      400,
		AvailableBytes: 600,
		Writable:       true,
	}
	message, err := ToProtobufStorage(storage)
	if err != nil {
		t.Fatalf("ToProtobufStorage() error = %v", err)
	}
	if message.GetKind() != platformv1.StorageKind_STORAGE_KIND_MODEL_WEIGHTS ||
		message.GetStorageId() != "model-weights" || message.GetCapacityBytes() != 1000 ||
		message.GetUsedBytes() != 400 || message.GetAvailableBytes() != 600 || !message.GetWritable() {
		t.Fatalf("storage = %+v", message)
	}
}

func TestToProtobufMappingsRefuseUnknownNamesLoudly(t *testing.T) {
	_, err := ToProtobufModelWeightDirectory(directoryObservation{Phase: "READY"})
	if err == nil || !strings.Contains(err.Error(), `"READY" is not a ResourcePhase name`) {
		t.Fatalf("error = %v, want a loud unknown-name refusal", err)
	}
	_, err = ToProtobufTransferProgress(TransferObservation{Phase: "downloading"})
	if err == nil || !strings.Contains(err.Error(), "TransferPhase") {
		t.Fatalf("error = %v, want a loud unknown-name refusal", err)
	}
	_, err = ToProtobufTransferProgress(TransferObservation{Phase: transferPhaseDownloading, ResourceKind: "weights"})
	if err == nil || !strings.Contains(err.Error(), "ResourceKind") {
		t.Fatalf("error = %v, want a loud unknown-name refusal", err)
	}
	_, err = ToProtobufStorage(storageObservation{Kind: "disk"})
	if err == nil || !strings.Contains(err.Error(), "StorageKind") {
		t.Fatalf("error = %v, want a loud unknown-name refusal", err)
	}
}

func TestToProtobufResourceResultCarriesTheObservedKind(t *testing.T) {
	result := resourceResultObservation{
		ResourceID:   "mw-1",
		ResourceKind: resourceKindModelWeight,
		Phase:        resourcePhaseInProgress,
	}
	message, err := ToProtobufResourceResult(result)
	if err != nil {
		t.Fatalf("ToProtobufResourceResult() error = %v", err)
	}
	if message.GetKind() != platformv1.ResourceKind_RESOURCE_KIND_MODEL_WEIGHT ||
		message.GetPhase() != platformv1.ResourcePhase_RESOURCE_PHASE_IN_PROGRESS {
		t.Fatalf("result = %+v", message)
	}
}

// TestACachedFilesetReportsItsLastUse: the time a replica last released it
// rides the report; a fileset no replica used reports none.
func TestACachedFilesetReportsItsLastUse(t *testing.T) {
	usedAt := time.Date(2026, 12, 30, 9, 14, 2, 0, time.UTC)
	used, err := ToProtobufCachedFileSet(directoryObservation{ResourceID: "key", Provider: "onprem-ai", DirectoryName: "key", Phase: ResourcePhaseReady, LastUsedAt: &usedAt})
	if err != nil {
		t.Fatal(err)
	}
	if !used.GetLastUsedAt().AsTime().Equal(usedAt) {
		t.Fatalf("last_used_at = %v, want %s", used.GetLastUsedAt(), usedAt)
	}
	unused, err := ToProtobufCachedFileSet(directoryObservation{ResourceID: "other", Provider: "onprem-ai", DirectoryName: "other", Phase: ResourcePhaseReady})
	if err != nil {
		t.Fatal(err)
	}
	if unused.LastUsedAt != nil {
		t.Fatalf("a fileset no replica used reports last_used_at %v", unused.LastUsedAt)
	}
}
