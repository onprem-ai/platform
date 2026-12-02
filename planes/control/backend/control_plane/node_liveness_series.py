"""The inference node liveness series: what the node-lost alert reads.

The control plane is the authority on which inference nodes are alive (the
session lease in PostgreSQL), so it writes that authority where alerting
lives: one sample per registered node, every interval, value 1 while the
node's session lease is live or while it restarts for a software update the
operator requested (the ``updating`` status), and 0 after that. The
InferenceNodeLost rule (``alert-rules/inference-node-service.yaml``) fires on
the 0.

Every backend instance writes the same series from the same authoritative
rows, so several instances only ever push agreeing values. A node whose row
is removed (decommissioned) stops being written; its series goes absent in
VictoriaMetrics and the alert resolves, which is the documented way to
retire a machine's alerting with its record.

The same push carries the machine restart series an inference node's streak of
unclean machine restarts sets (``control_plane/machine_restarts.py``): per node, the
machine restarts of its open streak, and per replica, whether the node stopped it
after repeated machine restarts. The InferenceNodeMachineRestarted and
ModelStoppedAfterMachineRestarts rules read them.

The same push carries the certificate expiry series
(``control_plane/certificate_expiry_series.py``), which the certificate expiry alerts
read, and this instance's refused-request counts
(``control_plane/refused_request_series.py``), which the alerts in
``alert-rules/control-plane-requests.yaml`` read.

VictoriaMetrics here is the trend side only: the authoritative connection
state stays in PostgreSQL, and a failed push costs one sample, never a
decision.
"""

import asyncio
import logging
from datetime import UTC, datetime

import httpx
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.certificate_expiry_series import (
    CertificateExpiry,
    certificate_expiry_lines,
    read_certificate_expiries,
)
from control_plane.config import settings
from control_plane.inference_nodes import InferenceNodeResponse, read_inference_nodes
from control_plane.inference_service_replica_ingest import (
    FAILED_REPLICA_PHASE,
    READY_REPLICA_PHASE,
)
from control_plane.log_expectations import log_expected_exception
from control_plane.machine_restarts import (
    STOPPED_AFTER_MACHINE_RESTARTS_CODE,
    open_machine_restart_counts,
)
from control_plane.outbound_http import AsyncHttpClient, internal_service_http_client
from control_plane.refused_request_series import refused_request_counter
from control_plane.stored_moments import as_utc
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger("uvicorn.error")

#: One sample per registered node per interval. Labels: the node's id and
#: its display name, so an alert names the machine in the operator's words.
SERIES = "onprem_ai_control_plane_inference_node_connected"

#: Per node whose lease is live: 1 while the node reports its connection to the
#: API gateway as connected, 0 otherwise. Only written for a node the control
#: plane hears from -- a lost node's last report is not a statement about now,
#: and InferenceNodeLost already answers for it.
GATEWAY_CONNECTION_SERIES = "onprem_ai_control_plane_inference_node_gateway_connected"

#: Per node whose lease is live and that reports its GPU health monitoring
#: state: 1 while the monitoring runs, 0 while it should run and does not (the
#: exporter failed to start). Absent for a node that reports "not applicable"
#: -- no NVIDIA GPU or no container runtime, so it collects no GPU health
#: metrics by design, exactly the way the node's own DCGM exposition families
#: are absent there. Only written for a node the control plane hears from: a
#: lost node's last report is not a statement about now. The
#: GpuHealthMonitoringDown rule (alert-rules/gpu-health.yaml) fires on the 0.
GPU_HEALTH_MONITORING_SERIES = "onprem_ai_control_plane_inference_node_gpu_health_monitoring_running"

#: Per replica on a node whose lease is live: 1 while the replica runs (its
#: phase is READY), and whether the API gateway has accepted it for routing. A
#: running replica the gateway does not route is the gap between "the servers
#: page says running" and "a client can reach it".
REPLICA_RUNNING_SERIES = "onprem_ai_control_plane_inference_service_replica_running"
REPLICA_ROUTABLE_SERIES = "onprem_ai_control_plane_inference_service_replica_routable"

#: Per replica on a node whose lease is live: how many seconds ago the node last
#: reported this replica. The control plane asks every connected node for a fresh
#: report every 30 seconds, so a healthy node keeps this under a minute; a node that
#: is connected but whose reporting stopped lets it grow.
REPLICA_REPORT_AGE_SERIES = "onprem_ai_control_plane_inference_service_replica_report_age_seconds"

#: Per replica on a node whose lease is live, per GPU it was deployed on: the VRAM
#: it booked there at deploy, its allocated VRAM (the GPU assignment's
#: ``vram_allocated_bytes``). The node measures the use beside it
#: (``onprem_ai_inference_service_replica_gpu_vram_used_bytes``) but never learns
#: the booking, so the control plane, which owns it, writes it where alerting reads.
#: The ModelVramAboveAllocated rule (alert-rules/model-serving.yaml) compares the two.
REPLICA_GPU_VRAM_ALLOCATED_SERIES = (
    "onprem_ai_control_plane_inference_service_replica_gpu_vram_allocated_bytes"
)

#: Per registered node, whatever its connection: how many times its machine restarted
#: without a shutdown in its open streak, from the streak's error report
#: (``machine_restarts.open_machine_restart_counts``); 0 while it has no open streak.
#: Written for a lost node too: a machine that restarts is not connected for minutes at
#: a time, and the streak is the error report's fact, not the connection's. The
#: InferenceNodeMachineRestarted rule (alert-rules/inference-node-service.yaml) fires
#: from the first restart.
MACHINE_RESTART_STREAK_SERIES = "onprem_ai_control_plane_inference_node_machine_restart_streak"

#: Per desired replica, whatever its node's connection: 1 while the node reports it
#: FAILED with ``inference-service-replica-stopped-after-machine-restarts`` (the node
#: no longer starts it), 0 otherwise. Written for a lost node too: the stop is held on
#: the node until the operator restarts or redeploys the replica, so a lost connection
#: does not end it. The ModelStoppedAfterMachineRestarts rule
#: (alert-rules/model-serving.yaml) fires on the 1.
REPLICA_STOPPED_AFTER_MACHINE_RESTARTS_SERIES = (
    "onprem_ai_control_plane_inference_service_replica_stopped_after_machine_restarts"
)

_GATEWAY_CONNECTION_CONNECTED = pb.ConnectionPhase.Name(pb.CONNECTION_PHASE_CONNECTED)
_ROUTE_PHASE_ROUTABLE = pb.InferenceGatewayRoutePhase.Name(
    pb.INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE
)


def _escape_label_value(value: str) -> str:
    """Escape a Prometheus label value (backslash, quote, newline) -- the
    same escaping ``operator_actions`` applies, kept beside its only user."""
    return value.replace("\\", "\\\\").replace('"', '\\"').replace("\n", "\\n")


class ReplicaState(BaseModel):
    """One replica's run and route state and its VRAM booking, as the liveness cycle
    writes them."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_node_id: str
    inference_service_id: str
    inference_service_replica_id: str
    routing_model_id: str | None
    running: bool
    routable: bool
    #: Whether the node reports it FAILED because it stopped it after repeated machine
    #: restarts.
    stopped_after_machine_restarts: bool
    #: Seconds since the node last reported this replica, at the cycle's read moment;
    #: None when it has never reported it.
    report_age_seconds: float | None
    #: The VRAM the replica booked on each GPU it was deployed on, by GPU UUID.
    vram_allocated_bytes_by_gpu_uuid: dict[str, int]


def counts_as_heard_from(node: InferenceNodeResponse) -> bool:
    """Whether the liveness series writes 1 for this node: its session lease is live,
    or it is restarting for a software update the operator requested (``updating``,
    ``software_updates/connection_status.py``). A planned restart is not a lost node,
    so InferenceNodeLost does not count it; a node that does not come back within the
    update window is ``update_failed`` and writes 0 from then on."""
    return (
        node.connection_status == "connected"
        or node.operator_connection_status.status == "updating"
    )


def liveness_payload(
    nodes: list[InferenceNodeResponse],
    at: datetime,
    replicas: list[ReplicaState] | None = None,
    certificate_expiries: list[CertificateExpiry] | None = None,
    refused_request_lines: list[str] | None = None,
    machine_restart_counts: dict[str, int] | None = None,
) -> bytes:
    """The series' text-exposition payload for one cycle.

    ``inference_node_id`` and ``display_name`` label every sample; the value
    is 1 while the node's session lease is live or while it restarts for a
    software update the operator requested (``counts_as_heard_from``), and 0
    after that, the same ladder the node list and the replica deploy stage read. For a node whose lease
    is live, the payload also carries its API gateway connection and its
    replicas' run and route states. For every node, whatever its connection, it
    carries the machine restarts of its open streak (``machine_restart_counts``, by
    inference node id; a node not in it has none) and whether each of its replicas
    was stopped after repeated machine restarts.
    """
    lines: list[str] = []
    connected_node_ids: set[str] = set()
    for node in nodes:
        node_labels = (
            f'inference_node_id="{node.inference_node_id}",'
            f'display_name="{_escape_label_value(node.display_name)}"'
        )
        connected = node.connection_status == "connected"
        lines.append(f"{SERIES}{{{node_labels}}} {1 if counts_as_heard_from(node) else 0}")
        lines.append(
            f"{MACHINE_RESTART_STREAK_SERIES}{{{node_labels}}} "
            f"{(machine_restart_counts or {}).get(str(node.inference_node_id), 0)}"
        )
        if not connected:
            continue
        connected_node_ids.add(str(node.inference_node_id))
        gateway_phase = (node.inference_gateway_connection or {}).get("phase")
        lines.append(
            f"{GATEWAY_CONNECTION_SERIES}{{{node_labels}}} "
            f"{1 if gateway_phase == _GATEWAY_CONNECTION_CONNECTED else 0}"
        )
        if node.gpu_health_monitoring_state in ("running", "failed"):
            lines.append(
                f"{GPU_HEALTH_MONITORING_SERIES}{{{node_labels}}} "
                f"{1 if node.gpu_health_monitoring_state == 'running' else 0}"
            )
    display_names = {str(node.inference_node_id): node.display_name for node in nodes}
    for replica in replicas or []:
        if replica.inference_node_id not in display_names:
            continue
        replica_labels = (
            f'inference_node_id="{replica.inference_node_id}",'
            f'display_name="{_escape_label_value(display_names[replica.inference_node_id])}",'
            f'inference_service_id="{_escape_label_value(replica.inference_service_id)}",'
            f'inference_service_replica_id="'
            f'{_escape_label_value(replica.inference_service_replica_id)}",'
            f'routing_model_id="{_escape_label_value(replica.routing_model_id or "")}"'
        )
        lines.append(
            f"{REPLICA_STOPPED_AFTER_MACHINE_RESTARTS_SERIES}{{{replica_labels}}} "
            f"{1 if replica.stopped_after_machine_restarts else 0}"
        )
        if replica.inference_node_id not in connected_node_ids:
            continue
        lines.append(f"{REPLICA_RUNNING_SERIES}{{{replica_labels}}} {1 if replica.running else 0}")
        lines.append(
            f"{REPLICA_ROUTABLE_SERIES}{{{replica_labels}}} {1 if replica.routable else 0}"
        )
        if replica.report_age_seconds is not None:
            lines.append(
                f"{REPLICA_REPORT_AGE_SERIES}{{{replica_labels}}} "
                f"{round(replica.report_age_seconds)}"
            )
        for gpu_uuid, vram_allocated_bytes in replica.vram_allocated_bytes_by_gpu_uuid.items():
            lines.append(
                f"{REPLICA_GPU_VRAM_ALLOCATED_SERIES}"
                f'{{{replica_labels},gpu_uuid="{_escape_label_value(gpu_uuid)}"}} '
                f"{vram_allocated_bytes}"
            )
    # The certificates the control plane cannot renew itself, in the same push
    # (control_plane/certificate_expiry_series.py).
    lines += certificate_expiry_lines(certificate_expiries or [])
    # This instance's cumulative refused-request counts
    # (control_plane/refused_request_series.py).
    lines += refused_request_lines or []
    # The timestamp: the exposition format's optional trailing field, so a
    # cycle that lands late still samples the moment it read the truth.
    seconds = int(at.timestamp())
    return ("\n".join(f"{line} {seconds}" for line in lines) + "\n").encode()


class NodeLivenessSeriesRunner:
    """Writes the liveness series on an interval, forever.

    Started in the backend's lifespan beside the smoke test runner and
    stopped with it. One cycle reads every registered node and pushes one
    sample each; a cycle that fails is logged with its complete reason and
    the next cycle runs anyway.
    """

    def __init__(self, database_sessions: async_sessionmaker[AsyncSession]) -> None:
        self._database_sessions = database_sessions

    async def run(self) -> None:
        """The periodic loop; one cycle per interval, forever."""
        while True:
            try:
                await self._cycle_once()
            except Exception as exc:  # noqa: BLE001 -- last-resort cycle guard, reason kept
                log_expected_exception(
                    "The inference node liveness series cycle failed (%s): %s; "
                    "the next cycle runs on schedule",
                    type(exc).__name__,
                    exc,
                )
            await asyncio.sleep(settings.node_liveness_series_interval_seconds)

    async def _cycle_once(self) -> None:
        import_url = settings.victoria_metrics_import_url
        if import_url is None:
            return
        async with self._database_sessions() as database_session:
            nodes = await read_inference_nodes(database_session)
            read_at = datetime.now(UTC)
            replicas = await read_replica_states(database_session, read_at)
            certificate_expiries = await read_certificate_expiries(database_session)
            machine_restart_counts = await open_machine_restart_counts(database_session, read_at)
        payload = liveness_payload(
            nodes,
            read_at,
            replicas,
            certificate_expiries,
            refused_request_counter.lines(),
            machine_restart_counts,
        )
        # The import endpoint is VictoriaMetrics', one of the control plane's own
        # services: the client never goes through the operator's proxy.
        async with await internal_service_http_client() as client:
            await push_liveness_payload(client, import_url, payload)


async def read_replica_states(
    database_session: AsyncSession, read_at: datetime
) -> list[ReplicaState]:
    """Every desired replica's run, route and report-age state, from the stored
    observations."""
    from control_plane.inference_service_inventory import replica_views_by_inference_node_id

    views = await replica_views_by_inference_node_id(database_session)
    return [
        ReplicaState(
            inference_node_id=str(inference_node_id),
            inference_service_id=view.inference_service_id,
            inference_service_replica_id=view.inference_service_replica_id,
            routing_model_id=view.routing_model_id,
            running=view.phase == READY_REPLICA_PHASE,
            routable=(
                view.inference_gateway_route is not None
                and view.inference_gateway_route.phase == _ROUTE_PHASE_ROUTABLE
            ),
            stopped_after_machine_restarts=(
                view.phase == FAILED_REPLICA_PHASE
                and view.error is not None
                and view.error.code == STOPPED_AFTER_MACHINE_RESTARTS_CODE
            ),
            report_age_seconds=(
                None
                if (observed_at := as_utc(view.observed_at)) is None
                else max(0.0, (read_at - observed_at).total_seconds())
            ),
            vram_allocated_bytes_by_gpu_uuid={
                allocation.gpu_uuid: allocation.vram_allocated_bytes
                for allocation in view.desired_gpu_allocations
            },
        )
        for inference_node_id, replica_views in views.items()
        for view in replica_views.values()
    ]


async def push_liveness_payload(
    client: AsyncHttpClient, import_url: str, payload: bytes
) -> None:
    """Append one cycle's samples, logging a refusal in full.

    An unreachable VictoriaMetrics is logged and skipped: the PostgreSQL
    connection state is the authority, and one missed sample costs a trend
    point, never a decision.
    """
    try:
        response = await client.post(import_url, content=payload)
        if response.status_code >= 300:
            logger.warning(
                "VictoriaMetrics refused the inference node liveness series "
                "(HTTP %d): %s",
                response.status_code,
                response.text[:200],
            )
    except httpx.HTTPError as exc:
        logger.warning(
            "Could not push the inference node liveness series to %s (%s): %s",
            import_url,
            type(exc).__name__,
            exc,
        )


def start_node_liveness_series_runner(
    database_sessions: async_sessionmaker[AsyncSession],
) -> asyncio.Task[None]:
    """Start the liveness series writer as a lifespan task."""
    runner = NodeLivenessSeriesRunner(database_sessions)
    return asyncio.create_task(runner.run(), name="node-liveness-series-runner")
