"""The API gateway's error reports, handed to the control plane.

The gateway writes no report itself: it has no object storage key and only a read-only
database role. ``report_failure`` logs an unexpected failure and builds its report at
once (the id goes into the client's answer), and a background task submits it to the
control plane with ``POST /api/v1/error-reports/submit``, authenticated with the
gateway's own control plane API key, which may only submit error reports.

- **The gateway never waits for the control plane.** It starts, serves and answers
  without it; a report waits in memory and is submitted when the control plane answers.
- **Bounded.** At most ``MAXIMUM_WAITING_REPORTS`` reports wait; when full, the oldest
  is dropped with a log line naming it, so a long outage costs the oldest reports, never
  the gateway's memory.
- **Retried.** A failed submit is retried after 1, 2, 4 ... seconds, at most 10, with
  jitter; a refusal that no retry can change (the control plane refused the report
  itself) is logged with its reason and dropped.
- **Coalesced per streak.** A failure with the same cause (the coalescing key) within
  ``COALESCING_WINDOW_SECONDS`` of the last one joins its report: the client gets the
  same id, and the report is submitted again with its higher count and last moment
  (the control plane keeps the rest as first stored).
- **Redacted.** Text is redacted before it leaves the process, and the control plane
  redacts again.

A report lost to a restart of the gateway before it was submitted is lost; its failure
is in the gateway's log, with its id.
"""

import asyncio
import hashlib
import json
import logging
import os
import random
import re
import secrets
import time
import traceback
import uuid
from collections import OrderedDict
from collections.abc import Callable
from datetime import UTC, datetime
from pathlib import Path

from pydantic import BaseModel, ConfigDict, Field

from api_gateway.outbound_http import AsyncHttpClient, internal_service_http_client
from api_gateway.route_changes import RouteChange

logger = logging.getLogger("uvicorn.error")

#: The contract's name for this plane (ErrorReportPlane in inference_management.proto).
API_GATEWAY_PLANE = "ERROR_REPORT_PLANE_API_GATEWAY"
UNEXPECTED_EXCEPTION_CODE = "unexpected-exception"
SUBMIT_PATH = "/api/v1/error-reports/submit"
MAXIMUM_WAITING_REPORTS = 200
COALESCING_WINDOW_SECONDS = 60.0
FIRST_RETRY_SECONDS = 1.0
MAXIMUM_RETRY_SECONDS = 10.0
SUBMIT_TIMEOUT_SECONDS = 10.0
#: One file of a report, cropped above this with a line saying so; the control plane
#: accepts 4 MiB for a whole report.
MAXIMUM_FILE_BYTES = 512 * 1024
MAXIMUM_MESSAGE_CHARACTERS = 4096

_STRICT = ConfigDict(extra="forbid", strict=True)


def new_error_report_id() -> str:
    """A UUIDv7 (RFC 9562), as the control plane mints, so ids sort by time:
    48 bits of Unix milliseconds, the version 7, 12 random bits, the variant 10, and
    62 random bits."""
    milliseconds = int(time.time() * 1000) & ((1 << 48) - 1)
    random_a = secrets.randbits(12)
    random_b = secrets.randbits(62)
    value = (milliseconds << 80) | (0x7 << 76) | (random_a << 64) | (0b10 << 62) | random_b
    return str(uuid.UUID(int=value))


# --- Redaction --------------------------------------------------------------------

_SECRET_PATTERNS = [
    # Authorization and x-api-key header values, in any rendering.
    re.compile(r"(?i)(authorization['\"]?\s*[:=]\s*['\"]?\s*(?:bearer|basic)\s+)[^\s'\",}]+"),
    re.compile(r"(?i)(x-api-key['\"]?\s*[:=]\s*['\"]?\s*)[^\s'\",}]+"),
    re.compile(r"(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{8,}"),
    # The platform's own key shapes.
    re.compile(r"()\b(?:sk-onprem-|onprem-cp-|onprem-gw-)[A-Za-z0-9_-]{8,}"),
    # Credentials in a URL, up to its last @: a password can hold one.
    re.compile(r"(://)[^/\s]{1,512}(?=@)"),
    # key=value with a secret-sounding key.
    re.compile(r"(?i)((?:password|passwd|secret|token|api[_-]?key)['\"]?\s*[:=]\s*['\"]?)[^\s'\",}&]+"),
]
REDACTED = "[redacted]"


def redact_text(text: str) -> str:
    """The text with every credential shape this gateway handles replaced."""
    for pattern in _SECRET_PATTERNS:
        text = pattern.sub(lambda match: f"{match.group(1)}{REDACTED}", text)
    return text


def _cropped(text: str, maximum_bytes: int = MAXIMUM_FILE_BYTES) -> str:
    encoded = text.encode("utf-8")
    if len(encoded) <= maximum_bytes:
        return text
    kept = encoded[-maximum_bytes:].decode("utf-8", errors="ignore")
    return (
        f"[cropped: the first {len(encoded) - maximum_bytes} of {len(encoded)} bytes were "
        "left out; the end is kept]\n" + kept
    )


# --- The report -------------------------------------------------------------------


class GatewayErrorReportFile(BaseModel):
    model_config = _STRICT

    name: str
    description: str
    text: str


class GatewayErrorReport(BaseModel):
    """One report as ``POST /api/v1/error-reports/submit`` takes it."""

    model_config = _STRICT

    error_report_id: str
    plane: str = API_GATEWAY_PLANE
    occurred_at: str
    last_occurred_at: str
    occurrence_count: int = 1
    domain: str
    operation: str
    error_code: str
    error_message: str
    error_context: dict[str, str] = Field(default_factory=dict)
    exception_class_name: str = ""
    source_file: str = ""
    source_function: str = ""
    source_line: int = 0
    involved_object_ids: dict[str, str] = Field(default_factory=dict)
    files: list[GatewayErrorReportFile] = Field(default_factory=list)


def _our_innermost_frame(exception: BaseException | None) -> tuple[str, str, int]:
    """The innermost frame in the gateway's own code; ("", "", 0) without one."""
    if exception is None or exception.__traceback__ is None:
        return "", "", 0
    ours = [
        frame
        for frame in traceback.extract_tb(exception.__traceback__)
        if "/api_gateway/" in frame.filename.replace(os.sep, "/")
    ]
    frames = ours or traceback.extract_tb(exception.__traceback__)
    frame = frames[-1]
    path = frame.filename.replace(os.sep, "/")
    marker = path.rfind("api_gateway/")
    return (path[marker:] if marker >= 0 else Path(path).name), frame.name, frame.lineno or 0


def _coalescing_key(report: GatewayErrorReport) -> str:
    material = json.dumps(
        [
            report.domain,
            report.operation,
            report.error_code,
            report.exception_class_name,
            report.source_file,
            report.source_line,
            sorted(report.involved_object_ids.items()),
        ]
    )
    return hashlib.sha256(material.encode()).hexdigest()


def build_report(
    *,
    domain: str,
    operation: str,
    message: str,
    exception: BaseException | None,
    involved_object_ids: dict[str, str] | None = None,
    context: dict[str, str] | None = None,
    files: list[GatewayErrorReportFile] | None = None,
    error_code: str = UNEXPECTED_EXCEPTION_CODE,
) -> GatewayErrorReport:
    """One report of an unexpected failure, redacted, with its stack trace as a file."""
    now = datetime.now(UTC).isoformat()
    source_file, source_function, source_line = _our_innermost_frame(exception)
    package_files: list[GatewayErrorReportFile] = []
    if exception is not None:
        package_files.append(
            GatewayErrorReportFile(
                name="stack_trace.txt",
                description="The failure's stack trace in the API gateway, credentials removed.",
                text=_cropped(
                    redact_text(
                        "".join(
                            traceback.format_exception(
                                type(exception), exception, exception.__traceback__
                            )
                        )
                    )
                ),
            )
        )
    for extra in files or []:
        package_files.append(
            GatewayErrorReportFile(
                name=extra.name,
                description=extra.description,
                text=_cropped(redact_text(extra.text)),
            )
        )
    return GatewayErrorReport(
        error_report_id=new_error_report_id(),
        occurred_at=now,
        last_occurred_at=now,
        domain=domain,
        operation=redact_text(operation),
        error_code=error_code,
        error_message=redact_text(message)[:MAXIMUM_MESSAGE_CHARACTERS],
        error_context={key: redact_text(value) for key, value in (context or {}).items()},
        exception_class_name=(
            f"{type(exception).__module__}.{type(exception).__qualname__}"
            if exception is not None
            else ""
        ),
        source_file=source_file,
        source_function=source_function,
        source_line=source_line,
        involved_object_ids={
            key: redact_text(str(value)) for key, value in (involved_object_ids or {}).items()
        },
        files=package_files,
    )


# --- The outbox -------------------------------------------------------------------


class SubmitRefused(Exception):
    """The control plane refused the report itself: no retry changes the answer."""


class ErrorReportOutbox:
    """The reports waiting to reach the control plane, and the task that submits them.

    Process-local and in memory on purpose: the gateway has no state of its own to keep
    them in, and a report is worth less than the gateway's availability. Reports of the
    same cause within the coalescing window join one report.
    """

    def __init__(
        self,
        *,
        control_plane_url: str | None,
        control_plane_api_key: str | None,
        client: AsyncHttpClient | None = None,
        maximum_waiting: int = MAXIMUM_WAITING_REPORTS,
        coalescing_window_seconds: float = COALESCING_WINDOW_SECONDS,
        sleep=asyncio.sleep,
    ) -> None:
        self._url = (
            control_plane_url.rstrip("/") + SUBMIT_PATH if control_plane_url is not None else None
        )
        self._api_key = control_plane_api_key
        self._client = client
        self._owns_client = client is None
        self._maximum_waiting = maximum_waiting
        self._coalescing_window_seconds = coalescing_window_seconds
        self._sleep = sleep
        #: Waiting reports by id, oldest first.
        self._waiting: OrderedDict[str, GatewayErrorReport] = OrderedDict()
        #: The latest report of each cause, for coalescing: the report as last counted,
        #: and the monotonic moment of its last occurrence.
        self._latest_by_cause: dict[str, tuple[GatewayErrorReport, float]] = {}
        self._wake = asyncio.Event()
        self.submitted: list[str] = []

    @property
    def enabled(self) -> bool:
        return self._url is not None and self._api_key is not None

    def waiting_ids(self) -> list[str]:
        return list(self._waiting)

    def add(self, report: GatewayErrorReport, *, continuing_streak: bool = False) -> str:
        """Queue a report; answer its id, or the id of the report of the same cause it
        joined. ``continuing_streak`` joins the latest report of the cause however long
        ago it last occurred: a background loop's streak is one report until it ends.
        Never raises and never waits."""
        cause = _coalescing_key(report)
        now = time.monotonic()
        latest = self._latest_by_cause.get(cause)
        if latest is not None and (
            continuing_streak or now - latest[1] <= self._coalescing_window_seconds
        ):
            counted = latest[0].model_copy(
                update={
                    "occurrence_count": latest[0].occurrence_count + 1,
                    "last_occurred_at": report.last_occurred_at,
                }
            )
            self._latest_by_cause[cause] = (counted, now)
            if self.enabled:
                # Waiting or already handed over: either way the report is (re)submitted
                # with its count, and the control plane moves the count forward.
                self._waiting[counted.error_report_id] = counted
                self._wake.set()
            return counted.error_report_id
        self._latest_by_cause[cause] = (report, now)
        if not self.enabled:
            logger.error(
                "Error report %s is kept in this log only: the API gateway has no control "
                "plane API key (API_GATEWAY_CONTROL_PLANE_API_KEY_FILE) or no control plane "
                "address (API_GATEWAY_CONTROL_PLANE_URL). %s",
                report.error_report_id,
                report.error_message,
            )
            return report.error_report_id
        while len(self._waiting) >= self._maximum_waiting:
            dropped_id, dropped = self._waiting.popitem(last=False)
            logger.error(
                "Error report %s was dropped before it reached the control plane: %d reports "
                "were already waiting while the control plane did not answer. Its failure: %s",
                dropped_id,
                self._maximum_waiting,
                dropped.error_message,
            )
        self._waiting[report.error_report_id] = report
        self._wake.set()
        return report.error_report_id

    async def _client_of(self) -> AsyncHttpClient:
        if self._client is None:
            # The control plane is one of the control plane's own services: the
            # builder's client never sends these reports through the operator's
            # proxy.
            self._client = internal_service_http_client(timeout=SUBMIT_TIMEOUT_SECONDS)
        return self._client

    async def _submit(self, report: GatewayErrorReport) -> None:
        assert self._url is not None and self._api_key is not None
        client = await self._client_of()
        response = await client.post(
            self._url,
            json=report.model_dump(mode="json"),
            headers={"Authorization": f"Bearer {self._api_key}"},
        )
        if response.status_code == 200:
            return
        detail = response.text[:1000]
        if response.status_code in (400, 409, 413, 422):
            raise SubmitRefused(f"HTTP {response.status_code}: {detail}")
        raise RuntimeError(f"HTTP {response.status_code}: {detail}")

    async def run(self) -> None:
        """Submit waiting reports, oldest first, until cancelled."""
        delay = FIRST_RETRY_SECONDS
        while True:
            if not self._waiting:
                self._wake.clear()
                await self._wake.wait()
                continue
            error_report_id, report = next(iter(self._waiting.items()))
            try:
                await self._submit(report)
            except SubmitRefused as refused:
                self._waiting.pop(error_report_id, None)
                logger.error(
                    "The control plane refused error report %s, so it is kept in this log "
                    "only: %s. Its failure: %s",
                    error_report_id,
                    refused,
                    report.error_message,
                )
                continue
            except asyncio.CancelledError:
                raise
            except Exception as error:  # noqa: BLE001 -- retried; the reason is logged whole
                logger.warning(
                    "Error report %s could not be handed to the control plane yet (%s): %s; "
                    "%d report(s) waiting, retrying in %.1f s",
                    error_report_id,
                    type(error).__name__,
                    error,
                    len(self._waiting),
                    delay,
                )
                await self._sleep(delay * random.uniform(0.5, 1.0))
                delay = min(delay * 2, MAXIMUM_RETRY_SECONDS)
                continue
            delay = FIRST_RETRY_SECONDS
            # A repeat that joined while this copy travelled replaced it under the same
            # id with a higher count; that one is still to be sent.
            if self._waiting.get(error_report_id) is report:
                self._waiting.pop(error_report_id, None)
            self.submitted.append(error_report_id)
            logger.info("Error report %s is in the control plane's error report list", error_report_id)

    async def aclose(self) -> None:
        if self._client is not None and self._owns_client:
            await self._client.aclose()
            self._client = None


# --- The one function a failure path calls ------------------------------------------

_outbox: ErrorReportOutbox | None = None
_timeline: Callable[[], list[RouteChange]] | None = None

#: The name of the file a report's timeline travels in: the name of the control plane's
#: own timeline file, which the control plane merges with what it stores for the window.
TIMELINE_FILE_NAME = "timeline.json"
TIMELINE_FILE_DESCRIPTION = (
    "When this API gateway accepted route sets from inference nodes, and when each "
    "replica entered or left its routable set, in the fifteen minutes before the failure."
)


def configure_error_reports(
    outbox: ErrorReportOutbox | None,
    *,
    timeline: Callable[[], list[RouteChange]] | None = None,
) -> None:
    """Hand reports to ``outbox`` from now on (None: keep them in the log only), each
    with the entries ``timeline`` answers at the moment of the failure as its
    ``timeline.json`` (None: no timeline)."""
    global _outbox, _timeline
    _outbox = outbox
    _timeline = timeline


def timeline_file(changes: list[RouteChange]) -> GatewayErrorReportFile:
    """The timeline as one report file: a JSON array of entries, oldest first.

    Bounded by dropping the oldest entries, never by cutting the text: a cut array
    no longer parses, and the entries closest to the failure are the ones that
    explain it."""
    entries = [change.model_dump(mode="json") for change in changes]
    dropped = 0
    text = json.dumps(entries, indent=2)
    while entries and len(text.encode("utf-8")) > MAXIMUM_FILE_BYTES:
        cut = max(1, len(entries) // 10)
        del entries[:cut]
        dropped += cut
        text = json.dumps(entries, indent=2)
    description = TIMELINE_FILE_DESCRIPTION
    if dropped:
        description += (
            f" The oldest {dropped} entries were left out to keep the file under "
            f"{MAXIMUM_FILE_BYTES} bytes."
        )
    return GatewayErrorReportFile(
        name=TIMELINE_FILE_NAME, description=description, text=redact_text(text)
    )


def _timeline_files() -> list[GatewayErrorReportFile]:
    """The timeline file of a report written now; none when no timeline is configured.

    Never raises: a timeline that cannot be read costs the report its timeline, and the
    reason is logged, never the report itself."""
    if _timeline is None:
        return []
    try:
        return [timeline_file(_timeline())]
    except Exception:
        # The report is worth more than its timeline: the reason is logged whole, with
        # its stack trace, and the report goes on without the file.
        logger.exception(
            "The API gateway's route changes could not be added to an error report; the "
            "report is written without its timeline"
        )
        return []


def reports_reach_the_control_plane() -> bool:
    """Whether a report written now can reach the operator's error report list."""
    return _outbox is not None and _outbox.enabled


def report_failure(
    *,
    domain: str,
    operation: str,
    message: str,
    exception: BaseException | None,
    involved_object_ids: dict[str, str] | None = None,
    context: dict[str, str] | None = None,
    files: list[GatewayErrorReportFile] | None = None,
    continuing_streak: bool = False,
) -> str:
    """Log an unexpected failure and write its report; answer the report's id.

    ``continuing_streak`` (``FailureStreak`` only) joins the report of the same cause
    whenever it last occurred, rather than only within the coalescing window.

    The one function every unexpected failure in the gateway goes through: the log line
    and the report together, so a failure path cannot write one and forget the other.
    Never raises: a failure to build the report is logged, and the id is still answered.
    """
    try:
        report = build_report(
            domain=domain,
            operation=operation,
            message=message,
            exception=exception,
            involved_object_ids=involved_object_ids,
            context=context,
            files=[*(files or []), *_timeline_files()],
        )
    except Exception as error:
        fallback_id = new_error_report_id()
        logger.exception(
            "Error report %s could not be built (%s); the failure: %s",
            fallback_id,
            type(error).__name__,
            message,
        )
        return fallback_id
    error_report_id = report.error_report_id
    if _outbox is not None:
        error_report_id = _outbox.add(report, continuing_streak=continuing_streak)
    # A repeat that joined an earlier report of the same cause logs its message without
    # the stack trace: the trace is the same one the first occurrence logged and the
    # report carries, and a failure repeating on every request would otherwise write a
    # trace per request.
    repeated = error_report_id != report.error_report_id
    logger.error(
        "%s (error report %s%s)",
        redact_text(message),
        error_report_id,
        ", a repeat of its cause" if repeated else "",
        exc_info=(
            (type(exception), exception, exception.__traceback__)
            if exception is not None and not repeated
            else None
        ),
    )
    if _outbox is None:
        logger.error(
            "Error report %s is kept in this log only: error reports are not configured in "
            "this process",
            error_report_id,
        )
    return error_report_id


class FailureStreak:
    """One error report per streak of failures of a background loop.

    A loop that retries on its own calls ``failed`` on every failure and ``succeeded``
    on every success: the first failure of a streak writes a report, the repeats coalesce
    into it (``report_failure`` joins reports of the same cause), and a success ends the
    streak, so the next failure writes a new one. ``failed`` logs the failure with its
    report id (``report_failure``), so the loop logs nothing of its own.
    """

    def __init__(self, *, domain: str, operation: str) -> None:
        self._domain = domain
        self._operation = operation
        self.error_report_id: str | None = None

    def failed(
        self,
        message: str,
        error: BaseException,
        files: list[GatewayErrorReportFile] | None = None,
    ) -> str:
        error_report_id = report_failure(
            domain=self._domain,
            operation=self._operation,
            message=message,
            exception=error,
            files=files,
            continuing_streak=self.error_report_id is not None,
        )
        if self.error_report_id is None:
            self.error_report_id = error_report_id
        return self.error_report_id

    def succeeded(self) -> None:
        self.error_report_id = None


def read_control_plane_api_key(path: str | None) -> str | None:
    """The gateway's control plane API key from its secret file; None when unset or empty."""
    if path is None:
        return None
    try:
        key = Path(path).read_text(encoding="utf-8").strip()
    except OSError as error:
        logger.error(
            "The API gateway's control plane API key cannot be read from %s (%s): %s; its "
            "error reports stay in its log",
            path,
            type(error).__name__,
            error,
        )
        return None
    return key or None
