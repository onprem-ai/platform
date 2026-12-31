package reconciliation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
)

const (
	planTestReplicaID       = "replica-plan"
	planTestImage           = "registry.example/vllm-openai:v0.11@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	planTestSidecarImage    = "registry.example/helper:v1@sha256:" + "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	planTestWeightDirectory = "onprem-ai/org--Pair-Model--model"
	planTestGPUA            = "GPU-3c1f07e2-0000-4000-8000-000000000001"
	planTestGPUB            = "GPU-881a2a35-0000-4000-8000-000000000002"
)

// planTestMarker is the marker's one field the node reads.
var planTestMarker = []byte("runtime:\n  engine: vllm\n  compose: compose.yaml\n")

// planTestCompose is a two-service plan as the control plane renders it: the
// GPUs by device_ids, the weight directory resolved, short-syntax volumes,
// string ports, and a `$$` the container's shell expands.
const planTestCompose = `
services:
  engine:
    image: "` + planTestImage + `"
    entrypoint: [bash, -c]
    command:
      - vllm serve /models/model --port 8080 --chat-template /opt/profile-files/chat_template.jinja --api-key $$API_KEY
    environment:
      HELPER_ENDPOINT: http://helper:8090
    volumes:
      - model:/models/model:ro
      - ./container-files:/opt/profile-files:ro
    expose: ["8080"]
    healthcheck:
      test: ["CMD", "curl", "--fail", "http://127.0.0.1:8080/health"]
      interval: 30s
    shm_size: 16g
    deploy:
      resources:
        reservations:
          cpus: '1.5'
          memory: 8G
          devices:
            - driver: nvidia
              capabilities: [gpu]
              device_ids: ["` + planTestGPUB + `", "` + planTestGPUA + `"]
        limits:
          cpus: 4
          memory: 512m
  helper:
    image: "` + planTestSidecarImage + `"
    command: ["helper", "--port", "8090"]
    expose: [8090]
    healthcheck:
      test: ["CMD", "curl", "--fail", "http://127.0.0.1:8090/health"]
    x-ai-deploy:
      liveness:
        service: engine
        httpGet:
          path: /health
          port: 8080
volumes:
  model:
    x-ai-deploy:
      weights: model
      model_weight_directory: ` + planTestWeightDirectory + `
`

func planTestSpec() *ReplicaSpec {
	return &ReplicaSpec{
		InferenceServiceReplicaID: planTestReplicaID,
		ModelWeightDirectories:    []string{planTestWeightDirectory},
		GPU:                       gpuRequest{GPUUUIDs: []string{planTestGPUA, planTestGPUB}},
		APIFamilyUpstreams: []APIFamilyUpstream{{
			APIProtocol:     "API_PROTOCOL_OPENAI",
			GatewayUpstream: GatewayUpstream{Container: "engine", Port: 8080},
		}},
	}
}

func translatePlan(t *testing.T, compose string, marker []byte) ([]ContainerSpec, error) {
	t.Helper()
	execution, err := containersFromDeploymentPlan(t.Context(), planTestSpec(), []byte(compose), marker)
	if err != nil {
		return nil, err
	}
	return execution.Containers, nil
}

func containerNamed(t *testing.T, containers []ContainerSpec, name string) ContainerSpec {
	t.Helper()
	index := slices.IndexFunc(containers, func(container ContainerSpec) bool { return container.Name == name })
	if index < 0 {
		t.Fatalf("no container %q among %v", name, containers)
	}
	return containers[index]
}

func TestAPlanIsReadIntoTheReplicasContainers(t *testing.T) {
	containers, err := translatePlan(t, planTestCompose, planTestMarker)
	if err != nil {
		t.Fatal(err)
	}
	if len(containers) != 2 {
		t.Fatalf("containers = %+v", containers)
	}
	engine := containerNamed(t, containers, "engine")
	wantModelImageID, _, _ := strings.Cut(planTestImage, "@")
	if engine.ModelImageID != wantModelImageID {
		t.Fatalf("ModelImageID = %q, want %q", engine.ModelImageID, wantModelImageID)
	}
	// The entrypoint replaces the image's own; the command is its arguments.
	if !slices.Equal(engine.Entrypoint, []string{"bash", "-c"}) {
		t.Fatalf("Entrypoint = %q, want [bash -c]", engine.Entrypoint)
	}
	// `$$` reaches the container as the `$` its shell expands.
	if len(engine.Command) != 1 || !strings.HasSuffix(engine.Command[0], "--api-key $API_KEY") {
		t.Fatalf("Command = %q", engine.Command)
	}
	if engine.Environment["HELPER_ENDPOINT"] != "http://helper:8090" {
		t.Fatalf("Environment = %v", engine.Environment)
	}
	if !slices.Equal(engine.ModelWeightMounts, []ModelWeightMount{{
		ModelWeightDirectory: planTestWeightDirectory, ContainerPath: "/models/model", ReadOnly: true,
	}}) {
		t.Fatalf("ModelWeightMounts = %+v", engine.ModelWeightMounts)
	}
	if !slices.Equal(engine.ContainerFilesMounts, []ContainerFilesMount{{ContainerPath: "/opt/profile-files"}}) {
		t.Fatalf("ContainerFilesMounts = %+v", engine.ContainerFilesMounts)
	}
	if len(engine.Ports) != 1 || engine.Ports[0].containerPort != 8080 ||
		engine.Ports[0].Exposure != platformv1.IngressExposure_INGRESS_EXPOSURE_GATEWAY.String() {
		t.Fatalf("Ports = %+v", engine.Ports)
	}
	// The node's own cadence, not the profile's 30s.
	if engine.healthCheck == nil || engine.healthCheck.Port != 8080 || engine.healthCheck.Path != "/health" ||
		engine.healthCheck.IntervalSeconds != planHealthCheckIntervalSeconds {
		t.Fatalf("healthCheck = %+v", engine.healthCheck)
	}
	wantResources := containerResources{
		CPUReservationMillicores: 1500,
		MemoryReservationBytes:   8 << 30,
		CPULimitMillicores:       4000,
		MemoryLimitBytes:         512 << 20,
		// The plan's device_ids as written: the GPUs this container gets.
		GPUUUIDs: []string{planTestGPUB, planTestGPUA},
	}
	if engine.Resources == nil || !reflect.DeepEqual(*engine.Resources, wantResources) {
		t.Fatalf("Resources = %+v, want %+v", engine.Resources, wantResources)
	}
	// The plan's shm_size as written, not a size the node derives from the host.
	if engine.SharedMemoryBytes != 16<<30 {
		t.Fatalf("SharedMemoryBytes = %d, want the plan's shm_size 16g", engine.SharedMemoryBytes)
	}

	helper := containerNamed(t, containers, "helper")
	// Without an entrypoint the image's own stays: the command is its arguments.
	if len(helper.Entrypoint) != 0 || !slices.Equal(helper.Command, []string{"helper", "--port", "8090"}) {
		t.Fatalf("helper Entrypoint = %q, Command = %q", helper.Entrypoint, helper.Command)
	}
	if len(helper.Ports) != 1 || helper.Ports[0].containerPort != 8090 ||
		helper.Ports[0].Exposure != platformv1.IngressExposure_INGRESS_EXPOSURE_NONE.String() {
		t.Fatalf("helper Ports = %+v", helper.Ports)
	}
	if helper.Liveness == nil || *helper.Liveness != (CrossServiceLiveness{TargetContainer: "engine", Path: "/health", Port: 8080}) {
		t.Fatalf("helper Liveness = %+v", helper.Liveness)
	}
}

func TestTheEnginesLogMarkersBelongToTheEngineServiceOnly(t *testing.T) {
	containers, err := translatePlan(t, planTestCompose, planTestMarker)
	if err != nil {
		t.Fatal(err)
	}
	engine := containerNamed(t, containers, "engine")
	want := append(slices.Clone(engineLogPhaseMarkers["vllm"]), genericFailureLogPhaseMarkers...)
	if !slices.Equal(engine.LogPhaseMarkers, want) {
		t.Fatalf("engine LogPhaseMarkers = %+v, want %+v", engine.LogPhaseMarkers, want)
	}
	if markers := containerNamed(t, containers, "helper").LogPhaseMarkers; len(markers) != 0 {
		t.Fatalf("the sidecar got log markers: %+v", markers)
	}
}

func TestAPlanWithoutAnEngineMarksItsPublicServiceWithTheGenericMarkersOnly(t *testing.T) {
	containers, err := translatePlan(t, planTestCompose, nil)
	if err != nil {
		t.Fatal(err)
	}
	if markers := containerNamed(t, containers, "engine").LogPhaseMarkers; !slices.Equal(markers, genericFailureLogPhaseMarkers) {
		t.Fatalf("LogPhaseMarkers = %+v", markers)
	}
}

func TestAOneServicePlanExposesItsHTTPUpstreamToTheGateway(t *testing.T) {
	compose := `
services:
  engine:
    image: "` + planTestImage + `"
    expose: ["8080"]
`
	containers, err := translatePlan(t, compose, planTestMarker)
	if err != nil {
		t.Fatal(err)
	}
	if len(containers) != 1 || containers[0].Ports[0].Exposure != platformv1.IngressExposure_INGRESS_EXPOSURE_GATEWAY.String() {
		t.Fatalf("containers = %+v", containers)
	}
}

// The replica spec decides which ports the API gateway reaches: a
// port it names for requests is GATEWAY, one it names for engine events
// BYTE_STREAM, every other exposed port NONE; a name the plan cannot serve is
// refused by name.
func TestTheSpecDecidesWhichPortsTheGatewayReaches(t *testing.T) {
	compose := `
services:
  engine:
    image: "` + planTestImage + `"
    expose: ["8080", "5557", "8081"]
  parser:
    image: "` + planTestImage + `"
    expose: ["9000"]
`
	spec := planTestSpec()
	spec.GatewayPathPrefixes = []GatewayPathPrefix{{
		PathPrefix: "/ocr-prod", UpstreamPathPrefix: "/", GatewayUpstream: GatewayUpstream{Container: "parser", Port: 9000},
	}}
	spec.ByteStreamUpstreams = []GatewayUpstream{{Container: "engine", Port: 5557}}
	execution, err := containersFromDeploymentPlan(t.Context(), spec, []byte(compose), planTestMarker)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, container := range execution.Containers {
		for _, port := range container.Ports {
			got[fmt.Sprintf("%s/%d", container.Name, port.containerPort)] = port.Exposure
		}
	}
	want := map[string]string{
		"engine/8080": "INGRESS_EXPOSURE_GATEWAY",
		"engine/5557": "INGRESS_EXPOSURE_BYTE_STREAM",
		"engine/8081": "INGRESS_EXPOSURE_NONE",
		"parser/9000": "INGRESS_EXPOSURE_GATEWAY",
	}
	for key, exposure := range want {
		if got[key] != exposure {
			t.Fatalf("%s exposure = %q, want %q (all: %v)", key, got[key], exposure, got)
		}
	}

	for name, testCase := range map[string]struct {
		upstream GatewayUpstream
		want     string
	}{
		"a container the plan does not declare": {GatewayUpstream{Container: "other", Port: 8080}, `the container "other", which the compose file does not declare`},
		"a port the service does not expose":    {GatewayUpstream{Container: "engine", Port: 9999}, `port 9999 of "engine", which that service does not list in 'expose'`},
		"one port for requests and events":      {GatewayUpstream{Container: "engine", Port: 5557}, `port 5557 of "engine" is named both for client requests and for engine events`},
	} {
		t.Run(name, func(t *testing.T) {
			spec := planTestSpec()
			spec.APIFamilyUpstreams = append(spec.APIFamilyUpstreams, APIFamilyUpstream{
				APIProtocol: "API_PROTOCOL_ANTHROPIC", GatewayUpstream: testCase.upstream,
			})
			spec.ByteStreamUpstreams = []GatewayUpstream{{Container: "engine", Port: 5557}}
			_, err := containersFromDeploymentPlan(t.Context(), spec, []byte(compose), planTestMarker)
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("error = %v, want it to say %q", err, testCase.want)
			}
		})
	}
	spec = planTestSpec()
	spec.APIFamilyUpstreams = nil
	if _, err := containersFromDeploymentPlan(t.Context(), spec, []byte(compose), planTestMarker); err == nil ||
		!strings.Contains(err.Error(), "names no port for client requests") {
		t.Fatalf("a spec with no port for requests: error = %v", err)
	}
}

func TestAPlanOutsideTheSubsetIsRefusedByName(t *testing.T) {
	cases := map[string]struct {
		old, new string
		want     string
	}{
		"unset variable": {
			old:  "--api-key $$API_KEY",
			new:  "--api-key ${API_KEY}",
			want: `uses the variables "API_KEY", which the plan does not set`,
		},
		"bind mount": {
			old:  "- model:/models/model:ro",
			new:  "- /srv/models:/models/model:ro",
			want: `binds the host path "/srv/models", which is not in the subset`,
		},
		"container files writable": {
			old:  "- ./container-files:/opt/profile-files:ro",
			new:  "- ./container-files:/opt/profile-files",
			want: `mounts ./container-files without ':ro'`,
		},
		"container files with a bind option": {
			old:  "- ./container-files:/opt/profile-files:ro",
			new:  "- ./container-files:/opt/profile-files:ro,z",
			want: `bind sets "selinux", which the AI Deploy Compose subset does not have`,
		},
		"another relative host path": {
			old:  "- ./container-files:/opt/profile-files:ro",
			new:  "- ./other:/opt/profile-files:ro",
			want: `binds the host path "./other", which is not in the subset`,
		},
		"undeclared volume": {
			old:  "- model:/models/model:ro",
			new:  "- other:/models/model:ro",
			want: `volume "other" names no declared volume with an 'x-ai-deploy' weights binding`,
		},
		"privileged": {
			old:  "    shm_size: 16g\n",
			new:  "    shm_size: 16g\n    privileged: true\n",
			want: `compose service "engine" sets "privileged", which the AI Deploy Compose subset does not have`,
		},
		"shm_size that is not a size": {
			old:  "    shm_size: 16g\n",
			new:  "    shm_size: lots\n",
			want: `compose service "engine".shm_size is lots, not a memory size such as '8G' or '32gb'`,
		},
		"shm_size of zero": {
			old:  "    shm_size: 16g\n",
			new:  "    shm_size: 0\n",
			want: `compose service "engine".shm_size is 0, not a memory size such as '8G' or '32gb'`,
		},
		"entrypoint in shell form": {
			old:  "    entrypoint: [bash, -c]\n",
			new:  "    entrypoint: bash -c\n",
			want: `compose service "engine" entrypoint is string, not a list`,
		},
		"command in shell form": {
			old:  `    command: ["helper", "--port", "8090"]`,
			new:  `    command: helper --port 8090`,
			want: `compose service "helper" command is string, not a list`,
		},
		"published ports": {
			old:  `    expose: ["8080"]` + "\n",
			new:  `    expose: ["8080"]` + "\n    ports: [\"8080:8080\"]\n",
			want: `sets "ports"`,
		},
		"other gpus": {
			old:  `device_ids: ["` + planTestGPUB + `", "` + planTestGPUA + `"]`,
			new:  `device_ids: ["` + planTestGPUB + `"]`,
			want: "but the replica was placed on",
		},
		"gpus by count": {
			old:  `device_ids: ["` + planTestGPUB + `", "` + planTestGPUA + `"]`,
			new:  `count: 2`,
			want: "asks for GPUs by count",
		},
		"weight directory not the replicas": {
			old:  "model_weight_directory: " + planTestWeightDirectory,
			new:  "model_weight_directory: onprem-ai/another-model",
			want: `mounts the model weight directory "onprem-ai/another-model", which is not in the replica's`,
		},
		"gateway upstreams declared in the compose file": {
			old:  "    x-ai-deploy:\n      liveness:",
			new:  "    x-ai-deploy:\n      gateway_upstreams:\n        - {name: helper-api, port: 8090, protocol: http}\n      liveness:",
			want: "gateway_upstreams",
		},
		"non-string environment value": {
			old:  "HELPER_ENDPOINT: http://helper:8090",
			new:  "HELPER_ENDPOINT: 8090",
			want: `environment variable "HELPER_ENDPOINT" is 8090, not a string`,
		},
		"not an image reference": {
			old:  `image: "` + planTestSidecarImage + `"`,
			new:  `image: "registry.example/helper:v1@"`,
			want: "is not an image reference",
		},
		"liveness to a port the target does not serve": {
			old:  "          path: /health\n          port: 8080",
			new:  "          path: /health\n          port: 9000",
			want: `liveness probes port 9000, which service "engine" neither exposes nor health-checks`,
		},
		"liveness to a missing service": {
			old:  "        service: engine",
			new:  "        service: gone",
			want: `"gone"`,
		},
		"liveness to itself": {
			old:  "        service: engine\n        httpGet:\n          path: /health\n          port: 8080",
			new:  "        service: helper\n        httpGet:\n          path: /health\n          port: 8090",
			want: "liveness coupling to itself",
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(planTestCompose, testCase.old) {
				t.Fatalf("the test plan has no %q to replace", testCase.old)
			}
			compose := strings.Replace(planTestCompose, testCase.old, testCase.new, 1)
			_, err := translatePlan(t, compose, planTestMarker)
			var refusal *specInvalidError
			if !errors.As(err, &refusal) {
				t.Fatalf("error = %v, want a *specInvalidError", err)
			}
			if refusal.Code != specInvalidCode || !strings.Contains(refusal.Message, testCase.want) {
				t.Fatalf("refusal = %q %q, want it to contain %q", refusal.Code, refusal.Message, testCase.want)
			}
			if !strings.Contains(refusal.Message, planTestReplicaID) {
				t.Fatalf("the refusal does not name the replica: %q", refusal.Message)
			}
		})
	}
}

func TestComposeMemoryAndCPUSizesAreReadInDockersUnits(t *testing.T) {
	for value, want := range map[any]uint64{
		"8G": 8 << 30, "512m": 512 << 20, "1.5g": 3 << 29, "100": 100, "2k": 2048, 1024: 1024, "1b": 1,
		// Docker writes the units with and without the trailing b: the catalog's shm_size is 32gb.
		"32gb": 32 << 30, "16GB": 16 << 30, "512mb": 512 << 20, "1.5gb": 3 << 29, "4kb": 4096, "2tb": 2 << 40,
	} {
		if got, ok := planMemoryBytes(value); !ok || got != want {
			t.Errorf("planMemoryBytes(%v) = %d, %v, want %d", value, got, ok, want)
		}
	}
	for _, value := range []any{"", "-1g", "lots", "9999999t", true, "gb", "kb", "12 gb", "5gbb"} {
		if got, ok := planMemoryBytes(value); ok {
			t.Errorf("planMemoryBytes(%v) = %d, want a refusal", value, got)
		}
	}
	for value, want := range map[any]uint32{"0.5": 500, 2: 2000, "1.25": 1250, 0.25: 250} {
		if got, ok := planMillicores(value); !ok || got != want {
			t.Errorf("planMillicores(%v) = %d, %v, want %d", value, got, ok, want)
		}
	}
	for _, value := range []any{"-1", "many", false} {
		if got, ok := planMillicores(value); ok {
			t.Errorf("planMillicores(%v) = %d, want a refusal", value, got)
		}
	}
}

// planReplicaCompose is a one-service plan with no GPUs, the replica-level
// tests' plan: the weight directory the desired state lists and the image it
// desires.
const planReplicaCompose = `
services:
  engine:
    image: "` + planTestImage + `"
    expose: ["8080"]
    volumes:
      - model:/models/model:ro
      - ./container-files:/opt/profile-files:ro
volumes:
  model:
    x-ai-deploy:
      weights: model
      model_weight_directory: onprem-ai/model-a
`

var planReplicaFiles = map[string][]byte{
	"compose.yaml":                        []byte(planReplicaCompose),
	"ai-deploy.yaml":                      planTestMarker,
	"container-files/chat_template.jinja": []byte("{{ messages }}"),
}

func planReference(files map[string][]byte) (deploymentplans.Reference, *platformv1.DeploymentPlanReference) {
	message := &platformv1.DeploymentPlanReference{DeploymentPlanFormatVersion: deploymentplans.FormatVersion}
	listed := make([]deploymentplans.File, 0, len(files))
	for relativePath, content := range files {
		digest := sha256.Sum256(content)
		file := deploymentplans.File{
			RelativePath: relativePath,
			SizeBytes:    uint64(len(content)),
			SHA256:       hex.EncodeToString(digest[:]),
		}
		listed = append(listed, file)
		message.Files = append(message.Files, &platformv1.DeploymentPlanFile{
			RelativePath: file.RelativePath, SizeBytes: file.SizeBytes, Sha256: file.SHA256,
		})
	}
	message.DeploymentPlanDigest = deploymentplans.TreeDigest(listed)
	reference, err := deploymentplans.ReferenceFromProtobuf(message)
	if err != nil {
		panic(err)
	}
	return reference, message
}

// holdPlan fetches every file of the plan into the store, the way the file
// transfer does.
func holdPlan(t *testing.T, store *deploymentplans.Store, reference deploymentplans.Reference, files map[string][]byte) {
	t.Helper()
	for _, file := range reference.Files {
		download, err := store.BeginDownload(reference.Digest, file.RelativePath, file.SizeBytes, file.SHA256)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := download.Write(files[file.RelativePath]); err != nil {
			t.Fatal(err)
		}
		if _, _, err := download.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

func planDesiredState(message *platformv1.DeploymentPlanReference) *platformv1.DesiredState {
	modelImageID, digest, _ := strings.Cut(planTestImage, "@")
	return &platformv1.DesiredState{
		DesiredStateRevision: 1,
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{{
			InferenceServiceReplicaId: "plan-replica",
			InferenceServiceId:        "svc",
			ModelWeightDirectories:    []string{"onprem-ai/model-a"},
			Gpu:                       &platformv1.GpuRequest{Mode: platformv1.GpuMode_GPU_MODE_FULL},
			Transition:                &platformv1.ReplicaTransitionPolicy{},
			Execution:                 &platformv1.InferenceServiceReplicaSpec_DeploymentPlan{DeploymentPlan: message},
			ApiFamilyUpstreams:        testOpenAIUpstream(),
		}},
		ModelWeights: []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		ModelImages: []*platformv1.ModelImageSpec{{
			ModelImageId:   modelImageID,
			ImageReference: modelImageID,
			ExpectedDigest: digest,
			Retention:      platformv1.RetentionPolicy_RETENTION_POLICY_RETAIN,
		}},
	}
}

func planReconciler(t *testing.T) (*ReplicaReconciler, *fakeContainerExecutor, *deploymentplans.Store) {
	t.Helper()
	executor := &fakeContainerExecutor{}
	store := deploymentplans.NewStore(t.TempDir())
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		ModelWeightsRoot:              func() string { return "/mw" },
		ContainerExecutor:             executor,
		DeploymentPlans:               store,
		TransitionPollIntervalSeconds: 0.01,
	})
	return reconciler, executor, store
}

func startedSpec(executor *fakeContainerExecutor) *ReplicaSpec {
	executor.mu.Lock()
	defer executor.mu.Unlock()
	if len(executor.started) == 0 {
		return nil
	}
	return executor.started[0]
}

func TestAReplicaRunsTheContainersOfAHeldPlan(t *testing.T) {
	reconciler, executor, store := planReconciler(t)
	reference, message := planReference(planReplicaFiles)
	holdPlan(t, store, reference, planReplicaFiles)

	if err := reconciler.Reconcile(t.Context(), planDesiredState(message)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool { return executor.startedCount() == 1 }, "the plan's container start")

	started := startedSpec(executor)
	if started.Containers == nil || len(started.Containers.Containers) != 1 ||
		started.Containers.Containers[0].Name != "engine" {
		t.Fatalf("started containers = %+v", started.Containers)
	}
	wantContainerFiles := filepath.Join(store.PlanDirectory(reference.Digest), "container-files")
	if started.ContainerFilesDirectory != wantContainerFiles {
		t.Fatalf("ContainerFilesDirectory = %q, want %q", started.ContainerFilesDirectory, wantContainerFiles)
	}
	// The engine's markers wait for its model-loaded log line: the plan's
	// markers reached the container.
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseModelLoading
	}, "the replica to load its model")
}

func TestAReplicaWaitsForItsPlanThenRunsIt(t *testing.T) {
	reconciler, executor, store := planReconciler(t)
	reference, message := planReference(planReplicaFiles)

	if err := reconciler.Reconcile(t.Context(), planDesiredState(message)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && strings.HasPrefix(statuses[0].StatusMessage, "Receiving the deployment plan: ")
	}, "the replica to report the plan it waits for")
	if executor.startedCount() != 0 {
		t.Fatal("a container started before its plan was held")
	}

	holdPlan(t, store, reference, planReplicaFiles)
	testwait.Eventually(t, func() bool { return executor.startedCount() == 1 }, "the container start once the plan is held")
	if started := startedSpec(executor); started.Containers == nil || len(started.Containers.Containers) != 1 {
		t.Fatalf("started = %+v", started)
	}
}

func TestAHeldPlanOutsideTheSubsetFailsTheReplicaWithoutARetry(t *testing.T) {
	reconciler, executor, store := planReconciler(t)
	files := maps.Clone(planReplicaFiles)
	files["compose.yaml"] = []byte(strings.Replace(planReplicaCompose, "    expose:", "    privileged: true\n    expose:", 1))
	reference, message := planReference(files)
	holdPlan(t, store, reference, files)

	if err := reconciler.Reconcile(t.Context(), planDesiredState(message)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	// A plan held at validation is read there: its refusal is the
	// revision's outcome for the replica, as any invalid spec's is.
	outcomes := reconciler.lastOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error == nil {
		t.Fatalf("outcomes = %+v", outcomes)
	}
	failure := outcomes[0].Error
	if failure.Code != specInvalidCode || failure.Retryable || !strings.Contains(failure.Message, `sets "privileged"`) {
		t.Fatalf("error = %+v", failure)
	}
	if executor.startedCount() != 0 {
		t.Fatal("a refused plan started a container")
	}
}

func TestAHeldPlanTheNodeCannotReadBackKeepsItsCodeAndDigest(t *testing.T) {
	reconciler, executor, store := planReconciler(t)
	reference, message := planReference(planReplicaFiles)
	holdPlan(t, store, reference, planReplicaFiles)
	if readiness, err := store.Promote(reference); err != nil || !readiness.Held {
		t.Fatalf("Promote = %+v, %v", readiness, err)
	}
	// A directory where compose.yaml was cannot be read to verify it: a
	// damaged data directory, not a plan that fails verification.
	composePath := filepath.Join(store.PlanDirectory(reference.Digest), "compose.yaml")
	if err := os.Remove(composePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(composePath, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := reconciler.Reconcile(t.Context(), planDesiredState(message)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.lastOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error == nil {
		t.Fatalf("outcomes = %+v", outcomes)
	}
	failure := outcomes[0].Error
	if failure.Code != deploymentPlanUnreadableCode || !failure.Retryable ||
		!strings.Contains(failure.Message, "Check that the data directory is readable") ||
		!strings.Contains(failure.Message, "compose.yaml") {
		t.Fatalf("error = %+v", failure)
	}
	if failure.Context["deployment_plan_digest"] != reference.Digest {
		t.Fatalf("context = %v", failure.Context)
	}
	if executor.startedCount() != 0 {
		t.Fatal("an unreadable plan started a container")
	}
}

func TestAReplicaWithAPlanButNoStoreIsReportedAsADefect(t *testing.T) {
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		ModelWeightsRoot:  func() string { return "/mw" },
		ContainerExecutor: &fakeContainerExecutor{},
	})
	_, message := planReference(planReplicaFiles)
	if err := reconciler.Reconcile(t.Context(), planDesiredState(message)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.lastOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error == nil {
		t.Fatalf("outcomes = %+v", outcomes)
	}
	failure := outcomes[0].Error
	if failure.Code != reconcilerErrorCode || !strings.Contains(failure.Message, "error report") {
		t.Fatalf("error = %+v", failure)
	}
}

func TestAPlanThatArrivesOutsideTheSubsetFailsTheWaitingReplica(t *testing.T) {
	reconciler, executor, store := planReconciler(t)
	files := maps.Clone(planReplicaFiles)
	files["compose.yaml"] = []byte(strings.Replace(planReplicaCompose, "    expose:", "    privileged: true\n    expose:", 1))
	reference, message := planReference(files)

	if err := reconciler.Reconcile(t.Context(), planDesiredState(message)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && strings.HasPrefix(statuses[0].StatusMessage, "Receiving the deployment plan: ")
	}, "the replica to wait for its plan")
	holdPlan(t, store, reference, files)

	testwait.Eventually(t, func() bool {
		statuses := reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == phaseFailed
	}, "the replica to fail on the plan it received")
	failure := reconciler.Observe()[0].Error
	if failure == nil || failure.Code != specInvalidCode || failure.Retryable ||
		!strings.Contains(failure.Message, `sets "privileged"`) {
		t.Fatalf("error = %+v", failure)
	}
	if executor.startedCount() != 0 {
		t.Fatal("a refused plan started a container")
	}
}

func TestAReplicaSpecCarriesItsDeploymentPlanReference(t *testing.T) {
	reference, message := planReference(planReplicaFiles)
	spec, err := replicaSpecFromProtobuf(planDesiredState(message).GetInferenceServiceReplicas()[0])
	if err != nil {
		t.Fatal(err)
	}
	if spec.DeploymentPlan == nil || spec.DeploymentPlan.Digest != reference.Digest {
		t.Fatalf("DeploymentPlan = %+v, want %s", spec.DeploymentPlan, reference.Digest)
	}
	// The containers are the plan's, known once it is read.
	if spec.Containers != nil || spec.DirectProcess != nil {
		t.Fatalf("a plan spec carries execution of its own: %+v", spec)
	}
}

func TestAReplicaSpecWhosePlanCannotDescribeContainersIsRefused(t *testing.T) {
	cases := map[string]struct {
		mutate func(*platformv1.DeploymentPlanReference)
		want   string
	}{
		"no compose file": {
			mutate: func(message *platformv1.DeploymentPlanReference) {
				_, withoutCompose := planReference(map[string][]byte{"ai-deploy.yaml": planTestMarker})
				message.Files, message.DeploymentPlanDigest = withoutCompose.Files, withoutCompose.DeploymentPlanDigest
			},
			want: "lists no compose.yaml, so it describes no containers",
		},
		"unknown format version": {
			mutate: func(message *platformv1.DeploymentPlanReference) { message.DeploymentPlanFormatVersion = 99 },
			want:   "is format version 99",
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			_, message := planReference(planReplicaFiles)
			testCase.mutate(message)
			_, err := replicaSpecFromProtobuf(planDesiredState(message).GetInferenceServiceReplicas()[0])
			var refusal *specInvalidError
			if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, testCase.want) {
				t.Fatalf("error = %v, want a refusal containing %q", err, testCase.want)
			}
		})
	}
}

func TestTheEngineServicesStartPeriodFollowsTheEnginesOwnStartDeadline(t *testing.T) {
	withTimeout := strings.Replace(planTestCompose,
		"      HELPER_ENDPOINT: http://helper:8090\n",
		"      HELPER_ENDPOINT: http://helper:8090\n      VLLM_ENGINE_READY_TIMEOUT_S: \"3600\"\n", 1)
	for _, test := range []struct {
		name    string
		compose string
		marker  []byte
		engine  float64
	}{
		// vLLM exits after its own deadline; the node waits 30 s longer for that exit.
		{"the profile's value", withTimeout, planTestMarker, 3630},
		{"vLLM's default without the variable", planTestCompose, planTestMarker, 630},
		{"vLLM's default for a value vLLM cannot read", strings.Replace(withTimeout, `"3600"`, `"an hour"`, 1), planTestMarker, 630},
		{"the node's own start period for an engine without a deadline", withTimeout,
			[]byte("runtime:\n  engine: sglang\n  compose: compose.yaml\n"), planHealthCheckStartPeriodSeconds},
	} {
		t.Run(test.name, func(t *testing.T) {
			containers, err := translatePlan(t, test.compose, test.marker)
			if err != nil {
				t.Fatal(err)
			}
			if got := containerNamed(t, containers, "engine").healthCheck.StartPeriodSeconds; got != test.engine {
				t.Fatalf("engine start period = %v, want %v", got, test.engine)
			}
			// A sidecar does not run the engine: its start period stays the node's.
			if got := containerNamed(t, containers, "helper").healthCheck.StartPeriodSeconds; got != planHealthCheckStartPeriodSeconds {
				t.Fatalf("helper start period = %v, want %v", got, planHealthCheckStartPeriodSeconds)
			}
		})
	}
}
