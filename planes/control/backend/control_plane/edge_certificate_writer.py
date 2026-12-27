"""The edge proxy's certificate writer: the server certificates, the trust bundle and
the revoked inference node certificate serials, delivered as files to the edge proxy.

The edge proxy (nginx, ``planes/control/frontend/edge/nginx.conf``) cannot read
PostgreSQL, so this process, the control plane's own image run with its own command as
the compose service ``edge-certificate-writer``, does it for it:

    python -m control_plane.edge_certificate_writer

Every ``EDGE_CERTIFICATE_REFRESH_SECONDS`` it

- issues, from the control plane's root, the two server certificates the edge presents,
  and the inference node transport endpoint's certificate (endpoint
  ``inference-node-transport-endpoint``, the one name
  ``urn:onprem-ai:inference-node-transport-endpoint``, the same on every machine), each
  when it is missing, past two-thirds of its life, issued by another root than the one
  server certificates come from now (a root rotation), or naming other addresses than
  this machine has now (the existing ``issue_server_certificate``; endpoints
  ``edge-inference-api`` and ``edge-control-plane`` in ``issued_certificates``);
- writes each certificate (the leaf followed by its root) and its decrypted key, the
  trust bundle (every trusted root, which the inference node transport endpoint verifies
  inference node certificates against) and ``revoked-inference-node-serials.map`` (the
  serials of the revoked inference node certificates, derived from
  ``issued_certificates.revoked_at``)
  and each port's TLS policy (``edge-tls-policy-*.conf``, the lowest TLS version it
  accepts; ``control_plane.edge_tls_policy``) and ``edge-api-port-inference-nodes.conf``
  (whether the API port takes inference node connections;
  ``api_port_takes_inference_nodes``) into ``EDGE_CERTIFICATE_DIRECTORY``, a volume only this service and the edge proxy
  mount. Keys are mode 0600. Every file is written to a temporary name and renamed into
  place, and only when its content changed;
- after a change, renames ``certificates.ready`` into place last. The edge proxy
  reloads nginx on that rename and the transport endpoint reads its files again, so a
  renewed certificate, a new address, a new revocation or a changed minimum TLS version
  is served without a restart.

**The inference port presents one certificate.** The edge terminates TLS for every
connection on the inference port, the inference API and every inference node
connection alike, and routes by path, so ``edge-inference-api`` must name every address
a client or an inference node dials: this machine's addresses, the control-plane address
for inference nodes, the additional certificate names, the API gateway's hosts,
``localhost`` and ``127.0.0.1``. Inference nodes verify it against the system roots or
the root they pinned at install, and the name they dialled.

**The machine's addresses.** Every certificate a client checks names the IP address it
is reached by (docs/architecture/network-requirements.md, R1). A process in a container
cannot see the addresses of the machine it runs on, and the control plane never guesses
them, so they come from the places that know them:

- Every address of this machine, as the machine-address-detector service detected
  them from the machine's network interfaces and its hostname
  (``control_plane.machine_addresses``), read at every pass, so a machine whose
  addresses changed gets certificates naming the new ones at the next pass.
  Machine-local: each control-plane machine runs its own detector, edge proxy and
  writer, and its certificates name its own addresses.
- This machine's control-plane address for inference nodes in effect
  (``control_plane.control_plane_address``: NODE_CONNECT_ADDRESS of its config file, or
  detected), and every address this machine still announces during an address change.
  Each machine has its own.
- This machine's API_ADDRESS on the inference API's certificate, and its ADMIN_ADDRESS,
  else API_ADDRESS, on the control plane's.
- The operator's additional certificate names (Configuration → Security → Certificates, Edit
  names; ``control_plane_settings.additional_certificate_names``), shared by every
  machine: a DNS name or a virtual IP for the UI, the API, the inference API and the
  inference nodes.

Each machine's certificates name its own addresses under the shared endpoint names, so
the writer looks up the certificate matching exactly its names and issues one when
there is none: two machines never take each other's certificates.

**Replaced certificates are revoked.** A new certificate revokes, in the same
transaction, exactly the ones this machine's edge proxy presented before for that
endpoint: the certificate in its own ``edge-certificates`` volume (read at the first
pass, then the one each pass delivered), and one naming exactly the same names (the
same machine reissued at renewal or after a root rotation). A certificate naming other
names that this machine never presented belongs to another control-plane machine and
is never revoked here: on one endpoint, a different set of names is another machine.
A machine whose volume was lost and whose names changed leaves its previous
certificate valid until it expires (at most 90 days), never more than one. Revoking a
server certificate cuts no connection: no client checks a server certificate's
revocation.

**Revoked inference node certificates.** The inference node transport endpoint checks
an inference node's certificate against the trust bundle only; the control plane and the
API gateway check revocation and removal in PostgreSQL for every gRPC call. The one
service the endpoint forwards to that checks nothing, VictoriaMetrics' metrics writes,
is guarded by the endpoint refusing a revoked certificate by its serial:
``revoked-inference-node-serials.map`` holds one ``<SERIAL> 1;`` line per revoked, not
yet expired inference node certificate of every trusted root, the serial in uppercase
hexadecimal of even length without colons, and nothing when none is revoked.

**The operator's own certificate.** The two client-facing surfaces, the inference API
(``edge-inference-api``) and the control plane port (``edge-control-plane``), present an
uploaded or provisioned certificate instead when one is their certificate source
(``control_plane.public_certificates``); the writer keeps issuing the Built-in one
beside it, so switching back is immediate.

**The installer's files.** ``PROVISIONED_CERTIFICATE_DIRECTORY`` is
``<install directory>/tls/``, mounted read-only (the directory, so a renewal tool that
renames a new file into place is seen). At every pass the writer reads it and, when the
certificate there differs from the one last read, validates it as an upload is
validated and stores it with source ``provisioned``: in use when Installer files is the
surface's source (or no source was ever chosen, so the first files the installer hands
over are used at once), otherwise stored out of service so the Configuration page can
say the files changed and are not in use. A certificate that fails validation leaves
the last valid one in service; the writer logs the reason. ``check-provisioned``
validates the files once and exits, for the installer:

    python -m control_plane.edge_certificate_writer check-provisioned

The files are scratch derived from PostgreSQL: losing them costs a rewrite, never a
record. docs/architecture/certificate-management.md, "Connections" and "Uploaded
and provisioned certificates".
"""

import asyncio
import logging
import os
import sys
import tempfile
from collections.abc import Awaitable, Callable, Sequence
from datetime import UTC, datetime
from pathlib import Path

from cryptography import x509
from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.certificate_authority import (
    CertificateAuthorityError,
    current_server_certificate_material,
    issue_server_certificate,
    needs_renewal,
    revoke_replaced_server_certificates,
    revoked_inference_node_certificates,
    server_issuing_root,
    sha256_fingerprint_of,
    trusted_roots,
)
from control_plane.edge_node_connections_conf import (
    API_PORT_INFERENCE_NODES_FILE,
    api_port_inference_nodes_conf,
)
from control_plane.edge_tls_policy import (
    POLICY_FILE,
    edge_tls_policy_conf,
    read_minimum_tls_versions,
)
from control_plane.control_plane_address import this_machine_address_in_effect
from control_plane.machine_addresses import MachineAddressesUnavailable, read_machine_addresses
from control_plane.config import settings
from control_plane.models import ControlPlaneEndpointRow, ControlPlaneSettingsRow
from control_plane.public_certificates import (
    PUBLIC_CERTIFICATE_ENDPOINTS,
    PublicCertificateRefusal,
    ValidatedPublicCertificate,
    certificate_source,
    newest_provisioned_certificate,
    operator_ever_chose_source,
    public_certificate_material,
    read_provisioned_files,
    required_names,
    store_public_certificate,
    uncovered_detected_address_warning,
    validate_public_certificate,
)

logger = logging.getLogger("control_plane.edge_certificate_writer")

#: The edge proxy's two server certificates, by endpoint name: the inference port's
#: (the inference API and every inference node connection) and the control plane
#: port's.
EDGE_INFERENCE_API_ENDPOINT = "edge-inference-api"
EDGE_CONTROL_PLANE_ENDPOINT = "edge-control-plane"
EDGE_ENDPOINTS = (EDGE_INFERENCE_API_ENDPOINT, EDGE_CONTROL_PLANE_ENDPOINT)

#: The inference node transport endpoint's certificate: the one it answers the inner
#: TLS of every inference node connection with (contracts/inference-node-transport.md).
#: It names no address, only the endpoint's URI, so it is the same on every
#: control-plane machine and never changes with an address: an inference node verifies
#: it against the control plane's own roots, never against the name it dialled.
TRANSPORT_ENDPOINT = "inference-node-transport-endpoint"
TRANSPORT_ENDPOINT_URI = "urn:onprem-ai:inference-node-transport-endpoint"

#: Every server certificate this writer issues and writes.
WRITTEN_ENDPOINTS = (*EDGE_ENDPOINTS, TRANSPORT_ENDPOINT)

#: The names of the files the edge proxy reads (edge/nginx.conf names them too).
TRUST_BUNDLE_FILE = "trust-bundle.pem"
REVOKED_INFERENCE_NODE_SERIALS_FILE = "revoked-inference-node-serials.map"
READY_FILE = "certificates.ready"

#: How often the writer checks the certificates; a revocation reaches the edge proxy
#: within this.
EDGE_CERTIFICATE_REFRESH_SECONDS = 30.0

#: The loopback names, for a browser and a client on the machine itself.
_LOOPBACK_NAMES = ("localhost", "127.0.0.1")


class EdgeCertificateWriterError(RuntimeError):
    """The writer could not deliver certificates; the message says why and what to do."""


class EdgeAddresses(BaseModel):
    """What the edge's certificates must name, read at one moment."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    machine_addresses: list[str]
    control_plane_address: str | None
    #: Every address this machine still announces to inference nodes: during an
    #: address change the previous ones beside the address in effect, so a node that
    #: still dials one keeps passing the certificate check until it is retired.
    announced_control_plane_addresses: list[str] = []
    #: The machine's API_ADDRESS and ADMIN_ADDRESS, None when they are not set.
    api_address: str | None = None
    admin_address: str | None = None
    #: The operator's additional names (Configuration → Security → Certificates, Edit names), on
    #: the two certificates browsers and API clients see.
    additional_certificate_names: list[str] = []


def _unique(names: list[str | None]) -> list[str]:
    unique: list[str] = []
    for name in names:
        if name and name not in unique:
            unique.append(name)
    return unique


def edge_subject_alternative_names(endpoint: str, addresses: EdgeAddresses) -> list[str]:
    """The names one of the edge's certificates carries, deduplicated in order: every
    address a client dials it by. The inference port's also names the control-plane
    address for inference nodes first, the address every inference node dials."""
    machine = [
        addresses.control_plane_address,
        *addresses.announced_control_plane_addresses,
        *addresses.machine_addresses,
    ]
    additional = addresses.additional_certificate_names
    if endpoint == EDGE_INFERENCE_API_ENDPOINT:
        names = [*machine, addresses.api_address, *additional, *_LOOPBACK_NAMES]
    elif endpoint == EDGE_CONTROL_PLANE_ENDPOINT:
        # Links to the web UI name the API's address when the machine has no
        # ADMIN_ADDRESS (control_plane_address.admin_address_in_effect_of).
        names = [
            *machine,
            addresses.admin_address or addresses.api_address,
            *additional,
            *_LOOPBACK_NAMES,
        ]
    elif endpoint == TRANSPORT_ENDPOINT:
        return [TRANSPORT_ENDPOINT_URI]
    else:
        raise EdgeCertificateWriterError(f"the edge proxy has no endpoint named {endpoint!r}")
    return _unique(names)


def certificate_serial_in_nginx_spelling(serial_number: int) -> str:
    """A certificate serial as ``openssl x509 -serial`` spells it (and nginx's
    ``$ssl_client_serial``): uppercase hexadecimal, an even number of digits, no colons.
    The transport endpoint reads the revoked serials in this spelling."""
    digits = format(serial_number, "X")
    return digits if len(digits) % 2 == 0 else f"0{digits}"


def revoked_inference_node_serials_map(serial_numbers: Sequence[int]) -> str:
    """The content of ``revoked-inference-node-serials.map``, which the inference node
    transport endpoint reads: one ``<SERIAL> 1;`` line per serial, sorted and
    deduplicated; empty when none is revoked."""
    spelled = sorted({certificate_serial_in_nginx_spelling(serial) for serial in serial_numbers})
    return "".join(f"{serial} 1;\n" for serial in spelled)


async def read_edge_addresses(
    database_session: AsyncSession, machine_addresses: list[str]
) -> EdgeAddresses:
    control_plane_settings = await database_session.get(ControlPlaneSettingsRow, 1)
    management_address = (await this_machine_address_in_effect(database_session)).address
    announced = sorted(
        set(
            await database_session.scalars(
                select(ControlPlaneEndpointRow.management_address).where(
                    ControlPlaneEndpointRow.control_plane_node_id
                    == settings.control_plane_node_id,
                    ControlPlaneEndpointRow.enabled.is_(True),
                )
            )
        )
    )
    return EdgeAddresses(
        machine_addresses=machine_addresses,
        control_plane_address=management_address,
        announced_control_plane_addresses=announced,
        api_address=settings.api_address,
        admin_address=settings.admin_address,
        additional_certificate_names=list(
            control_plane_settings.additional_certificate_names or []
            if control_plane_settings is not None
            else []
        ),
    )


async def api_port_takes_inference_nodes(database_session: AsyncSession) -> bool:
    """Whether the edge proxy takes inference node connections on this machine's API port:
    when they share it, and after they got a port of their own until every one of them has
    moved there (the API port is announced to them until then)."""
    if settings.node_connect_https_port_in_effect == settings.api_https_port:
        return True
    still_announced = await database_session.scalar(
        select(ControlPlaneEndpointRow.control_plane_endpoint_id)
        .where(
            ControlPlaneEndpointRow.control_plane_node_id == settings.control_plane_node_id,
            ControlPlaneEndpointRow.management_port == settings.api_https_port,
            ControlPlaneEndpointRow.enabled.is_(True),
        )
        .limit(1)
    )
    return still_announced is not None


async def ensure_edge_server_certificate(
    database_session: AsyncSession,
    endpoint: str,
    names: list[str],
    now: datetime,
    *,
    previously_presented_fingerprints: Sequence[str] = (),
) -> bool:
    """Issue one of the edge's certificates when the one naming exactly ``names`` is
    missing, due for renewal, or issued by another root than the one server certificates
    come from now (``server_issuing_root``: during a root rotation the new root once
    every inference node renewed from it), joining the caller's transaction. Returns
    whether one was issued. A new certificate revokes the ones it replaces: the same
    names, or a certificate this machine presented before
    (``previously_presented_fingerprints``)."""
    root = await server_issuing_root(database_session, now)
    if root is None:
        raise EdgeCertificateWriterError(
            "The control plane has no root certificate yet, so the edge proxy has no "
            "certificates. The init step makes it: run 'docker compose up -d' again, and "
            "check 'docker compose logs init' if it still has none."
        )
    current = await current_server_certificate_material(
        database_session, endpoint, subject_alternative_names=names
    )
    if (
        current is not None
        and current.certificate_authority_id == root.certificate_authority_id
        and not needs_renewal(current.not_valid_before, current.not_valid_after, now)
    ):
        return False
    issued = await issue_server_certificate(database_session, endpoint, names)
    await database_session.flush()
    logger.info("Issued the edge proxy's %s certificate for %s", endpoint, ", ".join(names))
    for row in await revoke_replaced_server_certificates(
        database_session,
        endpoint,
        keep_issued_certificate_id=issued.issued_certificate_id,
        subject_alternative_names=names,
        sha256_fingerprints=previously_presented_fingerprints,
        now=now,
    ):
        logger.info(
            "Revoked the replaced edge proxy %s certificate %s naming %s",
            endpoint,
            row.sha256_fingerprint,
            ", ".join(row.subject_alternative_names),
        )
    return True


class ProvisionedImport(BaseModel):
    """What one read of the installer's files did."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: ``none`` (the installer gave no files), ``unchanged``, ``in-use`` (stored and
    #: serving), ``not-in-use`` (stored, another source chosen), ``refused``.
    outcome: str
    message: str


async def validate_provisioned_files(
    database_session: AsyncSession,
    directory: Path,
    machine_addresses: list[str],
    now: datetime,
) -> dict[str, ValidatedPublicCertificate] | None:
    """The installer's certificate validated for both client-facing surfaces, or None
    when the installer gave none. One certificate covers both, so a refusal for either
    refuses it: ``PublicCertificateRefusal`` naming the fix."""
    files = await asyncio.to_thread(read_provisioned_files, directory)
    if files is None:
        return None
    certificate_pem, private_key_pem = files
    validated: dict[str, ValidatedPublicCertificate] = {}
    for endpoint in PUBLIC_CERTIFICATE_ENDPOINTS:
        names = await required_names(database_session, endpoint)
        validated[endpoint] = await asyncio.to_thread(
            validate_public_certificate,
            certificate_pem,
            private_key_pem,
            names=names,
            machine_addresses=machine_addresses,
            now=now,
            certificate_described_as=(
                "The installer's certificate (<install directory>/tls/certificate.pem)"
            ),
            key_described_as=(
                "The installer's private key (<install directory>/tls/private-key.pem)"
            ),
        )
    return validated


def _leaf_fingerprint(certificate_pem: str) -> str | None:
    try:
        return sha256_fingerprint_of(
            x509.load_pem_x509_certificates(certificate_pem.encode("ascii"))[0]
        )
    except (ValueError, IndexError, UnicodeEncodeError):
        return None


async def _provisioned_files_already_read(
    database_session: AsyncSession, directory: Path
) -> bool:
    """Whether the installer's certificate is the one last stored for both surfaces:
    the writer reads the directory at every pass, and validates only what changed."""
    try:
        files = await asyncio.to_thread(read_provisioned_files, directory)
    except PublicCertificateRefusal:
        return False
    if files is None:
        return False
    fingerprint = _leaf_fingerprint(files[0])
    if fingerprint is None:
        return False
    for endpoint in PUBLIC_CERTIFICATE_ENDPOINTS:
        last = await newest_provisioned_certificate(database_session, endpoint)
        if last is None or last.sha256_fingerprint != fingerprint:
            return False
    return True


async def import_provisioned_certificate(
    database_session: AsyncSession,
    directory: Path,
    machine_addresses: list[str],
    now: datetime,
    *,
    use_now: bool = False,
) -> ProvisionedImport:
    """Read the installer's files and store a certificate that differs from the one
    last read, joining the caller's transaction; the caller commits. ``use_now`` makes
    it the source of both surfaces whatever was chosen before (the hand-back)."""
    if not use_now and await _provisioned_files_already_read(database_session, directory):
        return ProvisionedImport(
            outcome="unchanged",
            message="The installer's certificate is the one already read.",
        )
    try:
        validated = await validate_provisioned_files(
            database_session, directory, machine_addresses, now
        )
    except PublicCertificateRefusal as refusal:
        return ProvisionedImport(outcome="refused", message=str(refusal))
    if validated is None:
        return ProvisionedImport(
            outcome="none",
            message=(
                "This control plane was installed without a certificate. Set "
                "TLS_CERTIFICATE_FILE and TLS_PRIVATE_KEY_FILE in "
                "/etc/onprem-ai/control-plane/config.env and run sudo onprem-ai-ctl "
                "install to provide one. If that file does not exist yet, write into it "
                "every setting in effect that you want to keep: sudo onprem-ai-ctl doctor "
                "names the files that hold them."
            ),
        )
    outcomes: list[str] = []
    for endpoint, certificate in validated.items():
        last = await newest_provisioned_certificate(database_session, endpoint)
        source = await certificate_source(database_session, endpoint)
        unchanged = last is not None and last.sha256_fingerprint == certificate.sha256_fingerprint
        if unchanged and not (use_now and source != "provisioned"):
            outcomes.append("unchanged")
            continue
        in_use = (
            use_now
            or source == "provisioned"
            or not await operator_ever_chose_source(database_session, endpoint)
        )
        await store_public_certificate(
            database_session, endpoint, certificate, "provisioned", in_use=in_use, now=now
        )
        outcomes.append("in-use" if in_use else "not-in-use")
    certificate = next(iter(validated.values()))
    if all(outcome == "unchanged" for outcome in outcomes):
        return ProvisionedImport(
            outcome="unchanged",
            message="The installer's certificate is the one already read.",
        )
    if "not-in-use" in outcomes:
        return ProvisionedImport(
            outcome="not-in-use",
            message=(
                "The installer's certificate files changed and were read, but they are not "
                "in use: a certificate source was chosen under Configuration → "
                "Security → Certificates. Choose Installer files there to use them."
            ),
        )
    warning = (
        " It does not name "
        + ", ".join(certificate.uncovered_machine_addresses)
        + " of this machine's addresses: a client dialling one of those is warned."
        if certificate.uncovered_machine_addresses
        else ""
    )
    detected_warning = await uncovered_detected_address_warning(
        database_session, certificate.subject_alternative_names
    )
    if detected_warning is not None:
        warning += " " + detected_warning
    return ProvisionedImport(
        outcome="in-use",
        message=(
            "The installer's certificate is in use for the control plane and the "
            f"inference API, valid until {certificate.not_valid_after.isoformat()}.{warning}"
        ),
    )


class EdgeCertificateFiles(BaseModel):
    """The content of every file the edge proxy reads, by file name."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    files: dict[str, str]


def _write_file_atomically(path: Path, content: str, mode: int) -> None:
    descriptor, temporary_name = tempfile.mkstemp(dir=path.parent, prefix=f".{path.name}.")
    temporary = Path(temporary_name)
    try:
        os.fchmod(descriptor, mode)
        with os.fdopen(descriptor, "w", encoding="ascii") as handle:
            handle.write(content)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(temporary, path)
    except BaseException:
        temporary.unlink(missing_ok=True)
        raise


def _read_file(path: Path) -> str | None:
    try:
        return path.read_text(encoding="ascii")
    except FileNotFoundError:
        return None


def write_edge_certificate_files(directory: Path, files: EdgeCertificateFiles) -> bool:
    """Write every file whose content changed (an empty serials map too), then
    ``certificates.ready`` last when any did (or when it is missing). Returns whether the edge proxy has something new to
    load. Keys are 0600; certificates, the trust bundle and the serials map are 0644. Blocking file I/O: called through ``asyncio.to_thread``."""
    changed = False
    for name, content in sorted(files.files.items()):
        path = directory / name
        if _read_file(path) == content:
            continue
        _write_file_atomically(path, content, 0o600 if name.endswith(".key") else 0o644)
        changed = True
    if changed or not (directory / READY_FILE).exists():
        _write_file_atomically(
            directory / READY_FILE, f"{datetime.now(UTC).isoformat()}\n", 0o644
        )
        return True
    return False


class EdgeCertificateWriter:
    """One machine's writer: issues, renews and writes the edge proxy's certificates."""

    def __init__(
        self,
        database_sessions: async_sessionmaker[AsyncSession],
        directory: Path,
        read_machine_addresses: Callable[[], Awaitable[list[str]]],
        provisioned_directory: Path | None = None,
    ) -> None:
        self._database_sessions = database_sessions
        self._directory = directory
        self._read_machine_addresses = read_machine_addresses
        self._provisioned_directory = provisioned_directory
        self._last_provisioned_message: str | None = None
        #: The fingerprint of the certificate from our root each endpoint presents, as
        #: this machine last delivered it; read from the volume at the first pass.
        self._presented_fingerprints: dict[str, str] | None = None

    async def _previously_presented(self) -> dict[str, str]:
        if self._presented_fingerprints is None:
            presented: dict[str, str] = {}
            for endpoint in WRITTEN_ENDPOINTS:
                content = await asyncio.to_thread(_read_file, self._directory / f"{endpoint}.crt")
                fingerprint = _leaf_fingerprint(content) if content else None
                if fingerprint is not None:
                    presented[endpoint] = fingerprint
            self._presented_fingerprints = presented
        return self._presented_fingerprints

    async def import_provisioned(self, now: datetime, machine_addresses: list[str]) -> None:
        """Read the installer's files once, logging a change of outcome with its
        complete reason. A refused certificate leaves the last valid one in service."""
        if self._provisioned_directory is None:
            return
        async with self._database_sessions() as database_session:
            result = await import_provisioned_certificate(
                database_session, self._provisioned_directory, machine_addresses, now
            )
            if result.outcome in ("in-use", "not-in-use"):
                await database_session.commit()
        if result.message != self._last_provisioned_message and result.outcome != "unchanged":
            if result.outcome == "refused":
                logger.error(
                    "The installer's certificate files were not taken into use: %s The last "
                    "valid certificate stays in service.",
                    result.message,
                )
            elif result.outcome != "none":
                logger.info("%s", result.message)
        if result.outcome != "unchanged":
            self._last_provisioned_message = result.message

    async def read_files(self, now: datetime | None = None) -> EdgeCertificateFiles:
        """Issue what is due and return every file's content."""
        current_time = now or datetime.now(UTC)
        machine_addresses = await self._read_machine_addresses()
        await self.import_provisioned(current_time, machine_addresses)
        files: dict[str, str] = {}
        async with self._database_sessions() as database_session:
            addresses = await read_edge_addresses(database_session, machine_addresses)
            presented = await self._previously_presented()
            issued_any = False
            for endpoint in WRITTEN_ENDPOINTS:
                names = edge_subject_alternative_names(endpoint, addresses)
                issued_any = (
                    await ensure_edge_server_certificate(
                        database_session,
                        endpoint,
                        names,
                        current_time,
                        previously_presented_fingerprints=(
                            [presented[endpoint]] if endpoint in presented else []
                        ),
                    )
                    or issued_any
                )
            if issued_any:
                await database_session.commit()
            for endpoint in WRITTEN_ENDPOINTS:
                names = edge_subject_alternative_names(endpoint, addresses)
                material = await current_server_certificate_material(
                    database_session, endpoint, subject_alternative_names=names
                )
                if material is None:
                    raise CertificateAuthorityError(
                        f"the edge proxy's {endpoint} certificate was just issued, yet no "
                        "valid one naming its addresses is stored"
                    )
                files[f"{endpoint}.crt"] = material.certificate_chain_pem
                files[f"{endpoint}.key"] = material.private_key_pem
                fingerprint = _leaf_fingerprint(material.certificate_chain_pem)
                if fingerprint is not None:
                    presented[endpoint] = fingerprint
                if endpoint in PUBLIC_CERTIFICATE_ENDPOINTS:
                    public = await public_certificate_material(database_session, endpoint)
                    if public is not None:
                        files[f"{endpoint}.crt"] = public.certificate_chain_pem
                        files[f"{endpoint}.key"] = public.private_key_pem
            roots = await trusted_roots(database_session)
            files[TRUST_BUNDLE_FILE] = "".join(root.certificate_pem for root in roots)
            files[REVOKED_INFERENCE_NODE_SERIALS_FILE] = revoked_inference_node_serials_map(
                [
                    revoked.serial_number
                    for revoked in await revoked_inference_node_certificates(
                        database_session, current_time
                    )
                ]
            )
            # Each port's lowest TLS version (control_plane.edge_tls_policy): a change
            # reaches the edge proxy like a new certificate does.
            for port_policy in await read_minimum_tls_versions(database_session):
                files[POLICY_FILE[port_policy.port]] = edge_tls_policy_conf(
                    port_policy.minimum_tls_version
                )
            files[API_PORT_INFERENCE_NODES_FILE] = api_port_inference_nodes_conf(
                await api_port_takes_inference_nodes(database_session),
                settings.node_connect_https_port_in_effect,
            )
        return EdgeCertificateFiles(files=files)

    async def write_once(self, now: datetime | None = None) -> bool:
        """One pass: issue what is due, write what changed. Returns whether the edge
        proxy was told to reload."""
        files = await self.read_files(now)
        changed = await asyncio.to_thread(write_edge_certificate_files, self._directory, files)
        if changed:
            logger.info("Wrote new certificates for the edge proxy into %s", self._directory)
        return changed

    async def run(self, stop: asyncio.Event) -> None:
        """Write until ``stop`` is set. A failed pass is logged with its complete reason
        and retried at the next one; the edge proxy keeps serving what it has."""
        while not stop.is_set():
            try:
                await self.write_once()
            except Exception as exc:
                logger.error(
                    "The edge proxy's certificates could not be brought up to date "
                    "(%s): %s. The edge proxy keeps serving the certificates it has; the "
                    "writer tries again in %.0f seconds.",
                    type(exc).__name__,
                    exc,
                    EDGE_CERTIFICATE_REFRESH_SECONDS,
                )
            try:
                await asyncio.wait_for(stop.wait(), timeout=EDGE_CERTIFICATE_REFRESH_SECONDS)
            except TimeoutError:
                continue


async def _detected_machine_addresses() -> list[str]:
    """This machine's addresses for one pass. A pass without them fails with the
    reason (the edge proxy keeps serving what it has), rather than issuing
    certificates that name none of the machine's addresses."""
    return (await read_machine_addresses()).machine_addresses


def _provisioned_directory() -> Path | None:
    value = os.environ.get("PROVISIONED_CERTIFICATE_DIRECTORY")
    return Path(value) if value else None


async def check_provisioned(
    database_sessions: async_sessionmaker[AsyncSession],
    directory: Path,
    machine_addresses: list[str],
    now: datetime | None = None,
) -> tuple[int, str]:
    """The installer's check of the files it just copied: imports them as the writer
    would and says what happened. Exit status 1 with the reason when they are refused,
    so the installer stops before the stack serves another certificate in their place."""
    async with database_sessions() as database_session:
        result = await import_provisioned_certificate(
            database_session, directory, machine_addresses, now or datetime.now(UTC)
        )
        if result.outcome in ("in-use", "not-in-use"):
            await database_session.commit()
    if result.outcome == "refused":
        return 1, result.message
    if result.outcome == "unchanged":
        async with database_sessions() as database_session:
            source = await certificate_source(database_session, EDGE_CONTROL_PLANE_ENDPOINT)
        if source != "provisioned":
            return 0, (
                "The installer's certificate files are kept, but the control plane uses the "
                "certificate chosen under Configuration → Security → Certificates. Choose Installer "
                "files there to use them; running the installer again does not change it."
            )
    return 0, result.message


async def _check_provisioned_main() -> int:
    from control_plane.database import engine, session_factory

    directory = _provisioned_directory()
    if directory is None:
        print("PROVISIONED_CERTIFICATE_DIRECTORY is not set: there are no installer files to check.", file=sys.stderr)
        return 1
    try:
        status, message = await check_provisioned(
            session_factory,
            directory,
            (await read_machine_addresses()).machine_addresses,
        )
    except MachineAddressesUnavailable as exc:
        print(str(exc), file=sys.stderr)
        return 1
    finally:
        await engine.dispose()
    print(message, file=sys.stderr if status else sys.stdout)
    return status


async def _main() -> int:
    from control_plane.database import engine, session_factory

    directory = Path(
        os.environ.get("EDGE_CERTIFICATE_DIRECTORY", "/var/lib/onprem-ai/edge-certificates")
    )
    writer = EdgeCertificateWriter(
        session_factory, directory, _detected_machine_addresses, _provisioned_directory()
    )
    stop = asyncio.Event()
    loop = asyncio.get_running_loop()
    import signal

    for signal_number in (signal.SIGTERM, signal.SIGINT):
        loop.add_signal_handler(signal_number, stop.set)
    try:
        await writer.run(stop)
    finally:
        await engine.dispose()
    return 0


def main(arguments: list[str] | None = None) -> int:
    logging.basicConfig(stream=sys.stderr, level=logging.INFO)
    command = (arguments if arguments is not None else sys.argv[1:])[:1]
    if command == ["check-provisioned"]:
        return asyncio.run(_check_provisioned_main())
    if command:
        print(f"Unknown command {command[0]!r}; the one command is check-provisioned.", file=sys.stderr)
        return 2
    return asyncio.run(_main())


if __name__ == "__main__":
    raise SystemExit(main())
