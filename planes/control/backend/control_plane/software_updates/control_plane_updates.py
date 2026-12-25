"""The control plane's own software update: the offer, the request, and the status.

The release is the one the release server names as the control plane's next step
(``resolve_control_plane_offer``, docs/architecture/updates.md). An administrator
requests it; the control plane records
the request (``control_plane_software_update_requests``), checks the release manifest
against the offered digest, and asks the update-sidecar to start the update-job, which
replaces this very stack from outside it. While the update runs, the page reads the
update-job's status through the sidecar; the control-plane backend instance that serves
afterwards -- the new release's, or the previous one after a rollback -- records the
outcome on the request row once, and writes an error report for an unexpected failure.

A deployment without an update-sidecar (the development stack, a control plane run by
hand) answers the status with that reason in ``update_unavailable_reason`` and refuses
the request with the same reason: never a silent no-op. The status is the page's one
source: whether the update can start, and why not, is decided here, never in the
browser.
"""

from __future__ import annotations

import hashlib
import json
import logging
import uuid
from datetime import UTC, datetime, timedelta
from typing import Any

import httpx
from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import select, update
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission, User
from control_plane.permissions import Permission
from control_plane.build_version import installed_build_version
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.seed import record_error_report
from control_plane.models import ControlPlaneSoftwareUpdateRequestRow, UserRow
from control_plane.outbound_http import AsyncHttpClient
from control_plane.software_updates.release_version import ReleaseVersion
from control_plane.software_updates.routes import (
    DistributionServiceClient,
    _distribution_service_client,
    resolve_control_plane_offer,
    verified_release_manifest,
)
from control_plane.admin_ui import admin_ui

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/control-plane", tags=["control plane software update"])

#: The update-job's phases: in flight, then one terminal phase.
#: Queued: the machine accepted the update, which waits for another command on the
#: control plane's machine to finish.
#: An update's phases as an operator reads them, in a sentence ("while it was ...").
PHASE_WORDS = {
    "queued": "waiting to start",
    "downloading": "downloading the release",
    "migrating": "updating the database",
    "switching": "switching to the new release",
    "verifying": "checking the new release",
}

IN_FLIGHT_PHASES = frozenset({"queued", "downloading", "migrating", "switching", "verifying"})
TERMINAL_PHASES = frozenset({"healthy", "failed", "rolled-back"})

#: Why this control plane cannot update itself, when it has no update-sidecar.
NO_UPDATE_SIDECAR_REASON = (
    "This control plane was not installed with the one-line installer, so it cannot "
    "update itself from this page. Update it the way it was installed."
)

#: The error report code for an update the update-job reported as an unexpected failure.
CONTROL_PLANE_UPDATE_FAILED_CODE = "control-plane-update-failed"


class UpdateSidecarUnavailable(Exception):
    """The update-sidecar did not answer, with the whole reason.

    ``answered`` is False when nothing answered at all (refused, timed out), True when
    the sidecar answered with a failure of its own. ``still_working`` is True when the
    sidecar took the request and did not answer in time: it goes on with it.
    """

    def __init__(
        self, message: str, *, answered: bool = True, still_working: bool = False
    ) -> None:
        super().__init__(message)
        self.answered = answered
        self.still_working = still_working


class UpdateSidecarClient:
    """The control plane's one connection to its update-sidecar (one pooled async client).

    The update-sidecar is one of the control plane's own services, so the caller
    (main.py's lifespan) builds the client with ``internal_service_http_client``
    (control_plane.outbound_http): it never goes through the operator's proxy. The
    client this holds is closed by ``aclose``.
    """

    def __init__(self, base_url: str, http_client: AsyncHttpClient) -> None:
        self._base_url = base_url.rstrip("/")
        self._http_client = http_client

    async def aclose(self) -> None:
        await self._http_client.aclose()

    async def read_status(self) -> dict[str, Any]:
        return await self._call("GET", "/api/v1/control-plane-updates/read-status", None)

    async def start_update_job(
        self, target_release: str, manifest_sha256: str, update_request_id: uuid.UUID
    ) -> dict[str, Any]:
        return await self._call(
            "POST",
            "/api/v1/control-plane-updates/start-update-job",
            {
                "target_release": target_release,
                "manifest_sha256": manifest_sha256,
                "update_request_id": str(update_request_id),
            },
        )

    async def _call(self, method: str, path: str, body: dict[str, str] | None) -> dict[str, Any]:
        url = self._base_url + path
        try:
            response = await self._http_client.request(method, url, json=body)
        except httpx.RequestError as error:
            raise UpdateSidecarUnavailable(
                f"the control plane's updater did not answer "
                f"({type(error).__name__}): {error}",
                answered=False,
                still_working=isinstance(error, httpx.ReadTimeout),
            ) from error
        try:
            answer = response.json()
        except ValueError:
            answer = {"message": response.text[:2000]}
        if response.status_code >= 400:
            raise UpdateSidecarUnavailable(
                f"the control plane's updater answered HTTP {response.status_code}: "
                f"{answer.get('message', answer) if isinstance(answer, dict) else answer}"
            )
        if not isinstance(answer, dict):
            raise UpdateSidecarUnavailable(f"the control plane's updater answered {answer!r}, not an object")
        return answer


def update_sidecar_client(request: Request) -> UpdateSidecarClient | None:
    """The lifespan's client, or None when this deployment has no update-sidecar."""
    return getattr(request.app.state, "update_sidecar_client", None)


class ControlPlaneSoftwareUpdateOffer(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    version: str
    manifest_sha256: str
    suffix: str
    installed_version: str
    #: Why the release server names this release and not the newest one (a control
    #: plane never skips a minor release); None when it gives no reason.
    step_reason: str | None = None


class ControlPlaneSoftwareUpdateRequest(BaseModel):
    """An administrator's request: the offered release, exactly as offered."""

    model_config = ConfigDict(extra="forbid")

    version: ReleaseVersion
    manifest_sha256: str = Field(
        min_length=64,
        max_length=64,
        description=(
            "The SHA-256 digest of the offered release's manifest, 64 hexadecimal "
            "characters, exactly as GET /api/v1/control-plane/software-updates/available "
            "answers it (manifest_sha256). The update is refused when the release's "
            "manifest does not hash to it."
        ),
    )


class ControlPlaneSoftwareUpdateAttempt(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_software_update_request_id: uuid.UUID
    from_version: str
    target_version: str
    requested_by: str | None
    requested_at: datetime
    outcome: str | None
    outcome_message: str | None
    finished_at: datetime | None
    error_report_id: str | None


class ControlPlaneSoftwareUpdateProgress(BaseModel):
    """The update-job's current phase, as it wrote it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    control_plane_software_update_request_id: uuid.UUID
    phase: str
    message: str
    updated_at: str


class ControlPlaneSoftwareUpdateStatus(BaseModel):
    """Everything the Configuration page shows about the control plane's own software.

    ``update_unavailable_reason`` is the one decision: None when the offered release
    can be started now, otherwise why not, in the operator's words.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    installed_version: str
    # The release offered, as the offer endpoint names it; None with the reason when
    # none could be read.
    offered: ControlPlaneSoftwareUpdateOffer | None
    offer_unavailable_reason: str | None
    update_unavailable_reason: str | None
    # The running update's progress; None when no update runs.
    in_progress: ControlPlaneSoftwareUpdateProgress | None
    attempts: list[ControlPlaneSoftwareUpdateAttempt]


async def _offer(
    distribution_service_client: DistributionServiceClient, database_session: AsyncSession
) -> ControlPlaneSoftwareUpdateOffer:
    offer = await resolve_control_plane_offer(distribution_service_client, database_session)
    return ControlPlaneSoftwareUpdateOffer(
        version=offer.version.exact,
        manifest_sha256=hashlib.sha256(offer.manifest_bytes).hexdigest(),
        suffix=offer.suffix,
        installed_version=installed_build_version(),
        step_reason=offer.reason.message if offer.reason is not None else None,
    )


@router.get("/software-updates/available", **shared_with_agents())
async def read_available_control_plane_software_update(
    _administrator: User = Depends(require_permission(Permission.SOFTWARE_UPDATES_READ)),
    distribution_service_client: DistributionServiceClient = Depends(_distribution_service_client),
    database_session: AsyncSession = Depends(get_session),
) -> ControlPlaneSoftwareUpdateOffer:
    """The release the control plane is offered: the release server's next step for it."""
    return await _offer(distribution_service_client, database_session)


async def _attempts(database_session: AsyncSession, limit: int = 10) -> list[ControlPlaneSoftwareUpdateAttempt]:
    rows = (
        await database_session.execute(
            select(ControlPlaneSoftwareUpdateRequestRow, UserRow.username)
            .outerjoin(UserRow, UserRow.user_id == ControlPlaneSoftwareUpdateRequestRow.requested_by_user_id)
            .order_by(ControlPlaneSoftwareUpdateRequestRow.requested_at.desc())
            .limit(limit)
        )
    ).tuples().all()
    return [
        ControlPlaneSoftwareUpdateAttempt(
            control_plane_software_update_request_id=row.control_plane_software_update_request_id,
            from_version=row.from_version,
            target_version=row.target_version,
            requested_by=username,
            requested_at=row.requested_at,
            outcome=row.outcome,
            outcome_message=row.outcome_message,
            finished_at=row.finished_at,
            error_report_id=row.error_report_id,
        )
        for row, username in rows
    ]


async def record_finished_update(
    database_session: AsyncSession, update_status: dict[str, Any]
) -> None:
    """Record a terminal update-job status on its request row, once.

    Called with the update-job's status file whenever a status is read. A status whose
    request row already carries an outcome changes nothing, so the many control-plane
    backend instances that read it write it once between them (the row update is
    conditional on the outcome still being NULL). An unexpected failure writes an error
    report, and the row names it.
    """
    phase = update_status.get("phase")
    if phase not in TERMINAL_PHASES:
        return
    try:
        request_id = uuid.UUID(str(update_status.get("update_request_id")))
    except ValueError:
        logger.warning(
            "The control plane's update status names no valid update request id (%r); "
            "its outcome is not recorded",
            update_status.get("update_request_id"),
        )
        return
    row = await database_session.get(ControlPlaneSoftwareUpdateRequestRow, request_id)
    if row is None or row.outcome is not None:
        return
    message = str(update_status.get("message", ""))
    error_report_id: str | None = None
    if phase != "healthy" and update_status.get("cause") == "unexpected":
        error_report_id = await record_error_report(
            domain="control-plane",
            operation="control plane software update",
            error=ErrorDetailView(
                code=CONTROL_PLANE_UPDATE_FAILED_CODE,
                message=message,
                retryable=False,
                context={
                    "from_version": row.from_version,
                    "target_version": row.target_version,
                    "phase": str(phase),
                },
            ),
            exception=None,
            involved_object_ids={
                "control_plane_software_update_request_id": str(request_id)
            },
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
        )
    row.outcome = str(phase)
    row.outcome_message = message
    row.finished_at = datetime.now(UTC)
    row.error_report_id = error_report_id
    await database_session.commit()


#: An update request is given this long to have a running update-job before a request
#: whose job is gone is closed: the job is created after the request row is written.
UPDATE_JOB_START_GRACE = timedelta(minutes=2)

#: The same for a request the machine's status names nothing about: the machine may
#: still download the program that runs the update, for up to 10 minutes (the timeout
#: of ``proxy_request`` in planes/control/update-sidecar/update_sidecar.py).
UPDATE_JOB_DOWNLOAD_GRACE = timedelta(minutes=12)

#: What the page shows meanwhile.
UPDATE_STARTING_MESSAGE = "The control plane's machine downloads the program that runs the update."

#: How long a step after the download may take before the page says that it takes too
#: long. A warning only: stopping a database update or a switch halfway does more harm.
#: The download itself ends by its own limit (pullStallLimit in
#: planes/control/ctl/internal/engine/command.go).
UPDATE_STEP_WARNING_AFTER = timedelta(minutes=30)
_WARNED_PHASES = frozenset({"migrating", "switching", "verifying"})

UPDATE_JOB_GONE_CODE = "control-plane-update-job-gone"

#: How long a silent updater is taken for the update's own restart: the update-job
#: recreates every service of the control plane, the updater among them. The same
#: deadline the updater gives the container-admission-control (RESTART_DEADLINE in
#: planes/control/update-sidecar/update_sidecar.py: the new release's 5 minutes to
#: become healthy, and going back with its own 5 minutes). A longer silence is shown
#: as the failure it then is.
UPDATER_RESTART_DEADLINE = timedelta(minutes=30)

#: What the page shows while the updater restarts with the update.
UPDATER_RESTARTING_MESSAGE = (
    "The control plane is restarting for the update; its progress shows again in a moment."
)


#: When this backend first found its updater silent; None while the updater answers.
_updater_silent_since: datetime | None = None


def _updater_answered() -> None:
    global _updater_silent_since
    _updater_silent_since = None


async def _restarting_update(
    database_session: AsyncSession, error: UpdateSidecarUnavailable
) -> ControlPlaneSoftwareUpdateProgress | str | None:
    """What the updater's silence is, measured against what an update does.

    While an update has no outcome, the update-job recreates every service, the
    updater among them: a silence (nothing answered) is that restart for up to
    UPDATER_RESTART_DEADLINE, and the update shows as restarting. Past that the restart
    has not happened as it must: the answer is the sentence that says so, which the
    status answers as a failure. None when the silence is no restart at all (no update has no outcome, or
    the updater answered with a failure of its own)."""
    global _updater_silent_since
    if error.answered:
        return None
    open_update = await database_session.scalar(
        select(ControlPlaneSoftwareUpdateRequestRow)
        .where(ControlPlaneSoftwareUpdateRequestRow.outcome.is_(None))
        .order_by(ControlPlaneSoftwareUpdateRequestRow.requested_at.desc())
        .limit(1)
    )
    if open_update is None:
        return None
    now = datetime.now(UTC)
    if _updater_silent_since is None:
        _updater_silent_since = now
    silent_for = now - _updater_silent_since
    if silent_for > UPDATER_RESTART_DEADLINE:
        return (
            f"The update to {open_update.target_version} restarts the control plane's "
            f"services, and its updater has not come back for {int(silent_for.total_seconds() // 60)} "
            f"minutes, longer than the {int(UPDATER_RESTART_DEADLINE.total_seconds() // 60)} "
            "minutes this may take"
        )
    return ControlPlaneSoftwareUpdateProgress(
        control_plane_software_update_request_id=open_update.control_plane_software_update_request_id,
        phase="switching",
        message=UPDATER_RESTARTING_MESSAGE,
        updated_at=now.isoformat(),
    )


def _job_is_gone(sidecar_status: dict[str, Any], request_id: uuid.UUID) -> bool:
    """Whether the update-job of this request is known to have ended or to be absent: the
    sidecar reports the job of the request its status file names, so a request it says
    nothing about is not judged here."""
    job = sidecar_status.get("update_job")
    if not isinstance(job, dict) or job.get("update_request_id") != str(request_id):
        return False
    return not job.get("running")


async def close_updates_without_a_job(
    database_session: AsyncSession, sidecar_status: dict[str, Any]
) -> None:
    """Close, as failed, every update request that has no outcome and whose update-job is
    gone: it exited without writing its last phase (killed, or refused by the machine's
    security policy), or it was never created. The request is then never shown as
    "Updating" with nothing running. The message says what the operator does next and
    names the last lines of the update's log when the machine has them.

    A request is judged only after UPDATE_JOB_START_GRACE (UPDATE_JOB_DOWNLOAD_GRACE when
    the machine's status does not name it), never while that status is unreadable, and only when the sidecar
    reports on its job (the status file names it, from the job's first status, queued,
    before it waits for anything) or reports no status file at all.

    The row is claimed first, with a conditional update that only one control-plane
    backend instance wins; only the winner writes the error report and names it on the
    row, so two instances never write two reports for one request.
    """
    rows = (
        await database_session.scalars(
            select(ControlPlaneSoftwareUpdateRequestRow).where(
                ControlPlaneSoftwareUpdateRequestRow.outcome.is_(None)
            )
        )
    ).all()
    if not rows:
        return
    if sidecar_status.get("update_status_error") is not None:
        return
    update_status = sidecar_status.get("update_status")
    named_request = update_status.get("update_request_id") if isinstance(update_status, dict) else None
    job = sidecar_status.get("update_job")
    log_tail = sidecar_status.get("update_log_tail")
    now = datetime.now(UTC)
    closures: list[tuple[uuid.UUID, str, str, str, str]] = []
    for row in rows:
        requested_at = row.requested_at if row.requested_at.tzinfo else row.requested_at.replace(tzinfo=UTC)
        request_id = str(row.control_plane_software_update_request_id)
        grace = UPDATE_JOB_START_GRACE if request_id == named_request else UPDATE_JOB_DOWNLOAD_GRACE
        if now - requested_at < grace:
            continue
        tail = ""
        if request_id == named_request:
            if not _job_is_gone(sidecar_status, row.control_plane_software_update_request_id):
                continue
            exit_code = job.get("exit_code") if isinstance(job, dict) else None
            last_phase = update_status.get("phase") if isinstance(update_status, dict) else None
            how = f"exit code {exit_code}" if exit_code is not None else "it is no longer on the machine"
            what = (
                f"The update to {row.target_version} failed: it stopped while it was "
                f"{PHASE_WORDS.get(str(last_phase), 'running')} ({how}) and did not finish."
            )
            if isinstance(log_tail, str) and log_tail.strip():
                tail = log_tail.strip()
        elif named_request is None or (isinstance(update_status, dict) and update_status.get("phase") in TERMINAL_PHASES):
            what = f"The update to {row.target_version} did not start on the control plane's machine."
        else:
            # The status file names another, newer request: this one was superseded.
            what = (
                f"The update to {row.target_version} was replaced by a later update "
                "before it recorded a result."
            )
        message = (
            f"{what} The control plane runs {installed_build_version()}. Its whole log is on the "
            f"control plane's machine in /var/lib/onprem-ai/control-plane/state/updates/{request_id}.log; "
            "sudo onprem-ai-ctl doctor there checks the machine and changes nothing. Fix what the "
            "last lines name, then start the update again on this page."
        )
        if tail:
            room = 1000 - len(message) - len(" Its last lines: ")
            if room > 40:
                message += " Its last lines: " + (tail if len(tail) <= room else tail[: room - 12].rstrip() + " [shortened]")
        closures.append((row.control_plane_software_update_request_id, request_id, message, row.from_version, row.target_version))
    for row_id, request_id, message, from_version, target_version in closures:
        # Claim the row: only the instance whose conditional update changed it
        # goes on to write the report.
        claimed = await database_session.execute(
            update(ControlPlaneSoftwareUpdateRequestRow)
            .where(
                ControlPlaneSoftwareUpdateRequestRow.control_plane_software_update_request_id == row_id,
                ControlPlaneSoftwareUpdateRequestRow.outcome.is_(None),
            )
            .values(outcome="failed", outcome_message=message, finished_at=now)
            .execution_options(synchronize_session=False)
        )
        await database_session.commit()
        if not claimed.rowcount:  # type: ignore[attr-defined]
            continue
        error_report_id = await record_error_report(
            domain="control-plane",
            operation="control plane software update",
            error=ErrorDetailView(
                code=UPDATE_JOB_GONE_CODE,
                message=message,
                retryable=True,
                context={
                    "from_version": from_version,
                    "target_version": target_version,
                    "update_job": json.dumps(job) if job is not None else "",
                },
            ),
            exception=None,
            involved_object_ids={"control_plane_software_update_request_id": request_id},
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
        )
        await database_session.execute(
            update(ControlPlaneSoftwareUpdateRequestRow)
            .where(ControlPlaneSoftwareUpdateRequestRow.control_plane_software_update_request_id == row_id)
            .values(error_report_id=error_report_id)
            .execution_options(synchronize_session=False)
        )
        await database_session.commit()
        logger.warning("%s (error report %s)", message, error_report_id)


async def _starting_update(
    database_session: AsyncSession, update_status: dict[str, Any] | None
) -> ControlPlaneSoftwareUpdateProgress | None:
    """A request the machine accepted and its status does not name yet: the program that
    runs the update is still being downloaded. ``close_updates_without_a_job`` ends it."""
    row = await database_session.scalar(
        select(ControlPlaneSoftwareUpdateRequestRow)
        .where(ControlPlaneSoftwareUpdateRequestRow.outcome.is_(None))
        .order_by(ControlPlaneSoftwareUpdateRequestRow.requested_at.desc())
        .limit(1)
    )
    if row is None:
        return None
    request_id = row.control_plane_software_update_request_id
    if (update_status or {}).get("update_request_id") == str(request_id):
        return None
    return ControlPlaneSoftwareUpdateProgress(
        control_plane_software_update_request_id=request_id,
        phase="queued",
        message=UPDATE_STARTING_MESSAGE,
        updated_at=row.requested_at.isoformat(),
    )


def _unreadable_status_reason(sidecar_status: dict[str, Any]) -> str | None:
    """Why no update can start while the machine's update status is unreadable, with the
    way out; None when it is readable."""
    error = sidecar_status.get("update_status_error")
    if error is None:
        return None
    return (
        "The control plane cannot be updated from here now.\n"
        f"Cause: {error}\n"
        "Fix: on the control plane's machine:\n"
        "1. Check that no update runs and the control plane is healthy: sudo onprem-ai-ctl doctor\n"
        "2. Move the file away: sudo mv /var/lib/onprem-ai/control-plane/state/update-status.json "
        "/var/lib/onprem-ai/control-plane/state/update-status.unreadable\n"
        "3. Start the update again on this page."
    )


def _step_warning(phase: str, updated_at: str, request_id: uuid.UUID) -> str:
    """The sentence added to a step that takes too long; empty before that."""
    if phase not in _WARNED_PHASES:
        return ""
    try:
        since = datetime.fromisoformat(updated_at)
    except ValueError:
        return ""
    taken = datetime.now(UTC) - (since if since.tzinfo else since.replace(tzinfo=UTC))
    if taken < UPDATE_STEP_WARNING_AFTER:
        return ""
    return (
        f" This step has taken {int(taken.total_seconds() // 60)} minutes, longer than it should. "
        "Do not restart the machine. Check it there: sudo onprem-ai-ctl doctor. The update's log is "
        f"/var/lib/onprem-ai/control-plane/state/updates/{request_id}.log."
    )


def _in_progress(update_status: dict[str, Any] | None) -> ControlPlaneSoftwareUpdateProgress | None:
    if not update_status or update_status.get("phase") not in IN_FLIGHT_PHASES:
        return None
    try:
        request_id = uuid.UUID(str(update_status.get("update_request_id")))
    except ValueError:
        return None
    return ControlPlaneSoftwareUpdateProgress(
        control_plane_software_update_request_id=request_id,
        phase=str(update_status["phase"]),
        message=str(update_status.get("message", ""))
        + _step_warning(str(update_status["phase"]), str(update_status.get("updated_at", "")), request_id),
        updated_at=str(update_status.get("updated_at", "")),
    )


def update_unavailable_reason(
    *,
    sidecar_present: bool,
    in_progress: ControlPlaneSoftwareUpdateProgress | None,
    offered: ControlPlaneSoftwareUpdateOffer | None,
    offer_unavailable_reason: str | None,
) -> str | None:
    """Why the offered update cannot start now, in the operator's words; None when it can."""
    if not sidecar_present:
        return NO_UPDATE_SIDECAR_REASON
    if in_progress is not None:
        return "An update of the control plane is running; its progress is shown here."
    if offered is None:
        # The release server named no step: its reason (up to date, an inference node
        # too far behind), or why it could not be asked.
        return offer_unavailable_reason or "No release is offered."
    return None


@router.get("/software-updates/status", **admin_ui(shared_with_agents()))
async def read_control_plane_software_update_status(
    _administrator: User = Depends(require_permission(Permission.SOFTWARE_UPDATES_READ)),
    database_session: AsyncSession = Depends(get_session),
    distribution_service_client: DistributionServiceClient = Depends(_distribution_service_client),
    sidecar: UpdateSidecarClient | None = Depends(update_sidecar_client),
) -> ControlPlaneSoftwareUpdateStatus:
    """The installed release, the offered one, whether an update can start and why not,
    the running update's phase, and the last attempts."""
    installed_version = installed_build_version()
    in_progress: ControlPlaneSoftwareUpdateProgress | None = None
    unreadable_reason: str | None = None
    if sidecar is not None:
        try:
            sidecar_status = await sidecar.read_status()
        except UpdateSidecarUnavailable as error:
            # The update-job recreates the updater with every other service: an update
            # that is running shows as running through that silence, not as a failure
            # (which would also file an error report for the update working as it should).
            restarting = await _restarting_update(database_session, error)
            if isinstance(restarting, str):
                raise HTTPException(
                    status_code=status.HTTP_502_BAD_GATEWAY,
                    detail=f"{restarting} ({error}).",
                ) from error
            if restarting is None:
                raise HTTPException(
                    status_code=status.HTTP_502_BAD_GATEWAY,
                    detail=(
                        f"Could not read the control plane's update status: {error}. The control "
                        "plane itself is running; reload this page in a moment."
                    ),
                ) from error
            return ControlPlaneSoftwareUpdateStatus(
                installed_version=installed_version,
                offered=None,
                offer_unavailable_reason=None,
                update_unavailable_reason=update_unavailable_reason(
                    sidecar_present=True, in_progress=restarting, offered=None, offer_unavailable_reason=None
                ),
                in_progress=restarting,
                attempts=await _attempts(database_session),
            )
        _updater_answered()
        update_status = sidecar_status.get("update_status")
        if isinstance(update_status, dict):
            await record_finished_update(database_session, update_status)
            in_progress = _in_progress(update_status)
        await close_updates_without_a_job(database_session, sidecar_status)
        if in_progress is not None and _job_is_gone(sidecar_status, in_progress.control_plane_software_update_request_id):
            in_progress = None
        unreadable_reason = _unreadable_status_reason(sidecar_status)
        if in_progress is None and unreadable_reason is None:
            in_progress = await _starting_update(database_session, update_status)
    offered: ControlPlaneSoftwareUpdateOffer | None = None
    offer_unavailable_reason: str | None = None
    if in_progress is None:
        try:
            offered = await _offer(distribution_service_client, database_session)
        except HTTPException as refusal:
            offer_unavailable_reason = str(refusal.detail)
    return ControlPlaneSoftwareUpdateStatus(
        installed_version=installed_version,
        offered=offered,
        offer_unavailable_reason=offer_unavailable_reason,
        update_unavailable_reason=unreadable_reason
        or update_unavailable_reason(
            sidecar_present=sidecar is not None,
            in_progress=in_progress,
            offered=offered,
            offer_unavailable_reason=offer_unavailable_reason,
        ),
        in_progress=in_progress,
        attempts=await _attempts(database_session),
    )


def _started_attempt(
    row: ControlPlaneSoftwareUpdateRequestRow, requested_by: str
) -> ControlPlaneSoftwareUpdateAttempt:
    return ControlPlaneSoftwareUpdateAttempt(
        control_plane_software_update_request_id=row.control_plane_software_update_request_id,
        from_version=row.from_version,
        target_version=row.target_version,
        requested_by=requested_by,
        requested_at=row.requested_at,
        outcome=None,
        outcome_message=None,
        finished_at=None,
        error_report_id=None,
    )


@router.post(
    "/request-software-update",
    status_code=status.HTTP_202_ACCEPTED,
    **admin_ui(audited("control-plane.request-software-update")),
)
async def request_control_plane_software_update(
    update_request: ControlPlaneSoftwareUpdateRequest,
    administrator: User = Depends(require_permission(Permission.SOFTWARE_UPDATES_WRITE)),
    database_session: AsyncSession = Depends(get_session),
    distribution_service_client: DistributionServiceClient = Depends(_distribution_service_client),
    sidecar: UpdateSidecarClient | None = Depends(update_sidecar_client),
) -> ControlPlaneSoftwareUpdateAttempt:
    """Start the control plane's update to the offered release.

    Refused, with the reason, when this control plane cannot update itself, when an
    update already runs, or when the offered digest is not the release's. The request
    row is written before the update-job starts, so the job's outcome always has a row
    to land on; a job that could not be started is recorded as failed on that row.
    """
    if sidecar is None:
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=NO_UPDATE_SIDECAR_REASON)
    try:
        sidecar_status = await sidecar.read_status()
    except UpdateSidecarUnavailable as error:
        raise HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY,
            detail=f"Could not start the control plane's update: {error}. Nothing was changed; try again in a moment.",
        ) from error
    unreadable_reason = _unreadable_status_reason(sidecar_status)
    if unreadable_reason is not None:
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=unreadable_reason)
    running = sidecar_status.get("update_job") or {}
    current = sidecar_status.get("update_status") or {}
    # A status left in flight by an update whose process is gone (it ended without
    # recording its outcome) does not block a new update: its row is closed first,
    # and the machine closes its status and takes back a half switch before the new
    # update begins.
    job_gone = (
        current.get("phase") in IN_FLIGHT_PHASES
        and running.get("update_request_id") == current.get("update_request_id")
        and not running.get("running")
    )
    await record_finished_update(database_session, current)
    await close_updates_without_a_job(database_session, sidecar_status)
    if (
        running.get("running")
        or (current.get("phase") in IN_FLIGHT_PHASES and not job_gone)
        or await _starting_update(database_session, current) is not None
    ):
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "An update of the control plane is already running; wait for it to finish "
                "(this page shows its progress) before starting another."
            ),
        )
    installed_version = installed_build_version()
    # The release server decides the step: the request names its next release, or it
    # is refused with the release the control plane is offered now.
    offer = await resolve_control_plane_offer(distribution_service_client, database_session)
    if offer.version != update_request.version:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The control plane is offered {offer.version.exact}, not "
                f"{update_request.version.exact}: it takes one step at a time, as the release "
                "server names it. Nothing was changed. Open the Updates page again and update "
                "to the release it offers."
            ),
        )
    manifest = await verified_release_manifest(
        distribution_service_client,
        update_request.version,
        update_request.manifest_sha256,
        "the control plane was not updated",
    )
    if not any(
        isinstance(entry, dict) and entry.get("component") == "control-plane" and entry.get("target") == "compose"
        for entry in manifest.get("files", [])
    ):
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Release {update_request.version.exact} does not include a control plane "
                "that can be installed this way, so the control plane was not updated. "
                "Choose a newer release."
            ),
        )
    requested_by_user_id = await database_session.scalar(
        select(UserRow.user_id).where(UserRow.username == administrator.username)
    )
    row = ControlPlaneSoftwareUpdateRequestRow(
        control_plane_software_update_request_id=uuid.uuid4(),
        from_version=installed_version,
        target_version=update_request.version.exact,
        manifest_sha256=update_request.manifest_sha256.lower(),
        requested_by_user_id=requested_by_user_id,
        requested_at=datetime.now(UTC),
    )
    database_session.add(row)
    await record_audit(
        database_session,
        action="control-plane.request-software-update",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/control-plane/request-software-update",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(administrator),
        targets=[
            AuditTarget(
                kind="control-plane-software-update-request",
                id=str(row.control_plane_software_update_request_id),
            )
        ],
        parameters={"from_version": installed_version, "target_version": update_request.version.exact},
        outcome="succeeded",
    )
    await database_session.commit()
    try:
        await sidecar.start_update_job(
            update_request.version.exact,
            update_request.manifest_sha256.lower(),
            row.control_plane_software_update_request_id,
        )
    except UpdateSidecarUnavailable as error:
        if error.still_working:
            # The machine still downloads the program that runs the update: the row stays
            # open, and the status reads what comes of it.
            logger.info("The control plane's update to %s starts slowly: %s", row.target_version, error)
            return _started_attempt(row, administrator.username)
        row.outcome = "failed"
        row.outcome_message = f"The update could not be started: {error}"
        row.finished_at = datetime.now(UTC)
        await database_session.commit()
        raise HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY,
            detail=(
                f"The control plane's update to {update_request.version.exact} could not be "
                f"started: {error}. Nothing was changed; try again in a moment."
            ),
        ) from error
    return _started_attempt(row, administrator.username)
