package managementstream

import (
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestProgressDecisionIgnoresTimestampOnlyTransferChanges(t *testing.T) {
	history := progressHistory{}
	transfer := &platformv1.TransferProgress{TransferId: "___probe___transfer", CompletedBytes: 10, TotalBytes: 100}
	first := history.observe(WorkloadObservation{Transfers: []*platformv1.TransferProgress{transfer}})
	if len(first.transfers) != 1 {
		t.Fatal("the first transfer must be reported")
	}
	changedTime := proto.Clone(transfer).(*platformv1.TransferProgress)
	changedTime.UpdatedAt = timestamppb.New(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	unchanged := history.observe(WorkloadObservation{Transfers: []*platformv1.TransferProgress{changedTime}})
	if len(unchanged.transfers) != 0 || unchanged.snapshot {
		t.Fatalf("timestamp-only observation caused effects: %+v", unchanged)
	}
	changedTime.CompletedBytes = 50
	progress := history.observe(WorkloadObservation{Transfers: []*platformv1.TransferProgress{changedTime}})
	if len(progress.transfers) != 1 || progress.transfers[0].CompletedBytes != 50 {
		t.Fatalf("progress effects = %+v", progress)
	}
}

func TestProgressDecisionTreatsCollectionReorderingAsUnchanged(t *testing.T) {
	history := progressHistory{}
	first := &platformv1.InferenceServiceReplicaStatus{InferenceServiceReplicaId: "___probe___a"}
	second := &platformv1.InferenceServiceReplicaStatus{InferenceServiceReplicaId: "___probe___b"}
	history.observe(WorkloadObservation{Replicas: []*platformv1.InferenceServiceReplicaStatus{first, second}})
	changes := history.observe(WorkloadObservation{Replicas: []*platformv1.InferenceServiceReplicaStatus{second, first}})
	if len(changes.replicas) != 0 || changes.snapshot {
		t.Fatalf("reordering caused effects: %+v", changes)
	}
	removed := history.observe(WorkloadObservation{Replicas: []*platformv1.InferenceServiceReplicaStatus{first}})
	if !removed.snapshot {
		t.Fatal("removing a replica did not request a snapshot")
	}
	reappeared := history.observe(WorkloadObservation{Replicas: []*platformv1.InferenceServiceReplicaStatus{first, second}})
	if !reappeared.snapshot || len(reappeared.replicas) != 1 || reappeared.replicas[0].InferenceServiceReplicaId != second.InferenceServiceReplicaId {
		t.Fatalf("reappearing replica effects = %+v", reappeared)
	}
}

func TestProgressDecisionReportsPhaseChangesAndOwnsItsFingerprints(t *testing.T) {
	history := progressHistory{}
	replica := &platformv1.InferenceServiceReplicaStatus{InferenceServiceReplicaId: "___probe___replica"}
	history.observe(WorkloadObservation{Replicas: []*platformv1.InferenceServiceReplicaStatus{replica}})
	replica.Phase = platformv1.InferenceServiceReplicaPhase_INFERENCE_SERVICE_REPLICA_PHASE_READY
	changes := history.observe(WorkloadObservation{Replicas: []*platformv1.InferenceServiceReplicaStatus{replica}})
	if len(changes.replicas) != 1 || !changes.snapshot {
		t.Fatalf("phase change effects = %+v", changes)
	}
	stable := history.observe(WorkloadObservation{Replicas: []*platformv1.InferenceServiceReplicaStatus{replica}})
	if len(stable.replicas) != 0 || stable.snapshot {
		t.Fatalf("stable observation caused effects: %+v", stable)
	}
}

func TestProgressDecisionReportsABenchmarkFileSetChange(t *testing.T) {
	// A benchmark set is not a model weight: only CachedFileSets carries it,
	// and its change must send a snapshot as a model weight's does.
	history := progressHistory{}
	benchmarks := &platformv1.CachedFileSet{
		Provider: "onprem-ai", CacheKey: "___probe___benchmarks", DirectoryName: "___probe___benchmarks",
		ContentKind: platformv1.ContentKind_CONTENT_KIND_BENCHMARKS,
		Phase:       platformv1.ResourcePhase_RESOURCE_PHASE_PENDING,
	}
	history.observe(WorkloadObservation{CachedFileSets: []*platformv1.CachedFileSet{benchmarks}})
	ready := proto.Clone(benchmarks).(*platformv1.CachedFileSet)
	ready.Phase = platformv1.ResourcePhase_RESOURCE_PHASE_READY
	ready.SizeBytes = 1 << 20
	if changes := history.observe(WorkloadObservation{CachedFileSets: []*platformv1.CachedFileSet{ready}}); !changes.snapshot {
		t.Fatal("a benchmark file set that became ready requested no snapshot")
	}
	if stable := history.observe(WorkloadObservation{CachedFileSets: []*platformv1.CachedFileSet{ready}}); stable.snapshot {
		t.Fatal("an unchanged benchmark file set requested a snapshot")
	}
	if removed := history.observe(WorkloadObservation{}); !removed.snapshot {
		t.Fatal("a removed benchmark file set requested no snapshot")
	}
}
