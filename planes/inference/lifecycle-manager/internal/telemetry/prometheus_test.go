// The seam-sourced GPU series of the Prometheus exposition: the per-replica
// attribution series and the DCGM health series — the exact series, labels,
// and values the renderer emits from each seam, the per-card residual
// beside them, nothing for a replica without a resolved attribution,
// nothing for a GPU whose exporter did not state a family, and label sets
// that stay stable while the values move — the property vmagent's
// scrape→remote-write pipeline needs so the series land in VictoriaMetrics
// as continuous series, not churn.
package telemetry

import (
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/dcgm"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/enginemetrics"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

// fakeAttributionSeam is the renderer's attribution seam over snapshots the
// test hands it, the way the composition root hands the reconciler's
// getter: no GPU is touched, which is exactly why the seam exists.
type fakeAttributionSeam struct {
	snapshot reconciliation.ReplicaGPUAttribution
}

func (s *fakeAttributionSeam) source() replicaGPUAttributionSource {
	return func() reconciliation.ReplicaGPUAttribution { return s.snapshot }
}

// attributionTestShares is the two-replica scenario the exact-series tests
// render: two replicas of two services sharing one card, each through its
// own process, the first with no encoder/decoder sample (the fields' 0
// convention) and the second with all four utilization samples.
func attributionTestShares() []reconciliation.ReplicaGPUProcessShare {
	return []reconciliation.ReplicaGPUProcessShare{
		{
			InferenceServiceReplicaID:         "replica-first",
			InferenceServiceID:                "service-a",
			RoutingModelID:                    "model-a",
			GPUUUID:                           "GPU-abc",
			ProcessID:                         1001,
			UsedMemoryBytes:                   4096,
			SMUtilizationPercent:              31.5,
			MemoryBandwidthUtilizationPercent: 12,
		},
		{
			InferenceServiceReplicaID:         "replica-second",
			InferenceServiceID:                "service-b",
			RoutingModelID:                    "model-b",
			GPUUUID:                           "GPU-abc",
			ProcessID:                         1002,
			UsedMemoryBytes:                   2048,
			SMUtilizationPercent:              47,
			MemoryBandwidthUtilizationPercent: 23,
			EncoderUtilizationPercent:         5,
			DecoderUtilizationPercent:         2,
		},
	}
}

// newAttributionMetrics builds the renderer with the whole-GPU telemetry
// beside the attribution seam, so the exposition carries both halves.
func newAttributionMetrics(seam *fakeAttributionSeam) *Metrics {
	metrics := NewMetrics("00000000-0000-4000-8000-0000000000f1")
	metrics.Update(&platformv1.NodeTelemetry{
		Host: &platformv1.HostTelemetry{
			CpuUtilizationPercent: 12.5,
			MemoryTotalBytes:      1000,
			MemoryUsedBytes:       250,
		},
		GpuDevices: []*platformv1.GpuTelemetry{{
			GpuUuid:        "GPU-abc",
			PciBusId:       "00000000:01:00.0",
			Vendor:         "nvidia",
			ModelName:      "NVIDIA RTX PRO 6000",
			VramTotalBytes: 1024,
			VramUsedBytes:  8192,
		}},
	})
	if seam != nil {
		metrics.SetReplicaGPUAttribution(seam.source())
	}
	return metrics
}

// TestMetricsRenderReplicaGPUAttributionSeriesWithExactLabelsAndValues pins
// the exact series the exposition gains: the five per-replica families over
// the two replicas' shares — the same label set for every family, the MIG
// instance ids present and empty, the utilization unsampled on the first
// replica carrying 0 (the fields' unknown convention) — and the per-card
// residual beside them, with the whole-GPU series the exposition already
// carried still in place.
func TestMetricsRenderReplicaGPUAttributionSeriesWithExactLabelsAndValues(t *testing.T) {
	seam := &fakeAttributionSeam{snapshot: reconciliation.ReplicaGPUAttribution{
		ProcessShares: attributionTestShares(),
		OtherProcessesMemory: []reconciliation.GPUOtherProcessesMemory{
			{GPUUUID: "GPU-abc", VRAMUsedByOtherProcessesBytes: 1024},
		},
	}}
	rendered := string(newAttributionMetrics(seam).Render())
	firstLabels := `compute_instance_id="",gpu_instance_id="",gpu_uuid="GPU-abc",inference_node_id="00000000-0000-4000-8000-0000000000f1",inference_service_id="service-a",inference_service_replica_id="replica-first",process_id="1001",routing_model_id="model-a"`
	secondLabels := `compute_instance_id="",gpu_instance_id="",gpu_uuid="GPU-abc",inference_node_id="00000000-0000-4000-8000-0000000000f1",inference_service_id="service-b",inference_service_replica_id="replica-second",process_id="1002",routing_model_id="model-b"`
	for _, expected := range []string{
		"# HELP onprem_ai_inference_service_replica_gpu_vram_used_bytes GPU VRAM attributed to one inference service replica's own process, in bytes.",
		"# TYPE onprem_ai_inference_service_replica_gpu_vram_used_bytes gauge",
		`onprem_ai_inference_service_replica_gpu_vram_used_bytes{` + firstLabels + `} 4096`,
		`onprem_ai_inference_service_replica_gpu_vram_used_bytes{` + secondLabels + `} 2048`,
		"# HELP onprem_ai_inference_service_replica_gpu_sm_utilization_percent GPU SM utilization attributed to one inference service replica's own process, in percent.",
		"# TYPE onprem_ai_inference_service_replica_gpu_sm_utilization_percent gauge",
		`onprem_ai_inference_service_replica_gpu_sm_utilization_percent{` + firstLabels + `} 31.5`,
		`onprem_ai_inference_service_replica_gpu_sm_utilization_percent{` + secondLabels + `} 47`,
		"# HELP onprem_ai_inference_service_replica_gpu_memory_bandwidth_utilization_percent GPU memory-bandwidth utilization attributed to one inference service replica's own process, in percent.",
		"# TYPE onprem_ai_inference_service_replica_gpu_memory_bandwidth_utilization_percent gauge",
		`onprem_ai_inference_service_replica_gpu_memory_bandwidth_utilization_percent{` + firstLabels + `} 12`,
		`onprem_ai_inference_service_replica_gpu_memory_bandwidth_utilization_percent{` + secondLabels + `} 23`,
		"# HELP onprem_ai_inference_service_replica_gpu_encoder_utilization_percent GPU encoder utilization attributed to one inference service replica's own process, in percent.",
		"# TYPE onprem_ai_inference_service_replica_gpu_encoder_utilization_percent gauge",
		`onprem_ai_inference_service_replica_gpu_encoder_utilization_percent{` + firstLabels + `} 0`,
		`onprem_ai_inference_service_replica_gpu_encoder_utilization_percent{` + secondLabels + `} 5`,
		"# HELP onprem_ai_inference_service_replica_gpu_decoder_utilization_percent GPU decoder utilization attributed to one inference service replica's own process, in percent.",
		"# TYPE onprem_ai_inference_service_replica_gpu_decoder_utilization_percent gauge",
		`onprem_ai_inference_service_replica_gpu_decoder_utilization_percent{` + firstLabels + `} 0`,
		`onprem_ai_inference_service_replica_gpu_decoder_utilization_percent{` + secondLabels + `} 2`,
		"# HELP onprem_ai_gpu_vram_used_other_bytes GPU VRAM used by processes other than this node's inference service replicas, in bytes.",
		"# TYPE onprem_ai_gpu_vram_used_other_bytes gauge",
		`onprem_ai_gpu_vram_used_other_bytes{gpu_uuid="GPU-abc",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA RTX PRO 6000",pci_bus_id="00000000:01:00.0",vendor="nvidia"} 1024`,
		// The whole-GPU series stay beside the per-replica ones.
		`onprem_ai_gpu_vram_used_bytes{gpu_uuid="GPU-abc",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA RTX PRO 6000",pci_bus_id="00000000:01:00.0",vendor="nvidia"} 8192`,
	} {
		if !strings.Contains(rendered, expected) {
			t.Fatalf("the exposition is missing %q;\nrendered:\n%s", expected, rendered)
		}
	}
}

// TestMetricsRenderEmitsNothingForAReplicaWithoutAttribution: a replica the
// snapshot carries no share for — its processes were not in the per-PID
// table, so nothing is provable — emits no series at all, in every family,
// while the attributed replica's series stand.
func TestMetricsRenderEmitsNothingForAReplicaWithoutAttribution(t *testing.T) {
	shares := attributionTestShares()
	seam := &fakeAttributionSeam{snapshot: reconciliation.ReplicaGPUAttribution{
		// Only the first replica resolved an attribution this round.
		ProcessShares: shares[:1],
		OtherProcessesMemory: []reconciliation.GPUOtherProcessesMemory{
			{GPUUUID: "GPU-abc", VRAMUsedByOtherProcessesBytes: 1024},
		},
	}}
	rendered := string(newAttributionMetrics(seam).Render())
	if strings.Contains(rendered, `inference_service_replica_id="replica-second"`) {
		t.Fatalf("the unattributed replica emits series;\nrendered:\n%s", rendered)
	}
	if !strings.Contains(rendered, `inference_service_replica_id="replica-first"`) {
		t.Fatalf("the attributed replica's series are missing;\nrendered:\n%s", rendered)
	}
	// A renderer with no seam wired emits no per-replica series at all:
	// nothing is attributed, and the whole-GPU exposition stands alone.
	unwired := string(newAttributionMetrics(nil).Render())
	if strings.Contains(unwired, `onprem_ai_inference_service_replica_gpu_vram_used_bytes{`) || strings.Contains(unwired, `onprem_ai_gpu_vram_used_other_bytes{`) {
		t.Fatalf("an unwired attribution seam emitted per-replica or residual series;\nrendered:\n%s", unwired)
	}
}

// TestMetricsRenderReplicaGPUAttributionLabelSetIsStableAcrossSamples: the
// values move between snapshots — the way a live card's shares do — and the
// label sets do not: the same (replica, GPU, process) identities emit in
// every family, so the series continue in VictoriaMetrics instead of
// churning into new ones.
func TestMetricsRenderReplicaGPUAttributionLabelSetIsStableAcrossSamples(t *testing.T) {
	seam := &fakeAttributionSeam{snapshot: reconciliation.ReplicaGPUAttribution{
		ProcessShares:        attributionTestShares(),
		OtherProcessesMemory: []reconciliation.GPUOtherProcessesMemory{{GPUUUID: "GPU-abc", VRAMUsedByOtherProcessesBytes: 1024}},
	}}
	metrics := newAttributionMetrics(seam)
	before := replicaGPULabelSetsByFamily(t, string(metrics.Render()))

	// The next sample: every value moved, the identities did not.
	seam.snapshot = reconciliation.ReplicaGPUAttribution{
		ProcessShares: []reconciliation.ReplicaGPUProcessShare{
			{
				InferenceServiceReplicaID:         "replica-first",
				InferenceServiceID:                "service-a",
				RoutingModelID:                    "model-a",
				GPUUUID:                           "GPU-abc",
				ProcessID:                         1001,
				UsedMemoryBytes:                   8192,
				SMUtilizationPercent:              12,
				MemoryBandwidthUtilizationPercent: 4,
				EncoderUtilizationPercent:         1,
				DecoderUtilizationPercent:         0,
			},
			{
				InferenceServiceReplicaID:         "replica-second",
				InferenceServiceID:                "service-b",
				RoutingModelID:                    "model-b",
				GPUUUID:                           "GPU-abc",
				ProcessID:                         1002,
				UsedMemoryBytes:                   4096,
				SMUtilizationPercent:              88,
				MemoryBandwidthUtilizationPercent: 51,
				EncoderUtilizationPercent:         0,
				DecoderUtilizationPercent:         3,
			},
		},
		OtherProcessesMemory: []reconciliation.GPUOtherProcessesMemory{{GPUUUID: "GPU-abc", VRAMUsedByOtherProcessesBytes: 2048}},
	}
	after := replicaGPULabelSetsByFamily(t, string(metrics.Render()))

	if len(before) != len(after) {
		t.Fatalf("family count changed between samples: before %d families, after %d", len(before), len(after))
	}
	for family, beforeLabels := range before {
		afterLabels, present := after[family]
		if !present {
			t.Fatalf("family %s vanished between samples", family)
		}
		if len(beforeLabels) != len(afterLabels) {
			t.Fatalf("family %s changed its sample count: before %v, after %v", family, beforeLabels, afterLabels)
		}
		for index, labelSet := range beforeLabels {
			if afterLabels[index] != labelSet {
				t.Fatalf("family %s churned its label set: before %q, after %q", family, labelSet, afterLabels[index])
			}
		}
	}
	// The values did move: the new sample's numbers are in the exposition.
	rendered := string(metrics.Render())
	firstLabels := `compute_instance_id="",gpu_instance_id="",gpu_uuid="GPU-abc",inference_node_id="00000000-0000-4000-8000-0000000000f1",inference_service_id="service-a",inference_service_replica_id="replica-first",process_id="1001",routing_model_id="model-a"`
	secondLabels := `compute_instance_id="",gpu_instance_id="",gpu_uuid="GPU-abc",inference_node_id="00000000-0000-4000-8000-0000000000f1",inference_service_id="service-b",inference_service_replica_id="replica-second",process_id="1002",routing_model_id="model-b"`
	for _, expected := range []string{
		`onprem_ai_inference_service_replica_gpu_vram_used_bytes{` + firstLabels + `} 8192`,
		`onprem_ai_inference_service_replica_gpu_sm_utilization_percent{` + secondLabels + `} 88`,
		`onprem_ai_gpu_vram_used_other_bytes{gpu_uuid="GPU-abc",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA RTX PRO 6000",pci_bus_id="00000000:01:00.0",vendor="nvidia"} 2048`,
	} {
		if !strings.Contains(rendered, expected) {
			t.Fatalf("the second sample's value is missing: %q;\nrendered:\n%s", expected, rendered)
		}
	}
}

// replicaGPULabelSetsByFamily extracts each per-replica family's label
// sets, in exposition order, so a test can compare them across samples.
func replicaGPULabelSetsByFamily(t *testing.T, rendered string) map[string][]string {
	t.Helper()
	families := []string{
		metricReplicaGPUVRAMUsed,
		metricReplicaGPUSM,
		metricReplicaGPUMemoryBandwidth,
		metricReplicaGPUEncoder,
		metricReplicaGPUDecoder,
		metricGPUOtherProcesses,
	}
	result := map[string][]string{}
	for _, family := range families {
		for _, line := range strings.Split(rendered, "\n") {
			if !strings.HasPrefix(line, family+"{") {
				continue
			}
			labels := line[len(family)+1 : strings.Index(line, "} ")]
			result[family] = append(result[family], labels)
		}
		sort.Strings(result[family])
	}
	if len(result) != len(families) {
		t.Fatalf("the exposition carries %d of %d families;\nrendered:\n%s", len(result), len(families), rendered)
	}
	return result
}

func TestRenderEmitsTheHealthCounterSeries(t *testing.T) {
	metrics := NewMetrics("node-1")
	metrics.Update(&platformv1.NodeTelemetry{
		GpuDevices: []*platformv1.GpuTelemetry{{
			GpuUuid: "GPU-a", Vendor: "nvidia", ModelName: "NVIDIA H100",
			EccCorrectedVolatileCount:    4,
			EccUncorrectedAggregateCount: 1,
			RowRemappingCorrectedRows:    2,
			RowRemappingFailure:          true,
			TotalEnergyMillijoules:       9001000,
			SmClockMegahertz:             1965,
			MemoryClockMegahertz:         2619,
			ThrottleReasonsBitmask:       1 << 2,
		}},
	})
	rendered := string(metrics.Render())
	// The monotonic families are typed counter, the point-in-time families
	// gauge, and every family carries the shared GPU label set.
	for _, line := range []string{
		"# TYPE onprem_ai_gpu_ecc_corrected_volatile_errors_total counter",
		"# TYPE onprem_ai_gpu_row_remapping_corrected_rows_total counter",
		"# TYPE onprem_ai_gpu_energy_consumed_millijoules_total counter",
		"# TYPE onprem_ai_gpu_sm_clock_megahertz gauge",
		"# TYPE onprem_ai_gpu_throttle_reasons_bitmask gauge",
	} {
		if !strings.Contains(rendered, line) {
			t.Fatalf("the exposition is missing %q:\n%s", line, rendered)
		}
	}
	for _, line := range []string{
		`onprem_ai_gpu_ecc_corrected_volatile_errors_total{gpu_uuid="GPU-a",inference_node_id="node-1",model_name="NVIDIA H100",pci_bus_id="",vendor="nvidia"} 4`,
		`onprem_ai_gpu_row_remapping_failure{gpu_uuid="GPU-a",inference_node_id="node-1",model_name="NVIDIA H100",pci_bus_id="",vendor="nvidia"} 1`,
		`onprem_ai_gpu_sm_clock_megahertz{gpu_uuid="GPU-a",inference_node_id="node-1",model_name="NVIDIA H100",pci_bus_id="",vendor="nvidia"} 1965`,
		`onprem_ai_gpu_throttle_reasons_bitmask{gpu_uuid="GPU-a",inference_node_id="node-1",model_name="NVIDIA H100",pci_bus_id="",vendor="nvidia"} 4`,
	} {
		if !strings.Contains(rendered, line) {
			t.Fatalf("the exposition is missing the sample %q:\n%s", line, rendered)
		}
	}
	// A false flag renders 0, the point-in-time value.
	if !strings.Contains(rendered, `onprem_ai_gpu_row_remapping_pending{gpu_uuid="GPU-a"`) {
		t.Fatalf("the exposition is missing the pending family:\n%s", rendered)
	}
}

// TestRenderEmitsTheLiveNvlinkSeries pins the two live NVLink families: a GPU
// that reports them gets a sample, the fabric as labels with the value 1, and
// a GPU without NVLink gets none, never a zero that reads as links down.
func TestRenderEmitsTheLiveNvlinkSeries(t *testing.T) {
	active, state, health := uint32(17), "completed", "limited-capacity"
	metrics := NewMetrics("node-1")
	metrics.Update(&platformv1.NodeTelemetry{
		GpuDevices: []*platformv1.GpuTelemetry{
			{
				GpuUuid: "GPU-a", Vendor: "nvidia", ModelName: "NVIDIA H200",
				NvlinkActiveLinkCount: &active, NvlinkFabricState: &state, NvlinkFabricHealth: &health,
			},
			{GpuUuid: "GPU-b", Vendor: "nvidia", ModelName: "NVIDIA RTX PRO 6000 Blackwell"},
		},
	})
	rendered := string(metrics.Render())
	for _, line := range []string{
		"# TYPE onprem_ai_gpu_nvlink_active_links gauge",
		"# TYPE onprem_ai_gpu_nvlink_fabric_state gauge",
		`onprem_ai_gpu_nvlink_active_links{gpu_uuid="GPU-a",inference_node_id="node-1",model_name="NVIDIA H200",pci_bus_id="",vendor="nvidia"} 17`,
		`onprem_ai_gpu_nvlink_fabric_state{gpu_uuid="GPU-a",inference_node_id="node-1",model_name="NVIDIA H200",pci_bus_id="",vendor="nvidia",state="completed",health="limited-capacity"} 1`,
	} {
		if !strings.Contains(rendered, line) {
			t.Fatalf("the exposition is missing %q:\n%s", line, rendered)
		}
	}
	for _, family := range []string{"onprem_ai_gpu_nvlink_active_links{", "onprem_ai_gpu_nvlink_fabric_state{"} {
		if strings.Contains(rendered, family+`gpu_uuid="GPU-b"`) {
			t.Fatalf("a GPU without NVLink has a %s sample:\n%s", family, rendered)
		}
	}
}

// fakeDCGMHealthSeam is the renderer's DCGM health seam over snapshots the
// test hands it, the way the composition root hands the manager's getter:
// no exporter is started, which is exactly why the seam exists.
type fakeDCGMHealthSeam struct {
	snapshot dcgm.HealthSnapshot
}

func (s *fakeDCGMHealthSeam) source() dcgmHealthSnapshotSource {
	return func() dcgm.HealthSnapshot { return s.snapshot }
}

// dcgmHealthTestValues is the two-GPU scenario the DCGM series tests render:
// the first card (an RTX PRO 6000, no NVLink) stated the XID, PCIe replay,
// and memory temperature families; the second (an H100, an NVLink card)
// stated the PCIe replay, all four NVLink error counters (the data CRC
// count at zero, a value the exporter actually stated), and its own memory
// temperature — the exporter omits families a card does not expose, so the
// first card is absent from the NVLink families. The slice is deliberately
// unsorted so the tests also pin the renderer's sorting.
func dcgmHealthTestValues() []dcgm.GPUHealthSample {
	xid := float64(79)
	replayFirst := float64(3)
	replaySecond := float64(11)
	flit := float64(2)
	data := float64(0)
	replays := float64(7)
	recoveries := float64(1)
	tempFirst := float64(78)
	tempSecond := float64(66)
	pcieTransmit := float64(1500000)
	pcieReceive := float64(2500000)
	nvlink := float64(204800000)
	return []dcgm.GPUHealthSample{
		{GPUUUID: "GPU-second", ModelName: "NVIDIA H100", PCIeReplayCounter: &replaySecond,
			NvlinkCRCFlitErrors: &flit, NvlinkCRCDataErrors: &data,
			NvlinkReplayErrors: &replays, NvlinkRecoveryErrors: &recoveries,
			MemoryTempCelsius: &tempSecond, PCIeTransmitBytesPerSecond: &pcieTransmit,
			PCIeReceiveBytesPerSecond: &pcieReceive, NvlinkBytesPerSecond: &nvlink},
		{GPUUUID: "GPU-first", ModelName: "NVIDIA RTX PRO 6000", XIDErrorCode: &xid,
			PCIeReplayCounter: &replayFirst, MemoryTempCelsius: &tempFirst},
	}
}

// newDCGMHealthMetrics builds the renderer with the whole-GPU telemetry
// beside the DCGM health seam, so the exposition carries both halves — the
// node's own NVML-read series and the exporter's series for the same card.
func newDCGMHealthMetrics(seam *fakeDCGMHealthSeam) *Metrics {
	metrics := NewMetrics("00000000-0000-4000-8000-0000000000f1")
	metrics.Update(&platformv1.NodeTelemetry{
		Host: &platformv1.HostTelemetry{
			CpuUtilizationPercent: 12.5,
			MemoryTotalBytes:      1000,
			MemoryUsedBytes:       250,
		},
		GpuDevices: []*platformv1.GpuTelemetry{{
			GpuUuid:        "GPU-first",
			PciBusId:       "00000000:01:00.0",
			Vendor:         "nvidia",
			ModelName:      "NVIDIA RTX PRO 6000",
			VramTotalBytes: 1024,
			VramUsedBytes:  8192,
		}},
	})
	if seam != nil {
		metrics.SetDCGMHealthSnapshot(seam.source())
	}
	return metrics
}

// TestMetricsRenderDCGMHealthSeriesWithExactLabelsAndValues pins the exact
// series the exposition gains from the DCGM seam: reachability 1 for both
// cards the scrape carried, the XID error code only on the card whose
// exposition stated it (the other card is absent from that family — absent,
// never zero), the PCIe replay counter on both typed counter, the four
// NVLink error counters only on the NVLink card (the no-NVLink card is
// absent from them by design, and a stated zero renders as the 0 it is),
// the memory temperature on both typed gauge, every family on the
// three-label GPU set (DCGM's samples carry no PCI bus id and no vendor),
// and the whole-GPU series with their own five-label set still beside them.
func TestMetricsRenderDCGMHealthSeriesWithExactLabelsAndValues(t *testing.T) {
	seam := &fakeDCGMHealthSeam{snapshot: dcgm.HealthSnapshot{
		ScrapeSucceeded: true,
		Samples:         dcgmHealthTestValues(),
	}}
	rendered := string(newDCGMHealthMetrics(seam).Render())
	firstLabels := `gpu_uuid="GPU-first",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA RTX PRO 6000"`
	secondLabels := `gpu_uuid="GPU-second",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA H100"`
	for _, expected := range []string{
		"# HELP onprem_ai_gpu_dcgm_reachable 1 when this node's most recent DCGM health scrape succeeded and carried the GPU, 0 when that scrape failed. The family is absent (never 0) on nodes that do not collect DCGM by design: no family at all means this node does not run the DCGM exporter.",
		"# TYPE onprem_ai_gpu_dcgm_reachable gauge",
		`onprem_ai_gpu_dcgm_reachable{` + firstLabels + `} 1`,
		`onprem_ai_gpu_dcgm_reachable{` + secondLabels + `} 1`,
		"# HELP onprem_ai_gpu_xid_error_code The GPU's last DCGM XID error code (DCGM_FI_DEV_XID_ERRORS). A GPU whose DCGM exposition did not carry the family is absent from this one; absent never means 0.",
		"# TYPE onprem_ai_gpu_xid_error_code gauge",
		`onprem_ai_gpu_xid_error_code{` + firstLabels + `} 79`,
		"# HELP onprem_ai_gpu_pcie_replay_total The GPU's cumulative DCGM PCIe replay counter (DCGM_FI_DEV_PCIE_REPLAY_COUNTER). A GPU whose DCGM exposition did not carry the family is absent from this one; absent never means 0.",
		"# TYPE onprem_ai_gpu_pcie_replay_total counter",
		`onprem_ai_gpu_pcie_replay_total{` + firstLabels + `} 3`,
		`onprem_ai_gpu_pcie_replay_total{` + secondLabels + `} 11`,
		"# HELP onprem_ai_gpu_nvlink_crc_flit_errors_total The GPU's cumulative NVLink flow-control CRC error count (DCGM_FI_DEV_NVLINK_CRC_FLIT_ERROR_COUNT_TOTAL). This family exists only on cards with NVLink; a card without it is absent by design, and a card whose DCGM exposition did not carry the family is absent the same way: absent never means 0, so no rule can false-fire on a card without NVLink.",
		"# TYPE onprem_ai_gpu_nvlink_crc_flit_errors_total counter",
		`onprem_ai_gpu_nvlink_crc_flit_errors_total{` + secondLabels + `} 2`,
		"# HELP onprem_ai_gpu_nvlink_crc_data_errors_total The GPU's cumulative NVLink data CRC error count (DCGM_FI_DEV_NVLINK_CRC_DATA_ERROR_COUNT_TOTAL). This family exists only on cards with NVLink; a card without it is absent by design, and a card whose DCGM exposition did not carry the family is absent the same way: absent never means 0, so no rule can false-fire on a card without NVLink.",
		"# TYPE onprem_ai_gpu_nvlink_crc_data_errors_total counter",
		`onprem_ai_gpu_nvlink_crc_data_errors_total{` + secondLabels + `} 0`,
		"# HELP onprem_ai_gpu_nvlink_replay_errors_total The GPU's cumulative NVLink replay count (DCGM_FI_DEV_NVLINK_REPLAY_ERROR_COUNT_TOTAL). This family exists only on cards with NVLink; a card without it is absent by design, and a card whose DCGM exposition did not carry the family is absent the same way: absent never means 0, so no rule can false-fire on a card without NVLink.",
		"# TYPE onprem_ai_gpu_nvlink_replay_errors_total counter",
		`onprem_ai_gpu_nvlink_replay_errors_total{` + secondLabels + `} 7`,
		"# HELP onprem_ai_gpu_nvlink_recovery_errors_total The GPU's cumulative NVLink recovery count (DCGM_FI_DEV_NVLINK_RECOVERY_ERROR_COUNT_TOTAL). This family exists only on cards with NVLink; a card without it is absent by design, and a card whose DCGM exposition did not carry the family is absent the same way: absent never means 0, so no rule can false-fire on a card without NVLink.",
		"# TYPE onprem_ai_gpu_nvlink_recovery_errors_total counter",
		`onprem_ai_gpu_nvlink_recovery_errors_total{` + secondLabels + `} 1`,
		"# HELP onprem_ai_gpu_memory_temperature_celsius The GPU's memory temperature in degrees Celsius (DCGM_FI_DEV_MEMORY_TEMP). A GPU whose DCGM exposition did not carry the family is absent from this one; absent never means 0.",
		"# TYPE onprem_ai_gpu_memory_temperature_celsius gauge",
		`onprem_ai_gpu_memory_temperature_celsius{` + firstLabels + `} 78`,
		`onprem_ai_gpu_memory_temperature_celsius{` + secondLabels + `} 66`,
		"# TYPE onprem_ai_gpu_pcie_transmit_bytes_per_second gauge",
		`onprem_ai_gpu_pcie_transmit_bytes_per_second{` + secondLabels + `} 1.5e+06`,
		`onprem_ai_gpu_pcie_receive_bytes_per_second{` + secondLabels + `} 2.5e+06`,
		`onprem_ai_gpu_nvlink_bytes_per_second{` + secondLabels + `} 2.048e+08`,
		// The whole-GPU series keep their own five-label set beside the
		// DCGM families' three-label one.
		`onprem_ai_gpu_vram_used_bytes{gpu_uuid="GPU-first",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA RTX PRO 6000",pci_bus_id="00000000:01:00.0",vendor="nvidia"} 8192`,
	} {
		if !strings.Contains(rendered, expected) {
			t.Fatalf("the exposition is missing %q;\nrendered:\n%s", expected, rendered)
		}
	}
	// The card whose exposition did not state the XID family is absent from
	// it — never a zero sample.
	if strings.Contains(rendered, `onprem_ai_gpu_xid_error_code{gpu_uuid="GPU-second"`) {
		t.Fatalf("a card whose exposition did not state the XID family must be absent from it;\nrendered:\n%s", rendered)
	}
	// The card without NVLink is absent from every NVLink family — never a
	// zero sample, which is what keeps a fleet rule from false-firing on it.
	for _, family := range []string{
		metricGPUNvlinkCRCFlitErrors, metricGPUNvlinkCRCDataErrors,
		metricGPUNvlinkReplayErrors, metricGPUNvlinkRecoveryErrors,
	} {
		if strings.Contains(rendered, family+`{gpu_uuid="GPU-first"`) {
			t.Fatalf("a card without NVLink must be absent from the %s family;\nrendered:\n%s", family, rendered)
		}
	}
}

// TestMetricsRenderDCGMReachableIsZeroOnAFailedScrape: the scrape after the
// good one failed, so reachability flips to 0 on every GPU the last good
// scrape carried, while the values themselves stay — the exporter's last
// stated XID code, replay counter, NVLink error counts, and memory
// temperature do not vanish with the scrape.
func TestMetricsRenderDCGMReachableIsZeroOnAFailedScrape(t *testing.T) {
	xid := float64(79)
	replay := float64(3)
	flit := float64(2)
	data := float64(0)
	replays := float64(7)
	recoveries := float64(1)
	temp := float64(78)
	seam := &fakeDCGMHealthSeam{snapshot: dcgm.HealthSnapshot{
		ScrapeSucceeded: false,
		Samples: []dcgm.GPUHealthSample{{
			GPUUUID: "GPU-first", ModelName: "NVIDIA RTX PRO 6000",
			XIDErrorCode: &xid, PCIeReplayCounter: &replay,
			NvlinkCRCFlitErrors: &flit, NvlinkCRCDataErrors: &data,
			NvlinkReplayErrors: &replays, NvlinkRecoveryErrors: &recoveries,
			MemoryTempCelsius: &temp,
		}},
	}}
	rendered := string(newDCGMHealthMetrics(seam).Render())
	labels := `gpu_uuid="GPU-first",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA RTX PRO 6000"`
	for _, expected := range []string{
		`onprem_ai_gpu_dcgm_reachable{` + labels + `} 0`,
		`onprem_ai_gpu_xid_error_code{` + labels + `} 79`,
		`onprem_ai_gpu_pcie_replay_total{` + labels + `} 3`,
		`onprem_ai_gpu_nvlink_crc_flit_errors_total{` + labels + `} 2`,
		`onprem_ai_gpu_nvlink_crc_data_errors_total{` + labels + `} 0`,
		`onprem_ai_gpu_nvlink_replay_errors_total{` + labels + `} 7`,
		`onprem_ai_gpu_nvlink_recovery_errors_total{` + labels + `} 1`,
		`onprem_ai_gpu_memory_temperature_celsius{` + labels + `} 78`,
	} {
		if !strings.Contains(rendered, expected) {
			t.Fatalf("the failed-scrape exposition is missing %q;\nrendered:\n%s", expected, rendered)
		}
	}
}

// TestMetricsRenderEmitsNoDCGMFamiliesWithoutTheSource: a node whose DCGM
// manager was never wired — the detection never started the exporter there —
// carries none of the DCGM families at all, not even their help lines:
// absence is the "not collected on this node by design" signal, never a
// zero that would read as a failed scrape.
func TestMetricsRenderEmitsNoDCGMFamiliesWithoutTheSource(t *testing.T) {
	rendered := string(newDCGMHealthMetrics(nil).Render())
	for _, family := range []string{
		metricGPUDCGMReachable, metricGPUXIDErrorCode, metricGPUPCIeReplayTotal,
		metricGPUNvlinkCRCFlitErrors, metricGPUNvlinkCRCDataErrors,
		metricGPUNvlinkReplayErrors, metricGPUNvlinkRecoveryErrors,
		metricGPUMemoryTemperature,
	} {
		if strings.Contains(rendered, family) {
			t.Fatalf("an unwired DCGM source emitted the %s family;\nrendered:\n%s", family, rendered)
		}
	}
}

// TestMetricsRenderDCGMHealthSeriesStaySortedAndStableAcrossScrapes: the
// snapshot's slice order never reaches the exposition — the same GPUs in
// the opposite order render byte-identical family lines — and a value move
// changes the numbers without churning the label sets, so the series
// continue in VictoriaMetrics instead of being reborn as new ones.
func TestMetricsRenderDCGMHealthSeriesStaySortedAndStableAcrossScrapes(t *testing.T) {
	seam := &fakeDCGMHealthSeam{snapshot: dcgm.HealthSnapshot{
		ScrapeSucceeded: true,
		Samples:         dcgmHealthTestValues(),
	}}
	metrics := newDCGMHealthMetrics(seam)
	before := dcgmSampleLinesByFamily(t, string(metrics.Render()))

	// The next scrape: the same GPUs, the same values, the opposite order.
	reordered := append([]dcgm.GPUHealthSample(nil), dcgmHealthTestValues()...)
	reordered[0], reordered[1] = reordered[1], reordered[0]
	seam.snapshot = dcgm.HealthSnapshot{ScrapeSucceeded: true, Samples: reordered}
	after := dcgmSampleLinesByFamily(t, string(metrics.Render()))
	for family, beforeLines := range before {
		afterLines := after[family]
		if len(beforeLines) != len(afterLines) {
			t.Fatalf("family %s changed its sample count: before %v, after %v", family, beforeLines, afterLines)
		}
		for index, line := range beforeLines {
			if afterLines[index] != line {
				t.Fatalf("family %s moved its lines with the snapshot's order: before %q, after %q",
					family, line, afterLines[index])
			}
		}
	}

	// A value move changes the numbers, never the identities — the NVLink
	// counts and the memory temperatures move with the XID code and the
	// replay counters.
	nextXID := float64(43)
	firstReplay := float64(9)
	secondReplay := float64(17)
	nextFlit := float64(5)
	nextData := float64(0)
	nextReplays := float64(12)
	nextRecoveries := float64(2)
	nextTempFirst := float64(81)
	nextTempSecond := float64(70)
	seam.snapshot = dcgm.HealthSnapshot{ScrapeSucceeded: true, Samples: []dcgm.GPUHealthSample{
		{GPUUUID: "GPU-first", ModelName: "NVIDIA RTX PRO 6000",
			XIDErrorCode: &nextXID, PCIeReplayCounter: &firstReplay, MemoryTempCelsius: &nextTempFirst},
		{GPUUUID: "GPU-second", ModelName: "NVIDIA H100", PCIeReplayCounter: &secondReplay,
			NvlinkCRCFlitErrors: &nextFlit, NvlinkCRCDataErrors: &nextData,
			NvlinkReplayErrors: &nextReplays, NvlinkRecoveryErrors: &nextRecoveries,
			MemoryTempCelsius: &nextTempSecond},
	}}
	moved := dcgmSampleLinesByFamily(t, string(metrics.Render()))
	labelsOf := func(line string) string { return line[:strings.Index(line, "} ")+1] }
	for family, beforeLines := range before {
		for index, line := range beforeLines {
			if labelsOf(moved[family][index]) != labelsOf(line) {
				t.Fatalf("family %s churned its label set on a value move: before %q, after %q",
					family, labelsOf(line), labelsOf(moved[family][index]))
			}
		}
	}
	rendered := string(metrics.Render())
	firstLabels := `gpu_uuid="GPU-first",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA RTX PRO 6000"`
	secondLabels := `gpu_uuid="GPU-second",inference_node_id="00000000-0000-4000-8000-0000000000f1",model_name="NVIDIA H100"`
	for _, expected := range []string{
		`onprem_ai_gpu_xid_error_code{` + firstLabels + `} 43`,
		`onprem_ai_gpu_pcie_replay_total{` + secondLabels + `} 17`,
		`onprem_ai_gpu_nvlink_crc_flit_errors_total{` + secondLabels + `} 5`,
		`onprem_ai_gpu_nvlink_replay_errors_total{` + secondLabels + `} 12`,
		`onprem_ai_gpu_memory_temperature_celsius{` + secondLabels + `} 70`,
	} {
		if !strings.Contains(rendered, expected) {
			t.Fatalf("the moved values are missing from the exposition: %q;\nrendered:\n%s", expected, rendered)
		}
	}
}

// dcgmSampleLinesByFamily extracts each DCGM family's sample lines, in
// exposition order, so a test can compare them across renders.
func dcgmSampleLinesByFamily(t *testing.T, rendered string) map[string][]string {
	t.Helper()
	families := []string{
		metricGPUDCGMReachable, metricGPUXIDErrorCode, metricGPUPCIeReplayTotal,
		metricGPUNvlinkCRCFlitErrors, metricGPUNvlinkCRCDataErrors,
		metricGPUNvlinkReplayErrors, metricGPUNvlinkRecoveryErrors,
		metricGPUMemoryTemperature,
	}
	result := map[string][]string{}
	for _, family := range families {
		for _, line := range strings.Split(rendered, "\n") {
			if strings.HasPrefix(line, family+"{") {
				result[family] = append(result[family], line)
			}
		}
		if len(result[family]) == 0 {
			t.Fatalf("the exposition carries no samples for %s;\nrendered:\n%s", family, rendered)
		}
	}
	return result
}

func TestMetricsRenderInferenceAPITunnelSessionEndsByReason(t *testing.T) {
	metrics := NewMetrics("node-1")
	metrics.SetInferenceAPITunnelSessionEnds(func() map[string]uint64 {
		return map[string]uint64{"unavailable": 3, "gateway_closed": 1}
	})

	rendered := string(metrics.Render())

	for _, want := range []string{
		"# TYPE onprem_ai_inference_node_inference_api_tunnel_sessions_ended_total counter",
		`onprem_ai_inference_node_inference_api_tunnel_sessions_ended_total{inference_node_id="node-1",reason="gateway_closed"} 1`,
		`onprem_ai_inference_node_inference_api_tunnel_sessions_ended_total{inference_node_id="node-1",reason="unavailable"} 3`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("exposition lacks %q:\n%s", want, rendered)
		}
	}
	if strings.Index(rendered, `reason="gateway_closed"`) > strings.Index(rendered, `reason="unavailable"`) {
		t.Fatal("session-end samples are not sorted by reason")
	}
}

func TestMetricsRenderEmitsNoInferenceAPITunnelSessionEndsWithoutTheSource(t *testing.T) {
	if strings.Contains(string(NewMetrics("node-1").Render()), "inference_api_tunnel_sessions_ended_total") {
		t.Fatal("an unwired node exposed the session-end family")
	}
}

func TestMetricsRenderHealthCheckDurationsPerReplicaContainer(t *testing.T) {
	metrics := NewMetrics("node-1")
	metrics.SetHealthCheckDurations(func() []reconciliation.ReplicaHealthCheckDuration {
		return []reconciliation.ReplicaHealthCheckDuration{{
			InferenceServiceID:        "svc-1",
			InferenceServiceReplicaID: "replica-1",
			RoutingModelID:            "qwen3.8-flash-next",
			ContainerName:             "inference",
			Duration:                  1500 * time.Millisecond,
		}}
	})

	rendered := string(metrics.Render())

	want := `onprem_ai_inference_service_replica_health_check_duration_seconds{inference_node_id="node-1",inference_service_id="svc-1",inference_service_replica_id="replica-1",routing_model_id="qwen3.8-flash-next",container_name="inference"} 1.5`
	if !strings.Contains(rendered, want) {
		t.Fatalf("exposition lacks %q:\n%s", want, rendered)
	}
}

// A figure the engine does not state is absent, never a zero.
func TestMetricsRenderEngineFiguresPerReplica(t *testing.T) {
	figure := func(value float64) *float64 { return &value }
	engine := reconciliation.ReplicaEngineAddress{
		InferenceServiceID: "svc-1", InferenceServiceReplicaID: "replica-1", RoutingModelID: "qwen3.8-flash-next",
	}
	other := engine
	other.InferenceServiceReplicaID = "replica-2"
	metrics := NewMetrics("node-1")
	metrics.SetEngineMetrics(func() []enginemetrics.Reading {
		return []enginemetrics.Reading{
			{Engine: engine, Figures: enginemetrics.Figures{
				PromptComputed: figure(1500), PromptCached: figure(12345678),
				KVCacheUtilization: figure(0.25), KVCacheCapacityTokens: figure(9596),
				RequestsRunning: figure(3), RequestsWaiting: figure(0),
				Preemptions: figure(689), DraftTokens: figure(700), AcceptedDraftTokens: figure(400),
			}},
			{Engine: other, Figures: enginemetrics.Figures{Generated: figure(1500)}},
		}
	}, func() []enginemetrics.ReadFailures {
		return []enginemetrics.ReadFailures{{Engine: engine, Total: 0}, {Engine: other, Total: 7}}
	})

	rendered := string(metrics.Render())

	const family = "onprem_ai_inference_service_replica_engine_"
	labels := `inference_node_id="node-1",inference_service_id="svc-1",inference_service_replica_id="replica-1",routing_model_id="qwen3.8-flash-next"`
	otherLabels := strings.Replace(labels, "replica-1", "replica-2", 1)
	for _, want := range []string{
		"# TYPE " + family + "prompt_tokens_total counter\n",
		family + "prompt_tokens_total{" + labels + `,prompt_token_source="computed"} 1500` + "\n",
		family + "prompt_tokens_total{" + labels + `,prompt_token_source="cached"} 1.2345678e+07` + "\n",
		family + "generated_tokens_total{" + otherLabels + "} 1500\n",
		"# TYPE " + family + "kv_cache_utilization gauge\n",
		family + "kv_cache_utilization{" + labels + "} 0.25\n",
		family + "kv_cache_capacity_tokens{" + labels + "} 9596\n",
		family + "requests_running{" + labels + "} 3\n",
		family + "requests_waiting{" + labels + "} 0\n",
		"# TYPE " + family + "preemptions_total counter\n",
		family + "preemptions_total{" + labels + "} 689\n",
		family + "draft_tokens_total{" + labels + "} 700\n",
		family + "accepted_draft_tokens_total{" + labels + "} 400\n",
		"# TYPE " + family + "metrics_read_failures_total counter\n",
		family + "metrics_read_failures_total{" + labels + "} 0\n",
		family + "metrics_read_failures_total{" + otherLabels + "} 7\n",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("exposition lacks %q:\n%s", want, rendered)
		}
	}
	if count := strings.Count(rendered, otherLabels); count != 2 {
		t.Fatalf("%d samples of the replica whose engine states one figure, want that one and its read failures:\n%s", count, rendered)
	}
}

func TestMetricsRenderEventStreamStatesPerStream(t *testing.T) {
	metrics := NewMetrics("node-1")
	metrics.SetEventStreamStates(func() ([]EventStreamState, error) {
		return []EventStreamState{
			{PayloadKind: "software-update", Undelivered: 1, OldestUndeliveredAge: 15 * time.Hour, DeliveryFailing: true},
			{PayloadKind: "error-report", Undelivered: 26, OldestUndeliveredAge: 54000 * time.Second, SetAside: 2},
		}, nil
	})

	rendered := string(metrics.Render())

	for _, want := range []string{
		"# TYPE onprem_ai_inference_node_event_stream_oldest_undelivered_age_seconds gauge",
		`onprem_ai_inference_node_event_stream_undelivered_events{inference_node_id="node-1",payload_kind="error-report"} 26`,
		`onprem_ai_inference_node_event_stream_oldest_undelivered_age_seconds{inference_node_id="node-1",payload_kind="software-update"} 54000`,
		`onprem_ai_inference_node_event_stream_set_aside_events{inference_node_id="node-1",payload_kind="error-report"} 2`,
		`onprem_ai_inference_node_event_stream_delivery_failing{inference_node_id="node-1",payload_kind="software-update"} 1`,
		`onprem_ai_inference_node_event_stream_delivery_failing{inference_node_id="node-1",payload_kind="error-report"} 0`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("exposition lacks %q:\n%s", want, rendered)
		}
	}
	if strings.Index(rendered, `payload_kind="error-report"} 26`) > strings.Index(rendered, `payload_kind="software-update"} 1`) {
		t.Fatal("the event stream samples are not sorted by payload kind")
	}
}

// TestMetricsLeaveOutAnEventStreamFamilyThatCouldNotBeRead: a failed read
// is reported with its reason and the families are absent -- never zeros
// that would read as a healthy, drained outbox.
func TestMetricsLeaveOutAnEventStreamFamilyThatCouldNotBeRead(t *testing.T) {
	metrics := NewMetrics("node-1")
	metrics.SetEventStreamStates(func() ([]EventStreamState, error) {
		return nil, errors.New("database is locked")
	})
	var reported error
	metrics.SetRenderFailureReporter(func(err error) { reported = err })

	rendered := string(metrics.Render())

	if strings.Contains(rendered, "event_stream") {
		t.Fatalf("the exposition carries event stream families after a failed read:\n%s", rendered)
	}
	if reported == nil || !strings.Contains(reported.Error(), "database is locked") {
		t.Fatalf("the reported failure = %v, want the complete reason", reported)
	}
}

func TestMetricsRenderLogRecordsAndTheProcessStart(t *testing.T) {
	metrics := NewMetrics("node-1")
	metrics.SetLogRecords(func() map[string]uint64 { return map[string]uint64{"INFO": 12, "WARN": 2} })
	metrics.SetProcessStartedAt(time.Unix(1790380287, 0))

	rendered := string(metrics.Render())

	for _, want := range []string{
		"# TYPE onprem_ai_inference_node_log_records_total counter",
		`onprem_ai_inference_node_log_records_total{inference_node_id="node-1",level="ERROR"} 0`,
		`onprem_ai_inference_node_log_records_total{inference_node_id="node-1",level="INFO"} 12`,
		`onprem_ai_inference_node_process_start_time_seconds{inference_node_id="node-1"} 1790380287`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("exposition lacks %q:\n%s", want, rendered)
		}
	}
}

// TestEverySampleOfTheExpositionNamesItsInferenceNode pins what the control
// plane's "newest sample per family" read selects on: every onprem_ai_*
// sample carries inference_node_id. A family without it is never found for
// its node, however often it is written.
func TestEverySampleOfTheExpositionNamesItsInferenceNode(t *testing.T) {
	seam := &fakeAttributionSeam{snapshot: reconciliation.ReplicaGPUAttribution{
		ProcessShares: attributionTestShares(),
		OtherProcessesMemory: []reconciliation.GPUOtherProcessesMemory{
			{GPUUUID: "GPU-abc", VRAMUsedByOtherProcessesBytes: 1024},
		},
	}}
	rendered := string(newAttributionMetrics(seam).Render())
	samples := 0
	for _, line := range strings.Split(rendered, "\n") {
		if !strings.HasPrefix(line, "onprem_ai_") {
			continue
		}
		samples++
		if !strings.Contains(line, `inference_node_id="00000000-0000-4000-8000-0000000000f1"`) {
			t.Errorf("a sample does not name its inference node: %s", line)
		}
	}
	if samples == 0 {
		t.Fatalf("the exposition rendered no onprem_ai_ samples:\n%s", rendered)
	}
}
