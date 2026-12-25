"""Env files: named, encrypted, versioned files a replica runs with.

An env file carries what a deploy profile must not: API tokens, passwords, any value an
inference service reads from its environment. Every env file is secret. Its text is
stored as AES-GCM ciphertext under the config encryption key, the key the stored API
gateway key secrets use (``control_plane.config_encryption``), bound by its associated
data to the one version row it belongs to. What the control plane shows and records
about a version is its number, its SHA-256, its size, and the variable names it
defines -- never a value:

- the list is open to any signed-in operator and carries no value;
- ``reveal`` is the one command that returns a version's text: administrators only, one
  version per call, recorded in the audit log;
- log lines and audit records name the env file, the version number and its SHA-256;
- the request bodies that carry text are redacted from error report packages
  (``control_plane.error_reports.http``).

An env file's usage, chosen when it is made, says how a replica uses it:

- ``variables``: ``KEY=value`` lines, read into the containers' environment the way
  Compose reads an ``env_file``. Every save is checked line by line, and the list
  shows the variable names each version defines.
- ``mounted``: any text (a token, a certificate, a YAML or JSON configuration), put into
  the replica's containers read-only at a container path chosen when the env file is
  attached to the replica. Nothing about its content is checked or listed.

The name is the filename a replica sees, extension included (``engine.env``,
``hf-token.txt``). Every save is a new version, and a version is never changed.
Renaming an env file changes the filename future deploys render; a running replica
keeps the filename its deployment plan names. A version can be hard-deleted -- the way
out for a leaked secret -- which removes its ciphertext and its variable names and keeps
the row: its number, SHA-256, and who deleted it when, so a replica that pins it shows
it as removed instead of silently losing it.
"""

import asyncio
import hashlib
import logging
import re
import uuid
from datetime import UTC, datetime
from typing import Annotated, Literal

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import AfterValidator, BaseModel, ConfigDict, Field, SecretStr
from sqlalchemy import delete, func, select
from sqlalchemy.exc import IntegrityError
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.request_identity import source_address_of
from control_plane.config_encryption import (
    decrypt_under_config_encryption_key,
    encrypt_under_config_encryption_key,
)
from control_plane.database import get_session
from control_plane.env_file_syntax import EnvFileSyntaxError, env_file_variable_names
from control_plane.models import (
    DesiredInferenceServiceReplicaPinnedEnvFileRow,
    EnvFileRow,
    EnvFileVersionRow,
    EnvFileVersionVariableNameRow,
    UserRow,
)
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui

_STRICT = ConfigDict(extra="forbid", strict=True)

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/env-files", tags=["env files"])

#: What an env file's name may be: the name is the filename a replica sees, so it is
#: one plain filename with its extension (``engine.env``, ``hf-token.txt``, ``.env``):
#: 1 to 128 letters, digits, '.', '_' and '-', never a path. '.' and '..' match the
#: pattern and are refused by ``_refuse_a_dot_name``. The inference node enforces the
#: same rule.
ENV_FILE_NAME_PATTERN = r"^[A-Za-z0-9._-]{1,128}$"


def _refuse_a_dot_name(env_file_name: str) -> str:
    if env_file_name in {".", ".."}:
        raise ValueError(
            f"{env_file_name!r} names a directory, not a file; choose a filename such as "
            "engine.env"
        )
    return env_file_name


#: An env file's name as a request field: the pattern, then the '.' and '..' refusal.
EnvFileName = Annotated[
    str,
    Field(
        pattern=ENV_FILE_NAME_PATTERN,
        description=(
            "The env file's name: the filename a replica sees, extension included, "
            "such as engine.env or hf-token.txt. 1 to 128 letters, digits, '.', '_' "
            "or '-'; never '.' or '..'. A name another env file already has is "
            "refused."
        ),
    ),
    AfterValidator(_refuse_a_dot_name),
]

#: How a replica uses an env file: ``variables`` reads ``KEY=value`` lines into the
#: containers' environment; ``mounted`` puts the file into the containers, read-only,
#: at a container path chosen per replica.
EnvFileUsage = Literal["variables", "mounted"]

#: A container path a mounted env file may be put at: absolute, plain segments, no
#: '.' or '..', at most 512 characters. The inference node enforces the same rule.
ENV_FILE_CONTAINER_PATH_PATTERN = r"^(/[A-Za-z0-9._@+=,-]+)+$"
ENV_FILE_CONTAINER_PATH_MAXIMUM_CHARACTERS = 512

#: The largest env file version the control plane stores, in bytes of UTF-8 text.
#: Environment variables are small; a file this size is already thousands of them.
ENV_FILE_MAXIMUM_BYTES = 64 * 1024

#: Binds each ciphertext to env file versions and, with the version id appended, to
#: exactly one of them: a ciphertext copied into another row fails authentication.
_ENV_FILE_VERSION_ASSOCIATED_DATA_PREFIX = b"onprem-ai:control-plane:env-file-version:v1:"


def env_file_name_as_rendered(env_file_name: str) -> str:
    """The filename a deployment plan names for this env file: its name, as it is."""
    return env_file_name


def container_path_problem(container_path: str) -> str | None:
    """Why a container path cannot hold a mounted env file, or None when it can."""
    if len(container_path) > ENV_FILE_CONTAINER_PATH_MAXIMUM_CHARACTERS:
        return (
            f"is longer than {ENV_FILE_CONTAINER_PATH_MAXIMUM_CHARACTERS} characters"
        )
    if re.fullmatch(ENV_FILE_CONTAINER_PATH_PATTERN, container_path) is None:
        return (
            "is not an absolute path of plain segments: it starts with '/', and each "
            "segment uses letters, digits and . _ @ + = , -"
        )
    if any(segment in {".", ".."} for segment in container_path.split("/")):
        return "has a '.' or '..' segment"
    if container_path.rstrip("/") == "":
        return "is the container's root directory"
    return None


def env_file_sha256_of(secret_env_file_bytes: bytes) -> str:
    """The SHA-256 of one version's bytes, 64 lowercase hex, as the contract spells it.

    Not secret: a hash of the file identifies a version in logs, audit records and the UI.
    """
    return hashlib.sha256(secret_env_file_bytes).hexdigest()


def _associated_data_of(env_file_version_id: uuid.UUID) -> bytes:
    return _ENV_FILE_VERSION_ASSOCIATED_DATA_PREFIX + str(env_file_version_id).encode("ascii")


def _encrypt_env_file_bytes(env_file_version_id: uuid.UUID, secret_env_file_bytes: bytes) -> str:
    return encrypt_under_config_encryption_key(
        secret_env_file_bytes, _associated_data_of(env_file_version_id)
    )


def decrypt_env_file_bytes(env_file_version_id: uuid.UUID, encrypted_env_file_bytes: str) -> bytes:
    """One version's bytes back from their ciphertext.

    Raises ``ValueError`` or ``RuntimeError`` with the complete reason -- never a guess:
    a version that cannot be decrypted is a state the caller must be told about.
    """
    return decrypt_under_config_encryption_key(
        encrypted_env_file_bytes, _associated_data_of(env_file_version_id)
    )


class NewestEnvFileVersion(BaseModel):
    """The version a deploy or a restart pins for one attached env file: its newest."""

    model_config = _STRICT

    env_file_id: uuid.UUID
    env_file_name: str
    env_file_usage: EnvFileUsage
    env_file_version_id: uuid.UUID
    env_file_version_number: int
    env_file_sha256: str


def parsed_env_file_ids(field_name: str, raw_env_file_ids: list[str]) -> list[uuid.UUID]:
    """The ids of an attachment list, refused by name when one is not an id."""
    return [_parsed_id(field_name, raw_env_file_id) for raw_env_file_id in raw_env_file_ids]


async def newest_env_file_versions(
    database_session: AsyncSession, env_file_ids: list[uuid.UUID]
) -> list[NewestEnvFileVersion]:
    """The newest version of each env file, in the order given.

    Refuses (404) an id no env file has and (409) an env file whose newest version was
    deleted: a deleted version is usually a leaked secret, and quietly running the one
    before it would bring the leak back. The operator saves a new version first.
    """
    if not env_file_ids:
        return []
    env_files = {
        env_file.env_file_id: env_file
        for env_file in (
            await database_session.scalars(
                select(EnvFileRow).where(EnvFileRow.env_file_id.in_(env_file_ids))
            )
        ).all()
    }
    newest_versions: dict[uuid.UUID, EnvFileVersionRow] = {}
    for version in (
        await database_session.scalars(
            select(EnvFileVersionRow)
            .where(EnvFileVersionRow.env_file_id.in_(env_file_ids))
            .order_by(EnvFileVersionRow.env_file_version_number)
        )
    ).all():
        newest_versions[version.env_file_id] = version
    newest: list[NewestEnvFileVersion] = []
    for env_file_id in env_file_ids:
        env_file = env_files.get(env_file_id)
        if env_file is None:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail=(
                    f"No env file with id {env_file_id} exists. Pick the env files to "
                    "attach from the list under Configuration → Env files."
                ),
            )
        version = newest_versions.get(env_file_id)
        if version is None:
            raise RuntimeError(
                f"env file {env_file.env_file_name!r} ({env_file_id}) has no version; "
                "every env file is created with its first version"
            )
        if version.deleted_at is not None:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail=(
                    f"Env file {env_file.env_file_name!r} cannot be used: its newest "
                    f"version {version.env_file_version_number} was deleted. Save a new "
                    "version of it under Configuration → Env files, then try again."
                ),
            )
        newest.append(
            NewestEnvFileVersion(
                env_file_id=env_file_id,
                env_file_name=env_file.env_file_name,
                env_file_usage=_usage_of(env_file),
                env_file_version_id=version.env_file_version_id,
                env_file_version_number=version.env_file_version_number,
                env_file_sha256=version.env_file_sha256,
            )
        )
    return newest


class EnvFileVersionView(BaseModel):
    """One version as the list shows it: identifying, never readable.

    ``env_file_variable_names`` are the names the version defines, in file order, so the
    deploy flow can flag a variable two attached env files both define. They are empty
    for a deleted version, whose number, SHA-256 and deletion stay visible, and for a
    ``mounted`` env file, whose content is not read.
    """

    model_config = _STRICT

    env_file_version_id: str
    env_file_version_number: int
    env_file_sha256: str
    env_file_size_bytes: int
    env_file_variable_names: list[str]
    created_at: datetime
    # None when the user who saved it no longer exists.
    created_by_username: str | None
    deleted_at: datetime | None
    deleted_by_username: str | None
    # The replicas whose deployment plan runs with this version, so an administrator
    # sees who is affected before deleting it.
    pinned_by_inference_service_replica_ids: list[str]


class EnvFileView(BaseModel):
    """One env file with every version, newest last."""

    model_config = _STRICT

    env_file_id: str
    env_file_name: str
    env_file_usage: EnvFileUsage
    created_at: datetime
    created_by_username: str | None
    env_file_versions: list[EnvFileVersionView]


class EnvFileListResponse(BaseModel):
    model_config = _STRICT

    env_files: list[EnvFileView]


class CreateEnvFileRequest(BaseModel):
    """A new env file: its name and the text of its first version."""

    model_config = _STRICT

    env_file_name: EnvFileName
    env_file_usage: EnvFileUsage = Field(
        default="variables",
        description=(
            "How a replica uses the env file, fixed when it is made. 'variables' "
            "(the default): KEY=value lines, read into the containers' environment. "
            "'mounted': any text, put into the containers read-only at the container "
            "path given when the env file is attached to a replica."
        ),
    )
    # SecretStr so the request's repr -- a log line, a stack trace's locals -- is masked.
    env_file_text: SecretStr = Field(
        description=(
            "The complete text of the version, at most 65536 bytes as UTF-8. For a "
            "'variables' env file KEY=value lines, and a line that cannot be read is "
            "refused with its line number; for a 'mounted' env file any text. Stored "
            "encrypted and never shown in the list."
        )
    )


class CreateEnvFileVersionRequest(BaseModel):
    """The text of an env file's next version.

    ``based_on_env_file_version_number`` is the newest version the editor was showing;
    when another save landed in between, the save is refused rather than silently
    replacing text its author never saw.
    """

    model_config = _STRICT

    env_file_id: str = Field(
        description=(
            "The id of the env file, from the env_file_id field of "
            "GET /api/v1/env-files/list."
        )
    )
    based_on_env_file_version_number: int = Field(
        description=(
            "The newest version number the edit started from, from the "
            "env_file_version_number of the env file's last version in "
            "GET /api/v1/env-files/list. When another version was saved since, the "
            "save is refused so no one's change is silently replaced."
        )
    )
    env_file_text: SecretStr = Field(
        description=(
            "The complete text of the version, at most 65536 bytes as UTF-8. For a "
            "'variables' env file KEY=value lines, and a line that cannot be read is "
            "refused with its line number; for a 'mounted' env file any text. Stored "
            "encrypted and never shown in the list."
        )
    )


class RenameEnvFileRequest(BaseModel):
    model_config = _STRICT

    env_file_id: str = Field(
        description=(
            "The id of the env file, from the env_file_id field of "
            "GET /api/v1/env-files/list."
        )
    )
    env_file_name: EnvFileName


class RevealEnvFileVersionRequest(BaseModel):
    model_config = _STRICT

    env_file_version_id: str = Field(
        description=(
            "The UUID of the env file version to show, from the versions of an env file "
            "in GET /api/v1/env-files/list. Its values are secrets: the request is "
            "recorded in the audit log."
        )
    )


class RevealedEnvFileVersion(BaseModel):
    """One version's text, by an administrator's explicit act.

    Minimal on purpose: what identifies the version, and its text. Every other field is
    already in the list, and a smaller response is a smaller thing to log by mistake.
    """

    model_config = _STRICT

    env_file_id: str
    env_file_name: str
    env_file_version_number: int
    env_file_sha256: str
    env_file_text: str


class DeleteEnvFileVersionRequest(BaseModel):
    model_config = _STRICT

    env_file_version_id: str = Field(
        description=(
            "The id of the env file version to delete, from the env_file_version_id "
            "field of an entry in env_file_versions in GET /api/v1/env-files/list."
        )
    )


def _parsed_id(field_name: str, raw_id: str) -> uuid.UUID:
    try:
        return uuid.UUID(raw_id)
    except ValueError as exc:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"{field_name} {raw_id!r} is not a valid id: it must be the id the env "
                "file list shows"
            ),
        ) from exc


async def _require_env_file(database_session: AsyncSession, env_file_id: str) -> EnvFileRow:
    row = await database_session.get(EnvFileRow, _parsed_id("env_file_id", env_file_id))
    if row is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"No env file with id {env_file_id} exists.",
        )
    return row


async def _require_env_file_version(
    database_session: AsyncSession, env_file_version_id: str
) -> tuple[EnvFileRow, EnvFileVersionRow]:
    version = await database_session.get(
        EnvFileVersionRow, _parsed_id("env_file_version_id", env_file_version_id)
    )
    if version is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"No env file version with id {env_file_version_id} exists.",
        )
    env_file = await database_session.get(EnvFileRow, version.env_file_id)
    if env_file is None:
        raise RuntimeError(
            f"env file version {env_file_version_id} names env file {version.env_file_id}, "
            "which does not exist; the foreign key should have made this impossible"
        )
    return env_file, version


async def _acting_user_row(database_session: AsyncSession, administrator: User) -> UserRow:
    """The acting administrator's row, for who-saved-what."""
    row = await database_session.scalar(
        select(UserRow).where(UserRow.username == administrator.username)
    )
    if row is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The acting administrator {administrator.username!r} no longer exists, "
                "so there is nobody to record as the author of this change. Sign in "
                "again and retry."
            ),
        )
    return row


def _usage_of(env_file: EnvFileRow) -> EnvFileUsage:
    """The row's usage, checked against the vocabulary its check constraint holds."""
    if env_file.env_file_usage == "variables":
        return "variables"
    if env_file.env_file_usage == "mounted":
        return "mounted"
    raise RuntimeError(
        f"env file {env_file.env_file_name!r} ({env_file.env_file_id}) has the usage "
        f"{env_file.env_file_usage!r}, which the env_files check constraint should have "
        "refused"
    )


def _checked_env_file_bytes(
    secret_env_file_text: str, env_file_usage: EnvFileUsage
) -> tuple[bytes, list[str]]:
    """The version's bytes and variable names, or the refusal an editor can act on.

    A ``mounted`` env file's text is not read: any text is its content, and it defines
    no variables. The refusal names a line and what is wrong with it and never quotes
    the text: the text is a secret, and the 422 an editor receives is the one place the
    detail goes.
    """
    secret_env_file_bytes = secret_env_file_text.encode("utf-8")
    if len(secret_env_file_bytes) > ENV_FILE_MAXIMUM_BYTES:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"The env file is {len(secret_env_file_bytes)} bytes; an env file may be "
                f"at most {ENV_FILE_MAXIMUM_BYTES} bytes. Split it into several env files and "
                "attach them together."
            ),
        )
    if env_file_usage == "mounted":
        return secret_env_file_bytes, []
    try:
        variable_names = env_file_variable_names(secret_env_file_text)
    except EnvFileSyntaxError as exc:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=f"The env file cannot be read, {exc}. Correct the line and save again.",
        ) from exc
    return secret_env_file_bytes, variable_names


async def _new_env_file_version(
    database_session: AsyncSession,
    *,
    env_file_id: uuid.UUID,
    env_file_usage: EnvFileUsage,
    env_file_version_number: int,
    secret_env_file_text: SecretStr,
    created_by: UserRow,
) -> EnvFileVersionRow:
    """Add one version and its variable names to the session, encrypted."""
    secret_env_file_bytes, variable_names = _checked_env_file_bytes(
        secret_env_file_text.get_secret_value(), env_file_usage
    )
    env_file_version_id = uuid.uuid4()
    encrypted_env_file_bytes = await asyncio.to_thread(
        _encrypt_env_file_bytes, env_file_version_id, secret_env_file_bytes
    )
    version = EnvFileVersionRow(
        env_file_version_id=env_file_version_id,
        env_file_id=env_file_id,
        env_file_version_number=env_file_version_number,
        encrypted_env_file_bytes=encrypted_env_file_bytes,
        env_file_sha256=env_file_sha256_of(secret_env_file_bytes),
        env_file_size_bytes=len(secret_env_file_bytes),
        created_at=datetime.now(UTC),
        created_by_user_id=created_by.user_id,
    )
    database_session.add(version)
    # The version row first: the variable names point at it.
    await database_session.flush()
    database_session.add_all(
        EnvFileVersionVariableNameRow(
            env_file_version_id=env_file_version_id,
            env_file_variable_name=variable_name,
            position=position,
        )
        for position, variable_name in enumerate(variable_names)
    )
    return version


async def _env_file_views(
    database_session: AsyncSession, env_file_ids: list[uuid.UUID] | None = None
) -> list[EnvFileView]:
    """Every env file (or the ones named), ordered by name, with its versions."""
    env_file_query = select(EnvFileRow).order_by(EnvFileRow.env_file_name)
    if env_file_ids is not None:
        env_file_query = env_file_query.where(EnvFileRow.env_file_id.in_(env_file_ids))
    env_files = (await database_session.scalars(env_file_query)).all()
    listed_ids = [env_file.env_file_id for env_file in env_files]
    versions = (
        await database_session.scalars(
            select(EnvFileVersionRow)
            .where(EnvFileVersionRow.env_file_id.in_(listed_ids))
            .order_by(EnvFileVersionRow.env_file_version_number)
        )
    ).all()
    version_ids = [version.env_file_version_id for version in versions]
    variable_names_by_version: dict[uuid.UUID, list[str]] = {}
    for variable_name_row in (
        await database_session.scalars(
            select(EnvFileVersionVariableNameRow)
            .where(EnvFileVersionVariableNameRow.env_file_version_id.in_(version_ids))
            .order_by(EnvFileVersionVariableNameRow.position)
        )
    ).all():
        variable_names_by_version.setdefault(variable_name_row.env_file_version_id, []).append(
            variable_name_row.env_file_variable_name
        )
    replicas_by_version: dict[uuid.UUID, list[str]] = {}
    for pin in (
        await database_session.scalars(
            select(DesiredInferenceServiceReplicaPinnedEnvFileRow)
            .where(
                DesiredInferenceServiceReplicaPinnedEnvFileRow.env_file_version_id.in_(version_ids)
            )
            .order_by(DesiredInferenceServiceReplicaPinnedEnvFileRow.inference_service_replica_id)
        )
    ).all():
        replicas_by_version.setdefault(pin.env_file_version_id, []).append(
            pin.inference_service_replica_id
        )
    user_ids = {env_file.created_by_user_id for env_file in env_files}
    for version in versions:
        user_ids.add(version.created_by_user_id)
        if version.deleted_by_user_id is not None:
            user_ids.add(version.deleted_by_user_id)
    usernames = {
        user.user_id: user.username
        for user in (
            await database_session.scalars(select(UserRow).where(UserRow.user_id.in_(user_ids)))
        ).all()
    }
    versions_by_env_file: dict[uuid.UUID, list[EnvFileVersionView]] = {}
    for version in versions:
        versions_by_env_file.setdefault(version.env_file_id, []).append(
            EnvFileVersionView(
                env_file_version_id=str(version.env_file_version_id),
                env_file_version_number=version.env_file_version_number,
                env_file_sha256=version.env_file_sha256,
                env_file_size_bytes=version.env_file_size_bytes,
                env_file_variable_names=variable_names_by_version.get(
                    version.env_file_version_id, []
                ),
                created_at=version.created_at,
                created_by_username=usernames.get(version.created_by_user_id),
                deleted_at=version.deleted_at,
                deleted_by_username=(
                    usernames.get(version.deleted_by_user_id)
                    if version.deleted_by_user_id is not None
                    else None
                ),
                pinned_by_inference_service_replica_ids=replicas_by_version.get(
                    version.env_file_version_id, []
                ),
            )
        )
    return [
        EnvFileView(
            env_file_id=str(env_file.env_file_id),
            env_file_name=env_file.env_file_name,
            env_file_usage=_usage_of(env_file),
            created_at=env_file.created_at,
            created_by_username=usernames.get(env_file.created_by_user_id),
            env_file_versions=versions_by_env_file.get(env_file.env_file_id, []),
        )
        for env_file in env_files
    ]


async def _env_file_view(database_session: AsyncSession, env_file_id: uuid.UUID) -> EnvFileView:
    (view,) = await _env_file_views(database_session, [env_file_id])
    return view


def _api_trigger(route: str) -> AuditTrigger:
    return AuditTrigger(
        kind="api",
        context={"method": "POST", "route": route, "request_id": str(uuid.uuid4())},
    )


def _actor_of(administrator: User) -> UserActor:
    return UserActor.of(administrator)


def _client_ip_of(http_request: Request) -> str | None:
    return source_address_of(http_request)


async def _commit_or_report(database_session: AsyncSession, what_failed: str) -> None:
    try:
        await database_session.commit()
    except Exception as exc:
        await database_session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                f"Could not {what_failed}: the control plane failed while writing its "
                "records. An error report has been generated; contact support with the "
                "error report id in this response."
            ),
        ) from exc


async def _refuse_a_taken_name(
    database_session: AsyncSession, env_file_name: str, env_file_id: uuid.UUID | None = None
) -> None:
    holder = await database_session.scalar(
        select(EnvFileRow).where(EnvFileRow.env_file_name == env_file_name)
    )
    if holder is not None and holder.env_file_id != env_file_id:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"An env file named {env_file_name!r} already exists. Choose another "
                "name, or save a new version of that env file instead."
            ),
        )


@router.get("/list", **admin_ui(shared_with_agents()))
async def list_env_files(
    _authenticated_user: Annotated[User, Depends(require_permission(Permission.ENV_FILES_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> EnvFileListResponse:
    """Every env file with every version, deleted ones included -- never a value.

    Reading is open to any signed-in operator: which env files exist, which variables
    they define and which replicas run with them is diagnosis. Reading a value is the
    administrator's reveal.
    """
    return EnvFileListResponse(env_files=await _env_file_views(database_session))


@router.post("/create", status_code=status.HTTP_201_CREATED, **admin_ui(audited("env-file.create")))
async def create_env_file(
    request: CreateEnvFileRequest,
    http_request: Request,
    administrator: Annotated[User, Depends(require_permission(Permission.ENV_FILES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> EnvFileView:
    """Make an env file with its first version, stored encrypted; the answer shows the
    env file as the list does, never its text.

    Administrators only. Refused when another env file already has the name, when the
    text is larger than 65536 bytes, or, for a 'variables' env file, when a line of the
    text cannot be read. Existing env files are listed by GET /api/v1/env-files/list.
    """
    await _refuse_a_taken_name(database_session, request.env_file_name)
    creator = await _acting_user_row(database_session, administrator)
    env_file = EnvFileRow(
        env_file_id=uuid.uuid4(),
        env_file_name=request.env_file_name,
        env_file_usage=request.env_file_usage,
        created_at=datetime.now(UTC),
        created_by_user_id=creator.user_id,
    )
    database_session.add(env_file)
    await database_session.flush()
    version = await _new_env_file_version(
        database_session,
        env_file_id=env_file.env_file_id,
        env_file_usage=request.env_file_usage,
        env_file_version_number=1,
        secret_env_file_text=request.env_file_text,
        created_by=creator,
    )
    await record_audit(
        database_session,
        action="env-file.create",
        trigger=_api_trigger("/api/v1/env-files/create"),
        actor=_actor_of(administrator),
        client_ip=_client_ip_of(http_request),
        targets=[
            AuditTarget(kind="env-file", id=str(env_file.env_file_id)),
            AuditTarget(kind="env-file-version", id=str(version.env_file_version_id)),
        ],
        parameters={
            "env_file_name": env_file.env_file_name,
            "env_file_usage": env_file.env_file_usage,
            "env_file_version_number": version.env_file_version_number,
            "env_file_sha256": version.env_file_sha256,
        },
        outcome="succeeded",
    )
    await _commit_or_report(database_session, "store the env file")
    logger.info(
        "Created env file %r, version 1 (sha256 %s), by administrator %r",
        env_file.env_file_name,
        version.env_file_sha256,
        administrator.username,
    )
    return await _env_file_view(database_session, env_file.env_file_id)


@router.post("/create-version", **admin_ui(audited("env-file.create-version")))
async def create_env_file_version(
    request: CreateEnvFileVersionRequest,
    http_request: Request,
    administrator: Annotated[User, Depends(require_permission(Permission.ENV_FILES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> EnvFileView:
    """Save an env file's next version. Replicas keep the version they run with until
    they are restarted or redeployed, and show as behind until then."""
    env_file = await _require_env_file(database_session, request.env_file_id)
    newest_env_file_version_number = await database_session.scalar(
        select(func.max(EnvFileVersionRow.env_file_version_number)).where(
            EnvFileVersionRow.env_file_id == env_file.env_file_id
        )
    )
    if newest_env_file_version_number != request.based_on_env_file_version_number:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Env file {env_file.env_file_name!r} is at version "
                f"{newest_env_file_version_number}, and this edit started from version "
                f"{request.based_on_env_file_version_number}: someone saved in between. "
                "Reload the env file, apply your change to the newest version, and save "
                "again."
            ),
        )
    creator = await _acting_user_row(database_session, administrator)
    version = await _new_env_file_version(
        database_session,
        env_file_id=env_file.env_file_id,
        env_file_usage=_usage_of(env_file),
        env_file_version_number=(newest_env_file_version_number or 0) + 1,
        secret_env_file_text=request.env_file_text,
        created_by=creator,
    )
    await record_audit(
        database_session,
        action="env-file.create-version",
        trigger=_api_trigger("/api/v1/env-files/create-version"),
        actor=_actor_of(administrator),
        client_ip=_client_ip_of(http_request),
        targets=[
            AuditTarget(kind="env-file", id=str(env_file.env_file_id)),
            AuditTarget(kind="env-file-version", id=str(version.env_file_version_id)),
        ],
        parameters={
            "env_file_name": env_file.env_file_name,
            "env_file_version_number": version.env_file_version_number,
            "env_file_sha256": version.env_file_sha256,
        },
        outcome="succeeded",
    )
    try:
        await database_session.commit()
    except IntegrityError as exc:
        # Two saves raced past the version check; the unique version number let one in.
        await database_session.rollback()
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Another version of env file {env_file.env_file_name!r} was saved at the "
                "same moment. Reload the env file, apply your change to the newest "
                "version, and save again."
            ),
        ) from exc
    except Exception as exc:
        await database_session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                "Could not store the env file version: the control plane failed while "
                "writing its records. An error report has been generated; contact "
                "support with the error report id in this response."
            ),
        ) from exc
    logger.info(
        "Saved env file %r version %d (sha256 %s), by administrator %r",
        env_file.env_file_name,
        version.env_file_version_number,
        version.env_file_sha256,
        administrator.username,
    )
    return await _env_file_view(database_session, env_file.env_file_id)


@router.post("/rename", **admin_ui(audited("env-file.rename")))
async def rename_env_file(
    request: RenameEnvFileRequest,
    http_request: Request,
    administrator: Annotated[User, Depends(require_permission(Permission.ENV_FILES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> EnvFileView:
    """Give an env file a new name. Future deploys render the new filename; running
    replicas keep the filename their deployment plan names."""
    env_file = await _require_env_file(database_session, request.env_file_id)
    if env_file.env_file_name != request.env_file_name:
        await _refuse_a_taken_name(database_session, request.env_file_name, env_file.env_file_id)
        previous_env_file_name = env_file.env_file_name
        env_file.env_file_name = request.env_file_name
        await record_audit(
            database_session,
            action="env-file.rename",
            trigger=_api_trigger("/api/v1/env-files/rename"),
            actor=_actor_of(administrator),
            client_ip=_client_ip_of(http_request),
            targets=[AuditTarget(kind="env-file", id=str(env_file.env_file_id))],
            parameters={
                "previous_env_file_name": previous_env_file_name,
                "env_file_name": request.env_file_name,
            },
            outcome="succeeded",
        )
        await _commit_or_report(database_session, "rename the env file")
    return await _env_file_view(database_session, env_file.env_file_id)


@router.post("/reveal", **admin_ui(audited("env-file.reveal")))
async def reveal_env_file_version(
    request: RevealEnvFileVersionRequest,
    http_request: Request,
    administrator: Annotated[User, Depends(require_permission(Permission.ENV_FILES_REVEAL))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> RevealedEnvFileVersion:
    """One version's text, back out, by an administrator's act, recorded in the audit
    log as who revealed which version when."""
    env_file, version = await _require_env_file_version(
        database_session, request.env_file_version_id
    )
    if version.encrypted_env_file_bytes is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Version {version.env_file_version_number} of env file "
                f"{env_file.env_file_name!r} (sha256 {version.env_file_sha256}) was "
                "deleted; its text is gone. Reveal another version, or save a new one."
            ),
        )
    try:
        secret_env_file_bytes = await asyncio.to_thread(
            decrypt_env_file_bytes,
            version.env_file_version_id,
            version.encrypted_env_file_bytes,
        )
    except (RuntimeError, ValueError) as exc:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Version {version.env_file_version_number} of env file "
                f"{env_file.env_file_name!r} cannot be read: the control plane's "
                "encryption secret does not unlock it. Restore the control plane's "
                "encryption secret, or save a new version of the env file."
            ),
        ) from exc
    await record_audit(
        database_session,
        action="env-file.reveal",
        trigger=_api_trigger("/api/v1/env-files/reveal"),
        actor=_actor_of(administrator),
        client_ip=_client_ip_of(http_request),
        targets=[
            AuditTarget(kind="env-file", id=str(env_file.env_file_id)),
            AuditTarget(kind="env-file-version", id=str(version.env_file_version_id)),
        ],
        parameters={
            "env_file_name": env_file.env_file_name,
            "env_file_version_number": version.env_file_version_number,
            "env_file_sha256": version.env_file_sha256,
        },
        outcome="succeeded",
    )
    # The audit record is committed before the text leaves: a reveal nobody recorded
    # must not happen.
    await _commit_or_report(database_session, "record the reveal in the audit log")
    logger.info(
        "Revealed env file %r version %d (sha256 %s) to administrator %r",
        env_file.env_file_name,
        version.env_file_version_number,
        version.env_file_sha256,
        administrator.username,
    )
    return RevealedEnvFileVersion(
        env_file_id=str(env_file.env_file_id),
        env_file_name=env_file.env_file_name,
        env_file_version_number=version.env_file_version_number,
        env_file_sha256=version.env_file_sha256,
        env_file_text=secret_env_file_bytes.decode("utf-8"),
    )


@router.post("/delete-version", **admin_ui(audited("env-file.delete-version")))
async def delete_env_file_version(
    request: DeleteEnvFileVersionRequest,
    http_request: Request,
    administrator: Annotated[User, Depends(require_permission(Permission.ENV_FILES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> EnvFileView:
    """Hard-delete one version: its ciphertext and variable names are gone for good.

    The way out for a leaked secret. The row stays -- number, SHA-256, who deleted it
    when -- so a replica that pins the version shows it as removed, and the next save
    never reuses its number. Idempotent: deleting a deleted version returns the env file
    as it is.
    """
    env_file, version = await _require_env_file_version(
        database_session, request.env_file_version_id
    )
    if version.deleted_at is None:
        deleter = await _acting_user_row(database_session, administrator)
        version.encrypted_env_file_bytes = None
        version.deleted_at = datetime.now(UTC)
        version.deleted_by_user_id = deleter.user_id
        await database_session.execute(
            delete(EnvFileVersionVariableNameRow).where(
                EnvFileVersionVariableNameRow.env_file_version_id == version.env_file_version_id
            )
        )
        await record_audit(
            database_session,
            action="env-file.delete-version",
            trigger=_api_trigger("/api/v1/env-files/delete-version"),
            actor=_actor_of(administrator),
            client_ip=_client_ip_of(http_request),
            targets=[
                AuditTarget(kind="env-file", id=str(env_file.env_file_id)),
                AuditTarget(kind="env-file-version", id=str(version.env_file_version_id)),
            ],
            parameters={
                "env_file_name": env_file.env_file_name,
                "env_file_version_number": version.env_file_version_number,
                "env_file_sha256": version.env_file_sha256,
            },
            outcome="succeeded",
        )
        await _commit_or_report(database_session, "delete the env file version")
        logger.info(
            "Deleted env file %r version %d (sha256 %s), by administrator %r",
            env_file.env_file_name,
            version.env_file_version_number,
            version.env_file_sha256,
            administrator.username,
        )
    return await _env_file_view(database_session, env_file.env_file_id)
