"""Acknowledging and silencing alerts: Alertmanager silences, read and written.

vmalert evaluates the rules and has no acknowledge of its own. Alertmanager, which
runs beside it, has silences: label matchers with a start, an end, a creator and a
comment. A silenced alert sends no notifications. This module is the control plane's
use of them (issue #139); it stores nothing of its own, Alertmanager's silences are
the record.

Two kinds, told apart by the comment's first word, so an agent or ``amtool`` reading
Alertmanager directly sees the same thing the Alerts page shows:

- **acknowledged**: "I know, I am on it". A short silence on the instance's full
  label set (``ACKNOWLEDGEMENT_WINDOW``) that the backend extends while the instance
  is still active (``keep_acknowledgements_alive``). It ends soon after the alert
  resolves, so the next occurrence shows as new. An occurrence that comes back
  inside the window stays acknowledged.
- **silenced**: a silence for a fixed time the operator chose. It is never extended.
  A silence made outside the control plane (``amtool``) shows as this kind too.

The reads join the active silences into the active alert instances by matching the
silences' matchers against each instance's labels, here rather than through
Alertmanager's own alert list: Alertmanager knows only the alerts vmalert sent it,
and a pending instance was never sent.
"""

from __future__ import annotations

import asyncio
import logging
import re
from datetime import UTC, datetime, timedelta
from typing import Any, Literal

from pydantic import BaseModel, ConfigDict, Field

logger = logging.getLogger("uvicorn.error")

#: How long one acknowledgement silence lasts before the keep-alive extends it. Short,
#: so an acknowledgement ends soon after its alert resolves.
ACKNOWLEDGEMENT_WINDOW = timedelta(minutes=15)

#: The keep-alive extends an acknowledgement whose end is nearer than this.
ACKNOWLEDGEMENT_EXTEND_BELOW = timedelta(minutes=10)

#: How often the keep-alive looks at the acknowledgements.
ACKNOWLEDGEMENT_KEEP_ALIVE_INTERVAL_SECONDS = 60.0

#: The longest silence an operator can set: a week. Longer is a rule that should change.
MAXIMUM_SILENCE_MINUTES = 7 * 24 * 60

#: The comment's first word for each kind of silence the control plane makes.
_ACKNOWLEDGED_MARKER = "[acknowledged]"
_SILENCED_MARKER = "[silenced]"

SilenceKind = Literal["acknowledged", "silenced"]

_STRICT = ConfigDict(extra="forbid")


class AlertSilence(BaseModel):
    """The silence that holds back an active alert instance's notifications."""

    model_config = _STRICT

    silence_id: str = Field(description="Alertmanager's id of the silence; end-silence takes it.")
    kind: SilenceKind = Field(
        description="acknowledged: held while the alert is active and ended soon after it "
        "resolves. silenced: held until ends_at, whatever the alert does."
    )
    created_by: str = Field(description="The account that acknowledged or silenced the alert.")
    comment: str = Field(description="The note given with it, empty when none was given.")
    starts_at: str
    ends_at: str = Field(
        description="When the silence ends (ISO 8601). For an acknowledgement this is the "
        "current window's end, extended while the alert stays active."
    )


def comment_of(kind: SilenceKind, note: str) -> str:
    """The silence comment the control plane writes: its kind marker, then the note."""
    marker = _ACKNOWLEDGED_MARKER if kind == "acknowledged" else _SILENCED_MARKER
    note = note.strip()
    return f"{marker} {note}" if note else marker


def _kind_and_note(comment: str) -> tuple[SilenceKind, str]:
    if comment.startswith(_ACKNOWLEDGED_MARKER):
        return "acknowledged", comment[len(_ACKNOWLEDGED_MARKER):].strip()
    if comment.startswith(_SILENCED_MARKER):
        return "silenced", comment[len(_SILENCED_MARKER):].strip()
    return "silenced", comment.strip()


def matchers_of(labels: dict[str, str]) -> list[dict[str, Any]]:
    """Equality matchers on every label: the silence holds exactly this instance."""
    return [
        {"name": name, "value": value, "isRegex": False, "isEqual": True}
        for name, value in sorted(labels.items())
    ]


def _matcher_holds(matcher: dict[str, Any], labels: dict[str, str]) -> bool:
    """One Alertmanager matcher against a label set, by Alertmanager's rules: a
    missing label is the empty string, a regular expression is anchored."""
    value = labels.get(str(matcher.get("name", "")), "")
    expected = str(matcher.get("value", ""))
    if matcher.get("isRegex"):
        try:
            found = re.fullmatch(expected, value) is not None
        except re.error as exc:
            logger.warning(
                "A silence matcher's regular expression %r cannot be read here (%s); the "
                "silence is not shown on the alerts it may hold",
                expected,
                exc,
            )
            return False
    else:
        found = value == expected
    return found if matcher.get("isEqual", True) else not found


def silence_matches(raw_silence: dict[str, Any], labels: dict[str, str]) -> bool:
    """True when every matcher of the silence holds for the label set."""
    matchers = raw_silence.get("matchers") or []
    return bool(matchers) and all(_matcher_holds(matcher, labels) for matcher in matchers)


def is_active(raw_silence: dict[str, Any]) -> bool:
    return (raw_silence.get("status") or {}).get("state") == "active"


def is_acknowledgement(raw_silence: dict[str, Any]) -> bool:
    return str(raw_silence.get("comment", "")).startswith(_ACKNOWLEDGED_MARKER)


def alert_silence_of(raw_silence: dict[str, Any]) -> AlertSilence:
    kind, note = _kind_and_note(str(raw_silence.get("comment", "")))
    return AlertSilence(
        silence_id=str(raw_silence.get("id", "")),
        kind=kind,
        created_by=str(raw_silence.get("createdBy", "")),
        comment=note,
        starts_at=str(raw_silence.get("startsAt", "")),
        ends_at=str(raw_silence.get("endsAt", "")),
    )


def silence_holding(
    labels: dict[str, str], active_silences: list[dict[str, Any]]
) -> AlertSilence | None:
    """The active silence that holds an instance with these labels; the one that lasts
    longest when several do. None when none does."""
    holding = [silence for silence in active_silences if silence_matches(silence, labels)]
    if not holding:
        return None
    return alert_silence_of(max(holding, key=lambda silence: str(silence.get("endsAt", ""))))


def isoformat_z(moment: datetime) -> str:
    """An Alertmanager timestamp: UTC, ISO 8601."""
    return moment.astimezone(UTC).isoformat().replace("+00:00", "Z")


def _parsed(timestamp: str) -> datetime | None:
    try:
        return datetime.fromisoformat(timestamp.replace("Z", "+00:00"))
    except ValueError:
        return None


def acknowledgements_to_extend(
    active_silences: list[dict[str, Any]],
    active_label_sets: list[dict[str, str]],
    now: datetime,
) -> list[dict[str, Any]]:
    """The acknowledgements whose alert is still active and whose window ends soon, as
    the silence bodies that extend them: same id, matchers, start, creator and
    comment, a new end. An acknowledgement whose alert resolved is left to end."""
    extended: list[dict[str, Any]] = []
    for silence in active_silences:
        if not (is_active(silence) and is_acknowledgement(silence)):
            continue
        ends_at = _parsed(str(silence.get("endsAt", "")))
        if ends_at is not None and ends_at - now > ACKNOWLEDGEMENT_EXTEND_BELOW:
            continue
        if not any(silence_matches(silence, labels) for labels in active_label_sets):
            continue
        extended.append(
            {
                "id": silence.get("id"),
                "matchers": silence.get("matchers"),
                "startsAt": silence.get("startsAt"),
                "endsAt": isoformat_z(now + ACKNOWLEDGEMENT_WINDOW),
                "createdBy": silence.get("createdBy", ""),
                "comment": silence.get("comment", ""),
            }
        )
    return extended


async def keep_acknowledgements_alive(relay: Any) -> None:
    """Extend every acknowledgement while its alert is active, until cancelled.

    Every backend instance runs it; an extension is idempotent, so two instances
    extending the same silence agree. A round that cannot reach the evaluation or the
    notification service logs its complete reason and the next round tries again: an
    acknowledgement then ends on its own after its window, and the alert shows again,
    which is the safe side.
    """
    while True:
        try:
            extended = await relay.extend_acknowledgements()
            if extended:
                logger.info("Extended %d alert acknowledgement(s) while their alerts fire", extended)
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 -- the loop's guard: logged, next round retries
            logger.warning(
                "Could not extend the alert acknowledgements (%s): %s; the next round in "
                "%.0f s tries again",
                type(exc).__name__,
                exc,
                ACKNOWLEDGEMENT_KEEP_ALIVE_INTERVAL_SECONDS,
            )
        await asyncio.sleep(ACKNOWLEDGEMENT_KEEP_ALIVE_INTERVAL_SECONDS)
