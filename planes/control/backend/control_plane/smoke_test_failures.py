"""The smoke test failures: the one thing about a check a metric cannot hold.

This module also holds the two helpers every operator message on the control plane
is written with, beside the failure store that first needed them:
``operator_message`` renders the one layout an operator scans (DEVELOPMENT.md,
"Error messages: layout, length and cropping"), and ``bounded_error_message`` is
the crop its storage applies -- the reason ``audit`` and ``software_updates``
import them from here too.

Every smoke test check is a sample of the ``onprem_ai_control_plane_smoke_test_*`` series in
VictoriaMetrics: pass or fail, latency, status code, request target, and, for a
failure, its reason. The error message of a failed check is text, and text is not a
metric (a label per distinct message would mint a series per failure), so it lives
here, in ``smoke_test_failures``, one row per distinct failure:

- Redacted before anything else (``control_plane.redaction``), then capped at the
  configured length, keeping the beginning and the end around a marker: the end of an
  engine's error body is usually the exception that says what went wrong.
- Coalesced: the same service failing the same way again raises the existing row's
  ``occurrence_count`` and ``last_occurred_at`` and keeps its newest message. "The same
  way" is the coalescing key: the service, the request target, the reason, the status
  code, and the message with its per-request noise (ids, timestamps, numbers) removed.
- Bounded by the retention the operator sets on the Configuration page: rows older than
  the retention days go, then each routing model keeps its newest rows up to its
  count, then the table keeps its newest rows up to the total count.
"""

import hashlib
import logging
import re
from datetime import datetime, timedelta

import sqlalchemy as sa
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.models import ControlPlaneSettingsRow, SmokeTestFailureRow
from control_plane.redaction import redact_text
from control_plane.stored_moments import as_utc

logger = logging.getLogger("uvicorn.error")

#: The retention defaults, used for every limit the operator has not set. Thirty days
#: matches the metrics store's retention, so a message never outlives, or dies before,
#: the samples it explains.
DEFAULT_RETENTION_DAYS = 30
DEFAULT_ERROR_MESSAGE_MAX_CHARACTERS = 10_000
DEFAULT_MAX_COUNT = 1_000
DEFAULT_MAX_COUNT_PER_ROUTING_MODEL = 100

#: The longest operator message a record stores (CLAUDE.md, "Message length"); a longer
#: one is cropped by ``bounded_error_message``, never refused.
OPERATOR_MESSAGE_MAX_CHARACTERS = 1000

#: The marker between the kept beginning and end of a message longer than the limit.
TRUNCATION_MARKER = "\n[... {dropped} characters removed to fit the {maximum}-character limit ...]\n"

#: The column the operator layout pads its keywords to and indents the lines under
#: them to (DEVELOPMENT.md, "Error messages: layout, length and cropping"):
#: ``Cause:`` plus three spaces, ``Fix:`` plus five, ``Report:`` plus two, so every
#: line's text starts at the same column and an operator scans one block.
OPERATOR_MESSAGE_TEXT_COLUMN = 9


def _keyword_line(keyword: str, text: str) -> str:
    """One keyword line of the operator layout: the keyword padded to the text
    column, then the text."""
    return keyword.ljust(OPERATOR_MESSAGE_TEXT_COLUMN) + text


def _continuation_line(text: str) -> str:
    """A line under a keyword line, its text at the keyword line's text column."""
    return " " * OPERATOR_MESSAGE_TEXT_COLUMN + text


def operator_message(
    what: str, cause: list[str], fix: list[str], report_id: str | None = None
) -> str:
    """The one layout of an operator message (DEVELOPMENT.md, "Error messages:
    layout, length and cropping").

    ``what`` is the first line: one short sentence saying what failed. ``cause``
    holds the reason in keywords, one line per entry, the original error text kept
    as one of them. ``fix`` holds the next step as numbered entries -- ``1. ``,
    ``2. ``, ... -- one exact command, path, flag or UI location each, the numbers
    added here so no caller numbers them by hand. ``report_id`` adds the ``Report:``
    line with the error report's id, when one was written; the caller that shows
    the message beside a report-id field of its own passes None there and keeps
    the field, so the id is never shown twice on one surface.

    ``cause`` and ``fix`` are never empty -- the layout requires both -- and a
    message is composed to fit ``OPERATOR_MESSAGE_MAX_CHARACTERS``: a longer one is
    rewritten by its caller, never left for the crop to cut.
    """
    if not cause or not fix:
        raise ValueError(
            "an operator message always states its Cause and its Fix "
            "(DEVELOPMENT.md, Error messages: layout, length and cropping)"
        )
    lines = [what]
    lines.append(_keyword_line("Cause:", cause[0]))
    lines.extend(_continuation_line(line) for line in cause[1:])
    for index, step in enumerate(fix):
        numbered = f"{index + 1}. {step}"
        lines.append(
            _keyword_line("Fix:", numbered) if index == 0 else _continuation_line(numbered)
        )
    if report_id is not None:
        lines.append(_keyword_line("Report:", report_id))
    return "\n".join(lines)


class SmokeTestFailureRetention(BaseModel):
    """The four limits in effect, every one resolved to a number."""

    model_config = ConfigDict(extra="forbid", strict=True)

    retention_days: int
    error_message_max_characters: int
    max_count: int
    max_count_per_routing_model: int


async def read_smoke_test_failure_retention(
    database_session: AsyncSession,
) -> SmokeTestFailureRetention:
    """The limits in effect: the operator's where set, the defaults where not.

    Read at every sweep and write, never cached: a value an operator saves takes effect
    on the next check.
    """
    row = await database_session.get(ControlPlaneSettingsRow, 1)

    def chosen(value: int | None, default: int) -> int:
        return value if value is not None else default

    return SmokeTestFailureRetention(
        retention_days=chosen(
            row.smoke_test_failure_retention_days if row else None, DEFAULT_RETENTION_DAYS
        ),
        error_message_max_characters=chosen(
            row.smoke_test_failure_error_message_max_characters if row else None,
            DEFAULT_ERROR_MESSAGE_MAX_CHARACTERS,
        ),
        max_count=chosen(row.smoke_test_failure_max_count if row else None, DEFAULT_MAX_COUNT),
        max_count_per_routing_model=chosen(
            row.smoke_test_failure_max_count_per_routing_model if row else None,
            DEFAULT_MAX_COUNT_PER_ROUTING_MODEL,
        ),
    )


def bounded_error_message(message: str, maximum: int) -> str:
    """The redacted message, cut to ``maximum`` characters keeping its beginning and end.

    Redaction runs first, so the length limit never splits a secret into a half the
    redactor would no longer recognise.
    """
    redacted = redact_text(message)
    if len(redacted) <= maximum:
        return redacted
    # Sized with the whole length as the dropped count: the real count is smaller, so
    # its digits never make the marker longer than the room reserved for it.
    reserved = len(TRUNCATION_MARKER.format(dropped=len(redacted), maximum=maximum))
    kept = maximum - reserved
    if kept <= 0:
        return redacted[:maximum]
    head = kept // 3
    tail = kept - head
    marker = TRUNCATION_MARKER.format(dropped=len(redacted) - head - tail, maximum=maximum)
    return redacted[:head] + marker + redacted[len(redacted) - tail :]


_UUID = re.compile(r"\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b")
_TIMESTAMP = re.compile(r"\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?")
_LONG_HEX = re.compile(r"\b[0-9a-fA-F]{16,}\b")
_PREFIXED_ID = re.compile(r"\b(?:chatcmpl|cmpl|req|msg|resp)[-_][A-Za-z0-9]+\b")
_NUMBER = re.compile(r"\d+(?:\.\d+)?")


def _without_noise(message: str) -> str:
    """The message with the parts that differ per request replaced, for coalescing only.

    The stored message is never this: it stays as the check saw it.
    """
    text = _UUID.sub("<id>", message)
    text = _TIMESTAMP.sub("<time>", text)
    text = _PREFIXED_ID.sub("<id>", text)
    text = _LONG_HEX.sub("<id>", text)
    return _NUMBER.sub("<n>", text)


def coalescing_key(
    *,
    inference_service_id: str,
    request_target: str,
    reason: str,
    status_code: int | None,
    error_message: str,
) -> str:
    """The sha256 hex digest that says two failures are the same failure."""
    parts = [
        inference_service_id,
        request_target,
        reason,
        "" if status_code is None else str(status_code),
        _without_noise(error_message),
    ]
    return hashlib.sha256("\x1f".join(parts).encode("utf-8")).hexdigest()


class SmokeTestFailure(BaseModel):
    """One failed check, as the smoke test hands it over for recording."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_id: str
    routing_model_id: str
    request_target: str
    reason: str
    status_code: int | None
    error_message: str
    occurred_at: datetime


async def record_smoke_test_failure(
    database_session: AsyncSession, failure: SmokeTestFailure
) -> None:
    """Coalesce the failure into its row, or add one. The caller commits."""
    retention = await read_smoke_test_failure_retention(database_session)
    message = bounded_error_message(failure.error_message, retention.error_message_max_characters)
    key = coalescing_key(
        inference_service_id=failure.inference_service_id,
        request_target=failure.request_target,
        reason=failure.reason,
        status_code=failure.status_code,
        error_message=message,
    )
    existing = (
        await database_session.scalars(
            sa.select(SmokeTestFailureRow)
            .where(SmokeTestFailureRow.coalescing_key == key)
            .order_by(SmokeTestFailureRow.last_occurred_at.desc())
            .limit(1)
        )
    ).first()
    if existing is not None:
        existing.occurrence_count += 1
        stored_last = as_utc(existing.last_occurred_at)
        existing.last_occurred_at = (
            failure.occurred_at
            if stored_last is None or failure.occurred_at > stored_last
            else stored_last
        )
        # The newest wording: equal to the first but for its per-request noise, and the
        # noise of the newest one is what an operator correlates with other records.
        existing.error_message = message
        existing.routing_model_id = failure.routing_model_id
        return
    database_session.add(
        SmokeTestFailureRow(
            inference_service_id=failure.inference_service_id,
            routing_model_id=failure.routing_model_id,
            request_target=failure.request_target,
            reason=failure.reason,
            status_code=failure.status_code,
            error_message=message,
            occurred_at=failure.occurred_at,
            last_occurred_at=failure.occurred_at,
            occurrence_count=1,
            coalescing_key=key,
        )
    )


async def enforce_smoke_test_failure_retention(
    database_session: AsyncSession, now: datetime
) -> int:
    """Delete what the limits no longer keep; returns how many rows went. The caller commits.

    Age first, then each routing model's count, then the total count, newest kept at
    every step. The table is bounded by these same limits, so reading its ids, models,
    and moments into memory is bounded work.
    """
    retention = await read_smoke_test_failure_retention(database_session)
    cutoff = now - timedelta(days=retention.retention_days)
    aged = await database_session.execute(
        sa.delete(SmokeTestFailureRow).where(SmokeTestFailureRow.last_occurred_at < cutoff)
    )
    deleted = int(getattr(aged, "rowcount", 0) or 0)
    rows = (
        await database_session.execute(
            sa.select(
                SmokeTestFailureRow.smoke_test_failure_id,
                SmokeTestFailureRow.routing_model_id,
            ).order_by(
                SmokeTestFailureRow.last_occurred_at.desc(),
                SmokeTestFailureRow.smoke_test_failure_id,
            )
        )
    ).tuples().all()
    kept_per_model: dict[str, int] = {}
    kept_total = 0
    doomed = []
    for smoke_test_failure_id, routing_model_id in rows:
        count = kept_per_model.get(routing_model_id, 0)
        if count >= retention.max_count_per_routing_model or kept_total >= retention.max_count:
            doomed.append(smoke_test_failure_id)
            continue
        kept_per_model[routing_model_id] = count + 1
        kept_total += 1
    for start in range(0, len(doomed), 500):
        await database_session.execute(
            sa.delete(SmokeTestFailureRow).where(
                SmokeTestFailureRow.smoke_test_failure_id.in_(doomed[start : start + 500])
            )
        )
    return deleted + len(doomed)
