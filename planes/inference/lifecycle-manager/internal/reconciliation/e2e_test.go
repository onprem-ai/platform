package reconciliation

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	transport "github.com/onprem-ai/platform/contracts/transport/go"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines/llamacpp"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/inferenceapitunnel"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// TestEndToEndDirectProcessReplica is the direct-process path's completion
// evidence on the one phase machine: a desired state with a direct-process
// replica launches a real engine subprocess through the same transition
// engine as a container replica (the launch occupying CONTAINER_STARTING,
// the health probe ending MODEL_LOADING), reports it READY, routes a request
// through the inference API tunnel, and terminates it cleanly on removal.
func TestEndToEndDirectProcessReplica(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end subprocess test")
	}
	ctx := context.Background()

	// A real engine: a shell script that serves HTTP until SIGTERM.
	// Python's http.server is reliable and available everywhere.
	enginePath := filepath.Join(t.TempDir(), "fake-llama-server")
	engineScript := `#!/bin/sh
exec python3 -c "
import http.server, socketserver, sys
class Engine(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == '/health':
            self.send_response(200)
            self.send_header('Content-Length', '2')
            self.end_headers()
            self.wfile.write(b'ok')
        elif self.path == '/v1/models':
            self.send_response(200)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', '26')
            self.end_headers()
            self.wfile.write(b'{\"data\":[{\"id\":\"m\"}]}')
        else:
            self.send_response(404)
            self.send_header('Content-Length', '0')
            self.end_headers()
    def do_POST(self):
        length = int(self.headers.get('Content-Length', 0))
        body = self.rfile.read(length)
        self.send_response(200)
        self.send_header('Content-Type', 'application/json')
        import json
        response = json.dumps({'echo': body.decode()}).encode()
        self.send_header('Content-Length', str(len(response)))
        self.end_headers()
        self.wfile.write(response)
    def log_message(self, *a): pass
import sys
port = 19317
args = sys.argv[1:]
for i, arg in enumerate(args):
    if arg == '--port' and i + 1 < len(args):
        port = int(args[i + 1])
class Server(socketserver.TCPServer):
    # The node assigns engine ports from a fixed range; a rerun of this
    # test within the TCP TIME_WAIT window of the previous engine's
    # probe connections must still be able to bind its port, the way any
    # real server binds with SO_REUSEADDR.
    allow_reuse_address = True
with Server(('127.0.0.1', port), Engine) as server:
    server.serve_forever()
" "$@"
`
	if err := os.WriteFile(enginePath, []byte(engineScript), 0o755); err != nil {
		t.Fatalf("could not write the fake engine: %v", err)
	}

	// Point the llama-server adapter's discovery at the fake engine.
	restoreSeams := llamacpp.SetSeamsForTest(func(name string) (string, error) {
		if name == "llama-server" {
			return enginePath, nil
		}
		return "", os.ErrNotExist
	}, func(ctx context.Context, command []string) (string, error) {
		return "version: b4500 (test)", nil
	})
	t.Cleanup(restoreSeams)

	// The model-weights root with the weight directory.
	modelWeightsRoot := t.TempDir()
	weightDir := filepath.Join(modelWeightsRoot, "onprem-ai", "model-a")
	if err := os.MkdirAll(weightDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// The inference-node state store.
	stateStore, err := state.Open(filepath.Join(t.TempDir(), "inference-node.sqlite"))
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = stateStore.Close() })
	if _, err := stateStore.Initialize(ctx, "", nil); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	// The replica reconciler with the real executor.
	reconciler := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return modelWeightsRoot },
		Store:            stateStore,
	})
	// On any exit the replica is removed and its transition joined before
	// the store and the temporary directories go away; the successful path
	// has already done both, and a second empty revision is a no-op.
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), testwait.DefaultTimeout)
		defer cancel()
		if err := reconciler.Reconcile(cleanupCtx, &platformv1.DesiredState{DesiredStateRevision: 3}); err != nil {
			t.Error(err)
		}
		if err := reconciler.WaitForTransitions(cleanupCtx); err != nil {
			t.Error(err)
		}
	})

	// The desired state: one direct-process replica.
	spec := &platformv1.InferenceServiceReplicaSpec{
		InferenceServiceReplicaId: "replica-e2e",
		InferenceServiceId:        "service-e2e",
		RoutingModelId:            "e2e-model",
		ModelWeightDirectories:    []string{"onprem-ai/model-a"},
		Gpu: &platformv1.GpuRequest{
			Mode:      platformv1.GpuMode_GPU_MODE_FULL,
			DeviceIds: nil, // no GPUs in the test environment
		},
		Execution: &platformv1.InferenceServiceReplicaSpec_DirectProcess{
			DirectProcess: &platformv1.DirectProcessExecutionSpec{
				Engine: platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER,
				Args:   []string{"--dtype", "half"}, // engine flags; the node injects the port
				HealthCheck: &platformv1.HealthCheckSpec{
					Probe: &platformv1.HealthCheckSpec_Http{
						Http: &platformv1.HttpHealthCheck{Path: "/health", Port: 19317},
					},
					Interval:    durationpb.New(1_000_000_000),
					Timeout:     durationpb.New(2_000_000_000),
					StartPeriod: durationpb.New(10_000_000_000),
					Retries:     10,
				},
			},
		},
	}

	// Reconcile: launch the replica.
	if err := reconciler.Reconcile(ctx, &platformv1.DesiredState{
		DesiredStateRevision: 1,
		// The spec mounts onprem-ai/model-a; the revision desires it, as
		// the pinned-references cross-check requires.
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{spec},
	}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	// Wait for the engine to become READY (the health probe passes).
	var statuses []StatusObservation
	testwait.Eventually(t, func() bool {
		statuses = reconciler.Observe()
		return len(statuses) == 1 && statuses[0].Phase == PhaseReady
	}, "the engine to become READY (the health probe passes)")
	if len(statuses) != 1 || statuses[0].Phase != PhaseReady {
		if len(statuses) > 0 {
			t.Fatalf("phase = %q (message: %q), want READY", statuses[0].Phase, statuses[0].StatusMessage)
		}
		t.Fatal("the replica was not observed")
	}
	if statuses[0].StatusMessage != "" {
		t.Fatalf("message = %q, want no line (the phase says Running)", statuses[0].StatusMessage)
	}
	if statuses[0].ProgressPercent != 0 {
		t.Fatalf("progress = %d, want 0 (a running model reports no progress)", statuses[0].ProgressPercent)
	}
	replicaPort := statuses[0].Port
	if replicaPort == 0 {
		t.Fatal("the replica has no port")
	}

	// The persisted row shows READY.
	rows, _ := stateStore.ListInferenceServiceReplicas(ctx)
	if len(rows) != 1 || rows[0].Phase != PhaseReady {
		t.Fatalf("persisted rows = %+v, want READY", rows)
	}
	enginePID := rows[0].EnginePID
	if enginePID == 0 {
		t.Fatal("the READY row carries no engine PID")
	}

	// The tunnel routes a request to the replica: this node serves its tunnel
	// connection (an in-memory pipe here), and the control plane's side opens
	// the control stream and then the request's own stream on it.
	tunnelClient := inferenceapitunnel.NewTunnelClient("node-e2e", "test", nil, nil, nil)
	nodeSide, controlPlaneSide := net.Pipe()
	tunnelCtx, tunnelCancel := context.WithCancel(ctx)
	defer tunnelCancel()
	tunnelDone := make(chan error, 1)
	go func() {
		tunnelDone <- tunnelClient.ServeConnection(tunnelCtx, nodeSide, func() []inferenceapitunnel.ReplicaForRoutes {
			observed := reconciler.Observe()
			var result []inferenceapitunnel.ReplicaForRoutes
			for _, status := range observed {
				var portAllocations []inferenceapitunnel.ReplicaPortAllocation
				for _, allocation := range status.PortAllocations {
					portAllocations = append(portAllocations, inferenceapitunnel.ReplicaPortAllocation{
						ContainerPort: allocation.ContainerPort,
						HostPort:      allocation.HostPort,
						HostAddress:   allocation.HostAddress,
						Protocol:      allocation.Protocol,
						Exposure:      allocation.Exposure,
					})
				}
				result = append(result, inferenceapitunnel.ReplicaForRoutes{
					InferenceServiceID:        status.InferenceServiceID,
					InferenceServiceReplicaID: status.InferenceServiceReplicaID,
					RoutingModelID:            status.RoutingModelID,
					Phase:                     status.Phase,
					PortAllocations:           portAllocations,
				})
			}
			return result
		}, inferenceapitunnel.GatewayEndpoint{})
	}()
	tunnel := transport.NewTunnelTransport(controlPlaneSide)
	defer tunnel.CloseIdleConnections()
	control := openControlStream(t, tunnelCtx, tunnel)
	control.send(t, &platformv1.GatewayTunnelMessage{
		Payload: &platformv1.GatewayTunnelMessage_Welcome{
			Welcome: &platformv1.TunnelWelcome{InferenceGatewaySessionId: "session-e2e"},
		},
	})
	// The hello, then the route set naming the replica: it is routable.
	if hello := control.receive(t); hello.GetHello().GetInferenceNodeId() != "node-e2e" {
		t.Fatalf("the node's first message = %v, want its hello", hello)
	}
	for {
		message := control.receive(t)
		if routes := message.GetRouteSet().GetRoutes(); len(routes) == 1 &&
			routes[0].GetInferenceServiceReplicaId() == "replica-e2e" {
			break
		}
	}

	request, err := http.NewRequestWithContext(tunnelCtx, http.MethodPost,
		"http://inference-node"+transport.TunnelRequestPath("replica-e2e", inferenceapitunnel.DirectProcessContainer, 19317, "/v1/chat/completions"),
		strings.NewReader(`{"model":"e2e-model","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	response, err := tunnel.RoundTrip(request)
	if err != nil {
		t.Fatalf("the request through the tunnel failed: %v", err)
	}
	responseBody, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the response status = %d (%s), want 200", response.StatusCode, responseBody)
	}
	if !strings.Contains(string(responseBody), "e2e-model") {
		t.Fatalf("the response body = %q, want the echoed request", string(responseBody))
	}

	// Remove the replica: the engine terminates cleanly.
	if err := reconciler.Reconcile(ctx, &platformv1.DesiredState{
		DesiredStateRevision: 2,
	}); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}

	// Reconcile removes a replica synchronously and no transition for it
	// remains; joining the transitions present proves nothing is still
	// running that could resurrect it, and the state is then final.
	if err := reconciler.WaitForTransitions(ctx); err != nil {
		t.Fatalf("WaitForTransitions() after the removal: %v", err)
	}
	if statuses = reconciler.Observe(); len(statuses) != 0 {
		t.Fatalf("statuses = %d, want 0 after removal", len(statuses))
	}
	// The persisted row is deleted.
	rows, err = stateStore.ListInferenceServiceReplicas(ctx)
	if err != nil {
		t.Fatalf("ListInferenceServiceReplicas() after the removal: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("persisted rows = %d, want 0 after removal", len(rows))
	}
	// The engine process itself was reaped by the removal.
	if err := syscall.Kill(enginePID, 0); err == nil {
		t.Fatalf("the engine process %d survived the removal", enginePID)
	}

	// Clean up the tunnel.
	control.close()
	tunnelCancel()
	<-tunnelDone

	t.Logf("end-to-end: replica-e2e launched, became READY on port %d, served a request through the tunnel, and terminated cleanly",
		replicaPort)
}

// controlStream is the control plane's side of the tunnel's control stream
// for the e2e test: the API gateway's messages out, the node's in, framed as
// the contract frames them.
type controlStream struct {
	toNode   *io.PipeWriter
	response *http.Response
}

func openControlStream(t *testing.T, ctx context.Context, tunnel http.RoundTripper) *controlStream {
	t.Helper()
	body, toNode := io.Pipe()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://inference-node"+transport.TunnelControlPath, body)
	if err != nil {
		t.Fatal(err)
	}
	response, err := tunnel.RoundTrip(request) //nolint:bodyclose // the control stream's body is the node's messages, closed by controlStream.close
	if err != nil {
		t.Fatalf("the node did not open the tunnel's control stream: %v", err)
	}
	return &controlStream{toNode: toNode, response: response}
}

func (c *controlStream) send(t *testing.T, message *platformv1.GatewayTunnelMessage) {
	t.Helper()
	encoded, err := proto.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.WriteTunnelFrame(c.toNode, encoded); err != nil {
		t.Fatal(err)
	}
}

func (c *controlStream) receive(t *testing.T) *platformv1.NodeTunnelMessage {
	t.Helper()
	frame, err := transport.ReadTunnelFrame(c.response.Body)
	if err != nil {
		t.Fatalf("the tunnel's control stream ended: %v", err)
	}
	message := &platformv1.NodeTunnelMessage{}
	if err := proto.Unmarshal(frame, message); err != nil {
		t.Fatal(err)
	}
	return message
}

func (c *controlStream) close() {
	_ = c.toNode.Close()
	_ = c.response.Body.Close()
}

// TestOrphanAdoptionAfterRestart proves the completion criterion: the
// engine process survives a lifecycle-manager restart and the new
// lifecycle manager adopts it.
func TestOrphanAdoptionAfterRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("subprocess restart test")
	}
	ctx := context.Background()

	// A long-lived fake engine (a detached sleeper: it must survive the
	// reconciler's death).
	enginePath := filepath.Join(t.TempDir(), "orphan-engine")
	if err := os.WriteFile(enginePath, []byte("#!/bin/sh\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	restore := llamacpp.SetSeamsForTest(func(name string) (string, error) {
		return enginePath, nil
	}, func(ctx context.Context, command []string) (string, error) {
		return "version: b4500 (test)", nil
	})
	t.Cleanup(restore)

	modelWeightsRoot := t.TempDir()
	stateDBPath := filepath.Join(t.TempDir(), "inference-node.sqlite")

	// The first lifecycle manager: launches the replica.
	stateStore1, err := state.Open(stateDBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stateStore1.Close() })
	if _, err := stateStore1.Initialize(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	// The one machine resolves the spec's GPUs before anything is started,
	// so the e2e wires a hardware sample reporting the GPU free (the drain
	// threshold in the spec is 512 bytes).
	reconciler1 := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return modelWeightsRoot },
		Store:            stateStore1,
		HardwareSample:   readyHardwareSample(100),
	})

	spec := directProcessSpec(platformv1.InferenceEngine_INFERENCE_ENGINE_LLAMA_SERVER)
	spec.InferenceServiceReplicaId = "orphan-replica"
	if err := reconciler1.Reconcile(ctx, &platformv1.DesiredState{
		DesiredStateRevision: 1,
		// The spec mounts onprem-ai/model-a; the revision desires it, as
		// the pinned-references cross-check requires.
		ModelWeights:             []*platformv1.ModelWeightSpec{desiredTestWeight("model-a")},
		InferenceServiceReplicas: []*platformv1.InferenceServiceReplicaSpec{spec},
	}); err != nil {
		t.Fatalf("first Reconcile() error = %v", err)
	}

	// The engine is running; the row carries its PID (the transition's
	// CONTAINER_STARTING persistence writes it asynchronously, so the test
	// waits for it — it is the handle restart adoption re-attaches by).
	statuses := reconciler1.Observe()
	if len(statuses) != 1 {
		t.Fatalf("statuses = %d", len(statuses))
	}
	orphanPID := 0
	// A failure after this point must not leave the detached engine behind.
	t.Cleanup(func() {
		if orphanPID != 0 {
			_ = syscall.Kill(-orphanPID, syscall.SIGKILL)
		}
	})
	testwait.Eventually(t, func() bool {
		rows, err := stateStore1.ListInferenceServiceReplicas(ctx)
		if err != nil {
			return false
		}
		if len(rows) == 1 && rows[0].EnginePID != 0 {
			orphanPID = rows[0].EnginePID
			return true
		}
		return false
	}, "the persisted row to carry the engine's PID")
	if orphanPID == 0 {
		t.Fatal("the persisted row never carried the engine's PID")
	}
	_ = stateStore1.Close()

	// "The lifecycle manager restarts": the first reconciler is gone (its
	// executor never called Stop, so the engine — in its own process
	// group — is still running). Verify the process survived.
	if err := syscall.Kill(orphanPID, 0); err != nil {
		t.Fatalf("the engine process %d did not survive the reconciler's death: %v", orphanPID, err)
	}

	// The second lifecycle manager: adopts the running engine.
	stateStore2, err := state.Open(stateDBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stateStore2.Close() })
	reconciler2 := NewReplicaReconciler(ReplicaReconcilerDependencies{
		DeploymentPlans:  testPlanStore,
		ModelWeightsRoot: func() string { return modelWeightsRoot },
		Store:            stateStore2,
	})

	if err := reconciler2.Initialize(ctx); err != nil {
		t.Fatalf("Initialize() (adoption) error = %v", err)
	}

	// The adopted replica is tracked in the one tracked map — a stand-in
	// spec from the row, the adopted process handle as its workload
	// runtime, the port recovered from the row's persisted allocations —
	// and the observation reports it (the engine is alive, so not FAILED).
	statuses = reconciler2.Observe()
	if len(statuses) != 1 {
		t.Fatalf("statuses after adoption = %d, want 1", len(statuses))
	}
	if statuses[0].Phase == phaseFailed {
		t.Fatalf("phase = FAILED, want the adopted engine to be alive")
	}

	// The second lifecycle manager can stop the adopted engine.
	if err := reconciler2.Reconcile(ctx, &platformv1.DesiredState{
		DesiredStateRevision: 2,
	}); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	// The engine is gone: within the removal's own teardown cadence.
	testwait.Eventually(t, func() bool {
		return syscall.Kill(orphanPID, 0) != nil
	}, "the adopted engine to be stopped by the removal")

	t.Logf("orphan adoption: the engine (pid %d) survived the restart, was adopted, and was stopped by the new lifecycle manager", orphanPID)
}
