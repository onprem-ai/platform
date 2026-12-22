"""Agent access by confirmation: the ticket, the second half of a two-part key, and
the instructions a person copies for their AI agent.

A person connects their agent without ever copying a key
(``docs/architecture/authentication.md``, "Agent access by confirmation"):

1. The person copies the instructions (``agent_access_instructions``), which carry a
   ticket: a signed value naming their account, valid for
   ``AGENT_ACCESS_TICKET_SECONDS``.
2. The agent makes the first half of a key itself and answers with a link that holds
   only that half's SHA-256 digest, the ticket and a name.
3. The signed-in person confirms the link; the create route
   (``control_plane_api_keys.create_control_plane_api_key``) checks the ticket and
   answers the second half (``key_second_half``), which the person gives to the agent.
4. The key is ``<first half>.<second half>``; ``control_plane.auth.
   hash_control_plane_api_key`` digests it the way the create route stored it.

Nothing here is stored. The ticket and the second half are both computed from the
control plane's signing secret (``settings.session_secret_key``, the secret the session
cookie and the recovery sign-in links use) and checked by computing them again, each
under its own purpose label, so neither can stand in for the other, for a session
cookie or for a recovery link.

Bounded, in-memory work, so these are synchronous helpers.
"""

import base64
import hashlib
import hmac
import re
import uuid
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any

from itsdangerous import BadSignature, SignatureExpired, URLSafeTimedSerializer

from control_plane.config import settings

#: How long a ticket works, from the moment the instructions were copied.
AGENT_ACCESS_TICKET_SECONDS = 15 * 60
#: Keeps a ticket apart from everything else the signing secret signs.
_AGENT_ACCESS_TICKET_SALT = "onprem-ai:control-plane:agent-access-ticket:v1"
#: Keeps the key the second half is made with apart from everything else the signing
#: secret is used for.
_KEY_SECOND_HALF_PURPOSE = b"onprem-ai:control-plane:agent-key-second-half:v1"

#: How many base32 characters the second half has: 40 bits. A person carries it from
#: the confirm page to their agent, so it is as short as a device code, shown in two
#: groups of four. It is worth something only together with the first half, which
#: never leaves the agent's machine.
KEY_SECOND_HALF_CHARACTERS = 8

#: The digest of a first half as the create route takes it: the lowercase hex SHA-256
#: of the half's UTF-8 bytes, the spelling of ``auth.hash_control_plane_api_key``.
AGENT_KEY_HALF_DIGEST_PATTERN = re.compile(r"[0-9a-f]{64}")

#: The page the agent's link opens; the digest, the ticket and the name follow in the
#: fragment, which a browser never sends to a server.
AGENT_ACCESS_CONFIRM_PAGE_PATH = "/mcp-access/confirm"

#: The instructions' text, with ``@@NAME@@`` where a value of this control plane goes.
_INSTRUCTIONS_TEMPLATE_PATH = Path(__file__).with_name("agent_access_instructions.md")
_INSTRUCTIONS_TEMPLATE = _INSTRUCTIONS_TEMPLATE_PATH.read_text(encoding="utf-8")
_PLACEHOLDER = re.compile(r"@@[A-Z_]+@@")

#: The next step of every refusal of an agent's link: the agent makes a new first half.
COPY_THE_INSTRUCTIONS_AGAIN = (
    "Copy the instructions again under Settings → MCP access and give them to your AI "
    "agent: it makes a new first half and answers with a new link."
)


class AgentAccessTicketRefused(Exception):
    """A ticket that cannot be used: ``cause`` says why and ``fix`` the next steps, in
    operator words, for the caller's operator message."""

    def __init__(self, cause: str, fix: list[str]) -> None:
        super().__init__(cause)
        self.cause = cause
        self.fix = fix


def _ticket_serializer() -> URLSafeTimedSerializer:
    return URLSafeTimedSerializer(settings.session_secret_key, salt=_AGENT_ACCESS_TICKET_SALT)


def issue_agent_access_ticket(user_id: uuid.UUID) -> tuple[str, datetime]:
    """A ticket for the account ``user_id`` and the moment it stops working. The ticket
    is not stored and not single use: it serves every request of that account within
    its ``AGENT_ACCESS_TICKET_SECONDS``, and alone it opens nothing."""
    serializer = _ticket_serializer()
    ticket = serializer.dumps({"user_id": str(user_id)})
    signed_at: datetime
    _payload, signed_at = serializer.loads(ticket, return_timestamp=True)
    return ticket, signed_at + timedelta(seconds=AGENT_ACCESS_TICKET_SECONDS)


def check_agent_access_ticket(ticket: str, user_id: uuid.UUID) -> None:
    """Return when ``ticket`` was made by this control plane for the account ``user_id``
    within the last ``AGENT_ACCESS_TICKET_SECONDS``; raise ``AgentAccessTicketRefused``
    with the reason and the next step otherwise."""
    try:
        payload: Any = _ticket_serializer().loads(ticket, max_age=AGENT_ACCESS_TICKET_SECONDS)
    except SignatureExpired as exc:
        raise AgentAccessTicketRefused(
            "the link's ticket has expired: the instructions it came from were copied "
            f"more than {AGENT_ACCESS_TICKET_SECONDS // 60} minutes ago",
            [COPY_THE_INSTRUCTIONS_AGAIN],
        ) from exc
    except BadSignature as exc:
        raise AgentAccessTicketRefused(
            "the link's ticket is not valid: it is incomplete, or this control plane "
            "did not make it",
            [
                "Open the whole link your AI agent sent, without changing it.",
                f"Or: {COPY_THE_INSTRUCTIONS_AGAIN}",
            ],
        ) from exc
    try:
        ticket_user_id = str(payload["user_id"])
    except (KeyError, TypeError) as exc:
        raise AgentAccessTicketRefused(
            "the link's ticket is not valid: it names no account", [COPY_THE_INSTRUCTIONS_AGAIN]
        ) from exc
    if ticket_user_id != str(user_id):
        raise AgentAccessTicketRefused(
            "the instructions this link came from were copied by another account",
            [
                "Sign in with the account that copied the instructions, and open the "
                "link again.",
                f"Or, with this account: {COPY_THE_INSTRUCTIONS_AGAIN}",
            ],
        )


def key_second_half(agent_key_half_digest: str) -> str:
    """The second half of the two-part key whose first half has this digest: the first
    ``KEY_SECOND_HALF_CHARACTERS`` characters of the base32 text (RFC 4648 alphabet,
    uppercase, so it holds no dot) of HMAC-SHA-256 over the digest. The HMAC's key is
    itself HMAC-SHA-256 of the purpose label under the control plane's signing secret.

    The same digest always gives the same second half, and it is stored nowhere: it
    cannot be predicted without the signing secret, and it opens something only while
    the key's row exists, is not revoked and has not expired."""
    purpose_key = hmac.new(
        settings.session_secret_key.encode("utf-8"), _KEY_SECOND_HALF_PURPOSE, hashlib.sha256
    ).digest()
    code = hmac.new(purpose_key, agent_key_half_digest.encode("utf-8"), hashlib.sha256).digest()
    return base64.b32encode(code).decode("ascii")[:KEY_SECOND_HALF_CHARACTERS]


def root_certificate_file_name(origin: str) -> str:
    """The name of the file an agent keeps this control plane's root certificate in:
    the origin's host and port with every character outside letters, digits, dots and
    hyphens as a hyphen, so it is one safe file name in a shell
    (``https://[2001:db8::10]:3443`` gives ``2001-db8-10-3443.root-ca.crt``)."""
    address = origin.split("://", 1)[-1]
    return re.sub(r"[^A-Za-z0-9.]+", "-", address).strip("-") + ".root-ca.crt"


def agent_access_instructions(
    *,
    origin: str,
    mcp_endpoint_url: str,
    username: str,
    ticket: str,
    ticket_expires_at: datetime,
    root_certificate_pem: str,
) -> str:
    """The instructions as Markdown text, for an AI agent to follow: every value in
    them is this control plane's own (``origin`` as ``https://10.0.4.10:3443``, the MCP
    endpoint's address, the account that copied them, its ticket and when the ticket
    stops working, in UTC). The text holds no key.

    ``root_certificate_pem`` is the control plane's active root certificate. The text
    carries it, so the agent checks the control plane's certificate against it without
    asking the person for a file: the person copies the text from their signed-in
    page, which makes the text a trusted way to hand a public certificate over. The
    agent keeps it in a file named after ``origin`` and uses it only when the
    machine's own trusted certificates do not accept the control plane's."""
    values = {
        "@@ORIGIN@@": origin,
        "@@MCP_ENDPOINT_URL@@": mcp_endpoint_url,
        "@@USERNAME@@": username,
        "@@TICKET@@": ticket,
        "@@TICKET_EXPIRES_AT@@": ticket_expires_at.astimezone(UTC).strftime(
            "%Y-%m-%d %H:%M:%S UTC"
        ),
        "@@TICKET_MINUTES@@": str(AGENT_ACCESS_TICKET_SECONDS // 60),
        "@@ROOT_CA_PEM@@": root_certificate_pem.strip(),
        "@@ROOT_CA_FILE_NAME@@": root_certificate_file_name(origin),
    }
    unknown = sorted(set(_PLACEHOLDER.findall(_INSTRUCTIONS_TEMPLATE)) - set(values))
    if unknown:
        raise RuntimeError(
            f"{_INSTRUCTIONS_TEMPLATE_PATH.name} names placeholders no value is given "
            f"for: {', '.join(unknown)}"
        )
    return _PLACEHOLDER.sub(lambda match: values[match.group(0)], _INSTRUCTIONS_TEMPLATE)
