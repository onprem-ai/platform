"""The model weight provider seam: every provider derives the model weights cache keys
the inference node derives, from the shared cases in
``contracts/model-weights/cache-keys.yaml``, and names its weights for people."""

from pathlib import Path
from typing import Any

import pytest
import yaml
from pydantic import ValidationError

from control_plane.model_weight_providers import (
    HuggingFaceModelWeightSource,
    OnpremAiModelWeightSource,
    model_weight_display,
    model_weights_cache_key_for,
    model_weight_source_to_protobuf,
    provider_names,
    validate_model_weight_source,
)

CORPUS_PATH = (
    Path(__file__).resolve().parents[5] / "contracts" / "model-weights" / "cache-keys.yaml"
)
CORPUS: dict[str, Any] = yaml.safe_load(CORPUS_PATH.read_bytes())


@pytest.mark.parametrize("case", CORPUS["accepted"], ids=lambda case: case["name"])
def test_ids_match_the_shared_cases(case: dict[str, Any]) -> None:
    source = validate_model_weight_source(case["source"])
    assert model_weights_cache_key_for(source) == case["model_weights_cache_key"]


@pytest.mark.parametrize("case", CORPUS["refused"], ids=lambda case: case["name"])
def test_refused_sources_name_the_cause(case: dict[str, Any]) -> None:
    with pytest.raises((ValueError, ValidationError)) as refusal:
        model_weights_cache_key_for(validate_model_weight_source(case["source"]))
    for name in case["names"]:
        assert name in str(refusal.value)


def test_every_provider_is_registered() -> None:
    assert provider_names() == ("onprem-ai", "huggingface")


def test_a_missing_list_an_empty_list_and_a_list_are_three_weights() -> None:
    whole = OnpremAiModelWeightSource(repository="org--Model--model")
    none = OnpremAiModelWeightSource(repository="org--Model--model", files=[])
    some = OnpremAiModelWeightSource(repository="org--Model--model", files=["config.json"])
    ids = {model_weights_cache_key_for(source) for source in (whole, none, some)}
    assert len(ids) == 3
    assert model_weight_source_to_protobuf(whole).onprem_ai.HasField("selection") is False
    assert model_weight_source_to_protobuf(none).onprem_ai.HasField("selection") is True
    assert list(model_weight_source_to_protobuf(none).onprem_ai.selection.files) == []


def test_the_display_keeps_the_encoded_facts_in_its_details() -> None:
    source = HuggingFaceModelWeightSource(
        repository="Qwen/Qwen3-8B",
        revision="9c2e5a1f04b7d3e8a6c0b1f2e3d4c5b6a7980112",
        files=["config.json", "model.safetensors"],
    )
    display = model_weight_display(source)
    assert (display.org, display.title) == ("Qwen", "Qwen3-8B")
    details = {detail.label: detail.value for detail in display.details}
    assert details["Commit"] == "9c2e5a1f04b7d3e8a6c0b1f2e3d4c5b6a7980112"
    assert details["Files"] == "2 selected files"
    assert details["Model weights cache key"] == model_weights_cache_key_for(source)


@pytest.mark.parametrize(
    ("repository", "org", "title"),
    [
        ("unsloth--Qwen3.8-27B-NVFP4--model", "unsloth", "Qwen3.8-27B-NVFP4"),
        ("unsloth--Qwen3-Coder-Next-GGUF--Qwen3-Coder-Next-Q8_0", "unsloth", "Qwen3-Coder-Next-GGUF--Qwen3-Coder-Next-Q8_0"),
        ("org--Model--model--extra", "org", "Model--model--extra"),
        ("single-name", None, "single-name"),
    ],
)
def test_an_onprem_ai_title_drops_only_a_trailing_model_suffix(
    repository: str, org: str | None, title: str
) -> None:
    display = model_weight_display(OnpremAiModelWeightSource(repository=repository))
    assert (display.org, display.title) == (org, title)


def test_removed_selection_fields_are_refused() -> None:
    for removed in ("subdirectory", "exclude", "model_dir_name"):
        with pytest.raises(ValidationError):
            validate_model_weight_source(
                {"provider": "onprem-ai", "repository": "org--Model--model", removed: "x"}
            )
