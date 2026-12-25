"""What an operator does with an error report (docs/architecture/error-reports.md, "Commands").

Command-oriented HTTP per CLAUDE.md: the path scopes the operation and its last segment is
the method, one strict Pydantic model in and one out. Every route is administrator-only:
a package holds a stack trace with the value of every local and the body of the request
that failed.

``retrieve-package`` asks the inference node that wrote a package to send it here over the
inference node file transfer; it answers 202 and the package state on the
``error_report_inventory`` channel is what says when it arrived.
"""

import asyncio
import logging
import tempfile
import uuid
import zipfile
from datetime import UTC, datetime
from pathlib import Path, PurePosixPath

from fastapi import APIRouter, Depends, HTTPException, Query, Request, status
from fastapi.responses import FileResponse
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.ext.asyncio import AsyncSession
from starlette.background import BackgroundTask

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.request_moments import RELATIVE_MOMENT_HINT, RequestMoment
from control_plane.database import end_transaction_before_waiting, get_session
from control_plane.error_reports.support_text import build_support_text, context_labels
from control_plane.error_reports.domain import (
    OPERATOR_COMMAND_REFUSED_CODE,
    ErrorReportRecord,
    ErrorReportView,
    PackageLocation,
    PackageState,
)
from control_plane.error_reports.seed import (
    STACK_TRACE_MAXIMUM_BYTES,
    configured_package_store,
)
from control_plane.error_reports.store import (
    get_error_report_record,
    list_error_reports,
    page_error_reports,
)
from control_plane.package_store import (
    PackageFileNotFound,
    PackageStore,
    PackageStoreError,
)
from control_plane.log_expectations import log_expected_exception
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui
from control_plane.error_reports.domain import ExpectedWaitRefusal

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/error-reports", tags=["error reports"])

_STRICT = ConfigDict(extra="forbid", strict=True)
LIST_MAXIMUM_PAGE_SIZE = 200
#: The overview's default and maximum page size, the audit log's maximum: a row is a few
#: hundred characters, so an agent's first read is the newest fifty.
OVERVIEW_DEFAULT_LIMIT = 50
OVERVIEW_MAXIMUM_LIMIT = 500
STACK_TRACE_FILE_NAME = "stack_trace.txt"
NOT_CONNECTED_TO_OBJECT_STORAGE = (
    "This control-plane backend instance is not connected to object storage yet, so it "
    "cannot read error report packages; retry in a moment."
)
def _without_trailing_full_stop(reason: str) -> str:
    """A reason another part of this plane wrote, ready for a sentence to be added to it.

    ``package_state_reason`` may or may not end in a full stop, and an operator reading
    ``.. The report itself is kept.`` learns nothing from the first one.
    """
    return reason.rstrip().rstrip(".")


class ErrorReportFilters(BaseModel):
    """The filters the list and the overview share, so the two answer the same reports."""

    model_config = _STRICT

    plane: str | None = Field(
        default=None,
        description=(
            "Only reports written in this plane: 'ERROR_REPORT_PLANE_CONTROL_PLANE' for "
            "failures in the control plane, 'ERROR_REPORT_PLANE_INFERENCE_NODE' for "
            "failures on an inference node, 'ERROR_REPORT_PLANE_API_GATEWAY' for failures "
            "in the API gateway. Omit for all."
        ),
    )
    domain: str | None = Field(
        default=None,
        description=(
            "Only reports of this API domain, as carried in the domain field of a "
            "returned report, for example 'inference-services', 'model-weights', "
            "'model-images', 'inference-nodes', or 'auth'. Omit for every domain."
        ),
    )
    inference_node_id: uuid.UUID | None = Field(
        default=None,
        strict=False,
        description=(
            "Only reports about this inference node: its id (UUID) from GET "
            "/api/v1/inference-nodes/overview (or /list). Omit for every inference node and the "
            "control plane."
        ),
    )
    error_code: str | None = Field(
        default=None,
        description=(
            "Only reports with this error code, as carried in error.code of a returned "
            "report, for example 'inference-service-replica-container-exited', "
            "'gpu-vram-drain-timeout' or 'operator-command-refused'. Omit for every code."
        ),
    )
    inference_service_id: uuid.UUID | None = Field(
        default=None,
        strict=False,
        description=(
            "Only reports about this inference service: its id (UUID), as carried in "
            "involved_object_ids.inference_service_id. Omit for every inference service."
        ),
    )
    inference_service_replica_id: uuid.UUID | None = Field(
        default=None,
        strict=False,
        description=(
            "Only reports about this inference service replica: its id (UUID), as carried "
            "in involved_object_ids.inference_service_replica_id. Omit for every replica."
        ),
    )
    crashes_only: bool = Field(
        default=False,
        description=(
            "true to return only crashes (reports with error code 'unexpected-exception', "
            "a defect rather than an operator-resolvable failure); false for every report."
        ),
    )


class ListErrorReportsRequest(ErrorReportFilters):
    # Not strict: the frontend sends this cursor as the ISO-8601 string JSON has.
    occurred_before: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=(
            "Paging cursor: only reports that occurred strictly before this moment (ISO "
            "8601 date-time). Pass the occurred_at of the oldest report of the previous "
            "page to fetch the next page; omit for the newest reports."
        ),
    )
    # Not strict, like occurred_before: a query string or a link carries it as text.
    occurred_after: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=(
            f"{RELATIVE_MOMENT_HINT} "
            "Only reports that occurred strictly after this moment (ISO 8601 date-time, "
            "with its UTC offset). Combine with occurred_before for a time window; pass "
            "the occurred_at of the newest report already seen to fetch only newer "
            "ones. Omit for no lower bound."
        ),
    )
    page_size: int = Field(
        default=50,
        ge=1,
        le=LIST_MAXIMUM_PAGE_SIZE,
        description=(
            f"Maximum number of reports to return, newest first: 1 to "
            f"{LIST_MAXIMUM_PAGE_SIZE}, default 50."
        ),
    )


class ListErrorReportsResponse(BaseModel):
    model_config = _STRICT

    generated_at: datetime
    error_reports: list[ErrorReportView]


class GetErrorReportRequest(BaseModel):
    model_config = _STRICT

    error_report_id: uuid.UUID = Field(
        strict=False,
        description=(
            "Id (UUID) of the error report to read: the error_report_id of a row of "
            "POST /api/v1/error-reports/overview or an entry of POST "
            "/api/v1/error-reports/list, or the error report id an error message names."
        ),
    )


class GetErrorReportResponse(BaseModel):
    model_config = _STRICT

    error_report: ErrorReportView
    stack_trace: str | None
    # Why the frames are not here, when they are not: an operator is never shown an empty
    # box without a reason (CLAUDE.md error transparency).
    stack_trace_absent_reason: str | None
    support_text: str = Field(
        description=(
            "The report as Markdown for a support request, built now from the stored report: "
            "the known error's headline, what failed, the engine's own error line and last log "
            "lines, the deployed deploy profile pinned to its catalog revision, the GPUs at the "
            "failure, versions, and the package's state and file list. Reading it changes "
            "nothing. It holds no package file; Download package gives those. Values were "
            "redacted where they were written, but the text still names hosts, paths and ids."
        )
    )
    support_text_cropped: bool = Field(
        description=(
            "True when a part of support_text was cut to its limit; the cut part says so in "
            "its own line. The complete text is in the error report package."
        )
    )
    context_labels: dict[str, str] = Field(
        description=(
            "A label for each key of error_report.error.context the control plane knows, "
            "saying what the value is and which process it came from (for log_output: "
            'Log of container "inference" (stdout and stderr), the last lines before the '
            "failure). A key without a label is shown by its key."
        )
    )


@router.post("/list", **admin_ui(shared_with_agents()))
async def list_error_reports_command(
    list_request: ListErrorReportsRequest,
    _administrator: User = Depends(require_permission(Permission.ERROR_REPORTS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ListErrorReportsResponse:
    """The newest reports matching the filters; page size is capped at 200.

    Each entry is the full report (a few thousand characters); an agent starts with POST
    /api/v1/error-reports/overview, one short row per report, and reads one report in
    full with POST /api/v1/error-reports/get.
    """
    return ListErrorReportsResponse(
        generated_at=datetime.now(UTC),
        error_reports=await list_error_reports(
            database_session,
            plane=list_request.plane,
            domain=list_request.domain,
            inference_node_id=list_request.inference_node_id,
            error_code=list_request.error_code,
            inference_service_id=list_request.inference_service_id,
            inference_service_replica_id=list_request.inference_service_replica_id,
            crashes_only=list_request.crashes_only,
            occurred_before=list_request.occurred_before,
            occurred_after=list_request.occurred_after,
            page_size=list_request.page_size,
        ),
    )


class OverviewErrorReportsRequest(ErrorReportFilters):
    """The list's filters, and the audit log's paging: ``limit`` and ``cursor``."""

    # A bound of the time window here, not the paging: cursor pages the overview.
    occurred_before: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=(
            "Only reports that occurred strictly before this moment (ISO 8601 date-time, "
            "with its UTC offset). Combine with occurred_after for a time window. Omit "
            "for no upper bound; page with cursor."
        ),
    )
    occurred_after: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=(
            f"{RELATIVE_MOMENT_HINT} "
            "Only reports that occurred strictly after this moment (ISO 8601 date-time, "
            "with its UTC offset). Combine with occurred_before for a time window. Omit "
            "for no lower bound."
        ),
    )
    limit: int = Field(
        default=OVERVIEW_DEFAULT_LIMIT,
        ge=1,
        le=OVERVIEW_MAXIMUM_LIMIT,
        description=(
            f"Maximum number of reports in this page, newest first: 1 to "
            f"{OVERVIEW_MAXIMUM_LIMIT}; defaults to {OVERVIEW_DEFAULT_LIMIT}."
        ),
    )
    cursor: uuid.UUID | None = Field(
        default=None,
        strict=False,
        description=(
            "The next_cursor value from the previous page's response, to fetch the "
            "reports older than that page. Omit for the newest page; a cursor naming no "
            "report (for example one deleted since) is refused with 422."
        ),
    )


class ErrorReportOverview(BaseModel):
    """One error report as the overview answers it: the facts the Error reports page's
    table shows, under the names the full report (``ErrorReportView``) gives them.

    The error's context, the involved object ids, the source location and the package's
    file list are left to POST /api/v1/error-reports/get, with the support text.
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
    # error.code: the value the error_code filter matches.
    error_code: str
    # error.message, whole: the sentence the report is about (at most 4096 characters).
    error_message: str
    package_location: PackageLocation
    package_state: PackageState
    package_state_reason: str | None


class ErrorReportOverviewResponse(BaseModel):
    """One page of overview rows newest first, how many match, and the next page's cursor."""

    model_config = _STRICT

    error_reports: list[ErrorReportOverview]
    # How many reports match the filters, on every page together.
    total: int
    next_cursor: uuid.UUID | None = None


def error_report_overview_of(report: ErrorReportView) -> ErrorReportOverview:
    """The overview row of one report, projected from its full view so the two can never
    disagree."""
    return ErrorReportOverview(
        error_report_id=report.error_report_id,
        occurred_at=report.occurred_at,
        last_occurred_at=report.last_occurred_at,
        occurrence_count=report.occurrence_count,
        plane=report.plane,
        inference_node_id=report.inference_node_id,
        domain=report.domain,
        operation=report.operation,
        error_code=report.error.code,
        error_message=report.error.message,
        package_location=report.package_location,
        package_state=report.package_state,
        package_state_reason=report.package_state_reason,
    )


@router.post("/overview", **shared_with_agents())
async def overview_error_reports_command(
    overview_request: OverviewErrorReportsRequest,
    _administrator: User = Depends(require_permission(Permission.ERROR_REPORTS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ErrorReportOverviewResponse:
    """The error reports in one short row each, newest first.

    Read-only. Each row carries the report's id, when it occurred (first and last) and how
    often, the plane, inference node, domain and operation it failed in, the error's code
    and message, and where its package is and in what state. The filters are those of
    POST /api/v1/error-reports/list and answer the same reports in the same order; total
    is how many match on all pages together. Pages hold at most limit rows: pass a page's
    next_cursor as cursor for the next, older page, until next_cursor is null. The error's
    context, the involved object ids, the package files and the support text that make a
    report long are in POST /api/v1/error-reports/get, for one report by error_report_id.
    """
    try:
        page = await page_error_reports(
            database_session,
            plane=overview_request.plane,
            domain=overview_request.domain,
            inference_node_id=overview_request.inference_node_id,
            error_code=overview_request.error_code,
            inference_service_id=overview_request.inference_service_id,
            inference_service_replica_id=overview_request.inference_service_replica_id,
            crashes_only=overview_request.crashes_only,
            occurred_before=overview_request.occurred_before,
            occurred_after=overview_request.occurred_after,
            limit=overview_request.limit,
            cursor=str(overview_request.cursor) if overview_request.cursor else None,
        )
    except LookupError:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The cursor {overview_request.cursor} names no error report; the page it "
                "came from may hold a report deleted since. Start again without a cursor."
            ),
        ) from None
    return ErrorReportOverviewResponse(
        error_reports=[error_report_overview_of(report) for report in page.error_reports],
        total=page.total,
        next_cursor=uuid.UUID(page.next_cursor) if page.next_cursor is not None else None,
    )


async def _require_record(
    database_session: AsyncSession, error_report_id: uuid.UUID
) -> ErrorReportRecord:
    record = await get_error_report_record(database_session, str(error_report_id))
    if record is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"There is no error report {error_report_id}.",
        )
    return record


def _require_package_store() -> PackageStore:
    """This backend instance's one package store, or a 409 saying it has none yet.

    A download has nothing to answer with without it. The detail view has: it shows the
    row, the error and the state, and says why the frames are not with them.
    """
    package_store = configured_package_store()
    if package_store is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT, detail=NOT_CONNECTED_TO_OBJECT_STORAGE
        )
    return package_store


def _no_stack_trace_reason(record: ErrorReportRecord) -> str:
    """Why a package this plane holds has no stack trace in it, in an operator's words."""
    if record.package_state is PackageState.PARTIAL and record.package_state_reason:
        return (
            "No stack trace is in object storage for this error report package: "
            f"{_without_trailing_full_stop(record.package_state_reason)}."
        )
    return (
        "This error report package holds no stack trace: the failure was captured "
        "without one."
    )


async def _stack_trace_of(record: ErrorReportRecord) -> tuple[str | None, str | None]:
    """`(the frames, the reason they are not here)`; exactly one is ever set.

    Logged here, where the severity is known: a package file that is simply not there is
    this plane working as designed and is recorded at INFO, while object storage that
    could not answer is a failure an engineer must see and is recorded at ERROR.
    """
    stack_trace, absent_reason, absent_is_a_failure = await _read_stack_trace(record)
    if absent_reason is not None:
        logger.log(
            logging.ERROR if absent_is_a_failure else logging.INFO,
            "Error report %s: %s",
            record.error_report_id,
            absent_reason,
        )
    return stack_trace, absent_reason


async def _read_stack_trace(
    record: ErrorReportRecord,
) -> tuple[str | None, str | None, bool]:
    """`(the frames, the reason they are not here, whether that reason is a failure)`."""
    package_store = configured_package_store()
    if package_store is None:
        # Not a refusal of the whole report: the row, the error and the state are still
        # worth showing, and this sentence says what is missing from them and why.
        return None, NOT_CONNECTED_TO_OBJECT_STORAGE, True
    try:
        return (
            await package_store.read_text(
                record.error_report_id,
                STACK_TRACE_FILE_NAME,
                limit=STACK_TRACE_MAXIMUM_BYTES,
            ),
            None,
            False,
        )
    except PackageFileNotFound:
        return None, _no_stack_trace_reason(record), False
    except PackageStoreError as exc:
        return None, f"The stack trace could not be read from object storage: {exc}", True


@router.post("/get", **admin_ui(shared_with_agents()))
async def get_error_report_command(
    get_request: GetErrorReportRequest,
    _administrator: User = Depends(require_permission(Permission.ERROR_REPORTS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> GetErrorReportResponse:
    """One report, with the frames from its package when the package is on this plane."""
    record = await _require_record(database_session, get_request.error_report_id)
    stack_trace: str | None = None
    absent_reason: str | None = None
    if record.package_location is not PackageLocation.CONTROL_PLANE:
        absent_reason = (
            "The stack trace is in the error report package, which is still on the "
            "inference node that wrote it."
        )
    elif record.error.code == OPERATOR_COMMAND_REFUSED_CODE:
        # Checked before the package states: a refusal never had frames to lose, so
        # "still being collected" or "no longer here" would both be misleading.
        absent_reason = (
            "The control plane refused this command; the reason above is the whole "
            "answer, and a refusal has no stack trace."
        )
    elif record.package_state is PackageState.EVICTED:
        absent_reason = (
            record.package_state_reason
            or "The error report package is no longer on the control plane."
        )
    elif record.package_state is PackageState.PENDING:
        absent_reason = "The error report package is still being collected."
    else:
        stack_trace, absent_reason = await _stack_trace_of(record)
    view = ErrorReportView(**record.model_dump())
    support_text, support_text_cropped = build_support_text(view, stack_trace, absent_reason)
    return GetErrorReportResponse(
        error_report=view,
        stack_trace=stack_trace,
        stack_trace_absent_reason=absent_reason,
        support_text=support_text,
        support_text_cropped=support_text_cropped,
        context_labels=context_labels(dict(view.error.context)),
    )


class RetrieveErrorReportPackageRequest(BaseModel):
    model_config = _STRICT

    error_report_id: uuid.UUID = Field(
        strict=False,
        description=(
            "Id (UUID) of the error report whose package to fetch from the inference node "
            "that wrote it: the error_report_id of an entry of POST "
            "/api/v1/error-reports/list whose package is still on that inference node."
        ),
    )


class RetrieveErrorReportPackageResponse(BaseModel):
    """What was started. The row's own state is what an operator watches, on the
    ``error_report_inventory`` channel; these four fields are for a caller correlating a
    transfer with a log line."""

    model_config = _STRICT

    error_report_id: str
    file_transfer_id: str
    resource_name: str
    deadline: datetime


def package_state_sentence(package_state: PackageState) -> str:
    """Why a package in this state cannot be retrieved, in an operator's words.

    RETRIEVED is unreachable here: a retrieved package's location is CONTROL_PLANE, and
    the caller's `package_location` check above already refuses it with its own sentence.
    The branch is kept so this function stays correct if that check is ever reordered.
    """
    if package_state is PackageState.PENDING:
        return "The inference node is still collecting it. Try again in a moment."
    if package_state is PackageState.RETRIEVED:
        return "It has already been retrieved; use Download package."
    return f"Its state is {package_state.value.lower()}."


NODE_DISCONNECTED_DETAIL = (
    "The inference node that holds this error report package is not connected to this "
    "control plane, so it cannot be asked for it. Retry once the node is connected again."
)
NODE_STREAM_ENDED_DETAIL = (
    "The inference node's connection to the control plane ended before it could be asked "
    "for this error report package. Retry once the node is connected again."
)


@router.post(
    "/retrieve-package",
    status_code=status.HTTP_202_ACCEPTED, **admin_ui(shared_with_agents()))
async def retrieve_error_report_package_command(
    retrieve_request: RetrieveErrorReportPackageRequest,
    request: Request,
    _administrator: User = Depends(require_permission(Permission.ERROR_REPORTS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> RetrieveErrorReportPackageResponse:
    """Ask the inference node that wrote this package to send it here (docs/architecture/error-reports.md, "Retrieving a package").

    Accepted, not done: the node zips the package and uploads it on its own connection,
    and the row moves to RETRIEVED when the bytes are here and verified.
    """
    record = await _require_record(database_session, retrieve_request.error_report_id)
    if record.package_location is not PackageLocation.INFERENCE_NODE:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "This error report package is already on the control plane; there is "
                "nothing to retrieve. Use Download package."
            ),
        )
    if record.package_state is PackageState.RETRIEVING:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "This error report package is already being retrieved from the inference "
                "node. Watch the package state; it becomes downloadable when the transfer "
                "finishes."
            ),
        )
    if record.package_state not in (PackageState.AVAILABLE, PackageState.PARTIAL):
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "This error report package cannot be retrieved from the inference node: "
                f"{record.package_state_reason or package_state_sentence(record.package_state)}"
            ),
        )
    if record.inference_node_id is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "This error report names no inference node, so there is nowhere to "
                "retrieve its package from."
            ),
        )
    inference_management_service = getattr(
        request.app.state, "inference_management_service", None
    )
    file_transfer_coordinator = getattr(request.app.state, "file_transfer_coordinator", None)
    if inference_management_service is None or file_transfer_coordinator is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "This control-plane backend instance is not serving inference node "
                "connections yet, so it cannot ask for the package; retry in a moment."
            ),
        )
    if not inference_management_service.has_connected_stream(record.inference_node_id):
        raise ExpectedWaitRefusal(NODE_DISCONNECTED_DETAIL)
    file_transfer_request = await file_transfer_coordinator.request_error_report_package(
        database_session,
        inference_node_id=record.inference_node_id,
        error_report_id=record.error_report_id,
    )
    try:
        await database_session.commit()
    except Exception as exc:
        # The transfer is already open in the registry; nothing will ever complete or
        # fail it if it is left there, since the node was never told about it and the row
        # never left AVAILABLE/PARTIAL. Close it here so a later retry mints a fresh one.
        file_transfer_coordinator.registry.close(file_transfer_request.file_transfer_id)
        raise RuntimeError(
            "Could not commit the request to retrieve error report package "
            f"{record.error_report_id} from the inference node "
            f"({type(exc).__name__}): {exc}"
        ) from exc
    if not await inference_management_service.send_file_transfer_request(
        record.inference_node_id, file_transfer_request
    ):
        await file_transfer_coordinator.fail_transfer(
            file_transfer_request.file_transfer_id, NODE_STREAM_ENDED_DETAIL
        )
        raise ExpectedWaitRefusal(NODE_STREAM_ENDED_DETAIL)
    return RetrieveErrorReportPackageResponse(
        error_report_id=record.error_report_id,
        file_transfer_id=file_transfer_request.file_transfer_id,
        resource_name=file_transfer_request.resource_name,
        deadline=file_transfer_request.deadline.ToDatetime(tzinfo=UTC),
    )


async def _add_package_file_to_zip(
    archive: zipfile.ZipFile,
    package_store: PackageStore,
    error_report_id: str,
    name: str,
) -> bool:
    """Stream one package file into the open zip; `False` when the store has not got it.

    The entry is opened only once bytes have arrived, so a package file the store no
    longer holds leaves no member in the zip at all rather than an empty one an operator
    would open expecting content.
    """
    entry = None
    stream = package_store.open_file(error_report_id, name)
    try:
        async for chunk in stream:
            if entry is None:
                entry = await asyncio.to_thread(archive.open, name, "w")
            await asyncio.to_thread(entry.write, chunk)
        if entry is None:
            # A package file of no bytes is still a package file: an empty log tail says
            # the fifteen minutes before the failure were silent.
            entry = await asyncio.to_thread(archive.open, name, "w")
        return True
    except PackageFileNotFound:
        return False
    finally:
        if entry is not None:
            await asyncio.to_thread(entry.close)
        aclose = getattr(stream, "aclose", None)
        if aclose is not None:
            await aclose()


def _is_a_package_file_name(name: str) -> bool:
    """Whether a recorded path names a file inside its own package, and nothing else.

    ``package_files`` is written by this plane, so an absolute path or a ``..`` in one
    means the row no longer describes a package of ours. The download uses these strings
    both as store keys and as zip entry names, and neither is a place for an unchecked
    path, so such an entry is left out and logged rather than used.
    """
    if not name:
        return False
    recorded_path = PurePosixPath(name)
    return not recorded_path.is_absolute() and ".." not in recorded_path.parts


class BuiltPackageZip(BaseModel):
    """What one download's zip holds, and what it could not."""

    model_config = _STRICT

    #: The package files that are in the zip.
    stored: list[str]
    #: Recorded names object storage no longer holds.
    absent: list[str]
    #: Recorded paths that are not package file names, and were never asked for.
    refused: list[str]


async def _build_zip_from_object_storage(
    package_store: PackageStore,
    record: ErrorReportRecord,
    archive_path: Path,
) -> BuiltPackageZip:
    """The package as one zip, streamed out of object storage.

    `package_files` on the row is the index (error-reports.md, "Storage on the control plane"): the bucket is not listed to
    answer this request. Nothing is held in memory but one chunk at a time, and the zip is
    a temporary file the caller removes whether it is handed over or not.
    """
    archive = await asyncio.to_thread(
        zipfile.ZipFile, archive_path, "w", zipfile.ZIP_DEFLATED
    )
    built = BuiltPackageZip(stored=[], absent=[], refused=[])
    try:
        for package_file in record.package_files:
            if not _is_a_package_file_name(package_file.path):
                built.refused.append(package_file.path)
            elif await _add_package_file_to_zip(
                archive, package_store, record.error_report_id, package_file.path
            ):
                built.stored.append(package_file.path)
            else:
                built.absent.append(package_file.path)
    finally:
        await asyncio.to_thread(archive.close)
    return built


def _nothing_to_download_detail(built: BuiltPackageZip) -> str:
    """Why a row that records package files still yielded a zip holding none of them."""
    if built.refused and not built.absent:
        return (
            "None of the files recorded for this error report are package file names, "
            "so there is nothing to download. The report itself is kept."
        )
    return (
        "None of the files recorded for this error report are in object storage any "
        "more, so there is nothing to download. The report itself is kept."
    )


def _remove_archive(archive_path: Path) -> None:
    """The temporary zip and the directory it was built in; runs off the event loop.

    Guarded, and never re-raising: this runs after a response has been sent, and after a
    refusal whose reason is the one thing the operator must keep. A zip that could not be
    removed is a temporary file, and the reason it stayed is logged in full.
    """
    try:
        archive_path.unlink(missing_ok=True)
        archive_path.parent.rmdir()
    except OSError as exc:
        log_expected_exception(
            "The temporary error report package zip at %s could not be removed "
            "(%s): %s; it stays until the temporary directory is cleared",
            archive_path,
            type(exc).__name__,
            exc,
        )


@router.get("/download-package", **admin_ui())
async def download_error_report_package(
    error_report_id: uuid.UUID = Query(...),
    _administrator: User = Depends(require_permission(Permission.ERROR_REPORTS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> FileResponse:
    """The package as one zip, built off the event loop and streamed.

    Every package this control plane holds has its files in object storage, and the row's
    ``package_files`` index says which ones; the zip is built from them into a temporary
    file, streamed, and the file is deleted once the response has gone out. Nothing is
    served out of a directory: no control-plane backend instance has one.
    """
    record = await _require_record(database_session, error_report_id)
    if record.package_location is not PackageLocation.CONTROL_PLANE:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "The files for this error report are still on the inference node that "
                "wrote them. Retrieve them from the node first, then download them here."
            ),
        )
    if record.package_state is PackageState.EVICTED:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "The files for this error report were deleted: "
                f"{record.package_state_reason or 'no reason was recorded'}"
            ),
        )
    if record.package_state is PackageState.PENDING:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail="This error report is still being collected. Try again in a moment.",
        )
    package_store = _require_package_store()
    if not record.package_files:
        # The index is what a download is built from, so an empty one is nothing to
        # build: the operator is told, and never handed a zip holding no files.
        why_none = _without_trailing_full_stop(
            record.package_state_reason or "the collection stored none"
        )
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "No package files are recorded for this error report, so there is "
                f"nothing to download: {why_none}. The report itself is kept."
            ),
        )
    await end_transaction_before_waiting(database_session)
    archive_path = Path(
        await asyncio.to_thread(tempfile.mkdtemp, prefix="error-report-")
    ) / f"{error_report_id}.zip"
    # The zip is this instance's temporary file until the response owns it: every way
    # out of the block below removes it, and only the hand-over to `FileResponse`
    # leaves it for the background task that deletes it once it has been sent.
    handed_over = False
    try:
        built = await _build_zip_from_object_storage(
            package_store, record, archive_path
        )
        if built.refused:
            log_expected_exception(
                "Error report package %s records %d path(s) that are not package "
                "file names (%s); they are left out of the download",
                error_report_id,
                len(built.refused),
                ", ".join(built.refused),
            )
        if not built.stored:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail=_nothing_to_download_detail(built),
            )
        if built.absent:
            log_expected_exception(
                "Error report package %s is missing %d of its %d recorded package "
                "files in object storage (%s); the download holds the rest",
                error_report_id,
                len(built.absent),
                len(record.package_files),
                ", ".join(built.absent),
            )
        response = FileResponse(
            archive_path,
            media_type="application/zip",
            filename=f"error-report-{error_report_id}.zip",
            background=BackgroundTask(_remove_archive, archive_path),
        )
        handed_over = True
        return response
    except PackageStoreError as exc:
        # A 409, like every other refusal this route makes: the answer keeps the
        # whole object storage reason, which a 5xx would replace with an error report
        # id (``register_exception_handlers``), and the refusal is reported anyway.
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "The files for this error report could not be read from object "
                f"storage, so nothing was downloaded: {exc}"
            ),
        ) from exc
    except OSError as exc:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "The files for this error report could not be written into a zip on "
                "this control-plane backend instance, so nothing was downloaded "
                f"({type(exc).__name__}): {exc}"
            ),
        ) from exc
    finally:
        if not handed_over:
            await asyncio.to_thread(_remove_archive, archive_path)
