"""The active root certificate for tests that only need one to exist (the agent access
instructions carry it). Its text is not a certificate, so it can never be taken for a
real one; tests of the certificate authority make real roots themselves."""

import uuid
from datetime import UTC, datetime, timedelta

from control_plane.models import CertificateAuthorityRow

ROOT_CERTIFICATE_PEM = (
    "-----BEGIN CERTIFICATE-----\n"
    "X19fcHJvYmVfX18gcm9vdCBjZXJ0aWZpY2F0ZQ==\n"
    "-----END CERTIFICATE-----\n"
)


async def add_active_root(sessions) -> None:
    """Store the active root certificate."""
    now = datetime.now(UTC)
    async with sessions() as database_session:
        database_session.add(
            CertificateAuthorityRow(
                certificate_authority_id=uuid.uuid4(),
                common_name="___probe___ root",
                certificate_pem=ROOT_CERTIFICATE_PEM,
                sha256_fingerprint="0" * 64,
                encrypted_private_key="___probe___",
                state="active",
                not_valid_before=now,
                not_valid_after=now + timedelta(days=1),
                created_at=now,
            )
        )
        await database_session.commit()
