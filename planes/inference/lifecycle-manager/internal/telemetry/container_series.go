package telemetry

import (
	"fmt"
	"strings"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containerstats"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

// The per-filesystem families: how full each local filesystem is, measured
// by the node from the operating system (the same measurement the live
// telemetry carries), never through the container runtime. Labelled by the
// filesystem's device. A filesystem the node could not measure emits nothing:
// absent, never zero.
const (
	metricFilesystemTotal      = "onprem_ai_inference_node_filesystem_total_bytes"
	helpFilesystemTotal        = "Size of one local filesystem of the inference node, in bytes."
	metricFilesystemAvailable  = "onprem_ai_inference_node_filesystem_available_bytes"
	helpFilesystemAvailable    = "Bytes of one local filesystem of the inference node still available to write."
	metricFilesystemUsed       = "onprem_ai_inference_node_filesystem_used_bytes"
	helpFilesystemUsed         = "Bytes used on one local filesystem of the inference node."
	metricFilesystemInodes     = "onprem_ai_inference_node_filesystem_inodes_total"
	helpFilesystemInodes       = "How many files one local filesystem of the inference node can hold; absent when it does not count them."
	metricFilesystemInodesFree = "onprem_ai_inference_node_filesystem_inodes_free"
	helpFilesystemInodesFree   = "How many more files one local filesystem of the inference node can take; absent when it does not count them."
)

// The per-container families, read from the kernel's counters for each
// running replica's container (cgroup v2 and the container's network
// namespace). Counters are cumulative; the metrics store computes rates. A
// counter the kernel does not offer emits nothing for that container.
const (
	metricContainerCPU           = "onprem_ai_inference_service_replica_container_cpu_usage_seconds_total"
	helpContainerCPU             = "CPU time one inference service replica's container has used, in seconds."
	metricContainerCPUThrottled  = "onprem_ai_inference_service_replica_container_cpu_throttled_seconds_total"
	helpContainerCPUThrottled    = "Time one inference service replica's container was held back by its CPU limit, in seconds."
	metricContainerMemoryUsed    = "onprem_ai_inference_service_replica_container_memory_used_bytes"
	helpContainerMemoryUsed      = "Memory one inference service replica's container needs now, in bytes: its total less the page cache and slab the kernel reclaims before it kills anything."
	metricContainerMemoryLimit   = "onprem_ai_inference_service_replica_container_memory_limit_bytes"
	helpContainerMemoryLimit     = "Memory limit of one inference service replica's container, in bytes; absent when none is set."
	metricContainerMemoryHits    = "onprem_ai_inference_service_replica_container_memory_limit_hits_total"
	helpContainerMemoryHits      = "How often one inference service replica's container reached its memory limit."
	metricContainerOOMKills      = "onprem_ai_inference_service_replica_container_oom_kills_total"
	helpContainerOOMKills        = "How often the kernel killed a process of one inference service replica's container for running out of memory."
	metricContainerNetworkRx     = "onprem_ai_inference_service_replica_container_network_receive_bytes_total"
	helpContainerNetworkRx       = "Bytes one inference service replica's container received over its network interfaces."
	metricContainerNetworkTx     = "onprem_ai_inference_service_replica_container_network_transmit_bytes_total"
	helpContainerNetworkTx       = "Bytes one inference service replica's container sent over its network interfaces."
	metricContainerNetworkErrors = "onprem_ai_inference_service_replica_container_network_errors_total"
	helpContainerNetworkErrors   = "Receive and transmit errors on one inference service replica's container's network interfaces."
	metricContainerNetworkDrops  = "onprem_ai_inference_service_replica_container_network_drops_total"
	helpContainerNetworkDrops    = "Received and sent packets dropped on one inference service replica's container's network interfaces."
	metricContainerDiskRead      = "onprem_ai_inference_service_replica_container_disk_read_bytes_total"
	helpContainerDiskRead        = "Bytes one inference service replica's container read from disk."
	metricContainerDiskWritten   = "onprem_ai_inference_service_replica_container_disk_written_bytes_total"
	helpContainerDiskWritten     = "Bytes one inference service replica's container wrote to disk."
	metricContainerTasks         = "onprem_ai_inference_service_replica_container_tasks"
	helpContainerTasks           = "Processes and threads one inference service replica's container runs now."
)

func writeFilesystemUsage(builder *strings.Builder, usages []*platformv1.FilesystemUsage, inferenceNodeID string) {
	families := []struct {
		name, help string
		value      func(*platformv1.FilesystemUsage) uint64
	}{
		{metricFilesystemTotal, helpFilesystemTotal, (*platformv1.FilesystemUsage).GetTotalBytes},
		{metricFilesystemAvailable, helpFilesystemAvailable, (*platformv1.FilesystemUsage).GetAvailableBytes},
		{metricFilesystemUsed, helpFilesystemUsed, (*platformv1.FilesystemUsage).GetUsedBytes},
	}
	for _, family := range families {
		writeMetricHelp(builder, family.name, family.help, gaugeKind)
		for _, usage := range usages {
			if usage.GetError() != nil {
				continue
			}
			fmt.Fprintf(builder, "%s{inference_node_id=%q,device=%q} %s\n",
				family.name, inferenceNodeID, usage.GetDevice(), formatGaugeValue(float64(family.value(usage))))
		}
	}
	inodeFamilies := []struct {
		name, help string
		value      func(*platformv1.FilesystemUsage) *uint64
	}{
		{metricFilesystemInodes, helpFilesystemInodes, func(u *platformv1.FilesystemUsage) *uint64 { return u.InodesTotal }},
		{metricFilesystemInodesFree, helpFilesystemInodesFree, func(u *platformv1.FilesystemUsage) *uint64 { return u.InodesFree }},
	}
	for _, family := range inodeFamilies {
		writeMetricHelp(builder, family.name, family.help, gaugeKind)
		for _, usage := range usages {
			value := family.value(usage)
			if usage.GetError() != nil || value == nil {
				continue
			}
			fmt.Fprintf(builder, "%s{inference_node_id=%q,device=%q} %s\n",
				family.name, inferenceNodeID, usage.GetDevice(), formatGaugeValue(float64(*value)))
		}
	}
}

type containerSample struct {
	process reconciliation.ReplicaContainerProcess
	sample  containerstats.Sample
}

func writeContainerStats(
	builder *strings.Builder,
	processes []reconciliation.ReplicaContainerProcess,
	read containerStatsReader,
	inferenceNodeID string,
	renderFailures func(error),
) {
	samples := make([]containerSample, 0, len(processes))
	for _, process := range processes {
		sample, err := read(process.ProcessID)
		if err != nil {
			// A container that stopped between the observation and this
			// scrape: its series pause; the reason is logged, never a zero.
			if renderFailures != nil {
				renderFailures(fmt.Errorf("could not read the resource use of container %q of inference service replica %s: %w",
					process.ContainerName, process.InferenceServiceReplicaID, err))
			}
			continue
		}
		samples = append(samples, containerSample{process: process, sample: sample})
	}
	sum := func(a, b *uint64) *float64 {
		if a == nil || b == nil {
			return nil
		}
		total := float64(*a + *b)
		return &total
	}
	asFloat := func(value *uint64) *float64 {
		if value == nil {
			return nil
		}
		converted := float64(*value)
		return &converted
	}
	families := []struct {
		name, help, kind string
		value            func(containerstats.Sample) *float64
	}{
		{metricContainerCPU, helpContainerCPU, gpuCounterKind, func(s containerstats.Sample) *float64 { return s.CPUUsageSeconds }},
		{metricContainerCPUThrottled, helpContainerCPUThrottled, gpuCounterKind, func(s containerstats.Sample) *float64 { return s.CPUThrottledSeconds }},
		{metricContainerMemoryUsed, helpContainerMemoryUsed, gaugeKind, func(s containerstats.Sample) *float64 { return asFloat(s.MemoryUsedBytes) }},
		{metricContainerMemoryLimit, helpContainerMemoryLimit, gaugeKind, func(s containerstats.Sample) *float64 { return asFloat(s.MemoryLimitBytes) }},
		{metricContainerMemoryHits, helpContainerMemoryHits, gpuCounterKind, func(s containerstats.Sample) *float64 { return asFloat(s.MemoryLimitHits) }},
		{metricContainerOOMKills, helpContainerOOMKills, gpuCounterKind, func(s containerstats.Sample) *float64 { return asFloat(s.OOMKills) }},
		{metricContainerNetworkRx, helpContainerNetworkRx, gpuCounterKind, func(s containerstats.Sample) *float64 { return asFloat(s.NetworkReceiveBytes) }},
		{metricContainerNetworkTx, helpContainerNetworkTx, gpuCounterKind, func(s containerstats.Sample) *float64 { return asFloat(s.NetworkTransmitBytes) }},
		{metricContainerNetworkErrors, helpContainerNetworkErrors, gpuCounterKind, func(s containerstats.Sample) *float64 {
			return sum(s.NetworkReceiveErrors, s.NetworkTransmitErrors)
		}},
		{metricContainerNetworkDrops, helpContainerNetworkDrops, gpuCounterKind, func(s containerstats.Sample) *float64 {
			return sum(s.NetworkReceiveDrops, s.NetworkTransmitDrops)
		}},
		{metricContainerDiskRead, helpContainerDiskRead, gpuCounterKind, func(s containerstats.Sample) *float64 { return asFloat(s.DiskReadBytes) }},
		{metricContainerDiskWritten, helpContainerDiskWritten, gpuCounterKind, func(s containerstats.Sample) *float64 { return asFloat(s.DiskWrittenBytes) }},
		{metricContainerTasks, helpContainerTasks, gaugeKind, func(s containerstats.Sample) *float64 { return asFloat(s.Tasks) }},
	}
	for _, family := range families {
		writeMetricHelp(builder, family.name, family.help, family.kind)
		for _, entry := range samples {
			value := family.value(entry.sample)
			if value == nil {
				continue
			}
			fmt.Fprintf(builder,
				"%s{inference_node_id=%q,inference_service_id=%q,inference_service_replica_id=%q,routing_model_id=%q,container_name=%q} %s\n",
				family.name, inferenceNodeID, entry.process.InferenceServiceID, entry.process.InferenceServiceReplicaID,
				entry.process.RoutingModelID, entry.process.ContainerName, formatGaugeValue(*value))
		}
	}
}

// ContainerTelemetry measures every running replica's container for the live
// telemetry message, from the same kernel counters the per-container series
// read. A container whose counters cannot be read (it stopped since the last
// observation) is left out of this sample; the next one carries it again.
func ContainerTelemetry(
	processes []reconciliation.ReplicaContainerProcess,
	read func(processID int) (containerstats.Sample, error),
) []*platformv1.ContainerTelemetry {
	containers := make([]*platformv1.ContainerTelemetry, 0, len(processes))
	for _, process := range processes {
		sample, err := read(process.ProcessID)
		if err != nil {
			continue
		}
		containers = append(containers, &platformv1.ContainerTelemetry{
			InferenceServiceReplicaId: process.InferenceServiceReplicaID,
			ContainerName:             process.ContainerName,
			CpuUsageSeconds:           sample.CPUUsageSeconds,
			MemoryUsedBytes:           sample.MemoryUsedBytes,
			MemoryLimitBytes:          sample.MemoryLimitBytes,
			NetworkReceiveBytes:       sample.NetworkReceiveBytes,
			NetworkTransmitBytes:      sample.NetworkTransmitBytes,
			DiskReadBytes:             sample.DiskReadBytes,
			DiskWrittenBytes:          sample.DiskWrittenBytes,
			Tasks:                     sample.Tasks,
		})
	}
	return containers
}
