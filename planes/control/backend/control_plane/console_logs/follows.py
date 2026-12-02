"""Every database operation on ``console_log_follows``, and what a row means on the wire.

A console log follow is carried by a PostgreSQL row and the notification bus
(docs/proposals/console-log-follow.md): the command that opens, renews, or stops a
follow writes the row and publishes ``inference_node.console_log_follow_changed``, and
the control-plane backend instance holding the node's management stream re-reads the
row and sends the node ``ConsoleLogFollowRequest`` -- or ``ConsoleLogFollowStop`` for a
row that is stopped or expired. One module owns the table so the commands, the
forwarder, and the reconnect resend cannot drift apart. Each store function takes the
caller's ``AsyncSession`` and never commits.
"""

import logging
import uuid
from collections.abc import Callable
from datetime import UTC, datetime, timedelta
from typing import Protocol

from google.protobuf.timestamp_pb2 import Timestamp
from pydantic import BaseModel, ConfigDict
from sqlalchemy import delete, or_, select
from sqlalchemy import update as sa_update
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.models import ConsoleLogFollowRow
from control_plane.stored_moments import as_utc
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger("uvicorn.error")

#: How far ahead one open or renew moves the lease. The browser renews every 30 s, so
#: three renewals may be lost before the node ends the stream; a browser that vanished
#: stops renewing and the node ends the stream on its own within 90 s.
CONSOLE_LOG_FOLLOW_LEASE_SECONDS = 90
#: Recent lines per output source the node sends before following: a screenful and
#: more, the node's own default, well under its per-source bound of 1000.
CONSOLE_LOG_FOLLOW_HISTORY_LINE_COUNT = 500
#: A stopped or expired follow row is kept this long, then pruned: long enough to
#: answer a late renew or stop with the truth, short enough that the table stays small.
CONSOLE_LOG_FOLLOW_ROW_RETENTION_SECONDS = 3600


def _aware(moment: datetime) -> datetime:
    """A stored moment read back as aware UTC (``as_utc`` for a non-null column)."""
    stored = as_utc(moment)
    assert stored is not None
    return stored


class ConsoleLogFollow(BaseModel):
    """One follow row, as the commands, the forwarder, and the reconnect read it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    console_log_stream_id: uuid.UUID
    inference_node_id: uuid.UUID
    inference_service_replica_id: str
    requested_by_user_id: uuid.UUID
    created_at: datetime
    follow_until: datetime
    stopped_at: datetime | None

    def is_live(self, now: datetime) -> bool:
        """Neither stopped nor past its lease: the node should be streaming it."""
        return self.stopped_at is None and self.follow_until > now

    @classmethod
    def of_row(cls, row: ConsoleLogFollowRow) -> "ConsoleLogFollow":
        return cls(
            console_log_stream_id=uuid.UUID(row.console_log_stream_id),
            inference_node_id=row.inference_node_id,
            inference_service_replica_id=row.inference_service_replica_id,
            requested_by_user_id=row.requested_by_user_id,
            created_at=_aware(row.created_at),
            follow_until=_aware(row.follow_until),
            stopped_at=as_utc(row.stopped_at),
        )


async def insert_console_log_follow(
    database_session: AsyncSession,
    *,
    console_log_stream_id: uuid.UUID,
    inference_node_id: uuid.UUID,
    inference_service_replica_id: str,
    requested_by_user_id: uuid.UUID,
    now: datetime,
) -> ConsoleLogFollow:
    row = ConsoleLogFollowRow(
        console_log_stream_id=str(console_log_stream_id),
        inference_node_id=inference_node_id,
        inference_service_replica_id=inference_service_replica_id,
        requested_by_user_id=requested_by_user_id,
        created_at=now,
        follow_until=now + timedelta(seconds=CONSOLE_LOG_FOLLOW_LEASE_SECONDS),
        stopped_at=None,
    )
    database_session.add(row)
    await database_session.flush()
    return ConsoleLogFollow.of_row(row)


async def get_console_log_follow(
    database_session: AsyncSession, console_log_stream_id: uuid.UUID
) -> ConsoleLogFollow | None:
    row = await database_session.get(ConsoleLogFollowRow, str(console_log_stream_id))
    if row is None:
        return None
    await database_session.refresh(row)
    return ConsoleLogFollow.of_row(row)


async def renew_console_log_follow(
    database_session: AsyncSession, console_log_stream_id: uuid.UUID, *, now: datetime
) -> bool:
    """Move the lease of a follow that is still live; whether one was moved.

    One conditional UPDATE, so a renew racing a stop on another instance can never
    revive a stopped follow. An expired follow is not revived either: the node already
    ended its stream when the lease passed.
    """
    result = await database_session.execute(
        sa_update(ConsoleLogFollowRow)
        .where(
            ConsoleLogFollowRow.console_log_stream_id == str(console_log_stream_id),
            ConsoleLogFollowRow.stopped_at.is_(None),
            ConsoleLogFollowRow.follow_until > now,
        )
        .values(follow_until=now + timedelta(seconds=CONSOLE_LOG_FOLLOW_LEASE_SECONDS))
    )
    return (getattr(result, "rowcount", 0) or 0) > 0


async def stop_console_log_follow(
    database_session: AsyncSession, console_log_stream_id: uuid.UUID, *, now: datetime
) -> bool:
    """Stamp ``stopped_at`` once; whether this call stopped it (False: already stopped)."""
    result = await database_session.execute(
        sa_update(ConsoleLogFollowRow)
        .where(
            ConsoleLogFollowRow.console_log_stream_id == str(console_log_stream_id),
            ConsoleLogFollowRow.stopped_at.is_(None),
        )
        .values(stopped_at=now)
    )
    return (getattr(result, "rowcount", 0) or 0) > 0


async def live_console_log_follows_of_inference_node(
    database_session: AsyncSession, inference_node_id: uuid.UUID, *, now: datetime
) -> list[ConsoleLogFollow]:
    """Every follow of one node that is neither stopped nor expired, oldest first."""
    rows = (
        await database_session.scalars(
            select(ConsoleLogFollowRow)
            .where(
                ConsoleLogFollowRow.inference_node_id == inference_node_id,
                ConsoleLogFollowRow.stopped_at.is_(None),
                ConsoleLogFollowRow.follow_until > now,
            )
            .order_by(ConsoleLogFollowRow.created_at)
        )
    ).all()
    return [ConsoleLogFollow.of_row(row) for row in rows]


async def prune_console_log_follows(database_session: AsyncSession, *, now: datetime) -> int:
    """Delete the rows stopped or expired longer than the retention ago; how many."""
    cutoff = now - timedelta(seconds=CONSOLE_LOG_FOLLOW_ROW_RETENTION_SECONDS)
    result = await database_session.execute(
        delete(ConsoleLogFollowRow).where(
            or_(
                ConsoleLogFollowRow.stopped_at < cutoff,
                ConsoleLogFollowRow.follow_until < cutoff,
            )
        )
    )
    return getattr(result, "rowcount", 0) or 0


def console_log_follow_request(follow: ConsoleLogFollow) -> pb.ConsoleLogFollowRequest:
    follow_until = Timestamp()
    follow_until.FromDatetime(follow.follow_until)
    return pb.ConsoleLogFollowRequest(
        console_log_stream_id=str(follow.console_log_stream_id),
        inference_service_replica=pb.InferenceServiceReplicaOutputTarget(
            inference_service_replica_id=follow.inference_service_replica_id
        ),
        history_line_count=CONSOLE_LOG_FOLLOW_HISTORY_LINE_COUNT,
        follow_until=follow_until,
    )


class ConsoleLogFollowSender(Protocol):
    """What the holder side needs of the management service (structural, no import)."""

    def has_connected_stream(self, inference_node_id: uuid.UUID) -> bool: ...

    def send_console_log_follow(self, follow: ConsoleLogFollow, *, now: datetime) -> bool: ...


async def forward_console_log_follow_change(
    database_sessions: Callable[[], AsyncSession] | async_sessionmaker[AsyncSession],
    sender: ConsoleLogFollowSender,
    *,
    inference_node_id: uuid.UUID,
    console_log_stream_id: uuid.UUID,
) -> bool:
    """Act on one ``console_log_follow_changed`` notification; whether a message went out.

    Only the instance holding the node's management stream acts. The row is re-read
    here, because the notification is a hint: the row says what the node should do now.
    """
    if not sender.has_connected_stream(inference_node_id):
        return False
    async with database_sessions() as database_session:
        follow = await get_console_log_follow(database_session, console_log_stream_id)
    if follow is None:
        logger.info(
            "Console log follow %s of inference node %s changed and its row is gone; "
            "nothing is sent",
            console_log_stream_id,
            inference_node_id,
        )
        return False
    return sender.send_console_log_follow(follow, now=datetime.now(UTC))
