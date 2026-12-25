"""Console log follow and the archive routes (docs/proposals/console-log-follow.md).

The commands write the ``console_log_follows`` row, publish
``inference_node.console_log_follow_changed``, and send locally when this instance holds
the node's management stream; the instance holding it elsewhere re-reads the row from
the notification; a (re)connecting stream is sent every live follow; rows are pruned an
hour after they end. The archive routes read and download what the archive coordinator
stored.
"""

import asyncio
import uuid
from datetime import UTC, datetime, timedelta
from unittest.mock import AsyncMock

import pytest
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select, update

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.console_logs.archive import console_log_archive_object_key
from control_plane.console_logs.follows import (
    CONSOLE_LOG_FOLLOW_HISTORY_LINE_COUNT,
    CONSOLE_LOG_FOLLOW_LEASE_SECONDS,
    ConsoleLogFollow,
    forward_console_log_follow_change,
    insert_console_log_follow,
    live_console_log_follows_of_inference_node,
    prune_console_log_follows,
)
from control_plane.console_logs.routes import CONSOLE_LOG_ARCHIVE_READ_MAXIMUM_BYTES
from control_plane.database import get_session
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.management import InferenceManagementService, _InboundStreamState
from control_plane.models import (
    ConsoleLogFollowRow,
    ConsoleLogStreamRow,
    DeploymentPlanRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    InferenceNodeSessionRow,
)
from control_plane.notifications import INFERENCE_NODE_CONSOLE_LOG_FOLLOW_CHANGED
from control_plane.schemas import User
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from control_plane.permissions import Role
from tests.control_plane.accounts import account, store_account
from tests.control_plane.sqlite_test_engine import connections_in_use, create_sqlite_sessions
from tests.control_plane.test_console_log_archive import assert_operator_words

REPLICA_ID = "___probe___-replica-1"


class _DesiredStateBuilderStub:
    async def build(self, inference_node_id: uuid.UUID, **_kwargs) -> pb.DesiredState:
        desired_state = pb.DesiredState(
            inference_node_id=str(inference_node_id),
            desired_state_revision=1,
            connections=pb.ConnectionSpec(),
        )
        desired_state.created_at.GetCurrentTime()
        return desired_state


def _user(
    user_id: uuid.UUID, *, role: Role = Role.OPERATOR, username: str = "___probe___-a"
) -> User:
    return account(username, role, user_id=user_id)


class FollowHarness:
    def __init__(self, client, sessions, app, inference_node_id, service, bus, object_store):
        self.client: AsyncClient = client
        self.sessions = sessions
        self.app = app
        self.inference_node_id: uuid.UUID = inference_node_id
        self.service: InferenceManagementService = service
        self.bus: AsyncMock = bus
        self.object_store: MemoryDocumentObjectStore = object_store
        self.owner_id = uuid.uuid4()
        self.other_user_id = uuid.uuid4()
        self.outbound: asyncio.Queue[pb.ControlPlaneMessage | None] = asyncio.Queue()

    def act_as(self, user: User) -> None:
        self.app.dependency_overrides[require_user] = lambda: user

    def hold_the_stream(self) -> None:
        self.service._connected_streams[self.inference_node_id] = self.outbound

    def sent(self) -> list[pb.ControlPlaneMessage]:
        messages = []
        while not self.outbound.empty():
            message = self.outbound.get_nowait()
            if message is not None:
                messages.append(message)
        return messages

    async def follow_row(self, console_log_stream_id: str) -> ConsoleLogFollowRow | None:
        async with self.sessions() as session:
            return await session.get(ConsoleLogFollowRow, console_log_stream_id)


@pytest.fixture
async def harness(tmp_path, monkeypatch):
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "follow.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    now = datetime.now(UTC)
    service = InferenceManagementService(desired_state_builder=_DesiredStateBuilderStub())
    bus = AsyncMock()
    object_store = MemoryDocumentObjectStore()

    async def override_get_session():
        async with sessions() as session:
            yield session

    fastapi_app.dependency_overrides[get_session] = override_get_session
    fastapi_app.state.inference_management_service = service
    fastapi_app.state.control_plane_notification_bus = bus
    fastapi_app.state.document_object_store = object_store
    async with AsyncClient(
        transport=ASGITransport(app=fastapi_app), base_url="http://test"
    ) as client:
        built = FollowHarness(
            client, sessions, fastapi_app, inference_node_id, service, bus, object_store
        )
        async with sessions() as session:
            for user_id, username in (
                (built.owner_id, "___probe___-owner"),
                (built.other_user_id, "___probe___-other"),
            ):
                await store_account(session, username, Role.OPERATOR, user_id=user_id, password_hash=None, created_at=now)
            session.add(
                DeploymentPlanRow(
                    deployment_plan_digest="tree-___probe___",
                    deployment_plan_format_version=1,
                    stored_at=now,
                )
            )
            session.add(
                DesiredInferenceServiceRow(
                    deployed_profile_snapshot_digest="tree-" + "0" * 64,
                    deploy_profile_digest="tree-" + "0" * 64,
                    inference_service_id="___probe___-service",
                    model_catalog_id="___probe___-catalog",
                    deploy_profile_path="___probe___-profile",
                    requested_at=now,
                    deploy_request_id=uuid.uuid4(),
                )
            )
            await session.flush()
            session.add(
                DesiredInferenceServiceReplicaRow(
                    inference_service_replica_id=REPLICA_ID,
                    inference_service_id="___probe___-service",
                    inference_node_id=inference_node_id,
                    deployment_plan_digest="tree-___probe___",
                    requested_at=now,
                )
            )
            await session.commit()
        built.act_as(_user(built.owner_id, username="___probe___-owner"))
        try:
            yield built
        finally:
            fastapi_app.dependency_overrides.clear()
            for attribute in (
                "inference_management_service",
                "control_plane_notification_bus",
                "document_object_store",
            ):
                delattr(fastapi_app.state, attribute)
            await engine.dispose()


async def _follow(harness: FollowHarness) -> dict:
    response = await harness.client.post(
        "/api/v1/inference-services/replicas/follow-output",
        json={"inference_service_replica_id": REPLICA_ID},
    )
    assert response.status_code == 200, response.text
    return response.json()


# ======================================================================
# follow-output
# ======================================================================


async def test_follow_output_writes_the_row_publishes_and_sends_locally(
    harness: FollowHarness,
) -> None:
    harness.hold_the_stream()
    before = datetime.now(UTC)

    body = await _follow(harness)

    console_log_stream_id = body["console_log_stream_id"]
    uuid.UUID(console_log_stream_id)
    follow_until = datetime.fromisoformat(body["follow_until"])
    assert (
        timedelta(seconds=CONSOLE_LOG_FOLLOW_LEASE_SECONDS - 5)
        <= follow_until - before
        <= timedelta(seconds=CONSOLE_LOG_FOLLOW_LEASE_SECONDS + 5)
    )
    row = await harness.follow_row(console_log_stream_id)
    assert row is not None
    assert row.inference_node_id == harness.inference_node_id
    assert row.inference_service_replica_id == REPLICA_ID
    assert row.requested_by_user_id == harness.owner_id
    assert row.stopped_at is None
    harness.bus.publish_inference_node_state_changed.assert_awaited_once_with(
        event_type=INFERENCE_NODE_CONSOLE_LOG_FOLLOW_CHANGED,
        inference_node_id=harness.inference_node_id,
        console_log_stream_id=uuid.UUID(console_log_stream_id),
    )
    [message] = harness.sent()
    request = message.console_log_follow_request
    assert request.console_log_stream_id == console_log_stream_id
    assert request.inference_service_replica.inference_service_replica_id == REPLICA_ID
    assert request.history_line_count == CONSOLE_LOG_FOLLOW_HISTORY_LINE_COUNT
    assert request.follow_until.ToDatetime(tzinfo=UTC) == follow_until


async def test_follow_output_on_another_instance_only_publishes(harness: FollowHarness) -> None:
    await _follow(harness)
    assert harness.sent() == []
    harness.bus.publish_inference_node_state_changed.assert_awaited_once()


async def test_follow_output_mints_a_fresh_stream_every_time(harness: FollowHarness) -> None:
    first = await _follow(harness)
    second = await _follow(harness)
    assert first["console_log_stream_id"] != second["console_log_stream_id"]


async def test_an_unknown_replica_is_refused_with_the_next_step(harness: FollowHarness) -> None:
    response = await harness.client.post(
        "/api/v1/inference-services/replicas/follow-output",
        json={"inference_service_replica_id": "___probe___-missing"},
    )
    assert response.status_code == 404
    detail = response.json()["detail"]
    assert "Refresh the Inference services page" in detail
    assert_operator_words(detail)


async def test_a_disconnected_node_is_refused_with_the_next_step(harness: FollowHarness) -> None:
    async with harness.sessions() as session:
        await session.execute(
            update(InferenceNodeSessionRow).values(ended_at=datetime.now(UTC))
        )
        await session.commit()
    response = await harness.client.post(
        "/api/v1/inference-services/replicas/follow-output",
        json={"inference_service_replica_id": REPLICA_ID},
    )
    assert response.status_code == 409
    detail = response.json()["detail"]
    assert detail.startswith(
        "The inference node is not connected to the control plane; live logs are "
        "available once it reconnects."
    )
    assert "Servers" in detail
    assert_operator_words(detail)
    async with harness.sessions() as session:
        assert (await session.scalars(select(ConsoleLogFollowRow))).all() == []


# ======================================================================
# renew-output-follow
# ======================================================================


async def _age_follow(harness: FollowHarness, console_log_stream_id: str, seconds: int) -> None:
    async with harness.sessions() as session:
        await session.execute(
            update(ConsoleLogFollowRow)
            .where(ConsoleLogFollowRow.console_log_stream_id == console_log_stream_id)
            .values(created_at=datetime.now(UTC) - timedelta(seconds=seconds))
        )
        await session.commit()


async def test_renew_moves_the_lease_publishes_and_sends(harness: FollowHarness) -> None:
    body = await _follow(harness)
    console_log_stream_id = body["console_log_stream_id"]
    async with harness.sessions() as session:
        await session.execute(
            update(ConsoleLogFollowRow)
            .where(ConsoleLogFollowRow.console_log_stream_id == console_log_stream_id)
            .values(follow_until=datetime.now(UTC) + timedelta(seconds=10))
        )
        await session.commit()
    harness.hold_the_stream()
    harness.bus.reset_mock()

    response = await harness.client.post(
        "/api/v1/inference-services/replicas/renew-output-follow",
        json={"console_log_stream_id": console_log_stream_id},
    )

    assert response.status_code == 200, response.text
    renewed = datetime.fromisoformat(response.json()["follow_until"])
    assert renewed > datetime.now(UTC) + timedelta(seconds=CONSOLE_LOG_FOLLOW_LEASE_SECONDS - 5)
    harness.bus.publish_inference_node_state_changed.assert_awaited_once()
    [message] = harness.sent()
    assert message.console_log_follow_request.follow_until.ToDatetime(tzinfo=UTC) == renewed


async def test_renew_of_an_expired_follow_is_refused_and_moves_nothing(
    harness: FollowHarness,
) -> None:
    console_log_stream_id = (await _follow(harness))["console_log_stream_id"]
    expired_at = datetime.now(UTC) - timedelta(seconds=1)
    async with harness.sessions() as session:
        await session.execute(
            update(ConsoleLogFollowRow)
            .where(ConsoleLogFollowRow.console_log_stream_id == console_log_stream_id)
            .values(follow_until=expired_at)
        )
        await session.commit()

    response = await harness.client.post(
        "/api/v1/inference-services/replicas/renew-output-follow",
        json={"console_log_stream_id": console_log_stream_id},
    )

    assert response.status_code == 409
    detail = response.json()["detail"]
    assert detail == (
        "These live logs have ended. Open Live logs again to keep following the model."
    )
    assert_operator_words(detail)
    row = await harness.follow_row(console_log_stream_id)
    assert row is not None
    assert row.follow_until.replace(tzinfo=UTC) == expired_at


async def test_renew_of_a_stopped_follow_is_refused(harness: FollowHarness) -> None:
    console_log_stream_id = (await _follow(harness))["console_log_stream_id"]
    stopped = await harness.client.post(
        "/api/v1/inference-services/replicas/stop-output-follow",
        json={"console_log_stream_id": console_log_stream_id},
    )
    assert stopped.status_code == 200
    response = await harness.client.post(
        "/api/v1/inference-services/replicas/renew-output-follow",
        json={"console_log_stream_id": console_log_stream_id},
    )
    assert response.status_code == 409
    assert "Open Live logs again" in response.json()["detail"]


async def test_renew_keeps_following_while_the_node_has_sent_nothing_yet(
    harness: FollowHarness,
) -> None:
    """A follow whose node has sent no chunk yet is renewed like any other, long after
    it was opened, and the renewal sends the request again: a request the node did not
    receive (lost in a redial) is delivered by the next renewal, so a quiet engine or a
    lost request never closes the viewer's live logs."""
    console_log_stream_id = (await _follow(harness))["console_log_stream_id"]
    await _age_follow(harness, console_log_stream_id, 600)
    harness.hold_the_stream()
    harness.bus.reset_mock()

    response = await harness.client.post(
        "/api/v1/inference-services/replicas/renew-output-follow",
        json={"console_log_stream_id": console_log_stream_id},
    )

    assert response.status_code == 200, response.text
    row = await harness.follow_row(console_log_stream_id)
    assert row is not None and row.stopped_at is None
    [message] = harness.sent()
    assert message.console_log_follow_request.console_log_stream_id == console_log_stream_id


async def test_renew_of_an_unknown_follow_is_not_found(harness: FollowHarness) -> None:
    response = await harness.client.post(
        "/api/v1/inference-services/replicas/renew-output-follow",
        json={"console_log_stream_id": str(uuid.uuid4())},
    )
    assert response.status_code == 404
    detail = response.json()["detail"]
    assert "Open the live logs" in detail
    assert_operator_words(detail)


# ======================================================================
# stop-output-follow and who may act
# ======================================================================


async def test_stop_stamps_the_row_once_and_sends_the_stop(harness: FollowHarness) -> None:
    console_log_stream_id = (await _follow(harness))["console_log_stream_id"]
    harness.hold_the_stream()
    harness.bus.reset_mock()

    first = await harness.client.post(
        "/api/v1/inference-services/replicas/stop-output-follow",
        json={"console_log_stream_id": console_log_stream_id},
    )
    assert first.status_code == 200
    stopped_at = first.json()["stopped_at"]
    [message] = harness.sent()
    assert message.console_log_follow_stop.console_log_stream_id == console_log_stream_id
    harness.bus.publish_inference_node_state_changed.assert_awaited_once()

    again = await harness.client.post(
        "/api/v1/inference-services/replicas/stop-output-follow",
        json={"console_log_stream_id": console_log_stream_id},
    )
    assert again.status_code == 200
    assert again.json()["stopped_at"] == stopped_at
    assert harness.sent() == []


async def test_only_the_requesting_user_or_an_administrator_may_renew_or_stop(
    harness: FollowHarness,
) -> None:
    console_log_stream_id = (await _follow(harness))["console_log_stream_id"]
    harness.act_as(_user(harness.other_user_id, username="___probe___-other"))
    for path in ("renew-output-follow", "stop-output-follow"):
        response = await harness.client.post(
            f"/api/v1/inference-services/replicas/{path}",
            json={"console_log_stream_id": console_log_stream_id},
        )
        assert response.status_code == 403
        assert "another user" in response.json()["detail"]
        assert_operator_words(response.json()["detail"])
    harness.act_as(_user(uuid.uuid4(), role=Role.ADMINISTRATOR, username="___probe___-admin"))
    response = await harness.client.post(
        "/api/v1/inference-services/replicas/stop-output-follow",
        json={"console_log_stream_id": console_log_stream_id},
    )
    assert response.status_code == 200


async def test_the_commands_require_a_signed_in_user(harness: FollowHarness) -> None:
    del harness.app.dependency_overrides[require_user]
    response = await harness.client.post(
        "/api/v1/inference-services/replicas/follow-output",
        json={"inference_service_replica_id": REPLICA_ID},
    )
    assert response.status_code == 401


# ======================================================================
# The holder side, the reconnect resend, pruning
# ======================================================================


class _Sender:
    def __init__(self, connected: bool) -> None:
        self.connected = connected
        self.sent: list[ConsoleLogFollow] = []

    def has_connected_stream(self, inference_node_id: uuid.UUID) -> bool:
        return self.connected

    def send_console_log_follow(self, follow: ConsoleLogFollow, *, now: datetime) -> bool:
        self.sent.append(follow)
        return True


async def test_the_holding_instance_rereads_the_row_and_sends_it(harness: FollowHarness) -> None:
    console_log_stream_id = uuid.UUID((await _follow(harness))["console_log_stream_id"])
    holder = _Sender(connected=True)
    elsewhere = _Sender(connected=False)

    assert await forward_console_log_follow_change(
        harness.sessions,
        holder,
        inference_node_id=harness.inference_node_id,
        console_log_stream_id=console_log_stream_id,
    )
    assert not await forward_console_log_follow_change(
        harness.sessions,
        elsewhere,
        inference_node_id=harness.inference_node_id,
        console_log_stream_id=console_log_stream_id,
    )
    [follow] = holder.sent
    assert follow.console_log_stream_id == console_log_stream_id
    assert elsewhere.sent == []


async def test_the_service_sends_a_stop_for_a_stopped_or_expired_row(
    harness: FollowHarness,
) -> None:
    harness.hold_the_stream()
    now = datetime.now(UTC)
    expired = ConsoleLogFollow(
        console_log_stream_id=uuid.uuid4(),
        inference_node_id=harness.inference_node_id,
        inference_service_replica_id=REPLICA_ID,
        requested_by_user_id=harness.owner_id,
        created_at=now - timedelta(minutes=5),
        follow_until=now - timedelta(seconds=1),
        stopped_at=None,
    )
    assert harness.service.send_console_log_follow(expired, now=now)
    [message] = harness.sent()
    assert message.WhichOneof("payload") == "console_log_follow_stop"


async def test_the_forwarder_task_hands_follow_changes_to_the_holder(
    harness: FollowHarness,
) -> None:
    from control_plane import main
    from control_plane.notifications import InferenceNodeStateChangedNotification

    console_log_stream_id = uuid.UUID((await _follow(harness))["console_log_stream_id"])
    harness.hold_the_stream()
    notification = InferenceNodeStateChangedNotification(
        event_type=INFERENCE_NODE_CONSOLE_LOG_FOLLOW_CHANGED,
        inference_node_id=harness.inference_node_id,
        cp_backend_instance_id=uuid.uuid4(),
        observed_state_revision=None,
        desired_state_revision=None,
        published_at=datetime.now(UTC),
        console_log_stream_id=console_log_stream_id,
    )

    class _Bus:
        async def subscribe_to_inference_node_state_changes(self):
            yield notification
            raise asyncio.CancelledError

    with pytest.raises(asyncio.CancelledError):
        await main._forward_desired_state_revisions(
            _Bus(),  # type: ignore[arg-type]
            harness.service,
            harness.sessions,
        )
    [message] = harness.sent()
    assert message.console_log_follow_request.console_log_stream_id == str(
        console_log_stream_id
    )


async def test_a_reconnecting_stream_is_sent_every_live_follow(harness: FollowHarness) -> None:
    live = uuid.UUID((await _follow(harness))["console_log_stream_id"])
    stopped = (await _follow(harness))["console_log_stream_id"]
    await harness.client.post(
        "/api/v1/inference-services/replicas/stop-output-follow",
        json={"console_log_stream_id": stopped},
    )

    async def _reader(inference_node_id: uuid.UUID) -> list[ConsoleLogFollow]:
        async with harness.sessions() as session:
            return await live_console_log_follows_of_inference_node(
                session, inference_node_id, now=datetime.now(UTC)
            )

    service = InferenceManagementService(
        desired_state_builder=_DesiredStateBuilderStub(),
        live_console_log_follows_reader=_reader,
    )
    outbound: asyncio.Queue[pb.ControlPlaneMessage | None] = asyncio.Queue()
    await service._announce_initial_stream_state(
        _InboundStreamState(
            inference_node_hello=pb.NodeHello(inference_node_id=str(harness.inference_node_id)),
            inference_node_id=harness.inference_node_id,
            inference_node_session_id=uuid.uuid4(),
            outbound=outbound,
            inbound_payload_tasks=set(),
            session_lease_expires_at_monotonic=0.0,
        )
    )
    follow_requests = []
    while not outbound.empty():
        message = outbound.get_nowait()
        if message is not None and message.WhichOneof("payload") == "console_log_follow_request":
            follow_requests.append(message.console_log_follow_request)
    assert [request.console_log_stream_id for request in follow_requests] == [str(live)]


async def test_rows_are_pruned_an_hour_after_they_end(harness: FollowHarness) -> None:
    now = datetime.now(UTC)
    async with harness.sessions() as session:
        long_expired = await insert_console_log_follow(
            session,
            console_log_stream_id=uuid.uuid4(),
            inference_node_id=harness.inference_node_id,
            inference_service_replica_id=REPLICA_ID,
            requested_by_user_id=harness.owner_id,
            now=now - timedelta(hours=2),
        )
        long_stopped = await insert_console_log_follow(
            session,
            console_log_stream_id=uuid.uuid4(),
            inference_node_id=harness.inference_node_id,
            inference_service_replica_id=REPLICA_ID,
            requested_by_user_id=harness.owner_id,
            now=now - timedelta(minutes=30),
        )
        await session.execute(
            update(ConsoleLogFollowRow)
            .where(
                ConsoleLogFollowRow.console_log_stream_id
                == str(long_stopped.console_log_stream_id)
            )
            .values(stopped_at=now - timedelta(minutes=61), follow_until=now + timedelta(minutes=1))
        )
        recent = await insert_console_log_follow(
            session,
            console_log_stream_id=uuid.uuid4(),
            inference_node_id=harness.inference_node_id,
            inference_service_replica_id=REPLICA_ID,
            requested_by_user_id=harness.owner_id,
            now=now - timedelta(minutes=10),
        )
        await session.commit()
        pruned = await prune_console_log_follows(session, now=now)
        await session.commit()
        remaining = {
            row.console_log_stream_id
            for row in (await session.scalars(select(ConsoleLogFollowRow))).all()
        }
    assert pruned == 2
    assert remaining == {str(recent.console_log_stream_id)}
    assert str(long_expired.console_log_stream_id) not in remaining


# ======================================================================
# The archive routes
# ======================================================================


async def _archived_stream(harness: FollowHarness, data: bytes | None, reason: str | None = None) -> uuid.UUID:
    console_log_stream_id = uuid.uuid4()
    object_key = console_log_archive_object_key(console_log_stream_id)
    if data is not None:
        await harness.object_store.write_object(object_key, data)
    async with harness.sessions() as session:
        session.add(
            ConsoleLogStreamRow(
                console_log_stream_id=str(console_log_stream_id),
                inference_node_id=harness.inference_node_id,
                console_log_source="CONSOLE_LOG_SOURCE_INFERENCE_SERVICE_REPLICA_DEPLOYMENT",
                operation_reference="",
                started_at=datetime.now(UTC),
                finished_at=datetime.now(UTC),
                outcome="CONSOLE_LOG_STREAM_OUTCOME_FAILED",
                archive_object_key=object_key if data is not None else None,
                archive_byte_size=len(data) if data is not None else None,
                archive_sha256="a" * 64 if data is not None else None,
                archive_unavailable_reason=reason,
            )
        )
        await session.commit()
    return console_log_stream_id


async def test_read_archive_answers_the_whole_text_when_it_fits(harness: FollowHarness) -> None:
    data = b"first\nsecond\n"
    console_log_stream_id = await _archived_stream(harness, data)
    response = await harness.client.post(
        "/api/v1/logs/read-archive",
        json={"console_log_stream_id": str(console_log_stream_id)},
    )
    assert response.status_code == 200
    assert response.json() == {
        "console_log_stream_id": str(console_log_stream_id),
        "text": "first\nsecond\n",
        "truncated": False,
        "archive_byte_size": len(data),
    }


async def test_no_database_transaction_is_open_while_an_archive_is_read(
    harness: FollowHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    console_log_stream_id = await _archived_stream(harness, b"line\n")
    in_use: list[int] = []
    read_object_range = harness.object_store.read_object_range

    async def observed(*arguments) -> bytes:
        in_use.append(connections_in_use(harness.sessions.kw["bind"]))
        return await read_object_range(*arguments)

    monkeypatch.setattr(harness.object_store, "read_object_range", observed)
    response = await harness.client.post(
        "/api/v1/logs/read-archive",
        json={"console_log_stream_id": str(console_log_stream_id)},
    )
    assert response.status_code == 200
    assert in_use == [0]


async def test_read_archive_answers_the_end_and_says_what_was_left_out(
    harness: FollowHarness,
) -> None:
    line = b"x" * 99 + b"\n"
    data = line * (CONSOLE_LOG_ARCHIVE_READ_MAXIMUM_BYTES // len(line) + 50) + b"the end\n"
    console_log_stream_id = await _archived_stream(harness, data)
    response = await harness.client.post(
        "/api/v1/logs/read-archive",
        json={"console_log_stream_id": str(console_log_stream_id)},
    )
    body = response.json()
    assert body["truncated"] is True
    assert body["archive_byte_size"] == len(data)
    first_line, rest = body["text"].split("\n", 1)
    omitted = len(data) - CONSOLE_LOG_ARCHIVE_READ_MAXIMUM_BYTES
    assert f"The first {omitted} bytes" in first_line
    assert "download" in first_line
    assert rest.endswith("the end\n")
    assert len(rest.encode()) <= CONSOLE_LOG_ARCHIVE_READ_MAXIMUM_BYTES
    # Starts at a whole line.
    assert rest.startswith("x" * 99 + "\n")


async def test_read_archive_without_an_archive_says_why(harness: FollowHarness) -> None:
    reason = "It was removed to keep the newest 1000 console logs."
    console_log_stream_id = await _archived_stream(harness, None, reason)
    response = await harness.client.post(
        "/api/v1/logs/read-archive",
        json={"console_log_stream_id": str(console_log_stream_id)},
    )
    assert response.status_code == 404
    assert response.json()["detail"] == (
        f"The archived console log is not available: {reason}"
    )

    unknown = await harness.client.post(
        "/api/v1/logs/read-archive",
        json={"console_log_stream_id": str(uuid.uuid4())},
    )
    assert unknown.status_code == 404
    assert_operator_words(unknown.json()["detail"])

    pending = await _archived_stream(harness, None, None)
    response = await harness.client.post(
        "/api/v1/logs/read-archive",
        json={"console_log_stream_id": str(pending)},
    )
    assert response.status_code == 404
    assert "try again once the run has finished" in response.json()["detail"]


async def test_download_archive_streams_the_whole_file(harness: FollowHarness) -> None:
    data = b"line\n" * 300_000
    console_log_stream_id = await _archived_stream(harness, data)
    response = await harness.client.get(
        "/api/v1/logs/download-archive",
        params={"console_log_stream_id": str(console_log_stream_id)},
    )
    assert response.status_code == 200
    assert response.content == data
    assert response.headers["content-type"].startswith("text/plain")
    assert (
        f'filename="console-log-{console_log_stream_id}.log"'
        in response.headers["content-disposition"]
    )


async def test_no_database_transaction_is_open_while_an_archive_downloads(
    harness: FollowHarness, monkeypatch: pytest.MonkeyPatch
) -> None:
    console_log_stream_id = await _archived_stream(harness, b"line\n" * 300_000)
    in_use: list[int] = []
    open_object = harness.object_store.open_object

    async def observed(key: str):
        async for chunk in open_object(key):
            in_use.append(connections_in_use(harness.sessions.kw["bind"]))
            yield chunk

    monkeypatch.setattr(harness.object_store, "open_object", observed)
    response = await harness.client.get(
        "/api/v1/logs/download-archive",
        params={"console_log_stream_id": str(console_log_stream_id)},
    )
    assert response.status_code == 200
    assert in_use and set(in_use) == {0}


async def test_download_of_a_missing_object_is_an_operator_worded_404(
    harness: FollowHarness,
) -> None:
    console_log_stream_id = await _archived_stream(harness, b"abc")
    await harness.object_store.delete_prefix("console-log-archives/")
    response = await harness.client.get(
        "/api/v1/logs/download-archive",
        params={"console_log_stream_id": str(console_log_stream_id)},
    )
    assert response.status_code == 404
    assert "no longer in object storage" in response.json()["detail"]


async def test_the_archive_routes_require_a_signed_in_user(harness: FollowHarness) -> None:
    del harness.app.dependency_overrides[require_user]
    response = await harness.client.post(
        "/api/v1/logs/read-archive",
        json={"console_log_stream_id": str(uuid.uuid4())},
    )
    assert response.status_code == 401
