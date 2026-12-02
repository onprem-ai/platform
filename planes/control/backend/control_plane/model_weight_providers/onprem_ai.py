"""OnPrem AI model storage: signed repositories, each named by its published repository
name. A repository has no revision: the publisher may correct it in place, and the
inference node updates its copy under the same model weights cache key.

Key: the repository's name ``[--sel-<7 hex>]``.
"""

from typing import Literal

from pydantic import BaseModel, ConfigDict, field_validator

from control_plane.model_storage import validate_model_storage_directory_name
from control_plane.model_weight_providers.common import (
    ID_SEPARATOR,
    ModelWeightDetail,
    ModelWeightDisplay,
    check_directory_name,
    file_selection_to_protobuf,
    selection_details,
    selection_part,
    validate_relative_paths,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

# A suffix published repository names carry for no reason a reader needs; the title
# leaves it out. Nothing else reads any meaning into it.
_TITLE_DROPPED_SUFFIX = "--model"


class OnpremAiModelWeightSource(BaseModel):
    """A repository in OnPrem AI model storage, by its published name
    (``<org>--<model>[--<variant>]``). ``files`` absent downloads every file; a list
    downloads exactly those, none for an empty list."""

    model_config = ConfigDict(extra="forbid", strict=True)

    provider: Literal["onprem-ai"] = "onprem-ai"
    repository: str
    files: list[str] | None = None

    @field_validator("repository")
    @classmethod
    def _validate_repository(cls, value: str) -> str:
        return validate_model_storage_directory_name(value)

    @field_validator("files")
    @classmethod
    def _validate_files(cls, values: list[str] | None) -> list[str] | None:
        return validate_relative_paths(values)


def _org_and_title(repository: str) -> tuple[str | None, str]:
    """The organization is the part before the first ``--`` of the repository name, the
    title the rest without a trailing ``--model``. A name without ``--`` has no
    organization."""
    org, separator, rest = repository.partition(ID_SEPARATOR)
    if not separator or not org or not rest:
        return None, repository.removesuffix(_TITLE_DROPPED_SUFFIX) or repository
    return org, rest.removesuffix(_TITLE_DROPPED_SUFFIX) or rest


class OnpremAiRules:
    name = "onprem-ai"

    def model_weights_cache_key(self, source: OnpremAiModelWeightSource) -> str:
        try:
            return check_directory_name(source.repository + selection_part(source.files))
        except ValueError as error:
            raise ValueError(
                f"OnPrem AI repository {source.repository!r} cannot be stored on an inference "
                f"node: {error}"
            ) from error

    def display(self, source: OnpremAiModelWeightSource) -> ModelWeightDisplay:
        org, title = _org_and_title(source.repository)
        return ModelWeightDisplay(
            org=org,
            title=title,
            details=[
                ModelWeightDetail(label="Repository", value=source.repository),
                *selection_details(source.files),
                ModelWeightDetail(
                    label="Model weights cache key", value=self.model_weights_cache_key(source)
                ),
            ],
        )

    def to_protobuf(self, source: OnpremAiModelWeightSource) -> pb.CachedFileSetSource:
        return pb.CachedFileSetSource(
            onprem_ai=pb.OnpremAiModelSource(
                repository=source.repository, selection=file_selection_to_protobuf(source.files)
            )
        )


ONPREM_AI_PROVIDER = OnpremAiRules()
