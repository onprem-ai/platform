"""The ai-deploy profile format: every way a marker is refused, and the summary it
builds when it is not.

The schema a marker declares is the one definition of a valid profile: every refusal
here is the schema's (with the operator wording it keeps beside each rule), except
the capabilities the format defines and this control plane cannot use yet.
"""

from typing import Any

import pytest
import yaml

from control_plane.ai_deploy_schema import (
    AI_DEPLOY_SCHEMA_ID,
    AiDeploySchemaError,
    validate_profile_document,
)
from control_plane.ai_deploy_profiles import (
    AiDeployOnpremAiWeights,
    AiDeployProfileError,
    compose_file_images,
    deployment_profile_summary,
    dotted_version_is_below,
    dotted_version_numbers,
    local_openapi_paths,
    parse_ai_deploy_profile,
    parse_compose_file,
    passthrough_gateway_path,
    render_path_prefix,
    weights_sources,
    weights_sources_by_role,
)
from control_plane.model_weight_providers import (
    HuggingFaceModelWeightSource,
    model_weight_display,
    model_weights_cache_key_for,
)
from tests.control_plane.catalog_test_support import DEPLOY_PROFILE_FIXTURES

REVISION = "e9b17a517caa151279eeaf05fc973b3a11d9e0f9"
PINNED_IMAGE = f"vllm/vllm-openai:v0.27.1@sha256:{'0a' * 32}"


def marker_document(**overrides: Any) -> dict[str, Any]:
    """A valid marker, with the overrides a test is about to exercise."""
    document: dict[str, Any] = {
        "$schema": AI_DEPLOY_SCHEMA_ID,
        "display": {
            "name": "Test Model",
            "short_description": "A profile for tests.",
            "maturity": "stable",
            "author": "onprem-ai",
        },
        "hardware": {
            "gpu": {
                "product": "nvidia-rtx-pro-6000-blackwell",
                "count": 1,
                "memory_bytes_per_device": 85899345920,
            },
            "cpu": {"architecture": "amd64"},
            "memory": {"host_bytes": 17179869184},
        },
        "runtime": {"engine": "vllm", "compose": "compose.yaml"},
        "api": {
            "routing_model_id": "test-model",
            "openai": {"container": "inference", "port": 8080},
        },
        "model": {
            "creator": "Test Org",
            "released_at": "2026-09-14",
            "parameter_count": 27000000000,
            "license": {"expression": "Apache-2.0", "name": "Apache License 2.0"},
            "format": "safetensors",
            "quantization": "nvfp4",
            "capabilities": {
                "input": ["text", "image"],
                "output": ["text"],
                "max_context_length": 262144,
                "reasoning": True,
                "tool_use": True,
            },
            "weights": {
                "model": {
                    "provider": "huggingface",
                    "repository": "org/Test-Model",
                    "revision": REVISION,
                    "files": ["model.safetensors", "config.json"],
                }
            },
        },
    }
    document.update(overrides)
    return document


def compose_document(image: str = PINNED_IMAGE) -> dict[str, Any]:
    return {
        "services": {
            "inference": {
                "image": image,
                "command": ["vllm", "serve", "/models/model"],
                "volumes": ["model:/models/model:ro"],
                "expose": ["8080"],
                "deploy": {
                    "resources": {
                        "reservations": {
                            "devices": [
                                {"driver": "nvidia", "count": 1, "capabilities": ["gpu"]}
                            ]
                        }
                    }
                },
            }
        },
        "volumes": {"model": {"x-ai-deploy": {"weights": "model"}}},
    }


def test_a_valid_marker_parses() -> None:
    document = parse_ai_deploy_profile(marker_document())
    assert document.display.name == "Test Model"
    assert document.runtime.engine == "vllm"
    assert document.runtime.compose == "compose.yaml"


def _with_display(**fields: Any) -> dict[str, Any]:
    """A valid marker whose display block also carries the given fields."""
    document = marker_document()
    document["display"].update(fields)
    return document


def test_the_summary_carries_the_subtitle_the_author_wrote() -> None:
    document = parse_ai_deploy_profile(_with_display(subtitle="1M context · MTP"))
    summary = deployment_profile_summary("rtx6k/test", document, None)
    assert summary["display"]["name"] == "Test Model"
    assert summary["display"]["subtitle"] == "1M context · MTP"


def test_a_profile_without_a_subtitle_has_none() -> None:
    summary = deployment_profile_summary(
        "rtx6k/test", parse_ai_deploy_profile(marker_document()), None
    )
    assert summary["display"]["subtitle"] is None


@pytest.mark.parametrize("subtitle", ["", "x" * 65])
def test_a_subtitle_that_is_empty_or_longer_than_one_line_is_refused(
    subtitle: str,
) -> None:
    with pytest.raises(AiDeployProfileError, match="subtitle"):
        parse_ai_deploy_profile(_with_display(subtitle=subtitle))


def test_the_summary_carries_the_logo_only_when_its_file_can_be_shown() -> None:
    document = parse_ai_deploy_profile(_with_display(logo="assets/logo.svg"))
    shown = deployment_profile_summary(
        "rtx6k/test", document, None, shown_logo_path="assets/logo.svg"
    )
    assert shown["display"]["logo"] == "assets/logo.svg"
    # A logo whose file cannot be shown is no logo on the card, never a broken image.
    not_shown = deployment_profile_summary("rtx6k/test", document, None)
    assert not_shown["display"]["logo"] is None


@pytest.mark.parametrize("logo", ["/assets/logo.svg", "../other/assets/logo.svg", "", "a\\b.svg"])
def test_a_logo_path_outside_the_profile_or_empty_is_refused(logo: str) -> None:
    with pytest.raises(AiDeployProfileError, match="logo"):
        parse_ai_deploy_profile(_with_display(logo=logo))


def test_alternatives_are_valid_format_but_refused_until_the_control_plane_lists_them() -> None:
    document = marker_document(alternatives={"long-context": {"display": {"subtitle": "1M"}}})
    with pytest.raises(AiDeployProfileError, match="cannot list yet"):
        parse_ai_deploy_profile(document)


def test_a_revision_that_is_not_a_commit_hash_is_refused() -> None:
    document = marker_document()
    document["model"]["weights"]["model"]["revision"] = "main"
    with pytest.raises(AiDeployProfileError, match="40-character"):
        parse_ai_deploy_profile(document)


def test_an_unknown_top_level_field_is_left_out_and_named_to_the_author() -> None:
    """The control plane reads the rest (a newer format version may define the field);
    the author's strict check and the checker's marker.unknown-fields name it."""
    document = marker_document(surprise="boo")
    parse_ai_deploy_profile(document)
    with pytest.raises(AiDeploySchemaError, match="surprise"):
        validate_profile_document(document)


def test_weights_are_keyed_by_the_role_the_compose_file_binds_them_by() -> None:
    document = marker_document()
    document["model"]["weights"] = {
        "model": {"provider": "huggingface", "repository": "org/Main", "revision": REVISION},
        "draft": {"provider": "huggingface", "repository": "org/Draft", "revision": REVISION},
    }
    parsed = parse_ai_deploy_profile(document)
    assert list(parsed.model.weights) == ["model", "draft"]
    assert [
        source.repository for source in weights_sources_by_role(parsed).values()
    ] == ["org/Main", "org/Draft"]


def test_a_weights_role_is_a_lowercase_name() -> None:
    document = marker_document()
    document["model"]["weights"] = {"Main Model": document["model"]["weights"]["model"]}
    with pytest.raises(AiDeployProfileError, match="lowercase role name"):
        parse_ai_deploy_profile(document)


def test_a_hardware_requirement_needs_a_compute_target() -> None:
    document = marker_document(hardware={"memory": {"host_bytes": 1}})
    with pytest.raises(AiDeployProfileError, match="gpu, tpu, npu, or cpu"):
        parse_ai_deploy_profile(document)


def test_memory_cannot_describe_two_pools() -> None:
    document = marker_document(
        hardware={"gpu": marker_document()["hardware"]["gpu"], "memory": {"host_bytes": 1, "unified_bytes": 1}}
    )
    with pytest.raises(AiDeployProfileError, match="two different physical pools"):
        parse_ai_deploy_profile(document)


def test_the_api_needs_one_api_and_a_local_openapi_reference_stays_under_api() -> None:
    document = marker_document(api={"routing_model_id": "test-model"})
    with pytest.raises(AiDeployProfileError, match="declares no API: add openai, anthropic or passthrough"):
        parse_ai_deploy_profile(document)

    with pytest.raises(AiDeployProfileError, match="under the profile's api/ directory"):
        parse_ai_deploy_profile(
            marker_document(
                api={
                    "routing_model_id": "test-model",
                    "openai": {
                        "container": "inference",
                        "port": 8080,
                        "openapi": "../outside/openapi.yaml",
                    },
                }
            )
        )


def test_oci_weights_are_refused_until_they_can_be_acquired() -> None:
    document = marker_document()
    document["model"]["weights"] = {
        "model": {
            "provider": "oci",
            "reference": "registry.example.com/models/test@sha256:" + "ab" * 32,
        }
    }
    parsed = parse_ai_deploy_profile(document)
    with pytest.raises(AiDeployProfileError, match="cannot acquire yet"):
        weights_sources(parsed)


def test_the_runtime_names_the_engine_and_the_compose_file_and_nothing_else() -> None:
    # The fields the runtime no longer has are refused by name, so a profile written
    # for the earlier shape says what to change.
    for field, value in (
        ("type", "compose"),
        ("file", "compose.yaml"),
        ("assets", ["container-files/chat_template.jinja"]),
        ("speculative_decoding", "mtp"),
    ):
        document = marker_document()
        document["runtime"][field] = value
        with pytest.raises(AiDeploySchemaError) as refusal:
            validate_profile_document(document)
        assert field in str(refusal.value)
        assert "runtime" in str(refusal.value)
        assert field not in parse_ai_deploy_profile(document).runtime.model_dump()
    for missing in ("engine", "compose"):
        document = marker_document()
        del document["runtime"][missing]
        with pytest.raises(AiDeployProfileError, match=f"'{missing}' is a required property"):
            parse_ai_deploy_profile(document)


def test_the_model_names_its_speculative_decoding() -> None:
    document = marker_document()
    document["model"]["speculative_decoding"] = "dflash"
    assert parse_ai_deploy_profile(document).model.speculative_decoding == "dflash"


# --------------------------------------------------------------------------------------
# The compose file: paths and images
# --------------------------------------------------------------------------------------


def test_a_compose_path_that_escapes_the_profile_is_refused_at_parse() -> None:
    # The file's own naming rule (compose[.name].ya?ml, no slashes) refuses every
    # traversal before the path is ever resolved.
    document = marker_document(
        runtime={"engine": "vllm", "compose": "../compose.yaml"}
    )
    with pytest.raises(AiDeployProfileError, match="must be named like"):
        parse_ai_deploy_profile(document)
    document = marker_document(
        runtime={"engine": "vllm", "compose": "/etc/compose.yaml"}
    )
    with pytest.raises(AiDeployProfileError, match="must be named like"):
        parse_ai_deploy_profile(document)


def test_a_compose_document_must_be_an_object_with_services() -> None:
    with pytest.raises(AiDeployProfileError, match="YAML object"):
        parse_compose_file(b"- a\n- list\n", "the compose file")
    compose_document = parse_compose_file(b"volumes: {}\n", "the compose file")
    with pytest.raises(AiDeployProfileError, match="no services mapping"):
        compose_file_images(compose_document, "the compose file")


def test_compose_images_are_the_pinned_references_of_every_service() -> None:
    other_digest = "sha256:" + "bc" * 32
    document = compose_document()
    document["services"]["sidecar"] = {"image": f"onpremai/vlm:1@{other_digest}"}
    images, image_errors = compose_file_images(document, "the compose file")
    assert [image.model_image_id for image in images] == [
        "onpremai/vlm:1",
        "vllm/vllm-openai:v0.27.1",
    ]
    assert image_errors == []


def test_a_tag_only_compose_image_is_an_image_without_a_digest() -> None:
    """A tag-only image is usable: each inference node resolves it (#187)."""
    images, image_errors = compose_file_images(
        compose_document(image="onpremai/engine:unpinned"), "the compose file"
    )
    assert image_errors == []
    (image,) = images
    assert image.image_reference == "onpremai/engine:unpinned"
    assert image.expected_digest is None


def test_a_reference_that_is_not_an_image_is_reported_not_hidden() -> None:
    _images, image_errors = compose_file_images(
        compose_document(image="onpremai/Engine:v1"), "the compose file"
    )
    (reason,) = image_errors
    assert "not a usable model image" in reason
    assert "the compose file services.inference.image" in reason


def test_one_image_reference_pinned_to_two_digests_is_a_reason_the_image_cannot_be_used() -> None:
    """Reported beside the images, like any image that cannot be used: the checker's
    ``compose.images-pinned`` finding, and a deploy's refusal."""
    document = compose_document()
    document["services"]["sidecar"] = {"image": f"vllm/vllm-openai:v0.27.1@sha256:{'bc' * 32}"}
    _images, image_errors = compose_file_images(document, "the compose file")
    (reason,) = image_errors
    assert "one image reference has one digest" in reason


# --------------------------------------------------------------------------------------
# The listing summary
# --------------------------------------------------------------------------------------


def test_the_summary_maps_every_field_the_pages_read() -> None:
    document = parse_ai_deploy_profile(marker_document())
    summary = deployment_profile_summary("rtx6k/test-model", document, compose_document())

    # The profile's path is its index row's column, added when the listing answers; the
    # stored summary holds only what the marker and its files say.
    assert "id" not in summary and "deploy_profile_path" not in summary
    # The marker's display block, under the marker's own keys.
    assert summary["display"] == {
        "name": "Test Model",
        "subtitle": None,
        "logo": None,
        "short_description": "A profile for tests.",
        "maturity": "stable",
        "author": document.display.author,
    }
    for retired_key in ("name", "display_name_subtitle", "description", "logo", "maturity"):
        assert retired_key not in summary
    assert summary["tested_on"] == ["nvidia-rtx-pro-6000-blackwell"]
    assert summary["license"] == {
        "expression": "Apache-2.0",
        "name": "Apache License 2.0",
        "url": None,
    }
    assert "source_repo" not in summary and "source_licenses" not in summary
    assert summary["weight_format"] == "nvfp4"
    assert summary["weights_disk_size_gib"] is None
    assert summary["gpu_count"] == 1
    assert summary["routing_model_id"] == "test-model"
    assert summary["gateway_path"] is None
    assert summary["passthrough_smoke_test"] is None
    assert summary["params_b"] == 27
    assert summary["active_params_b"] is None
    assert summary["context_length"] == 262144
    assert summary["multimodal"] is True
    assert summary["reasoning"] is True
    assert summary["tool_use"] is True
    assert summary["moe"] is False
    assert summary["embedding"] is False
    assert summary["mtp"] is False
    # A profile without a benchmark file has no measured throughput: no value, not a zero.
    assert summary["benchmarks"] == []
    assert summary["tps_decode"] is None
    assert summary["tps_prefill"] is None
    assert summary["plateau_concurrency"] is None
    assert summary["tps_decode"] is None
    assert summary["tps_prefill"] is None
    assert summary["release_date"] == "2026-09-14"
    assert summary["runtime"] == "vllm"
    source = HuggingFaceModelWeightSource(
        repository="org/Test-Model", revision=REVISION, files=["model.safetensors", "config.json"]
    )
    assert summary["sources"] == [
        {
            "provider": "huggingface",
            "model_weights_cache_key": model_weights_cache_key_for(source),
            "display": model_weight_display(source).model_dump(mode="json"),
        }
    ]
    assert summary["images"] == [{"model_image_id": "vllm/vllm-openai:v0.27.1"}]
    assert summary["image_errors"] == []


def test_the_summary_reads_mtp_from_the_model_and_params_as_fractions() -> None:
    document = marker_document()
    document["model"]["speculative_decoding"] = "mtp"
    document["model"]["parameter_count"] = 72800000000
    document["model"]["active_parameter_count"] = 12000000000
    summary = deployment_profile_summary(
        "rtx6k/test-model", parse_ai_deploy_profile(document), compose_document()
    )
    assert summary["mtp"] is True
    assert summary["speculative_decoding"] == "mtp"
    assert summary["params_b"] == 72.8
    assert summary["active_params_b"] == 12


def test_the_summary_carries_the_model_architecture_and_the_embeddings_exposure() -> None:
    document = marker_document()
    document["model"]["mixture_of_experts"] = True
    document["model"]["capabilities"]["embedding"] = True
    summary = deployment_profile_summary(
        "rtx6k/test-model", parse_ai_deploy_profile(document), compose_document()
    )
    assert summary["moe"] is True
    assert summary["embedding"] is True
    # And a plain generative profile carries neither.
    plain = deployment_profile_summary(
        "rtx6k/test-model", parse_ai_deploy_profile(marker_document()), compose_document()
    )
    assert plain["moe"] is False
    assert plain["embedding"] is False


def test_the_summary_reads_the_routing_model_id_and_the_first_passthrough_path_prefix() -> None:
    document = marker_document(
        api={
            "routing_model_id": "cohere-transcribe",
            "passthrough": [
                {
                    "path_prefix": "/{routing_model_id}/transcribe",
                    "container": "inference",
                    "port": 8080,
                },
                {
                    "path_prefix": "/{routing_model_id}/align",
                    "container": "inference",
                    "port": 8080,
                },
            ],
        }
    )
    summary = deployment_profile_summary(
        "rtx6k/test-model", parse_ai_deploy_profile(document), compose_document()
    )
    assert summary["routing_model_id"] == "cohere-transcribe"
    # Rendered with the routing model id: the path the API gateway routes.
    assert summary["gateway_path"] == "/cohere-transcribe/transcribe"
    # And a profile without a passthrough API carries none: the OpenAI and Anthropic
    # APIs route by the request's model.
    plain = deployment_profile_summary(
        "rtx6k/test-model", parse_ai_deploy_profile(marker_document()), compose_document()
    )
    assert plain["gateway_path"] is None


def passthrough_marker(**passthrough_overrides: Any) -> dict[str, Any]:
    """A marker whose one API is a passthrough API with one endpoint and a smoke test."""
    passthrough: dict[str, Any] = {
        "path_prefix": "/{routing_model_id}",
        "container": "inference",
        "port": 8080,
        "endpoints": ["POST /ocr"],
        "smoke_test": {
            "request": {
                "headers": {"Content-Type": "application/json"},
                "body": {"file": "___probe___", "fileType": 1},
            },
            "expect": {"status": 200},
        },
    }
    passthrough.update(passthrough_overrides)
    return marker_document(
        api={"routing_model_id": "ocr-probe", "passthrough": [passthrough]}
    )


def summary_of(document: dict[str, Any]) -> dict[str, Any]:
    return deployment_profile_summary(
        "rtx6k/test-model", parse_ai_deploy_profile(document), compose_document()
    )


def test_the_summary_gives_the_passthrough_smoke_test_request() -> None:
    summary = summary_of(passthrough_marker())

    assert summary["gateway_path"] == "/ocr-probe"
    # The path is the full API gateway path: the rendered path_prefix, then the
    # declared endpoint. A client sends it after the API gateway's base URL.
    assert summary["passthrough_smoke_test"] == {
        "method": "POST",
        "path": "/ocr-probe/ocr",
        "headers": {"Content-Type": "application/json"},
        "body": {"file": "___probe___", "fileType": 1},
        "multipart": None,
        "expected_status": 200,
    }


def _multipart_marker() -> dict[str, Any]:
    return passthrough_marker(
        endpoints=["POST /v1/audio/transcriptions"],
        smoke_test={
            "request": {
                "multipart": [
                    {"name": "file", "file": "smoke-test/hello.wav", "content_type": "audio/wav"},
                    {"name": "language", "value": "en"},
                    {"name": "extra", "file": "smoke-test/data.bin"},
                ]
            },
            "expect": {"status": 200},
        },
    )


def test_the_summary_gives_a_multipart_smoke_test_part_by_part_without_the_bytes() -> None:
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(_multipart_marker()),
        compose_document(),
        profile_file_sizes={"smoke-test/hello.wav": 79084, "smoke-test/data.bin": 3},
    )
    assert summary["passthrough_smoke_test"] == {
        "method": "POST",
        "path": "/ocr-probe/v1/audio/transcriptions",
        "headers": {},
        "body": None,
        "multipart": [
            {
                "name": "file",
                "value": None,
                "file": "smoke-test/hello.wav",
                "filename": "hello.wav",
                "content_type": "audio/wav",
                "size_bytes": 79084,
            },
            {
                "name": "language",
                "value": "en",
                "file": None,
                "filename": None,
                "content_type": None,
                "size_bytes": None,
            },
            {
                "name": "extra",
                "value": None,
                "file": "smoke-test/data.bin",
                "filename": "data.bin",
                # Left out, a file part is sent as application/octet-stream.
                "content_type": "application/octet-stream",
                "size_bytes": 3,
            },
        ],
        "expected_status": 200,
    }


def test_the_summary_gives_no_size_for_a_multipart_file_the_profile_does_not_hold() -> None:
    """A missing file is the checker's finding (``marker.smoke-test-files``); the
    summary has no size to give for it, and lists the profile anyway."""
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(_multipart_marker()),
        compose_document(),
        profile_file_sizes={"smoke-test/hello.wav": 79084},
    )
    parts = {
        part["file"]: part["size_bytes"]
        for part in summary["passthrough_smoke_test"]["multipart"]
        if part["file"] is not None
    }
    assert parts["smoke-test/data.bin"] is None


def test_the_summary_has_no_passthrough_smoke_test_without_a_passthrough_api() -> None:
    assert summary_of(marker_document())["passthrough_smoke_test"] is None


def test_the_summary_has_no_passthrough_smoke_test_when_two_endpoints_are_declared() -> None:
    # The smoke test names no endpoint: with two, the request could not say which.
    document = passthrough_marker(endpoints=["POST /ocr", "POST /layout-parsing"])
    assert summary_of(document)["passthrough_smoke_test"] is None


def test_the_summary_gives_every_declared_passthrough_endpoint_with_its_gateway_path() -> None:
    """The playground sends its requests to these paths, also when two endpoints leave
    the smoke test without a request."""
    document = passthrough_marker(
        endpoints=["POST /v1/images/generations", "POST /v1/images/edits"]
    )
    summary = summary_of(document)
    assert summary["passthrough_endpoints"] == [
        {"method": "POST", "path": "/ocr-probe/v1/images/generations"},
        {"method": "POST", "path": "/ocr-probe/v1/images/edits"},
    ]
    assert summary["passthrough_smoke_test"] is None


def test_the_summary_has_no_passthrough_endpoints_without_a_passthrough_api() -> None:
    assert summary_of(marker_document())["passthrough_endpoints"] == []


def test_the_summary_says_whether_the_model_makes_images() -> None:
    """A model on a general engine (SGLang here) that declares image output is an image
    model: the engine's name alone does not say it."""
    document = marker_document()
    document["runtime"]["engine"] = "sglang-diffusion"
    document["model"]["capabilities"]["output"] = ["image"]
    assert summary_of(document)["image_output"] is True
    assert summary_of(marker_document())["image_output"] is False


def test_the_summary_says_what_the_model_takes_in_and_puts_out() -> None:
    document = marker_document()
    document["model"]["capabilities"] |= {"input": ["text", "video"], "output": ["text"]}
    summary = summary_of(document)
    assert (summary["input_modalities"], summary["output_modalities"]) == (["text", "video"], ["text"])
    assert "vision" in summary["capabilities"]

    # An endpoint says it too, for a profile that does not declare the modality.
    makes_images = passthrough_marker(endpoints=["POST /v1/images/generations"])
    makes_images["model"]["capabilities"]["output"] = ["text"]
    assert summary_of(makes_images)["output_modalities"] == ["text", "image"]
    transcribes = passthrough_marker(endpoints=["POST /v1/audio/transcriptions"])
    transcribes["model"]["capabilities"]["input"] = ["text"]
    assert summary_of(transcribes)["input_modalities"] == ["text", "audio"]


def test_the_summary_has_no_passthrough_smoke_test_without_a_smoke_test() -> None:
    document = passthrough_marker()
    del document["api"]["passthrough"][0]["smoke_test"]
    summary = summary_of(document)
    assert summary["passthrough_smoke_test"] is None
    # The API is still routed: only the smoke test request is missing.
    assert summary["gateway_path"] == "/ocr-probe"


def test_the_passthrough_smoke_test_path_joins_a_nested_path_prefix_and_the_endpoint() -> None:
    document = passthrough_marker(
        path_prefix="/{routing_model_id}/ocr", endpoints=["POST /parse"]
    )
    smoke_test = summary_of(document)["passthrough_smoke_test"]
    assert smoke_test is not None
    assert smoke_test["path"] == "/ocr-probe/ocr/parse"


def test_the_shipped_pp_ocrv6_profile_gives_its_full_smoke_test_path() -> None:
    profile = DEPLOY_PROFILE_FIXTURES / "rtx6k" / "pp-ocrv6"
    document = yaml.safe_load((profile / "ai-deploy.yaml").read_text(encoding="utf-8"))
    compose = yaml.safe_load((profile / "compose.yaml").read_text(encoding="utf-8"))
    summary = deployment_profile_summary(
        "rtx6k/pp-ocrv6", parse_ai_deploy_profile(document), compose
    )
    smoke_test = summary["passthrough_smoke_test"]
    assert smoke_test is not None
    assert (smoke_test["method"], smoke_test["path"]) == ("POST", "/pp-ocrv6/ocr")


def test_the_shipped_cohere_transcribe_profile_uploads_its_sample_in_its_smoke_test() -> None:
    profile = (
        DEPLOY_PROFILE_FIXTURES / "rtx6k" / "cohere-transcribe-03-2026"
    )
    document = yaml.safe_load((profile / "ai-deploy.yaml").read_text(encoding="utf-8"))
    compose = yaml.safe_load((profile / "compose.yaml").read_text(encoding="utf-8"))
    sizes = {
        path.relative_to(profile).as_posix(): path.stat().st_size
        for path in profile.rglob("*")
        if path.is_file()
    }
    summary = deployment_profile_summary(
        "rtx6k/cohere-transcribe-03-2026",
        parse_ai_deploy_profile(document),
        compose,
        profile_file_sizes=sizes,
    )
    smoke_test = summary["passthrough_smoke_test"]
    assert smoke_test is not None
    assert (smoke_test["method"], smoke_test["path"]) == (
        "POST",
        "/cohere-transcribe/v1/audio/transcriptions",
    )
    assert smoke_test["body"] is None
    file_part, language_part = smoke_test["multipart"]
    assert (file_part["name"], file_part["filename"], file_part["content_type"]) == (
        "file",
        "hello.wav",
        "audio/wav",
    )
    assert file_part["size_bytes"] == (profile / "smoke-test" / "hello.wav").stat().st_size
    assert file_part["size_bytes"] < 1 << 20
    assert (language_part["name"], language_part["value"]) == ("language", "en")


def test_the_passthrough_gateway_path_joins_the_edges_without_a_double_slash() -> None:
    # A path_prefix "/" adds nothing in front of the endpoint.
    assert passthrough_gateway_path("/", "ocr-probe", "/parse") == "/parse"
    # An endpoint "/" is the path_prefix itself.
    assert passthrough_gateway_path("/{routing_model_id}", "ocr-probe", "/") == "/ocr-probe"
    # Both "/": the API gateway's root.
    assert passthrough_gateway_path("/", "ocr-probe", "/") == "/"
    assert (
        passthrough_gateway_path("/{routing_model_id}/ocr", "ocr-probe", "/parse")
        == "/ocr-probe/ocr/parse"
    )


def test_a_passthrough_path_prefix_without_a_leading_slash_is_refused() -> None:
    document = marker_document(
        api={
            "routing_model_id": "cohere-transcribe",
            "passthrough": [
                {
                    "path_prefix": "cohere-transcribe",
                    "container": "inference",
                    "port": 8080,
                }
            ],
        }
    )
    with pytest.raises(AiDeployProfileError, match="must be a path prefix"):
        parse_ai_deploy_profile(document)


def test_local_openapi_paths_stay_under_the_api_directory() -> None:
    document = marker_document(
        api={
            "routing_model_id": "test-model",
            "openai": {"container": "inference", "port": 8080},
            "passthrough": [
                {
                    "path_prefix": "/{routing_model_id}/custom",
                    "container": "inference",
                    "port": 8080,
                    "openapi": "api/custom.yaml",
                    "endpoints": ["POST /x"],
                }
            ],
        }
    )
    assert local_openapi_paths(parse_ai_deploy_profile(document)) == ["api/custom.yaml"]


def test_the_apis_come_in_the_fixed_order_with_their_kind() -> None:
    document = marker_document(
        api={
            "routing_model_id": "test-model",
            "passthrough": [
                {"path_prefix": "/{routing_model_id}/a", "container": "inference", "port": 8080},
                {"path_prefix": "/{routing_model_id}/b", "container": "inference", "port": 8080},
            ],
            "anthropic": {"container": "inference", "port": 8080},
            "openai": {"container": "inference", "port": 8080},
        }
    )
    entries = parse_ai_deploy_profile(document).api.entries()
    assert [(entry.kind, entry.location) for entry in entries] == [
        ("openai", "api.openai"),
        ("anthropic", "api.anthropic"),
        ("passthrough", "api.passthrough[0]"),
        ("passthrough", "api.passthrough[1]"),
    ]


def test_a_passthrough_path_prefix_renders_with_the_routing_model_id() -> None:
    assert render_path_prefix("/{routing_model_id}/ocr", "pp-ocr-prod") == "/pp-ocr-prod/ocr"
    # A literal path_prefix is allowed and stays as it is.
    assert render_path_prefix("/ocr", "pp-ocr-prod") == "/ocr"


def _onprem_ai_marker() -> dict:
    """A minimal valid marker with one onprem-ai weight."""
    return {
        "$schema": AI_DEPLOY_SCHEMA_ID,
        "display": {
            "name": "Test Model",
            "short_description": "A profile for tests.",
            "maturity": "stable",
            "author": "onprem-ai",
        },
        "hardware": {
            "gpu": {
                "product": "nvidia-rtx-pro-6000-blackwell",
                "count": 1,
                "memory_bytes_per_device": 8589934592,
            }
        },
        "runtime": {"engine": "vllm", "compose": "compose.yaml"},
        "api": {
            "routing_model_id": "qwen3.8-27b",
            "openai": {
                "container": "inference",
                "port": 8080,
                "openapi": "api/openai.yaml",
                "endpoints": ["POST /v1/chat/completions"],
            },
        },
        "model": {
            "format": "safetensors",
            "quantization": "fp8",
            "capabilities": {"input": ["text"], "output": ["text"], "max_context_length": 131072},
            "weights": {
                "main": {
                    "provider": "onprem-ai",
                    "repository": "unsloth--Qwen3.8-27B-NVFP4--model",
                }
            },
        },
    }


def test_an_onprem_ai_weight_parses_without_an_upstream_block() -> None:
    document = parse_ai_deploy_profile(_onprem_ai_marker())
    weight = document.model.weights["main"]
    assert isinstance(weight, AiDeployOnpremAiWeights)
    assert weight.repository == "unsloth--Qwen3.8-27B-NVFP4--model"
    assert not hasattr(weight, "upstream")


def test_an_upstream_block_is_refused_on_onprem_ai_weights() -> None:
    marker = _onprem_ai_marker()
    marker["model"]["weights"]["main"]["upstream"] = {
        "repository": "unsloth/Qwen3.8-27B-NVFP4",
        "revision": REVISION,
    }
    with pytest.raises(AiDeploySchemaError) as raised:
        validate_profile_document(marker)
    assert "'upstream' was unexpected" in str(raised.value)
    parsed = parse_ai_deploy_profile(marker)
    assert not hasattr(parsed.model.weights["main"], "upstream")


def test_the_summary_license_is_the_model_license() -> None:
    marker = _onprem_ai_marker()
    marker["model"]["license"] = {
        "expression": "Apache-2.0",
        "name": "Apache License 2.0",
        "url": "https://example.com/LICENSE",
    }
    summary = deployment_profile_summary("rtx6k/test", parse_ai_deploy_profile(marker), None)
    assert summary["license"] == {
        "expression": "Apache-2.0",
        "name": "Apache License 2.0",
        "url": "https://example.com/LICENSE",
    }


def test_the_summary_license_is_none_when_the_profile_states_none() -> None:
    summary = deployment_profile_summary(
        "rtx6k/test", parse_ai_deploy_profile(_onprem_ai_marker()), None
    )
    assert summary["license"] is None


def test_a_gpu_less_profile_carries_no_fabricated_gpu_count() -> None:
    """A CPU-only profile's summary says zero GPUs, not a made-up one.

    The parser once answered 1 for every profile that declared no GPU at
    all, contradicting its own docstring and handing the Models page a GPU
    badge for a model that has none.
    """
    document = marker_document(
        hardware={
            "cpu": {"architecture": "amd64"},
            "memory": {"host_bytes": 17179869184},
        }
    )
    parsed = parse_ai_deploy_profile(document)
    summary = deployment_profile_summary("profile-1", parsed, None)
    assert summary["gpu_count"] == 0


def test_a_field_level_validation_failure_is_the_profile_error_not_a_raw_exception() -> None:
    """A malformed profile raises AiDeployProfileError naming the field and the rule."""
    document = marker_document()
    document["hardware"]["gpu"]["count"] = "two"
    with pytest.raises(
        AiDeployProfileError, match=r"hardware\.gpu\.count: 'two' must be a whole number"
    ):
        parse_ai_deploy_profile(document)


def _gpu_with(**attributes: Any) -> dict[str, Any]:
    document = marker_document()
    document["hardware"]["gpu"].update(attributes)
    return document


def test_the_gpu_attributes_parse_as_written() -> None:
    document = parse_ai_deploy_profile(
        _gpu_with(min_driver_version="580.65.06", min_cuda_version="13.0")
    )
    gpu = document.hardware.gpu
    assert gpu is not None
    assert (gpu.min_driver_version, gpu.min_cuda_version) == ("580.65.06", "13.0")


def test_a_gpu_without_attributes_asks_for_none() -> None:
    gpu = parse_ai_deploy_profile(marker_document()).hardware.gpu
    assert gpu is not None
    assert (gpu.min_driver_version, gpu.min_cuda_version) == (None, None)


def test_a_profile_cannot_state_its_gpus_compute_capability() -> None:
    """A compute capability is the GPU product's fact, in the hardware catalog: the
    profile names the product and never repeats it (nor asks for "this or higher", which
    a compute capability, an architecture name, does not support)."""
    with pytest.raises(AiDeploySchemaError, match="compute_capability"):
        validate_profile_document(_gpu_with(compute_capability="12.0"))
    parsed = parse_ai_deploy_profile(_gpu_with(compute_capability="12.0"))
    assert parsed.hardware.gpu is not None
    assert "compute_capability" not in parsed.hardware.gpu.model_dump()


@pytest.mark.parametrize(
    ("field", "value", "reason"),
    [
        ("min_driver_version", "580.65.06-beta", "dot-separated numbers"),
        ("min_driver_version", "", "must not be empty|dot-separated numbers"),
        ("min_cuda_version", "v13", "dot-separated numbers"),
        ("min_cuda_version", "13.", "dot-separated numbers"),
    ],
)
def test_a_malformed_gpu_attribute_is_refused_with_its_shape(
    field: str, value: str, reason: str
) -> None:
    with pytest.raises(AiDeployProfileError, match=reason) as refusal:
        parse_ai_deploy_profile(_gpu_with(**{field: value}))
    assert field in str(refusal.value)


def test_an_unquoted_gpu_attribute_is_refused_with_the_quoting_fix() -> None:
    """YAML reads an unquoted 12.10 as the number 12.1; a version only survives quoted."""
    with pytest.raises(AiDeployProfileError, match="quoted string"):
        parse_ai_deploy_profile(_gpu_with(min_cuda_version=13.0))


@pytest.mark.parametrize(
    ("version", "minimum", "below"),
    [
        ("9.0", "12.0", True),
        ("12.0", "9.0", False),
        ("12.0", "12.0", False),
        ("12.1", "12.0", False),
        ("10.0", "12.0", True),
        ("595.71.05", "580.1", False),
        ("580.1", "580.65.06", True),
        ("580.65.06", "580.65.06", False),
        ("13.2", "13.0", False),
        ("12.9", "13.0", True),
        ("13", "13.0", False),
        ("13.0", "13.0.1", True),
    ],
)
def test_versions_compare_number_by_number(version: str, minimum: str, below: bool) -> None:
    version_numbers = dotted_version_numbers(version)
    minimum_numbers = dotted_version_numbers(minimum)
    assert version_numbers is not None and minimum_numbers is not None
    assert dotted_version_is_below(version_numbers, minimum_numbers) is below


def test_a_version_of_anything_but_numbers_is_not_a_version() -> None:
    assert dotted_version_numbers("595.71.05") == (595, 71, 5)
    assert dotted_version_numbers("sm-120") is None
    assert dotted_version_numbers("") is None


def test_a_version_the_schema_accepts_is_one_the_deploy_can_compare() -> None:
    """The deploy compares GPU minimums number by number; every value the schema lets
    through as a dotted version must read as numbers."""
    for version in ("13", "13.0", "580.65.06", "0.0.1"):
        parse_ai_deploy_profile(_gpu_with(min_cuda_version=version))
        assert dotted_version_numbers(version) is not None


# --------------------------------------------------------------------------------------
# Capabilities: what the Models page filters by, from what the profile declares
# --------------------------------------------------------------------------------------


def _capabilities(**fields: Any) -> dict[str, Any]:
    capabilities: dict[str, Any] = {"input": ["text"], "output": ["text"]}
    capabilities.update(fields)
    return capabilities


def _with(capabilities: dict[str, Any], *, openai_endpoints: list[str] | None = None) -> dict[str, Any]:
    document = marker_document()
    document["model"]["capabilities"] = capabilities
    if openai_endpoints is not None:
        document["api"]["openai"]["endpoints"] = openai_endpoints
    return document


@pytest.mark.parametrize(
    ("document", "capabilities"),
    [
        (_with(_capabilities()), []),
        (_with(_capabilities(tool_use=True, input=["text", "image"])), ["tools", "vision"]),
        (_with(_capabilities(input=["text", "video"])), ["vision"]),
        (_with(_capabilities(input=["text", "audio"])), ["audio"]),
        (_with(_capabilities(output=["audio"])), ["audio-gen"]),
        (_with(_capabilities(input=["text", "image"], output=["video", "audio"])), ["vision", "audio-gen", "video-gen"]),
        (_with(_capabilities(input=["text", "image"], output=["image"])), ["vision", "image-gen"]),
        (_with(_capabilities(input=["image"], ocr=True)), ["vision", "ocr"]),
        (
            _with(_capabilities(embedding=True), openai_endpoints=["POST /v1/embeddings"]),
            ["embeddings"],
        ),
        (
            _with(_capabilities(embedding=True), openai_endpoints=["POST /v1/rerank"]),
            ["reranking"],
        ),
        (
            _with(_capabilities(decisions=True), openai_endpoints=["POST /v1/decisions"]),
            ["decisions"],
        ),
        (
            _with(_capabilities(), openai_endpoints=["POST /v1/audio/transcriptions"]),
            ["audio", "transcription"],
        ),
        (
            _with(_capabilities(), openai_endpoints=["POST /v1/images/generations"]),
            ["image-gen"],
        ),
    ],
)
def test_the_capabilities_come_from_what_the_profile_declares(
    document: dict[str, Any], capabilities: list[str]
) -> None:
    assert summary_of(document)["capabilities"] == capabilities


def test_the_name_and_the_description_name_no_capability() -> None:
    """Words in the free text never move a model into a filter: an author rewriting a
    description for readers cannot change where the Models page lists it."""
    document = _with(_capabilities())
    document["display"]["name"] = "Whisper OCR Rerank Audio Transcribe"
    document["display"]["short_description"] = "OCR, reranking, audio and transcription."
    document["runtime"]["engine"] = "paddleocr"
    assert summary_of(document)["capabilities"] == []


def test_a_profile_of_format_1_1_0_reads_without_ocr() -> None:
    document = _with(_capabilities(input=["image"]))
    document["$schema"] = "https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/ai-deploy.schema.json"
    assert summary_of(document)["capabilities"] == ["vision"]
