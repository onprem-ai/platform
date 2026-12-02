"""A machine that restarts while it starts a model: what the control plane reads of it.

The inference node writes one error report per streak of unclean stops (code
``unclean-shutdown``, or ``inference-node-restarted-out-of-memory`` when the kernel log
names the cause) and counts every further stop of the streak on it. Its context entry
``machine_restart_streak`` lists the stops: whether the machine restarted, and the
replicas that were starting with their phase. At the third machine restart with one
replica in the same phase of its start the node stops that replica: FAILED with the code
``inference-service-replica-stopped-after-machine-restarts``, naming the streak's report.

The control plane escalates through its alert rules, like every other alert: the
liveness push (``node_liveness_series.py``) writes, per inference node, the machine
restarts of its open streak (``open_machine_restart_counts``), and, per replica, whether
the node stopped it; the rules ``InferenceNodeMachineRestarted`` and
``ModelStoppedAfterMachineRestarts`` read them, so both alerts reach the Alerts page,
the alert counts and the configured notifications the way every rule does. A streak
is told on the Status page by ``machine_restart_event_title``, from the same report,
so its count follows every further stop.

The streak entry is read for its title and its count only; the report stays the
node's record, and a context entry this release cannot read is treated as a streak
whose stops are not known (no machine restart is claimed).
"""

import logging
from datetime import datetime, timedelta

import sqlalchemy as sa
from pydantic import BaseModel, ConfigDict, TypeAdapter, ValidationError
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.error_reports.domain import INFERENCE_NODE_PLANE
from control_plane.known_errors import MACHINE_RESTART_STREAK
from control_plane.models import ErrorReportRow

logger = logging.getLogger(__name__)

#: The out-of-memory restart: the machine restarted, whatever the streak entry says.
INFERENCE_NODE_RESTARTED_OUT_OF_MEMORY_CODE = "inference-node-restarted-out-of-memory"
#: The codes of the inference node's machine restart streak report.
MACHINE_RESTART_STREAK_REPORT_CODES = frozenset(
    {"unclean-shutdown", INFERENCE_NODE_RESTARTED_OUT_OF_MEMORY_CODE}
)
#: A replica the inference node no longer starts after repeated machine restarts.
STOPPED_AFTER_MACHINE_RESTARTS_CODE = "inference-service-replica-stopped-after-machine-restarts"

#: How long after its last stop a streak takes the next one: the inference node's own
#: ``machineRestartStreakWindow`` (``errorreports/machine_restart_streak.go``). A
#: streak whose last stop is older is over; the next stop opens a new report.
MACHINE_RESTART_STREAK_WINDOW = timedelta(hours=1)

_LOADING_PHASE = "INFERENCE_SERVICE_REPLICA_PHASE_MODEL_LOADING"


class ReplicaAtMachineRestart(BaseModel):
    """A replica that was starting when the machine restarted, as the node lists it.

    Fields this release does not know are ignored: the node can be of a newer release."""

    model_config = ConfigDict(extra="ignore", strict=True)

    inference_service_replica_id: str
    routing_model_id: str | None = None
    phase: str


class MachineRestartDeath(BaseModel):
    """One stop of a streak, as the node lists it."""

    model_config = ConfigDict(extra="ignore", strict=True)

    machine_restarted: bool
    replicas_starting: list[ReplicaAtMachineRestart] = []


_DEATHS = TypeAdapter(list[MachineRestartDeath])


def machine_restart_streak_of(error_context: dict[str, object]) -> list[MachineRestartDeath]:
    """The stops a streak report lists, oldest first; empty when it lists none this
    release can read (a report of an earlier release, or another shape)."""
    text = error_context.get(MACHINE_RESTART_STREAK)
    if not isinstance(text, str):
        return []
    try:
        return _DEATHS.validate_json(text)
    except ValidationError as exc:
        logger.info(
            "The machine restart streak of an error report could not be read (%s): %s",
            type(exc).__name__,
            exc,
        )
        return []


def machine_restarted(error_code: str, deaths: list[MachineRestartDeath]) -> bool:
    """Whether the newest stop of the streak was a machine restart."""
    if error_code == INFERENCE_NODE_RESTARTED_OUT_OF_MEMORY_CODE:
        return True
    return bool(deaths) and deaths[-1].machine_restarted


def machine_restart_event_title(
    error_code: str, occurrence_count: int, deaths: list[MachineRestartDeath]
) -> str:
    """The Status page's title of a streak: "Machine restarted ×3 while loading qwen"."""
    subject = (
        "Machine restarted"
        if machine_restarted(error_code, deaths)
        else "Inference node stopped uncleanly"
    )
    title = f"{subject} ×{occurrence_count}" if occurrence_count > 1 else subject
    starting = deaths[-1].replicas_starting if deaths else []
    if starting:
        replica = starting[0]
        what = replica.routing_model_id or f"replica {replica.inference_service_replica_id}"
        doing = "loading" if replica.phase == _LOADING_PHASE else "starting"
        title += f" while {doing} {what}"
    return title


def machine_restart_count(
    error_code: str, occurrence_count: int, deaths: list[MachineRestartDeath]
) -> int:
    """How many stops of a streak were machine restarts.

    Counted from the stops the report lists, which are all of them up to the 30 the
    node keeps (``occurrence_count`` stops in all); past that, the count is of the
    newest 30, never more than the report states. A report whose stops this release
    cannot read counts one machine restart when its code says the machine restarted
    (an out-of-memory restart), and none otherwise: no restart is claimed that the
    report does not state."""
    if not deaths:
        return 1 if error_code == INFERENCE_NODE_RESTARTED_OUT_OF_MEMORY_CODE else 0
    restarts = sum(1 for death in deaths if death.machine_restarted)
    if restarts == 0 and error_code == INFERENCE_NODE_RESTARTED_OUT_OF_MEMORY_CODE:
        return 1
    return min(restarts, occurrence_count)


async def open_machine_restart_counts(
    database_session: AsyncSession, read_at: datetime
) -> dict[str, int]:
    """The machine restarts of each inference node's open streak, by inference node id.

    A streak is open while its last stop is within ``MACHINE_RESTART_STREAK_WINDOW`` of
    ``read_at``; a node holds one open streak at most, its newest streak report. A node
    with no open streak is not in the answer. The control plane cannot see a clean stop
    of the node, which also ends a streak on the node: such a streak counts here until
    its window passes."""
    rows = (
        await database_session.scalars(
            sa.select(ErrorReportRow)
            .where(ErrorReportRow.plane == INFERENCE_NODE_PLANE)
            .where(ErrorReportRow.error_code.in_(sorted(MACHINE_RESTART_STREAK_REPORT_CODES)))
            .where(ErrorReportRow.inference_node_id.is_not(None))
            .where(ErrorReportRow.last_occurred_at >= read_at - MACHINE_RESTART_STREAK_WINDOW)
            .order_by(ErrorReportRow.last_occurred_at, ErrorReportRow.error_report_id)
        )
    ).all()
    # Oldest first, so each node's newest streak report is the one that stays.
    newest = {str(row.inference_node_id): row for row in rows}
    return {
        inference_node_id: machine_restart_count(
            row.error_code,
            row.occurrence_count,
            machine_restart_streak_of(row.error_context or {}),
        )
        for inference_node_id, row in newest.items()
    }
