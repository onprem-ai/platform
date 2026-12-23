import asyncio
import uuid
from collections.abc import AsyncIterator
from unittest.mock import AsyncMock

import pytest
from grpc import aio

from control_plane.config import Settings, settings
from control_plane.management import InferenceManagementService, _InboundStreamState
from onprem_ai.platform.v1 import inference_management_pb2 as pb


def test_default_telemetry_liveness_and_durable_lease_intervals() -> None:
    configured_settings = Settings()
    assert configured_settings.inference_node_reconnecting_after_seconds == 10
    assert configured_settings.inference_node_session_lease_renewal_seconds_left == 30
    assert configured_settings.inference_node_session_lease_duration_seconds == 60


async def _messages(*messages: pb.InferenceNodeMessage) -> AsyncIterator[pb.InferenceNodeMessage]:
    for message in messages:
        yield message


class _ContextStub:
    async def abort(self, code, detail) -> None:
        raise RuntimeError(f"unexpected abort {code}: {detail}")

    def invocation_metadata(self) -> list[tuple[str, str]]:
        # What the edge proxy forwards with every call: the node's address.
        return [("x-forwarded-for", "192.0.2.10")]


class _DesiredStateBuilderStub:
    """In-memory stand-in for DesiredStateBuilder; builds a connections-only state."""

    def __init__(self, revision: int = 7) -> None:
        self.revision = revision
        self.build_calls: list[tuple[uuid.UUID, bool]] = []
        self.metrics_forwarding_enabled = False

    async def current_revision(self, inference_node_id: uuid.UUID) -> int:
        return self.revision

    async def build(
        self, inference_node_id: uuid.UUID, *, force_new_revision: bool = False
    ) -> pb.DesiredState:
        self.build_calls.append((inference_node_id, force_new_revision))
        if force_new_revision:
            self.revision += 1
        desired_state = pb.DesiredState(
            inference_node_id=str(inference_node_id),
            desired_state_revision=self.revision,
            connections=pb.ConnectionSpec(
                metrics_forwarding_enabled=self.metrics_forwarding_enabled
            ),
        )
        desired_state.created_at.GetCurrentTime()
        return desired_state


@pytest.mark.asyncio
async def test_telemetry_is_liveness_and_checkpoints_lease_only_at_interval(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    inference_node_id = str(uuid.uuid4())
    registry = AsyncMock()
    registry.checkpoint_session_lease.return_value = True
    telemetry_cache = AsyncMock()
    service = InferenceManagementService(
        inference_node_registry=registry,
        desired_state_builder=_DesiredStateBuilderStub(),
        inference_node_telemetry_cache=telemetry_cache,
    )
    monkeypatch.setattr(settings, "inference_node_session_lease_duration_seconds", 0.02)
    monkeypatch.setattr(
        settings,
        "inference_node_session_lease_renewal_seconds_left",
        0.01,
    )

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=inference_node_id, boot_id="boot-1")
        )
        yield pb.InferenceNodeMessage(
            telemetry=pb.NodeTelemetry(inference_node_id=inference_node_id)
        )
        await asyncio.sleep(0.02)
        yield pb.InferenceNodeMessage(
            telemetry=pb.NodeTelemetry(inference_node_id=inference_node_id)
        )

    responses = [response async for response in service.Connect(messages(), _ContextStub())]

    assert len(responses) == 2  # ControlHello and DesiredState; telemetry has no echo.
    assert telemetry_cache.store_latest_telemetry.await_count == 2
    registry.checkpoint_session_lease.assert_awaited_once()
    registry.end_session.assert_awaited_once()


@pytest.mark.asyncio
async def test_connected_node_receives_its_connections_in_complete_desired_state(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    builder = _DesiredStateBuilderStub(7)
    builder.metrics_forwarding_enabled = True
    service = InferenceManagementService(desired_state_builder=builder)
    request = _messages(
        pb.InferenceNodeMessage(
            hello=pb.NodeHello(
                inference_node_id="f1ff3c16-cd5b-460d-8816-e3cb9a15a18b",
                boot_id="boot-1",
            )
        )
    )

    responses = [response async for response in service.Connect(request, _ContextStub())]

    assert responses[0].hello.desired_state_revision == 7
    desired_state = responses[1].desired_state
    assert desired_state.desired_state_revision == 7
    assert desired_state.inference_node_id == "f1ff3c16-cd5b-460d-8816-e3cb9a15a18b"
    assert desired_state.connections.metrics_forwarding_enabled is True


@pytest.mark.asyncio
async def test_push_desired_state_reaches_connected_stream_and_session_ends_once() -> None:
    inference_node_id = uuid.uuid4()
    registry = AsyncMock()
    builder = _DesiredStateBuilderStub(3)
    service = InferenceManagementService(
        inference_node_registry=registry, desired_state_builder=builder
    )
    node_keeps_stream_open = asyncio.Event()

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
        )
        await node_keeps_stream_open.wait()

    responses: list[pb.ControlPlaneMessage] = []

    async def consume() -> None:
        async for response in service.Connect(messages(), _ContextStub()):
            responses.append(response)

    consumer = asyncio.create_task(consume())
    for _ in range(50):
        if len(responses) >= 2:
            break
        await asyncio.sleep(0.01)
    assert responses[0].hello.desired_state_revision == 3
    assert responses[1].desired_state.desired_state_revision == 3
    assert service.has_connected_stream(inference_node_id)

    assert await service.push_desired_state(inference_node_id, force_new_revision=True)
    for _ in range(50):
        if len(responses) >= 3:
            break
        await asyncio.sleep(0.01)
    assert responses[2].desired_state.desired_state_revision == 4
    assert builder.build_calls == [(inference_node_id, False), (inference_node_id, True)]
    registry.end_session.assert_not_awaited()

    node_keeps_stream_open.set()
    await asyncio.wait_for(consumer, timeout=2)
    assert not service.has_connected_stream(inference_node_id)
    registry.end_session.assert_awaited_once()
    assert not await service.push_desired_state(inference_node_id)  # built, nobody connected


@pytest.mark.asyncio
async def test_abort_in_inbound_loop_ends_stream_and_session_once() -> None:
    inference_node_id = uuid.uuid4()
    registry = AsyncMock()
    service = InferenceManagementService(
        inference_node_registry=registry, desired_state_builder=_DesiredStateBuilderStub()
    )

    class AbortingContext:
        # A real grpc.aio context raises AbortError after setting the status; the
        # stream's error boundary lets it through as the stream's chosen end.
        details: str = ""

        async def abort(self, code, detail) -> None:
            self.details = f"{code}: {detail}"
            raise aio.AbortError()

        def invocation_metadata(self) -> list[tuple[str, str]]:
            # What the edge proxy forwards with every call: the node's address.
            return [("x-forwarded-for", "192.0.2.10")]

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=str(inference_node_id), boot_id="boot-1")
        )
        yield pb.InferenceNodeMessage(
            telemetry=pb.NodeTelemetry(inference_node_id=str(uuid.uuid4()))
        )
        await asyncio.sleep(10)

    context = AbortingContext()
    with pytest.raises(aio.AbortError):
        async for _response in service.Connect(messages(), context):
            pass
    assert "does not match this inference-node session" in context.details
    registry.end_session.assert_awaited_once()
    # A handler's own abort is the stream's chosen end, not a failure: the session ends
    # as closed, with no error report behind it.
    assert registry.end_session.await_args.kwargs["end_reason"] == "stream_closed"
    assert not service.has_connected_stream(inference_node_id)


class _ModelStorageBrokerStub:
    """Answers every request with a fixed access grant after ``release`` is set."""

    def __init__(self) -> None:
        self.release = asyncio.Event()
        self.release.set()
        self.served: list[str] = []
        self.cancelled: list[str] = []

    async def serve(self, request: pb.ModelStorageRequest) -> pb.ModelStorageResponse:
        self.served.append(request.request_id)
        try:
            await self.release.wait()
        except asyncio.CancelledError:
            self.cancelled.append(request.request_id)
            raise
        return pb.ModelStorageResponse(
            request_id=request.request_id,
            access=pb.ModelStorageAccess(
                relative_path=request.access.relative_path,
                url="https://storage.example/signed?sig=abc",
                size_bytes=42,
            ),
        )


def _model_storage_access_request(request_id: str) -> pb.InferenceNodeMessage:
    return pb.InferenceNodeMessage(
        model_storage_request=pb.ModelStorageRequest(
            request_id=request_id,
            access=pb.ModelStorageAccessRequest(
                directory_name="llama-3", relative_path="config.json"
            ),
        )
    )


@pytest.mark.asyncio
async def test_model_storage_request_is_answered_on_the_stream_without_blocking_inbound() -> None:
    inference_node_id = str(uuid.uuid4())
    broker = _ModelStorageBrokerStub()
    broker.release.clear()
    telemetry_cache = AsyncMock()
    service = InferenceManagementService(
        desired_state_builder=_DesiredStateBuilderStub(),
        inference_node_telemetry_cache=telemetry_cache,
        model_storage_broker=broker,
    )
    node_keeps_stream_open = asyncio.Event()

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=inference_node_id, boot_id="boot-1")
        )
        yield _model_storage_access_request("req-slow")
        yield pb.InferenceNodeMessage(
            telemetry=pb.NodeTelemetry(inference_node_id=inference_node_id)
        )
        await node_keeps_stream_open.wait()

    responses: list[pb.ControlPlaneMessage] = []

    async def consume() -> None:
        async for response in service.Connect(messages(), _ContextStub()):
            responses.append(response)

    consumer = asyncio.create_task(consume())
    for _ in range(50):
        if telemetry_cache.store_latest_telemetry.await_count == 1 and broker.served:
            break
        await asyncio.sleep(0.01)
    # Telemetry was processed while the license-server round trip is still pending.
    assert telemetry_cache.store_latest_telemetry.await_count == 1
    assert broker.served == ["req-slow"]
    assert [m.WhichOneof("payload") for m in responses] == ["hello", "desired_state"]

    broker.release.set()
    for _ in range(50):
        if len(responses) >= 3:
            break
        await asyncio.sleep(0.01)
    assert responses[2].WhichOneof("payload") == "model_storage_response"
    assert responses[2].model_storage_response.request_id == "req-slow"
    assert responses[2].model_storage_response.access.relative_path == "config.json"
    assert responses[2].model_storage_response.access.size_bytes == 42
    assert responses[2].message_id
    assert responses[2].sent_at.seconds > 0

    node_keeps_stream_open.set()
    await asyncio.wait_for(consumer, timeout=2)


@pytest.mark.asyncio
async def test_model_storage_request_without_broker_is_answered_unavailable() -> None:
    inference_node_id = str(uuid.uuid4())
    service = InferenceManagementService(desired_state_builder=_DesiredStateBuilderStub())
    node_keeps_stream_open = asyncio.Event()

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=inference_node_id, boot_id="boot-1")
        )
        yield _model_storage_access_request("req-1")
        yield pb.InferenceNodeMessage(
            model_storage_request=pb.ModelStorageRequest(
                access=pb.ModelStorageAccessRequest(
                    directory_name="llama-3", relative_path="config.json"
                )
            )
        )
        await node_keeps_stream_open.wait()

    responses: list[pb.ControlPlaneMessage] = []

    async def consume() -> None:
        async for response in service.Connect(messages(), _ContextStub()):
            responses.append(response)

    consumer = asyncio.create_task(consume())
    for _ in range(50):
        if len(responses) >= 4:
            break
        await asyncio.sleep(0.01)
    node_keeps_stream_open.set()
    await asyncio.wait_for(consumer, timeout=2)

    storage_responses = {
        m.model_storage_response.request_id: m.model_storage_response
        for m in responses
        if m.WhichOneof("payload") == "model_storage_response"
    }
    assert set(storage_responses) == {"req-1", ""}
    unavailable = storage_responses["req-1"].error
    assert unavailable.code == "model-storage-broker-unavailable"
    assert unavailable.retryable is True
    assert "no model storage broker" in unavailable.message
    empty_request_id = storage_responses[""].error
    assert empty_request_id.code == "invalid-model-storage-request"
    assert empty_request_id.retryable is False
    assert "request_id must not be empty" in empty_request_id.message


@pytest.mark.asyncio
async def test_pending_model_storage_requests_are_cancelled_when_stream_ends() -> None:
    inference_node_id = str(uuid.uuid4())
    broker = _ModelStorageBrokerStub()
    broker.release.clear()  # never released: the license server hangs
    service = InferenceManagementService(
        desired_state_builder=_DesiredStateBuilderStub(), model_storage_broker=broker
    )
    node_closes_stream = asyncio.Event()

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=inference_node_id, boot_id="boot-1")
        )
        yield _model_storage_access_request("req-hanging")
        await node_closes_stream.wait()

    async def consume() -> list[pb.ControlPlaneMessage]:
        return [response async for response in service.Connect(messages(), _ContextStub())]

    consumer = asyncio.create_task(consume())
    for _ in range(50):
        if broker.served:
            break
        await asyncio.sleep(0.01)
    assert broker.served == ["req-hanging"]
    node_closes_stream.set()

    responses = await asyncio.wait_for(consumer, timeout=2)

    assert broker.cancelled == ["req-hanging"]
    assert [m.WhichOneof("payload") for m in responses] == ["hello", "desired_state"]
    assert not service.has_connected_stream(uuid.UUID(inference_node_id))


@pytest.mark.asyncio
async def test_a_payload_the_control_plane_cannot_process_leaves_the_stream_open(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """One malformed or unexpected payload must cost that payload, not the node's
    management stream: the complete reason is logged and the next message is processed."""
    import logging

    inference_node_id = str(uuid.uuid4())
    registry = AsyncMock()
    registry.record_snapshot.side_effect = RuntimeError("snapshot ingest defect")
    service = InferenceManagementService(
        inference_node_registry=registry, desired_state_builder=_DesiredStateBuilderStub()
    )

    async def messages() -> AsyncIterator[pb.InferenceNodeMessage]:
        yield pb.InferenceNodeMessage(
            hello=pb.NodeHello(inference_node_id=inference_node_id, boot_id="boot-1")
        )
        yield pb.InferenceNodeMessage(
            snapshot=pb.NodeSnapshot(snapshot_id="s1", inference_node_id=inference_node_id)
        )
        yield pb.InferenceNodeMessage(
            desired_state_result=pb.DesiredStateResult(
                desired_state_revision=7, state=pb.APPLY_STATE_APPLIED
            )
        )

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        responses = [response async for response in service.Connect(messages(), _ContextStub())]

    assert len(responses) == 2  # ControlHello and DesiredState
    # The message after the failing one was still processed.
    registry.record_desired_state_result.assert_awaited_once()
    registry.end_session.assert_awaited_once()
    logged = " ".join(record.getMessage() for record in caplog.records)
    assert "RuntimeError" in logged
    assert "snapshot ingest defect" in logged
    assert "snapshot" in logged
    assert inference_node_id in logged


class TestExtractedHandlers:
    """The split-out payload handlers, called directly: each one testable
    without a stream, a gRPC context, or a running loop around it."""

    @staticmethod
    def _service() -> tuple[InferenceManagementService, AsyncMock]:
        registry = AsyncMock()
        service = InferenceManagementService(
            inference_node_registry=registry,
            desired_state_builder=_DesiredStateBuilderStub(),
        )
        return service, registry

    @staticmethod
    def _state() -> _InboundStreamState:
        return _InboundStreamState(
            inference_node_hello=pb.NodeHello(inference_node_id="11111111-1111-1111-1111-111111111111"),
            inference_node_id=uuid.UUID("11111111-1111-1111-1111-111111111111"),
            inference_node_session_id=uuid.UUID("22222222-2222-2222-2222-222222222222"),
            outbound=asyncio.Queue(),
            inbound_payload_tasks=set(),
            session_lease_expires_at_monotonic=0.0,
        )

    async def test_the_session_lease_renews_only_when_due(self) -> None:
        service, registry = self._service()
        state = self._state()

        class _ContextStub:
            async def abort(self, *_args: object, **_kwargs: object) -> None:
                raise AssertionError("a healthy lease must never abort")

        # Not due: the deadline sits far in the future.
        state.session_lease_expires_at_monotonic = (
            asyncio.get_running_loop().time() + 3600.0
        )
        await service._renew_session_lease_if_due(_ContextStub(), state)
        registry.checkpoint_session_lease.assert_not_awaited()

        # Due: the checkpoint runs and the deadline moves by the lease duration.
        state.session_lease_expires_at_monotonic = asyncio.get_running_loop().time()
        await service._renew_session_lease_if_due(_ContextStub(), state)
        registry.checkpoint_session_lease.assert_awaited_once()
        assert state.session_lease_expires_at_monotonic > asyncio.get_running_loop().time()

    async def test_the_snapshot_handler_records_and_latches(self) -> None:
        service, registry = self._service()
        state = self._state()
        snapshot = pb.NodeSnapshot(
            inference_node_id="11111111-1111-1111-1111-111111111111",
            snapshot_id="snapshot-1",
        )
        message = pb.InferenceNodeMessage(snapshot=snapshot)

        await service._receive_snapshot(message, state)

        registry.record_snapshot.assert_awaited_once()
        assert service.last_snapshot is not None
        assert service.last_snapshot.snapshot_id == "snapshot-1"
        assert service.snapshot_received.is_set()


class _OneRevisionBuilder:
    async def build(self, inference_node_id: uuid.UUID, **_kwargs) -> pb.DesiredState:
        return pb.DesiredState(inference_node_id=str(inference_node_id), desired_state_revision=1)


async def _opening_messages(topology: pb.ControlPlaneTopology) -> list[str]:
    async def read_topology() -> pb.ControlPlaneTopology:
        return topology

    service = InferenceManagementService(
        desired_state_builder=_OneRevisionBuilder(),
        control_plane_topology_reader=read_topology,
    )
    outbound: asyncio.Queue[pb.ControlPlaneMessage | None] = asyncio.Queue()
    inference_node_id = uuid.uuid4()
    await service._announce_initial_stream_state(
        _InboundStreamState(
            inference_node_hello=pb.NodeHello(inference_node_id=str(inference_node_id)),
            inference_node_id=inference_node_id,
            inference_node_session_id=uuid.uuid4(),
            outbound=outbound,
            inbound_payload_tasks=set(),
            session_lease_expires_at_monotonic=0.0,
        )
    )
    kinds = []
    while not outbound.empty():
        message = outbound.get_nowait()
        if message is not None:
            kinds.append(message.WhichOneof("payload"))
    return kinds


@pytest.mark.asyncio
async def test_a_topology_without_an_enabled_address_is_not_sent() -> None:
    """A fresh install stores no address for inference nodes yet: its topology
    announces none, which the node refuses (it keeps the last usable list), and every
    stream of the fresh install ended the moment it opened. Only a topology with an
    address to connect to is sent."""
    empty = pb.ControlPlaneTopology(topology_revision=0)
    disabled = pb.ControlPlaneTopology(
        topology_revision=2,
        endpoints=[
            pb.ControlPlaneEndpoint(
                control_plane_node_id=str(uuid.uuid4()),
                address="192.0.2.10",
                management_port=443,
                enabled=False,
            )
        ],
    )
    announced = pb.ControlPlaneTopology(
        topology_revision=3,
        endpoints=[
            pb.ControlPlaneEndpoint(
                control_plane_node_id=str(uuid.uuid4()),
                address="192.0.2.10",
                management_port=443,
                enabled=True,
            )
        ],
    )
    assert "topology" not in await _opening_messages(empty)
    assert "topology" not in await _opening_messages(disabled)
    assert await _opening_messages(announced) == ["hello", "topology", "desired_state"]


@pytest.mark.asyncio
async def test_a_desired_state_push_carries_the_topology_so_a_connected_node_learns_an_address_change() -> None:
    """An address change keeps the previous address until every inference node reaches
    the new one, so a node whose stream stays up must learn the new address without a
    reconnect: every desired state push sends the topology before the desired state."""
    topology = pb.ControlPlaneTopology(
        topology_revision=4,
        endpoints=[
            pb.ControlPlaneEndpoint(
                control_plane_node_id=str(uuid.uuid4()),
                address=address,
                management_port=443,
                enabled=True,
            )
            for address in ("192.0.2.10", "192.0.2.20")
        ],
    )

    async def read_topology() -> pb.ControlPlaneTopology:
        return topology

    service = InferenceManagementService(
        desired_state_builder=_OneRevisionBuilder(),
        control_plane_topology_reader=read_topology,
    )
    inference_node_id = uuid.uuid4()
    outbound: asyncio.Queue[pb.ControlPlaneMessage | None] = asyncio.Queue()
    service._connected_streams[inference_node_id] = outbound

    assert await service.push_desired_state(inference_node_id) is True

    sent = []
    while not outbound.empty():
        message = outbound.get_nowait()
        if message is not None:
            sent.append(message)
    assert [message.WhichOneof("payload") for message in sent] == ["topology", "desired_state"]
    assert sent[0].topology == topology
