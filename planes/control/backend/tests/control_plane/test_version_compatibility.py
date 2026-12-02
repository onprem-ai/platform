"""Version compatibility between inference nodes and the control plane, by major version
(docs/architecture/inference-mesh-connectivity.md, Version compatibility; issue #97).

Pinned here, end to end through the real registry, the real desired-state builder and
the node list the Servers page reads:
- same major, any minor or patch: connects normally and receives its desired state;
- an older major connects in update_required: it receives no desired state that would
  replace what it runs, only the pin-only kind and only after an operator requested an
  update; it is no deploy target; its card names the update and where to start it;
- a node the release server says is reinstalled reads the release server's reason;
- the next compatible hello clears update_required;
- a newer major is refused with the reason and the next step (update the control
  plane), a never-seen node is registered so its card shows the attempt, and no error
  report is written;
- no internal name reaches operator text, and no "v1" label remains.
"""

import asyncio
import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime
from pathlib import Path
from unittest.mock import patch

import grpc
import pytest
from grpc import aio
from sqlalchemy import select

from control_plane import management as management_module
from control_plane.desired_state import DesiredStateBuilder
from control_plane.error_reports.rings import (
    ApiAccessRing,
    ConnectionMessageRing,
    LogRingHandler,
    MetricsSampleRing,
)
from control_plane.error_reports.seed import configure_error_reports, drain_seed_tasks
from control_plane.error_reports.store import list_error_reports
from control_plane.inference_nodes import InferenceNodeRegistry, read_inference_nodes
from control_plane.inference_services import (
    _inference_node_unusable_reasons,
    _require_deployable_inference_node,
)
from control_plane.management import InferenceManagementService
from control_plane.models import (
    DesiredInferenceNodeLifecycleManagerReleaseRow,
    DesiredInferenceNodeModelImageRow,
    InferenceNodeRow,
    InferenceNodeSessionRow,
)
from control_plane.package_store import MemoryPackageStore
from control_plane.software_updates.compatibility import (
    CONTROL_PLANE_UPDATE_REQUIRED_CODE,
    VersionCompatibility,
    judge_version_compatibility,
    update_required_reason,
    update_required_refusal,
)
from control_plane.config import settings
from control_plane.software_updates.release_version import ReleaseVersion
from control_plane.software_updates.update_api import GetNextUpdateAnswer
from fastapi import HTTPException
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_inference_node_gpu_attributes import (
    _control_plane_backend_instance,
)

#: Engineering vocabulary that must never reach an operator (CLAUDE.md, error
#: classification and naming).
INTERNAL_VOCABULARY = (
    "contract",
    "management stream",
    "handshake",
    "quarantine",
    "lifecycle manager",
    "desired state",
)

CONTROL_PLANE_VERSION = "5.2.0"
MANIFEST_SHA256 = "a" * 64


def _assert_operator_language(text: str) -> None:
    lowered = text.lower()
    for term in INTERNAL_VOCABULARY:
        assert term not in lowered, f"{term!r} reached the operator: {text}"


class _RecordingContext:
    """A grpc.aio context: abort records the status and raises AbortError, as grpc
    does."""

    def __init__(self) -> None:
        self.code: grpc.StatusCode | None = None
        self.details = ""
        self.trailing_metadata: object = None

    async def abort(self, code: grpc.StatusCode, details: str = "", trailing_metadata=None) -> None:
        self.code = code
        self.details = details
        self.trailing_metadata = trailing_metadata
        raise aio.AbortError()

    def invocation_metadata(self) -> list[tuple[str, str]]:
        return [("x-forwarded-for", "192.0.2.10")]


@pytest.fixture
async def environment(tmp_path: Path):
    engine, sessions = await create_sqlite_sessions(tmp_path / "compatibility.sqlite")
    control_plane_node_id, cp_backend_instance_id = await _control_plane_backend_instance(
        sessions
    )

    async def _no_collection(error_report_id: str) -> None:
        del error_report_id

    # The control plane runs CONTROL_PLANE_VERSION, for every module that asks: the
    # desired state sends only a pin of the control plane's own release.
    installed_release = tmp_path / "___probe___-installed-release.json"
    installed_release.write_text(f'{{"release": "{CONTROL_PLANE_VERSION}"}}', encoding="utf-8")
    configure_error_reports(
        database_sessions=sessions,
        log_ring=LogRingHandler(),
        metrics_ring=MetricsSampleRing(),
        api_access_ring=ApiAccessRing(),
        connection_message_ring=ConnectionMessageRing(),
        package_store=MemoryPackageStore(),
        collector_spawner=_no_collection,
    )
    with (
        patch.object(management_module.settings, "control_plane_node_id", control_plane_node_id),
        patch.object(
            management_module.settings, "cp_backend_instance_id", cp_backend_instance_id
        ),
        patch.object(settings, "installed_release_file", str(installed_release)),
    ):
        yield sessions
    configure_error_reports()
    await engine.dispose()


def _service(sessions) -> InferenceManagementService:
    return InferenceManagementService(
        inference_node_registry=InferenceNodeRegistry(sessions),
        desired_state_builder=DesiredStateBuilder(sessions),
        control_plane_version=CONTROL_PLANE_VERSION,
    )


def _hello(inference_node_id: uuid.UUID, version: str) -> pb.InferenceNodeMessage:
    return pb.InferenceNodeMessage(
        hello=pb.NodeHello(
            inference_node_id=str(inference_node_id),
            boot_id="boot-1",
            lifecycle_manager_version=version,
            capabilities=pb.NodeCapabilities(
                hostname="gpu-7", execution_class=pb.EXECUTION_CLASS_CONTAINER
            ),
        )
    )


class _Connection:
    """One node's stream held open: the messages the control plane sent, and a gate
    that ends the node's side when the test is done."""

    def __init__(self, service: InferenceManagementService, hello: pb.InferenceNodeMessage):
        self.service = service
        self.hello = hello
        self.sent: list[pb.ControlPlaneMessage] = []
        self.context = _RecordingContext()
        self._close = asyncio.Event()
        self._task: asyncio.Task[None] | None = None
        self.opened = asyncio.Event()

    async def _inbound(self) -> AsyncIterator[pb.InferenceNodeMessage]:
        yield self.hello
        await self._close.wait()

    async def _run(self) -> None:
        try:
            async for message in self.service.Connect(self._inbound(), self.context):
                self.sent.append(message)
                if message.WhichOneof("payload") == "hello":
                    self.opened.set()
        except aio.AbortError:
            pass
        finally:
            self.opened.set()

    async def __aenter__(self) -> "_Connection":
        self._task = asyncio.create_task(self._run())
        await self.opened.wait()
        # The opening messages are queued together right after the hello; one turn of
        # the loop per queued message lets the generator yield them.
        for _ in range(10):
            await asyncio.sleep(0)
        return self

    async def __aexit__(self, *exc_info: object) -> None:
        self._close.set()
        assert self._task is not None
        await self._task

    def payloads(self, kind: str) -> list[pb.ControlPlaneMessage]:
        return [message for message in self.sent if message.WhichOneof("payload") == kind]


async def _add_desired_model_image(sessions, inference_node_id: uuid.UUID) -> None:
    """Something the node runs: a desired state would carry it, and a desired state
    without it would remove it."""
    async with sessions() as session:
        session.add(
            DesiredInferenceNodeModelImageRow(
                inference_node_id=inference_node_id,
                model_image_id="vllm/vllm-openai:v0.19.1",
                image_reference="vllm/vllm-openai:v0.19.1",
                expected_digest="sha256:" + "b" * 64,
                retention_policy="RETENTION_POLICY_RETAIN",
                requested_at=datetime.now(UTC),
            )
        )
        await session.commit()


async def _pin(sessions, inference_node_id: uuid.UUID, version: str) -> None:
    async with sessions() as session:
        session.add(
            DesiredInferenceNodeLifecycleManagerReleaseRow(
                inference_node_id=inference_node_id,
                version=version,
                manifest_sha256=MANIFEST_SHA256,
                requested_at=datetime.now(UTC),
                requested_by_user_id=None,
            )
        )
        await session.commit()


# --- The decision ---------------------------------------------------------------------


@pytest.mark.parametrize(
    ("node", "control_plane", "verdict"),
    [
        ("5.0.0", "5.2.0", VersionCompatibility.COMPATIBLE),
        ("5.9.3", "5.2.0", VersionCompatibility.COMPATIBLE),
        ("5.2.0-rc.3", "5.2.0", VersionCompatibility.COMPATIBLE),
        ("4.9.0", "5.2.0", VersionCompatibility.UPDATE_REQUIRED),
        ("3.0.0", "5.2.0", VersionCompatibility.UPDATE_REQUIRED),
        ("6.0.0", "5.2.0", VersionCompatibility.CONTROL_PLANE_UPDATE_REQUIRED),
        ("6.0.0-rc.1", "5.2.0", VersionCompatibility.CONTROL_PLANE_UPDATE_REQUIRED),
        # Development builds: the release they were built from decides.
        ("5.2.0-dirty", "5.2.0-1a2b3c4", VersionCompatibility.COMPATIBLE),
        ("4.3.0-dirty", "5.0.0", VersionCompatibility.UPDATE_REQUIRED),
        # A version that names no release is not judged.
        ("test", "5.2.0", VersionCompatibility.COMPATIBLE),
        ("5.2.0", "unknown", VersionCompatibility.COMPATIBLE),
    ],
)
def test_compatibility_is_decided_by_the_major_version(
    node: str, control_plane: str, verdict: VersionCompatibility
) -> None:
    assert judge_version_compatibility(node, control_plane) == verdict


NODE_ID = "___probe___-gpu-7-id"


def _answer(update_method: str | None, reason_message: str | None = None) -> GetNextUpdateAnswer:
    """The release server's answer for gpu-7: the control plane's release, and how."""
    return GetNextUpdateAnswer.model_validate(
        {
            "newest_release": "5.2.0",
            "inference_nodes": [
                {
                    "machine_id": NODE_ID,
                    "next_release": "5.2.0",
                    "update_method": update_method,
                    "reason": (
                        None
                        if reason_message is None
                        else {"code": "___probe___-code", "message": reason_message}
                    ),
                }
            ],
        }
    )


def test_the_update_required_sentence_names_the_update_and_where_to_start_it() -> None:
    target, refusal = update_required_refusal(NODE_ID, "5.2.0", None)
    sentence = update_required_reason("gpu-7", "4.4.0", "5.2.0", target, refusal)
    assert refusal is None
    assert sentence == (
        "Update required: inference node gpu-7 runs 4.4.0, which is too old for this "
        "control plane (5.2.0). Its models keep running and serving, but the control plane "
        "changes nothing on it until it is updated. Update it from Servers: open the node's "
        "menu and choose Software update to 5.2.0."
    )
    _assert_operator_language(sentence)


@pytest.mark.parametrize(
    "answer",
    [None, _answer("in-place"), _answer("in-place-with-maintenance", "___probe___ models stop")],
    ids=["no-answer-read-yet", "in-place", "in-place-with-maintenance"],
)
def test_an_update_in_place_keeps_the_software_update_step(answer) -> None:
    """The target is always the control plane's own release; no rule of this platform
    turns an update into a reinstall."""
    target, refusal = update_required_refusal(NODE_ID, "5.2.0", answer)
    assert target == ReleaseVersion(exact="5.2.0")
    assert refusal is None


def test_a_node_the_answer_does_not_name_keeps_the_software_update_step() -> None:
    target, refusal = update_required_refusal("___probe___-another-node", "5.2.0", _answer("reinstall", "x"))
    assert target == ReleaseVersion(exact="5.2.0")
    assert refusal is None


@pytest.mark.parametrize("update_method", ["reinstall", "___probe___-unknown-method"])
def test_a_reinstall_answer_replaces_the_update_step_with_its_reason(update_method: str) -> None:
    """The release server says the node is reinstalled (an unknown method reads as a
    reinstall): its reason replaces the software update step on the card."""
    reason_message = (
        "___probe___ Releases before 4.4.0 cannot update in place. Run the install command "
        "from Servers, Add Inference Node on that machine."
    )
    target, refusal = update_required_refusal(
        NODE_ID, "5.2.0", _answer(update_method, reason_message)
    )
    assert target == ReleaseVersion(exact="5.2.0")
    assert refusal == reason_message
    sentence = update_required_reason("gpu-7", "4.3.0", "5.2.0", target, refusal)
    assert reason_message in sentence
    assert "choose Software update" not in sentence


def test_a_development_build_control_plane_names_no_target() -> None:
    target, refusal = update_required_refusal(NODE_ID, "___probe___-development", _answer("in-place"))
    assert (target, refusal) == (None, None)


# --- Same major ------------------------------------------------------------------------


async def test_same_major_with_different_minors_connects_normally(environment) -> None:
    sessions = environment
    inference_node_id = uuid.uuid4()
    async with _Connection(_service(sessions), _hello(inference_node_id, "5.0.1")) as connection:
        [hello] = connection.payloads("hello")
        assert hello.hello.control_plane_version == CONTROL_PLANE_VERSION
        [desired] = connection.payloads("desired_state")
        assert not desired.desired_state.lifecycle_manager_release_only
        assert connection.context.code is None
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    assert listed.update_required is False
    assert listed.update_required_reason is None


# --- An older major: update_required ------------------------------------------------


async def test_an_older_major_connects_in_update_required_and_receives_no_desired_state(
    environment,
) -> None:
    sessions = environment
    inference_node_id = uuid.uuid4()
    # The node is known and has models: a desired state would carry them.
    async with _Connection(_service(sessions), _hello(inference_node_id, "5.0.0")):
        pass
    await _add_desired_model_image(sessions, inference_node_id)

    service = _service(sessions)
    async with _Connection(service, _hello(inference_node_id, "4.4.0")) as connection:
        assert connection.context.code is None, connection.context.details
        assert len(connection.payloads("hello")) == 1
        # Nothing that would replace its replicas: no desired state at all, because no
        # update was requested.
        assert connection.payloads("desired_state") == []
        # Another change on the control plane pushes nothing either.
        assert await service.push_desired_state(inference_node_id) is False
        assert connection.payloads("desired_state") == []

    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    assert listed.update_required is True
    assert listed.scheduling_eligible is False
    assert listed.update_required_reason is not None
    assert "choose Software update" in listed.update_required_reason
    assert "Servers" in listed.update_required_reason
    _assert_operator_language(listed.update_required_reason)


async def test_an_update_required_node_receives_only_the_pin_after_the_operator_asked(
    environment,
) -> None:
    sessions = environment
    inference_node_id = uuid.uuid4()
    async with _Connection(_service(sessions), _hello(inference_node_id, "5.0.0")):
        pass
    await _add_desired_model_image(sessions, inference_node_id)

    service = _service(sessions)
    async with _Connection(service, _hello(inference_node_id, "4.4.0")) as connection:
        assert connection.payloads("desired_state") == []
        # The operator requests the update: the pin lands, and the push sends it alone.
        await _pin(sessions, inference_node_id, "5.2.0")
        assert await service.push_desired_state(inference_node_id) is True
        await asyncio.sleep(0)
        await asyncio.sleep(0)
        [sent] = connection.payloads("desired_state")
    pin_only = sent.desired_state
    assert pin_only.lifecycle_manager_release_only is True
    assert pin_only.lifecycle_manager_release.version == "5.2.0"
    assert pin_only.lifecycle_manager_release.manifest_sha256 == MANIFEST_SHA256
    # Nothing that would replace what the node runs.
    assert list(pin_only.model_weights) == []
    assert list(pin_only.inference_service_replicas) == []
    assert list(pin_only.model_images) == []
    assert not pin_only.HasField("connections")
    assert not pin_only.HasField("model_storage")


async def test_an_update_required_node_reconnecting_with_a_requested_pin_gets_it_alone(
    environment,
) -> None:
    sessions = environment
    inference_node_id = uuid.uuid4()
    async with _Connection(_service(sessions), _hello(inference_node_id, "5.0.0")):
        pass
    await _pin(sessions, inference_node_id, "5.2.0")
    async with _Connection(_service(sessions), _hello(inference_node_id, "4.4.0")) as connection:
        [sent] = connection.payloads("desired_state")
    assert sent.desired_state.lifecycle_manager_release_only is True


async def test_a_pin_that_is_not_the_control_planes_release_is_not_sent(environment) -> None:
    """A pin left from before the control plane's own update is stale: it could take the
    node only to a release that is not its control plane's."""
    sessions = environment
    inference_node_id = uuid.uuid4()
    async with _Connection(_service(sessions), _hello(inference_node_id, "4.4.0")):
        pass
    await _pin(sessions, inference_node_id, "5.1.0")
    async with _Connection(_service(sessions), _hello(inference_node_id, "4.4.0")) as connection:
        assert connection.payloads("desired_state") == []


async def test_update_required_ends_on_the_next_compatible_hello(environment) -> None:
    sessions = environment
    inference_node_id = uuid.uuid4()
    async with _Connection(_service(sessions), _hello(inference_node_id, "4.4.0")):
        pass
    async with sessions() as session:
        row = await session.get(InferenceNodeRow, inference_node_id)
        assert row is not None and row.update_required is True
    # The node updated: it reconnects with a compatible major and nothing else is needed.
    async with _Connection(_service(sessions), _hello(inference_node_id, "5.2.0")) as connection:
        [desired] = connection.payloads("desired_state")
        assert not desired.desired_state.lifecycle_manager_release_only
    async with sessions() as session:
        [listed] = await read_inference_nodes(session)
    assert listed.update_required is False
    assert listed.update_required_reason is None


async def test_an_update_required_node_is_no_deploy_target(environment) -> None:
    sessions = environment
    inference_node_id = uuid.uuid4()
    async with _Connection(_service(sessions), _hello(inference_node_id, "4.4.0")):
        pass
    async with sessions() as session:
        row = await session.get(InferenceNodeRow, inference_node_id)
        assert row is not None
        reasons = _inference_node_unusable_reasons(row, "connected", True)
        with pytest.raises(HTTPException) as refused:
            _require_deployable_inference_node(row)
    assert any("needs a software update" in reason for reason in reasons)
    assert refused.value.status_code == 409
    assert "choose Software update" in str(refused.value.detail)
    for text in [*reasons, str(refused.value.detail)]:
        _assert_operator_language(text)


# --- A newer major: the control plane needs an update -------------------------------


async def test_a_newer_major_is_refused_registered_and_writes_no_error_report(
    environment,
) -> None:
    sessions = environment
    inference_node_id = uuid.uuid4()  # never seen before
    async with _Connection(_service(sessions), _hello(inference_node_id, "6.1.0")) as connection:
        pass
    await drain_seed_tasks()

    assert connection.context.code == grpc.StatusCode.FAILED_PRECONDITION
    message = connection.context.details
    assert "6.1.0" in message and CONTROL_PLANE_VERSION in message
    assert "Update the control plane under Updates" in message
    _assert_operator_language(message)
    # The refusal reason the node reads travels in the status details.
    assert b"CONTROL_PLANE_UPDATE_REQUIRED" in dict(connection.context.trailing_metadata)[
        "grpc-status-details-bin"
    ]
    # Nothing was sent: no hello, no desired state.
    assert connection.sent == []

    async with sessions() as session:
        assert await list_error_reports(session) == []
        [listed] = await read_inference_nodes(session)
        sessions_of_node = (
            await session.scalars(
                select(InferenceNodeSessionRow).where(
                    InferenceNodeSessionRow.inference_node_id == inference_node_id
                )
            )
        ).all()
    # Registered, so its card shows the attempt.
    assert listed.inference_node_id == inference_node_id
    assert listed.connection_status != "connected"
    assert listed.update_required is False
    failure = listed.last_connection_failure
    assert failure is not None
    assert failure.error_code == CONTROL_PLANE_UPDATE_REQUIRED_CODE
    assert failure.error_report_id is None
    assert "Update the control plane under Updates" in failure.message
    _assert_operator_language(failure.message)
    [attempt] = sessions_of_node
    assert attempt.ended_at is not None
    assert attempt.end_error_report_id is None


def test_no_v1_label_and_no_quarantine_remain() -> None:
    hello_fields = {field.name for field in pb.NodeHello.DESCRIPTOR.fields}
    control_hello_fields = {field.name for field in pb.ControlHello.DESCRIPTOR.fields}
    assert "supported_contract_versions" not in hello_fields
    assert "contract_version" not in control_hello_fields
    assert "contract_version" not in InferenceNodeRow.__table__.columns
    backend = Path(__file__).resolve().parents[2]
    for source in (backend / "control_plane").rglob("*.py"):
        assert "quarantine" not in source.read_text(encoding="utf-8").lower(), source
