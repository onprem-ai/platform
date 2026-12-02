"""Uploaded and provisioned certificates: the operator's own certificate for the two
client-facing surfaces of the edge proxy.

Browsers and API clients reach two surfaces through the edge proxy
(docs/architecture/network-requirements.md, R2): the control plane port (the admin UI,
the control plane's API and MCP; endpoint ``edge-control-plane``) and the inference API
on the inference port (endpoint ``edge-inference-api``). Each presents, by its
**certificate source**:

- ``issued`` (Built-in): the certificate the edge certificate writer issues from our
  root for the machine's addresses;
- ``uploaded`` (Uploaded): a certificate chain and key an administrator uploaded;
- ``provisioned`` (Installer files): the certificate and key the control plane
  installer copied into ``<install directory>/tls/``, which the certificate writer
  imports and keeps following.

The inference port's certificate is also the one every inference node connection
verifies: the edge proxy terminates them all on that port. An inference node accepts a
certificate that chains to the system roots or to the root it pinned at install and
names the address it dialled, so an uploaded or provisioned certificate from a public
authority serves the nodes too, as long as it names the control-plane address for
inference nodes (a required name below). Every inference node's client certificate
always comes from our root.

**Where the source lives.** An uploaded or provisioned certificate is an
``issued_certificates`` row with that source and the endpoint it serves, its key
encrypted as a server certificate's is. At most one such row per endpoint is unrevoked
(a unique partial index): that row is the endpoint's source, and no such row means
Built-in. ``revoked_at`` on these rows means taken out of service: choosing another
source, or a newer certificate replacing it. A provisioned certificate the writer read
while another source was chosen is stored taken out of service at once, so the card can
say the installer's files changed and are not in use.

**Validation** (an upload, a provisioned import, a hand-back), each failure an expected
error naming the fix: the key matches the leaf, the chain is complete to a root, the
leaf is valid now and for at least 7 more days, and its names cover the addresses
configured for that surface. docs/architecture/certificate-management.md, "Uploaded
and provisioned certificates".
"""

import asyncio
import ipaddress
import re
import ssl
import uuid
import warnings
from collections.abc import Sequence
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Literal
from urllib.parse import urlsplit

from cryptography import x509
from cryptography.exceptions import InvalidSignature, UnsupportedAlgorithm
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric import ec, rsa
from cryptography.x509.oid import ExtendedKeyUsageOID
from pydantic import BaseModel, ConfigDict
from sqlalchemy import select, update
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.certificate_authority import (
    PUBLIC_CERTIFICATE_SOURCES,
    decrypt_stored_private_key,
    encrypt_stored_private_key,
    public_certificate_in_use,
    sha256_fingerprint_of,
)
from control_plane.config import settings
from control_plane.control_plane_address import every_machine_address_in_effect
from control_plane.models import ControlPlaneSettingsRow, IssuedCertificateRow

#: The two client-facing surfaces, by endpoint. Contract vocabulary shared with the edge
#: certificate writer (``edge_certificate_writer.EDGE_*_ENDPOINT``).
EDGE_CONTROL_PLANE_ENDPOINT = "edge-control-plane"
EDGE_INFERENCE_API_ENDPOINT = "edge-inference-api"
PUBLIC_CERTIFICATE_ENDPOINTS = (EDGE_CONTROL_PLANE_ENDPOINT, EDGE_INFERENCE_API_ENDPOINT)

#: The surfaces in the operator's words.
SURFACE_NAMES = {
    EDGE_CONTROL_PLANE_ENDPOINT: "the control plane (the admin UI, its API and MCP)",
    EDGE_INFERENCE_API_ENDPOINT: "the inference API",
}

#: A certificate the operator gives must stay valid at least this long: the control
#: plane cannot renew it, and the alerts start at 30 days.
MINIMUM_REMAINING_VALIDITY = timedelta(days=7)

CertificateSource = Literal["issued", "uploaded", "provisioned"]

#: The file names the installer writes into ``<install directory>/tls/``.
PROVISIONED_CERTIFICATE_FILE = "certificate.pem"
PROVISIONED_PRIVATE_KEY_FILE = "private-key.pem"

#: How the installer is given the certificate files: two settings of the config file.
_INSTALLER_SETTINGS = (
    "TLS_CERTIFICATE_FILE and TLS_PRIVATE_KEY_FILE set in "
    "/etc/onprem-ai/control-plane/config.env (sudo onprem-ai-ctl install)"
)

_STRICT = ConfigDict(extra="forbid", strict=True)


class PublicCertificateRefusal(ValueError):
    """A certificate the control plane will not serve, for a reason the operator can
    fix: the message says what is wrong and what to do."""


class RequiredName(BaseModel):
    """A name a certificate must cover, with where it comes from in the operator's
    words (for the refusal)."""

    model_config = _STRICT

    name: str
    set_where: str


class ValidatedPublicCertificate(BaseModel):
    """A certificate chain and key that passed validation, ready to store."""

    model_config = _STRICT

    certificate_chain_pem: str
    private_key_pem: str
    sha256_fingerprint: str
    serial_number: str
    subject_alternative_names: list[str]
    not_valid_before: datetime
    not_valid_after: datetime
    #: Addresses of this machine the certificate does not name: a client dialling one
    #: of them is warned by its browser. Not a refusal: a machine's addresses include
    #: container bridges no certificate authority would sign.
    uncovered_machine_addresses: list[str]


def _as_utc(value: datetime) -> datetime:
    return value if value.tzinfo is not None else value.replace(tzinfo=UTC)


def _host_of(url: str | None) -> str | None:
    if not url:
        return None
    try:
        return urlsplit(url).hostname
    except ValueError:
        return None


def is_loopback_or_internal(name: str) -> bool:
    """A name only the machine itself or the containers use: never a reason to refuse
    an operator's certificate."""
    lowered = name.lower()
    if lowered == "localhost" or lowered.endswith(".invalid") or lowered.startswith("urn:"):
        return True
    try:
        address = ipaddress.ip_address(lowered.strip("[]"))
    except ValueError:
        return False
    return address.is_loopback or address.is_link_local


def certificate_names(certificate: x509.Certificate) -> list[str]:
    """The DNS names and IP addresses a certificate covers, in its order."""
    try:
        extension = certificate.extensions.get_extension_for_class(x509.SubjectAlternativeName)
    except x509.ExtensionNotFound:
        return []
    names: list[str] = list(extension.value.get_values_for_type(x509.DNSName))
    names += [str(address) for address in extension.value.get_values_for_type(x509.IPAddress)]
    return names


def name_is_covered(name: str, covered: Sequence[str]) -> bool:
    """Whether a certificate naming ``covered`` is valid for ``name``: an IP address
    matches an equal IP address SAN, a DNS name an equal one (case-insensitive) or a
    wildcard for exactly one leftmost label."""
    try:
        address = ipaddress.ip_address(name.strip("[]"))
    except ValueError:
        address = None
    if address is not None:
        for entry in covered:
            try:
                if ipaddress.ip_address(entry) == address:
                    return True
            except ValueError:
                continue
        return False
    wanted = name.lower().rstrip(".")
    for entry in covered:
        candidate = entry.lower().rstrip(".")
        if candidate == wanted:
            return True
        if candidate.startswith("*.") and "." in wanted:
            if wanted.split(".", 1)[1] == candidate[2:] and wanted.split(".", 1)[0]:
                return True
    return False


async def required_names(
    database_session: AsyncSession, endpoint: str, *, browser_address: str | None = None
) -> list[RequiredName]:
    """The names an operator's certificate for ``endpoint`` must cover: every
    control-plane machine's address for inference nodes when it was chosen (both
    surfaces: set on the Configuration page or at install; never the LAN address a
    machine detected), for the inference API also the API gateway's public and LAN
    base URLs' hosts, and for an upload the address the
    administrator's browser reached the control plane on. Loopback names never count."""
    control_plane_settings = await database_session.get(ControlPlaneSettingsRow, 1)
    candidates: list[RequiredName] = []
    if browser_address:
        candidates.append(
            RequiredName(
                name=browser_address,
                set_where="the address this browser reached the control plane on",
            )
        )
    # One operator certificate serves every control-plane machine, so it must name
    # each machine's address when someone chose it: set by hand (or seeded at
    # install). The LAN address a machine detected on its own is not required: it is a
    # guess nobody made, and a certificate from a public authority cannot name a
    # private address. A certificate that does not name it is accepted with a warning
    # that names the consequence (``uncovered_detected_address``).
    for machine in await every_machine_address_in_effect(
        database_session, including_unregistered_self=True
    ):
        if machine.in_effect.source == "manual" and machine.in_effect.address:
            candidates.append(
                RequiredName(
                    name=machine.in_effect.address,
                    set_where=(
                        f"the control-plane address for inference nodes of {machine.hostname}, "
                        "under Configuration → Network → Inference node endpoints"
                    ),
                )
            )
    if endpoint == EDGE_INFERENCE_API_ENDPOINT:
        # Before the first start (the installer's certificate check) the row does not
        # exist yet: the public base URL is then the installer's seed
        # (API_GATEWAY_PUBLIC_BASE_URL), the one the row will be created with.
        gateway_urls = (
            (
                (control_plane_settings.api_gateway_public_base_url, "public base URL"),
                (control_plane_settings.api_gateway_lan_base_url, "LAN base URL"),
            )
            if control_plane_settings is not None
            else ((settings.api_gateway_public_base_url, "public base URL"),)
        )
        for url, where in gateway_urls:
            host = _host_of(url)
            if host:
                candidates.append(
                    RequiredName(
                        name=host,
                        set_where=f"the host of the API gateway's {where} under "
                        "Configuration → Network → API Gateway endpoints",
                    )
                )
    unique: list[RequiredName] = []
    for candidate in candidates:
        if is_loopback_or_internal(candidate.name):
            continue
        if all(existing.name.lower() != candidate.name.lower() for existing in unique):
            unique.append(candidate)
    return unique


async def uncovered_detected_address_warning(
    database_session: AsyncSession, covered: Sequence[str]
) -> str | None:
    """The warning for a certificate that does not name a control-plane machine's
    address for inference nodes when that address is the machine's detected LAN address
    (which ``required_names`` does not require): inference nodes dial it, so they cannot
    connect to that machine through this certificate. None when every such address is
    named, or chosen."""
    uncovered = [
        f"{machine.in_effect.address} ({machine.hostname})"
        for machine in await every_machine_address_in_effect(
            database_session, including_unregistered_self=True
        )
        if machine.in_effect.source == "machine-lan-address"
        and machine.in_effect.address is not None
        and not name_is_covered(machine.in_effect.address, covered)
    ]
    if not uncovered:
        return None
    return (
        f"Inference nodes connect to {', '.join(uncovered)}, the network address of a "
        "control-plane machine detected automatically, and this certificate does not name "
        "it, so they cannot connect there. Set an address it names for that machine under "
        "Configuration → Network → Inference node endpoints."
    )


def _load_chain(certificate_chain_pem: str, described_as: str) -> list[x509.Certificate]:
    try:
        certificates = x509.load_pem_x509_certificates(certificate_chain_pem.encode("ascii"))
    except (ValueError, UnicodeEncodeError) as exc:
        raise PublicCertificateRefusal(
            f"{described_as} is not a PEM certificate chain ({exc}). Give the server "
            "certificate first, followed by its intermediate certificates and its root, "
            "each as a -----BEGIN CERTIFICATE----- block."
        ) from exc
    if not certificates:
        raise PublicCertificateRefusal(
            f"{described_as} holds no certificate. Give the server certificate first, "
            "followed by its intermediate certificates and its root."
        )
    return certificates


def _load_key(private_key_pem: str, described_as: str) -> ec.EllipticCurvePrivateKey | rsa.RSAPrivateKey:
    try:
        key = serialization.load_pem_private_key(private_key_pem.encode("ascii"), password=None)
    except TypeError as exc:
        raise PublicCertificateRefusal(
            f"{described_as} is protected by a passphrase. Give the key without one "
            "(openssl pkey -in key.pem -out key-plain.pem): the control plane stores it "
            "encrypted itself."
        ) from exc
    except (ValueError, UnicodeEncodeError, UnsupportedAlgorithm) as exc:
        raise PublicCertificateRefusal(
            f"{described_as} is not a PEM private key ({exc}). Give the key as a "
            "-----BEGIN PRIVATE KEY----- block."
        ) from exc
    if isinstance(key, ec.EllipticCurvePrivateKey):
        if not isinstance(key.curve, (ec.SECP256R1, ec.SECP384R1)):
            raise PublicCertificateRefusal(
                f"{described_as} is an elliptic-curve key on {key.curve.name}, which "
                "browsers do not accept. Use a P-256, P-384 or RSA key of at least 2048 bits."
            )
        return key
    if isinstance(key, rsa.RSAPrivateKey):
        if key.key_size < 2048:
            raise PublicCertificateRefusal(
                f"{described_as} is an RSA key of {key.key_size} bits. Use one of at "
                "least 2048 bits, or a P-256 or P-384 key."
            )
        return key
    raise PublicCertificateRefusal(
        f"{described_as} is a {type(key).__name__}, which browsers do not accept for a "
        "web server. Use a P-256, P-384 or RSA key of at least 2048 bits."
    )


def _public_key_bytes(public_key: object) -> bytes:
    return public_key.public_bytes(  # type: ignore[attr-defined]
        serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo
    )


def _subject(certificate: x509.Certificate) -> str:
    return certificate.subject.rfc4514_string() or "(no subject)"


_PEM_CERTIFICATE = re.compile(
    rb"-----BEGIN CERTIFICATE-----.+?-----END CERTIFICATE-----", re.DOTALL
)


def _system_trust_roots() -> list[x509.Certificate]:
    """The machine's public root certificates (the image's ca-certificates), which
    complete a public CA's chain the operator gave only up to an intermediate. Each
    root is parsed on its own, so one the parser refuses costs only itself; a trust
    store that cannot be read at all leaves only the chain's own root to end in."""
    paths = ssl.get_default_verify_paths()
    cafile = paths.cafile or paths.openssl_cafile
    if not cafile:
        return []
    try:
        content = Path(cafile).read_bytes()
    except OSError:
        return []
    roots: list[x509.Certificate] = []
    with warnings.catch_warnings():
        # A few long-standing public roots carry a serial number RFC 5280 disallows;
        # parsing them warns, and they are kept as they are.
        warnings.simplefilter("ignore")
        for block in _PEM_CERTIFICATE.findall(content):
            try:
                roots.append(x509.load_pem_x509_certificate(block))
            except ValueError:
                continue
    return roots


def _issued_by(certificate: x509.Certificate, issuer: x509.Certificate) -> bool:
    if certificate.issuer != issuer.subject:
        return False
    try:
        certificate.verify_directly_issued_by(issuer)
    except (ValueError, TypeError, InvalidSignature):
        return False
    return True


def _check_chain(
    certificates: list[x509.Certificate], now: datetime, described_as: str
) -> None:
    """Every certificate is signed by the next one, and the last is a root or signed
    by a public root this machine trusts.

    cryptography's ``x509.verification.PolicyBuilder`` builds paths too, but it enforces
    the CA/Browser Forum's web profile, which a company CA's root does not always meet;
    the check here is the chain the operator gave, link by link."""
    for index, certificate in enumerate(certificates[:-1]):
        issuer = certificates[index + 1]
        if not _issued_by(certificate, issuer):
            raise PublicCertificateRefusal(
                f"{described_as} is not in order: {_subject(certificate)} is not signed by "
                f"the certificate after it, {_subject(issuer)}. Give the server "
                "certificate first, then each certificate that signed the one before it."
            )
    for certificate in certificates[1:]:
        if now > _as_utc(certificate.not_valid_after_utc):
            raise PublicCertificateRefusal(
                f"{described_as} contains {_subject(certificate)}, which expired on "
                f"{_as_utc(certificate.not_valid_after_utc).date().isoformat()}. Get the "
                "current chain from your certificate authority."
            )
    last = certificates[-1]
    if last.issuer == last.subject and _issued_by(last, last):
        return
    if any(_issued_by(last, root) for root in _system_trust_roots()):
        return
    raise PublicCertificateRefusal(
        f"{described_as} is incomplete: the certificate that signed {_subject(last)} "
        f"({last.issuer.rfc4514_string()}) is missing. Add the intermediate "
        "certificates and the root of your certificate authority after the server "
        "certificate."
    )


def validate_public_certificate(
    certificate_chain_pem: str,
    private_key_pem: str,
    *,
    names: Sequence[RequiredName],
    machine_addresses: Sequence[str],
    now: datetime,
    certificate_described_as: str = "The certificate",
    key_described_as: str = "The private key",
) -> ValidatedPublicCertificate:
    """Validate a certificate chain and its key for one surface; raises
    ``PublicCertificateRefusal`` naming the fix. Bounded in-memory parsing and a few
    signature checks, plus one read of the machine's public root certificates: called
    through ``asyncio.to_thread``."""
    chain = _load_chain(certificate_chain_pem, certificate_described_as)
    key = _load_key(private_key_pem, key_described_as)
    leaf = chain[0]
    if _public_key_bytes(leaf.public_key()) != _public_key_bytes(key.public_key()):
        raise PublicCertificateRefusal(
            f"{certificate_described_as} does not match {key_described_as.lower()}: the "
            "key belongs to another certificate. Give the key that belongs to this "
            "certificate."
        )
    try:
        constraints = leaf.extensions.get_extension_for_class(x509.BasicConstraints).value
        if constraints.ca:
            raise PublicCertificateRefusal(
                f"{certificate_described_as} starts with a certificate authority "
                f"({_subject(leaf)}), not a server certificate. Put the server "
                "certificate first."
            )
    except x509.ExtensionNotFound:
        pass
    try:
        usages = leaf.extensions.get_extension_for_class(x509.ExtendedKeyUsage).value
        if ExtendedKeyUsageOID.SERVER_AUTH not in usages:
            raise PublicCertificateRefusal(
                f"{certificate_described_as} is not for a web server (its extended key "
                "usage lacks TLS server authentication). Request a server certificate "
                "from your certificate authority."
            )
    except x509.ExtensionNotFound:
        pass
    not_before = _as_utc(leaf.not_valid_before_utc)
    not_after = _as_utc(leaf.not_valid_after_utc)
    if now < not_before:
        raise PublicCertificateRefusal(
            f"{certificate_described_as} is not valid yet: it starts on "
            f"{not_before.isoformat()}. Upload it once it is valid, or check this "
            "machine's clock."
        )
    if now >= not_after:
        raise PublicCertificateRefusal(
            f"{certificate_described_as} expired on {not_after.date().isoformat()}. "
            "Renew it with your certificate authority first."
        )
    if not_after - now < MINIMUM_REMAINING_VALIDITY:
        raise PublicCertificateRefusal(
            f"{certificate_described_as} expires on {not_after.date().isoformat()}, in "
            "less than 7 days, and the control plane cannot renew it. Renew it with your "
            "certificate authority first."
        )
    _check_chain(chain, now, certificate_described_as)
    covered = certificate_names(leaf)
    missing = [required for required in names if not name_is_covered(required.name, covered)]
    if missing:
        listed = "; ".join(f"{required.name}, {required.set_where}" for required in missing)
        raise PublicCertificateRefusal(
            f"{certificate_described_as} does not cover {listed}. It names "
            f"{', '.join(covered) if covered else 'no address at all'}. Use a certificate "
            "that names every address clients use, or change the address."
        )
    uncovered = [
        address
        for address in machine_addresses
        if not is_loopback_or_internal(address) and not name_is_covered(address, covered)
    ]
    return ValidatedPublicCertificate(
        certificate_chain_pem="".join(
            certificate.public_bytes(serialization.Encoding.PEM).decode("ascii")
            for certificate in chain
        ),
        private_key_pem=key.private_bytes(
            serialization.Encoding.PEM,
            serialization.PrivateFormat.PKCS8,
            serialization.NoEncryption(),
        ).decode("ascii"),
        sha256_fingerprint=sha256_fingerprint_of(leaf),
        serial_number=format(leaf.serial_number, "x"),
        subject_alternative_names=covered,
        not_valid_before=not_before,
        not_valid_after=not_after,
        uncovered_machine_addresses=uncovered,
    )


async def store_public_certificate(
    database_session: AsyncSession,
    endpoint: str,
    certificate: ValidatedPublicCertificate,
    source: CertificateSource,
    *,
    in_use: bool,
    now: datetime,
) -> uuid.UUID:
    """Store a validated certificate for one surface, joining the caller's transaction.
    ``in_use`` makes it the surface's certificate source, taking the one in use out of
    service; otherwise it is stored already out of service."""
    if source not in PUBLIC_CERTIFICATE_SOURCES:
        raise ValueError(f"{source!r} is not the source of an operator's certificate")
    if endpoint not in PUBLIC_CERTIFICATE_ENDPOINTS:
        raise ValueError(f"{endpoint!r} is not a client-facing surface")
    if in_use:
        await take_public_certificate_out_of_service(database_session, endpoint, now)
    issued_certificate_id = uuid.uuid4()
    encrypted = await asyncio.to_thread(
        encrypt_stored_private_key, certificate.private_key_pem, issued_certificate_id
    )
    database_session.add(
        IssuedCertificateRow(
            issued_certificate_id=issued_certificate_id,
            certificate_kind="server",
            source=source,
            certificate_authority_id=None,
            inference_node_id=None,
            endpoint=endpoint,
            serial_number=certificate.serial_number,
            certificate_pem=certificate.certificate_chain_pem,
            sha256_fingerprint=certificate.sha256_fingerprint,
            subject_alternative_names=certificate.subject_alternative_names,
            encrypted_private_key=encrypted,
            not_valid_before=certificate.not_valid_before,
            not_valid_after=certificate.not_valid_after,
            issued_at=now,
            revoked_at=None if in_use else now,
        )
    )
    await database_session.flush()
    return issued_certificate_id


async def take_public_certificate_out_of_service(
    database_session: AsyncSession, endpoint: str, now: datetime
) -> bool:
    """Return a surface to its Built-in certificate, joining the caller's transaction.
    Returns whether an uploaded or provisioned one was in use."""
    result = await database_session.execute(
        update(IssuedCertificateRow)
        .where(
            IssuedCertificateRow.endpoint == endpoint,
            IssuedCertificateRow.source.in_(PUBLIC_CERTIFICATE_SOURCES),
            IssuedCertificateRow.revoked_at.is_(None),
        )
        .values(revoked_at=now)
    )
    await database_session.flush()
    return bool(getattr(result, "rowcount", 0))


async def certificate_source(database_session: AsyncSession, endpoint: str) -> CertificateSource:
    """The certificate source a surface uses now."""
    row = await public_certificate_in_use(database_session, endpoint)
    if row is None:
        return "issued"
    return "uploaded" if row.source == "uploaded" else "provisioned"


async def newest_provisioned_certificate(
    database_session: AsyncSession, endpoint: str
) -> IssuedCertificateRow | None:
    """The certificate last read from the installer's files for a surface, in use or not."""
    return await database_session.scalar(
        select(IssuedCertificateRow)
        .where(
            IssuedCertificateRow.endpoint == endpoint,
            IssuedCertificateRow.source == "provisioned",
        )
        .order_by(IssuedCertificateRow.issued_at.desc())
        .limit(1)
    )


async def operator_ever_chose_source(database_session: AsyncSession, endpoint: str) -> bool:
    """Whether a surface ever had an uploaded or provisioned certificate: from then on
    the installer's files are used only while Installer files is the chosen source.
    Before, the first files the installer hands over are used at once."""
    row = await database_session.scalar(
        select(IssuedCertificateRow.issued_certificate_id)
        .where(
            IssuedCertificateRow.endpoint == endpoint,
            IssuedCertificateRow.source.in_(PUBLIC_CERTIFICATE_SOURCES),
        )
        .limit(1)
    )
    return row is not None


class PublicCertificateMaterial(BaseModel):
    """What the edge proxy presents for a surface with an operator's certificate."""

    model_config = _STRICT

    certificate_chain_pem: str
    private_key_pem: str


async def public_certificate_material(
    database_session: AsyncSession, endpoint: str
) -> PublicCertificateMaterial | None:
    """The chain and decrypted key of the uploaded or provisioned certificate a surface
    uses, or None when it uses the Built-in one."""
    row = await public_certificate_in_use(database_session, endpoint)
    if row is None or row.encrypted_private_key is None:
        return None
    key = await asyncio.to_thread(
        decrypt_stored_private_key, row.encrypted_private_key, row.issued_certificate_id
    )
    return PublicCertificateMaterial(certificate_chain_pem=row.certificate_pem, private_key_pem=key)


def read_provisioned_files(directory: Path) -> tuple[str, str] | None:
    """The installer's certificate and key from ``directory``, or None when the
    installer gave none. A file the control plane cannot read raises
    ``PublicCertificateRefusal`` naming it. Blocking file I/O: called through
    ``asyncio.to_thread``."""
    certificate_path = directory / PROVISIONED_CERTIFICATE_FILE
    key_path = directory / PROVISIONED_PRIVATE_KEY_FILE
    texts: list[str] = []
    for path in (certificate_path, key_path):
        try:
            texts.append(path.read_text(encoding="ascii"))
        except FileNotFoundError:
            if path == certificate_path:
                return None
            raise PublicCertificateRefusal(
                f"The installer's certificate is in <install directory>/tls/"
                f"{PROVISIONED_CERTIFICATE_FILE}, but <install directory>/tls/"
                f"{PROVISIONED_PRIVATE_KEY_FILE} is missing. Run the installer again with "
                f"{_INSTALLER_SETTINGS}."
            ) from None
        except PermissionError:
            raise PublicCertificateRefusal(
                f"The control plane cannot read <install directory>/tls/{path.name}: it "
                "must be owned by user 1000, mode 0400, in a directory owned by user "
                "1000, mode 0700. A renewal tool that writes the file directly must set "
                f"them; running the installer again with {_INSTALLER_SETTINGS} sets them."
            ) from None
        except (OSError, UnicodeDecodeError) as exc:
            raise PublicCertificateRefusal(
                f"The control plane cannot read <install directory>/tls/{path.name} "
                f"({type(exc).__name__}: {exc}). Run the installer again with "
                f"{_INSTALLER_SETTINGS}."
            ) from exc
    return texts[0], texts[1]

