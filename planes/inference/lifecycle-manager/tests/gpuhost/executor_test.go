//go:build gpuhost && linux

// The container replica executor against a real NVIDIA GPU: a busybox
// httpd replica with a GPU device request, a model-weight bind mount, and a
// published loopback port that answers an HTTP request; then the full
// lifecycle (inspect running, stop, inspect exited, remove) and the
// no-leftovers assertion.
package gpuhost

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
)

func TestAReplicaRunsOnTheGPUAndServesItsPortAndIsRemoved(t *testing.T) {
	requireGPUHost(t)
	devices := discoverNvidiaDevices(t)
	client := dialDocker(t)
	executor := containers.NewExecutor(client)

	// A crashed previous run must not fail this one with a name conflict.
	sweepGPUHostLeftovers(t, client)
	t.Cleanup(func() { sweepGPUHostLeftovers(t, client) })

	// The pinned busybox image the replica launches with.
	busyboxPinned := busyboxReference + "@" + busyboxDigest
	if _, err := client.InspectImage(context.Background(), busyboxPinned); err != nil {
		if _, notFound := err.(*containers.DockerNotFoundError); !notFound {
			t.Fatalf("could not inspect the pinned busybox image: %v", err)
		}
		if _, err := client.PullImage(context.Background(), busyboxPinned); err != nil {
			t.Fatalf("could not pull the pinned busybox image: %v", err)
		}
	}

	// The model-weight directory the replica mounts and serves.
	weightsRoot := t.TempDir()
	weights := filepath.Join(weightsRoot, "onprem-ai", "org--model")
	if err := os.MkdirAll(weights, 0o755); err != nil {
		t.Fatalf("could not create the model-weight directory: %v", err)
	}
	index := "<html><body>ready</body></html>\n"
	if err := os.WriteFile(filepath.Join(weights, "index.html"), []byte(index), 0o644); err != nil {
		t.Fatalf("could not write the model-weight index: %v", err)
	}

	// The GPU device request is prepared from the daemon's own runtime
	// inventory for the one GPU this container is given, exactly as the
	// production adapter prepares it for the GPUs a plan names.
	daemonFacts, err := executor.DaemonFacts(context.Background())
	if err != nil {
		t.Fatalf("could not read the daemon's information: %v", err)
	}
	gpus, err := containers.GPUDeviceMappingFor(devices[:1], daemonFacts)
	if err != nil {
		t.Fatalf("could not prepare the GPU device request: %v", err)
	}
	t.Logf("the GPU device request is prepared for the device ids %v", gpus.DeviceIDs())

	// A unique replica id per run, so this test never collides with its own
	// leftovers or a concurrently running sibling.
	replicaID := "gpuhost-test-" + uuid.NewString()[:8]

	input := containers.MaterializationInput{
		InferenceServiceReplicaID: replicaID,
		InferenceServiceID:        "gpuhost-test-service",
		InferenceNodeID:           gpuhostTestNodeID,
		SpecFingerprint:           "gpuhost-test-fingerprint",
		Containers: []containers.ContainerPlanInput{{
			ContainerName: "engine",
			ModelImageID:  busyboxReference,
			Command:       []string{"httpd", "-f", "-p", "8080", "-h", "/models/org--model"},
			ModelWeightMounts: []containers.ModelWeightMountInput{{
				ModelWeightDirectory: "onprem-ai/org--model",
				ContainerPath:        "/models/org--model",
				ReadOnly:             true,
			}},
			Ports: []containers.ContainerPortInput{{
				ContainerPort: 8080,
				Protocol:      "TRANSPORT_PROTOCOL_TCP",
			}},
			GPUs: gpus,
		}},
		PinnedImageReferences:  map[string]string{busyboxReference: busyboxPinned},
		CachedFileSetDirectory: weightsRoot,
		HostMemoryBytes:        64 << 30,
	}

	runtime, err := executor.Start(context.Background(), input, containers.ContainerStartTimeoutSeconds)
	if err != nil {
		t.Fatalf("could not start the replica: %v", err)
	}

	// The published port serves the mounted weight directory.
	if len(runtime.PortAllocations) != 1 {
		t.Fatalf("port allocations = %+v, want exactly the declared port", runtime.PortAllocations)
	}
	allocation := runtime.PortAllocations[0]
	if allocation.HostAddress != "127.0.0.1" {
		t.Fatalf("host address = %q, want the loopback binding", allocation.HostAddress)
	}
	answer, err := httpGet(fmt.Sprintf("http://127.0.0.1:%d/", allocation.HostPort), 10*time.Second)
	if err != nil {
		t.Fatalf("the replica's published port did not answer: %v", err)
	}
	if !strings.Contains(answer, "ready") {
		t.Fatalf("the replica's answer = %q, want the served weight directory", answer)
	}
	t.Logf("the replica serves its published port 127.0.0.1:%d", allocation.HostPort)

	// The container carries the GPU device request for the first GPU.
	gpuUUID := devices[0].ComputeDeviceID
	if devices[0].ProviderDeviceID != nil && *devices[0].ProviderDeviceID != "" {
		gpuUUID = *devices[0].ProviderDeviceID
	}
	inspect, err := client.InspectContainer(context.Background(), runtime.Containers[0].ContainerID)
	if err != nil {
		t.Fatalf("could not inspect the replica's container: %v", err)
	}
	requests := inspect.GPUDeviceIDs
	foundGPURequest := false
	for _, id := range requests {
		if id == gpuUUID || id == "nvidia.com/gpu="+gpuUUID {
			foundGPURequest = true
		}
	}
	if !foundGPURequest {
		t.Fatalf("no device request carries the GPU %s: %+v", gpuUUID, requests)
	}

	// The lifecycle: running, stop, exited, remove.
	statuses, err := executor.Inspect(context.Background(), runtime)
	if err != nil {
		t.Fatalf("could not inspect the replica: %v", err)
	}
	if statuses[0].State != "CONTAINER_STATE_RUNNING" {
		t.Fatalf("the replica's state = %s (%s), want running", statuses[0].State, statuses[0].StatusMessage)
	}
	if err := executor.Stop(context.Background(), runtime, 10); err != nil {
		t.Fatalf("could not stop the replica: %v", err)
	}
	statuses, err = executor.Inspect(context.Background(), runtime)
	if err != nil {
		t.Fatalf("could not inspect the stopped replica: %v", err)
	}
	if statuses[0].State != "CONTAINER_STATE_EXITED" {
		t.Fatalf("the stopped replica's state = %s (%s), want exited", statuses[0].State, statuses[0].StatusMessage)
	}
	if err := executor.Remove(context.Background(), runtime); err != nil {
		t.Fatalf("could not remove the replica: %v", err)
	}

	// Nothing carrying this suite's ownership label is left behind.
	ownedContainers, err := executor.ListOwnedContainers(context.Background(), gpuhostTestNodeID)
	if err != nil {
		t.Fatalf("could not list this suite's containers after the removal: %v", err)
	}
	if len(ownedContainers) != 0 {
		t.Fatalf("leftover containers after the removal: %+v", ownedContainers)
	}
	ownedNetworks, err := executor.ListOwnedNetworks(context.Background(), gpuhostTestNodeID)
	if err != nil {
		t.Fatalf("could not list this suite's networks after the removal: %v", err)
	}
	if len(ownedNetworks) != 0 {
		t.Fatalf("leftover networks after the removal: %+v", ownedNetworks)
	}
}

// httpGet fetches one URL and returns the body, failing with the status and
// body when the answer is not 200.
func httpGet(url string, timeout time.Duration) (string, error) {
	client := &http.Client{Timeout: timeout}
	response, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", fmt.Errorf("could not read the answer from %s: %w", url, err)
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answered HTTP %d: %s", url, response.StatusCode, string(body))
	}
	return string(body), nil
}
