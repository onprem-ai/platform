"""The shapes of changing an inference node's cached file set directory.

The node is authoritative: it validates the path, refuses while it holds model weights or
runs a download, creates or adopts the new directory, persists it, and deletes the old
one. These models carry the operator's request to it and its answer back, field for field
with ``ChangeCachedFileSetDirectoryRequest`` / ``ChangeCachedFileSetDirectoryResult``.
"""

import uuid

from pydantic import BaseModel, ConfigDict, Field

from control_plane.inference_node_requests import (
    InferenceNodeReportedFailure,
    UnsupportedInferenceNodeAnswer,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

#: The node creates a directory, proves it writable, and deletes the previous directory,
#: which may be a large tree of empty directories on a slow disk. Waiting less would tell
#: the operator nothing happened while the node is still finishing the change.
CHANGE_DEADLINE_SECONDS = 60.0

#: A path longer than Linux's PATH_MAX is refused before anything is sent.
CACHED_FILE_SET_DIRECTORY_MAXIMUM_CHARACTERS = 4096

# The node's refusal codes (contract vocabulary, contracts/management.md).
INVALID_CODE = "cached-file-set-directory-invalid"
TARGET_NOT_EMPTY_CODE = "cached-file-set-directory-target-not-empty"
NOT_EMPTY_CODE = "cached-file-set-directory-not-empty"
DOWNLOADS_ACTIVE_CODE = "cached-file-set-directory-downloads-active"
NOT_WRITABLE_CODE = "cached-file-set-directory-not-writable"
NOT_PERSISTED_CODE = "cached-file-set-directory-not-persisted"
INSPECTION_FAILED_CODE = "cached-file-set-directory-inspection-failed"


class ChangeCachedFileSetDirectoryRequest(BaseModel):
    """Keep one inference node's cached file sets in another directory."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # JSON has no UUID scalar, so permit canonical UUID strings for this field only.
    inference_node_id: uuid.UUID = Field(strict=False, description="The inference node's id, as GET /api/v1/inference-nodes/list answers it (inference_node_id).")
    # Checked for emptiness and shape by the route, which answers with an operator
    # sentence; the node decides everything else.
    cached_file_set_directory: str = Field(
        max_length=CACHED_FILE_SET_DIRECTORY_MAXIMUM_CHARACTERS,
        description=(
            "The absolute directory on the inference node where its cached file sets (model weights and benchmark files) are "
            "kept from now on. The node's service account must be able to write there; "
            "the weights already downloaded are moved, and the old directory is deleted "
            "when it can be."
        ),
    )


class ChangeCachedFileSetDirectoryView(BaseModel):
    """The node's answer to a change it applied."""

    model_config = ConfigDict(extra="forbid", strict=True)

    # The cached file set directory in effect now.
    cached_file_set_directory: str
    # Set when the change stands but the previous directory could not be deleted: the
    # node's complete reason, which the operator acts on by deleting it themselves.
    previous_directory_removal_error: str | None = None


class CachedFileSetDirectoryChangeRefused(InferenceNodeReportedFailure):
    """The node refused the change, and nothing changed.

    Carries the directory still in effect, because the operator-facing sentence for a
    refusal names it: "still holds model weights in <that path>".
    """

    def __init__(
        self, code: str, message: str, *, cached_file_set_directory: str, retryable: bool = True
    ) -> None:
        super().__init__(code, message)
        self.cached_file_set_directory = cached_file_set_directory
        # False when the node says no operator action resolves it: a code that is
        # expected by itself (not writable) can still carry a defect, such as the
        # machine's directory preparation failing after it acted.
        self.retryable = retryable


def change_from_protobuf(result: pb.ChangeCachedFileSetDirectoryResult) -> ChangeCachedFileSetDirectoryView:
    """Decode the node's answer; a refusal raises, an answer missing its directory is unreadable."""
    if result.HasField("error"):
        raise CachedFileSetDirectoryChangeRefused(
            result.error.code,
            result.error.message,
            cached_file_set_directory=result.cached_file_set_directory,
            retryable=result.error.retryable,
        )
    if not result.cached_file_set_directory:
        # The contract says a success always names the directory in effect. An answer
        # without one cannot be shown as "changed to nothing".
        raise UnsupportedInferenceNodeAnswer(
            f"the inference node answered change request {result.request_id} with neither "
            "an error nor the cached file set directory in effect"
        )
    return ChangeCachedFileSetDirectoryView(
        cached_file_set_directory=result.cached_file_set_directory,
        previous_directory_removal_error=result.previous_directory_removal_error or None,
    )
