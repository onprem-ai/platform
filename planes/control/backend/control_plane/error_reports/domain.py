"""What an error report is, in this process.

The protobuf ``ErrorReport`` is the contract; these strict Pydantic models are how the
control plane holds one in memory, hands one to an API consumer, and validates one on the
way into and out of storage. Names follow the contract exactly (CLAUDE.md), with the
control-plane-only columns (docs/architecture/error-reports.md, "Storage on the control plane") added: package location, package state, occurrence
count, username and client IP.
"""

import hashlib
import json
import uuid
from datetime import datetime
from enum import StrEnum

import uuid6
from fastapi import HTTPException
from pydantic import BaseModel, ConfigDict, Field

from control_plane.error_detail import ErrorDetailView
from control_plane.redaction import redact_mapping, redact_text
from onprem_ai.platform.v1 import inference_management_pb2 as pb

_STRICT = ConfigDict(extra="forbid", strict=True)

# The plane is stored as the contract's enum name, like every other enum this plane stores.
CONTROL_PLANE_PLANE = pb.ErrorReportPlane.Name(pb.ERROR_REPORT_PLANE_CONTROL_PLANE)
INFERENCE_NODE_PLANE = pb.ErrorReportPlane.Name(pb.ERROR_REPORT_PLANE_INFERENCE_NODE)
API_GATEWAY_PLANE = pb.ErrorReportPlane.Name(pb.ERROR_REPORT_PLANE_API_GATEWAY)
FRONTEND_PLANE = pb.ErrorReportPlane.Name(pb.ERROR_REPORT_PLANE_FRONTEND)
CLI_CTL_PLANE = pb.ErrorReportPlane.Name(pb.ERROR_REPORT_PLANE_CLI_CTL)

# "Was it our code?" is answered by the error code (error-reports.md, "What writes a report"); there is no kind field.
UNEXPECTED_EXCEPTION_CODE = "unexpected-exception"
# The control plane refused an operator's command with a 409 because the platform's state
# does not allow it (error-reports.md, "What writes a report"). The operator acted and got nothing
# done, so it is a report -- but it is not a crash: the refusal sentence is the whole
# answer and there are no frames behind it.
OPERATOR_COMMAND_REFUSED_CODE = "operator-command-refused"
# Any other refusal a request met (400, 401, 403, 404, 422, ...), when the error trace
# policy writes a report for it: the status is part of the code, so the report list tells
# a 404 from a 422 (``request-refused-404``). Not a crash either: no frames behind it.
REQUEST_REFUSED_CODE_PREFIX = "request-refused-"
ERROR_MESSAGE_MAXIMUM_CHARACTERS = 4096
COALESCING_WINDOW_SECONDS = 60
# A refusal's streak: a caller that sends the same refused request again (a script that
# polls a removed replica every minute, an agent that retries) repeats one situation, and
# its repeats join one report as long as each comes within an hour of the last. Sixty
# seconds is too short for that: a client polling once a minute lands just outside it on
# every request and wrote a new report each minute (issue #474). A failure of ours keeps
# the sixty-second window, so two separate crashes stay two reports.
REFUSAL_COALESCING_WINDOW_SECONDS = 3600


def coalescing_window_seconds(error_code: str) -> int:
    """How far back a repeat of this error code may find the report it joins: the
    refusal's streak window for a refused request or command, else sixty seconds."""
    if (
        error_code.startswith(REQUEST_REFUSED_CODE_PREFIX)
        or error_code == OPERATOR_COMMAND_REFUSED_CODE
    ):
        return REFUSAL_COALESCING_WINDOW_SECONDS
    return COALESCING_WINDOW_SECONDS


def crop_text(text: str, limit: int) -> tuple[str, bool]:
    """The text's beginning within ``limit`` characters and whether it was cropped. A
    cropped text ends with a line saying how long it was. A message reads from its first
    line, so its beginning is kept."""
    if len(text) <= limit:
        return text, False
    marker = f"\n[shortened: the first {{kept}} of {len(text)} characters]"
    kept = max(0, limit - len(marker.format(kept=limit)))
    return text[:kept] + marker.format(kept=kept), True


def crop_log_text(text: str, limit: int) -> tuple[str, bool]:
    """The log's end within ``limit`` characters and whether it was cropped. A log's newest
    lines hold the cause, so its end is kept and the marker comes first."""
    if len(text) <= limit:
        return text, False
    marker = f"[shortened: the last {{kept}} of {len(text)} characters]\n"
    kept = max(0, limit - len(marker.format(kept=limit)))
    tail = text[len(text) - kept :]
    return marker.format(kept=kept) + tail, True


def redacted_error_message(message: str) -> str:
    """An error's message as this plane stores and hands it on: secrets redacted, then
    cropped to ``ERROR_MESSAGE_MAXIMUM_CHARACTERS`` with the shortened marker
    (``crop_text``). Every report's message passes through it, on its first write and
    on every later arrival that rewrites it."""
    return crop_text(redact_text(message), ERROR_MESSAGE_MAXIMUM_CHARACTERS)[0]


#: The header a refusal's stable code rides in (a 409 a script or an agent decides
#: on): the sentence in ``detail`` is for the person, the code for the program. MCP
#: passes it on as ``refusal_code``.
REFUSAL_CODE_HEADER = "X-Refusal-Code"


class ExpectedWaitRefusal(HTTPException):
    """A 409 that only a wait resolves: the inference node a command needs is not
    connected right now, or did not answer in time. It answers like any 409, with its
    sentence naming the next step, and its traces are the error trace policy's like
    every failure's (``error_reports.request_traces``): by default a signed-in caller's
    refusal writes a report, and a retry while the node reconnects coalesces into it.
    The class names the classification -- the sentence is an expected error's, naming
    the wait -- so the report's message and the operator's next step stay the wait's."""

    def __init__(self, detail: str, refusal_code: str | None = None) -> None:
        super().__init__(
            status_code=409,
            detail=detail,
            headers={REFUSAL_CODE_HEADER: refusal_code} if refusal_code is not None else None,
        )


class PackageState(StrEnum):
    PENDING = "PENDING"
    AVAILABLE = "AVAILABLE"
    PARTIAL = "PARTIAL"
    RETRIEVING = "RETRIEVING"
    RETRIEVED = "RETRIEVED"
    EVICTED = "EVICTED"


class PackageLocation(StrEnum):
    CONTROL_PLANE = "CONTROL_PLANE"
    INFERENCE_NODE = "INFERENCE_NODE"


# The row's states are the contract's states, with the two the control plane owns alone
# (a package being fetched from an inference node, and one that has arrived) mapping to
# AVAILABLE on the wire: an inference node never reports either (package 4 owns them).
_PACKAGE_STATE_TO_PROTOBUF = {
    PackageState.PENDING: pb.ERROR_REPORT_PACKAGE_STATE_PENDING,
    PackageState.AVAILABLE: pb.ERROR_REPORT_PACKAGE_STATE_AVAILABLE,
    PackageState.PARTIAL: pb.ERROR_REPORT_PACKAGE_STATE_PARTIAL,
    PackageState.EVICTED: pb.ERROR_REPORT_PACKAGE_STATE_EVICTED,
    PackageState.RETRIEVING: pb.ERROR_REPORT_PACKAGE_STATE_AVAILABLE,
    PackageState.RETRIEVED: pb.ERROR_REPORT_PACKAGE_STATE_AVAILABLE,
}
_PACKAGE_STATE_FROM_PROTOBUF = {
    pb.ERROR_REPORT_PACKAGE_STATE_PENDING: PackageState.PENDING,
    pb.ERROR_REPORT_PACKAGE_STATE_AVAILABLE: PackageState.AVAILABLE,
    pb.ERROR_REPORT_PACKAGE_STATE_PARTIAL: PackageState.PARTIAL,
    pb.ERROR_REPORT_PACKAGE_STATE_EVICTED: PackageState.EVICTED,
}


def package_state_to_protobuf(package_state: PackageState) -> int:
    return _PACKAGE_STATE_TO_PROTOBUF[package_state]


def package_state_from_protobuf(package_state: int) -> PackageState:
    """What an inference node says became of its package.

    An unspecified value means a node that has not been taught the field yet; the package
    it just told us about exists, so AVAILABLE is the honest reading (error-reports.md, "Ingest on the control plane").
    """
    return _PACKAGE_STATE_FROM_PROTOBUF.get(package_state, PackageState.AVAILABLE)


class ErrorReportPackageFileView(BaseModel):
    """One file in the package, with the description the collector wrote for an operator."""

    model_config = _STRICT

    path: str
    byte_size: int
    description: str


class RequestCapture(BaseModel):
    """The HTTP request a control-plane report was raised in (error-reports.md, "The package")."""

    model_config = _STRICT

    method: str
    path_template: str
    path: str
    query: dict[str, str]
    headers: dict[str, str]
    body: str | None
    body_truncated: bool


class ErrorReportRecord(BaseModel):
    """One error report as this process holds it, before or after it is a row."""

    model_config = _STRICT

    error_report_id: str
    occurred_at: datetime
    last_occurred_at: datetime | None = None
    occurrence_count: int = 1
    plane: str
    inference_node_id: uuid.UUID | None = None
    domain: str
    operation: str
    error: ErrorDetailView
    exception_class_name: str = ""
    source_file: str = ""
    source_function: str = ""
    source_line: int = 0
    involved_object_ids: dict[str, str] = Field(default_factory=dict)
    correlation_id: str | None = None
    username: str | None = None
    client_ip: str | None = None
    package_location: PackageLocation
    package_state: PackageState = PackageState.PENDING
    package_state_reason: str | None = None
    package_size_bytes: int = 0
    package_files: list[ErrorReportPackageFileView] = Field(default_factory=list)
    retrieved_at: datetime | None = None
    event_sequence: int | None = None

    @property
    def coalescing_key(self) -> str:
        return coalescing_key(
            plane=self.plane,
            inference_node_id=self.inference_node_id,
            domain=self.domain,
            operation=self.operation,
            error_code=self.error.code,
            exception_class_name=self.exception_class_name,
            source_file=self.source_file,
            source_line=self.source_line,
            involved_object_ids=self.involved_object_ids,
        )

    def redacted(self) -> "ErrorReportRecord":
        """The same report with every free-text field through the redactor (error-reports.md, "Redaction and access").

        Every field a caller composes is free text, not only the message: an operation
        built from a path, the ids a failure names, the name behind a session and the
        address it came from have all held a secret at some point in some system. What
        stays untouched is what this process derives itself -- the ids, the enums, the
        moments, the frame -- and the coalescing key, which is computed from the record
        before redaction so a lookup and an insert cannot disagree.
        """
        return self.model_copy(
            update={
                "operation": redact_text(self.operation),
                "involved_object_ids": {
                    key: str(value)
                    for key, value in redact_mapping(self.involved_object_ids).items()
                },
                "username": (
                    redact_text(self.username) if self.username is not None else None
                ),
                "client_ip": (
                    redact_text(self.client_ip) if self.client_ip is not None else None
                ),
                "error": ErrorDetailView(
                    code=self.error.code,
                    message=redacted_error_message(self.error.message),
                    retryable=self.error.retryable,
                    context={
                        key: str(value)
                        for key, value in redact_mapping(self.error.context).items()
                    },
                ),
                "package_state_reason": (
                    redact_text(self.package_state_reason)
                    if self.package_state_reason is not None
                    else None
                ),
                "package_files": [
                    ErrorReportPackageFileView(
                        path=package_file.path,
                        byte_size=package_file.byte_size,
                        description=redact_text(package_file.description),
                    )
                    for package_file in self.package_files
                ],
            }
        )


class ErrorReportView(BaseModel):
    """What an API consumer and the inventory channel see.

    Every field of the record, and no path: no control-plane backend instance keeps an
    error report package on its own disk, so there is none to show.

    ``last_occurred_at`` is never null: it equals ``occurred_at`` on insert and moves on
    every coalesced repeat, so a consumer can always sort by it.
    """

    model_config = _STRICT

    error_report_id: str
    occurred_at: datetime
    last_occurred_at: datetime
    occurrence_count: int
    plane: str
    inference_node_id: uuid.UUID | None
    domain: str
    operation: str
    error: ErrorDetailView
    exception_class_name: str
    source_file: str
    source_function: str
    source_line: int
    involved_object_ids: dict[str, str]
    correlation_id: str | None
    username: str | None
    client_ip: str | None
    package_location: PackageLocation
    package_state: PackageState
    package_state_reason: str | None
    package_size_bytes: int
    package_files: list[ErrorReportPackageFileView]
    retrieved_at: datetime | None
    event_sequence: int | None


class ErrorReportResponse(BaseModel):
    """The body of a 500 (error-reports.md, "Operator surfaces").

    ``detail`` repeats the message so existing frontend code that reads ``detail`` keeps
    working; ``stack_trace`` holds frames only, no locals, and only for an authenticated
    request.

    ``domain``, ``operation`` and ``exception_class_name`` are null for an anonymous
    caller: they say where in this control plane the failure was, which is not for
    someone who is not signed in. The id is, so an anonymous caller can quote it to an
    operator who can look it up. The field names never change, so one consumer reads
    both bodies.
    """

    model_config = _STRICT

    #: None when the error trace policy wrote no report for this failure (a rule an
    #: administrator stored); the answer then carries no id, never an invented one.
    error_report_id: str | None
    occurred_at: datetime
    domain: str | None
    operation: str | None
    error: ErrorDetailView
    exception_class_name: str | None
    stack_trace: str | None
    detail: str


def new_error_report_id() -> str:
    """A UUIDv7, so ids sort by the moment the failure happened."""
    return str(uuid6.uuid7())


def coalescing_key(
    *,
    plane: str,
    inference_node_id: uuid.UUID | None,
    domain: str,
    operation: str,
    error_code: str,
    exception_class_name: str,
    source_file: str,
    source_line: int,
    involved_object_ids: dict[str, str],
) -> str:
    """The stored key (error-reports.md, "Coalescing"), as a sha256 hex digest.

    Including the involved object ids means one replica crash-looping coalesces into one
    row, while a Docker daemon death failing ten replicas gives ten rows. The digest is
    computed here so PostgreSQL and SQLite agree without a database function.
    """
    material = json.dumps(
        [
            plane,
            str(inference_node_id) if inference_node_id is not None else "",
            domain,
            operation,
            error_code,
            exception_class_name,
            source_file,
            source_line,
            sorted(involved_object_ids.items()),
        ],
        separators=(",", ":"),
        sort_keys=True,
    )
    return hashlib.sha256(material.encode("utf-8")).hexdigest()


class TimelineEntry(BaseModel):
    """One line of ``timeline.json`` (error-reports.md, "The package"): when, from where, one sentence."""

    model_config = _STRICT

    occurred_at: datetime
    source: str
    summary: str


def error_report_to_protobuf(record: ErrorReportRecord) -> pb.ErrorReport:
    """The record as the contract message, which ``manifest.json`` serializes verbatim."""
    error_report = pb.ErrorReport(
        error_report_id=record.error_report_id,
        plane=pb.ErrorReportPlane.Value(record.plane),
        inference_node_id=str(record.inference_node_id) if record.inference_node_id else "",
        domain=record.domain,
        operation=record.operation,
        error=pb.ErrorDetail(
            code=record.error.code,
            message=record.error.message,
            retryable=record.error.retryable,
            context=record.error.context,
        ),
        exception_class_name=record.exception_class_name,
        source_file=record.source_file,
        source_function=record.source_function,
        source_line=record.source_line,
        involved_object_ids=record.involved_object_ids,
        correlation_id=record.correlation_id or "",
        package_size_bytes=record.package_size_bytes,
        package_files=[
            pb.ErrorReportPackageFile(
                path=package_file.path,
                byte_size=package_file.byte_size,
                description=package_file.description,
            )
            for package_file in record.package_files
        ],
        event_sequence=record.event_sequence or 0,
        # Fields 18 to 21 of the amended contract: how often the failure repeated and what
        # became of its package, so a report read from a package file says the same as the
        # row and an inference node can tell this plane the same about its own.
        occurrence_count=record.occurrence_count,
        package_state=package_state_to_protobuf(record.package_state),
        package_state_reason=record.package_state_reason or "",
    )
    error_report.occurred_at.FromDatetime(record.occurred_at)
    error_report.last_occurred_at.FromDatetime(record.last_occurred_at or record.occurred_at)
    return error_report
