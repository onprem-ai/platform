"""Encrypted license-key persistence and API routes."""

import asyncio
import base64
import binascii
import hashlib
import os

from cryptography.exceptions import InvalidTag
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.config import read_required_secret, settings
from control_plane.database import get_session
from control_plane.license_validation import (
    LicenseValidationClient,
    LicenseValidationError,
    get_license_validation_client,
    validate_license_key_format,
)
from control_plane.models import ControlPlaneSecretRow
from control_plane.redaction import REDACTED, redact_text
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui

_LICENSE_KEY_SECRET_NAME = "license_key"
_LICENSE_KEY_ASSOCIATED_DATA = b"onprem-ai:control-plane:license-key:v1"
_NONCE_BYTES = 12

router = APIRouter(prefix="/api/config/license-key", tags=["config"])


class LicenseKeyConfig(BaseModel):
    """License-key status; the secret value is never returned."""

    model_config = ConfigDict(extra="forbid", strict=True)

    configured: bool


class LicenseKeyConfigUpdate(BaseModel):
    """A replacement entitlement license key."""

    model_config = ConfigDict(extra="forbid", strict=True)

    license_key: str = Field(
        min_length=1,
        max_length=256,
        description=(
            "The entitlement license key the operator received, 1 to 256 characters; "
            "surrounding whitespace is stripped. It is checked for format and validated "
            "before it is stored encrypted, and it is never returned by any operation."
        ),
    )


def _encryption_key() -> bytes:
    secret = read_required_secret(settings.config_encryption_key_file)
    return hashlib.sha256(secret.encode("utf-8")).digest()


def _encrypt_license_key(license_key: str) -> str:
    nonce = os.urandom(_NONCE_BYTES)
    ciphertext = AESGCM(_encryption_key()).encrypt(
        nonce,
        license_key.encode("utf-8"),
        _LICENSE_KEY_ASSOCIATED_DATA,
    )
    return base64.urlsafe_b64encode(nonce + ciphertext).decode("ascii")


def _decrypt_license_key(encrypted_license_key: str) -> str:
    try:
        payload = base64.urlsafe_b64decode(encrypted_license_key.encode("ascii"))
        nonce, ciphertext = payload[:_NONCE_BYTES], payload[_NONCE_BYTES:]
        if len(nonce) != _NONCE_BYTES or not ciphertext:
            raise ValueError("encrypted payload is incomplete")
        return AESGCM(_encryption_key()).decrypt(
            nonce,
            ciphertext,
            _LICENSE_KEY_ASSOCIATED_DATA,
        ).decode("utf-8")
    except InvalidTag as exc:
        raise RuntimeError(
            "Stored license key cannot be decrypted (InvalidTag): "
            "ciphertext authentication failed; verify the encryption secret and stored value"
        ) from exc
    except ValueError as exc:
        raise RuntimeError(
            "Stored license key cannot be decrypted: the stored value is not a "
            "well-formed encrypted payload; verify the encryption secret and the "
            "stored value"
        ) from exc


def _sanitized_exception_detail(exc: Exception, *secret_values: str) -> str:
    """The complete reason with the caller's known secrets and any generic secret removed."""
    detail = str(exc)
    for secret_value in secret_values:
        if secret_value:
            detail = detail.replace(secret_value, REDACTED)
    return f"{type(exc).__name__}: {redact_text(detail)}"


async def read_decrypted_license_key(session: AsyncSession) -> str | None:
    """Return the license key for internal consumers, or None when unset."""
    row = await session.get(ControlPlaneSecretRow, _LICENSE_KEY_SECRET_NAME)
    if row is None or not row.encrypted_value:
        return None
    return await asyncio.to_thread(_decrypt_license_key, row.encrypted_value)


@router.get("", response_model=LicenseKeyConfig, **admin_ui(shared_with_agents()))
async def get_license_key_config(
    _user: User = Depends(require_permission(Permission.SETTINGS_READ)),
    session: AsyncSession = Depends(get_session),
) -> LicenseKeyConfig:
    """Report whether an entitlement license key is stored; the key itself is never
    returned.

    Read only; any signed-in user may call it. The license key is what model downloads
    need; store one with PUT /api/config/license-key.
    """
    row = await session.get(ControlPlaneSecretRow, _LICENSE_KEY_SECRET_NAME)
    return LicenseKeyConfig(configured=bool(row and row.encrypted_value))


@router.put("", response_model=LicenseKeyConfig, **admin_ui())
async def set_license_key(
    body: LicenseKeyConfigUpdate,
    _user: User = Depends(require_permission(Permission.SETTINGS_WRITE)),
    session: AsyncSession = Depends(get_session),
    license_validation_client: LicenseValidationClient = Depends(get_license_validation_client),
) -> LicenseKeyConfig:
    """Validate an entitlement license key and store it encrypted, replacing any
    stored key; the answer reports only that a key is configured.

    Administrators only. Refused, with the reason and the validation's status code,
    when the key is malformed, the license server cannot be reached, or the license
    server rejects the key; nothing is stored then. Check
    the current state with GET /api/config/license-key.
    """
    license_key = body.license_key.strip()
    try:
        validate_license_key_format(license_key)
        await license_validation_client.validate(license_key)
    except LicenseValidationError as exc:
        raise HTTPException(status_code=exc.status_code, detail=str(exc)) from exc

    encrypted_license_key = ""
    try:
        encrypted_license_key = await asyncio.to_thread(_encrypt_license_key, license_key)
        row = await session.get(ControlPlaneSecretRow, _LICENSE_KEY_SECRET_NAME)
        if row is None:
            session.add(
                ControlPlaneSecretRow(
                    secret_name=_LICENSE_KEY_SECRET_NAME,
                    encrypted_value=encrypted_license_key,
                )
            )
        else:
            row.encrypted_value = encrypted_license_key
        await session.commit()
    except HTTPException:
        raise
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                "Failed to store license key "
                f"({_sanitized_exception_detail(exc, license_key, encrypted_license_key)})"
            ),
        ) from exc
    return LicenseKeyConfig(configured=True)


@router.delete("", response_model=LicenseKeyConfig, **admin_ui())
async def clear_license_key(
    _user: User = Depends(require_permission(Permission.SETTINGS_WRITE)),
    session: AsyncSession = Depends(get_session),
) -> LicenseKeyConfig:
    """Remove the stored entitlement license key, so the control plane has none.

    Administrators only. Clearing when no key is stored changes nothing and succeeds;
    the answer always reports the key as not configured. Check the current state with
    GET /api/config/license-key.
    """
    try:
        row = await session.get(ControlPlaneSecretRow, _LICENSE_KEY_SECRET_NAME)
        if row is not None:
            await session.delete(row)
            await session.commit()
    except Exception as exc:
        await session.rollback()
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                "Failed to clear the license key: the control plane failed "
                "while writing its records. An error report has been "
                "generated; contact support with the error report id in this "
                "response."
            ),
        ) from exc
    return LicenseKeyConfig(configured=False)
