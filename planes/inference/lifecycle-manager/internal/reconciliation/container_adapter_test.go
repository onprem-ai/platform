package reconciliation

import (
	"slices"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// containerAdapterSpec builds a minimal validated container spec.
func containerAdapterSpec() *ReplicaSpec {
	return &ReplicaSpec{
		InferenceServiceID:        "svc-1",
		InferenceServiceReplicaID: "replica-1",
		SpecFingerprint:           "fingerprint-1",
		GPU:                       gpuRequest{GPUUUIDs: []string{"GPU-abc"}},
		Containers: &containerExecution{
			Containers: []ContainerSpec{{
				Name:         "engine",
				ModelImageID: "img-1",
				Command:      []string{"httpd", "-f", "-p", "8080"},
				Environment:  map[string]string{"ENGINE": "vllm"},
				ModelWeightMounts: []ModelWeightMount{{
					ModelWeightDirectory: "onprem-ai/org--model",
					ContainerPath:        "/models/org--model",
					ReadOnly:             true,
				}},
				Ports: []containerPort{{
					containerPort: 8080,
					Protocol:      "TRANSPORT_PROTOCOL_TCP",
					Exposure:      "INGRESS_EXPOSURE_GATEWAY",
				}},
				Resources: &containerResources{
					CPULimitMillicores: 500,
					MemoryLimitBytes:   1 << 30,
					GPUUUIDs:           []string{"GPU-abc"},
				},
				healthCheck: &healthCheck{
					Kind:            "http",
					Path:            "/health",
					Port:            8080,
					IntervalSeconds: 5,
					TimeoutSeconds:  2,
				},
			}},
		},
	}
}

func TestMaterializationInputFromSpecMapsEveryField(t *testing.T) {
	spec := containerAdapterSpec()
	engineGPUs, err := containers.GPUDeviceMappingFor(twoNvidiaGPUs()[:1], nvidiaRuntime)
	if err != nil {
		t.Fatal(err)
	}
	input := materializationInputFromSpec(spec, "node-1", "/data/model-weights", "/data/deployment-plans/digest/container-files", 64<<30,
		map[string]containers.GPUDeviceMapping{"engine": engineGPUs}, map[string]string{"img-1": "registry.example.com/app@sha256:abc"})

	if input.InferenceServiceReplicaID != "replica-1" || input.InferenceServiceID != "svc-1" ||
		input.InferenceNodeID != "node-1" || input.SpecFingerprint != "fingerprint-1" {
		t.Fatalf("identity fields = %+v", input)
	}
	if input.CachedFileSetDirectory != "/data/model-weights" || input.HostMemoryBytes != 64<<30 ||
		input.ContainerFilesDirectory != "/data/deployment-plans/digest/container-files" {
		t.Fatalf("paths/memory = %q/%d", input.CachedFileSetDirectory, input.HostMemoryBytes)
	}
	if !slices.Equal(input.Containers[0].GPUs.DeviceIDs(), engineGPUs.DeviceIDs()) || len(engineGPUs.DeviceIDs()) != 1 {
		t.Fatalf("gpu device ids = %v, want %v", input.Containers[0].GPUs.DeviceIDs(), engineGPUs.DeviceIDs())
	}
	if input.PinnedImageReferences["img-1"] != "registry.example.com/app@sha256:abc" {
		t.Fatalf("pinned references = %v", input.PinnedImageReferences)
	}
	if len(input.Containers) != 1 {
		t.Fatalf("containers = %d", len(input.Containers))
	}
	container := input.Containers[0]
	if container.ContainerName != "engine" || container.ModelImageID != "img-1" {
		t.Fatalf("container identity = %+v", container)
	}
	if len(container.Command) != 4 || container.Command[0] != "httpd" {
		t.Fatalf("command = %v", container.Command)
	}
	if container.Environment["ENGINE"] != "vllm" {
		t.Fatalf("environment = %v", container.Environment)
	}
	if len(container.ModelWeightMounts) != 1 || container.ModelWeightMounts[0].ContainerPath != "/models/org--model" ||
		!container.ModelWeightMounts[0].ReadOnly {
		t.Fatalf("mounts = %+v", container.ModelWeightMounts)
	}
	if len(container.Ports) != 1 || container.Ports[0].ContainerPort != 8080 {
		t.Fatalf("ports = %+v", container.Ports)
	}
	if container.Resources == nil || container.Resources.CPULimitMillicores != 500 || container.Resources.MemoryLimitBytes != 1<<30 {
		t.Fatalf("resources = %+v", container.Resources)
	}
}

func TestContainerRuntimeFromCarriesExposureAndProtocol(t *testing.T) {
	spec := containerAdapterSpec()
	executorRuntime := &containers.ReplicaRuntime{
		NetworkID: "network-1",
		Containers: []containers.ContainerRecord{{
			ContainerName: "engine",
			ContainerID:   "container-1",
			StartOrder:    0,
		}},
		PortAllocations: []containers.PortAllocation{{
			ContainerPort: 8080,
			HostPort:      33123,
			HostAddress:   "127.0.0.1",
			Protocol:      "TRANSPORT_PROTOCOL_TCP",
		}},
	}
	runtime := containerRuntimeFrom(executorRuntime, spec)
	if runtime.NetworkID != "network-1" {
		t.Fatalf("network id = %q", runtime.NetworkID)
	}
	if len(runtime.Containers) != 1 || runtime.Containers[0].ContainerID != "container-1" {
		t.Fatalf("containers = %+v", runtime.Containers)
	}
	if len(runtime.PortAllocations) != 1 {
		t.Fatalf("port allocations = %+v", runtime.PortAllocations)
	}
	allocation := runtime.PortAllocations[0]
	if allocation.ContainerPort != 8080 || allocation.HostPort != 33123 || allocation.HostAddress != "127.0.0.1" {
		t.Fatalf("allocation = %+v", allocation)
	}
	if allocation.Protocol != "TRANSPORT_PROTOCOL_TCP" || allocation.Exposure != "INGRESS_EXPOSURE_GATEWAY" {
		t.Fatalf("protocol/exposure = %q/%q", allocation.Protocol, allocation.Exposure)
	}
}

// twoNvidiaGPUs is a node with two NVIDIA GPUs, the shape the fault needed:
// replicas placed on different GPUs of one node.
func twoNvidiaGPUs() []domain.ComputeDevice {
	kind := domain.ComputeDeviceKindGPU
	vendor := "nvidia"
	devices := make([]domain.ComputeDevice, 0, 2)
	for _, uuid := range []string{"GPU-881a2a35", "GPU-0695d9c8"} {
		providerDeviceID := uuid
		devices = append(devices, domain.ComputeDevice{
			ComputeDeviceID: uuid, Kind: &kind, Vendor: &vendor, ProviderDeviceID: &providerDeviceID,
		})
	}
	return devices
}

func deviceIDsOf(t *testing.T, mapping containers.GPUDeviceMapping) []string {
	t.Helper()
	ids := mapping.DeviceIDs()
	if len(ids) == 0 {
		t.Fatalf("device ids = %v, want the plan's GPUs", ids)
	}
	return ids
}

// nvidiaRuntime is a daemon that registers the nvidia runtime.
var nvidiaRuntime = containers.DaemonFacts{RegisteredRuntimes: []string{"nvidia"}}

// A replica placed on one GPU of a two-GPU node gets that GPU and only that
// GPU. The container once received the node's whole inventory, so two
// replicas on one node both started on the first GPU and the second failed
// for lack of memory.
func TestContainerGetsOnlyThePlansGPUsNotTheNodesInventory(t *testing.T) {
	for _, placedOn := range []string{"GPU-881a2a35", "GPU-0695d9c8"} {
		spec := containerAdapterSpec()
		spec.Containers.Containers[0].Resources.GPUUUIDs = []string{placedOn}
		hostConfigs, err := containerGPUMappings(spec, twoNvidiaGPUs(), nvidiaRuntime)
		if err != nil {
			t.Fatalf("containerGPUMappings() error = %v", err)
		}
		if got := deviceIDsOf(t, hostConfigs["engine"]); !slices.Equal(got, []string{placedOn}) {
			t.Fatalf("replica placed on %s: container device ids = %v, want only %s", placedOn, got, placedOn)
		}
	}
}

// A container whose plan names no GPU gets no device request, whatever GPUs
// the node has.
func TestContainerWithoutAGPUInItsPlanGetsNone(t *testing.T) {
	spec := containerAdapterSpec()
	spec.Containers.Containers[0].Resources.GPUUUIDs = nil
	hostConfigs, err := containerGPUMappings(spec, twoNvidiaGPUs(), nvidiaRuntime)
	if err != nil {
		t.Fatalf("containerGPUMappings() error = %v", err)
	}
	if _, present := hostConfigs["engine"]; present {
		t.Fatalf("host config = %v, want no GPU for a container whose plan names none", hostConfigs["engine"])
	}
}

// A GPU the plan names that this node does not report is refused, naming
// it; the container is never started on the rest instead.
func TestAPlanGPUTheNodeDoesNotReportIsRefusedByName(t *testing.T) {
	spec := containerAdapterSpec()
	spec.Containers.Containers[0].Resources.GPUUUIDs = []string{"GPU-not-on-this-node"}
	_, err := containerGPUMappings(spec, twoNvidiaGPUs(), nvidiaRuntime)
	if err == nil || !strings.Contains(err.Error(), "GPU-not-on-this-node") || !strings.Contains(err.Error(), `"engine"`) {
		t.Fatalf("error = %v, want a refusal naming the GPU and the container", err)
	}
}
