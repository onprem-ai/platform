"""The Servers page's usage charts: every inference node's window, from each node's Redis
telemetry window and VictoriaMetrics for what the windows do not cover.

The properties pinned here: the series are split per inference node by their label; the
GPUs are numbered in PCI bus order; samples that measured nothing (NaN from a zero total)
are left out; the window is aligned to its step; the power axis rounds the peak up; the
merge is step by step, Redis winning where it has the step; VictoriaMetrics is asked
nothing for a chart the windows cover and only up to the end of what they miss; and a
metrics store that is missing or does not answer makes the snapshot carry an operator
message with the next step and the store's own reason, never an empty chart.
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
#: The reader draws whatever window it is handed; the join and merge arithmetic below
#: is written on a 5-second grid, which no offered window uses but every property holds on.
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
        self, query: str, *, start: datetime, end: datetime, step: str, timeout: float
    ) -> list[dict[str, Any]]:
        self.asked.append({"query": query, "start": start, "end": end, "step": step})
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
    """3, 5, 10 and 15 minutes, 15 by default; an inference node reports every 3
    seconds, so a finer step would leave bars empty."""
    assert INFERENCE_NODE_USAGE_CHART_WINDOWS.window_minutes_choices == [3, 5, 10, 15]
    assert INFERENCE_NODE_USAGE_CHART_WINDOWS.default_window_minutes == 15
    assert [
        window.step_seconds for window in INFERENCE_NODE_USAGE_CHART_WINDOWS.windows
    ] == [3, 3, 6, 6]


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


def test_container_cpu_history_is_the_change_between_two_samples_not_an_average() -> None:
    """The Redis tail rates a container's CPU between two consecutive samples; the
    history must make the same calculation, or the chart turns from smooth to spiky
    where the tail begins."""
    from control_plane.inference_node_usage_history import CONTAINER_CPU_QUERY

    assert CONTAINER_CPU_QUERY.startswith("irate(")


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



class FakeTelemetryWindows:
    """Answers the Redis windows from a table, or raises the given error."""

    def __init__(self, windows: dict[str, list[dict]], error: Exception | None = None) -> None:
        self._windows = windows
        self._error = error
        self.since: list[datetime] = []

    async def read_telemetry_windows(self, since: datetime) -> dict[str, list[dict]]:
        self.since.append(since)
        if self._error is not None:
            raise self._error
        return self._windows


def _redis_sample(observed: datetime, cpu: float, used: int, gpus: list[tuple[str, float, float]]) -> dict:
    return {
        "inference_node_id": NODE_A,
        "observed_at": observed.isoformat().replace("+00:00", "Z"),
        "host": {"cpu_utilization_percent": cpu, "memory_total_bytes": 1000, "memory_used_bytes": used},
        "gpu_devices": [
            {"gpu_uuid": uuid_, "power_usage_watts": power, "temperature_celsius": temperature}
            for uuid_, power, temperature in gpus
        ],
    }


@pytest.mark.asyncio
async def test_the_redis_window_and_victoria_metrics_join_step_by_step() -> None:
    """One timeline: VictoriaMetrics where the Redis window has no step, Redis where it
    has, each step once; a Redis sample is placed on the step boundary at or after it,
    the last one in a step winning."""
    _start, end = window_extent(NOW, WINDOW)
    history = {
        CPU_UTILIZATION_QUERY: [
            series({"inference_node_id": NODE_A}, [[end - 20, "1"], [end - 15, "2"], [end - 10, "3"], [end - 5, "4"]]),
        ],
    }
    base = datetime.fromtimestamp(end - 11, tz=UTC)
    windows = {
        NODE_A: [
            # end-11 and end-10.5 fall in the step ending at end-10: the later one wins.
            _redis_sample(base, 30, 500, [("GPU-a", 100.0, 40.0), ("GPU-b", 50.0, 41.0)]),
            _redis_sample(base + timedelta(seconds=0.5), 31, 510, [("GPU-a", 110.0, 42.0), ("GPU-b", 60.0, 43.0)]),
            _redis_sample(base + timedelta(seconds=6), 32, 520, [("GPU-a", 120.0, 44.0), ("GPU-b", 70.0, 45.0)]),
            # A sample after the window's end waits for the next tick.
            _redis_sample(base + timedelta(seconds=13), 99, 999, [("GPU-a", 999.0, 99.0)]),
        ]
    }
    reader = InferenceNodeUsageHistoryReader(
        FakeQueries(history),  # type: ignore[arg-type]
        FakeTelemetryWindows(windows),  # type: ignore[arg-type]
    )
    snapshot = await reader.read_snapshot(WINDOW, NOW)
    node = snapshot.inference_nodes_by_id[NODE_A]
    assert [(point.timestamp - end, point.value) for point in node.cpu_utilization_percent] == [
        (-20, 1.0),
        (-15, 2.0),
        (-10, 31.0),
        (-5, 32.0),
    ]
    assert [round(point.value, 1) for point in node.memory_utilization_percent] == [51.0, 52.0]
    assert [point.value for point in node.gpu_power_usage_watts] == [170.0, 190.0]
    # GPUs only the Redis window knows yet are still drawn.
    assert {gpu.gpu_uuid for gpu in node.gpus} == {"GPU-a", "GPU-b"}


@pytest.mark.asyncio
async def test_redis_failing_costs_the_fresh_tail_never_the_chart() -> None:
    reader = InferenceNodeUsageHistoryReader(
        FakeQueries(answers()),  # type: ignore[arg-type]
        FakeTelemetryWindows({}, error=RuntimeError("Connection refused")),  # type: ignore[arg-type]
    )
    snapshot = await reader.read_snapshot(WINDOW, NOW)
    assert snapshot.error is None
    assert [point.value for point in snapshot.inference_nodes_by_id[NODE_A].cpu_utilization_percent] == [12.5, 14.0]


@pytest.mark.asyncio
async def test_each_containers_cpu_and_memory_join_victoria_metrics_and_the_redis_tail() -> None:
    """A container's history comes from its series, its freshest steps from the node's
    Redis samples: CPU percent from the change of its CPU seconds over the node's own
    time between two samples, memory as sampled, the limit from the newest sample."""
    from control_plane.inference_node_usage_history import CONTAINER_CPU_QUERY, CONTAINER_MEMORY_QUERY

    _start, end = window_extent(NOW, WINDOW)
    labels = {"inference_node_id": NODE_A, "inference_service_replica_id": "rep-1", "container_name": "inference"}
    history = {
        CONTAINER_CPU_QUERY: [series(labels, [[end - 30, "2"], [end - 25, "2.4"], [end - 5, "999"]])],
        CONTAINER_MEMORY_QUERY: [series(labels, [[end - 30, "100"]])],
    }
    base = datetime.fromtimestamp(end - 11, tz=UTC)

    def sample(offset: float, cpu_seconds: float, memory: int) -> dict:
        return {
            "inference_node_id": NODE_A,
            "observed_at": (base + timedelta(seconds=offset)).isoformat().replace("+00:00", "Z"),
            "host": {},
            "gpu_devices": [],
            "containers": [
                {
                    "inference_service_replica_id": "rep-1",
                    "container_name": "inference",
                    "cpu_usage_seconds": cpu_seconds,
                    "memory_used_bytes": memory,
                    "memory_limit_bytes": 4096,
                }
            ],
        }

    # Observed at end-11, end-7, end-2: steps end-10, end-5, end.
    windows = {NODE_A: [sample(0, 10.0, 200), sample(4, 12.0, 300), sample(9, 13.0, 400)]}
    reader = InferenceNodeUsageHistoryReader(
        FakeQueries(history),  # type: ignore[arg-type]
        FakeTelemetryWindows(windows),  # type: ignore[arg-type]
    )
    snapshot = await reader.read_snapshot(WINDOW, NOW, logical_cpu_counts={NODE_A: 4})
    (container,) = snapshot.inference_nodes_by_id[NODE_A].containers
    assert container.container_name == "inference"
    assert container.memory_limit_bytes == 4096
    # On a machine with 4 CPUs: the history's 2.0 and 2.4 CPU seconds per second are
    # 50 % and 60 %; the Redis tail's 2 CPU seconds over 4 s is 0.5, 12.5 %, and 1 over
    # 5 s is 0.2, 5 %. The Redis tail replaces the history's step at end-5.
    assert [(point.timestamp - end, point.value) for point in container.cpu_utilization_percent] == [
        (-30, 50.0),
        (-25, 60.0),
        (-5, 12.5),
        (0, 5.0),
    ]

    # A node that does not report its CPU count shows no CPU share, never one on
    # another scale.
    unknown = await reader.read_snapshot(WINDOW, NOW)
    assert unknown.inference_nodes_by_id[NODE_A].containers[0].cpu_utilization_percent == []
    assert [(point.timestamp - end, point.value) for point in container.memory_used_bytes] == [
        (-30, 100.0),
        (-10, 200.0),
        (-5, 300.0),
        (0, 400.0),
    ]


def _full_window(end: int, step: int, offset_from_start: int = 0, minutes: int = 5) -> list[dict]:
    """A node's Redis window reporting every 3 seconds across the last ``minutes``."""
    first = end - minutes * 60 + offset_from_start
    return [
        {
            **_redis_sample(datetime.fromtimestamp(observed, tz=UTC), 10.0, 100, [("GPU-a", 50.0, 40.0)]),
            "gpu_devices": [
                {
                    "gpu_uuid": "GPU-a",
                    "pci_bus_id": "00000000:01:00.0",
                    "power_usage_watts": 50.0,
                    "temperature_celsius": 40.0,
                    "gpu_utilization_percent": 77.0,
                }
            ],
            "replica_gpu_usage": [
                {
                    "inference_service_replica_id": "rep-1",
                    "gpu_allocations": [
                        {
                            "gpu_uuid": "GPU-a",
                            "sm_utilization_percent": 61.0,
                            "memory_bandwidth_utilization_percent": 33.0,
                        }
                    ],
                }
            ],
        }
        for observed in range(first, end + 1, 3)
    ]


@pytest.mark.asyncio
async def test_a_chart_the_redis_windows_cover_asks_victoria_metrics_nothing() -> None:
    """The 5-minute chart of a node whose window reaches back 5 minutes is drawn from
    Redis alone: the metrics store is not asked."""
    five_minutes = INFERENCE_NODE_USAGE_CHART_WINDOWS.windows[1]
    start, end = window_extent(NOW, five_minutes)
    queries = FakeQueries({})
    reader = InferenceNodeUsageHistoryReader(
        queries,  # type: ignore[arg-type]
        FakeTelemetryWindows({NODE_A: _full_window(end, five_minutes.step_seconds)}),  # type: ignore[arg-type]
    )

    snapshot = await reader.read_snapshot(five_minutes, NOW)

    assert queries.asked == []
    node = snapshot.inference_nodes_by_id[NODE_A]
    assert node.cpu_utilization_percent[0].timestamp == start
    assert node.gpus[0].utilization_percent[-1].value == 77.0


@pytest.mark.asyncio
async def test_a_longer_chart_asks_victoria_metrics_only_for_what_redis_misses() -> None:
    """The 15-minute chart: the history is asked up to where the window begins, never
    for the part the window covers."""
    fifteen_minutes = INFERENCE_NODE_USAGE_CHART_WINDOWS.windows[3]
    start, end = window_extent(NOW, fifteen_minutes)
    window = _full_window(end, fifteen_minutes.step_seconds)
    queries = FakeQueries({})
    reader = InferenceNodeUsageHistoryReader(
        queries,  # type: ignore[arg-type]
        FakeTelemetryWindows({NODE_A: window}),  # type: ignore[arg-type]
    )

    await reader.read_snapshot(fifteen_minutes, NOW)

    first_observed = end - 5 * 60
    assert {asked["start"].timestamp() for asked in queries.asked} == {start}
    (asked_end,) = {asked["end"].timestamp() for asked in queries.asked}
    assert first_observed <= asked_end < first_observed + fifteen_minutes.step_seconds


@pytest.mark.asyncio
async def test_a_gap_in_the_redis_window_is_filled_from_victoria_metrics() -> None:
    """A node that reconnected left a gap in its window: the history fills the gap's
    steps, and Redis keeps every step it has."""
    _start, end = window_extent(NOW, WINDOW)
    base = end - 60
    windows = {
        NODE_A: [
            _redis_sample(datetime.fromtimestamp(base, tz=UTC), 10, 100, []),
            # 40 seconds without a sample: the node was reconnecting.
            _redis_sample(datetime.fromtimestamp(base + 40, tz=UTC), 20, 100, []),
        ]
    }
    history = {
        CPU_UTILIZATION_QUERY: [
            series(
                {"inference_node_id": NODE_A},
                [[base, "1"], [base + 10, "2"], [base + 20, "3"], [base + 40, "4"]],
            )
        ]
    }
    reader = InferenceNodeUsageHistoryReader(
        FakeQueries(history),  # type: ignore[arg-type]
        FakeTelemetryWindows(windows),  # type: ignore[arg-type]
    )

    snapshot = await reader.read_snapshot(WINDOW, NOW)

    points = {point.timestamp - base: point.value for point in snapshot.inference_nodes_by_id[NODE_A].cpu_utilization_percent}
    assert points == {0: 10.0, 10: 2.0, 20: 3.0, 40: 20.0}


@pytest.mark.asyncio
async def test_each_gpu_and_each_replicas_share_of_it_are_drawn() -> None:
    """Per GPU its whole utilization beside its temperature; per replica and GPU the
    SM and memory bandwidth the node attributed to the replica, from both sources."""
    from control_plane.inference_node_usage_history import (
        GPU_UTILIZATION_QUERY,
        REPLICA_GPU_MEMORY_BANDWIDTH_QUERY,
        REPLICA_GPU_SM_QUERY,
    )

    _start, end = window_extent(NOW, WINDOW)
    replica_labels = {"inference_node_id": NODE_A, "inference_service_replica_id": "rep-1", "gpu_uuid": "GPU-a"}
    history = {
        GPU_UTILIZATION_QUERY: [
            series({"inference_node_id": NODE_A, "gpu_uuid": "GPU-a", "pci_bus_id": "00000000:01:00.0"}, [[end - 100, "12"]])
        ],
        REPLICA_GPU_SM_QUERY: [series(replica_labels, [[end - 100, "8"]])],
        REPLICA_GPU_MEMORY_BANDWIDTH_QUERY: [series(replica_labels, [[end - 100, "3"]])],
    }
    reader = InferenceNodeUsageHistoryReader(
        FakeQueries(history),  # type: ignore[arg-type]
        FakeTelemetryWindows({NODE_A: _full_window(end, WINDOW.step_seconds, minutes=1)}),  # type: ignore[arg-type]
    )

    snapshot = await reader.read_snapshot(WINDOW, NOW)

    node = snapshot.inference_nodes_by_id[NODE_A]
    (gpu,) = node.gpus
    assert gpu.utilization_percent[0].value == 12.0
    assert gpu.utilization_percent[-1].value == 77.0
    # The GPU's compute and memory bandwidth by this node's replicas, from the Redis
    # window's replica shares.
    assert gpu.sm_utilization_percent[-1].value == 61.0
    assert gpu.memory_bandwidth_utilization_percent[-1].value == 33.0
    (share,) = node.replica_gpus
    assert (share.inference_service_replica_id, share.gpu_uuid) == ("rep-1", "GPU-a")
    assert [share.sm_utilization_percent[0].value, share.sm_utilization_percent[-1].value] == [8.0, 61.0]
    assert share.memory_bandwidth_utilization_percent[-1].value == 33.0


def test_a_replicas_share_sums_its_processes_and_is_capped_like_the_nodes() -> None:
    """The node writes one series per process a replica's share was attributed
    through; the query sums them per replica and GPU, capped at 100 as the node caps
    the sum it sends live."""
    from control_plane.inference_node_usage_history import REPLICA_GPU_SM_QUERY

    assert REPLICA_GPU_SM_QUERY.startswith("clamp_max(sum by (inference_node_id, inference_service_replica_id, gpu_uuid)")
    assert REPLICA_GPU_SM_QUERY.endswith(", 100)")



def test_a_gpus_compute_sums_its_replicas_shares_capped_at_100() -> None:
    """Two replicas sharing a GPU: the GPU's compute is their sum, never above 100, in
    the Redis window as in the query."""
    from control_plane.inference_node_usage_history import GPU_SM_QUERY, GPU_SM_SERIES

    sample = {
        "replica_gpu_usage": [
            {"inference_service_replica_id": "rep-1", "gpu_allocations": [{"gpu_uuid": "GPU-a", "sm_utilization_percent": 70.0}]},
            {"inference_service_replica_id": "rep-2", "gpu_allocations": [{"gpu_uuid": "GPU-a", "sm_utilization_percent": 50.0}, {"gpu_uuid": "GPU-b", "sm_utilization_percent": 20.0}]},
        ]
    }
    assert GPU_SM_SERIES.sample_values(sample) == {("GPU-a",): 100.0, ("GPU-b",): 20.0}
    assert GPU_SM_QUERY.startswith("clamp_max(sum by (inference_node_id, gpu_uuid)")


@pytest.mark.asyncio
async def test_the_power_axis_sums_the_newest_samples_enforced_limits() -> None:
    """The newest Redis sample's enforced limits shape the axis, so a cap set a moment
    ago shows at once; a node whose newest sample lacks one GPU's limit falls back to
    its peak rather than a sum that leaves that GPU out."""
    end = int(NOW.timestamp()) // WINDOW.step_seconds * WINDOW.step_seconds

    def sample(seconds_before_end: int, limits: list[float | None]) -> dict:
        observed = datetime.fromtimestamp(end - seconds_before_end, tz=UTC)
        return {
            "inference_node_id": NODE_A,
            "observed_at": observed.isoformat().replace("+00:00", "Z"),
            "host": {"cpu_utilization_percent": 1.0, "memory_total_bytes": 1000, "memory_used_bytes": 1},
            "gpu_devices": [
                {"gpu_uuid": f"GPU-{index}", "power_usage_watts": 50.0, "temperature_celsius": 40.0,
                 "power_limit_enforced_watts": limit}
                for index, limit in enumerate(limits)
            ],
        }

    capped = {NODE_A: [sample(9, [600.0, 600.0]), sample(4, [500.0, 500.0])]}
    reader = InferenceNodeUsageHistoryReader(
        FakeQueries({}),  # type: ignore[arg-type]
        FakeTelemetryWindows(capped),  # type: ignore[arg-type]
    )
    snapshot = await reader.read_snapshot(WINDOW, NOW)
    assert snapshot.inference_nodes_by_id[NODE_A].gpu_power_axis_maximum_watts == 1000.0

    partial = {NODE_A: [sample(4, [500.0, None])]}
    reader = InferenceNodeUsageHistoryReader(
        FakeQueries({}),  # type: ignore[arg-type]
        FakeTelemetryWindows(partial),  # type: ignore[arg-type]
    )
    snapshot = await reader.read_snapshot(WINDOW, NOW)
    assert snapshot.inference_nodes_by_id[NODE_A].gpu_power_axis_maximum_watts == 100.0
