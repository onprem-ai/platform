"""The gateway's own poll of each engine's KV cache utilization and capacity.

Every routable replica sits behind an engine that exposes a Prometheus metrics
endpoint on its serving port, and the inference API tunnel already carries
arbitrary paths to exactly that port. So the gateway polls ``GET /metrics``
through the tunnel it routes requests through -- no second connection, no
inbound reach into an inference node -- reads the engine's own KV cache
utilization gauge, and re-exposes it as
``onprem_ai_api_gateway_backend_kv_cache_utilization`` for the control plane's Usage page
and for the routing decisions that will read the in-process snapshot. The same
exposition states the size of the engine's KV cache pool, which the poll
re-exposes as ``onprem_ai_api_gateway_backend_kv_cache_capacity_tokens``: vLLM states it
as ``num_gpu_blocks`` times ``block_size`` on its ``vllm:cache_config_info``
info gauge, SGLang as its ``sglang:max_total_num_tokens`` gauge. The poll also
re-exposes the engine's own request figures, which only the engine knows: the
requests it runs and queues, its preemptions, and the tokens its speculative
decoding drafted and accepted (the ``..._FAMILIES`` below).

What a poll refuses to do is invent a value. Each series is set only for a
value the engine actually stated: an engine that states no KV cache family (a
passthrough-only service, a non-LLM engine) gets no utilization series, an engine
that states no capacity (a vLLM engine that has not sized its cache yet) gets
no capacity series, and a failed poll removes all of the replica's series
rather than freezing or zeroing them: absent means unknown, and the
poll-failure counter says why. This is the same absent-never-means-zero rule
the inference nodes' own exposition follows.
"""

from __future__ import annotations

import asyncio
import logging
import math
import re
from collections.abc import Mapping
from dataclasses import dataclass

from prometheus_client import Gauge

from api_gateway.gateway_metrics import EngineReading, GatewayMetrics
from api_gateway.tunnel import (
    ConnectedInferenceNode,
    GatewayRoute,
    InferenceTunnelRegistry,
)

logger = logging.getLogger("uvicorn.error")

#: Seconds between polls when the deployment does not say otherwise. The metrics
#: pusher's own interval is the reference: a utilization gauge that moves on the
#: same cadence the rest of the gateway's series do reads consistently upstream.
DEFAULT_POLL_INTERVAL_SECONDS = 15.0

#: The engine metric families that carry KV cache utilization, in the order a
#: poll tries them. These are the engines' own names, not this platform's
#: vocabulary: vLLM renamed ``kv_cache_usage_perc`` to ``gpu_cache_usage_perc``
#: and both spellings are in the fleet, and SGLang calls it ``token_usage``. A poll takes
#: the first family the exposition states.
KV_CACHE_METRIC_FAMILIES: tuple[str, ...] = (
    "vllm:kv_cache_usage_perc",
    "vllm:gpu_cache_usage_perc",
    "sglang:token_usage",
)

#: The vLLM info gauge whose labels state the KV cache pool's geometry:
#: ``num_gpu_blocks`` blocks of ``block_size`` tokens each.
VLLM_CACHE_CONFIG_INFO_FAMILY = "vllm:cache_config_info"

#: The SGLang gauge whose value is the KV cache pool's size in tokens.
SGLANG_MAX_TOTAL_NUM_TOKENS_FAMILY = "sglang:max_total_num_tokens"

#: The engines' own names of the request figures, in the order a poll tries them. SGLang
#: calls a preemption a retraction, and states no count of drafted or accepted tokens
#: (only a ratio over its last few steps), so its replicas carry no such series.
REQUESTS_RUNNING_FAMILIES = ("vllm:num_requests_running", "sglang:num_running_reqs")
REQUESTS_WAITING_FAMILIES = ("vllm:num_requests_waiting", "sglang:num_queue_reqs")
PREEMPTIONS_FAMILIES = ("vllm:num_preemptions_total", "sglang:num_retracted_requests_total")
DRAFT_TOKENS_FAMILIES = ("vllm:spec_decode_num_draft_tokens_total",)
ACCEPTED_DRAFT_TOKENS_FAMILIES = ("vllm:spec_decode_num_accepted_tokens_total",)

#: One ``name="value"`` pair of a Prometheus label block; the value keeps its
#: exposition escaping, which no label this parser reads carries.
_LABEL_PAIR = re.compile(r'([A-Za-z_][A-Za-z0-9_]*)="((?:[^"\\]|\\.)*)"')

#: How many bytes of an engine's metrics exposition one poll reads. The
#: expositions are small, and a poll that reads past this bound is looking at an
#: endpoint that is not a metrics endpoint; the response is dropped and the
#: failure counted rather than buffering whatever came back.
MAX_EXPOSITION_BYTES = 1024 * 1024

#: How long one replica's poll may take, end to end. The tunnel's own request
#: timeout is minutes long because inference requests legitimately are; a
#: metrics read is not, and a replica whose engine stopped answering must not
#: hold a poll (and its request slot) open that long.
POLL_DEADLINE_SECONDS = 10.0


@dataclass(frozen=True)
class ReplicaKvCacheUtilization:
    """One replica's utilization reading, with the identity the gauge carries."""

    inference_node_id: str
    routing_model_id: str
    inference_service_id: str
    inference_service_replica_id: str
    utilization: float


@dataclass(frozen=True)
class ReplicaKvCacheCapacity:
    """One replica's KV cache capacity reading, with the identity the gauge carries."""

    inference_node_id: str
    routing_model_id: str
    inference_service_id: str
    inference_service_replica_id: str
    kv_cache_capacity_tokens: int


def _stated_family_lines(exposition: str, family: str) -> list[tuple[str, str]]:
    """Every sample line of ``family``, as ``(line, remainder after the name)``.

    The name match is anchored -- the family name followed by a label block or
    a space -- so a family whose name merely starts with ``family`` is not it.
    """
    stated: list[tuple[str, str]] = []
    for raw_line in exposition.splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#") or not line.startswith(family):
            continue
        remainder = line[len(family) :]
        if remainder[:1] not in ("{", " "):
            continue
        stated.append((line, remainder))
    return stated


def parse_kv_cache_utilization(exposition: str) -> float | None:
    """The first KV cache utilization value an engine's exposition states.

    ``None`` when the exposition states none of the families: that is an engine
    without a KV cache to report, and it gets no series -- never a zero that
    would read as "empty cache". Families are tried in ``KV_CACHE_METRIC_
    FAMILIES`` order, so an engine that states two spellings reports the one
    the order names, not whichever line came first. The name match is anchored
    (the family name followed by a label block or a space) so a family whose
    name merely starts with a known one cannot be mistaken for it.
    """
    for family in KV_CACHE_METRIC_FAMILIES:
        for line, remainder in _stated_family_lines(exposition, family):
            fields = remainder.split()
            if not fields:
                continue
            try:
                return float(fields[-1])
            except ValueError:
                logger.warning(
                    "An engine's %s line carries a value that is not a number: %r",
                    family,
                    line,
                )
                return None
    return None


def parse_kv_cache_capacity_tokens(exposition: str) -> int | None:
    """The KV cache pool size, in tokens, an engine's exposition states.

    vLLM is tried first: its ``vllm:cache_config_info`` line states the size as the
    label ``kv_cache_size_tokens``. A vLLM without that label states the pool's
    geometry only, and the capacity is ``num_gpu_blocks`` times ``block_size``; that
    product is too large for a model whose layers keep several caches, which share
    the blocks, so the stated size always goes first. Before the engine profiled its memory, ``num_gpu_blocks``
    is the string ``None`` -- the engine's own "not sized yet", so there is no
    value. SGLang is tried next: ``sglang:max_total_num_tokens`` states the
    capacity as its value. The first family stated decides; ``None`` when none
    is stated or the stated value is not a number (logged with the line) --
    never a zero that would read as "no cache".
    """
    for line, remainder in _stated_family_lines(exposition, VLLM_CACHE_CONFIG_INFO_FAMILY):
        return _vllm_capacity_tokens(line, remainder)
    for line, remainder in _stated_family_lines(exposition, SGLANG_MAX_TOTAL_NUM_TOKENS_FAMILY):
        fields = remainder.split()
        if not fields:
            continue
        try:
            value = float(fields[-1])
        except ValueError:
            value = math.nan
        if not math.isfinite(value):
            logger.warning(
                "An engine's %s line carries a value that is not a number: %r",
                SGLANG_MAX_TOTAL_NUM_TOKENS_FAMILY,
                line,
            )
            return None
        return int(value)
    return None


def parse_engine_figure(exposition: str, families: tuple[str, ...]) -> float | None:
    """One request figure of an engine: the sum of the first family it states.

    An engine that runs several schedulers (vLLM's data parallel ranks, SGLang's) states
    one line for each, and the replica's figure is all of them together. ``None`` when no
    family is stated, or when a line's value is not a number (logged with the line): a
    sum that leaves one out would be a wrong number, not a smaller one.
    """
    for family in families:
        lines = _stated_family_lines(exposition, family)
        if not lines:
            continue
        total = 0.0
        for line, remainder in lines:
            # The value is the first field after the labels; a timestamp may follow it.
            fields = remainder[remainder.rfind("}") + 1 :].split()
            try:
                value = float(fields[0]) if fields else math.nan
            except ValueError:
                value = math.nan
            if not math.isfinite(value):
                logger.warning(
                    "An engine's %s line carries a value that is not a number: %r", family, line
                )
                return None
            total += value
        return total
    return None


def _vllm_capacity_tokens(line: str, remainder: str) -> int | None:
    """The capacity one ``vllm:cache_config_info`` line states: ``kv_cache_size_tokens``,
    or ``num_gpu_blocks`` times ``block_size`` where the engine has no such label."""
    label_block = remainder[1 : remainder.rfind("}")] if remainder.startswith("{") else ""
    labels = dict(_LABEL_PAIR.findall(label_block))
    num_gpu_blocks = labels.get("num_gpu_blocks")
    if num_gpu_blocks == "None":
        # The engine has not profiled its memory yet: no capacity to state.
        return None
    size_tokens = labels.get("kv_cache_size_tokens")
    if size_tokens is not None and size_tokens.isdecimal():
        return int(size_tokens)
    block_size = labels.get("block_size")
    if (
        num_gpu_blocks is not None
        and block_size is not None
        and num_gpu_blocks.isdecimal()
        and block_size.isdecimal()
    ):
        return int(num_gpu_blocks) * int(block_size)
    logger.warning(
        "An engine's %s line carries no num_gpu_blocks and block_size that are both a "
        "number: %r",
        VLLM_CACHE_CONFIG_INFO_FAMILY,
        line,
    )
    return None


type _ReplicaReadings = tuple[
    ReplicaKvCacheUtilization | None, ReplicaKvCacheCapacity | None, EngineReading
]


class BackendKvCacheCollector:
    """Poll every routable replica's engine for KV cache utilization, on an interval."""

    def __init__(
        self,
        *,
        registry: InferenceTunnelRegistry,
        metrics: GatewayMetrics,
        interval_seconds: float = DEFAULT_POLL_INTERVAL_SECONDS,
    ) -> None:
        self._registry = registry
        self._metrics = metrics
        self._interval_seconds = interval_seconds
        self._latest: dict[str, ReplicaKvCacheUtilization] = {}
        self._latest_capacity: dict[str, ReplicaKvCacheCapacity] = {}

    def utilization_snapshot(self) -> dict[str, ReplicaKvCacheUtilization]:
        """The most recent reading per inference service replica id, keyed for routing.

        A routing decision joins this by ``inference_service_replica_id``
        through the route it holds. Only replicas whose last poll succeeded are
        present: an absent entry is an unknown utilization, and the routing
        decision that cannot bear an unknown must say so, not read a stale
        number as fresh. A replica whose engine states a capacity but no
        utilization is absent here too: its capacity is not a utilization.
        """
        return dict(self._latest)

    async def poll_once(self) -> None:
        """Poll every routable replica once, then reconcile the gauges and snapshots.

        Every poll runs concurrently: a replica whose engine stopped answering
        must not delay the others' readings by its own deadline. A replica that
        left the route table mid-poll, or whose poll failed, is absent from the
        reconciled gauge until a later poll answers for it.
        """
        pairs = await self._registry.routable_replicas()
        if not pairs:
            self._reconcile({}, {}, [])
            return
        results = await asyncio.gather(
            *(self._poll_replica(route, connection) for route, connection in pairs),
            return_exceptions=True,
        )
        current: dict[str, ReplicaKvCacheUtilization] = {}
        current_capacity: dict[str, ReplicaKvCacheCapacity] = {}
        current_engine_readings: list[EngineReading] = []
        for (route, _connection), result in zip(pairs, results, strict=True):
            if isinstance(result, BaseException):
                # A poll that raised is a defect in this collector's own loop,
                # not an engine's answer; it is logged whole and counted like
                # any other failed poll so the replica's absence stays explained.
                self._count_poll_failure(route)
                logger.error(
                    "Polling replica %s of inference service %s for KV cache "
                    "utilization raised (%s): %s -- the replica's utilization and "
                    "capacity series are absent until a poll succeeds",
                    route.inference_service_replica_id,
                    route.inference_service_id,
                    type(result).__name__,
                    result,
                )
            elif result is not None:
                utilization, capacity, engine_reading = result
                replica_id = route.inference_service_replica_id
                if utilization is not None:
                    current[replica_id] = utilization
                if capacity is not None:
                    current_capacity[replica_id] = capacity
                if engine_reading.states_a_figure():
                    current_engine_readings.append(engine_reading)
        self._reconcile(current, current_capacity, current_engine_readings)

    async def run(self) -> None:
        """Poll every interval until cancelled."""
        while True:
            await asyncio.sleep(self._interval_seconds)
            await self.poll_once()

    async def _poll_replica(
        self, route: GatewayRoute, connection: ConnectedInferenceNode
    ) -> _ReplicaReadings | None:
        """One replica's poll: read its engine's exposition, return its readings.

        ``None`` means the poll failed (the reason was counted and logged here)
        and the replica gets no series. Otherwise each reading is present only
        for a value the engine actually stated: a ``None`` utilization or
        capacity is the engine's own statement that it has none, counted
        nowhere.
        """
        try:
            return await asyncio.wait_for(
                self._read_utilization(route, connection), timeout=POLL_DEADLINE_SECONDS
            )
        except Exception as error:  # noqa: BLE001 -- the reason is preserved verbatim below
            # Deliberately broad: a poll can fail in any way an engine or the tunnel can
            # fail (a refused forward, a broken stream, a deadline), and one failed poll
            # must never stop the others or the interval -- the reason travels whole into
            # the log line and the failure counter, which is what makes the replica's
            # absence from the gauge explained rather than silent.
            if isinstance(error, TimeoutError):
                self._count_poll_timeout(route)
            else:
                self._count_poll_failure(route)
            logger.warning(
                "Polling replica %s of inference service %s for KV cache utilization "
                "failed (%s): %s -- the replica's utilization and capacity series are "
                "absent until a poll succeeds",
                route.inference_service_replica_id,
                route.inference_service_id,
                type(error).__name__,
                error,
            )
            return None

    async def _read_utilization(
        self, route: GatewayRoute, connection: ConnectedInferenceNode
    ) -> _ReplicaReadings:
        """The poll's own steps, separated from its error handling for a clear stack."""
        # The engine's metrics answer on any of its ports, so the poll goes to the
        # replica's main API: OpenAI's, else Anthropic's, else its passthrough API's.
        # A model served only through a passthrough API (speech-to-text, for example)
        # has no OpenAI port, and is polled all the same.
        response_head, response_body = await self._registry.forward(
            route,
            connection,
            method="GET",
            path="/metrics",
            headers=[],
            body=b"",
            client_request=False,
            upstream=route.main_upstream(),
        )
        # The body iterator owns the request's slot on the session until it is closed:
        # an early return or raise must close it, or every refused poll leaks one slot
        # and the session eventually has none left for client requests.
        try:
            if response_head.status_code != 200:
                raise ValueError(
                    f"The replica's metrics endpoint answered HTTP {response_head.status_code} "
                    "rather than 200"
                )
            body = bytearray()
            async for chunk in response_body:
                body.extend(chunk)
                if len(body) > MAX_EXPOSITION_BYTES:
                    raise ValueError(
                        f"The metrics exposition exceeded the {MAX_EXPOSITION_BYTES}-byte "
                        "bound a poll reads"
                    )
        finally:
            await response_body.aclose()
        exposition = body.decode("utf-8", errors="replace")
        # An engine that states no KV cache family, or no capacity, has none to
        # report: not a failure, no counter, no warning. The gauge simply carries
        # no series for this replica, which is the engine's own statement.
        utilization = parse_kv_cache_utilization(exposition)
        capacity_tokens = parse_kv_cache_capacity_tokens(exposition)
        return (
            None
            if utilization is None
            else ReplicaKvCacheUtilization(
                inference_node_id=route.inference_node_id,
                routing_model_id=route.routing_model_id,
                inference_service_id=route.inference_service_id,
                inference_service_replica_id=route.inference_service_replica_id,
                utilization=utilization,
            ),
            None
            if capacity_tokens is None
            else ReplicaKvCacheCapacity(
                inference_node_id=route.inference_node_id,
                routing_model_id=route.routing_model_id,
                inference_service_id=route.inference_service_id,
                inference_service_replica_id=route.inference_service_replica_id,
                kv_cache_capacity_tokens=capacity_tokens,
            ),
            EngineReading(
                inference_node_id=route.inference_node_id,
                routing_model_id=route.routing_model_id,
                inference_service_id=route.inference_service_id,
                inference_service_replica_id=route.inference_service_replica_id,
                requests_running=parse_engine_figure(exposition, REQUESTS_RUNNING_FAMILIES),
                requests_waiting=parse_engine_figure(exposition, REQUESTS_WAITING_FAMILIES),
                preemptions_total=parse_engine_figure(exposition, PREEMPTIONS_FAMILIES),
                draft_tokens_total=parse_engine_figure(exposition, DRAFT_TOKENS_FAMILIES),
                accepted_draft_tokens_total=parse_engine_figure(
                    exposition, ACCEPTED_DRAFT_TOKENS_FAMILIES
                ),
            ),
        )

    def _reconcile(
        self,
        current: dict[str, ReplicaKvCacheUtilization],
        current_capacity: dict[str, ReplicaKvCacheCapacity],
        current_engine_readings: list[EngineReading],
    ) -> None:
        """Make the gauges and the snapshots hold exactly the replicas that answered.

        A replica that left the route table, or whose poll failed, or whose
        engine no longer states a value, has that gauge's series removed:
        unknown is absent, never zero and never a frozen stale value.
        ``prometheus_client`` keeps label children until they are removed
        explicitly, so without this a replica that disappeared would keep
        reporting its last reading forever.
        """
        gauge = self._metrics.backend_kv_cache_utilization
        for reading in current.values():
            gauge.labels(
                reading.inference_node_id,
                reading.routing_model_id,
                reading.inference_service_id,
                reading.inference_service_replica_id,
            ).set(reading.utilization)
        _remove_departed(gauge, self._latest, current)
        self._latest = current

        capacity_gauge = self._metrics.backend_kv_cache_capacity_tokens
        for capacity in current_capacity.values():
            capacity_gauge.labels(
                capacity.inference_node_id,
                capacity.routing_model_id,
                capacity.inference_service_id,
                capacity.inference_service_replica_id,
            ).set(capacity.kv_cache_capacity_tokens)
        _remove_departed(capacity_gauge, self._latest_capacity, current_capacity)
        self._latest_capacity = current_capacity
        self._metrics.backend_engine_readings.replace(current_engine_readings)

    def _count_poll_failure(self, route: GatewayRoute) -> None:
        self._metrics.backend_kv_cache_poll_failures_total.labels(
            route.inference_node_id,
            route.routing_model_id,
            route.inference_service_id,
            route.inference_service_replica_id,
        ).inc()

    def _count_poll_timeout(self, route: GatewayRoute) -> None:
        self._metrics.backend_kv_cache_poll_timeouts_total.labels(
            route.inference_node_id,
            route.routing_model_id,
            route.inference_service_id,
            route.inference_service_replica_id,
        ).inc()


def _remove_departed(
    gauge: Gauge,
    previous: Mapping[str, ReplicaKvCacheUtilization | ReplicaKvCacheCapacity],
    current: Mapping[str, ReplicaKvCacheUtilization | ReplicaKvCacheCapacity],
) -> None:
    """Remove the label child of every replica read last poll but not this one."""
    for replica_id, reading in previous.items():
        if replica_id not in current:
            try:
                gauge.remove(
                    reading.inference_node_id,
                    reading.routing_model_id,
                    reading.inference_service_id,
                    reading.inference_service_replica_id,
                )
            except KeyError:
                # Already absent from the registry's children -- nothing to remove.
                pass


__all__ = [
    "DEFAULT_POLL_INTERVAL_SECONDS",
    "KV_CACHE_METRIC_FAMILIES",
    "SGLANG_MAX_TOTAL_NUM_TOKENS_FAMILY",
    "VLLM_CACHE_CONFIG_INFO_FAMILY",
    "BackendKvCacheCollector",
    "ReplicaKvCacheCapacity",
    "ReplicaKvCacheUtilization",
    "parse_engine_figure",
    "parse_kv_cache_capacity_tokens",
    "parse_kv_cache_utilization",
]
