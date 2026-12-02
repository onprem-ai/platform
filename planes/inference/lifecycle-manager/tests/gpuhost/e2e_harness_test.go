//go:build gpuhost && linux

// The e2e harness helpers: the device shape, the engine client dial, the
// container executor with the full seam set, the hardware sample adapter,
// the workload observer, and the fake control plane starter.
package gpuhost

import (
	"context"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/inferenceapitunnel"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelimages"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"testing"
	"time"
)

// startFakeControlPlane starts the fake on a free port.
func startFakeControlPlane(t *testing.T) *fakecontrolplane.Server {
	t.Helper()
	fake, err := fakecontrolplane.Start("")
	if err != nil {
		t.Fatalf("could not start the fake control plane: %v", err)
	}
	t.Cleanup(fake.Stop)
	return fake
}

// dialEngineClient wraps the Docker client as the engine client.
func dialEngineClient(client *containers.EngineClient) (*containers.EngineClient, error) {
	return client, nil
}

// newE2EContainerExecutor builds the container executor adapter over the
// real Docker client with the e2e's node identity, reading the pinned
// image references from the replica reconciler exactly as the composition
// root does.
func newE2EContainerExecutor(t *testing.T, engineClient *containers.EngineClient,
	devices []domain.ComputeDevice, weightsRoot, inferenceNodeID string,
	pinnedReferences func() map[string]string) reconciliation.ContainerRuntimeExecutor {
	return reconciliation.NewContainerExecutorAdapter(
		containers.NewExecutor(engineClient),
		devices,
		inferenceNodeID,
		func() string { return weightsRoot },
		64<<30,
		"",
		pinnedReferences,
		nil,
	)
}

// e2eHardwareSample adapts the hardware registry's sample.
func e2eHardwareSample(registry *hardware.Registry) reconciliation.HardwareSample {
	return func(ctx context.Context) ([]domain.ComputeDevice, []domain.ComputeDeviceTelemetry, error) {
		observations, telemetry, err := registry.Sample(ctx)
		if err != nil {
			return nil, nil, err
		}
		devices := make([]domain.ComputeDevice, 0, len(observations))
		for _, observation := range observations {
			computeDeviceID := ""
			if observation.ComputeDeviceID != nil {
				computeDeviceID = *observation.ComputeDeviceID
			}
			devices = append(devices, observation.ToComputeDevice(computeDeviceID))
		}
		return devices, telemetry, nil
	}
}

// e2eWorkloadObserver feeds the management client the replica and image
// observations (the weights loop is not wired — the readiness fixture
// supplies it).
type e2eWorkloadObserver struct {
	images   *modelimages.Reconciler
	replicas *reconciliation.ReplicaReconciler
	tunnel   *inferenceapitunnel.TunnelClient
}

func (w *e2eWorkloadObserver) ObserveWorkloads(ctx context.Context) (managementstream.WorkloadObservation, error) {
	observation := managementstream.WorkloadObservation{}
	if w.images != nil {
		for _, image := range w.images.ObserveDetailed(ctx).ModelImages {
			message, err := modelimages.ToProtobufModelImage(image)
			if err != nil {
				continue // the production observer logs this; the harness skips
			}
			observation.ModelImages = append(observation.ModelImages, message)
		}
	}
	for _, status := range w.replicas.ObserveDetailed().Replicas {
		message, err := reconciliation.ToProtobufReplicaStatus(status)
		if err != nil {
			continue
		}
		if w.tunnel != nil {
			routeState, apiGateway, advertised := w.tunnel.RouteStatus(status.InferenceServiceReplicaID)
			message.InferenceGatewayRoute, message.InferenceGatewayRoutes =
				inferenceapitunnel.ToProtobufRouteStatus(routeState, apiGateway, advertised)
		}
		observation.Replicas = append(observation.Replicas, message)
	}
	for _, result := range w.replicas.ObserveDetailed().ResourceResults {
		if message, err := reconciliation.ToProtobufResourceResult(result); err == nil {
			observation.ResourceResults = append(observation.ResourceResults, message)
		}
	}
	return observation, nil
}

var _ = time.Second
