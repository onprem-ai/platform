//go:build gpuhost && linux

// The shared helpers for the GPU-host integration tests: the opt-in gate,
// the real Docker Engine API client, the real NVIDIA device inventory, and
// the leftover sweep that keeps repeated runs honest.
package gpuhost

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware/nvidia"
)

// gpuhostTestNodeID is the ownership label value these tests run under, so
// the leftover sweep can only ever touch this suite's own containers and
// networks — never a real inference node's.
const gpuhostTestNodeID = "gpuhost-test-node"

// The pinned images: hello-world is the smallest image on Docker Hub,
// busybox httpd serves a published port without loading a model.
const (
	helloWorldReference = "hello-world:latest"
	helloWorldDigest    = "sha256:5dd0d3e6e255913fc30f90b9f2b1d359cc2cbdb48090cc4b65f1676e203243cc"
	busyboxReference    = "busybox:1.36.1"
	busyboxDigest       = "sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"
)

// requireGPUHost skips unless the operator opted in on this machine. Every
// other prerequisite (Docker, the GPU, the toolkit) fails honestly instead
// of skipping: an opted-in machine that cannot run the test is exactly the
// finding the operator asked for.
func requireGPUHost(t *testing.T) {
	t.Helper()
	if os.Getenv("ONPREMAI_RUN_GPU_HOST_TESTS") != "1" {
		t.Skip("set ONPREMAI_RUN_GPU_HOST_TESTS=1 on a Linux host with a real Docker Engine, an NVIDIA GPU, and the NVIDIA Container Toolkit")
	}
}

// dialDocker opens the real Docker Engine API client over the socket the
// shared discovery resolves.
func dialDocker(t *testing.T) *containers.EngineClient {
	t.Helper()
	socketPath := containers.ResolveSocket(os.Getenv)
	if socketPath == "" {
		t.Fatalf("no Docker Engine API socket was found on this host; tried: %s",
			containers.SocketTrace(containers.DiscoverSockets(os.Getenv)))
	}
	client, err := containers.Dial(socketPath, containers.DockerCallTimeout)
	if err != nil {
		t.Fatalf("could not open the Docker Engine API client at %s: %v", socketPath, err)
	}
	t.Cleanup(client.Close)
	return client
}

// discoverNvidiaDevices runs the real NVML provider. An unavailable provider
// or an empty inventory on an opted-in machine skips with the provider's own
// reason: that is a hardware-inventory fact, not a Docker-integration
// failure.
func discoverNvidiaDevices(t *testing.T) []domain.ComputeDevice {
	t.Helper()
	provider := nvidia.NewProvider(nil, nil)
	detection := provider.Probe(context.Background())
	if !detection.Usable() {
		t.Skipf("the NVIDIA provider is not usable on this opted-in GPU host: %s",
			hardware.DetectionHeadline(detection))
	}
	observations, err := provider.Discover(context.Background(), detection)
	if closeErr := provider.Close(context.Background()); closeErr != nil {
		t.Errorf("could not close the NVIDIA provider: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("the NVIDIA provider reported available but discovery failed: %v", err)
	}
	if len(observations) == 0 {
		t.Skip("the NVIDIA provider reported available but discovered no GPUs")
	}
	devices := make([]domain.ComputeDevice, 0, len(observations))
	for _, observation := range observations {
		computeDeviceID := ""
		if observation.ComputeDeviceID != nil {
			computeDeviceID = *observation.ComputeDeviceID
		}
		devices = append(devices, observation.ToComputeDevice(computeDeviceID))
	}
	return devices
}

// sweepGPUHostLeftovers removes every container and network carrying this
// suite's ownership label, so a crashed previous run cannot fail the next
// one with a name conflict — and so the post-run "no leftovers" assertion
// means something.
func sweepGPUHostLeftovers(t *testing.T, client *containers.EngineClient) {
	t.Helper()
	executor := containers.NewExecutor(client)
	leftoverContainers, err := executor.ListOwnedContainers(context.Background(), gpuhostTestNodeID)
	if err != nil {
		t.Fatalf("could not list this suite's leftover containers: %v", err)
	}
	for _, leftover := range leftoverContainers {
		containerID := leftover.ContainerID
		if containerID == "" {
			continue
		}
		if err := client.RemoveContainer(context.Background(), containerID, true); err != nil {
			t.Fatalf("could not remove this suite's leftover container %s: %v", containerID, err)
		}
	}
	leftoverNetworks, err := executor.ListOwnedNetworks(context.Background(), gpuhostTestNodeID)
	if err != nil {
		t.Fatalf("could not list this suite's leftover networks: %v", err)
	}
	for _, leftover := range leftoverNetworks {
		networkID := leftover.NetworkID
		if networkID == "" {
			continue
		}
		if err := client.RemoveNetwork(context.Background(), networkID); err != nil {
			t.Fatalf("could not remove this suite's leftover network %s: %v", networkID, err)
		}
	}
}

// waitUntil polls a predicate until it holds or the timeout expires.
func waitUntil(t *testing.T, description string, timeout time.Duration, predicate func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if predicate() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, description)
}
