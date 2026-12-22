"""``POST /api/v1/error-reports/submit``: a component hands this control plane a report.

Three components write no report into this list themselves and submit each one here:
the API gateway (no management stream, no object storage key), with its own control
plane API key, which holds only ``error-reports:submit`` (the Error report submitter
role); the control plane's pages in a browser, with the signed-in person's session
(every role holds ``error-reports:submit``); and the control plane's command line,
``onprem-ai-ctl``, with the person's own control plane API key from its sign-in. A
browser's and the command line's report names that person. The report is stored in
this control plane's list like every other one and sent nowhere else. The answer names
the id and whether this call stored it, and nothing of the stored report: the submitter
reads nothing.

- **One report per id.** The caller mints the report id (it already gave it to its
  client). A later submit of a stored id moves only its occurrence count and last
  occurrence forward, never back, and changes nothing else: a retry is safe, and the
  caller sends a repeat of the same failure as the same id with the higher count, as an
  inference node does with its reports.
- **Bounded.** At most ``MAXIMUM_SUBMITTED_FILES`` files of plain text, at most
  ``MAXIMUM_SUBMITTED_PACKAGE_BYTES`` together; a name is one file name, never a path.
  A larger file is refused with the limit, never cropped silently: the caller crops
  its own text and says so in it.
- **Redacted.** Every text field and every file goes through the same redactor as a
  report this plane writes.
"""

import re
import uuid
from datetime import UTC, datetime

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.admin_ui import admin_ui
from control_plane.auth import require_permission
from control_plane.database import get_session
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import (
    API_GATEWAY_PLANE,
    CLI_CTL_PLANE,
    FRONTEND_PLANE,
    ErrorReportRecord,
    PackageLocation,
)
from control_plane.error_reports.seed import store_submitted_error_report
from control_plane.models import ErrorReportRow
from control_plane.permissions import Permission
from control_plane.request_identity import source_address_of
from control_plane.schemas import User

router = APIRouter(prefix="/api/v1/error-reports", tags=["error reports"])

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The planes that submit their reports here. A plane that writes its own (the control
#: plane) or sends them over its management stream (an inference node) never does.
SUBMITTING_PLANES = frozenset({API_GATEWAY_PLANE, FRONTEND_PLANE, CLI_CTL_PLANE})
#: The planes that submit as a person (a session or the person's own key), whose report
#: names that person and where they were. The API gateway submits as a service account.
PERSON_SUBMITTING_PLANES = frozenset({FRONTEND_PLANE, CLI_CTL_PLANE})
MAXIMUM_SUBMITTED_FILES = 16
#: Together, every file of one report: a stack trace with its locals, a log tail and the
#: request in question fit with room to spare.
MAXIMUM_SUBMITTED_PACKAGE_BYTES = 4 * 1024 * 1024
_FILE_NAME_PATTERN = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{0,127}")
#: The names the control plane writes into every package itself.
_RESERVED_FILE_NAMES = frozenset({"manifest.json"})
_UUID_PATTERN = r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"


class SubmittedErrorReportFile(BaseModel):
    model_config = _STRICT

    name: str = Field(
        max_length=128,
        description=(
            "The file's name in the package, one name without a directory: letters, "
            "digits, '.', '_' and '-', starting with a letter or a digit."
        ),
    )
    description: str = Field(
        max_length=500, description="What the file holds, in words an operator reads."
    )
    text: str = Field(description="The file's content, UTF-8 text.")


class SubmitErrorReportRequest(BaseModel):
    """One report as the component that wrote it holds it."""

    model_config = _STRICT

    error_report_id: str = Field(
        pattern=_UUID_PATTERN,
        description=(
            "The report's id, minted by the caller (a lowercase UUID; a UUIDv7 sorts by "
            "time). Submitting the same id again stores nothing new and answers the "
            "stored report, so a retry is safe."
        ),
    )
    plane: str = Field(
        description=(
            "Which component wrote it: ERROR_REPORT_PLANE_API_GATEWAY, "
            "ERROR_REPORT_PLANE_FRONTEND (the control plane's pages in a browser) or "
            "ERROR_REPORT_PLANE_CLI_CTL (the control plane's command line, onprem-ai-ctl)."
        )
    )
    # JSON carries a moment as an ISO 8601 string, which strict mode would refuse.
    occurred_at: datetime = Field(
        strict=False, description="When the failure first happened (ISO 8601, UTC)."
    )
    last_occurred_at: datetime = Field(
        strict=False,
        description="When it last happened, the same as occurred_at for one occurrence.",
    )
    occurrence_count: int = Field(
        ge=1, le=1_000_000_000, description="How many times it happened, coalesced by the caller."
    )
    domain: str = Field(max_length=64, description="The area of the failure, e.g. 'inference-request'.")
    operation: str = Field(max_length=255, description="What was being done, e.g. 'POST /v1/chat/completions'.")
    error_code: str = Field(
        max_length=64,
        description="The failure's code: 'unexpected-exception' for a defect.",
    )
    error_message: str = Field(
        description="What happened, in full; cropped and redacted when it is stored."
    )
    error_context: dict[str, str] = Field(
        default_factory=dict, description="Facts of the failure as string pairs."
    )
    exception_class_name: str = Field(
        default="",
        max_length=255,
        description="The exception's module and class, e.g. 'builtins.RuntimeError'; empty without one.",
    )
    source_file: str = Field(
        default="",
        max_length=512,
        description="The file of the innermost frame in the caller's own code; empty without one.",
    )
    source_function: str = Field(
        default="", max_length=255, description="The function of that frame; empty without one."
    )
    source_line: int = Field(default=0, ge=0, description="The line of that frame; 0 without one.")
    involved_object_ids: dict[str, str] = Field(
        default_factory=dict,
        description="Ids of what the failure touched, e.g. routing_model_id, api_gateway_key_id.",
    )
    files: list[SubmittedErrorReportFile] = Field(
        default_factory=list,
        description=(
            f"The package's files, at most {MAXIMUM_SUBMITTED_FILES} and "
            f"{MAXIMUM_SUBMITTED_PACKAGE_BYTES} bytes together."
        ),
    )


class SubmittedErrorReport(BaseModel):
    """What the submit answers: the id, and whether this call stored the report."""

    model_config = _STRICT

    error_report_id: str = Field(description="The report's id, as submitted.")
    stored_now: bool = Field(
        description=(
            "True when this call stored the report. False when a report with this id was "
            "already stored: of this call's content only a higher occurrence_count and a "
            "later last_occurred_at are kept."
        )
    )


def _refused(detail: str) -> HTTPException:
    return HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=detail)


def _check_files(files: list[SubmittedErrorReportFile]) -> None:
    if len(files) > MAXIMUM_SUBMITTED_FILES:
        raise _refused(
            f"The report carries {len(files)} files, and at most "
            f"{MAXIMUM_SUBMITTED_FILES} are accepted."
        )
    names: set[str] = set()
    total_bytes = 0
    for submitted in files:
        if _FILE_NAME_PATTERN.fullmatch(submitted.name) is None:
            raise _refused(
                f"The file name {submitted.name!r} is not accepted: a name is one file name "
                "without a directory, made of letters, digits, '.', '_' and '-', starting "
                "with a letter or a digit."
            )
        if submitted.name in _RESERVED_FILE_NAMES:
            raise _refused(
                f"The file name {submitted.name!r} is the one the control plane writes into "
                "every package itself; name the file differently."
            )
        if submitted.name in names:
            raise _refused(f"The file name {submitted.name!r} appears twice.")
        names.add(submitted.name)
        total_bytes += len(submitted.text.encode("utf-8"))
    if total_bytes > MAXIMUM_SUBMITTED_PACKAGE_BYTES:
        raise _refused(
            f"The report's files hold {total_bytes} bytes together, and at most "
            f"{MAXIMUM_SUBMITTED_PACKAGE_BYTES} are accepted. Crop the longest file and "
            "say in it that it was cropped."
        )


def _aware(moment: datetime) -> datetime:
    return moment if moment.tzinfo is not None else moment.replace(tzinfo=UTC)


# The pages call it with the signed-in person's session to report their own crashes.
@router.post("/submit", **admin_ui())
async def submit_error_report(
    request: SubmitErrorReportRequest,
    http_request: Request,
    submitter: User = Depends(require_permission(Permission.ERROR_REPORTS_SUBMIT)),
    database_session: AsyncSession = Depends(get_session),
) -> SubmittedErrorReport:
    """Store an error report another component wrote, in this control plane's list.

    For a component that writes no report into this list itself (the API gateway, the
    pages in a browser, the command line onprem-ai-ctl). Sent nowhere else, and
    nothing of the stored report is answered: the submitter reads nothing. Submitting a
    stored ``error_report_id`` again moves only its occurrence count and last occurrence
    forward and answers ``stored_now: false``, so a retry after a lost answer is safe."""
    if request.plane not in SUBMITTING_PLANES:
        raise _refused(
            f"The plane {request.plane!r} does not submit its reports: the planes that do "
            f"are {sorted(SUBMITTING_PLANES)}."
        )
    _check_files(request.files)
    error_report_id = str(uuid.UUID(request.error_report_id))
    existing = await database_session.get(ErrorReportRow, error_report_id)
    if existing is not None:
        if existing.plane != request.plane:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail=(
                    f"The error report {error_report_id} is already stored for another "
                    "plane; a component submits its own reports only."
                ),
            )
        if request.occurrence_count > existing.occurrence_count:
            existing.occurrence_count = request.occurrence_count
        last_occurred_at = _aware(request.last_occurred_at)
        if last_occurred_at > _aware(existing.last_occurred_at):
            existing.last_occurred_at = last_occurred_at
        await database_session.commit()
        return SubmittedErrorReport(error_report_id=error_report_id, stored_now=False)
    occurred_at = _aware(request.occurred_at)
    record = ErrorReportRecord(
        error_report_id=error_report_id,
        occurred_at=occurred_at,
        last_occurred_at=max(occurred_at, _aware(request.last_occurred_at)),
        occurrence_count=request.occurrence_count,
        plane=request.plane,
        domain=request.domain,
        operation=request.operation,
        error=ErrorDetailView(
            code=request.error_code,
            message=request.error_message,
            retryable=False,
            context=dict(request.error_context),
        ),
        exception_class_name=request.exception_class_name,
        source_file=request.source_file,
        source_function=request.source_function,
        source_line=request.source_line,
        involved_object_ids=dict(request.involved_object_ids),
        # A browser's or the command line's report is the signed-in person's: it names
        # them and where they were, as a report of a request they made does. A service
        # account's names nobody.
        username=submitter.username if request.plane in PERSON_SUBMITTING_PLANES else None,
        client_ip=(
            source_address_of(http_request)
            if request.plane in PERSON_SUBMITTING_PLANES
            else None
        ),
        package_location=PackageLocation.CONTROL_PLANE,
    )
    await store_submitted_error_report(
        record,
        [(submitted.name, submitted.description, submitted.text) for submitted in request.files],
    )
    return SubmittedErrorReport(error_report_id=error_report_id, stored_now=True)
