"""The certificate expiry series: what the certificate expiry alerts read.

The control plane renews every certificate it issues itself, except the ones it cannot:
its root (rotated by an administrator), and an uploaded or provisioned certificate
(renewed by whoever gave it). For each of those it writes one sample per cycle,
``onprem_ai_control_plane_certificate_not_valid_after_seconds``, the certificate's expiry as Unix
seconds, beside the inference node liveness series and in the same push
(``node_liveness_series``). The rules in ``alert-rules/certificates.yaml`` fire 30 days
and 7 days before it.

Labels: ``certificate`` (``root`` or ``public``: an uploaded or provisioned certificate a
client-facing surface presents), ``endpoint`` (the surface, ``edge-control-plane`` or
``edge-inference-api``; empty for the root), ``source`` (``issued`` for the root,
``uploaded`` or ``provisioned``) and ``sha256_fingerprint``. A certificate taken out of
service stops being written, and its alert resolves.

Every control-plane backend instance writes the same samples from the same rows, so
several instances only ever push agreeing values. A sample is a trend and alert point,
never the record: PostgreSQL holds the certificates.
"""

from datetime import UTC, datetime

from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.certificate_authority import PUBLIC_CERTIFICATE_SOURCES
from control_plane.models import CertificateAuthorityRow, IssuedCertificateRow

SERIES = "onprem_ai_control_plane_certificate_not_valid_after_seconds"


class CertificateExpiry(BaseModel):
    """One certificate the control plane cannot renew itself, and when it expires."""

    model_config = ConfigDict(extra="forbid", strict=True)

    certificate: str
    endpoint: str
    source: str
    sha256_fingerprint: str
    not_valid_after: datetime


async def read_certificate_expiries(database_session: AsyncSession) -> list[CertificateExpiry]:
    """The trusted roots and every uploaded or provisioned certificate in use."""
    expiries = [
        CertificateExpiry(
            certificate="root",
            endpoint="",
            source="issued",
            sha256_fingerprint=root.sha256_fingerprint,
            not_valid_after=root.not_valid_after,
        )
        for root in await database_session.scalars(
            select(CertificateAuthorityRow)
            .where(CertificateAuthorityRow.state.in_(("active", "retiring")))
            .order_by(CertificateAuthorityRow.created_at)
        )
    ]
    expiries += [
        CertificateExpiry(
            certificate="public",
            endpoint=row.endpoint or "",
            source=row.source,
            sha256_fingerprint=row.sha256_fingerprint,
            not_valid_after=row.not_valid_after,
        )
        for row in await database_session.scalars(
            select(IssuedCertificateRow)
            .where(
                IssuedCertificateRow.source.in_(PUBLIC_CERTIFICATE_SOURCES),
                IssuedCertificateRow.revoked_at.is_(None),
            )
            .order_by(IssuedCertificateRow.endpoint)
        )
    ]
    return expiries


def _as_utc(value: datetime) -> datetime:
    return value if value.tzinfo is not None else value.replace(tzinfo=UTC)


def certificate_expiry_lines(expiries: list[CertificateExpiry]) -> list[str]:
    """One text-exposition line per certificate, without the trailing timestamp."""
    return [
        f'{SERIES}{{certificate="{expiry.certificate}",endpoint="{expiry.endpoint}",'
        f'source="{expiry.source}",sha256_fingerprint="{expiry.sha256_fingerprint}"}} '
        f"{int(_as_utc(expiry.not_valid_after).timestamp())}"
        for expiry in expiries
    ]
