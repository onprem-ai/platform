"""Reading logs the way grep, head and tail read a file: `/api/v1/logs/<method>`.

``logs/list`` answers the logs there are, like ``ls /var/log``; ``logs/read`` reads one,
filtered. Both only read. The option names are the tools' own, so an operator or an
agent who knows ``grep -C 3 -i`` knows the request.

Three kinds of log, each a ``log`` selector of the same read:

- The logs the control plane keeps: the output of every operation an inference node ran
  (a replica's deployment, a node software update, a verification run, a model image
  cleanup), stored in object storage when the run ends (``control_plane.console_logs``).
  The kept text carries no time per line, so they are read whole, without a window.
- The logs of the machine an inference node runs on: the node's own service, the kernel
  and the out-of-memory daemon, read from the machine on request over a time window
  (``since``, ``until``) and never kept (``control_plane.host_log_read``).
- What a running replica's processes print, read from its inference node on request and
  never kept: the newest lines, or those of a time window.

A later kind of log (the control plane's own services) is one more ``log`` selector, never one more operation
(docs/proposals/gpu-memory-breakdown-and-logs.md).

Every line was redacted on the inference node before it left it, so a pattern never
matches a secret.
"""

from __future__ import annotations

import logging
import uuid
from collections import deque
from collections.abc import AsyncIterator
from datetime import datetime
from typing import Literal

import regex
from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field, model_validator
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import require_permission
from control_plane.database import get_session
from control_plane.host_log_read.broker import HostLogReadBroker
from control_plane.host_log_read.domain import (
    EXPECTED_REFUSAL_CODES,
    HOST_LOG_READ_MAXIMUM_BYTES,
    HOST_LOG_READ_MAXIMUM_LINES,
    HostLogName,
    HostLogView,
    ReplicaOutputReadUnsupported,
)
from control_plane.inference_node_requests import (
    answer_refusal_of,
    require_command_path,
    require_inference_node,
)
from control_plane.document_object_store import (
    DocumentObjectKeyNotFound,
    DocumentObjectStoreError,
    document_object_store_of,
)
from control_plane.models import ConsoleLogStreamRow, DesiredInferenceServiceReplicaRow
from control_plane.permissions import Permission
from control_plane.replica_deploy_records import NO_DEPLOY_RECORD, deployed_models_of_replicas
from control_plane.request_moments import RELATIVE_MOMENT_HINT, RequestMoment
from control_plane.schemas import User
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/logs", tags=["logs"])

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The most lines one answer holds, context lines included.
LOG_READ_MAXIMUM_LINES = 2000
#: The most text one answer holds, so an agent's answer stays inside its context.
LOG_READ_MAXIMUM_TEXT_BYTES = 256 * 1024
#: The most text of an answer that asks for no number of lines, so a whole engine log is
#: never read by accident.
LOG_READ_DEFAULT_TEXT_BYTES = 8 * 1024
#: The most lines of context around one match, like ``grep -C``.
LOG_READ_MAXIMUM_CONTEXT_LINES = 50
#: The longest a pattern may take on one line before it is refused: a pattern that
#: backtracks without end is the caller's to rewrite, never a stalled request.
LOG_READ_PATTERN_SECONDS_PER_LINE = 0.05
#: The longest pattern accepted.
LOG_READ_MAXIMUM_PATTERN_CHARACTERS = 1000
#: The most logs ``logs/list`` answers.
LOG_LIST_MAXIMUM_LOGS = 200

#: The prefix the inference node writes before a line from a named process.
_OUTPUT_SOURCE_PREFIX = regex.compile(r"^\[([^\]\n]{1,128})\] ")

#: The kinds of log logs/list answers.
LogKind = Literal[
    "inference-service-replica-deployment",
    "node-software-update",
    "verification-run",
    "model-image-cleanup",
]

#: How an operation ended, as logs/list filters it.
LogOutcome = Literal["succeeded", "failed", "interrupted"]

#: Each kind of operation log, by the contract's source name, as it is listed.
_KIND_OF_SOURCE: dict[str, LogKind] = {
    pb.ConsoleLogSource.Name(pb.CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_DEPLOYMENT): (
        "inference-service-replica-deployment"
    ),
    pb.ConsoleLogSource.Name(pb.CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE): (
        "node-software-update"
    ),
    pb.ConsoleLogSource.Name(pb.CONSOLE_LOG_SOURCE_VERIFICATION_RUN): "verification-run",
    pb.ConsoleLogSource.Name(pb.CONSOLE_LOG_SOURCE_MODEL_IMAGE_CLEANUP): "model-image-cleanup",
}

_STORED_OUTCOME: dict[LogOutcome, str] = {
    "succeeded": pb.ConsoleLogStreamOutcome.Name(pb.CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED),
    "failed": pb.ConsoleLogStreamOutcome.Name(pb.CONSOLE_LOG_STREAM_OUTCOME_FAILED),
    "interrupted": pb.ConsoleLogStreamOutcome.Name(pb.CONSOLE_LOG_STREAM_OUTCOME_INTERRUPTED),
}

_DESCRIPTION_OF_KIND: dict[LogKind, str] = {
    "inference-service-replica-deployment": (
        "What a replica's containers printed until it was ready, failed or stopped "
        "(memory, KV cache, errors). Later output: `log` {inference_service_replica_id}."
    ),
    "node-software-update": "The output of an inference node's software update.",
    "verification-run": "The output of a verification run on an inference node.",
    "model-image-cleanup": "The output of a model image cleanup on an inference node.",
}


class LogSelector(BaseModel):
    """Which log to read, one of three: `inference_service_replica_id` alone (what a running
    replica prints), `console_log_stream_id` alone (a kept operation log), or
    `inference_node_id` with `host_log` (a log of the machine)."""

    model_config = _STRICT

    console_log_stream_id: uuid.UUID | None = Field(
        default=None,
        strict=False,
        description=(
            "The output of one operation run on an inference node, kept by the control "
            "plane: a replica's deployment, a node software update, a verification run, "
            "a model image cleanup. logs/list answers it as `log`; a replica's "
            "console_log_stream_id (inference-services/list) names its deployment log."
        ),
    )
    inference_service_replica_id: str | None = Field(
        default=None,
        min_length=1,
        max_length=64,
        description=(
            "What this replica's containers print, live, never kept: newest lines, or since "
            "to until; each with UTC time. Replaced containers: gone. Without a pattern, "
            "answered health and metrics checks are left out and counted "
            "(health_check_lines_left_out); any pattern reads them too ('.' = every line). Needs replica running, inference node connected. Its start: deployment "
            "log (console_log_stream_id)."
        ),
    )
    inference_node_id: uuid.UUID | None = Field(
        default=None,
        strict=False,
        description=(
            "With host_log: the inference node whose machine's log is read, as "
            "inference-nodes/list answers it."
        ),
    )
    host_log: HostLogName | None = Field(
        default=None,
        description=(
            "With inference_node_id: a log of the machine the inference node runs on, read "
            "from the machine on request over since and until, never kept. "
            "inference-node-service: the inference node's own service (every process of "
            "it, one that crashed included, and the service manager's lines about it: "
            "started, killed, exited). kernel: the kernel log across boots (the "
            "out-of-memory killer, GPU driver messages). oom-daemon: the out-of-memory "
            "daemon's log (earlyoom, systemd-oomd) when one is installed. Needs the "
            "inference node connected. Not listed by logs/list."
        ),
    )

    @model_validator(mode="after")
    def _one_log(self) -> LogSelector:
        kept = self.console_log_stream_id is not None
        host = self.inference_node_id is not None or self.host_log is not None
        replica = self.inference_service_replica_id is not None
        if [kept, host, replica].count(True) != 1:
            raise ValueError(
                "log names one log: inference_service_replica_id (what a running replica "
                "prints), or console_log_stream_id (a kept operation log), or "
                "inference_node_id with host_log (a log of the machine)"
            )
        if host and (self.inference_node_id is None or self.host_log is None):
            raise ValueError(
                "a machine's log needs both inference_node_id and host_log "
                "(inference-node-service, kernel or oom-daemon)"
            )
        return self


class ListLogsRequest(BaseModel):
    model_config = _STRICT

    inference_node_id: uuid.UUID | None = Field(
        default=None, strict=False, description="Only the logs of this inference node."
    )
    inference_service_replica_id: str | None = Field(
        default=None,
        min_length=1,
        max_length=64,
        description="Only the logs of this inference service replica.",
    )
    kind: LogKind | None = Field(
        default=None, description="Only the logs of this kind of operation."
    )
    outcome: LogOutcome | None = Field(
        default=None, description="Only the logs of operations that ended this way."
    )
    since: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=(
            "Only logs whose operation started at or after this moment (RFC 3339, with "
            "an offset)."
        ),
    )
    until: RequestMoment | None = Field(
        default=None,
        strict=False,
        description="Only logs whose operation started before this moment.",
    )
    limit: int = Field(
        default=10,
        ge=1,
        le=LOG_LIST_MAXIMUM_LOGS,
        description=f"The most logs answered, the newest first; at most {LOG_LIST_MAXIMUM_LOGS}.",
    )

    @model_validator(mode="after")
    def _moments_have_an_offset(self) -> ListLogsRequest:
        for name, moment in (("since", self.since), ("until", self.until)):
            if moment is not None and moment.tzinfo is None:
                raise ValueError(
                    f"{name} needs a time zone offset, such as 2026-11-08T14:00:00+01:00 or "
                    "2026-11-08T13:00:00Z"
                )
        return self


class ListedLog(BaseModel):
    model_config = _STRICT

    log: LogSelector = Field(description="Pass this to logs/read as `log`.")
    kind: LogKind = Field(description="Which operation's output the log is.")
    title: str = Field(description="One line naming the log, for a person.")
    description: str = Field(description="What the log holds.")
    inference_node_id: uuid.UUID = Field(description="The inference node that ran the operation.")
    inference_service_replica_id: str | None = Field(
        description="The replica a deployment log belongs to; null for the other kinds."
    )
    routing_model_id: str | None = Field(
        description=(
            "The model a deployment log's replica ran, also when it is removed; null for the "
            "other kinds, and when no audit record names the deploy."
        )
    )
    deploy_profile_path: str | None = Field(
        description="The deploy profile that replica was deployed from; null like routing_model_id."
    )
    log_starts_at: datetime | None = Field(
        description="When the operation started; null when its start was not seen."
    )
    log_ends_at: datetime | None = Field(
        description="When the operation ended; null while it runs."
    )
    outcome: str | None = Field(
        description=(
            "How the operation ended (CONSOLE_LOG_STREAM_OUTCOME_SUCCEEDED, _FAILED, "
            "_INTERRUPTED); null while it runs."
        )
    )
    readable: bool = Field(description="Whether logs/read can read it now.")
    unreadable_reason: str | None = Field(
        description="Why logs/read cannot read it, and what to do; null when it can."
    )


class ListLogsAnswer(BaseModel):
    model_config = _STRICT

    logs: list[ListedLog]
    total: int = Field(description="Every log the filters match, also those over the limit.")


class ReadLogRequest(BaseModel):
    model_config = _STRICT

    log: LogSelector
    since: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=(
            "The start of the window, RFC 3339 with an offset; lines logged at or after "
            f"it. {RELATIVE_MOMENT_HINT} Required for a host_log; optional for a replica's output, where leaving "
            "it out reads the newest lines; refused for a kept operation log."
        ),
    )
    until: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=(
            "For a host_log or a replica's output: the end of the window, RFC 3339 with an "
            f"offset; lines logged before it. {RELATIVE_MOMENT_HINT} Left out: now. The inference node answers at most the "
            f"newest {HOST_LOG_READ_MAXIMUM_LINES} lines and "
            f"{HOST_LOG_READ_MAXIMUM_BYTES // (1024 * 1024)} MiB of the window, and pattern, "
            "head_lines and tail_lines apply to those: a window ending long after an "
            "event can leave the event out (truncation_reason says so)."
        ),
    )
    pattern: str | None = Field(
        default=None,
        min_length=1,
        max_length=LOG_READ_MAXIMUM_PATTERN_CHARACTERS,
        description=(
            "A regular expression a line must contain, like grep -E (Python syntax: "
            "\\d, (?i) and lookarounds work; POSIX classes such as [[:digit:]] do not). "
            "It is matched against the text, not the process name. Left out: every line."
        ),
    )
    ignore_case: bool = Field(default=False, description="Match the pattern in any case, like grep -i.")
    invert_match: bool = Field(
        default=False,
        description="Select the lines that do not match the pattern, like grep -v; needs a pattern.",
    )
    context_lines: int = Field(
        default=0,
        ge=0,
        le=LOG_READ_MAXIMUM_CONTEXT_LINES,
        description=(
            "Lines added before and after each selected line, like grep -C; they are "
            "written `12-text`, do not count toward head_lines or tail_lines, and do "
            "count toward the answer's 2000 lines."
        ),
    )
    head_lines: int | None = Field(
        default=None,
        ge=1,
        le=LOG_READ_MAXIMUM_LINES,
        description="Keep the first N selected lines, like head -n.",
    )
    tail_lines: int | None = Field(
        default=None,
        ge=1,
        le=LOG_READ_MAXIMUM_LINES,
        description="Keep the last N selected lines, like tail -n. Not with head_lines.",
    )
    after_line_number: int | None = Field(
        default=None,
        ge=0,
        description=(
            "Read only after this line number: pass the last line's number of a cut answer "
            "to read on, like paging in less. head_lines and tail_lines then count from "
            "there."
        ),
    )

    @model_validator(mode="after")
    def _head_or_tail(self) -> ReadLogRequest:
        for name, moment in (("since", self.since), ("until", self.until)):
            if moment is not None and moment.tzinfo is None:
                raise ValueError(
                    f"{name} needs a time zone offset, such as 2026-11-08T14:00:00+01:00 or "
                    "2026-11-08T13:00:00Z"
                )
        if self.log.console_log_stream_id is not None and (self.since is not None or self.until is not None):
            raise ValueError(
                "since and until apply to a host_log or a replica's output: a kept operation "
                "log carries no time per line and is read whole (logs/list says when it "
                "started and ended)"
            )
        if self.log.host_log is not None and self.since is None:
            raise ValueError(
                "a host_log is read over a window: give since (and until, or now is the end)"
            )
        if self.since is not None and self.until is not None and self.until < self.since:
            raise ValueError("until is before since: the window ends before it starts")
        if self.invert_match and self.pattern is None:
            raise ValueError(
                "invert_match needs a pattern: it selects the lines that do not match it"
            )
        if self.head_lines is not None and self.tail_lines is not None:
            raise ValueError(
                "head_lines and tail_lines cannot be given together: keep the first lines "
                "with head_lines, or the last ones with tail_lines"
            )
        return self


class ReadLogAnswer(BaseModel):
    model_config = _STRICT

    log: LogSelector
    lines: list[str] = Field(
        description=(
            "The kept lines in log order, written like grep -n: `12:text`, a context line "
            "`12-text`; `12:[name] text` when an operation ran several programs. The number is the position in the whole log, "
            "from 1; for a host_log or a replica's output, in the window read, so "
            "after_line_number pages only with the same since and until, as fixed times: "
            "-15m moves between calls. A line of a "
            "host_log or of a replica's output starts with its time (RFC 3339, UTC) and its program."
        )
    )
    matched_line_count: int = Field(
        description=(
            "Every line the pattern selected, without a pattern every line (after "
            "after_line_number) but health_check_lines_left_out, also those "
            "head_lines, tail_lines or the answer's limit left out, like grep -c."
        )
    )
    health_check_lines_left_out: int = Field(
        default=0,
        description=(
            "A replica's output read without a pattern: how many lines of health and "
            "metrics checks answered with 200 are not in lines. A failed check is never "
            "left out. With any pattern nothing is left out ('.' reads every line). 0 for "
            "every other log."
        ),
    )
    scanned_line_count: int = Field(
        description=(
            "The lines read (after after_line_number): the whole rest of a kept log; of a "
            "host_log or a replica's output at most the newest "
            f"{HOST_LOG_READ_MAXIMUM_LINES} of the window, so an older event can be outside."
        )
    )
    truncated: bool = Field(description=(
            "Whether the answer holds less than was asked for. false with head_lines or "
            "tail_lines does not mean the whole log: matched_line_count says how many "
            "lines there are."
        ))
    truncation_reason: str | None = Field(
        description="Which lines were left out and how to read them; null when none were."
    )
    log_starts_at: datetime | None = Field(
        description=(
            "When the operation started; null when its start was not seen. For a host_log or "
            "a replica's output, since; null when it was left out."
        )
    )
    log_ends_at: datetime | None = Field(
        description=(
            "When the operation ended. For a host_log or a replica's output, the end of the window read: until, "
            "or when the inference node read it."
        )
    )
    units: list[str] = Field(
        default_factory=list,
        description=(
            "For a host_log, the service units it was read from "
            "(onprem-ai-inference-node.service, earlyoom.service); empty for the kernel "
            "log and for a kept operation log."
        ),
    )


class _Line(BaseModel):
    model_config = _STRICT

    line_number: int
    output_source: str | None
    text: str


def _split_source(raw: str) -> tuple[str | None, str]:
    """The process a kept line came from, and its text: the node writes a line from a
    named process as ``[name] text``."""
    found = _OUTPUT_SOURCE_PREFIX.match(raw)
    if found is None:
        return None, raw
    return found.group(1), raw[found.end() :]


async def _lines_of(chunks: AsyncIterator[bytes]) -> AsyncIterator[tuple[int, str]]:
    """The log's lines, numbered from 1, decoded as the node wrote them (UTF-8; a byte
    that is not is shown as the replacement character)."""
    carry = b""
    number = 0
    async for chunk in chunks:
        carry += chunk
        *complete, carry = carry.split(b"\n")
        for raw in complete:
            number += 1
            yield number, raw.decode("utf-8", errors="replace")
    if carry:
        number += 1
        yield number, carry.decode("utf-8", errors="replace")


class _Selection(BaseModel):
    """What one pass over a log selected: the kept lines, which of them matched, and
    the counts the answer reports."""

    model_config = _STRICT

    kept: list[_Line]
    match_numbers: list[int]
    matched_line_count: int
    health_check_lines_left_out: int
    scanned_line_count: int
    #: The selected lines head_lines or tail_lines left out; 0 without either.
    #: The line after which the answer was full: the next read starts there.
    cut_after_line_number: int | None


def _compiled(request: ReadLogRequest) -> regex.Pattern[str] | None:
    if request.pattern is None:
        return None
    try:
        return regex.compile(request.pattern, regex.IGNORECASE if request.ignore_case else 0)
    except regex.error as exc:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The pattern {request.pattern!r} is not a regular expression: {exc}. "
                "Write it as grep -E would take it, escaping characters such as ( [ . with "
                "a backslash to match them as text."
            ),
        ) from exc


def _selects(pattern: regex.Pattern[str] | None, request: ReadLogRequest, text: str) -> bool:
    if pattern is None:
        return True
    try:
        found = pattern.search(text, timeout=LOG_READ_PATTERN_SECONDS_PER_LINE) is not None
    except TimeoutError as exc:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The pattern {request.pattern!r} took too long on one line of the log "
                "(it backtracks too much). Rewrite it without nested repetition such as "
                "(a+)+, or search for a plainer piece of text."
            ),
        ) from exc
    return found != request.invert_match


#: An engine's access log line of a health or metrics check answered with 200: the status
#: ends the line, after the path, the protocol and, in some engines, the caller's address.
_ANSWERED_HEALTH_CHECK = regex.compile(
    r"\bGET /(?:health|metrics)(?: HTTP/[\d.]+)?\"? (?:\S+ )?200(?: OK)?\s*$"
)


def _whole_line(raw: str) -> tuple[None, str]:
    """A line of a host_log or of a replica's output: whole, because it names its program
    itself, after its time."""
    return None, raw


class _Pass:
    """One pass over a log: grep, then head or tail, then the context around what is
    kept, holding only what the answer can show.

    Without tail_lines a pass keeps lines until the answer is full and then only counts;
    with it, it keeps the last N matches and the lines around them. Either way the
    whole log is never in memory.
    """

    def __init__(self, request: ReadLogRequest) -> None:
        self.request = request
        self.split = _split_source if request.log.console_log_stream_id is not None else _whole_line
        self.pattern = _compiled(request)
        self.context = request.context_lines
        self.before: deque[_Line] = deque(maxlen=self.context)
        self.kept: dict[int, _Line] = {}
        self.matches: deque[int] = deque()
        #: For each kept match still collecting, how many lines after it are wanted.
        self.after_wanted: dict[int, int] = {}
        #: Answered health checks are most of a replica's output and say nothing about a
        #: failure. A caller with a pattern said what it wants, so nothing is left out.
        self.leaves_health_checks_out = (
            request.log.inference_service_replica_id is not None and request.pattern is None
        )
        self.health_checks_left_out = 0
        self.matched = 0
        self.scanned = 0
        #: No more matches are kept: head_lines is reached, or the answer is full.
        self.closed = False
        self.cut_after: int | None = None

    def _full(self) -> bool:
        return self.request.tail_lines is None and len(self.kept) >= LOG_READ_MAXIMUM_LINES

    def take(self, number: int, raw: str) -> None:
        self.scanned += 1
        if self.leaves_health_checks_out and _ANSWERED_HEALTH_CHECK.search(raw) is not None:
            self.health_checks_left_out += 1
            return
        source, text = self.split(raw)
        line = _Line(line_number=number, output_source=source, text=text)
        is_match = _selects(self.pattern, self.request, text)
        if is_match:
            self.matched += 1
        if is_match and not self.closed:
            self._keep_match(line)
        elif self.after_wanted and not self._full():
            self.kept.setdefault(number, line)
        for match_number in list(self.after_wanted):
            if match_number != number:
                self.after_wanted[match_number] -= 1
                if self.after_wanted[match_number] <= 0:
                    del self.after_wanted[match_number]
        if not self.closed and self._full():
            self.closed = True
            self.cut_after = max(self.kept)
            self.after_wanted.clear()
        self.before.append(line)

    def _keep_match(self, line: _Line) -> None:
        for earlier in self.before:
            self.kept.setdefault(earlier.line_number, earlier)
        self.kept[line.line_number] = line
        self.matches.append(line.line_number)
        if self.context:
            self.after_wanted[line.line_number] = self.context
        tail = self.request.tail_lines
        if tail is not None and len(self.matches) > tail:
            self.after_wanted.pop(self.matches.popleft(), None)
            first_reached = self.matches[0] - self.context
            for number in [number for number in self.kept if number < first_reached]:
                del self.kept[number]
        head = self.request.head_lines
        if head is not None and len(self.matches) >= head:
            self.closed = True

    def selection(self) -> _Selection:
        return _Selection(
            kept=[self.kept[number] for number in sorted(self.kept)],
            match_numbers=list(self.matches),
            matched_line_count=self.matched,
            health_check_lines_left_out=self.health_checks_left_out,
            scanned_line_count=self.scanned,
            cut_after_line_number=self.cut_after,
        )


async def _select(
    lines: AsyncIterator[tuple[int, str]], request: ReadLogRequest
) -> _Selection:
    selection_pass = _Pass(request)
    async for number, raw in lines:
        if request.after_line_number is not None and number <= request.after_line_number:
            continue
        selection_pass.take(number, raw)
    return selection_pass.selection()


async def _numbered(lines: list[str]) -> AsyncIterator[tuple[int, str]]:
    """Lines already in memory (a machine log the node answered), numbered from 1 the way
    ``_lines_of`` numbers a kept log's, so both go through ``_select``."""
    for number, raw in enumerate(lines, start=1):
        yield number, raw


def _answer_of(
    read_request: ReadLogRequest,
    selection: _Selection,
    *,
    log_starts_at: datetime | None,
    log_ends_at: datetime | None,
    host_log_cropped: bool = False,
    units: list[str] | None = None,
) -> ReadLogAnswer:
    """The one answer of a read, from its selection: bounded to the answer's size, with
    the reason it was cut when it was. Every kind of log answers through it."""
    maximum_text_bytes = _maximum_text_bytes(read_request)
    answered, cut_after = _bounded(
        selection.kept, set(selection.match_numbers), maximum_text_bytes
    )
    reason = _truncation_reason(read_request, selection, cut_after, host_log_cropped)
    return ReadLogAnswer(
        log=read_request.log,
        lines=answered,
        matched_line_count=selection.matched_line_count,
        health_check_lines_left_out=selection.health_check_lines_left_out,
        scanned_line_count=selection.scanned_line_count,
        truncated=reason is not None,
        truncation_reason=reason,
        log_starts_at=log_starts_at,
        log_ends_at=log_ends_at,
        units=units if units is not None else [],
    )


def _maximum_text_bytes(request: ReadLogRequest) -> int:
    """How much text the answer may hold: little, until the caller says how many lines."""
    if request.head_lines is None and request.tail_lines is None:
        return LOG_READ_DEFAULT_TEXT_BYTES
    return LOG_READ_MAXIMUM_TEXT_BYTES


def _bounded(
    lines: list[_Line], match_numbers: set[int], maximum_text_bytes: int
) -> tuple[list[str], int | None]:
    """The answer's lines within its size limit, written like ``grep -n``, and the number
    of the last line answered when cut. One line is always answered, so reading on ends."""
    answered: list[str] = []
    last_number: int | None = None
    size = 0
    for line in lines:
        size += len(line.text.encode("utf-8")) + len(line.output_source or "") + 32
        if answered and (len(answered) >= LOG_READ_MAXIMUM_LINES or size > maximum_text_bytes):
            return answered, last_number
        separator = ":" if line.line_number in match_numbers else "-"
        source = f"[{line.output_source}] " if line.output_source else ""
        answered.append(f"{line.line_number}{separator}{source}{line.text}")
        last_number = line.line_number
    return answered, None


def _truncation_reason(
    request: ReadLogRequest,
    selection: _Selection,
    cut_after: int | None,
    host_log_cropped: bool = False,
) -> str | None:
    """Why the answer holds less than was asked for; None when it holds all of it. Lines
    head_lines or tail_lines leave out were not asked for: matched_line_count counts them."""
    reasons: list[str] = []
    # The newest lines are the ones the node keeps, so a full tail misses none of them.
    tail_is_complete = (
        request.tail_lines is not None and len(selection.match_numbers) >= request.tail_lines
    )
    if host_log_cropped and not tail_is_complete:
        reasons.append(
            "The inference node left out the oldest lines of the window: it answers at most "
            f"the newest {HOST_LOG_READ_MAXIMUM_LINES} lines and "
            f"{HOST_LOG_READ_MAXIMUM_BYTES // (1024 * 1024)} MiB, and the pattern was "
            "matched on those. Read a narrower window (a later since, or an earlier "
            "until) to reach the older lines."
        )
    cut_after = cut_after if cut_after is not None else selection.cut_after_line_number
    if cut_after is not None and request.head_lines is None and request.tail_lines is None:
        reasons.append(
            f"The answer stops after line {cut_after}: without head_lines or tail_lines it "
            f"holds {LOG_READ_DEFAULT_TEXT_BYTES // 1024} KiB. The end of the log (a failure "
            f"is there): tail_lines. The next lines: after_line_number {cut_after}. More in "
            f"one answer: head_lines, at most {LOG_READ_MAXIMUM_LINES}."
        )
    elif cut_after is not None:
        reasons.append(
            f"The answer reached its limit of {LOG_READ_MAXIMUM_LINES} lines or "
            f"{LOG_READ_MAXIMUM_TEXT_BYTES // 1024} KiB after line {cut_after}: read on "
            f"with after_line_number {cut_after}, or narrow the pattern."
        )
    return " ".join(reasons) or None


async def _row_of(database_session: AsyncSession, selector: LogSelector) -> ConsoleLogStreamRow:
    row = await database_session.get(ConsoleLogStreamRow, str(selector.console_log_stream_id))
    if row is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"The control plane keeps no log {selector.console_log_stream_id}. "
                "logs/list answers the logs there are; a replica's deployment log is "
                "named by its console_log_stream_id in inference-services/list."
            ),
        )
    return row


def _unreadable_reason(row: ConsoleLogStreamRow) -> str | None:
    if row.archive_object_key is not None and row.archive_byte_size is not None:
        return None
    if row.archive_unavailable_reason is not None:
        return f"The log was not kept: {row.archive_unavailable_reason}"
    if row.finished_at is None:
        return (
            "The operation is still running: its log is kept once it finishes and the "
            "inference node has delivered it. For a replica that is being deployed, read "
            "what it prints now with `log` {inference_service_replica_id}; read this log "
            "once the operation has finished."
        )
    return (
        "The operation has finished, and the inference node has not delivered its log "
        "yet. Try again in a minute."
    )


def _kind_of(row: ConsoleLogStreamRow) -> LogKind | None:
    return _KIND_OF_SOURCE.get(row.console_log_source)


def _title_of(kind: LogKind, row: ConsoleLogStreamRow, started: datetime | None) -> str:
    when = started.strftime("%Y-%m-%d %H:%M UTC") if started is not None else "start not seen"
    if kind == "inference-service-replica-deployment":
        return f"Deployment of replica {row.operation_reference}, {when}"
    words = {
        "node-software-update": "Software update",
        "verification-run": "Verification run",
        "model-image-cleanup": "Model image cleanup",
    }[kind]
    return f"{words} on inference node {row.inference_node_id}, {when}"


@router.post("/list", **shared_with_agents())
async def list_logs(
    list_request: ListLogsRequest,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_NODE_LOGS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ListLogsAnswer:
    """The kept operation logs logs/read can read, the newest first, like ls /var/log. Reads only.

    Today these are the logs of the operations inference nodes ran, kept by the control
    plane: a replica's deployment (the engine's start-up output), a node software
    update, a verification run, a model image cleanup. A log the control plane did not
    keep is listed with readable false and the reason, so the answer never hides that it
    existed. What a running replica prints is not listed, because it is never kept:
    logs/read reads it with `log` {inference_service_replica_id}. Nor are the logs of an
    inference node's machine (its own service, the kernel, the out-of-memory daemon):
    logs/read reads them with `log` {inference_node_id, host_log} and a since.
    """
    statement = select(ConsoleLogStreamRow).where(
        ConsoleLogStreamRow.console_log_source.in_(list(_KIND_OF_SOURCE))
    )
    if list_request.inference_node_id is not None:
        statement = statement.where(
            ConsoleLogStreamRow.inference_node_id == list_request.inference_node_id
        )
    if list_request.inference_service_replica_id is not None:
        statement = statement.where(
            ConsoleLogStreamRow.console_log_source
            == pb.ConsoleLogSource.Name(pb.CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_DEPLOYMENT),
            ConsoleLogStreamRow.operation_reference == list_request.inference_service_replica_id,
        )
    if list_request.kind is not None:
        statement = statement.where(
            ConsoleLogStreamRow.console_log_source.in_(
                [source for source, kind in _KIND_OF_SOURCE.items() if kind == list_request.kind]
            )
        )
    if list_request.since is not None:
        statement = statement.where(ConsoleLogStreamRow.started_at >= list_request.since)
    if list_request.until is not None:
        statement = statement.where(ConsoleLogStreamRow.started_at < list_request.until)
    if list_request.outcome is not None:
        statement = statement.where(
            ConsoleLogStreamRow.outcome == _STORED_OUTCOME[list_request.outcome]
        )
    total = await database_session.scalar(select(func.count()).select_from(statement.subquery()))
    statement = statement.order_by(ConsoleLogStreamRow.started_at.desc()).limit(list_request.limit)
    rows = (await database_session.execute(statement)).scalars().all()
    models = await deployed_models_of_replicas(
        database_session,
        {
            row.operation_reference
            for row in rows
            if _kind_of(row) == "inference-service-replica-deployment"
        },
    )
    listed: list[ListedLog] = []
    for row in rows:
        kind = _kind_of(row)
        if kind is None:
            continue
        model = models.get(row.operation_reference, NO_DEPLOY_RECORD)
        started = row.started_at if row.start_observed else None
        unreadable = _unreadable_reason(row)
        listed.append(
            ListedLog(
                log=LogSelector(console_log_stream_id=uuid.UUID(row.console_log_stream_id)),
                kind=kind,
                title=_title_of(kind, row, started),
                description=_DESCRIPTION_OF_KIND[kind],
                inference_node_id=row.inference_node_id,
                inference_service_replica_id=(
                    row.operation_reference or None
                    if kind == "inference-service-replica-deployment"
                    else None
                ),
                routing_model_id=model.routing_model_id,
                deploy_profile_path=model.deploy_profile_path,
                log_starts_at=started,
                log_ends_at=row.finished_at,
                outcome=row.outcome,
                readable=unreadable is None,
                unreadable_reason=unreadable,
            )
        )
    return ListLogsAnswer(logs=listed, total=total or 0)


@router.post("/read", **shared_with_agents())
async def read_log(
    read_request: ReadLogRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_NODE_LOGS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ReadLogAnswer:
    """Read one log, filtered the way grep, head and tail filter a file: what a running
    replica prints, a kept operation log, or the inference node's own service, kernel or out-of-memory daemon log over a
    time window. Reads only: it changes nothing on the control plane or on an inference
    node, and stores nothing.

    The order is grep's, then head's or tail's: the pattern (with ignore_case and
    invert_match) selects lines, every line without one; head_lines or tail_lines keep
    the first or last N of them; context_lines adds up to N lines around each kept one
    (written `12-text`). "pattern": "error", "tail_lines": 20 is grep error | tail -n 20.
    A replica's output read without a pattern leaves out its answered health and metrics
    checks and counts them (health_check_lines_left_out).
    Without head_lines or tail_lines an answer holds 8 KiB of text, with one of them at
    most 2000 lines and 256 KiB; a longer one is cut,
    truncated is true and truncation_reason says how to read on (after_line_number).
    Secrets were removed on the inference node before a line left it, so a pattern never
    matches a secret.

    `log` names what a running replica prints ({inference_service_replica_id}), read
    from its inference node now: the newest lines, so start with tail_lines or a pattern,
    or the lines between since and until, as far back as the inference node still holds
    them. Or it names a kept operation log ({console_log_stream_id}, from logs/list), read
    whole: its lines carry no time of their own, so since and until do not apply. Or it
    names a log of an inference node's machine ({inference_node_id, host_log}), read from
    the machine now over since and until and never kept: a host_log line starts with
    its time (UTC) and the program that logged it. For a replica's
    output and a host_log, the node answers
    at most the newest 10000 lines and 2 MiB of the window before the pattern is matched;
    when it left older lines out, truncated is true and truncation_reason says to narrow
    the window. Both need the inference node connected (409 otherwise), and the
    node's own refusal (nothing of the replica runs, no permission to read the system journal, no out-of-memory
    daemon installed) is a 409 with its complete reason.
    """
    if read_request.log.inference_service_replica_id is not None:
        return await _read_replica_output(
            read_request, read_request.log.inference_service_replica_id, request, database_session
        )
    if read_request.log.host_log is not None:
        return await _read_host_log(read_request, request, database_session)
    row = await _row_of(database_session, read_request.log)
    unreadable = _unreadable_reason(row)
    started = row.started_at if row.start_observed else None
    finished = row.finished_at
    object_key = row.archive_object_key
    # The transaction ends before the read: object storage may take its time.
    await database_session.rollback()
    if unreadable is not None or object_key is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=unreadable
            or "The log was not kept, and the control plane recorded no reason.",
        )
    object_store = document_object_store_of(request)
    chunks = object_store.open_object(object_key)
    try:
        selection = await _select(_lines_of(chunks), read_request)
    except DocumentObjectKeyNotFound as exc:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                "The log is no longer in object storage: the control plane keeps the "
                "newest 1000 operation logs and removes older ones."
            ),
        ) from exc
    except DocumentObjectStoreError as exc:
        raise HTTPException(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            detail=(
                f"The log could not be read from object storage: {exc} Check object "
                "storage under Configuration, then try again."
            ),
        ) from exc
    finally:
        await _close(chunks)
    return _answer_of(read_request, selection, log_starts_at=started, log_ends_at=finished)


async def _close(chunks: AsyncIterator[bytes]) -> None:
    aclose = getattr(chunks, "aclose", None)
    if aclose is not None:
        await aclose()



async def _read_host_log(
    read_request: ReadLogRequest, request: Request, database_session: AsyncSession
) -> ReadLogAnswer:
    """Read one log of an inference node's machine from the node, then select its lines
    the way every log's are selected."""
    selector = read_request.log
    inference_node_id = selector.inference_node_id
    host_log = selector.host_log
    since = read_request.since
    if inference_node_id is None or host_log is None or since is None:
        # The request model refuses these shapes; a route reached without them is a defect.
        raise RuntimeError("a host_log read reached the route without its node, log or since")
    display_name = await require_inference_node(database_session, inference_node_id)
    # The transaction ends before the read: the node may take its time.
    await database_session.rollback()
    what = f"the read of {_HOST_LOG_WORDS[host_log]}"
    sender, broker = require_command_path(
        request,
        broker_attribute="host_log_read_broker",
        broker_type=HostLogReadBroker,
        what=what,
    )
    try:
        view = await broker.read(
            sender,
            inference_node_id,
            host_log=host_log,
            since=since,
            until=read_request.until,
        )
    except Exception as error:
        logger.warning(
            "Reading the %s log of inference node %s (%s) did not complete (%s): %s",
            host_log,
            display_name,
            inference_node_id,
            type(error).__name__,
            error,
        )
        raise answer_refusal_of(
            error, node=display_name, what=what, expected_codes=EXPECTED_REFUSAL_CODES
        ) from error
    return await _host_log_answer(read_request, view)


async def _read_replica_output(
    read_request: ReadLogRequest,
    inference_service_replica_id: str,
    request: Request,
    database_session: AsyncSession,
) -> ReadLogAnswer:
    """Read what a running replica prints from the inference node it runs on."""
    inference_node_id = await database_session.scalar(
        select(DesiredInferenceServiceReplicaRow.inference_node_id).where(
            DesiredInferenceServiceReplicaRow.inference_service_replica_id
            == inference_service_replica_id
        )
    )
    if inference_node_id is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No replica {inference_service_replica_id} is deployed, so nothing prints "
                "its output. inference-services/list answers the replicas there are; the "
                "deployment log of a removed replica is kept: logs/list answers it for this "
                "inference_service_replica_id."
            ),
        )
    display_name = await require_inference_node(database_session, inference_node_id)
    # The transaction ends before the read: the node may take its time.
    await database_session.rollback()
    what = f"the read of the output of replica {inference_service_replica_id}"
    sender, broker = require_command_path(
        request,
        broker_attribute="host_log_read_broker",
        broker_type=HostLogReadBroker,
        what=what,
    )
    try:
        view = await broker.read_replica_output(
            sender,
            inference_node_id,
            inference_service_replica_id=inference_service_replica_id,
            since=read_request.since,
            until=read_request.until,
        )
    except ReplicaOutputReadUnsupported as unsupported:
        logger.info(
            "Inference node %s (%s) cannot read a replica's output: %s",
            display_name,
            inference_node_id,
            unsupported,
        )
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The output of replica {inference_service_replica_id} was not read.\n"
                f"Cause: inference node {display_name} runs a release that cannot answer "
                "this read yet.\nFix: update the inference node under Servers. Until then, "
                "Live logs on the model's card shows the output, and logs/list has the "
                "deployment log."
            ),
        ) from unsupported
    except Exception as error:
        logger.warning(
            "Reading the output of replica %s on inference node %s (%s) did not complete (%s): %s",
            inference_service_replica_id,
            display_name,
            inference_node_id,
            type(error).__name__,
            error,
        )
        raise answer_refusal_of(
            error, node=display_name, what=what, expected_codes=EXPECTED_REFUSAL_CODES
        ) from error
    return await _host_log_answer(read_request, view)


async def _host_log_answer(read_request: ReadLogRequest, view: HostLogView) -> ReadLogAnswer:
    selection = await _select(_numbered(view.lines), read_request)
    return _answer_of(
        read_request,
        selection,
        log_starts_at=read_request.since,
        log_ends_at=read_request.until or view.observed_at,
        host_log_cropped=view.cropped,
        units=view.units,
    )


_HOST_LOG_WORDS: dict[HostLogName, str] = {
    "inference-node-service": "the inference node's service log",
    "kernel": "the kernel log",
    "oom-daemon": "the out-of-memory daemon's log",
}


