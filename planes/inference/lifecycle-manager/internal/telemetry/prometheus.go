// Package telemetry collects and publishes the inference node's telemetry:
// the Prometheus exposition (its metric names, labels, and help strings are
// contract vocabulary that vmagent scrapes into VictoriaMetrics, frozen and
// pinned by tests), host telemetry from the operating system, and the
// lifecycle-manager-owned vmagent supervision.
package telemetry

import (
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containerstats"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/dcgm"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/enginemetrics"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

// The core metric names, labels, and help strings: contract vocabulary that
// vmagent scrapes into VictoriaMetrics, frozen and pinned by tests.
const (
	metricHostCPUUtilization = "onprem_ai_inference_node_cpu_utilization_percent"
	metricHostMemoryTotal    = "onprem_ai_inference_node_memory_total_bytes"
	metricHostMemoryUsed     = "onprem_ai_inference_node_memory_used_bytes"
	metricGPUVRAMTotal       = "onprem_ai_gpu_vram_total_bytes"
	metricGPUVRAMUsed        = "onprem_ai_gpu_vram_used_bytes"
	metricGPUUtilization     = "onprem_ai_gpu_utilization_percent"
	metricGPUTemperature     = "onprem_ai_gpu_temperature_celsius"
	metricGPUPower           = "onprem_ai_gpu_power_usage_watts"

	helpHostCPUUtilization = "Current inference-node CPU utilization percentage."
	helpHostMemoryTotal    = "Total inference-node memory in bytes."
	helpHostMemoryUsed     = "Current inference-node memory used in bytes."
	helpGPUVRAMTotal       = "Total GPU VRAM in bytes."
	helpGPUVRAMUsed        = "Current GPU VRAM used in bytes."
	helpGPUUtilization     = "Current GPU utilization percentage."
	helpGPUTemperature     = "Current GPU temperature in degrees Celsius."
	helpGPUPower           = "Current GPU power usage in watts."
)

// The per-replica GPU attribution series: each replica's own attributed
// share of each card it holds, labeled by the process the share is
// attributed through, beside the per-card residual — the memory other
// processes hold. The names follow the exposition's own onprem_ai_
// convention; vmagent's existing scrape and remote-write carry them into
// VictoriaMetrics with no pipeline change.
const (
	metricReplicaGPUVRAMUsed        = "onprem_ai_inference_service_replica_gpu_vram_used_bytes"
	metricReplicaGPUSM              = "onprem_ai_inference_service_replica_gpu_sm_utilization_percent"
	metricReplicaGPUMemoryBandwidth = "onprem_ai_inference_service_replica_gpu_memory_bandwidth_utilization_percent"
	metricReplicaGPUEncoder         = "onprem_ai_inference_service_replica_gpu_encoder_utilization_percent"
	metricReplicaGPUDecoder         = "onprem_ai_inference_service_replica_gpu_decoder_utilization_percent"
	metricGPUOtherProcesses         = "onprem_ai_gpu_vram_used_other_bytes"

	helpReplicaGPUVRAMUsed        = "GPU VRAM attributed to one inference service replica's own process, in bytes."
	helpReplicaGPUSM              = "GPU SM utilization attributed to one inference service replica's own process, in percent."
	helpReplicaGPUMemoryBandwidth = "GPU memory-bandwidth utilization attributed to one inference service replica's own process, in percent."
	helpReplicaGPUEncoder         = "GPU encoder utilization attributed to one inference service replica's own process, in percent."
	helpReplicaGPUDecoder         = "GPU decoder utilization attributed to one inference service replica's own process, in percent."
	helpGPUOtherProcesses         = "GPU VRAM used by processes other than this node's inference service replicas, in bytes."
)

// The GPU health-counter series (the per-card telemetry of
// docs/architecture/hardware-detection.md): the ECC error counters, the row remapper's
// state, the cumulative energy, the clocks, and the raw throttle-reason
// bitmask — labeled with the same GPU label set the core series carry, so
// vmagent's existing scrape and remote-write pipeline needs no change. The
// monotonic families are typed counter; the point-in-time families gauge.
// Unsampled counters read as zero here exactly as they do on the wire —
// a known, deliberately carried limitation (docs/architecture/
// gpu-observability.md, "Known limitations": a card that does not expose a
// counter and a card at zero are the same sample on this path).
const (
	metricGPUEccCorrectedVolatile   = "onprem_ai_gpu_ecc_corrected_volatile_errors_total"
	metricGPUEccUncorrectedVolatile = "onprem_ai_gpu_ecc_uncorrected_volatile_errors_total"
	metricGPUEccCorrectedAggregate  = "onprem_ai_gpu_ecc_corrected_aggregate_errors_total"
	metricGPUEccUncorrectedAggregat = "onprem_ai_gpu_ecc_uncorrected_aggregate_errors_total"
	metricGPURowRemapCorrected      = "onprem_ai_gpu_row_remapping_corrected_rows_total"
	metricGPURowRemapUncorrectable  = "onprem_ai_gpu_row_remapping_uncorrectable_rows_total"
	metricGPUEnergy                 = "onprem_ai_gpu_energy_consumed_millijoules_total"
	metricGPURowRemapPending        = "onprem_ai_gpu_row_remapping_pending"
	metricGPURowRemapFailure        = "onprem_ai_gpu_row_remapping_failure"
	metricGPUSMClock                = "onprem_ai_gpu_sm_clock_megahertz"
	metricGPUMemoryClock            = "onprem_ai_gpu_memory_clock_megahertz"
	metricGPUThrottleReasons        = "onprem_ai_gpu_throttle_reasons_bitmask"

	helpGPUEccCorrectedVolatile   = "Correctable ECC memory errors on the GPU since the driver loaded, at device memory."
	helpGPUEccUncorrectedVolatile = "Uncorrectable ECC memory errors on the GPU since the driver loaded, at device memory."
	helpGPUEccCorrectedAggregate  = "Correctable ECC memory errors on the GPU accumulated across driver loads, at device memory."
	helpGPUEccUncorrectedAggregat = "Uncorrectable ECC memory errors on the GPU accumulated across driver loads, at device memory."
	helpGPURowRemapCorrected      = "GPU memory rows remapped after correctable errors (the row remapper's cumulative count)."
	helpGPURowRemapUncorrectable  = "GPU memory rows remapped after uncorrectable errors (the row remapper's cumulative count)."
	helpGPUEnergy                 = "Cumulative energy the GPU has consumed, in millijoules."
	helpGPURowRemapPending        = "1 when a GPU memory row remap is pending (the bank has not been rewritten yet), else 0."
	helpGPURowRemapFailure        = "1 when the GPU's row remapper failed (no spare rows left; the card must be serviced), else 0."
	helpGPUSMClock                = "Current GPU SM clock in megahertz."
	helpGPUMemoryClock            = "Current GPU memory clock in megahertz."
	helpGPUThrottleReasons        = "The GPU's raw NVML throttle-reason bitmask; the node's report renders the reason names."
)

// The DCGM health series (the node-managed DCGM exporter's own values): the
// exporter's reachability, its XID error codes, its PCIe replay counters,
// its four NVLink error counters, and its memory temperature, beside the
// events the same values already derive — the same loopback exposition
// vmagent already scrapes, so fleet alert rules in the control plane's
// central VictoriaMetrics evaluate them with no pipeline change (the
// gpu-health alert rules page on the NVLink counters and the memory
// temperature). DCGM's samples carry the UUID and the model name but no PCI
// bus id and no vendor, so these families carry the GPU label set without
// those two labels rather than wearing labels that are always empty. And
// absence stays vocabulary on this path: the exporter is conditional by
// design (never started where the detection chain did not pass), so a node
// whose exposition carries none of these families is a node that does not
// collect DCGM by design, and a GPU absent from one family is a GPU whose
// exporter did not state that family — absent never means zero here, the
// way the exporter's own exposition behaves. The NVLink families are that
// rule's sharp edge: they exist only on cards with NVLink, so a card
// without it is absent from them by design and no rule can false-fire on
// it.
const (
	metricGPUDCGMReachable        = "onprem_ai_gpu_dcgm_reachable"
	metricGPUXIDErrorCode         = "onprem_ai_gpu_xid_error_code"
	metricGPUPCIeReplayTotal      = "onprem_ai_gpu_pcie_replay_total"
	metricGPUNvlinkCRCFlitErrors  = "onprem_ai_gpu_nvlink_crc_flit_errors_total"
	metricGPUNvlinkCRCDataErrors  = "onprem_ai_gpu_nvlink_crc_data_errors_total"
	metricGPUNvlinkReplayErrors   = "onprem_ai_gpu_nvlink_replay_errors_total"
	metricGPUNvlinkRecoveryErrors = "onprem_ai_gpu_nvlink_recovery_errors_total"
	metricGPUMemoryTemperature    = "onprem_ai_gpu_memory_temperature_celsius"
	metricGPUPCIeTransmitRate     = "onprem_ai_gpu_pcie_transmit_bytes_per_second"
	metricGPUPCIeReceiveRate      = "onprem_ai_gpu_pcie_receive_bytes_per_second"
	metricGPUNvlinkRate           = "onprem_ai_gpu_nvlink_bytes_per_second"

	helpGPUDCGMReachable        = "1 when this node's most recent DCGM health scrape succeeded and carried the GPU, 0 when that scrape failed. The family is absent (never 0) on nodes that do not collect DCGM by design: no family at all means this node does not run the DCGM exporter."
	helpGPUXIDErrorCode         = "The GPU's last DCGM XID error code (DCGM_FI_DEV_XID_ERRORS). A GPU whose DCGM exposition did not carry the family is absent from this one; absent never means 0."
	helpGPUPCIeReplayTotal      = "The GPU's cumulative DCGM PCIe replay counter (DCGM_FI_DEV_PCIE_REPLAY_COUNTER). A GPU whose DCGM exposition did not carry the family is absent from this one; absent never means 0."
	helpGPUNvlinkCRCFlitErrors  = "The GPU's cumulative NVLink flow-control CRC error count (DCGM_FI_DEV_NVLINK_CRC_FLIT_ERROR_COUNT_TOTAL). This family exists only on cards with NVLink; a card without it is absent by design, and a card whose DCGM exposition did not carry the family is absent the same way: absent never means 0, so no rule can false-fire on a card without NVLink."
	helpGPUNvlinkCRCDataErrors  = "The GPU's cumulative NVLink data CRC error count (DCGM_FI_DEV_NVLINK_CRC_DATA_ERROR_COUNT_TOTAL). This family exists only on cards with NVLink; a card without it is absent by design, and a card whose DCGM exposition did not carry the family is absent the same way: absent never means 0, so no rule can false-fire on a card without NVLink."
	helpGPUNvlinkReplayErrors   = "The GPU's cumulative NVLink replay count (DCGM_FI_DEV_NVLINK_REPLAY_ERROR_COUNT_TOTAL). This family exists only on cards with NVLink; a card without it is absent by design, and a card whose DCGM exposition did not carry the family is absent the same way: absent never means 0, so no rule can false-fire on a card without NVLink."
	helpGPUNvlinkRecoveryErrors = "The GPU's cumulative NVLink recovery count (DCGM_FI_DEV_NVLINK_RECOVERY_ERROR_COUNT_TOTAL). This family exists only on cards with NVLink; a card without it is absent by design, and a card whose DCGM exposition did not carry the family is absent the same way: absent never means 0, so no rule can false-fire on a card without NVLink."
	helpGPUMemoryTemperature    = "The GPU's memory temperature in degrees Celsius (DCGM_FI_DEV_MEMORY_TEMP). A GPU whose DCGM exposition did not carry the family is absent from this one; absent never means 0."
	helpGPUPCIeTransmitRate     = "The data the GPU sends over PCIe, headers included, in bytes per second (DCGM_FI_PROF_PCIE_TX_BYTES). Absent, never 0, where DCGM profiling is not available."
	helpGPUPCIeReceiveRate      = "The data the GPU receives over PCIe, headers included, in bytes per second (DCGM_FI_PROF_PCIE_RX_BYTES). Absent, never 0, where DCGM profiling is not available."
	helpGPUNvlinkRate           = "The data the GPU sends and receives over all its NVLink links together, in bytes per second (DCGM_FI_DEV_NVLINK_BANDWIDTH_TOTAL, converted from DCGM's KiB/s / 1000). Absent on a GPU without NVLink."
)

// gpuCounterKind marks a family as a counter; everything else renders as a
// gauge, the exposition's only two kinds.
const gpuCounterKind = "counter"

// replicaGPUAttributionSource is the seam the exposition reads the
// per-replica GPU attribution through: the replica reconciler's snapshot
// getter (reconciliation.ReplicaReconciler.GetReplicaGPUAttribution), read
// once per exposition so the per-replica series are as current as the
// scrape itself. Unexported like the diagnostics server's metricsSource:
// the composition root hands a function of this shape across the package
// boundary without naming the type.
type replicaGPUAttributionSource func() reconciliation.ReplicaGPUAttribution

// The inference API tunnel's session-end counter: every served session to
// the API gateway that ended, by the reason it ended with. The API gateway
// counts the same ends from its side in its own family of the same name
// (onprem_ai_api_gateway_inference_api_tunnel_sessions_ended_total), and each
// side records its own reason values: this side names the transport's reason
// (a session the edge proxy cut, or an API gateway that stopped answering
// heartbeats, reads "unavailable") the gateway cannot see.
const (
	metricInferenceAPITunnelSessionsEnded = "onprem_ai_inference_node_inference_api_tunnel_sessions_ended_total"
	helpInferenceAPITunnelSessionsEnded   = "Inference API tunnel sessions to the API gateway that ended after serving, by reason: the lowercased gRPC status code the session ended with, or gateway_closed. The API gateway records its own reason values for the same ends."
)

// The running replicas' health check durations: how long the last check of
// each probed container took, in seconds.
const (
	metricReplicaHealthCheckDuration = "onprem_ai_inference_service_replica_health_check_duration_seconds"
	helpReplicaHealthCheckDuration   = "How long the last health check of one running inference service replica's container took, in seconds."
)

// What the running replicas' engines state about themselves. The prompt
// tokens' two sources add up to every prompt token, so the prefix cache hit
// rate is cached / (cached + computed) over any set of replicas.
//
//nolint:gosec // G101 reads "tokens" as credentials; these are metric names and help texts about a language model's tokens
const (
	metricReplicaEnginePromptTokens        = "onprem_ai_inference_service_replica_engine_prompt_tokens_total"
	metricReplicaEngineGeneratedTokens     = "onprem_ai_inference_service_replica_engine_generated_tokens_total"
	metricReplicaEngineKVCacheUtilization  = "onprem_ai_inference_service_replica_engine_kv_cache_utilization"
	metricReplicaEngineKVCacheCapacity     = "onprem_ai_inference_service_replica_engine_kv_cache_capacity_tokens"
	metricReplicaEngineRequestsRunning     = "onprem_ai_inference_service_replica_engine_requests_running"
	metricReplicaEngineRequestsWaiting     = "onprem_ai_inference_service_replica_engine_requests_waiting"
	metricReplicaEnginePreemptions         = "onprem_ai_inference_service_replica_engine_preemptions_total"
	metricReplicaEngineDraftTokens         = "onprem_ai_inference_service_replica_engine_draft_tokens_total"
	metricReplicaEngineAcceptedDraftTokens = "onprem_ai_inference_service_replica_engine_accepted_draft_tokens_total"
	metricReplicaEngineReadFailures        = "onprem_ai_inference_service_replica_engine_metrics_read_failures_total"

	helpReplicaEnginePromptTokens        = "Prompt tokens one inference service replica's engine took in since it started, by where they came from: computed, or cached (answered by the prefix cache). Counts requests whose client gave up too. Absent when the engine does not state it."
	helpReplicaEngineGeneratedTokens     = "Tokens one inference service replica's engine generated since it started, also for requests whose client gave up. Absent when the engine does not state it."
	helpReplicaEngineKVCacheUtilization  = "Share (0..1) of its KV cache one inference service replica's engine uses. Absent when the engine does not state it."
	helpReplicaEngineKVCacheCapacity     = "Tokens the KV cache of one inference service replica's engine holds. Absent when the engine does not state it, for example before it sized its cache."
	helpReplicaEngineRequestsRunning     = "Requests one inference service replica's engine is computing. Absent when the engine does not state it."
	helpReplicaEngineRequestsWaiting     = "Requests in the queue of one inference service replica's engine, not computed yet. Absent when the engine does not state it."
	helpReplicaEnginePreemptions         = "Requests one inference service replica's engine stopped and put back into its queue because its KV cache was full, since it started. Absent when the engine does not state it."
	helpReplicaEngineDraftTokens         = "Tokens the speculative decoding of one inference service replica's engine proposed since it started. Absent when the engine does not state it."
	helpReplicaEngineAcceptedDraftTokens = "Tokens the speculative decoding of one inference service replica's engine proposed and the model accepted, since the engine started. Absent when the engine does not state it."
	helpReplicaEngineReadFailures        = "This inference node's failed reads of the metrics of one inference service replica's engine. The engine's figures are absent until a read succeeds."
)

// The node's event streams: how many events wait for the control plane,
// how long the oldest has waited, how many were set aside as undeliverable,
// and whether delivery is failing right now -- one sample per stream,
// labeled by the stream's payload kind. The age is the signal: a stream
// that is not draining shows it within minutes, however few events wait.
const (
	metricEventStreamUndelivered = "onprem_ai_inference_node_event_stream_undelivered_events"
	metricEventStreamOldestAge   = "onprem_ai_inference_node_event_stream_oldest_undelivered_age_seconds"
	metricEventStreamSetAside    = "onprem_ai_inference_node_event_stream_set_aside_events"
	metricEventStreamFailing     = "onprem_ai_inference_node_event_stream_delivery_failing"

	helpEventStreamUndelivered = "Events this inference node holds that the control plane has not yet acknowledged, per event stream; events set aside as undeliverable are not counted."
	helpEventStreamOldestAge   = "How long the oldest event the control plane has not yet acknowledged has waited, in seconds, per event stream; 0 when none waits."
	helpEventStreamSetAside    = "Events this inference node set aside because they can never be delivered, per event stream; each is kept in the node's database and reported once."
	helpEventStreamFailing     = "1 while this inference node's delivery of the event stream to the control plane keeps failing, else 0."
)

// EventStreamState is one event stream's delivery state as the exposition
// renders it.
type EventStreamState struct {
	PayloadKind          string
	Undelivered          int
	OldestUndeliveredAge time.Duration
	SetAside             int
	DeliveryFailing      bool
}

// eventStreamStatesSource is the seam the exposition reads the event
// streams' states through: the outbox's reader, read once per exposition.
// An error renders none of the families and is returned to the caller's
// log: a missing sample never reads as a healthy zero.
type eventStreamStatesSource func() ([]EventStreamState, error)

// The node's own log records and its start: the log counter lets a rule
// page on any error that repeats in a loop, whatever part of the node logs
// it; the start time lets a rule tell a restart loop from a steady run.
const (
	metricLogRecords       = "onprem_ai_inference_node_log_records_total"
	metricProcessStartTime = "onprem_ai_inference_node_process_start_time_seconds"

	helpLogRecords       = "Log records this inference node's service has written since it started, by level."
	helpProcessStartTime = "When this inference node's service process started, in seconds since the Unix epoch."
)

// logRecordsSource is the seam the exposition reads the log counts through.
type logRecordsSource func() map[string]uint64

// containerProcessesSource is the seam the exposition reads the running
// replicas' containers and their processes through: the replica reconciler's
// getter, read once per exposition.
type containerProcessesSource func() []reconciliation.ReplicaContainerProcess

// containerStatsReader reads one container's counters from the kernel by its
// process: containerstats.Reader in production, a fake in tests.
type containerStatsReader func(processID int) (containerstats.Sample, error)

// healthCheckDurationsSource is the seam the exposition reads the running
// replicas' last health check durations through.
type healthCheckDurationsSource func() []reconciliation.ReplicaHealthCheckDuration

// engineReadingsSource is the seam the exposition reads the running replicas'
// engine figures through: the engine metrics reader's last readings, which it
// answers without asking an engine.
type engineReadingsSource func() []enginemetrics.Reading

// engineReadFailuresSource is the same reader's count of failed reads.
type engineReadFailuresSource func() []enginemetrics.ReadFailures

// inferenceAPITunnelSessionEndsSource is the seam the exposition reads the
// inference API tunnel's session-end counts through: the tunnel client's
// getter, read once per exposition.
type inferenceAPITunnelSessionEndsSource func() map[string]uint64

// dcgmHealthSnapshotSource is the seam the exposition reads the DCGM health
// manager's latest values through: the manager's snapshot getter
// (dcgm.Manager.HealthSnapshot), read once per exposition so the DCGM
// series are as current as the scrape itself. Unexported the same way: the
// composition root hands the manager's getter across the package boundary
// without naming the type.
type dcgmHealthSnapshotSource func() dcgm.HealthSnapshot

// Metrics renders the node's Prometheus exposition from NodeTelemetry, with
// the contract metric names, labels, and help strings — frozen and pinned by
// tests.
type Metrics struct {
	inferenceNodeID string

	// replicaGPUAttribution is the per-replica GPU attribution seam: the
	// replica reconciler's snapshot getter, read once per exposition. nil
	// (unwired — tests, a node whose replica reconciler is not attached)
	// emits no per-replica series and no residual series.
	replicaGPUAttribution replicaGPUAttributionSource

	// dcgmHealthSnapshot is the DCGM health seam: the DCGM manager's
	// snapshot getter, read once per exposition. nil (unwired — tests, a
	// node whose detection never started the exporter) emits none of the
	// DCGM families, which is the absent-not-zero contract those families'
	// help text states: their absence says the capability is not collected
	// on this node by design, never a zero that would read as a failed
	// scrape.
	dcgmHealthSnapshot dcgmHealthSnapshotSource

	// inferenceAPITunnelSessionEnds is the inference API tunnel's
	// session-end seam. nil (unwired) emits no family.
	inferenceAPITunnelSessionEnds inferenceAPITunnelSessionEndsSource

	// healthCheckDurations is the replica reconciler's getter. nil
	// (unwired) emits no family.
	healthCheckDurations healthCheckDurationsSource

	// engineReadings and engineReadFailures are the engine metrics reader's
	// getters. nil (unwired) emits no family.
	engineReadings     engineReadingsSource
	engineReadFailures engineReadFailuresSource

	// containerProcesses and readContainerStats are the per-container
	// resource seams. nil (unwired) emits no per-container family.
	containerProcesses containerProcessesSource
	readContainerStats containerStatsReader

	// eventStreamStates is the outbox's reader. nil (unwired) emits no
	// family.
	eventStreamStates eventStreamStatesSource

	// logRecords is the log counter's getter. nil (unwired) emits no
	// family.
	logRecords logRecordsSource

	// processStartedAt is when this process started; the zero time emits
	// no family.
	processStartedAt time.Time

	// renderFailures receives a reason a family could not be read; nil
	// drops it (tests).
	renderFailures func(err error)

	mu   sync.Mutex
	host *platformv1.HostTelemetry
	gpus []*platformv1.GpuTelemetry
}

// NewMetrics creates the exposition for one inference node.
func NewMetrics(inferenceNodeID string) *Metrics {
	return &Metrics{inferenceNodeID: inferenceNodeID}
}

// SetReplicaGPUAttribution attaches the per-replica GPU attribution source
// the exposition reads — the replica reconciler's snapshot getter, which
// runs the same attribution join the replica statuses carry.
func (m *Metrics) SetReplicaGPUAttribution(source replicaGPUAttributionSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.replicaGPUAttribution = source
}

// SetDCGMHealthSnapshot attaches the DCGM health snapshot source the
// exposition reads — the DCGM manager's snapshot getter, which carries the
// latest per-GPU values the exporter stated and the last scrape's outcome.
// The composition root attaches it only where the exporter actually runs;
// everywhere else the seam stays nil and the DCGM families stay absent.
func (m *Metrics) SetDCGMHealthSnapshot(source dcgmHealthSnapshotSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dcgmHealthSnapshot = source
}

// SetInferenceAPITunnelSessionEnds attaches the inference API tunnel's
// session-end counts the exposition reads.
func (m *Metrics) SetInferenceAPITunnelSessionEnds(source inferenceAPITunnelSessionEndsSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inferenceAPITunnelSessionEnds = source
}

// SetContainerProcesses attaches the running replicas' containers and the
// kernel counter reader the per-container series are read through.
func (m *Metrics) SetContainerProcesses(source containerProcessesSource, read containerStatsReader) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.containerProcesses = source
	m.readContainerStats = read
}

// SetHealthCheckDurations attaches the replica reconciler's getter.
func (m *Metrics) SetHealthCheckDurations(source healthCheckDurationsSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.healthCheckDurations = source
}

// SetEngineMetrics attaches the engine metrics reader's getters.
func (m *Metrics) SetEngineMetrics(readings engineReadingsSource, readFailures engineReadFailuresSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.engineReadings = readings
	m.engineReadFailures = readFailures
}

// SetEventStreamStates attaches the outbox's reader the event stream
// families are rendered from.
func (m *Metrics) SetEventStreamStates(source eventStreamStatesSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.eventStreamStates = source
}

// SetLogRecords attaches the log counter's getter.
func (m *Metrics) SetLogRecords(source logRecordsSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logRecords = source
}

// SetProcessStartedAt records when this process started.
func (m *Metrics) SetProcessStartedAt(startedAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.processStartedAt = startedAt
}

// SetRenderFailureReporter attaches where a family that could not be read
// is reported; the family itself is left out of that exposition.
func (m *Metrics) SetRenderFailureReporter(report func(err error)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.renderFailures = report
}

// Update records the latest telemetry sample. GPU gauges are replaced
// wholesale, so a device that disappears stops being reported.
func (m *Metrics) Update(telemetry *platformv1.NodeTelemetry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	host := telemetry.GetHost()
	m.host = host
	m.gpus = append([]*platformv1.GpuTelemetry(nil), telemetry.GetGpuDevices()...)
}

// Render produces the Prometheus text exposition.
func (m *Metrics) Render() []byte {
	m.mu.Lock()
	host := m.host
	gpus := m.gpus
	replicaGPUAttribution := m.replicaGPUAttribution
	dcgmHealthSnapshot := m.dcgmHealthSnapshot
	inferenceAPITunnelSessionEnds := m.inferenceAPITunnelSessionEnds
	healthCheckDurations := m.healthCheckDurations
	engineReadings := m.engineReadings
	engineReadFailures := m.engineReadFailures
	containerProcesses := m.containerProcesses
	readContainerStats := m.readContainerStats
	eventStreamStates := m.eventStreamStates
	logRecords := m.logRecords
	processStartedAt := m.processStartedAt
	renderFailures := m.renderFailures
	m.mu.Unlock()

	var builder strings.Builder
	hostLabels := fmt.Sprintf("inference_node_id=%q", m.inferenceNodeID)
	writeGauge(&builder, metricHostCPUUtilization, helpHostCPUUtilization, hostLabels,
		formatGaugeValue(float64(host.GetCpuUtilizationPercent())))
	writeGauge(&builder, metricHostMemoryTotal, helpHostMemoryTotal, hostLabels,
		formatGaugeValue(float64(host.GetMemoryTotalBytes())))
	writeGauge(&builder, metricHostMemoryUsed, helpHostMemoryUsed, hostLabels,
		formatGaugeValue(float64(host.GetMemoryUsedBytes())))
	writeFilesystemUsage(&builder, host.GetFilesystemUsage(), m.inferenceNodeID)

	gpuGauges := []struct {
		name  string
		help  string
		kind  string
		value func(*platformv1.GpuTelemetry) float64
	}{
		{metricGPUVRAMTotal, helpGPUVRAMTotal, gaugeKind, func(g *platformv1.GpuTelemetry) float64 {
			return float64(g.GetVramTotalBytes())
		}},
		{metricGPUVRAMUsed, helpGPUVRAMUsed, gaugeKind, func(g *platformv1.GpuTelemetry) float64 {
			return float64(g.GetVramUsedBytes())
		}},
		{metricGPUUtilization, helpGPUUtilization, gaugeKind, func(g *platformv1.GpuTelemetry) float64 {
			return g.GetGpuUtilizationPercent()
		}},
		{metricGPUTemperature, helpGPUTemperature, gaugeKind, func(g *platformv1.GpuTelemetry) float64 {
			return g.GetTemperatureCelsius()
		}},
		{metricGPUPower, helpGPUPower, gaugeKind, func(g *platformv1.GpuTelemetry) float64 {
			return g.GetPowerUsageWatts()
		}},
		{metricGPUEccCorrectedVolatile, helpGPUEccCorrectedVolatile, gpuCounterKind, func(g *platformv1.GpuTelemetry) float64 {
			return float64(g.GetEccCorrectedVolatileCount())
		}},
		{metricGPUEccUncorrectedVolatile, helpGPUEccUncorrectedVolatile, gpuCounterKind, func(g *platformv1.GpuTelemetry) float64 {
			return float64(g.GetEccUncorrectedVolatileCount())
		}},
		{metricGPUEccCorrectedAggregate, helpGPUEccCorrectedAggregate, gpuCounterKind, func(g *platformv1.GpuTelemetry) float64 {
			return float64(g.GetEccCorrectedAggregateCount())
		}},
		{metricGPUEccUncorrectedAggregat, helpGPUEccUncorrectedAggregat, gpuCounterKind, func(g *platformv1.GpuTelemetry) float64 {
			return float64(g.GetEccUncorrectedAggregateCount())
		}},
		{metricGPURowRemapCorrected, helpGPURowRemapCorrected, gpuCounterKind, func(g *platformv1.GpuTelemetry) float64 {
			return float64(g.GetRowRemappingCorrectedRows())
		}},
		{metricGPURowRemapUncorrectable, helpGPURowRemapUncorrectable, gpuCounterKind, func(g *platformv1.GpuTelemetry) float64 {
			return float64(g.GetRowRemappingUncorrectableRows())
		}},
		{metricGPUEnergy, helpGPUEnergy, gpuCounterKind, func(g *platformv1.GpuTelemetry) float64 {
			return float64(g.GetTotalEnergyMillijoules())
		}},
		{metricGPURowRemapPending, helpGPURowRemapPending, gaugeKind, func(g *platformv1.GpuTelemetry) float64 {
			return boolGaugeValue(g.GetRowRemappingPending())
		}},
		{metricGPURowRemapFailure, helpGPURowRemapFailure, gaugeKind, func(g *platformv1.GpuTelemetry) float64 {
			return boolGaugeValue(g.GetRowRemappingFailure())
		}},
		{metricGPUSMClock, helpGPUSMClock, gaugeKind, func(g *platformv1.GpuTelemetry) float64 {
			return float64(g.GetSmClockMegahertz())
		}},
		{metricGPUMemoryClock, helpGPUMemoryClock, gaugeKind, func(g *platformv1.GpuTelemetry) float64 {
			return float64(g.GetMemoryClockMegahertz())
		}},
		{metricGPUThrottleReasons, helpGPUThrottleReasons, gaugeKind, func(g *platformv1.GpuTelemetry) float64 {
			return float64(g.GetThrottleReasonsBitmask())
		}},
	}
	for _, gauge := range gpuGauges {
		var samples []string
		for _, gpu := range gpus {
			labels := gpuLabels(m.inferenceNodeID, gpu)
			samples = append(samples, fmt.Sprintf("%s{%s} %s", gauge.name, labels, formatGaugeValue(gauge.value(gpu))))
		}
		if len(samples) == 0 {
			writeMetricHelp(&builder, gauge.name, gauge.help, gauge.kind)
			continue
		}
		sort.Strings(samples)
		writeMetricHelp(&builder, gauge.name, gauge.help, gauge.kind)
		for _, sample := range samples {
			fmt.Fprintln(&builder, sample)
		}
	}

	// The per-replica attribution series and the per-card residual, from
	// one fresh snapshot per exposition. A replica without a resolved
	// attribution is simply absent from the snapshot, so it emits nothing —
	// never zeros that lie.
	attribution := reconciliation.ReplicaGPUAttribution{}
	if replicaGPUAttribution != nil {
		attribution = replicaGPUAttribution()
	}
	writeReplicaGPUGauges(&builder, attribution.ProcessShares, m.inferenceNodeID)
	writeGPUOtherProcessesGauge(&builder, attribution.OtherProcessesMemory, m.inferenceNodeID, gpus)
	writeGPUNvlinkGauges(&builder, m.inferenceNodeID, gpus)

	// The DCGM health families, from one fresh snapshot per exposition the
	// same way. An unwired seam — the detection never started the exporter
	// on this node — emits none of the DCGM families at all: their absence
	// is the "not collected here by design" signal, never a family of zeros
	// that would read as a node whose scrapes all fail.
	if dcgmHealthSnapshot != nil {
		writeDCGMHealthFamilies(&builder, dcgmHealthSnapshot(), m.inferenceNodeID)
	}
	if inferenceAPITunnelSessionEnds != nil {
		writeInferenceAPITunnelSessionEnds(&builder, inferenceAPITunnelSessionEnds(), m.inferenceNodeID)
	}
	if healthCheckDurations != nil {
		writeHealthCheckDurations(&builder, healthCheckDurations(), m.inferenceNodeID)
	}
	if engineReadings != nil {
		writeEngineReadings(&builder, engineReadings(), m.inferenceNodeID)
		writeEngineReadFailures(&builder, engineReadFailures(), m.inferenceNodeID)
	}
	if containerProcesses != nil && readContainerStats != nil {
		writeContainerStats(&builder, containerProcesses(), readContainerStats, m.inferenceNodeID, renderFailures)
	}
	if eventStreamStates != nil {
		states, err := eventStreamStates()
		if err != nil {
			if renderFailures != nil {
				renderFailures(fmt.Errorf("could not read the event stream states for the metrics: %w", err))
			}
		} else {
			writeEventStreamStates(&builder, states, m.inferenceNodeID)
		}
	}
	if logRecords != nil {
		writeLogRecords(&builder, logRecords(), m.inferenceNodeID)
	}
	if !processStartedAt.IsZero() {
		writeGauge(&builder, metricProcessStartTime, helpProcessStartTime,
			fmt.Sprintf("inference_node_id=%q", m.inferenceNodeID),
			strconv.FormatInt(processStartedAt.Unix(), 10))
	}
	return []byte(builder.String())
}

// writeEventStreamStates renders the four event stream families, one sample
// per stream, sorted by payload kind so the exposition is byte-stable.
func writeEventStreamStates(builder *strings.Builder, states []EventStreamState, inferenceNodeID string) {
	sorted := append([]EventStreamState(nil), states...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].PayloadKind < sorted[j].PayloadKind })
	families := []struct {
		name, help string
		value      func(EventStreamState) float64
	}{
		{metricEventStreamUndelivered, helpEventStreamUndelivered, func(s EventStreamState) float64 { return float64(s.Undelivered) }},
		{metricEventStreamOldestAge, helpEventStreamOldestAge, func(s EventStreamState) float64 {
			return float64(s.OldestUndeliveredAge.Round(time.Second) / time.Second)
		}},
		{metricEventStreamSetAside, helpEventStreamSetAside, func(s EventStreamState) float64 { return float64(s.SetAside) }},
		{metricEventStreamFailing, helpEventStreamFailing, func(s EventStreamState) float64 { return boolGaugeValue(s.DeliveryFailing) }},
	}
	for _, family := range families {
		writeMetricHelp(builder, family.name, family.help, gaugeKind)
		for _, state := range sorted {
			fmt.Fprintf(builder, "%s{inference_node_id=%q,payload_kind=%q} %s\n",
				family.name, inferenceNodeID, state.PayloadKind, formatGaugeValue(family.value(state)))
		}
	}
}

// writeLogRecords renders the log counter, one sample per level seen, sorted
// so the exposition is byte-stable. The ERROR sample is always present, so a
// rule over its rate has a series from the node's first scrape.
func writeLogRecords(builder *strings.Builder, counts map[string]uint64, inferenceNodeID string) {
	writeMetricHelp(builder, metricLogRecords, helpLogRecords, gpuCounterKind)
	levels := []string{slog.LevelError.String()}
	for level := range counts {
		if level != slog.LevelError.String() {
			levels = append(levels, level)
		}
	}
	sort.Strings(levels)
	for _, level := range levels {
		fmt.Fprintf(builder, "%s{inference_node_id=%q,level=%q} %d\n",
			metricLogRecords, inferenceNodeID, level, counts[level])
	}
}

// writeHealthCheckDurations renders the health check duration gauge, one
// sample per running replica's probed container, in the getter's order.
func writeHealthCheckDurations(builder *strings.Builder, durations []reconciliation.ReplicaHealthCheckDuration, inferenceNodeID string) {
	writeMetricHelp(builder, metricReplicaHealthCheckDuration, helpReplicaHealthCheckDuration, gaugeKind)
	for _, duration := range durations {
		fmt.Fprintf(builder,
			"%s{inference_node_id=%q,inference_service_id=%q,inference_service_replica_id=%q,routing_model_id=%q,container_name=%q} %s\n",
			metricReplicaHealthCheckDuration, inferenceNodeID, duration.InferenceServiceID,
			duration.InferenceServiceReplicaID, duration.RoutingModelID, duration.ContainerName,
			formatGaugeValue(duration.Duration.Seconds()))
	}
}

// writeEngineReadings renders the engines' figures in the getter's order. A
// figure the engine does not state writes no sample: a zero would read as an
// empty cache, or as one that never answers.
func writeEngineReadings(builder *strings.Builder, readings []enginemetrics.Reading, inferenceNodeID string) {
	writeMetricHelp(builder, metricReplicaEnginePromptTokens, helpReplicaEnginePromptTokens, gpuCounterKind)
	for _, reading := range readings {
		writeEngineSample(builder, metricReplicaEnginePromptTokens, reading.Engine, inferenceNodeID, `,prompt_token_source="computed"`, reading.Figures.PromptComputed)
		writeEngineSample(builder, metricReplicaEnginePromptTokens, reading.Engine, inferenceNodeID, `,prompt_token_source="cached"`, reading.Figures.PromptCached)
	}
	for _, family := range []struct {
		name, help, kind string
		figure           func(enginemetrics.Figures) *float64
	}{
		{metricReplicaEngineGeneratedTokens, helpReplicaEngineGeneratedTokens, gpuCounterKind, func(f enginemetrics.Figures) *float64 { return f.Generated }},
		{metricReplicaEngineKVCacheUtilization, helpReplicaEngineKVCacheUtilization, gaugeKind, func(f enginemetrics.Figures) *float64 { return f.KVCacheUtilization }},
		{metricReplicaEngineKVCacheCapacity, helpReplicaEngineKVCacheCapacity, gaugeKind, func(f enginemetrics.Figures) *float64 { return f.KVCacheCapacityTokens }},
		{metricReplicaEngineRequestsRunning, helpReplicaEngineRequestsRunning, gaugeKind, func(f enginemetrics.Figures) *float64 { return f.RequestsRunning }},
		{metricReplicaEngineRequestsWaiting, helpReplicaEngineRequestsWaiting, gaugeKind, func(f enginemetrics.Figures) *float64 { return f.RequestsWaiting }},
		{metricReplicaEnginePreemptions, helpReplicaEnginePreemptions, gpuCounterKind, func(f enginemetrics.Figures) *float64 { return f.Preemptions }},
		{metricReplicaEngineDraftTokens, helpReplicaEngineDraftTokens, gpuCounterKind, func(f enginemetrics.Figures) *float64 { return f.DraftTokens }},
		{metricReplicaEngineAcceptedDraftTokens, helpReplicaEngineAcceptedDraftTokens, gpuCounterKind, func(f enginemetrics.Figures) *float64 { return f.AcceptedDraftTokens }},
	} {
		writeMetricHelp(builder, family.name, family.help, family.kind)
		for _, reading := range readings {
			writeEngineSample(builder, family.name, reading.Engine, inferenceNodeID, "", family.figure(reading.Figures))
		}
	}
}

// writeEngineReadFailures renders the failed reads, a zero for an engine whose
// reads never failed.
func writeEngineReadFailures(builder *strings.Builder, failures []enginemetrics.ReadFailures, inferenceNodeID string) {
	writeMetricHelp(builder, metricReplicaEngineReadFailures, helpReplicaEngineReadFailures, gpuCounterKind)
	for _, replica := range failures {
		total := float64(replica.Total)
		writeEngineSample(builder, metricReplicaEngineReadFailures, replica.Engine, inferenceNodeID, "", &total)
	}
}

// writeEngineSample renders one replica's sample, none for a nil value.
func writeEngineSample(builder *strings.Builder, name string, engine reconciliation.ReplicaEngineAddress, inferenceNodeID, extraLabels string, value *float64) {
	if value == nil {
		return
	}
	fmt.Fprintf(builder,
		"%s{inference_node_id=%q,inference_service_id=%q,inference_service_replica_id=%q,routing_model_id=%q%s} %s\n",
		name, inferenceNodeID, engine.InferenceServiceID, engine.InferenceServiceReplicaID,
		engine.RoutingModelID, extraLabels, formatGaugeValue(*value))
}

// writeInferenceAPITunnelSessionEnds renders the session-end counter, one
// sample per reason seen, sorted so the exposition is byte-stable. The
// family's help and type are written even before the first end, so an absent
// sample reads as "no end yet" on a node that exposes the family.
func writeInferenceAPITunnelSessionEnds(builder *strings.Builder, ends map[string]uint64, inferenceNodeID string) {
	writeMetricHelp(builder, metricInferenceAPITunnelSessionsEnded, helpInferenceAPITunnelSessionsEnded, gpuCounterKind)
	reasons := make([]string, 0, len(ends))
	for reason := range ends {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	for _, reason := range reasons {
		fmt.Fprintf(builder, "%s{inference_node_id=%q,reason=%q} %d\n",
			metricInferenceAPITunnelSessionsEnded, inferenceNodeID, reason, ends[reason])
	}
}

// writeReplicaGPUGauges renders the per-replica GPU attribution families:
// one sample per (replica, GPU, process) the snapshot carries, the same
// label set for every family so the families correlate by it, sorted so
// the exposition is byte-stable across scrapes.
func writeReplicaGPUGauges(builder *strings.Builder, shares []reconciliation.ReplicaGPUProcessShare, inferenceNodeID string) {
	replicaGauges := []struct {
		name  string
		help  string
		value func(reconciliation.ReplicaGPUProcessShare) float64
	}{
		{metricReplicaGPUVRAMUsed, helpReplicaGPUVRAMUsed, func(share reconciliation.ReplicaGPUProcessShare) float64 {
			return float64(share.UsedMemoryBytes)
		}},
		{metricReplicaGPUSM, helpReplicaGPUSM, func(share reconciliation.ReplicaGPUProcessShare) float64 {
			return share.SMUtilizationPercent
		}},
		{metricReplicaGPUMemoryBandwidth, helpReplicaGPUMemoryBandwidth, func(share reconciliation.ReplicaGPUProcessShare) float64 {
			return share.MemoryBandwidthUtilizationPercent
		}},
		{metricReplicaGPUEncoder, helpReplicaGPUEncoder, func(share reconciliation.ReplicaGPUProcessShare) float64 {
			return share.EncoderUtilizationPercent
		}},
		{metricReplicaGPUDecoder, helpReplicaGPUDecoder, func(share reconciliation.ReplicaGPUProcessShare) float64 {
			return share.DecoderUtilizationPercent
		}},
	}
	for _, gauge := range replicaGauges {
		var samples []string
		for _, share := range shares {
			samples = append(samples, fmt.Sprintf("%s{%s} %s",
				gauge.name, replicaGPULabels(inferenceNodeID, share), formatGaugeValue(gauge.value(share))))
		}
		sort.Strings(samples)
		writeMetricHelp(builder, gauge.name, gauge.help, gaugeKind)
		for _, sample := range samples {
			fmt.Fprintln(builder, sample)
		}
	}
}

// writeGPUOtherProcessesGauge renders the per-card residual: the memory
// other processes hold on each card, one sample per GPU the snapshot
// carried a provable residual for, with the GPU label set every other
// per-GPU family carries. A card this sample's GPU telemetry does not
// describe carries its node and uuid, and its descriptive labels empty,
// which the store reads as absent.
func writeGPUOtherProcessesGauge(builder *strings.Builder, other []reconciliation.GPUOtherProcessesMemory, inferenceNodeID string, gpus []*platformv1.GpuTelemetry) {
	gpusByUUID := make(map[string]*platformv1.GpuTelemetry, len(gpus))
	for _, gpu := range gpus {
		gpusByUUID[gpu.GetGpuUuid()] = gpu
	}
	var samples []string
	for _, card := range other {
		gpu, described := gpusByUUID[card.GPUUUID]
		if !described {
			gpu = &platformv1.GpuTelemetry{GpuUuid: card.GPUUUID}
		}
		samples = append(samples, fmt.Sprintf("%s{%s} %s",
			metricGPUOtherProcesses, gpuLabels(inferenceNodeID, gpu), formatGaugeValue(float64(card.VRAMUsedByOtherProcessesBytes))))
	}
	sort.Strings(samples)
	writeMetricHelp(builder, metricGPUOtherProcesses, helpGPUOtherProcesses, gaugeKind)
	for _, sample := range samples {
		fmt.Fprintln(builder, sample)
	}
}

// The live NVLink series: the links active now, and the NVLink fabric's state
// and health on NVSwitch systems. Both are emitted only for the GPUs that
// report them: a GPU without NVLink, or without a fabric, has no sample,
// never a zero that would read as every link down.
const (
	metricGPUNvlinkActiveLinks = "onprem_ai_gpu_nvlink_active_links"
	metricGPUNvlinkFabric      = "onprem_ai_gpu_nvlink_fabric_state"

	helpGPUNvlinkActiveLinks = "The GPU's NVLink links active now; a drop is a link that went down. Absent on a GPU without NVLink."
	helpGPUNvlinkFabric      = "1 for the GPU's NVLink fabric state (not-started, in-progress, completed) and health (healthy, unhealthy, limited-capacity, or empty) now, on NVSwitch systems. Absent on a GPU without an NVLink fabric."
)

// writeGPUNvlinkGauges renders the two live NVLink families for the GPUs that
// report them; a family with no GPU reporting it writes its help line only.
func writeGPUNvlinkGauges(builder *strings.Builder, inferenceNodeID string, gpus []*platformv1.GpuTelemetry) {
	var links, fabric []string
	for _, gpu := range gpus {
		labels := gpuLabels(inferenceNodeID, gpu)
		if gpu.NvlinkActiveLinkCount != nil {
			links = append(links, fmt.Sprintf("%s{%s} %s",
				metricGPUNvlinkActiveLinks, labels, formatGaugeValue(float64(gpu.GetNvlinkActiveLinkCount()))))
		}
		if gpu.NvlinkFabricState != nil {
			fabric = append(fabric, fmt.Sprintf("%s{%s,state=%q,health=%q} 1",
				metricGPUNvlinkFabric, labels, gpu.GetNvlinkFabricState(), gpu.GetNvlinkFabricHealth()))
		}
	}
	for _, family := range []struct {
		name, help string
		samples    []string
	}{
		{metricGPUNvlinkActiveLinks, helpGPUNvlinkActiveLinks, links},
		{metricGPUNvlinkFabric, helpGPUNvlinkFabric, fabric},
	} {
		sort.Strings(family.samples)
		writeMetricHelp(builder, family.name, family.help, gaugeKind)
		for _, sample := range family.samples {
			fmt.Fprintln(builder, sample)
		}
	}
}

// writeDCGMHealthFamilies renders the DCGM health families from one
// snapshot: reachability for every GPU the last successful scrape carried
// (1 when the most recent scrape succeeded, 0 when it failed), and every
// other family only for the GPUs whose exposition stated it — a family the
// exporter omitted stays absent, never zero. The four NVLink counters and
// the memory temperature follow the same rule, so a card without NVLink is
// simply absent from the NVLink families. Samples are sorted so the
// exposition is byte-stable across scrapes.
func writeDCGMHealthFamilies(builder *strings.Builder, snapshot dcgm.HealthSnapshot, inferenceNodeID string) {
	reachable := boolGaugeValue(snapshot.ScrapeSucceeded)
	dcgmFamilies := []struct {
		name  string
		help  string
		kind  string
		value func(dcgm.GPUHealthSample) (float64, bool)
	}{
		{metricGPUDCGMReachable, helpGPUDCGMReachable, gaugeKind, func(dcgm.GPUHealthSample) (float64, bool) {
			return reachable, true
		}},
		{metricGPUXIDErrorCode, helpGPUXIDErrorCode, gaugeKind, func(sample dcgm.GPUHealthSample) (float64, bool) {
			return statedValue(sample.XIDErrorCode)
		}},
		{metricGPUPCIeReplayTotal, helpGPUPCIeReplayTotal, gpuCounterKind, func(sample dcgm.GPUHealthSample) (float64, bool) {
			return statedValue(sample.PCIeReplayCounter)
		}},
		{metricGPUNvlinkCRCFlitErrors, helpGPUNvlinkCRCFlitErrors, gpuCounterKind, func(sample dcgm.GPUHealthSample) (float64, bool) {
			return statedValue(sample.NvlinkCRCFlitErrors)
		}},
		{metricGPUNvlinkCRCDataErrors, helpGPUNvlinkCRCDataErrors, gpuCounterKind, func(sample dcgm.GPUHealthSample) (float64, bool) {
			return statedValue(sample.NvlinkCRCDataErrors)
		}},
		{metricGPUNvlinkReplayErrors, helpGPUNvlinkReplayErrors, gpuCounterKind, func(sample dcgm.GPUHealthSample) (float64, bool) {
			return statedValue(sample.NvlinkReplayErrors)
		}},
		{metricGPUNvlinkRecoveryErrors, helpGPUNvlinkRecoveryErrors, gpuCounterKind, func(sample dcgm.GPUHealthSample) (float64, bool) {
			return statedValue(sample.NvlinkRecoveryErrors)
		}},
		{metricGPUMemoryTemperature, helpGPUMemoryTemperature, gaugeKind, func(sample dcgm.GPUHealthSample) (float64, bool) {
			return statedValue(sample.MemoryTempCelsius)
		}},
		// The data volume series: for the metrics store only (debugging and
		// benchmarks), never the live telemetry. Read from the scrape's cached
		// snapshot like every family here, so a render never waits on DCGM.
		{metricGPUPCIeTransmitRate, helpGPUPCIeTransmitRate, gaugeKind, func(sample dcgm.GPUHealthSample) (float64, bool) {
			return statedValue(sample.PCIeTransmitBytesPerSecond)
		}},
		{metricGPUPCIeReceiveRate, helpGPUPCIeReceiveRate, gaugeKind, func(sample dcgm.GPUHealthSample) (float64, bool) {
			return statedValue(sample.PCIeReceiveBytesPerSecond)
		}},
		{metricGPUNvlinkRate, helpGPUNvlinkRate, gaugeKind, func(sample dcgm.GPUHealthSample) (float64, bool) {
			return statedValue(sample.NvlinkBytesPerSecond)
		}},
	}
	for _, family := range dcgmFamilies {
		var samples []string
		for _, sample := range snapshot.Samples {
			value, stated := family.value(sample)
			if !stated {
				continue
			}
			samples = append(samples, fmt.Sprintf("%s{%s} %s",
				family.name, dcgmGPULabels(inferenceNodeID, sample), formatGaugeValue(value)))
		}
		sort.Strings(samples)
		writeMetricHelp(builder, family.name, family.help, family.kind)
		for _, sample := range samples {
			fmt.Fprintln(builder, sample)
		}
	}
}

// statedValue reads one of the snapshot's optional family values: the value
// the exporter stated, or false when it stated nothing for that GPU — the
// absent-vs-zero rule the DCGM families follow.
func statedValue(value *float64) (float64, bool) {
	if value == nil {
		return 0, false
	}
	return *value, true
}

// dcgmGPULabels renders the DCGM families' GPU label set, alphabetically by
// label name as the Prometheus text format expects: the shared identity the
// exposition's other GPU families carry, without the PCI bus id and vendor
// labels, because DCGM's samples do not carry them.
func dcgmGPULabels(inferenceNodeID string, sample dcgm.GPUHealthSample) string {
	return fmt.Sprintf("gpu_uuid=%q,inference_node_id=%q,model_name=%q",
		sample.GPUUUID, inferenceNodeID, sample.ModelName)
}

// replicaGPULabels renders the per-replica GPU label set, alphabetically by
// label name as the Prometheus text format expects: the same identity labels
// the per-replica container families carry (inference node, service, replica,
// routing model), the GPU, and the process the share was attributed through.
// The MIG instance ids stay empty until MIG exists: the labels are present
// from day one, so the correlation is free when MIG lands.
func replicaGPULabels(inferenceNodeID string, share reconciliation.ReplicaGPUProcessShare) string {
	return fmt.Sprintf(
		"compute_instance_id=%q,gpu_instance_id=%q,gpu_uuid=%q,inference_node_id=%q,inference_service_id=%q,inference_service_replica_id=%q,process_id=%q,routing_model_id=%q",
		share.ComputeInstanceID, share.GPUInstanceID, share.GPUUUID, inferenceNodeID,
		share.InferenceServiceID, share.InferenceServiceReplicaID, strconv.Itoa(share.ProcessID),
		share.RoutingModelID,
	)
}

// gpuLabels renders the shared GPU label set, alphabetically by label name as
// the Prometheus text format expects.
func gpuLabels(inferenceNodeID string, gpu *platformv1.GpuTelemetry) string {
	return fmt.Sprintf(
		"gpu_uuid=%q,inference_node_id=%q,model_name=%q,pci_bus_id=%q,vendor=%q",
		gpu.GetGpuUuid(), inferenceNodeID, gpu.GetModelName(), gpu.GetPciBusId(), gpu.GetVendor(),
	)
}

// gaugeKind is the exposition's gauge type marker.
const gaugeKind = "gauge"

func writeMetricHelp(builder *strings.Builder, name, help, kind string) {
	fmt.Fprintf(builder, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

func writeGauge(builder *strings.Builder, name, help, labels, value string) {
	writeMetricHelp(builder, name, help, gaugeKind)
	fmt.Fprintf(builder, "%s{%s} %s\n", name, labels, value)
}

// boolGaugeValue renders a boolean point-in-time family as 0 or 1.
func boolGaugeValue(value bool) float64 {
	if value {
		return 1
	}
	return 0
}

func formatGaugeValue(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}
