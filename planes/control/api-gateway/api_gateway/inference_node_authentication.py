"""The inference node behind each inference API tunnel, and whether it may open one.

The inference node's TLS connection ends at the control plane's edge proxy on the
inference port: the edge verifies the inference node certificate against the trust
bundle and forwards the call over plain HTTP/2 on the compose network to this
gateway's tunnel listener, which serves no TLS of its own. With every call the edge
forwards the certificate it verified, URL-escaped PEM, in the
``x-inference-node-certificate`` metadata, and the connection's client address in
``x-forwarded-for``. The edge always overwrites both and sends no certificate when the
connection presented none it verified, so a value a client sent itself never arrives
here, and nothing but the edge reaches the listener: no compose file publishes it.

The certificate's URI subject alternative name (``urn:onprem-ai:inference-node:<uuid>``)
names the inference node; before a tunnel is registered, the node it names must hold a
certificate the control plane issued and has not revoked, must not be removed, and must
be the node the tunnel's hello claims. Refusals follow contracts/management.md
("Refusals"): the status code is the class, the message is the operator's alone, and the
reason the inference node reads travels as a ``google.rpc.ErrorInfo`` in the status
details.

Everything is read from the control plane's PostgreSQL, the way the API gateway key
table is (``api_key_auth``), into one in-memory snapshot refreshed once a second:

- every unexpired inference node certificate's node, fingerprint and ``revoked_at``;
- the removed inference nodes, and the registrations an operator confirmed a
  certificate's node to be (hardware fingerprint identity adoption);
- every desired inference service replica: its node, its inference service and the
  service's routing model id. A route a node announces is accepted only when it names
  a replica desired on that node, with that service and that routing model id.

Authentication is not a one-time event: after every refresh each open tunnel is checked
again against the new snapshot (``apply``), and a tunnel whose certificate was revoked
or expired, or whose node was removed, is ended with the refusal's code.

When the snapshot has not refreshed for longer than ``MAX_STALE_SECONDS``, new tunnels
are refused (``UNAVAILABLE``): a revocation this gateway cannot see is a revocation it
cannot enforce.
"""

from __future__ import annotations

import asyncio
import hashlib
import json
import logging
import uuid
from collections.abc import Awaitable, Callable, Iterable, Mapping
from datetime import UTC, datetime, timedelta
from typing import Any
from urllib.parse import unquote

import asyncpg
import grpc
from cryptography import x509
from cryptography.hazmat.primitives import serialization
from google.protobuf.any_pb2 import Any as AnyMessage
from google.rpc import error_details_pb2, status_pb2
from grpc_status import rpc_status
from pydantic import BaseModel, ConfigDict

from api_gateway.error_reports import FailureStreak
from api_gateway.replica_retries import GatewaySettings, ReplicaRetrySettings

logger = logging.getLogger("uvicorn.error")

#: The URI an inference node certificate names its node by.
INFERENCE_NODE_URI_PREFIX = "urn:onprem-ai:inference-node:"

#: The gRPC metadata key the edge proxy forwards the verified inference node
#: certificate in: URL-escaped PEM (nginx's ``$ssl_client_escaped_cert``). Contract
#: vocabulary between the edge and the services behind it.
INFERENCE_NODE_CERTIFICATE_METADATA_KEY = "x-inference-node-certificate"

#: The gRPC metadata key the edge proxy forwards the inference node's address in. The
#: first value is the address the edge saw (or the shared router's PROXY protocol
#: header named); ``context.peer()`` is the edge itself.
FORWARDED_FOR_METADATA_KEY = "x-forwarded-for"

#: How often the snapshot is replaced from PostgreSQL, the API gateway key table's
#: cadence.
REFRESH_INTERVAL_SECONDS = 1.0

#: How stale the snapshot may be while refreshes fail before new tunnels are refused.
MAX_STALE_SECONDS = 30.0

#: The ErrorInfo domain of every refusal (contracts/management.md, "Refusals"). It is
#: the refusal domain only, contract vocabulary the inference node matches refusals
#: by: no connection uses it as a server name. The inference API tunnel refuses under
#: the same domain as the control plane, because its membership reasons mean the same
#: thing whichever component answers.
REFUSAL_DOMAIN = "management.control-plane.onprem-ai.invalid"

#: The refusal codes, the management endpoint's own: lowercase spellings of the
#: ErrorInfo reasons (``refusal_reason``). Contract vocabulary.
INFERENCE_NODE_CERTIFICATE_MISSING_CODE = "inference-node-certificate-missing"
INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED_CODE = "inference-node-certificate-not-recognized"
INFERENCE_NODE_IDENTITY_MISMATCH_CODE = "inference-node-identity-mismatch"
INFERENCE_NODE_REMOVED_CODE = "inference-node-removed"
INFERENCE_NODE_MEMBERSHIP_UNAVAILABLE_CODE = "inference-node-membership-unavailable"
INFERENCE_GATEWAY_ROUTE_NOT_DESIRED_CODE = "inference-gateway-route-not-desired"
INFERENCE_API_TUNNEL_REACHED_ANOTHER_API_GATEWAY_CODE = (
    "inference-api-tunnel-reached-another-api-gateway"
)

_ADD_INFERENCE_NODE = "Servers → Add Inference Node"

_INFERENCE_NODE_CERTIFICATES_QUERY = """
SELECT inference_node_id, sha256_fingerprint, revoked_at FROM issued_certificates
WHERE certificate_kind = 'inference-node' AND not_valid_after > now()
"""

_REMOVED_INFERENCE_NODES_QUERY = """
SELECT inference_node_id FROM inference_nodes WHERE administrative_state = 'removed'
"""

_ADOPTED_IDENTITIES_QUERY = """
SELECT inference_node_id, candidate_inference_node_ids FROM inference_node_hardware_identity
WHERE resolution = 'confirmed'
"""

_DESIRED_REPLICAS_QUERY = """
SELECT replicas.inference_service_replica_id, replicas.inference_node_id,
       replicas.inference_service_id, services.routing_model_id
FROM desired_inference_service_replicas AS replicas
JOIN desired_inference_services AS services
  ON services.inference_service_id = replicas.inference_service_id
WHERE replicas.removal_requested_at IS NULL
"""

#: The administrator's gateway settings (replica_retries.py); the row may not exist yet.
_GATEWAY_SETTINGS_QUERY = """
SELECT api_gateway_retries_enabled, api_gateway_retry_max_attempts,
       api_gateway_retry_backoff_milliseconds, api_gateway_stream_for_non_streaming_clients
FROM control_plane_settings
"""

_STRICT_FROZEN = ConfigDict(extra="forbid", frozen=True, strict=True)


class InferenceNodeCertificateRecord(BaseModel):
    """One inference node certificate the control plane issued."""

    model_config = _STRICT_FROZEN

    inference_node_id: uuid.UUID
    sha256_fingerprint: str
    revoked_at: datetime | None


class DesiredReplicaRecord(BaseModel):
    """One inference service replica the control plane wants running on a node.

    A replica an operator removed is not one: its row stays in the control plane until
    the node confirms the stop, but the API gateway sends it no request from the moment
    of the removal."""

    model_config = _STRICT_FROZEN

    inference_node_id: uuid.UUID
    inference_service_id: str
    #: The service's routing model id; None when it has none.
    routing_model_id: str | None


class InferenceNodeMembershipSnapshot(BaseModel):
    """Everything a tunnel is authenticated and authorized against, read in one
    refresh."""

    model_config = _STRICT_FROZEN

    certificates: tuple[InferenceNodeCertificateRecord, ...]
    removed_inference_node_ids: frozenset[uuid.UUID]
    #: The certificate's node to the one registration an operator confirmed it to be.
    adopted_identities: Mapping[uuid.UUID, uuid.UUID]
    #: Every desired replica, by its inference service replica id.
    desired_replicas: Mapping[str, DesiredReplicaRecord] = {}


def refusal_reason(code: str) -> str:
    """A refusal's ErrorInfo reason: its lowercase-hyphenated code in UPPER_SNAKE_CASE
    (``inference-node-removed`` is ``INFERENCE_NODE_REMOVED``)."""
    return code.upper().replace("-", "_")


class TunnelRefusal(Exception):
    """A tunnel refused, answered the way contracts/management.md ("Refusals")
    specifies: ``status_code`` is the class, ``message`` is the operator's message and
    next step alone, with no code in it, and ``reason`` and ``metadata`` travel in the
    status details as a ``google.rpc.ErrorInfo`` (``tunnel_refusal_status``). ``code`` is
    the same refusal's lowercase spelling, for logs and route results."""

    def __init__(
        self,
        status_code: grpc.StatusCode,
        code: str,
        detail: str,
        metadata: Mapping[str, str] | None = None,
    ) -> None:
        self.status_code = status_code
        self.code = code
        self.reason = refusal_reason(code)
        self.message = detail
        self.metadata: dict[str, str] = dict(metadata or {})
        super().__init__(self.message)


def tunnel_refusal_status(refusal: TunnelRefusal) -> grpc.Status:
    """The gRPC status a tunnel refusal is answered with: its class, the operator's
    message, and one ``google.rpc.ErrorInfo`` in the status details."""
    error_info = AnyMessage()
    error_info.Pack(
        error_details_pb2.ErrorInfo(
            reason=refusal.reason, domain=REFUSAL_DOMAIN, metadata=refusal.metadata
        )
    )
    return rpc_status.to_status(
        status_pb2.Status(
            code=refusal.status_code.value[0], message=refusal.message, details=[error_info]
        )
    )


def _certificate_missing() -> TunnelRefusal:
    return TunnelRefusal(
        grpc.StatusCode.UNAUTHENTICATED,
        INFERENCE_NODE_CERTIFICATE_MISSING_CODE,
        "The inference node connected without its inference node certificate. Join it "
        f"with a new join token: for a new machine use the install command from "
        f"{_ADD_INFERENCE_NODE}, for an installed one the onprem-ai-node connect command "
        "from Add back... under Servers, page menu, List removed nodes.",
    )


def _certificate_not_recognized(
    inference_node_id: uuid.UUID | None, *, detail: str | None = None
) -> TunnelRefusal:
    named = f"inference node {inference_node_id}" if inference_node_id else "no inference node"
    reason = (
        f"The inference node's certificate could not be used: {detail}."
        if detail is not None
        else f"The inference node's certificate (naming {named}) was not issued by this "
        "control plane, or was revoked."
    )
    return TunnelRefusal(
        grpc.StatusCode.PERMISSION_DENIED,
        INFERENCE_NODE_CERTIFICATE_NOT_RECOGNIZED_CODE,
        f"{reason} Join the node again with a new join token from {_ADD_INFERENCE_NODE}.",
        {"inference_node_id": str(inference_node_id)} if inference_node_id else None,
    )


def _removed(inference_node_id: uuid.UUID) -> TunnelRefusal:
    return TunnelRefusal(
        grpc.StatusCode.PERMISSION_DENIED,
        INFERENCE_NODE_REMOVED_CODE,
        f"This inference node ({inference_node_id}) was removed from the control plane. "
        "To add it again, open Servers in the control plane, choose List removed nodes in "
        "the page menu, then Add back... on it, and run the onprem-ai-node connect command "
        "shown there on this machine.",
        {"inference_node_id": str(inference_node_id)},
    )


def _identity_mismatch(
    certificate_inference_node_id: uuid.UUID, claimed_inference_node_id: str
) -> TunnelRefusal:
    return TunnelRefusal(
        grpc.StatusCode.PERMISSION_DENIED,
        INFERENCE_NODE_IDENTITY_MISMATCH_CODE,
        f"The inference node's certificate names inference node "
        f"{certificate_inference_node_id}, but it connected as inference node "
        f"{claimed_inference_node_id}. Its identity on this machine and its certificate "
        "disagree: join it again with the onprem-ai-node connect command from Add back... "
        f"under Servers, page menu, List removed nodes, or as a new inference node from "
        f"{_ADD_INFERENCE_NODE}.",
        {
            "inference_node_id": str(certificate_inference_node_id),
            "claimed_inference_node_id": claimed_inference_node_id,
        },
    )


def reached_another_api_gateway(
    api_gateway_control_plane_node_id: uuid.UUID,
    dialed_control_plane_node_id: str,
    client_address: str | None,
) -> TunnelRefusal:
    """The refusal for a tunnel whose hello names another control-plane machine than
    the one this API gateway runs on: the address the inference node dialled leads to
    this machine although the control plane announced it for another one. The node
    keeps retrying that address; its tunnels to the other API gateways are unaffected."""
    from_where = f" from {client_address}" if client_address else ""
    return TunnelRefusal(
        grpc.StatusCode.FAILED_PRECONDITION,
        INFERENCE_API_TUNNEL_REACHED_ANOTHER_API_GATEWAY_CODE,
        f"An inference node{from_where} dialled an address the control plane announced "
        f"for control-plane machine {dialed_control_plane_node_id}, but the connection "
        f"reached the API gateway on control-plane machine "
        f"{api_gateway_control_plane_node_id}. So the address leads to the wrong machine "
        "(a virtual IP, a router, or an address that moved to another machine). Check "
        "each machine's address for inference nodes under Configuration, Network, "
        "Inference node endpoints, and where that address leads on your network.",
        {
            "api_gateway_control_plane_node_id": str(api_gateway_control_plane_node_id),
            "dialed_control_plane_node_id": dialed_control_plane_node_id,
        },
    )


class PresentedCertificate(BaseModel):
    """The certificate a connection presented: the node its URI SAN names (None when it
    names none) and its fingerprint."""

    model_config = _STRICT_FROZEN

    inference_node_id: uuid.UUID | None
    sha256_fingerprint: str


#: A call's invocation metadata, as grpcio hands it over: key and value pairs, the
#: value text (or bytes for a ``-bin`` key).
InvocationMetadata = Iterable[tuple[str, str | bytes]]


def _metadata_values(invocation_metadata: InvocationMetadata | None, key: str) -> list[str]:
    """Every value of one metadata key, in order, as text."""
    values: list[str] = []
    for metadata_key, value in invocation_metadata or ():
        if metadata_key.lower() != key:
            continue
        values.append(value.decode("ascii", "replace") if isinstance(value, bytes) else value)
    return values


def forwarded_client_address(invocation_metadata: InvocationMetadata | None) -> str | None:
    """The inference node's address as the edge proxy saw it: the first address of the
    first ``x-forwarded-for`` value, or None when the call carries none."""
    values = _metadata_values(invocation_metadata, FORWARDED_FOR_METADATA_KEY)
    if not values:
        return None
    first = values[0].split(",", 1)[0].strip()
    return first or None


def _inference_node_id_of(certificate: x509.Certificate) -> uuid.UUID | None:
    """The inference node a certificate names in its URI SAN, or None when it names
    none (or names one that is not a UUID)."""
    try:
        names = certificate.extensions.get_extension_for_class(x509.SubjectAlternativeName)
    except x509.ExtensionNotFound:
        return None
    for uri in names.value.get_values_for_type(x509.UniformResourceIdentifier):
        if uri.startswith(INFERENCE_NODE_URI_PREFIX):
            try:
                return uuid.UUID(uri.removeprefix(INFERENCE_NODE_URI_PREFIX))
            except ValueError:
                return None
    return None


def presented_certificate(
    invocation_metadata: InvocationMetadata | None,
) -> PresentedCertificate | None:
    """The certificate the edge proxy forwarded with a call, or None when it forwarded
    none (the connection presented no certificate the edge verified).

    The edge verified that the certificate chains to a trusted root; whether this
    control plane issued it, to which node, and whether it is revoked is checked
    against the snapshot. A value that cannot be read as one PEM certificate is refused
    with ``inference-node-certificate-not-recognized`` naming what is wrong with it."""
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
    return PresentedCertificate(
        inference_node_id=_inference_node_id_of(certificate),
        sha256_fingerprint=hashlib.sha256(der).hexdigest(),
    )


def route_refusal_against(
    snapshot: InferenceNodeMembershipSnapshot,
    inference_node_id: str,
    inference_service_id: str,
    inference_service_replica_id: str,
    routing_model_id: str,
) -> str | None:
    """Why a route a node announced is not accepted, or None when it names a replica
    the control plane wants on that node, with that service and routing model id."""
    desired = snapshot.desired_replicas.get(inference_service_replica_id)
    if (
        desired is None
        or str(desired.inference_node_id) != inference_node_id
        or desired.inference_service_id != inference_service_id
        or (desired.routing_model_id or "") != routing_model_id
    ):
        return (
            f"Inference service replica {inference_service_replica_id} of inference "
            f"service {inference_service_id} (model name {routing_model_id or 'none'}) is "
            f"not deployed on inference node {inference_node_id} in the control plane, so "
            "the API gateway does not send it requests. If it was just deployed, the "
            "inference node announces it again with its next route set."
        )
    return None


def authenticate_against(
    snapshot: InferenceNodeMembershipSnapshot,
    presented: PresentedCertificate | None,
    claimed_inference_node_id: str,
) -> str:
    """The inference node a tunnel acts for, or a ``TunnelRefusal``.

    The same rules as the management endpoint: the certificate must have been issued to
    the node it names, a removed node is refused with ``inference-node-removed`` before
    anything else, a revoked certificate is not recognized, and the hello's node must be
    the certificate's node or the registration an operator confirmed it to be.
    """
    if presented is None:
        raise _certificate_missing()
    certificate_node_id = presented.inference_node_id
    if certificate_node_id is None:
        raise _certificate_not_recognized(None)
    issued = [
        record
        for record in snapshot.certificates
        if record.inference_node_id == certificate_node_id
        and record.sha256_fingerprint == presented.sha256_fingerprint
    ]
    if not issued:
        raise _certificate_not_recognized(certificate_node_id)
    if certificate_node_id in snapshot.removed_inference_node_ids:
        raise _removed(certificate_node_id)
    if all(record.revoked_at is not None for record in issued):
        raise _certificate_not_recognized(certificate_node_id)
    if claimed_inference_node_id == str(certificate_node_id):
        return claimed_inference_node_id
    adopted = snapshot.adopted_identities.get(certificate_node_id)
    if adopted is not None and claimed_inference_node_id == str(adopted):
        return claimed_inference_node_id
    raise _identity_mismatch(certificate_node_id, claimed_inference_node_id)


class InferenceApiTunnelSecurity:
    """The inference node authentication of the inference API tunnel.

    ``replace`` installs a membership snapshot (the refresh does it from PostgreSQL;
    tests do it directly); ``authenticate`` checks one tunnel against it.
    """

    def __init__(self, *, max_stale_seconds: float = MAX_STALE_SECONDS) -> None:
        self._max_stale = timedelta(seconds=max_stale_seconds)
        self._snapshot: InferenceNodeMembershipSnapshot | None = None
        self._refreshed_at: datetime | None = None
        self._refresh_observers: list[Callable[[], Awaitable[None]]] = []

    def add_refresh_observer(self, observer: Callable[[], Awaitable[None]]) -> None:
        """Awaited after every ``apply``: the tunnel service checks its open tunnels
        again against the new snapshot."""
        self._refresh_observers.append(observer)

    def replace(self, snapshot: InferenceNodeMembershipSnapshot) -> None:
        """Swap in what one refresh read."""
        self._snapshot = snapshot
        self._refreshed_at = datetime.now(UTC)

    async def apply(self, snapshot: InferenceNodeMembershipSnapshot) -> None:
        """``replace``, then check every open tunnel again against the new snapshot."""
        self.replace(snapshot)
        for observer in self._refresh_observers:
            await observer()

    @property
    def refreshed_at(self) -> datetime | None:
        return self._refreshed_at

    @property
    def snapshot(self) -> InferenceNodeMembershipSnapshot | None:
        return self._snapshot

    def authenticate(
        self, presented: PresentedCertificate | None, claimed_inference_node_id: str
    ) -> str:
        """The inference node one tunnel acts for, by the certificate the edge
        forwarded with it (``presented_certificate``), or a ``TunnelRefusal``. Also the
        check every refresh repeats for a tunnel already open."""
        return authenticate_against(
            self._fresh_snapshot(), presented, claimed_inference_node_id
        )

    def deployed_routing_model_ids(self) -> frozenset[str] | None:
        """The model names the control plane has a desired replica for, from the last
        refresh; None before the first refresh (nothing is known yet)."""
        snapshot = self._snapshot
        if snapshot is None:
            return None
        return frozenset(
            record.routing_model_id
            for record in snapshot.desired_replicas.values()
            if record.routing_model_id
        )

    def route_refusal(
        self,
        inference_node_id: str,
        inference_service_id: str,
        inference_service_replica_id: str,
        routing_model_id: str,
    ) -> str | None:
        """Why an announced route is not accepted, or None (``route_refusal_against``);
        a snapshot too stale to vouch for refuses it with the stale snapshot's reason."""
        try:
            snapshot = self._fresh_snapshot()
        except TunnelRefusal as refusal:
            return refusal.message
        return route_refusal_against(
            snapshot,
            inference_node_id,
            inference_service_id,
            inference_service_replica_id,
            routing_model_id,
        )

    def _fresh_snapshot(self) -> InferenceNodeMembershipSnapshot:
        refreshed_at = self._refreshed_at
        snapshot = self._snapshot
        if (
            refreshed_at is None
            or snapshot is None
            or datetime.now(UTC) - refreshed_at > self._max_stale
        ):
            raise TunnelRefusal(
                grpc.StatusCode.UNAVAILABLE,
                INFERENCE_NODE_MEMBERSHIP_UNAVAILABLE_CODE,
                "The API gateway cannot read the control plane's inference node "
                "certificates right now (last read "
                f"{refreshed_at.isoformat() if refreshed_at else 'never'}), so it cannot "
                "confirm this inference node's certificate. The inference node retries on "
                "its own; if this lasts, check that the control plane's database is "
                "running.",
            )
        return snapshot


def _adopted_identities(rows: Iterable[Mapping[str, Any]]) -> dict[uuid.UUID, uuid.UUID]:
    adopted: dict[uuid.UUID, uuid.UUID] = {}
    for row in rows:
        candidates = row["candidate_inference_node_ids"]
        if isinstance(candidates, str):
            candidates = json.loads(candidates)
        if isinstance(candidates, list) and len(candidates) == 1:
            adopted[row["inference_node_id"]] = uuid.UUID(str(candidates[0]))
    return adopted


class PostgresInferenceApiTunnelSecurity(InferenceApiTunnelSecurity):
    """``InferenceApiTunnelSecurity`` refreshed once a second from the control plane's
    PostgreSQL: the inference node certificates, the removed nodes, the adopted
    identities and the desired replicas. The first refresh is part of startup.
    """

    def __init__(
        self,
        *,
        database_url: str,
        refresh_interval_seconds: float = REFRESH_INTERVAL_SECONDS,
        max_stale_seconds: float = MAX_STALE_SECONDS,
        gateway_settings: GatewaySettings | None = None,
    ) -> None:
        super().__init__(max_stale_seconds=max_stale_seconds)
        self._database_url = database_url
        # The administrator's gateway settings, read with every refresh (replica_retries.py).
        self.gateway_settings = gateway_settings if gateway_settings is not None else GatewaySettings()
        self._gateway_settings_streak = FailureStreak(
            domain="api-gateway-settings", operation="read the API gateway settings"
        )
        self._refresh_interval_seconds = refresh_interval_seconds
        self._pool: Any | None = None
        self._refresh_task: asyncio.Task[None] | None = None
        self._consecutive_refresh_failures = 0
        self._failure_streak = FailureStreak(
            domain="inference-node-certificates",
            operation="refresh the inference node certificates",
        )

    async def start(self) -> None:
        try:
            self._pool = await asyncpg.create_pool(
                self._database_url, min_size=1, max_size=2, command_timeout=5.0
            )
        except Exception as error:
            raise RuntimeError(
                "The API gateway could not connect to the control plane's database for "
                f"the inference node certificates ({type(error).__name__}): {error}"
            ) from error
        try:
            await self.refresh_once()
        except Exception as error:
            await self.aclose()
            raise RuntimeError(
                "The API gateway could not read the inference node certificates once at "
                f"startup ({type(error).__name__}): {error}"
            ) from error
        self._refresh_task = asyncio.create_task(
            self._refresh_loop(), name="inference-node-membership-refresh"
        )

    async def aclose(self) -> None:
        if self._refresh_task is not None:
            self._refresh_task.cancel()
            await asyncio.gather(self._refresh_task, return_exceptions=True)
            self._refresh_task = None
        if self._pool is not None:
            await self._pool.close()
            self._pool = None

    async def _refresh_loop(self) -> None:
        while True:
            await asyncio.sleep(self._refresh_interval_seconds)
            try:
                await self.refresh_once()
            except asyncio.CancelledError:
                raise
            except Exception as error:  # noqa: BLE001 -- any refresh failure keeps the loop alive; the reason is preserved verbatim below
                self._consecutive_refresh_failures += 1
                message = (
                    f"Could not refresh the inference node certificates "
                    f"({type(error).__name__}): {error} -- serving the snapshot taken at "
                    f"{self.refreshed_at.isoformat() if self.refreshed_at else '<never>'}"
                )
                self._failure_streak.failed(message, error)
            else:
                self._failure_streak.succeeded()
                if self._consecutive_refresh_failures > 0:
                    logger.info(
                        "The inference node certificates refreshed again after %d failed "
                        "attempt(s)",
                        self._consecutive_refresh_failures,
                    )
                self._consecutive_refresh_failures = 0

    async def _refresh_gateway_settings(self, pool: Any) -> None:
        """Read the gateway settings; a failed read keeps the last values and writes one
        report per streak. It never fails the membership refresh: the inference nodes'
        certificates matter more than a retry setting."""
        try:
            row = await pool.fetchrow(_GATEWAY_SETTINGS_QUERY)
        except Exception as error:  # noqa: BLE001 -- kept whole in the streak's report
            self._gateway_settings_streak.failed(
                "Could not read the API gateway settings "
                f"({type(error).__name__}): {error} -- keeping {self.gateway_settings}",
                error,
            )
            return
        self._gateway_settings_streak.succeeded()
        self.gateway_settings.retries = (
            ReplicaRetrySettings()
            if row is None
            else ReplicaRetrySettings.from_columns(
                row["api_gateway_retries_enabled"],
                row["api_gateway_retry_max_attempts"],
                row["api_gateway_retry_backoff_milliseconds"],
            )
        )
        self.gateway_settings.stream_for_non_streaming_clients = (
            row is not None and row["api_gateway_stream_for_non_streaming_clients"]
        )

    async def refresh_once(self) -> None:
        """Read everything once and swap it in whole."""
        pool = self._pool
        if pool is None:
            raise RuntimeError("the inference node membership's database pool is not started")
        certificate_rows = await pool.fetch(_INFERENCE_NODE_CERTIFICATES_QUERY)
        removed_rows = await pool.fetch(_REMOVED_INFERENCE_NODES_QUERY)
        adopted_rows = await pool.fetch(_ADOPTED_IDENTITIES_QUERY)
        replica_rows = await pool.fetch(_DESIRED_REPLICAS_QUERY)
        await self._refresh_gateway_settings(pool)
        snapshot = InferenceNodeMembershipSnapshot(
            certificates=tuple(
                InferenceNodeCertificateRecord(
                    inference_node_id=row["inference_node_id"],
                    sha256_fingerprint=row["sha256_fingerprint"],
                    revoked_at=row["revoked_at"],
                )
                for row in certificate_rows
            ),
            removed_inference_node_ids=frozenset(
                row["inference_node_id"] for row in removed_rows
            ),
            adopted_identities=_adopted_identities(adopted_rows),
            desired_replicas={
                str(row["inference_service_replica_id"]): DesiredReplicaRecord(
                    inference_node_id=row["inference_node_id"],
                    inference_service_id=str(row["inference_service_id"]),
                    routing_model_id=row["routing_model_id"],
                )
                for row in replica_rows
            },
        )
        await self.apply(snapshot)


__all__ = [
    "FORWARDED_FOR_METADATA_KEY",
    "INFERENCE_NODE_CERTIFICATE_METADATA_KEY",
    "REFUSAL_DOMAIN",
    "DesiredReplicaRecord",
    "InferenceApiTunnelSecurity",
    "InferenceNodeCertificateRecord",
    "InferenceNodeMembershipSnapshot",
    "PostgresInferenceApiTunnelSecurity",
    "PresentedCertificate",
    "TunnelRefusal",
    "authenticate_against",
    "forwarded_client_address",
    "presented_certificate",
    "route_refusal_against",
    "tunnel_refusal_status",
]
