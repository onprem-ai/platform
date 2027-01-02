"""What fills a machine: one machine per machine id, each filesystem once, the container
engine's types once, and a list row far shorter than the machine it names."""

import uuid
from datetime import UTC, datetime
from unittest.mock import AsyncMock

import pytest

from control_plane import socketio_server as socketio_module
from control_plane.control_plane_machine_disk import (
    MachineDiskMeasurement,
    MeasuredFilesystem,
    types_of_system_df,
)
from control_plane.disk_usage_reads import _list_row, machines_of
from control_plane.models import (
    ControlPlaneNodeRow,
    InferenceNodeRow,
    ObservedInferenceNodeCachedFileSetRow,
    ObservedInferenceNodeDiskUseRow,
)
from control_plane.socketio_server import InferenceNodeInventorySnapshot
from tests.control_plane.test_socketio_server import (
    INFERENCE_NODE_ID,
    FakeTelemetryCache,
    socketio_overview,
)

MEASURED_AT = datetime(2026, 12, 30, 9, tzinfo=UTC)
CONTROL_PLANE_NODE_ID = uuid.uuid4()
GIB = 1024**3

#: Every list row stays this short, whatever its machine holds.
LIST_ROW_CHARACTERS_BUDGET = 700


class _NodeWithDisks(FakeTelemetryCache):
    async def read_all_latest_telemetry(self) -> list[dict]:
        [sample] = await super().read_all_latest_telemetry()
        sample["host"]["filesystem_usage"] = [
            {
                "device": "/dev/nvme0n1p3",
                "total_bytes": 1000 * GIB,
                "used_bytes": 900 * GIB,
                "available_bytes": 100 * GIB,
                "used_percent": 90.0,
                "error": None,
            },
            {
                "device": "/dev/sda1",
                "total_bytes": 1 * GIB,
                "used_bytes": GIB // 4,
                "available_bytes": 3 * GIB // 4,
                "used_percent": 25.0,
                "error": None,
            },
        ]
        return [sample]


async def _inventory(monkeypatch: pytest.MonkeyPatch) -> InferenceNodeInventorySnapshot:
    monkeypatch.setattr(socketio_module, "_telemetry_cache", _NodeWithDisks())
    monkeypatch.setattr(
        socketio_module,
        "read_inference_nodes",
        AsyncMock(return_value=[socketio_overview(inference_node_id=INFERENCE_NODE_ID)]),
    )
    return await socketio_module._build_inference_node_inventory()


def _node() -> InferenceNodeRow:
    return InferenceNodeRow(
        inference_node_id=INFERENCE_NODE_ID,
        hostname="node-a",
        first_seen_at=MEASURED_AT,
        latest_snapshot_at=MEASURED_AT,
        storage_inventory=[
            {
                "kind": "STORAGE_KIND_MODEL_WEIGHTS",
                "storage_id": "model-weights",
                "capacity_bytes": 1000 * GIB,
                "used_bytes": 900 * GIB,
                "available_bytes": 100 * GIB,
                "writable": True,
                "error": None,
                "device": "/dev/nvme0n1p3",
            }
        ],
    )


def _disk_use(type_name: str, size: int, reclaimable: int) -> ObservedInferenceNodeDiskUseRow:
    return ObservedInferenceNodeDiskUseRow(
        inference_node_id=INFERENCE_NODE_ID,
        type=type_name,
        device="/dev/nvme0n1p3",
        size_bytes=size,
        reclaimable_bytes=reclaimable,
        error=None,
        measured_at=MEASURED_AT,
    )


def _fileset(cache_key: str, size: int, unshared: int | None) -> ObservedInferenceNodeCachedFileSetRow:
    return ObservedInferenceNodeCachedFileSetRow(
        inference_node_id=INFERENCE_NODE_ID,
        provider="huggingface",
        directory_name=cache_key,
        cache_key=cache_key,
        size_bytes=size,
        unshared_size_bytes=unshared,
        phase="RESOURCE_PHASE_READY",
        observed_at=MEASURED_AT,
    )


def _untracked(provider: str, directory_name: str, size: int) -> ObservedInferenceNodeCachedFileSetRow:
    return ObservedInferenceNodeCachedFileSetRow(
        inference_node_id=INFERENCE_NODE_ID,
        provider=provider,
        directory_name=directory_name,
        cache_key=None,
        size_bytes=size,
        unshared_size_bytes=None,
        phase="RESOURCE_PHASE_READY",
        observed_at=MEASURED_AT,
    )


def _control_plane_node(machine_id: str | None) -> ControlPlaneNodeRow:
    return ControlPlaneNodeRow(
        control_plane_node_id=CONTROL_PLANE_NODE_ID, hostname="backend", machine_id=machine_id
    )


def _measurement() -> MachineDiskMeasurement:
    answer = {
        "LayersSize": 40 * GIB,
        "Images": [],
        "Volumes": [
            {"Name": "onprem-ai-control-plane_postgres-data", "UsageData": {"Size": 3 * GIB, "RefCount": 1}},
            {"Name": "leftover", "UsageData": {"Size": 2 * GIB, "RefCount": 0}},
        ],
    }
    return MachineDiskMeasurement(
        filesystems=[
            MeasuredFilesystem(
                device="/dev/nvme0n1p3",
                mount_point="/var/lib/onprem-ai/control-plane-data",
                total_bytes=1000 * GIB,
                used_bytes=900 * GIB,
                available_bytes=100 * GIB,
            )
        ],
        filesystem_error_message=None,
        types=types_of_system_df(answer, MEASURED_AT),
    )


def _machines(inventory, *, control_plane_machine_id: str | None, node_machine_id: str | None):
    return machines_of(
        nodes=[_node()],
        machine_ids={INFERENCE_NODE_ID: node_machine_id},
        disk_uses=[
            _disk_use("container-images", 50 * GIB, 10 * GIB),
            _disk_use("container-volumes", 6 * GIB, 2 * GIB),
            _disk_use("console-logs", GIB, 0),
        ],
        cached_filesets=[
            _fileset("kept", 300 * GIB, 300 * GIB),
            _fileset("unwanted", 200 * GIB, 150 * GIB),
            _untracked("huggingface", "copied-by-hand", 20 * GIB),
            _untracked("", "lost+found", GIB),
        ],
        mounted={(INFERENCE_NODE_ID, "huggingface/kept")},
        control_plane_nodes=[_control_plane_node(control_plane_machine_id)],
        inventory=inventory,
        this_measurement=_measurement(),
        this_control_plane_node_id=CONTROL_PLANE_NODE_ID,
    )


async def test_one_machine_answers_its_engine_and_each_filesystem_once(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    inventory = await _inventory(monkeypatch)
    [machine] = _machines(inventory, control_plane_machine_id="abc", node_machine_id="abc")

    assert (machine.machine_id, machine.inference_node_ids, machine.control_plane_node_ids) == (
        "abc",
        [INFERENCE_NODE_ID],
        [CONTROL_PLANE_NODE_ID],
    )
    assert [each.device for each in machine.filesystems] == ["/dev/nvme0n1p3", "/dev/sda1"]
    on_disk = machine.filesystems[0].types
    # The engine's types once, from the control plane node, which tells its state apart,
    # on the filesystem the inference node traced the engine to.
    assert {(each.type, bool(each.control_plane_node_id)) for each in on_disk} == {
        ("console-logs", False),
        ("cached-filesets", False),
        ("untracked-cached-fileset-directories", False),
        ("container-images", True),
        ("container-volumes", True),
    }
    untraced = {each.type: each for each in machine.types_on_untraced_filesystem}
    assert set(untraced) == {"containers", "container-build-cache", "database", "object-storage", "metrics"}
    filesets = next(each for each in on_disk if each.type == "cached-filesets")
    # Only the fileset no replica mounts is reclaimable, by what it alone holds.
    assert (filesets.size_bytes, filesets.reclaimable_bytes) == (500 * GIB, 150 * GIB)
    # A directory the node does not track is its own type, never reclaimable: nothing
    # downloads it again. The filesystem's lost+found is not the platform's.
    untracked = next(each for each in on_disk if each.type == "untracked-cached-fileset-directories")
    assert (untracked.size_bytes, untracked.reclaimable_bytes) == (20 * GIB, 0)
    volumes = next(each for each in on_disk if each.type == "container-volumes")
    # The control plane's own state is never reclaimable; a volume nothing mounts is.
    assert (untraced["database"].size_bytes, untraced["database"].reclaimable_bytes) == (3 * GIB, 0)
    assert (volumes.size_bytes, volumes.reclaimable_bytes) == (2 * GIB, 2 * GIB)
    assert machine.filesystems[0].other_bytes == 900 * GIB - 500 * GIB - 20 * GIB - GIB - 40 * GIB - 2 * GIB


async def test_an_engine_the_control_plane_could_not_measure_stays_the_inference_nodes(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    inventory = await _inventory(monkeypatch)
    failed = _measurement()
    failed.types = [
        each.model_copy(update={"error_message": "not answered", "error_report_id": "ER-1", "size_bytes": 0})
        for each in failed.types
    ]
    [machine] = machines_of(
        nodes=[_node()],
        machine_ids={INFERENCE_NODE_ID: "abc"},
        disk_uses=[_disk_use("container-images", 50 * GIB, 10 * GIB)],
        cached_filesets=[],
        mounted=set(),
        control_plane_nodes=[_control_plane_node("abc")],
        inventory=inventory,
        this_measurement=failed,
        this_control_plane_node_id=CONTROL_PLANE_NODE_ID,
    )
    images = [each for each in machine.filesystems[0].types if each.type == "container-images"]
    assert [(each.inference_node_id, each.size_bytes) for each in images] == [(INFERENCE_NODE_ID, 50 * GIB)]
    assert machine.platform_size_bytes == 50 * GIB
    # The cause is answered once, with every type it left unmeasured, and those types
    # appear on no filesystem.
    [unmeasured] = machine.unmeasured_types
    assert (unmeasured.control_plane_node_id, unmeasured.error_message, unmeasured.error_report_id) == (
        CONTROL_PLANE_NODE_ID,
        "not answered",
        "ER-1",
    )
    assert set(unmeasured.types) == {each.type for each in failed.types}
    assert all(each.control_plane_node_id is None for f in machine.filesystems for each in f.types)
    assert machine.types_on_untraced_filesystem == []


async def test_a_node_that_reports_no_disk_use_says_so_and_why_its_filesystem_is_not_known(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Software before 5.10.11 reports its cached filesets, but neither the engine's types
    nor a device: the images it holds must not vanish without a word."""
    node = _node()
    node.lifecycle_manager_version = "5.10.8"
    node.storage_inventory = [{**node.storage_inventory[0], "device": None}]
    [_control_plane, machine] = machines_of(
        nodes=[node],
        machine_ids={INFERENCE_NODE_ID: "node"},
        disk_uses=[],
        cached_filesets=[_fileset("kept", 300 * GIB, 300 * GIB)],
        mounted=set(),
        control_plane_nodes=[_control_plane_node("cp")],
        inventory=await _inventory(monkeypatch),
        this_measurement=_measurement(),
        this_control_plane_node_id=CONTROL_PLANE_NODE_ID,
    )

    [unmeasured] = machine.unmeasured_types
    assert unmeasured.types == [
        "container-images",
        "containers",
        "container-volumes",
        "container-build-cache",
        "console-logs",
        "inference-node-data",
    ]
    assert unmeasured.inference_node_id == INFERENCE_NODE_ID
    assert "5.10.8" in unmeasured.error_message and "update the inference node" in unmeasured.error_message
    filesets = next(each for each in machine.types_on_untraced_filesystem if each.type == "cached-filesets")
    assert filesets.size_bytes == 300 * GIB
    assert "5.10.8" in filesets.untraced_reason and "5.10.11" in filesets.untraced_reason


async def test_a_node_without_disk_use_leaves_the_engine_to_the_control_plane_node(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    node = _node()
    node.lifecycle_manager_version = "5.10.8"
    [machine] = machines_of(
        nodes=[node],
        machine_ids={INFERENCE_NODE_ID: "abc"},
        disk_uses=[],
        cached_filesets=[],
        mounted=set(),
        control_plane_nodes=[_control_plane_node("abc")],
        inventory=await _inventory(monkeypatch),
        this_measurement=_measurement(),
        this_control_plane_node_id=CONTROL_PLANE_NODE_ID,
    )
    [unmeasured] = machine.unmeasured_types
    assert unmeasured.types == ["console-logs", "inference-node-data"]
    engine = next(each for each in machine.types_on_untraced_filesystem if each.type == "container-images")
    assert "control plane cannot see" in engine.untraced_reason


async def test_two_machines_each_answer_their_own_engine(monkeypatch: pytest.MonkeyPatch) -> None:
    inventory = await _inventory(monkeypatch)
    machines = _machines(inventory, control_plane_machine_id="cp", node_machine_id="node")
    node_machine = next(each for each in machines if each.machine_id == "node")
    types = {each.type for f in node_machine.filesystems for each in f.types}
    assert {"container-images", "container-volumes"} <= types


async def test_a_list_row_is_short(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    inventory = await _inventory(monkeypatch)
    [machine] = _machines(inventory, control_plane_machine_id="abc", node_machine_id="abc")
    row = _list_row(machine, "cached-filesets")
    # The least free filesystem that holds one of the platform's types, named with its
    # size, so its free bytes never read as the platform's.
    least_free = min((each for each in machine.filesystems if each.types), key=lambda each: each.free_bytes)
    assert row.least_free_filesystem is not None
    assert (row.least_free_filesystem.device, row.least_free_filesystem.free_bytes) == (
        least_free.device,
        least_free.free_bytes,
    )
    assert row.platform_size_bytes == machine.platform_size_bytes

    assert row.type_sizes is not None
    assert (row.type_sizes.size_bytes, row.type_sizes.reclaimable_bytes) == (500 * GIB, 150 * GIB)
    assert row.measured_at == MEASURED_AT
    compact = len(row.model_dump_json())
    assert compact <= LIST_ROW_CHARACTERS_BUDGET
    assert len(machine.model_dump_json()) > 3 * compact


async def test_a_list_row_has_no_size_for_a_type_nobody_measured(monkeypatch: pytest.MonkeyPatch) -> None:
    """An inference node with software that does not measure its images has images all the same."""
    [machine] = machines_of(
        nodes=[_node()],
        machine_ids={INFERENCE_NODE_ID: "abc"},
        disk_uses=[],
        cached_filesets=[],
        mounted=set(),
        control_plane_nodes=[],
        inventory=await _inventory(monkeypatch),
        this_measurement=_measurement(),
        this_control_plane_node_id=CONTROL_PLANE_NODE_ID,
    )
    sizes = _list_row(machine, "container-images").type_sizes
    assert sizes is not None
    assert (sizes.size_bytes, sizes.reclaimable_bytes) == (None, None)


def test_the_engine_answer_counts_an_image_once_and_only_unused_parts_as_reclaimable() -> None:
    types = {
        each.type: each
        for each in types_of_system_df(
            {
                "Images": [
                    {"Id": "a", "Size": 10, "SharedSize": 4, "Containers": 0},
                    {"Id": "a", "Size": 10, "SharedSize": 4, "Containers": 0},
                    {"Id": "b", "Size": 7, "SharedSize": -1, "Containers": 1},
                ],
                "Containers": [
                    {"SizeRw": 5, "State": "running"},
                    {"SizeRw": 3, "State": "exited"},
                    {"SizeRw": 2, "State": "paused"},
                ],
                "BuildCache": [
                    {"Size": 9, "InUse": False, "Shared": False},
                    {"Size": 1, "InUse": True, "Shared": False},
                ],
            },
            MEASURED_AT,
        )
    }
    assert (types["container-images"].size_bytes, types["container-images"].reclaimable_bytes) == (17, 6)
    assert (types["containers"].size_bytes, types["containers"].reclaimable_bytes) == (10, 3)
    assert (types["container-build-cache"].size_bytes, types["container-build-cache"].reclaimable_bytes) == (10, 9)


async def test_an_engine_that_does_not_answer_writes_one_report_every_type_names(
    monkeypatch: pytest.MonkeyPatch, tmp_path
) -> None:
    import httpx

    from control_plane import control_plane_machine_disk as machine_disk
    from control_plane.error_reports import seed

    async def refused() -> dict:
        raise httpx.ConnectError("connection refused")

    reports: list[str] = []

    async def record(**report) -> str:
        reports.append(report["error"].message)
        return "ER-1"

    monkeypatch.setattr(machine_disk, "_system_df", refused)
    monkeypatch.setattr(seed, "record_error_report", record)
    monkeypatch.setattr(machine_disk.settings, "control_plane_data_directory_mount", str(tmp_path))

    measurement = await machine_disk.measure_this_machine()

    assert len(reports) == 1
    assert {each.error_report_id for each in measurement.types} == {"ER-1"}
    message = measurement.types[0].error_message or ""
    assert message.splitlines()[-1] == "Report: ER-1"
    assert "connection refused" in message
    assert "admission" not in message.lower()
    assert measurement.filesystems and measurement.filesystem_error_message is None


async def test_two_registrations_on_one_machine_count_its_engine_once(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    inventory = await _inventory(monkeypatch)
    old_node = InferenceNodeRow(
        inference_node_id=uuid.uuid4(), hostname="node-a", first_seen_at=MEASURED_AT, storage_inventory=None
    )
    old_images = _disk_use("container-images", 40, 0)
    old_images.inference_node_id = old_node.inference_node_id
    old_images.measured_at = datetime(2026, 12, 1, tzinfo=UTC)
    [machine] = machines_of(
        nodes=[_node(), old_node],
        machine_ids={INFERENCE_NODE_ID: "abc", old_node.inference_node_id: "abc"},
        disk_uses=[_disk_use("container-images", 40, 0), old_images],
        cached_filesets=[],
        mounted=set(),
        control_plane_nodes=[],
        inventory=inventory,
        this_measurement=_measurement(),
        this_control_plane_node_id=CONTROL_PLANE_NODE_ID,
    )
    images = [each for f in machine.filesystems for each in f.types if each.type == "container-images"]
    assert [(each.inference_node_id, each.size_bytes) for each in images] == [(INFERENCE_NODE_ID, 40)]
