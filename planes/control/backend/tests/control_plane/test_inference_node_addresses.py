"""Where an inference node sits on the network: the observed LAN and public addresses.

The LAN address is the management stream's source address as the control plane's edge
proxy saw it and forwarded it in ``x-forwarded-for`` when the stream was admitted,
recorded on the session row; the public address is what the
node reports the license server saw, recorded on the node row with its observation time.
A value never observed is NULL and reads as None, never a placeholder.
"""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from unittest.mock import patch

import pytest
from google.protobuf.timestamp_pb2 import Timestamp
from sqlalchemy import select

from control_plane import management as management_module
from control_plane.inference_node_addresses import (
    observed_lan_address_from_forwarded_for,
    observed_public_address_from_protobuf,
)
from control_plane.inference_nodes import InferenceNodeRegistry, read_inference_nodes
from control_plane.management import InferenceManagementService
from control_plane.models import InferenceNodeRow, InferenceNodeSessionRow
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_inference_node_gpu_attributes import (
    _control_plane_backend_instance,
)
from tests.control_plane.test_management_desired_state import _DesiredStateBuilderStub


@pytest.mark.parametrize(
    ("forwarded_for", "expected"),
    [
        ("192.168.0.147", "192.168.0.147"),
        ("2001:db8::7", "2001:db8::7"),
        ("[2001:db8::7]", "2001:db8::7"),
        ("fe80::1%eth0", "fe80::1"),
        # A dual-stack listener accepting an IPv4 client: the address the operator knows.
        ("::ffff:192.168.0.147", "192.168.0.147"),
        # The first entry is the client's.
        ("192.168.0.147, 10.0.0.1", "192.168.0.147"),
        ("not-an-address", None),
        ("", None),
        (None, None),
    ],
)
def test_the_lan_address_is_the_forwarded_ip_or_nothing(
    forwarded_for: str | None, expected: str | None
) -> None:
    assert observed_lan_address_from_forwarded_for(forwarded_for) == expected


def test_an_unparsable_forwarded_address_is_logged(caplog: pytest.LogCaptureFixture) -> None:
    with caplog.at_level("WARNING"):
        assert observed_lan_address_from_forwarded_for("___probe___") is None
    assert "'___probe___' is not an IP address" in caplog.text


def _timestamp(moment: datetime) -> Timestamp:
    timestamp = Timestamp()
    timestamp.FromDatetime(moment)
    return timestamp


def test_a_reported_public_address_is_validated() -> None:
    observed_at = datetime.now(UTC).replace(microsecond=0)
    snapshot = pb.NodeSnapshot(
        inference_node_id=str(uuid.uuid4()),
        observed_public_address=pb.ObservedPublicAddress(
            address=" 203.0.113.9 ", observed_at=_timestamp(observed_at)
        ),
    )
    observed = observed_public_address_from_protobuf(snapshot)
    assert observed is not None
    assert observed.address == "203.0.113.9"
    assert observed.observed_at == observed_at


@pytest.mark.parametrize(
    "reported",
    [
        pb.ObservedPublicAddress(address="unknown"),
        pb.ObservedPublicAddress(address="203.0.113.9"),  # no observation time
    ],
)
def test_an_unusable_public_address_is_refused(reported: pb.ObservedPublicAddress) -> None:
    if reported.address == "unknown":
        reported.observed_at.CopyFrom(_timestamp(datetime.now(UTC)))
    snapshot = pb.NodeSnapshot(inference_node_id=str(uuid.uuid4()))
    snapshot.observed_public_address.CopyFrom(reported)
    assert observed_public_address_from_protobuf(snapshot) is None


def test_a_snapshot_without_a_public_address_reports_none() -> None:
    assert observed_public_address_from_protobuf(pb.NodeSnapshot()) is None


@pytest.mark.asyncio
async def test_admission_records_the_streams_source_address(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "admission.sqlite")
    control_plane_node_id, cp_backend_instance_id = await _control_plane_backend_instance(
        sessions
    )
    inference_node_id = uuid.uuid4()
    registry = InferenceNodeRegistry(sessions)
    service = InferenceManagementService(
        inference_node_registry=registry, desired_state_builder=_DesiredStateBuilderStub()
    )

    class _PeerContext:
        async def abort(self, code, detail) -> None:
            raise RuntimeError(f"unexpected abort {code}: {detail}")

        def invocation_metadata(self) -> list[tuple[str, str]]:
            return [("x-forwarded-for", "192.168.0.147")]

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
        )

    with (
        patch.object(management_module.settings, "control_plane_node_id", control_plane_node_id),
        patch.object(
            management_module.settings, "cp_backend_instance_id", cp_backend_instance_id
        ),
    ):
        async for _response in service.Connect(messages(), _PeerContext()):
            pass

    async with sessions() as session:
        inference_node_session = (
            await session.scalars(
                select(InferenceNodeSessionRow).where(
                    InferenceNodeSessionRow.inference_node_id == inference_node_id
                )
            )
        ).one()
    assert inference_node_session.observed_lan_address == "192.168.0.147"
    await engine.dispose()


@pytest.mark.asyncio
async def test_the_node_list_shows_the_active_sessions_lan_address(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "list.sqlite")
    inference_node_id = uuid.uuid4()
    inference_node_session_id = await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    # Never observed: None, never a placeholder.
    assert listed.observed_lan_address is None
    assert listed.observed_public_address is None

    async with sessions() as session:
        inference_node_session = await session.get(
            InferenceNodeSessionRow, inference_node_session_id
        )
        assert inference_node_session is not None
        inference_node_session.observed_lan_address = "192.168.0.147"
        await session.commit()
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    assert listed.observed_lan_address == "192.168.0.147"

    # Once the session ends, the node holds no stream and the address is no longer current.
    async with sessions() as session:
        inference_node_session = await session.get(
            InferenceNodeSessionRow, inference_node_session_id
        )
        assert inference_node_session is not None
        inference_node_session.ended_at = datetime.now(UTC)
        await session.commit()
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    assert listed.observed_lan_address is None
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_snapshot_records_the_public_address_and_a_later_one_without_keeps_it(
    tmp_path,
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "public.sqlite")
    inference_node_id = uuid.uuid4()
    inference_node_session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)
    observed_at = datetime.now(UTC).replace(microsecond=0) - timedelta(minutes=3)

    await registry.record_snapshot(
        pb.NodeSnapshot(
            inference_node_id=str(inference_node_id),
            observed_public_address=pb.ObservedPublicAddress(
                address="203.0.113.9", observed_at=_timestamp(observed_at)
            ),
        ),
        inference_node_session_id,
    )
    # A node that has had no answer since it restarted reports none: the stored
    # observation stays, its time already saying how old it is.
    await registry.record_snapshot(
        pb.NodeSnapshot(inference_node_id=str(inference_node_id)),
        inference_node_session_id,
    )

    async with sessions() as session:
        inference_node = await session.get(InferenceNodeRow, inference_node_id)
        assert inference_node is not None
        assert inference_node.observed_public_address == "203.0.113.9"
        [listed] = await read_inference_nodes(session)
    assert listed.observed_public_address is not None
    assert listed.observed_public_address.address == "203.0.113.9"
    assert listed.observed_public_address.observed_at == observed_at
    await engine.dispose()
