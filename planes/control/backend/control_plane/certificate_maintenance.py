"""The periodic certificate bookkeeping every control-plane backend instance runs.

Each pass, every ``CERTIFICATE_MAINTENANCE_INTERVAL_SECONDS``:

- **the root rotation's last step**: the retiring root leaves the trust bundle once no
  certificate it issued is still needed (``certificate_authority.retire_root_when_superseded``:
  every inference node renewed from the new root, and every edge proxy certificate was
  reissued from it);
- **the issued-certificates invariant**: every party holds at most one valid
  certificate (``certificate_authority.issued_certificate_invariant_violations``); a
  violation writes one error report, so the control plane reports such a defect itself
  instead of waiting for someone to notice the list on the Configuration page.

Two instances running a pass at once write the same values. A failed pass is logged
with its complete reason and the next one runs on schedule.
"""

import asyncio
import logging

from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.certificate_authority import (
    issued_certificate_invariant_violations,
    retire_root_when_superseded,
)
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports import record_error_report

logger = logging.getLogger("uvicorn.error")

#: How often each control-plane backend instance runs a pass.
CERTIFICATE_MAINTENANCE_INTERVAL_SECONDS = 60.0

#: The error code of the report written when ``issued_certificates`` holds more valid
#: certificates for one party than the rules allow.
ISSUED_CERTIFICATES_INVARIANT_CODE = "issued-certificates-invariant-violated"

#: The violations this process already reported: a pass runs every 60 seconds, the same
#: as the error reports' coalescing window, so a violation that persists is reported
#: once per process (and once more when its count changes), never every pass.
_reported_invariant_violations: set[tuple[object, ...]] = set()


async def report_issued_certificate_invariant_violations(
    database_session: AsyncSession,
) -> list[str]:
    """Check that every party holds at most one valid certificate and write one error
    report per violating party when not. A violation that persists is reported once.
    Returns the ids of the reports written."""
    violations = await issued_certificate_invariant_violations(database_session)
    report_ids: list[str] = []
    for violation in violations:
        key = (
            violation.certificate_kind,
            violation.endpoint,
            violation.inference_node_id,
            frozenset(violation.subject_alternative_names),
            violation.count,
        )
        if key in _reported_invariant_violations:
            continue
        _reported_invariant_violations.add(key)
        party = (
            f"endpoint {violation.endpoint}"
            if violation.certificate_kind == "server"
            else f"inference node {violation.inference_node_id}"
        )
        message = (
            f"{violation.count} valid certificates exist for {party} "
            f"({', '.join(violation.subject_alternative_names)}); at most one may. A "
            "certificate was issued without revoking the one it replaced."
        )
        logger.error("Certificate records are inconsistent: %s", message)
        involved = {"certificate_kind": violation.certificate_kind}
        if violation.endpoint is not None:
            involved["endpoint"] = violation.endpoint
        if violation.inference_node_id is not None:
            involved["inference_node_id"] = str(violation.inference_node_id)
        report_ids.append(
            await record_error_report(
                domain="certificates",
                operation="certificate maintenance: check issued certificates",
                error=ErrorDetailView(
                    code=ISSUED_CERTIFICATES_INVARIANT_CODE,
                    message=message,
                    retryable=False,
                    context={"count": str(violation.count)},
                ),
                exception=None,
                involved_object_ids=involved,
                request_capture=None,
                authenticated_user_id=None,
                client_ip=None,
            )
        )
    return report_ids


async def run_certificate_maintenance_pass(
    database_sessions: async_sessionmaker[AsyncSession],
) -> None:
    """One pass: retire a superseded root, then check the invariant."""
    async with database_sessions() as database_session:
        if await retire_root_when_superseded(database_session):
            await database_session.commit()
            logger.info(
                "The previous root certificate is retired: every certificate it issued "
                "has been replaced by one from the new root"
            )
        await report_issued_certificate_invariant_violations(database_session)


async def _run_forever(database_sessions: async_sessionmaker[AsyncSession]) -> None:
    while True:
        try:
            await run_certificate_maintenance_pass(database_sessions)
        except Exception as error:  # noqa: BLE001 -- last-resort cycle guard, reason kept
            logger.exception(
                "The certificate maintenance pass failed (%s: %s); the next pass runs "
                "in %.0f seconds",
                type(error).__name__,
                error,
                CERTIFICATE_MAINTENANCE_INTERVAL_SECONDS,
            )
        await asyncio.sleep(CERTIFICATE_MAINTENANCE_INTERVAL_SECONDS)


def start_certificate_maintenance_runner(
    database_sessions: async_sessionmaker[AsyncSession],
) -> asyncio.Task[None]:
    """Start the periodic pass as a lifespan task."""
    return asyncio.create_task(
        _run_forever(database_sessions), name="certificate-maintenance-runner"
    )
