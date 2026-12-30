"""The Servers page's usage charts: every inference node's window, from VictoriaMetrics.

The properties pinned here: the series are split per inference node by their label; the
GPUs are numbered in PCI bus order; samples that measured nothing (NaN from a zero total)
are left out; the window is aligned to its step; every query states its latency offset
(samples up to one second ago) and its lookbehind window itself; the power axis rounds the peak up
or tops at the newest sample's enforced limits; and a metrics store that is missing or
does not answer makes the snapshot carry an operator message with the next step and the
store's own reason, never an empty chart.
"""

from datetime import UTC, datetime, timedelta
from typing import Any

import httpx
import pytest

from control_plane.api_gateway_sparklines import TimeSeriesPoint
from control_plane.inference_node_usage_history import (
    CPU_UTILIZATION_QUERY,
    GPU_POWER_QUERY,
    GPU_TEMPERATURE_QUERY,
    MEMORY_UTILIZATION_QUERY,
    METRICS_STORE_NOT_CONFIGURED_CODE,
    METRICS_STORE_UNAVAILABLE_CODE,
    INFERENCE_NODE_USAGE_CHART_WINDOWS,
    InferenceNodeUsageHistoryReader,
    gpu_power_axis_maximum_watts,
    window_extent,
)
from control_plane.live_chart_windows import LiveChartWindow

NODE_A = "2c690b4d-fa27-4e1e-b88f-685c6955f6dd"
NODE_B = "fe0e8d21-84ca-45f6-9e08-aa4ebe642b67"
NOW = datetime(2026, 9, 30, 12, 0, 7, tzinfo=UTC)
#: The reader draws whatever window it is handed; the arithmetic below is written on a
#: 5-second grid, which no offered window uses but every property holds on.
WINDOW = LiveChartWindow(window_minutes=15, step_seconds=5)


class FakeQueries:
    """Answers each range query from a table, or raises the given error for all."""

    def __init__(
        self,
        answers: dict[str, list[dict[str, Any]]],
        error: Exception | None = None,
    ) -> None:
        self._answers = answers
        self._error = error
        self.asked: list[dict[str, Any]] = []

    async def query_range(
        self,
        query: str,
        *,
        start: datetime,
        end: datetime,
        step: str,
        latency_offset: str,
        timeout: float,
    ) -> list[dict[str, Any]]:
        self.asked.append(
            {
                "query": query,
                "start": start,
                "end": end,
                "step": step,
                "latency_offset": latency_offset,
            }
        )
        if self._error is not None:
            raise self._error
        return self._answers.get(query, [])


def series(labels: dict[str, str], values: list[list[Any]]) -> dict[str, Any]:
    return {"metric": labels, "values": values}


def answers() -> dict[str, list[dict[str, Any]]]:
    return {
        CPU_UTILIZATION_QUERY: [
            series({"inference_node_id": NODE_A}, [[1000, "12.5"], [1005, "14"]]),
            series({"inference_node_id": NODE_B}, [[1000, "1"]]),
        ],
        MEMORY_UTILIZATION_QUERY: [
            # NaN is what a division by a zero total answers: it measured nothing.
            series({"inference_node_id": NODE_A}, [[1000, "NaN"], [1005, "40"]]),
        ],
        GPU_POWER_QUERY: [
            series({"inference_node_id": NODE_A}, [[1000, "250"], [1005, "612.4"]]),
        ],
        GPU_TEMPERATURE_QUERY: [
            series(
                {"inference_node_id": NODE_A, "gpu_uuid": "GPU-b", "pci_bus_id": "00000000:03:00.0"},
                [[1000, "42"]],
            ),
            series(
                {"inference_node_id": NODE_A, "gpu_uuid": "GPU-a", "pci_bus_id": "00000000:01:00.0"},
                [[1000, "34"]],
            ),
        ],
    }


@pytest.mark.asyncio
async def test_the_window_is_split_per_inference_node() -> None:
    reader = InferenceNodeUsageHistoryReader(FakeQueries(answers()))  # type: ignore[arg-type]

    snapshot = await reader.read_snapshot(WINDOW, NOW)

    assert snapshot.error is None
    assert set(snapshot.inference_nodes_by_id) == {NODE_A, NODE_B}
    node_a = snapshot.inference_nodes_by_id[NODE_A]
    assert node_a.cpu_utilization_percent == [
        TimeSeriesPoint(timestamp=1000, value=12.5),
        TimeSeriesPoint(timestamp=1005, value=14.0),
    ]
    assert node_a.memory_utilization_percent == [TimeSeriesPoint(timestamp=1005, value=40.0)]
    assert node_a.gpu_power_usage_watts[-1].value == 612.4
    assert node_a.gpu_power_axis_maximum_watts == 700.0
    # A node that reported no GPUs has empty GPU series, never invented ones.
    node_b = snapshot.inference_nodes_by_id[NODE_B]
    assert node_b.gpu_power_usage_watts == []
    assert node_b.gpus == []
    assert node_b.memory_utilization_percent == []


@pytest.mark.asyncio
async def test_gpus_are_numbered_in_pci_bus_order() -> None:
    reader = InferenceNodeUsageHistoryReader(FakeQueries(answers()))  # type: ignore[arg-type]

    snapshot = await reader.read_snapshot(WINDOW, NOW)

    gpus = snapshot.inference_nodes_by_id[NODE_A].gpus
    assert [(gpu.gpu_label, gpu.gpu_uuid) for gpu in gpus] == [
        ("GPU 0", "GPU-a"),
        ("GPU 1", "GPU-b"),
    ]


@pytest.mark.asyncio
async def test_the_window_is_aligned_to_its_step() -> None:
    queries = FakeQueries(answers())
    reader = InferenceNodeUsageHistoryReader(queries)  # type: ignore[arg-type]

    snapshot = await reader.read_snapshot(WINDOW, NOW)

    start, end = window_extent(NOW, WINDOW)
    assert end % WINDOW.step_seconds == 0
    assert end <= NOW.timestamp() < end + WINDOW.step_seconds
    assert end - start == WINDOW.window_minutes * 60
    assert snapshot.window_start_timestamp == start
    assert snapshot.window_end_timestamp == end
    assert snapshot.step_seconds == WINDOW.step_seconds
    assert {asked["step"] for asked in queries.asked} == {f"{WINDOW.step_seconds}s"}
    assert {asked["end"].timestamp() for asked in queries.asked} == {end}


def test_the_offered_windows_never_step_finer_than_the_nodes_report() -> None:
    """Nodes renew their values every three seconds. A finer step would repeat them."""
    for window in INFERENCE_NODE_USAGE_CHART_WINDOWS.windows:
        assert window.step_seconds >= 3


@pytest.mark.asyncio
async def test_the_picked_window_sets_the_extent_the_step_and_the_choices() -> None:
    queries = FakeQueries(answers())
    reader = InferenceNodeUsageHistoryReader(queries)  # type: ignore[arg-type]
    ten_minutes = INFERENCE_NODE_USAGE_CHART_WINDOWS.windows[2]

    snapshot = await reader.read_snapshot(ten_minutes, NOW)

    assert snapshot.window_minutes == 10
    assert snapshot.step_seconds == 6
    assert snapshot.window_end_timestamp - snapshot.window_start_timestamp == 600
    assert snapshot.window_minutes_choices == [3, 5, 10, 15]
    assert snapshot.default_window_minutes == 15
    assert {asked["step"] for asked in queries.asked} == {"6s"}


def test_container_cpu_is_the_change_between_two_samples_not_an_average() -> None:
    """Nothing is smoothed: a container's CPU is the change between its two newest
    samples, within the same lookbehind window as every other series."""
    from control_plane.inference_node_usage_history import CONTAINER_CPU_QUERY, USAGE_LOOKBACK

    assert CONTAINER_CPU_QUERY.startswith("irate(")
    assert CONTAINER_CPU_QUERY.endswith(f"[{USAGE_LOOKBACK}])")


def test_the_power_axis_rounds_the_peak_up_to_a_step() -> None:
    assert gpu_power_axis_maximum_watts([]) == 100.0
    assert gpu_power_axis_maximum_watts([TimeSeriesPoint(timestamp=0, value=0.0)]) == 100.0
    assert gpu_power_axis_maximum_watts([TimeSeriesPoint(timestamp=0, value=100.0)]) == 100.0
    assert gpu_power_axis_maximum_watts([TimeSeriesPoint(timestamp=0, value=100.1)]) == 200.0


def test_the_power_axis_tops_at_the_summed_power_limit() -> None:
    """Two RTX PRO 6000 capped at 500 W: the axis is 1000 W however little they draw,
    so the bars read as a share of what the node may draw."""
    idle = [TimeSeriesPoint(timestamp=0, value=60.0)]
    assert gpu_power_axis_maximum_watts(idle, 1000.0) == 1000.0
    assert gpu_power_axis_maximum_watts([], 1000.0) == 1000.0


def test_a_peak_above_the_power_limit_raises_the_axis_to_the_rounded_peak() -> None:
    """The draw is a one-second average and can briefly exceed the enforced limit; the
    bar is never cut off."""
    spike = [TimeSeriesPoint(timestamp=0, value=1012.0)]
    assert gpu_power_axis_maximum_watts(spike, 1000.0) == 1100.0


@pytest.mark.asyncio
async def test_a_missing_metrics_store_names_the_setting() -> None:
    reader = InferenceNodeUsageHistoryReader(None)

    snapshot = await reader.read_snapshot(WINDOW, NOW)

    assert snapshot.inference_nodes_by_id == {}
    assert snapshot.error is not None
    assert snapshot.error.code == METRICS_STORE_NOT_CONFIGURED_CODE
    assert "VICTORIA_METRICS_QUERY_URL" in snapshot.error.message


@pytest.mark.asyncio
async def test_an_unreachable_metrics_store_keeps_its_reason() -> None:
    queries = FakeQueries(
        {},
        error=RuntimeError(
            "VictoriaMetrics answered HTTP 503 to 'x': storage is read-only"
        ),
    )
    reader = InferenceNodeUsageHistoryReader(queries)  # type: ignore[arg-type]

    snapshot = await reader.read_snapshot(WINDOW, NOW)

    assert snapshot.inference_nodes_by_id == {}
    assert snapshot.error is not None
    assert snapshot.error.code == METRICS_STORE_UNAVAILABLE_CODE
    assert snapshot.error.retryable is True
    assert "HTTP 503" in snapshot.error.message
    assert "storage is read-only" in snapshot.error.message
    assert "resume on their own" in snapshot.error.message


@pytest.mark.asyncio
async def test_a_transport_failure_keeps_its_reason() -> None:
    queries = FakeQueries({}, error=httpx.ConnectError("connection refused"))
    reader = InferenceNodeUsageHistoryReader(queries)  # type: ignore[arg-type]

    snapshot = await reader.read_snapshot(WINDOW, NOW)

    assert snapshot.error is not None
    assert "ConnectError" in snapshot.error.message
    assert "connection refused" in snapshot.error.message


@pytest.mark.asyncio
async def test_every_query_asks_for_samples_up_to_one_second_ago() -> None:
    """The charts are live: each query states a latency offset of 1 s itself, so the
    newest point is drawn while its samples still arrive, whatever the store's own
    setting hides by default."""
    queries = FakeQueries(answers())
    reader = InferenceNodeUsageHistoryReader(queries)  # type: ignore[arg-type]

    await reader.read_snapshot(WINDOW, NOW)

    assert queries.asked
    assert {asked["latency_offset"] for asked in queries.asked} == {"1s"}


def test_every_drawn_gauge_names_its_lookbehind_window() -> None:
    """A point is the series' last sample within a window the query names, never the
    store's own lookback: three scrapes, so a sample still on its way leaves the one
    before it in a sum instead of a dip."""
    from control_plane.inference_node_usage_history import USAGE_LOOKBACK, USAGE_SERIES

    assert USAGE_LOOKBACK == "6s"
    for usage_series in USAGE_SERIES:
        assert f"[{USAGE_LOOKBACK}])" in usage_series.query, usage_series.name
        if not usage_series.query.startswith("irate("):
            assert "last_over_time(" in usage_series.query, usage_series.name


@pytest.mark.asyncio
async def test_each_containers_cpu_memory_and_limit_come_from_its_series() -> None:
    """CPU as a share of the machine's CPUs, memory as sampled, and the limit from the
    limit series' newest point; a container without a limit series has none."""
    from control_plane.inference_node_usage_history import (
        CONTAINER_CPU_QUERY,
        CONTAINER_MEMORY_LIMIT_QUERY,
        CONTAINER_MEMORY_QUERY,
    )

    _start, end = window_extent(NOW, WINDOW)
    inference = {"inference_node_id": NODE_A, "inference_service_replica_id": "rep-1", "container_name": "inference"}
    sidecar = {"inference_node_id": NODE_A, "inference_service_replica_id": "rep-1", "container_name": "sidecar"}
    history = {
        CONTAINER_CPU_QUERY: [series(inference, [[end - 10, "2"], [end - 5, "2.4"]])],
        CONTAINER_MEMORY_QUERY: [
            series(inference, [[end - 10, "100"], [end, "300"]]),
            series(sidecar, [[end, "50"]]),
        ],
        CONTAINER_MEMORY_LIMIT_QUERY: [series(inference, [[end - 10, "2048"], [end, "4096"]])],
    }
    reader = InferenceNodeUsageHistoryReader(FakeQueries(history))  # type: ignore[arg-type]

    snapshot = await reader.read_snapshot(WINDOW, NOW, logical_cpu_counts={NODE_A: 4})

    inference_container, sidecar_container = snapshot.inference_nodes_by_id[NODE_A].containers
    assert inference_container.container_name == "inference"
    # On a machine with 4 CPUs, 2.0 and 2.4 CPU seconds per second are 50 % and 60 %.
    assert [(point.timestamp - end, point.value) for point in inference_container.cpu_utilization_percent] == [
        (-10, 50.0),
        (-5, 60.0),
    ]
    assert [(point.timestamp - end, point.value) for point in inference_container.memory_used_bytes] == [
        (-10, 100.0),
        (0, 300.0),
    ]
    assert inference_container.memory_limit_bytes == 4096
    assert sidecar_container.memory_limit_bytes is None

    # A node that does not report its CPU count shows no CPU share, never one on
    # another scale.
    unknown = await reader.read_snapshot(WINDOW, NOW)
    assert unknown.inference_nodes_by_id[NODE_A].containers[0].cpu_utilization_percent == []


@pytest.mark.asyncio
async def test_a_limit_series_alone_draws_no_node() -> None:
    """The limit series is not a chart: a node with nothing else measured is not drawn."""
    from control_plane.inference_node_usage_history import CONTAINER_MEMORY_LIMIT_QUERY

    _start, end = window_extent(NOW, WINDOW)
    labels = {"inference_node_id": NODE_A, "inference_service_replica_id": "rep-1", "container_name": "inference"}
    reader = InferenceNodeUsageHistoryReader(
        FakeQueries({CONTAINER_MEMORY_LIMIT_QUERY: [series(labels, [[end, "4096"]])]})  # type: ignore[arg-type]
    )

    snapshot = await reader.read_snapshot(WINDOW, NOW)

    assert snapshot.inference_nodes_by_id == {}


@pytest.mark.asyncio
async def test_each_gpu_and_each_replicas_share_of_it_are_drawn() -> None:
    """Per GPU its whole utilization beside its temperature, and its compute and memory
    bandwidth by the node's replicas; per replica and GPU the share the node attributed
    to the replica."""
    from control_plane.inference_node_usage_history import (
        GPU_MEMORY_BANDWIDTH_QUERY,
        GPU_SM_QUERY,
        GPU_UTILIZATION_QUERY,
        REPLICA_GPU_MEMORY_BANDWIDTH_QUERY,
        REPLICA_GPU_SM_QUERY,
    )

    _start, end = window_extent(NOW, WINDOW)
    gpu_labels = {"inference_node_id": NODE_A, "gpu_uuid": "GPU-a"}
    replica_labels = {**gpu_labels, "inference_service_replica_id": "rep-1"}
    history = {
        GPU_UTILIZATION_QUERY: [
            series({**gpu_labels, "pci_bus_id": "00000000:01:00.0"}, [[end - 100, "12"], [end, "77"]])
        ],
        GPU_SM_QUERY: [series(gpu_labels, [[end, "61"]])],
        GPU_MEMORY_BANDWIDTH_QUERY: [series(gpu_labels, [[end, "33"]])],
        REPLICA_GPU_SM_QUERY: [series(replica_labels, [[end - 100, "8"], [end, "61"]])],
        REPLICA_GPU_MEMORY_BANDWIDTH_QUERY: [series(replica_labels, [[end, "33"]])],
    }
    reader = InferenceNodeUsageHistoryReader(FakeQueries(history))  # type: ignore[arg-type]

    snapshot = await reader.read_snapshot(WINDOW, NOW)

    node = snapshot.inference_nodes_by_id[NODE_A]
    (gpu,) = node.gpus
    assert [point.value for point in gpu.utilization_percent] == [12.0, 77.0]
    assert gpu.sm_utilization_percent[-1].value == 61.0
    assert gpu.memory_bandwidth_utilization_percent[-1].value == 33.0
    (share,) = node.replica_gpus
    assert (share.inference_service_replica_id, share.gpu_uuid) == ("rep-1", "GPU-a")
    assert [point.value for point in share.sm_utilization_percent] == [8.0, 61.0]
    assert share.memory_bandwidth_utilization_percent[-1].value == 33.0


def test_a_replicas_share_sums_its_processes_and_is_capped_like_the_nodes() -> None:
    """The node writes one series per process a replica's share was attributed
    through; the query sums them per replica and GPU, capped at 100 as the node caps
    the sum it sends live."""
    from control_plane.inference_node_usage_history import REPLICA_GPU_SM_QUERY

    assert REPLICA_GPU_SM_QUERY.startswith("clamp_max(sum by (inference_node_id, inference_service_replica_id, gpu_uuid)")
    assert REPLICA_GPU_SM_QUERY.endswith(", 100)")


def test_a_gpus_compute_sums_its_replicas_shares_capped_at_100() -> None:
    from control_plane.inference_node_usage_history import GPU_SM_QUERY

    assert GPU_SM_QUERY.startswith("clamp_max(sum by (inference_node_id, gpu_uuid)")
    assert GPU_SM_QUERY.endswith(", 100)")


class FakeLatestTelemetry:
    """Answers every node's newest telemetry sample, or raises the given error."""

    def __init__(self, samples: list[dict], error: Exception | None = None) -> None:
        self._samples = samples
        self._error = error

    async def read_all_latest_telemetry(self) -> list[dict]:
        if self._error is not None:
            raise self._error
        return self._samples


def _latest_sample(limits: list[float | None]) -> dict:
    return {
        "inference_node_id": NODE_A,
        "gpu_devices": [
            {"gpu_uuid": f"GPU-{index}", "power_limit_enforced_watts": limit}
            for index, limit in enumerate(limits)
        ],
    }


@pytest.mark.asyncio
async def test_the_power_axis_sums_the_newest_samples_enforced_limits() -> None:
    """The newest sample's enforced limits shape the axis, so a cap set a moment ago
    shows at once; a node whose newest sample lacks one GPU's limit falls back to its
    peak rather than a sum that leaves that GPU out."""
    reader = InferenceNodeUsageHistoryReader(
        FakeQueries(answers()),  # type: ignore[arg-type]
        FakeLatestTelemetry([_latest_sample([500.0, 500.0])]),  # type: ignore[arg-type]
    )
    snapshot = await reader.read_snapshot(WINDOW, NOW)
    assert snapshot.inference_nodes_by_id[NODE_A].gpu_power_axis_maximum_watts == 1000.0

    reader = InferenceNodeUsageHistoryReader(
        FakeQueries(answers()),  # type: ignore[arg-type]
        FakeLatestTelemetry([_latest_sample([500.0, None])]),  # type: ignore[arg-type]
    )
    snapshot = await reader.read_snapshot(WINDOW, NOW)
    # The peak, 612.4 W, rounded up to the next 100 W.
    assert snapshot.inference_nodes_by_id[NODE_A].gpu_power_axis_maximum_watts == 700.0


@pytest.mark.asyncio
async def test_redis_failing_costs_only_the_power_limits_never_the_chart() -> None:
    reader = InferenceNodeUsageHistoryReader(
        FakeQueries(answers()),  # type: ignore[arg-type]
        FakeLatestTelemetry([], error=RuntimeError("Connection refused")),  # type: ignore[arg-type]
    )
    snapshot = await reader.read_snapshot(WINDOW, NOW)
    assert snapshot.error is None
    node_a = snapshot.inference_nodes_by_id[NODE_A]
    assert [point.value for point in node_a.cpu_utilization_percent] == [12.5, 14.0]
    assert node_a.gpu_power_axis_maximum_watts == 700.0
