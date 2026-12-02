package reconciliation

import (
	"reflect"
	"testing"
)

// A replica that waits for a download or a pull that failed names the
// error report that holds the cause, so its card links the report.
func TestAWaitOnAFailedDependencyNamesItsErrorReport(t *testing.T) {
	weights := []ObservedModelWeightDirectory{
		{ResourceID: "model-a", Provider: "onprem-ai", DirectoryName: "model-a", Phase: resourcePhaseReady},
		{
			ResourceID: "model-b", Provider: "onprem-ai", DirectoryName: "model-b", Phase: resourcePhaseFailed,
			Error: &ResourceErrorDetail{
				Code: "download-failed", Message: "Download of model-b from the model storage failed.\nCause: storage returned HTTP 404",
				Context: map[string]string{errorReportIDContextKey: "___probe___download-report"},
			},
		},
	}
	images := []ObservedModelImage{{
		ResourceID: "registry.example.com/app:1.0", Phase: resourcePhaseFailed,
		Error: &ResourceErrorDetail{
			Code: "model-image-pull-failed", Message: "Image pull failed.\nCause: manifest unknown",
			Context: map[string]string{errorReportIDContextKey: "___probe___pull-report"},
		},
	}}
	readiness := ArtifactReadinessFromObservations(weights, images)
	if got := readiness.ModelWeightErrorReportIDs["onprem-ai/model-b"]; got != "___probe___download-report" {
		t.Fatalf("the weight's error report = %q, want the download's", got)
	}
	if got := readiness.ModelImageErrorReportIDs["registry.example.com/app:1.0"]; got != "___probe___pull-report" {
		t.Fatalf("the image's error report = %q, want the pull's", got)
	}
	if _, named := readiness.ModelWeightErrorReportIDs["onprem-ai/model-a"]; named {
		t.Fatal("a ready weight names an error report")
	}

	// The first unready dependency's report: the weights before the images.
	status := evaluateDependencies(containerTestSpec(), readiness)
	if !status.Blocked || status.ErrorReportID != "___probe___download-report" {
		t.Fatalf("the wait = %+v, want blocked, naming the download's report", status)
	}

	// The weights ready: the pull's report.
	readiness.ModelWeightDirectories["onprem-ai/model-b"] = resourcePhaseReady
	if status := evaluateDependencies(containerTestSpec(), readiness); status.ErrorReportID != "___probe___pull-report" {
		t.Fatalf("the wait = %+v, want it to name the pull's report", status)
	}

	// A dependency that is only in progress names none.
	readiness.ModelImages["registry.example.com/app:1.0"] = "RESOURCE_PHASE_IN_PROGRESS"
	delete(readiness.ModelImageErrorReportIDs, "registry.example.com/app:1.0")
	if status := evaluateDependencies(containerTestSpec(), readiness); status.ErrorReportID != "" {
		t.Fatalf("the wait = %+v, want no report while nothing failed", status)
	}
}

// The replicas that need a model weight directory or a model image are
// the ones a failed download or pull keeps waiting: listed with their
// service and phase, sorted, without the replicas leaving the node.
func TestTheReplicasNeedingAWeightOrAnImageAreListed(t *testing.T) {
	waitingSpec := containerTestSpec()
	otherService := containerTestSpec()
	otherService.InferenceServiceID = "service-2"
	otherService.InferenceServiceReplicaID = "replica-0"
	otherService.ModelWeightDirectories = nil
	otherService.Containers = &containerExecution{Containers: []ContainerSpec{{Name: "engine", ModelImageID: "registry.example.com/other:2.0"}}}
	leaving := containerTestSpec()
	leaving.InferenceServiceReplicaID = "replica-9"
	reconciler := &ReplicaReconciler{trackedReplicas: map[string]*trackedReplica{
		"replica-1": {spec: waitingSpec, phase: phaseDependenciesBlocked},
		"replica-0": {spec: otherService, phase: phaseDependenciesLoading},
		"replica-9": {spec: leaving, phase: phaseStopping},
	}}

	if got, want := reconciler.ReplicasNeedingModelWeightDirectory("onprem-ai/model-b"), []WaitingReplica{
		{InferenceServiceReplicaID: "replica-1", InferenceServiceID: "service-1", Phase: phaseDependenciesBlocked},
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the replicas needing the mounted weights = %+v, want %+v", got, want)
	}
	if got, want := reconciler.ReplicasNeedingModelImage("registry.example.com/other:2.0"), []WaitingReplica{
		{InferenceServiceReplicaID: "replica-0", InferenceServiceID: "service-2", Phase: phaseDependenciesLoading},
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("the replicas needing the other image = %+v, want %+v", got, want)
	}
	if got := reconciler.ReplicasNeedingModelImage("registry.example.com/unused:1.0"); len(got) != 0 {
		t.Fatalf("the replicas needing an unused image = %+v, want none", got)
	}
}
