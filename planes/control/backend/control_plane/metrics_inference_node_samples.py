"""Whether an inference node's metrics arrive: the newest sample of each family it writes.

An inference node writes its ``onprem_ai_*`` series through vmagent into VictoriaMetrics
(``contracts/metrics.md``). When a chart stays empty or ``InferenceNodeMetricsSilent``
fires, the first question is which of the node's metric families still arrive and since
when the others stopped. This read answers it from the store itself, per family, with
the newest sample's time -- the same question an operator would otherwise put to
VictoriaMetrics directly.

The answer is bounded: one entry per family of the vocabulary below (every family the
node's exposition writes, pinned against the lifecycle manager's source by a test), each
with its newest sample time or None when the store holds no sample of it for this node
in the lookback window, plus any other ``onprem_ai_*`` family the store holds for the
node (a newer node release), capped. A family that is absent is None, never a
placeholder time.
"""

import uuid
from datetime import UTC, datetime
from typing import Annotated, Any

import httpx
from fastapi import APIRouter, Depends, HTTPException, Query, Request
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.database import get_session
from control_plane.metrics_usage import victoria_metrics_or_503
from control_plane.models import InferenceNodeRow
from control_plane.victoria_metrics import USAGE_QUERY_TIMEOUT_SECONDS

router = APIRouter(prefix="/api/v1/time-series", tags=["time series"])

_STRICT = ConfigDict(extra="forbid", strict=True)

#: How far back the newest sample is looked for: the metrics store's default
#: retention, so a family the node stopped writing within it still shows when.
LATEST_SAMPLE_LOOKBACK_DAYS = 30

#: The most families the answer names beyond the vocabulary: a newer node release
#: may write families this control plane does not know, and those are listed too,
#: but never without bound.
UNLISTED_METRIC_FAMILY_LIMIT = 100

#: Every metric family an inference node's exposition writes (``contracts/metrics.md``).
#: A test compares this list with the lifecycle manager's source, so a family the node
#: adds is named here in the same change.
INFERENCE_NODE_METRIC_FAMILIES: tuple[str, ...] = (
    "onprem_ai_gpu_dcgm_reachable",
    "onprem_ai_gpu_ecc_corrected_aggregate_errors_total",
    "onprem_ai_gpu_ecc_corrected_volatile_errors_total",
    "onprem_ai_gpu_ecc_uncorrected_aggregate_errors_total",
    "onprem_ai_gpu_ecc_uncorrected_volatile_errors_total",
    "onprem_ai_gpu_energy_consumed_millijoules_total",
    "onprem_ai_gpu_memory_clock_megahertz",
    "onprem_ai_gpu_memory_temperature_celsius",
    "onprem_ai_gpu_nvlink_active_links",
    "onprem_ai_gpu_nvlink_bytes_per_second",
    "onprem_ai_gpu_nvlink_crc_data_errors_total",
    "onprem_ai_gpu_nvlink_crc_flit_errors_total",
    "onprem_ai_gpu_nvlink_fabric_state",
    "onprem_ai_gpu_nvlink_recovery_errors_total",
    "onprem_ai_gpu_nvlink_replay_errors_total",
    "onprem_ai_gpu_pcie_receive_bytes_per_second",
    "onprem_ai_gpu_pcie_replay_total",
    "onprem_ai_gpu_pcie_transmit_bytes_per_second",
    "onprem_ai_gpu_power_usage_watts",
    "onprem_ai_gpu_row_remapping_corrected_rows_total",
    "onprem_ai_gpu_row_remapping_failure",
    "onprem_ai_gpu_row_remapping_pending",
    "onprem_ai_gpu_row_remapping_uncorrectable_rows_total",
    "onprem_ai_gpu_sm_clock_megahertz",
    "onprem_ai_gpu_temperature_celsius",
    "onprem_ai_gpu_throttle_reasons_bitmask",
    "onprem_ai_gpu_utilization_percent",
    "onprem_ai_gpu_vram_total_bytes",
    "onprem_ai_gpu_vram_used_bytes",
    "onprem_ai_gpu_vram_used_other_bytes",
    "onprem_ai_gpu_xid_error_code",
    "onprem_ai_inference_node_cpu_utilization_percent",
    "onprem_ai_inference_node_event_stream_delivery_failing",
    "onprem_ai_inference_node_event_stream_oldest_undelivered_age_seconds",
    "onprem_ai_inference_node_event_stream_set_aside_events",
    "onprem_ai_inference_node_event_stream_undelivered_events",
    "onprem_ai_inference_node_filesystem_available_bytes",
    "onprem_ai_inference_node_filesystem_inodes_free",
    "onprem_ai_inference_node_filesystem_inodes_total",
    "onprem_ai_inference_node_filesystem_total_bytes",
    "onprem_ai_inference_node_filesystem_used_bytes",
    "onprem_ai_inference_node_inference_api_tunnel_sessions_ended_total",
    "onprem_ai_inference_node_log_records_total",
    "onprem_ai_inference_node_memory_total_bytes",
    "onprem_ai_inference_node_memory_used_bytes",
    "onprem_ai_inference_node_process_start_time_seconds",
    "onprem_ai_inference_service_replica_container_cpu_throttled_seconds_total",
    "onprem_ai_inference_service_replica_container_cpu_usage_seconds_total",
    "onprem_ai_inference_service_replica_container_disk_read_bytes_total",
    "onprem_ai_inference_service_replica_container_disk_written_bytes_total",
    "onprem_ai_inference_service_replica_container_memory_limit_bytes",
    "onprem_ai_inference_service_replica_container_memory_limit_hits_total",
    "onprem_ai_inference_service_replica_container_memory_used_bytes",
    "onprem_ai_inference_service_replica_container_network_drops_total",
    "onprem_ai_inference_service_replica_container_network_errors_total",
    "onprem_ai_inference_service_replica_container_network_receive_bytes_total",
    "onprem_ai_inference_service_replica_container_network_transmit_bytes_total",
    "onprem_ai_inference_service_replica_container_oom_kills_total",
    "onprem_ai_inference_service_replica_container_tasks",
    "onprem_ai_inference_service_replica_engine_accepted_draft_tokens_total",
    "onprem_ai_inference_service_replica_engine_draft_tokens_total",
    "onprem_ai_inference_service_replica_engine_generated_tokens_total",
    "onprem_ai_inference_service_replica_engine_kv_cache_capacity_tokens",
    "onprem_ai_inference_service_replica_engine_kv_cache_utilization",
    "onprem_ai_inference_service_replica_engine_metrics_read_failures_total",
    "onprem_ai_inference_service_replica_engine_preemptions_total",
    "onprem_ai_inference_service_replica_engine_prompt_tokens_total",
    "onprem_ai_inference_service_replica_engine_requests_running",
    "onprem_ai_inference_service_replica_engine_requests_waiting",
    "onprem_ai_inference_service_replica_gpu_decoder_utilization_percent",
    "onprem_ai_inference_service_replica_gpu_encoder_utilization_percent",
    "onprem_ai_inference_service_replica_gpu_memory_bandwidth_utilization_percent",
    "onprem_ai_inference_service_replica_gpu_sm_utilization_percent",
    "onprem_ai_inference_service_replica_gpu_vram_used_bytes",
    "onprem_ai_inference_service_replica_health_check_duration_seconds",
)


class InferenceNodeMetricFamilySample(BaseModel):
    """One metric family of the node and when the store last received a sample of it."""

    model_config = _STRICT

    metric_family: str
    # The newest sample's time across the family's series for this node; None when the
    # store holds none in the lookback window.
    latest_sample_at: datetime | None
    # False for a family this control plane does not know (a newer node release).
    listed_in_metrics_contract: bool


class InferenceNodeLatestSampleTimesResponse(BaseModel):
    """The node's metric families with their newest sample time, and the window looked at."""

    model_config = _STRICT

    inference_node_id: uuid.UUID
    lookback_days: int
    metric_families: list[InferenceNodeMetricFamilySample]
    # How many families beyond the vocabulary the store held and the answer left out.
    unlisted_metric_families_omitted: int


def latest_sample_times_query(inference_node_id: uuid.UUID) -> str:
    """One instant query: per family, the newest raw sample's time for this node.

    ``tlast_over_time`` answers the last sample's timestamp as the value; it drops the
    metric name, which ``keep_metric_names`` keeps so ``max by (__name__)`` can fold a
    family's series (per GPU, per container) into one time. The id is a parsed UUID,
    so nothing an agent types reaches the query text unparsed.
    """
    selector = f'{{__name__=~"onprem_ai_.+",inference_node_id="{inference_node_id}"}}'
    return (
        f"max by (__name__) (tlast_over_time({selector}[{LATEST_SAMPLE_LOOKBACK_DAYS}d]) "
        "keep_metric_names)"
    )


def latest_sample_times_from_result(result: list[dict[str, Any]]) -> dict[str, datetime]:
    """The family to newest-sample map of an instant-query answer.

    A series whose shape is not a named family with a numeric time is a broken answer
    from the store, and raises with the series rather than being dropped.
    """
    latest: dict[str, datetime] = {}
    for series in result:
        metric_family = series.get("metric", {}).get("__name__")
        value = series.get("value")
        if not (isinstance(metric_family, str) and isinstance(value, list) and len(value) == 2):
            raise RuntimeError(
                f"VictoriaMetrics answered a series without a metric name or value: {series!r:.300}"
            )
        try:
            moment = datetime.fromtimestamp(float(value[1]), tz=UTC)
        except (TypeError, ValueError, OSError) as error:
            raise RuntimeError(
                f"VictoriaMetrics answered {value[1]!r} as the newest sample time of "
                f"{metric_family} ({type(error).__name__}: {error})"
            ) from error
        latest[metric_family] = moment
    return latest


def inference_node_metric_family_samples(
    inference_node_id: uuid.UUID, latest: dict[str, datetime]
) -> InferenceNodeLatestSampleTimesResponse:
    """The bounded answer: every vocabulary family, then the unlisted ones, capped."""
    listed = [
        InferenceNodeMetricFamilySample(
            metric_family=metric_family,
            latest_sample_at=latest.get(metric_family),
            listed_in_metrics_contract=True,
        )
        for metric_family in INFERENCE_NODE_METRIC_FAMILIES
    ]
    unlisted_names = sorted(set(latest) - set(INFERENCE_NODE_METRIC_FAMILIES))
    unlisted = [
        InferenceNodeMetricFamilySample(
            metric_family=metric_family,
            latest_sample_at=latest[metric_family],
            listed_in_metrics_contract=False,
        )
        for metric_family in unlisted_names[:UNLISTED_METRIC_FAMILY_LIMIT]
    ]
    return InferenceNodeLatestSampleTimesResponse(
        inference_node_id=inference_node_id,
        lookback_days=LATEST_SAMPLE_LOOKBACK_DAYS,
        metric_families=listed + unlisted,
        unlisted_metric_families_omitted=max(0, len(unlisted_names) - UNLISTED_METRIC_FAMILY_LIMIT),
    )


@router.get(
    "/inference-nodes/list-latest-sample-times",
    summary="List the newest metric sample time per metric family of one inference node",
    **shared_with_agents(),
)
async def list_inference_node_latest_sample_times(
    request: Request,
    database_session: Annotated[AsyncSession, Depends(get_session)],
    inference_node_id: Annotated[
        uuid.UUID,
        Query(
            description=(
                "The inference node whose metric families are listed, as a UUID string; "
                "the ids come from GET /api/v1/inference-nodes/list."
            )
        ),
    ],
    _user: None = Depends(require_permission(Permission.METRICS_READ)),
) -> InferenceNodeLatestSampleTimesResponse:
    """Whether an inference node's metrics arrive: each metric family it writes, with the
    time of the newest sample the metrics database holds for it.

    Read-only. One entry per metric family the node's metrics contract names (GPU, host,
    filesystem, container, replica, and event stream families), with latest_sample_at
    null when the database holds no sample of that family for this node in the last
    lookback_days days -- a GPU family stays null on a node without GPUs, a container
    family on a node running no replica. Families the database holds for the node that
    the contract does not name (a newer node release) follow with
    listed_in_metrics_contract false, at most 100, the rest counted in
    unlisted_metric_families_omitted. Families that stopped a while ago while others are
    current point at the node's exporter or a GPU; every family old or null points at
    the node's metrics connection (its victoria_metrics_connection in
    GET /api/v1/inference-nodes/list). Refused with 404 for an inference node id the
    control plane does not know, 503 when no metrics database is configured, and 502
    with the database's own reason when it cannot be read.
    """
    if await database_session.get(InferenceNodeRow, inference_node_id) is None:
        raise HTTPException(
            status_code=404,
            detail=(
                f"No inference node {inference_node_id} is registered with the control "
                "plane; the ids come from GET /api/v1/inference-nodes/list "
                "(include_removed=true also lists removed ones)."
            ),
        )
    queries = victoria_metrics_or_503(request)
    try:
        result = await queries.instant_query(
            latest_sample_times_query(inference_node_id), timeout=USAGE_QUERY_TIMEOUT_SECONDS
        )
        latest = latest_sample_times_from_result(result)
    except (RuntimeError, httpx.HTTPError) as error:
        raise HTTPException(
            status_code=502,
            detail=f"The metrics database could not be read ({type(error).__name__}): {error}",
        ) from error
    return inference_node_metric_family_samples(inference_node_id, latest)
