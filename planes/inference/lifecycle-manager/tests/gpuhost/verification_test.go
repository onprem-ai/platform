//go:build gpuhost && linux

// The full container verification against a real NVIDIA GPU: the light
// probe must pass on the real daemon, then a short-lived GPU container must
// run to completion and show the GPU device paths inside it.
package gpuhost

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
)

func TestFullContainerVerificationAgainstRealNVIDIAGPU(t *testing.T) {
	requireGPUHost(t)
	devices := discoverNvidiaDevices(t)
	settings, loadErr := config.Load(os.Getenv)
	if loadErr != nil {
		t.Fatalf("the node settings are invalid on this host: %v", loadErr)
	}
	client := dialDocker(t)

	// The light probe: the real check sequence against the real daemon,
	// with the real socket discovery, on the real GPU inventory.
	probeTimeout := time.Duration(settings.DockerProbeTimeoutSeconds * float64(time.Second))
	lightProbe := containers.Probe(
		func(socketPath string) (containers.DockerClient, error) {
			probeClient, dialErr := containers.Dial(socketPath, probeTimeout)
			if dialErr != nil {
				return nil, dialErr
			}
			t.Cleanup(probeClient.Close)
			return probeClient, nil
		},
		devices,
		containers.ProbeSettings{
			Getenv:                  os.Getenv,
			DockerAPIMinimumVersion: settings.DockerAPIMinimumVersion,
		},
	)
	if lightProbe.NodeStatus != containers.NodeStatusAvailable {
		t.Fatalf("the light probe failed on this opted-in host: %s: %s",
			lightProbe.ReasonCode, lightProbe.Message)
	}
	t.Logf("the light probe passed: api_version=%s server_version=%s",
		lightProbe.DockerAPIVersion, lightProbe.DockerServerVersion)

	// The full verification: pull the pinned image, run the GPU container,
	// assert the GPU is visible inside it, and remove the container.
	result := containers.VerifyDockerContainers(
		context.Background(), client, gpuhostTestNodeID, devices, lightProbe,
		settings.DockerVerificationImage, settings.DockerProbeTimeoutSeconds,
	)
	if !result.Succeeded {
		t.Fatalf("the full container verification failed: %s: %s\nchecks: %+v",
			result.ReasonCode, result.Message, result.Checks)
	}
	if result.ContainerRemoved == nil || !*result.ContainerRemoved {
		t.Fatalf("the verification container was not removed: %q", result.ContainerRemovalDetail)
	}
	for _, check := range result.Checks {
		t.Logf("verification check: %s %s (%d ms): %s",
			check.Name, check.Result, check.ElapsedMilliseconds, check.Detail)
	}
}
