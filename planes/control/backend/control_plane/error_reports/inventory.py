"""The payload of the ``error_report_inventory`` channel (docs/architecture/error-reports.md, "Operator surfaces")."""

from datetime import UTC, datetime

from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.error_reports.domain import ErrorReportView
from control_plane.error_reports.store import list_error_reports

INVENTORY_MAXIMUM_ROWS = 200


class ErrorReportInventorySnapshot(BaseModel):
    """``generated_at`` beside the rows, as every other inventory on this plane has."""

    model_config = ConfigDict(extra="forbid", strict=True)

    generated_at: datetime
    error_reports: list[ErrorReportView]


async def build_error_report_inventory(
    database_session: AsyncSession,
) -> ErrorReportInventorySnapshot:
    """The latest 200 error reports, newest first."""
    return ErrorReportInventorySnapshot(
        generated_at=datetime.now(UTC),
        error_reports=await list_error_reports(
            database_session, page_size=INVENTORY_MAXIMUM_ROWS
        ),
    )
