"""How one software update attempt of an inference node stands: the one rule the
Updates page, the "Software update…" dialog, the request route and the update history
share.

An attempt is one request row; its notices are the node's progress. The outcome is
decided from facts, never from one message that may be lost: the release the node
reports, the notices, the release this control plane still sends, and a deadline. So
every attempt ends, and Update works again.
"""

import uuid
from datetime import UTC, datetime, timedelta

from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.build_version import installed_build_version
from control_plane.models import (
    InferenceNodeRow,
    InferenceNodeSoftwareUpdateRequestRow,
    SoftwareUpdateNoticeRow,
)
from control_plane.software_updates.compatibility import release_of_build
from control_plane.software_updates.connection_status import update_window_seconds
from control_plane.stored_moments import as_utc

#: The phases that end an attempt, in the contract's vocabulary.
TERMINAL_SOFTWARE_UPDATE_PHASES = frozenset({"healthy", "failed", "rolled-back"})

#: The outcome the control plane decides when the node reported none and none can come.
UNFINISHED_OUTCOME = "unfinished"

#: The update phases and outcomes in operator words, for the Status column; both
#: planes share them.
UPDATE_PHASE_LABELS = {
    "queued": "Waiting to start",
    "downloading": "Downloading",
    "verifying": "Verifying",
    "installing": "Installing",
    "migrating": "Updating the database",
    "switching": "Restarting",
    "healthy": "Updated",
    "rolled-back": "Rolled back",
    "failed": "Update failed",
    UNFINISHED_OUTCOME: "Not finished",
}


class SoftwareUpdateAttemptStatus(BaseModel):
    """How one attempt stands."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: The state in operator words, as the Status column shows it.
    label: str
    #: What happened and the next step, for an attempt that did not reach its release;
    #: None otherwise.
    message: str | None
    #: healthy, failed, rolled-back or unfinished; None while the update runs.
    outcome: str | None


def _ended(outcome: str, message: str | None = None) -> SoftwareUpdateAttemptStatus:
    return SoftwareUpdateAttemptStatus(
        label=UPDATE_PHASE_LABELS[outcome], message=message, outcome=outcome
    )


def replaced_attempt_status(
    latest_notice: SoftwareUpdateNoticeRow | None,
) -> SoftwareUpdateAttemptStatus:
    """An attempt a later request followed: nothing more can come for it."""
    if latest_notice is not None and latest_notice.phase in TERMINAL_SOFTWARE_UPDATE_PHASES:
        return _reported_outcome(latest_notice)
    return _ended(
        UNFINISHED_OUTCOME, "A later update request replaced this one before the node reported its end."
    )


def _reported_outcome(notice: SoftwareUpdateNoticeRow) -> SoftwareUpdateAttemptStatus:
    return _ended(notice.phase, None if notice.phase == "healthy" else notice.message)


def newest_attempt_status(
    *,
    requested_version: str,
    requested_at: datetime,
    latest_notice: SoftwareUpdateNoticeRow | None,
    reported_version: str,
    sent_version: str | None,
    now: datetime,
) -> SoftwareUpdateAttemptStatus:
    """The node's newest attempt. ``sent_version`` is the release this control plane
    sends its nodes, its own; None on a development build, which sends none."""
    if latest_notice is not None and latest_notice.phase == "rolled-back":
        return _reported_outcome(latest_notice)
    if reported_version == requested_version:
        return _ended("healthy")
    if latest_notice is not None and latest_notice.phase in TERMINAL_SOFTWARE_UPDATE_PHASES:
        return _reported_outcome(latest_notice)
    runs = f"The node runs {reported_version or 'a release it did not report'}."
    if sent_version != requested_version:
        return _ended(
            UNFINISHED_OUTCOME,
            f"The update to {requested_version} did not finish: the control plane runs "
            f"{sent_version or installed_build_version()} now and no longer sends that "
            f"release. {runs} Update it again on this page.",
        )
    window = timedelta(seconds=update_window_seconds())
    last_progress = as_utc(latest_notice.occurred_at if latest_notice is not None else requested_at)
    if last_progress is not None and now - last_progress > window:
        last = (
            f"it was last {UPDATE_PHASE_LABELS.get(latest_notice.phase, latest_notice.phase).lower()}"
            if latest_notice is not None
            else "the node did not answer the request"
        )
        return _ended(
            UNFINISHED_OUTCOME,
            f"The update to {requested_version} made no progress for more than "
            f"{update_window_seconds() // 60} minutes: {last}. {runs} Update it again on this "
            "page. If it stops again, run on the node's machine: sudo onprem-ai-node doctor",
        )
    return SoftwareUpdateAttemptStatus(
        label="Requested"
        if latest_notice is None
        else UPDATE_PHASE_LABELS.get(latest_notice.phase, latest_notice.phase),
        message=None,
        outcome=None,
    )


def sent_release() -> str | None:
    """The release this control plane sends its inference nodes: its own."""
    own = release_of_build(installed_build_version())
    return None if own is None else own.exact


async def newest_software_update_attempt_status(
    database_session: AsyncSession, inference_node_id: uuid.UUID, reported_version: str
) -> SoftwareUpdateAttemptStatus | None:
    """How the node's newest update stands; None when none was ever requested."""
    request = await database_session.scalar(
        select(InferenceNodeSoftwareUpdateRequestRow)
        .where(InferenceNodeSoftwareUpdateRequestRow.inference_node_id == inference_node_id)
        .order_by(InferenceNodeSoftwareUpdateRequestRow.requested_at.desc())
        .limit(1)
    )
    if request is None:
        return None
    latest_notice = await database_session.scalar(
        select(SoftwareUpdateNoticeRow)
        .where(
            SoftwareUpdateNoticeRow.inference_node_id == inference_node_id,
            SoftwareUpdateNoticeRow.occurred_at >= request.requested_at,
        )
        .order_by(
            SoftwareUpdateNoticeRow.occurred_at.desc(),
            SoftwareUpdateNoticeRow.event_sequence.desc(),
        )
        .limit(1)
    )
    return newest_attempt_status(
        requested_version=request.version,
        requested_at=request.requested_at,
        latest_notice=latest_notice,
        reported_version=reported_version,
        sent_version=sent_release(),
        now=datetime.now(UTC),
    )


def update_is_running_reason(
    display_name: str, attempt: SoftwareUpdateAttemptStatus | None
) -> str | None:
    """Why another update cannot start now; None when none runs."""
    if attempt is None or attempt.outcome is not None:
        return None
    return (
        f"An update of inference node {display_name} is running ({attempt.label.lower()}). "
        f"Without progress for {update_window_seconds() // 60} minutes it can be started again."
    )


async def running_update_reason(
    database_session: AsyncSession, inference_node: InferenceNodeRow
) -> str | None:
    """Why another update of this node cannot start now; None when none runs."""
    return update_is_running_reason(
        inference_node.display_name,
        await newest_software_update_attempt_status(
            database_session,
            inference_node.inference_node_id,
            inference_node.lifecycle_manager_version,
        ),
    )
