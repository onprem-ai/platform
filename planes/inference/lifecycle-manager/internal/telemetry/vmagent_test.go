package telemetry

import (
	"context"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMetricsRenderUsesTheContractNamesAndLabels(t *testing.T) {
	metrics := NewMetrics("00000000-0000-4000-8000-0000000000f1")
	metrics.Update(&platformv1.NodeTelemetry{
		Host: &platformv1.HostTelemetry{
			CpuUtilizationPercent: 12.5,
			MemoryTotalBytes:      1000,
			MemoryUsedBytes:       250,
		},
		GpuDevices: []*platformv1.GpuTelemetry{{
			GpuUuid:               "GPU-abc",
			PciBusId:              "00000000:01:00.0",
			Vendor:                "nvidia",
			ModelName:             "NVIDIA RTX PRO 6000",
			VramTotalBytes:        1024,
			VramUsedBytes:         512,
			GpuUtilizationPercent: 77,
			TemperatureCelsius:    41.5,
			PowerUsageWatts:       17,
		}},
	})
	rendered := string(metrics.Render())
	for _, expected := range []string{
		"# HELP onprem_ai_inference_node_cpu_utilization_percent Current inference-node CPU utilization percentage.",
		"# TYPE onprem_ai_inference_node_cpu_utilization_percent gauge",
		`onprem_ai_inference_node_cpu_utilization_percent{inference_node_id="00000000-0000-4000-8000-0000000000f1"} 12.5`,
		`onprem_ai_inference_node_memory_total_bytes{inference_node_id="00000000-0000-4000-8000-0000000000f1"} 1000`,
		`onprem_ai_inference_node_memory_used_bytes{inference_node_id="00000000-0000-4000-8000-0000000000f1"} 250`,
		"# HELP onprem_ai_gpu_vram_total_bytes Total GPU VRAM in bytes.",
		"# HELP onprem_ai_gpu_vram_used_bytes Current GPU VRAM used in bytes.",
		"# HELP onprem_ai_gpu_utilization_percent Current GPU utilization percentage.",
		"# HELP onprem_ai_gpu_temperature_celsius Current GPU temperature in degrees Celsius.",
		"# HELP onprem_ai_gpu_power_usage_watts Current GPU power usage in watts.",
		`onprem_ai_gpu_vram_total_bytes{gpu_uuid="GPU-abc",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA RTX PRO 6000",pci_bus_id="00000000:01:00.0",vendor="nvidia"} 1024`,
		`onprem_ai_gpu_power_usage_watts{gpu_uuid="GPU-abc",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA RTX PRO 6000",pci_bus_id="00000000:01:00.0",vendor="nvidia"} 17`,
	} {
		if !strings.Contains(rendered, expected) {
			t.Fatalf("the exposition is missing %q;\nrendered:\n%s", expected, rendered)
		}
	}
}

func TestMetricsUpdateDropsADeviceThatDisappears(t *testing.T) {
	metrics := NewMetrics("node")
	metrics.Update(&platformv1.NodeTelemetry{
		GpuDevices: []*platformv1.GpuTelemetry{{GpuUuid: "GPU-one", ModelName: "one"}, {GpuUuid: "GPU-two", ModelName: "two"}},
	})
	metrics.Update(&platformv1.NodeTelemetry{
		GpuDevices: []*platformv1.GpuTelemetry{{GpuUuid: "GPU-two", ModelName: "two"}},
	})
	rendered := string(metrics.Render())
	if strings.Contains(rendered, "GPU-one") {
		t.Fatal("a device that disappeared is still reported")
	}
	if !strings.Contains(rendered, "GPU-two") {
		t.Fatal("the remaining device is missing from the exposition")
	}
}

// writeFakeVmagent is a vmagent that prints its arguments and waits.
func writeFakeVmagent(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vmagent")
	if err := os.WriteFile(path, []byte("#!/usr/bin/env bash\necho \"vmagent $*\"; sleep 30\n"), 0o755); err != nil {
		t.Fatalf("writing the fake vmagent: %v", err)
	}
	return path
}

// metricsOn is a desired state with the metrics switch on or off; the URL
// the control plane derives is not what the node dials.
func metricsOn(enabled bool) *platformv1.DesiredState {
	return &platformv1.DesiredState{Connections: &platformv1.ConnectionSpec{
		MetricsForwardingEnabled: enabled,
	}}
}

// nodeIdentity writes a node identity from a test root into a data
// directory and answers it.
func nodeIdentity(t *testing.T, dataDirectory string) (nodeidentity.Directory, *testpki.Authority) {
	t.Helper()
	authority, err := testpki.NewAuthority("root")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := authority.NodeIdentity(dataDirectory, "00000000-0000-4000-8000-0000000000f2")
	if err != nil {
		t.Fatal(err)
	}
	return identity, authority
}

func TestVmagentWritesOnlyToTheRelayAndHoldsNoCertificate(t *testing.T) {
	arguments := vmagentArguments("/data/vmagent/prometheus.yaml", "/data/vmagent/queue")
	want := []string{
		"-promscrape.config=/data/vmagent/prometheus.yaml",
		"-remoteWrite.tmpDataPath=/data/vmagent/queue",
		"-remoteWrite.maxDiskUsagePerURL=1073741824",
		"-httpListenAddr=",
		"-remoteWrite.url=http://127.0.0.1:8430/api/v1/write",
	}
	if strings.Join(arguments, "\n") != strings.Join(want, "\n") {
		t.Fatalf("vmagent arguments =\n%s\nwant\n%s", strings.Join(arguments, "\n"), strings.Join(want, "\n"))
	}
}

func TestVmagentReconcilerFollowsTheSwitchAndTheMachine(t *testing.T) {
	dataDirectory := t.TempDir()
	identity, authority := nodeIdentity(t, dataDirectory)
	fakeVmagent := writeFakeVmagent(t)
	relay := NewMetricsRelay(identity, nil)
	reconciler, err := NewVmagentReconciler(dataDirectory, "/run/___probe___/diagnostics.sock", relay, func() string { return fakeVmagent }, nil, nil)
	if err != nil {
		t.Fatalf("NewVmagentReconciler() error = %v, want nil", err)
	}
	t.Cleanup(func() { _ = reconciler.Close(context.Background()) })
	ctx := context.Background()

	// Switched on but with no control-plane machine yet: nothing runs.
	state, err := reconciler.Reconcile(ctx, metricsOn(true))
	if err != nil || state.Phase != "disabled" {
		t.Fatalf("Reconcile() before a machine = %q, %v; want disabled", state.Phase, err)
	}
	if !reconciler.AwaitingControlPlaneMachine() {
		t.Fatal("AwaitingControlPlaneMachine() = false before a machine, want true")
	}

	// The management stream connected: vmagent runs, writing to the relay,
	// and the relay writes to that machine.
	state, err = reconciler.FollowControlPlaneMachine(ctx, "10.0.0.1:443")
	if err != nil || state.Phase != "running" {
		t.Fatalf("FollowControlPlaneMachine() = %q, %v; want running", state.Phase, err)
	}
	if reconciler.AwaitingControlPlaneMachine() {
		t.Fatal("AwaitingControlPlaneMachine() = true with a machine, want false")
	}
	if _, address := relay.client(); address != "10.0.0.1:443" {
		t.Fatalf("the relay writes to %q, want the machine", address)
	}
	// The child's output is captured asynchronously from a REAL child
	// process's pipe, and a real process's output has no join to await, so
	// this is the sanctioned deadline-bounded poll in the repo's own helper.
	testwait.Eventually(t, func() bool {
		state = reconciler.State()
		return strings.Contains(state.Stdout, "-remoteWrite.url=http://127.0.0.1:8430/api/v1/write") &&
			strings.Contains(state.Stdout, "-httpListenAddr= ") &&
			!strings.Contains(state.Stdout, "-remoteWrite.tls")
	}, "the child's arguments to write to the relay, with no certificate and no listener of its own")

	configuration, err := os.ReadFile(filepath.Join(dataDirectory, "vmagent", "prometheus.yaml"))
	if err != nil {
		t.Fatalf("reading the scrape configuration: %v", err)
	}
	if string(configuration) != "global:\n  scrape_interval: 2s\nscrape_configs:\n  - job_name: onprem_ai_inference_node\n    static_configs:\n"+
		"      - targets: ['inference-node']\n        labels:\n          __unix_socket__: \"/run/___probe___/diagnostics.sock\"\n" {
		t.Fatalf("scrape configuration = %q, want the exact expected bytes", configuration)
	}

	// Nothing changed, a moved machine, a renewed certificate: vmagent keeps
	// running; only the relay's connection follows.
	firstPID := state.PID
	state, err = reconciler.Reconcile(ctx, metricsOn(true))
	if err != nil || state.PID != firstPID {
		t.Fatalf("unchanged Reconcile() = pid %d (was %d), err %v; want the same process", state.PID, firstPID, err)
	}
	state, err = reconciler.FollowControlPlaneMachine(ctx, "10.0.0.2:443")
	if err != nil || state.PID != firstPID {
		t.Fatalf("moved FollowControlPlaneMachine() = pid %d (was %d), err %v; want the same process", state.PID, firstPID, err)
	}
	if _, address := relay.client(); address != "10.0.0.2:443" {
		t.Fatalf("the relay writes to %q, want the new machine", address)
	}
	status := reconciler.ConnectionStatus()
	if status.GetKind() != platformv1.ConnectionKind_CONNECTION_KIND_VICTORIA_METRICS ||
		status.GetPhase() != platformv1.ConnectionPhase_CONNECTION_PHASE_CONNECTED ||
		status.GetEndpoint() != "https://10.0.0.2:443/inference-node/v1/connect/metrics" {
		t.Fatalf("connection status = %+v, want victoria-metrics connected at the new machine", status)
	}
	if _, err := authority.NodeIdentity(dataDirectory, "00000000-0000-4000-8000-0000000000f2"); err != nil {
		t.Fatal(err)
	}
	state, err = reconciler.RefreshCredentials(ctx)
	if err != nil || state.PID != firstPID {
		t.Fatalf("renewed RefreshCredentials() = pid %d (was %d), err %v; want the same process", state.PID, firstPID, err)
	}

	// Switched off: vmagent stops.
	state, err = reconciler.Reconcile(ctx, metricsOn(false))
	if err != nil || state.Phase != "disabled" {
		t.Fatalf("Reconcile() switched off = %q, %v; want disabled", state.Phase, err)
	}
	if status := reconciler.ConnectionStatus(); status.GetPhase() != platformv1.ConnectionPhase_CONNECTION_PHASE_DISCONNECTED || status.GetEndpoint() != "" {
		t.Fatalf("connection status after disabling = %+v, want disconnected with no endpoint", status)
	}
}

func TestVmagentReconcilerWithoutACertificateSaysWhy(t *testing.T) {
	reconciler, err := NewVmagentReconciler(t.TempDir(), "/run/___probe___/diagnostics.sock", NewMetricsRelay(nodeidentity.In(t.TempDir()), nil),
		func() string { return "/nonexistent/vmagent" }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(context.Background(), metricsOn(true)); err != nil {
		t.Fatalf("Reconcile() without a machine = %v, want nil", err)
	}
	_, err = reconciler.FollowControlPlaneMachine(context.Background(), "10.0.0.1:443")
	if err == nil || !strings.Contains(err.Error(), nodeidentity.ErrNoCertificate.Error()) {
		t.Fatalf("error = %v, want the missing certificate named", err)
	}
}

func TestVmagentReconcilerRefusesAMissingExecutableWithTheInstallHint(t *testing.T) {
	dataDirectory := t.TempDir()
	identity, _ := nodeIdentity(t, dataDirectory)
	reconciler, err := NewVmagentReconciler(dataDirectory, "/run/___probe___/diagnostics.sock", NewMetricsRelay(identity, nil),
		func() string { return filepath.Join(t.TempDir(), "missing-vmagent") }, nil, nil)
	if err != nil {
		t.Fatalf("NewVmagentReconciler() error = %v, want nil", err)
	}
	if _, err := reconciler.Reconcile(context.Background(), metricsOn(true)); err != nil {
		t.Fatal(err)
	}
	_, err = reconciler.FollowControlPlaneMachine(context.Background(), "10.0.0.1:443")
	if err == nil || !strings.Contains(err.Error(), "managed executable is missing at") {
		t.Fatalf("error = %v, want the missing-binary refusal", err)
	}
	state := reconciler.State()
	if state.Phase != "failed" {
		t.Fatalf("phase = %q, want failed", state.Phase)
	}
	status := reconciler.ConnectionStatus()
	if status.GetError().GetCode() != "vmagent-process-failed" || !status.GetError().GetRetryable() {
		t.Fatalf("connection status error = %+v, want the retryable vmagent-process-failed detail", status.GetError())
	}
}

func TestVmagentReconcilerRefusesToStartWithoutASocketToScrape(t *testing.T) {
	_, err := NewVmagentReconciler(t.TempDir(), "", NewMetricsRelay(nodeidentity.In(t.TempDir()), nil),
		func() string { return "" }, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "no health and status socket") {
		t.Fatalf("NewVmagentReconciler() error = %v, want the refusal naming the missing socket", err)
	}
}
