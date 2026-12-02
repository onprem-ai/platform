"""Stage 1: the seed (docs/architecture/error-reports.md, "Capture in two stages").

Bounded, in-memory work plus a few small file writes into this report's scratch directory,
a few milliseconds, running as a background task after the response has gone out. It holds on to what only this process
knows -- the stack trace with its locals, the four rings, the captured request -- because
a minute later the log has rotated, the rings have moved on and the process may be gone.

Two rules govern every line here. The capture must not become a second failure: every
step is inside its own guard, a failure is logged with its complete reason, the capture
carries on with the remaining steps, and nothing raises into the caller. And the failed
request's database session is never reused: it may be in a rolled-back or poisoned state,
so stage 1 opens its own.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import re
import sys
import traceback
import uuid
from collections.abc import Awaitable, Callable
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import TYPE_CHECKING

from google.protobuf.descriptor import FieldDescriptor
from google.protobuf.json_format import MessageToJson
from google.protobuf.message import Message
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import (
    CONTROL_PLANE_PLANE,
    ErrorReportPackageFileView,
    ErrorReportRecord,
    PackageLocation,
    RequestCapture,
    TimelineEntry,
    error_report_to_protobuf,
    coalescing_window_seconds,
    new_error_report_id,
)
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
    render_prometheus_text,
)
from control_plane.error_reports.scratch import (
    create_scratch_directory,
    write_scratch_file,
)
from control_plane.error_reports.store import (
    find_coalescing_candidate,
    increment_occurrence,
    insert_error_report,
    mark_partial,
    pending_control_plane_packages_older_than,
    read_control_plane_package_cap_bytes,
)
from control_plane.models import UserRow
from control_plane.redaction import (
    REDACTED,
    is_secret_key,
    redact_headers,
    redact_text,
    redact_value,
)
from control_plane.log_expectations import log_expected_exception

if TYPE_CHECKING:
    # Type-only, and that is the whole point: ``control_plane.error_reports.__init__``
    # imports this module, and the interpreter loads that before ``__main__`` caps the
    # collector child's address space. A runtime import here would pull `aiobotocore` in
    # ahead of the limit, which is the one thing that limit exists to measure.
    from control_plane.package_store import PackageStore

logger = logging.getLogger("uvicorn.error")

LOCAL_REPR_MAXIMUM_CHARACTERS = 512
STACK_TRACE_MAXIMUM_BYTES = 1 << 20
STACK_TRACE_TRUNCATION_MARKER = "\n[stack trace truncated at 1 MiB]\n"
_TRUNCATION_MARKER_BYTES = len(STACK_TRACE_TRUNCATION_MARKER.encode("utf-8"))
STAGE_ONE = "stage 1"

REPOSITORY_MARKER = "planes/control/backend/"
# Where this package is installed, so a frame is recognised as ours whether the process
# runs from a checkout or from an image that put the backend somewhere else.
_BACKEND_ROOT = f"{Path(__file__).resolve().parents[2]}/"
# The last interpreter library directory in a path, so a standard-library or dependency
# frame is reported as "json/decoder.py", not as a path on the control-plane host.
_LIBRARY_DIRECTORY = re.compile(r".*/(?:lib/python3\.\d+|site-packages|lib-dynload)/")

_database_sessions: async_sessionmaker[AsyncSession] | None = None


def _require_database_sessions() -> async_sessionmaker[AsyncSession]:
    """The session factory, failing loudly when the collector was never
    configured: a clear configuration error, never a NoneType-not-callable
    crash whose real cause the operator would have to guess."""
    if _database_sessions is None:
        raise RuntimeError(
            "the error report collector was never configured with a database "
            "session factory; call configure() during startup"
        )
    return _database_sessions
_log_ring: LogRingHandler | None = None
_metrics_ring: MetricsSampleRing | None = None
_api_access_ring: ApiAccessRing | None = None
_connection_message_ring: ConnectionMessageRing | None = None
_package_store: PackageStore | None = None
_collector_spawner: Callable[[str], Awaitable[None]] | None = None
# Held so a seed task is never garbage collected mid-write, and so a caller that must see
# the result of a capture -- a test, and the lifespan on shutdown -- can wait for it.
_seed_tasks: set[asyncio.Task[None]] = set()
# The asks for stage 2, each holding one error report id and nothing else. Separate from
# the seeds because it is these that are bounded: a seed is milliseconds, a collector is
# up to a minute, so it is the collectors that pile up under a burst of failures.
_collector_spawn_tasks: set[asyncio.Task[None]] = set()
MAXIMUM_QUEUED_COLLECTOR_SPAWNS = 50


#: How long a shutdown waits for in-flight seeds before it goes on without them.
SEED_DRAIN_TIMEOUT_SECONDS = 10.0


async def drain_seed_tasks(
    *, timeout_seconds: float = SEED_DRAIN_TIMEOUT_SECONDS
) -> None:
    """Wait (bounded) for every seed still being written, and for every collector it asked for.

    Only waits: a seed task is guarded from end to end and has already logged anything
    that went wrong, so there is nothing here to swallow. Tests await this before they
    assert, and the lifespan awaits it (bounded) on shutdown so a backend instance does not
    exit with a half-written package.

    In a loop, because a seed asks for its collector as its last act: the task that does
    the asking is created while this is already waiting on the seed that created it.
    """
    running_loop = asyncio.get_running_loop()
    try:
        async with asyncio.timeout(timeout_seconds):
            while True:
                pending = [
                    task
                    for task in (*_seed_tasks, *_collector_spawn_tasks)
                    if not task.done()
                ]
                # A task whose loop is not this one can never be awaited here
                # (its loop is gone): it is dropped with its name rather than
                # gathered into a ValueError that would cost this drain its
                # own pending seeds. Production never sees this -- one loop
                # per process -- but a registry that outlives a loop must
                # still drain the loops that come after it.
                awaitable = [
                    task for task in pending if task.get_loop() is running_loop
                ]
                for task in pending:
                    if task.get_loop() is not running_loop:
                        _seed_tasks.discard(task)
                        _collector_spawn_tasks.discard(task)
                        log_expected_exception(
                            "A seed task of error report collection was left pending on "
                            "an event loop that has ended (%s), so this drain drops it; "
                            "its row already says a collection that did not finish",
                            task.get_name(),
                        )
                if not awaitable:
                    break
                await asyncio.gather(*awaitable, return_exceptions=True)
    except TimeoutError:
        log_expected_exception(
            "Seeds of error reports were still being written after %s seconds, so "
            "shutdown goes on without them; their rows say a collection that did "
            "not finish, and the next start's sweep takes the leftovers",
            timeout_seconds,
        )


def configure_error_reports(
    *,
    database_sessions: async_sessionmaker[AsyncSession] | None = None,
    log_ring: LogRingHandler | None = None,
    metrics_ring: MetricsSampleRing | None = None,
    api_access_ring: ApiAccessRing | None = None,
    connection_message_ring: ConnectionMessageRing | None = None,
    package_store: PackageStore | None = None,
    collector_spawner: Callable[[str], Awaitable[None]] | None = None,
) -> None:
    """Give the writer its process-wide collaborators, as ``configure_socketio`` does.

    Called once from the lifespan; called with no arguments to clear it, which is what a
    test does when it is finished. The package store is this process's one client; the
    collector, being another process, builds its own.
    """
    global _database_sessions, _log_ring, _metrics_ring, _api_access_ring
    global _connection_message_ring, _package_store, _collector_spawner
    _database_sessions = database_sessions
    _log_ring = log_ring
    _metrics_ring = metrics_ring
    _api_access_ring = api_access_ring
    _connection_message_ring = connection_message_ring
    _package_store = package_store
    _collector_spawner = collector_spawner


def configured_database_sessions() -> async_sessionmaker[AsyncSession] | None:
    """The database this process writes error reports to, or None when unconfigured.

    The refusal path audits the refused command in the same database, in its own
    transaction, beside the report it just wrote.
    """
    return _database_sessions


def configured_api_access_ring() -> ApiAccessRing | None:
    """The ring a package will be read from, so the HTTP path writes into that one ring.

    A backend instance has exactly one API access ring: the failed call the exception
    handler records and the successful ones the middleware records must end up in the same
    ordered list, or the package's timeline shows half a story.
    """
    return _api_access_ring


def configured_package_store() -> PackageStore | None:
    """The store this process reads and writes packages through, so nothing reaches into
    globals.

    ``commands.py`` is its caller: ``download-package`` streams a package out of it and
    ``get`` reads the stack trace out of it. ``None`` while a backend instance has not
    built one yet, which the download refuses with a sentence and the detail view reports
    beside the row it can still show.
    """
    return _package_store


def connection_message_ring() -> ConnectionMessageRing | None:
    """The ring the management stream records into, so ``management.py`` never reaches
    into another module's globals to find it.
    """
    return _connection_message_ring


async def guarded_step(
    step_name: str, coroutine: Awaitable[object], *, stage: str
) -> object | None:
    """Await one step of a capture; on failure log the complete reason and return ``None``.

    Stage 1 and the collector are both "do this, and if it cannot be done say exactly why
    and carry on with the rest", and repeating that shape by hand is how one of the
    branches eventually swallows something. Nothing is swallowed here: the reason is
    logged in full before ``None`` is returned, and the caller decides what a missing step
    means for the package. ``stage`` names which of the two is speaking, because the two
    run minutes apart and their lines sit next to each other in one log.
    """
    try:
        return await coroutine
    except asyncio.CancelledError:
        raise
    except Exception as exc:
        logger.exception(
            "Error report %s could not %s (%s): %s; the capture continues with the "
            "remaining steps",
            stage,
            step_name,
            type(exc).__name__,
            exc,
        )
        return None


def _capped_by_bytes(text: str) -> str:
    """``text`` cut to at most ``STACK_TRACE_MAXIMUM_BYTES``, marker included.

    The cut is taken on the encoded bytes and leaves room for the marker, so the file an
    operator downloads is at most 1 MiB and says so where it stops.
    """
    encoded = text.encode("utf-8")
    if len(encoded) <= STACK_TRACE_MAXIMUM_BYTES:
        return text
    kept = encoded[: STACK_TRACE_MAXIMUM_BYTES - _TRUNCATION_MARKER_BYTES]
    return kept.decode("utf-8", errors="ignore") + STACK_TRACE_TRUNCATION_MARKER


def render_stack_frames(exception: BaseException | None) -> str:
    """The frames without locals, for the 500 body (error-reports.md, "Operator surfaces")."""
    if exception is None:
        return ""
    return _capped_by_bytes(
        redact_text(
            "".join(
                traceback.format_exception(
                    type(exception), exception, exception.__traceback__, chain=True
                )
            )
        )
    )


async def _username_of(authenticated_user_id: str | None) -> str | None:
    """The name behind the session's user id (ruling 3).

    The session cookie carries only the id, and it is not this package's business to
    change what goes into it. Stage 1 has its own database session, so it resolves the
    name here -- in the background task, never on the response path; when the lookup fails
    the id itself is stored, an id an operator can still be traced from, and the reason is
    logged rather than lost.
    """
    if not authenticated_user_id or _database_sessions is None:
        return authenticated_user_id or None
    try:
        async with _require_database_sessions()() as database_session:
            row = await database_session.get(UserRow, uuid.UUID(authenticated_user_id))
        if row is not None:
            return row.username
        logger.warning(
            "Error report: no user row for the signed-in user id %s; storing the id",
            authenticated_user_id,
        )
    except Exception as exc:
        log_expected_exception(
            "Could not resolve the name of the signed-in user id %s for an error report "
            "(%s): %s; storing the id",
            authenticated_user_id,
            type(exc).__name__,
            exc,
        )
    return authenticated_user_id


# Protobuf fields whose value is a secret although their name carries no secret word:
# the contract marks them SECRET. A message's ``repr`` prints every field in clear, so a
# frame holding a desired state would otherwise put an env file's bytes in the report.
SECRET_PROTOBUF_FIELD_NAMES = frozenset({"env_file_bytes"})


def _is_secret_protobuf_field(field: FieldDescriptor) -> bool:
    return field.name in SECRET_PROTOBUF_FIELD_NAMES or is_secret_key(field.name)


def _redact_protobuf_message_in_place(message: Message) -> None:
    """Replace every secret field of ``message`` and its nested messages with a marker."""
    for field, field_value in message.ListFields():
        if _is_secret_protobuf_field(field):
            if field.type == FieldDescriptor.TYPE_BYTES:
                setattr(message, field.name, REDACTED.encode())
            elif field.type == FieldDescriptor.TYPE_STRING:
                setattr(message, field.name, REDACTED)
            else:
                message.ClearField(field.name)
        elif field.message_type is not None:
            nested_type = field.message_type
            if field.is_repeated and nested_type.GetOptions().map_entry:
                if nested_type.fields_by_name["value"].type == FieldDescriptor.TYPE_MESSAGE:
                    for nested_message in field_value.values():
                        _redact_protobuf_message_in_place(nested_message)
            elif field.is_repeated:
                for nested_message in field_value:
                    _redact_protobuf_message_in_place(nested_message)
            else:
                _redact_protobuf_message_in_place(field_value)


def _redacted_protobuf_copy(message: Message) -> Message:
    redacted_message = type(message)()
    redacted_message.CopyFrom(message)
    _redact_protobuf_message_in_place(redacted_message)
    return redacted_message


def _repr_of_local(value: object) -> str:
    """One local's ``repr``, in its own guard and capped.

    A value whose ``repr`` raises costs that value and nothing else; the reason is kept,
    because a broken ``__repr__`` in our own code is itself worth seeing. The cap counts
    characters of the value, so a long string is cut before it is quoted rather than
    after: Python's punctuation does not eat one of the 512 characters an operator reads.
    """
    try:
        if isinstance(value, str) and len(value) > LOCAL_REPR_MAXIMUM_CHARACTERS:
            return (
                f"{value[:LOCAL_REPR_MAXIMUM_CHARACTERS]!r}"
                f" ... [truncated, {len(value)} characters]"
            )
        if isinstance(value, Message):
            value = _redacted_protobuf_copy(value)
        rendered = repr(value)
    except BaseException as exc:  # a __repr__ may raise anything at all
        return f"<repr failed: {type(exc).__name__}: {exc}>"
    if len(rendered) > LOCAL_REPR_MAXIMUM_CHARACTERS:
        return (
            rendered[:LOCAL_REPR_MAXIMUM_CHARACTERS]
            + f" ... [truncated, {len(rendered)} characters]"
        )
    return rendered


def _exception_line(exception: BaseException) -> str:
    """``Type: message``, with the rendering of the message in its own guard.

    This is the one line of the trace an operator must always get, so a ``__str__`` that
    raises costs the message and says why, never the line.
    """
    class_name = type(exception).__name__
    try:
        return f"{class_name}: {exception}\n"
    except BaseException as exc:  # a __str__ may raise anything at all
        return (
            f"{class_name}: <message could not be rendered "
            f"({type(exc).__name__}): {exc}>\n"
        )


def _rendered_local(name: str, value: object) -> str:
    """One local as the trace shows it.

    A local whose *name* names a secret is replaced whatever its value is: a password is
    a short opaque string that no free-text rule can recognise, and the name is the only
    thing there is to go on (error-reports.md, "Redaction and access"). The name itself is kept, because "this
    frame held a password" is information an operator needs.
    """
    if is_secret_key(name):
        return REDACTED
    return _repr_of_local(value)


def _append_within_budget(lines: list[str], line: str, budget_bytes: int) -> int:
    """Append one line and return what is left of the byte budget."""
    lines.append(line)
    return budget_bytes - len(line.encode("utf-8"))


def _append_frames_with_locals(
    exception: BaseException,
    lines: list[str],
    budget_bytes: int,
    chained_causes_left: int,
) -> int:
    """Append one exception's frames; returns the budget left, negative when it ran out.

    The exception and its message come first, before any frame: it is the one line that
    says what failed, and a trace that runs into the 1 MiB cap must not be the one that
    loses it.

    The budget is spent as the lines are built, not after: a failure deep in a recursive
    call with a large local in every frame would otherwise materialize tens of megabytes
    in memory and hand all of it to the redactor's regular expressions, which is the
    second failure this module exists to avoid.
    """
    budget_bytes = _append_within_budget(lines, _exception_line(exception), budget_bytes)
    frame = exception.__traceback__
    while frame is not None and budget_bytes > 0:
        code = frame.tb_frame.f_code
        budget_bytes = _append_within_budget(
            lines,
            f'  File "{code.co_filename}", line {frame.tb_lineno}, in {code.co_name}\n',
            budget_bytes,
        )
        for name, value in list(frame.tb_frame.f_locals.items()):
            if budget_bytes <= 0:
                break
            budget_bytes = _append_within_budget(
                lines, f"    {name} = {_rendered_local(name, value)}\n", budget_bytes
            )
        frame = frame.tb_next
    if budget_bytes <= 0:
        return budget_bytes
    cause = exception.__cause__ or exception.__context__
    if cause is not None and chained_causes_left > 0 and budget_bytes > 0:
        budget_bytes = _append_within_budget(
            lines, "\nThe above exception was caused by:\n", budget_bytes
        )
        if budget_bytes > 0:
            budget_bytes = _append_frames_with_locals(
                cause, lines, budget_bytes, chained_causes_left - 1
            )
    return budget_bytes


def render_stack_frames_with_locals(
    exception: BaseException | None, *, chained_causes_left: int = 5
) -> str:
    """The frames with every local expanded, guarded, capped and redacted (error-reports.md, "Capture in two stages").

    The traceback is walked here rather than handed to
    ``traceback.TracebackException(capture_locals=True)``, because that constructor calls
    ``repr`` on every local itself and one broken ``__repr__`` would take the whole trace
    down -- exactly what the rule "each ``repr`` inside its own guard" forbids.
    Chained causes are followed at most five deep so a cycle of causes cannot spin.
    """
    if exception is None or chained_causes_left < 0:
        return ""
    lines: list[str] = []
    budget_bytes = _append_frames_with_locals(
        exception,
        lines,
        STACK_TRACE_MAXIMUM_BYTES - _TRUNCATION_MARKER_BYTES,
        chained_causes_left,
    )
    trace = redact_text("".join(lines))
    if budget_bytes <= 0:
        return _capped_by_bytes(trace + STACK_TRACE_TRUNCATION_MARKER)
    # Redaction can lengthen a line ("Bearer x" becomes "Bearer [REDACTED]"), so the cap
    # is checked once more on what is actually written.
    return _capped_by_bytes(trace)


def _is_our_code(file_name: str) -> bool:
    return REPOSITORY_MARKER in file_name or file_name.startswith(_BACKEND_ROOT)


def _readable_source_path(file_name: str) -> str:
    """A path an operator can look up, never an absolute path on the host."""
    if REPOSITORY_MARKER in file_name:
        return file_name.split(REPOSITORY_MARKER)[-1]
    if file_name.startswith(_BACKEND_ROOT):
        return file_name[len(_BACKEND_ROOT) :]
    library_directory = _LIBRARY_DIRECTORY.match(file_name)
    if library_directory is not None:
        return file_name[library_directory.end() :]
    return Path(file_name).name


def _innermost_frame(exception: BaseException | None) -> tuple[str, str, int]:
    """The innermost frame in our own code: file (repository-relative), function, line.

    "Our own code" is the frame an operator can act on. A failure raised inside
    ``json.loads`` or inside SQLAlchemy names the call in this repository that made it,
    not the library frame that noticed -- otherwise every one of those failures coalesces
    into the same library line and the report says nothing. Only when no frame is ours at
    all does the innermost frame stand in, and then without a host path.
    """
    if exception is None or exception.__traceback__ is None:
        return "", "", 0
    our_frame = None
    innermost_frame = None
    frame = exception.__traceback__
    while frame is not None:
        innermost_frame = frame
        if _is_our_code(frame.tb_frame.f_code.co_filename):
            our_frame = frame
        frame = frame.tb_next
    chosen = our_frame or innermost_frame
    if chosen is None:
        return "", "", 0
    code = chosen.tb_frame.f_code
    return _readable_source_path(code.co_filename), code.co_name, chosen.tb_lineno


def _ring_timeline(now: datetime) -> list[TimelineEntry]:
    """The ring-sourced part of ``timeline.json``; stage 2 merges the database part in."""
    entries: list[TimelineEntry] = []
    if _api_access_ring is not None:
        entries.extend(
            TimelineEntry(
                occurred_at=entry.occurred_at,
                source="api",
                summary=redact_text(
                    f"{entry.method} {entry.route_template} -> {entry.status_code} "
                    f"in {entry.duration_milliseconds:.1f} ms"
                    + (f" for user {entry.user_id}" if entry.user_id else "")
                ),
            )
            for entry in _api_access_ring.snapshot(now=now)
        )
    if _connection_message_ring is not None:
        entries.extend(
            TimelineEntry(
                occurred_at=entry.occurred_at,
                source="inference-node-connection",
                summary=redact_text(
                    f"{entry.direction} {entry.payload_type} ({entry.byte_size} bytes) "
                    f"for inference node {entry.inference_node_id}"
                ),
            )
            for entry in _connection_message_ring.snapshot(now=now)
        )
    return sorted(entries, key=lambda entry: entry.occurred_at)


def _redacted_request_capture(request_capture: RequestCapture) -> RequestCapture:
    """The captured request with nothing secret left in it (error-reports.md, "The package" and "Redaction and access").

    Task 9's middleware already redacts what it captures, but this file is written from
    whatever a caller hands over, so the redactor runs again here rather than trusting it.
    A JSON body is redacted structurally -- a ``"password": "hunter2"`` is a secret whose
    value is far too short for the free-text rules to recognise on its own -- and a body
    the structural walk cannot handle (it is not JSON, or it is nested deeper than the
    interpreter will recurse) goes through the text rules instead of being lost.
    """
    body = request_capture.body
    if body is not None:
        try:
            body = json.dumps(redact_value(json.loads(body)))
        except Exception as exc:
            logger.warning(
                "An error report kept a captured request body as redacted text: it could "
                "not be walked as JSON (%s): %s",
                type(exc).__name__,
                exc,
            )
            body = redact_text(request_capture.body) if request_capture.body is not None else None
    return request_capture.model_copy(
        update={
            "path": redact_text(request_capture.path),
            "path_template": redact_text(request_capture.path_template),
            "query": {
                key: str(value)
                for key, value in redact_value(dict(request_capture.query)).items()
            },
            "headers": redact_headers(request_capture.headers),
            "body": body,
        }
    )


def _write_package_file(directory: Path, name: str, render: Callable[[], str]) -> int:
    """Render one file, write it, and return its size in bytes; all off the
    event loop -- the render is the unbounded half (a frame can hold
    arbitrarily much), so it is called here, in the thread, never on the loop."""
    return write_scratch_file(directory / name, render())


async def _render_and_write(directory: Path, name: str, render: Callable[[], str]) -> int:
    """Render one package file and write it, both off the event loop.

    The render itself -- the repr of every local, the redaction pass -- is the
    unbounded half (a frame can hold arbitrarily much), so the callable travels
    into the thread and is called there; rendering it on the loop and passing
    the string kept the loop busy exactly when a failure was being handled.
    """
    return await asyncio.to_thread(_write_package_file, directory, name, render)


async def record_error_report(
    *,
    domain: str,
    operation: str,
    error: ErrorDetailView,
    exception: BaseException | None,
    involved_object_ids: dict[str, str],
    request_capture: RequestCapture | None,
    authenticated_user_id: str | None,
    client_ip: str | None,
    coalesce_across_starts: bool = False,
) -> str:
    """Record one unexpected control-plane failure; returns the error report id at once.

    The id is minted here so the caller can put it in its response before anything is
    written. A failure whose coalescing key matches a report from the last sixty seconds
    gets that report's id instead, and writes neither a row nor a package (error-reports.md, "Coalescing").
    A report a start writes for a problem an earlier start already reported -- the
    unusable files of trusted-certificate-authorities/ (issue #350, decision E7) --
    passes ``coalesce_across_starts`` and matches however old the earlier report's
    last occurrence is, so the same problem keeps one report across starts instead of
    one per start. Everything else -- including resolving the signed-in user's name --
    happens in a background task, so the response path pays for one indexed lookup and
    nothing more.

    This function never raises. A capture that fails is logged with its complete reason;
    the original failure is what the operator must see.
    """
    error_report_id = new_error_report_id()
    try:
        if _database_sessions is None:
            log_expected_exception(
                "Error report %s could not be written: error reports are not configured "
                "in this process; the failure above is only in this log",
                error_report_id,
            )
            return error_report_id
        occurred_at = datetime.now(UTC)
        source_file, source_function, source_line = _innermost_frame(exception)
        record = ErrorReportRecord(
            error_report_id=error_report_id,
            occurred_at=occurred_at,
            last_occurred_at=occurred_at,
            plane=CONTROL_PLANE_PLANE,
            domain=domain,
            operation=operation,
            error=error,
            exception_class_name=(
                f"{type(exception).__module__}.{type(exception).__qualname__}"
                if exception is not None
                else ""
            ),
            source_file=source_file,
            source_function=source_function,
            source_line=source_line,
            involved_object_ids=dict(involved_object_ids),
            client_ip=client_ip,
            package_location=PackageLocation.CONTROL_PLANE,
        )
        coalesced_id = await _coalescing_candidate(
            record, coalesce_across_starts=coalesce_across_starts
        )
        if coalesced_id is not None:
            # One SELECT on the response path and nothing else; counting the repeat is a
            # write, and a write is not something the operator waits for.
            repeat_task = asyncio.create_task(
                _count_the_repeat(coalesced_id, record.occurred_at),
                name=f"error-report-repeat-{coalesced_id}",
            )
            _seed_tasks.add(repeat_task)
            repeat_task.add_done_callback(_seed_tasks.discard)
            return coalesced_id
        task = asyncio.create_task(
            _write_seed(record, exception, request_capture, authenticated_user_id),
            name=f"error-report-seed-{error_report_id}",
        )
        _seed_tasks.add(task)
        task.add_done_callback(_seed_tasks.discard)
    except Exception as exc:
        logger.exception(
            "Error report %s could not be started (%s): %s; the original failure is "
            "unaffected",
            error_report_id,
            type(exc).__name__,
            exc,
        )
    return error_report_id


async def store_submitted_error_report(
    record: ErrorReportRecord, files: list[tuple[str, str, str]]
) -> None:
    """Store a report another component wrote (the API gateway's), with its files.

    The same two stages as a report of this plane: the files land in the report's
    scratch directory, the row is inserted, and the collector stores the package in
    object storage and adds this plane's own view of the moment. ``files`` is
    ``(name, description, text)``, each text redacted here before it touches the disk.
    The caller has checked the names, counts and sizes, and committed nothing.
    Raises with the complete reason when the row cannot be stored, so the caller's
    retry tries again.
    """
    scratch_directory = await _scratch_directory_for(record)
    if scratch_directory is not None:
        package_files: list[ErrorReportPackageFileView] = []
        for name, description, text in files:
            redacted_text = redact_text(text)
            byte_size = await guarded_step(
                f"write {name} for error report {record.error_report_id}",
                _render_and_write(scratch_directory, name, lambda text=redacted_text: text),
                stage=STAGE_ONE,
            )
            if isinstance(byte_size, int):
                package_files.append(
                    ErrorReportPackageFileView(path=name, byte_size=byte_size, description=description)
                )
        record = record.model_copy(
            update={
                "package_files": package_files,
                "package_size_bytes": sum(package_file.byte_size for package_file in package_files),
            }
        )
        await guarded_step(
            f"write manifest.json for error report {record.error_report_id}",
            _render_and_write(
                scratch_directory,
                "manifest.json",
                lambda: MessageToJson(error_report_to_protobuf(record.redacted())),
            ),
            stage=STAGE_ONE,
        )
    async with _require_database_sessions()() as database_session:
        await insert_error_report(database_session, record)
        await database_session.commit()
    if _collector_spawner is None:
        logger.warning(
            "Error report %s stays PENDING: no error report collector is configured in "
            "this process, so stage 2 never runs",
            record.error_report_id,
        )
        return
    await _ask_for_stage_two(record.error_report_id)


async def _coalescing_candidate(
    record: ErrorReportRecord, *, coalesce_across_starts: bool = False
) -> str | None:
    """The id of the report this failure joins, or ``None`` when it needs its own.

    One indexed lookup before the response, because the response must
    carry the existing id when a failure coalesces. A lookup and nothing more: the
    operator is waiting for the 500, and what the repeat costs the row is written after
    they have it.

    The window is the error code's (``coalescing_window_seconds``): sixty seconds for a
    failure, an hour for a refused request or command, whose repeats a polling client
    sends about once a minute (issue #474).

    ``coalesce_across_starts`` lifts the window (issue #350, decision E7): the report
    this failure joins may come from an earlier start, minutes or days back, so a problem
    a start reports at every start keeps one report. An evicted report is never joined,
    whatever the window.
    """
    try:
        async with _require_database_sessions()() as database_session:
            return await find_coalescing_candidate(
                database_session,
                record.coalescing_key,
                since=record.occurred_at,
                within=(
                    None
                    if coalesce_across_starts
                    else timedelta(seconds=coalescing_window_seconds(record.error.code))
                ),
            )
    except Exception as exc:
        log_expected_exception(
            "Could not check whether error report %s repeats an earlier one (%s): %s; "
            "writing it as a new report",
            record.error_report_id,
            type(exc).__name__,
            exc,
        )
        return None


async def _count_the_repeat(error_report_id: str, occurred_at: datetime) -> None:
    """Move an existing report's occurrence count and last occurrence, off the response."""
    try:
        async with _require_database_sessions()() as database_session:
            await increment_occurrence(
                database_session, error_report_id, occurred_at=occurred_at
            )
            await database_session.commit()
    except Exception as exc:
        log_expected_exception(
            "Error report %s repeated at %s, and the repeat could not be counted on its "
            "row (%s): %s; the operator sees one occurrence fewer than there were",
            error_report_id,
            occurred_at.isoformat(),
            type(exc).__name__,
            exc,
        )


def _seed_file_renderers(
    exception: BaseException | None,
    request_capture: RequestCapture | None,
    now: datetime,
) -> list[tuple[str, str, Callable[[], str]]]:
    """Name, operator-facing description and renderer for each file the seed owns.

    The renderers are not called here: each one runs inside its own guard, so a renderer
    that fails costs its own file and the rest of the package is still written.

    A report with no exception behind it -- a refused operator command -- gets no
    ``stack_trace.txt`` at all rather than an empty one the manifest would then list as
    if frames had been captured and lost.
    """
    renderers: list[tuple[str, str, Callable[[], str]]] = []
    if exception is not None:
        renderers.append(
            (
                "stack_trace.txt",
                "The stack trace of the failure, with the local variables of every frame.",
                lambda: render_stack_frames_with_locals(exception),
            )
        )
    renderers.extend([
        (
            "log_tail.txt",
            "The last fifteen minutes of this control-plane backend instance's log.",
            lambda: (
                "\n".join(line.text for line in _log_ring.snapshot(now=now))
                if _log_ring is not None
                else "[no log ring is installed in this process]"
            ),
        ),
        (
            "metrics_history.prom",
            "Fifteen minutes of control-plane measurements, in Prometheus text format.",
            lambda: (
                render_prometheus_text(_metrics_ring.snapshot(now=now))
                if _metrics_ring is not None
                else "# no metrics samples were taken before this failure\n"
            ),
        ),
        (
            "timeline.json",
            "What the control plane did in the fifteen minutes before the failure.",
            lambda: json.dumps(
                [entry.model_dump(mode="json") for entry in _ring_timeline(now)], indent=2
            ),
        ),
        (
            "request.json",
            "The API request the failure was raised in, with secrets redacted.",
            lambda: json.dumps(
                _redacted_request_capture(request_capture).model_dump(mode="json")
                if request_capture is not None
                else {},
                indent=2,
            ),
        ),
    ])
    return renderers


async def _write_seed(
    record: ErrorReportRecord,
    exception: BaseException | None,
    request_capture: RequestCapture | None,
    authenticated_user_id: str | None,
) -> None:
    """Everything stage 1 owns, each step guarded; never raises.

    The manifest is written last and lists the files that are actually in the scratch
    directory, so a package whose collector never runs still describes itself truthfully.
    The bytes stay there until stage 2 stores them: this stage is milliseconds on the
    request path, and a store that is slow or unreachable belongs in the process whose
    delay costs nothing (error-reports.md, "Storage on the control plane").
    """
    now = datetime.now(UTC)
    record = record.model_copy(
        update={"username": await _username_of(authenticated_user_id)}
    )
    scratch_directory = await _scratch_directory_for(record)
    if scratch_directory is not None:
        package_files = await _write_package(
            scratch_directory, record, exception, request_capture, now
        )
        record = record.model_copy(
            update={
                "package_files": package_files,
                # The manifest does not count itself; the collector recomputes the total
                # over the whole directory when it marks the package AVAILABLE.
                "package_size_bytes": sum(
                    package_file.byte_size for package_file in package_files
                ),
            }
        )
        await guarded_step(
            f"write manifest.json for error report {record.error_report_id}",
            _render_and_write(
                scratch_directory,
                "manifest.json",
                lambda: MessageToJson(error_report_to_protobuf(record.redacted())),
            ),
            stage=STAGE_ONE,
        )

    try:
        async with _require_database_sessions()() as database_session:
            await insert_error_report(database_session, record)
            await database_session.commit()
    except Exception as exc:
        logger.exception(
            "Error report %s could not be stored (%s): %s; its scratch directory is %s",
            record.error_report_id,
            type(exc).__name__,
            exc,
            scratch_directory,
        )
        return

    if _collector_spawner is None:
        logger.warning(
            "Error report %s stays PENDING: no error report collector is configured in "
            "this process, so stage 2 never runs",
            record.error_report_id,
        )
        return
    await _ask_for_stage_two(record.error_report_id)


DROPPED_COLLECTOR_SPAWN_REASON = (
    "More than {maximum} error report collectors were already waiting to start when this "
    "failure was captured, so the collector never ran for it. What was captured at the "
    "moment of the failure is in the package; what the collector adds is not."
)


async def _ask_for_stage_two(error_report_id: str) -> None:
    """Start the collector in a task that holds one string, and bound how many wait.

    Stage 1 is holding the failure with its traceback -- every frame, every local -- and
    up to a mebibyte of captured request body. Awaiting the collector from here would
    keep all of that alive while the child waits for a slot and then runs, for every
    failure in flight, which is how a burst of failures becomes a memory problem on top
    of whatever caused the burst. So this is the last thing stage 1 does, and what
    outlives it is an id.
    """
    queued = len([task for task in _collector_spawn_tasks if not task.done()])
    if queued >= MAXIMUM_QUEUED_COLLECTOR_SPAWNS:
        reason = DROPPED_COLLECTOR_SPAWN_REASON.format(
            maximum=MAXIMUM_QUEUED_COLLECTOR_SPAWNS
        )
        log_expected_exception("Error report %s is only partially collected: %s", error_report_id, reason)
        await guarded_step(
            f"record that the collector for error report {error_report_id} was not started",
            _mark_partial_in_its_own_session(error_report_id, reason),
            stage=STAGE_ONE,
        )
        return
    task = asyncio.create_task(
        _spawn_collector_for(error_report_id),
        name=f"error-report-collector-spawn-{error_report_id}",
    )
    _collector_spawn_tasks.add(task)
    task.add_done_callback(_collector_spawn_tasks.discard)


async def _mark_partial_in_its_own_session(error_report_id: str, reason: str) -> None:
    async with _require_database_sessions()() as database_session:
        await mark_partial(database_session, error_report_id, reason=reason)
        await database_session.commit()


async def _spawn_collector_for(error_report_id: str) -> None:
    """The whole of the task above: one guarded call, holding one id."""
    spawner = _collector_spawner
    if spawner is None:
        logger.warning(
            "Error report %s stays PENDING: the error report collector was taken out of "
            "this process before stage 2 could be started",
            error_report_id,
        )
        return
    await guarded_step(
        f"spawn the collector for error report {error_report_id}",
        spawner(error_report_id),
        stage=STAGE_ONE,
    )


async def _scratch_directory_for(record: ErrorReportRecord) -> Path | None:
    """The scratch directory this package is written into, created; ``None`` when it
    cannot be.

    Its own step: when the directory cannot be created every file write below would fail
    for the same reason and log it five times over, and the row is still worth writing.
    """
    created = await guarded_step(
        f"create the scratch directory for error report {record.error_report_id}",
        create_scratch_directory(record.error_report_id),
        stage=STAGE_ONE,
    )
    return created if isinstance(created, Path) else None


async def _write_package(
    scratch_directory: Path,
    record: ErrorReportRecord,
    exception: BaseException | None,
    request_capture: RequestCapture | None,
    now: datetime,
) -> list[ErrorReportPackageFileView]:
    """Render and write each seed file in its own guard; return the ones that landed."""
    package_files: list[ErrorReportPackageFileView] = []
    for name, description, render in _seed_file_renderers(exception, request_capture, now):
        byte_size = await guarded_step(
            f"write {name} for error report {record.error_report_id}",
            _render_and_write(scratch_directory, name, render),
            stage=STAGE_ONE,
        )
        if isinstance(byte_size, int):
            package_files.append(
                ErrorReportPackageFileView(
                    path=name, byte_size=byte_size, description=description
                )
            )
    return package_files



COLLECTOR_TIMEOUT_SECONDS = 60.0
COLLECTOR_CONCURRENCY = 2
COLLECTOR_STDERR_MAXIMUM_BYTES = 4096
COLLECTOR_OUTPUT_CHUNK_BYTES = 1 << 16
# How long the parent waits for the child's pipes to reach end of file once the child is
# gone. A grandchild holding a pipe open must not hold this task open with it.
COLLECTOR_OUTPUT_DRAIN_SECONDS = 5.0
# The child is started with this as its working directory, so ``-m control_plane.…``
# resolves whether this backend instance was started from a checkout or from an image.
_BACKEND_DIRECTORY = Path(__file__).resolve().parents[2]

_collector_semaphore: asyncio.Semaphore | None = None
_collector_semaphore_loop: asyncio.AbstractEventLoop | None = None


def _semaphore() -> asyncio.Semaphore:
    """The two collector slots this process has.

    One backend instance runs one event loop, so one semaphore is the whole story there.
    It is rebuilt when the running loop is not the one it was made for, because an
    ``asyncio.Semaphore`` binds to a loop the first time a caller waits on it and refuses
    every other loop afterwards -- which is what a second test in the same process is.
    """
    global _collector_semaphore, _collector_semaphore_loop
    running_loop = asyncio.get_running_loop()
    if _collector_semaphore is None or _collector_semaphore_loop is not running_loop:
        _collector_semaphore = asyncio.Semaphore(COLLECTOR_CONCURRENCY)
        _collector_semaphore_loop = running_loop
    return _collector_semaphore


async def _keep_last_bytes(
    stream: asyncio.StreamReader | None, tail: bytearray, maximum_bytes: int
) -> None:
    """Drain one of the child's pipes, keeping only its last ``maximum_bytes``.

    Draining while the child runs is what keeps a chatty child from filling its pipe and
    blocking on a write forever, and keeping only the tail is what keeps a child that
    writes a gigabyte from growing this process by a gigabyte. The buffer belongs to the
    caller, so whatever was read is still readable if this task has to be cancelled.
    """
    if stream is None:
        return
    while True:
        chunk = await stream.read(COLLECTOR_OUTPUT_CHUNK_BYTES)
        if not chunk:
            return
        tail.extend(chunk)
        if len(tail) > maximum_bytes:
            del tail[: len(tail) - maximum_bytes]


async def _drain(readers: list[asyncio.Task[None]], error_report_id: str) -> str | None:
    """Wait for both pipes to end; returns the reason the output is incomplete, or ``None``.

    Two ways it can be incomplete, and neither may cost the outcome of the child: a
    grandchild still holding a pipe open past the drain deadline, and a failure reading
    the pipe at all. The second used to leave this whole call raising, which left the row
    PENDING with the child's outcome nowhere -- the failure this module exists to avoid.
    """
    try:
        await asyncio.wait_for(
            asyncio.gather(*readers), timeout=COLLECTOR_OUTPUT_DRAIN_SECONDS
        )
    except TimeoutError:
        logger.warning(
            "The output of the error report collector for %s did not end within %.0f "
            "seconds of the child exiting; something still holds its pipes open, so only "
            "what was read so far is kept",
            error_report_id,
            COLLECTOR_OUTPUT_DRAIN_SECONDS,
        )
        for reader in readers:
            reader.cancel()
        return None
    except Exception as exc:
        log_expected_exception(
            "The output of the error report collector for %s could not be read (%s): %s; "
            "only what was read before that is kept",
            error_report_id,
            type(exc).__name__,
            exc,
        )
        for reader in readers:
            reader.cancel()
        return (
            f"its output could not be read to the end ({type(exc).__name__}): {exc}"
        )
    return None


def _last_words(standard_error: bytearray, standard_output: bytearray) -> str:
    """What the child said before it stopped, decoded and bounded."""
    said_on_error = standard_error.decode("utf-8", errors="replace").strip()
    if said_on_error:
        return said_on_error
    said_on_output = standard_output.decode("utf-8", errors="replace").strip()
    if said_on_output:
        return f"it wrote nothing to stderr; its last words on stdout were: {said_on_output}"
    return "it wrote nothing to stderr"


async def spawn_collector(
    error_report_id: str,
    *,
    database_sessions: async_sessionmaker[AsyncSession],
    timeout_seconds: float = COLLECTOR_TIMEOUT_SECONDS,
) -> None:
    """Run stage 2 for one report in a separate process, and never let it hurt this one.

    At most two children at a time; killed after sixty seconds; both its pipes drained
    while it runs and kept to their last 4 kB. A child that fails, times out or is killed
    leaves the row PARTIAL with its exit status and its last words, and whatever it had
    already stored stays downloadable -- which is the seed, because storing that is the
    first thing it does (error-reports.md, "Capture in two stages"). The child caps its own address space at 512 MiB
    as its first act, so no ``preexec_fn`` runs between fork and exec in this process.

    The sessionmaker is a parameter, not module state: this function writes the PARTIAL
    row itself, and the test that drives a real child must be able to hand it the same
    SQLite database the child was pointed at.
    """
    async with _semaphore():
        reason: str | None = None
        try:
            child = await asyncio.create_subprocess_exec(
                sys.executable,
                "-m",
                "control_plane.error_reports",
                "collect",
                error_report_id,
                stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.PIPE,
                env=os.environ.copy(),
                cwd=_BACKEND_DIRECTORY,
            )
        except OSError as exc:
            reason = (
                f"The error report collector could not be started ({type(exc).__name__}): {exc}"
            )
        else:
            standard_output = bytearray()
            standard_error = bytearray()
            readers = [
                asyncio.create_task(
                    _keep_last_bytes(
                        child.stdout, standard_output, COLLECTOR_STDERR_MAXIMUM_BYTES
                    ),
                    name=f"error-report-collector-stdout-{error_report_id}",
                ),
                asyncio.create_task(
                    _keep_last_bytes(
                        child.stderr, standard_error, COLLECTOR_STDERR_MAXIMUM_BYTES
                    ),
                    name=f"error-report-collector-stderr-{error_report_id}",
                ),
            ]
            try:
                killed = False
                drain_reason: str | None = None
                try:
                    await asyncio.wait_for(child.wait(), timeout=timeout_seconds)
                except TimeoutError:
                    killed = True
                    try:
                        child.kill()
                    except ProcessLookupError:
                        logger.warning(
                            "The error report collector for %s ended by itself between "
                            "its deadline and the kill signal",
                            error_report_id,
                        )
                    await child.wait()
                    if child.returncode == 0:
                        # It finished in the moment between the deadline and the signal,
                        # which means it marked the row available itself. Calling that
                        # partial would undo work that was actually done.
                        killed = False
                        logger.info(
                            "The error report collector for %s finished successfully "
                            "between its deadline and the kill signal; its package is "
                            "complete",
                            error_report_id,
                        )
                drain_reason = await _drain(readers, error_report_id)
            finally:
                for reader in readers:
                    reader.cancel()
            last_words = _last_words(standard_error, standard_output)
            if drain_reason is not None:
                last_words = f"{last_words} ({drain_reason})"
            if killed:
                reason = (
                    f"The error report collector was killed after {timeout_seconds:g} "
                    f"seconds without finishing (exit status {child.returncode}): "
                    f"{last_words}"
                )
            elif child.returncode != 0:
                reason = (
                    f"The error report collector ended with exit status "
                    f"{child.returncode}: {last_words}"
                )
        if reason is None:
            return
        log_expected_exception("Error report %s is only partially collected: %s", error_report_id, reason)
        try:
            async with database_sessions() as database_session:
                await mark_partial(database_session, error_report_id, reason=reason)
                await database_session.commit()
        except Exception as exc:
            logger.exception(
                "Error report %s could not be marked partial (%s): %s; its reason is only "
                "in this log: %s",
                error_report_id,
                type(exc).__name__,
                exc,
                reason,
            )
        # The child never reached its own sweep, and the package files it did store are
        # still bytes in object storage counted against this plane's cap. Without this, a
        # plane whose collectors all fail grows past that cap for ever.
        await evict_error_report_packages_over_cap(
            database_sessions,
            package_store=_package_store,
            occasion=f"after error report {error_report_id} was marked partial",
        )


async def evict_error_report_packages_over_cap(
    database_sessions: async_sessionmaker[AsyncSession],
    *,
    package_store: PackageStore | None,
    occasion: str,
) -> None:
    """Run the eviction sweep once, in its own session and its own guard.

    The store may be ``None`` -- a process that never configured one cannot delete a
    package file -- and the guard is here rather than at each call site so both callers
    say the same thing when it is: the sweep is skipped, with the reason, and the next
    backend instance to start does it.

    The collector is imported here rather than at the top of this module on purpose:
    ``python -m control_plane.error_reports`` caps the child's address space before it
    imports the collector, and this module is imported by the package's ``__init__``, so
    a module-level import would pull the collector and everything it needs in ahead of
    that limit.
    """
    from control_plane.error_reports.collector import evict_packages_over_cap

    if package_store is None:
        logger.warning(
            "No package store is configured in this process, so error report packages "
            "over the cap were not evicted %s; the next backend instance to start "
            "sweeps them",
            occasion,
        )
        return
    try:
        async with database_sessions() as database_session:
            await evict_packages_over_cap(
                database_session,
                package_store,
                cap_bytes=await read_control_plane_package_cap_bytes(database_session),
            )
            await database_session.commit()
    except Exception as exc:
        log_expected_exception(
            "Could not evict error report packages over the cap %s (%s): %s; this plane "
            "may hold more than its cap until the next sweep",
            occasion,
            type(exc).__name__,
            exc,
        )


INTERRUPTED_COLLECTION_REASON = (
    "The control plane restarted before the collector finished, so this package holds "
    "what the failure itself was captured with and nothing the collector would have "
    "added."
)


async def reconcile_interrupted_collections(
    database_sessions: async_sessionmaker[AsyncSession],
) -> None:
    """Finish, once at startup, what a stopped backend instance left half-collected.

    A collector runs as a child of one backend instance. When that instance goes while
    the child is running, nothing is left to put the outcome on the row: it stays PENDING
    for ever, an operator is told the package is still being collected when it is not,
    and -- because a PENDING package is deliberately not counted against the cap -- the
    plane quietly holds more than its cap. Every row still PENDING for longer than a
    collector may live belongs to a process that is gone.

    Guarded from end to end: a backend instance must start even when this cannot be done.
    """
    try:
        cutoff = datetime.now(UTC) - timedelta(seconds=COLLECTOR_TIMEOUT_SECONDS)
        async with database_sessions() as database_session:
            interrupted = await pending_control_plane_packages_older_than(
                database_session, cutoff=cutoff
            )
            for error_report_id in interrupted:
                await mark_partial(
                    database_session, error_report_id, reason=INTERRUPTED_COLLECTION_REASON
                )
            await database_session.commit()
        if interrupted:
            logger.warning(
                "%d error report package(s) were still being collected when a "
                "control-plane backend instance stopped; they are marked partial: %s",
                len(interrupted),
                ", ".join(interrupted),
            )
    except Exception as exc:
        log_expected_exception(
            "Could not reconcile error report packages left half-collected by a stopped "
            "control-plane backend instance (%s): %s; they stay pending until the next "
            "start",
            type(exc).__name__,
            exc,
        )
    await evict_error_report_packages_over_cap(
        database_sessions,
        package_store=_package_store,
        occasion="while starting a control-plane backend instance",
    )
