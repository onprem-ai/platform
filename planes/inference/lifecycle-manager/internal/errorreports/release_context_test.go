package errorreports

import "testing"

// Every report names the release of the node that wrote it, without
// writing into the caller's map, and never overrides a release the caller
// named itself.
func TestEveryReportCarriesTheNodesRelease(t *testing.T) {
	callers := map[string]string{"inference_service_replica_id": "replica-1"}
	got := withInferenceNodeRelease(callers, "5.9.0")
	if got[InferenceNodeReleaseContextKey] != "5.9.0" || got["inference_service_replica_id"] != "replica-1" {
		t.Fatalf("context = %v, want the release beside the caller's entries", got)
	}
	if _, written := callers[InferenceNodeReleaseContextKey]; written {
		t.Fatal("the caller's map was written")
	}
	named := map[string]string{InferenceNodeReleaseContextKey: "5.8.2"}
	if withInferenceNodeRelease(named, "5.9.0")[InferenceNodeReleaseContextKey] != "5.8.2" {
		t.Fatal("a release the caller named was overridden")
	}
	if len(withInferenceNodeRelease(nil, "")) != 0 {
		t.Fatal("an empty release added an entry")
	}
}
