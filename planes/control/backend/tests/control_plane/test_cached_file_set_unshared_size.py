"""The unshared size of a cached file set as the control plane records it (issue #437,
C5): the node's value when it measured one, NULL from a node that does not, never 0."""

import uuid
from datetime import UTC, datetime

from control_plane.inference_nodes import InferenceNodeRegistry
from onprem_ai.platform.v1 import inference_management_pb2 as pb


def _row(cached_file_set: pb.CachedFileSet):
    return InferenceNodeRegistry.cached_file_set_to_row(uuid.uuid4(), cached_file_set, datetime.now(UTC))


def test_the_unshared_size_the_node_measured_is_recorded() -> None:
    row = _row(pb.CachedFileSet(directory_name="set-a", size_bytes=5000, unshared_size_bytes=300))
    assert (row.size_bytes, row.unshared_size_bytes) == (5000, 300)


def test_an_unshared_size_of_zero_is_a_value() -> None:
    row = _row(pb.CachedFileSet(directory_name="set-a", size_bytes=5000, unshared_size_bytes=0))
    assert row.unshared_size_bytes == 0


def test_a_node_that_does_not_measure_it_records_null() -> None:
    row = _row(pb.CachedFileSet(directory_name="set-a", size_bytes=5000))
    assert row.unshared_size_bytes is None
