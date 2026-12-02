"""The Hugging Face hub: a public repository ``<org>/<repo>`` at a pinned 40-character
commit. A commit never changes, so a new commit is a different model weight with a
directory of its own.

Key: ``<org>--<repo>--commit-<7 hex>[--sel-<7 hex>]``.
"""

import re
from typing import Literal

from pydantic import BaseModel, ConfigDict, field_validator

from control_plane.model_weight_providers.common import (
    ID_SEPARATOR,
    SHORT_HASH_LENGTH,
    ModelWeightDetail,
    ModelWeightDisplay,
    check_directory_name,
    file_selection_to_protobuf,
    selection_details,
    selection_part,
    validate_relative_paths,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

HUGGINGFACE_REVISION_PATTERN = re.compile(r"^[0-9a-f]{40}$")
_REPOSITORY_PATTERN = re.compile(r"^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?/[A-Za-z0-9._-]+$")


class HuggingFaceModelWeightSource(BaseModel):
    """One Hugging Face repository at one pinned commit. ``files`` absent downloads
    every file; a list downloads exactly those, none for an empty list."""

    model_config = ConfigDict(extra="forbid", strict=True)

    provider: Literal["huggingface"] = "huggingface"
    repository: str
    revision: str
    files: list[str] | None = None

    @field_validator("repository")
    @classmethod
    def _validate_repository(cls, value: str) -> str:
        if _REPOSITORY_PATTERN.match(value) is None:
            raise ValueError(
                f"Hugging Face repository {value!r} must have the form '<org>/<repo>' using "
                "letters, digits, '.', '_' and '-'"
            )
        if ID_SEPARATOR in value:
            raise ValueError(
                f"Hugging Face repository {value!r} contains '--', which separates the parts of "
                "a model weights cache key; such a repository cannot be named unambiguously"
            )
        return value

    @field_validator("revision")
    @classmethod
    def _validate_revision(cls, value: str) -> str:
        if HUGGINGFACE_REVISION_PATTERN.match(value) is None:
            raise ValueError(
                f"Hugging Face revision {value!r} must be a full 40-character lowercase "
                "hexadecimal commit hash; branch names and tags are not pinned"
            )
        return value

    @field_validator("files")
    @classmethod
    def _validate_files(cls, values: list[str] | None) -> list[str] | None:
        return validate_relative_paths(values)


class HuggingFaceRules:
    name = "huggingface"

    def model_weights_cache_key(self, source: HuggingFaceModelWeightSource) -> str:
        organization, _, repository = source.repository.partition("/")
        commit = source.revision[:SHORT_HASH_LENGTH]
        try:
            return check_directory_name(
                f"{organization}{ID_SEPARATOR}{repository}{ID_SEPARATOR}commit-{commit}"
                + selection_part(source.files)
            )
        except ValueError as error:
            raise ValueError(
                f"Hugging Face repository {source.repository!r} cannot be stored on an inference "
                f"node: {error}"
            ) from error

    def display(self, source: HuggingFaceModelWeightSource) -> ModelWeightDisplay:
        org, _, title = source.repository.partition("/")
        return ModelWeightDisplay(
            org=org,
            title=title,
            details=[
                ModelWeightDetail(label="Repository", value=source.repository),
                ModelWeightDetail(label="Commit", value=source.revision),
                *selection_details(source.files),
                ModelWeightDetail(
                    label="Model weights cache key", value=self.model_weights_cache_key(source)
                ),
            ],
        )

    def to_protobuf(self, source: HuggingFaceModelWeightSource) -> pb.CachedFileSetSource:
        return pb.CachedFileSetSource(
            huggingface=pb.HuggingFaceModelSource(
                repository=source.repository,
                revision=source.revision,
                selection=file_selection_to_protobuf(source.files),
            )
        )


HUGGINGFACE_PROVIDER = HuggingFaceRules()
