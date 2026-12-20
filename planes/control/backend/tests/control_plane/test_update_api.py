"""The update API's client: the request built from the installation's records, the
tolerant reader of the answer, and the failures (docs/architecture/updates.md, "The
request and the answer").

The database is SQLite with real rows; the release server is ``httpx.MockTransport``.
"""

import json
import uuid
from datetime import UTC, datetime, timedelta
from pathlib import Path

import httpx
import pytest
from fastapi import HTTPException
from google.protobuf.timestamp_pb2 import Timestamp
from pydantic import ValidationError

from control_plane.hardware_inventory import node_hardware_inventory_from_protobuf
from control_plane.models import (
    ControlPlaneBackendInstanceRow,
    ControlPlaneNodeRow,
    ControlPlaneSettingsRow,
)
from control_plane.software_updates.routes import DistributionServiceClient, ask_next_update
from control_plane.software_updates.update_api import (
    GET_NEXT_UPDATE_PATH,
    GetNextUpdateAnswer,
    GetNextUpdateRequest,
    InferenceNodeAnswer,
    MachineEntry,
    build_get_next_update_request,
    channel_of,
    compute_devices_range,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import inference_node_row
from tests.control_plane.release_server_fake import FakeReleaseServer
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

BASE_URL = "https://___probe___.release-server.invalid"
EMPTY_REQUEST = GetNextUpdateRequest(channel="stable", control_planes=[], inference_nodes=[])


# --- The request ---------------------------------------------------------------------


def _inventory(kernel_name: str, architecture: str, devices: list[pb.ComputeDevice]):
    observed_at = Timestamp()
    observed_at.FromDatetime(datetime(2026, 11, 1, tzinfo=UTC))
    return node_hardware_inventory_from_protobuf(
        pb.NodeHardwareInventory(
            schema_version=1,
            observed_at=observed_at,
            operating_system=pb.OperatingSystemIdentity(
                kernel_name=kernel_name, architecture=architecture
            ),
            compute_devices=devices,
        )
    ).model_dump(mode="json")


def _gpu(compute_device_id: str, parent: str | None = None) -> pb.ComputeDevice:
    device = pb.ComputeDevice(compute_device_id=compute_device_id, kind="gpu", provider="nvidia")
    if parent is not None:
        device.parent_compute_device_id = parent
    return device


def _machine(hostname: str, now: datetime) -> ControlPlaneNodeRow:
    return ControlPlaneNodeRow(
        control_plane_node_id=uuid.uuid4(),
        hostname=hostname,
        first_registered_at=now,
        last_registered_at=now,
    )


def _instance(
    machine: ControlPlaneNodeRow,
    *,
    version: str | None,
    architecture: str | None,
    started_at: datetime,
    live: bool = True,
) -> ControlPlaneBackendInstanceRow:
    now = datetime.now(UTC)
    return ControlPlaneBackendInstanceRow(
        cp_backend_instance_id=uuid.uuid4(),
        control_plane_node_id=machine.control_plane_node_id,
        process_started_at=started_at,
        lease_renewed_at=now,
        lease_expires_at=now + timedelta(minutes=5) if live else now - timedelta(minutes=5),
        process_ended_at=None if live else now - timedelta(minutes=5),
        control_plane_version=version,
        architecture=architecture,
    )


async def test_the_request_is_built_from_the_installations_records(tmp_path: Path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "update-api.sqlite")
    now = datetime.now(UTC)
    first = _machine("cp-a", now)
    second = _machine("cp-b", now)
    stopped = _machine("cp-c", now)
    reported = inference_node_row(uuid.UUID(int=1), display_name="gpu-1")
    reported.lifecycle_manager_version = "5.4.2"
    # Two GPUs, and one MIG partition of the first: two physical GPUs.
    reported.hardware_inventory = _inventory(
        "Linux", "arm64", [_gpu("gpu-0"), _gpu("gpu-0-mig-1", parent="gpu-0"), _gpu("gpu-1")]
    )
    silent = inference_node_row(uuid.UUID(int=2), display_name="gpu-2")
    silent.lifecycle_manager_version = ""
    removed = inference_node_row(uuid.UUID(int=3), display_name="gpu-3", administrative_state="removed")
    async with sessions() as session:
        session.add_all([first, second, stopped])
        await session.flush()
        session.add_all(
            [
                # The newest live process of a machine names its release.
                _instance(first, version="5.7.0", architecture="amd64", started_at=now - timedelta(hours=2)),
                _instance(first, version="5.7.1", architecture="amd64", started_at=now - timedelta(hours=1)),
                _instance(second, version=None, architecture=None, started_at=now),
                # A machine with no live process runs nothing an update could change.
                _instance(stopped, version="5.6.0", architecture="amd64", started_at=now, live=False),
                reported,
                silent,
                removed,
            ]
        )
        await session.commit()

    async with sessions() as session:
        request = await build_get_next_update_request(session)

    assert request.channel == "stable"
    assert request.control_planes == [
        MachineEntry(
            machine_id=str(first.control_plane_node_id),
            installed_release="5.7.1",
            operating_system="linux",
            architecture="amd64",
        ),
        MachineEntry(
            machine_id=str(second.control_plane_node_id),
            installed_release=None,
            operating_system="linux",
            architecture=None,
        ),
    ]
    assert sorted(request.inference_nodes or [], key=lambda entry: entry.machine_id) == [
        MachineEntry(
            machine_id=str(uuid.UUID(int=1)),
            installed_release="5.4.2",
            operating_system="linux",
            architecture="arm64",
        ),
        MachineEntry(
            machine_id=str(uuid.UUID(int=2)),
            installed_release=None,
            operating_system=None,
            architecture=None,
        ),
    ]
    assert request.compute_devices_range == "2"
    await engine.dispose()


async def test_an_installation_without_inference_nodes_sends_an_empty_list(tmp_path: Path) -> None:
    """An empty list means no inference node; only a caller that cannot see them leaves
    the field out."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "update-api-empty.sqlite")
    async with sessions() as session:
        request = await build_get_next_update_request(session)
    assert request.body() == {"channel": "stable", "control_planes": [], "inference_nodes": []}
    await engine.dispose()


@pytest.mark.parametrize(
    ("stored", "channel"),
    [(None, "stable"), ("stable", "stable"), ("rc", "rc")],
)
async def test_the_channel_is_the_operators_choice(tmp_path: Path, stored, channel) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "update-api-channel.sqlite")
    if stored is not None:
        async with sessions() as session:
            session.add(ControlPlaneSettingsRow(singleton_key=1, software_update_channel=stored))
            await session.commit()
    async with sessions() as session:
        assert await channel_of(session) == channel
    await engine.dispose()


def test_the_body_leaves_absent_facts_out() -> None:
    request = GetNextUpdateRequest(
        channel="stable",
        control_planes=[
            MachineEntry(
                machine_id="___probe___-cp",
                installed_release=None,
                operating_system="linux",
                architecture=None,
            )
        ],
        inference_nodes=None,
    )
    assert request.body() == {
        "channel": "stable",
        "control_planes": [{"machine_id": "___probe___-cp", "operating_system": "linux"}],
    }
    assert "null" not in json.dumps(request.body())


def test_the_request_is_strict() -> None:
    with pytest.raises(ValidationError):
        MachineEntry.model_validate(
            {
                "machine_id": "___probe___-cp",
                "installed_release": None,
                "operating_system": None,
                "architecture": None,
                "___probe___": 1,
            }
        )
    with pytest.raises(ValidationError):
        MachineEntry.model_validate(
            {"machine_id": 7, "installed_release": None, "operating_system": None, "architecture": None}
        )


@pytest.mark.parametrize(
    ("count", "bucket"),
    [
        (-1, None),
        (0, None),
        (1, "1"),
        (2, "2"),
        (3, "3-4"),
        (4, "3-4"),
        (5, "5-8"),
        (8, "5-8"),
        (9, "9-16"),
        (16, "9-16"),
        (17, "17-32"),
        (32, "17-32"),
        (33, "33-64"),
        (64, "33-64"),
        (65, "65-128"),
        (128, "65-128"),
        (129, "129-256"),
        (256, "129-256"),
        (257, "257-512"),
        (512, "257-512"),
        (513, "513-1024"),
        (1024, "513-1024"),
        (1025, "1025-2048"),
        (2048, "1025-2048"),
        (2049, "more than 2048"),
        (100_000, "more than 2048"),
    ],
)
def test_every_compute_devices_range_edge(count: int, bucket: str | None) -> None:
    assert compute_devices_range(count) == bucket


# --- The answer ----------------------------------------------------------------------


def test_the_reader_ignores_fields_it_does_not_know() -> None:
    answer = GetNextUpdateAnswer.model_validate_json(
        json.dumps(
            {
                "newest_release": "5.8.3",
                "___probe___-top": {"anything": [1, 2]},
                "control_planes": [
                    {
                        "machine_id": "___probe___-cp",
                        "next_release": "5.7.2",
                        "___probe___-entry": True,
                        "reason": {
                            "code": "minor-release-first",
                            "message": "5.7.2 first.",
                            "details_url": None,
                            "___probe___-reason": "x",
                        },
                    }
                ],
                "inference_nodes": [
                    {
                        "machine_id": "___probe___-node",
                        "next_release": "5.7.1",
                        "update_method": "in-place",
                        "___probe___-entry": 3,
                    }
                ],
            }
        )
    )
    assert answer.newest_release == "5.8.3"
    control_plane = answer.control_plane()
    assert control_plane is not None
    assert (control_plane.next_release, control_plane.reason and control_plane.reason.code) == (
        "5.7.2",
        "minor-release-first",
    )
    node = answer.inference_node("___probe___-node")
    assert node is not None and node.known_update_method == "in-place"
    assert answer.inference_node("___probe___-other") is None


def test_an_answer_of_only_unknown_fields_names_no_step() -> None:
    answer = GetNextUpdateAnswer.model_validate({"___probe___": 1})
    assert (answer.newest_release, answer.control_plane(), answer.inference_nodes) == (None, None, [])


@pytest.mark.parametrize(
    ("update_method", "known"),
    [
        (None, None),
        ("in-place", "in-place"),
        ("in-place-with-maintenance", "in-place-with-maintenance"),
        ("reinstall", "reinstall"),
        ("___probe___-teleport", "reinstall"),
    ],
)
def test_an_unknown_update_method_reads_as_a_reinstall(update_method, known) -> None:
    entry = InferenceNodeAnswer(machine_id="___probe___-node", next_release="5.7.1", update_method=update_method)
    assert entry.update_method == update_method
    assert entry.known_update_method == known


def test_the_control_plane_step_is_the_first_entry_that_names_one() -> None:
    answer = GetNextUpdateAnswer.model_validate(
        {
            "control_planes": [
                {"machine_id": "___probe___-a", "next_release": None},
                {"machine_id": "___probe___-b", "next_release": "5.7.2"},
            ]
        }
    )
    step = answer.control_plane()
    assert step is not None and step.machine_id == "___probe___-b"
    no_step = GetNextUpdateAnswer.model_validate(
        {"control_planes": [{"machine_id": "___probe___-a", "reason": {"code": "c", "message": "m"}}]}
    )
    first = no_step.control_plane()
    assert first is not None and first.next_release is None and first.reason is not None


# --- Asking --------------------------------------------------------------------------


def _client(handler) -> DistributionServiceClient:
    return DistributionServiceClient(
        http_client=httpx.AsyncClient(transport=httpx.MockTransport(handler)), base_url=BASE_URL
    )


async def test_the_question_is_a_post_of_the_body_to_the_update_api() -> None:
    seen: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json={"newest_release": "5.8.3"})

    client = _client(handler)
    answer = await client.get_next_update(EMPTY_REQUEST)
    await client.aclose()
    assert answer.newest_release == "5.8.3"
    [request] = seen
    assert (request.method, str(request.url)) == ("POST", BASE_URL + GET_NEXT_UPDATE_PATH)
    assert json.loads(request.content) == EMPTY_REQUEST.body()


async def test_an_unreachable_release_server_is_a_502_with_its_address_and_the_error() -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("___probe___ connection refused", request=request)

    client = _client(handler)
    with pytest.raises(HTTPException) as refusal:
        await client.get_next_update(EMPTY_REQUEST)
    await client.aclose()
    assert refusal.value.status_code == 502
    detail = str(refusal.value.detail)
    assert f"Could not ask the release server ({BASE_URL}) for the next software update" in detail
    assert "(ConnectError): ___probe___ connection refused" in detail
    assert "network and proxy settings" in detail


async def test_a_refusing_release_server_is_a_502_with_its_status_and_bounded_detail() -> None:
    long_detail = "___probe___ overloaded " + "x" * 2000

    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(503, text=long_detail)

    client = _client(handler)
    with pytest.raises(HTTPException) as refusal:
        await client.get_next_update(EMPTY_REQUEST)
    await client.aclose()
    assert refusal.value.status_code == 502
    detail = str(refusal.value.detail)
    assert detail.startswith("The release server could not name the next software update.\nCause: ")
    assert f"Cause: {BASE_URL} answered HTTP 503: ___probe___ overloaded" in detail
    assert "[shortened]" in detail
    assert len(detail) < 1000
    assert "Fix:" in detail

    def silent(request: httpx.Request) -> httpx.Response:
        return httpx.Response(500)

    client = _client(silent)
    with pytest.raises(HTTPException) as refusal:
        await client.get_next_update(EMPTY_REQUEST)
    await client.aclose()
    assert f"{BASE_URL} answered HTTP 500: no detail" in str(refusal.value.detail)


@pytest.mark.parametrize(
    "content",
    [
        b"___probe___ not json",
        b"null",
        b'{"inference_nodes": [{"next_release": "5.7.2"}]}',
        b'{"inference_nodes": [{"machine_id": "n", "reason": {"code": "c", "message": ""}}]}',
    ],
    ids=["not-json", "null", "node-entry-without-machine-id", "empty-reason-message"],
)
async def test_an_unreadable_answer_is_a_502_with_the_address_and_the_reason(content: bytes) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, content=content)

    client = _client(handler)
    with pytest.raises(HTTPException) as refusal:
        await client.get_next_update(EMPTY_REQUEST)
    await client.aclose()
    assert refusal.value.status_code == 502
    detail = str(refusal.value.detail)
    assert detail.startswith("The release server's answer about the next software update is not readable.")
    assert f"Cause: {BASE_URL}: " in detail
    assert "validation error" in detail
    assert "Fix: Contact support with this message." in detail
    assert len(detail) < 1000


async def test_the_answer_asked_is_remembered_for_the_servers_page(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from control_plane.software_updates import routes, update_api

    # A fresh memory for this test: the process's own is shared with other tests.
    monkeypatch.setattr(update_api, "latest_next_update_answer", update_api.LatestNextUpdateAnswer())
    monkeypatch.setattr(routes, "latest_next_update_answer", update_api.latest_next_update_answer)
    engine, sessions = await create_sqlite_sessions(tmp_path / "update-api-remember.sqlite")
    server = FakeReleaseServer()
    server.newest_release = "5.8.3"
    client = server.client(BASE_URL)
    assert update_api.latest_next_update_answer.latest() is None
    async with sessions() as session:
        answer = await ask_next_update(client, session)
    await client.aclose()
    assert update_api.latest_next_update_answer.latest() is answer
    assert answer.newest_release == "5.8.3"
    assert server.requests == [{"channel": "stable", "control_planes": [], "inference_nodes": []}]
    await engine.dispose()


def test_a_control_plane_entry_without_an_id_is_read() -> None:
    """The release server answers a fresh machine's entry with machine_id null."""
    answer = GetNextUpdateAnswer.model_validate_json(
        b'{"newest_release": "5.7.0", "control_planes": [{"machine_id": null, "next_release": "5.7.0", "reason": null}]}'
    )
    entry = answer.control_plane()
    assert entry is not None and entry.next_release == "5.7.0"
