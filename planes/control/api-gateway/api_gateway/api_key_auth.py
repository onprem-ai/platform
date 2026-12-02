"""Checking API gateway keys against an in-memory copy of the table the control plane writes.

The control plane owns the API gateway key lifecycle and PostgreSQL remains authoritative;
this module holds a snapshot of ``api_gateway_keys`` in memory and refreshes it from
PostgreSQL once a second (``KEY_TABLE_REFRESH_INTERVAL_SECONDS``). A request is
checked against the snapshot: hash the presented secret, look the digest up, answer
with the key's name -- the principal every per-key metric label carries. Each
snapshot entry is a full record (id, name, digest, revoked_at), so a future
attribute -- a per-key rate limit, a scope -- is a field on the record, not a
redesign.

What the refresh buys and what it costs, stated plainly: the request path no longer
waits on a database round-trip, and a change in the control plane -- a new key, a
revocation, a regenerate -- reaches every gateway instance within about one refresh
interval, not on the very next request. When a refresh fails, the last good
snapshot keeps serving while it is fresher than ``KEY_TABLE_MAX_STALE_SECONDS``,
so a brief database blip does not lock every client out; beyond that threshold
``check`` raises ``ApiKeyDatabaseUnavailable`` and the request is refused, because
a key table this gateway cannot vouch for is a gateway that cannot authenticate.
The first snapshot is part of startup: a gateway that cannot read its key table
once does not come up.

Only the digest travels: the control plane stores SHA-256 of the secret, and this
module hashes what the client presented and looks that up. The secret itself never
reaches a log line here, and the connection string is never logged either -- it
carries credentials, and the redaction rule does not stop applying because it is a
URL.

The digest's spelling is a cross-plane contract, not shared code: lowercase hex
SHA-256 of the UTF-8 secret, stated in the control plane's ``hash_api_gateway_key``
docstring and here. A test on each side pins it, because a digest computed two
ways is a key nobody can use.
"""

from __future__ import annotations

import asyncio
import hashlib
import logging
import uuid
from datetime import UTC, datetime, timedelta
from enum import Enum
from pathlib import Path
from urllib.parse import quote, urlsplit, urlunsplit

import asyncpg
from pydantic import BaseModel, ConfigDict

from api_gateway.error_reports import FailureStreak

logger = logging.getLogger("uvicorn.error")

#: Every row of the key table, once per refresh. The table is small and the
#: control plane owns its size; a refresh is one cheap query, not one per request.
_REFRESH_QUERY = (
    "SELECT api_gateway_key_id, name, key_digest, revoked_at FROM api_gateway_keys"
)

#: How often the in-memory snapshot is replaced from PostgreSQL.
KEY_TABLE_REFRESH_INTERVAL_SECONDS = 1.0

#: How stale the snapshot may be while refreshes fail before authentication
#: refuses rather than serve a key table the gateway cannot vouch for. Long
#: enough that a database restart -- the common blip -- rides through; short
#: enough that a real outage fails closed within half a minute.
KEY_TABLE_MAX_STALE_SECONDS = 30.0

_STRICT_FROZEN = ConfigDict(extra="forbid", frozen=True, strict=True)


class ApiKeyRecord(BaseModel):
    """One API gateway key as the gateway holds it in memory.

    The record is the extension point for per-key attributes: anything a future
    needs -- a rate limit, a scope, an owner -- is a field here, populated by the
    refresh query, visible to ``check`` without touching the request path.
    """

    model_config = _STRICT_FROZEN

    api_gateway_key_id: uuid.UUID
    name: str
    key_digest: str
    revoked_at: datetime | None


class ApiKeyCheck(str, Enum):
    """What became of one presented secret."""

    VALID = "valid"
    INVALID = "invalid"
    REVOKED = "revoked"


class ApiKeyCheckOutcome:
    """One check's answer: the verdict, plus the key's name when it was valid."""

    def __init__(self, check: ApiKeyCheck, *, key_name: str | None = None) -> None:
        self.check = check
        self.key_name = key_name


VALID_API_KEY = ApiKeyCheckOutcome(ApiKeyCheck.VALID)
INVALID_API_KEY = ApiKeyCheckOutcome(ApiKeyCheck.INVALID)
REVOKED_API_KEY = ApiKeyCheckOutcome(ApiKeyCheck.REVOKED)


def hash_presented_api_key(secret: str) -> str:
    """The digest of a presented secret, as both planes spell it (see module docstring)."""
    return hashlib.sha256(secret.encode("utf-8")).hexdigest()


#: The PostgreSQL role the API gateway connects as: read-only, granted exactly the
#: columns it reads by the control plane's init step
#: (control_plane/api_gateway_database_role.py). Never the database owner.
API_GATEWAY_DATABASE_ROLE = "onprem_ai_api_gateway"


def api_gateway_database_url(raw: str, password: str) -> str:
    """The URL the gateway connects with: ``API_GATEWAY_DATABASE_URL`` (host, port and
    database, no credentials) with the gateway's role and the password from its secret
    file. A URL this process could not use, or one that carries credentials of its own,
    is refused at startup.

    Checked once rather than per refresh because a bad URL means every refresh fails the
    same way for hours. The result carries the password, which is why it is never logged.
    """
    try:
        parsed = urlsplit(raw)
    except ValueError as error:
        raise ValueError(f"API_GATEWAY_DATABASE_URL is not a valid URL: {error}") from error
    if parsed.scheme not in {"postgres", "postgresql"}:
        raise ValueError(
            f"API_GATEWAY_DATABASE_URL must be a postgres:// or postgresql:// URL, not "
            f"{parsed.scheme!r}"
        )
    if not parsed.hostname:
        raise ValueError("API_GATEWAY_DATABASE_URL must name a host")
    if not parsed.path or parsed.path == "/":
        raise ValueError("API_GATEWAY_DATABASE_URL must name a database")
    if parsed.username is not None or parsed.password is not None:
        raise ValueError(
            "API_GATEWAY_DATABASE_URL must carry no user and no password: the API gateway "
            f"connects as its own read-only role {API_GATEWAY_DATABASE_ROLE}, with the "
            "password from API_GATEWAY_DATABASE_PASSWORD_FILE"
        )
    if not password:
        raise ValueError("the API gateway's database password file is empty")
    netloc = (
        f"{quote(API_GATEWAY_DATABASE_ROLE, safe='')}:{quote(password, safe='')}@{parsed.netloc}"
    )
    return urlunsplit((parsed.scheme, netloc, parsed.path, parsed.query, parsed.fragment))


def read_api_gateway_database_password(path: str) -> str:
    """The password of the gateway's database role, from the secret file the orchestrator
    mounts. Refused with the path and the reason when it cannot be read."""
    try:
        value = Path(path).read_text(encoding="utf-8").strip()
    except OSError as error:
        raise ValueError(
            f"could not read the API gateway's database password from {path} "
            f"({type(error).__name__}): {error}"
        ) from error
    if not value:
        raise ValueError(f"the API gateway's database password file {path} is empty")
    return value


class PostgresApiKeyTable:
    """The API gateway key table in memory, refreshed from PostgreSQL once a second.

    ``check`` answers from the snapshot without touching the database; the
    refresh task keeps the snapshot at most one interval old while PostgreSQL
    answers, and ``ApiKeyDatabaseUnavailable`` takes over when it has not
    answered for longer than the staleness threshold. The snapshot is replaced
    whole (build the new mapping, then one reference swap), so a concurrent
    ``check`` sees the old table or the new one, never a half of either.
    """

    def __init__(
        self,
        *,
        database_url: str,
        refresh_interval_seconds: float = KEY_TABLE_REFRESH_INTERVAL_SECONDS,
        max_stale_seconds: float = KEY_TABLE_MAX_STALE_SECONDS,
    ) -> None:
        self._database_url = database_url
        self._refresh_interval_seconds = refresh_interval_seconds
        self._max_stale = timedelta(seconds=max_stale_seconds)
        self._pool: any | None = None
        self._records: dict[str, ApiKeyRecord] | None = None
        self._refreshed_at: datetime | None = None
        self._consecutive_refresh_failures = 0
        self._failure_streak = FailureStreak(
            domain="api-gateway-key-table", operation="refresh the API gateway key table"
        )
        self._refresh_task: asyncio.Task[None] | None = None

    @property
    def host_for_logging(self) -> str:
        """The host alone, for the startup line. Never the credentials."""
        return urlsplit(self._database_url).netloc.rpartition("@")[2] or "<unparsed>"

    async def start(self) -> None:
        """Create the pool, take the first snapshot, and start the refresh loop.

        The first snapshot is part of startup on purpose: a gateway that cannot
        read its key table once must not come up serving, and the reason belongs
        in the startup log exactly once, not in every request.
        """
        try:
            self._pool = await asyncpg.create_pool(
                self._database_url, min_size=1, max_size=2, command_timeout=5.0
            )
        except Exception as error:
            raise RuntimeError(
                f"The API gateway could not connect to its API gateway key database "
                f"({type(error).__name__}): {error}"
            ) from error
        try:
            await self._refresh_once()
        except Exception as error:
            await self.aclose()
            raise RuntimeError(
                f"The API gateway could not read its API gateway key table once at startup "
                f"({type(error).__name__}): {error}"
            ) from error
        self._refresh_task = asyncio.create_task(
            self._refresh_loop(), name="api-gateway-key-table-refresh"
        )

    async def aclose(self) -> None:
        if self._refresh_task is not None:
            self._refresh_task.cancel()
            try:
                await self._refresh_task
            except asyncio.CancelledError:
                pass
            self._refresh_task = None
        if self._pool is not None:
            await self._pool.close()
            self._pool = None

    async def _refresh_loop(self) -> None:
        while True:
            await asyncio.sleep(self._refresh_interval_seconds)
            try:
                await self._refresh_once()
            except asyncio.CancelledError:
                raise
            except Exception as error:  # noqa: BLE001 -- any refresh failure keeps the loop alive; the reason is preserved verbatim below
                self._consecutive_refresh_failures += 1
                message = (
                    f"Could not refresh the API gateway key table ({type(error).__name__}): "
                    f"{error} -- serving the snapshot taken at "
                    f"{self._refreshed_at.isoformat() if self._refreshed_at else '<never>'}"
                )
                self._failure_streak.failed(message, error)
            else:
                self._failure_streak.succeeded()
                if self._consecutive_refresh_failures > 0:
                    logger.info(
                        "The API gateway key table refreshed again after %d failed attempt(s)",
                        self._consecutive_refresh_failures,
                    )
                self._consecutive_refresh_failures = 0

    async def _refresh_once(self) -> None:
        """Replace the in-memory snapshot with every row the table holds."""
        rows = await self._pool.fetch(_REFRESH_QUERY)
        records = {
            row["key_digest"]: ApiKeyRecord(
                api_gateway_key_id=row["api_gateway_key_id"],
                name=row["name"],
                key_digest=row["key_digest"],
                revoked_at=row["revoked_at"],
            )
            for row in rows
        }
        # Whole-snapshot swap: readers see the previous table or this one.
        self._records = records
        self._refreshed_at = datetime.now(UTC)

    async def check(self, presented_key: str) -> ApiKeyCheckOutcome:
        """One presented secret against the snapshot.

        The work is bounded and in memory, so an ``async def`` performs it
        inline: the awaitable shape is the interface every caller and test
        already has, not a database wait. Raises ``ApiKeyDatabaseUnavailable``
        when no snapshot is fresh enough to vouch for -- a gateway that cannot
        ask its key table cannot authenticate, and guessing either way would
        either lock out every client or let in every key at once.
        """
        refreshed_at = self._refreshed_at
        if (
            refreshed_at is None
            or self._records is None
            or datetime.now(UTC) - refreshed_at > self._max_stale
        ):
            raise ApiKeyDatabaseUnavailable(
                "the API gateway key table is not fresh enough to authenticate with "
                f"(last refreshed {refreshed_at.isoformat() if refreshed_at else '<never>'})"
            )
        record = self._records.get(hash_presented_api_key(presented_key))
        if record is None:
            return INVALID_API_KEY
        if record.revoked_at is not None:
            return REVOKED_API_KEY
        return ApiKeyCheckOutcome(ApiKeyCheck.VALID, key_name=record.name)


class ApiKeyDatabaseUnavailable(RuntimeError):
    """The key table could not be refreshed recently enough; the request is
    refused with 503, never waved through."""
