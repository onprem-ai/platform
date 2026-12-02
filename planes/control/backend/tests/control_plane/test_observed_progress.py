"""Redis holds progress that is worthless a minute later; PostgreSQL holds the rest.

A write refreshes the node's key and its TTL. A replace is the node's complete view of
its own progress. A read during a Redis outage degrades to blank progress and logs the
complete reason, because phases come from PostgreSQL and stay on screen either way.
"""

import logging
import uuid

import pytest
from redis.exceptions import ConnectionError as RedisConnectionError

from control_plane.observed_progress import (
    OBSERVED_PROGRESS_TTL_SECONDS,
    InferenceNodeObservedProgressCache,
    InferenceServiceReplicaProgressSnapshot,
    ReplicaGpuMeasurement,
    TransferProgressSnapshot,
)

from tests.control_plane.observed_progress_test_support import FakeRedis


def _transfer(transfer_id: str, completed_bytes: int) -> TransferProgressSnapshot:
    return TransferProgressSnapshot(
        transfer_id=transfer_id,
        resource_id="org--model-a",
        resource_kind="RESOURCE_KIND_MODEL_WEIGHT",
        phase="TRANSFER_PHASE_DOWNLOADING",
        completed_bytes=completed_bytes,
        total_bytes=1000,
        progress_percent=completed_bytes // 10,
        bytes_per_second=2048,
        status_message="Downloading 3 of 12 files",
        error=None,
        started_at="2026-09-06T10:00:00+00:00",
        updated_at="2026-09-06T10:00:02+00:00",
    )


def _replica(replica_id: str, progress_percent: int) -> InferenceServiceReplicaProgressSnapshot:
    return InferenceServiceReplicaProgressSnapshot(
        inference_service_replica_id=replica_id,
        progress_percent=progress_percent,
        status_message="Loading model",
        gpu_measurements_by_uuid={
            "GPU-1729481e": ReplicaGpuMeasurement(
                vram_used_bytes=12 << 30,
                vram_used_by_other_processes_bytes=1 << 30,
                sm_utilization_percent=47.5,
                memory_bandwidth_utilization_percent=23.0,
                encoder_utilization_percent=0.0,
                decoder_utilization_percent=0.0,
            )
        },
        observed_at="2026-09-06T10:00:02+00:00",
    )


async def test_stored_transfer_progress_comes_back_under_a_short_ttl() -> None:
    redis_client = FakeRedis()
    cache = InferenceNodeObservedProgressCache(redis_client)
    inference_node_id = uuid.uuid4()

    await cache.store_transfer_progress(inference_node_id, _transfer("t-1", 100))
    await cache.store_transfer_progress(inference_node_id, _transfer("t-1", 400))
    await cache.store_transfer_progress(inference_node_id, _transfer("t-2", 10))

    progress = await cache.read_transfer_progress([inference_node_id])
    assert sorted(progress[inference_node_id]) == ["t-1", "t-2"]
    assert progress[inference_node_id]["t-1"].completed_bytes == 400
    assert progress[inference_node_id]["t-1"].bytes_per_second == 2048
    assert progress[inference_node_id]["t-1"].status_message == "Downloading 3 of 12 files"
    key = f"onprem_ai:inference_node_transfer_progress:{inference_node_id}"
    assert redis_client.expirations[key] == OBSERVED_PROGRESS_TTL_SECONDS


async def test_replace_is_the_nodes_complete_view_of_its_own_progress() -> None:
    redis_client = FakeRedis()
    cache = InferenceNodeObservedProgressCache(redis_client)
    inference_node_id = uuid.uuid4()

    await cache.store_transfer_progress(inference_node_id, _transfer("gone", 10))
    await cache.replace_transfer_progress(inference_node_id, [_transfer("t-1", 900)])
    progress = await cache.read_transfer_progress([inference_node_id])
    assert list(progress[inference_node_id]) == ["t-1"]

    await cache.replace_replica_progress(inference_node_id, [_replica("r-1", 60)])
    replica_progress = await cache.read_replica_progress([inference_node_id])
    assert replica_progress[inference_node_id]["r-1"].progress_percent == 60
    assert (
        replica_progress[inference_node_id]["r-1"].gpu_measurements_by_uuid[
            "GPU-1729481e"
        ].vram_used_bytes
        == 12 << 30
    )
    await cache.replace_replica_progress(inference_node_id, [])
    assert await cache.read_replica_progress([inference_node_id]) == {inference_node_id: {}}


async def test_a_redis_outage_blanks_progress_and_logs_the_complete_reason(
    caplog: pytest.LogCaptureFixture,
) -> None:
    inference_node_id = uuid.uuid4()
    cache = InferenceNodeObservedProgressCache(
        FakeRedis(fail_with=RedisConnectionError("Connection refused connecting to redis:6379"))
    )
    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        assert await cache.read_transfer_progress([inference_node_id]) == {inference_node_id: {}}
        assert await cache.read_replica_progress([inference_node_id]) == {inference_node_id: {}}
        await cache.store_transfer_progress(inference_node_id, _transfer("t-1", 1))
        await cache.store_replica_progress(inference_node_id, _replica("r-1", 5))
    messages = [record.getMessage() for record in caplog.records]
    assert len(messages) == 4
    for message in messages:
        assert "ConnectionError" in message
        assert "Connection refused connecting to redis:6379" in message
        assert str(inference_node_id) in message


async def test_unreadable_stored_progress_is_reported_and_skipped(
    caplog: pytest.LogCaptureFixture,
) -> None:
    redis_client = FakeRedis()
    cache = InferenceNodeObservedProgressCache(redis_client)
    inference_node_id = uuid.uuid4()
    await cache.store_transfer_progress(inference_node_id, _transfer("t-1", 100))
    key = f"onprem_ai:inference_node_transfer_progress:{inference_node_id}"
    redis_client.hashes[key][b"t-2"] = b'{"transfer_id": "t-2"}'

    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        progress = await cache.read_transfer_progress([inference_node_id])
    assert list(progress[inference_node_id]) == ["t-1"]
    assert "t-2" in caplog.records[0].getMessage()
    assert "ValidationError" in caplog.records[0].getMessage()


@pytest.mark.asyncio
async def test_a_write_and_its_ttl_reach_redis_as_one_pipeline() -> None:
    """Two round trips let a key exist without its TTL between them -- and, for a replace,
    let a reader see the node's progress deleted but not yet rewritten. One pipeline makes
    the write and its expiry a single exchange."""
    redis_client = FakeRedis()
    cache = InferenceNodeObservedProgressCache(redis_client)
    inference_node_id = uuid.uuid4()

    await cache.store_replica_progress(inference_node_id, _replica("r-1", 40))
    assert redis_client.executed_pipelines == [["hset", "expire"]]

    await cache.replace_replica_progress(inference_node_id, [_replica("r-1", 60)])
    assert redis_client.executed_pipelines[-1] == ["delete", "hset", "expire"]

    # A replace with nothing to store still clears the node's key, in one exchange.
    await cache.replace_replica_progress(inference_node_id, [])
    assert redis_client.executed_pipelines[-1] == ["delete"]
    assert await cache.read_replica_progress([inference_node_id]) == {
        inference_node_id: {}
    }


@pytest.mark.asyncio
async def test_a_failed_pipeline_keeps_its_complete_reason(
    caplog: pytest.LogCaptureFixture,
) -> None:
    redis_client = FakeRedis(fail_with=RedisConnectionError("Connection refused by redis:6379"))
    cache = InferenceNodeObservedProgressCache(redis_client)
    inference_node_id = uuid.uuid4()
    with caplog.at_level(logging.ERROR, logger="uvicorn.error"):
        await cache.store_replica_progress(inference_node_id, _replica("r-1", 40))
        await cache.replace_transfer_progress(inference_node_id, [_transfer("t-1", 100)])
    logged = " ".join(record.getMessage() for record in caplog.records)
    assert "Connection refused by redis:6379" in logged
    assert "ConnectionError" in logged
