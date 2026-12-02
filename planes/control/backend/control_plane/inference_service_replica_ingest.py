"""What an inference node reports about its replicas becomes rows and cached progress.

PostgreSQL keeps what an operator still needs after a restart: the phase, the complete
sanitized error, the GPU and port allocations, and every container's state. Redis keeps
what is worthless a minute later: the progress percent, the status line whose elapsed
seconds tick every two seconds, and the measured VRAM (spec decision 11).

Three inputs reach these functions. A ``NodeSnapshot`` is the node's complete view of the
replicas it tracks and replaces their rows, keeping the row of a replica still desired
here that it does not mention -- that row is how a refusal survives (see
``replace_inference_service_replica_statuses``). A
``NodeEvent.inference_service_replica`` upserts one row, and
only when something durable changed, so a ticking status line costs no write. A
``ResourceResult`` of kind ``RESOURCE_KIND_INFERENCE_SERVICE_REPLICA`` carries the
internal ``ResourcePhase``, a different enum from the operator-facing replica phase, and
updates its own column and the error.
"""

import logging
import uuid
from collections.abc import Iterable
from datetime import UTC, datetime
from enum import Enum

from sqlalchemy import delete, func, select
from sqlalchemy.ext.asyncio import AsyncSession

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.inference_node_administrative_state import (
    delete_confirmed_inference_service_replica_removals,
)
from control_plane.models import (
    DesiredInferenceServiceReplicaRow,
    ObservedInferenceGatewayRouteRow,
    ObservedInferenceServiceReplicaEventRow,
    ObservedInferenceServiceReplicaStatusRow,
)
from control_plane.observed_progress import (
    InferenceServiceReplicaProgressSnapshot,
    ReplicaGpuMeasurement,
)
from control_plane.protobuf_storage import (
    ERROR_MESSAGE_MAX_CHARACTERS,
    error_detail_to_storage,
    timestamp_to_datetime,
)

logger = logging.getLogger("uvicorn.error")

# The phase a replica has before the node has said anything about it: the operator asked
# for it and nothing has been done to it yet. Defined once, here, and imported by the
# inventory, so one concept has one constant.
PENDING_REPLICA_PHASE = pb.InferenceServiceReplicaPhase.Name(
    pb.INFERENCE_SERVICE_REPLICA_PHASE_PENDING
)
READY_REPLICA_PHASE = pb.InferenceServiceReplicaPhase.Name(
    pb.INFERENCE_SERVICE_REPLICA_PHASE_READY
)
FAILED_REPLICA_PHASE = pb.InferenceServiceReplicaPhase.Name(
    pb.INFERENCE_SERVICE_REPLICA_PHASE_FAILED
)
UNSPECIFIED_REPLICA_PHASE = pb.InferenceServiceReplicaPhase.Name(
    pb.INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED
)
FAILED_RESOURCE_PHASE = pb.ResourcePhase.Name(pb.RESOURCE_PHASE_FAILED)
UNSPECIFIED_RESOURCE_PHASE = pb.ResourcePhase.Name(pb.RESOURCE_PHASE_UNSPECIFIED)
# The two phase sets ``error_after`` reads; see its docstring for the rule.
REPLICA_PHASES_THAT_NEVER_CLEAR_THE_ERROR = frozenset(
    {FAILED_REPLICA_PHASE, UNSPECIFIED_REPLICA_PHASE}
)
RESOURCE_PHASES_THAT_NEVER_CLEAR_THE_ERROR = frozenset(
    {FAILED_RESOURCE_PHASE, UNSPECIFIED_RESOURCE_PHASE}
)
# What makes a row worth writing. The status line is deliberately absent: it carries the
# elapsed time and changes every two seconds without telling an operator anything new.
DURABLE_FIELDS = (
    "phase",
    "gpu_allocations",
    "port_allocations",
    "inference_gateway_route_phase",
    "inference_gateway_session_id",
    "inference_gateway_route_changed_at",
    "inference_gateway_route_error",
    "containers",
    "error",
)
# Every identifier these rows store is String(64). A longer value would raise at commit
# rather than at the payload that carried it, taking the rest of a snapshot or the whole
# management stream down with it, so ``_fits_string_64_columns`` checks them first.
_MAX_STRING_64_LENGTH = 64


def _same_durable_value(stored: object, reported: object) -> bool:
    """Whether a durable column already holds the reported value. A timestamp compares
    as an instant: SQLite hands back a naive datetime for a column PostgreSQL keeps with
    its zone, and both mean UTC here."""
    if isinstance(stored, datetime) and isinstance(reported, datetime):
        return stored.replace(tzinfo=stored.tzinfo or UTC) == reported
    return stored == reported


def error_after(
    existing_error: dict | None,
    incoming_error: dict | None,
    incoming_phase: str,
    phases_that_never_clear_the_error: frozenset[str],
) -> dict | None:
    """The one rule for the observed row's ``error`` column.

    Shared by the snapshot and event writers here, the only writers of the observed row.

    A replica status and a replica ``ResourceResult`` both write ``error``, and neither
    sees what the other knows. An incoming payload that carries an error always wins: it
    is the newest reason. An incoming payload *without* an error clears the stored one
    only when its own phase is neither FAILED nor UNSPECIFIED, because those two phases
    say a failure is still the current state while saying nothing about its reason -- a
    status repeating FAILED with an empty ``error`` field, or a payload whose phase this
    control plane does not recognize, must never erase the reason the operator needs to
    act. Any other phase (READY, MODEL_LOADING, RESOURCE_PHASE_READY, ...) means the
    replica moved on, so the stored reason is stale and goes.

    ``phases_that_never_clear_the_error`` is the caller's enum:
    ``REPLICA_PHASES_THAT_NEVER_CLEAR_THE_ERROR`` for a status,
    ``RESOURCE_PHASES_THAT_NEVER_CLEAR_THE_ERROR`` for a resource result.
    """
    if incoming_error is not None:
        return incoming_error
    if incoming_phase in phases_that_never_clear_the_error:
        return existing_error
    return None


def _fits_string_64_columns(
    values: dict[str, str], *, what: str, replica_id: str, node_id: uuid.UUID
) -> bool:
    """Whether every value fits the ``String(64)`` column that stores it.

    Checked before the session is touched, so a payload the database would reject is
    skipped on its own and everything else in the same snapshot or stream still commits.
    The warning names the field, its length, and what fits, so an operator can tell which
    identifier the node is sending too long.
    """
    for field, value in values.items():
        if len(value) > _MAX_STRING_64_LENGTH:
            logger.warning(
                "Ignoring %s for inference service replica %r from inference node %s: its "
                "%s is %d characters, more than the %d this control plane stores",
                what,
                replica_id,
                node_id,
                field,
                len(value),
                _MAX_STRING_64_LENGTH,
            )
            return False
    return True


class ReplicaStatusOutcome(str, Enum):
    """What happened to one ``InferenceServiceReplicaStatus``, for the caller to decide
    whether it belongs in Redis and on the notification bus.

    ``IGNORED`` covers both a replica the control plane no longer desires on this node
    and a status too malformed to store at all -- neither leaves any trace beyond the
    log. ``UNCHANGED`` and ``STORED`` both describe a legitimately tracked replica, so
    progress caching and the bus publish happen for either: the status line ticks every
    two seconds whether or not a durable field moved.
    """

    IGNORED = "ignored"
    UNCHANGED = "unchanged"
    STORED = "stored"


async def desired_replica_ids_on_node(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> set[str]:
    """Every replica id the control plane holds a desired row for on one inference node:
    the wanted ones and the removed ones whose stop the node has not confirmed yet.

    Both are tracked: a removed replica's statuses (STOPPING, STOPPED, FAILED when the
    stop fails) are what the operator reads until it is gone. The desired state the node
    receives leaves the removed ones out (``desired_state``)."""
    return set(
        (
            await database_session.scalars(
                select(DesiredInferenceServiceReplicaRow.inference_service_replica_id).where(
                    DesiredInferenceServiceReplicaRow.inference_node_id == inference_node_id
                )
            )
        ).all()
    )


async def removed_replica_ids_on_node(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> set[str]:
    """The replicas removed from one inference node whose stop it has not confirmed."""
    return set(
        (
            await database_session.scalars(
                select(DesiredInferenceServiceReplicaRow.inference_service_replica_id).where(
                    DesiredInferenceServiceReplicaRow.inference_node_id == inference_node_id,
                    DesiredInferenceServiceReplicaRow.removal_requested_at.is_not(None),
                )
            )
        ).all()
    )


def _enum_name(
    enum_wrapper,
    value: int,
    *,
    unspecified_name: str,
    field: str,
    replica_id: str,
    node_id: uuid.UUID,
) -> str:
    """One protobuf enum value's name, tolerating a value this control plane does not
    recognize.

    A node newer than this control plane build can report an enum value it has never
    seen -- a replica phase, a resource phase, a container state or health, or a port
    protocol. The field is still worth storing, so an unrecognized value is recorded as
    unspecified rather than raised, with the numeric value kept in the warning so it is
    distinguishable from a value that is genuinely unspecified.
    """
    try:
        return enum_wrapper.Name(value)
    except ValueError:
        logger.warning(
            "Inference service replica %s on inference node %s reported %s value %d, "
            "which this control plane does not recognize; recording it as unspecified",
            replica_id,
            node_id,
            field,
            value,
        )
        return unspecified_name


def _container_status_to_storage(
    container: pb.ContainerStatus, *, replica_id: str, node_id: uuid.UUID
) -> dict:
    started_at = timestamp_to_datetime(container.started_at)
    finished_at = (
        timestamp_to_datetime(container.finished_at) if container.HasField("finished_at") else None
    )
    return {
        "name": container.name,
        "state": _enum_name(
            pb.ContainerState,
            container.state,
            unspecified_name=pb.ContainerState.Name(pb.CONTAINER_STATE_UNSPECIFIED),
            field="container state",
            replica_id=replica_id,
            node_id=node_id,
        ),
        "health": _enum_name(
            pb.ContainerHealth,
            container.health,
            unspecified_name=pb.ContainerHealth.Name(pb.CONTAINER_HEALTH_UNSPECIFIED),
            field="container health",
            replica_id=replica_id,
            node_id=node_id,
        ),
        "exit_code": container.exit_code,
        "restart_count": container.restart_count,
        "started_at": started_at.isoformat() if started_at is not None else None,
        "status_message": container.status_message[:ERROR_MESSAGE_MAX_CHARACTERS],
        # The wire's empty string is "no value"; stored as null, never as "".
        "model_image_id": container.model_image_id or None,
        "runtime_container_name": container.runtime_container_name or None,
        "runtime_container_id": container.runtime_container_id or None,
        "runtime_image_id": container.runtime_image_id or None,
        "finished_at": finished_at.isoformat() if finished_at is not None else None,
        "oom_killed": container.oom_killed,
    }


def _route_phase_name(phase: int) -> str:
    try:
        return pb.InferenceGatewayRoutePhase.Name(phase)
    except ValueError:
        return pb.InferenceGatewayRoutePhase.Name(pb.INFERENCE_GATEWAY_ROUTE_PHASE_UNSPECIFIED)


def _inference_gateway_route_columns(status: pb.InferenceServiceReplicaStatus) -> dict:
    """The replica's combined route status as the row's four typed columns; every one
    None when the node reported no route status."""
    if not status.HasField("inference_gateway_route"):
        return {
            "inference_gateway_route_phase": None,
            "inference_gateway_session_id": None,
            "inference_gateway_route_changed_at": None,
            "inference_gateway_route_error": None,
        }
    route = status.inference_gateway_route
    return {
        "inference_gateway_route_phase": _route_phase_name(route.phase),
        "inference_gateway_session_id": route.inference_gateway_session_id or None,
        "inference_gateway_route_changed_at": timestamp_to_datetime(route.changed_at),
        "inference_gateway_route_error": (
            error_detail_to_storage(route.error) if route.HasField("error") else None
        ),
    }


def _inference_gateway_routes_to_storage(
    status: pb.InferenceServiceReplicaStatus, inference_node_id: uuid.UUID
) -> list[dict]:
    """Each API gateway's acknowledgement as the rows of
    ``observed_inference_gateway_routes`` store it, sorted by API gateway. An entry that
    names no API gateway, or one that is not a machine id, is not one API gateway's and
    is skipped with a warning; a second entry for the same API gateway is skipped too."""
    rows: dict[uuid.UUID, dict] = {}
    for route in status.inference_gateway_routes:
        try:
            api_gateway = uuid.UUID(route.api_gateway_control_plane_node_id)
        except ValueError:
            logger.warning(
                "Ignoring an API gateway route acknowledgement for inference service replica "
                "%s from inference node %s: it names API gateway %r, which is not a "
                "control-plane machine id",
                status.inference_service_replica_id,
                inference_node_id,
                route.api_gateway_control_plane_node_id,
            )
            continue
        if api_gateway in rows:
            logger.warning(
                "Ignoring a second route acknowledgement of API gateway %s for inference "
                "service replica %s from inference node %s",
                api_gateway,
                status.inference_service_replica_id,
                inference_node_id,
            )
            continue
        rows[api_gateway] = {
            "api_gateway_control_plane_node_id": api_gateway,
            "phase": _route_phase_name(route.phase),
            "inference_gateway_session_id": route.inference_gateway_session_id or None,
            "changed_at": timestamp_to_datetime(route.changed_at),
            "error": error_detail_to_storage(route.error) if route.HasField("error") else None,
        }
    return [rows[key] for key in sorted(rows)]


async def _stored_inference_gateway_routes(
    database_session: AsyncSession, inference_service_replica_id: str
) -> list[dict]:
    rows = (
        await database_session.scalars(
            select(ObservedInferenceGatewayRouteRow)
            .where(
                ObservedInferenceGatewayRouteRow.inference_service_replica_id
                == inference_service_replica_id
            )
            .order_by(ObservedInferenceGatewayRouteRow.api_gateway_control_plane_node_id)
        )
    ).all()
    return [
        {
            "api_gateway_control_plane_node_id": row.api_gateway_control_plane_node_id,
            "phase": row.phase,
            "inference_gateway_session_id": row.inference_gateway_session_id,
            "changed_at": row.changed_at,
            "error": row.error,
        }
        for row in rows
    ]


async def _replace_inference_gateway_routes(
    database_session: AsyncSession, inference_service_replica_id: str, routes: list[dict]
) -> None:
    """Replace the replica's per-API-gateway rows with the ones the node reported."""
    await database_session.execute(
        delete(ObservedInferenceGatewayRouteRow).where(
            ObservedInferenceGatewayRouteRow.inference_service_replica_id
            == inference_service_replica_id
        )
    )
    for route in routes:
        database_session.add(
            ObservedInferenceGatewayRouteRow(
                inference_service_replica_id=inference_service_replica_id, **route
            )
        )


def replica_status_to_storage(
    status: pb.InferenceServiceReplicaStatus, inference_node_id: uuid.UUID
) -> dict | None:
    """The durable half of one status, as the observed row stores it.

    Returns ``None`` when the status cannot be stored at all -- an id longer than the
    column allows, or any other conversion failure -- so the caller skips just this one
    status: the rest of a snapshot still commits, and a single malformed event never
    kills the management stream. An unrecognized enum value is tolerated here rather
    than treated as malformed; see ``_enum_name``.
    """
    if not _fits_string_64_columns(
        {
            "inference_service_replica_id": status.inference_service_replica_id,
            "inference_service_id": status.inference_service_id,
        },
        what="a status",
        replica_id=status.inference_service_replica_id,
        node_id=inference_node_id,
    ):
        return None
    try:
        return {
            "inference_service_id": status.inference_service_id,
            "phase": _enum_name(
                pb.InferenceServiceReplicaPhase,
                status.phase,
                unspecified_name=pb.InferenceServiceReplicaPhase.Name(
                    pb.INFERENCE_SERVICE_REPLICA_PHASE_UNSPECIFIED
                ),
                field="replica phase",
                replica_id=status.inference_service_replica_id,
                node_id=inference_node_id,
            ),
            "status_message": status.status_message[:ERROR_MESSAGE_MAX_CHARACTERS],
            # The deployment's console log stream, as the node minted it; empty when
            # no stream exists (a direct-process replica, an adopted one, a node
            # without the seams wired). The console_logs package owns what the id
            # means; the status row only carries it to the inventory.
            "console_log_stream_id": status.console_log_stream_id,
            "gpu_allocations": [
                {"gpu_uuid": allocation.gpu_uuid}
                for allocation in status.gpu_allocations
            ],
            "port_allocations": [
                {
                    "container_port": port.container_port,
                    "host_port": port.host_port,
                    "host_address": port.host_address,
                    "protocol": _enum_name(
                        pb.TransportProtocol,
                        port.protocol,
                        unspecified_name=pb.TransportProtocol.Name(
                            pb.TRANSPORT_PROTOCOL_UNSPECIFIED
                        ),
                        field="port protocol",
                        replica_id=status.inference_service_replica_id,
                        node_id=inference_node_id,
                    ),
                    "exposure": _enum_name(
                        pb.IngressExposure,
                        port.exposure,
                        unspecified_name=pb.IngressExposure.Name(pb.INGRESS_EXPOSURE_UNSPECIFIED),
                        field="port exposure",
                        replica_id=status.inference_service_replica_id,
                        node_id=inference_node_id,
                    ),
                    # The publishing container, the join key onto ``containers``;
                    # null when the node named none (a direct-process engine's port).
                    "container_name": port.container_name or None,
                }
                for port in status.port_allocations
            ],
            **_inference_gateway_route_columns(status),
            "containers": [
                _container_status_to_storage(
                    container,
                    replica_id=status.inference_service_replica_id,
                    node_id=inference_node_id,
                )
                for container in status.containers
            ],
            "error": (error_detail_to_storage(status.error) if status.HasField("error") else None),
            "inference_gateway_routes": _inference_gateway_routes_to_storage(
                status, inference_node_id
            ),
        }
    except Exception as exc:
        logger.warning(
            "Ignoring status for inference service replica %s from inference node %s: %s: %s",
            status.inference_service_replica_id,
            inference_node_id,
            type(exc).__name__,
            exc,
        )
        return None


def replica_progress_snapshot(
    status: pb.InferenceServiceReplicaStatus, observed_at: datetime
) -> InferenceServiceReplicaProgressSnapshot:
    """The half of one status that is worthless a minute later."""
    return InferenceServiceReplicaProgressSnapshot(
        inference_service_replica_id=status.inference_service_replica_id,
        progress_percent=status.progress_percent,
        status_message=status.status_message[:ERROR_MESSAGE_MAX_CHARACTERS],
        gpu_measurements_by_uuid={
            allocation.gpu_uuid: ReplicaGpuMeasurement(
                vram_used_bytes=allocation.vram_used_bytes,
                vram_used_by_other_processes_bytes=allocation.vram_used_by_other_processes_bytes,
                sm_utilization_percent=allocation.sm_utilization_percent,
                memory_bandwidth_utilization_percent=(
                    allocation.memory_bandwidth_utilization_percent
                ),
                encoder_utilization_percent=allocation.encoder_utilization_percent,
                decoder_utilization_percent=allocation.decoder_utilization_percent,
            )
            for allocation in status.gpu_allocations
        },
        observed_at=observed_at.isoformat(),
    )


async def replace_inference_service_replica_statuses(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    statuses: Iterable[pb.InferenceServiceReplicaStatus],
    observed_at: datetime,
) -> None:
    """A snapshot is the node's complete view of the replicas it *tracks*.

    It is not a complete view of what the control plane knows about the node, and the
    difference matters. A replica the node refused -- a spec it could not parse, a model
    weight or image the revision does not list, a duplicate id, a direct-process node
    asked for a container -- is never tracked, so it never appears in a snapshot. Its
    only record is the FAILED ``ResourceResult`` that ``apply_inference_service_replica_
    resource_result`` stored, and the node does not resend that result while its failed
    resources are unchanged. Deleting every row of the node would therefore erase the
    only durable reason the operator has, leaving a replica that reads PENDING forever.

    So the snapshot replaces the rows of the replicas it mentions and deletes the rows of
    replicas this node is no longer asked to run; a row for a replica still desired here
    but absent from the snapshot is left exactly as it is, because it is the refusal
    record. A replica an operator removed (``removal_requested_at``) and the snapshot no
    longer contains has stopped: its desired row is deleted here too, with its observed
    row and its per-API-gateway route rows.

    A replica id already stored under a different inference node is reassigned to this
    one -- exactly as ``apply_inference_service_replica_status`` reassigns it -- rather
    than inserted again, which would violate the row's primary key. A status too
    malformed to store (see ``replica_status_to_storage``) is skipped; the rest of the
    snapshot still commits.
    """
    snapshot_statuses = {status.inference_service_replica_id: status for status in statuses}
    # A removed replica the snapshot no longer contains is gone from the node: the stop
    # is confirmed, and its desired row (with its GPU booking) and its service, when
    # that was its last replica, go now. One place decides "gone".
    confirmed = sorted(
        await removed_replica_ids_on_node(database_session, inference_node_id)
        - set(snapshot_statuses)
    )
    if confirmed:
        await delete_confirmed_inference_service_replica_removals(database_session, confirmed)
        logger.info(
            "Inference node %s no longer reports the removed inference service replicas "
            "%s; their stop is confirmed and their records are deleted",
            inference_node_id,
            confirmed,
        )
    desired_replica_ids = await desired_replica_ids_on_node(database_session, inference_node_id)
    kept = sorted(set(snapshot_statuses) | desired_replica_ids)
    removed = select(ObservedInferenceServiceReplicaStatusRow.inference_service_replica_id).where(
        ObservedInferenceServiceReplicaStatusRow.inference_node_id == inference_node_id,
        ObservedInferenceServiceReplicaStatusRow.inference_service_replica_id.notin_(kept),
    )
    # The per-API-gateway rows go with their replica's row. The foreign key cascades on
    # PostgreSQL; the explicit delete keeps one behaviour on every database.
    await database_session.execute(
        delete(ObservedInferenceGatewayRouteRow).where(
            ObservedInferenceGatewayRouteRow.inference_service_replica_id.in_(removed)
        )
    )
    await database_session.execute(
        delete(ObservedInferenceServiceReplicaStatusRow).where(
            ObservedInferenceServiceReplicaStatusRow.inference_node_id == inference_node_id,
            ObservedInferenceServiceReplicaStatusRow.inference_service_replica_id.notin_(kept),
        )
    )
    for status in snapshot_statuses.values():
        stored = replica_status_to_storage(status, inference_node_id)
        if stored is None:
            continue
        routes = stored.pop("inference_gateway_routes")
        row = await database_session.get(
            ObservedInferenceServiceReplicaStatusRow, status.inference_service_replica_id
        )
        if row is not None:
            if row.inference_node_id != inference_node_id:
                logger.warning(
                    "Inference service replica %s previously reported by inference node %s "
                    "is now reported by inference node %s; reassigning it",
                    status.inference_service_replica_id,
                    row.inference_node_id,
                    inference_node_id,
                )
                row.inference_node_id = inference_node_id
            # One rule for both writers of ``error``; see ``error_after``.
            stored["error"] = error_after(
                row.error,
                stored["error"],
                stored["phase"],
                REPLICA_PHASES_THAT_NEVER_CLEAR_THE_ERROR,
            )
            for field, value in stored.items():
                setattr(row, field, value)
            row.observed_at = observed_at
        else:
            database_session.add(
                ObservedInferenceServiceReplicaStatusRow(
                    inference_service_replica_id=status.inference_service_replica_id,
                    inference_node_id=inference_node_id,
                    resource_phase=None,
                    observed_at=observed_at,
                    **stored,
                )
            )
            await database_session.flush()
        await _replace_inference_gateway_routes(
            database_session, status.inference_service_replica_id, routes
        )


async def apply_inference_service_replica_status(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    status: pb.InferenceServiceReplicaStatus,
    observed_at: datetime,
) -> ReplicaStatusOutcome:
    """Upsert one replica row when something durable changed.

    Ordering between the two inputs is settled here rather than by arrival time. A
    snapshot is the node's complete view and replaces every row of the node, so a replica
    an operator undeployed disappears with the next snapshot. An event can still arrive
    for that replica afterwards -- the node reports the last status of a replica it is
    stopping, and the undeploy raced it -- and applying it would make the removed replica
    reappear until the following snapshot. An event for a replica the control plane no
    longer desires on this node is therefore recorded in the log and ignored here, and so
    is a status too malformed to store (see ``replica_status_to_storage``): both return
    ``IGNORED`` so the caller writes neither Redis progress nor a bus notification.
    """
    desired_replica_ids = await desired_replica_ids_on_node(database_session, inference_node_id)
    if status.inference_service_replica_id not in desired_replica_ids:
        logger.info(
            "Ignoring status for inference service replica %s, which inference node %s is "
            "no longer asked to run; the control plane desires %s there",
            status.inference_service_replica_id,
            inference_node_id,
            sorted(desired_replica_ids),
        )
        return ReplicaStatusOutcome.IGNORED
    stored = replica_status_to_storage(status, inference_node_id)
    if stored is None:
        return ReplicaStatusOutcome.IGNORED
    routes = stored.pop("inference_gateway_routes")
    row = await database_session.get(
        ObservedInferenceServiceReplicaStatusRow, status.inference_service_replica_id
    )
    if row is not None:
        # One rule for both writers of ``error``; see ``error_after``. It runs before the
        # durable comparison below, so a status that changes nothing but the error rule
        # would have kept still counts as UNCHANGED.
        stored["error"] = error_after(
            row.error,
            stored["error"],
            stored["phase"],
            REPLICA_PHASES_THAT_NEVER_CLEAR_THE_ERROR,
        )
    if row is not None and row.inference_node_id == inference_node_id:
        if all(
            _same_durable_value(getattr(row, field), stored[field]) for field in DURABLE_FIELDS
        ) and routes == await _stored_inference_gateway_routes(
            database_session, status.inference_service_replica_id
        ):
            return ReplicaStatusOutcome.UNCHANGED
        for field, value in stored.items():
            setattr(row, field, value)
        row.observed_at = observed_at
        await _replace_inference_gateway_routes(
            database_session, status.inference_service_replica_id, routes
        )
        return ReplicaStatusOutcome.STORED
    if row is not None:
        logger.warning(
            "Inference service replica %s previously reported by inference node %s is now "
            "reported by inference node %s; reassigning it",
            status.inference_service_replica_id,
            row.inference_node_id,
            inference_node_id,
        )
        row.inference_node_id = inference_node_id
        for field, value in stored.items():
            setattr(row, field, value)
        row.observed_at = observed_at
        await _replace_inference_gateway_routes(
            database_session, status.inference_service_replica_id, routes
        )
        return ReplicaStatusOutcome.STORED
    database_session.add(
        ObservedInferenceServiceReplicaStatusRow(
            inference_service_replica_id=status.inference_service_replica_id,
            inference_node_id=inference_node_id,
            resource_phase=None,
            observed_at=observed_at,
            **stored,
        )
    )
    await database_session.flush()
    await _replace_inference_gateway_routes(
        database_session, status.inference_service_replica_id, routes
    )
    return ReplicaStatusOutcome.STORED


async def apply_inference_service_replica_resource_result(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    resource_result: pb.ResourceResult,
    observed_at: datetime,
) -> None:
    """Reflect one replica ``ResourceResult`` on the node's observed row.

    ``resource_id`` is the ``inference_service_replica_id``. When no row exists yet -- the
    node reports a rejection before it has reported any status -- one is created from the
    desired replica so the failure is visible immediately; a result for a replica this
    node was never asked to run is logged with its phase and ignored. A row that already
    belongs to a different inference node is reassigned here exactly as a status event
    reassigns it in ``apply_inference_service_replica_status``, with a WARNING naming both
    nodes, rather than left silently overwritten in place under the wrong owner.
    """
    inference_service_replica_id = resource_result.resource_id
    resource_phase = _enum_name(
        pb.ResourcePhase,
        resource_result.phase,
        unspecified_name=pb.ResourcePhase.Name(pb.RESOURCE_PHASE_UNSPECIFIED),
        field="resource phase",
        replica_id=inference_service_replica_id,
        node_id=inference_node_id,
    )
    row = await database_session.get(
        ObservedInferenceServiceReplicaStatusRow, inference_service_replica_id
    )
    if row is not None and row.inference_node_id != inference_node_id:
        logger.warning(
            "Inference service replica %s previously reported by inference node %s is now "
            "reported by inference node %s; reassigning it",
            inference_service_replica_id,
            row.inference_node_id,
            inference_node_id,
        )
        row.inference_node_id = inference_node_id
    if row is None:
        desired = await database_session.get(
            DesiredInferenceServiceReplicaRow, inference_service_replica_id
        )
        if desired is None or desired.inference_node_id != inference_node_id:
            logger.warning(
                "Ignoring resource result for inference service replica %r that is not "
                "desired on inference node %s (phase=%s)",
                inference_service_replica_id,
                inference_node_id,
                resource_phase,
            )
            return
        row = ObservedInferenceServiceReplicaStatusRow(
            inference_service_replica_id=inference_service_replica_id,
            inference_node_id=inference_node_id,
            inference_service_id=desired.inference_service_id,
            phase=PENDING_REPLICA_PHASE,
            status_message="",
            gpu_allocations=[],
            port_allocations=[],
            containers=[],
            error=None,
        )
        database_session.add(row)
    row.resource_phase = resource_phase
    # One rule for both writers of ``error``; see ``error_after``.
    row.error = error_after(
        row.error,
        (
            error_detail_to_storage(resource_result.error)
            if resource_result.HasField("error")
            else None
        ),
        resource_phase,
        RESOURCE_PHASES_THAT_NEVER_CLEAR_THE_ERROR,
    )
    row.observed_at = observed_at


async def _inference_service_of_event(
    database_session: AsyncSession, event: pb.InferenceServiceReplicaEvent
) -> str | None:
    """The inference service of the event's replica: the one the node named, else the
    one the replica's desired row names (a node of an earlier release sends none), else
    None (an ``events-lost`` event, or a replica the control plane no longer holds)."""
    if event.inference_service_id:
        return event.inference_service_id
    if not event.inference_service_replica_id:
        return None
    return await database_session.scalar(
        select(DesiredInferenceServiceReplicaRow.inference_service_id).where(
            DesiredInferenceServiceReplicaRow.inference_service_replica_id
            == event.inference_service_replica_id
        )
    )


async def record_inference_service_replica_event(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    event: pb.InferenceServiceReplicaEvent,
    received_at: datetime,
) -> bool:
    """Store one reconciliation event; returns whether it was new.

    Events are delivered at least once, so an ``event_id`` already stored is the node
    replaying after a reconnect and is left exactly as it is -- but it is logged, with
    both the incoming and the stored ``event_sequence``, never silently dropped. A new
    event whose ``event_sequence`` is at or below the highest one already stored for this
    node is also expected after a reconnect -- the node's outbox may legitimately replay
    -- so it is stored like any other event, but logged with both sequences so the
    reordering stays visible to an operator.

    An event carrying a value no ``String(64)`` column can hold is skipped with a warning
    naming the field rather than raised, so one malformed event costs that event and not
    the node's whole management stream; it returns ``False`` like a replayed event.
    """
    if not _fits_string_64_columns(
        {
            "event_id": event.event_id,
            "inference_service_replica_id": event.inference_service_replica_id,
            "inference_service_id": event.inference_service_id,
            "spec_fingerprint": event.spec_fingerprint,
            "transition_id": event.transition_id,
            "kind": event.kind,
            "error_report_id": event.error_report_id,
        },
        what="a reconciliation event",
        replica_id=event.inference_service_replica_id,
        node_id=inference_node_id,
    ):
        return False
    existing = await database_session.get(ObservedInferenceServiceReplicaEventRow, event.event_id)
    if existing is not None:
        logger.info(
            "Ignoring already-stored inference service replica event %s for replica %s "
            "on inference node %s (incoming_event_sequence=%d, stored_event_sequence=%d)",
            event.event_id,
            event.inference_service_replica_id,
            inference_node_id,
            event.event_sequence,
            existing.event_sequence,
        )
        return False
    highest_stored_event_sequence = await latest_inference_service_replica_event_sequence(
        database_session, inference_node_id
    )
    if event.event_sequence <= highest_stored_event_sequence:
        logger.warning(
            "Inference service replica event %s for replica %s on inference node %s "
            "arrived out of order (incoming_event_sequence=%d, "
            "highest_stored_event_sequence=%d); storing it anyway since the node's "
            "outbox may legitimately replay after a reconnect",
            event.event_id,
            event.inference_service_replica_id,
            inference_node_id,
            event.event_sequence,
            highest_stored_event_sequence,
        )
    database_session.add(
        ObservedInferenceServiceReplicaEventRow(
            event_id=event.event_id,
            inference_node_id=inference_node_id,
            inference_service_replica_id=event.inference_service_replica_id,
            inference_service_id=await _inference_service_of_event(database_session, event),
            event_sequence=event.event_sequence,
            desired_state_revision=event.desired_state_revision,
            spec_fingerprint=event.spec_fingerprint,
            transition_id=event.transition_id,
            occurred_at=timestamp_to_datetime(event.occurred_at) or received_at,
            phase_from=_enum_name(
                pb.InferenceServiceReplicaPhase,
                event.phase_from,
                unspecified_name=UNSPECIFIED_REPLICA_PHASE,
                field="event phase_from",
                replica_id=event.inference_service_replica_id,
                node_id=inference_node_id,
            ),
            phase_to=_enum_name(
                pb.InferenceServiceReplicaPhase,
                event.phase_to,
                unspecified_name=UNSPECIFIED_REPLICA_PHASE,
                field="event phase_to",
                replica_id=event.inference_service_replica_id,
                node_id=inference_node_id,
            ),
            kind=event.kind,
            error=error_detail_to_storage(event.error) if event.HasField("error") else None,
            context=dict(event.context),
            # Empty on the wire when the node wrote no error report.
            error_report_id=event.error_report_id or None,
            received_at=received_at,
        )
    )
    return True


async def latest_inference_service_replica_event_sequence(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> int:
    """The highest replica event sequence stored for one node; 0 when it has sent none.

    Replica events travel on their own event stream, numbered independently of the
    node's other streams, so this is both the out-of-order check's high-water mark and
    ``ControlHello.last_received_inference_service_replica_event_sequence``.

    It is a ``MAX``, not a count and not a contiguity check: a stream's sequences may be
    sparse (the streams once shared one counter, so a stream that inherited its numbers
    skips the ones the other kinds took), and the highest sequence the stream delivered
    is exactly the point to resume from. A gap below that high-water mark is not
    silently absorbed here either -- the node itself reports retention gaps as an
    ``events-lost`` event, which is stored like any other and keeps the loss visible to
    an operator.
    """
    highest = await database_session.scalar(
        select(func.max(ObservedInferenceServiceReplicaEventRow.event_sequence)).where(
            ObservedInferenceServiceReplicaEventRow.inference_node_id == inference_node_id
        )
    )
    return int(highest or 0)
