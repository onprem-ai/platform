"""The Servers page's live usage charts: each inference node's recent CPU, RAM, and GPU use.

One source: VictoriaMetrics. Each inference node's vmagent scrapes the node's metrics
exposition every 2 seconds and remote-writes it to the store, so a sample is searchable
a few seconds after the node measured it. Every range query here asks for samples up
to one second ago (``latency_offset`` of ``1s``, stated on each query rather than left
to the store's own setting of 30 seconds), so the newest point is drawn while its
samples still arrive: it may still change on the next tick, as the newest point of any
live metrics chart does.

Every query names its lookbehind window itself (``USAGE_LOOKBACK``): a point is the last
sample of the series within that window before the point. The window spans three
scrapes, so a series whose newest sample is still on its way keeps its previous one
instead of dropping out of a sum (GPU power summed over a node's GPUs) for one tick.

Every series is described once (``USAGE_SERIES``): its query and the labels its series
are keyed by (none for a node-wide series, the GPU, a replica and a GPU, a replica's
container). The reading is one implementation for all of them.

The operator picks the window (3, 5, 10 or 15 minutes); each window is drawn at a step no
finer than the node's 3-second telemetry, so every step holds a new sample. Nothing is
smoothed: each point is the sample of its step, and a container's CPU is the change
between its two newest samples (``irate``).

One snapshot covers every inference node: one range query per series and tick, whatever
the number of nodes. A query that fails makes the whole snapshot carry the reason
instead of charts; an empty chart would read as an idle node.
"""

from __future__ import annotations

import asyncio
import logging
import math
from datetime import UTC, datetime
from typing import Any

import httpx
from pydantic import BaseModel, ConfigDict

from control_plane.api_gateway_sparklines import TimeSeriesPoint
from control_plane.error_detail import ErrorDetailView
from control_plane.live_chart_windows import LiveChartWindow, LiveChartWindowChoices
from control_plane.log_expectations import log_expected_exception
from control_plane.telemetry import (
    InferenceNodeTelemetryCache,
    gpu_power_limit_enforced_watts,
    read_latest_telemetry,
)
from control_plane.victoria_metrics import VictoriaMetricsQueries

logger = logging.getLogger("uvicorn.error")

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The windows the Servers page offers, and how far apart each one's points are. An
#: inference node renews its host and GPU values every 3 seconds, so no step is finer
#: than that: a finer step would repeat a value. The longer windows take 6 seconds,
#: keeping a full-width chart at about 150 bars.
INFERENCE_NODE_USAGE_CHART_WINDOWS = LiveChartWindowChoices(
    windows=(
        LiveChartWindow(window_minutes=3, step_seconds=3),
        LiveChartWindow(window_minutes=5, step_seconds=3),
        LiveChartWindow(window_minutes=10, step_seconds=6),
        LiveChartWindow(window_minutes=15, step_seconds=6),
    ),
    # The Servers page opens on the longest window: a machine's load reads over
    # minutes, not seconds.
    default_window_minutes=15,
)
#: Seconds one tick's range query may take. The channel re-sends every 2 seconds; a query
#: slower than this is a store in trouble, and the snapshot says so rather than queueing.
USAGE_HISTORY_QUERY_TIMEOUT_SECONDS = 5.0
#: Samples up to one second ago are answered: the charts are live, and their newest
#: point fills while the nodes' samples for it arrive. One second is the smallest whole
#: value: VictoriaMetrics refuses 0 (its allowed range starts at 1 ms).
USAGE_HISTORY_LATENCY_OFFSET = "1s"
#: How far before each point a query looks for the series' last sample: three of
#: vmagent's 2-second scrapes, so a sample still on its way leaves the one before it in
#: place, and a node that stopped sending leaves the chart within seconds.
USAGE_LOOKBACK = "6s"
#: Without the GPUs' power limits, the power axis rounds the window's peak up to this
#: many watts, so the axis moves in steps rather than with every sample; an idle node
#: still gets an axis of one step.
GPU_POWER_AXIS_STEP_WATTS = 100.0


def _last(selector: str) -> str:
    """The series' last sample within the lookbehind window."""
    return f"last_over_time({selector}[{USAGE_LOOKBACK}])"


CPU_UTILIZATION_QUERY = _last("onprem_ai_inference_node_cpu_utilization_percent")
MEMORY_UTILIZATION_QUERY = (
    f"100 * {_last('onprem_ai_inference_node_memory_used_bytes')}"
    f" / {_last('onprem_ai_inference_node_memory_total_bytes')}"
)
GPU_POWER_QUERY = f"sum by (inference_node_id) ({_last('onprem_ai_gpu_power_usage_watts')})"
GPU_TEMPERATURE_QUERY = _last("onprem_ai_gpu_temperature_celsius")
GPU_UTILIZATION_QUERY = _last("onprem_ai_gpu_utilization_percent")
#: Each replica's share of each GPU: the node writes one series per process the share
#: was attributed through, so the replica's share is their sum, capped at 100 like the
#: node's own sum (``max`` of the sum and 100 is ``clamp_max``).
REPLICA_GPU_SM_QUERY = (
    "clamp_max(sum by (inference_node_id, inference_service_replica_id, gpu_uuid)"
    f" ({_last('onprem_ai_inference_service_replica_gpu_sm_utilization_percent')}), 100)"
)
REPLICA_GPU_MEMORY_BANDWIDTH_QUERY = (
    "clamp_max(sum by (inference_node_id, inference_service_replica_id, gpu_uuid) ("
    f"{_last('onprem_ai_inference_service_replica_gpu_memory_bandwidth_utilization_percent')}"
    "), 100)"
)
#: Each GPU's compute and memory bandwidth use by this node's replicas: their shares on
#: the GPU summed, capped at 100. The node measures these per process, not per GPU, so a
#: process that is no replica's is not in them (the GPU's utilization counts it).
GPU_SM_QUERY = (
    "clamp_max(sum by (inference_node_id, gpu_uuid)"
    f" ({_last('onprem_ai_inference_service_replica_gpu_sm_utilization_percent')}), 100)"
)
GPU_MEMORY_BANDWIDTH_QUERY = (
    "clamp_max(sum by (inference_node_id, gpu_uuid) ("
    f"{_last('onprem_ai_inference_service_replica_gpu_memory_bandwidth_utilization_percent')}"
    "), 100)"
)
#: Each running replica's container: CPU seconds used per second (1.0 = one CPU
#: thread busy), and memory in use and its limit, from the node's per-container series.
#: The share of the whole machine divides by the node's CPU count from its hardware
#: inventory. ``irate`` is the change between the two newest samples within the
#: lookbehind window, not an average over it; the node reads the container counters at
#: each scrape, so consecutive samples differ.
CONTAINER_CPU_QUERY = (
    "irate(onprem_ai_inference_service_replica_container_cpu_usage_seconds_total"
    f"[{USAGE_LOOKBACK}])"
)
CONTAINER_MEMORY_QUERY = _last("onprem_ai_inference_service_replica_container_memory_used_bytes")
#: The node writes no limit series for a container without a limit.
CONTAINER_MEMORY_LIMIT_QUERY = _last(
    "onprem_ai_inference_service_replica_container_memory_limit_bytes"
)

METRICS_STORE_NOT_CONFIGURED_CODE = "metrics-store-not-configured"
METRICS_STORE_UNAVAILABLE_CODE = "metrics-store-unavailable"

METRICS_STORE_NOT_CONFIGURED_MESSAGE = (
    "The usage charts are not available because this control plane has no metrics store "
    "configured. The deployment must set VICTORIA_METRICS_QUERY_URL for the Servers page "
    "to show CPU, RAM, and GPU history."
)


class GpuUsageHistory(BaseModel):
    """One GPU's temperature and utilization over the window."""

    model_config = _STRICT

    gpu_uuid: str
    #: The operator-facing name: "GPU 0", "GPU 1", ... in PCI bus order, the order
    #: nvidia-smi numbers the GPUs by default (not necessarily CUDA's device order).
    gpu_label: str
    temperature_celsius: list[TimeSeriesPoint]
    #: The whole GPU's utilization in percent: the share of the time any kernel ran,
    #: whatever process ran it, this node's replicas or not. The replicas' own shares
    #: are in ``replica_gpus``; they can add up to less (other processes, or a sample
    #: without per-process data) and do not have to add up to this.
    utilization_percent: list[TimeSeriesPoint]
    #: Streaming multiprocessor utilization in percent by this node's replicas on the
    #: GPU: their shares summed, capped at 100. A process that is no replica's is not
    #: in it; a GPU no replica holds has none.
    sm_utilization_percent: list[TimeSeriesPoint]
    #: Memory bandwidth utilization in percent by this node's replicas on the GPU,
    #: summed the same way.
    memory_bandwidth_utilization_percent: list[TimeSeriesPoint]


class ReplicaGpuUsageHistory(BaseModel):
    """One replica's measured share of one GPU over the window: what the node
    attributed to the replica's own processes, summed over them and capped at 100
    percent, so replicas sharing a GPU each show their own.

    A point of 0 is either an idle replica or a sample the node could not attribute
    (no per-process data that moment), as in the replica's status. A replica's GPU
    memory is not charted here: it is in the replica's status and in the
    ``onprem_ai_inference_service_replica_gpu_vram_used_bytes`` series.
    """

    model_config = _STRICT

    inference_service_replica_id: str
    gpu_uuid: str
    #: Streaming multiprocessor utilization in percent: the share of the time the
    #: replica's kernels ran on the GPU.
    sm_utilization_percent: list[TimeSeriesPoint]
    #: Memory bandwidth utilization in percent: the share of the time the GPU's memory
    #: was read or written for the replica.
    memory_bandwidth_utilization_percent: list[TimeSeriesPoint]


class ContainerUsageHistory(BaseModel):
    """One running replica's container: its CPU and memory over the window."""

    model_config = _STRICT

    inference_service_replica_id: str
    #: The compose service name, ContainerStatusView.name.
    container_name: str
    #: CPU in use as a share of the whole machine's CPUs, 0 to 100 percent: the
    #: same scale as the node's own CPU. Empty when the node does not report its
    #: CPU count, rather than a number on another scale.
    cpu_utilization_percent: list[TimeSeriesPoint]
    memory_used_bytes: list[TimeSeriesPoint]
    #: The container's memory limit at the window's newest point; None when it has none.
    memory_limit_bytes: int | None


class InferenceNodeUsageHistory(BaseModel):
    """One inference node's host and GPU use over the window."""

    model_config = _STRICT

    inference_node_id: str
    cpu_utilization_percent: list[TimeSeriesPoint]
    memory_utilization_percent: list[TimeSeriesPoint]
    #: Summed over every GPU of the node, like the node's own power draw.
    gpu_power_usage_watts: list[TimeSeriesPoint]
    #: The power axis' top, a display scale: the sum of the GPUs' enforced power
    #: limits (an administrator's cap and the BMC's included), so the bars read as a
    #: share of what the GPUs may draw. Without every GPU's limit, the window's peak
    #: rounded up to the next axis step; a peak above the limits raises the axis to the
    #: rounded peak. Each GPU's limit itself is in the live stats.
    gpu_power_axis_maximum_watts: float
    #: Every GPU of the node, in PCI bus order.
    gpus: list[GpuUsageHistory]
    #: Every replica's share of each GPU it holds, ordered by replica id, then GPU uuid.
    replica_gpus: list[ReplicaGpuUsageHistory]
    #: Every running replica's container on the node, by replica then container name.
    containers: list[ContainerUsageHistory]


class InferenceNodeUsageHistorySnapshot(BaseModel):
    """Every inference node's usage window, or the reason there is none.

    ``error`` set means the metrics store could not be asked, and the node map is empty:
    "could not read" and "nothing was measured" are different states.
    """

    model_config = _STRICT

    generated_at: datetime
    window_minutes: int
    #: The windows the page offers and the one it shows when none is picked.
    window_minutes_choices: list[int]
    default_window_minutes: int
    #: The window's time extent (unix seconds) and its point spacing. A chart spans the
    #: whole window with bars one step wide, however little of it the points cover.
    window_start_timestamp: int
    window_end_timestamp: int
    step_seconds: int
    inference_nodes_by_id: dict[str, InferenceNodeUsageHistory]
    error: ErrorDetailView | None


def gpu_power_axis_maximum_watts(
    points: list[TimeSeriesPoint], power_limit_enforced_watts: float | None = None
) -> float:
    """The node's summed GPU power limit, or without one the window's peak rounded up to
    the next axis step (at least one step).

    The draw is a one-second average and may briefly exceed the enforced limit, so a peak
    above the limit raises the axis to the rounded peak rather than cutting the bar off.
    """
    peak = max((point.value for point in points), default=0.0)
    rounded_peak = max(math.ceil(peak / GPU_POWER_AXIS_STEP_WATTS), 1) * GPU_POWER_AXIS_STEP_WATTS
    if power_limit_enforced_watts is None or power_limit_enforced_watts <= 0:
        return rounded_peak
    if peak > power_limit_enforced_watts:
        return rounded_peak
    return power_limit_enforced_watts


def window_extent(now: datetime, window: LiveChartWindow) -> tuple[int, int]:
    """The window's start and end, the end on a step boundary.

    Aligned so consecutive ticks ask for the same sample times: bars stay where they are
    and the window advances one step at a time instead of shimmering between ticks.
    """
    step = window.step_seconds
    end = int(now.timestamp()) // step * step
    return end - window.window_minutes * 60, end


#: One series' key within a node: the labels that tell its series apart (none for a
#: node-wide series, the GPU for a per-GPU one, replica and GPU for a replica's share).
SeriesKey = tuple[str, ...]


class UsageSeries(BaseModel):
    """One series the snapshot reads: its query, one answered series per node and key,
    the key read from ``key_labels``."""

    model_config = ConfigDict(extra="forbid", frozen=True)

    name: str
    query: str
    key_labels: tuple[str, ...]


CPU_SERIES = UsageSeries(name="cpu", query=CPU_UTILIZATION_QUERY, key_labels=())
MEMORY_SERIES = UsageSeries(name="memory", query=MEMORY_UTILIZATION_QUERY, key_labels=())
GPU_POWER_SERIES = UsageSeries(name="gpu_power", query=GPU_POWER_QUERY, key_labels=())
GPU_TEMPERATURE_SERIES = UsageSeries(
    name="gpu_temperature", query=GPU_TEMPERATURE_QUERY, key_labels=("gpu_uuid",)
)
GPU_UTILIZATION_SERIES = UsageSeries(
    name="gpu_utilization", query=GPU_UTILIZATION_QUERY, key_labels=("gpu_uuid",)
)
GPU_SM_SERIES = UsageSeries(name="gpu_sm", query=GPU_SM_QUERY, key_labels=("gpu_uuid",))
GPU_MEMORY_BANDWIDTH_SERIES = UsageSeries(
    name="gpu_memory_bandwidth", query=GPU_MEMORY_BANDWIDTH_QUERY, key_labels=("gpu_uuid",)
)
REPLICA_GPU_SM_SERIES = UsageSeries(
    name="replica_gpu_sm",
    query=REPLICA_GPU_SM_QUERY,
    key_labels=("inference_service_replica_id", "gpu_uuid"),
)
REPLICA_GPU_MEMORY_BANDWIDTH_SERIES = UsageSeries(
    name="replica_gpu_memory_bandwidth",
    query=REPLICA_GPU_MEMORY_BANDWIDTH_QUERY,
    key_labels=("inference_service_replica_id", "gpu_uuid"),
)
CONTAINER_CPU_SERIES = UsageSeries(
    name="container_cpu",
    query=CONTAINER_CPU_QUERY,
    key_labels=("inference_service_replica_id", "container_name"),
)
CONTAINER_MEMORY_SERIES = UsageSeries(
    name="container_memory",
    query=CONTAINER_MEMORY_QUERY,
    key_labels=("inference_service_replica_id", "container_name"),
)
#: Not drawn: each container's newest point is its current limit.
CONTAINER_MEMORY_LIMIT_SERIES = UsageSeries(
    name="container_memory_limit",
    query=CONTAINER_MEMORY_LIMIT_QUERY,
    key_labels=("inference_service_replica_id", "container_name"),
)

#: Every series the snapshot reads, one range query each per tick.
USAGE_SERIES: tuple[UsageSeries, ...] = (
    CPU_SERIES,
    MEMORY_SERIES,
    GPU_POWER_SERIES,
    GPU_TEMPERATURE_SERIES,
    GPU_UTILIZATION_SERIES,
    GPU_SM_SERIES,
    GPU_MEMORY_BANDWIDTH_SERIES,
    REPLICA_GPU_SM_SERIES,
    REPLICA_GPU_MEMORY_BANDWIDTH_SERIES,
    CONTAINER_CPU_SERIES,
    CONTAINER_MEMORY_SERIES,
    CONTAINER_MEMORY_LIMIT_SERIES,
)

#: Points of every series of every node: series name -> inference node id -> series key
#: -> points, oldest first.
_SeriesPoints = dict[str, dict[str, dict[SeriesKey, list[TimeSeriesPoint]]]]


def _points_of(values: Any) -> list[TimeSeriesPoint]:
    """A range result's ``[[timestamp, "value"], ...]`` as points, finite values only.

    VictoriaMetrics answers a division by a zero total with NaN or Inf; such a sample
    measured nothing and is left out rather than drawn.
    """
    points: list[TimeSeriesPoint] = []
    if not isinstance(values, list):
        return points
    for sample in values:
        if not (isinstance(sample, list) and len(sample) == 2):
            continue
        try:
            timestamp = int(float(sample[0]))
            value = float(sample[1])
        except (TypeError, ValueError):
            continue
        if math.isfinite(value):
            points.append(TimeSeriesPoint(timestamp=timestamp, value=value))
    return points


def series_points(
    series: UsageSeries, result: list[dict[str, Any]]
) -> dict[str, dict[SeriesKey, list[TimeSeriesPoint]]]:
    """One series' answer by node and key; a series without its node or one of its key
    labels names nothing the chart can place, and is left out."""
    by_node: dict[str, dict[SeriesKey, list[TimeSeriesPoint]]] = {}
    for answered in result:
        metric = answered.get("metric", {})
        inference_node_id = metric.get("inference_node_id")
        key = tuple(metric.get(label) for label in series.key_labels)
        if not (isinstance(inference_node_id, str) and inference_node_id):
            continue
        if not all(isinstance(part, str) and part for part in key):
            continue
        points = _points_of(answered.get("values"))
        if points:
            by_node.setdefault(inference_node_id, {})[key] = points  # type: ignore[index]
    return by_node


class InferenceNodeUsageHistoryReader:
    """Builds the usage history snapshot from VictoriaMetrics. The telemetry cache
    gives only each node's GPU power limits, for the power axis: the node's newest
    sample carries them, and VictoriaMetrics has no series of them."""

    def __init__(
        self,
        queries: VictoriaMetricsQueries | None,
        telemetry_cache: InferenceNodeTelemetryCache | None = None,
    ) -> None:
        self._queries = queries
        self._telemetry_cache = telemetry_cache
        #: The last tick's failure message, for transition logging: the snapshot carries
        #: the reason every tick, the log carries it once per change.
        self._last_failure_message: str | None = None

    async def read_snapshot(
        self,
        window: LiveChartWindow,
        now: datetime | None = None,
        logical_cpu_counts: dict[str, int] | None = None,
    ) -> InferenceNodeUsageHistorySnapshot:
        """``window`` is the one the operator picked. ``logical_cpu_counts`` is each
        node's CPU count from its hardware inventory, by inference node id: a
        container's CPU share of the machine divides by it."""
        generated_at = now or datetime.now(UTC)
        window_start, window_end = window_extent(generated_at, window)

        def snapshot(
            inference_nodes_by_id: dict[str, InferenceNodeUsageHistory],
            error: ErrorDetailView | None,
        ) -> InferenceNodeUsageHistorySnapshot:
            return InferenceNodeUsageHistorySnapshot(
                generated_at=generated_at,
                window_minutes=window.window_minutes,
                window_minutes_choices=INFERENCE_NODE_USAGE_CHART_WINDOWS.window_minutes_choices,
                default_window_minutes=INFERENCE_NODE_USAGE_CHART_WINDOWS.default_window_minutes,
                window_start_timestamp=window_start,
                window_end_timestamp=window_end,
                step_seconds=window.step_seconds,
                inference_nodes_by_id=inference_nodes_by_id,
                error=error,
            )

        if self._queries is None:
            return snapshot(
                {},
                ErrorDetailView(
                    code=METRICS_STORE_NOT_CONFIGURED_CODE,
                    message=METRICS_STORE_NOT_CONFIGURED_MESSAGE,
                    retryable=False,
                    context={},
                ),
            )

        try:
            answers = await self._read_series(window_start, window_end, window.step_seconds)
        except (RuntimeError, httpx.HTTPError) as error:
            message = (
                "The usage charts could not be updated because the metrics store did "
                f"not answer ({type(error).__name__}): {error}. The charts resume on "
                "their own once it answers again."
            )
            if message != self._last_failure_message:
                log_expected_exception(
                    "Could not read the inference nodes' usage history from "
                    "VictoriaMetrics (%s): %s",
                    type(error).__name__,
                    error,
                )
            self._last_failure_message = message
            return snapshot(
                {},
                ErrorDetailView(
                    code=METRICS_STORE_UNAVAILABLE_CODE,
                    message=message,
                    retryable=True,
                    context={},
                ),
            )
        if self._last_failure_message is not None:
            logger.info("VictoriaMetrics answers again; the usage charts are live")
            self._last_failure_message = None

        points: _SeriesPoints = {
            series.name: series_points(series, answers[series.name]) for series in USAGE_SERIES
        }
        pci_bus_ids = _pci_bus_ids(answers)
        power_limits = await self._gpu_power_limits()
        inference_node_ids = sorted(
            {
                inference_node_id
                for series in USAGE_SERIES
                if series is not CONTAINER_MEMORY_LIMIT_SERIES
                for inference_node_id in points[series.name]
            }
        )
        inference_nodes_by_id: dict[str, InferenceNodeUsageHistory] = {}
        for inference_node_id in inference_node_ids:

            def series_of(
                series: UsageSeries, inference_node_id: str = inference_node_id
            ) -> dict[SeriesKey, list[TimeSeriesPoint]]:
                return points[series.name].get(inference_node_id, {})

            power_points = series_of(GPU_POWER_SERIES).get((), [])
            inference_nodes_by_id[inference_node_id] = InferenceNodeUsageHistory(
                inference_node_id=inference_node_id,
                cpu_utilization_percent=series_of(CPU_SERIES).get((), []),
                memory_utilization_percent=series_of(MEMORY_SERIES).get((), []),
                gpu_power_usage_watts=power_points,
                gpu_power_axis_maximum_watts=gpu_power_axis_maximum_watts(
                    power_points, power_limits.get(inference_node_id)
                ),
                gpus=_gpus(
                    series_of(GPU_TEMPERATURE_SERIES),
                    series_of(GPU_UTILIZATION_SERIES),
                    series_of(GPU_SM_SERIES),
                    series_of(GPU_MEMORY_BANDWIDTH_SERIES),
                    pci_bus_ids.get(inference_node_id, {}),
                ),
                replica_gpus=_replica_gpus(
                    series_of(REPLICA_GPU_SM_SERIES),
                    series_of(REPLICA_GPU_MEMORY_BANDWIDTH_SERIES),
                ),
                containers=_containers(
                    series_of(CONTAINER_CPU_SERIES),
                    series_of(CONTAINER_MEMORY_SERIES),
                    {
                        key: int(limit[-1].value)
                        for key, limit in series_of(CONTAINER_MEMORY_LIMIT_SERIES).items()
                    },
                    (logical_cpu_counts or {}).get(inference_node_id),
                ),
            )
        return snapshot(inference_nodes_by_id, None)

    async def _read_series(
        self, window_start: int, window_end: int, step_seconds: int
    ) -> dict[str, list[dict[str, Any]]]:
        """Every series over the window, one range query each, in parallel. Fail-fast
        join: one failed query fails the snapshot, which is gather's semantics without
        return_exceptions."""
        assert self._queries is not None
        start = datetime.fromtimestamp(window_start, tz=UTC)
        end = datetime.fromtimestamp(window_end, tz=UTC)
        results = await asyncio.gather(
            *(
                self._queries.query_range(
                    series.query,
                    start=start,
                    end=end,
                    step=f"{step_seconds}s",
                    latency_offset=USAGE_HISTORY_LATENCY_OFFSET,
                    timeout=USAGE_HISTORY_QUERY_TIMEOUT_SECONDS,
                )
                for series in USAGE_SERIES
            )
        )
        return {series.name: result for series, result in zip(USAGE_SERIES, results)}

    async def _gpu_power_limits(self) -> dict[str, float]:
        """Each node's GPU power limits summed at its newest sample: the limits the
        driver enforces now, so a cap set a moment ago already shapes the axis. A node
        whose newest sample lacks any GPU's limit (a GPU that does not report it) has
        none here, and its axis follows its peak instead of a sum that leaves GPUs out.
        Redis failing costs only the limits: the axes follow the peaks, and the failure
        is logged."""
        try:
            samples = await read_latest_telemetry(self._telemetry_cache)
        except Exception as error:  # noqa: BLE001 -- logged with its reason; the axes follow the peaks
            log_expected_exception(
                "Could not read the inference nodes' latest telemetry from Redis (%s): %s; "
                "the usage charts' power axes follow the window's peak this tick",
                type(error).__name__,
                error,
            )
            return {}
        by_node: dict[str, float] = {}
        for sample in samples:
            limit = gpu_power_limit_enforced_watts(sample)
            if limit is not None:
                by_node[sample["inference_node_id"]] = limit
        return by_node


def _pci_bus_ids(answers: dict[str, list[dict[str, Any]]]) -> dict[str, dict[str, str]]:
    """Each node's GPUs' PCI bus ids, the order GPUs are numbered in, from the GPU
    series' labels."""
    by_node: dict[str, dict[str, str]] = {}
    for series in (GPU_TEMPERATURE_SERIES, GPU_UTILIZATION_SERIES):
        for answered in answers[series.name]:
            metric = answered.get("metric", {})
            inference_node_id, gpu_uuid = metric.get("inference_node_id"), metric.get("gpu_uuid")
            if inference_node_id and gpu_uuid and metric.get("pci_bus_id"):
                by_node.setdefault(inference_node_id, {})[gpu_uuid] = str(metric["pci_bus_id"])
    return by_node


def _gpus(
    temperatures: dict[SeriesKey, list[TimeSeriesPoint]],
    utilizations: dict[SeriesKey, list[TimeSeriesPoint]],
    sm: dict[SeriesKey, list[TimeSeriesPoint]],
    memory_bandwidth: dict[SeriesKey, list[TimeSeriesPoint]],
    pci_bus_ids: dict[str, str],
) -> list[GpuUsageHistory]:
    """Every GPU the GPU's own series name, numbered in PCI bus order; a GPU with no known
    PCI bus id is numbered after the ones with one."""
    gpu_uuids = sorted(
        {key[0] for key in temperatures} | {key[0] for key in utilizations},
        key=lambda gpu_uuid: (gpu_uuid not in pci_bus_ids, pci_bus_ids.get(gpu_uuid, ""), gpu_uuid),
    )
    return [
        GpuUsageHistory(
            gpu_uuid=gpu_uuid,
            gpu_label=f"GPU {index}",
            temperature_celsius=temperatures.get((gpu_uuid,), []),
            utilization_percent=utilizations.get((gpu_uuid,), []),
            sm_utilization_percent=sm.get((gpu_uuid,), []),
            memory_bandwidth_utilization_percent=memory_bandwidth.get((gpu_uuid,), []),
        )
        for index, gpu_uuid in enumerate(gpu_uuids)
    ]


def _replica_gpus(
    sm: dict[SeriesKey, list[TimeSeriesPoint]],
    memory_bandwidth: dict[SeriesKey, list[TimeSeriesPoint]],
) -> list[ReplicaGpuUsageHistory]:
    return [
        ReplicaGpuUsageHistory(
            inference_service_replica_id=key[0],
            gpu_uuid=key[1],
            sm_utilization_percent=sm.get(key, []),
            memory_bandwidth_utilization_percent=memory_bandwidth.get(key, []),
        )
        for key in sorted(set(sm) | set(memory_bandwidth))
    ]


def _containers(
    cpu: dict[SeriesKey, list[TimeSeriesPoint]],
    memory: dict[SeriesKey, list[TimeSeriesPoint]],
    memory_limits: dict[SeriesKey, int | None],
    cpu_count: int | None,
) -> list[ContainerUsageHistory]:
    """Every container either series names. CPU becomes a share of the node's CPUs; a
    node that does not report its CPU count shows none, never a number on another
    scale."""

    def machine_share(points: list[TimeSeriesPoint]) -> list[TimeSeriesPoint]:
        if not cpu_count:
            return []
        return [
            TimeSeriesPoint(timestamp=point.timestamp, value=100.0 * point.value / cpu_count)
            for point in points
        ]

    return [
        ContainerUsageHistory(
            inference_service_replica_id=key[0],
            container_name=key[1],
            cpu_utilization_percent=machine_share(cpu.get(key, [])),
            memory_used_bytes=memory.get(key, []),
            memory_limit_bytes=memory_limits.get(key),
        )
        for key in sorted(set(cpu) | set(memory))
    ]
