"""The control plane's one redactor (docs/architecture/error-reports.md, "Redaction and access").

Everything that leaves this process as text -- an error message, a stored context value, a
local in a stack trace, a log line, a captured request body, a package file -- passes
through here first. The rule is not "remove anything that looks risky": it is remove the
secret and keep every other character, because an error an operator cannot act on is the
failure this whole design exists to end (CLAUDE.md error transparency).

Bounded, in-memory string work, so these are synchronous helpers.
"""

import re
from collections.abc import Mapping
from typing import Any

REDACTED = "[REDACTED]"

# Ordered: a PEM block first (it spans lines and would otherwise be chewed by the other
# rules), then credentials in a URL, then bearer tokens, then key-like assignments,
# then signed URL parameters.
_PEM_BLOCK = re.compile(r"-----BEGIN [A-Z ]+-----.*?-----END [A-Z ]+-----", re.DOTALL)
# User information in a URL, "http://user:password@host:port": a forward proxy's
# address carries its sign-in there (issue #348, decision E3), and the whole
# user:password is replaced, so a reader sees that the proxy signs in without seeing
# how. A password that nobody encoded can hold an @ itself: every part up to the last
# one goes. onprem-ai-ctl's own redactor redacts the same shape the same way.
_CREDENTIALS_IN_URL = re.compile(
    r"([a-z][a-z0-9+.-]{0,20}://)(?:[^/\s@]{1,256}@)+", re.IGNORECASE
)
_BEARER = re.compile(r"\bBearer\s+[^\s\"']+", re.IGNORECASE)
# Any authentication scheme, not only Bearer: "Authorization: Basic <base64>" carries a
# password. The scheme is kept because which one was used is diagnostic; the credential
# after it never is. The first word after the colon is only ever treated as a scheme when
# it is one of these; an unrecognised first word followed by more words is a sentence, not
# a credential, and is left alone.
_AUTHORIZATION_SCHEMES = frozenset(
    {
        "basic",
        "bearer",
        "digest",
        "negotiate",
        "ntlm",
        "hoba",
        "mutual",
        "aws4-hmac-sha256",
        "token",
        "apikey",
    }
)
_AUTHORIZATION_HEADER = re.compile(r"(?i)(authorization\s*:\s*)(\S+)(?:(\s+)(\S+))?")


def _redact_authorization_header(match: re.Match[str]) -> str:
    prefix, first_word, whitespace, second_word = match.groups()
    if second_word is None:
        # Nothing follows: the entire value is the credential, scheme or not.
        return f"{prefix}{REDACTED}"
    if first_word.lower() in _AUTHORIZATION_SCHEMES:
        return f"{prefix}{first_word}{whitespace}{REDACTED}"
    # An unrecognised first word followed by another word is a sentence, not a
    # credential -- never redact the word after an arbitrary first word.
    return match.group(0)


_LICENSE_KEY = re.compile(r"ONPRM(?:-[0-9A-Z]{5}){5}")
# A Hugging Face access token (Configuration → Providers), by its own shape: "hf_" and
# 30 or more letters and digits. It can stand alone in a message, with no header or
# assignment in front of it. A library name such as "hf_hub_download" has an underscore
# after the prefix and is kept.
_HUGGINGFACE_ACCESS_TOKEN = re.compile(r"\bhf_[A-Za-z0-9]{30,}\b")
_SECRET_KEY_WORDS = (
    r"password|passwd|secret|token|api[_-]?key|apikey|license[_-]?key|authorization|cookie"
    r"|credential"
)
# "api_key=<32 or more>" / "secret: <32 or more>" -- long opaque values only, so an
# assignment like "token_kind=bearer" keeps its readable value.
_SECRET_ASSIGNMENT = re.compile(
    rf"(?i)\b({_SECRET_KEY_WORDS})(\s*[:=]\s*\"?)([A-Za-z0-9_\-]{{32,}})"
)
# The inference node join token, in every spelling it is written in: the join command's
# flag (``--join-token <token>`` and ``--join-token=<token>``; the space-separated form is
# not an assignment), and an assignment of any length and quoting (``JOIN_TOKEN=...``,
# ``join_token='...'`` in a repr, ``join-token: ...``). ``--join-token-file <path>`` and
# the refusal codes (``join-token-used``) name no secret and are kept.
_JOIN_TOKEN_FLAG = re.compile(r"(?i)(--join-token)([ \t]+|=)[^\s'\"]+")
_JOIN_TOKEN_ASSIGNMENT = re.compile(
    r"(?i)\b(join[_-]?token['\"]?)(\s*[:=]\s*['\"]?)([^\s'\"&,;)}]+)"
)
_SIGNED_URL_PARAMETER = re.compile(
    r"(?i)([?&](?:X-Amz-Signature|X-Amz-Credential|sig|token|signature)=)[^&\s\"']+"
)
# The same words, matched as a whole word or a whole ``_``/``-``-separated segment of a
# name: "api_key" and "X-API-KEY" name a secret, "tokenizer" does not. This is what a
# stack trace's locals are filtered by, where the name is all there is to go on -- a
# password is short and looks like nothing in particular.
_SECRET_KEY_NAME = re.compile(rf"(?i)(?:^|[^0-9a-z])(?:{_SECRET_KEY_WORDS})(?:[^0-9a-z]|$)")
_DROPPED_HEADERS = frozenset({"cookie", "set-cookie", "authorization", "proxy-authorization"})


def is_secret_key(name: str) -> bool:
    """Whether a name -- a local, a field, a header -- names a secret.

    Public because the value behind such a name cannot be recognised on its own: a
    password is a short opaque string like any other, so the only thing that can be
    acted on is what it is called.
    """
    return bool(name) and _SECRET_KEY_NAME.search(name) is not None


def redact_text(text: str) -> str:
    """Replace secrets in free text and keep every other character."""
    redacted = _PEM_BLOCK.sub("[PEM REDACTED]", text)
    redacted = _CREDENTIALS_IN_URL.sub(rf"\g<1>{REDACTED}@", redacted)
    redacted = _AUTHORIZATION_HEADER.sub(_redact_authorization_header, redacted)
    redacted = _BEARER.sub(f"Bearer {REDACTED}", redacted)
    redacted = _LICENSE_KEY.sub("[LICENSE REDACTED]", redacted)
    redacted = _HUGGINGFACE_ACCESS_TOKEN.sub(REDACTED, redacted)
    redacted = _JOIN_TOKEN_FLAG.sub(rf"\1\2{REDACTED}", redacted)
    redacted = _JOIN_TOKEN_ASSIGNMENT.sub(rf"\1\2{REDACTED}", redacted)
    redacted = _SECRET_ASSIGNMENT.sub(rf"\1\2{REDACTED}", redacted)
    redacted = _SIGNED_URL_PARAMETER.sub(rf"\1{REDACTED}", redacted)
    return redacted


def redact_value(value: Any) -> Any:
    """Redact one JSON-shaped value, recursing into mappings and sequences."""
    if isinstance(value, Mapping):
        return redact_mapping(value)
    if isinstance(value, (list, tuple)):
        return [redact_value(item) for item in value]
    if isinstance(value, str):
        return redact_text(value)
    return value


def redact_mapping(mapping: Mapping[str, Any]) -> dict[str, Any]:
    """Replace values whose key names a secret; scan every other value as text."""
    redacted: dict[str, Any] = {}
    for key, value in mapping.items():
        if isinstance(key, str) and is_secret_key(key.strip()):
            redacted[key] = REDACTED
        else:
            redacted[key] = redact_value(value)
    return redacted


def redact_headers(headers: Mapping[str, str]) -> dict[str, str]:
    """Request headers with Cookie and Authorization dropped (error-reports.md, "The package")."""
    return {
        name: (REDACTED if name.strip().lower() in _DROPPED_HEADERS else redact_text(value))
        for name, value in headers.items()
    }
