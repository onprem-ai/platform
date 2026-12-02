"""The hardware fingerprint's ladder: exact, hierarchical, and honest about
ambiguity. These tests pin the matching rules (normalization, the subset rule,
strongest-tier-wins), the once-only first answer, and the connected-candidate
exclusion -- the reinstall scenario is the thread: a machine whose node
software was removed and reinstalled appears as a brand-new id whose signals
match the dead registration's stored signals."""

import uuid
from datetime import UTC, datetime

import pytest

from control_plane.hardware_fingerprint import (
    MATCH_STATUS_AMBIGUOUS,
    MATCH_STATUS_NO_MATCH,
    MATCH_STATUS_SINGLE_CANDIDATE,
    HardwareIdentitySignals,
    answer_ladder,
    candidate_match_tier,
    normalize_identity_value,
    record_hardware_identity,
    signals_from_inventory,
    signals_from_identity_row,
)
from control_plane.hardware_inventory import (
    BaseboardIdentity,
    ComputeDevice,
    NodeHardwareInventory,
    OperatingSystemIdentity,
    SystemIdentity,
)
from control_plane.models import InferenceNodeHardwareIdentityRow, InferenceNodeRow
from control_plane.stored_moments import as_utc

from tests.control_plane.model_weight_test_support import inference_node_row
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions


def signals(**overrides: object) -> HardwareIdentitySignals:
    base: dict[str, object] = {
        "tpm_ek_public_key": None,
        "product_uuid": None,
        "system_serial": None,
        "board_serial": None,
        "chassis_serial": None,
        "machine_id": None,
        "gpu_uuids": (),
        "disk_serials": (),
        "mac_addresses": (),
    }
    base.update(overrides)
    return HardwareIdentitySignals.model_validate(base)


def test_normalization_strips_the_readers_dressing():
    # The same firmware UUID as Windows and Linux spell it.
    assert (
        normalize_identity_value("{4C4C4544-0042-3510-8054-B4C04F4E3510}")
        == normalize_identity_value("4c4c4544-0042-3510-8054-b4c04f4e3510")
    )
    assert normalize_identity_value("  S1234567890 ") == "s1234567890"


def test_the_ladder_answers_from_the_strongest_tier_both_sides_carry():
    reporter = signals(tpm_ek_public_key="MIIBIjANBgkq", product_uuid="4c4c4544-0042")
    same_machine = signals(tpm_ek_public_key="MIIBIjANBgkq", product_uuid="4c4c4544-0042")
    assert candidate_match_tier(reporter, same_machine) == "tpm-endorsement-key"

    # The reporter carries no TPM key; the UUID is the strongest shared tier.
    no_tpm = signals(product_uuid="4c4c4544-0042", machine_id="a1b2c3d4")
    reporter_no_tpm = signals(product_uuid="4C4C4544-0042".lower(), machine_id="different")
    assert candidate_match_tier(reporter_no_tpm, no_tpm) == "product-uuid"

    # A tier only one side carries cannot separate anything.
    one_sided = signals(product_uuid="4c4c4544-0042")
    assert candidate_match_tier(signals(machine_id="a1b2c3d4"), one_sided) is None


def test_the_set_tiers_match_on_the_subset_rule():
    recorded = signals(gpu_uuids=("GPU-1", "GPU-2"), disk_serials=("S1",), mac_addresses=("m1",))
    # The live machine gained a card: still the same machine.
    grown = signals(gpu_uuids=("GPU-1", "GPU-2", "GPU-3"))
    assert candidate_match_tier(grown, recorded) == "gpu-uuid-set"
    # A card left the machine: not a match at this tier.
    shrunk = signals(gpu_uuids=("GPU-1",))
    assert candidate_match_tier(shrunk, recorded) is None
    # An empty side cannot answer.
    assert candidate_match_tier(signals(gpu_uuids=("GPU-1",)), signals()) is None


def test_the_ladder_separates_candidates_by_tier_strength():
    reporter = signals(product_uuid="4c4c4544", mac_addresses=("m1",))

    uuid_match = signals(product_uuid="4c4c4544")
    mac_only_match = signals(mac_addresses=("m1",))
    unrelated = signals(product_uuid="ffffffff", machine_id="zzz")

    answer = answer_ladder(
        reporter,
        [
            (uuid.UUID(int=1), uuid_match),
            (uuid.UUID(int=2), mac_only_match),
            (uuid.UUID(int=3), unrelated),
        ],
    )
    # The UUID match out-ranks the MAC match; the weaker candidate is not one.
    assert answer.status == MATCH_STATUS_SINGLE_CANDIDATE
    assert answer.matched_tier == "product-uuid"
    assert answer.candidate_inference_node_ids == [uuid.UUID(int=1)]


def test_two_candidates_at_the_same_tier_is_an_ambiguity_never_an_autopick():
    reporter = signals(product_uuid="4c4c4544")
    clone_a = signals(product_uuid="{4C4C4544}")  # the braced spelling of the same value
    clone_b = signals(product_uuid="4c4c4544")

    answer = answer_ladder(
        reporter, [(uuid.UUID(int=1), clone_a), (uuid.UUID(int=2), clone_b)]
    )
    assert answer.status == MATCH_STATUS_AMBIGUOUS
    assert answer.matched_tier == "product-uuid"
    assert answer.candidate_inference_node_ids == [uuid.UUID(int=1), uuid.UUID(int=2)]


def test_no_candidate_matching_any_tier_answers_no_match():
    reporter = signals(product_uuid="4c4c4544")
    answer = answer_ladder(
        reporter, [(uuid.UUID(int=1), signals(product_uuid="ffffffff"))]
    )
    assert answer.status == MATCH_STATUS_NO_MATCH
    assert answer.matched_tier is None
    assert answer.candidate_inference_node_ids == []


def _inventory(
    *,
    machine_id: str | None = None,
    product_uuid: str | None = None,
    board_serial: str | None = None,
    tpm_ek_public_key: str | None = None,
    disk_serials: tuple[str, ...] = ("S1", "S1"),
) -> NodeHardwareInventory:
    return NodeHardwareInventory(
        schema_version=3,
        observed_at=datetime(2026, 9, 20, 12, tzinfo=UTC),
        operating_system=OperatingSystemIdentity(
            id="linux",
            name=None,
            version=None,
            build_id=None,
            architecture=None,
            description=None,
            machine_id=machine_id,
        ),
        system=SystemIdentity(
            vendor=None,
            model=None,
            model_identifier=None,
            display_name=None,
            sku=None,
            environment_type=None,
            identity_source=None,
            product_uuid=product_uuid,
        ),
        processors=(),
        compute_devices=(
            ComputeDevice(
                compute_device_id="gpu-0",
                kind=None,
                vendor=None,
                model=None,
                display_name=None,
                provider="nvidia-nvml",
                provider_device_id="GPU-1",
                pci=None,
                parent_compute_device_id=None,
                partition_profile=None,
                memory=None,
                access_backends=(),
                capabilities=(),
                identity_source=None,
            ),
        ),
        baseboard=BaseboardIdentity(
            vendor=None,
            vendor_display_name=None,
            model=None,
            model_identifier=None,
            version=None,
            serial=board_serial,
        ),
        firmware=None,
        tpm_ek_public_key=tpm_ek_public_key,
        network_interface_mac_addresses=("AA:BB:CC:DD:EE:01",),
        disk_serial_numbers=disk_serials,
    )


def test_signals_from_inventory_carries_every_signal():
    inventory = _inventory(
        machine_id="a1b2c3d4",
        product_uuid="4c4c4544",
        board_serial="B1",
        tpm_ek_public_key="MIIBIjANBgkq",
    )

    parsed = signals_from_inventory(inventory)

    assert parsed.product_uuid == "4c4c4544"
    assert parsed.board_serial == "B1"
    assert parsed.machine_id == "a1b2c3d4"
    assert parsed.tpm_ek_public_key == "MIIBIjANBgkq"
    # The GPU UUID is the provider device id; the duplicate disk serial dedupes;
    # the MAC lowercases only at match time, raw here.
    assert parsed.gpu_uuids == ("GPU-1",)
    assert parsed.disk_serials == ("S1",)
    assert parsed.mac_addresses == ("AA:BB:CC:DD:EE:01",)


async def _add_node(sessions, inference_node_id: uuid.UUID) -> None:
    from control_plane.models import InferenceNodeRow

    async with sessions() as session:
        existing = await session.get(InferenceNodeRow, inference_node_id)
        if existing is None:
            session.add(inference_node_row(inference_node_id))
            await session.commit()


async def _identity_row(
    sessions,
    inference_node_id: uuid.UUID,
    row_signals: HardwareIdentitySignals,
) -> None:
    await _add_node(sessions, inference_node_id)
    async with sessions() as session:
        session.add(
            InferenceNodeHardwareIdentityRow(
                inference_node_id=inference_node_id,
                signals={
                    "tpm_ek_public_key": row_signals.tpm_ek_public_key,
                    "product_uuid": row_signals.product_uuid,
                    "system_serial": row_signals.system_serial,
                    "board_serial": row_signals.board_serial,
                    "chassis_serial": row_signals.chassis_serial,
                    "machine_id": row_signals.machine_id,
                    "gpu_uuids": list(row_signals.gpu_uuids),
                    "disk_serials": list(row_signals.disk_serials),
                    "mac_addresses": list(row_signals.mac_addresses),
                },
                tpm_ek_public_key=row_signals.tpm_ek_public_key,
                product_uuid=row_signals.product_uuid,
                system_serial=row_signals.system_serial,
                board_serial=row_signals.board_serial,
                chassis_serial=row_signals.chassis_serial,
                machine_id=row_signals.machine_id,
                answered_at=datetime(2026, 9, 18, tzinfo=UTC),
            )
        )
        await session.commit()


async def _identity_row_of(sessions, inference_node_id: uuid.UUID):
    async with sessions() as session:
        return await session.get(InferenceNodeHardwareIdentityRow, inference_node_id)


@pytest.mark.asyncio
async def test_the_first_answer_matches_against_a_dead_registration(tmp_path):
    engine, sessions = await create_sqlite_sessions(tmp_path / "first-answer.sqlite")
    # The machine's previous registration: same board serial, no session.
    previous_id = uuid.uuid4()
    await _identity_row(sessions, previous_id, signals(board_serial="B0987654321"))

    reinstalled_id = uuid.uuid4()
    await _add_node(sessions, reinstalled_id)
    inventory = _inventory(board_serial="B0987654321")
    answered_at = datetime(2026, 9, 20, 12, tzinfo=UTC)
    async with sessions() as session:
        await record_hardware_identity(session, reinstalled_id, inventory, answered_at)
        await session.commit()

    row = await _identity_row_of(sessions, reinstalled_id)
    assert row is not None
    assert row.match_status == MATCH_STATUS_SINGLE_CANDIDATE
    assert row.matched_tier == "board-serial"
    assert row.candidate_inference_node_ids == [str(previous_id)]
    assert as_utc(row.answered_at) == answered_at

    # The stored signals round-trip through the row reader.
    assert signals_from_identity_row(row).board_serial == "B0987654321"
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_removed_registration_stays_a_candidate(tmp_path):
    """A machine removed and then fully uninstalled is recognized when it joins again,
    so adopting the removed record can bring its history back."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "removed-candidate.sqlite")
    previous_id = uuid.uuid4()
    await _identity_row(sessions, previous_id, signals(board_serial="B0987654321"))
    async with sessions() as session:
        previous = await session.get(InferenceNodeRow, previous_id)
        assert previous is not None
        previous.administrative_state = "removed"
        await session.commit()

    reinstalled_id = uuid.uuid4()
    await _add_node(sessions, reinstalled_id)
    async with sessions() as session:
        await record_hardware_identity(
            session,
            reinstalled_id,
            _inventory(board_serial="B0987654321"),
            datetime(2026, 9, 20, 12, tzinfo=UTC),
        )
        await session.commit()

    row = await _identity_row_of(sessions, reinstalled_id)
    assert row is not None
    assert row.match_status == MATCH_STATUS_SINGLE_CANDIDATE
    assert row.candidate_inference_node_ids == [str(previous_id)]
    await engine.dispose()


@pytest.mark.asyncio
async def test_later_answers_refresh_the_signals_but_never_the_match(tmp_path):
    engine, sessions = await create_sqlite_sessions(tmp_path / "later-answers.sqlite")
    previous_id = uuid.uuid4()
    await _identity_row(sessions, previous_id, signals(machine_id="a1b2c3d4"))
    reinstalled_id = uuid.uuid4()
    await _add_node(sessions, reinstalled_id)

    inventory = _inventory(machine_id="a1b2c3d4")
    first_answered_at = datetime(2026, 9, 20, 12, tzinfo=UTC)
    async with sessions() as session:
        await record_hardware_identity(session, reinstalled_id, inventory, first_answered_at)
        await session.commit()

    # A later answer reports different signals (the machine gained a disk); the
    # first answer's match outcome is a fact about that first appearance and
    # must not silently change what an operator was asked to confirm.
    later_inventory = _inventory(machine_id="a1b2c3d4", disk_serials=("S1", "S2"))
    later_answered_at = datetime(2026, 9, 20, 13, tzinfo=UTC)
    async with sessions() as session:
        await record_hardware_identity(session, reinstalled_id, later_inventory, later_answered_at)
        await session.commit()

    row = await _identity_row_of(sessions, reinstalled_id)
    assert as_utc(row.answered_at) == later_answered_at
    assert row.match_status == MATCH_STATUS_SINGLE_CANDIDATE
    assert row.matched_tier == "machine-id"
    assert tuple(row.signals["disk_serials"]) == ("S1", "S2")
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_connected_registration_is_not_a_candidate(tmp_path):
    from tests.control_plane.model_weight_test_support import add_connected_inference_node

    engine, sessions = await create_sqlite_sessions(tmp_path / "connected.sqlite")
    # A live registration carrying the same machine id: its machine is
    # demonstrably alive elsewhere, so it is not the reinstalled machine.
    live_id = uuid.uuid4()
    await add_connected_inference_node(sessions, live_id)
    await _identity_row(sessions, live_id, signals(machine_id="a1b2c3d4"))

    reinstalled_id = uuid.uuid4()
    await _add_node(sessions, reinstalled_id)
    inventory = _inventory(machine_id="a1b2c3d4")
    async with sessions() as session:
        await record_hardware_identity(
            session, reinstalled_id, inventory, datetime(2026, 9, 20, 12, tzinfo=UTC)
        )
        await session.commit()

    row = await _identity_row_of(sessions, reinstalled_id)
    assert row.match_status == MATCH_STATUS_NO_MATCH
    assert row.candidate_inference_node_ids is None
    await engine.dispose()


@pytest.mark.asyncio
async def test_the_reporting_registration_is_never_its_own_candidate(tmp_path):
    engine, sessions = await create_sqlite_sessions(tmp_path / "self.sqlite")
    node_id = uuid.uuid4()
    await _add_node(sessions, node_id)
    inventory = _inventory(machine_id="a1b2c3d4")
    async with sessions() as session:
        await record_hardware_identity(
            session, node_id, inventory, datetime(2026, 9, 20, 12, tzinfo=UTC)
        )
        await session.commit()

    row = await _identity_row_of(sessions, node_id)
    assert row.match_status == MATCH_STATUS_NO_MATCH
    await engine.dispose()
