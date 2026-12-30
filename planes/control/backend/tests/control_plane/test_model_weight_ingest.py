import uuid
from datetime import UTC, datetime

import pytest
from sqlalchemy import select

from control_plane.inference_nodes import InferenceNodeRegistry
from control_plane.model_weights import build_model_artifact_inventory
from control_plane.models import (
    InferenceNodeRow,
    ObservedInferenceNodeModelImageRow,
    ObservedInferenceNodeCachedFileSetRow,
)
from control_plane.notifications import INFERENCE_NODE_TRANSFER_PROGRESS
from control_plane.observed_progress import InferenceNodeObservedProgressCache
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.model_weight_test_support import (
    add_connected_inference_node,
    desired_model_image_row,
    desired_model_weight_row,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.observed_progress_test_support import FakeRedis

IMAGE_REFERENCE = "vllm/vllm-openai:v0.19.1-cu130"
IMAGE_DIGEST = "sha256:" + "2c" * 32


def _transfer(transfer_id: str, resource_id: str, phase, completed: int) -> pb.TransferProgress:
    transfer = pb.TransferProgress(
        transfer_id=transfer_id,
        resource_id=resource_id,
        resource_kind=pb.RESOURCE_KIND_MODEL_WEIGHT,
        phase=phase,
        completed_bytes=completed,
        total_bytes=1000,
        progress_percent=completed // 10,
        bytes_per_second=250,
        status_message=f"Downloading {completed} bytes",
    )
    transfer.started_at.FromDatetime(datetime(2026, 9, 4, 10, 0, tzinfo=UTC))
    transfer.updated_at.FromDatetime(datetime(2026, 9, 4, 10, 1, tzinfo=UTC))
    return transfer


@pytest.mark.asyncio
async def test_snapshot_replaces_storage_directories_and_transfers(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "ingest.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    progress_cache = InferenceNodeObservedProgressCache(FakeRedis())
    registry = InferenceNodeRegistry(sessions, observed_progress_cache=progress_cache)
    model_weights_cache_key = "org--model-a"

    first_snapshot = pb.NodeSnapshot(
        snapshot_id="s1",
        inference_node_id=str(inference_node_id),
        storage=[
            pb.StorageInventory(
                kind=pb.STORAGE_KIND_MODEL_WEIGHTS,
                storage_id="model-weights",
                capacity_bytes=100,
                used_bytes=40,
                available_bytes=60,
                writable=True,
            )
        ],
        model_weights=[
            pb.ModelWeightDirectory(
                resource_id=model_weights_cache_key,
                directory_name="org--model-a",
                provider="onprem-ai",
                size_bytes=10,
                phase=pb.RESOURCE_PHASE_IN_PROGRESS,
            ),
            pb.ModelWeightDirectory(
                resource_id="",
                directory_name="untracked-directory",
                provider="",
                size_bytes=5,
                phase=pb.RESOURCE_PHASE_READY,
            ),
            # The same directory name under another provider is a distinct directory.
            pb.ModelWeightDirectory(
                resource_id=model_weights_cache_key,
                directory_name="org--model-a",
                provider="huggingface",
                size_bytes=7,
                phase=pb.RESOURCE_PHASE_READY,
            ),
        ],
        transfers=[
            _transfer("t-1", model_weights_cache_key, pb.TRANSFER_PHASE_DOWNLOADING, 400),
            _transfer("t-old", "other", pb.TRANSFER_PHASE_COMPLETED, 1000),
        ],
    )
    first_snapshot.observed_at.FromDatetime(datetime(2026, 9, 4, 9, 0, tzinfo=UTC))
    await registry.record_snapshot(first_snapshot, session_id)

    async with sessions() as session:
        node = await session.get(InferenceNodeRow, inference_node_id)
        assert node.storage_inventory == [
            {
                "kind": "STORAGE_KIND_MODEL_WEIGHTS",
                "storage_id": "model-weights",
                "capacity_bytes": 100,
                "used_bytes": 40,
                "available_bytes": 60,
                "writable": True,
                "error": None,
                "device": None,
            }
        ]
        directories = (
            await session.scalars(
                select(ObservedInferenceNodeCachedFileSetRow).order_by(
                    ObservedInferenceNodeCachedFileSetRow.directory_name,
                    ObservedInferenceNodeCachedFileSetRow.provider,
                )
            )
        ).all()
        assert [
            (d.provider, d.directory_name, d.cache_key, d.phase) for d in directories
        ] == [
            ("huggingface", "org--model-a", model_weights_cache_key, "RESOURCE_PHASE_READY"),
            ("onprem-ai", "org--model-a", model_weights_cache_key, "RESOURCE_PHASE_IN_PROGRESS"),
            ("", "untracked-directory", None, "RESOURCE_PHASE_READY"),
        ]
    cached = (await progress_cache.read_transfer_progress([inference_node_id]))[
        inference_node_id
    ]
    assert set(cached) == {"t-1", "t-old"}
    assert cached["t-1"].bytes_per_second == 250

    failure = pb.ErrorDetail(
        code="checksum-mismatch",
        message="sha256 mismatch for model.safetensors: expected ab12, got cd34",
        retryable=True,
        context={"directory_name": "org--model-a"},
    )
    second_snapshot = pb.NodeSnapshot(
        snapshot_id="s2",
        inference_node_id=str(inference_node_id),
        model_weights=[
            pb.ModelWeightDirectory(
                resource_id=model_weights_cache_key,
                directory_name="org--model-a",
                provider="onprem-ai",
                size_bytes=1000,
                phase=pb.RESOURCE_PHASE_FAILED,
                error=failure,
            )
        ],
        transfers=[_transfer("t-1", model_weights_cache_key, pb.TRANSFER_PHASE_FAILED, 1000)],
    )
    await registry.record_snapshot(second_snapshot, session_id)

    async with sessions() as session:
        node = await session.get(InferenceNodeRow, inference_node_id)
        assert node.storage_inventory == []
        directories = (await session.scalars(select(ObservedInferenceNodeCachedFileSetRow))).all()
        assert len(directories) == 1
        assert directories[0].provider == "onprem-ai"
        assert directories[0].phase == "RESOURCE_PHASE_FAILED"
        assert directories[0].error["message"].endswith("expected ab12, got cd34")
    cached = (await progress_cache.read_transfer_progress([inference_node_id]))[
        inference_node_id
    ]
    assert list(cached) == ["t-1"]
    assert cached["t-1"].phase == "TRANSFER_PHASE_FAILED"
    await engine.dispose()


@pytest.mark.asyncio
async def test_transfer_progress_is_cached_and_notified(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "transfer.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    from unittest.mock import AsyncMock

    bus = AsyncMock()
    progress_cache = InferenceNodeObservedProgressCache(FakeRedis())
    registry = InferenceNodeRegistry(
        sessions,
        control_plane_notification_bus=bus,
        observed_progress_cache=progress_cache,
    )

    await registry.record_transfer_progress(
        inference_node_id, session_id, _transfer("t-1", "r", pb.TRANSFER_PHASE_QUEUED, 0)
    )
    await registry.record_transfer_progress(
        inference_node_id, session_id, _transfer("t-1", "r", pb.TRANSFER_PHASE_DOWNLOADING, 500)
    )
    # A stale session id is ignored.
    await registry.record_transfer_progress(
        inference_node_id, uuid.uuid4(), _transfer("t-2", "r", pb.TRANSFER_PHASE_QUEUED, 0)
    )

    cached = (await progress_cache.read_transfer_progress([inference_node_id]))[
        inference_node_id
    ]
    assert list(cached) == ["t-1"]
    assert cached["t-1"].phase == "TRANSFER_PHASE_DOWNLOADING"
    assert cached["t-1"].completed_bytes == 500
    assert cached["t-1"].status_message == "Downloading 500 bytes"
    assert cached["t-1"].started_at is not None
    assert bus.publish_inference_node_state_changed.await_count == 2
    assert (
        bus.publish_inference_node_state_changed.await_args.kwargs["event_type"]
        == INFERENCE_NODE_TRANSFER_PROGRESS
    )
    await engine.dispose()


@pytest.mark.asyncio
async def test_desired_state_result_updates_directory_phase_before_first_snapshot(
    tmp_path,
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "result.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    model_weights_cache_key = "org--model-a"
    async with sessions() as session:
        session.add(desired_model_weight_row(inference_node_id, model_weights_cache_key))
        await session.commit()
    registry = InferenceNodeRegistry(sessions)

    await registry.record_desired_state_result(
        inference_node_id,
        session_id,
        pb.DesiredStateResult(
            desired_state_revision=3,
            state=pb.APPLY_STATE_RECONCILING,
            resources=[
                pb.ResourceResult(
                    resource_id=model_weights_cache_key,
                    kind=pb.RESOURCE_KIND_MODEL_WEIGHT,
                    phase=pb.RESOURCE_PHASE_FAILED,
                    error=pb.ErrorDetail(
                        code="model-weights-download-queue-unavailable",
                        message="MODEL_WEIGHTS_VERIFY_SIGNATURES=true requires both OPAI_SIGSTORE_IDENTITY and OPAI_SIGSTORE_ISSUER",
                        retryable=False,
                    ),
                ),
                pb.ResourceResult(
                    resource_id="connection", kind=pb.RESOURCE_KIND_CONNECTION,
                    phase=pb.RESOURCE_PHASE_READY,
                ),
            ],
        ),
    )

    async with sessions() as session:
        # The row is created in the desired model weight's provider directory, named by id.
        directory = await session.get(
            ObservedInferenceNodeCachedFileSetRow, (inference_node_id, "onprem-ai", "org--model-a")
        )
        assert directory is not None
        assert directory.cache_key == model_weights_cache_key
        assert directory.phase == "RESOURCE_PHASE_FAILED"
        assert directory.error["message"] == "MODEL_WEIGHTS_VERIFY_SIGNATURES=true requires both OPAI_SIGSTORE_IDENTITY and OPAI_SIGSTORE_ISSUER"
        inventory = await build_model_artifact_inventory(session)
    status = inventory.inference_nodes_by_id[str(inference_node_id)].model_weights_by_id[
        f"onprem-ai/{model_weights_cache_key}"
    ]
    assert status.phase == "RESOURCE_PHASE_FAILED"
    assert status.provider == "onprem-ai"
    assert status.model_weights_cache_key == model_weights_cache_key
    assert (status.display.org, status.display.title) == ("org", "model-a")
    assert status.error is not None
    assert status.error.code == "model-weights-download-queue-unavailable"

    await registry.record_desired_state_result(
        inference_node_id,
        session_id,
        pb.DesiredStateResult(
            desired_state_revision=3,
            state=pb.APPLY_STATE_APPLIED,
            resources=[
                pb.ResourceResult(
                    resource_id=model_weights_cache_key,
                    kind=pb.RESOURCE_KIND_MODEL_WEIGHT,
                    phase=pb.RESOURCE_PHASE_READY,
                )
            ],
        ),
    )
    async with sessions() as session:
        directory = await session.get(
            ObservedInferenceNodeCachedFileSetRow, (inference_node_id, "onprem-ai", "org--model-a")
        )
        assert directory.phase == "RESOURCE_PHASE_READY"
        assert directory.error is None
        node = await session.get(InferenceNodeRow, inference_node_id)
        assert node.applied_desired_state_revision == 3
    await engine.dispose()


@pytest.mark.asyncio
async def test_snapshot_replaces_observed_model_images_and_storage(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "images.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        session.add(desired_model_image_row(inference_node_id, IMAGE_REFERENCE, IMAGE_DIGEST))
        await session.commit()
    progress_cache = InferenceNodeObservedProgressCache(FakeRedis())
    registry = InferenceNodeRegistry(sessions, observed_progress_cache=progress_cache)

    first_snapshot = pb.NodeSnapshot(
        snapshot_id="s1",
        inference_node_id=str(inference_node_id),
        storage=[
            pb.StorageInventory(
                kind=pb.STORAGE_KIND_MODEL_WEIGHTS, storage_id="model-weights",
                capacity_bytes=100, used_bytes=40, available_bytes=60, writable=True,
            ),
            pb.StorageInventory(
                kind=pb.STORAGE_KIND_MODEL_REGISTRY, storage_id="model-registry",
                capacity_bytes=500, used_bytes=100, available_bytes=400, writable=True,
            ),
        ],
        model_images=[
            pb.ModelImage(
                resource_id=IMAGE_REFERENCE,
                image_reference=IMAGE_REFERENCE,
                digest="",
                size_bytes=0,
                phase=pb.RESOURCE_PHASE_IN_PROGRESS,
            ),
            pb.ModelImage(
                resource_id="",
                image_reference="library/busybox:1.36",
                digest="sha256:" + "ab" * 32,
                size_bytes=4_000_000,
                phase=pb.RESOURCE_PHASE_READY,
            ),
            # A repeated reference in one snapshot is one image.
            pb.ModelImage(
                resource_id="",
                image_reference="library/busybox:1.36",
                digest="sha256:" + "ab" * 32,
                size_bytes=4_000_000,
                phase=pb.RESOURCE_PHASE_READY,
            ),
        ],
        transfers=[
            pb.TransferProgress(
                transfer_id="pull-1",
                resource_id=IMAGE_REFERENCE,
                resource_kind=pb.RESOURCE_KIND_MODEL_IMAGE,
                phase=pb.TRANSFER_PHASE_DOWNLOADING,
                completed_bytes=10,
                total_bytes=100,
                progress_percent=10,
                bytes_per_second=5,
                status_message="Pulling 2 of 9 layers",
            )
        ],
    )
    await registry.record_snapshot(first_snapshot, session_id)

    async with sessions() as session:
        node = await session.get(InferenceNodeRow, inference_node_id)
        assert [entry["kind"] for entry in node.storage_inventory] == [
            "STORAGE_KIND_MODEL_WEIGHTS",
            "STORAGE_KIND_MODEL_REGISTRY",
        ]
        observed = (
            await session.scalars(
                select(ObservedInferenceNodeModelImageRow).order_by(
                    ObservedInferenceNodeModelImageRow.image_reference
                )
            )
        ).all()
        assert [(o.image_reference, o.model_image_id, o.digest, o.phase) for o in observed] == [
            ("library/busybox:1.36", None, "sha256:" + "ab" * 32, "RESOURCE_PHASE_READY"),
            (IMAGE_REFERENCE, IMAGE_REFERENCE, None, "RESOURCE_PHASE_IN_PROGRESS"),
        ]
        inventory = await build_model_artifact_inventory(session, progress_cache)
    node_inventory = inventory.inference_nodes_by_id[str(inference_node_id)]
    assert list(node_inventory.model_images_by_id) == [IMAGE_REFERENCE]
    image_status = node_inventory.model_images_by_id[IMAGE_REFERENCE]
    assert image_status.phase == "RESOURCE_PHASE_IN_PROGRESS"
    assert image_status.expected_digest == IMAGE_DIGEST
    assert image_status.digest is None
    assert node_inventory.transfers_by_id["pull-1"].resource_kind == "RESOURCE_KIND_MODEL_IMAGE"
    assert node_inventory.transfers_by_id["pull-1"].status_message == "Pulling 2 of 9 layers"

    failure = pb.ErrorDetail(
        code="model-image-digest-mismatch",
        message=f"pulled {IMAGE_REFERENCE} has digest sha256:ff, expected {IMAGE_DIGEST}",
        retryable=True,
    )
    second_snapshot = pb.NodeSnapshot(
        snapshot_id="s2",
        inference_node_id=str(inference_node_id),
        model_images=[
            pb.ModelImage(
                resource_id=IMAGE_REFERENCE,
                image_reference=IMAGE_REFERENCE,
                digest="sha256:ff",
                size_bytes=9_000,
                phase=pb.RESOURCE_PHASE_FAILED,
                error=failure,
            )
        ],
    )
    await registry.record_snapshot(second_snapshot, session_id)
    async with sessions() as session:
        observed = (await session.scalars(select(ObservedInferenceNodeModelImageRow))).all()
        assert [(o.image_reference, o.phase, o.digest, o.size_bytes) for o in observed] == [
            (IMAGE_REFERENCE, "RESOURCE_PHASE_FAILED", "sha256:ff", 9_000)
        ]
        assert observed[0].error["message"].endswith(f"expected {IMAGE_DIGEST}")
        node = await session.get(InferenceNodeRow, inference_node_id)
        assert node.storage_inventory == []
    await engine.dispose()


@pytest.mark.asyncio
async def test_desired_state_result_updates_model_image_before_first_snapshot(
    tmp_path,
) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "image-result.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        session.add(desired_model_image_row(inference_node_id, IMAGE_REFERENCE, IMAGE_DIGEST))
        await session.commit()
    registry = InferenceNodeRegistry(sessions)

    await registry.record_desired_state_result(
        inference_node_id,
        session_id,
        pb.DesiredStateResult(
            desired_state_revision=2,
            state=pb.APPLY_STATE_RECONCILING,
            resources=[
                pb.ResourceResult(
                    resource_id=IMAGE_REFERENCE,
                    kind=pb.RESOURCE_KIND_MODEL_IMAGE,
                    phase=pb.RESOURCE_PHASE_FAILED,
                    error=pb.ErrorDetail(
                        code="model-images-unsupported-on-direct-process-node",
                        message="This inference node runs inference as direct processes and has no container runtime to pull vllm/vllm-openai:v0.19.1-cu130",
                        retryable=False,
                    ),
                ),
                # A result for an image nobody requested is ignored, not persisted.
                pb.ResourceResult(
                    resource_id="ghcr.io/other/image:1",
                    kind=pb.RESOURCE_KIND_MODEL_IMAGE,
                    phase=pb.RESOURCE_PHASE_FAILED,
                ),
            ],
        ),
    )
    async with sessions() as session:
        observed = (await session.scalars(select(ObservedInferenceNodeModelImageRow))).all()
        assert [(o.image_reference, o.model_image_id, o.phase) for o in observed] == [
            (IMAGE_REFERENCE, IMAGE_REFERENCE, "RESOURCE_PHASE_FAILED")
        ]
        inventory = await build_model_artifact_inventory(session)
    status = inventory.inference_nodes_by_id[str(inference_node_id)].model_images_by_id[
        IMAGE_REFERENCE
    ]
    assert status.error is not None
    assert status.error.code == "model-images-unsupported-on-direct-process-node"
    assert "no container runtime to pull vllm/vllm-openai:v0.19.1-cu130" in status.error.message

    await registry.record_desired_state_result(
        inference_node_id,
        session_id,
        pb.DesiredStateResult(
            desired_state_revision=2,
            state=pb.APPLY_STATE_APPLIED,
            resources=[
                pb.ResourceResult(
                    resource_id=IMAGE_REFERENCE,
                    kind=pb.RESOURCE_KIND_MODEL_IMAGE,
                    phase=pb.RESOURCE_PHASE_READY,
                )
            ],
        ),
    )
    async with sessions() as session:
        observed = await session.get(
            ObservedInferenceNodeModelImageRow, (inference_node_id, IMAGE_REFERENCE)
        )
        assert observed.phase == "RESOURCE_PHASE_READY"
        assert observed.error is None
    await engine.dispose()


def test_a_node_of_an_earlier_release_reports_its_model_weights_as_cached_file_sets() -> None:
    from control_plane.inference_nodes import model_weight_directory_as_cached_file_set

    made = model_weight_directory_as_cached_file_set(
        pb.ModelWeightDirectory(
            resource_id="org--model-a", directory_name="org--model-a", provider="onprem-ai",
            size_bytes=7, phase=pb.RESOURCE_PHASE_FAILED,
            error=pb.ErrorDetail(code="___probe___", message="___probe___ the download failed"),
        )
    )
    assert (made.cache_key, made.content_kind, made.size_bytes, made.phase) == (
        "org--model-a", pb.CONTENT_KIND_MODEL_WEIGHTS, 7, pb.RESOURCE_PHASE_FAILED
    )
    assert made.error.message == "___probe___ the download failed"
    found = model_weight_directory_as_cached_file_set(
        pb.ModelWeightDirectory(directory_name="found-by-hand", provider="onprem-ai", size_bytes=1)
    )
    assert (found.cache_key, found.content_kind) == ("", pb.CONTENT_KIND_UNSPECIFIED)
