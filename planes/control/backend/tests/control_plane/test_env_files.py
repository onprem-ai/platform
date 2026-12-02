"""Env files: encrypted, versioned, and never shown except by an administrator's reveal.

The properties these tests pin:

- A version's text is ciphertext at rest, bound to its one version row, and its SHA-256
  is the hash of exactly the bytes saved.
- No value reaches the list, a log line, an audit record, or an error report's captured
  request. What identifies a version everywhere is its number and its SHA-256.
- Every save is a new version; a save that started from an older version is refused.
- Reveal is administrators only and writes the audit record before the text leaves.
- A hard-deleted version loses its ciphertext and variable names and keeps its row, so
  the version that is gone stays nameable.
"""

import hashlib
import json
import logging
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime
from pathlib import Path

import pytest
from fastapi import FastAPI, status
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from starlette.requests import Request

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.env_files import ENV_FILE_MAXIMUM_BYTES, decrypt_env_file_bytes
from control_plane.error_reports.http import BODY_STATE_KEY, capture_of
from control_plane.models import (
    ControlPlaneAuditLogRow,
    EnvFileVersionRow,
    EnvFileVersionVariableNameRow,
)

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.accounts import account, store_account
from control_plane.permissions import Role

# Values no legitimate output ever contains: if one shows up, a value leaked.
_SECRET_VALUE = "___probe___env-file-secret-value-5f1c"
_SECOND_SECRET_VALUE = "___probe___env-file-secret-value-9a2e"
_ENV_FILE_TEXT = f"HF_TOKEN={_SECRET_VALUE}\nexport LOG_LEVEL=debug\n# a comment\n"


@pytest.fixture
async def env_files_api(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[tuple[AsyncClient, object]]:
    database_engine, session_factory = await create_sqlite_sessions(tmp_path / "env-files.sqlite")
    async with session_factory() as session:
        now = datetime.now(UTC)
        await store_account(session, "admin", Role.ADMINISTRATOR, created_at=now)
        await session.commit()
    encryption_secret_path = tmp_path / "config-encryption-key"
    encryption_secret_path.write_text("test-only-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(encryption_secret_path))

    application = FastAPI()
    from control_plane.env_files import router

    application.include_router(router)
    administrator = account("admin", Role.ADMINISTRATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: administrator

    async def override_session() -> AsyncIterator[object]:
        async with session_factory() as session:
            yield session

    application.dependency_overrides[get_session] = override_session
    async with AsyncClient(
        transport=ASGITransport(app=application), base_url="http://test"
    ) as client:
        yield client, session_factory
    await database_engine.dispose()


async def create_env_file(
    client: AsyncClient, env_file_name: str = "huggingface", env_file_text: str = _ENV_FILE_TEXT
) -> dict:
    response = await client.post(
        "/api/v1/env-files/create",
        json={"env_file_name": env_file_name, "env_file_text": env_file_text},
    )
    assert response.status_code == status.HTTP_201_CREATED, response.text
    return response.json()


async def audit_rows(session_factory) -> list[ControlPlaneAuditLogRow]:
    async with session_factory() as session:
        return list(
            (
                await session.scalars(
                    select(ControlPlaneAuditLogRow).order_by(ControlPlaneAuditLogRow.occurred_at)
                )
            ).all()
        )


async def test_a_created_env_file_is_ciphertext_at_rest_and_its_sha256_is_of_the_bytes(
    env_files_api,
) -> None:
    client, session_factory = env_files_api

    created = await create_env_file(client)

    (version_view,) = created["env_file_versions"]
    expected_sha256 = hashlib.sha256(_ENV_FILE_TEXT.encode("utf-8")).hexdigest()
    assert created["env_file_name"] == "huggingface"
    assert version_view["env_file_version_number"] == 1
    assert version_view["env_file_sha256"] == expected_sha256
    assert version_view["env_file_size_bytes"] == len(_ENV_FILE_TEXT.encode("utf-8"))
    assert version_view["env_file_variable_names"] == ["HF_TOKEN", "LOG_LEVEL"]
    assert version_view["deleted_at"] is None
    assert version_view["pinned_by_inference_service_replica_ids"] == []
    async with session_factory() as session:
        row = await session.get(EnvFileVersionRow, uuid.UUID(version_view["env_file_version_id"]))
    assert row is not None and row.encrypted_env_file_bytes is not None
    assert _SECRET_VALUE not in row.encrypted_env_file_bytes
    assert row.encrypted_env_file_bytes.startswith("v1:")
    assert decrypt_env_file_bytes(
        row.env_file_version_id, row.encrypted_env_file_bytes
    ) == _ENV_FILE_TEXT.encode("utf-8")


async def test_a_ciphertext_copied_to_another_version_does_not_decrypt(env_files_api) -> None:
    """The associated data binds each ciphertext to its own version row."""
    client, session_factory = env_files_api
    created = await create_env_file(client)
    version_id = uuid.UUID(created["env_file_versions"][0]["env_file_version_id"])
    async with session_factory() as session:
        row = await session.get(EnvFileVersionRow, version_id)
    assert row is not None and row.encrypted_env_file_bytes is not None

    with pytest.raises(RuntimeError, match="failed ciphertext authentication"):
        decrypt_env_file_bytes(uuid.uuid4(), row.encrypted_env_file_bytes)


async def test_no_value_reaches_the_list_the_logs_or_the_audit_log(
    env_files_api, caplog: pytest.LogCaptureFixture
) -> None:
    client, session_factory = env_files_api
    caplog.set_level(logging.DEBUG)

    created = await create_env_file(client)
    saved = await client.post(
        "/api/v1/env-files/create-version",
        json={
            "env_file_id": created["env_file_id"],
            "based_on_env_file_version_number": 1,
            "env_file_text": f"HF_TOKEN={_SECOND_SECRET_VALUE}\n",
        },
    )
    listed = await client.get("/api/v1/env-files/list")
    revealed = await client.post(
        "/api/v1/env-files/reveal",
        json={"env_file_version_id": created["env_file_versions"][0]["env_file_version_id"]},
    )
    deleted = await client.post(
        "/api/v1/env-files/delete-version",
        json={"env_file_version_id": saved.json()["env_file_versions"][1]["env_file_version_id"]},
    )

    assert saved.status_code == listed.status_code == revealed.status_code == 200
    assert deleted.status_code == 200
    for response_text in (json.dumps(created), saved.text, listed.text, deleted.text):
        assert _SECRET_VALUE not in response_text
        assert _SECOND_SECRET_VALUE not in response_text
    assert _SECRET_VALUE not in caplog.text
    assert _SECOND_SECRET_VALUE not in caplog.text
    rows = await audit_rows(session_factory)
    assert [row.action for row in rows] == [
        "env-file.create",
        "env-file.create-version",
        "env-file.reveal",
        "env-file.delete-version",
    ]
    for row in rows:
        serialized = json.dumps([row.parameters, row.targets, row.trigger])
        assert _SECRET_VALUE not in serialized
        assert _SECOND_SECRET_VALUE not in serialized
        assert row.parameters is not None
        assert len(row.parameters["env_file_sha256"]) == 64


async def test_reveal_returns_the_text_and_records_who_revealed_which_version(
    env_files_api,
) -> None:
    client, session_factory = env_files_api
    created = await create_env_file(client)
    version_view = created["env_file_versions"][0]

    revealed = await client.post(
        "/api/v1/env-files/reveal",
        json={"env_file_version_id": version_view["env_file_version_id"]},
    )

    assert revealed.status_code == 200, revealed.text
    assert revealed.json() == {
        "env_file_id": created["env_file_id"],
        "env_file_name": "huggingface",
        "env_file_version_number": 1,
        "env_file_sha256": version_view["env_file_sha256"],
        "env_file_text": _ENV_FILE_TEXT,
    }
    reveal_record = (await audit_rows(session_factory))[-1]
    assert reveal_record.action == "env-file.reveal"
    assert reveal_record.actor_username == "admin"
    assert {"kind": "env-file-version", "id": version_view["env_file_version_id"]} in (
        reveal_record.targets
    )


async def test_reading_is_open_to_operators_and_everything_else_is_not(
    env_files_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The user override returning an Operator lets each route's permission check run
    against an account that holds only the reads."""
    client, _session_factory = env_files_api
    created = await create_env_file(client)
    version_id = created["env_file_versions"][0]["env_file_version_id"]
    application: FastAPI = client._transport.app  # type: ignore[attr-defined]
    operator = account("operator", Role.OPERATOR, user_id=uuid.uuid4())
    application.dependency_overrides[require_user] = lambda: operator

    listed = await client.get("/api/v1/env-files/list")
    refusals = [
        await client.post(path, json=body)
        for path, body in (
            ("/api/v1/env-files/create", {"env_file_name": "x", "env_file_text": "A=1\n"}),
            (
                "/api/v1/env-files/create-version",
                {
                    "env_file_id": created["env_file_id"],
                    "based_on_env_file_version_number": 1,
                    "env_file_text": "A=1\n",
                },
            ),
            (
                "/api/v1/env-files/rename",
                {"env_file_id": created["env_file_id"], "env_file_name": "y"},
            ),
            ("/api/v1/env-files/reveal", {"env_file_version_id": version_id}),
            ("/api/v1/env-files/delete-version", {"env_file_version_id": version_id}),
        )
    ]

    assert listed.status_code == 200
    assert len(listed.json()["env_files"]) == 1
    assert [refusal.status_code for refusal in refusals] == [status.HTTP_403_FORBIDDEN] * 5


async def test_each_save_is_the_next_version_and_a_stale_save_is_refused(env_files_api) -> None:
    client, _session_factory = env_files_api
    created = await create_env_file(client)

    second = await client.post(
        "/api/v1/env-files/create-version",
        json={
            "env_file_id": created["env_file_id"],
            "based_on_env_file_version_number": 1,
            "env_file_text": "HF_TOKEN=\nEXTRA=1\n",
        },
    )
    stale = await client.post(
        "/api/v1/env-files/create-version",
        json={
            "env_file_id": created["env_file_id"],
            "based_on_env_file_version_number": 1,
            "env_file_text": "HF_TOKEN=\n",
        },
    )

    assert second.status_code == 200, second.text
    assert [
        (version["env_file_version_number"], version["env_file_variable_names"])
        for version in second.json()["env_file_versions"]
    ] == [(1, ["HF_TOKEN", "LOG_LEVEL"]), (2, ["HF_TOKEN", "EXTRA"])]
    assert stale.status_code == status.HTTP_409_CONFLICT
    assert "is at version 2" in stale.json()["detail"]
    assert "Reload the env file" in stale.json()["detail"]


async def test_names_are_filenames_unique_and_renamable(env_files_api) -> None:
    client, session_factory = env_files_api
    created = await create_env_file(client)
    await create_env_file(client, "database")

    duplicate = await client.post(
        "/api/v1/env-files/create",
        json={"env_file_name": "huggingface", "env_file_text": "A=1\n"},
    )
    path_like = await client.post(
        "/api/v1/env-files/create",
        json={"env_file_name": "../etc", "env_file_text": "A=1\n"},
    )
    renamed_onto_another = await client.post(
        "/api/v1/env-files/rename",
        json={"env_file_id": created["env_file_id"], "env_file_name": "database"},
    )
    renamed = await client.post(
        "/api/v1/env-files/rename",
        json={"env_file_id": created["env_file_id"], "env_file_name": "hf-tokens"},
    )

    assert duplicate.status_code == status.HTTP_409_CONFLICT
    assert "already exists" in duplicate.json()["detail"]
    assert path_like.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert renamed_onto_another.status_code == status.HTTP_409_CONFLICT
    assert renamed.status_code == 200
    assert renamed.json()["env_file_name"] == "hf-tokens"
    rename_record = (await audit_rows(session_factory))[-1]
    assert rename_record.action == "env-file.rename"
    assert rename_record.parameters == {
        "previous_env_file_name": "huggingface",
        "env_file_name": "hf-tokens",
    }


async def test_unreadable_text_is_refused_with_its_line_and_never_its_text(env_files_api) -> None:
    client, _session_factory = env_files_api

    unreadable = await client.post(
        "/api/v1/env-files/create",
        json={
            "env_file_name": "broken",
            "env_file_text": f"A=1\nTOKEN='{_SECRET_VALUE}\n",
        },
    )
    too_large = await client.post(
        "/api/v1/env-files/create",
        json={"env_file_name": "large", "env_file_text": "A=" + "x" * ENV_FILE_MAXIMUM_BYTES},
    )

    assert unreadable.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "line 2" in unreadable.json()["detail"]
    assert _SECRET_VALUE not in unreadable.text
    assert too_large.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "at most" in too_large.json()["detail"]
    assert "Split it into several env files" in too_large.json()["detail"]


async def test_a_deleted_version_keeps_its_number_and_hash_and_loses_its_text(
    env_files_api,
) -> None:
    client, session_factory = env_files_api
    created = await create_env_file(client)
    version_view = created["env_file_versions"][0]

    deleted = await client.post(
        "/api/v1/env-files/delete-version",
        json={"env_file_version_id": version_view["env_file_version_id"]},
    )
    deleted_again = await client.post(
        "/api/v1/env-files/delete-version",
        json={"env_file_version_id": version_view["env_file_version_id"]},
    )
    revealed = await client.post(
        "/api/v1/env-files/reveal",
        json={"env_file_version_id": version_view["env_file_version_id"]},
    )
    next_version = await client.post(
        "/api/v1/env-files/create-version",
        json={
            "env_file_id": created["env_file_id"],
            "based_on_env_file_version_number": 1,
            "env_file_text": "HF_TOKEN=\n",
        },
    )

    assert deleted.status_code == deleted_again.status_code == 200
    (deleted_view,) = deleted.json()["env_file_versions"]
    assert deleted_view["env_file_version_number"] == 1
    assert deleted_view["env_file_sha256"] == version_view["env_file_sha256"]
    assert deleted_view["env_file_variable_names"] == []
    assert deleted_view["deleted_at"] is not None
    assert deleted_view["deleted_by_username"] == "admin"
    assert revealed.status_code == status.HTTP_409_CONFLICT
    assert version_view["env_file_sha256"] in revealed.json()["detail"]
    assert "deleted" in revealed.json()["detail"]
    assert next_version.json()["env_file_versions"][1]["env_file_version_number"] == 2
    async with session_factory() as session:
        row = await session.get(EnvFileVersionRow, uuid.UUID(version_view["env_file_version_id"]))
        variable_names = (
            await session.scalars(
                select(EnvFileVersionVariableNameRow).where(
                    EnvFileVersionVariableNameRow.env_file_version_id
                    == uuid.UUID(version_view["env_file_version_id"])
                )
            )
        ).all()
    assert row is not None and row.encrypted_env_file_bytes is None
    assert variable_names == []
    delete_records = [
        row for row in await audit_rows(session_factory) if row.action == "env-file.delete-version"
    ]
    assert len(delete_records) == 1


async def test_a_version_that_cannot_be_decrypted_says_how_to_recover(
    env_files_api, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    client, _session_factory = env_files_api
    created = await create_env_file(client)
    other_secret_path = tmp_path / "other-config-encryption-key"
    other_secret_path.write_text("another-encryption-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "config_encryption_key_file", str(other_secret_path))

    revealed = await client.post(
        "/api/v1/env-files/reveal",
        json={"env_file_version_id": created["env_file_versions"][0]["env_file_version_id"]},
    )

    assert revealed.status_code == status.HTTP_409_CONFLICT
    assert "Restore the control plane's encryption secret" in revealed.json()["detail"]


async def test_malformed_and_unknown_ids_are_named(env_files_api) -> None:
    client, _session_factory = env_files_api

    malformed = await client.post(
        "/api/v1/env-files/reveal", json={"env_file_version_id": "not-an-id"}
    )
    unknown = await client.post(
        "/api/v1/env-files/reveal", json={"env_file_version_id": str(uuid.uuid4())}
    )

    assert malformed.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "'not-an-id' is not a valid id" in malformed.json()["detail"]
    assert unknown.status_code == status.HTTP_404_NOT_FOUND


def _request_with_body(path: str, body: bytes) -> Request:
    return Request(
        {
            "type": "http",
            "method": "POST",
            "path": path,
            "raw_path": path.encode(),
            "query_string": b"",
            "headers": [(b"content-type", b"application/json")],
            "server": ("test", 80),
            "scheme": "http",
            "state": {BODY_STATE_KEY: bytearray(body)},
        }
    )


def test_an_error_report_never_captures_an_env_files_text() -> None:
    """``KEY=value`` looks like nothing a free-text rule recognises, so the env file
    commands' bodies lose their text field before capture -- and a body that does not
    parse is not captured at all."""
    body = json.dumps({"env_file_name": "huggingface", "env_file_text": _ENV_FILE_TEXT})

    captured = capture_of(_request_with_body("/api/v1/env-files/create", body.encode()))
    unparsable = capture_of(
        _request_with_body("/api/v1/env-files/create", f"{{{_ENV_FILE_TEXT}".encode())
    )
    elsewhere = capture_of(_request_with_body("/api/v1/other/create", b'{"name": "kept"}'))

    assert captured is not None and captured.body is not None
    assert _SECRET_VALUE not in captured.body
    assert json.loads(captured.body) == {
        "env_file_name": "huggingface",
        "env_file_text": "[REDACTED]",
    }
    assert unparsable is not None and unparsable.body == "[REDACTED]"
    assert elsewhere is not None and elsewhere.body == '{"name": "kept"}'
