"""The inference node liveness ladder, the one implementation.

``connected`` while an unexpired session lease held by a live control-plane
backend instance exists, ``disconnected`` while the node's last contact is
fresher than ``inference_node_lost_after_seconds``, ``lost`` after that. The
node list, the replica deploy stage, and the hardware fingerprint's
connected-candidate exclusion all answer from here, so every surface that asks
whether a node is alive agrees.

A live control-plane backend instance is one whose own lease is current: it renews
it at every heartbeat and keeps retrying while renewals fail. A node whose session is
current but whose holding instance's lease ran out reads ``disconnected`` (it gets no
new work while the instance cannot write); ``held_by_stale_cp_backend_instance``
answers that case, so the operator's message names the control plane as the cause.
"""

import uuid
from datetime import datetime, timedelta

from pydantic import BaseModel, ConfigDict
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.config import settings
from control_plane.database_schema_errors import SCHEMA_MISMATCH_CODE
from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    ErrorReportRow,
    InferenceNodeSessionRow,
)
from control_plane.software_updates.compatibility import (
    CONTROL_PLANE_UPDATE_REQUIRED_CODE,
    control_plane_update_required_message,
)
from control_plane.stored_moments import as_utc


#: The error code of the report a streak of failed lease renewals of a control-plane
#: backend instance writes (``ControlPlaneInstanceRegistry.maintain_cp_backend_instance_lease``).
#: Contract vocabulary; the node's status reads it back to name the report.
CP_BACKEND_INSTANCE_LEASE_RENEWAL_FAILED_CODE = "control-plane-instance-lease-renewal-failed"

#: The error code of the report an inference node's disconnect writes while replicas
#: were running on it (``InferenceManagementService``'s stream teardown), and of the
#: session row that disconnect ended. Expected: the node connects again on its own, or
#: its restart resolves it. Contract vocabulary.
INFERENCE_NODE_CONNECTION_LOST_CODE = "inference-node-connection-lost"


def inference_node_connection_lost_message(display_name: str, cause: str) -> str:
    """The operator message of a disconnect: what failed, then its cause."""
    return (
        f"Inference node {display_name} lost its connection to the control plane.\n"
        f"Cause: {cause}"
    )


def inference_node_disconnect_cause(
    end_reason: str | None,
    *,
    closed_by_inference_node: bool | None = None,
    silent_for_seconds: float | None = None,
) -> str:
    """Why the node's connection to the control plane ended, in operator words.

    ``end_reason`` is the session's end reason (``connection_lost`` when the node sent
    nothing for too long); ``closed_by_inference_node`` is True when the node closed the
    connection itself, False when it was cut before the node closed it, None when the
    reader does not know (the session row does not say)."""
    if end_reason == "connection_lost":
        if silent_for_seconds is not None:
            return (
                f"the control plane received nothing from the node for "
                f"{silent_for_seconds:.0f} seconds and ended the connection"
            )
        return "the control plane received nothing from the node and ended the connection"
    if closed_by_inference_node is True:
        return "the node closed the connection"
    if closed_by_inference_node is False:
        return "the connection was cut before the node closed it (the node stopped or the network dropped)"
    return "the connection ended (the node closed it, or the network dropped)"


class LastConnectionFailure(BaseModel):
    """Why the node's most recent session ended on a failure, when it did.

    Read from the session row that recorded the failure: the failure's error code, and
    the error report behind it when one was written. The management stream's error
    boundary writes a report for every failure it ends a stream on; the refusal of a
    node whose major version is newer than this control plane's is an expected error
    an operator resolves by updating the control plane, and writes none. A disconnect
    while replicas were running on the node carries ``INFERENCE_NODE_CONNECTION_LOST_CODE``
    and its report. A session that ended otherwise (a newer session replaced it, the node
    left with nothing running) carries no code and yields nothing.
    """

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    error_code: str
    # The error report the failure wrote, to open from the card; None when it wrote
    # none (an expected refusal).
    error_report_id: str | None
    ended_at: datetime
    # The operator's sentence for the card: what stopped the connection and what to do.
    message: str


def _connection_failure_message(
    error_code: str,
    display_name: str,
    inference_node_version: str,
    control_plane_version: str,
    end_reason: str | None = None,
) -> str:
    """What an operator reads on a disconnected node's card, by the failure's code."""
    if error_code == INFERENCE_NODE_CONNECTION_LOST_CODE:
        return inference_node_connection_lost_message(
            display_name, inference_node_disconnect_cause(end_reason)
        )
    if error_code == CONTROL_PLANE_UPDATE_REQUIRED_CODE:
        return control_plane_update_required_message(
            display_name, inference_node_version, control_plane_version
        )
    if error_code == SCHEMA_MISMATCH_CODE:
        return (
            "The control plane refuses this node's connection: its database is not at the "
            "version this control plane needs. Restart the control plane so its database "
            "update runs, or update the control plane to match its database."
        )
    return (
        "The control plane failed while serving this node's connection. This is a defect; "
        "open the error report and contact support with its id."
    )


async def last_connection_failure_of_inference_node(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    *,
    display_name: str,
    inference_node_version: str,
    control_plane_version: str,
) -> LastConnectionFailure | None:
    """The failure that ended the node's newest session, or None when it did not fail.

    The node's name and version and this control plane's version word the message of a
    refusal by version."""
    newest = (
        await database_session.execute(
            select(
                InferenceNodeSessionRow.end_error_code,
                InferenceNodeSessionRow.end_error_report_id,
                InferenceNodeSessionRow.ended_at,
                InferenceNodeSessionRow.end_reason,
            )
            .where(InferenceNodeSessionRow.inference_node_id == inference_node_id)
            .order_by(InferenceNodeSessionRow.connected_at.desc())
            .limit(1)
        )
    ).tuples().first()
    if newest is None:
        return None
    end_error_code, end_error_report_id, newest_ended_at, end_reason = newest
    if end_error_code is None or newest_ended_at is None:
        return None
    ended_at = as_utc(newest_ended_at)
    assert ended_at is not None  # checked above; narrows for the type checker
    return LastConnectionFailure(
        error_code=end_error_code,
        error_report_id=end_error_report_id,
        ended_at=ended_at,
        message=_connection_failure_message(
            end_error_code,
            display_name,
            inference_node_version,
            control_plane_version,
            end_reason,
        ),
    )


class HeldByStaleCpBackendInstance(BaseModel):
    """A node whose session is current but whose holding instance's lease ran out.

    The node keeps contacting the control plane (its session lease is renewed, and
    only the holding instance renews it, so that process runs), but the instance could
    not renew its own lease: the node reads ``disconnected`` although its connection
    holds. ``error_report_id`` is the instance's newest renewal failure report, None
    when none could be written (a database that refuses every write refuses it too).
    """

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    cp_backend_instance_id: uuid.UUID
    error_report_id: str | None


async def held_by_stale_cp_backend_instance(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    database_current_time: datetime,
) -> HeldByStaleCpBackendInstance | None:
    """Why a node with a current session reads ``disconnected``, when the reason is its
    holding instance's lease; None in every other case."""
    holding_cp_backend_instance_id = await database_session.scalar(
        select(InferenceNodeSessionRow.cp_backend_instance_id)
        .join(
            ControlPlaneBackendInstanceRow,
            ControlPlaneBackendInstanceRow.cp_backend_instance_id
            == InferenceNodeSessionRow.cp_backend_instance_id,
        )
        .where(
            InferenceNodeSessionRow.inference_node_id == inference_node_id,
            InferenceNodeSessionRow.ended_at.is_(None),
            InferenceNodeSessionRow.lease_expires_at > database_current_time,
            ControlPlaneBackendInstanceRow.process_ended_at.is_(None),
            ControlPlaneBackendInstanceRow.lease_expires_at <= database_current_time,
        )
        .order_by(InferenceNodeSessionRow.connected_at.desc())
        .limit(1)
    )
    if holding_cp_backend_instance_id is None:
        return None
    error_report_id = await database_session.scalar(
        select(ErrorReportRow.error_report_id)
        .where(
            ErrorReportRow.error_code == CP_BACKEND_INSTANCE_LEASE_RENEWAL_FAILED_CODE,
            ErrorReportRow.involved_object_ids["cp_backend_instance_id"].as_string()
            == str(holding_cp_backend_instance_id),
        )
        .order_by(ErrorReportRow.last_occurred_at.desc())
        .limit(1)
    )
    return HeldByStaleCpBackendInstance(
        cp_backend_instance_id=holding_cp_backend_instance_id,
        error_report_id=error_report_id,
    )


async def connection_status_of_inference_node(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    database_current_time: datetime,
) -> tuple[str, datetime | None, InferenceNodeSessionRow | None]:
    """One node's connection status from the live session lease.

    Returns the status, the node's last lease renewal, and the active session
    row (``None`` when there is no active session).
    """
    active_inference_node_session = (
        await database_session.scalars(
            select(InferenceNodeSessionRow)
            .join(
                ControlPlaneBackendInstanceRow,
                ControlPlaneBackendInstanceRow.cp_backend_instance_id
                == InferenceNodeSessionRow.cp_backend_instance_id,
            )
            .where(
                InferenceNodeSessionRow.inference_node_id == inference_node_id,
                InferenceNodeSessionRow.ended_at.is_(None),
                InferenceNodeSessionRow.lease_expires_at > database_current_time,
                ControlPlaneBackendInstanceRow.process_ended_at.is_(None),
                ControlPlaneBackendInstanceRow.lease_expires_at > database_current_time,
            )
            .order_by(InferenceNodeSessionRow.connected_at.desc())
            .limit(1)
        )
    ).first()
    last_contact_at = await database_session.scalar(
        select(func.max(InferenceNodeSessionRow.lease_renewed_at)).where(
            InferenceNodeSessionRow.inference_node_id == inference_node_id
        )
    )
    if active_inference_node_session is not None:
        connection_status = "connected"
    elif last_contact_at is None or last_contact_at <= (
        database_current_time - timedelta(seconds=settings.inference_node_lost_after_seconds)
    ):
        connection_status = "lost"
    else:
        connection_status = "disconnected"
    return connection_status, last_contact_at, active_inference_node_session
