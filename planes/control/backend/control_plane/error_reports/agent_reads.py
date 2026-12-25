"""The error report reads made for agents (docs/proposals/mcp-and-api-reads.md, R3).

``overview`` answers "what is failing": one row per failure, however many reports it
wrote. ``search`` answers the single reports in short rows. Both read the same rows with
the same filters as ``list``, which the pages and scripts read. ``detail`` answers one
report: every fact of ``get``, its long texts shortened and named, each whole on request.
"""

import re
import uuid
from datetime import datetime
from typing import Literal

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import agents_only
from control_plane.auth import require_permission
from control_plane.database import get_session
from control_plane.error_reports.commands import (
    ErrorReportFilters,
    require_record,
    stack_trace_or_reason,
)
from control_plane.error_reports.domain import ErrorReportView, crop_log_text, crop_text
from control_plane.error_reports.store import (
    ErrorReportFailureFacts,
    newest_failure_facts,
    page_error_reports,
)
from control_plane.error_reports.support_text import build_support_text
from control_plane.known_errors import LOG_OUTPUT, known_error
from control_plane.permissions import Permission
from control_plane.request_moments import RELATIVE_MOMENT_HINT, RequestMoment
from control_plane.schemas import User

router = APIRouter(prefix="/api/v1/error-reports", tags=["error reports"])

_STRICT = ConfigDict(extra="forbid", strict=True)

OVERVIEW_DEFAULT_LIMIT = 10
SEARCH_DEFAULT_LIMIT = 8
MAXIMUM_LIMIT = 100
#: The newest reports an overview counts; the answer says how many older ones it left out.
OVERVIEW_MAXIMUM_REPORTS = 10_000
#: The characters of a message a row carries; ``detail`` answers it whole.
MESSAGE_MAXIMUM_CHARACTERS = 250

#: What differs between two reports of one failure: ids, numbers, moments, addresses.
_VARYING = re.compile(r"\b(?=[\w.:-]*\d)[\w.:-]+")


class _FailureWindow(ErrorReportFilters):
    query: str | None = Field(
        default=None,
        description=(
            "Words in the error code, message, operation or domain, all of them, "
            "e.g. 'gpu memory'."
        ),
    )
    occurred_before: RequestMoment | None = Field(
        default=None, strict=False, description="Only before this moment (ISO 8601 with offset)."
    )
    occurred_after: RequestMoment | None = Field(
        default=None,
        strict=False,
        description=f"{RELATIVE_MOMENT_HINT} Only after this moment (ISO 8601 with offset).",
    )


class FailureOverviewRequest(_FailureWindow):
    sort_by: Literal["last_occurred_at", "occurrence_count"] = Field(
        default="last_occurred_at", description="Newest first, or most occurrences first."
    )
    limit: int = Field(
        default=OVERVIEW_DEFAULT_LIMIT, ge=1, le=MAXIMUM_LIMIT, description="Rows answered."
    )


class FailureOverviewRow(BaseModel):
    """One failure: every report with the same plane, domain, operation, error code and
    message, ids and numbers in the message aside."""

    model_config = _STRICT

    plane: str
    domain: str
    operation: str
    error_code: str
    #: The newest report's message, cropped.
    error_message: str
    report_count: int
    #: Over all its reports: one report counts its own repeats.
    occurrence_count: int
    first_occurred_at: datetime
    last_occurred_at: datetime
    newest_error_report_id: str


class FailureOverviewResponse(BaseModel):
    model_config = _STRICT

    failures: list[FailureOverviewRow]
    #: How many different failures match, answered or not.
    total: int
    #: How many reports they wrote together.
    report_count: int
    #: True when older reports match too and are not counted: narrow the time window.
    older_reports_not_counted: bool


class SearchErrorReportsRequest(_FailureWindow):
    limit: int = Field(
        default=SEARCH_DEFAULT_LIMIT, ge=1, le=MAXIMUM_LIMIT, description="Rows per page."
    )
    cursor: uuid.UUID | None = Field(
        default=None, strict=False, description="next_cursor of the previous page."
    )


class ErrorReportSearchRow(BaseModel):
    """One report's fields an agent chooses by, under the full report's names
    (``error_code`` and ``error_message`` are ``error.code`` and ``error.message``)."""

    model_config = _STRICT

    error_report_id: str
    occurred_at: datetime
    last_occurred_at: datetime
    occurrence_count: int
    plane: str
    domain: str
    operation: str
    error_code: str
    error_message: str
    involved_object_ids: dict[str, str]


class SearchErrorReportsResponse(BaseModel):
    model_config = _STRICT

    error_reports: list[ErrorReportSearchRow]
    #: How many reports match, on every page together.
    total: int
    next_cursor: uuid.UUID | None


def _cropped(message: str) -> str:
    if len(message) <= MESSAGE_MAXIMUM_CHARACTERS:
        return message
    return f"{message[: MESSAGE_MAXIMUM_CHARACTERS - 1].rstrip()}…"


def error_report_search_row(report: ErrorReportView) -> ErrorReportSearchRow:
    ids = dict(report.involved_object_ids)
    if report.inference_node_id is not None:
        ids.setdefault("inference_node_id", str(report.inference_node_id))
    return ErrorReportSearchRow(
        error_report_id=report.error_report_id,
        occurred_at=report.occurred_at,
        last_occurred_at=report.last_occurred_at,
        occurrence_count=report.occurrence_count,
        plane=report.plane,
        domain=report.domain,
        operation=report.operation,
        error_code=report.error.code,
        error_message=_cropped(report.error.message),
        involved_object_ids=ids,
    )


def _failure_of(report: ErrorReportFailureFacts) -> tuple[str, str, str, str, str]:
    """What two reports of one failure have in common."""
    return (
        report.plane,
        report.domain,
        report.operation,
        report.error_code,
        _VARYING.sub("#", report.error_message),
    )


def failures_of(reports: list[ErrorReportFailureFacts]) -> list[FailureOverviewRow]:
    """One row per failure of ``reports`` (newest first), the failure seen last first."""
    grouped: dict[tuple[str, str, str, str, str], list[ErrorReportFailureFacts]] = {}
    for report in reports:
        grouped.setdefault(_failure_of(report), []).append(report)
    failures = [
        FailureOverviewRow(
            plane=group[0].plane,
            domain=group[0].domain,
            operation=group[0].operation,
            error_code=group[0].error_code,
            error_message=_cropped(group[0].error_message),
            report_count=len(group),
            occurrence_count=sum(report.occurrence_count for report in group),
            first_occurred_at=min(report.occurred_at for report in group),
            last_occurred_at=max(report.last_occurred_at for report in group),
            newest_error_report_id=group[0].error_report_id,
        )
        for group in grouped.values()
    ]
    return sorted(failures, key=lambda failure: failure.last_occurred_at, reverse=True)


@router.post("/overview", **agents_only())
async def overview_failures(
    overview_request: FailureOverviewRequest,
    _administrator: User = Depends(require_permission(Permission.ERROR_REPORTS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> FailureOverviewResponse:
    """What failed and how often: one row per failure, its reports counted together.

    occurrence_count includes repeats. total > rows answered: raise
    limit or filter. Its single reports: error_reports.search with the row's domain and
    error_code.
    """
    filters = overview_request.model_dump(exclude={"query", "sort_by", "limit"})
    reports = await newest_failure_facts(
        database_session,
        **filters,
        query_text=overview_request.query,
        maximum=OVERVIEW_MAXIMUM_REPORTS + 1,
    )
    counted = reports[:OVERVIEW_MAXIMUM_REPORTS]
    failures = failures_of(counted)
    if overview_request.sort_by == "occurrence_count":
        failures.sort(key=lambda failure: failure.occurrence_count, reverse=True)
    return FailureOverviewResponse(
        failures=failures[: overview_request.limit],
        total=len(failures),
        report_count=len(counted),
        older_reports_not_counted=len(reports) > len(counted),
    )


@router.post("/search", **agents_only())
async def search_error_reports(
    search_request: SearchErrorReportsRequest,
    _administrator: User = Depends(require_permission(Permission.ERROR_REPORTS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> SearchErrorReportsResponse:
    """Single error reports, newest first, with the ids of what they concern (replica, node).

    How often, which kinds: error_reports.overview counts, do not add up rows. total = all
    matches; more pages while next_cursor is set. Why one failed, its log:
    error_reports.detail.
    """
    filters = search_request.model_dump(exclude={"query", "limit", "cursor"})
    try:
        page = await page_error_reports(
            database_session,
            **filters,
            query_text=search_request.query,
            limit=search_request.limit,
            cursor=str(search_request.cursor) if search_request.cursor else None,
        )
    except LookupError:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The cursor {search_request.cursor} names no error report; the page it "
                "came from may hold a report deleted since. Start again without a cursor."
            ),
        ) from None
    return SearchErrorReportsResponse(
        error_reports=[error_report_search_row(report) for report in page.error_reports],
        total=page.total,
        next_cursor=uuid.UUID(page.next_cursor) if page.next_cursor is not None else None,
    )


#: The parts of a report that are no context value and can be asked for whole.
_STACK_TRACE = "stack_trace"
_SUPPORT_TEXT = "support_text"
#: The characters a detail answers of each text when it is not asked for whole.
DETAIL_LOG_CHARACTERS = 1500
DETAIL_STACK_TRACE_CHARACTERS = 1500
DETAIL_MESSAGE_CHARACTERS = 1000
#: What the context values take together, the engine's log aside: each is cropped at the
#: largest of these limits that keeps them within it.
DETAIL_CONTEXT_CHARACTERS = 3500
_CONTEXT_VALUE_LIMITS = (1000, 600, 300, 150, 80)


class ErrorReportDetailRequest(BaseModel):
    model_config = _STRICT

    error_report_id: uuid.UUID = Field(strict=False, description="From overview or search.")
    whole_text: str | None = Field(
        default=None,
        max_length=128,
        description=(
            "Answer this one text whole: a name in shortened_texts (the engine's log is "
            "'log_output'), or 'support_text', the report as Markdown to send to support."
        ),
    )


class ErrorReportDetailResponse(BaseModel):
    """One report under the full report's names (``error_code``, ``error_message``,
    ``retryable`` and ``context`` are the fields of ``error``)."""

    model_config = _STRICT

    error_report_id: str
    occurred_at: datetime
    last_occurred_at: datetime
    occurrence_count: int
    plane: str
    domain: str
    operation: str
    error_code: str
    #: The known error's name; null for a code without one.
    headline: str | None
    error_message: str
    retryable: bool
    involved_object_ids: dict[str, str]
    #: What was recorded at the failure: the engine's error line, command, log, GPUs.
    context: dict[str, str]
    stack_trace: str | None
    stack_trace_absent_reason: str | None
    support_text: str | None
    #: The texts above that are not whole, with their full length in characters.
    shortened_texts: dict[str, int]
    package_location: str
    package_state: str
    package_state_reason: str | None
    package_file_count: int


def _short_context(context: dict[str, str], whole_text: str | None) -> dict[str, str]:
    """The context with its long values cropped: the log keeps its end, where the cause
    is, every other value its beginning."""
    others = {
        name: value for name, value in context.items() if name not in (LOG_OUTPUT, whole_text)
    }
    limit = next(
        (
            each
            for each in _CONTEXT_VALUE_LIMITS
            if sum(min(len(value), each) for value in others.values()) <= DETAIL_CONTEXT_CHARACTERS
        ),
        _CONTEXT_VALUE_LIMITS[-1],
    )
    return {
        name: value
        if name == whole_text
        else crop_log_text(value, DETAIL_LOG_CHARACTERS)[0]
        if name == LOG_OUTPUT
        else crop_text(value, limit)[0]
        for name, value in context.items()
    }


def error_report_detail(
    report: ErrorReportView,
    stack_trace: str | None,
    stack_trace_absent_reason: str | None,
    whole_text: str | None = None,
) -> ErrorReportDetailResponse:
    row = error_report_search_row(report)
    known = known_error(report.error.code)
    message = report.error.message
    whole = {"error_message": message, _STACK_TRACE: stack_trace or "", **report.error.context}
    if whole_text is not None and whole_text not in (*whole, _SUPPORT_TEXT):
        raise LookupError(
            f"This error report has no text {whole_text!r}. It has: "
            f"{', '.join(sorted((*whole, _SUPPORT_TEXT)))}."
        )
    context = _short_context(dict(report.error.context), whole_text)
    if whole_text != "error_message":
        message = crop_text(message, DETAIL_MESSAGE_CHARACTERS)[0]
    shown_trace = stack_trace
    if stack_trace is not None and whole_text != _STACK_TRACE:
        shown_trace = crop_log_text(stack_trace, DETAIL_STACK_TRACE_CHARACTERS)[0]
    shown = {"error_message": message, _STACK_TRACE: shown_trace or "", **context}
    return ErrorReportDetailResponse(
        error_report_id=report.error_report_id,
        occurred_at=report.occurred_at,
        last_occurred_at=report.last_occurred_at,
        occurrence_count=report.occurrence_count,
        plane=report.plane,
        domain=report.domain,
        operation=report.operation,
        error_code=report.error.code,
        headline=known.headline if known is not None else None,
        error_message=message,
        retryable=report.error.retryable,
        involved_object_ids=row.involved_object_ids,
        context=context,
        stack_trace=shown_trace,
        stack_trace_absent_reason=stack_trace_absent_reason,
        support_text=build_support_text(report, stack_trace, stack_trace_absent_reason)[0]
        if whole_text == _SUPPORT_TEXT
        else None,
        shortened_texts={
            name: len(text) for name, text in whole.items() if shown[name] != text
        },
        package_location=report.package_location.value,
        package_state=report.package_state.value,
        package_state_reason=report.package_state_reason,
        package_file_count=len(report.package_files),
    )


@router.post("/detail", **agents_only())
async def error_report_detail_for_agents(
    detail_request: ErrorReportDetailRequest,
    _administrator: User = Depends(require_permission(Permission.ERROR_REPORTS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ErrorReportDetailResponse:
    """Why one error report's failure happened: message, engine error line, end of the log,
    settings, stack trace.

    Long texts are shortened; shortened_texts names them with their full length, whole_text
    answers one whole. The profile files a replica ran, and what was edited:
    inference_services.deployed_profiles_get.
    """
    record = await require_record(database_session, detail_request.error_report_id)
    stack_trace, absent_reason = await stack_trace_or_reason(record)
    try:
        return error_report_detail(
            ErrorReportView(**record.model_dump()),
            stack_trace,
            absent_reason,
            detail_request.whole_text,
        )
    except LookupError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(error.args[0])
        ) from error


__all__ = ["error_report_detail", "error_report_search_row", "failures_of", "router"]
