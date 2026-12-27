"""The certificate routes the Configuration page's Certificates card calls.

The root certificate is public: browsers install it to trust this control plane, and the
install command pins its fingerprint. Its facts and its PEM are readable by every
signed-in operator; the private key never leaves the database encrypted.

The card also reads every certificate the stack presents (``/list``), and the
operator's own trusted certificate authorities: the shared bundle built at start,
what the machine's ``/etc/onprem-ai/trusted-certificate-authorities/`` folder holds now,
and the restart that publishes a changed folder -- read-only, and reading writes
nothing.

An administrator changes three things from the card, each audited. A browser
session confirms each with the administrator's own password
(``auth.confirm_own_identity``); a control plane API key is its own
credential, and rotating the root needs the privileged scope
certificates:rotate-root named on the key:

- ``/rotate-root``: a new root, with the previous one retiring until every inference
  node and every endpoint uses the new one (``certificate_authority.rotate_root``);
- ``/upload``: an uploaded certificate for one client-facing surface;
- ``/set-source``: the certificate source of a surface (Built-in, Uploaded, Installer
  files).

``/set-additional-names`` sets the DNS names and IP addresses an administrator adds to
the certificates this control plane issues itself for browsers, API clients and
inference nodes. It is audited and an administrator's, from a browser session or a
control plane API key, without the password confirmation: like changing the
control-plane address for inference nodes, it reissues certificates from this control
plane's own root and changes neither a key, nor a root, nor which certificate a surface
uses.

docs/architecture/certificate-management.md.
"""

import asyncio
import ipaddress
import uuid
from collections.abc import Mapping
from datetime import UTC, datetime
from pathlib import Path
from typing import Annotated, Literal

from fastapi import APIRouter, Depends, HTTPException, Query, Request, status
from fastapi.responses import Response
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.admin_ui import admin_ui
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import (
    confirm_own_identity,
    require_permission,
)
from control_plane.permissions import Permission
from control_plane.certificate_authority import (
    RootRotationRefusal,
    active_root,
    certificates_still_needing_retiring_root,
    inference_nodes_waiting_for_new_root,
    needs_renewal,
    public_certificate_in_use,
    retiring_root,
    rotate_root,
    server_issuing_root,
)
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.edge_certificate_writer import (
    import_provisioned_certificate,
)
from control_plane.machine_addresses import MachineAddressesUnavailable, read_machine_addresses
from control_plane.edge_tls_policy import (
    EdgePort,
    MinimumTlsVersion,
    PortMinimumTlsVersion,
    effective_minimum_tls_version,
    read_minimum_tls_versions,
)
from control_plane.control_plane_addresses import is_hostname_or_ip_address
from control_plane.inference_nodes import read_inference_nodes
from control_plane.models import (
    CertificateAuthorityRow,
    ControlPlaneSettingsRow,
    InferenceNodeRow,
    IssuedCertificateRow,
)
from control_plane.public_certificates import (
    PUBLIC_CERTIFICATE_ENDPOINTS,
    SURFACE_NAMES,
    CertificateSource,
    PublicCertificateRefusal,
    certificate_source,
    is_loopback_or_internal,
    name_is_covered,
    newest_provisioned_certificate,
    required_names,
    store_public_certificate,
    take_public_certificate_out_of_service,
    uncovered_detected_address_warning,
    validate_public_certificate,
)
from control_plane.request_identity import AuthenticationMethod, origin_of
from control_plane.schemas import User
from control_plane.trusted_certificate_authorities import (
    TrustedCertificateAuthority,
    loaded_trusted_certificate_authorities,
    read_trusted_certificate_authorities_now,
    trusted_certificate_authorities_loaded_at,
)
from control_plane.trusted_certificate_authorities_bundle import (
    read_trusted_certificate_authorities_bundle_marker,
)

certificates_router = APIRouter(prefix="/api/certificates", tags=["certificates"])

#: The file name a downloaded root certificate is saved as.
ROOT_CERTIFICATE_DOWNLOAD_FILENAME = "onprem-ai-root-ca.crt"

#: A certificate an operator renews (the root, an uploaded or provisioned certificate)
#: within this many days of its expiry is shown as expiring; the expiry alerts start
#: then too (planes/control/alert-rules/certificates.yaml). A certificate the control
#: plane or an inference node renews itself is expiring once it is past its renewal
#: point (two-thirds of its lifetime) and was not renewed: its whole lifetime may be
#: shorter than this (an inference node's is 30 days by default).
EXPIRING_DAYS = 30

#: The state's description, in the API model and in the UI's wording.
EXPIRING_DESCRIPTION = (
    "expiring: for a certificate the control plane or an inference node renews itself "
    "(source issued), past two-thirds of its lifetime and not renewed yet; for an "
    f"uploaded or provisioned certificate, within {EXPIRING_DAYS} days of its expiry."
)

_STRICT = ConfigDict(extra="forbid")
_STRICT_REQUEST = ConfigDict(extra="forbid", strict=True)


class RootCertificateInfo(BaseModel):
    """The public facts of the active root certificate."""

    model_config = _STRICT

    common_name: str = Field(description="The root certificate's name.")
    download_filename: str = Field(description="The file name a download is saved as.")
    sha256_fingerprint: str = Field(
        description=(
            "The SHA-256 fingerprint of the root certificate, lowercase hex: the value "
            "the inference node install command pins with "
            "--control-plane-root-certificate-sha256."
        )
    )
    subject: str = Field(description="The certificate's subject, RFC 4514.")
    issuer: str = Field(description="The certificate's issuer, RFC 4514 (itself).")
    not_valid_before: datetime = Field(description="When the root became valid.")
    not_valid_after: datetime = Field(description="When the root expires.")


_NO_ROOT_DETAIL = (
    "This control plane has no root certificate yet: it is generated when the control "
    "plane starts. Restart the control plane; if this persists, the startup log names "
    "the reason."
)


def _as_utc(value: datetime) -> datetime:
    return value if value.tzinfo is not None else value.replace(tzinfo=UTC)


def _root_info(root: CertificateAuthorityRow) -> RootCertificateInfo:
    subject = f"CN={root.common_name}"
    return RootCertificateInfo(
        common_name=root.common_name,
        download_filename=ROOT_CERTIFICATE_DOWNLOAD_FILENAME,
        sha256_fingerprint=root.sha256_fingerprint,
        subject=subject,
        issuer=subject,
        not_valid_before=_as_utc(root.not_valid_before),
        not_valid_after=_as_utc(root.not_valid_after),
    )


@certificates_router.get("/ca-info", **shared_with_agents())
async def get_root_certificate_info(
    _user: User = Depends(require_permission(Permission.CERTIFICATES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> RootCertificateInfo:
    """The active root certificate's public facts: its name, its SHA-256 fingerprint
    (the value an inference node install command pins with
    --control-plane-root-certificate-sha256), and when it
    expires. Read only; any signed-in user may call it. The Configuration page reads the
    same facts with everything else from GET /api/certificates/list."""
    root = await active_root(database_session)
    if root is None:
        raise HTTPException(status_code=status.HTTP_503_SERVICE_UNAVAILABLE, detail=_NO_ROOT_DETAIL)
    return _root_info(root)


@certificates_router.get("/ca.crt", **admin_ui(shared_with_agents()))
async def download_root_certificate(
    _user: User = Depends(require_permission(Permission.CERTIFICATES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> Response:
    """The active root certificate, PEM: what a browser installs to trust this control
    plane. Public by nature; no key is in it."""
    root = await active_root(database_session)
    if root is None:
        raise HTTPException(status_code=status.HTTP_503_SERVICE_UNAVAILABLE, detail=_NO_ROOT_DETAIL)
    return Response(
        content=root.certificate_pem,
        media_type="application/x-pem-file",
        headers={
            "Content-Disposition": f'attachment; filename="{ROOT_CERTIFICATE_DOWNLOAD_FILENAME}"'
        },
    )


# -- the card's view ----------------------------------------------------------------


class PublicCertificateView(BaseModel):
    """One client-facing surface's certificate, as the card's Public certificate part
    shows it. Every field is always present; null means there is nothing to show."""

    model_config = _STRICT

    endpoint: str = Field(description="edge-control-plane or edge-inference-api.")
    surface: str = Field(description="The surface in the operator's words.")
    certificate_source: CertificateSource = Field(
        description=(
            "issued (Built-in, from this control plane's root), uploaded, or provisioned "
            "(Installer files)."
        )
    )
    subject_alternative_names: list[str] = Field(
        description="The names the certificate in use covers; empty when none is stored yet."
    )
    not_valid_after: datetime | None = Field(
        description="When the certificate in use expires; null when none is stored yet."
    )
    sha256_fingerprint: str | None
    uploaded_available: bool = Field(
        description="Whether a valid uploaded certificate is stored to switch back to."
    )
    provisioned_available: bool = Field(
        description="Whether the installer handed over a certificate."
    )
    provisioned_files_read_at: datetime | None = Field(
        description=(
            "When a changed certificate was last read from the installer's files; null "
            "when the installer gave none."
        )
    )
    provisioned_files_not_in_use: bool = Field(
        description=(
            "True when the installer's files changed after another source was chosen: the "
            "newest certificate read from them is not in use."
        )
    )
    uncovered_machine_addresses: list[str] = Field(
        description=(
            "Addresses of this machine the certificate in use does not name; a client "
            "dialling one of them is warned by its browser."
        )
    )


class IssuedCertificateView(BaseModel):
    """One certificate the stack presents, for the Issued certificates part; with
    ``include_revoked`` also every certificate it presented before (revoked or expired)."""

    model_config = _STRICT

    issued_certificate_id: uuid.UUID = Field(description="The certificate's record id.")
    certificate_kind: Literal["server", "inference-node"] = Field(
        description=(
            "server: a certificate a control-plane endpoint presents; inference-node: the "
            "certificate an inference node presents to the control plane."
        )
    )
    endpoint: str | None = Field(
        description=(
            "The control-plane endpoint a server certificate is for (edge-control-plane: "
            "the control plane port; edge-inference-api: the inference port, which the "
            "inference API and every inference node connection use); null for an "
            "inference node certificate."
        )
    )
    inference_node_id: uuid.UUID | None = Field(
        description="The inference node an inference node certificate names; null for a server certificate."
    )
    inference_node_display_name: str | None = Field(
        description="That inference node's display name; null when it has none or for a server certificate."
    )
    source: str = Field(
        description=(
            "issued (from this control plane's root), uploaded (by an administrator) or "
            "provisioned (from the installer's files)."
        )
    )
    issued_by_root: str | None = Field(
        description=(
            "The common name of the root that issued it; null for an uploaded or "
            "provisioned certificate."
        )
    )
    serial_number: str = Field(description="The certificate's serial number, lowercase hex.")
    subject_alternative_names: list[str] = Field(
        description="The DNS names, IP addresses and URIs the certificate covers."
    )
    issued_at: datetime = Field(
        description="When the control plane stored it (issued, uploaded or read from the installer's files)."
    )
    not_valid_before: datetime = Field(description="When the certificate becomes valid.")
    not_valid_after: datetime = Field(description="When the certificate expires.")
    revoked_at: datetime | None = Field(
        description=(
            "When it was revoked or taken out of service (replaced, renewed, or another "
            "source chosen); null when it is not revoked."
        )
    )
    state: Literal["valid", "expiring", "expired", "revoked"] = Field(
        description=(
            "valid; "
            + EXPIRING_DESCRIPTION
            + " expired: past its expiry; revoked: revoked or taken out of service. "
            "Without include_revoked only valid and expiring rows are listed."
        )
    )
    state_detail: str = Field(
        description="The state in the operator's words, as the Configuration page shows it."
    )


class RotationWaitingInferenceNode(BaseModel):
    """An inference node a root rotation is waiting for."""

    model_config = _STRICT

    inference_node_id: uuid.UUID
    display_name: str | None
    connection_status: str | None
    last_contact_at: datetime | None


class RotationProgressView(BaseModel):
    """A root rotation in progress, or none."""

    model_config = _STRICT

    in_progress: bool
    previous_root_common_name: str | None
    previous_root_sha256_fingerprint: str | None
    inference_nodes_total: int = Field(
        description="Inference nodes holding a valid certificate from either root."
    )
    inference_nodes_on_new_root: int
    waiting_inference_nodes: list[RotationWaitingInferenceNode]
    server_certificates_on_new_root: bool = Field(
        description="Whether the control plane's own certificates come from the new root yet."
    )
    certificates_still_on_previous_root: int
    summary: str = Field(description="The progress in the operator's words.")


# -- the operator's own trusted certificate authorities -----------------------------


#: One trusted certificate's state against what this control-plane backend instance
#: loaded at start (issue #350, decision E11).
TrustedCertificateAuthorityState = Literal[
    "loaded", "added_since_start", "removed_since_start"
]


class TrustedCertificateAuthorityView(BaseModel):
    """One certificate in the machine's /etc/onprem-ai/trusted-certificate-authorities/
    folder, as the card's Trusted certificate authorities part shows it: a file may
    hold several certificates, and one file replaced under the same name counts as
    its old certificate gone and its new one added."""

    model_config = _STRICT

    file_name: str = Field(
        description=(
            "The name of the file in trusted-certificate-authorities/ that holds "
            "this certificate."
        )
    )
    position_in_file: int = Field(
        description="This certificate's place in its file, 1-based; a file may hold several certificates."
    )
    subject: str = Field(description="The certificate's subject, RFC 4514.")
    sha256_fingerprint: str = Field(
        description="The certificate's SHA-256 fingerprint, lowercase hex."
    )
    not_valid_after: datetime = Field(description="When the certificate expires.")
    expired: bool = Field(description="Whether the certificate is past its expiry.")
    is_certificate_authority: bool = Field(
        description=(
            "Whether the certificate says basicConstraints CA=true; a leaf "
            "certificate is shown with false."
        )
    )
    state: TrustedCertificateAuthorityState = Field(
        description=(
            "loaded: in this control-plane backend instance's trust and still in the "
            "folder; added_since_start: in the folder, not yet trusted, restart to "
            "apply; removed_since_start: still trusted by this instance, its file "
            "gone or changed, restart to apply."
        )
    )


class UnusableTrustedFileView(BaseModel):
    """One file in the trusted-certificate-authorities/ folder the control plane
    cannot use, with the reason and the error report that says the next step."""

    model_config = _STRICT

    file_name: str = Field(
        description="The name of the file in trusted-certificate-authorities/ that cannot be used."
    )
    reason: str = Field(
        description="Why the file cannot be used, in the operator's words."
    )
    error_report_id: str | None = Field(
        description=(
            "The error report the start wrote for this file; null for a problem "
            "that appeared after the start, which the next start reports."
        )
    )


class TrustedCertificateAuthoritiesView(BaseModel):
    """The operator's own certificate authorities (the machine's
    /etc/onprem-ai/trusted-certificate-authorities/ folder), as the card's Trusted certificate
    authorities part shows them: what this control-plane backend instance loaded at
    start against what the folder holds now."""

    model_config = _STRICT

    cp_backend_instance_id: str = Field(
        description=(
            "The control-plane backend instance that answered; its loaded set is "
            "per process."
        )
    )
    folder_present: bool = Field(
        description=(
            "Whether the machine's /etc/onprem-ai/trusted-certificate-authorities/ "
            "folder is mounted into this control plane; false means a mount "
            "problem, not an empty folder."
        )
    )
    loaded_at: datetime = Field(
        description="When this control-plane backend instance loaded its trust: its start."
    )
    certificate_authorities: list[TrustedCertificateAuthorityView] = Field(
        description=(
            "One entry per certificate, not per file: every certificate in the "
            "folder now and/or loaded, each file's entries together."
        )
    )
    unusable_files: list[UnusableTrustedFileView] = Field(
        description="The files in the folder the control plane cannot use, with the reason."
    )
    restart_required: bool = Field(
        description=(
            "True when the certificates in the folder now differ from the ones in "
            "the shared trust bundle every control-plane service trusts, compared "
            "by SHA-256 fingerprint, not by file name: an added, removed or "
            "replaced certificate all count. Also true when the bundle's record "
            "of its certificates is missing or cannot be read. Run sudo "
            "onprem-ai-ctl restart to write the bundle again."
        )
    )


class CertificatesView(BaseModel):
    """Everything the Certificates card shows."""

    model_config = _STRICT

    additional_certificate_names: list[str] = Field(
        description=(
            "DNS names and IP addresses an administrator added to the certificates this "
            "control plane issues for the control plane port, the inference API and "
            "inference node connections; empty when none."
        )
    )
    root: RootCertificateInfo
    minimum_tls_versions: list[PortMinimumTlsVersion] = Field(
        description=(
            "The lowest TLS version each of the edge's two ports accepts, and where it "
            "comes from: default (TLS 1.2), the Configuration page, or the deployment "
            "(read-only here). Inference nodes speak TLS 1.3 whatever this says."
        )
    )
    public_certificates: list[PublicCertificateView]
    issued_certificates: list[IssuedCertificateView] = Field(
        description=(
            "Without include_revoked: the newest valid certificate of every endpoint (per "
            "set of names) and of every inference node, servers first. With "
            "include_revoked: every certificate ever stored, revoked and expired ones too, "
            "newest first."
        )
    )
    rotation: RotationProgressView
    trusted_certificate_authorities: TrustedCertificateAuthoritiesView = Field(
        description=(
            "The operator's own certificate authorities, read-only: what this "
            "control-plane backend instance loaded at start, what the "
            "trusted-certificate-authorities/ folder holds now, and the restart "
            "that applies a change."
        )
    )


def operator_renewed_state(not_valid_after: datetime, now: datetime) -> Literal["valid", "expiring"]:
    """The state of a certificate an operator renews: the root, an uploaded or a
    provisioned one."""
    return "expiring" if (_as_utc(not_valid_after) - now).days < EXPIRING_DAYS else "valid"


def issued_certificate_state(
    row: IssuedCertificateRow, now: datetime
) -> Literal["valid", "expiring", "expired", "revoked"]:
    """A certificate from our root is renewed automatically at two-thirds of its life,
    so it is expiring only once past that point and not replaced; an uploaded or
    provisioned one needs its operator within ``EXPIRING_DAYS``. A revoked one is
    revoked whatever its dates."""
    if row.revoked_at is not None:
        return "revoked"
    if _as_utc(row.not_valid_after) <= now:
        return "expired"
    if row.source == "issued":
        return (
            "expiring"
            if needs_renewal(row.not_valid_before, row.not_valid_after, now)
            else "valid"
        )
    return operator_renewed_state(row.not_valid_after, now)


def issued_certificate_state_detail(row: IssuedCertificateRow, now: datetime) -> str:
    state = issued_certificate_state(row, now)
    if state == "revoked":
        return "revoked"
    if state == "expired":
        return "expired"
    if state == "valid":
        return (
            "valid, renewed automatically" if row.source == "issued" else "valid"
        )
    if row.source == "issued":
        return "past its renewal point and not renewed yet"
    return f"expires within {EXPIRING_DAYS} days"


async def machine_addresses() -> list[str]:
    """This machine's addresses, as the machine-address-detector service detected them.

    Every caller checks a certificate against them; a check cannot run without them, so
    a missing or unreadable file refuses with its reason (503: the detector writes it
    when it starts, and a retry then succeeds)."""
    try:
        return (await read_machine_addresses()).machine_addresses
    except MachineAddressesUnavailable as exc:
        raise HTTPException(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc)
        ) from exc


async def public_certificate_view(
    database_session: AsyncSession, endpoint: str, now: datetime
) -> PublicCertificateView:
    """One surface's certificate source and the certificate it presents."""
    source = await certificate_source(database_session, endpoint)
    in_use = await public_certificate_in_use(database_session, endpoint)
    if in_use is None:
        in_use = await database_session.scalar(
            select(IssuedCertificateRow)
            .where(
                IssuedCertificateRow.endpoint == endpoint,
                IssuedCertificateRow.source == "issued",
                IssuedCertificateRow.revoked_at.is_(None),
                IssuedCertificateRow.not_valid_after > now,
            )
            .order_by(IssuedCertificateRow.issued_at.desc())
            .limit(1)
        )
    uploaded = await database_session.scalar(
        select(IssuedCertificateRow.issued_certificate_id)
        .where(
            IssuedCertificateRow.endpoint == endpoint,
            IssuedCertificateRow.source == "uploaded",
            IssuedCertificateRow.not_valid_after > now,
        )
        .limit(1)
    )
    provisioned = await newest_provisioned_certificate(database_session, endpoint)
    names = [
        name
        for name in (in_use.subject_alternative_names if in_use is not None else [])
        if not name.startswith("urn:")
    ]
    return PublicCertificateView(
        endpoint=endpoint,
        surface=SURFACE_NAMES[endpoint],
        certificate_source=source,
        subject_alternative_names=names,
        not_valid_after=_as_utc(in_use.not_valid_after) if in_use is not None else None,
        sha256_fingerprint=in_use.sha256_fingerprint if in_use is not None else None,
        uploaded_available=uploaded is not None,
        provisioned_available=provisioned is not None,
        provisioned_files_read_at=(
            _as_utc(provisioned.issued_at) if provisioned is not None else None
        ),
        provisioned_files_not_in_use=(
            provisioned is not None
            and source != "provisioned"
            and provisioned.revoked_at is not None
            and _as_utc(provisioned.revoked_at) == _as_utc(provisioned.issued_at)
        ),
        uncovered_machine_addresses=[
            address
            for address in await machine_addresses()
            if in_use is not None
            and not is_loopback_or_internal(address)
            and not name_is_covered(address, names)
        ],
    )


async def _issued_certificate_views(
    database_session: AsyncSession, now: datetime, *, include_revoked: bool
) -> list[IssuedCertificateView]:
    """The newest valid certificate of every endpoint (per set of names: each
    control-plane machine's edge has its own) and of every inference node; with
    ``include_revoked``, every certificate stored, newest first."""
    query = select(IssuedCertificateRow).order_by(
        IssuedCertificateRow.issued_at.desc(), IssuedCertificateRow.issued_certificate_id
    )
    if not include_revoked:
        query = query.where(
            IssuedCertificateRow.revoked_at.is_(None),
            IssuedCertificateRow.not_valid_after > now,
        )
    rows = list(await database_session.scalars(query))
    roots = {
        row.certificate_authority_id: row.common_name
        for row in await database_session.scalars(select(CertificateAuthorityRow))
    }
    node_names = {
        row.inference_node_id: row.display_name
        for row in await database_session.scalars(select(InferenceNodeRow))
    }
    seen: set[tuple[object, ...]] = set()
    views: list[IssuedCertificateView] = []
    for row in rows:
        key = (
            row.certificate_kind,
            row.endpoint,
            row.inference_node_id,
            row.source,
            frozenset(row.subject_alternative_names) if row.certificate_kind == "server" else None,
        )
        if not include_revoked:
            if key in seen:
                continue
            seen.add(key)
        views.append(_issued_certificate_view(row, now, roots, node_names))
    if not include_revoked:
        views.sort(
            key=lambda view: (
                view.certificate_kind != "server",
                view.endpoint or "",
                view.inference_node_display_name or "",
                str(view.inference_node_id or ""),
            )
        )
    return views


def _issued_certificate_view(
    row: IssuedCertificateRow,
    now: datetime,
    roots: Mapping[uuid.UUID, str],
    node_names: Mapping[uuid.UUID, str | None],
) -> IssuedCertificateView:
    return IssuedCertificateView(
        issued_certificate_id=row.issued_certificate_id,
        certificate_kind="server" if row.certificate_kind == "server" else "inference-node",
        endpoint=row.endpoint,
        inference_node_id=row.inference_node_id,
        inference_node_display_name=(
            node_names.get(row.inference_node_id) if row.inference_node_id else None
        ),
        source=row.source,
        issued_by_root=(
            roots.get(row.certificate_authority_id) if row.certificate_authority_id else None
        ),
        serial_number=row.serial_number,
        subject_alternative_names=list(row.subject_alternative_names),
        issued_at=_as_utc(row.issued_at),
        not_valid_before=_as_utc(row.not_valid_before),
        not_valid_after=_as_utc(row.not_valid_after),
        revoked_at=_as_utc(row.revoked_at) if row.revoked_at is not None else None,
        state=issued_certificate_state(row, now),
        state_detail=issued_certificate_state_detail(row, now),
    )


async def rotation_progress(database_session: AsyncSession, now: datetime) -> RotationProgressView:
    """The progress of a root rotation, in numbers and in the operator's words."""
    previous = await retiring_root(database_session)
    active = await active_root(database_session)
    if previous is None or active is None:
        return RotationProgressView(
            in_progress=False,
            previous_root_common_name=None,
            previous_root_sha256_fingerprint=None,
            inference_nodes_total=0,
            inference_nodes_on_new_root=0,
            waiting_inference_nodes=[],
            server_certificates_on_new_root=True,
            certificates_still_on_previous_root=0,
            summary="No rotation in progress.",
        )
    waiting_ids = await inference_nodes_waiting_for_new_root(database_session, now)
    on_new_root = {
        node_id
        for node_id in await database_session.scalars(
            select(IssuedCertificateRow.inference_node_id).where(
                IssuedCertificateRow.certificate_kind == "inference-node",
                IssuedCertificateRow.revoked_at.is_(None),
                IssuedCertificateRow.not_valid_after > now,
                IssuedCertificateRow.certificate_authority_id == active.certificate_authority_id,
            )
        )
        if node_id is not None
    }
    nodes = {node.inference_node_id: node for node in await read_inference_nodes(database_session)}
    waiting = [
        RotationWaitingInferenceNode(
            inference_node_id=node_id,
            display_name=nodes[node_id].display_name if node_id in nodes else None,
            connection_status=nodes[node_id].connection_status if node_id in nodes else None,
            last_contact_at=nodes[node_id].last_contact_at if node_id in nodes else None,
        )
        for node_id in waiting_ids
    ]
    issuing = await server_issuing_root(database_session, now)
    server_on_new = (
        issuing is not None and issuing.certificate_authority_id == active.certificate_authority_id
    )
    still_needed = await certificates_still_needing_retiring_root(database_session, now)
    total = len(on_new_root) + len(waiting)
    parts = [f"{len(on_new_root)} of {total} inference nodes use the new root."]
    for node in waiting:
        name = node.display_name or str(node.inference_node_id)
        if node.connection_status == "connected":
            parts.append(f"{name} is connected and renewing its certificate.")
        elif node.last_contact_at is not None:
            parts.append(
                f"{name} has been offline since "
                f"{_as_utc(node.last_contact_at).strftime('%Y-%m-%d %H:%M UTC')}; it renews "
                "when it reconnects."
            )
        else:
            parts.append(f"{name} has not connected since it joined; it renews when it connects.")
    parts.append(
        "The control plane's own certificates come from the new root."
        if server_on_new
        else "The control plane's own certificates move to the new root once every inference node uses it."
    )
    if still_needed:
        parts.append(
            f"The previous root stays trusted while {len(still_needed)} certificate(s) it "
            "issued are still in use."
        )
    return RotationProgressView(
        in_progress=True,
        previous_root_common_name=previous.common_name,
        previous_root_sha256_fingerprint=previous.sha256_fingerprint,
        inference_nodes_total=total,
        inference_nodes_on_new_root=len(on_new_root),
        waiting_inference_nodes=waiting,
        server_certificates_on_new_root=server_on_new,
        certificates_still_on_previous_root=len(still_needed),
        summary=" ".join(parts),
    )


def _trusted_authority_view(
    authority: TrustedCertificateAuthority,
    state: TrustedCertificateAuthorityState,
    now: datetime,
) -> TrustedCertificateAuthorityView:
    """One certificate from a read of the folder, in the state the comparison of the
    two reads gave it."""
    return TrustedCertificateAuthorityView(
        file_name=authority.file_name,
        position_in_file=authority.position_in_file,
        subject=authority.subject,
        sha256_fingerprint=authority.sha256_fingerprint,
        not_valid_after=authority.not_valid_after,
        expired=_as_utc(authority.not_valid_after) <= now,
        is_certificate_authority=authority.is_certificate_authority,
        state=state,
    )


async def trusted_certificate_authorities_view(
    now: datetime,
) -> TrustedCertificateAuthoritiesView:
    """The operator's own trusted certificate authorities, as the card's Trusted
    certificate authorities part shows them (issue #350, decision E11): the folder
    as it is now against the set this control-plane backend instance loaded at
    start, compared per certificate, by SHA-256 fingerprint and never by file name,
    so a file that only moved or was renamed keeps its certificate's state, and a
    file replaced under the same name counts as its old certificate gone and its
    new one added. The shared bundle's readiness marker, not this instance's
    start-time read, decides whether a restart must publish the folder to every
    service that reads the bundle: a missing or unreadable marker requires one.

    Reading writes nothing: no error report, no audit entry. The reports the start
    wrote for the files it could not use (decision E7) are linked here by their id;
    a problem that appeared after the start shows with none, because the next start
    reports it. The folder itself being unreadable is the folder's problem, not a
    file's, so it has no place in this per-file list; the start's report for it is
    in the error report list.

    Both reads are blocking file I/O on a mount the deployment owns, so each runs
    in a thread (CLAUDE.md); the loaded set's accessor loads it at this first use
    in a process that never started, as a test's or a script's would.
    """
    loaded = await asyncio.to_thread(loaded_trusted_certificate_authorities)
    # The set is loaded now, so the time of that load is a fact this process
    # already holds in memory: reading it needs no thread of its own.
    loaded_at = trusted_certificate_authorities_loaded_at()
    folder_now = await asyncio.to_thread(read_trusted_certificate_authorities_now)
    bundle_marker = await read_trusted_certificate_authorities_bundle_marker()
    loaded_fingerprints = {
        authority.sha256_fingerprint for authority in loaded.certificates
    }
    folder_fingerprints = {
        authority.sha256_fingerprint for authority in folder_now.certificates
    }
    authorities = [
        _trusted_authority_view(
            authority,
            "loaded"
            if authority.sha256_fingerprint in loaded_fingerprints
            else "added_since_start",
            now,
        )
        for authority in folder_now.certificates
    ]
    authorities.extend(
        _trusted_authority_view(authority, "removed_since_start", now)
        for authority in loaded.certificates
        if authority.sha256_fingerprint not in folder_fingerprints
    )
    # Each file's entries stay together, in the sorted file order both reads list
    # their certificates in. The sort is stable, so a file replaced under the same
    # name shows the certificate the folder holds now before the one this instance
    # still trusts from it.
    authorities.sort(
        key=lambda authority: (authority.file_name, authority.position_in_file)
    )
    # The report a problem carries is the one the start wrote for the same file
    # and the same way it cannot be used: a file whose problem changed shows with
    # none, and the next start reports the new problem.
    reported_by_the_start = {
        (problem.file_name, problem.code): problem.error_report_id
        for problem in loaded.problems
        if problem.file_name is not None and problem.error_report_id is not None
    }
    return TrustedCertificateAuthoritiesView(
        cp_backend_instance_id=str(settings.cp_backend_instance_id),
        folder_present=folder_now.folder_present,
        loaded_at=_as_utc(loaded_at),
        certificate_authorities=authorities,
        unusable_files=[
            UnusableTrustedFileView(
                file_name=problem.file_name,
                reason=problem.reason,
                error_report_id=reported_by_the_start.get(
                    (problem.file_name, problem.code)
                ),
            )
            for problem in folder_now.problems
            if problem.file_name is not None
        ],
        restart_required=bundle_marker is None
        or bundle_marker.certificate_sha256_fingerprints != folder_fingerprints,
    )


@certificates_router.get("/list", **admin_ui(shared_with_agents()))
async def list_certificates(
    _user: Annotated[User, Depends(require_permission(Permission.CERTIFICATES_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
    include_revoked: Annotated[
        bool,
        Query(
            description=(
                "False (default): issued_certificates holds the newest valid certificate "
                "per endpoint and per inference node, the ones presented now. True: every "
                "certificate ever stored, revoked and expired ones too, newest first."
            )
        ),
    ] = False,
) -> CertificatesView:
    """Everything the Certificates card shows: the root, each client-facing surface's
    certificate and source, every certificate the stack presents now (with
    include_revoked=true every certificate it ever stored, revoked and expired too),
    the progress of a root rotation, and the operator's own trusted certificate
    authorities (the trusted-certificate-authorities/ folder) as this control-plane
    backend instance loaded them at start and as the folder holds them now. Reading
    writes nothing: no error report, no audit entry."""
    now = datetime.now(UTC)
    root = await active_root(database_session)
    if root is None:
        raise HTTPException(status_code=status.HTTP_503_SERVICE_UNAVAILABLE, detail=_NO_ROOT_DETAIL)
    control_plane_settings = await database_session.get(ControlPlaneSettingsRow, 1)
    return CertificatesView(
        additional_certificate_names=list(
            control_plane_settings.additional_certificate_names
            if control_plane_settings is not None
            else []
        ),
        root=_root_info(root),
        minimum_tls_versions=await read_minimum_tls_versions(database_session),
        public_certificates=[
            await public_certificate_view(database_session, endpoint, now)
            for endpoint in PUBLIC_CERTIFICATE_ENDPOINTS
        ],
        issued_certificates=await _issued_certificate_views(
            database_session, now, include_revoked=include_revoked
        ),
        rotation=await rotation_progress(database_session, now),
        trusted_certificate_authorities=await trusted_certificate_authorities_view(now),
    )


# -- the administrator's actions ---------------------------------------------------


def _trigger(route: str) -> AuditTrigger:
    return AuditTrigger(
        kind="api",
        context={"method": "POST", "route": route, "request_id": str(uuid.uuid4())},
    )


def _actor(user: User) -> UserActor:
    return UserActor.of(user)


_PASSWORD_DESCRIPTION = (
    "The administrator's own password, to confirm, from a browser session. An account "
    "without one (single sign-on) confirms with a sign-in within the last 10 minutes "
    "instead. Omitted with a control plane API key, which is its own confirmation."
)


class RotateRootRequest(BaseModel):
    model_config = _STRICT_REQUEST

    password: str | None = Field(default=None, max_length=1024, description=_PASSWORD_DESCRIPTION)


class RotateRootResponse(BaseModel):
    model_config = _STRICT

    root: RootCertificateInfo
    certificate_pem: str = Field(
        description="The new root certificate, PEM, for browsers to install."
    )


@certificates_router.post("/rotate-root", **admin_ui(audited("certificate.rotate-root")))
async def rotate_root_certificate(
    body: RotateRootRequest,
    request: Request,
    user: Annotated[User, Depends(require_permission(Permission.CERTIFICATES_ROTATE_ROOT))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> RotateRootResponse:
    """Rotate the root certificate: a new root signs from now on, and the previous one
    stays trusted until every inference node and every endpoint of the control plane
    uses the new one. Inference nodes renew at once when their desired state brings the
    new root; one that is offline for the whole rotation needs a new install command
    when it returns. Browsers must install the new root.

    A browser session confirms with the administrator's password; a control plane API
    key needs certificates:rotate-root named in its scopes, which is its confirmation."""
    if user.authentication_method is AuthenticationMethod.SESSION:
        await confirm_own_identity(
            request, database_session, user, body.password, "Rotating the root certificate"
        )
    try:
        new_root = await rotate_root(database_session)
    except RootRotationRefusal as refusal:
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=str(refusal)) from refusal
    await record_audit(
        database_session,
        action="certificate.rotate-root",
        trigger=_trigger("/api/certificates/rotate-root"),
        actor=_actor(user),
        targets=[AuditTarget(kind="root-certificate", id=new_root.sha256_fingerprint)],
        parameters={"new_root_sha256_fingerprint": new_root.sha256_fingerprint},
        outcome="succeeded",
    )
    await database_session.commit()
    # The trust bundle is part of every inference node's desired state: announce a
    # change for each, so connected nodes receive the new root now.
    from control_plane.model_weights import announce_desired_state_change

    inference_node_ids = list(
        await database_session.scalars(select(InferenceNodeRow.inference_node_id))
    )
    for inference_node_id in inference_node_ids:
        await announce_desired_state_change(request, inference_node_id)
    return RotateRootResponse(root=_root_info(new_root), certificate_pem=new_root.certificate_pem)


Surface = Literal["edge-control-plane", "edge-inference-api"]


class UploadCertificateRequest(BaseModel):
    model_config = _STRICT_REQUEST

    endpoint: Surface = Field(
        description=(
            "The surface: edge-control-plane (the admin UI, the control plane's API, MCP) "
            "or edge-inference-api (the inference API)."
        )
    )
    certificate_chain_pem: str = Field(
        max_length=65536,
        description=(
            "The server certificate followed by its intermediate certificates and its "
            "root, PEM."
        ),
    )
    private_key_pem: str = Field(
        max_length=16384,
        description="The certificate's private key, PEM, without a passphrase.",
    )
    password: str | None = Field(default=None, max_length=1024, description=_PASSWORD_DESCRIPTION)


class PublicCertificateChangeResponse(BaseModel):
    model_config = _STRICT

    public_certificate: PublicCertificateView
    message: str = Field(
        description="What changed, and any address of this machine the certificate does not name."
    )


def browser_address(request: Request) -> str | None:
    """The host the administrator's browser, or the agent, reached the control plane on,
    without its port."""
    origin = origin_of(request)
    if origin is None:
        return None
    host = origin.split("://", 1)[1]
    if host.startswith("["):
        return host[1:].split("]", 1)[0]
    return host.rsplit(":", 1)[0] if host.count(":") == 1 else host


def _uncovered_warning(addresses: list[str]) -> str:
    if not addresses:
        return ""
    return (
        " It does not name "
        + ", ".join(addresses)
        + " of this machine's addresses: a client dialling one of those is warned."
    )


def _inference_nodes_must_trust(endpoint: Surface) -> str:
    """What a certificate of the operator's own means for inference nodes: the streams they
    hold stay up, so a node that does not trust it looks fine until it connects again."""
    if endpoint != "edge-inference-api":
        return ""
    return (
        " Inference nodes check it too, when they connect again: one whose machine does not "
        "trust its root certificate is lost at its next restart. Add the root certificate on "
        "each inference node's machine, see the guide Trusting your own certificate authority."
    )


@certificates_router.post("/upload", **admin_ui(audited("certificate.upload")))
async def upload_certificate(
    body: UploadCertificateRequest,
    request: Request,
    user: Annotated[User, Depends(require_permission(Permission.CERTIFICATES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> PublicCertificateChangeResponse:
    """Upload a certificate and its key for one client-facing surface and use it.
    Validated first: the key matches it, the chain is complete, it is valid for at least
    7 more days, and it names the addresses set for this control plane and the address
    the request reached it on. The edge proxy serves it within 30 seconds. A browser
    session confirms with the administrator's password; a provisioner that renews the
    certificate itself uploads with an administrator's control plane API key, which is
    its credential. For edge-inference-api, first add its root certificate on every
    inference node's machine: inference nodes check this certificate too."""
    if user.authentication_method is AuthenticationMethod.SESSION:
        await confirm_own_identity(
            request, database_session, user, body.password, "Uploading a certificate"
        )
    now = datetime.now(UTC)
    names = await required_names(
        database_session, body.endpoint, browser_address=browser_address(request)
    )
    try:
        validated = await asyncio.to_thread(
            validate_public_certificate,
            body.certificate_chain_pem,
            body.private_key_pem,
            names=names,
            machine_addresses=await machine_addresses(),
            now=now,
        )
    except PublicCertificateRefusal as refusal:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(refusal)
        ) from refusal
    previous_source = await certificate_source(database_session, body.endpoint)
    await store_public_certificate(
        database_session, body.endpoint, validated, "uploaded", in_use=True, now=now
    )
    await record_audit(
        database_session,
        action="certificate.upload",
        trigger=_trigger("/api/certificates/upload"),
        actor=_actor(user),
        targets=[AuditTarget(kind="certificate", id=validated.sha256_fingerprint)],
        parameters={
            "endpoint": body.endpoint,
            "previous_certificate_source": previous_source,
            "sha256_fingerprint": validated.sha256_fingerprint,
            "not_valid_after": validated.not_valid_after.isoformat(),
        },
        outcome="succeeded",
    )
    await database_session.commit()
    detected_warning = await uncovered_detected_address_warning(
        database_session, validated.subject_alternative_names
    )
    return PublicCertificateChangeResponse(
        public_certificate=await public_certificate_view(database_session, body.endpoint, now),
        message=(
            f"Your certificate is in use for {SURFACE_NAMES[body.endpoint]} within 30 "
            f"seconds, valid until {validated.not_valid_after.date().isoformat()}."
            + _uncovered_warning(validated.uncovered_machine_addresses)
            + (f" {detected_warning}" if detected_warning is not None else "")
            + _inference_nodes_must_trust(body.endpoint)
        ),
    )


class SetCertificateSourceRequest(BaseModel):
    model_config = _STRICT_REQUEST

    endpoint: Surface = Field(
        description=(
            "The surface: edge-control-plane (the admin UI, the control plane's API, MCP) "
            "or edge-inference-api (the inference API)."
        )
    )
    certificate_source: CertificateSource = Field(
        description=(
            "issued (Built-in), uploaded (the newest valid uploaded certificate), or "
            "provisioned (Installer files, read again now)."
        )
    )
    password: str | None = Field(default=None, max_length=1024, description=_PASSWORD_DESCRIPTION)


@certificates_router.post("/set-source", **admin_ui(audited("certificate.set-source")))
async def set_certificate_source(
    body: SetCertificateSourceRequest,
    request: Request,
    user: Annotated[User, Depends(require_permission(Permission.CERTIFICATES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> PublicCertificateChangeResponse:
    """Choose a surface's certificate source. Leaving Installer files means renewals the
    provisioner writes to this machine are ignored until Installer files is chosen
    again; choosing it imports the installer's current files at once, validated like
    an upload, for both surfaces (one certificate covers both). A browser session
    confirms with the administrator's password; a provisioner uses an administrator's
    control plane API key, which is its credential, as for an upload."""
    if user.authentication_method is AuthenticationMethod.SESSION:
        await confirm_own_identity(
            request, database_session, user, body.password, "Changing the certificate source"
        )
    now = datetime.now(UTC)
    previous_source = await certificate_source(database_session, body.endpoint)
    surface = SURFACE_NAMES[body.endpoint]
    if body.certificate_source == "issued":
        await take_public_certificate_out_of_service(database_session, body.endpoint, now)
        message = (
            f"The certificate from this control plane's root is in use for {surface} "
            "within 30 seconds."
        )
    elif body.certificate_source == "uploaded":
        uploaded = await database_session.scalar(
            select(IssuedCertificateRow)
            .where(
                IssuedCertificateRow.endpoint == body.endpoint,
                IssuedCertificateRow.source == "uploaded",
                IssuedCertificateRow.not_valid_after > now,
            )
            .order_by(IssuedCertificateRow.issued_at.desc())
            .limit(1)
        )
        if uploaded is None:
            raise HTTPException(
                status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
                detail=(
                    f"No valid uploaded certificate is stored for {surface}. Upload one "
                    "under Configuration → Security → Certificates."
                ),
            )
        if uploaded.revoked_at is not None:
            await take_public_certificate_out_of_service(database_session, body.endpoint, now)
            uploaded.revoked_at = None
            await database_session.flush()
        message = (
            f"Your uploaded certificate is in use for {surface} within 30 seconds, valid "
            f"until {_as_utc(uploaded.not_valid_after).date().isoformat()}."
        )
    else:
        message = await _hand_back_to_installer(database_session, now)
    if body.certificate_source != "issued":
        message += _inference_nodes_must_trust(body.endpoint)
    await record_audit(
        database_session,
        action="certificate.set-source",
        trigger=_trigger("/api/certificates/set-source"),
        actor=_actor(user),
        targets=[AuditTarget(kind="certificate-source", id=body.endpoint)],
        parameters={
            "endpoint": body.endpoint,
            "previous_certificate_source": previous_source,
            "certificate_source": body.certificate_source,
        },
        outcome="succeeded",
    )
    await database_session.commit()
    return PublicCertificateChangeResponse(
        public_certificate=await public_certificate_view(database_session, body.endpoint, now),
        message=message,
    )


async def _hand_back_to_installer(database_session: AsyncSession, now: datetime) -> str:
    """Use the installer's current files for both surfaces again, read and validated
    now: the control-plane backend instance mounts the same directory read-only."""
    directory = settings.provisioned_certificate_directory
    if directory is None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                "This control plane was installed without a certificate. Set "
                "TLS_CERTIFICATE_FILE and TLS_PRIVATE_KEY_FILE in "
                "/etc/onprem-ai/control-plane/config.env and run sudo onprem-ai-ctl "
                "install to provide one. If that file does not exist yet, write into it "
                "every setting in effect that you want to keep: sudo onprem-ai-ctl doctor "
                "names the files that hold them."
            ),
        )
    result = await import_provisioned_certificate(
        database_session, Path(directory), await machine_addresses(), now, use_now=True
    )
    if result.outcome in ("none", "refused"):
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=result.message
        )
    if result.outcome == "unchanged":
        return "The installer's certificate is already in use."
    return result.message


# -- additional certificate names ---------------------------------------------------

#: The most additional names an administrator may add: every one is on three
#: certificates, and a list longer than this is a configuration mistake.
MAXIMUM_ADDITIONAL_CERTIFICATE_NAMES = 32


class SetAdditionalCertificateNamesRequest(BaseModel):
    model_config = _STRICT_REQUEST

    additional_certificate_names: list[Annotated[str, Field(max_length=253)]] = Field(
        max_length=256,
        description=(
            "The complete list: DNS names (example: cp.example.com) and IP addresses, "
            f"at most {MAXIMUM_ADDITIONAL_CERTIFICATE_NAMES} after duplicates are "
            "removed; an empty list removes them all."
        ),
    )


class AdditionalCertificateNamesResponse(BaseModel):
    model_config = _STRICT

    additional_certificate_names: list[str]
    message: str = Field(description="What changed, and when it takes effect.")


def normalize_additional_certificate_names(values: list[str]) -> list[str]:
    """The names as stored: trimmed, DNS names lowercase without a trailing dot, IP
    addresses in their compressed form, duplicates removed in order. A refusal is a
    ``ValueError`` naming each entry that is not a hostname or an IP address and how to
    write it."""
    names: list[str] = []
    refused: list[str] = []
    for value in values:
        name = value.strip()
        if not name:
            continue
        try:
            name = ipaddress.ip_address(name.strip("[]")).compressed
        except ValueError:
            name = name.lower().removesuffix(".")
            if not is_hostname_or_ip_address(name):
                refused.append(value)
                continue
        if name in ("localhost", "127.0.0.1", "::1") or name.endswith(".invalid"):
            refused.append(value)
            continue
        if name not in names:
            names.append(name)
    if refused:
        raise ValueError(
            "Not a DNS name or an IP address: "
            + ", ".join(repr(entry) for entry in refused)
            + ". Give each name without a scheme, port, path or wildcard (for example "
            "cp.example.com or 192.0.2.10). localhost, 127.0.0.1 and names under .invalid "
            "are on the certificates already."
        )
    if len(names) > MAXIMUM_ADDITIONAL_CERTIFICATE_NAMES:
        raise ValueError(
            f"{len(names)} names were given; at most {MAXIMUM_ADDITIONAL_CERTIFICATE_NAMES} "
            "may be added. Remove the ones no browser or client uses."
        )
    return names


@certificates_router.post(
    "/set-additional-names", **admin_ui(audited("certificate.set-additional-names"))
)
async def set_additional_certificate_names(
    body: SetAdditionalCertificateNamesRequest,
    request: Request,
    user: Annotated[User, Depends(require_permission(Permission.CERTIFICATES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> AdditionalCertificateNamesResponse:
    """Set the DNS names and IP addresses added to the certificates this control plane
    issues itself: the control plane port and the inference API (Built-in), and the
    connections of inference nodes. Each machine's own addresses and the control-plane
    address for inference nodes are on them already; add a DNS name or a virtual IP
    clients use. The certificates are reissued within 30 seconds, for browsers, API
    clients and inference nodes alike. An uploaded or provisioned certificate is not
    changed: it must name them itself."""
    try:
        names = normalize_additional_certificate_names(body.additional_certificate_names)
    except ValueError as refusal:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=str(refusal)
        ) from refusal
    control_plane_settings = await database_session.get(ControlPlaneSettingsRow, 1)
    if control_plane_settings is None:
        control_plane_settings = ControlPlaneSettingsRow(
            singleton_key=1, timezone="UTC"
        )
        database_session.add(control_plane_settings)
    previous = list(control_plane_settings.additional_certificate_names or [])
    control_plane_settings.additional_certificate_names = names
    await database_session.flush()
    # The edge's certificates follow at the certificate writer's next pass.
    await record_audit(
        database_session,
        action="certificate.set-additional-names",
        trigger=_trigger("/api/certificates/set-additional-names"),
        actor=_actor(user),
        parameters={
            "previous_additional_certificate_names": previous,
            "additional_certificate_names": names,
        },
        outcome="succeeded",
    )
    await database_session.commit()
    uploaded_note = (
        " An uploaded or installer certificate in use must name them itself."
        if any(
            [
                await public_certificate_in_use(database_session, endpoint)
                for endpoint in PUBLIC_CERTIFICATE_ENDPOINTS
            ]
        )
        else ""
    )
    return AdditionalCertificateNamesResponse(
        additional_certificate_names=names,
        message=(
            (
                f"The certificates name {', '.join(names)} within 30 seconds."
                if names
                else "No additional names: the certificates name this machine's addresses "
                "and the control-plane address for inference nodes."
            )
            + uploaded_note
        ),
    )


class SetMinimumTlsVersionRequest(BaseModel):
    model_config = _STRICT_REQUEST

    port: EdgePort = Field(
        description=(
            "inference_port (the inference API and inference nodes, 443 by default) or "
            "control_plane_port (the user interface and the control plane's API, 3443 by "
            "default)."
        )
    )
    minimum_tls_version: MinimumTlsVersion | None = Field(
        description=(
            "1.2 (TLS 1.2 and 1.3; the default) or 1.3 (TLS 1.3 only); null returns to "
            "the default. Inference nodes speak TLS 1.3 whatever this says."
        )
    )


class MinimumTlsVersionResponse(BaseModel):
    model_config = _STRICT

    minimum_tls_versions: list[PortMinimumTlsVersion]
    message: str = Field(description="What changed, and when it takes effect.")


_PORT_LABEL: dict[EdgePort, str] = {
    "inference_port": "the inference port",
    "control_plane_port": "the control plane port",
}


@certificates_router.post(
    "/set-minimum-tls-version", **admin_ui(audited("certificate.set-minimum-tls-version"))
)
async def set_minimum_tls_version(
    body: SetMinimumTlsVersionRequest,
    user: Annotated[User, Depends(require_permission(Permission.CERTIFICATES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> MinimumTlsVersionResponse:
    """Set the lowest TLS version one of the edge's ports accepts. TLS 1.2 (the default)
    lets reverse proxies and clients that cannot speak TLS 1.3 connect; every client that
    can still uses TLS 1.3. TLS 1.3 only refuses the others. Takes effect within 30
    seconds, without a restart. Refused when the deployment sets the port's value."""
    control_plane_settings = await database_session.get(ControlPlaneSettingsRow, 1)
    current = effective_minimum_tls_version(control_plane_settings, body.port)
    if current.source == "deployment":
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The lowest TLS version on {_PORT_LABEL[body.port]} is set by the "
                f"deployment ({current.deployment_variable}={current.minimum_tls_version}), "
                "so it cannot be changed here. Change that line in "
                "/etc/onprem-ai/control-plane/config.env on the control plane's machine, "
                "then run sudo onprem-ai-ctl config apply."
            ),
        )
    if control_plane_settings is None:
        control_plane_settings = ControlPlaneSettingsRow(
            singleton_key=1, timezone="UTC"
        )
        database_session.add(control_plane_settings)
    previous = current.stored_minimum_tls_version
    if body.port == "inference_port":
        control_plane_settings.inference_port_minimum_tls_version = body.minimum_tls_version
    else:
        control_plane_settings.control_plane_port_minimum_tls_version = body.minimum_tls_version
    await database_session.flush()
    # The edge follows at the certificate writer's next pass.
    await record_audit(
        database_session,
        action="certificate.set-minimum-tls-version",
        trigger=_trigger("/api/certificates/set-minimum-tls-version"),
        actor=_actor(user),
        parameters={
            "port": body.port,
            "previous_minimum_tls_version": previous,
            "minimum_tls_version": body.minimum_tls_version,
        },
        outcome="succeeded",
    )
    await database_session.commit()
    effective = effective_minimum_tls_version(control_plane_settings, body.port)
    accepted = (
        "TLS 1.3 only: clients that cannot speak TLS 1.3 are refused"
        if effective.minimum_tls_version == "1.3"
        else "TLS 1.2 and 1.3: clients that can speak TLS 1.3 still use it"
    )
    return MinimumTlsVersionResponse(
        minimum_tls_versions=await read_minimum_tls_versions(database_session),
        message=(
            f"{_PORT_LABEL[body.port][0].upper()}{_PORT_LABEL[body.port][1:]} accepts "
            f"{accepted}, within 30 seconds."
        ),
    )

