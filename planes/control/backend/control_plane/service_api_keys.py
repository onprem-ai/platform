"""The control plane's own API gateway service keys.

The control plane sends requests through the API gateway as a client -- the
smoke test's verification requests, the playground's -- and the gateway
authenticates every request with an API gateway key, so the control plane needs keys
of its own. They are ordinary ``api_gateway_keys`` rows (the gateway reads
that table and knows nothing about who created a row), created by the seeded
**system user** and named ``service-<service>`` so this module finds exactly
its own rows.

The secret is stored the same way an operator's opt-in stored copy is: an
AES-GCM ciphertext under the config encryption secret, revealable by the
administrator reveal command like any other key. The key is therefore
**stable across restarts** -- the manager decrypts and reuses it at startup,
and only creates a fresh key when no row or no stored copy exists.
``rotate`` replaces a service's key on demand; it is the primitive a timed
rotator calls later.
"""

import logging
from datetime import UTC, datetime
from typing import Final

import sqlalchemy as sa
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.api_gateway_keys import (
    _decrypt_api_gateway_key_secret,
    _encrypt_api_gateway_key_secret,
    generate_api_gateway_key,
)
from control_plane.log_expectations import log_expected_exception
from control_plane.models import (
    SYSTEM_USER_ID,
    SYSTEM_USERNAME,
    ApiGatewayKeyRow,
    UserRoleRow,
    UserRow,
)
from control_plane.permissions import Role

logger = logging.getLogger("uvicorn.error")

#: Every service key this control plane holds. A new service registers its
#: name here and its key is ensured at startup; nothing else changes.
SERVICE_API_KEYS: Final = (
    "smoke-test",
    "playground",
    # The DevOps agent's model calls (control_plane.devops_agent).
    "devops-agent",
    # The capability tests' requests to a deployed model (control_plane.capability_tests).
    "capability-test",
)


def service_api_key_name(service: str) -> str:
    """How a service's key row is named: unique, and this module's to find."""
    return f"service-{service}"


async def _ensure_system_user(database_session: AsyncSession) -> None:
    """The seeded system account, the creator of every service key.

    Idempotent by username: a second startup finds it already there. A service
    account with the Viewer role, which changes nothing: it exists so that
    attribution never has a NULL, never to act.
    """
    existing = await database_session.scalar(
        sa.select(UserRow).where(UserRow.username == SYSTEM_USERNAME)
    )
    if existing is not None:
        return
    database_session.add(
        UserRow(
            user_id=SYSTEM_USER_ID,
            username=SYSTEM_USERNAME,
            email=None,
            password_hash=None,
            is_active=True,
            account_kind="service-account",
            created_at=datetime.now(UTC),
        )
    )
    await database_session.flush()
    database_session.add(UserRoleRow(user_id=SYSTEM_USER_ID, role=Role.VIEWER.value))
    await database_session.commit()


class ServiceApiKeyManager:
    """Holds the control plane's service keys, one per service, stable across restarts.

    ``ensure_service_keys`` runs at startup: for each service in
    ``SERVICE_API_KEYS`` it looks up the key row by name and, when the stored
    copy decrypts, reuses that secret; otherwise it creates a fresh key with
    a stored copy. ``key_for`` returns the plaintext for a service.
    ``rotate`` replaces one service's key -- the primitive a timed rotator
    calls later; nothing calls it yet.
    """

    def __init__(self) -> None:
        self._secrets: dict[str, str] = {}

    def key_for(self, service: str) -> str:
        """The plaintext key of one service; raises when it was never created."""
        secret = self._secrets.get(service)
        if secret is None:
            raise RuntimeError(
                f"The control plane holds no service API gateway key for {service!r}; "
                "ensure_service_keys has not run or the service is unknown"
            )
        return secret

    async def ensure_service_keys(
        self, session_factory: async_sessionmaker[AsyncSession]
    ) -> None:
        """Ensure every service's key exists and is usable; self-guarding.

        A failure is logged with its complete reason and never blocks
        startup -- the feature that uses a missing key reports it itself
        when it tries to use it.
        """
        for service in SERVICE_API_KEYS:
            try:
                await self._ensure_key(service, session_factory)
            except Exception as exc:  # noqa: BLE001 -- startup guard, reason kept
                log_expected_exception(
                    "Ensuring the %s service API gateway key failed (%s): %s; the feature "
                    "that uses it will report the missing key itself",
                    service,
                    type(exc).__name__,
                    exc,
                )

    async def _ensure_key(
        self, service: str, session_factory: async_sessionmaker[AsyncSession]
    ) -> None:
        async with session_factory() as database_session:
            await _ensure_system_user(database_session)
            row = await database_session.scalar(
                sa.select(ApiGatewayKeyRow).where(
                    ApiGatewayKeyRow.name == service_api_key_name(service)
                )
            )
            if row is not None and row.encrypted_secret_value is not None:
                secret = _decrypt_api_gateway_key_secret(row.encrypted_secret_value)
                self._secrets[service] = secret
                logger.info(
                    "Reusing the stored %s service API gateway key", service
                )
                return
            # No row, or no stored copy: a fresh key replaces whatever is
            # there, with a stored copy this time.
            await self._write_key(database_session, service)
            logger.info("Created the %s service API gateway key", service)

    async def rotate(
        self, service: str, session_factory: async_sessionmaker[AsyncSession]
    ) -> str:
        """Replace one service's key with a fresh secret, stored, and hold it.

        Returns the new plaintext; callers other than the manager itself have
        no reason to keep it (the reveal command reads the stored copy).
        """
        if service not in SERVICE_API_KEYS:
            raise ValueError(
                f"{service!r} is not a registered service API gateway key; the "
                f"services are {', '.join(SERVICE_API_KEYS)}"
            )
        async with session_factory() as database_session:
            await _ensure_system_user(database_session)
            await self._write_key(database_session, service)
        logger.info("Rotated the %s service API gateway key", service)
        return self._secrets[service]

    async def _write_key(
        self, database_session: AsyncSession, service: str
    ) -> None:
        """Delete this service's row and write a fresh one with a stored copy."""
        secret, prefix, digest = generate_api_gateway_key()
        encrypted = _encrypt_api_gateway_key_secret(secret)
        await database_session.execute(
            sa.delete(ApiGatewayKeyRow).where(
                ApiGatewayKeyRow.name == service_api_key_name(service)
            )
        )
        database_session.add(
            ApiGatewayKeyRow(
                name=service_api_key_name(service),
                key_prefix=prefix,
                key_digest=digest,
                encrypted_secret_value=encrypted,
                created_by_user_id=SYSTEM_USER_ID,
                created_at=datetime.now(UTC),
            )
        )
        await database_session.commit()
        self._secrets[service] = secret
