"""Every database operation on ``error_reports``.

One module owns the table so the writer, the collector, the ingest and the commands cannot
drift apart. Each function takes the caller's ``AsyncSession`` and never commits: the
caller owns the transaction, exactly as ``inference_service_replica_ingest`` does.
"""

import logging
import re
import uuid
from collections.abc import Mapping
from datetime import UTC, datetime, timedelta

from pydantic import BaseModel, ConfigDict
import sqlalchemy as sa
from sqlalchemy import func, or_, select
from sqlalchemy.ext.asyncio import AsyncSession
from sqlalchemy.orm import aliased

from control_plane.error_detail import ErrorDetailView
from control_plane.atomicity import advisory_transaction_lock, conditional_update
from control_plane.error_reports.support_text import context_at_ingest
from control_plane.error_reports.domain import (
    COALESCING_WINDOW_SECONDS,
    INFERENCE_NODE_PLANE,
    UNEXPECTED_EXCEPTION_CODE,
    ErrorReportPackageFileView,
    ErrorReportRecord,
    ErrorReportView,
    PackageLocation,
    PackageState,
    package_state_from_protobuf,
)
from control_plane.models import (
    ControlPlaneSettingsRow,
    ErrorReportRow,
    ObservedInferenceServiceReplicaEventRow,
)
from control_plane.protobuf_storage import timestamp_to_datetime
from control_plane.redaction import redact_text
from control_plane.stored_moments import as_utc
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger("uvicorn.error")

LIST_MAXIMUM_PAGE_SIZE = 200


def view_of_row(row: ErrorReportRow) -> ErrorReportView:
    """One row as the API and the inventory channel see it; every moment aware UTC."""
    occurred_at = as_utc(row.occurred_at)
    last_occurred_at = as_utc(row.last_occurred_at)
    assert occurred_at is not None and last_occurred_at is not None, (
        "the error report row's timestamps are non-null by schema; a None here is a schema drift"
    )
    return ErrorReportView(
        error_report_id=row.error_report_id,
        occurred_at=occurred_at,
        last_occurred_at=last_occurred_at,
        occurrence_count=row.occurrence_count,
        plane=row.plane,
        inference_node_id=row.inference_node_id,
        domain=row.domain,
        operation=row.operation,
        error=ErrorDetailView(
            code=row.error_code,
            message=row.error_message,
            retryable=row.error_retryable,
            context={key: str(value) for key, value in (row.error_context or {}).items()},
        ),
        exception_class_name=row.exception_class_name,
        source_file=row.source_file,
        source_function=row.source_function,
        source_line=row.source_line,
        involved_object_ids={
            key: str(value) for key, value in (row.involved_object_ids or {}).items()
        },
        correlation_id=row.correlation_id,
        username=row.username,
        client_ip=row.client_ip,
        package_location=PackageLocation(row.package_location),
        package_state=PackageState(row.package_state),
        package_state_reason=row.package_state_reason,
        package_size_bytes=row.package_size_bytes,
        package_files=[
            ErrorReportPackageFileView.model_validate(package_file)
            for package_file in (row.package_files or [])
        ],
        retrieved_at=as_utc(row.retrieved_at),
        event_sequence=row.event_sequence,
    )


async def insert_error_report(
    database_session: AsyncSession, record: ErrorReportRecord
) -> None:
    """Add one report with whatever package state the record carries; the caller commits.

    Not ``insert_pending_error_report``: a report from an inference node arrives already
    AVAILABLE or EVICTED, and a name that promised PENDING would be wrong for half its
    callers.
    """
    redacted = record.redacted()
    database_session.add(
        ErrorReportRow(
            error_report_id=redacted.error_report_id,
            occurred_at=redacted.occurred_at,
            last_occurred_at=redacted.last_occurred_at or redacted.occurred_at,
            occurrence_count=redacted.occurrence_count,
            plane=redacted.plane,
            inference_node_id=redacted.inference_node_id,
            domain=redacted.domain,
            operation=redacted.operation,
            error_code=redacted.error.code,
            error_message=redacted.error.message,
            error_retryable=redacted.error.retryable,
            error_context=dict(redacted.error.context),
            exception_class_name=redacted.exception_class_name,
            source_file=redacted.source_file,
            source_function=redacted.source_function,
            source_line=redacted.source_line,
            involved_object_ids=dict(redacted.involved_object_ids),
            correlation_id=redacted.correlation_id,
            username=redacted.username,
            client_ip=redacted.client_ip,
            package_location=redacted.package_location.value,
            package_state=redacted.package_state.value,
            package_state_reason=redacted.package_state_reason,
            package_size_bytes=redacted.package_size_bytes,
            package_files=[
                package_file.model_dump(mode="json") for package_file in redacted.package_files
            ],
            retrieved_at=redacted.retrieved_at,
            event_sequence=redacted.event_sequence,
            # From the record, not from the redacted copy: redaction may rewrite the
            # operation or an involved id, and the key a repeat is looked up by is
            # computed from what the caller passed in.
            coalescing_key=record.coalescing_key,
        )
    )


def record_of_row(row: ErrorReportRow) -> ErrorReportRecord:
    """One row as this process holds it, for the code that works with a report rather
    than serves it."""
    return ErrorReportRecord(**view_of_row(row).model_dump())


async def get_error_report(
    database_session: AsyncSession, error_report_id: str
) -> ErrorReportView | None:
    """The report as an API consumer sees it; no server path (docs/architecture/error-reports.md, "Redaction and access")."""
    row = await database_session.get(ErrorReportRow, error_report_id)
    return view_of_row(row) if row is not None else None


async def get_error_report_record(
    database_session: AsyncSession, error_report_id: str
) -> ErrorReportRecord | None:
    """The report as a record, for the collector and ``download-package``."""
    row = await database_session.get(ErrorReportRow, error_report_id)
    return record_of_row(row) if row is not None else None


async def _require_row(database_session: AsyncSession, error_report_id: str) -> ErrorReportRow:
    row = await database_session.get(ErrorReportRow, error_report_id)
    if row is None:
        raise LookupError(f"There is no error report {error_report_id}.")
    return row


async def record_package_files(
    database_session: AsyncSession,
    error_report_id: str,
    *,
    package_size_bytes: int,
    package_files: list[dict],
) -> None:
    """What object storage holds for this package, whatever state the row ends in.

    Its own function because a package whose upload failed halfway is PARTIAL and still
    has files an operator can download: the index must say which ones (CLAUDE.md error
    transparency).
    """
    row = await _require_row(database_session, error_report_id)
    row.package_size_bytes = package_size_bytes
    row.package_files = package_files


async def mark_available(
    database_session: AsyncSession,
    error_report_id: str,
    *,
    package_size_bytes: int,
    package_files: list[dict],
) -> None:
    row = await _require_row(database_session, error_report_id)
    row.package_state = PackageState.AVAILABLE.value
    row.package_state_reason = None
    await record_package_files(
        database_session,
        error_report_id,
        package_size_bytes=package_size_bytes,
        package_files=package_files,
    )


async def mark_partial(
    database_session: AsyncSession, error_report_id: str, *, reason: str
) -> None:
    """The collector could not finish, and this is the whole reason.

    What is downloadable is whatever reached object storage, and ``package_files`` is what
    says which files those are: the collector stores the seed before it collects anything,
    so a stage 2 that died in the middle still leaves the stack trace an operator needs.
    A collection that could not reach the store at all leaves none, and the reason on this
    row is the object storage error that explains it.
    """
    row = await _require_row(database_session, error_report_id)
    row.package_state = PackageState.PARTIAL.value
    row.package_state_reason = redact_text(reason)


async def mark_evicted(
    database_session: AsyncSession, error_report_id: str, *, reason: str
) -> None:
    row = await _require_row(database_session, error_report_id)
    row.package_state = PackageState.EVICTED.value
    row.package_state_reason = redact_text(reason)
    row.package_size_bytes = 0
    _forget_the_retrieval(row)


async def claim_package_for_retrieval(
    database_session: AsyncSession,
    error_report_id: str,
    *,
    retrieval_started_at: datetime,
    retrievable_states: tuple[PackageState, ...],
    only_when_none_retrieving_on: uuid.UUID | None = None,
) -> bool:
    """The one atomic claim on a package an operator asked to retrieve.

    Check and act fused into a single UPDATE whose WHERE carries the whole
    check (the row is still in one of the retrievable states): of any number
    of concurrent requests, exactly one wins, on every database, with no lock
    and no retry -- the read-then-mark this replaces let two requests both see
    AVAILABLE and both mint a transfer, and the second transfer superseded the
    first with two uploads the node was never asked for twice.

    The collected state and its reason are recorded in the same statement, by
    CASE over the row's own current state -- the same guard ``mark_retrieving``
    applies, held by the row itself instead of by a read that could be raced.
    False means the claim was lost: the row was already RETRIEVING (or gone
    past retrieval); the caller re-reads the row to refuse with its actual
    state.

    ``only_when_none_retrieving_on`` is the automatic retrieval's rule, one package
    per inference node at a time, held by the same statement: the claim also loses
    while another package of that node is RETRIEVING. A separate check before the
    claim is a read another caller can overtake between the two statements.
    """
    one_per_node: list[sa.ColumnElement[bool]] = []
    if only_when_none_retrieving_on is not None:
        other_report = aliased(ErrorReportRow)
        one_per_node = [
            ErrorReportRow.inference_node_id == only_when_none_retrieving_on,
            ~select(other_report.error_report_id)
            .where(
                other_report.inference_node_id == only_when_none_retrieving_on,
                other_report.package_state == PackageState.RETRIEVING.value,
            )
            .exists(),
        ]
    claim_won = await conditional_update(
        database_session,
        ErrorReportRow,
        {
            "package_state": PackageState.RETRIEVING.value,
            "retrieval_started_at": retrieval_started_at,
            "retrieval_collected_package_state": sa.case(
                (
                    ErrorReportRow.package_state != PackageState.RETRIEVING.value,
                    ErrorReportRow.package_state,
                ),
                else_=ErrorReportRow.retrieval_collected_package_state,
            ),
            "retrieval_collected_package_state_reason": sa.case(
                (
                    ErrorReportRow.package_state != PackageState.RETRIEVING.value,
                    ErrorReportRow.package_state_reason,
                ),
                else_=ErrorReportRow.retrieval_collected_package_state_reason,
            ),
        },
        ErrorReportRow.error_report_id == error_report_id,
        ErrorReportRow.package_state.in_(
            [state.value for state in retrievable_states]
        ),
        *one_per_node,
    )
    if claim_won:
        await database_session.flush()
    return claim_won


async def mark_retrieving(
    database_session: AsyncSession,
    error_report_id: str,
    *,
    retrieval_started_at: datetime,
) -> None:
    """An operator asked for this package and the inference node has been told (error-reports.md, "Retrieving a package").

    The location stays INFERENCE_NODE -- the bytes are still there until they arrive here
    -- and ``package_state_reason`` is left exactly as it was: it says what is in the
    package (a partial collection, and why), which is still true while the package is on
    its way, and this transition has nothing of its own to say (controller ruling,
    2026-09-07). What this attempt did is written only when it fails.

    ``retrieval_started_at`` is stored because the transfer that would end this row lives
    in one backend instance's memory: when that instance is gone, the moment the retrieval
    began is the only thing left that says the row has been RETRIEVING longer than a
    transfer may live (``interrupted_retrievals_started_before``). The state the package
    was in is stored beside it for the same reason and cannot be inferred later: a
    retrieval that failed leaves its own reason on an AVAILABLE row, so a reason on a
    RETRIEVING row says nothing about whether the node's copy is partial.

    A row already RETRIEVING keeps the collected state it entered the retrieval with: a
    second request must never record RETRIEVING as the state to return to.
    """
    row = await _require_row(database_session, error_report_id)
    if row.package_state != PackageState.RETRIEVING.value:
        row.retrieval_collected_package_state = row.package_state
        row.retrieval_collected_package_state_reason = row.package_state_reason
    row.package_state = PackageState.RETRIEVING.value
    row.retrieval_started_at = retrieval_started_at


def _forget_the_retrieval(row: ErrorReportRow) -> None:
    """The retrieval is over: what it needed to remember belongs to no other retrieval.

    Left behind, ``retrieval_collected_package_state`` would tell the next interrupted
    retrieval to return the row to a state that was true one attempt ago.
    """
    row.retrieval_started_at = None
    row.retrieval_collected_package_state = None
    row.retrieval_collected_package_state_reason = None


async def mark_retrieved(
    database_session: AsyncSession,
    error_report_id: str,
    *,
    package_size_bytes: int,
    package_files: list[dict],
    retrieved_at: datetime,
    package_state_reason: str | None = None,
) -> None:
    """The package arrived, was verified, unpacked and stored; object storage holds it now.

    ``CONTROL_PLANE`` means "in the shared object store": any control-plane backend
    instance can serve it, and which one fetched it is not recorded because nothing
    depends on it. No path is written, because there is no path to write.

    The state says where the bytes are, so a package the inference node collected only
    partially is still RETRIEVED; what the node said about it travels along in
    ``package_state_reason``, so nothing is lost (controller ruling, 2026-09-07).
    """
    row = await _require_row(database_session, error_report_id)
    row.package_location = PackageLocation.CONTROL_PLANE.value
    row.package_state = PackageState.RETRIEVED.value
    row.package_state_reason = (
        redact_text(package_state_reason) if package_state_reason else None
    )
    row.package_size_bytes = package_size_bytes
    row.package_files = package_files
    row.retrieved_at = retrieved_at
    row.retrieval_failed_at = None
    _forget_the_retrieval(row)


async def mark_retrieval_failed(
    database_session: AsyncSession,
    error_report_id: str,
    *,
    reason: str,
    collected_package_state: PackageState,
    collected_package_state_reason: str | None = None,
    retrieval_failed_at: datetime | None = None,
) -> None:
    """The package is still on the inference node, and the operator is told why.

    Back to what the node's own package was -- AVAILABLE or PARTIAL -- rather than
    unconditionally AVAILABLE: nothing about the package changed, only this attempt to
    fetch it, and a package the node could only partially collect is still only partial
    after a failed retrieval (controller ruling, 2026-09-07). When the collected state was
    PARTIAL, the node's own reason is kept ahead of what happened to this attempt, so
    neither is lost; otherwise the attempt's reason is the whole story.

    ``retrieval_failed_at`` (now, unless given) is when the automatic retrieval may ask
    for this package again: ``RETRIEVAL_RETRY_BACKOFF`` later (``next_package_to_retrieve``).
    """
    row = await _require_row(database_session, error_report_id)
    row.retrieval_failed_at = retrieval_failed_at or datetime.now(UTC)
    row.package_location = PackageLocation.INFERENCE_NODE.value
    row.package_state = collected_package_state.value
    if collected_package_state is PackageState.PARTIAL and collected_package_state_reason:
        row.package_state_reason = redact_text(
            f"{collected_package_state_reason} Retrieval from the inference node failed: "
            f"{reason}"
        )
    else:
        row.package_state_reason = redact_text(reason)
    _forget_the_retrieval(row)


class InterruptedRetrieval(BaseModel):
    """One row left RETRIEVING, with the state its package was collected in.

    The collected state is read back from the row rather than remembered: the process
    that remembered it is exactly the one that is gone. ``mark_retrieving`` wrote it into
    ``retrieval_collected_package_state`` for exactly this moment.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    error_report_id: str
    collected_package_state: PackageState
    collected_package_state_reason: str | None


async def interrupted_retrievals_started_before(
    database_session: AsyncSession, *, cutoff: datetime
) -> list[InterruptedRetrieval]:
    """Rows that have been RETRIEVING since before ``cutoff``, oldest first.

    A retrieval is bound to the backend instance that minted its file transfer, and that
    transfer lives in that instance's memory. When the instance stops, or when the failure
    path could not reach this table, the row says an operator's package is on its way when
    nothing is bringing it. ``cutoff`` is one transfer deadline ago, so a retrieval another
    backend instance is legitimately running is never taken from it.

    A NULL ``retrieval_started_at`` is such a row too: no code in this build leaves a row
    RETRIEVING without writing the moment it started, so a row without one was written
    before this column existed and its instance is long gone. Such a row has no collected
    state either, and AVAILABLE is what an error report package on a reachable node is.
    """
    rows = (
        await database_session.scalars(
            select(ErrorReportRow)
            .where(
                ErrorReportRow.package_state == PackageState.RETRIEVING.value,
                or_(
                    ErrorReportRow.retrieval_started_at.is_(None),
                    ErrorReportRow.retrieval_started_at < cutoff,
                ),
            )
            .order_by(ErrorReportRow.occurred_at)
        )
    ).all()
    return [
        InterruptedRetrieval(
            error_report_id=row.error_report_id,
            collected_package_state=(
                PackageState(row.retrieval_collected_package_state)
                if row.retrieval_collected_package_state
                else PackageState.AVAILABLE
            ),
            collected_package_state_reason=row.retrieval_collected_package_state_reason,
        )
        for row in rows
    ]


async def pending_control_plane_packages_older_than(
    database_session: AsyncSession, *, cutoff: datetime
) -> list[str]:
    """Ids of packages this plane is still collecting whose collector cannot still run.

    A PENDING row older than the longest a collector may live belongs to a child of a
    backend instance that is gone. Only this plane's own packages: a PENDING package on
    an inference node is that node's to finish.
    """
    return list(
        await database_session.scalars(
            select(ErrorReportRow.error_report_id)
            .where(
                ErrorReportRow.package_location == PackageLocation.CONTROL_PLANE.value,
                ErrorReportRow.package_state == PackageState.PENDING.value,
                ErrorReportRow.occurred_at < cutoff,
            )
            .order_by(ErrorReportRow.occurred_at)
        )
    )


async def find_coalescing_candidate(
    database_session: AsyncSession,
    key: str,
    *,
    since: datetime,
    within: timedelta | None = timedelta(seconds=COALESCING_WINDOW_SECONDS),
) -> str | None:
    """The id of the newest matching report whose last occurrence is inside the window.

    ``within`` is how far back from ``since`` a report's last occurrence may lie: the
    sixty-second window that keeps one report per streak of failures, or ``None`` for
    a problem a start reports at every start (issue #350, decision E7), whose repeat
    at the next start joins the report the earlier start wrote however long ago that
    report last occurred -- one report across starts, never one per start.

    An evicted report is not a candidate, whatever ``within`` says: coalescing into it
    would count the repeat on a row whose package is already deleted, and the operator
    would be left with a failure that just happened and no material for it. A new
    report writes a new package.
    """
    conditions = [
        ErrorReportRow.coalescing_key == key,
        ErrorReportRow.package_state != PackageState.EVICTED.value,
    ]
    if within is not None:
        conditions.append(ErrorReportRow.last_occurred_at >= since - within)
    return await database_session.scalar(
        select(ErrorReportRow.error_report_id)
        .where(*conditions)
        .order_by(ErrorReportRow.last_occurred_at.desc())
        .limit(1)
    )


async def increment_occurrence(
    database_session: AsyncSession, error_report_id: str, *, occurred_at: datetime
) -> None:
    row = await _require_row(database_session, error_report_id)
    row.occurrence_count += 1
    row.last_occurred_at = occurred_at


def _matching_error_reports(
    query: sa.Select,
    *,
    plane: str | None,
    domain: str | None,
    inference_node_id: uuid.UUID | None,
    error_code: str | None,
    inference_service_id: uuid.UUID | None,
    inference_service_replica_id: uuid.UUID | None,
    crashes_only: bool,
    occurred_before: datetime | None,
    occurred_after: datetime | None,
    query_text: str | None = None,
) -> sa.Select:
    """``query`` narrowed to the reports the filters match: one place for every read of
    several reports, so all of them answer the same ones.

    The inference service and replica filters read ``involved_object_ids``, the ids a
    report names and the column that exists for this search."""
    if plane is not None:
        query = query.where(ErrorReportRow.plane == plane)
    if domain is not None:
        query = query.where(ErrorReportRow.domain == domain)
    if inference_node_id is not None:
        query = query.where(ErrorReportRow.inference_node_id == inference_node_id)
    if error_code is not None:
        query = query.where(ErrorReportRow.error_code == error_code)
    if inference_service_id is not None:
        query = query.where(
            ErrorReportRow.involved_object_ids["inference_service_id"].as_string()
            == str(inference_service_id)
        )
    if inference_service_replica_id is not None:
        query = query.where(
            ErrorReportRow.involved_object_ids["inference_service_replica_id"].as_string()
            == str(inference_service_replica_id)
        )
    if crashes_only:
        query = query.where(ErrorReportRow.error_code == UNEXPECTED_EXCEPTION_CODE)
    if occurred_before is not None:
        query = query.where(ErrorReportRow.occurred_at < occurred_before)
    if occurred_after is not None:
        query = query.where(ErrorReportRow.occurred_at > occurred_after)
    for word in re.findall(r"\w+", query_text or ""):
        query = query.where(
            or_(
                *(
                    column.icontains(word, autoescape=True)
                    for column in (
                        ErrorReportRow.error_code,
                        ErrorReportRow.error_message,
                        ErrorReportRow.operation,
                        ErrorReportRow.domain,
                    )
                )
            )
        )
    return query


async def list_error_reports(
    database_session: AsyncSession,
    *,
    plane: str | None = None,
    domain: str | None = None,
    inference_node_id: uuid.UUID | None = None,
    error_code: str | None = None,
    inference_service_id: uuid.UUID | None = None,
    inference_service_replica_id: uuid.UUID | None = None,
    crashes_only: bool = False,
    occurred_before: datetime | None = None,
    occurred_after: datetime | None = None,
    page_size: int = LIST_MAXIMUM_PAGE_SIZE,
) -> list[ErrorReportView]:
    """Newest first, at most ``page_size`` rows (error-reports.md, "Commands")."""
    query = _matching_error_reports(
        select(ErrorReportRow).order_by(ErrorReportRow.occurred_at.desc()),
        plane=plane,
        domain=domain,
        inference_node_id=inference_node_id,
        error_code=error_code,
        inference_service_id=inference_service_id,
        inference_service_replica_id=inference_service_replica_id,
        crashes_only=crashes_only,
        occurred_before=occurred_before,
        occurred_after=occurred_after,
    )
    rows = (
        await database_session.scalars(query.limit(min(page_size, LIST_MAXIMUM_PAGE_SIZE)))
    ).all()
    return [view_of_row(row) for row in rows]


class ErrorReportPage(BaseModel):
    """One page of the reports the filters match, newest first, and how many match."""

    model_config = ConfigDict(extra="forbid", strict=True)

    error_reports: list[ErrorReportView]
    #: How many reports the filters match, on every page together.
    total: int
    #: The last report of this page, when an older one follows it.
    next_cursor: str | None


async def page_error_reports(
    database_session: AsyncSession,
    *,
    plane: str | None = None,
    domain: str | None = None,
    inference_node_id: uuid.UUID | None = None,
    error_code: str | None = None,
    inference_service_id: uuid.UUID | None = None,
    inference_service_replica_id: uuid.UUID | None = None,
    crashes_only: bool = False,
    occurred_before: datetime | None = None,
    occurred_after: datetime | None = None,
    query_text: str | None = None,
    limit: int,
    cursor: str | None = None,
) -> ErrorReportPage:
    """The filters' reports newest first, ``limit`` at a time, after the ``cursor`` report.

    Ordered by ``occurred_at`` like ``list_error_reports``, then by id, so two reports of
    the same moment still page in one order and every report lands on exactly one page.
    Raises ``LookupError`` when ``cursor`` names no report.
    """
    matching = _matching_error_reports(
        select(ErrorReportRow),
        plane=plane,
        domain=domain,
        inference_node_id=inference_node_id,
        error_code=error_code,
        inference_service_id=inference_service_id,
        inference_service_replica_id=inference_service_replica_id,
        crashes_only=crashes_only,
        occurred_before=occurred_before,
        occurred_after=occurred_after,
        query_text=query_text,
    )
    total = (
        await database_session.scalar(select(func.count()).select_from(matching.subquery()))
    ) or 0
    query = matching.order_by(
        ErrorReportRow.occurred_at.desc(), ErrorReportRow.error_report_id.desc()
    )
    if cursor is not None:
        # The stored moment of the cursor's own row, compared as stored: the next page is
        # everything older, and the reports of the same moment with a smaller id.
        cursor_row = await _require_row(database_session, cursor)
        query = query.where(
            or_(
                ErrorReportRow.occurred_at < cursor_row.occurred_at,
                sa.and_(
                    ErrorReportRow.occurred_at == cursor_row.occurred_at,
                    ErrorReportRow.error_report_id < cursor_row.error_report_id,
                ),
            )
        )
    rows = list((await database_session.scalars(query.limit(limit + 1))).all())
    next_cursor = None
    if len(rows) > limit:
        rows = rows[:limit]
        next_cursor = rows[-1].error_report_id
    return ErrorReportPage(
        error_reports=[view_of_row(row) for row in rows],
        total=total,
        next_cursor=next_cursor,
    )


class ErrorReportFailureFacts(BaseModel):
    """What of one report says which failure it is, and how often and when it occurred."""

    model_config = ConfigDict(extra="forbid", strict=True)

    error_report_id: str
    occurred_at: datetime
    last_occurred_at: datetime
    occurrence_count: int
    plane: str
    domain: str
    operation: str
    error_code: str
    error_message: str


async def newest_failure_facts(
    database_session: AsyncSession,
    *,
    plane: str | None = None,
    domain: str | None = None,
    inference_node_id: uuid.UUID | None = None,
    error_code: str | None = None,
    inference_service_id: uuid.UUID | None = None,
    inference_service_replica_id: uuid.UUID | None = None,
    crashes_only: bool = False,
    occurred_before: datetime | None = None,
    occurred_after: datetime | None = None,
    query_text: str | None = None,
    maximum: int,
) -> list[ErrorReportFailureFacts]:
    """The filters' reports newest first, at most ``maximum``, without the long columns."""
    query = _matching_error_reports(
        select(
            ErrorReportRow.error_report_id,
            ErrorReportRow.occurred_at,
            ErrorReportRow.last_occurred_at,
            ErrorReportRow.occurrence_count,
            ErrorReportRow.plane,
            ErrorReportRow.domain,
            ErrorReportRow.operation,
            ErrorReportRow.error_code,
            ErrorReportRow.error_message,
        ),
        plane=plane,
        domain=domain,
        inference_node_id=inference_node_id,
        error_code=error_code,
        inference_service_id=inference_service_id,
        inference_service_replica_id=inference_service_replica_id,
        crashes_only=crashes_only,
        occurred_before=occurred_before,
        occurred_after=occurred_after,
        query_text=query_text,
    ).order_by(ErrorReportRow.occurred_at.desc(), ErrorReportRow.error_report_id.desc())
    return [
        ErrorReportFailureFacts(
            error_report_id=report_id,
            occurred_at=as_utc(occurred_at),
            last_occurred_at=as_utc(last_occurred_at),
            occurrence_count=count,
            plane=report_plane,
            domain=report_domain,
            operation=operation,
            error_code=code,
            error_message=message,
        )
        for (
            report_id,
            occurred_at,
            last_occurred_at,
            count,
            report_plane,
            report_domain,
            operation,
            code,
            message,
        ) in (await database_session.execute(query.limit(maximum))).tuples()
    ]


def _require_error_report_id(error_report_id: str, inference_node_id: uuid.UUID) -> None:
    """The id is this table's primary key, so it has to be one an operator can look up.

    An empty or malformed id would insert a row nothing can find again, and would make
    every later arrival for that report a second row. Refusing it here sends the payload
    through the management stream's unprocessable-payload path, which keeps the stream
    open and leaves an error report naming the node and what it sent.
    """
    try:
        uuid.UUID(error_report_id)
    except (AttributeError, TypeError, ValueError) as exc:
        raise ValueError(
            f"Inference node {inference_node_id} sent an error report whose "
            f"error_report_id is not a UUID: {error_report_id!r} "
            f"({type(exc).__name__}): {exc}"
        ) from exc


class ErrorReportIngestOutcome(BaseModel):
    """What one ``NodeEvent.error_report`` did to the table, and what is left to do.

    ``inserted`` is the row. ``package_evicted_during_retrieval`` is the one thing this
    module cannot finish on its own: the inference node has deleted a package this plane
    has an open file transfer for, and a file transfer lives in the coordinator, which
    this module must not import -- it is persistence and nothing else. The caller ends
    that transfer with ``package_eviction_reason``, which is the node's own words.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    inserted: bool
    package_evicted_during_retrieval: bool = False
    package_eviction_reason: str | None = None


#: What a node's eviction is called when the node itself sent no reason with it.
UNEXPLAINED_NODE_EVICTION = (
    "The inference node no longer holds this error report package."
)


def _apply_node_package_fields(
    row: ErrorReportRow, redacted: ErrorReportRecord
) -> ErrorReportIngestOutcome:
    """Write what the inference node says about its package, where the node still owns it.

    The node keeps reporting its own copy: while this plane is retrieving that copy, and
    after it has taken it. Writing either report onto the row unconditionally is how an
    operator loses a package -- a retrieved row following the node's later eviction to
    ``CONTROL_PLANE``/``EVICTED`` leaves the package in object storage with no row pointing
    at it, refused by ``download-package`` and counted by no cap sweep -- and
    how the operator's card flicks backwards out of ``RETRIEVING`` mid-retrieval. One
    guard, keyed on where the package is and what this plane is doing with it:

    - ``CONTROL_PLANE``: the bytes are ours. Nothing the node says about its own copy
      applies, in either direction.
    - ``RETRIEVING``: the bytes are on their way here. What the node says about its copy
      is kept in ``retrieval_collected_package_state`` and its reason, which is where an
      interrupted retrieval reads the state to return to; the visible state stays
      ``RETRIEVING`` until the transfer ends. A node-reported eviction is the exception:
      there is nothing left to bring, so the transfer must end, and only its coordinator
      can end it -- that is the returned outcome.
    - Anything else: the node owns the package, and its report is the row.

    Nothing is applied silently: every branch that drops what the node sent says so, with
    the row's location and state and the node's state.
    """
    node_state = redacted.package_state
    if row.package_location == PackageLocation.CONTROL_PLANE.value:
        logger.info(
            "Error report %s holds its package on the control plane (%s/%s), so the "
            "inference node's package state %s was not applied to the row; only the "
            "occurrence count, the last occurrence and the event sequence were taken",
            row.error_report_id,
            row.package_location,
            row.package_state,
            node_state.value,
        )
        return ErrorReportIngestOutcome(inserted=False)
    if row.package_state == PackageState.RETRIEVING.value:
        if node_state is PackageState.EVICTED:
            logger.info(
                "Inference node %s evicted error report package %s while this control "
                "plane was retrieving it (%s/%s); the node's package state %s ends the "
                "file transfer instead of being applied to the row",
                row.inference_node_id,
                row.error_report_id,
                row.package_location,
                row.package_state,
                node_state.value,
            )
            return ErrorReportIngestOutcome(
                inserted=False,
                package_evicted_during_retrieval=True,
                package_eviction_reason=(
                    redacted.package_state_reason or UNEXPLAINED_NODE_EVICTION
                ),
            )
        logger.info(
            "Error report %s is being retrieved from inference node %s (%s/%s), so the "
            "node's package state %s was kept as the state to return to rather than "
            "applied to the row",
            row.error_report_id,
            row.inference_node_id,
            row.package_location,
            row.package_state,
            node_state.value,
        )
        row.retrieval_collected_package_state = node_state.value
        row.retrieval_collected_package_state_reason = redacted.package_state_reason
        _apply_node_package_contents(row, redacted)
        return ErrorReportIngestOutcome(inserted=False)
    row.package_state = node_state.value
    row.package_state_reason = redacted.package_state_reason
    _apply_node_package_contents(row, redacted)
    return ErrorReportIngestOutcome(inserted=False)


def _apply_node_package_contents(
    row: ErrorReportRow, redacted: ErrorReportRecord
) -> None:
    """What is inside the node's package, which is not the state of this plane's retrieval."""
    row.package_size_bytes = redacted.package_size_bytes
    row.package_files = [
        package_file.model_dump(mode="json") for package_file in redacted.package_files
    ]


def _apply_node_error_detail(row: ErrorReportRow, redacted: ErrorReportRecord) -> None:
    """Take the message and the context the inference node sends on a later arrival.

    A report the node counts a streak on (a machine that restarts again and again)
    rewrites its message and context with each repeat, so the one report tells the whole
    streak; every other report arrives with the message and context it had at first,
    which writes the same values again. The context this plane added at the first
    arrival stays: the node's keys win, this plane's keys the node does not send are
    kept. The message arrives cropped with the shortened marker, as on the first
    arrival (``ErrorReportRecord.redacted``)."""
    row.error_message = redacted.error.message
    row.error_context = _with_node_context(row.error_context or {}, redacted.error.context)


def _with_node_context(
    plane_context: Mapping[str, str], node_context: Mapping[str, str]
) -> dict[str, str]:
    """A node report's context with what this plane added to it: the node's keys win,
    this plane's keys the node does not send are kept. The one merge of the first
    arrival and of every later one."""
    return {**plane_context, **node_context}


async def record_error_report_from_inference_node(
    database_session: AsyncSession,
    error_report: pb.ErrorReport,
    inference_node_id: uuid.UUID,
) -> ErrorReportIngestOutcome:
    """Store or update one ``NodeEvent.error_report``; ``inserted`` when the row is new.

    An upsert keyed on ``error_report_id`` (contract amendment): the first arrival inserts
    the row, and a later arrival for the same report -- the node coalesced another
    occurrence, its collector finished, or its package was evicted -- updates only what
    the node owns: ``occurrence_count``, ``last_occurred_at``, the error's message and
    context (``_apply_node_error_detail``: a streak report grows with each repeat),
    ``package_state``, ``package_state_reason``, ``package_size_bytes``,
    ``package_files`` and ``event_sequence``. Everything else is what happened at the
    moment of failure and never changes. A pure replay after a reconnect therefore writes
    the same values again, which is harmless.

    What the node owns depends on where the package is (error-reports.md, "Ingest on the control plane"): once this plane has
    taken the package, or while it is taking it, the node's own package state is no longer
    the row's, and ``_apply_node_package_fields`` decides that in one place. The returned
    outcome carries the one thing this module cannot finish -- a node that evicted a
    package this plane is in the middle of retrieving, which only the file transfer's own
    failure path can end.

    The package stays on the inference node until an operator retrieves it, so the row is
    ``INFERENCE_NODE`` and its state is the one the node reported. Coalescing does not
    apply on ingest: the node coalesced before sending. The ingest collects nothing of its
    own (error-reports.md, "Ingest on the control plane"), and ``RETRIEVING``/``RETRIEVED`` never come from the
    wire -- they are this plane's own states, set by package 4.
    """
    _require_error_report_id(error_report.error_report_id, inference_node_id)
    occurred_at = timestamp_to_datetime(error_report.occurred_at)
    last_occurred_at = (
        timestamp_to_datetime(error_report.last_occurred_at)
        if error_report.HasField("last_occurred_at")
        else occurred_at
    )
    package_state = package_state_from_protobuf(error_report.package_state)
    package_files = [
        ErrorReportPackageFileView(
            path=package_file.path,
            byte_size=package_file.byte_size,
            description=package_file.description,
        )
        for package_file in error_report.package_files
    ]
    assert occurred_at is not None and last_occurred_at is not None
    record = ErrorReportRecord(
        error_report_id=error_report.error_report_id,
        occurred_at=occurred_at,
        last_occurred_at=last_occurred_at,
        occurrence_count=max(1, error_report.occurrence_count),
        plane=INFERENCE_NODE_PLANE,
        inference_node_id=inference_node_id,
        domain=error_report.domain,
        operation=error_report.operation,
        error=ErrorDetailView(
            code=error_report.error.code,
            message=error_report.error.message,
            retryable=error_report.error.retryable,
            context=dict(error_report.error.context),
        ),
        exception_class_name=error_report.exception_class_name,
        source_file=error_report.source_file,
        source_function=error_report.source_function,
        source_line=error_report.source_line,
        involved_object_ids=dict(error_report.involved_object_ids),
        correlation_id=error_report.correlation_id or None,
        package_location=PackageLocation.INFERENCE_NODE,
        package_state=package_state,
        package_state_reason=error_report.package_state_reason or None,
        package_size_bytes=error_report.package_size_bytes,
        package_files=package_files,
        event_sequence=error_report.event_sequence,
    )
    existing = await database_session.get(ErrorReportRow, error_report.error_report_id)
    if existing is not None:
        # The node's own text can carry a secret on a later arrival exactly as it can on
        # the first (CLAUDE.md error transparency): run the incoming record through the
        # same redactor before any of its node-supplied strings reach the row.
        redacted = record.redacted()
        existing.occurrence_count = redacted.occurrence_count
        existing.last_occurred_at = redacted.last_occurred_at or redacted.occurred_at
        existing.event_sequence = redacted.event_sequence
        _apply_node_error_detail(existing, redacted)
        return _apply_node_package_fields(existing, redacted)
    # The first arrival: what only this plane knows is written into the report once,
    # so it survives the service and the catalog it names (support_text.py). The
    # node's own keys win: this plane adds, it never overrides.
    added = await context_at_ingest(database_session, record.involved_object_ids)
    if added:
        record = record.model_copy(
            update={
                "error": record.error.model_copy(
                    update={"context": _with_node_context(added, record.error.context)}
                )
            }
        )
    await insert_error_report(database_session, record)
    return ErrorReportIngestOutcome(inserted=True)


#: How long a package whose retrieval failed waits before it is asked for again
#: automatically. Asking again at once would pick the same package -- the node's oldest
#: -- and upload up to 200 MiB again and again, and a package that always fails would
#: hold back every newer one on the node.
RETRIEVAL_RETRY_BACKOFF = timedelta(minutes=10)


async def next_package_to_retrieve(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    *,
    now: datetime | None = None,
) -> str | None:
    """The id of the node's next report whose package is still on the node and can be
    retrieved; None when there is none, or while one of the node's packages is being
    retrieved: a node uploads one package at a time, so a burst of failures never
    competes with its inference traffic for the uplink.

    Packages whose retrieval never failed go first, oldest first. A package whose
    retrieval failed waits ``RETRIEVAL_RETRY_BACKOFF`` after the failure, and then comes
    after them, the one that failed longest ago first: one package that always fails is
    not uploaded again and again, and it does not hold back the node's newer packages.

    The caller claims the answer with ``claim_package_for_retrieval`` in the same
    transaction. The transaction lock keyed by the node serializes this read and that
    claim across control-plane backend instances on PostgreSQL; the claim's own
    one-per-node condition is what holds on every database."""
    await advisory_transaction_lock(
        database_session, f"error-report-package-retrieval:{inference_node_id}"
    )
    retry_after_failure_before = (now or datetime.now(UTC)) - RETRIEVAL_RETRY_BACKOFF
    in_flight = await database_session.scalar(
        select(ErrorReportRow.error_report_id)
        .where(
            ErrorReportRow.inference_node_id == inference_node_id,
            ErrorReportRow.package_state == PackageState.RETRIEVING.value,
        )
        .limit(1)
    )
    if in_flight is not None:
        return None
    return await database_session.scalar(
        select(ErrorReportRow.error_report_id)
        .where(
            ErrorReportRow.inference_node_id == inference_node_id,
            ErrorReportRow.package_location == PackageLocation.INFERENCE_NODE.value,
            ErrorReportRow.package_state.in_(
                (PackageState.AVAILABLE.value, PackageState.PARTIAL.value)
            ),
            or_(
                ErrorReportRow.retrieval_failed_at.is_(None),
                ErrorReportRow.retrieval_failed_at <= retry_after_failure_before,
            ),
        )
        .order_by(
            ErrorReportRow.retrieval_failed_at.is_not(None),
            ErrorReportRow.retrieval_failed_at,
            ErrorReportRow.occurred_at,
            ErrorReportRow.error_report_id,
        )
        .limit(1)
    )


async def latest_error_report_event_sequence(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> int:
    """The highest error report event sequence stored for one inference node; 0 when it
    has sent none.

    Error reports travel on their own event stream, numbered independently of the node's
    other streams, so this is exactly
    ``ControlHello.last_received_error_report_event_sequence``. A report the node resent
    (a coalesced repeat, a package state change) carries a new sequence, and the upsert
    keeps the row's latest, so the maximum over the rows is the highest the plane holds.
    """
    highest = await database_session.scalar(
        select(func.max(ErrorReportRow.event_sequence)).where(
            ErrorReportRow.inference_node_id == inference_node_id
        )
    )
    return int(highest or 0)


DEFAULT_PACKAGE_CAP_BYTES = 2 * (1 << 30)

#: The package states whose bytes this plane is holding: complete and idle. PENDING is
#: still being written and RETRIEVING is being fetched from an inference node right now,
#: so neither has a size worth counting. The cap sweep and the Configuration page read the
#: same set, so the number an operator sees and the number the sweep acts on cannot
#: disagree (error-reports.md, "Storage on the control plane").
HELD_PACKAGE_STATES = (
    PackageState.AVAILABLE.value,
    PackageState.PARTIAL.value,
    PackageState.RETRIEVED.value,
)


async def read_control_plane_package_cap_bytes(database_session: AsyncSession) -> int:
    """How many bytes of error report packages this plane keeps, read at every write.

    An operator can change it at any time and a value that is set must take effect on
    the next error report, so nothing here is cached. Where the packages go is not a
    setting any more: they go to object storage.
    """
    row = await database_session.get(ControlPlaneSettingsRow, 1)
    if row is not None and row.error_report_package_cap_bytes:
        return row.error_report_package_cap_bytes
    return DEFAULT_PACKAGE_CAP_BYTES


class HeldPackage(BaseModel):
    """One error report package this plane holds, as the eviction sweep sees it.

    Every package this plane holds is in object storage, so the id is all the sweep needs
    to delete one and the size is what says whether it still has to.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    error_report_id: str
    package_size_bytes: int


async def packages_over_cap(
    database_session: AsyncSession, *, cap_bytes: int
) -> list[HeldPackage]:
    """Held packages, oldest first, while this plane is over ``cap_bytes``; empty when under.

    Every held package is returned, not only the oldest few whose sizes add up to the
    excess: the caller deletes in order and stops as soon as the total is under the cap,
    and a package it cannot delete must not end the sweep -- it moves on to the
    next-oldest instead.

    Only packages this plane holds count, and only in ``HELD_PACKAGE_STATES``.
    """
    rows = (
        await database_session.scalars(
            select(ErrorReportRow)
            .where(
                ErrorReportRow.package_location == PackageLocation.CONTROL_PLANE.value,
                ErrorReportRow.package_state.in_(HELD_PACKAGE_STATES),
            )
            .order_by(ErrorReportRow.occurred_at)
        )
    ).all()
    if sum(row.package_size_bytes for row in rows) <= cap_bytes:
        return []
    return [
        HeldPackage(
            error_report_id=row.error_report_id,
            package_size_bytes=row.package_size_bytes,
        )
        for row in rows
    ]


async def held_package_bytes(database_session: AsyncSession) -> int:
    """The bytes of error report packages this plane holds.

    Summed from ``package_size_bytes`` in PostgreSQL, exactly as the cap is: object
    storage is not listed to answer a page load (error-reports.md, "Storage on the control plane").

    ``int()`` because PostgreSQL's ``sum`` over a ``bigint`` is ``numeric``, which asyncpg
    hands back as ``Decimal``; ``coalesce`` is what makes an empty plane 0 rather than
    NULL, so there is nothing left to guard after it.
    """
    summed = await database_session.scalar(
        select(func.coalesce(func.sum(ErrorReportRow.package_size_bytes), 0)).where(
                ErrorReportRow.package_location == PackageLocation.CONTROL_PLANE.value,
                ErrorReportRow.package_state.in_(HELD_PACKAGE_STATES),
            )
        )
    assert summed is not None, "coalesce answers 0 for an empty plane, never None"
    return int(summed)
