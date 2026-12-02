"""The hardware fingerprint: the ladder that recognizes a machine.

A node's identity is a UUID minted on first boot, so a machine whose node
software is removed and reinstalled registers as a brand-new node (issue #48).
The hardware fingerprint answers "is this registration the machine that
registration over there was?": the node reports its machine-identity signals
with the hardware inventory, the control plane stores them per registration,
and the ladder matches a brand-new registration's signals against every other
registration's stored signals.

The ladder is hierarchical and exact, strongest tier first: the TPM endorsement
key, the SMBIOS product UUID, the system, board, and chassis serials, the
machine id, then the set tiers (the GPU UUIDs, the disk serials, the MAC
addresses) on the subset rule -- the live set may have grown since the record
was written, because additions do not change which machine this is, but a
removal does. No score, no threshold: a match at the strongest tier both sides
can answer, and an ambiguity (two candidates matching at the same tier) is
stored and shown, never auto-picked.

The ladder runs once per registration, on the first answer of its identity
signals -- that is the moment a reinstalled machine appears as a new id -- and
the outcome is stored beside the signals with the tier it answered from. A
candidate whose registration is currently connected is not offered: its machine
is demonstrably alive elsewhere, and merging node history onto a live
registration is not the operator's question. The full design record is
``docs/proposals/hardware-fingerprint-reidentification.md``.
"""

import uuid
from datetime import UTC, datetime
from typing import Any, Protocol

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import func, select
from sqlalchemy.ext.asyncio import AsyncSession
from typing import Annotated

from control_plane.audit import AuditTrigger, UserActor
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.inference_node_administrative_state import (
    IDENTITY_ADOPTION_REQUESTED_BY,
    InferenceNodeAdministrativeState,
    transition_inference_node_administrative_state,
)
from control_plane.database import get_session
from control_plane.hardware_inventory import NodeHardwareInventory
from control_plane.inference_node_liveness import connection_status_of_inference_node
from control_plane.schemas import User
from control_plane.stored_moments import as_utc
from control_plane.models import (
    InferenceNodeHardwareIdentityRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
)
from control_plane.admin_ui import admin_ui

from onprem_ai.platform.v1 import inference_management_pb2 as pb

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The single-value tiers, strongest first: the canonical tier name and the
#: signals field it reads. The plain columns on the identity row carry these
#: tiers' normalized match keys.
SINGLE_VALUE_TIERS: tuple[tuple[str, str], ...] = (
    ("tpm-endorsement-key", "tpm_ek_public_key"),
    ("product-uuid", "product_uuid"),
    ("system-serial", "system_serial"),
    ("board-serial", "board_serial"),
    ("chassis-serial", "chassis_serial"),
    ("machine-id", "machine_id"),
)

#: The set tiers, strongest first: the canonical tier name and the signals
#: field it reads. Sets match on the subset rule (the recorded set contained in
#: the live one).
SET_TIERS: tuple[tuple[str, str], ...] = (
    ("gpu-uuid-set", "gpu_uuids"),
    ("disk-serial-set", "disk_serials"),
    ("mac-address-set", "mac_addresses"),
)

#: Every tier in ladder order, strongest first.
TIER_ORDER: tuple[str, ...] = tuple(
    name for name, _field in SINGLE_VALUE_TIERS + SET_TIERS
)

MATCH_STATUS_NO_MATCH = "no_match"
MATCH_STATUS_SINGLE_CANDIDATE = "single_candidate"
MATCH_STATUS_AMBIGUOUS = "ambiguous"


class HardwareIdentitySignals(BaseModel):
    """One registration's machine-identity signals, as the ladder reads them."""

    model_config = _STRICT

    tpm_ek_public_key: str | None
    product_uuid: str | None
    system_serial: str | None
    board_serial: str | None
    chassis_serial: str | None
    machine_id: str | None
    gpu_uuids: tuple[str, ...]
    disk_serials: tuple[str, ...]
    mac_addresses: tuple[str, ...]


class LadderAnswer(BaseModel):
    """The ladder's answer for one reporting registration."""

    model_config = _STRICT

    status: str
    matched_tier: str | None
    candidate_inference_node_ids: list[uuid.UUID]


def normalize_identity_value(value: str) -> str:
    """One single-value tier's match key.

    Lowercased, outer-whitespace-trimmed, and with the reader's dressing
    stripped: Windows reports the SMBIOS UUID braced and uppercase, Linux
    lowercased and bare, and it is one firmware value read two ways -- a machine
    that switched operating systems must match itself.
    """
    return value.strip().lower().replace("{", "").replace("}", "")


def signals_from_inventory(inventory: NodeHardwareInventory) -> HardwareIdentitySignals:
    """The identity signals out of one parsed hardware inventory.

    GPU UUIDs are the compute devices' provider device ids -- the identity the
    provider itself assigns the hardware, already reported today. Every absent
    signal stays absent; nothing is invented here.
    """
    gpu_uuids = tuple(
        sorted(
            {
                device.provider_device_id
                for device in inventory.compute_devices
                if device.provider_device_id is not None
            }
        )
    )
    return HardwareIdentitySignals(
        tpm_ek_public_key=inventory.tpm_ek_public_key,
        product_uuid=inventory.system.product_uuid,
        system_serial=inventory.system.serial,
        board_serial=(
            inventory.baseboard.serial if inventory.baseboard is not None else None
        ),
        chassis_serial=inventory.system.chassis_serial,
        machine_id=inventory.operating_system.machine_id,
        gpu_uuids=gpu_uuids,
        disk_serials=tuple(sorted(set(inventory.disk_serial_numbers))),
        mac_addresses=tuple(sorted(set(inventory.network_interface_mac_addresses))),
    )


def signals_from_identity_row(row: InferenceNodeHardwareIdentityRow) -> HardwareIdentitySignals:
    """A stored registration's signals, out of its identity row."""
    gpu_uuids = tuple(row.signals.get("gpu_uuids") or ())
    disk_serials = tuple(row.signals.get("disk_serials") or ())
    mac_addresses = tuple(row.signals.get("mac_addresses") or ())

    def raw(field: str) -> str | None:
        value = row.signals.get(field)
        return value if isinstance(value, str) else None

    return HardwareIdentitySignals(
        tpm_ek_public_key=raw("tpm_ek_public_key"),
        product_uuid=raw("product_uuid"),
        system_serial=raw("system_serial"),
        board_serial=raw("board_serial"),
        chassis_serial=raw("chassis_serial"),
        machine_id=raw("machine_id"),
        gpu_uuids=tuple(sorted(set(gpu_uuids))),
        disk_serials=tuple(sorted(set(disk_serials))),
        mac_addresses=tuple(sorted(set(mac_addresses))),
    )


def candidate_match_tier(
    reporter: HardwareIdentitySignals, record: HardwareIdentitySignals
) -> str | None:
    """The strongest tier at which the reporter and one stored record match.

    Single-value tiers answer only when both sides carry the value; set tiers
    only when both sides carry a non-empty set, and they match when the recorded
    set is contained in the live one -- the record may predate a card, disk, or
    interface that was added later. A tier where either side is absent cannot
    separate this candidate from any other, so the ladder walks past it.
    """
    for tier, field in SINGLE_VALUE_TIERS:
        reporter_value = getattr(reporter, field)
        record_value = getattr(record, field)
        if (
            reporter_value is not None
            and record_value is not None
            and normalize_identity_value(reporter_value)
            == normalize_identity_value(record_value)
        ):
            return tier
    for tier, field in SET_TIERS:
        live_set = {normalize_identity_value(value) for value in getattr(reporter, field)}
        recorded_set = {normalize_identity_value(value) for value in getattr(record, field)}
        if recorded_set and live_set and recorded_set <= live_set:
            return tier
    return None


def answer_ladder(
    reporter: HardwareIdentitySignals,
    candidates: list[tuple[uuid.UUID, HardwareIdentitySignals]],
) -> LadderAnswer:
    """The ladder over every candidate: the strongest tier that separates them.

    Each candidate matches at its own strongest tier; the answer's tier is the
    strongest tier any candidate matched at, and the candidates are exactly
    those that matched there -- a weaker-tier match does not compete with a
    stronger one, because the stronger tier is the one that can tell these
    machines apart. One candidate at the answer tier is a single proposal; two
    or more (identical machines whose distinguishable tiers are absent, or a
    clone) is an ambiguity, stored with every candidate named.
    """
    matches_by_tier: dict[str, list[uuid.UUID]] = {}
    for inference_node_id, record in candidates:
        tier = candidate_match_tier(reporter, record)
        if tier is not None:
            matches_by_tier.setdefault(tier, []).append(inference_node_id)
    if not matches_by_tier:
        return LadderAnswer(
            status=MATCH_STATUS_NO_MATCH,
            matched_tier=None,
            candidate_inference_node_ids=[],
        )
    strongest_tier = min(matches_by_tier, key=TIER_ORDER.index)
    candidates_at_tier = matches_by_tier[strongest_tier]
    return LadderAnswer(
        status=(
            MATCH_STATUS_SINGLE_CANDIDATE
            if len(candidates_at_tier) == 1
            else MATCH_STATUS_AMBIGUOUS
        ),
        matched_tier=strongest_tier,
        candidate_inference_node_ids=sorted(candidates_at_tier),
    )


def _signals_json(signals: HardwareIdentitySignals) -> dict[str, Any]:
    """The raw signals as reported, for the identity row's JSON column."""
    return {
        "tpm_ek_public_key": signals.tpm_ek_public_key,
        "product_uuid": signals.product_uuid,
        "system_serial": signals.system_serial,
        "board_serial": signals.board_serial,
        "chassis_serial": signals.chassis_serial,
        "machine_id": signals.machine_id,
        "gpu_uuids": list(signals.gpu_uuids),
        "disk_serials": list(signals.disk_serials),
        "mac_addresses": list(signals.mac_addresses),
    }


def _normalized_or_none(value: str | None) -> str | None:
    if value is None:
        return None
    normalized = normalize_identity_value(value)
    return normalized if normalized else None


async def record_hardware_identity(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    inventory: NodeHardwareInventory,
    answered_at: datetime,
) -> None:
    """The snapshot ingest's identity half: store the signals, match once.

    Every answer refreshes the stored signals and ``answered_at``. The ladder
    runs only on the first answer -- the moment a reinstalled machine appears
    as a brand-new id -- and its outcome is written once and never recomputed:
    the operator's proposal is a fact about that first appearance, and later
    snapshots must not silently change what an operator was asked to confirm.
    Candidates whose registrations are currently connected are not offered;
    their machines are demonstrably alive elsewhere.
    """
    signals = signals_from_inventory(inventory)
    row = await database_session.get(InferenceNodeHardwareIdentityRow, inference_node_id)
    if row is not None:
        row.signals = _signals_json(signals)
        row.tpm_ek_public_key = _normalized_or_none(signals.tpm_ek_public_key)
        row.product_uuid = _normalized_or_none(signals.product_uuid)
        row.system_serial = _normalized_or_none(signals.system_serial)
        row.board_serial = _normalized_or_none(signals.board_serial)
        row.chassis_serial = _normalized_or_none(signals.chassis_serial)
        row.machine_id = _normalized_or_none(signals.machine_id)
        row.answered_at = answered_at
        return

    candidate_rows = (
        (
            await database_session.scalars(
                select(InferenceNodeHardwareIdentityRow).where(
                    InferenceNodeHardwareIdentityRow.inference_node_id != inference_node_id
                )
            )
        )
        .all()
    )
    database_current_time = await database_session.scalar(select(func.now()))
    if database_current_time is None:
        raise RuntimeError(
            "the database did not answer its own clock (SELECT now()); "
            "the hardware fingerprint's connected-candidate check cannot continue"
        )
    candidates: list[tuple[uuid.UUID, HardwareIdentitySignals]] = []
    for candidate_row in candidate_rows:
        connection_status, _last_contact, _active_session = (
            await connection_status_of_inference_node(
                database_session, candidate_row.inference_node_id, database_current_time
            )
        )
        if connection_status == "connected":
            continue
        candidates.append(
            (
                candidate_row.inference_node_id,
                signals_from_identity_row(candidate_row),
            )
        )
    answer = answer_ladder(signals, candidates)
    database_session.add(
        InferenceNodeHardwareIdentityRow(
            inference_node_id=inference_node_id,
            signals=_signals_json(signals),
            tpm_ek_public_key=_normalized_or_none(signals.tpm_ek_public_key),
            product_uuid=_normalized_or_none(signals.product_uuid),
            system_serial=_normalized_or_none(signals.system_serial),
            board_serial=_normalized_or_none(signals.board_serial),
            chassis_serial=_normalized_or_none(signals.chassis_serial),
            machine_id=_normalized_or_none(signals.machine_id),
            answered_at=answered_at,
            match_status=answer.status,
            matched_tier=answer.matched_tier,
            candidate_inference_node_ids=(
                [str(candidate) for candidate in answer.candidate_inference_node_ids]
                if answer.candidate_inference_node_ids
                else None
            ),
            matched_at=(
                answered_at if answer.status != MATCH_STATUS_NO_MATCH else None
            ),
        )
    )


class IdentityAdoptionSender(Protocol):
    """The part of the management service this module needs, kept structural so
    the service can hold this module's callers without importing it back."""

    def send_adopt_identity(
        self, inference_node_id: uuid.UUID, adopt_identity: pb.AdoptIdentity
    ) -> bool: ...


class InferenceNodeStreamNotHeldHere(RuntimeError):
    """The node holds no management stream on this control-plane backend
    instance, so the adoption message was not sent. An inference node's stream
    is held by exactly one instance; until the cross-instance handoff exists
    (GitHub issue #90, "Hand request/answer commands to the control-plane
    backend instance that holds the inference node's management stream" --
    the same interim the compute-device process requests carry), the caller
    tells the operator plainly rather than waiting out a silence."""


class IdentityAdoptionProposalNotFound(RuntimeError):
    """The registration's stored first answer does not propose this adoption:
    either no match was stored, the match named other candidates, or the
    proposal was already resolved. An adoption message is only ever the
    delivery of an operator-confirmed proposal, never a free action."""


async def request_identity_adoption(
    database_session: AsyncSession,
    sender: IdentityAdoptionSender,
    inference_node_id: uuid.UUID,
    previous_inference_node_id: uuid.UUID,
) -> None:
    """Send one registration its confirmed proposal: re-adopt the previous id.

    Validates against the stored first answer -- the proposal must be a single
    candidate naming exactly this previous registration and still unresolved --
    and hands the message to the node's management stream. The node persists
    the adopted identity, stops, and is started again by its service manager;
    its reconnecting hello naming the previous id is the completion signal the
    operator surface watches for.
    """
    row = await database_session.get(InferenceNodeHardwareIdentityRow, inference_node_id)
    if (
        row is None
        or row.match_status != MATCH_STATUS_SINGLE_CANDIDATE
        or row.candidate_inference_node_ids != [str(previous_inference_node_id)]
        or row.resolution is not None
    ):
        raise IdentityAdoptionProposalNotFound(
            f"inference node {inference_node_id} has no unresolved single-candidate "
            f"proposal naming inference node {previous_inference_node_id}"
        )
    sent = sender.send_adopt_identity(
        inference_node_id,
        pb.AdoptIdentity(inference_node_id=str(previous_inference_node_id)),
    )
    if not sent:
        raise InferenceNodeStreamNotHeldHere(
            f"the adoption message for inference node {inference_node_id} was not sent: "
            "its management stream is held by another control-plane backend instance"
        )


class HardwareFingerprintCandidateView(BaseModel):
    """One candidate registration a proposal names."""

    model_config = _STRICT

    inference_node_id: str
    display_name: str | None
    last_contact_at: datetime | None


class HardwareFingerprintProposalView(BaseModel):
    """A registration's stored first answer, as the operator surface reads it."""

    model_config = _STRICT

    match_status: str
    matched_tier: str | None
    candidates: list[HardwareFingerprintCandidateView]
    resolution: str | None
    resolved_at: datetime | None
    resolved_by_username: str | None


async def hardware_fingerprint_proposal_of(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> HardwareFingerprintProposalView | None:
    """One registration's proposal view, or None when it never answered signals.

    The candidates carry the display name and last contact their registrations
    had, because an operator confirming a merge of node history must see who
    they are merging with and how long that record has been silent.
    """
    row = await database_session.get(InferenceNodeHardwareIdentityRow, inference_node_id)
    if row is None:
        return None
    candidates: list[HardwareFingerprintCandidateView] = []
    for raw_id in row.candidate_inference_node_ids or []:
        try:
            candidate_id = uuid.UUID(str(raw_id))
        except ValueError:
            continue
        candidate_node = await database_session.get(InferenceNodeRow, candidate_id)
        last_contact_at = await database_session.scalar(
            select(func.max(InferenceNodeSessionRow.lease_renewed_at)).where(
                InferenceNodeSessionRow.inference_node_id == candidate_id
            )
        )
        candidates.append(
            HardwareFingerprintCandidateView(
                inference_node_id=str(candidate_id),
                display_name=(
                    candidate_node.display_name if candidate_node is not None else None
                ),
                last_contact_at=as_utc(last_contact_at),
            )
        )
    return HardwareFingerprintProposalView(
        match_status=row.match_status or MATCH_STATUS_NO_MATCH,
        matched_tier=row.matched_tier,
        candidates=candidates,
        resolution=row.resolution,
        resolved_at=as_utc(row.resolved_at),
        resolved_by_username=row.resolved_by_username,
    )


RESOLUTION_CONFIRMED = "confirmed"
RESOLUTION_DECLINED = "declined"


async def decline_identity_adoption(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    resolved_by_username: str,
    answered_at: datetime,
) -> None:
    """Record the operator's decline: the machine stays the new registration.

    A decline needs no delivery -- nothing is sent to the node -- so it is
    written directly, and only for an unresolved proposal.
    """
    row = await database_session.get(InferenceNodeHardwareIdentityRow, inference_node_id)
    if row is None or row.resolution is not None:
        raise IdentityAdoptionProposalNotFound(
            f"inference node {inference_node_id} has no unresolved adoption proposal"
        )
    row.resolution = RESOLUTION_DECLINED
    row.resolved_at = answered_at
    row.resolved_by_username = resolved_by_username


#: The request bodies' inference node id: a bounded string, parsed in the
#: handler, the same convention the compute-device process requests carry.
InferenceNodeIdBody = Annotated[str, Field(min_length=1, max_length=64)]


class ConfirmIdentityAdoptionRequest(BaseModel):
    """One administrator's answer to one registration's stored proposal."""

    model_config = _STRICT

    inference_node_id: Annotated[
        InferenceNodeIdBody,
        Field(
            description=(
                "The new registration whose hardware fingerprint proposal is answered: the "
                "inference node id (a UUID string) the re-recognized machine registered "
                "under. The inference nodes carrying an unresolved proposal, with the "
                "candidate each names, come from GET /api/v1/inference-nodes/list "
                "(hardware_fingerprint_proposal)."
            )
        ),
    ]


class IdentityAdoptionResolutionResponse(BaseModel):
    """The recorded outcome of a confirm or decline action."""

    model_config = _STRICT

    inference_node_id: str
    resolution: str
    resolved_at: datetime


router = APIRouter(prefix="/api/v1/inference-nodes/hardware-fingerprint", tags=["hardware fingerprint"])


@router.post(
    "/confirm-adoption",
    summary="Send a confirmed hardware fingerprint proposal to its inference node", **admin_ui())
async def confirm_identity_adoption(
    payload: ConfirmIdentityAdoptionRequest,
    request: Request,
    administrator: Annotated[User, Depends(require_permission(Permission.INFERENCE_NODES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> IdentityAdoptionResolutionResponse:
    """Hand the re-recognized inference node its previous identity.

    The message is sent first and the resolution recorded only after it left
    this control-plane backend instance: an adoption that could not be
    delivered (the node holds no management stream here) leaves the proposal
    unresolved and retryable, never confirmed-but-never-sent. The node
    persists the previous identity, stops, and its service manager starts it
    again; its reconnecting hello naming the previous id completes the
    adoption. A removed previous record is a candidate like any other, so a machine
    that was removed and then fully uninstalled comes back with its history: adopting
    it sets the record back to active, in the transaction that records the resolution.
    """
    inference_node_id = _parse_inference_node_id(payload.inference_node_id)
    sender = getattr(request.app.state, "inference_management_service", None)
    if sender is None:
        raise HTTPException(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            detail=(
                "the adoption message cannot be sent: this control-plane backend "
                "instance holds no management service"
            ),
        )
    try:
        previous_inference_node_id = await _sole_candidate_of(
            database_session, inference_node_id
        )
        await request_identity_adoption(
            database_session, sender, inference_node_id, previous_inference_node_id
        )
    except IdentityAdoptionProposalNotFound as error:
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=str(error)) from error
    except InferenceNodeStreamNotHeldHere as error:
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=str(error)) from error
    answered_at = datetime.now(UTC)
    await _record_resolution(
        database_session, inference_node_id, RESOLUTION_CONFIRMED,
        administrator.username, answered_at,
    )
    await reactivate_adopted_record(
        database_session,
        previous_inference_node_id,
        actor=UserActor.of(administrator),
    )
    await database_session.commit()
    return IdentityAdoptionResolutionResponse(
        inference_node_id=str(inference_node_id),
        resolution=RESOLUTION_CONFIRMED,
        resolved_at=answered_at,
    )


@router.post(
    "/decline-adoption",
    summary="Record the operator's refusal of a hardware fingerprint proposal", **admin_ui())
async def decline_identity_adoption_route(
    payload: ConfirmIdentityAdoptionRequest,
    administrator: Annotated[User, Depends(require_permission(Permission.INFERENCE_NODES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> IdentityAdoptionResolutionResponse:
    """Keep the machine as the new registration it claimed to be.

    A decline sends nothing: the stored proposal is resolved and the machine's
    records stay separate.
    """
    inference_node_id = _parse_inference_node_id(payload.inference_node_id)
    answered_at = datetime.now(UTC)
    try:
        await decline_identity_adoption(
            database_session, inference_node_id, administrator.username, answered_at
        )
    except IdentityAdoptionProposalNotFound as error:
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=str(error)) from error
    await database_session.commit()
    return IdentityAdoptionResolutionResponse(
        inference_node_id=str(inference_node_id),
        resolution=RESOLUTION_DECLINED,
        resolved_at=answered_at,
    )


def _parse_inference_node_id(value: str) -> uuid.UUID:
    """One request body's inference node id, parsed with the refusal named."""
    try:
        return uuid.UUID(value)
    except ValueError as error:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_ENTITY,
            detail=f"{value!r} is not an inference node id: {error}",
        ) from error


async def _sole_candidate_of(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> uuid.UUID:
    """The registration's sole unresolved candidate, for the send's validation.

    The confirm action's own read and the send's validation agree by
    construction: both demand one unresolved single-candidate proposal, and
    the send re-reads the row before delivering, so a race between the two
    reads can only end in the send's refusal.
    """
    row = await database_session.get(InferenceNodeHardwareIdentityRow, inference_node_id)
    if (
        row is None
        or row.match_status != MATCH_STATUS_SINGLE_CANDIDATE
        or row.resolution is not None
        or not row.candidate_inference_node_ids
    ):
        raise IdentityAdoptionProposalNotFound(
            f"inference node {inference_node_id} has no unresolved single-candidate "
            "adoption proposal"
        )
    return uuid.UUID(str(row.candidate_inference_node_ids[0]))


async def reactivate_adopted_record(
    database_session: AsyncSession,
    previous_inference_node_id: uuid.UUID,
    *,
    actor: UserActor,
) -> None:
    """Set an adopted record that was removed back to active, joining the caller's
    transaction; an adopted record in any other state keeps it."""
    previous_node = await database_session.get(InferenceNodeRow, previous_inference_node_id)
    if (
        previous_node is None
        or previous_node.administrative_state != InferenceNodeAdministrativeState.REMOVED
    ):
        return
    await transition_inference_node_administrative_state(
        database_session,
        previous_node,
        InferenceNodeAdministrativeState.ACTIVE,
        trigger=AuditTrigger(
            kind="api",
            context={
                "method": "POST",
                "route": "/api/v1/inference-nodes/hardware-fingerprint/confirm-adoption",
                "request_id": str(uuid.uuid4()),
            },
        ),
        actor=actor,
        requested_by=IDENTITY_ADOPTION_REQUESTED_BY,
    )


async def _record_resolution(
    database_session: AsyncSession,
    inference_node_id: uuid.UUID,
    resolution: str,
    resolved_by_username: str,
    answered_at: datetime,
) -> None:
    """Write the operator's answer onto the stored proposal."""
    row = await database_session.get(InferenceNodeHardwareIdentityRow, inference_node_id)
    if row is None:
        raise IdentityAdoptionProposalNotFound(
            f"inference node {inference_node_id} has no adoption proposal to resolve"
        )
    row.resolution = resolution
    row.resolved_at = answered_at
    row.resolved_by_username = resolved_by_username
