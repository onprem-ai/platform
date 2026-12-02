package telemetry

import (
	"errors"
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containerstats"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

func uint64Pointer(value uint64) *uint64    { return &value }
func float64Pointer(value float64) *float64 { return &value }

func TestRenderEmitsEachFilesystemsSpaceAndNoneForOneNotMeasured(t *testing.T) {
	metrics := NewMetrics("node-1")
	metrics.Update(&platformv1.NodeTelemetry{Host: &platformv1.HostTelemetry{
		FilesystemUsage: []*platformv1.FilesystemUsage{
			{Device: "/dev/nvme0n1p2", TotalBytes: 1000, UsedBytes: 400, AvailableBytes: 600, InodesTotal: uint64Pointer(100), InodesFree: uint64Pointer(7)},
			{Device: "/dev/nvme1n1", TotalBytes: 10, UsedBytes: 1, AvailableBytes: 9},
			{Device: "/dev/sdb1", Error: &platformv1.ErrorDetail{Message: "permission denied"}},
		},
	}})
	rendered := string(metrics.Render())
	for _, line := range []string{
		"# TYPE onprem_ai_inference_node_filesystem_available_bytes gauge",
		`onprem_ai_inference_node_filesystem_total_bytes{inference_node_id="node-1",device="/dev/nvme0n1p2"} 1000`,
		`onprem_ai_inference_node_filesystem_available_bytes{inference_node_id="node-1",device="/dev/nvme0n1p2"} 600`,
		`onprem_ai_inference_node_filesystem_used_bytes{inference_node_id="node-1",device="/dev/nvme0n1p2"} 400`,
		`onprem_ai_inference_node_filesystem_inodes_total{inference_node_id="node-1",device="/dev/nvme0n1p2"} 100`,
		`onprem_ai_inference_node_filesystem_inodes_free{inference_node_id="node-1",device="/dev/nvme0n1p2"} 7`,
	} {
		if !strings.Contains(rendered, line) {
			t.Fatalf("the exposition is missing %q:\n%s", line, rendered)
		}
	}
	if strings.Contains(rendered, `onprem_ai_inference_node_filesystem_inodes_free{inference_node_id="node-1",device="/dev/nvme1n1"}`) {
		t.Fatalf("a filesystem that does not count inodes must emit no inode series:\n%s", rendered)
	}
	if strings.Contains(rendered, `device="/dev/sdb1"`) {
		t.Fatalf("a filesystem not measured must emit nothing, never zeros:\n%s", rendered)
	}
}

func TestRenderEmitsEachContainersCountersAndNothingForOneNotReadable(t *testing.T) {
	metrics := NewMetrics("node-1")
	processes := []reconciliation.ReplicaContainerProcess{
		{InferenceServiceID: "svc-1", InferenceServiceReplicaID: "rep-1", RoutingModelID: "qwen", ContainerName: "inference", ProcessID: 100},
		{InferenceServiceID: "svc-1", InferenceServiceReplicaID: "rep-1", RoutingModelID: "qwen", ContainerName: "sidecar", ProcessID: 200},
	}
	var failures []error
	metrics.renderFailures = func(err error) { failures = append(failures, err) }
	metrics.SetContainerProcesses(
		func() []reconciliation.ReplicaContainerProcess { return processes },
		func(processID int) (containerstats.Sample, error) {
			if processID == 200 {
				return containerstats.Sample{}, errors.New("process 200 is gone")
			}
			return containerstats.Sample{
				CPUUsageSeconds:       float64Pointer(2.5),
				MemoryUsedBytes:       uint64Pointer(1024),
				OOMKills:              uint64Pointer(1),
				NetworkReceiveErrors:  uint64Pointer(1),
				NetworkTransmitErrors: uint64Pointer(2),
				Tasks:                 uint64Pointer(12),
			}, nil
		},
	)
	rendered := string(metrics.Render())
	labels := `{inference_node_id="node-1",inference_service_id="svc-1",inference_service_replica_id="rep-1",routing_model_id="qwen",container_name="inference"}`
	for _, line := range []string{
		"# TYPE onprem_ai_inference_service_replica_container_cpu_usage_seconds_total counter",
		"# TYPE onprem_ai_inference_service_replica_container_memory_used_bytes gauge",
		"onprem_ai_inference_service_replica_container_cpu_usage_seconds_total" + labels + " 2.5",
		"onprem_ai_inference_service_replica_container_memory_used_bytes" + labels + " 1024",
		"onprem_ai_inference_service_replica_container_oom_kills_total" + labels + " 1",
		"onprem_ai_inference_service_replica_container_network_errors_total" + labels + " 3",
		"onprem_ai_inference_service_replica_container_tasks" + labels + " 12",
	} {
		if !strings.Contains(rendered, line) {
			t.Fatalf("the exposition is missing %q:\n%s", line, rendered)
		}
	}
	// No limit set, network drops not offered: absent, never zero.
	for _, absent := range []string{
		"onprem_ai_inference_service_replica_container_memory_limit_bytes{",
		"onprem_ai_inference_service_replica_container_network_drops_total{",
		`container_name="sidecar"`,
	} {
		if strings.Contains(rendered, absent) {
			t.Fatalf("the exposition must not carry %q:\n%s", absent, rendered)
		}
	}
	if len(failures) != 1 || !strings.Contains(failures[0].Error(), `"sidecar"`) || !strings.Contains(failures[0].Error(), "process 200 is gone") {
		t.Fatalf("failures = %v, want the unreadable container with its reason", failures)
	}
}

func TestContainerTelemetryCarriesEachReadableContainerAndLeavesOutAStoppedOne(t *testing.T) {
	processes := []reconciliation.ReplicaContainerProcess{
		{InferenceServiceReplicaID: "rep-1", ContainerName: "inference", ProcessID: 100},
		{InferenceServiceReplicaID: "rep-1", ContainerName: "stopped", ProcessID: 200},
	}
	containers := ContainerTelemetry(processes, func(processID int) (containerstats.Sample, error) {
		if processID == 200 {
			return containerstats.Sample{}, errors.New("gone")
		}
		return containerstats.Sample{CPUUsageSeconds: float64Pointer(1.5), MemoryUsedBytes: uint64Pointer(64)}, nil
	})
	if len(containers) != 1 {
		t.Fatalf("containers = %v, want only the readable one", containers)
	}
	got := containers[0]
	if got.GetInferenceServiceReplicaId() != "rep-1" || got.GetContainerName() != "inference" ||
		got.GetCpuUsageSeconds() != 1.5 || got.GetMemoryUsedBytes() != 64 {
		t.Fatalf("container = %v", got)
	}
	if got.MemoryLimitBytes != nil || got.Tasks != nil {
		t.Fatalf("values the kernel did not offer must be absent: %v", got)
	}
}
