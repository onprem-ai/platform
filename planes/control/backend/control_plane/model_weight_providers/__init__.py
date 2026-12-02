"""The seam between model weights and the parties they are downloaded from.

Each provider owns its rules: how a source is validated, how its model weights cache key
(the name computed from the source, the same on every inference node, and the directory
name of the cached files, ``<root>/<provider>/<model_weights_cache_key>``) is derived,
how it is sent to the node, and how it is shown to people. The inference node derives
the same key (``internal/modelweights/providers``); both test against
``contracts/model-weights/cache-keys.yaml``.

A new provider is one module here with its source model and its rules, plus one entry
in :data:`PROVIDERS`. Nothing outside this package knows how a key is built.
"""

from typing import Annotated

from pydantic import Field, TypeAdapter

from control_plane.model_weight_providers.common import (
    ModelWeightDisplay,
    ModelWeightProviderRules,
)
from control_plane.model_weight_providers.huggingface import (
    HUGGINGFACE_PROVIDER,
    HuggingFaceModelWeightSource,
)
from control_plane.model_weight_providers.onprem_ai import (
    ONPREM_AI_PROVIDER,
    OnpremAiModelWeightSource,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

ModelWeightSourceModel = Annotated[
    OnpremAiModelWeightSource | HuggingFaceModelWeightSource,
    Field(discriminator="provider"),
]

_SOURCE_ADAPTER: TypeAdapter[ModelWeightSourceModel] = TypeAdapter(ModelWeightSourceModel)

PROVIDERS: dict[str, ModelWeightProviderRules] = {
    ONPREM_AI_PROVIDER.name: ONPREM_AI_PROVIDER,
    HUGGINGFACE_PROVIDER.name: HUGGINGFACE_PROVIDER,
}


def provider_names() -> tuple[str, ...]:
    """Every provider directory name, in registry order."""
    return tuple(PROVIDERS)


def _rules_for(source: ModelWeightSourceModel) -> ModelWeightProviderRules:
    return PROVIDERS[source.provider]


def validate_model_weight_source(source: object) -> ModelWeightSourceModel:
    """Validate a source from any boundary into its provider's model."""
    return _SOURCE_ADAPTER.validate_python(source)


def model_weights_cache_key_for(source: ModelWeightSourceModel) -> str:
    """The model weights cache key of one source; raises ``ValueError`` with the reason."""
    return _rules_for(source).model_weights_cache_key(source)


def model_weight_display(source: ModelWeightSourceModel) -> ModelWeightDisplay:
    """How people see one model weight: its organization, a title, and the facts behind
    its model weights cache key."""
    return _rules_for(source).display(source)


def model_weight_source_to_protobuf(source: ModelWeightSourceModel) -> pb.CachedFileSetSource:
    """The source as the desired state sends it to the inference node."""
    return _rules_for(source).to_protobuf(source)


__all__ = [
    "PROVIDERS",
    "HuggingFaceModelWeightSource",
    "ModelWeightDisplay",
    "ModelWeightSourceModel",
    "OnpremAiModelWeightSource",
    "model_weight_display",
    "model_weights_cache_key_for",
    "model_weight_source_columns",
    "model_weight_source_from_columns",
    "model_weight_source_to_protobuf",
    "provider_names",
    "validate_model_weight_source",
]


def model_weight_source_columns(source: ModelWeightSourceModel) -> dict[str, object]:
    """The source as the typed columns of ``desired_inference_node_model_weights``."""
    return {
        "provider": source.provider,
        "repository": source.repository,
        "revision": getattr(source, "revision", None),
        "files": None if source.files is None else list(source.files),
    }


def model_weight_source_from_columns(
    provider: str, repository: str, revision: str | None, files: list[str] | None
) -> ModelWeightSourceModel:
    """The source a desired model weight row stores."""
    source: dict[str, object] = {"provider": provider, "repository": repository}
    if revision is not None:
        source["revision"] = revision
    if files is not None:
        source["files"] = list(files)
    return validate_model_weight_source(source)
