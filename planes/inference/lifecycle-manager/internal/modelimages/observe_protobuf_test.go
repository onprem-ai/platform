package modelimages

import (
	"strings"
	"testing"
	"time"
)

// One pull's folded stream — real layer byte counts from Docker's
// progressDetail events — must survive the protobuf mapping whole: the
// bytes, the percent (100 when completed, else
// the floor of completed*100/total capped at 100, 0 without a total), the
// LIVE bytes-per-second while the transfer is downloading, and both
// timestamps. The Docker seam is faked by the pure ProgressTracker — no
// Docker, no GPU, no provider.
func TestToProtobufTransferProgressCarriesAFoldedPullStreamWhole(t *testing.T) {
	tracker := NewProgressTracker()
	tracker.Observe("Pulling fs layer", "layer-1", 0, 0)
	tracker.Observe("Downloading", "layer-1", 1500, 3000)
	tracker.Observe("Pulling fs layer", "layer-2", 0, 0)
	tracker.Observe("Downloading", "layer-2", 1000, 1000)
	tracker.Observe("Pull complete", "layer-2", 1000, 1000)
	startedAt := time.Date(2026, 9, 11, 11, 34, 38, 0, time.UTC)
	updatedAt := startedAt.Add(90 * time.Second)
	pull := &pullAttempt{
		spec: Spec{
			ModelImageID:   "vllm/vllm-openai:v0.27.1",
			ImageReference: "vllm/vllm-openai:v0.27.1",
			ExpectedDigest: "sha256:" + strings.Repeat("a", 64),
		},
		transferID:     "transfer-1",
		tracker:        tracker,
		startedAt:      &startedAt,
		updatedAt:      updatedAt,
		bytesPerSecond: 27, // the live window's rate while the bytes flow
	}

	transfer, err := pullTransferObservation(pull)
	if err != nil {
		t.Fatalf("pullTransferObservation() error = %v", err)
	}
	if transfer.CompletedBytes != 2500 || transfer.TotalBytes != 4000 {
		t.Fatalf("bytes = %d/%d, want the folded layer bytes 2500/4000", transfer.CompletedBytes, transfer.TotalBytes)
	}
	if transfer.ProgressPercent != 62 { // floor(2500*100/4000)
		t.Fatalf("percent = %d, want 62", transfer.ProgressPercent)
	}
	if transfer.StartedAt == nil || !transfer.StartedAt.Equal(startedAt) {
		t.Fatalf("started_at = %v, want the pull's start", transfer.StartedAt)
	}
	if !transfer.UpdatedAt.Equal(updatedAt) {
		t.Fatalf("updated_at = %v, want the pull's last event time", transfer.UpdatedAt)
	}
	if transfer.BytesPerSecond != 27 {
		t.Fatalf("bytes_per_second = %d, want the live window's rate while DOWNLOADING", transfer.BytesPerSecond)
	}

	message, err := ToProtobufTransferProgress(transfer)
	if err != nil {
		t.Fatalf("ToProtobufTransferProgress() error = %v", err)
	}
	if message.GetCompletedBytes() != 2500 || message.GetTotalBytes() != 4000 || message.GetProgressPercent() != 62 {
		t.Fatalf("wire progress = %d/%d %d%%, want the folded bytes and percent whole",
			message.GetCompletedBytes(), message.GetTotalBytes(), message.GetProgressPercent())
	}
	if message.GetStartedAt() == nil || !message.GetStartedAt().AsTime().Equal(startedAt) {
		t.Fatalf("wire started_at = %v, want the pull's start", message.GetStartedAt())
	}
	if !message.GetUpdatedAt().AsTime().Equal(updatedAt) {
		t.Fatalf("wire updated_at = %v, want the pull's last event time", message.GetUpdatedAt())
	}
	if message.GetBytesPerSecond() != 27 {
		t.Fatalf("wire bytes_per_second = %d, want the live rate carried whole", message.GetBytesPerSecond())
	}
	if message.GetPhase().String() != "TRANSFER_PHASE_DOWNLOADING" {
		t.Fatalf("wire phase = %s, want DOWNLOADING for a pulling transfer with no layer extracting", message.GetPhase())
	}

	// The same stream settled completed: a flat 100, the timestamps
	// intact, and the rate zeroed — a stage change is not transfer
	// throughput.
	pull.setStage(StageCompleted, updatedAt)
	completed, err := pullTransferObservation(pull)
	if err != nil {
		t.Fatalf("pullTransferObservation() error = %v", err)
	}
	message, err = ToProtobufTransferProgress(completed)
	if err != nil {
		t.Fatalf("ToProtobufTransferProgress() error = %v", err)
	}
	if message.GetProgressPercent() != 100 {
		t.Fatalf("wire percent = %d, want a flat 100 for the completed pull", message.GetProgressPercent())
	}
	if message.GetBytesPerSecond() != 0 {
		t.Fatalf("wire bytes_per_second = %d, want 0 after the settle zeroed the rate", message.GetBytesPerSecond())
	}
	if message.GetStartedAt() == nil || message.GetUpdatedAt() == nil {
		t.Fatal("the completed transfer's timestamps must survive the mapping")
	}
}

// The container image store's inventory survives the protobuf mapping —
// the NodeSnapshot carries it next to the model-weights one, so the panel
// knows BOTH stores.
func TestToProtobufStorageInventoryCarriesTheImageStoreWhole(t *testing.T) {
	// A measured inventory: the kind, the storage id, the byte counts,
	// writable (the Docker daemon writes the store), no error.
	measured := &StorageObservation{
		Kind:           storageKindModelRegistry,
		StorageID:      modelImagesStorageID,
		CapacityBytes:  500 << 30,
		UsedBytes:      100 << 30,
		AvailableBytes: 400 << 30,
		Writable:       true,
	}
	message, err := ToProtobufStorageInventory(measured)
	if err != nil {
		t.Fatalf("ToProtobufStorageInventory() error = %v", err)
	}
	if message.GetKind().String() != "STORAGE_KIND_MODEL_REGISTRY" {
		t.Fatalf("kind = %s, want STORAGE_KIND_MODEL_REGISTRY", message.GetKind())
	}
	if message.GetStorageId() != "container-images" {
		t.Fatalf("storage_id = %q, want the pinned container-images", message.GetStorageId())
	}
	if message.GetCapacityBytes() != 500<<30 || message.GetUsedBytes() != 100<<30 || message.GetAvailableBytes() != 400<<30 {
		t.Fatalf("bytes = %d/%d/%d, want the measured counts whole",
			message.GetCapacityBytes(), message.GetUsedBytes(), message.GetAvailableBytes())
	}
	if !message.GetWritable() {
		t.Fatal("writable = false, want true: the Docker daemon writes the store")
	}
	if message.GetError() != nil {
		t.Fatalf("error = %+v, want none for a measured inventory", message.GetError())
	}

	// An inventory that could not be measured: zeros, not writable, the
	// complete reason under model-images-storage-unavailable.
	unavailable := &StorageObservation{
		Kind:      storageKindModelRegistry,
		StorageID: modelImagesStorageID,
		Writable:  false,
		Error: &ResourceError{
			Code:      reasonImagesStorageUnavailable,
			Message:   "Could not inspect the Docker image store at /var/lib/docker: connection refused",
			Retryable: true,
			Context:   map[string]string{"docker_root_dir": "/var/lib/docker"},
		},
	}
	message, err = ToProtobufStorageInventory(unavailable)
	if err != nil {
		t.Fatalf("ToProtobufStorageInventory() error = %v", err)
	}
	if message.GetCapacityBytes() != 0 || message.GetWritable() {
		t.Fatalf("inventory = %+v, want zeros and not writable", message)
	}
	if message.GetError().GetCode() != reasonImagesStorageUnavailable ||
		!strings.Contains(message.GetError().GetMessage(), "connection refused") {
		t.Fatalf("error = %+v, want the complete reason carried whole", message.GetError())
	}

	// A direct-process node reports no inventory at all.
	if message, err := ToProtobufStorageInventory(nil); err != nil || message != nil {
		t.Fatalf("nil inventory mapped to (%+v, %v), want (nil, nil)", message, err)
	}

	// An unknown kind is a loud mapping error, never a silent guess.
	if _, err := ToProtobufStorageInventory(&StorageObservation{Kind: "STORAGE_KIND_NOT_A_KIND"}); err == nil ||
		!strings.Contains(err.Error(), "STORAGE_KIND_NOT_A_KIND") {
		t.Fatalf("unknown kind error = %v, want a loud error naming the kind", err)
	}
}

// TestToProtobufModelImageRefusesANonContractPhaseWithoutKillingTheProcess
// pins the review finding: the mapper once PANICKED on a phase the
// contract does not define — one future non-contract phase name from any
// observation path would have killed the whole node process, every
// replica it supervises with it, over a message it could simply have
// omitted. The mapper returns the error its siblings return.
func TestToProtobufModelImageRefusesANonContractPhaseWithoutKillingTheProcess(t *testing.T) {
	_, err := ToProtobufModelImage(observedImage{
		ResourceID:     "image-a:v1",
		ImageReference: "image-a:v1",
		Phase:          "NOT_A_CONTRACT_PHASE",
	})
	if err == nil {
		t.Fatal("a non-contract phase was accepted by the mapper")
	}
	if !strings.Contains(err.Error(), "NOT_A_CONTRACT_PHASE") ||
		!strings.Contains(err.Error(), "not a ResourcePhase name the contract defines") {
		t.Fatalf("the refusal = %v, want the phase named with the contract reason", err)
	}
}

// TestAModelImageReportsItsLastUse: the time a replica last released it rides
// the report; an image no replica ran reports none.
func TestAModelImageReportsItsLastUse(t *testing.T) {
	usedAt := time.Date(2026, 12, 30, 9, 14, 2, 0, time.UTC)
	used, err := ToProtobufModelImage(observedImage{ResourceID: "image-1", Phase: resourcePhaseReady, LastUsedAt: &usedAt})
	if err != nil {
		t.Fatal(err)
	}
	if !used.GetLastUsedAt().AsTime().Equal(usedAt) {
		t.Fatalf("last_used_at = %v, want %s", used.GetLastUsedAt(), usedAt)
	}
	unused, err := ToProtobufModelImage(observedImage{ResourceID: "image-2", Phase: resourcePhaseReady})
	if err != nil {
		t.Fatal(err)
	}
	if unused.LastUsedAt != nil {
		t.Fatalf("an image no replica ran reports last_used_at %v", unused.LastUsedAt)
	}
}
