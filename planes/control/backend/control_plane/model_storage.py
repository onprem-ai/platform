"""Model storage brokering: resolve inference-node storage requests at the license server.

Inference nodes never hold the OnPrem AI license key. They send ``ModelStorageRequest``
messages over the management stream; this module resolves them against the license
server and answers with ``ModelStorageResponse`` messages carrying file listings or
short-lived signed URLs. Signed URLs are returned to the requesting node only; they are
never logged or persisted here.

The license key is optional. Public models download without one: with no key stored,
the request carries no ``Authorization`` header and the license server answers it
anonymously. A stored key is always sent, and when the license server refuses it
(malformed or unknown), the refusal reaches the operator as a wrong key; the broker
never retries without it, so a wrong key is never hidden behind an anonymous download.

The license-server client (``ModelStorageClient``) and the error-detail helpers are
adapted from ``opai_models.client`` and ``opai_models.errors`` in
onprem-ai/model-downloader (Apache-2.0), revision f9e2a6707c3f34b405116ca9045837af8a86cf12,
rewritten with strict Pydantic models and this repository's typed exceptions so that the
control plane does not depend on that package's private API.
"""

import asyncio
import json
import logging
import re
import traceback
import urllib.parse
from collections.abc import Awaitable, Callable
from datetime import datetime
from typing import Any

import httpx
from google.protobuf.timestamp_pb2 import Timestamp
from pydantic import BaseModel, ConfigDict, Field, ValidationError, field_validator
from sqlalchemy.ext.asyncio import async_sessionmaker

from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.build_version import CONTROL_PLANE_DISTRIBUTION_NAME, installed_build_version
from control_plane.config import Settings
from control_plane.license_keys import read_decrypted_license_key
from control_plane.outbound_http import (
    AsyncHttpClient,
    certificate_failure_layout,
    external_http_client,
)
from control_plane.redaction import redact_text
from control_plane.log_expectations import log_expected_exception
from control_plane.smoke_test_failures import operator_message

logger = logging.getLogger("uvicorn.error")

# The stored license key, or None when none is stored (an anonymous request).
LicenseKeyProvider = Callable[[], Awaitable[str | None]]

_URL_PATTERN = re.compile(r"https?://\S+", flags=re.IGNORECASE)
_HTTP_ERROR_DETAIL_FIELDS = ("detail", "message", "error")
_TRANSIENT_HTTP_STATUSES = frozenset({408, 429, 500, 502, 503, 504})
_LOOPBACK_HOSTS = frozenset({"127.0.0.1", "::1", "localhost"})
# The license server's answers to a supplied key it does not accept: 400 for a key whose
# checksum fails, 403 for a key it does not know. An anonymous request never gets these.
_LICENSE_KEY_REFUSED_STATUSES = frozenset({400, 403})

LICENSE_KEY_REFUSED_MESSAGE = (
    "The license server refused the license key stored on the control plane "
    "(HTTP {status_code}: {detail}). Check the key under Configuration → General → "
    "License Key: correct it, or clear it to download public models without a key. "
    "Then retry the download."
)


# --------------------------------------------------------------------------------------
# Errors
# --------------------------------------------------------------------------------------


class ModelStorageError(Exception):
    """Base class for operator-facing model storage failures; messages are sanitized."""


class ModelStorageTransientError(ModelStorageError):
    """The license server or network failed temporarily; the request may be retried."""


class ModelStorageRequestError(ModelStorageError):
    """The license server rejected the request or answered unusably; retrying will not help."""


class LicenseKeyRefusedError(ModelStorageError):
    """The license server refused the stored license key (malformed or unknown).

    Never answered by retrying without the key: the operator stored a key, and a key the
    license server does not accept is the operator's to correct or clear.
    """

    def __init__(self, status_code: int, detail: str | None) -> None:
        super().__init__(
            LICENSE_KEY_REFUSED_MESSAGE.format(
                status_code=status_code, detail=detail or "no reason given"
            )
        )
        self.status_code = status_code


# --------------------------------------------------------------------------------------
# Error-detail sanitisation (adapted from opai_models.errors)
# --------------------------------------------------------------------------------------


def sanitize_error_detail(value: object, maximum: int = 1000) -> str:
    """Retain diagnostic text while removing signed URLs, bearer tokens, and license keys.

    Model storage URLs are pre-signed in full, so the whole URL goes rather than only its
    signature parameters; everything else is the shared redactor of ``control_plane.redaction``.
    """
    message = str(value or "unspecified failure")
    message = _URL_PATTERN.sub("[URL REDACTED]", message)
    return redact_text(message)[:maximum]


def extract_http_error_detail(body: bytes, maximum: int = 1000) -> str | None:
    """Extract bounded operator detail from a JSON or plain-text HTTP error response."""
    if not body:
        return None
    decoded = body[:maximum].decode("utf-8", errors="replace").strip()
    if not decoded:
        return None
    try:
        payload: Any = json.loads(decoded)
    except json.JSONDecodeError:
        return sanitize_error_detail(decoded, maximum)
    if isinstance(payload, dict):
        for field_name in _HTTP_ERROR_DETAIL_FIELDS:
            field_value = payload.get(field_name)
            if isinstance(field_value, str) and field_value.strip():
                return sanitize_error_detail(field_value.strip(), maximum)
    return sanitize_error_detail(decoded, maximum)


# --------------------------------------------------------------------------------------
# Path validation (same rules the inference node applies before touching storage)
# --------------------------------------------------------------------------------------


def _has_control_characters(value: str) -> bool:
    return any(ord(character) < 32 or ord(character) == 127 for character in value)


def validate_model_storage_directory_name(directory_name: str) -> str:
    """A directory name in OnPrem AI model storage: one safe path component, the
    repository's whole name as the license server stores it
    (``<org>--<model>[--<variant>]``, for example
    ``onprem-ai--olmOCR-bench--pages-200dpi``)."""
    if not directory_name:
        raise ValueError("directory_name must not be empty")
    if directory_name != directory_name.strip():
        raise ValueError(
            f"directory_name {directory_name!r} must not start or end with whitespace"
        )
    if "/" in directory_name or "\\" in directory_name:
        raise ValueError(
            f"directory_name {directory_name!r} must be a single path component and must "
            "not contain '/' or '\\', for example onprem-ai--olmOCR-bench--pages-200dpi"
        )
    if directory_name in {".", ".."} or directory_name.startswith("."):
        raise ValueError(
            f"directory_name {directory_name!r} must not be '.', '..', or a hidden name"
        )
    if _has_control_characters(directory_name):
        raise ValueError(
            f"directory_name {directory_name!r} must not contain control characters or NUL"
        )
    return directory_name


def validate_model_storage_relative_path(value: str, *, field_name: str, prefix: bool) -> str:
    """A model-relative path: no absolute paths, backslashes, control characters, or
    ``.``/``..`` segments. A prefix may end with ``/`` and is normalised to one trailing
    ``/``; a file path must not end with ``/``."""
    if not value:
        raise ValueError(f"{field_name} must not be empty")
    if value.startswith(("/", "\\")):
        raise ValueError(f"{field_name} {value!r} must be relative, not absolute")
    if "\\" in value:
        raise ValueError(f"{field_name} {value!r} must not contain '\\'")
    if _has_control_characters(value):
        raise ValueError(f"{field_name} {value!r} must not contain control characters or NUL")
    normalized = value.rstrip("/") if prefix else value
    if any(segment in {"", ".", ".."} for segment in normalized.split("/")):
        raise ValueError(
            f"{field_name} {value!r} must not contain empty, '.', or '..' path segments"
        )
    if not prefix and value.endswith("/"):
        raise ValueError(f"{field_name} {value!r} must identify a file, not a directory")
    return normalized + "/" if prefix else normalized


class ModelStorageListFilesQuery(BaseModel):
    """A validated ``ModelStorageListFilesRequest``."""

    model_config = ConfigDict(extra="forbid", strict=True)

    directory_name: str
    prefix: str = ""

    @field_validator("directory_name")
    @classmethod
    def _validate_directory_name(cls, value: str) -> str:
        return validate_model_storage_directory_name(value)

    @field_validator("prefix")
    @classmethod
    def _validate_prefix(cls, value: str) -> str:
        if not value:
            return ""
        return validate_model_storage_relative_path(value, field_name="prefix", prefix=True)


class ModelStorageAccessQuery(BaseModel):
    """A validated ``ModelStorageAccessRequest``."""

    model_config = ConfigDict(extra="forbid", strict=True)

    directory_name: str
    relative_path: str

    @field_validator("directory_name")
    @classmethod
    def _validate_directory_name(cls, value: str) -> str:
        return validate_model_storage_directory_name(value)

    @field_validator("relative_path")
    @classmethod
    def _validate_relative_path(cls, value: str) -> str:
        return validate_model_storage_relative_path(
            value, field_name="relative_path", prefix=False
        )


# --------------------------------------------------------------------------------------
# License-server response models
# --------------------------------------------------------------------------------------


class ModelStorageFileEntry(BaseModel):
    """One object in a license-server listing."""

    model_config = ConfigDict(extra="ignore", strict=True)

    relative_path: str = Field(alias="key")
    size_bytes: int = Field(alias="size", ge=0)


class _ModelStorageListingPage(BaseModel):
    model_config = ConfigDict(extra="ignore", strict=True)

    objects: list[ModelStorageFileEntry] | None = None
    prefixes: list[str] | None = None
    next_cursor: str | None = None

    @field_validator("next_cursor", mode="before")
    @classmethod
    def _cursor_to_string(cls, value: object) -> str | None:
        if value is None or value == "":
            return None
        return str(value)


class ModelStorageFileListing(BaseModel):
    """A complete (fully paginated) listing of one directory prefix."""

    model_config = ConfigDict(extra="forbid", strict=True)

    directory_name: str
    prefix: str
    objects: list[ModelStorageFileEntry]
    prefixes: list[str]


class _ModelStorageAccessBody(BaseModel):
    model_config = ConfigDict(extra="ignore", strict=True)

    path: str
    url: str = Field(min_length=1)
    size: int = Field(ge=0)
    source_id: str = Field(min_length=1)
    expires_at: str
    checksums: dict[str, str] = Field(default_factory=dict)
    required_headers: dict[str, str] = Field(default_factory=dict)
    etag: str | None = None
    version_id: str | None = None

    @field_validator("checksums", "required_headers", mode="before")
    @classmethod
    def _none_to_empty_mapping(cls, value: object) -> object:
        return {} if value is None else value

    @field_validator("etag", "version_id", mode="before")
    @classmethod
    def _identifier_to_string(cls, value: object) -> str | None:
        return None if value is None else str(value)


class ModelStorageAccessGrant(BaseModel):
    """Short-lived access to one object. ``url`` is a signed URL: never log or persist it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    relative_path: str
    url: str
    size_bytes: int
    source_id: str
    expires_at: datetime
    checksums: dict[str, str]
    required_headers: dict[str, str]
    etag: str | None
    version_id: str | None

    def __repr__(self) -> str:
        return (
            f"ModelStorageAccessGrant(relative_path={self.relative_path!r}, "
            f"size_bytes={self.size_bytes}, source_id={self.source_id!r}, "
            f"expires_at={self.expires_at.isoformat()}, url='[URL REDACTED]')"
        )

    __str__ = __repr__


def _parse_expires_at(value: str) -> datetime:
    try:
        parsed = datetime.fromisoformat(value)
    except ValueError as exc:
        raise ModelStorageRequestError(
            f"License server returned an unparsable expires_at {value!r}: {exc}"
        ) from exc
    if parsed.tzinfo is None:
        raise ModelStorageRequestError(
            f"License server returned expires_at {value!r} without a UTC offset"
        )
    return parsed


# --------------------------------------------------------------------------------------
# License-server client (adapted from opai_models.client._AsyncLicenseTransport)
# --------------------------------------------------------------------------------------


async def model_storage_http_client(timeout_seconds: float) -> AsyncHttpClient:
    """The license server's model storage pool, built by ``external_http_client``
    (control_plane.outbound_http) for a destination outside the machine: TLS verified
    with the system trust store plus every certificate authority in
    trusted-certificate-authorities/, the operator's proxy taken from the environment."""
    return await external_http_client(
        timeout=httpx.Timeout(timeout_seconds),
        follow_redirects=False,
        headers={
            "Accept": "application/json",
            "User-Agent": f"{CONTROL_PLANE_DISTRIBUTION_NAME}/{installed_build_version()}",
        },
    )


class ModelStorageClient:
    """Resolve listings and signed URLs from the license server over one reusable
    ``httpx.AsyncClient``. The license key is fetched from ``license_provider`` on every
    request so a rotated or cleared key applies immediately and is never cached here; with
    no key stored, the request is sent without an ``Authorization`` header.

    The license server is a destination outside the machine, so the caller builds the
    client with ``model_storage_http_client`` above, whose pool comes from
    ``external_http_client`` (control_plane.outbound_http): TLS is verified with the
    system trust store plus every certificate authority in
    trusted-certificate-authorities/, and the operator's proxy is taken from the
    environment. The client this holds is closed by ``aclose``.
    """

    def __init__(
        self,
        api_url: str,
        license_provider: LicenseKeyProvider,
        *,
        http_client: AsyncHttpClient,
    ) -> None:
        parsed = urllib.parse.urlparse(api_url)
        loopback = parsed.hostname in _LOOPBACK_HOSTS
        if (
            parsed.scheme not in {"http", "https"}
            or not parsed.netloc
            or parsed.username
            or parsed.password
            or (parsed.scheme != "https" and not loopback)
        ):
            raise ModelStorageRequestError(
                "Model storage API URL must be HTTPS without userinfo (plain HTTP is allowed "
                "only for loopback tests)"
            )
        self.api_url = api_url.rstrip("/")
        self._license_provider = license_provider
        self._http_client = http_client

    async def aclose(self) -> None:
        await self._http_client.aclose()


    @staticmethod
    def _encoded(path: str) -> str:
        return "/".join(urllib.parse.quote(part, safe="") for part in path.split("/"))

    def _models_path(self, directory_name: str) -> str:
        """The models route for one directory name."""
        return f"/v1/models/{self._encoded(directory_name)}"

    async def _json(self, path: str) -> dict[str, Any]:
        license_key = await self._license_provider()
        headers = {"Authorization": f"Bearer {license_key}"} if license_key else {}
        try:
            response = await self._http_client.get(self.api_url + path, headers=headers)
        except httpx.RequestError as exc:
            # A certificate this control plane does not trust is the one connection
            # failure an operator fixes on the control plane's machine (issue #350,
            # decision C7): the message is the operator layout -- the certificate
            # failure's Cause lines and Fix steps under this failure's first line,
            # the original error text kept as the last Cause line. Every other
            # connection failure keeps the message it always had.
            certificate_failure = certificate_failure_layout(exc, "The license server")
            if certificate_failure is not None:
                message = operator_message(
                    "Cannot reach the license server.",
                    [
                        certificate_failure.what,
                        *certificate_failure.cause,
                        f"({type(exc).__name__}): {sanitize_error_detail(exc)}",
                    ],
                    certificate_failure.fix,
                )
            else:
                message = (
                    f"Cannot reach the license server ({type(exc).__name__}): "
                    f"{sanitize_error_detail(exc)}"
                )
            raise ModelStorageTransientError(message) from None
        if response.status_code >= 400:
            detail = extract_http_error_detail(response.content)
            if license_key and response.status_code in _LICENSE_KEY_REFUSED_STATUSES:
                raise LicenseKeyRefusedError(response.status_code, detail)
            message = f"License server returned HTTP {response.status_code}"
            if detail:
                message = f"{message}: {detail}"
            if response.status_code in _TRANSIENT_HTTP_STATUSES:
                raise ModelStorageTransientError(message)
            raise ModelStorageRequestError(message)
        try:
            body = response.json()
        except ValueError as exc:
            raise ModelStorageRequestError(
                f"License server returned invalid JSON ({type(exc).__name__}): "
                f"{sanitize_error_detail(exc)}"
            ) from None
        if not isinstance(body, dict):
            raise ModelStorageRequestError(
                "License server returned an invalid response: expected a JSON object, "
                f"got {type(body).__name__}"
            )
        return body

    async def list_page(
        self,
        directory_name: str,
        prefix: str = "",
        *,
        limit: int = 1000,
        cursor: str | None = None,
    ) -> _ModelStorageListingPage:
        query: dict[str, str | int] = {"limit": limit}
        if prefix:
            query["prefix"] = prefix
        if cursor:
            query["cursor"] = cursor
        body = await self._json(
            f"{self._models_path(directory_name)}/files?"
            f"{urllib.parse.urlencode(query)}"
        )
        try:
            return _ModelStorageListingPage.model_validate(body)
        except ValidationError as exc:
            raise ModelStorageRequestError(
                f"License server returned an invalid listing: {sanitize_error_detail(exc)}"
            ) from exc

    async def list_all(
        self, directory_name: str, prefix: str = "", *, limit: int = 1000
    ) -> ModelStorageFileListing:
        """Follow pagination and return one complete listing."""
        query = ModelStorageListFilesQuery(directory_name=directory_name, prefix=prefix)
        objects: list[ModelStorageFileEntry] = []
        prefixes: set[str] = set()
        cursor: str | None = None
        seen_cursors: set[str] = set()
        while True:
            page = await self.list_page(
                query.directory_name, query.prefix, limit=limit, cursor=cursor
            )
            objects.extend(page.objects or [])
            prefixes.update(page.prefixes or [])
            cursor = page.next_cursor
            if not cursor:
                break
            if cursor in seen_cursors:
                raise ModelStorageRequestError(
                    "License server repeated a pagination cursor; the listing cannot complete"
                )
            seen_cursors.add(cursor)
        return ModelStorageFileListing(
            directory_name=query.directory_name,
            prefix=query.prefix,
            objects=objects,
            prefixes=sorted(prefixes),
        )

    async def access(self, directory_name: str, relative_path: str) -> ModelStorageAccessGrant:
        query = ModelStorageAccessQuery(
            directory_name=directory_name, relative_path=relative_path
        )
        body = await self._json(
            f"{self._models_path(query.directory_name)}/access/"
            f"{self._encoded(query.relative_path)}"
        )
        try:
            parsed = _ModelStorageAccessBody.model_validate(body)
        except ValidationError as exc:
            raise ModelStorageRequestError(
                f"License server returned invalid model metadata: {sanitize_error_detail(exc)}"
            ) from exc
        if parsed.path != query.relative_path:
            raise ModelStorageRequestError(
                f"License server returned metadata for {parsed.path!r} instead of "
                f"{query.relative_path!r}"
            )
        return ModelStorageAccessGrant(
            relative_path=parsed.path,
            url=parsed.url,
            size_bytes=parsed.size,
            source_id=parsed.source_id,
            expires_at=_parse_expires_at(parsed.expires_at),
            checksums=parsed.checksums,
            required_headers=parsed.required_headers,
            etag=parsed.etag,
            version_id=parsed.version_id,
        )


# --------------------------------------------------------------------------------------
# Broker: management-stream request → license server → management-stream response
# --------------------------------------------------------------------------------------

ModelStorageClientFactory = Callable[[LicenseKeyProvider], ModelStorageClient]


def _error_response(
    request_id: str, *, code: str, message: str, retryable: bool
) -> pb.ModelStorageResponse:
    return pb.ModelStorageResponse(
        request_id=request_id,
        error=pb.ErrorDetail(
            code=code, message=sanitize_error_detail(message), retryable=retryable
        ),
    )


def _timestamp_from_datetime(value: datetime) -> Timestamp:
    timestamp = Timestamp()
    timestamp.FromDatetime(value)
    return timestamp


class ModelStorageBroker:
    """Answer ``ModelStorageRequest`` messages at the license server.

    The client is created lazily on first use, its pool built by
    ``model_storage_http_client`` (``external_http_client``, for a destination outside
    the machine); its license provider reads and decrypts the stored key on every
    request, so a rotated or cleared key applies immediately. With no key stored,
    requests are anonymous and reach public models only.
    """

    def __init__(
        self,
        session_factory: async_sessionmaker,
        settings: Settings,
        *,
        client_factory: ModelStorageClientFactory | None = None,
    ) -> None:
        self._session_factory = session_factory
        self._settings = settings
        self._client_factory = client_factory
        self._client: ModelStorageClient | None = None
        self._client_lock = asyncio.Lock()

    async def _read_license_key(self) -> str | None:
        async with self._session_factory() as session:
            license_key = await read_decrypted_license_key(session)
        return license_key or None

    async def _get_client(self) -> ModelStorageClient:
        if self._client is not None:
            return self._client
        async with self._client_lock:
            if self._client is None:
                if self._client_factory is not None:
                    self._client = self._client_factory(self._read_license_key)
                else:
                    self._client = ModelStorageClient(
                        self._settings.model_storage_api_url,
                        self._read_license_key,
                        http_client=await model_storage_http_client(
                            self._settings.license_server_timeout_seconds
                        ),
                    )
        return self._client

    async def aclose(self) -> None:
        if self._client is not None:
            await self._client.aclose()
            self._client = None

    async def serve(self, request: pb.ModelStorageRequest) -> pb.ModelStorageResponse:
        request_id = request.request_id
        if not request_id:
            return _error_response(
                request_id,
                code="invalid-model-storage-request",
                message="ModelStorageRequest.request_id must not be empty",
                retryable=False,
            )
        request_kind = request.WhichOneof("request")
        if request_kind not in {"list_files", "access"}:
            response = _error_response(
                request_id,
                code="invalid-model-storage-request",
                message=(
                    "ModelStorageRequest must carry exactly one of list_files or access; "
                    f"got {request_kind!r}"
                ),
                retryable=False,
            )
            logger.warning(
                "Model storage request rejected: request_id=%s code=%s message=%s",
                request_id,
                response.error.code,
                response.error.message,
            )
            return response
        directory_name = ""
        relative_path = ""
        try:
            if request_kind == "list_files":
                directory_name = request.list_files.directory_name
                query = ModelStorageListFilesQuery(
                    directory_name=directory_name, prefix=request.list_files.prefix
                )
                client = await self._get_client()
                listing = await client.list_all(query.directory_name, query.prefix)
                return pb.ModelStorageResponse(
                    request_id=request_id,
                    file_list=pb.ModelStorageFileList(
                        directory_name=listing.directory_name,
                        prefix=listing.prefix,
                        objects=[
                            pb.ModelStorageFile(
                                relative_path=entry.relative_path, size_bytes=entry.size_bytes
                            )
                            for entry in listing.objects
                        ],
                        prefixes=listing.prefixes,
                    ),
                )
            else:
                directory_name = request.access.directory_name
                relative_path = request.access.relative_path
                query = ModelStorageAccessQuery(
                    directory_name=directory_name, relative_path=relative_path
                )
                client = await self._get_client()
                grant = await client.access(query.directory_name, query.relative_path)
                return pb.ModelStorageResponse(
                    request_id=request_id,
                    access=pb.ModelStorageAccess(
                        relative_path=grant.relative_path,
                        url=grant.url,
                        size_bytes=grant.size_bytes,
                        source_id=grant.source_id,
                        expires_at=_timestamp_from_datetime(grant.expires_at),
                        checksums=grant.checksums,
                        required_headers=grant.required_headers,
                        etag=grant.etag or "",
                        version_id=grant.version_id or "",
                    ),
                )
        except ValidationError as exc:
            response = _error_response(
                request_id,
                code="invalid-model-storage-request",
                message="; ".join(
                    f"{'.'.join(str(part) for part in error['loc']) or 'request'}: "
                    f"{error['msg']}"
                    for error in exc.errors()
                ),
                retryable=False,
            )
        except LicenseKeyRefusedError as exc:
            response = _error_response(
                request_id,
                code="license-key-refused",
                message=str(exc),
                retryable=False,
            )
        except ModelStorageTransientError as exc:
            response = _error_response(
                request_id,
                code="license-server-unavailable",
                message=str(exc),
                retryable=True,
            )
        except ModelStorageRequestError as exc:
            response = _error_response(
                request_id,
                code="model-storage-request-rejected",
                message=str(exc),
                retryable=False,
            )
        except Exception as exc:
            response = _error_response(
                request_id,
                code="model-storage-broker-failed",
                message=f"{type(exc).__name__}: {exc}",
                retryable=True,
            )
            # Not logger.exception: the traceback is redacted before it is written so a
            # license key or signed URL inside an unexpected exception never reaches logs.
            log_expected_exception(
                "Model storage request failed unexpectedly: request_id=%s kind=%s "
                "directory_name=%s relative_path=%s\n%s",
                request_id,
                request_kind,
                directory_name,
                relative_path,
                sanitize_error_detail("".join(traceback.format_exception(exc)), maximum=16000),
            )
        logger.warning(
            "Model storage request answered with error: request_id=%s kind=%s "
            "directory_name=%s relative_path=%s code=%s retryable=%s message=%s",
            request_id,
            request_kind,
            directory_name,
            relative_path,
            response.error.code,
            response.error.retryable,
            response.error.message,
        )
        return response
