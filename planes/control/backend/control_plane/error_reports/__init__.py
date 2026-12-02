"""Error reports on the control plane (docs/architecture/error-reports.md).

The package's public names; the router lives in ``commands`` and is included by
``control_plane.main`` like every other router.
"""

from control_plane.error_reports.domain import (
    CONTROL_PLANE_PLANE,
    INFERENCE_NODE_PLANE,
    OPERATOR_COMMAND_REFUSED_CODE,
    UNEXPECTED_EXCEPTION_CODE,
    ErrorReportPackageFileView,
    ErrorReportRecord,
    ExpectedWaitRefusal,
    ErrorReportResponse,
    ErrorReportView,
    PackageLocation,
    PackageState,
    RequestCapture,
    coalescing_key,
    new_error_report_id,
)
from control_plane.error_reports.seed import (
    configure_error_reports,
    drain_seed_tasks,
    record_error_report,
    render_stack_frames,
)

__all__ = [
    "CONTROL_PLANE_PLANE",
    "INFERENCE_NODE_PLANE",
    "OPERATOR_COMMAND_REFUSED_CODE",
    "UNEXPECTED_EXCEPTION_CODE",
    "ErrorReportPackageFileView",
    "ErrorReportRecord",
    "ExpectedWaitRefusal",
    "ErrorReportResponse",
    "ErrorReportView",
    "PackageLocation",
    "PackageState",
    "RequestCapture",
    "coalescing_key",
    "configure_error_reports",
    "drain_seed_tasks",
    "new_error_report_id",
    "record_error_report",
    "render_stack_frames",
]
