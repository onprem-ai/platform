"""The /status page's events timeline: what happened, lined up with the uptime bars.

One read, ``timeline``, answers the page's event lanes on the same segment grid the
uptime bars use (``service_uptime.segment_grid``), so an outage segment and the
restart that caused it sit in the same column. Every event comes from a record
or a series that already exists; none is invented here:

- Operator actions -- deploy, redeploy, restart, undeploy, and the refused or failed attempts
  at them -- from the audit trail (``control_plane_audit_log``, PostgreSQL), each with
  its record: who acted, from which address, the outcome and its reason, the deploy
  profile, and where the replicas run. A record that names no routing model has no
  model lane and is not drawn. Planned maintenance and start-up windows, which the
  outages are judged by, still read the ``onprem_ai_control_plane_operator_action`` series
  (VictoriaMetrics), the samples the smoke outage rule suppresses on.
- Outages and recoveries, derived from the smoke checks (the
  ``onprem_ai_control_plane_smoke_test_*`` series, VictoriaMetrics): an outage starts at the
  first of ``OUTAGE_CONSECUTIVE_FAILURES`` failed checks in a row on a model that
  served since its last deploy, outside planned maintenance, and ends at
  the model's next passing check. Its message names the first failed check's reason;
  the complete error message is in the failed-checks list (``smoke_test_failures``).
- Model start failures: a replica event into the FAILED phase, as the inference
  node reported it (PostgreSQL), with the error report the node wrote.
- Inference node connections lost and restored, from the node's connection
  sessions (PostgreSQL), with the error report written for a failed one.
- Machine restart streaks, from the streak's error report (PostgreSQL), at its
  newest restart with the count ("Machine restarted ×3 while loading qwen").
- GPU and inference node alerts, from the ALERTS series vmalert writes into
  VictoriaMetrics -- the durable alert history. Only the rules in
  ``ALERT_TIMELINE_ENTRIES`` appear; the rest stay on the Alerts page.

Lanes: ``inference`` (every model's events), ``gpu``, ``inference-nodes``, and one
``model:<routing_model_id>`` lane per model. A lane whose source could not be read
says why (``unavailable_reason`` when the lane has no other source, ``partial_reason``
when it still shows what the other sources gave), so an empty lane never reads as
"nothing happened" when the truth is "could not ask".

``timeline/gpu-sensors`` answers the event dialog's GPU readings: the GPU's sensor
values at an event's moment, each with the verdict the alert rules' thresholds give.
"""

import asyncio
import logging
import uuid
from datetime import UTC, datetime, timedelta

import httpx
import sqlalchemy as sa
from fastapi import APIRouter, Depends, HTTPException, Query, Request
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import replaced_for_agents, shared_with_agents
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.replica_deploy_records import NO_DEPLOY_RECORD, deployed_models_of_replicas
from control_plane.database import get_session
from control_plane.inference_service_replica_ingest import FAILED_REPLICA_PHASE
from control_plane.error_reports.domain import INFERENCE_NODE_PLANE
from control_plane.machine_restarts import (
    MACHINE_RESTART_STREAK_REPORT_CODES,
    machine_restart_event_title,
    machine_restart_streak_of,
)
from control_plane.models import (
    ErrorReportRow,
    ControlPlaneAuditLogRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
    ObservedInferenceServiceReplicaEventRow,
)
from control_plane.service_uptime import (
    OperatorActions,
    SegmentGrid,
    SurfaceStarts,
    maintenance_windows,
    read_last_pass_before,
    read_operator_actions,
    read_start_moments,
    resolve_segment_minutes_or_raise,
    segment_grid,
)
from control_plane.settings_api import read_stored_timezone
from control_plane.smoke_test_reasons import UNSENT_ON_PURPOSE_REASONS
from control_plane.smoke_test_checks import (
    SmokeTestCheck,
    SmokeTestChecksUnavailable,
    read_smoke_test_checks,
)
from control_plane.stored_moments import as_utc
from control_plane.victoria_metrics import (
    SETTLED_DATA_LATENCY_OFFSET,
    VictoriaMetricsQueries,
    get_victoria_metrics_queries,
)
from control_plane.admin_ui import admin_ui

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/service-uptime", tags=["service uptime"])

_STRICT = ConfigDict(extra="forbid", strict=True)

#: How many failed checks in a row, outside planned maintenance, make an outage on the
#: timeline. The smoke test runs once a minute, so three is three minutes of a model
#: that does not answer; one failed check stays in the failed-checks list and the
#: bars, where a blip belongs.
OUTAGE_CONSECUTIVE_FAILURES = 3

#: The most events one read returns, newest first. Thirty days of a flapping model can
#: produce thousands; past this the lanes say so rather than drawing a partial truth.
MAX_TIMELINE_EVENTS = 2000

LANE_INFERENCE = "inference"
LANE_GPU = "gpu"
LANE_INFERENCE_NODES = "inference-nodes"
_LANE_LABELS = {
    LANE_INFERENCE: "Inference",
    LANE_GPU: "GPU",
    LANE_INFERENCE_NODES: "Inference nodes",
}


def model_lane_id(routing_model_id: str) -> str:
    return f"model:{routing_model_id}"


#: Severity vocabulary the page colours by: a failure, a warning, a return to
#: normal, an operator's own action, and a plain fact.
SEVERITIES = ("critical", "warning", "recovered", "action", "info")

#: The audited operator actions the timeline draws, and each one's title by outcome.
#: A refused or failed attempt is drawn too: an operator tried, and what stopped them
#: is part of the story of the model's lane.
_AUDIT_ACTION_TITLES: dict[str, dict[str, str]] = {
    "inference-service.deploy": {
        "succeeded": "Deployed",
        "refused": "Deploy refused",
        "failed": "Deploy failed",
    },
    "inference-service.redeploy": {
        "succeeded": "Redeployed",
        "refused": "Redeploy refused",
        "failed": "Redeploy failed",
    },
    "inference-service.redeploy-renamed-model-weights": {
        "succeeded": "Redeployed",
        "refused": "Redeploy refused",
        "failed": "Redeploy failed",
    },
    "inference-service.set-replicas": {
        "succeeded": "Replicas changed",
        "refused": "Change of replicas refused",
        "failed": "Change of replicas failed",
    },
    "inference-service-replica.restart": {
        "succeeded": "Restarted",
        "refused": "Restart refused",
        "failed": "Restart failed",
    },
    "inference-service-replica.undeploy": {
        "succeeded": "Replica undeployed",
        "refused": "Replica undeploy refused",
        "failed": "Replica undeploy failed",
    },
    "inference-service.undeploy": {
        "succeeded": "Undeployed",
        "refused": "Undeploy refused",
        "failed": "Undeploy failed",
    },
}

_AUDIT_OUTCOME_SEVERITIES = {"succeeded": "action", "refused": "warning", "failed": "critical"}


class AlertTimelineEntry(BaseModel):
    """How one alert rule appears on the timeline: its lane, severity, and titles."""

    model_config = _STRICT

    lane_id: str
    severity: str
    title: str
    resolved_title: str


#: The alert rules the timeline shows, by name. Deliberately excluded: the model
#: rules (ModelTestRequestsFailing and the API gateway rules) -- the timeline derives outages
#: from the checks themselves, and a second copy of the same outage would read as
#: two incidents; and the alerting and metrics-delivery rules, which describe
#: the monitoring rather than the inference plane. The machine restart rules
#: (InferenceNodeMachineRestarted, ModelStoppedAfterMachineRestarts) are left out
#: for the same reason: the timeline draws both incidents from their records, the
#: streak's error report ("Machine restarted ×3 while loading qwen",
#: ``_machine_restart_events``) and the replica's FAILED event ("Model failed",
#: ``_replica_failure_events``), with the count, the model and the error report the
#: alert does not carry.
ALERT_TIMELINE_ENTRIES: dict[str, AlertTimelineEntry] = {
    "GpuTemperatureCritical": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="critical", title="GPU temperature critical",
        resolved_title="GPU temperature back to normal",
    ),
    "GpuTemperatureWarning": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="warning", title="GPU temperature elevated",
        resolved_title="GPU temperature back to normal",
    ),
    "GpuMemoryTemperatureSustained": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="warning", title="GPU memory temperature high",
        resolved_title="GPU memory temperature back to normal",
    ),
    "GpuEccUncorrectable": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="critical", title="GPU uncorrectable memory errors",
        resolved_title="GPU memory error count cleared",
    ),
    "GpuEccCorrectableRateHigh": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="warning", title="GPU correctable memory errors rising",
        resolved_title="GPU correctable memory errors back to normal",
    ),
    "GpuRowRemapFailure": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="critical", title="GPU memory row remapping failed",
        resolved_title="GPU memory row remapping recovered",
    ),
    "GpuRowRemapPending": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="warning", title="GPU memory row remap pending",
        resolved_title="GPU memory row remap completed",
    ),
    "GpuThrottleSustained": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="warning", title="GPU throttled",
        resolved_title="GPU no longer throttled",
    ),
    "GpuThermalRampRateHigh": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="warning", title="GPU heating up fast",
        resolved_title="GPU temperature steady",
    ),
    "GpuXidCritical": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="critical", title="GPU driver reported a critical error",
        resolved_title="GPU driver error cleared",
    ),
    "GpuXidWarning": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="warning", title="GPU driver reported an error",
        resolved_title="GPU driver error cleared",
    ),
    "GpuHealthMonitorSilent": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="warning", title="GPU health readings stopped",
        resolved_title="GPU health readings resumed",
    ),
    "GpuPcieReplayRateHigh": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="warning", title="GPU PCIe errors rising",
        resolved_title="GPU PCIe errors back to normal",
    ),
    "GpuNvlinkErrorRateHigh": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="warning", title="GPU NVLink errors rising",
        resolved_title="GPU NVLink errors back to normal",
    ),
    "GpuNvlinkLinkDown": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="warning", title="GPU NVLink link down",
        resolved_title="GPU NVLink links back up",
    ),
    "GpuNvlinkFabricNotReady": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="critical", title="GPU NVLink fabric not ready",
        resolved_title="GPU NVLink fabric ready",
    ),
    "GpuNvlinkFabricDegraded": AlertTimelineEntry(
        lane_id=LANE_GPU, severity="warning", title="GPU NVLink fabric degraded",
        resolved_title="GPU NVLink fabric healthy",
    ),
    "InferenceNodeLost": AlertTimelineEntry(
        lane_id=LANE_INFERENCE_NODES, severity="critical", title="Inference node lost",
        resolved_title="Inference node back",
    ),
    "InferenceNodeServiceRestartLoop": AlertTimelineEntry(
        lane_id=LANE_INFERENCE_NODES, severity="critical",
        title="Inference node service keeps restarting",
        resolved_title="Inference node service stable",
    ),
    "InferenceNodeMemoryPressure": AlertTimelineEntry(
        lane_id=LANE_INFERENCE_NODES, severity="warning", title="Inference node memory above 90%",
        resolved_title="Inference node memory back to normal",
    ),
    "InferenceNodeCpuSaturated": AlertTimelineEntry(
        lane_id=LANE_INFERENCE_NODES, severity="warning",
        title="Inference node CPU above 95% for 30 minutes",
        resolved_title="Inference node CPU back to normal",
    ),
    "InferenceNodeApiGatewayDisconnected": AlertTimelineEntry(
        lane_id=LANE_INFERENCE_NODES, severity="critical",
        title="Inference node disconnected from the API gateway",
        resolved_title="Inference node reconnected to the API gateway",
    ),
    "InferenceNodeApiGatewayConnectionUnstable": AlertTimelineEntry(
        lane_id=LANE_INFERENCE_NODES, severity="warning",
        title="Inference node's API gateway connection unstable",
        resolved_title="Inference node's API gateway connection stable",
    ),
}

#: The range-query step per segment size: fine enough to place an alert in its
#: segment, coarse enough that thirty days stay well under the store's per-series
#: point limit.
_ALERT_STEP_SECONDS_BY_SEGMENT_MINUTES = {10: 60, 30: 120, 360: 600}

_NO_METRICS_STORE = (
    "This control plane has no metrics store configured, so GPU and inference node "
    "alerts cannot be shown. The deployment must set VICTORIA_METRICS_QUERY_URL."
)


class TimelineEntry(BaseModel):
    """One kind of event in one segment, with how many times it happened there."""

    model_config = _STRICT

    title: str
    severity: str
    count: int


class TimelineSegment(BaseModel):
    model_config = _STRICT

    count: int
    entries: list[TimelineEntry]


class TimelineDay(BaseModel):
    model_config = _STRICT

    date: str
    start_segment: int
    segments: list[TimelineSegment]


class TimelineLane(BaseModel):
    """One lane. ``unavailable_reason``: the lane's only source could not be read, and
    the lane shows nothing; ``partial_reason``: one of its sources could not be read,
    and the lane shows what the others gave."""

    model_config = _STRICT

    lane_id: str
    label: str
    unavailable_reason: str | None
    partial_reason: str | None
    days: list[TimelineDay]


class TimelineReplicaPlacement(BaseModel):
    """Where one replica an action touched runs: its inference node and GPUs."""

    model_config = _STRICT

    inference_service_replica_id: str
    inference_node_id: str | None
    inference_node_display_name: str | None
    gpu_uuids: list[str]


class TimelineAuditDetails(BaseModel):
    """The audit record behind an operator action, as the audit trail holds it.

    ``actor_username`` is the user's name when they acted, NULL when the control
    plane acted on its own; ``replicas`` is where the action placed or restarted
    replicas, empty when it named none (an undeploy)."""

    model_config = _STRICT

    audit_log_id: str
    actor_kind: str
    actor_username: str | None
    client_ip: str | None
    outcome: str
    outcome_reason: str | None
    deploy_profile_path: str | None
    model_catalog_id: str | None
    #: The catalog commit and the kept files the action deployed; NULL for a restart or an
    #: undeploy, and when the record does not hold them.
    model_catalog_revision_id: str | None
    deployed_profile_snapshot_digest: str | None
    inference_service_id: str | None
    replicas: list[TimelineReplicaPlacement]


class TimelineFailedReplica(BaseModel):
    """The replica a "Model failed" event is about, and the deploy profile it ran, as the
    audit record of its deploy names it; its fields are NULL when no record does."""

    model_config = _STRICT

    inference_service_replica_id: str
    model_catalog_id: str | None
    deploy_profile_path: str | None
    model_catalog_revision_id: str | None


class TimelineEvent(BaseModel):
    """One event, placed on the grid (``date``, ``segment_index``) and on its lanes.

    ``audit`` is the audit record of an operator action (deploy, redeploy, restart, undeploy);
    NULL for every other kind of event."""

    model_config = _STRICT

    event_id: str
    occurred_at: datetime
    lane_ids: list[str]
    date: str
    segment_index: int
    title: str
    severity: str
    message: str
    routing_model_id: str | None
    inference_node_id: str | None
    inference_node_display_name: str | None
    gpu_uuid: str | None
    error_report_id: str | None
    audit: TimelineAuditDetails | None
    #: NULL for every event but a replica's failure.
    failed_replica: TimelineFailedReplica | None


class TimelineResponse(BaseModel):
    """The lanes, every event newest first, and the grid they share."""

    model_config = _STRICT

    segment_minutes: int
    timezone: str
    lanes: list[TimelineLane]
    events: list[TimelineEvent]


class _Event(BaseModel):
    """An event before it is placed on the grid."""

    model_config = _STRICT

    event_id: str
    occurred_at: datetime
    lane_ids: list[str]
    title: str
    severity: str
    message: str
    routing_model_id: str | None = None
    inference_node_id: str | None = None
    gpu_uuid: str | None = None
    error_report_id: str | None = None
    audit: TimelineAuditDetails | None = None
    failed_replica: TimelineFailedReplica | None = None


def _text_or_none(value: object) -> str | None:
    return value if isinstance(value, str) and value else None


def _replica_placements(
    row: ControlPlaneAuditLogRow, node_names: dict[str, str]
) -> list[TimelineReplicaPlacement]:
    """Where the action's replicas run, as the audit record states it.

    A deploy lists every replica with its node and GPUs in its parameters, a redeploy
    and a change of the replicas those they added; a restart or an undeploy of one
    replica names it and its node in the record's targets.
    The record is displayed as written: a value it lacks stays NULL.
    """
    parameters = row.parameters if isinstance(row.parameters, dict) else {}
    placements: list[TimelineReplicaPlacement] = []
    listed = parameters.get("replicas", parameters.get("added_replicas"))
    if isinstance(listed, list):
        for replica in listed:
            if not isinstance(replica, dict):
                continue
            replica_id = _text_or_none(replica.get("inference_service_replica_id"))
            if replica_id is None:
                continue
            node_id = _text_or_none(replica.get("inference_node_id"))
            gpu_uuids = replica.get("gpu_uuids")
            placements.append(
                TimelineReplicaPlacement(
                    inference_service_replica_id=replica_id,
                    inference_node_id=node_id,
                    inference_node_display_name=node_names.get(node_id) if node_id else None,
                    gpu_uuids=[gpu for gpu in gpu_uuids if isinstance(gpu, str)]
                    if isinstance(gpu_uuids, list)
                    else [],
                )
            )
        return placements
    targets = row.targets if isinstance(row.targets, list) else []
    target_ids = {
        target.get("kind"): _text_or_none(target.get("id"))
        for target in targets
        if isinstance(target, dict)
    }
    replica_id = target_ids.get("inference-service-replica")
    if replica_id is not None:
        node_id = str(row.inference_node_id) if row.inference_node_id else None
        placements.append(
            TimelineReplicaPlacement(
                inference_service_replica_id=replica_id,
                inference_node_id=node_id,
                inference_node_display_name=node_names.get(node_id) if node_id else None,
                gpu_uuids=[],
            )
        )
    return placements


def audit_action_event(
    row: ControlPlaneAuditLogRow, node_names: dict[str, str]
) -> _Event | None:
    """One audited action on a model as a timeline event, with its record.

    Only a record that names its routing model is drawn: the model's lane is where
    the event belongs, and a record without one has no lane to be placed on.
    """
    titles = _AUDIT_ACTION_TITLES.get(row.action)
    routing_model_id = row.routing_model_id
    if titles is None or routing_model_id is None:
        return None
    occurred_at = as_utc(row.occurred_at)
    assert occurred_at is not None, "occurred_at is NOT NULL"
    title = titles.get(row.outcome, row.action)
    parameters = row.parameters if isinstance(row.parameters, dict) else {}
    targets = row.targets if isinstance(row.targets, list) else []
    inference_service_id = next(
        (
            _text_or_none(target.get("id"))
            for target in targets
            if isinstance(target, dict) and target.get("kind") == "inference-service"
        ),
        None,
    )
    actor = row.actor_username or "the control plane"
    message = f"{title}: model {routing_model_id}, by {actor}."
    before = _text_or_none(parameters.get("previous_model_catalog_revision_id"))
    after = _text_or_none(parameters.get("model_catalog_revision_id"))
    if before and after and before != after:
        message = f"{message} From revision {before[:12]} to {after[:12]}."
    if row.outcome_reason:
        message = f"{message} Reason: {row.outcome_reason}"
    return _Event(
        event_id=f"audit:{row.audit_log_id}",
        occurred_at=occurred_at,
        lane_ids=[LANE_INFERENCE, model_lane_id(routing_model_id)],
        title=title,
        severity=_AUDIT_OUTCOME_SEVERITIES.get(row.outcome, "action"),
        message=message,
        routing_model_id=routing_model_id,
        inference_node_id=str(row.inference_node_id) if row.inference_node_id else None,
        error_report_id=row.error_report_id,
        audit=TimelineAuditDetails(
            audit_log_id=str(row.audit_log_id),
            actor_kind=row.actor_kind,
            actor_username=row.actor_username,
            client_ip=row.client_ip,
            outcome=row.outcome,
            outcome_reason=row.outcome_reason,
            deploy_profile_path=_text_or_none(parameters.get("deploy_profile_path")),
            model_catalog_id=_text_or_none(parameters.get("model_catalog_id")),
            model_catalog_revision_id=_text_or_none(parameters.get("model_catalog_revision_id")),
            deployed_profile_snapshot_digest=_text_or_none(parameters.get("deployed_profile_snapshot_digest")),
            inference_service_id=inference_service_id,
            replicas=_replica_placements(row, node_names),
        ),
    )


async def _audit_action_events(
    database_session: AsyncSession, since: datetime, node_names: dict[str, str]
) -> list[_Event]:
    """Every audited action of ``_AUDIT_ACTION_TITLES`` in the window that names its model."""
    rows = (
        await database_session.scalars(
            sa.select(ControlPlaneAuditLogRow)
            .where(ControlPlaneAuditLogRow.occurred_at >= since)
            .where(ControlPlaneAuditLogRow.routing_model_id.is_not(None))
            .where(ControlPlaneAuditLogRow.action.in_(list(_AUDIT_ACTION_TITLES)))
        )
    ).all()
    return [
        event for row in rows if (event := audit_action_event(row, node_names)) is not None
    ]


def outage_events(
    routing_model_id: str,
    checks: list[SmokeTestCheck],
    windows: list[tuple[datetime, datetime]],
    surface_starts: SurfaceStarts,
) -> list[_Event]:
    """The model's outages in ``checks`` (sorted), each a start and, once the model
    answered again, a recovery.

    A failed check counts toward an outage only when it is outside planned
    maintenance and the model served since its last deploy; a passing check resets
    the count.
    """
    lane_ids = [LANE_INFERENCE, model_lane_id(routing_model_id)]
    events: list[_Event] = []
    run: list[SmokeTestCheck] = []
    in_outage: SmokeTestCheck | None = None
    for check in checks:
        if check.ok:
            if in_outage is not None:
                duration_minutes = max(
                    1, round((check.checked_at - in_outage.checked_at).total_seconds() / 60)
                )
                events.append(
                    _Event(
                        event_id=f"recovered:{routing_model_id}:{check.checked_at.isoformat()}",
                        occurred_at=check.checked_at,
                        lane_ids=lane_ids,
                        title="Recovered",
                        severity="recovered",
                        message=(
                            f"Model {routing_model_id} answered again after about "
                            f"{duration_minutes} minute(s) of outage."
                        ),
                        routing_model_id=routing_model_id,
                    )
                )
            in_outage = None
            run = []
            continue
        planned = any(start <= check.checked_at < end for start, end in windows)
        if (
            planned
            or check.reason in UNSENT_ON_PURPOSE_REASONS
            or surface_starts.is_deploying(check.checked_at)
        ):
            run = []
            continue
        run.append(check)
        if in_outage is None and len(run) >= OUTAGE_CONSECUTIVE_FAILURES:
            in_outage = run[0]
            answer = (
                f"HTTP {in_outage.status_code}"
                if in_outage.status_code is not None
                else "no response"
            )
            reason = f" ({in_outage.reason})" if in_outage.reason else ""
            events.append(
                _Event(
                    event_id=f"outage:{routing_model_id}:{in_outage.checked_at.isoformat()}",
                    occurred_at=in_outage.checked_at,
                    lane_ids=lane_ids,
                    title="Outage started",
                    severity="critical",
                    message=(
                        f"Model {routing_model_id} failed {OUTAGE_CONSECUTIVE_FAILURES} test "
                        f"requests in a row outside planned maintenance. The first answer was "
                        f"{answer}{reason}; the failed checks list has the complete error "
                        "message."
                    ),
                    routing_model_id=routing_model_id,
                )
            )
    return events


async def _outage_events(
    checks: list[SmokeTestCheck],
    last_pass_before: dict[tuple[str, str], datetime],
    start_moments: dict[str, list[datetime]],
    operator_actions: OperatorActions,
) -> list[_Event]:
    actions_by_model = operator_actions.moments_by_model()
    checks_by_model: dict[str, list[SmokeTestCheck]] = {}
    for check in checks:
        checks_by_model.setdefault(check.routing_model_id, []).append(check)
    events: list[_Event] = []
    for routing_model_id, model_checks in checks_by_model.items():
        passes = [check.checked_at for check in model_checks if check.ok]
        windows = maintenance_windows(actions_by_model.get(routing_model_id, []), passes)
        earlier_passes = [
            moment
            for (model, _target), moment in last_pass_before.items()
            if model == routing_model_id
        ]
        events.extend(
            outage_events(
                routing_model_id,
                model_checks,
                windows,
                SurfaceStarts(
                    starts=start_moments.get(routing_model_id, []),
                    passes=sorted(passes + earlier_passes),
                ),
            )
        )
    return events


async def _replica_failure_events(
    database_session: AsyncSession, since: datetime
) -> list[_Event]:
    """Every replica that entered FAILED in the window, under its model while its desired
    row exists -- a removed replica whose stop failed included, which is a failure the
    operator should see -- and after that under the model its deploy's audit record names."""
    rows = (
        await database_session.execute(
            sa.select(
                ObservedInferenceServiceReplicaEventRow,
                DesiredInferenceServiceRow.routing_model_id,
            )
            .outerjoin(
                DesiredInferenceServiceReplicaRow,
                DesiredInferenceServiceReplicaRow.inference_service_replica_id
                == ObservedInferenceServiceReplicaEventRow.inference_service_replica_id,
            )
            .outerjoin(
                DesiredInferenceServiceRow,
                DesiredInferenceServiceRow.inference_service_id
                == DesiredInferenceServiceReplicaRow.inference_service_id,
            )
            .where(ObservedInferenceServiceReplicaEventRow.occurred_at >= since)
            .where(ObservedInferenceServiceReplicaEventRow.phase_to == FAILED_REPLICA_PHASE)
        )
    ).tuples().all()
    deployed_models = await deployed_models_of_replicas(
        database_session, {row.inference_service_replica_id for row, _ in rows}
    )
    events: list[_Event] = []
    for row, deployed_routing_model_id in rows:
        replica_id = row.inference_service_replica_id
        deployed_model = deployed_models.get(replica_id, NO_DEPLOY_RECORD)
        routing_model_id = deployed_routing_model_id or deployed_model.routing_model_id
        occurred_at = as_utc(row.occurred_at)
        assert occurred_at is not None, "occurred_at is NOT NULL"
        error = row.error if isinstance(row.error, dict) else {}
        reason = error.get("message") or "the inference node reported no reason"
        if deployed_routing_model_id:
            subject = f"A replica of model {routing_model_id}"
        elif routing_model_id:
            subject = f"A replica of model {routing_model_id} (since removed)"
        else:
            subject = f"Replica {replica_id} (since removed)"
        lane_ids = [LANE_INFERENCE]
        if routing_model_id:
            lane_ids.append(model_lane_id(routing_model_id))
        events.append(
            _Event(
                event_id=f"replica-event:{row.event_id}",
                occurred_at=occurred_at,
                lane_ids=lane_ids,
                title="Model failed",
                severity="critical",
                message=f"{subject} failed: {reason}",
                routing_model_id=routing_model_id,
                inference_node_id=str(row.inference_node_id),
                error_report_id=row.error_report_id,
                failed_replica=TimelineFailedReplica(
                    inference_service_replica_id=replica_id,
                    model_catalog_id=deployed_model.model_catalog_id,
                    deploy_profile_path=deployed_model.deploy_profile_path,
                    model_catalog_revision_id=deployed_model.model_catalog_revision_id,
                ),
            )
        )
    return events


async def _machine_restart_events(
    database_session: AsyncSession, since: datetime
) -> list[_Event]:
    """Every machine restart streak an inference node reported in the window, on the
    inference nodes lane, at its newest restart: "Machine restarted ×3 while loading
    qwen", linked to the streak's error report. The count is the report's occurrence
    count, so it follows every further restart (``machine_restarts.py``)."""
    rows = (
        await database_session.scalars(
            sa.select(ErrorReportRow)
            .where(ErrorReportRow.plane == INFERENCE_NODE_PLANE)
            .where(ErrorReportRow.error_code.in_(sorted(MACHINE_RESTART_STREAK_REPORT_CODES)))
            .where(ErrorReportRow.last_occurred_at >= since)
        )
    ).all()
    events: list[_Event] = []
    for row in rows:
        occurred_at = as_utc(row.last_occurred_at)
        assert occurred_at is not None, "last_occurred_at is NOT NULL"
        deaths = machine_restart_streak_of(row.error_context or {})
        events.append(
            _Event(
                event_id=f"machine-restarts:{row.error_report_id}",
                occurred_at=occurred_at,
                lane_ids=[LANE_INFERENCE_NODES],
                title=machine_restart_event_title(row.error_code, row.occurrence_count, deaths),
                severity="critical",
                message=row.error_message,
                inference_node_id=(
                    str(row.inference_node_id) if row.inference_node_id is not None else None
                ),
                error_report_id=row.error_report_id,
            )
        )
    return events


async def _session_events(database_session: AsyncSession, since: datetime) -> list[_Event]:
    """Connections lost and restored.

    A session superseded by the node's next session is a reconnect the node made on
    its own, not a loss; a session ended because the node was removed is the
    operator's own action. Only a session that failed or closed is a loss, and
    only a new session after one is a restoration.
    """
    rows = (
        await database_session.scalars(
            sa.select(InferenceNodeSessionRow)
            .where(
                sa.or_(
                    InferenceNodeSessionRow.connected_at >= since,
                    InferenceNodeSessionRow.ended_at >= since,
                )
            )
            .order_by(InferenceNodeSessionRow.connected_at.asc())
        )
    ).all()
    events: list[_Event] = []
    lost_nodes: set[uuid.UUID] = set()
    moments: list[tuple[datetime, str, InferenceNodeSessionRow]] = []
    for row in rows:
        connected_at = as_utc(row.connected_at)
        assert connected_at is not None, "connected_at is NOT NULL"
        moments.append((connected_at, "connected", row))
        ended_at = as_utc(row.ended_at)
        if ended_at is not None and row.end_reason in ("stream_failed", "stream_closed"):
            moments.append((ended_at, "lost", row))
    moments.sort(key=lambda moment: moment[0])
    for moment, kind, row in moments:
        inference_node_id = str(row.inference_node_id)
        if kind == "lost":
            lost_nodes.add(row.inference_node_id)
            failed = row.end_reason == "stream_failed"
            detail = f" ({row.end_error_code})" if row.end_error_code else ""
            events.append(
                _Event(
                    event_id=f"session-lost:{row.inference_node_session_id}",
                    occurred_at=moment,
                    lane_ids=[LANE_INFERENCE_NODES],
                    title="Connection lost",
                    severity="critical" if failed else "warning",
                    message=(
                        "The inference node's connection to the control plane failed"
                        f"{detail}."
                        if failed
                        else "The inference node closed its connection to the control plane."
                    ),
                    inference_node_id=inference_node_id,
                    error_report_id=row.end_error_report_id,
                )
            )
        elif row.inference_node_id in lost_nodes and moment >= since:
            lost_nodes.discard(row.inference_node_id)
            events.append(
                _Event(
                    event_id=f"session-connected:{row.inference_node_session_id}",
                    occurred_at=moment,
                    lane_ids=[LANE_INFERENCE_NODES],
                    title="Connection restored",
                    severity="recovered",
                    message="The inference node connected to the control plane again.",
                    inference_node_id=inference_node_id,
                )
            )
    return [event for event in events if event.occurred_at >= since]


def _alert_label_selector() -> str:
    names = "|".join(sorted(ALERT_TIMELINE_ENTRIES))
    return f'ALERTS{{alertstate="firing",alertname=~"{names}"}}'


def alert_events_from_series(
    series: list[dict], step_seconds: int, window_end: datetime
) -> list[_Event]:
    """Firing episodes from the ALERTS range samples: a start at an episode's first
    sample, a resolution after its last one when the series then went quiet.

    A gap wider than two steps ends an episode: the series is written each
    evaluation while the alert fires and is absent otherwise.
    """
    events: list[_Event] = []
    gap = 2 * step_seconds
    for item in series:
        labels = item.get("metric", {})
        alertname = labels.get("alertname")
        entry = ALERT_TIMELINE_ENTRIES.get(alertname or "")
        if entry is None:
            continue
        stamps = sorted(float(value[0]) for value in item.get("values", []))
        if not stamps:
            continue
        episodes: list[tuple[float, float]] = []
        start = previous = stamps[0]
        for stamp in stamps[1:]:
            if stamp - previous > gap:
                episodes.append((start, previous))
                start = stamp
            previous = stamp
        episodes.append((start, previous))
        gpu_uuid = labels.get("gpu_uuid") or None
        inference_node_id = labels.get("inference_node_id") or None
        routing_model_id = labels.get("routing_model_id") or None
        identity = ",".join(f"{key}={labels[key]}" for key in sorted(labels))
        subject = f"GPU {gpu_uuid}" if gpu_uuid else "the inference node"
        for first, last in episodes:
            started = datetime.fromtimestamp(first, tz=UTC)
            events.append(
                _Event(
                    event_id=f"alert:{identity}:{int(first)}",
                    occurred_at=started,
                    lane_ids=[entry.lane_id],
                    title=entry.title,
                    severity=entry.severity,
                    message=f"The {alertname} alert started firing for {subject}.",
                    routing_model_id=routing_model_id,
                    inference_node_id=inference_node_id,
                    gpu_uuid=gpu_uuid,
                )
            )
            ended = datetime.fromtimestamp(last + step_seconds, tz=UTC)
            if window_end.timestamp() - last > gap:
                events.append(
                    _Event(
                        event_id=f"alert-resolved:{identity}:{int(first)}",
                        occurred_at=ended,
                        lane_ids=[entry.lane_id],
                        title=entry.resolved_title,
                        severity="recovered",
                        message=f"The {alertname} alert stopped firing for {subject}.",
                        routing_model_id=routing_model_id,
                        inference_node_id=inference_node_id,
                        gpu_uuid=gpu_uuid,
                    )
                )
    return events


async def _alert_events(
    queries: VictoriaMetricsQueries | None,
    since: datetime,
    now: datetime,
    segment_minutes: int,
) -> tuple[list[_Event], str | None]:
    """The allowlisted alerts' episodes, or the reason they could not be read."""
    if queries is None:
        return [], _NO_METRICS_STORE
    step_seconds = _ALERT_STEP_SECONDS_BY_SEGMENT_MINUTES[segment_minutes]
    try:
        series = await queries.query_range(
            _alert_label_selector(),
            start=since,
            end=now,
            step=f"{step_seconds}s",
            latency_offset=SETTLED_DATA_LATENCY_OFFSET,
            timeout=15.0,
        )
    except (RuntimeError, httpx.HTTPError) as error:
        logger.warning(
            "Reading the alert history for the status timeline failed (%s): %s",
            type(error).__name__,
            error,
        )
        return [], (
            f"GPU and inference node alerts could not be read from the metrics store: {error}"
        )
    return alert_events_from_series(series, step_seconds, now), None


def _place(
    events: list[_Event], grid: SegmentGrid, node_names: dict[str, str]
) -> list[TimelineEvent]:
    placed: list[TimelineEvent] = []
    for event in events:
        date, segment_index = grid.slot_of(event.occurred_at)
        placed.append(
            TimelineEvent(
                event_id=event.event_id,
                occurred_at=event.occurred_at,
                lane_ids=event.lane_ids,
                date=date,
                segment_index=segment_index,
                title=event.title,
                severity=event.severity,
                message=event.message,
                routing_model_id=event.routing_model_id,
                inference_node_id=event.inference_node_id,
                inference_node_display_name=(
                    node_names.get(event.inference_node_id) if event.inference_node_id else None
                ),
                gpu_uuid=event.gpu_uuid,
                error_report_id=event.error_report_id,
                audit=event.audit,
                failed_replica=event.failed_replica,
            )
        )
    return placed


def _lane_days(
    lane_id: str, events: list[TimelineEvent], grid: SegmentGrid
) -> list[TimelineDay]:
    counts: dict[tuple[str, int], dict[tuple[str, str], int]] = {}
    for event in events:
        if lane_id not in event.lane_ids:
            continue
        by_title = counts.setdefault((event.date, event.segment_index), {})
        by_title[(event.title, event.severity)] = by_title.get((event.title, event.severity), 0) + 1
    severity_order = {severity: index for index, severity in enumerate(SEVERITIES)}
    days: list[TimelineDay] = []
    for date, first_slot, last_slot in grid.days:
        segments: list[TimelineSegment] = []
        for slot in range(first_slot, last_slot + 1):
            by_title = counts.get((date, slot), {})
            entries = sorted(
                (
                    TimelineEntry(title=title, severity=severity, count=count)
                    for (title, severity), count in by_title.items()
                ),
                key=lambda entry: (severity_order[entry.severity], entry.title),
            )
            segments.append(
                TimelineSegment(count=sum(entry.count for entry in entries), entries=entries)
            )
        days.append(TimelineDay(date=date, start_segment=first_slot, segments=segments))
    return days


@router.get("/timeline", **admin_ui(replaced_for_agents("service_uptime.timeline_events")))
async def service_uptime_timeline(
    request: Request,
    days: int = Query(
        default=3,
        description=(
            "Length of the timeline window, in days, ending now (1 = the last 24 hours). Allowed values and the "
            "segment the lanes are split into: 1 (10-minute segments), 3 (30-minute "
            "segments, the default), 30 (6-hour segments); any other value is refused "
            "with 422."
        ),
    ),
    database_session: AsyncSession = Depends(get_session),
    _user: None = Depends(require_permission(Permission.SERVICE_UPTIME_READ)),
) -> TimelineResponse:
    """Every event newest first (outages, replica failures, connections, alerts, operator
    actions), and the Status page's grid of lanes and segments."""
    segment_minutes = resolve_segment_minutes_or_raise(days)
    now = datetime.now(UTC)
    since = now - timedelta(days=days)
    timezone = await read_stored_timezone(database_session)
    grid = segment_grid(days, segment_minutes, now, timezone)

    queries = get_victoria_metrics_queries(request)
    alert_task = asyncio.create_task(_alert_events(queries, since, now, segment_minutes))
    try:
        # The operator actions as the metrics store holds them decide planned maintenance
        # and start-up windows, which the outages are judged by; the markers drawn for
        # the actions come from the audit trail, with who did it and the outcome.
        operator_actions = await read_operator_actions(request, since, now)
        node_names = {
            str(inference_node_id): display_name
            for inference_node_id, display_name in (
                await database_session.execute(
                    sa.select(InferenceNodeRow.inference_node_id, InferenceNodeRow.display_name)
                )
            ).tuples().all()
        }
        events: list[_Event] = await _audit_action_events(database_session, since, node_names)
        checks_unavailable_reason: str | None = None
        checks: list[SmokeTestCheck] = []
        try:
            checks = await read_smoke_test_checks(queries, start=since, end=now)
            last_pass_before = await read_last_pass_before(queries, since)
        except SmokeTestChecksUnavailable as error:
            # The outages cannot be derived; the lanes say so and keep what the other
            # sources give.
            checks_unavailable_reason = f"Outages are not shown: {error}"
            last_pass_before = {}
        start_moments = await read_start_moments(database_session, operator_actions)
        events.extend(
            await _outage_events(checks, last_pass_before, start_moments, operator_actions)
        )
        events.extend(await _replica_failure_events(database_session, since))
        events.extend(await _session_events(database_session, since))
        events.extend(await _machine_restart_events(database_session, since))
        smoke_models = {check.routing_model_id for check in checks}
    finally:
        alert_events, alert_unavailable_reason = await alert_task
    events.extend(alert_events)

    events.sort(key=lambda event: event.occurred_at, reverse=True)
    truncated_reason: str | None = None
    if len(events) > MAX_TIMELINE_EVENTS:
        truncated_reason = (
            f"More than {MAX_TIMELINE_EVENTS} events in this range; the oldest are not "
            "shown. Choose a shorter range to see them all."
        )
        events = events[:MAX_TIMELINE_EVENTS]
    placed = _place(events, grid, node_names)
    # The model lanes' outages come from the metrics store, judged against the operator
    # actions it holds; the actions' markers, replica failures, and connections come
    # from the records.
    model_partial_reason = (
        checks_unavailable_reason or operator_actions.unavailable_reason or truncated_reason
    )

    model_ids = sorted(
        set(smoke_models) | {event.routing_model_id for event in placed if event.routing_model_id}
    )
    lanes: list[TimelineLane] = [
        TimelineLane(
            lane_id=LANE_INFERENCE,
            label=_LANE_LABELS[LANE_INFERENCE],
            unavailable_reason=None,
            partial_reason=model_partial_reason,
            days=_lane_days(LANE_INFERENCE, placed, grid),
        ),
        TimelineLane(
            lane_id=LANE_GPU,
            label=_LANE_LABELS[LANE_GPU],
            unavailable_reason=alert_unavailable_reason,
            partial_reason=None if alert_unavailable_reason else truncated_reason,
            days=_lane_days(LANE_GPU, placed, grid),
        ),
        TimelineLane(
            lane_id=LANE_INFERENCE_NODES,
            label=_LANE_LABELS[LANE_INFERENCE_NODES],
            unavailable_reason=None,
            # Connections come from the record either way; only the alerts are missing.
            partial_reason=alert_unavailable_reason or truncated_reason,
            days=_lane_days(LANE_INFERENCE_NODES, placed, grid),
        ),
        *[
            TimelineLane(
                lane_id=model_lane_id(routing_model_id),
                label="Events",
                unavailable_reason=None,
                partial_reason=model_partial_reason,
                days=_lane_days(model_lane_id(routing_model_id), placed, grid),
            )
            for routing_model_id in model_ids
        ],
    ]
    return TimelineResponse(
        segment_minutes=segment_minutes, timezone=timezone, lanes=lanes, events=placed
    )


class GpuSensorReading(BaseModel):
    """One sensor value at the moment, and the verdict the alert rules' thresholds give it
    (NULL when no rule judges this sensor)."""

    model_config = _STRICT

    label: str
    value: float | bool | None
    #: "°C", "%" or "W"; None for a count, a code and a yes or no.
    unit: str | None
    verdict: str | None


class GpuSensorsResponse(BaseModel):
    model_config = _STRICT

    at: datetime
    inference_node_id: str
    gpu_uuid: str
    readings: list[GpuSensorReading]


#: The GPU readings the dialog shows, in order: series, label, unit, and the
#: (warning, critical) thresholds the alert rules use -- None where no rule judges it.
_GPU_SENSORS: list[tuple[str, str, str | None, tuple[float | None, float | None]]] = [
    ("onprem_ai_gpu_temperature_celsius", "GPU temperature", "°C", (90, 95)),
    ("onprem_ai_gpu_memory_temperature_celsius", "Memory temperature", "°C", (95, None)),
    ("onprem_ai_gpu_utilization_percent", "Utilization", "%", (None, None)),
    ("onprem_ai_gpu_power_usage_watts", "Power", "W", (None, None)),
    ("onprem_ai_gpu_throttle_reasons_bitmask", "Throttle reasons (bitmask)", None, (1, None)),
    ("onprem_ai_gpu_xid_error_code", "Last driver error code (Xid)", None, (1, None)),
    (
        "onprem_ai_gpu_ecc_uncorrected_aggregate_errors_total",
        "Uncorrectable memory errors",
        None,
        (None, 1),
    ),
    ("onprem_ai_gpu_ecc_corrected_aggregate_errors_total", "Corrected memory errors", None, (None, None)),
    ("onprem_ai_gpu_row_remapping_pending", "Memory row remap pending", None, (1, None)),
    ("onprem_ai_gpu_row_remapping_failure", "Memory row remap failed", None, (None, 1)),
    ("onprem_ai_gpu_pcie_replay_total", "PCIe replays", None, (None, None)),
    ("onprem_ai_gpu_dcgm_reachable", "Health readings reachable", None, (None, None)),
]

_YES_OR_NO_SENSORS = frozenset(
    {
        "onprem_ai_gpu_dcgm_reachable",
        "onprem_ai_gpu_row_remapping_pending",
        "onprem_ai_gpu_row_remapping_failure",
    }
)


def _escape_label_value(value: str) -> str:
    return value.replace("\\", "\\\\").replace('"', '\\"')


def _verdict(value: float, thresholds: tuple[float | None, float | None]) -> str | None:
    warning, critical = thresholds
    if warning is None and critical is None:
        return None
    if critical is not None and value >= critical:
        return "critical"
    if warning is not None and value >= warning:
        return "warning"
    return "normal"


def _reading_value(series: str, value: float) -> float | bool:
    return value >= 1 if series in _YES_OR_NO_SENSORS else value


@router.get("/timeline/gpu-sensors", **admin_ui(shared_with_agents()))
async def service_uptime_gpu_sensors(
    request: Request,
    inference_node_id: str = Query(
        ...,
        description=(
            "Id of the inference node that holds the GPU: the inference_node_id of a GPU "
            "event returned by GET /api/v1/service-uptime/timeline, or an id from GET "
            "/api/v1/inference-nodes/list."
        ),
    ),
    gpu_uuid: str = Query(
        ...,
        description=(
            "UUID of the GPU to read, as the GPU reports it: the gpu_uuid of a GPU event "
            "returned by GET /api/v1/service-uptime/timeline."
        ),
    ),
    at: datetime = Query(
        ...,
        description=(
            "Moment to read the sensors at (ISO 8601 date-time; without a time zone it "
            "is read as UTC), typically the occurred_at of the timeline event. Each "
            "reading is the sensor's last value in the five minutes before this moment."
        ),
    ),
    _user: None = Depends(require_permission(Permission.SERVICE_UPTIME_READ)),
) -> GpuSensorsResponse:
    """One GPU's sensor readings at a moment: each series' last value in the five
    minutes before it. A reading the GPU does not expose is NULL, never zero."""
    queries = get_victoria_metrics_queries(request)
    if queries is None:
        raise HTTPException(status_code=503, detail=_NO_METRICS_STORE)
    moment = at if at.tzinfo is not None else at.replace(tzinfo=UTC)
    names = "|".join(series for series, _label, _unit, _thresholds in _GPU_SENSORS)
    query = (
        f'last_over_time({{__name__=~"{names}",'
        f'gpu_uuid="{_escape_label_value(gpu_uuid)}",'
        f'inference_node_id="{_escape_label_value(inference_node_id)}"}}[5m])'
    )
    try:
        results = await queries.instant_query(query, at=moment)
    except (RuntimeError, httpx.HTTPError) as error:
        raise HTTPException(
            status_code=502,
            detail=f"The GPU's readings could not be read from the metrics store: {error}",
        ) from error
    values: dict[str, float] = {}
    for item in results:
        name = item.get("metric", {}).get("__name__")
        value = item.get("value", [])
        if not name or not isinstance(value, list) or len(value) != 2:
            continue
        try:
            values[name] = float(value[1])
        except (TypeError, ValueError):
            logger.warning("Ignoring an unparseable %s sample for GPU %r: %r", name, gpu_uuid, value[1])
    readings: list[GpuSensorReading] = []
    for series, label, unit, thresholds in _GPU_SENSORS:
        value = values.get(series)
        readings.append(
            GpuSensorReading(
                label=label,
                value=None if value is None else _reading_value(series, value),
                unit=unit,
                verdict=None if value is None else _verdict(value, thresholds),
            )
        )
    return GpuSensorsResponse(
        at=moment, inference_node_id=inference_node_id, gpu_uuid=gpu_uuid, readings=readings
    )
