"""The connection status an operator reads for one inference node.

The raw connection status (``connected``, ``disconnected``, ``lost``, from the
session lease: ``control_plane/inference_node_liveness.py``) says whether the
control plane hears from the node. It cannot tell a node that restarts because
the operator asked for a software update from a node that went away: an update
ends with the node exiting and starting again into the new release, and for
those seconds the raw status is ``disconnected``. This module reads the facts the
control plane already holds about the update -- the node's desired release
(the pin and when it was requested), the update notices the node reported
since then, the version the node last reported, when its connection ended,
and the error report the update wrote -- and answers the status the operator
reads, with the sentence every surface shows:

- ``connected``: the node's session is open, or it ended less than
  ``inference_node_reconnecting_after_seconds`` (10 seconds) ago: a node that is back
  at once never changes its badge, and the message says that the connection ended. A
  late telemetry sample on an open session is no sign of a lost connection.
- ``reconnecting``: the raw status is ``disconnected`` and the connection ended longer
  ago than that, but less than one session lease ago (``reconnecting_window_seconds``),
  by the session's own record. A session the control plane refused or failed, or ended because the node was
  removed, reads ``disconnected`` at once: connecting again does not resolve it.
- ``degraded``: connected, but one of the node's other connections to the control
  plane does not work: it cannot reach the API gateway (its models answer no
  requests), its metrics do not arrive, a file transfer fails, or a new connection to
  the address it is connected through fails (its machine does not trust a new
  certificate, for example): the node is lost when the connection it holds ends.
  The message names each such connection with the node's own reason
  (``degraded_connections_of``).
- ``updating``: the connection is down, an update to the pinned release is in
  flight (requested, no outcome reported yet, the node does not report the
  pinned version yet) and the connection ended after the request, less than
  the window ago.
- ``update_failed``: the same, but the node has not come back within the
  window; or the update's newest notice reports a failure or a rollback and
  the connection ended within the window after it. The node's own words win
  over the derivation.
- ``disconnected`` with the control plane as its cause: the node's session is current
  (the node keeps contacting the control plane), but the control-plane backend instance
  holding it could not renew its own lease. The message says the cause is the control
  plane, not the node, and names the instance's renewal failure report
  (``control_plane_not_recording_operator_connection_status``).
- ``disconnected`` or ``lost`` with the command that brings the node back: the control
  plane's address changed while the node was not connected, and the machine no longer has
  the one the node knows (``address_changed_operator_connection_status``).
- ``disconnected`` and ``lost``: the raw status, in every other case.

The window is the control plane's existing liveness bound
(``inference_node_lost_after_seconds``, 900 seconds by default): updating is
what disconnected means while an update is in flight, and update failed is
what lost means then. ``docs/architecture/timeouts-and-liveness.md`` states
why. The raw ``connection_status`` stays in every answer for diagnosis.
"""

import uuid
from datetime import datetime, timedelta
from typing import Literal

from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.config import settings
from control_plane.control_plane_address_change import addresses_to_connect_again
from control_plane.inference_node_liveness import (
    INFERENCE_NODE_CONNECTION_LOST_CODE,
    held_by_stale_cp_backend_instance,
)
from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    ErrorReportRow,
    InferenceNodeSessionRow,
    SoftwareUpdateNoticeRow,
)
from control_plane.stored_moments import as_utc

OperatorConnectionStatusName = Literal[
    "connected", "degraded", "reconnecting", "updating", "update_failed", "disconnected", "lost"
]

#: The end reason of a session that ended because the operator removed the node.
_INFERENCE_NODE_REMOVED_END_REASON = "inference_node_removed"

#: The notice phases that end an update attempt without the new release running.
_FAILED_UPDATE_PHASES = frozenset({"failed", "rolled-back"})
#: The notice phase that ends an update attempt with the new release running.
_HEALTHY_UPDATE_PHASE = "healthy"

#: Where the inference node files the error reports its software update writes
#: (the lifecycle manager's ``errorreports.Site``: ``DomainInferenceNodes`` and the
#: operations its update and rollback paths name).
_UPDATE_ERROR_REPORT_DOMAIN = "inference-nodes"
_UPDATE_ERROR_REPORT_OPERATIONS = ("software update", "software update rollback")

_OPERATOR_CONNECTION_STATUS_LABELS: dict[OperatorConnectionStatusName, str] = {
    "connected": "Connected",
    "degraded": "Connection degraded",
    "reconnecting": "Reconnecting",
    "updating": "Updating",
    "update_failed": "Update failed",
    "disconnected": "Disconnected",
    "lost": "Lost",
}


class OperatorConnectionStatus(BaseModel):
    """The node's connection as the operator reads it, decided by the control plane."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: connected, reconnecting, updating, update_failed, disconnected or lost.
    status: OperatorConnectionStatusName
    #: The status in operator words, as the badge shows it.
    label: str
    #: The control plane's sentence: what the status means and the next step.
    message: str
    #: The error report behind the status: the one the software update wrote, for
    #: update_failed; the control plane's own failure to record that it runs, for a
    #: disconnected node that keeps its connection. None in every other status and when
    #: no report was written.
    error_report_id: str | None = None


class LatestUpdateNotice(BaseModel):
    """The newest notice the node reported for the update in force."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    phase: str
    message: str
    occurred_at: datetime


def update_window_seconds() -> int:
    """How long an inference node may stay away after an update ended its
    connection before the update is reported failed: the liveness bound after
    which a node is lost, so the update reading and the plain reading of a node
    that does not come back change at the same moment."""
    return settings.inference_node_lost_after_seconds


def reconnecting_window_seconds() -> int:
    """How long a node whose connection ended reads ``reconnecting`` before it reads
    ``disconnected``: one session lease, the time after which the control plane gives up
    a session nobody closed. The node retries at most 10 seconds apart, so one that can
    reach the control plane is back well inside it."""
    return settings.inference_node_session_lease_duration_seconds


def _window_minutes() -> int:
    return max(1, round(update_window_seconds() / 60))


def _status(
    status: OperatorConnectionStatusName, message: str, error_report_id: str | None = None
) -> OperatorConnectionStatus:
    return OperatorConnectionStatus(
        status=status,
        label=_OPERATOR_CONNECTION_STATUS_LABELS[status],
        message=message,
        error_report_id=error_report_id,
    )


def plain_operator_connection_status(
    display_name: str, connection_status: str
) -> OperatorConnectionStatus:
    """The raw status in operator words, when no software update explains it."""
    if connection_status == "connected":
        return _status(
            "connected", f"Inference node {display_name} is connected to the control plane."
        )
    if connection_status == "lost":
        return _status(
            "lost",
            f"The control plane has not heard from inference node {display_name} for over "
            f"{_window_minutes()} minutes. Check the machine: that it is powered on, that its "
            "network reaches the control plane, and that the inference node's service runs "
            "(sudo onprem-ai-node doctor on the machine says what is wrong).",
        )
    return _status(
        "disconnected",
        f"Inference node {display_name} is not connected to the control plane. It connects "
        "again on its own as soon as it can reach the control plane; if it stays away, check "
        "the machine and its network.",
    )


#: The node's connections that make a connected node degraded when they fail, with
#: what a failure costs, in the order the message names them, after the node's next
#: connection to the control plane (``_next_connection_failure``). The connection it holds
#: is the raw status; a file transfer connection the node never opened (``DISCONNECTED``)
#: is not a failure.
_DEGRADING_CONNECTIONS: tuple[tuple[str, str], ...] = (
    ("API gateway", "its models answer no requests"),
    ("metrics", "its charts and alerts get no new data"),
    ("file transfers", "deployments, error report packages and console logs cannot be sent"),
)

_FAILED_PHASES = frozenset({"CONNECTION_PHASE_FAILED", "CONNECTION_PHASE_CONNECTING"})


class DegradedConnection(BaseModel):
    """One of a connected node's connections that does not work, as the message names it."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: The connection, as the Servers page's connectivity box names it.
    connection: str
    #: What its failure costs the operator.
    consequence: str
    #: The node's own reason, as it reported it; None when the report carries none.
    reason: str | None


def _failing(connection: dict | None) -> bool:
    """Whether a connection report says the connection does not work: FAILED, or
    CONNECTING with an error (a retry after a failure; a first CONNECTING without an
    error is a connection being opened)."""
    if connection is None:
        return False
    phase = connection.get("phase")
    if phase == "CONNECTION_PHASE_FAILED":
        return True
    return phase in _FAILED_PHASES and isinstance(connection.get("error"), dict)


def _reason_of(connection: dict) -> str | None:
    error = connection.get("error")
    message = error.get("message") if isinstance(error, dict) else None
    return message if isinstance(message, str) and message else None


def _next_connection_failure(management_connection: dict | None) -> DegradedConnection | None:
    """Why the node could not open a new connection to the address it is connected through,
    by its latest check of that address; None when it could, or reported no check."""
    connection = management_connection or {}
    address = str(connection.get("endpoint") or "").removeprefix("grpcs://")
    checks = (connection.get("recovery_fallback") or {}).get("announced_endpoint_checks") or []
    for check in checks:
        if check["endpoint"] == address and check["error"] is not None:
            return DegradedConnection(
                connection="next control plane",
                consequence="it is lost when the one it holds ends, at a restart for example",
                reason=_reason_of(check),
            )
    return None


def degraded_connections_of(
    *,
    management_connection: dict | None,
    inference_gateway_connection: dict | None,
    victoria_metrics_connection: dict | None,
    file_transfers_connection: dict | None,
) -> list[DegradedConnection]:
    """The connections of a connected node that do not work, read from the node's own
    connection reports."""
    reports = (inference_gateway_connection, victoria_metrics_connection, file_transfers_connection)
    next_connection = _next_connection_failure(management_connection)
    return ([next_connection] if next_connection is not None else []) + [
        DegradedConnection(connection=name, consequence=consequence, reason=_reason_of(report))
        for (name, consequence), report in zip(_DEGRADING_CONNECTIONS, reports, strict=True)
        if report is not None and _failing(report)
    ]


def degraded_operator_connection_status(
    display_name: str, degraded_connections: list[DegradedConnection]
) -> OperatorConnectionStatus:
    """A connected node whose other connections do not all work: each one named, with
    what it costs and the node's reason."""
    sentences = " ".join(
        f"Its {each.connection} connection does not work, so {each.consequence}"
        + (f": {each.reason}" if each.reason else ".")
        + ("" if (each.reason or ".").endswith(".") else ".")
        for each in degraded_connections
    )
    return _status(
        "degraded",
        f"Inference node {display_name} is connected to the control plane, but not every "
        f"connection works. {sentences} The node retries on its own; if it does not recover, "
        "check that the machine reaches the control plane's inference port.",
    )


def control_plane_not_recording_operator_connection_status(
    display_name: str, error_report_id: str | None
) -> OperatorConnectionStatus:
    """A node that keeps its connection while the control-plane process holding it cannot
    record that it is running: the cause is the control plane, not the node."""
    report = (
        f" Open error report {error_report_id} for the reason."
        if error_report_id is not None
        else " No error report could be written; the control plane's log has the reason."
    )
    return _status(
        "disconnected",
        f"Inference node {display_name} keeps its connection, but the control plane cannot "
        "record that it is running, so the node counts as disconnected and gets no new work. "
        "The cause is on the control plane, not on the node." + report + " Check that the "
        "control plane's database runs and has free disk space; the node counts as connected "
        "again on its own once the control plane records it.",
        error_report_id,
    )


def just_ended_operator_connection_status(display_name: str) -> OperatorConnectionStatus:
    """A node whose connection ended so recently that it still reads connected."""
    return _status(
        "connected",
        f"The connection of inference node {display_name} to the control plane ended less "
        f"than {settings.inference_node_reconnecting_after_seconds:g} seconds ago. If the "
        "node does not connect again, this shows Reconnecting.",
    )


def address_changed_operator_connection_status(
    display_name: str, connection_status: str, new_addresses: str
) -> OperatorConnectionStatus:
    """A node that lost the control plane when its address changed, and cannot find it."""
    return _status(
        "lost" if connection_status == "lost" else "disconnected",
        f"Inference node {display_name} is not connected: the control plane's address changed "
        "before the node learned the new one, and the address it knows is gone. Run on its "
        f"machine: sudo onprem-ai-node connect --control-plane-addresses {new_addresses}. It "
        "keeps its identity, models and data.",
    )


def reconnecting_operator_connection_status(display_name: str) -> OperatorConnectionStatus:
    """A node whose connection ended a moment ago and that has not connected again yet."""
    return _status(
        "reconnecting",
        f"The connection of inference node {display_name} to the control plane ended "
        f"less than {reconnecting_window_seconds()} seconds ago, and the node has not connected "
        "again yet. It connects again on its own as soon as it can reach the control plane.",
    )


def derive_operator_connection_status(
    *,
    display_name: str,
    connection_status: str,
    reported_version: str,
    pinned_version: str | None,
    update_requested_at: datetime | None,
    latest_update_notice: LatestUpdateNotice | None,
    connection_ended_at: datetime | None,
    connection_refused: bool,
    update_error_report_id: str | None,
    now: datetime,
) -> OperatorConnectionStatus:
    """The one derivation of the status an operator reads; pure, so every boundary
    is pinned by a test without a database.

    ``latest_update_notice`` is the newest notice since ``update_requested_at``;
    ``connection_ended_at`` is when the node's newest connection ended (None while
    it holds, or when the node never connected). ``connection_refused`` says the control
    plane ended that connection for a reason that connecting again does not resolve.
    """
    plain = plain_operator_connection_status(display_name, connection_status)
    if connection_status == "connected":
        return plain
    if (
        connection_status == "disconnected"
        and connection_ended_at is not None
        and not connection_refused
    ):
        away = now - connection_ended_at
        if away < timedelta(seconds=settings.inference_node_reconnecting_after_seconds):
            plain = just_ended_operator_connection_status(display_name)
        elif away < timedelta(seconds=reconnecting_window_seconds()):
            plain = reconnecting_operator_connection_status(display_name)
    if (
        pinned_version is None
        or update_requested_at is None
        or connection_ended_at is None
        or connection_ended_at < update_requested_at
    ):
        return plain
    window = timedelta(seconds=update_window_seconds())
    if latest_update_notice is not None:
        if latest_update_notice.phase == _HEALTHY_UPDATE_PHASE:
            return plain
        if latest_update_notice.phase in _FAILED_UPDATE_PHASES:
            # The node's own report of the outcome wins; it explains this drop
            # only when the drop followed it within the window.
            if connection_ended_at > latest_update_notice.occurred_at + window:
                return plain
            return _status(
                "update_failed",
                _failure_notice_message(pinned_version, latest_update_notice.message,
                                        update_error_report_id),
                update_error_report_id,
            )
    if reported_version == pinned_version:
        return plain
    if now - connection_ended_at <= window:
        return _status(
            "updating",
            f"Inference node {display_name} is restarting into release {pinned_version}, the "
            "software update you requested. It connects again on its own; if it is not back "
            f"within {_window_minutes()} minutes, this shows Update failed.",
        )
    return _status(
        "update_failed",
        f"Inference node {display_name} restarted for the software update to "
        f"{pinned_version} and has not connected again within {_window_minutes()} minutes. "
        "Check the machine: that it is powered on, that its network reaches the control "
        "plane, and that the inference node's service runs (sudo onprem-ai-node doctor on "
        "the machine says what is wrong)."
        + _error_report_sentence(update_error_report_id),
        update_error_report_id,
    )


def _failure_notice_message(
    pinned_version: str, notice_message: str, error_report_id: str | None
) -> str:
    return (
        f"The software update to {pinned_version} did not complete: {notice_message}"
        f"{'' if notice_message.endswith('.') else '.'}"
        + _error_report_sentence(error_report_id)
    )


def _error_report_sentence(error_report_id: str | None) -> str:
    if error_report_id is None:
        return ""
    return (
        f" An error report has been generated; contact support with the error report id "
        f"{error_report_id}."
    )


async def operator_connection_status_of_inference_node(
    database_session: AsyncSession,
    *,
    inference_node_id: uuid.UUID,
    display_name: str,
    reported_version: str,
    connection_status: str,
    database_current_time: datetime,
    degraded_connections: list[DegradedConnection],
) -> OperatorConnectionStatus:
    """Read the update facts for one node and derive the status the operator reads.

    A connected node is ``degraded`` when ``degraded_connections`` names a connection
    that does not work, ``connected`` otherwise."""
    if connection_status == "connected":
        if degraded_connections:
            return degraded_operator_connection_status(display_name, degraded_connections)
        return plain_operator_connection_status(display_name, connection_status)
    if connection_status == "disconnected":
        # A current session is not a node that went away, nor one restarting for an
        # update: the node still talks to the control plane.
        held_by_stale = await held_by_stale_cp_backend_instance(
            database_session, inference_node_id, database_current_time
        )
        if held_by_stale is not None:
            return control_plane_not_recording_operator_connection_status(
                display_name, held_by_stale.error_report_id
            )
    new_addresses = await addresses_to_connect_again(database_session, inference_node_id)
    if new_addresses is not None:
        return address_changed_operator_connection_status(
            display_name, connection_status, new_addresses
        )
    now = as_utc(database_current_time)
    assert now is not None  # the database answered its clock; narrows for the type checker
    newest_session = (
        await database_session.execute(
            select(
                InferenceNodeSessionRow.ended_at,
                InferenceNodeSessionRow.lease_renewed_at,
                InferenceNodeSessionRow.end_reason,
                InferenceNodeSessionRow.end_error_code,
                ControlPlaneBackendInstanceRow.process_ended_at,
            )
            .join(
                ControlPlaneBackendInstanceRow,
                ControlPlaneBackendInstanceRow.cp_backend_instance_id
                == InferenceNodeSessionRow.cp_backend_instance_id,
            )
            .where(InferenceNodeSessionRow.inference_node_id == inference_node_id)
            .order_by(InferenceNodeSessionRow.connected_at.desc())
            .limit(1)
        )
    ).tuples().first()
    # When the connection ended: the moment the session was closed, or -- for a session
    # nobody closed -- the moment its control-plane backend instance ended, or else the
    # last moment its lease was renewed.
    connection_ended_at = None
    connection_refused = False
    if newest_session is not None:
        ended_at, lease_renewed_at, end_reason, end_error_code, process_ended_at = (
            newest_session
        )
        connection_ended_at = as_utc(ended_at or process_ended_at or lease_renewed_at)
        connection_refused = end_reason == _INFERENCE_NODE_REMOVED_END_REASON or (
            end_error_code is not None
            and end_error_code != INFERENCE_NODE_CONNECTION_LOST_CODE
        )
    desired_release = await database_session.get(
        DesiredInferenceNodeLifecycleManagerReleaseRow, inference_node_id
    )
    if desired_release is None:
        return derive_operator_connection_status(
            display_name=display_name,
            connection_status=connection_status,
            reported_version=reported_version,
            pinned_version=None,
            update_requested_at=None,
            latest_update_notice=None,
            connection_ended_at=connection_ended_at,
            connection_refused=connection_refused,
            update_error_report_id=None,
            now=now,
        )
    update_requested_at = as_utc(desired_release.requested_at)
    latest_notice_row = await database_session.scalar(
        select(SoftwareUpdateNoticeRow)
        .where(
            SoftwareUpdateNoticeRow.inference_node_id == inference_node_id,
            SoftwareUpdateNoticeRow.occurred_at >= desired_release.requested_at,
        )
        .order_by(SoftwareUpdateNoticeRow.occurred_at.desc())
        .limit(1)
    )
    latest_update_notice = (
        None
        if latest_notice_row is None
        else LatestUpdateNotice(
            phase=latest_notice_row.phase,
            message=latest_notice_row.message,
            occurred_at=as_utc(latest_notice_row.occurred_at) or latest_notice_row.occurred_at,
        )
    )
    update_error_report_id = await database_session.scalar(
        select(ErrorReportRow.error_report_id)
        .where(
            ErrorReportRow.inference_node_id == inference_node_id,
            ErrorReportRow.domain == _UPDATE_ERROR_REPORT_DOMAIN,
            ErrorReportRow.operation.in_(_UPDATE_ERROR_REPORT_OPERATIONS),
            ErrorReportRow.last_occurred_at >= desired_release.requested_at,
        )
        .order_by(ErrorReportRow.last_occurred_at.desc())
        .limit(1)
    )
    return derive_operator_connection_status(
        display_name=display_name,
        connection_status=connection_status,
        reported_version=reported_version,
        pinned_version=desired_release.version,
        update_requested_at=update_requested_at,
        latest_update_notice=latest_update_notice,
        connection_ended_at=connection_ended_at,
        connection_refused=connection_refused,
        update_error_report_id=update_error_report_id,
        now=now,
    )
