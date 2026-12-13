"""The access token a model weight provider is downloaded with, stored encrypted.

Hugging Face serves a gated or private repository only to a request that carries the
access token of an account with access to it. An administrator stores that token under
Configuration → Providers. It is one row of ``control_plane_secrets``, encrypted under
the configuration encryption key with associated data of its own, and it is never
returned by any operation. Every inference node receives it in its desired state
(``DesiredState.huggingface_access_token``) and sends it on its requests to the Hugging
Face hub, and to no other host.

The OnPrem AI license key is the other provider credential (``control_plane.license_keys``).
"""

import asyncio

from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.config_encryption import (
    decrypt_under_config_encryption_key,
    encrypt_under_config_encryption_key,
)
from control_plane.models import ControlPlaneSecretRow

#: The providers that take an access token. OnPrem AI model storage takes the license
#: key instead.
ACCESS_TOKEN_PROVIDERS = frozenset({"huggingface"})

#: The ``control_plane_secrets`` name of the stored Hugging Face access token.
HUGGINGFACE_ACCESS_TOKEN_SECRET_NAME = "huggingface_access_token"
_HUGGINGFACE_ACCESS_TOKEN_ASSOCIATED_DATA = b"onprem-ai:control-plane:huggingface-access-token:v1"

#: The longest access token that is stored. Hugging Face's own are 37 characters.
ACCESS_TOKEN_MAXIMUM_LENGTH = 512


class MalformedAccessTokenError(ValueError):
    """An access token that cannot be stored. The message says why and never repeats
    the token."""


def checked_access_token(secret_access_token: str) -> str:
    """The token as it is stored: what was typed without the surrounding whitespace.

    The inference nodes send the token in an HTTP header as it is, so a token that
    cannot be a header value is refused here, where the person who typed it reads the
    reason, and not later by every download.
    """
    stripped_secret_access_token = secret_access_token.strip()
    if not stripped_secret_access_token:
        raise MalformedAccessTokenError("The access token is empty. Enter the token as Hugging Face shows it.")
    if len(stripped_secret_access_token) > ACCESS_TOKEN_MAXIMUM_LENGTH:
        raise MalformedAccessTokenError(
            f"The access token is {len(stripped_secret_access_token)} characters long; at most "
            f"{ACCESS_TOKEN_MAXIMUM_LENGTH} are accepted. Enter the token as Hugging Face shows it."
        )
    if not all(0x21 <= ord(character) <= 0x7E for character in stripped_secret_access_token):
        raise MalformedAccessTokenError(
            "The access token holds a space, a line break or a character that is not a plain "
            "letter, digit or symbol. Enter the token as Hugging Face shows it, on one line."
        )
    return stripped_secret_access_token


def _encrypt_access_token(secret_access_token: str) -> str:
    return encrypt_under_config_encryption_key(
        secret_access_token.encode("utf-8"), _HUGGINGFACE_ACCESS_TOKEN_ASSOCIATED_DATA
    )


def _decrypt_access_token(encrypted_access_token: str) -> str:
    return decrypt_under_config_encryption_key(
        encrypted_access_token, _HUGGINGFACE_ACCESS_TOKEN_ASSOCIATED_DATA
    ).decode("utf-8")


async def huggingface_access_token_is_configured(database_session: AsyncSession) -> bool:
    """Whether a Hugging Face access token is stored. Decrypts nothing."""
    row = await database_session.get(ControlPlaneSecretRow, HUGGINGFACE_ACCESS_TOKEN_SECRET_NAME)
    return bool(row and row.encrypted_value)


async def read_huggingface_access_token(database_session: AsyncSession) -> str | None:
    """The stored Hugging Face access token for the desired state, or None when none is
    stored. A stored value that cannot be decrypted raises with the complete reason."""
    row = await database_session.get(ControlPlaneSecretRow, HUGGINGFACE_ACCESS_TOKEN_SECRET_NAME)
    if row is None or not row.encrypted_value:
        return None
    try:
        return await asyncio.to_thread(_decrypt_access_token, row.encrypted_value)
    except (ValueError, RuntimeError) as exc:
        raise RuntimeError(
            "The stored Hugging Face access token cannot be decrypted "
            f"({type(exc).__name__}): {exc}. Store the token again under Configuration → "
            "Providers, or restore the configuration encryption key it was stored with."
        ) from exc


async def store_huggingface_access_token(
    database_session: AsyncSession, secret_access_token: str
) -> None:
    """Store a checked token encrypted, replacing any stored one. The caller commits."""
    encrypted_access_token = await asyncio.to_thread(_encrypt_access_token, secret_access_token)
    row = await database_session.get(ControlPlaneSecretRow, HUGGINGFACE_ACCESS_TOKEN_SECRET_NAME)
    if row is None:
        database_session.add(
            ControlPlaneSecretRow(
                secret_name=HUGGINGFACE_ACCESS_TOKEN_SECRET_NAME,
                encrypted_value=encrypted_access_token,
            )
        )
    else:
        row.encrypted_value = encrypted_access_token


async def clear_huggingface_access_token(database_session: AsyncSession) -> bool:
    """Remove the stored token. True when one was stored; the caller commits."""
    row = await database_session.get(ControlPlaneSecretRow, HUGGINGFACE_ACCESS_TOKEN_SECRET_NAME)
    if row is None:
        return False
    await database_session.delete(row)
    return True
