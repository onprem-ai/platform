package reconciliation

import (
	"context"
	"errors"
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"google.golang.org/protobuf/types/known/durationpb"
)

func directProcessSpec(engine platformv1.InferenceEngine) *platformv1.InferenceServiceReplicaSpec {
	return &platformv1.InferenceServiceReplicaSpec{
		InferenceServiceReplicaId: "replica-1",
		InferenceServiceId:        "service-1",
		ModelWeightDirectories:    []string{"onprem-ai/model-a"},
		Gpu: &platformv1.GpuRequest{
			Mode:      platformv1.GpuMode_GPU_MODE_FULL,
			DeviceIds: []string{"GPU-abc"},
		},
		Transition: &platformv1.ReplicaTransitionPolicy{
			GpuDrain: &platformv1.GpuDrainPolicy{
				MaximumUsedVramBytes: 512,
				StableFor:            durationpb.New(1_000_000_000),
				Timeout:              durationpb.New(30_000_000_000),
				PollInterval:         durationpb.New(1_000_000_000),
			},
		},
		Execution: &platformv1.InferenceServiceReplicaSpec_DirectProcess{
			DirectProcess: &platformv1.DirectProcessExecutionSpec{
				Engine: engine,
				Args:   []string{"--model", "model-a", "--port", "8080"},
				Environment: []*platformv1.EnvironmentVariable{
					{Name: "VLLM_USE_V1", Source: &platformv1.EnvironmentVariable_Value{Value: "1"}},
				},
				HealthCheck: &platformv1.HealthCheckSpec{
					Probe: &platformv1.HealthCheckSpec_Http{
						Http: &platformv1.HttpHealthCheck{Path: "/health", Port: 8080},
					},
					Interval:    durationpb.New(5_000_000_000),
					Timeout:     durationpb.New(2_000_000_000),
					StartPeriod: durationpb.New(30_000_000_000),
					Retries:     3,
				},
			},
		},
	}
}

func TestDirectProcessSpecLlamaServerIsAccepted(t *testing.T) {
	spec, err := replicaSpecFromProtobuf(directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER))
	if err != nil {
		t.Fatalf("replicaSpecFromProtobuf() error = %v, want nil (vLLM is supported)", err)
	}
	if spec.DirectProcess == nil {
		t.Fatal("DirectProcess is nil")
	}
	if spec.DirectProcess.Engine != "INFERENCE_ENGINE_LLAMA_SERVER" {
		t.Fatalf("engine = %q", spec.DirectProcess.Engine)
	}
	if len(spec.DirectProcess.Args) != 4 {
		t.Fatalf("args = %v", spec.DirectProcess.Args)
	}
	if spec.DirectProcess.Environment["VLLM_USE_V1"] != "1" {
		t.Fatalf("environment = %v", spec.DirectProcess.Environment)
	}
	if spec.DirectProcess.healthCheck == nil || spec.DirectProcess.healthCheck.Kind != "http" {
		t.Fatalf("health check = %+v", spec.DirectProcess.healthCheck)
	}
	if spec.DirectProcess.healthCheck.Path != "/health" {
		t.Fatalf("path = %q", spec.DirectProcess.healthCheck.Path)
	}
	if spec.SpecFingerprint == "" {
		t.Fatal("fingerprint is empty")
	}
}

func TestDirectProcessSpecMLXLMIsAccepted(t *testing.T) {
	_, err := replicaSpecFromProtobuf(directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_MLX_LM))
	if err != nil {
		t.Fatalf("error = %v, want nil (MLX-LM is a registered native engine)", err)
	}
}

func TestDirectProcessSpecRefusesUnsupportedEngine(t *testing.T) {
	// vLLM is a container-path engine: refused as a direct process with the
	// reason an operator needs, not a bare "unsupported".
	spec := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_VLLM)
	_, err := replicaSpecFromProtobuf(spec)
	if err == nil {
		t.Fatal("a container-path engine was accepted as a direct process")
	}
	var invalid *specInvalidError
	ok := errors.As(err, &invalid)
	if !ok || invalid.Code != engineNotSupportedCode {
		t.Fatalf("error = %v, want the engine-not-supported code", err)
	}
	for _, want := range []string{
		"Linux datacenter engine",
		"model container",
		"plain node processes",
		"INFERENCE_ENGINE_LLAMA_SERVER",
	} {
		if !strings.Contains(invalid.Message, want) {
			t.Fatalf("message = %q, want it to carry %q", invalid.Message, want)
		}
	}

	// An unknown engine is refused with the registered list.
	unknown := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_UNSPECIFIED)
	_, err = replicaSpecFromProtobuf(unknown)
	if err == nil {
		t.Fatal("an unspecified engine was accepted")
	}
	if !errors.As(err, &invalid) || invalid.Code != engineNotSupportedCode {
		t.Fatalf("error = %v, want the engine-not-supported code", err)
	}
}

// TestDirectProcessSpecRefusesSeveralModelWeightDirectories pins the
// defect this change fixes: the direct-process adapter took only the
// FIRST model weight directory as the engine's model path while the
// container path served every declared directory, so one desired-state
// concept meant "all are available" in one execution mode and "only the
// first" in the other — a spec with a model plus an adapter directory
// silently launched an engine that saw only the model. The boundary
// refuses the ambiguous spec with the deployment-plan next step.
func TestDirectProcessSpecRefusesSeveralModelWeightDirectories(t *testing.T) {
	spec := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	spec.ModelWeightDirectories = []string{"onprem-ai/model-a", "onprem-ai/adapter-b"}
	_, err := replicaSpecFromProtobuf(spec)
	if err == nil {
		t.Fatal("a direct-process spec with several model weight directories was accepted; the engine would silently see only the first")
	}
	if !strings.Contains(err.Error(), "accepts one model weight directory") ||
		!strings.Contains(err.Error(), "onprem-ai/model-a, onprem-ai/adapter-b") ||
		!strings.Contains(err.Error(), "Use a deployment plan") {
		t.Fatalf("error = %v, want the refusal naming both directories and the deployment-plan next step", err)
	}
	// One directory stays fine: the single-model engine shape the adapter
	// has always served.
	single := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	single.ModelWeightDirectories = []string{"onprem-ai/model-a"}
	if _, err := replicaSpecFromProtobuf(single); err != nil {
		t.Fatalf("a one-directory direct-process spec was refused: %v", err)
	}
}

func TestDirectProcessSpecRequiresHealthCheck(t *testing.T) {
	spec := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	spec.GetDirectProcess().HealthCheck = nil
	_, err := replicaSpecFromProtobuf(spec)
	if err == nil {
		t.Fatal("a spec without a health check was accepted")
	}
	if !strings.Contains(err.Error(), "requires a health_check") {
		t.Fatalf("error = %v, want the health-check requirement", err)
	}
}

func TestDirectProcessSpecRefusesSecretEnvironment(t *testing.T) {
	spec := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	spec.GetDirectProcess().Environment = []*platformv1.EnvironmentVariable{
		{Name: "API_KEY", Source: &platformv1.EnvironmentVariable_SecretId{SecretId: "secret-123"}},
	}
	_, err := replicaSpecFromProtobuf(spec)
	if err == nil {
		t.Fatal("a secret-backed environment variable was accepted")
	}
	var invalid *specInvalidError
	ok := errors.As(err, &invalid)
	if !ok || invalid.Code != secretSourceNotSupportedCode {
		t.Fatalf("error = %+v, want the secret-source code", err)
	}
}

func TestReplicaSpecRefusesMIGMode(t *testing.T) {
	spec := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	spec.Gpu.Mode = platformv1.GpuMode_GPU_MODE_MIG
	_, err := replicaSpecFromProtobuf(spec)
	if err == nil {
		t.Fatal("GPU_MODE_MIG was accepted")
	}
	var invalid *specInvalidError
	ok := errors.As(err, &invalid)
	if !ok || invalid.Code != gpuModeNotSupportedCode {
		t.Fatalf("error = %+v, want the gpu-mode code", err)
	}
}

func TestReplicaSpecRefusesGPUsWithoutDrainPolicy(t *testing.T) {
	spec := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	spec.Transition.GpuDrain = nil
	_, err := replicaSpecFromProtobuf(spec)
	if err == nil {
		t.Fatal("GPUs without a drain policy were accepted")
	}
	var invalid *specInvalidError
	ok := errors.As(err, &invalid)
	if !ok || invalid.Code != gpuDrainPolicyMissingCode {
		t.Fatalf("error = %+v, want the drain-policy code", err)
	}
}

func TestReplicaSpecRefusesMissingIDs(t *testing.T) {
	spec := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	spec.InferenceServiceReplicaId = ""
	_, err := replicaSpecFromProtobuf(spec)
	if err == nil {
		t.Fatal("an empty replica id was accepted")
	}
	if !strings.Contains(err.Error(), "inference_service_replica_id and inference_service_id are required") {
		t.Fatalf("error = %v", err)
	}
}

func TestReplicaSpecRefusesBadWeightDirectory(t *testing.T) {
	cases := map[string]string{
		"one-component": "must be `<provider>/<model_weights_cache_key>`",
		"a/b/c":         "must be `<provider>/<model_weights_cache_key>`",
		"/leading":      "must be `<provider>/<model_weights_cache_key>`",
		"trailing/":     "must be `<provider>/<model_weights_cache_key>`",
		"../escape":     "must be `<provider>/<model_weights_cache_key>`",
	}
	for directory, wantFragment := range cases {
		spec := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
		spec.ModelWeightDirectories = []string{directory}
		_, err := replicaSpecFromProtobuf(spec)
		if err == nil {
			t.Fatalf("directory %q was accepted", directory)
		}
		if !strings.Contains(err.Error(), wantFragment) {
			t.Fatalf("directory %q: error = %v, want %q", directory, err, wantFragment)
		}
	}
}

func TestSpecFingerprintIsDeterministic(t *testing.T) {
	first := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	second := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	if specFingerprint(first) != specFingerprint(second) {
		t.Fatal("identical specs produced different fingerprints")
	}
	// A changed arg changes the fingerprint.
	second.GetDirectProcess().Args[0] = "--different"
	if specFingerprint(first) == specFingerprint(second) {
		t.Fatal("different specs produced the same fingerprint")
	}
}

func TestReplicaSpecWithoutExecutionIsRefused(t *testing.T) {
	spec := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	spec.Execution = nil
	_, err := replicaSpecFromProtobuf(spec)
	if err == nil {
		t.Fatal("a spec without an execution branch was accepted")
	}
	if !strings.Contains(err.Error(), "execution spec is required") {
		t.Fatalf("error = %v", err)
	}
}

func TestContainerSpecsAreRefusedOnADirectProcessNode(t *testing.T) {
	// A node without the container executor runs direct-process execution —
	// the Docker probe did not reach the container class, or
	// EXECUTION_CLASS=direct-process is pinned — and refuses every container
	// spec with the complete reason, never a silent skip.
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return "/mw" },
	})
	if err := reconciler.Reconcile(context.Background(), containerTestDesiredState()); err != nil {
		t.Fatalf("Reconcile() error = %v, want nil (a per-spec failure is not a revision abort)", err)
	}
	outcomes := reconciler.lastOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error == nil {
		t.Fatalf("outcomes = %+v, want one refused container spec", outcomes)
	}
	refusal := outcomes[0].Error
	if refusal.Code != directProcessNotSupportedCode {
		t.Fatalf("code = %q, want %q", refusal.Code, directProcessNotSupportedCode)
	}
	if refusal.Message != directProcessNodeMessage {
		t.Fatalf("message = %q, want the direct-process node reason %q",
			refusal.Message, directProcessNodeMessage)
	}
	if refusal.Retryable {
		t.Fatal("retryable = true, want false (this node can never serve the spec)")
	}
	if refusal.Context["inference_service_replica_id"] != "container-replica" {
		t.Fatalf("context = %v, want the replica id", refusal.Context)
	}
	// Nothing was started for the refused spec.
	if statuses := reconciler.Observe(); len(statuses) != 0 {
		t.Fatalf("statuses = %+v, want no tracked replicas", statuses)
	}
}
