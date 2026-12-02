"""Where one inference node keeps its files, as it reports them."""

from onprem_ai.platform.v1 import inference_management_pb2 as pb
from pydantic import BaseModel, ConfigDict


class InferenceNodeDataDirectories(BaseModel):
    """The contract's ``NodeDataDirectories`` in Pydantic form.

    The data directory is an installation setting: the control plane stores and displays
    it read-only and never changes it. The cached file set directory is changeable from the
    control plane through ``POST /api/v1/inference-nodes/cached-file-set-directory/change``;
    the node applies the change and its next snapshot reports the new path here.

    An unresolved path remains empty so the operator surface can report that truth
    instead of inventing a path.
    """

    model_config = ConfigDict(extra="forbid", strict=True)

    data_directory: str
    cached_file_set_directory: str


def inference_node_data_directories_from_protobuf(
    directories: pb.NodeDataDirectories,
) -> InferenceNodeDataDirectories:
    return InferenceNodeDataDirectories(
        data_directory=directories.data_directory,
        cached_file_set_directory=directories.cached_file_set_directory,
    )
