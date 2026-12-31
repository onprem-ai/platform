"""When a replica last used a cached fileset or a model image, as the control plane records it from the node's report: the node's time when it sent one, NULL when it sent none."""

import uuid
from datetime import UTC, datetime, timedelta

from google.protobuf.timestamp_pb2 import Timestamp

from control_plane.inference_nodes import InferenceNodeRegistry
from onprem_ai.platform.v1 import inference_management_pb2 as pb


def _timestamp(moment: datetime) -> Timestamp:
    timestamp = Timestamp()
    timestamp.FromDatetime(moment)
    return timestamp


def test_the_last_use_a_node_reports_is_recorded() -> None:
    used_at = (datetime.now(UTC) - timedelta(days=3)).replace(microsecond=0)
    fileset = InferenceNodeRegistry.cached_file_set_to_row(
        uuid.uuid4(), pb.CachedFileSet(directory_name="set-a", last_used_at=_timestamp(used_at)), datetime.now(UTC)
    )
    image = InferenceNodeRegistry.model_image_to_row(
        uuid.uuid4(),
        pb.ModelImage(image_reference="registry.example/engine:1", last_used_at=_timestamp(used_at)),
        datetime.now(UTC),
    )
    assert (fileset.last_used_at, image.last_used_at) == (used_at, used_at)


def test_no_reported_last_use_records_null() -> None:
    fileset = InferenceNodeRegistry.cached_file_set_to_row(
        uuid.uuid4(), pb.CachedFileSet(directory_name="set-a"), datetime.now(UTC)
    )
    image = InferenceNodeRegistry.model_image_to_row(
        uuid.uuid4(), pb.ModelImage(image_reference="registry.example/engine:1"), datetime.now(UTC)
    )
    assert (fileset.last_used_at, image.last_used_at) == (None, None)
