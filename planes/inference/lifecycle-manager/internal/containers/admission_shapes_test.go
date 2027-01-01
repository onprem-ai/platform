package containers

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/iouringseccomp"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// The create requests this node sends, written to the container-admission-control's test
// data. The proxy admits a container only of the node's shape
// (planes/inference/container-admission-control/admission.go), and its tests replay these
// exact bodies: a field the node starts sending fails here first, with the
// instruction to regenerate the file and review the proxy's allowlist.
//
//	UPDATE_PROXY_SHAPES=1 go test ./internal/containers -run TestTheAdmissionShapesAreTheNodesOwn

const proxyShapesFile = "../../../container-admission-control/testdata/node-create-requests.json"

// The machine paths these bodies name, as the proxy's tests create them.
const (
	proxyShapesDataDirectory  = "/var/lib/onprem-ai/inference-node"
	proxyShapesWeights        = proxyShapesDataDirectory + "/cached-file-sets"
	proxyShapesContainerFiles = proxyShapesDataDirectory + "/deployment-plans/sha256-0000/container-files"
	proxyShapesEnvFiles       = proxyShapesDataDirectory + "/deployment-plans/.env-files/replica-a"
)

func nodeCreateRequests(t *testing.T) map[string]any {
	t.Helper()
	requests := map[string]any{}

	nvidiaRuntime := decodeDaemonFacts(map[string]any{"Runtimes": map[string]any{"nvidia": map[string]any{}}})
	nvidiaGPU, err := GPUDeviceMappingFor([]domain.ComputeDevice{gpuRequestDevice("GPU-1", "nvidia")}, nvidiaRuntime)
	if err != nil {
		t.Fatal(err)
	}
	cdiGPU, err := GPUDeviceMappingFor([]domain.ComputeDevice{gpuRequestDevice("GPU-1", "nvidia")}, DaemonFacts{})
	if err != nil {
		t.Fatal(err)
	}
	amdGPU, err := GPUDeviceMappingFor([]domain.ComputeDevice{gpuRequestDevice("GPU-A", "amd")}, DaemonFacts{})
	if err != nil {
		t.Fatal(err)
	}
	for name, gpu := range map[string]GPUDeviceMapping{"replica-nvidia-runtime": nvidiaGPU, "replica-nvidia-cdi": cdiGPU, "replica-amd": amdGPU} {
		input := testMaterializationInput()
		input.CachedFileSetDirectory = proxyShapesWeights
		input.ContainerFilesDirectory = proxyShapesContainerFiles
		input.Containers[0].GPUs = gpu
		input.Containers[0].ContainerFilesMounts = []ContainerFilesMountInput{{ContainerPath: "/opt/profile-files"}}
		input.Containers[0].Resources = &ContainerResourcesInput{
			CPULimitMillicores: 4000, MemoryLimitBytes: 1 << 34, CPUReservationMillicores: 1000, MemoryReservationBytes: 1 << 30,
		}
		plan, err := materializeReplica(input)
		if err != nil {
			t.Fatal(err)
		}
		requests[name] = plan.Containers[0].Request
		requests["network"] = plan.NetworkRequest
	}
	// A replica with every input field set, so every optional field the node
	// can put in a create request is in the proxy's replay.
	plan, err := materializeReplica(everyFieldMaterializationInput(nvidiaGPU))
	if err != nil {
		t.Fatal(err)
	}
	requests["replica-every-field"] = plan.Containers[0].Request
	verification := verificationCreateRequest("node-1", "registry.example.com/cuda@sha256:abc", GPUDeviceMapping{
		requests: nvidiaGPU.requests, markers: []string{"/dev/nvidia"},
	}).body
	requests["gpu-verification"] = verification
	// A replica job reading a cached benchmark file set, with the reader group.
	requests["replica-job"] = ReplicaJobContainer{
		InferenceNodeID: "node-1", InferenceServiceReplicaID: "replica-a", InferenceServiceReplicaJobID: "job-a",
		Image: "registry.example.com/load-generator@sha256:abc", Command: []string{"run"},
		Environment: map[string]string{"WORKLOAD": "coding-greedy/1.0.0"}, LogDriver: "local",
		Mounts:        []ReplicaJobMount{{HostPath: proxyShapesWeights + "/onprem-ai/onprem-ai--coding-prompts--v1", ContainerPath: "/benchmark-files"}},
		ReaderGroupID: proxyShapesReaderGroupID,
	}.CreateRequest().body
	return requests
}

// proxyShapesReaderGroupID is the reader group's id the proxy's tests give the
// machine (testReaderGroupID there).
const proxyShapesReaderGroupID = "989"

// everyFieldMaterializationInput is one replica with every field of its input
// set: an entrypoint, a command, environment, every kind of mount, ports,
// every resource limit and reservation, and a GPU.
func everyFieldMaterializationInput(gpu GPUDeviceMapping) MaterializationInput {
	input := testMaterializationInput()
	input.CachedFileSetDirectory = proxyShapesWeights
	input.ContainerFilesDirectory = proxyShapesContainerFiles
	input.EnvFilesDirectory = proxyShapesEnvFiles
	// Podman's log driver: the replay checks the Podman shape, Docker's
	// "local" is in every other request.
	input.LogDriver = "k8s-file"
	input.ReaderGroupID = proxyShapesReaderGroupID
	container := &input.Containers[0]
	container.Entrypoint = []string{"bash", "-c"}
	container.Command = []string{"python3 -m vllm.entrypoints.openai.api_server --model /models/model-a"}
	container.ContainerFilesMounts = []ContainerFilesMountInput{{ContainerPath: "/opt/profile-files"}}
	container.EnvFileMounts = []EnvFileMountInput{{EnvFileNameAsRendered: "hf-token.txt", ContainerPath: "/run/secrets/hf-token.txt"}}
	container.Resources = &ContainerResourcesInput{
		CPULimitMillicores: 4000, MemoryLimitBytes: 1 << 34, CPUReservationMillicores: 1000, MemoryReservationBytes: 1 << 30,
	}
	container.GPUs = gpu
	container.SharedMemoryBytes = 1 << 35
	container.LockedMemoryLimitBytes = UnlimitedLockedMemory
	container.SeccompFilter = string(iouringseccomp.AdmittedFilters()[0])
	return input
}

// A field added to the replica's input without a value here would never reach
// the proxy's replay, and the proxy could refuse it on a customer's machine
// first: a compose entrypoint once did, for every profile that set one.
func TestTheEveryFieldShapeSetsEveryInputField(t *testing.T) {
	input := everyFieldMaterializationInput(GPUDeviceMapping{requests: map[string]any{"DeviceRequests": []any{}}})
	for _, unset := range unsetFields("MaterializationInput", reflect.ValueOf(input)) {
		t.Errorf("%s has no value in everyFieldMaterializationInput: set it, so the proxy's replay "+
			"sees what it puts in a create request, then regenerate the proxy's test data:\n"+
			"  UPDATE_PROXY_SHAPES=1 go test ./internal/containers -run TestTheAdmissionShapesAreTheNodesOwn", unset)
	}
}

// unsetFields names every exported field under value that holds its zero
// value, walking into structs, pointers, and the first item of a slice.
func unsetFields(path string, value reflect.Value) []string {
	switch value.Kind() {
	case reflect.Pointer:
		if value.IsNil() {
			return []string{path}
		}
		return unsetFields(path, value.Elem())
	case reflect.Struct:
		var unset []string
		for index := range value.NumField() {
			field := value.Type().Field(index)
			if field.IsExported() {
				unset = append(unset, unsetFields(path+"."+field.Name, value.Field(index))...)
			}
		}
		return unset
	case reflect.Slice:
		if value.Len() == 0 {
			return []string{path}
		}
		return unsetFields(path+"[0]", value.Index(0))
	default:
		if value.IsZero() {
			return []string{path}
		}
		return nil
	}
}

func TestTheAdmissionShapesAreTheNodesOwn(t *testing.T) {
	encoded, err := json.MarshalIndent(nodeCreateRequests(t), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	encoded = append(encoded, '\n')
	path := filepath.Clean(proxyShapesFile)
	if os.Getenv("UPDATE_PROXY_SHAPES") == "1" {
		if err := os.WriteFile(path, encoded, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	current, err := os.ReadFile(path) //nolint:gosec // the proxy's checked-in test data
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Equal(current, encoded) {
		t.Fatalf("the create requests this node sends changed, so the container-admission-control's admission check may refuse them. " +
			"Review planes/inference/container-admission-control/admission.go for the new fields, then regenerate the proxy's test data:\n" +
			"  UPDATE_PROXY_SHAPES=1 go test ./internal/containers -run TestTheAdmissionShapesAreTheNodesOwn")
	}
}
