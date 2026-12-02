package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
)

// testPlanStore holds every plan the package's replica fixtures run: each
// fixture holds its plan here once, and every reconciler under test reads
// its plans from it, the way the composition wires the one store the file
// transfers fetch into.
var testPlanStore *deploymentplans.Store

func TestMain(m *testing.M) {
	directory, err := os.MkdirTemp("", "reconciliation-plans-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "could not create the test plan store: %v\n", err)
		os.Exit(1)
	}
	testPlanStore = deploymentplans.NewStore(directory)
	// A test never reads the journal of the machine it runs on: a host
	// out-of-memory failure reads it for the kill lines, and a test that
	// asserts them answers for the journal it describes.
	readJournal = func(context.Context, hostlog.JournalQuery) (hostlog.JournalLines, error) {
		return hostlog.JournalLines{}, errors.New("___probe___ this test reads no journal")
	}
	installedOutOfMemoryDaemons = func(context.Context) ([]string, error) {
		return nil, errors.New("___probe___ this test asks no service manager")
	}
	code := m.Run()
	if err := os.RemoveAll(directory); err != nil {
		fmt.Fprintf(os.Stderr, "could not remove the test plan store %s: %v\n", directory, err)
	}
	os.Exit(code)
}

var (
	heldTestPlansMutex sync.Mutex
	heldTestPlans      = map[string]bool{}
)

// heldTestPlan holds the plan in testPlanStore, once per digest, and returns
// the execution branch naming it.
func heldTestPlan(compose string, marker []byte) *platformv1.InferenceServiceReplicaSpec_DeploymentPlan {
	files := map[string][]byte{"compose.yaml": []byte(compose)}
	if marker != nil {
		files["ai-deploy.yaml"] = marker
	}
	reference, message := planReference(files)
	heldTestPlansMutex.Lock()
	defer heldTestPlansMutex.Unlock()
	if !heldTestPlans[reference.Digest] {
		for _, file := range reference.Files {
			download, err := testPlanStore.BeginDownload(reference.Digest, file.RelativePath, file.SizeBytes, file.SHA256)
			if err != nil {
				panic(err)
			}
			if _, err := download.Write(files[file.RelativePath]); err != nil {
				panic(err)
			}
			if _, _, err := download.Commit(); err != nil {
				panic(err)
			}
		}
		heldTestPlans[reference.Digest] = true
	}
	return &platformv1.InferenceServiceReplicaSpec_DeploymentPlan{DeploymentPlan: message}
}

// The fixtures' images: the model image id is the pinned reference's part
// before the digest, the way a plan's image resolves to its desired image.
const (
	containerTestModelImageID = "registry.example/vllm-openai:v1"
	containerTestImageDigest  = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	helperTestModelImageID    = "registry.example/helper:v1"
	helperTestImageDigest     = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// vllmTestMarker names the engine, so the engine service carries the
// node's vLLM log-phase markers.
var vllmTestMarker = []byte("runtime:\n  engine: vllm\n  compose: compose.yaml\n")

// testEngineLoadedLine is a log line the vLLM advance marker matches.
const testEngineLoadedLine = "Model loading took 12.5 GiB and 41.2 seconds"

// testComposeWeightVolume is the fixtures' model weight volume.
const testComposeWeightVolume = `
volumes:
  model:
    x-ai-deploy:
      weights: model
      model_weight_directory: onprem-ai/model-a
`

// testEngineService is one engine service on 8080 running image, with the
// given extra service keys (already indented as service keys). Its port 8080
// is the one the test specs name for client requests (testOpenAIUpstream).
func testEngineService(image, extra string) string {
	return `
  engine:
    image: "` + image + `"
    expose: ["8080"]
    volumes:
      - model:/models/model:ro
` + extra
}

// testOpenAIUpstream names the engine's port 8080 for the replica's OpenAI
// requests, as the control plane names it from the deploy profile.
func testOpenAIUpstream() []*platformv1.ApiFamilyUpstream {
	return []*platformv1.ApiFamilyUpstream{{
		ApiProtocol:     platformv1.ApiProtocol_API_PROTOCOL_OPENAI,
		GatewayUpstream: &platformv1.GatewayUpstream{Container: "engine", Port: 8080},
	}}
}

// testHealthcheck is a service's health check on port.
func testHealthcheck(port int) string {
	return fmt.Sprintf(`    healthcheck:
      test: ["CMD", "curl", "--fail", "http://127.0.0.1:%d/health"]
`, port)
}

// testGPUReservation reserves the given GPUs.
func testGPUReservation(gpuUUIDs ...string) string {
	return `    deploy:
      resources:
        reservations:
          devices:
            - driver: nvidia
              capabilities: [gpu]
              device_ids: ["` + strings.Join(gpuUUIDs, `", "`) + `"]
`
}

// containerPlanCompose is one engine on 8080 with no health check: the
// container is healthy once it runs.
var containerPlanCompose = "services:" +
	testEngineService(containerTestModelImageID+"@"+containerTestImageDigest, "") +
	testComposeWeightVolume

func containerSpec() *platformv1.InferenceServiceReplicaSpec {
	return &platformv1.InferenceServiceReplicaSpec{
		InferenceServiceReplicaId: "container-replica",
		InferenceServiceId:        "svc",
		ModelWeightDirectories:    []string{"onprem-ai/model-a"},
		Gpu:                       &platformv1.GpuRequest{Mode: platformv1.GpuMode_GPU_MODE_FULL},
		Transition:                &platformv1.ReplicaTransitionPolicy{},
		Execution:                 heldTestPlan(containerPlanCompose, nil),
		ApiFamilyUpstreams:        testOpenAIUpstream(),
	}
}

// containerTestImage is the desired model image the container spec uses.
func containerTestImage() *platformv1.ModelImageSpec {
	return &platformv1.ModelImageSpec{
		ModelImageId:   containerTestModelImageID,
		ImageReference: containerTestModelImageID,
		ExpectedDigest: containerTestImageDigest,
		Retention:      platformv1.RetentionPolicy_RETENTION_POLICY_RETAIN,
	}
}

// helperTestImage is the sidecar container's desired image.
func helperTestImage() *platformv1.ModelImageSpec {
	return &platformv1.ModelImageSpec{
		ModelImageId:   helperTestModelImageID,
		ImageReference: helperTestModelImageID,
		ExpectedDigest: helperTestImageDigest,
		Retention:      platformv1.RetentionPolicy_RETENTION_POLICY_RETAIN,
	}
}

// containerTestDesiredState is the revision the container spec resolves
// against: its weight directory and its model image are both desired.
func containerTestDesiredState() *platformv1.DesiredState {
	return &platformv1.DesiredState{
		DesiredStateRevision:     1,
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{containerSpec()},
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages:              []*platformv1.ModelImageSpec{containerTestImage()},
	}
}

// logPhaseMarkerSpec is the container spec running vLLM: the engine
// carries the node's vLLM markers (the model-loaded advance line, the
// engine's own fatal line) and the stderr traceback, so a deployment parks
// in MODEL_LOADING until the engine's own log says the model loaded.
func logPhaseMarkerSpec() *platformv1.InferenceServiceReplicaSpec {
	spec := containerSpec()
	spec.Execution = heldTestPlan(containerPlanCompose, vllmTestMarker)
	return spec
}

func logPhaseMarkerDesiredState() *platformv1.DesiredState {
	return &platformv1.DesiredState{
		DesiredStateRevision:     1,
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{logPhaseMarkerSpec()},
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages:              []*platformv1.ModelImageSpec{containerTestImage()},
	}
}

// gpuPlanCompose is the engine on GPU-abc with its health check on 8080,
// running image.
func gpuPlanCompose(image string) string {
	return "services:" +
		testEngineService(image, testHealthcheck(8080)+testGPUReservation("GPU-abc")) +
		testComposeWeightVolume
}

// gpuSpec returns a replica with one GPU and a health-checked port.
func gpuSpec() *platformv1.InferenceServiceReplicaSpec {
	return &platformv1.InferenceServiceReplicaSpec{
		InferenceServiceReplicaId: "container-replica",
		InferenceServiceId:        "svc",
		ModelWeightDirectories:    []string{"onprem-ai/model-a"},
		Gpu: &platformv1.GpuRequest{
			Mode:      platformv1.GpuMode_GPU_MODE_FULL,
			DeviceIds: []string{"GPU-abc"},
		},
		Transition: &platformv1.ReplicaTransitionPolicy{
			GpuDrain: &platformv1.GpuDrainPolicy{
				MaximumUsedVramBytes: 512,
				StableFor:            durationpbSeconds(0.05),
				Timeout:              durationpbSeconds(5),
				PollInterval:         durationpbSeconds(0.01),
			},
		},
		Execution:          heldTestPlan(gpuPlanCompose(containerTestModelImageID+"@"+containerTestImageDigest), nil),
		ApiFamilyUpstreams: testOpenAIUpstream(),
	}
}

// livenessCouplingSpec is a two-container replica whose engine declares a
// liveness coupling to the helper sidecar: the enforcement's test subject.
func livenessCouplingSpec() *platformv1.InferenceServiceReplicaSpec {
	compose := "services:" +
		testEngineService(containerTestModelImageID+"@"+containerTestImageDigest,
			testHealthcheck(8080)+testGPUReservation("GPU-abc")+`    x-ai-deploy:
      liveness:
        service: helper
        httpGet:
          path: /health
          port: 8090
`) + `
  helper:
    image: "` + helperTestModelImageID + "@" + helperTestImageDigest + `"
    expose: ["8090"]
` + testHealthcheck(8090) + testComposeWeightVolume
	spec := gpuSpec()
	spec.Execution = heldTestPlan(compose, nil)
	return spec
}
