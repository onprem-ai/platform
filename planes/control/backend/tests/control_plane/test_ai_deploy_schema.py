"""The ai-deploy JSON Schema as the one definition of a valid profile.

Pins the decisions the schema carries -- null is "not set", an empty string is not a
value, 2.0 is the whole number 2, duplicate YAML keys are refused, formats are checked,
defaults come from the schema -- and guards the schema against drifting from the files
that must follow it: every catalog profile and every example validates, and the models
that read a validated document know no field the schema does not define.
"""

import copy
import json
from pathlib import Path
from typing import Any

import pytest
import yaml
from pydantic import BaseModel

from control_plane.ai_deploy_profiles import (
    AiDeployProfileDocument,
    AiDeployProfileError,
    parse_ai_deploy_profile,
)
from control_plane.ai_deploy_schema import (
    AI_DEPLOY_SCHEMA_ID,
    MAX_REPORTED_VIOLATIONS,
    AiDeploySchemaError,
    bundled_schema,
    load_profile_yaml,
    AI_DEPLOY_SCHEMA_IDS_BY_VERSION,
    read_schema_version,
    readable_profile_document,
    unknown_profile_fields,
    validate_profile_document,
    with_schema_defaults,
)
from tests.control_plane.catalog_test_support import DEPLOY_PROFILE_FIXTURES

REVISION = "e9b17a517caa151279eeaf05fc973b3a11d9e0f9"
BACKEND_DIRECTORY = Path(__file__).resolve().parents[2]
SCHEMA_FILE = (
    BACKEND_DIRECTORY
    / "control_plane/json_schemas/ai-deploy-profiles/v1.1.0/ai-deploy.schema.json"
)


def _marker() -> dict[str, Any]:
    return {
        "$schema": AI_DEPLOY_SCHEMA_ID,
        "display": {
            "name": "Test Model",
            "short_description": "A profile for tests.",
            "maturity": "stable",
            "author": "onprem-ai",
        },
        "model": {
            "format": "safetensors",
            "quantization": "fp8",
            "capabilities": {"input": ["text"], "output": ["text"]},
            "weights": {
                "model": {"provider": "huggingface", "repository": "org/model", "revision": REVISION}
            },
        },
        "hardware": {
            "gpu": {
                "product": "nvidia-rtx-pro-6000-blackwell",
                "count": 1,
                "memory_bytes_per_device": 85899345920,
            }
        },
        "runtime": {"engine": "vllm", "compose": "compose.yaml"},
        "api": {
            "routing_model_id": "test-model",
            "openai": {"container": "inference", "port": 8080},
        },
    }


def _refusal(document: dict[str, Any]) -> str:
    with pytest.raises(AiDeploySchemaError) as raised:
        validate_profile_document(document)
    return str(raised.value)


# --------------------------------------------------------------------------------------
# The schema's own identity
# --------------------------------------------------------------------------------------


def test_the_bundled_schema_is_a_valid_draft_2020_12_schema_under_its_id() -> None:
    schema = bundled_schema(AI_DEPLOY_SCHEMA_ID)
    assert schema is not None
    assert schema["$id"] == AI_DEPLOY_SCHEMA_ID
    assert schema["$schema"] == "https://json-schema.org/draft/2020-12/schema"
    validate_profile_document(_marker())


def test_a_schema_path_outside_the_bundled_directory_resolves_to_nothing() -> None:
    assert bundled_schema("https://schemas.onprem.ai/../etc/passwd") is None
    assert bundled_schema("https://example.com/ai-deploy.schema.json") is None
    assert bundled_schema("https://schemas.onprem.ai/ai-deploy-profiles/v9/ai-deploy.schema.json") is None


@pytest.mark.parametrize(
    "schema_reference",
    [
        # A catalog card reaching the spec schema in its own repository by a relative path.
        "../../spec/schemas/ai-deploy-profiles/v1.1.0/ai-deploy.schema.json",
        "https://example.com/ai-deploy-profiles/v1.1.0/ai-deploy.schema.json",
        "https://schemas.onprem.ai/ai-deploy-profiles/v1alpha1/ai-deploy.schema.json",
        # Not semantic versions: a strict semver reader refuses them, so does the format.
        "https://schemas.onprem.ai/ai-deploy-profiles/v1.1/ai-deploy.schema.json",
        "https://schemas.onprem.ai/ai-deploy-profiles/v1.01.0/ai-deploy.schema.json",
    ],
)
def test_a_profile_naming_no_ai_deploy_schema_is_refused_naming_one(
    schema_reference: str,
) -> None:
    document = _marker()
    document["$schema"] = schema_reference
    reason = _refusal(document)
    assert "is not an ai-deploy profile schema" in reason
    assert AI_DEPLOY_SCHEMA_ID in reason


def test_the_versions_are_semantic_and_v1_is_1_0_0() -> None:
    assert AI_DEPLOY_SCHEMA_ID.endswith("/v1.1.0/ai-deploy.schema.json")
    assert AI_DEPLOY_SCHEMA_IDS_BY_VERSION[(1, 0, 0)].endswith("/v1/ai-deploy.schema.json")
    for version, schema_id in AI_DEPLOY_SCHEMA_IDS_BY_VERSION.items():
        schema = bundled_schema(schema_id)
        assert schema is not None and schema["$id"] == schema_id, version
    one = read_schema_version({"$schema": AI_DEPLOY_SCHEMA_IDS_BY_VERSION[(1, 0, 0)]})
    assert one.declared_version == one.validated_version == (1, 0, 0)


def test_the_released_1_0_0_schema_ships_unchanged() -> None:
    """Profiles naming .../v1/ were written against the schema 5.0 to 5.2 shipped; they
    must validate exactly as they did there, so the file never changes."""
    released = json.loads(
        (BACKEND_DIRECTORY / "control_plane/json_schemas/ai-deploy-profiles/v1/ai-deploy.schema.json").read_text()
    )
    assert "engine_memory_booking_bytes_per_device" not in json.dumps(released)
    assert released["properties"]["$schema"]["const"] == AI_DEPLOY_SCHEMA_IDS_BY_VERSION[(1, 0, 0)]


def test_the_released_1_0_0_benchmark_schema_ships_unchanged() -> None:
    """Benchmark files naming .../v1/ were written against the schema 5.2 shipped, which
    takes only a day in measured_on; the file never changes."""
    from control_plane.ai_deploy_schema import BENCHMARK_SCHEMA_IDS_BY_VERSION

    released = json.loads(
        (BACKEND_DIRECTORY / "control_plane/json_schemas/ai-deploy-profiles/v1/benchmark.schema.json").read_text()
    )
    assert released["properties"]["measured_on"]["format"] == "date"
    assert "anyOf" not in released["properties"]["measured_on"]
    assert released["properties"]["$schema"]["const"] == BENCHMARK_SCHEMA_IDS_BY_VERSION[(1, 0, 0)]
    for version, schema_id in BENCHMARK_SCHEMA_IDS_BY_VERSION.items():
        schema = bundled_schema(schema_id)
        assert schema is not None and schema["$id"] == schema_id, version


def test_a_newer_major_version_is_refused_naming_the_update() -> None:
    document = _marker()
    document["$schema"] = "https://schemas.onprem.ai/ai-deploy-profiles/v2.0.0/ai-deploy.schema.json"
    reason = _refusal(document)
    assert "a newer major version than this control plane reads (up to 1.1.0)" in reason
    assert "Update the control plane" in reason


def test_an_older_major_version_is_refused_naming_the_current_one() -> None:
    document = _marker()
    document["$schema"] = "https://schemas.onprem.ai/ai-deploy-profiles/v0.9.0/ai-deploy.schema.json"
    reason = _refusal(document)
    assert "which this control plane no longer reads" in reason
    assert AI_DEPLOY_SCHEMA_ID in reason


def test_a_newer_minor_version_is_read_with_the_newest_shipped_one() -> None:
    """A minor version only adds optional fields: the newest schema of the same major
    version reads the profile, and the fields it does not know are left out."""
    document = _marker()
    document["$schema"] = "https://schemas.onprem.ai/ai-deploy-profiles/v1.4.0/ai-deploy.schema.json"
    document["runtime"]["warmup_requests"] = 8
    readable, version = readable_profile_document(document)
    assert version.declared_version == (1, 4, 0)
    assert version.validated_version == (1, 1, 0)
    assert "warmup_requests" not in readable["runtime"]
    assert document["runtime"]["warmup_requests"] == 8
    parsed = parse_ai_deploy_profile(document)
    assert parsed.runtime.engine == "vllm"


def test_a_field_the_schema_does_not_define_is_left_out_not_refused() -> None:
    document = _marker()
    document["display"]["glow"] = "on"
    document["runtime"]["speed"] = {"setting": 1}
    readable, _version = readable_profile_document(document)
    assert "glow" not in readable["display"] and "speed" not in readable["runtime"]
    assert [field.path for field in unknown_profile_fields(document, AI_DEPLOY_SCHEMA_ID)] == [
        "display.glow",
        "runtime.speed",
    ]
    parse_ai_deploy_profile(document)


def test_a_1_0_0_profile_still_validates_and_its_new_fields_are_unknown_to_it() -> None:
    document = _marker()
    document["$schema"] = AI_DEPLOY_SCHEMA_IDS_BY_VERSION[(1, 0, 0)]
    readable_profile_document(document)
    document["runtime"]["engine_memory_booking_bytes_per_device"] = 76 * (1 << 30)
    assert [field.path for field in unknown_profile_fields(document, document["$schema"])] == [
        "runtime.engine_memory_booking_bytes_per_device"
    ]


def test_a_profile_without_a_schema_is_told_the_line_to_add() -> None:
    document = _marker()
    del document["$schema"]
    assert f"'$schema: {AI_DEPLOY_SCHEMA_ID}'" in _refusal(document)


# --------------------------------------------------------------------------------------
# The decisions the schema carries
# --------------------------------------------------------------------------------------


def test_an_explicit_null_means_not_set_like_a_left_out_field() -> None:
    document = _marker()
    document["display"]["subtitle"] = None
    document["model"].update(homepage=None, creator=None, weights_disk_size_bytes=None)
    document["model"]["capabilities"]["reasoning"] = None
    document["hardware"]["cpu"] = None
    document["model"]["weights"]["model"]["files"] = None
    parsed = parse_ai_deploy_profile(document)
    assert parsed.display.subtitle is None
    assert parsed.model.homepage is None
    assert parsed.hardware.cpu is None
    # A null file list is a left-out one: every file of the repository.
    assert parsed.model.weights["model"].files is None
    # A null with a schema default means the default, like a left-out field.
    assert parsed.model.capabilities.reasoning is False


def test_a_required_field_left_empty_is_still_refused() -> None:
    document = _marker()
    document["display"]["name"] = None
    assert "display.name" in _refusal(document)


@pytest.mark.parametrize(
    ("path", "field"),
    [
        (("model",), "creator"),
        (("display",), "logo"),
        (("api",), "routing_model_id"),
        (("display",), "subtitle"),
    ],
)
def test_an_empty_string_is_refused_as_not_a_value(path: tuple[Any, ...], field: str) -> None:
    document = _marker()
    target: Any = document
    for part in path:
        target = target[part]
    target[field] = ""
    reason = _refusal(document)
    assert field in reason
    assert "must not be empty" in reason or "must" in reason


def test_a_whole_number_written_with_a_decimal_point_is_that_whole_number() -> None:
    document = _marker()
    document["hardware"]["gpu"]["count"] = 2.0
    assert parse_ai_deploy_profile(document).hardware.gpu.count == 2  # type: ignore[union-attr]
    document["hardware"]["gpu"]["count"] = 2.5
    assert "hardware.gpu.count: 2.5 must be a whole number" in _refusal(document)


def test_a_key_written_twice_is_refused_naming_it_and_its_line() -> None:
    text = (
        "model:\n"
        "  weights:\n"
        "    model:\n"
        "      provider: onprem-ai\n"
        "    model:\n"
        "      provider: huggingface\n"
    )
    with pytest.raises(yaml.YAMLError) as raised:
        load_profile_yaml(text)
    message = str(raised.value)
    assert "the key 'model' is written more than once" in message
    assert "line 5" in message


def test_a_release_date_must_be_a_calendar_date() -> None:
    document = _marker()
    document["model"]["released_at"] = "2026-13-45"
    assert "model.released_at: '2026-13-45' must be a calendar date" in _refusal(document)
    document["model"]["released_at"] = "2026-06-16"
    validate_profile_document(document)


@pytest.mark.parametrize("field", ["homepage"])
def test_a_web_address_must_be_an_absolute_url(field: str) -> None:
    document = _marker()
    document["model"][field] = "not a url"
    assert f"model.{field}: 'not a url' must be an absolute URL" in _refusal(document)
    document["model"][field] = "https://huggingface.co/org/model"
    validate_profile_document(document)


def test_the_routing_model_id_is_held_to_what_the_gateway_can_route() -> None:
    document = _marker()
    document["api"]["routing_model_id"] = "bad name!"
    assert "api.routing_model_id: 'bad name!' must start with a letter or digit" in _refusal(
        document
    )


def test_an_api_without_any_api_is_refused_naming_the_three() -> None:
    document = _marker()
    del document["api"]["openai"]
    assert "declares no API: add openai, anthropic or passthrough" in _refusal(document)


def test_an_api_without_a_routing_model_id_is_refused() -> None:
    document = _marker()
    del document["api"]["routing_model_id"]
    assert "needs routing_model_id: the name clients send to reach this model" in _refusal(
        document
    )


@pytest.mark.parametrize("missing", ["container", "port"])
@pytest.mark.parametrize("kind", ["openai", "anthropic", "passthrough"])
def test_an_api_without_its_container_or_port_is_refused_naming_both(
    kind: str, missing: str
) -> None:
    document = _marker()
    api = {"container": "inference", "port": 8080}
    if kind == "passthrough":
        del document["api"]["openai"]
        document["api"]["passthrough"] = [{"path_prefix": "/{routing_model_id}/ocr", **api}]
        entry = document["api"]["passthrough"][0]
        where = "api.passthrough[0]"
    else:
        document["api"][kind] = api
        entry = api
        where = f"api.{kind}"
    validate_profile_document(document)
    del entry[missing]
    reason = _refusal(document)
    assert where in reason
    assert (
        "needs container and port: the compose service and the port inside it that "
        "answer this API"
    ) in reason


def test_a_gateway_upstream_key_is_refused() -> None:
    """container and port are written flat in the API; a gateway_upstream wrapper is
    not part of the format."""
    document = _marker()
    document["api"]["openai"]["gateway_upstream"] = {"container": "inference", "port": 8080}
    assert "gateway_upstream" in _refusal(document)
    document = _marker()
    document["api"]["openai"] = {"gateway_upstream": {"container": "inference", "port": 8080}}
    reason = _refusal(document)
    assert "gateway_upstream" in reason
    assert "needs container and port" in reason


def test_an_api_port_outside_the_port_range_is_refused() -> None:
    document = _marker()
    for port in (0, 65536):
        document["api"]["openai"]["port"] = port
        assert (
            f"api.openai.port: {port} must be a port number between 1 and 65535"
            in _refusal(document)
        )


def test_an_engine_event_names_its_container_and_port() -> None:
    document = _marker()
    document["engine_events"] = [{"kind": "kv-cache-events", "container": "inference", "port": 5557}]
    validate_profile_document(document)
    del document["engine_events"][0]["port"]
    reason = _refusal(document)
    assert "engine_events[0]" in reason
    assert "port" in reason
    document["engine_events"][0]["port"] = 5557
    document["engine_events"][0]["gateway_upstream"] = {"container": "inference", "port": 5557}
    assert "gateway_upstream" in _refusal(document)


def test_a_family_key_is_refused() -> None:
    """The keys openai, anthropic and passthrough name the API; a family key is not
    part of the format."""
    document = _marker()
    document["api"]["openai"]["family"] = "openai"
    assert "family" in _refusal(document)
    document = _marker()
    document["api"]["family"] = "openai"
    assert "family" in _refusal(document)


def test_a_list_of_apis_is_refused() -> None:
    document = _marker()
    document["api"] = [
        {
            "family": "openai",
            "container": "inference",
            "port": 8080,
            "model_name": "test-model",
        }
    ]
    assert "api" in _refusal(document)


def test_a_v1alpha3_profile_is_refused_naming_every_change_to_v1() -> None:
    document = _marker()
    document["$schema"] = "https://schemas.onprem.ai/ai-deploy-profiles/v1alpha3/ai-deploy.schema.json"
    reason = _refusal(document)
    assert "which this control plane no longer reads" in reason
    assert f"Change it to {AI_DEPLOY_SCHEMA_ID}" in reason
    assert "rename 'model_dir_name' to 'repository' in every onprem-ai weights entry" in reason
    assert "move 'maturity' and 'author' into 'display'" in reason
    assert "'files: []' downloads none" in reason


@pytest.mark.parametrize("field", ["maturity", "author"])
def test_maturity_and_author_belong_to_the_display_block(field: str) -> None:
    document = _marker()
    document[field] = document["display"].pop(field)
    reason = _refusal(document)
    assert f"'{field}' was unexpected" in reason or f"'{field}' were unexpected" in reason
    assert f"display: '{field}' is a required property" in reason


def test_onprem_ai_weights_name_their_repository() -> None:
    document = _marker()
    document["model"]["weights"]["model"] = {
        "provider": "onprem-ai",
        "repository": "org--model--model",
    }
    parsed = parse_ai_deploy_profile(document)
    assert parsed.model.weights["model"].repository == "org--model--model"  # type: ignore[union-attr]
    document["model"]["weights"]["model"]["model_dir_name"] = "org--model--model"
    assert "model_dir_name" in _refusal(document)


def test_a_passthrough_path_prefix_takes_the_variable_or_a_literal_path() -> None:
    document = _marker()
    upstream = {"container": "inference", "port": 8080}
    for path_prefix in ("/{routing_model_id}/ocr", "/ocr", "/{routing_model_id}"):
        document["api"]["passthrough"] = [{"path_prefix": path_prefix, **upstream}]
        validate_profile_document(document)
    for path_prefix in ("/${deployed_routing_model_id}", "/{model}/ocr", "/ocr/"):
        document["api"]["passthrough"] = [{"path_prefix": path_prefix, **upstream}]
        assert "must be a path prefix such as '/{routing_model_id}/ocr'" in _refusal(document)


def test_the_runtime_is_the_engine_and_the_compose_file() -> None:
    validate_profile_document(_marker())
    for field, value in (
        ("type", "compose"),
        ("file", "compose.yaml"),
        ("assets", ["container-files/chat_template.jinja"]),
        ("speculative_decoding", "mtp"),
    ):
        document = _marker()
        document["runtime"][field] = value
        refusal = _refusal(document)
        assert "runtime" in refusal and f"'{field}' was unexpected" in refusal
    document = _marker()
    document["runtime"]["compose"] = "compose.context-64k.yaml"
    validate_profile_document(document)
    document["runtime"]["compose"] = "docker-compose.yaml"
    assert "must be named like 'compose.yaml' or 'compose.<name>.yaml'" in _refusal(document)


def test_speculative_decoding_describes_the_model() -> None:
    document = _marker()
    document["model"]["speculative_decoding"] = "mtp"
    validate_profile_document(document)
    document["model"]["speculative_decoding"] = ""
    assert "must not be empty" in _refusal(document)


def test_the_marker_holds_no_benchmark_figures() -> None:
    """Figures live in the profile's benchmarks/ files, one per measurement."""
    document = _marker()
    document["benchmark"] = {"measured_at": "2026-07-07"}
    assert "benchmark" in _refusal(document)


_GIB = 1 << 30


def _measured_gpu_memory(**parts: Any) -> dict[str, Any]:
    """A measured peak of 75 GiB, below the test marker's 80 GiB hardware booking."""
    return {
        "model_weights": 40 * _GIB,
        "drafters": 1 * _GIB,
        "cuda_graphs": 1 * _GIB,
        "runtime_overhead": 3 * _GIB,
        "kv_cache": 30 * _GIB,
        **parts,
    }


def _with_measured_gpu_memory(
    breakdown: dict[str, Any] | None, tokens: int | None
) -> dict[str, Any]:
    document = _marker()
    if breakdown is not None:
        document["runtime"]["measured_gpu_memory_bytes_per_device"] = breakdown
    if tokens is not None:
        document["runtime"]["measured_kv_cache_tokens_per_replica"] = tokens
    return document


def test_a_measured_gpu_memory_breakdown_is_read_part_by_part() -> None:
    parsed = parse_ai_deploy_profile(_with_measured_gpu_memory(_measured_gpu_memory(), 1_080_000))
    measured = parsed.runtime.measured_gpu_memory_bytes_per_device
    assert measured is not None
    assert list(measured.parts()) == [
        "model_weights", "drafters", "cuda_graphs", "runtime_overhead", "kv_cache"
    ]
    assert measured.peak_bytes() == 75 * _GIB
    assert parsed.runtime.measured_kv_cache_tokens_per_replica == 1_080_000


def test_a_profile_without_a_measurement_leaves_the_block_out() -> None:
    parsed = parse_ai_deploy_profile(_marker())
    assert parsed.runtime.measured_gpu_memory_bytes_per_device is None
    assert parsed.runtime.measured_kv_cache_tokens_per_replica is None
    assert parsed.runtime.engine_memory_booking_bytes_per_device is None


def test_unused_memory_is_not_a_part_it_is_the_booking_minus_the_peak() -> None:
    """Headroom is computed from the hardware booking and the peak; a stored copy drifts."""
    refusal = _refusal(_with_measured_gpu_memory(_measured_gpu_memory(unused=5 * _GIB), 1_080_000))
    assert "'unused' was unexpected" in refusal


def test_an_engine_booking_is_read_beside_the_hardware_booking() -> None:
    document = _marker()
    document["runtime"]["engine_memory_booking_bytes_per_device"] = 76 * _GIB
    parsed = parse_ai_deploy_profile(document)
    assert parsed.runtime.engine_memory_booking_bytes_per_device == 76 * _GIB
    assert parsed.hardware.gpu is not None
    assert parsed.hardware.gpu.memory_bytes_per_device == 80 * _GIB


def test_an_engine_booking_is_a_whole_number_of_bytes_above_zero() -> None:
    document = _marker()
    document["runtime"]["engine_memory_booking_bytes_per_device"] = 0
    refusal = _refusal(document)
    assert "runtime.engine_memory_booking_bytes_per_device" in refusal
    assert "must be a whole number of at least 1" in refusal


def test_a_part_the_profile_does_not_have_is_left_out() -> None:
    breakdown = _measured_gpu_memory()
    del breakdown["drafters"]
    validate_profile_document(_with_measured_gpu_memory(breakdown, 1_080_000))


def test_a_measured_part_is_greater_than_zero() -> None:
    """A part the profile does not have is left out; 0 would read as a measured zero."""
    refusal = _refusal(_with_measured_gpu_memory(_measured_gpu_memory(drafters=0), 1_080_000))
    assert "runtime.measured_gpu_memory_bytes_per_device.drafters" in refusal
    assert "must be a whole number of at least 1" in refusal


def test_the_breakdown_takes_only_the_formats_own_parts() -> None:
    """Free labels drift (kv, kv_cache, KV Cache): the parts are a fixed vocabulary."""
    refusal = _refusal(_with_measured_gpu_memory(_measured_gpu_memory(kv=1), 1_080_000))
    assert "'kv' was unexpected" in refusal


def test_an_empty_breakdown_is_refused_saying_to_leave_it_out() -> None:
    refusal = _refusal(_with_measured_gpu_memory({}, None))
    assert "must state at least one part; leave the field out" in refusal


def test_kv_cache_memory_needs_the_tokens_it_holds() -> None:
    refusal = _refusal(_with_measured_gpu_memory(_measured_gpu_memory(), None))
    assert "kv_cache needs measured_kv_cache_tokens_per_replica, the tokens" in refusal


def test_kv_cache_tokens_need_the_memory_they_take() -> None:
    breakdown = _measured_gpu_memory()
    del breakdown["kv_cache"]
    refusal = _refusal(_with_measured_gpu_memory(breakdown, 1_080_000))
    assert "has no kv_cache, which measured_kv_cache_tokens_per_replica needs" in refusal
    refusal = _refusal(_with_measured_gpu_memory(None, 1_080_000))
    assert "measured_kv_cache_tokens_per_replica needs" in refusal


def test_a_breakdown_without_kv_cache_needs_no_tokens() -> None:
    """An image model has weights and activations and no KV cache."""
    validate_profile_document(
        _with_measured_gpu_memory({"model_weights": 12 * _GIB, "runtime_overhead": 8 * _GIB}, None)
    )


def test_a_smoke_test_body_must_be_a_json_object() -> None:
    document = _marker()
    document["api"]["openai"]["smoke_test"] = {
        "request": {"headers": {}, "body": ["not", "an", "object"]},
        "expect": {"status": 200},
    }
    assert "must be a JSON object" in _refusal(document)


def _with_smoke_test_request(request: dict[str, Any]) -> dict[str, Any]:
    document = _marker()
    document["api"]["openai"]["smoke_test"] = {"request": request, "expect": {"status": 200}}
    return document


_AUDIO_PART = {"name": "file", "file": "smoke-test/hello.wav", "content_type": "audio/wav"}


def test_a_smoke_test_request_sends_a_body_or_a_multipart_form() -> None:
    for request in (
        {"headers": {}, "body": {}},
        {"body": {"prompt": "a red fox"}},
        {"multipart": [_AUDIO_PART, {"name": "language", "value": "en"}]},
        {"headers": {"X-Trace": "1"}, "multipart": [{"name": "f", "file": "a.bin"}]},
    ):
        validate_profile_document(_with_smoke_test_request(request))


def test_a_smoke_test_request_without_headers_sends_none() -> None:
    document = _with_smoke_test_request({"multipart": [_AUDIO_PART]})
    filled = with_schema_defaults(document, AI_DEPLOY_SCHEMA_ID)
    assert filled["api"]["openai"]["smoke_test"]["request"]["headers"] == {}
    smoke_test = parse_ai_deploy_profile(document).api.openai.smoke_test  # type: ignore[union-attr]
    assert smoke_test is not None
    assert smoke_test.request.body is None
    assert [part.name for part in smoke_test.request.multipart or []] == ["file"]


@pytest.mark.parametrize(
    "request_fields",
    [{"headers": {}}, {"body": {}, "multipart": [_AUDIO_PART]}],
    ids=["neither", "both"],
)
def test_a_smoke_test_request_needs_exactly_one_of_body_and_multipart(
    request_fields: dict[str, Any],
) -> None:
    reason = _refusal(_with_smoke_test_request(request_fields))
    assert (
        "api.openai.smoke_test.request needs exactly one of body (a JSON object) or "
        "multipart (a list of form parts), never both"
    ) in reason


def test_a_multipart_form_is_a_non_empty_list_of_parts() -> None:
    assert "api.openai.smoke_test.request.multipart: [] must list at least one form part" in (
        _refusal(_with_smoke_test_request({"multipart": []}))
    )
    assert "must be a list of form parts" in _refusal(
        _with_smoke_test_request({"multipart": {"file": "smoke-test/hello.wav"}})
    )


@pytest.mark.parametrize(
    ("part", "expected"),
    [
        ({"value": "en"}, "multipart[0] needs name: the form field name of the part"),
        ({"name": "", "value": "en"}, "multipart[0].name: '' must be a non-empty form field name"),
        ({"name": "language"}, "multipart[0] needs exactly one of value (a text field) or file"),
        (
            {"name": "language", "value": "en", "file": "smoke-test/hello.wav"},
            "multipart[0] needs exactly one of value (a text field) or file",
        ),
        ({"name": "temperature", "value": 0}, "multipart[0].value: 0 must be a string"),
        (
            {"name": "language", "value": "en", "content_type": "text/plain"},
            "multipart[0] sets content_type without file",
        ),
        (
            {"name": "file", "file": "hello.wav", "content_type": "audio"},
            "multipart[0].content_type: 'audio' must be a media type",
        ),
        ({"name": "file", "file": "hello.wav", "color": "red"}, "multipart[0]"),
    ],
    ids=[
        "no-name",
        "empty-name",
        "neither-value-nor-file",
        "value-and-file",
        "value-not-a-string",
        "content-type-on-a-text-field",
        "content-type-not-a-media-type",
        "unknown-key",
    ],
)
def test_a_multipart_part_has_a_name_and_one_of_value_or_file(
    part: dict[str, Any], expected: str
) -> None:
    reason = _refusal(_with_smoke_test_request({"multipart": [part]}))
    assert f"api.openai.smoke_test.request.{expected}" in reason


@pytest.mark.parametrize(
    "path", ["/smoke-test/hello.wav", "../hello.wav", "smoke-test/../x.wav", "a//b.wav",
             "smoke-test/", "./hello.wav", "hello\x01.wav", "smoke\\hello.wav"],
)
def test_a_multipart_file_is_a_plain_path_inside_the_profile(path: str) -> None:
    reason = _refusal(_with_smoke_test_request({"multipart": [{"name": "file", "file": path}]}))
    assert "api.openai.smoke_test.request.multipart[0].file:" in reason
    assert "must be a plain path relative to the profile directory" in reason


@pytest.mark.parametrize("header", ["Content-Type", "content-type", "CONTENT-TYPE"])
def test_a_multipart_request_refuses_a_content_type_header(header: str) -> None:
    reason = _refusal(
        _with_smoke_test_request(
            {"headers": {header: "multipart/form-data"}, "multipart": [_AUDIO_PART]}
        )
    )
    assert (
        f"api.openai.smoke_test.request.headers: {header!r} must not be set with "
        "multipart: the platform sets the Content-Type header itself, with the form's "
        "boundary"
    ) in reason


def test_a_json_body_request_may_still_set_its_content_type_header() -> None:
    validate_profile_document(
        _with_smoke_test_request({"headers": {"Content-Type": "application/json"}, "body": {}})
    )


def test_one_mistake_names_the_branch_the_author_meant_not_every_alternative() -> None:
    """A weights entry is checked against the provider it names only, so a typo in a
    Hugging Face revision reports the revision -- not why it is no OCI artifact."""
    document = _marker()
    document["model"]["weights"]["model"]["revision"] = "main"
    reason = _refusal(document)
    assert "model.weights.model.revision: 'main' must be a full 40-character" in reason
    assert "oci" not in reason
    assert "model_dir_name" not in reason


def test_a_badly_broken_profile_reports_the_first_violations_and_a_count() -> None:
    document = _marker()
    document["model"]["weights"] = {
        f"role{index:02d}": {"provider": "huggingface", "repository": "org/m", "revision": "main"}
        for index in range(MAX_REPORTED_VIOLATIONS + 5)
    }
    reason = _refusal(document)
    assert reason.endswith("; and 5 more")
    assert reason.count("must be a full 40-character") == MAX_REPORTED_VIOLATIONS


def test_alternatives_are_part_of_the_format() -> None:
    document = _marker()
    document["alternatives"] = {"long-context": {"display": {"subtitle": "1M context"}}}
    validate_profile_document(document)
    document["alternatives"] = {"Long Context": {"display": {"subtitle": "1M context"}}}
    assert "must be a lowercase name" in _refusal(document)


@pytest.mark.parametrize(
    ("path", "field", "value"),
    [
        ((), "display_name", "Test Model"),
        ((), "display_name_subtitle", "NVFP4"),
        ((), "short_description", "A profile for tests."),
        ((), "profile_publisher", "onprem-ai"),
        (("model",), "logo", "qwen.svg"),
    ],
)
def test_a_field_from_before_the_display_block_is_refused(
    path: tuple[Any, ...], field: str, value: str
) -> None:
    document = _marker()
    target: Any = document
    for part in path:
        target = target[part]
    target[field] = value
    assert field in _refusal(document)


def test_oci_weights_are_part_of_the_format() -> None:
    document = _marker()
    document["model"]["weights"] = {
        "model": {"provider": "oci", "reference": "registry.example.com/w@sha256:" + "ab" * 32}
    }
    validate_profile_document(document)


# --------------------------------------------------------------------------------------
# Defaults live in the schema
# --------------------------------------------------------------------------------------


def test_left_out_fields_mean_the_schema_defaults() -> None:
    filled = with_schema_defaults(_marker(), AI_DEPLOY_SCHEMA_ID)
    capabilities = filled["model"]["capabilities"]
    assert (capabilities["reasoning"], capabilities["tool_use"], capabilities["embedding"]) == (
        False,
        False,
        False,
    )
    assert filled["model"]["mixture_of_experts"] is False
    # files has no default: a left-out list stays left out and means every file.
    assert "files" not in filled["model"]["weights"]["model"]
    assert parse_ai_deploy_profile(_marker()).model.weights["model"].files is None  # type: ignore[union-attr]


def test_an_empty_files_list_stays_an_empty_selection() -> None:
    document = _marker()
    document["model"]["weights"]["model"]["files"] = []
    parsed = parse_ai_deploy_profile(document)
    assert parsed.model.weights["model"].files == []  # type: ignore[union-attr]


def test_filling_defaults_never_changes_what_was_written() -> None:
    document = _marker()
    document["model"]["capabilities"]["reasoning"] = True
    document["model"]["weights"]["model"]["files"] = ["model.safetensors"]
    original = copy.deepcopy(document)
    filled = with_schema_defaults(document, AI_DEPLOY_SCHEMA_ID)
    assert document == original
    assert filled["model"]["capabilities"]["reasoning"] is True
    assert filled["model"]["weights"]["model"]["files"] == ["model.safetensors"]


def test_a_default_applies_only_on_the_branch_the_document_chose() -> None:
    """A weights entry is filled only from the provider branch it names: no provider
    adds fields to another provider's entry."""
    document = _marker()
    document["model"]["weights"] = {
        "model": {
            "provider": "oci",
            "reference": f"registry.example.invalid/___probe___@sha256:{'a' * 64}",
        },
        "draft": {"provider": "onprem-ai", "repository": "org--model--model"},
    }
    filled = with_schema_defaults(document, AI_DEPLOY_SCHEMA_ID)
    assert filled["model"]["weights"]["model"] == document["model"]["weights"]["model"]
    assert filled["model"]["weights"]["draft"] == document["model"]["weights"]["draft"]


def test_every_model_field_without_a_python_default_has_one_in_the_schema() -> None:
    """A required field of a reading model is either required by the schema or filled
    from a schema default -- never a default written a second time in Python."""
    schema = json.loads(SCHEMA_FILE.read_text(encoding="utf-8"))
    defaults = {
        name
        for definition in _walk(schema)
        if isinstance(definition, dict)
        for name, field in definition.get("properties", {}).items()
        if isinstance(field, dict) and any("default" in member for member in _members(field))
    }
    required = {
        name
        for definition in _walk(schema)
        if isinstance(definition, dict)
        for name in definition.get("required", [])
    }
    for model in _document_models():
        for name, field in model.model_fields.items():
            key = field.alias or name
            if field.is_required():
                assert key in required | defaults, f"{model.__name__}.{name}"
            else:
                assert field.default is None, (
                    f"{model.__name__}.{name} defaults to {field.default!r} in Python; "
                    "a default belongs in the schema"
                )


# --------------------------------------------------------------------------------------
# Drift guards: the files that must follow the schema do
# --------------------------------------------------------------------------------------


def _profile_markers() -> list[Path]:
    return sorted(DEPLOY_PROFILE_FIXTURES.glob("*/*/ai-deploy.yaml"))


def test_there_are_catalog_profiles_to_guard() -> None:
    assert len(_profile_markers()) >= 60


@pytest.mark.parametrize(
    "marker_path",
    _profile_markers(),
    ids=lambda path: f"{path.parent.parent.name}/{path.parent.name}",
)
def test_every_catalog_profile_validates_against_its_schema(
    marker_path: Path,
) -> None:
    """Strictly, as an editor validates it: no unknown field either. A shipped profile
    names the oldest version that has every field it uses, so a control plane released
    before a newer version deploys it in full."""
    document = load_profile_yaml(marker_path.read_bytes())
    validated = validate_profile_document(document)
    assert validated in AI_DEPLOY_SCHEMA_IDS_BY_VERSION.values()
    assert unknown_profile_fields(document, validated) == []


def _walk(node: Any) -> list[Any]:
    found = [node]
    if isinstance(node, dict):
        for value in node.values():
            found.extend(_walk(value))
    elif isinstance(node, list):
        for value in node:
            found.extend(_walk(value))
    return found


def _members(field: dict[str, Any]) -> list[dict[str, Any]]:
    schema = json.loads(SCHEMA_FILE.read_text(encoding="utf-8"))
    members = [field, *[m for m in field.get("anyOf", []) if isinstance(m, dict)]]
    resolved = []
    for member in members:
        while "$ref" in member:
            node: Any = schema
            for part in member["$ref"][2:].split("/"):
                node = node[part]
            member = node
        resolved.append(member)
    return resolved


def _document_models() -> list[type[BaseModel]]:
    seen: list[type[BaseModel]] = []

    def visit(annotation: Any) -> None:
        if isinstance(annotation, type) and issubclass(annotation, BaseModel):
            if annotation in seen:
                return
            seen.append(annotation)
            for field in annotation.model_fields.values():
                visit(field.annotation)
            return
        for argument in getattr(annotation, "__args__", ()) or ():
            visit(argument)
        origin = getattr(annotation, "__origin__", None)
        if origin is not None and origin is not annotation:
            visit(getattr(annotation, "__metadata__", None) and annotation.__origin__)

    visit(AiDeployProfileDocument)
    return seen


def _schema_property_names() -> set[str]:
    schema = json.loads(SCHEMA_FILE.read_text(encoding="utf-8"))
    return {
        name
        for definition in _walk(schema)
        if isinstance(definition, dict)
        for name in definition.get("properties", {})
    }


def test_the_reading_models_know_no_field_the_schema_does_not_define() -> None:
    """A field the code reads but the schema lacks would be one the schema refuses:
    every model field is a property the schema defines."""
    defined = _schema_property_names()
    for model in _document_models():
        for name, field in model.model_fields.items():
            assert (field.alias or name) in defined, f"{model.__name__}.{name}"


def test_the_reading_models_cover_every_document_level_the_schema_defines() -> None:
    assert {model.__name__ for model in _document_models()} >= {
        "AiDeployProfileDocument",
        "AiDeployModel",
        "AiDeployCapabilities",
        "AiDeployHuggingFaceWeights",
        "AiDeployOnpremAiWeights",
        "AiDeployOciWeights",
        "AiDeployGpu",
        "AiDeployRuntime",
        "AiDeployApis",
        "AiDeployModelRoutedApi",
        "AiDeployPassthroughApi",
        "AiDeploySmokeTest",
        "AiDeploySmokeTestMultipartPart",
    }


def test_a_document_the_schema_accepts_never_fails_to_read() -> None:
    """If the models refused a document the schema accepted, the two would disagree:
    that is a defect, and it propagates as itself rather than as the author's error."""
    document = _marker()
    document["model"]["weights"]["draft"] = {
        "provider": "onprem-ai",
        "repository": "org--draft--model",
        "files": ["config.json"],
    }
    document["api"]["anthropic"] = {"container": "inference", "port": 8080}
    document["api"]["passthrough"] = [
        {
            "path_prefix": "/{routing_model_id}/x",
            "upstream_path_prefix": "/api/v2",
            "container": "inference",
            "port": 8080,
            "openapi": "api/custom.yaml",
            "endpoints": ["POST /x"],
        }
    ]
    document["hardware"]["memory"] = {"host_bytes": 1}
    parsed = parse_ai_deploy_profile(document)
    assert list(parsed.model.weights) == ["model", "draft"]


def test_a_refusal_carries_the_schema_wording_through_the_profile_error() -> None:
    document = _marker()
    document["model"]["weights"]["model"]["revision"] = "main"
    with pytest.raises(AiDeployProfileError) as raised:
        parse_ai_deploy_profile(document)
    assert "branch names and tags are not pinned" in str(raised.value)



# --------------------------------------------------------------------------------------
# A MIG slice instead of whole GPUs: hardware.gpu.nvidia.mig_profile
# --------------------------------------------------------------------------------------


def _with_mig_profile(mig_profile: Any, count: int = 1) -> dict[str, Any]:
    marker = _marker()
    marker["hardware"]["gpu"]["count"] = count
    marker["hardware"]["gpu"]["nvidia"] = {"mig_profile": mig_profile}
    return marker


def test_a_profile_may_need_one_mig_slice_instead_of_whole_gpus() -> None:
    document = parse_ai_deploy_profile(_with_mig_profile("1g.24gb"))
    assert document.hardware.gpu is not None
    assert document.hardware.gpu.mig_profile == "1g.24gb"
    assert document.hardware.gpu.count == 1


def test_a_profile_without_the_nvidia_block_needs_whole_gpus() -> None:
    document = parse_ai_deploy_profile(_marker())
    assert document.hardware.gpu is not None
    assert document.hardware.gpu.nvidia is None
    assert document.hardware.gpu.mig_profile is None


def test_a_mig_profile_with_more_than_one_slice_is_refused_saying_why() -> None:
    refusal = _refusal(_with_mig_profile("1g.24gb", count=2))
    assert "must be 1 with nvidia.mig_profile" in refusal
    assert "cannot be split across MIG slices" in refusal


@pytest.mark.parametrize("mig_profile", ["1g24gb", "24gb", "1G.24GB", "", "0g.24gb"])
def test_a_mig_profile_is_named_as_nvidias_driver_names_it(mig_profile: str) -> None:
    refusal = _refusal(_with_mig_profile(mig_profile))
    assert "hardware.gpu.nvidia.mig_profile" in refusal
    assert "must be a MIG profile name as NVIDIA's driver lists it" in refusal


def test_the_nvidia_block_takes_only_what_it_defines() -> None:
    marker = _with_mig_profile("1g.24gb")
    marker["hardware"]["gpu"]["nvidia"]["mig_instances"] = 2
    assert "mig_instances" in _refusal(marker)


def test_a_variant_mig_profile_name_is_accepted() -> None:
    document = parse_ai_deploy_profile(_with_mig_profile("1g.18gb+me"))
    assert document.hardware.gpu is not None and document.hardware.gpu.mig_profile == "1g.18gb+me"
