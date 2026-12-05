"""The release server client and the inference nodes' software update routes.

The release server decides every update (docs/proposals/update-api.md): the client asks
its update API which release each machine of this installation takes next, and reads
one release manifest (``platform/releases/v<version>/manifest.json``) to validate an
offered pin -- the manifest's bytes must hash to the offered digest and name the
offered version, or the request is refused with the operator-facing reason. This
platform holds no update rule; it acts on the answer. One reusable asynchronous HTTP
connection pool, per the transport rules.
"""

import hashlib
import json
from typing import Any
import logging
import uuid
from datetime import UTC, datetime

import httpx
from fastapi import APIRouter, Depends, HTTPException, Query, Request, status
from pydantic import BaseModel, ConfigDict, Field, TypeAdapter
from sqlalchemy import select, update
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission, User
from control_plane.permissions import Permission
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.outbound_http import (
    AsyncHttpClient,
    certificate_failure_layout,
    external_http_client,
)
from control_plane.software_updates.domain import software_update_unavailable_reason
from control_plane.software_updates.request_outcomes import (
    RequestOutcomeName,
    open_software_update_request,
    request_notices,
)
from control_plane.software_updates.release_version import ReleaseVersion
from control_plane.software_updates.update_api import (
    GetNextUpdateAnswer,
    GetNextUpdateRequest,
    STABLE_CHANNEL,
    UpdateReason,
    ask_get_next_update,
    build_get_next_update_request,
    latest_next_update_answer,
)
from control_plane.build_version import installed_build_version
from control_plane.error_reports.domain import REFUSAL_CODE_HEADER
from control_plane.redaction import redact_text
from control_plane.stored_moments import as_utc
from control_plane.smoke_test_failures import operator_message
from control_plane.models import (
    ControlPlaneSettingsRow,
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    InferenceNodeRow,
    InferenceNodeSoftwareUpdateRequestRow,
    UserRow,
)
from control_plane.admin_ui import admin_ui
logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/inference-nodes", tags=["inference nodes"])


class DistributionServiceClient:
    """Read the release records from the distribution service.

    The distribution service is a destination outside the machine, so the caller
    builds the client with ``build_distribution_service_client`` below, whose pool
    comes from ``external_http_client`` (control_plane.outbound_http): TLS is verified
    with the system trust store plus every certificate authority in
    trusted-certificate-authorities/, and the operator's proxy is taken from the
    environment. The client this holds is closed by ``aclose``.
    """

    def __init__(
        self,
        http_client: AsyncHttpClient,
        *,
        base_url: str | None = None,
    ) -> None:
        self._http_client = http_client
        self._base_url = (base_url or settings.distribution_base_url).rstrip("/")

    async def aclose(self) -> None:
        await self._http_client.aclose()

    async def get_next_update(self, request: GetNextUpdateRequest) -> GetNextUpdateAnswer:
        """The release server's answer for this installation: each machine's next
        release (docs/proposals/update-api.md). Every failure raises HTTP 502 with
        the complete reason."""
        return await ask_get_next_update(
            self._http_client, self._base_url, request, _unreachable_detail
        )

    def _release_manifest_url(self, version: str) -> str:
        """One release manifest's address on the direct route: the key
        carries its own platform/ segment, exactly as the node's updater
        requests it -- one construction point, never a joined string at a
        call site."""
        return f"{self._base_url}/v1/downloads/platform/releases/v{version}/manifest.json"

    async def fetch_release_manifest(self, version: str) -> bytes:
        """One release manifest's raw bytes; 404 raises the operator refusal."""
        try:
            response = await self._http_client.get(
                self._release_manifest_url(version)
            )
        except httpx.RequestError as request_error:
            raise HTTPException(
                status_code=status.HTTP_502_BAD_GATEWAY,
                detail=_unreachable_detail(
                    "Could not reach the distribution service to verify the "
                    f"software update {version}",
                    ". Check the connection from the control plane to the license "
                    "server and try again.",
                    request_error,
                ),
            ) from request_error
        if response.status_code == 404:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail=(
                    f"Release {version} is not published on the distribution "
                    "service, so it cannot be pinned to an inference node. Pick "
                    "an available release and try again."
                ),
            )
        if response.status_code != 200:
            raise HTTPException(
                status_code=status.HTTP_502_BAD_GATEWAY,
                detail=(
                    "The distribution service answered "
                    f"HTTP {response.status_code} when the control plane "
                    f"verified the software update {version}; try again in a "
                    "moment and contact support if it keeps failing."
                ),
            )
        return response.content


def _bounded_response_detail(response: httpx.Response) -> str:
    """The service's own words for a refusal, bounded and redacted, or a statement
    that it gave none."""
    text = redact_text(response.text.strip())[:500]
    return f"the service said: {text}" if text else "the service gave no detail"


def _unreachable_detail(what: str, tail: str, request_error: Exception) -> str:
    """The detail of a connection failure to the distribution service, with the
    layout of a certificate this control plane does not trust (issue #350,
    decision C7).

    ``what`` is the failure's first line without its period; ``tail`` is what
    follows the original error text in the reason, starting with its period. A
    connection refused for any other reason keeps the reason the caller states:
    ``what``, the original error, and ``tail`` composed exactly as before. A
    certificate failure renders the operator layout instead: the certificate
    failure's Cause lines and Fix steps under ``what``, the original error text
    kept as the last Cause line, and ``tail`` -- the retry advice a certificate
    failure's exact steps replace -- dropped from it."""
    certificate_failure = certificate_failure_layout(
        request_error, "The distribution service"
    )
    if certificate_failure is None:
        return f"{what} ({type(request_error).__name__}): {request_error}{tail}"
    return operator_message(
        f"{what}.",
        [
            certificate_failure.what,
            *certificate_failure.cause,
            f"({type(request_error).__name__}): {request_error}",
        ],
        certificate_failure.fix,
    )


async def build_distribution_service_client() -> DistributionServiceClient:
    """The process's distribution service client, on the pool ``external_http_client``
    (control_plane.outbound_http) builds for a destination outside the machine: TLS
    verified with the system trust store plus every certificate authority in
    trusted-certificate-authorities/, the operator's proxy taken from the environment.

    The distribution service answers its download routes with a redirect to the
    storage backend (curl's -L world); httpx does not follow redirects by default,
    so the client must say so or every request reads as HTTP 307.
    """
    return DistributionServiceClient(
        await external_http_client(timeout=15.0, follow_redirects=True)
    )


# The fallback for app instances mounted without the lifespan (the test
# harnesses): one client per process, reused -- a per-request construction
# would leak an unclosed connection pool on every call. The real client is
# the lifespan's, on app.state, closed on shutdown.
_FALLBACK_DISTRIBUTION_SERVICE_CLIENT: DistributionServiceClient | None = None


async def _distribution_service_client(request: Request) -> DistributionServiceClient:
    client = getattr(request.app.state, "distribution_service_client", None)
    if client is not None:
        return client
    global _FALLBACK_DISTRIBUTION_SERVICE_CLIENT
    if _FALLBACK_DISTRIBUTION_SERVICE_CLIENT is None:
        _FALLBACK_DISTRIBUTION_SERVICE_CLIENT = await build_distribution_service_client()
    return _FALLBACK_DISTRIBUTION_SERVICE_CLIENT


def _release_record(payload_bytes: bytes) -> dict[str, Any]:
    """One distribution-service JSON record, checked for the object shape
    every reader assumes.

    A null, a list, or a bare string from the service is the same unreadable-
    record refusal as a broken encoding: ValueError flows into the readers'
    existing honest 502s, never an AttributeError escaping as a raw 500.
    """
    record = json.loads(payload_bytes)
    if not isinstance(record, dict):
        raise ValueError(f"the record is {type(record).__name__}, not a JSON object")
    return record


class SoftwareUpdateOffer(BaseModel):
    """The release the panel offers one inference node, as the distribution service
    publishes it."""

    version: str = Field(
        description=(
            "The release to install on this inference node now: its control plane's own "
            "release, as the release server answers for it. Pin it with "
            "POST /api/v1/inference-nodes/request-software-update."
        )
    )
    manifest_sha256: str
    # The channel's release candidate suffix (rc), empty for stable.
    suffix: str = ""
    newest_version: str | None = Field(
        default=None,
        description=(
            "The newest release published on the update channel, as the release server "
            "names it; information only. Null when the release server could not be asked."
        ),
    )
    update_method: str | None = Field(
        default=None,
        description=(
            "How the node reaches version: in-place (its inference services keep running), "
            "in-place-with-maintenance (they stop for the update; request it with "
            "accept_maintenance) or reinstall (uninstall the node and install it again)."
        ),
    )
    reinstall_reason: str | None = Field(
        default=None,
        description=(
            "Why the node is reinstalled instead of updated, with the next step; null "
            "unless update_method is reinstall. A request for such a node is refused."
        ),
    )
    maintenance_for_update_reason: str | None = Field(
        default=None,
        description=(
            "Why installing version puts the node into maintenance: its models stop for the "
            "update. Request it with accept_maintenance set to true. Null when the update "
            "keeps the models running."
        ),
    )


class SoftwareUpdateAttemptPhase(BaseModel):
    """One phase of one attempt, as the node reported it."""

    phase: str
    message: str
    occurred_at: datetime


class SoftwareUpdateAttempt(BaseModel):
    """One update attempt: the request row (who asked, for which release, from which),
    the phases the node reported for it, and how it ended, exactly as the request row
    stores it. Never a second copy of any fact.
    """

    inference_node_id: uuid.UUID
    version: str
    from_version: str | None = Field(
        description=(
            "The release the inference node ran when the request was made; null for a "
            "request made before the control plane recorded it."
        )
    )
    requested_by: str | None
    requested_at: datetime
    phases: list[SoftwareUpdateAttemptPhase]
    in_flight: bool = Field(
        description=(
            "True while an update is running by the node's notices: none of the "
            "attempt's phases is healthy, failed or rolled-back yet. It does not depend "
            "on the stored outcome."
        )
    )
    outcome: RequestOutcomeName | None = Field(
        description=(
            "How the attempt ended: healthy, failed, rolled-back, or replaced (a later "
            "request for the node replaced it before it ended), as the control plane "
            "stored it. A request made before outcomes were stored has none stored: its "
            "outcome is then the last healthy, failed or rolled-back phase the node "
            "reported for it, read from the phases and never stored. Null when there is "
            "neither."
        )
    )
    status: str = Field(
        description=(
            "The attempt's status in operator words, as the Updates page words it: the "
            "outcome's label, or else the newest phase's label, or 'Requested' before the "
            "node reported a phase."
        )
    )
    outcome_message: str | None = Field(
        description=(
            "The reason a failed, rolled-back or replaced attempt ended, in the node's "
            "words or the control plane's operator message, as stored; null for a healthy "
            "attempt, an attempt without a stored outcome, and a request made before "
            "outcomes were stored."
        )
    )
    finished_at: datetime | None = Field(
        description="When the attempt ended; null while in_flight is true or when never decided."
    )
    error_report_id: str | None = Field(
        description=(
            "The error report written for a failure of this attempt, to open under Error "
            "Reports or send to support; null when none was written."
        )
    )


#: Validates an outcome into the closed vocabulary where it becomes the response.
_OUTCOME_ADAPTER: TypeAdapter[RequestOutcomeName | None] = TypeAdapter(RequestOutcomeName | None)

#: The update phases and outcomes in operator words; the Updates page's status column
#: and the update history's status share them, for both planes.
UPDATE_PHASE_LABELS = {
    "queued": "Waiting to start",
    "downloading": "Downloading",
    "verifying": "Verifying",
    "installing": "Installing",
    "migrating": "Updating the database",
    "switching": "Restarting",
    "healthy": "Updated",
    "rolled-back": "Rolled back",
    "failed": "Update failed",
    "replaced": "Replaced by a later request",
}

# The attempt's terminal phases, in the contract's stable vocabulary: the
# last one of these in an attempt's window is the attempt's outcome.
TERMINAL_SOFTWARE_UPDATE_PHASES = frozenset({"healthy", "failed", "rolled-back"})


def outcome_from_notices(phases: list[str]) -> RequestOutcomeName | None:
    """The outcome an attempt's own notices state: the last terminal phase among
    ``phases`` (oldest first), or None while none came. Read for a request that has no
    stored outcome (one made before outcomes were stored); never written back."""
    outcome: str | None = None
    for phase in phases:
        if phase in TERMINAL_SOFTWARE_UPDATE_PHASES:
            outcome = phase
    return _OUTCOME_ADAPTER.validate_python(outcome)


class SoftwareUpdateAttemptListResponse(BaseModel):
    attempts: list[SoftwareUpdateAttempt]


#: The next step every reinstall names, in the words of the UI that holds it.
REINSTALL_NEXT_STEP = "Run the install command from Servers, Add Inference Node on that machine"

#: The refusal code (REFUSAL_CODE_HEADER) of an update that needs the operator's
#: consent to the node's maintenance.
MAINTENANCE_CONSENT_REQUIRED = "maintenance-consent-required"
#: The outcome message of a request that a later request for the same inference node
#: replaced before it ended.
REPLACED_BY_A_LATER_REQUEST_MESSAGE = "A later update request for this inference node replaced this one."


class SoftwareUpdateRequest(BaseModel):
    """An operator's software update request: an exact release pin.

    The version is parsed through the release vocabulary at this boundary —
    both shapes accepted, anything else refused with the vocabulary — and
    carried as the type from here on.
    """

    inference_node_id: uuid.UUID = Field(
        description=(
            "The inference node whose software is updated, as a UUID string; the inference "
            "node ids come from GET /api/v1/inference-nodes/list."
        )
    )
    version: ReleaseVersion
    manifest_sha256: str = Field(
        min_length=64,
        max_length=64,
        description=(
            "The SHA-256 digest of the offered release's manifest, 64 hexadecimal "
            "characters, exactly as GET /api/v1/inference-nodes/software-updates/available "
            "answers it (manifest_sha256). The request is refused when the release's "
            "manifest does not hash to it."
        ),
    )
    accept_maintenance: bool = Field(
        default=False,
        description=(
            "Consent to the inference node's maintenance during this update. Some releases "
            "change files the node's running models, jobs and downloads hold open: the node "
            "then enters maintenance first (its models stop, for up to 3 minutes plus the "
            "update), and starts them again after it. Without this consent such an update is "
            "refused with 409 and the code maintenance-consent-required, and nothing is "
            "changed. It covers whatever runs on the node when the update starts. On an "
            "update that needs no maintenance it changes nothing. The Updates list says per "
            "node whether an update needs it (maintenance_for_update_reason)."
        ),
    )


async def ask_next_update(
    distribution_service_client: DistributionServiceClient,
    database_session: AsyncSession,
) -> GetNextUpdateAnswer:
    """The release server's answer for this installation, built from its records and
    remembered for the Servers page. Every failure raises HTTP 502 with the reason."""
    answer = await distribution_service_client.get_next_update(
        await build_get_next_update_request(database_session)
    )
    latest_next_update_answer.remember(answer)
    return answer


def _channel_suffix(channel: str) -> str:
    """The release candidate suffix of a channel; empty for stable."""
    return "" if channel == STABLE_CHANNEL else channel


class ControlPlaneOffer(BaseModel):
    """The control plane's next release as the release server names it."""

    model_config = ConfigDict(frozen=True)

    version: ReleaseVersion
    manifest_bytes: bytes
    suffix: str
    #: Why the release server names this release and not the newest one; None when it
    #: gives no reason.
    reason: UpdateReason | None


async def resolve_control_plane_offer(
    distribution_service_client: DistributionServiceClient,
    database_session: AsyncSession,
) -> ControlPlaneOffer:
    """The release the control plane takes next, with its manifest bytes: the release
    server's ``next_release`` for the control plane. Raises 404 with the release
    server's reason when it names none (up to date, or an inference node too far
    behind), and 502 when it cannot be asked. The manifest is read and its release
    field checked here, so a caller hashes exactly the bytes it will pin."""
    from control_plane.software_updates.update_api import channel_of

    answer = await ask_next_update(distribution_service_client, database_session)
    entry = answer.control_plane()
    if entry is None or entry.next_release is None:
        detail = (
            entry.reason.message
            if entry is not None and entry.reason is not None
            else "Up to date"
        )
        raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail=detail)
    try:
        version = ReleaseVersion(exact=entry.next_release)
    except ValueError as parse_error:
        raise HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY,
            detail=(
                "The release server named a next release the control plane cannot read.\n"
                f"Cause: {entry.next_release!r} is not a release version ({parse_error}).\n"
                "Fix: Contact support with this message."
            ),
        ) from parse_error
    manifest_bytes = await _checked_manifest(distribution_service_client, version)
    return ControlPlaneOffer(
        version=version,
        manifest_bytes=manifest_bytes,
        suffix=_channel_suffix(await channel_of(database_session)),
        reason=entry.reason,
    )


async def _checked_manifest(
    distribution_service_client: DistributionServiceClient, version: ReleaseVersion
) -> bytes:
    """One release's manifest bytes, checked to name that release."""
    manifest_bytes = await distribution_service_client.fetch_release_manifest(version.exact)
    try:
        manifest = _release_record(manifest_bytes)
        if manifest.get("release") != version.exact:
            raise ValueError(f"the manifest publishes release {manifest.get('release')!r}")
    except (ValueError, TypeError) as parse_error:
        raise HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY,
            detail=(
                f"The release manifest for {version.exact} on the release server is not "
                "readable by the control plane "
                f"({type(parse_error).__name__}: {parse_error}); contact "
                "support with this message."
            ),
        ) from parse_error
    return manifest_bytes


class InferenceNodeOffer(BaseModel):
    """What the release server says for one inference node: the release it takes next
    (always the control plane's own) and how."""

    model_config = ConfigDict(frozen=True)

    #: None when the node already runs its control plane's release.
    version: ReleaseVersion | None
    update_method: str | None
    #: The release server's reason in operator words; None when it gives none.
    reason: str | None
    #: The newest release on the channel; None when the release server could not be
    #: asked.
    newest_version: str | None


def inference_node_offer_from(
    answer: GetNextUpdateAnswer | str,
    inference_node_id: uuid.UUID | str,
    display_name: str,
) -> InferenceNodeOffer:
    """The offer for one inference node from the release server's answer, or from the
    reason it could not be asked (a string). Its target is always the control plane's
    own release. When the release server could not be asked, or its answer does not
    name the node, no update is offered, with the reason: the platform decides no
    update by itself."""
    from control_plane.software_updates.compatibility import release_of_build

    target = release_of_build(installed_build_version())
    if target is None:
        return InferenceNodeOffer(
            version=None,
            update_method=None,
            reason=(
                f"This control plane runs {installed_build_version()}, a development build, "
                "so it has no published release an inference node could update to."
            ),
            newest_version=None,
        )
    if isinstance(answer, str):
        return InferenceNodeOffer(
            version=None, update_method=None, reason=answer, newest_version=None
        )
    entry = answer.inference_node(str(inference_node_id))
    if entry is None:
        return InferenceNodeOffer(
            version=None,
            update_method=None,
            reason=(
                f"The release server's answer does not name inference node {display_name}, "
                "so no update is offered to it. Open the Updates page again in a moment."
            ),
            newest_version=answer.newest_release,
        )
    reason = entry.reason.message if entry.reason is not None else None
    if entry.next_release is None:
        return InferenceNodeOffer(
            version=None, update_method=None, reason=reason, newest_version=answer.newest_release
        )
    return InferenceNodeOffer(
        version=target,
        update_method=entry.known_update_method,
        reason=reason,
        newest_version=answer.newest_release,
    )


async def ask_next_update_or_reason(
    distribution_service_client: DistributionServiceClient,
    database_session: AsyncSession,
) -> GetNextUpdateAnswer | str:
    """The release server's answer, or the complete reason it could not be asked."""
    try:
        return await ask_next_update(distribution_service_client, database_session)
    except HTTPException as refusal:
        return str(refusal.detail)


async def inference_node_offer(
    distribution_service_client: DistributionServiceClient,
    database_session: AsyncSession,
    inference_node: InferenceNodeRow,
) -> InferenceNodeOffer:
    """The release server's answer for one inference node (``inference_node_offer_from``)."""
    return inference_node_offer_from(
        await ask_next_update_or_reason(distribution_service_client, database_session),
        inference_node.inference_node_id,
        inference_node.display_name,
    )


async def verified_release_manifest(
    distribution_service_client: DistributionServiceClient,
    version: ReleaseVersion,
    offered_manifest_sha256: str,
    consequence: str,
) -> dict[str, Any]:
    """The release's manifest, after checking it hashes to the offered digest
    and names the offered release. ``consequence`` is what the refusal tells
    the operator did not happen ("nothing was pinned")."""
    manifest_bytes = await distribution_service_client.fetch_release_manifest(version.exact)
    actual_digest = hashlib.sha256(manifest_bytes).hexdigest()
    if actual_digest != offered_manifest_sha256.lower():
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The digest offered for release {version.exact} does "
                "not match the release's manifest on the distribution service "
                f"(offered {offered_manifest_sha256}, the service "
                f"serves {actual_digest}), so {consequence}. Offer the "
                "release exactly as the panel presents it and try again; if "
                "the panel's offer keeps failing, contact support with this "
                "message."
            ),
        )
    try:
        manifest = _release_record(manifest_bytes)
        # The manifest's release field is the exact release identity under
        # that key -- the ticket, never the clean-number flight code.
        if manifest.get("release") != version.exact:
            raise ValueError(
                f"the manifest publishes release {manifest.get('release')!r}"
            )
    except (ValueError, TypeError) as parse_error:
        raise HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY,
            detail=(
                f"The release manifest for {version.exact} on the "
                "distribution service is not readable by the control plane "
                f"({type(parse_error).__name__}: {parse_error}); contact "
                "support with this message."
            ),
        ) from parse_error
    return manifest


@router.get("/software-updates/available", **admin_ui())
async def read_available_software_update(
    inference_node_id: uuid.UUID | None = Query(
        default=None,
        description=(
            "The inference node the release is offered to, as a UUID; the inference node "
            "ids come from GET /api/v1/inference-nodes/list. Without it, the newest release "
            "on the update channel, as offered to a node that needs no update step."
        ),
    ),
    _authenticated_user: User = Depends(require_permission(Permission.SOFTWARE_UPDATES_READ)),
    distribution_service_client: DistributionServiceClient = Depends(
        _distribution_service_client
    ),
    database_session: AsyncSession = Depends(get_session),
) -> SoftwareUpdateOffer:
    """The release to install on one inference node now: its control plane's own
    release, as the release server answers for it (docs/proposals/update-api.md), with
    why the update puts the node into maintenance (maintenance_for_update_reason) or
    needs a reinstall. Without ``inference_node_id``, the control plane's release with
    no node's reason (a request for it names the node and is checked then)."""
    from control_plane.software_updates.compatibility import release_of_build
    from control_plane.software_updates.update_api import channel_of

    suffix = _channel_suffix(await channel_of(database_session))
    if inference_node_id is None:
        target = release_of_build(installed_build_version())
        if target is None:
            raise HTTPException(
                status_code=status.HTTP_409_CONFLICT,
                detail=(
                    f"This control plane runs {installed_build_version()}, a development "
                    "build, so it has no published release an inference node could update to."
                ),
            )
        manifest_bytes = await _checked_manifest(distribution_service_client, target)
        return SoftwareUpdateOffer(
            version=target.exact,
            manifest_sha256=hashlib.sha256(manifest_bytes).hexdigest(),
            suffix=suffix,
            newest_version=None,
            update_method="in-place",
            maintenance_for_update_reason=None,
            reinstall_reason=None,
        )
    inference_node = await database_session.get(InferenceNodeRow, inference_node_id)
    if inference_node is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Inference node {inference_node_id} was not found.",
        )
    offer = await inference_node_offer(
        distribution_service_client, database_session, inference_node
    )
    if offer.version is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=offer.reason
            or f"Inference node {inference_node.display_name} runs its control plane's release.",
        )
    manifest_bytes = await _checked_manifest(distribution_service_client, offer.version)
    return SoftwareUpdateOffer(
        version=offer.version.exact,
        manifest_sha256=hashlib.sha256(manifest_bytes).hexdigest(),
        suffix=suffix,
        newest_version=offer.newest_version,
        update_method=offer.update_method,
        maintenance_for_update_reason=(
            offer.reason if offer.update_method == "in-place-with-maintenance" else None
        ),
        reinstall_reason=offer.reason if offer.update_method == "reinstall" else None,
    )


async def _close_the_replaced_request(
    database_session: AsyncSession, inference_node_id: uuid.UUID, now: datetime
) -> None:
    """Give the node's open request, if it has one, the outcome ``replaced``: the new
    request takes over its pin. Conditional, so an outcome written meanwhile (the node's
    rollback, the deadline) stays; written in the transaction of the new request.

    No lock: of two requests that arrive together, the one that commits second leaves
    the first one's request row open with no pin naming it. Such a row is not in
    flight, because every reader finds the open request through the pin."""
    open_request = await open_software_update_request(database_session, inference_node_id)
    if open_request is None:
        return
    await database_session.execute(
        update(InferenceNodeSoftwareUpdateRequestRow)
        .where(
            InferenceNodeSoftwareUpdateRequestRow.inference_node_software_update_request_id
            == open_request.inference_node_software_update_request_id,
            InferenceNodeSoftwareUpdateRequestRow.outcome.is_(None),
        )
        .values(
            outcome="replaced",
            outcome_message=REPLACED_BY_A_LATER_REQUEST_MESSAGE,
            finished_at=now,
        )
        .execution_options(synchronize_session=False)
    )


@router.post(
    "/request-software-update",
    **admin_ui(audited("inference-node.request-software-update")),
)
async def request_software_update(
    update_request: SoftwareUpdateRequest,
    request: Request,
    administrator: User = Depends(require_permission(Permission.SOFTWARE_UPDATES_WRITE)),
    database_session: AsyncSession = Depends(get_session),
    distribution_service_client: DistributionServiceClient = Depends(
        _distribution_service_client
    ),
) -> dict[str, str]:
    """Pin an exact lifecycle manager release for one inference node.

    The offered release is validated against the distribution service before
    it is pinned (the manifest's bytes must hash to the offered digest and
    name the offered version), the supported-version range is enforced with
    the operator-facing reason, and the pin lands in PostgreSQL as the node's
    desired release -- the next desired state the node accepts carries it.
    """
    inference_node = await database_session.get(
        InferenceNodeRow, update_request.inference_node_id
    )
    if inference_node is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"Inference node {update_request.inference_node_id} was not "
                "found."
            ),
        )
    unavailable_reason = software_update_unavailable_reason(
        inference_node.installation,
        inference_node.display_name,
        inference_node.software_update_unavailable_reason,
    )
    if unavailable_reason is not None:
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=unavailable_reason)
    if inference_node.administrative_state == "removed":
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference node {update_request.inference_node_id} has been "
                "removed and cannot receive a software update."
            ),
        )
    await verified_release_manifest(
        distribution_service_client,
        update_request.version,
        update_request.manifest_sha256,
        "nothing was pinned",
    )
    # The release server decides (docs/proposals/update-api.md): the pin is its answer
    # for this node, the control plane's own release; a reinstall refuses with its
    # reason, the same verdict the Updates page shows before the click.
    offer = await inference_node_offer(
        distribution_service_client, database_session, inference_node
    )
    if offer.version is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Nothing was changed on {inference_node.display_name}: "
                f"{offer.reason or 'it already runs its control plane release.'}"
            ),
        )
    if offer.version != update_request.version:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Nothing was changed on {inference_node.display_name}: it is offered "
                f"{offer.version.exact}, its control plane's release, not "
                f"{update_request.version.exact}. Open the Updates page again and update "
                "to the release it offers."
            ),
        )
    if offer.update_method == "reinstall":
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Nothing was changed on {inference_node.display_name}: it is reinstalled, "
                "not updated from here. "
                + (offer.reason or f"{REINSTALL_NEXT_STEP} to install {offer.version.exact}.")
            ),
        )
    maintenance_reason = (
        offer.reason or f"The update of {inference_node.display_name} stops its inference services."
        if offer.update_method == "in-place-with-maintenance"
        else None
    )
    if maintenance_reason is not None and not update_request.accept_maintenance:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            # The sentence is the person's; a program reads the code and sends the
            # request again with accept_maintenance (the field's description says so).
            detail=f"Nothing was changed on {inference_node.display_name}. {maintenance_reason}",
            # The stable code a script reads instead of the sentence.
            headers={REFUSAL_CODE_HEADER: MAINTENANCE_CONSENT_REQUIRED},
        )
    enter_maintenance_before_switch = maintenance_reason is not None
    requested_by_user_id = await database_session.scalar(
        select(UserRow.user_id).where(UserRow.username == administrator.username)
    )
    # A new request is accepted at any time; the request it replaces ends ``replaced``.
    await _close_the_replaced_request(
        database_session, update_request.inference_node_id, datetime.now(UTC)
    )
    # The attempt's origin record: who requested which exact pin, when. It is
    # written once here and updated once more, with its outcome; the desired row
    # stays authoritative for the pin in force, this row is the history the
    # update's phases join onto.
    request_row = InferenceNodeSoftwareUpdateRequestRow(
        inference_node_software_update_request_id=uuid.uuid4(),
        inference_node_id=update_request.inference_node_id,
        version=update_request.version.exact,
        manifest_sha256=update_request.manifest_sha256.lower(),
        enter_maintenance_before_switch=enter_maintenance_before_switch,
        requested_by_user_id=requested_by_user_id,
        requested_at=datetime.now(UTC),
        # NULL, not an empty string, when the node reported no version.
        from_version=inference_node.lifecycle_manager_version or None,
    )
    database_session.add(request_row)
    # Written before the pin that names it: the pin's foreign key points at this row, and
    # without a relationship() between the two mappers one flush does not order them.
    await database_session.flush()
    desired_release = await database_session.get(
        DesiredInferenceNodeLifecycleManagerReleaseRow,
        update_request.inference_node_id,
    )
    if desired_release is None:
        desired_release = DesiredInferenceNodeLifecycleManagerReleaseRow(
            inference_node_id=update_request.inference_node_id,
            version=update_request.version.exact,
            manifest_sha256=update_request.manifest_sha256.lower(),
            enter_maintenance_before_switch=enter_maintenance_before_switch,
            requested_at=datetime.now(UTC),
            requested_by_user_id=requested_by_user_id,
            inference_node_software_update_request_id=(
                request_row.inference_node_software_update_request_id
            ),
        )
        database_session.add(desired_release)
    else:
        desired_release.version = update_request.version.exact
        desired_release.manifest_sha256 = update_request.manifest_sha256.lower()
        desired_release.enter_maintenance_before_switch = enter_maintenance_before_switch
        # A new request is the operator asking again, after a rollback too.
        desired_release.rolled_back_at = None
        desired_release.requested_at = datetime.now(UTC)
        desired_release.requested_by_user_id = requested_by_user_id
        desired_release.inference_node_software_update_request_id = (
            request_row.inference_node_software_update_request_id
        )
    await record_audit(
        database_session,
        action="inference-node.request-software-update",
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-nodes/request-software-update",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=UserActor.of(administrator),
        inference_node_id=update_request.inference_node_id,
        targets=[
            AuditTarget(
                kind="inference-node-software-update-request",
                id=str(request_row.inference_node_software_update_request_id),
            )
        ],
        parameters={
            "version": update_request.version.exact,
            "manifest_sha256": update_request.manifest_sha256.lower(),
            "enter_maintenance_before_switch": enter_maintenance_before_switch,
        },
        outcome="succeeded",
    )
    await database_session.commit()
    # The pin advances the desired state exactly as any other desired fact
    # does: the next built revision carries it to the node.
    inference_management_service = getattr(
        request.app.state, "inference_management_service", None
    )
    if inference_management_service is not None:
        await inference_management_service.push_desired_state(
            update_request.inference_node_id
        )
    else:
        logger.warning(
            "No management service is registered on this control-plane "
            "backend instance; the software update pin for inference node %s "
            "is stored and travels with the next built desired state",
            update_request.inference_node_id,
        )
    return {
        "inference_node_id": str(update_request.inference_node_id),
        "version": update_request.version.exact,
        "manifest_sha256": update_request.manifest_sha256.lower(),
        "status": "pinned",
    }


@router.get(
    "/software-updates/history", **admin_ui())
async def read_software_update_history(
    inference_node_id: uuid.UUID = Query(
        description=(
            "The inference node whose software update history is read, as a UUID; the "
            "inference node ids come from GET /api/v1/inference-nodes/list."
        )
    ),
    _administrator: User = Depends(require_permission(Permission.SOFTWARE_UPDATES_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> SoftwareUpdateAttemptListResponse:
    """One inference node's update history, newest request first: who requested each
    pin, from which release, the phases the node reported for it, and how it ended
    (outcome, outcome_message, finished_at, error_report_id, and status in operator
    words).

    The outcome is the stored one; a request made before outcomes were stored shows the
    last terminal phase its notices reported, as this history always did. in_flight
    follows the notices alone: no terminal phase yet.
    """
    requests = (
        await database_session.scalars(
            select(InferenceNodeSoftwareUpdateRequestRow)
            .where(
                InferenceNodeSoftwareUpdateRequestRow.inference_node_id
                == inference_node_id
            )
            .order_by(InferenceNodeSoftwareUpdateRequestRow.requested_at.desc())
        )
    ).all()
    if not requests:
        return SoftwareUpdateAttemptListResponse(attempts=[])
    requester_ids = {
        request.requested_by_user_id for request in requests if request.requested_by_user_id
    }
    requester_names: dict[uuid.UUID, str] = {}
    if requester_ids:
        rows = (
            await database_session.execute(
                select(UserRow.user_id, UserRow.username).where(
                    UserRow.user_id.in_(requester_ids)
                )
            )
        ).tuples().all()
        requester_names = {
            row[0]: row[1] for row in rows
        }

    attempts: list[SoftwareUpdateAttempt] = []
    for index, request in enumerate(requests):
        # The requests are newest-first: the request above this one is the next one.
        # A notice that names no request (a node that does not state the request it
        # reports on) belongs to the attempt it arrived in, so it ends where the next
        # request begins; a notice that names this request belongs to it wherever it
        # arrived.
        next_requested_at = requests[index - 1].requested_at if index > 0 else None
        phases = [
            SoftwareUpdateAttemptPhase(
                phase=notice.phase,
                message=notice.message,
                occurred_at=notice.occurred_at,
            )
            for notice in await request_notices(database_session, request)
            if notice.software_update_request_id is not None
            or next_requested_at is None
            or notice.occurred_at <= (as_utc(next_requested_at) or next_requested_at)
        ]
        noticed_outcome = outcome_from_notices([phase.phase for phase in phases])
        outcome = _OUTCOME_ADAPTER.validate_python(request.outcome) or noticed_outcome
        if outcome is not None:
            attempt_status = UPDATE_PHASE_LABELS.get(outcome, outcome)
        elif phases:
            attempt_status = UPDATE_PHASE_LABELS.get(phases[-1].phase, phases[-1].phase)
        else:
            attempt_status = "Requested"
        attempts.append(
            SoftwareUpdateAttempt(
                inference_node_id=inference_node_id,
                version=request.version,
                from_version=request.from_version,
                requested_by=(
                    requester_names.get(request.requested_by_user_id)
                    if request.requested_by_user_id is not None
                    else None
                ),
                requested_at=request.requested_at,
                phases=phases,
                in_flight=noticed_outcome is None,
                outcome=outcome,
                status=attempt_status,
                outcome_message=request.outcome_message,
                finished_at=request.finished_at,
                error_report_id=request.error_report_id,
            )
        )
    return SoftwareUpdateAttemptListResponse(attempts=attempts)
