// The composition root's wiring of the connections that follow the
// management stream: the inference API tunnel and the metrics writes dial
// the control-plane machine the management stream is connected to, on its
// inference port, and move with it (docs/architecture/network-requirements.md,
// R6). The desired state only switches them on or off
// (inference_api_tunnel_enabled, metrics_forwarding_enabled): it names no
// address, so the control plane holds no second address the node could
// disagree with.
package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/controlplanemachine"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/inferenceapitunnel"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/telemetry"
)

// machineFollowers moves the inference API tunnel and the metrics writes
// to the control-plane machine the management stream decided, and restarts
// the metrics writes when the node's certificate changed.
type machineFollowers struct {
	machine *controlplanemachine.Current
	tunnel  *inferenceapitunnel.TunnelClient
	vmagent *telemetry.VmagentReconciler
	// recordVmagentError carries a metrics-forwarding failure onto the
	// connection resource (nil clears it); nil records nowhere.
	recordVmagentError func(error) *platformv1.ErrorDetail
	logger             *slog.Logger

	mu             sync.Mutex
	gatewayEnabled bool
}

// tunnelEndpoint is where the tunnel connects now: the current machine
// when the desired state switched the connection on and the management
// stream has connected through a machine; nil (disconnected) otherwise.
func (f *machineFollowers) tunnelEndpoint() *inferenceapitunnel.GatewayEndpoint {
	address := f.machine.Address()
	controlPlaneNodeID := f.machine.ControlPlaneNodeID()
	f.mu.Lock()
	enabled := f.gatewayEnabled
	f.mu.Unlock()
	if !enabled || address == "" {
		return nil
	}
	return inferenceapitunnel.EndpointAt(address, controlPlaneNodeID)
}

// reconcileInferenceAPITunnel applies the desired state's switch of the
// inference API tunnel, on every desired state -- the persisted replay at
// startup and every accepted revision afterwards. A disabled connection
// reaches the tunnel as nil, which it answers by marking its routes not
// routable and idling disconnected.
func (f *machineFollowers) reconcileInferenceAPITunnel(desiredState *platformv1.DesiredState) {
	f.mu.Lock()
	f.gatewayEnabled = desiredState.GetConnections().GetInferenceApiTunnelEnabled()
	f.mu.Unlock()
	f.tunnel.Reconcile(f.tunnelEndpoint())
}

// run follows the machine and the node's certificate until ctx ends: every
// change of the machine moves the tunnel and the metrics writes to it
// together, and every stored certificate or trust bundle restarts the
// metrics writes (vmagent reads its certificate files once, at start; the
// tunnel reads them at every dial on its own).
func (f *machineFollowers) run(ctx context.Context, credentialsChanged <-chan struct{}) {
	for {
		changed := f.machine.Changed()
		address := f.machine.Address()
		f.tunnel.Reconcile(f.tunnelEndpoint())
		f.applyToVmagent(ctx, "follow the control-plane machine", address, func() error {
			_, err := f.vmagent.FollowControlPlaneMachine(ctx, address)
			return err
		})
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-credentialsChanged:
			f.applyToVmagent(ctx, "reload the inference node certificate", address, func() error {
				_, err := f.vmagent.RefreshCredentials(ctx)
				return err
			})
		}
	}
}

// tunnelRequestDrain is the reconciler's removal drain over the inference API
// tunnel: the tunnel owns the routes and the count of requests in flight.
type tunnelRequestDrain struct {
	tunnel *inferenceapitunnel.TunnelClient
}

func (d tunnelRequestDrain) Drain(ctx context.Context, replicaID string, grace time.Duration, progress func(int)) (reconciliation.ReplicaDrainOutcome, error) {
	outcome, err := d.tunnel.DrainReplica(ctx, replicaID, grace, progress)
	return reconciliation.ReplicaDrainOutcome{
		Summary:      outcome.DrainSummary(grace),
		RequestsLeft: outcome.RequestsLeft,
	}, err
}

func (d tunnelRequestDrain) Forget(replicaID string) {
	d.tunnel.ForgetWithdrawnRoute(replicaID)
}

// applyToVmagent applies one input change to the metrics writes, logs a
// failure in full, and carries the outcome onto the connection resource:
// the reconciler applies every input together, so a successful apply means
// the whole configuration is good and an earlier failure is over.
func (f *machineFollowers) applyToVmagent(ctx context.Context, action, address string, apply func() error) {
	err := apply()
	var detail *platformv1.ErrorDetail
	if f.recordVmagentError != nil {
		detail = f.recordVmagentError(err)
	}
	if err != nil {
		message := err.Error()
		if detail != nil {
			message = detail.GetMessage()
		}
		f.logger.ErrorContext(ctx, "could not apply this inference node's metrics writes",
			"action", action, "control_plane_address", address, "error", message)
	}
}
