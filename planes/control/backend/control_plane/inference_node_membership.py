"""An inference node's membership in the control plane: join tokens, joining, leaving,
certificate renewal, and the certificate check every connection of a node passes.

An inference node joins only with a join token the control plane's operator created
(the Add Inference Node dialog, or the control plane installer for the inference node
on its own machine). The token is single use, valid for 15 minutes, and stored only as
its SHA-256 digest. Joining trades the token and a certificate signing request for an
inference node certificate naming the node's id in a URI SAN; from then on every
connection presents that certificate, and the control plane binds the connection to the
id the certificate names, never to the one a message claims. The control plane's edge
proxy terminates the node's TLS connection, verifies the certificate against the trust
bundle, and forwards it with each call in the ``x-inference-node-certificate`` metadata
(``presented_inference_node_certificate``); this module checks it against PostgreSQL.
docs/architecture/certificate-management.md, "Joining" and "Runtime".

Every refusal an operator can resolve is a ``MembershipRefusal``, answered the way
contracts/management.md ("Refusals") specifies: the status message is the operator's
message and next step alone, and the reason the inference node reads (contract
vocabulary) travels beside it as a ``google.rpc.ErrorInfo`` in the status details. A
defect (a key that does not decrypt, a signing failure) is a ``CertificateAuthorityError``
the caller reports.
"""

import base64
import hashlib
import logging
import secrets
import shlex
import uuid
from collections.abc import Awaitable, Callable, Iterable, Mapping
from typing import NoReturn
from datetime import UTC, datetime, timedelta
from urllib.parse import unquote

import grpc
from cryptography import x509
from google.protobuf.any_pb2 import Any
from google.rpc import error_details_pb2, status_pb2
from grpc_status import rpc_status
from cryptography.exceptions import InvalidSignature
from grpc import aio
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from pydantic import BaseModel, ConfigDict, SecretStr
from sqlalchemy import select, update
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.audit import Actor, AuditTrigger, SystemActor, record_audit
from control_plane.certificate_authority import (
    DEFAULT_INFERENCE_NODE_CERTIFICATE_LIFETIME_DAYS,
    CertificateAuthorityError,
    CertificateSigningRequestError,
    certificate_signing_request_public_key,
    der_sha256_fingerprint,
    inference_node_certificate_is_valid,
    inference_node_certificate_was_issued,
    inference_node_id_of_certificate,
    issue_inference_node_certificate,
    revoke_inference_node_certificates,
    server_issuing_root,
    trusted_roots,
)
from control_plane.config import DEFAULT_SOFTWARE_RELEASE_URL
from control_plane.inference_node_administrative_state import (
    IDENTITY_ADOPTION_REQUESTED_BY,
    INFERENCE_NODE_REMOVED_CODE,
    InferenceNodeAdministrativeState,
    inference_node_removed_detail,
    transition_inference_node_administrative_state,
)
from control_plane.models import (
    ControlPlaneSettingsRow,
    InferenceNodeHardwareIdentityRow,
    InferenceNodeJoinTokenRow,
    InferenceNodeRow,
)

logger = logging.getLogger("uvicorn.error")

#: How long a join token is valid from its creation.
JOIN_TOKEN_LIFETIME = timedelta(minutes=15)

#: The random bytes a join token is made of.
JOIN_TOKEN_BYTES = 32

#: The stable refusal codes of joining and of an inference node's connection. Contract
#: vocabulary: the inference node reads them, so they never change.
JOIN_TOKEN_UNKNOWN_CODE = "join-token-unknown"
JOIN_TOKEN_EXPIRED_CODE = "join-token-expired"
JOIN_TOKEN_USED_CODE = "join-token-used"
PREVIOUS_INFERENCE_NODE_NOT_REMOVED_CODE = "previous-inference-node-not-removed"
PREVIOUS_INFERENCE_NODE_PROOF_INVALID_CODE = "previous-inference-node-proof-invalid"
CERTIFICATE_SIGNING_REQUEST_INVALID_CODE = "certificate-signing-request-invalid"
INFERENCE_NODE_CERTIFICATE_MISSING_CODE = "inference-node-certificate-missing"
INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED_CODE = "inference-node-certificate-not-recognized"
INFERENCE_NODE_IDENTITY_MISMATCH_CODE = "inference-node-identity-mismatch"

#: Where the operator gets a new join token, in the control plane's own words.
_ADD_INFERENCE_NODE = "Servers → Add Inference Node"

#: What a join token may join (``inference_node_join_tokens.join_token_purpose``): an
#: inference node, the one purpose there is.
INFERENCE_NODE_JOIN_TOKEN_PURPOSE = "inference-node"

#: Where a new join token comes from, in the operator's words.
_NEW_JOIN_TOKEN_STEP = (
    f"Copy a new command from {_ADD_INFERENCE_NODE} in the control plane, then run it again."
)

#: Who asked, in the audit record of a leave.
LEAVE_REQUESTED_BY = "inference node uninstall"

#: Who asked, in the audit record of a removed node joining again.
REJOIN_REQUESTED_BY = "inference node connect"

#: How a removed node proved it is the node it asks to come back as, in the audit
#: record of its rejoin: a signature by the node's previous private key.
REJOIN_PROOF_METHOD = "previous-key"

#: The domain separation of the rejoin proof: the signed message starts with it, so a
#: signature made for anything else never passes as a rejoin proof. Contract vocabulary
#: (EnrollInferenceNodeRequest.previous_inference_node_proof); the inference node
#: writes the same bytes.
REJOIN_PROOF_DOMAIN = b"onprem-ai inference node rejoin v1"

#: The audit trigger context of the enrollment service's calls.
_ENROLLMENT_SERVICE = "onprem_ai.platform.v1.InferenceNodeEnrollmentService"

#: The audit trigger context of a change a message on the management stream made.
_MANAGEMENT_SERVICE = "onprem_ai.platform.v1.InferenceManagementService"

_STRICT = ConfigDict(extra="forbid", strict=True)


def _now() -> datetime:
    return datetime.now(UTC)


def _as_utc(value: datetime) -> datetime:
    return value if value.tzinfo is not None else value.replace(tzinfo=UTC)


def join_token_digest(join_token: str) -> str:
    """The lowercase hex SHA-256 of a join token: the only form it is stored in."""
    return hashlib.sha256(join_token.encode("utf-8")).hexdigest()


#: The ErrorInfo domain of every refusal (contracts/management.md, "Refusals"). Contract
#: vocabulary and nothing else: it is the refusal domain only, never a TLS server name
#: or a certificate name. The API gateway refuses the inference API tunnel under the
#: same domain, since its reasons mean the same thing.
REFUSAL_DOMAIN = "management.control-plane.onprem-ai.invalid"


def refusal_reason(code: str) -> str:
    """A refusal's ErrorInfo reason: its lowercase-hyphenated code in UPPER_SNAKE_CASE
    (``inference-node-removed`` is ``INFERENCE_NODE_REMOVED``). One spelling derived
    from the other, so the two can never name different refusals."""
    return code.upper().replace("-", "_")


class MembershipRefusal(Exception):
    """A refusal the operator or the inference node can resolve.

    It is answered the way contracts/management.md ("Refusals") specifies: ``kind`` is
    the gRPC status class (``invalid-argument``, ``failed-precondition``,
    ``unauthenticated`` or ``permission-denied``); ``message`` is the operator's message
    alone, what happened and the next step, with no code in it; ``reason`` and
    ``metadata`` travel in the status details as a ``google.rpc.ErrorInfo``, and are what
    a client branches on. ``code`` is the same refusal's lowercase spelling, used where
    an ``ErrorDetail`` carries it and in logs.
    """

    def __init__(
        self, code: str, kind: str, detail: str, metadata: Mapping[str, str] | None = None
    ) -> None:
        self.code = code
        self.reason = refusal_reason(code)
        self.kind = kind
        self.message = detail
        self.metadata: dict[str, str] = dict(metadata or {})
        super().__init__(self.message)


class CreatedJoinToken(BaseModel):
    """A join token just created: the token itself, shown once and never stored, its
    expiry, and the root certificate fingerprint the install command pins.

    The token is a ``SecretStr``: its repr and str are masked, so a model printed into a
    log line or an error report's trace never carries it. Code that hands the token on
    reads it with ``get_secret_value()``.
    """

    model_config = _STRICT

    join_token: SecretStr
    expires_at: datetime
    ca_sha256: str


async def create_join_token(
    database_session: AsyncSession,
    *,
    created_by_user_id: uuid.UUID | None,
    trigger: AuditTrigger,
    actor: Actor,
    requested_by: str | None = None,
    now: datetime | None = None,
) -> CreatedJoinToken:
    """Create one join token, joining the caller's transaction; the caller commits.

    The one implementation behind the Add Inference Node dialog and the control plane
    installer's local command. Only the digest is stored; the audit record names the
    expiry and the purpose, never the token.
    """
    # The root the join command pins is the one the enrollment endpoint's chain ends
    # in: during a root rotation, the retiring root until every inference node renewed
    # from the new one.
    root = await server_issuing_root(database_session, now)
    if root is None:
        raise CertificateAuthorityError(
            "no active root certificate exists, so no join token can name one"
        )
    created_at = now or _now()
    join_token = base64.urlsafe_b64encode(secrets.token_bytes(JOIN_TOKEN_BYTES)).decode(
        "ascii"
    ).rstrip("=")
    expires_at = created_at + JOIN_TOKEN_LIFETIME
    database_session.add(
        InferenceNodeJoinTokenRow(
            join_token_sha256=join_token_digest(join_token),
            created_at=created_at,
            expires_at=expires_at,
            created_by_user_id=created_by_user_id,
            used_at=None,
            used_by_inference_node_id=None,
            join_token_purpose=INFERENCE_NODE_JOIN_TOKEN_PURPOSE,
        )
    )
    parameters: dict[str, str] = {
        "expires_at": expires_at.isoformat(),
        "join_token_purpose": INFERENCE_NODE_JOIN_TOKEN_PURPOSE,
    }
    if requested_by is not None:
        parameters["requested_by"] = requested_by
    await record_audit(
        database_session,
        action="inference-node.create-join-token",
        trigger=trigger,
        actor=actor,
        parameters=parameters,
        outcome="succeeded",
    )
    return CreatedJoinToken(
        join_token=SecretStr(join_token), expires_at=expires_at, ca_sha256=root.sha256_fingerprint
    )


def _join_commands_tail(ca_sha256: str, join_token: SecretStr) -> str:
    return (
        f"--control-plane-root-certificate-sha256 {shlex.quote(ca_sha256)} "
        f"--join-token {shlex.quote(join_token.get_secret_value())}"
    )


#: The address the inference node's installer is served at. ``/v<release>`` after it
#: is that release's own script, which every release publishes, a candidate too; the
#: address alone is the newest stable release's, which can be older than this control
#: plane and then refuses its options. The script fetches everything after its start
#: from the software release URL (``SOFTWARE_RELEASE_URL``), which the command
#: names only when it is not the default.
INFERENCE_NODE_INSTALLER_URL = "https://get.onprem.ai/node"
DEFAULT_SOFTWARE_RELEASE_URL = DEFAULT_SOFTWARE_RELEASE_URL


def install_command(
    software_release_url: str, management_address: str, ca_sha256: str, join_token: SecretStr
) -> str:
    """The command that installs the inference node software on a new machine and joins
    it: the installer at get.onprem.ai, every control-plane machine's address
    (``management_address``, comma-separated), the root fingerprint to pin, and the join token; and the software release URL when this control plane
    downloads its releases from another one (a mirror), so the node downloads from
    the same place. Every value is shell-quoted: the command is pasted into a shell.
    The installer runs as the operator's user and asks for sudo once, for the steps
    that need root; run as root, it asks for nothing.

    It names ``--release``, this control plane's own release: an inference node is
    installed at its control plane's release and is updated only from it
    (docs/architecture/updates.md, "Carrying out one step"). A development build names none."""
    from control_plane.build_version import installed_build_version
    from control_plane.software_updates.compatibility import release_of_build

    release = release_of_build(installed_build_version())
    installer_url, release_option = INFERENCE_NODE_INSTALLER_URL, ""
    if release is not None:
        installer_url = f"{INFERENCE_NODE_INSTALLER_URL}/v{release.exact}"
        release_option = f"--release {shlex.quote(release.exact)} "
    release_url = software_release_url.rstrip("/")
    mirror = (
        f"--software-release-url {shlex.quote(release_url)} "
        if release_url != DEFAULT_SOFTWARE_RELEASE_URL
        else ""
    )
    return (
        f"curl -fsSL {shlex.quote(installer_url)} | sh -s -- "
        f"{release_option}{mirror}--control-plane-addresses {shlex.quote(management_address)} "
        f"{_join_commands_tail(ca_sha256, join_token)}"
    )


def connect_command(management_address: str, ca_sha256: str, join_token: SecretStr) -> str:
    """The command that joins an inference node already installed on its machine again:
    after it was removed, or to move it to this control plane. Every value is
    shell-quoted: the command is pasted into a root shell."""
    return (
        "sudo onprem-ai-node connect "
        f"--control-plane-addresses {shlex.quote(management_address)} "
        f"{_join_commands_tail(ca_sha256, join_token)}"
    )


class EnrolledInferenceNode(BaseModel):
    """What joining hands the inference node."""

    model_config = _STRICT

    inference_node_id: uuid.UUID
    inference_node_certificate_pem: str
    trust_bundle_pem: list[str]


async def inference_node_certificate_lifetime_days(database_session: AsyncSession) -> int:
    """The lifetime the settings row names, or the default when it names none."""
    lifetime = await database_session.scalar(
        select(ControlPlaneSettingsRow.inference_node_certificate_lifetime_days).where(
            ControlPlaneSettingsRow.singleton_key == 1
        )
    )
    return lifetime if lifetime is not None else DEFAULT_INFERENCE_NODE_CERTIFICATE_LIFETIME_DAYS


async def trust_bundle_pem(database_session: AsyncSession) -> list[str]:
    """The trust bundle: one PEM string per trusted root, the active one first."""
    return [root.certificate_pem for root in await trusted_roots(database_session)]


def _parse_previous_inference_node_id(value: str) -> uuid.UUID | None:
    if not value:
        return None
    try:
        return uuid.UUID(value)
    except ValueError as error:
        raise MembershipRefusal(
            PREVIOUS_INFERENCE_NODE_NOT_REMOVED_CODE,
            "invalid-argument",
            f"This machine asks to come back as inference node {value!r}, which is not an "
            f"inference node id ({error}). Its identity file is damaged. Add the machine "
            f"as a new inference node with the install command from {_ADD_INFERENCE_NODE}.",
            {"inference_node_id": value},
        ) from error


async def consumable_join_token(
    database_session: AsyncSession, join_token: str, now: datetime
) -> InferenceNodeJoinTokenRow:
    """The join token's row, when it exists, is unused and unexpired; otherwise the
    refusal naming where a new one comes from."""
    next_step = _NEW_JOIN_TOKEN_STEP
    row = (
        await database_session.get(InferenceNodeJoinTokenRow, join_token_digest(join_token))
        if join_token
        else None
    )
    if row is None:
        raise MembershipRefusal(
            JOIN_TOKEN_UNKNOWN_CODE,
            "invalid-argument",
            "The control plane does not know this join token. Check that it was copied "
            f"completely. {next_step}",
        )
    if row.used_at is not None:
        raise MembershipRefusal(
            JOIN_TOKEN_USED_CODE,
            "failed-precondition",
            f"This join token was already used at {_as_utc(row.used_at):%Y-%m-%d %H:%M} UTC; "
            f"each join token can be used once. {next_step}",
        )
    if now >= _as_utc(row.expires_at):
        raise MembershipRefusal(
            JOIN_TOKEN_EXPIRED_CODE,
            "failed-precondition",
            f"This join token expired at {_as_utc(row.expires_at):%Y-%m-%d %H:%M} UTC; a "
            f"join token is valid for 15 minutes. {next_step}",
        )
    return row


async def _removed_inference_node(
    database_session: AsyncSession, previous_inference_node_id: uuid.UUID
) -> InferenceNodeRow:
    # Locked until the commit: two joins asking for the same removed record are
    # serialized, and the second finds it active.
    previous_node = await database_session.scalar(
        select(InferenceNodeRow)
        .where(InferenceNodeRow.inference_node_id == previous_inference_node_id)
        .with_for_update()
    )
    if previous_node is None:
        raise MembershipRefusal(
            PREVIOUS_INFERENCE_NODE_NOT_REMOVED_CODE,
            "failed-precondition",
            f"This machine asks to come back as inference node {previous_inference_node_id}, "
            "which this control plane does not know. Add the machine as a new inference "
            f"node with the install command from {_ADD_INFERENCE_NODE}.",
            {"inference_node_id": str(previous_inference_node_id)},
        )
    if previous_node.administrative_state != InferenceNodeAdministrativeState.REMOVED:
        raise MembershipRefusal(
            PREVIOUS_INFERENCE_NODE_NOT_REMOVED_CODE,
            "failed-precondition",
            f"This machine asks to come back as inference node {previous_node.display_name} "
            f"({previous_inference_node_id}), which is still a member of this control "
            f"plane ({previous_node.administrative_state}), so it cannot join again. Only a "
            "removed inference node can be added back. When only the address of this control "
            "plane changed, run on that machine: sudo onprem-ai-node connect "
            "--control-plane-addresses <the new address>. It keeps its data. With "
            "inference node software before release 5.10.9, set "
            "BOOTSTRAP_CONTROL_PLANE_ADDRESSES to the new address in "
            "/etc/onprem-ai/inference-node/config.env instead, then run: sudo systemctl "
            "restart onprem-ai-inference-node.",
            {
                "inference_node_id": str(previous_inference_node_id),
                "administrative_state": str(previous_node.administrative_state),
            },
        )
    return previous_node


def rejoin_proof_message(join_token: str, new_public_key: ec.EllipticCurvePublicKey) -> bytes:
    """The message a removed node signs with its previous private key to come back as
    that node: the domain, the join token's SHA-256 (32 raw bytes), and the DER
    SubjectPublicKeyInfo of the new key its certificate signing request is over. Bound to
    one token and one new key, so a captured proof cannot serve another join."""
    return (
        REJOIN_PROOF_DOMAIN
        + hashlib.sha256(join_token.encode("utf-8")).digest()
        + new_public_key.public_bytes(
            serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo
        )
    )


def _proof_invalid(previous_inference_node_id: uuid.UUID, reason: str) -> MembershipRefusal:
    return MembershipRefusal(
        PREVIOUS_INFERENCE_NODE_PROOF_INVALID_CODE,
        "permission-denied",
        f"This machine cannot prove it is inference node {previous_inference_node_id} "
        f"({reason}), so it cannot come back as that node. Add it as a new inference node "
        f"with the install command from {_ADD_INFERENCE_NODE}; if the Servers page then "
        "shows that it matches the removed inference node's hardware, confirm the match "
        "there to bring back its history.",
        {"inference_node_id": str(previous_inference_node_id)},
    )


class _PreviousInferenceNodeCertificate(BaseModel):
    """The certificate a rejoin presents, read before the transaction: its fingerprint
    for the issued-certificates lookup. The signature over the rejoin message already
    verified with its key."""

    model_config = _STRICT

    sha256_fingerprint: str


def _verified_previous_certificate(
    previous_inference_node_id: uuid.UUID,
    certificate_pem: str,
    proof: bytes,
    join_token: str,
    certificate_signing_request_pem: str,
) -> _PreviousInferenceNodeCertificate:
    """Check the parts of a rejoin proof that need no database: the certificate names
    the node it asks to come back as, and the signature verifies with the certificate's
    key over the message bound to this token and this request's key. Bounded in-memory
    parsing and one ECDSA verification."""
    if not certificate_pem or not proof:
        raise _proof_invalid(
            previous_inference_node_id,
            "it sent no certificate and no signature by that node's key",
        )
    try:
        certificate = x509.load_pem_x509_certificate(certificate_pem.encode("ascii"))
    except (ValueError, UnicodeEncodeError) as error:
        raise _proof_invalid(
            previous_inference_node_id,
            f"the certificate it sent does not parse ({type(error).__name__}: {error})",
        ) from error
    der = certificate.public_bytes(serialization.Encoding.DER)
    named = inference_node_id_of_certificate(der)
    if named != previous_inference_node_id:
        raise _proof_invalid(
            previous_inference_node_id,
            f"the certificate it sent names {f'inference node {named}' if named else 'no inference node'}",
        )
    public_key = certificate.public_key()
    if not isinstance(public_key, ec.EllipticCurvePublicKey):
        raise _proof_invalid(
            previous_inference_node_id, "the certificate it sent is not over an ECDSA key"
        )
    try:
        new_public_key = certificate_signing_request_public_key(certificate_signing_request_pem)
    except CertificateSigningRequestError as error:
        raise MembershipRefusal(
            CERTIFICATE_SIGNING_REQUEST_INVALID_CODE,
            "invalid-argument",
            f"The inference node sent a certificate request the control plane cannot "
            f"sign: {error}. Run the command again; if it fails the same way, update "
            "the inference node software on this machine.",
        ) from error
    try:
        public_key.verify(
            proof,
            rejoin_proof_message(join_token, new_public_key),
            ec.ECDSA(hashes.SHA256()),
        )
    except InvalidSignature as error:
        raise _proof_invalid(
            previous_inference_node_id,
            "the signature it sent does not verify with that node's certificate for this "
            "join token and this request",
        ) from error
    return _PreviousInferenceNodeCertificate(sha256_fingerprint=der_sha256_fingerprint(der))


async def enroll_inference_node(
    database_sessions: async_sessionmaker[AsyncSession],
    *,
    join_token: str,
    certificate_signing_request_pem: str,
    previous_inference_node_id: str,
    previous_inference_node_certificate_pem: str = "",
    previous_inference_node_proof: bytes = b"",
    now: datetime | None = None,
) -> EnrolledInferenceNode:
    """Trade a join token and a certificate signing request for an inference node
    certificate, in one transaction.

    A new node gets a new id; its inference_nodes row is created by its first hello. A
    removed node asking to come back under its previous id must prove it holds that
    node's previous private key: the certificate this control plane issued to that id
    (revoked is fine, it proves past membership) and a signature by its key over the
    rejoin message (``rejoin_proof_message``). Then it is set back to active, its old
    certificates revoked, and the change audited. Every refusal rolls the transaction
    back, so a refused attempt leaves the token unused.
    """
    current_time = now or _now()
    previous_id = _parse_previous_inference_node_id(previous_inference_node_id)
    async with database_sessions() as database_session:
        token_row = await consumable_join_token(database_session, join_token, current_time)
        if previous_id is not None:
            # Only a caller with a valid join token gets the signature checked, and the
            # check runs before the node's row is locked.
            previous_certificate = _verified_previous_certificate(
                previous_id,
                previous_inference_node_certificate_pem,
                previous_inference_node_proof,
                join_token,
                certificate_signing_request_pem,
            )
            previous_node = await _removed_inference_node(database_session, previous_id)
            if not await inference_node_certificate_was_issued(
                database_session, previous_id, previous_certificate.sha256_fingerprint
            ):
                raise _proof_invalid(
                    previous_id,
                    "the certificate it sent was not issued by this control plane to that node",
                )
            inference_node_id = previous_id
            await revoke_inference_node_certificates(database_session, inference_node_id)
            await transition_inference_node_administrative_state(
                database_session,
                previous_node,
                InferenceNodeAdministrativeState.ACTIVE,
                trigger=AuditTrigger(
                    kind="grpc",
                    context={"service": f"{_ENROLLMENT_SERVICE}/EnrollInferenceNode"},
                ),
                actor=SystemActor(),
                requested_by=REJOIN_REQUESTED_BY,
                proof_method=REJOIN_PROOF_METHOD,
            )
        else:
            inference_node_id = uuid.uuid4()
        try:
            issued = await issue_inference_node_certificate(
                database_session,
                inference_node_id,
                certificate_signing_request_pem,
                await inference_node_certificate_lifetime_days(database_session),
            )
        except CertificateSigningRequestError as error:
            raise MembershipRefusal(
                CERTIFICATE_SIGNING_REQUEST_INVALID_CODE,
                "invalid-argument",
                f"The inference node sent a certificate request the control plane cannot "
                f"sign: {error}. Run the command again; if it fails the same way, update "
                "the inference node software on this machine.",
            ) from error
        consumed = await database_session.execute(
            update(InferenceNodeJoinTokenRow)
            .where(
                InferenceNodeJoinTokenRow.join_token_sha256 == token_row.join_token_sha256,
                InferenceNodeJoinTokenRow.used_at.is_(None),
            )
            .values(used_at=current_time, used_by_inference_node_id=inference_node_id)
        )
        if not getattr(consumed, "rowcount", 0):
            # Another join consumed the token between the read and this write.
            raise MembershipRefusal(
                JOIN_TOKEN_USED_CODE,
                "failed-precondition",
                "This join token was used by another inference node at the same moment; "
                f"each join token adds one inference node. Copy a new command from "
                f"{_ADD_INFERENCE_NODE} in the control plane, then run it again.",
            )
        bundle = await trust_bundle_pem(database_session)
        await database_session.commit()
    logger.info(
        "Inference node %s joined the control plane%s; its certificate expires at %s",
        inference_node_id,
        " again under its previous id" if previous_id is not None else "",
        issued.not_valid_after.isoformat(),
    )
    return EnrolledInferenceNode(
        inference_node_id=inference_node_id,
        inference_node_certificate_pem=issued.certificate_pem,
        trust_bundle_pem=bundle,
    )


class PresentedInferenceNodeCertificate(BaseModel):
    """The certificate a connection presented, as far as the control plane reads it:
    the node its URI SAN names (None when it names none) and its fingerprint."""

    model_config = _STRICT

    inference_node_id: uuid.UUID | None
    sha256_fingerprint: str


#: The gRPC metadata key the edge proxy sets on every call it forwards to a service
#: that needs an inference node certificate: the URL-escaped PEM of the client
#: certificate the edge verified against the trust bundle (nginx's
#: ``$ssl_client_escaped_cert``). The edge always overwrites it and sends none when the
#: connection presented no certificate that chains to a trusted root, so a value a
#: client sent itself never arrives here. Contract vocabulary between the edge and the
#: services behind it.
INFERENCE_NODE_CERTIFICATE_METADATA_KEY = "x-inference-node-certificate"


def _metadata_values(
    invocation_metadata: Iterable[tuple[str, str | bytes]] | None, key: str
) -> list[str]:
    """Every value of one metadata key, in order, as text."""
    values: list[str] = []
    for metadata_key, value in invocation_metadata or ():
        if metadata_key.lower() != key:
            continue
        values.append(value.decode("ascii", "replace") if isinstance(value, bytes) else value)
    return values


def first_metadata_value(
    invocation_metadata: Iterable[tuple[str, str | bytes]] | None, key: str
) -> str | None:
    """The first value of one metadata key, or None when the call carries none."""
    values = _metadata_values(invocation_metadata, key)
    return values[0] if values else None


def presented_inference_node_certificate(
    invocation_metadata: Iterable[tuple[str, str | bytes]] | None,
) -> PresentedInferenceNodeCertificate | None:
    """The certificate the edge proxy forwarded with a gRPC call, or None when it
    forwarded none (the connection presented no certificate the edge verified).

    The edge verified that the certificate chains to a trusted root; whether this
    control plane issued it, to which node, and whether it is revoked is checked
    against PostgreSQL by the caller. A value that cannot be read as one PEM
    certificate is refused with ``inference-node-certificate-not-recognized`` naming
    what is wrong with it, never answered as a crash."""
    values = _metadata_values(invocation_metadata, INFERENCE_NODE_CERTIFICATE_METADATA_KEY)
    if not values or not any(value.strip() for value in values):
        return None
    if len(values) > 1:
        raise _certificate_not_recognized(
            None,
            detail=(
                f"the call carried {len(values)} inference node certificates where the "
                "control plane's edge forwards exactly one"
            ),
        )
    certificate_pem = unquote(values[0])
    try:
        certificate = x509.load_pem_x509_certificate(certificate_pem.encode("ascii"))
    except (ValueError, UnicodeEncodeError) as error:
        raise _certificate_not_recognized(
            None,
            detail=(
                "the certificate the control plane's edge forwarded cannot be read "
                f"({type(error).__name__}: {error})"
            ),
        ) from error
    der = certificate.public_bytes(serialization.Encoding.DER)
    return PresentedInferenceNodeCertificate(
        inference_node_id=inference_node_id_of_certificate(der),
        sha256_fingerprint=der_sha256_fingerprint(der),
    )


def _certificate_missing() -> MembershipRefusal:
    return MembershipRefusal(
        INFERENCE_NODE_CERTIFICATE_MISSING_CODE,
        "unauthenticated",
        "The inference node connected without its inference node certificate. Join it "
        f"with a new join token: for a new machine use the install command from "
        f"{_ADD_INFERENCE_NODE}, for an installed one the onprem-ai-node connect command "
        "from Add back... under Servers, page menu, List removed nodes.",
    )


def _certificate_not_recognized(
    inference_node_id: uuid.UUID | None, *, detail: str | None = None
) -> MembershipRefusal:
    named = f"inference node {inference_node_id}" if inference_node_id else "no inference node"
    reason = (
        f"The inference node's certificate could not be used: {detail}."
        if detail is not None
        else f"The inference node's certificate (naming {named}) was not issued by this "
        "control plane, or was revoked."
    )
    return MembershipRefusal(
        INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED_CODE,
        "permission-denied",
        f"{reason} Join the node again with a new join token from {_ADD_INFERENCE_NODE}.",
        {"inference_node_id": str(inference_node_id)} if inference_node_id else None,
    )


async def _is_adopted_identity(
    database_session: AsyncSession,
    certificate_inference_node_id: uuid.UUID,
    claimed_inference_node_id: uuid.UUID,
) -> bool:
    """Whether the certificate's registration was confirmed, by an operator, to be the
    claimed registration (hardware fingerprint identity adoption)."""
    identity = await database_session.get(
        InferenceNodeHardwareIdentityRow, certificate_inference_node_id
    )
    return (
        identity is not None
        and identity.resolution == "confirmed"
        and identity.candidate_inference_node_ids == [str(claimed_inference_node_id)]
    )


class InferenceNodeMembership:
    """Joining, leaving, renewal and connection authentication, over PostgreSQL.

    One per control-plane backend instance; stateless beyond its session factory.
    ``on_inference_node_removed`` is awaited after a leave committed, so the instance
    ends the node's stream it holds and announces the change.
    """

    def __init__(
        self,
        database_sessions: async_sessionmaker[AsyncSession],
        *,
        on_inference_node_removed: Callable[[uuid.UUID], Awaitable[None]] | None = None,
    ) -> None:
        self._database_sessions = database_sessions
        self._on_inference_node_removed = on_inference_node_removed

    @property
    def database_sessions(self) -> async_sessionmaker[AsyncSession]:
        return self._database_sessions

    async def enroll(
        self,
        *,
        join_token: str,
        certificate_signing_request_pem: str,
        previous_inference_node_id: str,
        previous_inference_node_certificate_pem: str = "",
        previous_inference_node_proof: bytes = b"",
    ) -> EnrolledInferenceNode:
        return await enroll_inference_node(
            self._database_sessions,
            join_token=join_token,
            certificate_signing_request_pem=certificate_signing_request_pem,
            previous_inference_node_id=previous_inference_node_id,
            previous_inference_node_certificate_pem=previous_inference_node_certificate_pem,
            previous_inference_node_proof=previous_inference_node_proof,
        )

    async def authenticate(
        self,
        presented: PresentedInferenceNodeCertificate | None,
        claimed_inference_node_id: uuid.UUID | None = None,
    ) -> uuid.UUID:
        """The inference node a connection acts for, or a refusal.

        The certificate must have been issued to the node it names and not revoked; a
        removed node is refused with ``inference-node-removed`` before anything else.
        ``claimed_inference_node_id`` is the node a message names (the hello's id, the
        node a file transfer belongs to): it must be the certificate's node, or the
        registration an operator confirmed the certificate's node to be (hardware
        fingerprint identity adoption). Returns the claimed node, else the certificate's.
        """
        if presented is None:
            raise _certificate_missing()
        certificate_node_id = presented.inference_node_id
        if certificate_node_id is None:
            raise _certificate_not_recognized(None)
        async with self._database_sessions() as database_session:
            if not await inference_node_certificate_was_issued(
                database_session, certificate_node_id, presented.sha256_fingerprint
            ):
                raise _certificate_not_recognized(certificate_node_id)
            certificate_node = await database_session.get(InferenceNodeRow, certificate_node_id)
            if (
                certificate_node is not None
                and certificate_node.administrative_state
                == InferenceNodeAdministrativeState.REMOVED
            ):
                raise inference_node_removed_refusal(certificate_node_id)
            if not await inference_node_certificate_is_valid(
                database_session, certificate_node_id, presented.sha256_fingerprint
            ):
                raise _certificate_not_recognized(certificate_node_id)
            if claimed_inference_node_id is None or claimed_inference_node_id == certificate_node_id:
                return certificate_node_id
            if await _is_adopted_identity(
                database_session, certificate_node_id, claimed_inference_node_id
            ):
                return claimed_inference_node_id
        raise MembershipRefusal(
            INFERENCE_NODE_IDENTITY_MISMATCH_CODE,
            "permission-denied",
            f"The inference node's certificate names inference node {certificate_node_id}, "
            f"but it connected as inference node {claimed_inference_node_id}. Its identity "
            "on this machine and its certificate disagree: join it again with the "
            "onprem-ai-node connect command from Add back... under Servers, page menu, List removed "
            "nodes, or as a "
            f"new inference node from {_ADD_INFERENCE_NODE}.",
            {
                "inference_node_id": str(certificate_node_id),
                "claimed_inference_node_id": str(claimed_inference_node_id),
            },
        )

    async def leave(self, presented: PresentedInferenceNodeCertificate | None) -> uuid.UUID:
        """Remove the inference node the certificate names, as the Remove action does.

        The certificate is the proof: a node can remove only itself. A node already
        removed (its certificate revoked by that removal) gets success, so an
        interrupted uninstall can run again.
        """
        if presented is None:
            raise _certificate_missing()
        inference_node_id = presented.inference_node_id
        if inference_node_id is None:
            raise _certificate_not_recognized(None)
        async with self._database_sessions() as database_session:
            if not await inference_node_certificate_was_issued(
                database_session, inference_node_id, presented.sha256_fingerprint
            ):
                raise _certificate_not_recognized(inference_node_id)
            inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
            if (
                inference_node is not None
                and inference_node.administrative_state == InferenceNodeAdministrativeState.REMOVED
            ):
                return inference_node_id
            if not await inference_node_certificate_is_valid(
                database_session, inference_node_id, presented.sha256_fingerprint
            ):
                raise _certificate_not_recognized(inference_node_id)
            if inference_node is None:
                # Joined but never connected: there is no record to remove, only the
                # certificate to take back.
                await revoke_inference_node_certificates(database_session, inference_node_id)
            else:
                await transition_inference_node_administrative_state(
                    database_session,
                    inference_node,
                    InferenceNodeAdministrativeState.REMOVED,
                    trigger=AuditTrigger(
                        kind="grpc",
                        context={"service": f"{_ENROLLMENT_SERVICE}/LeaveInferenceNode"},
                    ),
                    actor=SystemActor(),
                    requested_by=LEAVE_REQUESTED_BY,
                )
            await database_session.commit()
        logger.info("Inference node %s left the control plane", inference_node_id)
        if self._on_inference_node_removed is not None:
            await self._on_inference_node_removed(inference_node_id)
        return inference_node_id

    async def renew(
        self,
        inference_node_id: uuid.UUID,
        certificate_signing_request_pem: str,
        *,
        certificate_inference_node_id: uuid.UUID | None = None,
    ) -> str:
        """A new certificate for the stream's inference node, from the active root.

        ``certificate_inference_node_id`` is the node the stream's certificate names.
        After a hardware fingerprint identity adoption it is the superseded
        registration -- the new id the machine registered under before it adopted its
        previous one -- not the stream's node: the new certificate names the adopted
        node, and the superseded registration is removed in the same transaction, the
        way the Remove action removes a node (its certificates revoked, its sessions
        ended, an audit record), so the Servers page lists the machine once. Refused
        with ``certificate-signing-request-invalid`` for a request the control plane
        cannot sign, and with ``inference-node-removed`` for a removed node.
        """
        async with self._database_sessions() as database_session:
            inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
            if (
                inference_node is not None
                and inference_node.administrative_state == InferenceNodeAdministrativeState.REMOVED
            ):
                raise inference_node_removed_refusal(inference_node_id)
            try:
                issued = await issue_inference_node_certificate(
                    database_session,
                    inference_node_id,
                    certificate_signing_request_pem,
                    await inference_node_certificate_lifetime_days(database_session),
                )
            except CertificateSigningRequestError as error:
                raise MembershipRefusal(
                    CERTIFICATE_SIGNING_REQUEST_INVALID_CODE,
                    "invalid-argument",
                    f"The inference node asked to renew its certificate with a request the "
                    f"control plane cannot sign: {error}. It keeps its current certificate "
                    "and asks again; if this repeats, update the inference node software.",
                ) from error
            superseded_inference_node_id = (
                certificate_inference_node_id
                if certificate_inference_node_id is not None
                and certificate_inference_node_id != inference_node_id
                else None
            )
            superseded_removed = superseded_inference_node_id is not None and (
                await _remove_superseded_registration(
                    database_session, superseded_inference_node_id
                )
            )
            await database_session.commit()
        logger.info(
            "Inference node %s renewed its certificate; the new one expires at %s",
            inference_node_id,
            issued.not_valid_after.isoformat(),
        )
        if superseded_removed and superseded_inference_node_id is not None:
            logger.info(
                "Inference node %s completed its identity adoption: removed the superseded "
                "registration %s",
                inference_node_id,
                superseded_inference_node_id,
            )
            if self._on_inference_node_removed is not None:
                await self._on_inference_node_removed(superseded_inference_node_id)
        return issued.certificate_pem


async def _remove_superseded_registration(
    database_session: AsyncSession, superseded_inference_node_id: uuid.UUID
) -> bool:
    """Remove the registration a hardware fingerprint identity adoption superseded,
    joining the caller's transaction; True when this call removed its record.

    A superseded registration with no record has only its certificates to take back;
    one already removed stays as it is.
    """
    superseded = await database_session.get(InferenceNodeRow, superseded_inference_node_id)
    if superseded is None:
        await revoke_inference_node_certificates(database_session, superseded_inference_node_id)
        return False
    if superseded.administrative_state == InferenceNodeAdministrativeState.REMOVED:
        return False
    await transition_inference_node_administrative_state(
        database_session,
        superseded,
        InferenceNodeAdministrativeState.REMOVED,
        trigger=AuditTrigger(
            kind="grpc",
            context={
                "service": f"{_MANAGEMENT_SERVICE}/Connect",
                "message": "inference_node_certificate_renewal",
            },
        ),
        actor=SystemActor(),
        requested_by=IDENTITY_ADOPTION_REQUESTED_BY,
    )
    return True


_MEMBERSHIP_REFUSAL_STATUS = {
    "invalid-argument": grpc.StatusCode.INVALID_ARGUMENT,
    "failed-precondition": grpc.StatusCode.FAILED_PRECONDITION,
    "unauthenticated": grpc.StatusCode.UNAUTHENTICATED,
    "permission-denied": grpc.StatusCode.PERMISSION_DENIED,
}


def inference_node_removed_refusal(inference_node_id: uuid.UUID) -> MembershipRefusal:
    """The refusal a removed inference node gets, whichever call it makes."""
    return MembershipRefusal(
        INFERENCE_NODE_REMOVED_CODE,
        "permission-denied",
        inference_node_removed_detail(inference_node_id),
        {"inference_node_id": str(inference_node_id)},
    )


def membership_refusal_status(refusal: MembershipRefusal) -> grpc.Status:
    """The gRPC status a refusal is answered with: its class, the operator's message,
    and in the status details one ``google.rpc.ErrorInfo`` carrying the reason, the
    refusal domain and the values the message names."""
    status_code = _MEMBERSHIP_REFUSAL_STATUS[refusal.kind]
    error_info = Any()
    error_info.Pack(
        error_details_pb2.ErrorInfo(
            reason=refusal.reason, domain=REFUSAL_DOMAIN, metadata=refusal.metadata
        )
    )
    return rpc_status.to_status(
        status_pb2.Status(
            code=status_code.value[0], message=refusal.message, details=[error_info]
        )
    )


async def abort_with_membership_refusal(
    context: aio.ServicerContext, refusal: MembershipRefusal
) -> NoReturn:
    """Answer a refusal with its status class, the operator's message, and the reason
    in the status details (contracts/management.md, "Refusals").

    ``abort`` with the rich status's trailing metadata (its ``grpc-status-details-bin``)
    is what grpcio's ``abort_with_status`` does; it is spelled out because the typed
    ``grpc.aio.ServicerContext`` this code is checked against declares only ``abort``."""
    rich_status = membership_refusal_status(refusal)
    await context.abort(rich_status.code, rich_status.details, rich_status.trailing_metadata)
    raise AssertionError("context.abort returned")  # pragma: no cover - abort raises


def presented_inference_node_certificate_of_call(
    context: aio.ServicerContext,
) -> PresentedInferenceNodeCertificate | None:
    """The certificate the edge forwarded with this call (see
    ``presented_inference_node_certificate``)."""
    return presented_inference_node_certificate(context.invocation_metadata())


async def authenticate_inference_node_call(
    membership: InferenceNodeMembership,
    context: aio.ServicerContext,
    claimed_inference_node_id: uuid.UUID | None,
) -> tuple[uuid.UUID, uuid.UUID | None]:
    """The inference node a call acts for, from the certificate the edge forwarded with
    it, and the node that certificate names; a refusal aborts the call."""
    try:
        presented = presented_inference_node_certificate_of_call(context)
        inference_node_id = await membership.authenticate(presented, claimed_inference_node_id)
    except MembershipRefusal as refusal:
        await abort_with_membership_refusal(context, refusal)
    return inference_node_id, (presented.inference_node_id if presented is not None else None)
