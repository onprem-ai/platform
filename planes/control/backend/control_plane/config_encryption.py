"""AES-GCM encryption of stored secrets under the config encryption key.

One key (CONFIG_ENCRYPTION_KEY_FILE, hashed to 32 bytes) serves every stored secret the
control plane keeps in PostgreSQL: the opt-in copies of API gateway key secrets and the
env file versions. Each purpose passes its own associated data, so a ciphertext written
for one purpose fails authentication when read as another.

A stored value is ``v1:`` + url-safe base64(nonce + ciphertext). The envelope lets a
future rotation of the config encryption key find, decrypt, and re-wrap every stored
value under a new key instead of losing them.

Encryption is small, bounded work, but callers run it through ``asyncio.to_thread``
because the key is read from a file on every call.
"""

import base64
import binascii
import hashlib
import os

from cryptography.exceptions import InvalidTag
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

from control_plane.config import read_required_secret, settings

#: Ahead of the base64 payload of every stored value.
CONFIG_ENCRYPTION_ENVELOPE = "v1"

CONFIG_ENCRYPTION_NONCE_BYTES = 12


def config_encryption_key() -> bytes:
    """The AES key: SHA-256 of the config encryption secret, as the license key derives it."""
    secret = read_required_secret(settings.config_encryption_key_file)
    return hashlib.sha256(secret.encode("utf-8")).digest()


def encrypt_under_config_encryption_key(
    secret_plaintext_bytes: bytes, associated_data: bytes
) -> str:
    """The stored value: ``v1:`` + base64(nonce + AES-GCM ciphertext of the plaintext).

    The parameter's name names a secret on purpose: an error report's stack trace drops
    the value of every local whose name does, so a failure here (a missing encryption
    secret file) cannot carry the plaintext into the report.
    """
    nonce = os.urandom(CONFIG_ENCRYPTION_NONCE_BYTES)
    ciphertext = AESGCM(config_encryption_key()).encrypt(
        nonce, secret_plaintext_bytes, associated_data
    )
    payload = base64.urlsafe_b64encode(nonce + ciphertext).decode("ascii")
    return f"{CONFIG_ENCRYPTION_ENVELOPE}:{payload}"


def decrypt_under_config_encryption_key(encrypted_value: str, associated_data: bytes) -> bytes:
    """The plaintext back from its stored value, with the complete reason when it cannot.

    Raises ``ValueError`` for a value that is not a well-formed payload and
    ``RuntimeError`` for one that fails authentication -- never returns a guess, because
    a stored secret that cannot be decrypted is a state the caller must be told about.
    """
    envelope, separator, payload = encrypted_value.partition(":")
    if envelope != CONFIG_ENCRYPTION_ENVELOPE or not separator or not payload:
        raise ValueError(
            f"the stored value is not a {CONFIG_ENCRYPTION_ENVELOPE}-enveloped payload "
            f"(starts {encrypted_value[:8]!r})"
        )
    try:
        raw = base64.urlsafe_b64decode(payload.encode("ascii"))
    except (binascii.Error, UnicodeError) as exc:
        raise ValueError(
            f"the stored value is not valid base64 ({type(exc).__name__}): {exc}"
        ) from exc
    nonce, ciphertext = raw[:CONFIG_ENCRYPTION_NONCE_BYTES], raw[CONFIG_ENCRYPTION_NONCE_BYTES:]
    if len(nonce) != CONFIG_ENCRYPTION_NONCE_BYTES or not ciphertext:
        raise ValueError("the stored value is incomplete (nonce or ciphertext missing)")
    try:
        return AESGCM(config_encryption_key()).decrypt(nonce, ciphertext, associated_data)
    except InvalidTag as exc:
        raise RuntimeError(
            "the stored value failed ciphertext authentication (InvalidTag); the "
            "encryption secret does not match the one this value was written with, or "
            "the value was written for another purpose"
        ) from exc
