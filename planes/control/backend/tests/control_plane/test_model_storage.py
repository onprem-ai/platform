"""Tests for model storage brokering: license-server client, broker, and settings."""

import json
import logging
from collections.abc import Awaitable, Callable
from datetime import UTC, datetime
from pathlib import Path

import httpx
import pytest
from pydantic import ValidationError
from sqlalchemy.ext.asyncio import async_sessionmaker

from control_plane.config import ONPREM_AI_MODEL_SIGNING_IDENTITY, Settings, settings
from control_plane.license_keys import _encrypt_license_key
from control_plane.model_storage import (
    LicenseKeyRefusedError,
    ModelStorageAccessGrant,
    ModelStorageBroker,
    ModelStorageClient,
    ModelStorageFileEntry,
    ModelStorageFileListing,
    ModelStorageRequestError,
    ModelStorageTransientError,
    sanitize_error_detail,
)
from control_plane.models import ControlPlaneSecretRow
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

LICENSE_KEY = "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"
API_URL = "https://license.test.example"
SIGNED_URL = "https://storage.example/bucket/llama/model.safetensors?X-Amz-Signature=secret"


async def _license_provider() -> str | None:
    return LICENSE_KEY


async def _no_license_key() -> str | None:
    return None


def _client(
    handler: Callable[[httpx.Request], httpx.Response],
    license_provider: Callable[[], Awaitable[str | None]] = _license_provider,
) -> ModelStorageClient:
    return ModelStorageClient(
        API_URL,
        license_provider,
        http_client=httpx.AsyncClient(transport=httpx.MockTransport(handler)),
    )


def _access_body(**overrides: object) -> dict[str, object]:
    body: dict[str, object] = {
        "path": "weights/model.safetensors",
        "url": SIGNED_URL,
        "size": 4096,
        "source_id": "s3://bucket/llama",
        "expires_at": "2026-09-04T12:30:00+00:00",
        "checksums": {"sha256": "ab" * 32},
        "required_headers": {"x-amz-server-side-encryption": "AES256"},
        "etag": "\"etag-1\"",
        "version_id": 7,
    }
    body.update(overrides)
    return body


# --------------------------------------------------------------------------------------
# ModelStorageClient against httpx.MockTransport
# --------------------------------------------------------------------------------------


@pytest.mark.asyncio
async def test_client_list_all_follows_pagination_and_sends_bearer_license_key() -> None:
    requests: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        cursor = request.url.params.get("cursor")
        if cursor is None:
            return httpx.Response(
                200,
                json={
                    "objects": [{"key": "config.json", "size": 12, "etag": "x"}],
                    "prefixes": ["weights/"],
                    "next_cursor": "page-2",
                },
            )
        assert cursor == "page-2"
        return httpx.Response(
            200,
            json={
                "objects": [{"key": "weights/model.safetensors", "size": 4096}],
                "prefixes": None,
                "next_cursor": None,
            },
        )

    client = _client(handler)
    try:
        listing = await client.list_all("llama-3", "")
    finally:
        await client.aclose()

    assert listing == ModelStorageFileListing(
        directory_name="llama-3",
        prefix="",
        objects=[
            ModelStorageFileEntry(key="config.json", size=12),
            ModelStorageFileEntry(key="weights/model.safetensors", size=4096),
        ],
        prefixes=["weights/"],
    )
    assert len(requests) == 2
    assert all(
        request.headers["Authorization"] == f"Bearer {LICENSE_KEY}" for request in requests
    )
    assert requests[0].url.path == "/v1/models/llama-3/files"
    assert requests[0].url.params["limit"] == "1000"


@pytest.mark.asyncio
async def test_client_without_a_license_key_sends_no_authorization_header() -> None:
    # Public models download without a key: the request is anonymous, never refused
    # locally for want of one.
    requests: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        if "/access/" in request.url.path:
            return httpx.Response(200, json=_access_body(path="config.json"))
        return httpx.Response(200, json={"objects": [], "prefixes": [], "next_cursor": None})

    client = _client(handler, _no_license_key)
    try:
        await client.list_all("llama-3")
        grant = await client.access("llama-3", "config.json")
    finally:
        await client.aclose()

    assert grant.relative_path == "config.json"
    assert len(requests) == 2
    assert all("Authorization" not in request.headers for request in requests)


@pytest.mark.parametrize(
    ("status_code", "detail"),
    [(400, "Malformed license key (checksum failed)"), (403, "Invalid license key")],
)
@pytest.mark.asyncio
async def test_client_refused_license_key_stays_loud_and_is_never_retried_anonymously(
    status_code: int, detail: str
) -> None:
    requests: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        requests.append(request)
        return httpx.Response(status_code, json={"detail": detail})

    client = _client(handler)
    try:
        with pytest.raises(LicenseKeyRefusedError) as error:
            await client.list_all("llama-3")
    finally:
        await client.aclose()

    assert len(requests) == 1  # no second, anonymous attempt
    assert requests[0].headers["Authorization"] == f"Bearer {LICENSE_KEY}"
    message = str(error.value)
    assert f"HTTP {status_code}: {detail}" in message
    assert "Configuration → General → License Key" in message
    assert "retry the download" in message
    assert LICENSE_KEY not in message


@pytest.mark.parametrize("status_code", [400, 403])
@pytest.mark.asyncio
async def test_client_anonymous_400_or_403_is_not_reported_as_a_wrong_key(
    status_code: int,
) -> None:
    client = _client(
        lambda request: httpx.Response(status_code, json={"detail": "___probe___refused"}),
        _no_license_key,
    )
    try:
        with pytest.raises(ModelStorageRequestError) as error:
            await client.list_all("llama-3")
    finally:
        await client.aclose()
    assert not isinstance(error.value, LicenseKeyRefusedError)
    assert str(error.value) == f"License server returned HTTP {status_code}: ___probe___refused"


@pytest.mark.asyncio
async def test_client_list_all_encodes_prefix_and_rejects_repeated_cursor() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        assert request.url.params["prefix"] == "weights/sub dir/"
        return httpx.Response(200, json={"objects": [], "prefixes": [], "next_cursor": "same"})

    client = _client(handler)
    try:
        with pytest.raises(ModelStorageRequestError, match="repeated a pagination cursor"):
            await client.list_all("llama-3", "weights/sub dir")
    finally:
        await client.aclose()


@pytest.mark.asyncio
async def test_client_access_maps_fields_and_encodes_path() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        assert request.url.path == "/v1/models/llama-3/access/weights/model.safetensors"
        assert request.url.raw_path == b"/v1/models/llama-3/access/weights/model.safetensors"
        return httpx.Response(200, json=_access_body())

    client = _client(handler)
    try:
        grant = await client.access("llama-3", "weights/model.safetensors")
    finally:
        await client.aclose()

    assert grant == ModelStorageAccessGrant(
        relative_path="weights/model.safetensors",
        url=SIGNED_URL,
        size_bytes=4096,
        source_id="s3://bucket/llama",
        expires_at=datetime(2026, 9, 4, 12, 30, tzinfo=UTC),
        checksums={"sha256": "ab" * 32},
        required_headers={"x-amz-server-side-encryption": "AES256"},
        etag="\"etag-1\"",
        version_id="7",
    )
    assert SIGNED_URL not in repr(grant)
    assert SIGNED_URL not in str(grant)


@pytest.mark.asyncio
async def test_client_access_rejects_metadata_for_a_different_path() -> None:
    client = _client(lambda request: httpx.Response(200, json=_access_body(path="other.bin")))
    try:
        with pytest.raises(ModelStorageRequestError, match="'other.bin' instead of"):
            await client.access("llama-3", "weights/model.safetensors")
    finally:
        await client.aclose()


@pytest.mark.parametrize(
    ("status_code", "body", "expected_type", "expected_detail"),
    [
        (
            401,
            {"detail": "license key is expired"},
            ModelStorageRequestError,
            "License server returned HTTP 401: license key is expired",
        ),
        (
            404,
            b"no such model directory",
            ModelStorageRequestError,
            "License server returned HTTP 404: no such model directory",
        ),
        (
            503,
            {"error": "storage backend unavailable"},
            ModelStorageTransientError,
            "License server returned HTTP 503: storage backend unavailable",
        ),
        (429, b"", ModelStorageTransientError, "License server returned HTTP 429"),
    ],
)
@pytest.mark.asyncio
async def test_client_preserves_http_error_detail_and_classifies_retryability(
    status_code: int,
    body: dict[str, str] | bytes,
    expected_type: type[Exception],
    expected_detail: str,
) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if isinstance(body, bytes):
            return httpx.Response(status_code, content=body)
        return httpx.Response(status_code, json=body)

    client = _client(handler)
    try:
        with pytest.raises(expected_type) as error:
            await client.list_all("llama-3")
    finally:
        await client.aclose()
    assert str(error.value) == expected_detail


@pytest.mark.asyncio
async def test_client_network_failure_is_transient_with_detail() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("connection refused by license.test.example:443")

    client = _client(handler)
    try:
        with pytest.raises(ModelStorageTransientError) as error:
            await client.access("llama-3", "config.json")
    finally:
        await client.aclose()
    assert str(error.value) == (
        "Cannot reach the license server (ConnectError): "
        "connection refused by license.test.example:443"
    )


@pytest.mark.parametrize(
    ("response", "expected_match"),
    [
        (httpx.Response(200, content=b"<html>"), "invalid JSON"),
        (httpx.Response(200, json=["a"]), "expected a JSON object, got list"),
        (httpx.Response(200, json={"objects": "nope"}), "invalid listing"),
    ],
)
@pytest.mark.asyncio
async def test_client_unusable_listing_response_is_permanent(
    response: httpx.Response, expected_match: str
) -> None:
    client = _client(lambda request: response)
    try:
        with pytest.raises(ModelStorageRequestError, match=expected_match):
            await client.list_all("llama-3")
    finally:
        await client.aclose()


@pytest.mark.asyncio
async def test_client_invalid_access_metadata_is_permanent() -> None:
    client = _client(lambda request: httpx.Response(200, json=_access_body(size=-1)))
    try:
        with pytest.raises(ModelStorageRequestError, match="invalid model metadata"):
            await client.access("llama-3", "config.json")
    finally:
        await client.aclose()


@pytest.mark.asyncio
async def test_client_unparsable_expires_at_names_the_value() -> None:
    client = _client(
        lambda request: httpx.Response(200, json=_access_body(expires_at="next tuesday"))
    )
    try:
        with pytest.raises(ModelStorageRequestError, match="unparsable expires_at 'next tuesday'"):
            await client.access("llama-3", "weights/model.safetensors")
    finally:
        await client.aclose()


@pytest.mark.parametrize(
    "api_url",
    ["http://license.test.example", "https://user:pw@license.test.example", "license.test"],
)
def test_client_requires_https_api_url_without_userinfo(api_url: str) -> None:
    # The client is required but never reached: the URL is refused before it is used.
    with pytest.raises(ModelStorageRequestError, match="must be HTTPS without userinfo"):
        ModelStorageClient(api_url, _license_provider, http_client=httpx.AsyncClient())


def test_sanitize_error_detail_redacts_urls_bearer_tokens_and_license_keys() -> None:
    sanitized = sanitize_error_detail(
        f"GET {SIGNED_URL} with Authorization: Bearer {LICENSE_KEY} failed; key {LICENSE_KEY}"
    )
    assert sanitized == (
        "GET [URL REDACTED] with Authorization: Bearer [REDACTED] failed; "
        "key [LICENSE REDACTED]"
    )


# --------------------------------------------------------------------------------------
# ModelStorageBroker with a fake client
# --------------------------------------------------------------------------------------


class _FakeModelStorageClient:
    def __init__(self) -> None:
        self.license_provider: Callable[[], Awaitable[str | None]] | None = None
        self.factory_calls = 0
        self.listing: ModelStorageFileListing | None = None
        self.grant: ModelStorageAccessGrant | None = None
        self.error: Exception | None = None
        self.calls: list[tuple[str, ...]] = []
        self.closed = False

    async def list_all(self, directory_name: str, prefix: str = "") -> ModelStorageFileListing:
        self.calls.append(("list_all", directory_name, prefix))
        assert self.license_provider is not None
        await self.license_provider()
        if self.error is not None:
            raise self.error
        assert self.listing is not None
        return self.listing

    async def access(self, directory_name: str, relative_path: str) -> ModelStorageAccessGrant:
        self.calls.append(("access", directory_name, relative_path))
        assert self.license_provider is not None
        await self.license_provider()
        if self.error is not None:
            raise self.error
        assert self.grant is not None
        return self.grant

    async def aclose(self) -> None:
        self.closed = True


@pytest.fixture
async def broker_environment(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    database_engine, session_factory = await create_sqlite_sessions(
        tmp_path / "broker.sqlite"
    )
    encryption_secret_path = tmp_path / "config-encryption-key"
    encryption_secret_path.write_text("test-only-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_secret_path))

    fake_client = _FakeModelStorageClient()

    def client_factory(license_provider) -> _FakeModelStorageClient:
        fake_client.factory_calls += 1
        fake_client.license_provider = license_provider
        return fake_client

    broker = ModelStorageBroker(session_factory, settings, client_factory=client_factory)
    try:
        yield broker, session_factory, fake_client
    finally:
        await broker.aclose()
        await database_engine.dispose()


async def _store_license_key(session_factory: async_sessionmaker, license_key: str) -> None:
    async with session_factory() as session:
        row = await session.get(ControlPlaneSecretRow, "license_key")
        if row is None:
            session.add(
                ControlPlaneSecretRow(
                    secret_name="license_key", encrypted_value=_encrypt_license_key(license_key)
                )
            )
        else:
            row.encrypted_value = _encrypt_license_key(license_key)
        await session.commit()


@pytest.mark.asyncio
async def test_broker_list_files_returns_complete_file_list(broker_environment) -> None:
    broker, session_factory, fake_client = broker_environment
    await _store_license_key(session_factory, LICENSE_KEY)
    fake_client.listing = ModelStorageFileListing(
        directory_name="llama-3",
        prefix="weights/",
        objects=[ModelStorageFileEntry(key="weights/model.safetensors", size=4096)],
        prefixes=["weights/shards/"],
    )
    response = await broker.serve(
        pb.ModelStorageRequest(
            request_id="req-2",
            list_files=pb.ModelStorageListFilesRequest(directory_name="llama-3", prefix="weights"),
        )
    )

    assert response.request_id == "req-2"
    assert response.WhichOneof("response") == "file_list"
    assert response.file_list.directory_name == "llama-3"
    assert response.file_list.prefix == "weights/"
    assert [(f.relative_path, f.size_bytes) for f in response.file_list.objects] == [
        ("weights/model.safetensors", 4096)
    ]
    assert list(response.file_list.prefixes) == ["weights/shards/"]
    assert fake_client.calls == [("list_all", "llama-3", "weights/")]

    await broker.serve(
        pb.ModelStorageRequest(
            request_id="req-3",
            list_files=pb.ModelStorageListFilesRequest(directory_name="llama-3", prefix="weights"),
        )
    )
    assert fake_client.factory_calls == 1  # one lazily created client, reused


@pytest.mark.asyncio
async def test_broker_access_maps_grant_and_reads_rotated_license_key_per_call(
    broker_environment,
) -> None:
    broker, session_factory, fake_client = broker_environment
    await _store_license_key(session_factory, LICENSE_KEY)
    request = pb.ModelStorageRequest(
        request_id="req-access",
        access=pb.ModelStorageAccessRequest(
            directory_name="llama-3", relative_path="weights/model.safetensors"
        ),
    )
    fake_client.grant = ModelStorageAccessGrant(
        relative_path="weights/model.safetensors",
        url=SIGNED_URL,
        size_bytes=4096,
        source_id="s3://bucket/llama",
        expires_at=datetime(2026, 9, 4, 12, 30, 15, 500000, tzinfo=UTC),
        checksums={"sha256": "ab" * 32},
        required_headers={"x-amz-server-side-encryption": "AES256"},
        etag=None,
        version_id="7",
    )

    response = await broker.serve(request)

    assert response.request_id == "req-access"
    assert response.WhichOneof("response") == "access"
    access = response.access
    assert access.relative_path == "weights/model.safetensors"
    assert access.url == SIGNED_URL
    assert access.size_bytes == 4096
    assert access.source_id == "s3://bucket/llama"
    assert access.expires_at.ToDatetime(tzinfo=UTC) == datetime(
        2026, 9, 4, 12, 30, 15, 500000, tzinfo=UTC
    )
    assert dict(access.checksums) == {"sha256": "ab" * 32}
    assert dict(access.required_headers) == {"x-amz-server-side-encryption": "AES256"}
    assert access.etag == ""
    assert access.version_id == "7"

    assert fake_client.license_provider is not None
    assert await fake_client.license_provider() == LICENSE_KEY
    rotated_key = "ONPRM-ZZZZZ-YYYYY-XXXXX-WWWWW-VVVVV"
    await _store_license_key(session_factory, rotated_key)
    assert await fake_client.license_provider() == rotated_key


@pytest.mark.asyncio
async def test_broker_without_license_key_serves_the_request_anonymously(
    broker_environment,
) -> None:
    broker, session_factory, fake_client = broker_environment
    fake_client.listing = ModelStorageFileListing(
        directory_name="llama-3", prefix="", objects=[], prefixes=[]
    )

    response = await broker.serve(
        pb.ModelStorageRequest(
            request_id="req-no-key",
            list_files=pb.ModelStorageListFilesRequest(directory_name="llama-3"),
        )
    )

    assert response.request_id == "req-no-key"
    assert response.WhichOneof("response") == "file_list"
    assert fake_client.license_provider is not None
    assert await fake_client.license_provider() is None
    # A key stored later applies to the next request without a restart.
    await _store_license_key(session_factory, LICENSE_KEY)
    assert await fake_client.license_provider() == LICENSE_KEY


@pytest.mark.parametrize(
    ("error", "expected_code", "expected_retryable"),
    [
        (
            ModelStorageTransientError("License server returned HTTP 503: maintenance window"),
            "license-server-unavailable",
            True,
        ),
        (
            ModelStorageRequestError("License server returned HTTP 404: unknown model llama-3"),
            "model-storage-request-rejected",
            False,
        ),
        (
            LicenseKeyRefusedError(403, "Invalid license key"),
            "license-key-refused",
            False,
        ),
    ],
)
@pytest.mark.asyncio
async def test_broker_maps_transient_and_permanent_errors_with_complete_message(
    broker_environment, error: Exception, expected_code: str, expected_retryable: bool
) -> None:
    broker, session_factory, fake_client = broker_environment
    await _store_license_key(session_factory, LICENSE_KEY)
    fake_client.error = error

    response = await broker.serve(
        pb.ModelStorageRequest(
            request_id="req-err",
            list_files=pb.ModelStorageListFilesRequest(directory_name="llama-3"),
        )
    )

    assert response.request_id == "req-err"
    assert response.error.code == expected_code
    assert response.error.message == str(error)
    assert response.error.retryable is expected_retryable


@pytest.mark.parametrize(
    ("model_storage_request", "expected_fragment"),
    [
        (
            pb.ModelStorageRequest(
                request_id="r",
                list_files=pb.ModelStorageListFilesRequest(directory_name="../x"),
            ),
            "directory_name: Value error, directory_name '../x' must be a single path component and must not contain '/'",
        ),
        (
            pb.ModelStorageRequest(
                request_id="r",
                access=pb.ModelStorageAccessRequest(
                    directory_name="llama-3", relative_path="/etc/passwd"
                ),
            ),
            "relative_path '/etc/passwd' must be relative, not absolute",
        ),
        (
            pb.ModelStorageRequest(
                request_id="r",
                list_files=pb.ModelStorageListFilesRequest(
                    directory_name="allenai/olmOCR-bench"
                ),
            ),
            "directory_name 'allenai/olmOCR-bench' must be a single path component and must not contain '/'",
        ),
        (
            pb.ModelStorageRequest(
                request_id="r",
                list_files=pb.ModelStorageListFilesRequest(
                    directory_name="onprem-ai/olmOCR-bench--pages-200dpi"
                ),
            ),
            "directory_name 'onprem-ai/olmOCR-bench--pages-200dpi' must be a single path component and must not contain '/'",
        ),
        (
            pb.ModelStorageRequest(
                request_id="r",
                access=pb.ModelStorageAccessRequest(
                    directory_name="llama-3", relative_path="weights/../secret"
                ),
            ),
            "must not contain empty, '.', or '..' path segments",
        ),
        (
            pb.ModelStorageRequest(
                request_id="r",
                list_files=pb.ModelStorageListFilesRequest(
                    directory_name="llama-3", prefix="a\\b"
                ),
            ),
            "prefix 'a\\\\b' must not contain '\\'",
        ),
        (pb.ModelStorageRequest(request_id="r"), "exactly one of list_files or access"),
        (
            pb.ModelStorageRequest(
                list_files=pb.ModelStorageListFilesRequest(directory_name="llama-3")
            ),
            "request_id must not be empty",
        ),
    ],
)
@pytest.mark.asyncio
async def test_broker_rejects_invalid_requests_before_touching_the_network(
    broker_environment, model_storage_request: pb.ModelStorageRequest, expected_fragment: str
) -> None:
    broker, _session_factory, fake_client = broker_environment

    response = await broker.serve(model_storage_request)

    assert response.request_id == model_storage_request.request_id
    assert response.error.code == "invalid-model-storage-request"
    assert response.error.retryable is False
    assert expected_fragment in response.error.message
    assert fake_client.factory_calls == 0  # no client created, no license key read


@pytest.mark.asyncio
async def test_broker_redacts_license_key_and_urls_from_unexpected_errors(
    broker_environment, caplog: pytest.LogCaptureFixture
) -> None:
    broker, session_factory, fake_client = broker_environment
    await _store_license_key(session_factory, LICENSE_KEY)
    fake_client.error = RuntimeError(
        f"driver exploded while fetching {SIGNED_URL} with Bearer {LICENSE_KEY}"
    )

    with caplog.at_level(logging.WARNING, logger="uvicorn.error"):
        response = await broker.serve(
            pb.ModelStorageRequest(
                request_id="req-boom",
                list_files=pb.ModelStorageListFilesRequest(directory_name="llama-3"),
            )
        )

    assert response.error.code == "model-storage-broker-failed"
    assert response.error.retryable is True
    assert response.error.message == (
        "RuntimeError: driver exploded while fetching [URL REDACTED] with Bearer [REDACTED]"
    )
    assert LICENSE_KEY not in response.error.message
    assert SIGNED_URL not in response.error.message
    assert "request_id=req-boom" in caplog.text
    assert "code=model-storage-broker-failed" in caplog.text
    assert "Traceback" in caplog.text  # the redacted stack trace is still logged
    assert LICENSE_KEY not in caplog.text
    assert SIGNED_URL not in caplog.text


@pytest.mark.asyncio
async def test_broker_aclose_closes_the_lazily_created_client(broker_environment) -> None:
    broker, session_factory, fake_client = broker_environment
    await _store_license_key(session_factory, LICENSE_KEY)
    fake_client.listing = ModelStorageFileListing(
        directory_name="llama-3", prefix="", objects=[], prefixes=[]
    )
    await broker.serve(
        pb.ModelStorageRequest(
            request_id="warm-up",
            list_files=pb.ModelStorageListFilesRequest(directory_name="llama-3"),
        )
    )

    await broker.aclose()

    assert fake_client.closed is True


# --------------------------------------------------------------------------------------
# Settings
# --------------------------------------------------------------------------------------


def test_model_storage_settings_defaults() -> None:
    configured_settings = Settings()
    assert configured_settings.model_storage_api_url == "https://license.api.onprem.ai"
    assert configured_settings.model_storage_request_concurrency == 8


def test_model_storage_signing_policy_seed_defaults_to_the_onprem_ai_signer() -> None:
    # Our signing certificates come from our own certificate authority and carry no
    # OIDC issuer: the seed pins the identity alone.
    configured_settings = Settings()
    assert configured_settings.model_storage_verify_signatures is True
    assert configured_settings.model_storage_sigstore_identity == (
        ONPREM_AI_MODEL_SIGNING_IDENTITY
    )
    assert ONPREM_AI_MODEL_SIGNING_IDENTITY == "https://onprem.ai/signing/model-weights"
    assert configured_settings.model_storage_sigstore_issuer is None


def test_model_storage_signing_policy_blank_values_take_the_defaults() -> None:
    # A compose file's ${MODEL_STORAGE_SIGSTORE_IDENTITY:-} passes an empty value.
    configured_settings = Settings(
        MODEL_STORAGE_SIGSTORE_IDENTITY="", MODEL_STORAGE_SIGSTORE_ISSUER="   "
    )
    assert configured_settings.model_storage_sigstore_identity == (
        ONPREM_AI_MODEL_SIGNING_IDENTITY
    )
    assert configured_settings.model_storage_sigstore_issuer is None


def test_model_storage_signing_policy_seed_takes_a_configured_signer() -> None:
    configured_settings = Settings(
        MODEL_STORAGE_SIGSTORE_IDENTITY=" release@onprem.ai ",
        MODEL_STORAGE_SIGSTORE_ISSUER="https://accounts.google.com",
    )
    assert configured_settings.model_storage_sigstore_identity == "release@onprem.ai"
    assert configured_settings.model_storage_sigstore_issuer == "https://accounts.google.com"


def test_model_storage_api_url_strips_trailing_slash() -> None:
    configured = Settings(MODEL_STORAGE_API_URL="https://license.test.example/")
    assert configured.model_storage_api_url == "https://license.test.example"


@pytest.mark.parametrize(
    "invalid_url",
    [
        "http://license.test.example",
        "https://user:password@license.test.example",
        "license.test.example",
        "https://license.test.example/?token=abc",
    ],
)
def test_model_storage_api_url_must_be_https_without_userinfo(invalid_url: str) -> None:
    with pytest.raises(ValidationError, match="MODEL_STORAGE_API_URL"):
        Settings(MODEL_STORAGE_API_URL=invalid_url)


def test_model_storage_request_concurrency_must_be_positive() -> None:
    with pytest.raises(ValidationError, match="MODEL_STORAGE_REQUEST_CONCURRENCY|concurrency"):
        Settings(MODEL_STORAGE_REQUEST_CONCURRENCY=0)


def test_extract_http_error_detail_prefers_detail_fields() -> None:
    from control_plane.model_storage import extract_http_error_detail

    assert extract_http_error_detail(json.dumps({"message": " quota exceeded "}).encode()) == (
        "quota exceeded"
    )
    assert extract_http_error_detail(b"   ") is None
    assert extract_http_error_detail(b"plain failure") == "plain failure"
