"""Where an inference node keeps its files, from its snapshot into PostgreSQL.

The node reports both directories and the control plane stores them so an operator can
read them on the Servers page's Config tab. The data directory is an installation setting
nothing here writes back; the cached file set directory changes only through a command the
node applies, and its next snapshot is what lands here.
"""

import uuid

import pytest
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from control_plane.inference_node_data_directories import (
    InferenceNodeDataDirectories,
    inference_node_data_directories_from_protobuf,
)
from control_plane.inference_nodes import InferenceNodeRegistry, read_inference_nodes
from control_plane.models import InferenceNodeRow
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

DATA_DIRECTORY = "/var/lib/onprem-ai/inference-node"
CACHED_FILE_SET_DIRECTORY = "/mnt/___probe___/cached-file-sets"


def _snapshot(inference_node_id: uuid.UUID, **overrides) -> pb.NodeSnapshot:
    reported = {
        "data_directory": DATA_DIRECTORY,
        "cached_file_set_directory": CACHED_FILE_SET_DIRECTORY,
    } | overrides
    return pb.NodeSnapshot(
        snapshot_id="s1",
        inference_node_id=str(inference_node_id),
        data_directories=pb.NodeDataDirectories(**reported),
    )


@pytest.mark.asyncio
async def test_snapshot_stores_where_the_inference_node_keeps_its_files(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "directories.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    await registry.record_snapshot(_snapshot(inference_node_id), session_id)

    async with sessions() as session:
        stored = (await session.get(InferenceNodeRow, inference_node_id)).data_directories
        assert stored == {
            "data_directory": DATA_DIRECTORY,
            "cached_file_set_directory": CACHED_FILE_SET_DIRECTORY,
        }
        # The stored JSON is exactly what the strict model accepts back.
        validated = InferenceNodeDataDirectories.model_validate(stored)
        assert validated.data_directory == DATA_DIRECTORY
        assert validated.cached_file_set_directory == CACHED_FILE_SET_DIRECTORY
        (node,) = await read_inference_nodes(session)
        assert node.data_directories is not None
        assert node.data_directories.data_directory == DATA_DIRECTORY
        assert node.data_directories.cached_file_set_directory == CACHED_FILE_SET_DIRECTORY
    await engine.dispose()


@pytest.mark.asyncio
async def test_an_unresolved_data_directory_stays_empty(tmp_path) -> None:
    """The control plane keeps an empty report rather than inventing a default."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "unresolved.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    await registry.record_snapshot(_snapshot(inference_node_id, data_directory=""), session_id)

    async with sessions() as session:
        stored = (await session.get(InferenceNodeRow, inference_node_id)).data_directories
        assert stored["data_directory"] == ""
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_snapshot_without_the_field_keeps_what_was_reported_before(tmp_path) -> None:
    """A snapshot that carries no directories report leaves the paths the node already
    reported as they are."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "absent.sqlite")
    inference_node_id = uuid.uuid4()
    session_id = await add_connected_inference_node(sessions, inference_node_id)
    registry = InferenceNodeRegistry(sessions)

    await registry.record_snapshot(_snapshot(inference_node_id), session_id)
    await registry.record_snapshot(
        pb.NodeSnapshot(snapshot_id="s2", inference_node_id=str(inference_node_id)),
        session_id,
    )

    async with sessions() as session:
        stored = (await session.get(InferenceNodeRow, inference_node_id)).data_directories
        assert stored["data_directory"] == DATA_DIRECTORY
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_node_that_never_reported_them_reads_as_none(tmp_path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "never.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)

    async with sessions() as session:
        (node,) = await read_inference_nodes(session)
        assert node.data_directories is None
    await engine.dispose()


def test_the_protobuf_mapping_carries_the_cached_file_set_directory() -> None:
    directories = inference_node_data_directories_from_protobuf(
        pb.NodeDataDirectories(
            data_directory=DATA_DIRECTORY, cached_file_set_directory=CACHED_FILE_SET_DIRECTORY
        )
    )
    assert directories.data_directory == DATA_DIRECTORY
    assert directories.cached_file_set_directory == CACHED_FILE_SET_DIRECTORY
