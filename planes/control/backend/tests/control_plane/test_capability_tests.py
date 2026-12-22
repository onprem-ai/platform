"""The capability tests: each case passes on a sound engine and fails on its defect.

Every test runs the real cases through the real endpoint client against
``FakeEngine`` (``capability_test_engine_fake.py``), which answers the way an engine
does, streamed or whole. A test switches one defect on and names the cases that must
fail, so a case that stops catching its defect fails here.
"""

from __future__ import annotations

import httpx
import pytest

from control_plane.ai_deploy_profiles import AiDeployCapabilities
from pydantic import ValidationError

from control_plane.capability_tests import (
    CAPABILITY_TEST_CASES,
    CAPABILITY_TEST_SUITES,
    CapabilityTestResult,
    EndpointRequestFailed,
    OpenAiEndpoint,
    run_capability_tests,
    suites_of_capabilities,
)
from control_plane.capability_tests.api import RunCapabilityTestsRequest
from control_plane.error_reports.http import _body_as_captured
from tests.control_plane.capability_test_engine_fake import FakeEngine

ENDPOINT = "http://api-gateway.test/v1"


async def _run(
    engine: FakeEngine,
    suites: list[str],
    extra_request_fields: dict[str, object] | None = None,
) -> list[CapabilityTestResult]:
    async with httpx.AsyncClient(transport=engine.transport()) as client:
        endpoint = OpenAiEndpoint(
            client=client,
            openai_base_url=ENDPOINT,
            api_key="___probe___key",
            model="___probe___model",
            extra_request_fields=extra_request_fields or {},
        )
        return await run_capability_tests(endpoint, suites)


def _failed(results: list[CapabilityTestResult]) -> set[tuple[str, bool]]:
    """The failed cases, each with whether it was streamed."""
    return {(result.case, result.streaming) for result in results if result.outcome == "failed"}


def _detail(results: list[CapabilityTestResult], case: str, streaming: bool) -> str:
    for result in results:
        if result.case == case and result.streaming is streaming:
            return result.detail
    raise AssertionError(f"no result for case {case!r}, streaming={streaming}")


# -- the whole set on a sound engine -------------------------------------------


async def test_a_sound_engine_passes_every_case_of_every_suite() -> None:
    results = await _run(FakeEngine(), list(CAPABILITY_TEST_SUITES))

    assert [result for result in results if result.outcome != "passed"] == []


async def test_every_chat_case_runs_streamed_and_not_streamed() -> None:
    results = await _run(FakeEngine(), ["tools", "chat", "vision", "vision-tools"])

    ran = {(result.case, result.streaming) for result in results}
    for case in CAPABILITY_TEST_CASES:
        if case.suite in ("tools", "chat", "vision", "vision-tools"):
            assert (case.name, False) in ran, case.name
            assert (case.name, True) in ran, case.name


async def test_the_set_holds_every_case_the_suites_promise() -> None:
    by_suite: dict[str, set[str]] = {}
    for case in CAPABILITY_TEST_CASES:
        by_suite.setdefault(case.suite, set()).add(case.name)

    assert by_suite == {
        "chat": {"system_message", "developer_message", "plain_chat"},
        "tools": {
            "single_tool",
            "multi_tool_selection",
            "parallel_tool_calls",
            "parallel_calls_of_different_tools",
            "tool_result_roundtrip",
            "no_tool_restraint",
            "tool_call_after_narration",
            "tool_choice_required_one_tool",
            "tool_choice_required_many_tools",
            "tool_choice_named_tool",
            "tool_choice_none",
            "tool_loop_finalizes",
            "tool_loop_required_every_turn",
        },
        "vision": {"color_quadrants", "ocr_hello_42", "landscape_scene", "animal_scene"},
        "vision-tools": {"vision_tool_call", "vision_with_tools_restraint"},
        "integrity": {
            "no_leaked_markup_in_content",
            "generation_terminates",
            "no_degenerate_repetition",
            "no_confusable_substitution",
            "reasoning_effort_levels_distinct",
        },
        "embeddings": {
            "basic_embedding",
            "embedding_dimensions",
            "embedding_consistency",
            "batch_embedding",
        },
    }
    assert set(by_suite) == set(CAPABILITY_TEST_SUITES)


# -- tool_choice ----------------------------------------------------------------


async def test_a_required_call_answered_as_markup_in_content_fails_the_required_cases() -> None:
    engine = FakeEngine()
    engine.required_leaks_markup = True

    results = await _run(engine, ["tools"])

    assert _failed(results) == {
        ("tool_choice_required_one_tool", False),
        ("tool_choice_required_one_tool", True),
        ("tool_choice_required_many_tools", False),
        ("tool_choice_required_many_tools", True),
        ("tool_loop_required_every_turn", False),
        ("tool_loop_required_every_turn", True),
    }
    detail = _detail(results, "tool_choice_required_one_tool", False)
    # The detail names what the answer held: no calls, the finish reason, the markup.
    assert "tool_calls is empty" in detail
    assert "finish_reason='stop'" in detail
    assert "DSML" in detail


async def test_the_required_cases_send_tool_choice_required() -> None:
    engine = FakeEngine()

    await _run(engine, ["tools"])

    required = [request for request in engine.requests if request.get("tool_choice") == "required"]
    assert {len(request["tools"]) for request in required} == {1, 2, 8}


async def test_an_ignored_tool_choice_none_fails_its_case() -> None:
    engine = FakeEngine()
    engine.ignores_tool_choice_none = True

    results = await _run(engine, ["tools"])

    assert _failed(results) == {("tool_choice_none", False), ("tool_choice_none", True)}


async def test_an_ignored_named_tool_choice_fails_its_case() -> None:
    engine = FakeEngine()
    engine.ignores_named_tool_choice = True

    results = await _run(engine, ["tools"])

    assert _failed(results) == {("tool_choice_named_tool", False), ("tool_choice_named_tool", True)}
    assert "get_weather" in _detail(results, "tool_choice_named_tool", False)


# -- the order of streamed tool calls -------------------------------------------


async def test_a_streamed_index_taken_from_the_tools_list_fails_the_streamed_cases_it_shows_in() -> (
    None
):
    engine = FakeEngine()
    engine.streamed_index_is_tool_position = True

    results = await _run(engine, ["tools"])

    # Two calls of one tool arrive as index 0, 0; two different tools as 0, 4; one
    # call of a tool that is not the first of the request arrives with its position
    # there. A call of the request's first tool is index 0 either way, and an answer
    # that is not streamed carries no index, so nothing else fails.
    assert _failed(results) == {
        ("parallel_tool_calls", True),
        ("parallel_calls_of_different_tools", True),
        ("multi_tool_selection", True),
        ("tool_choice_named_tool", True),
        ("tool_loop_finalizes", True),
        ("tool_loop_required_every_turn", True),
    }
    assert "[0, 0]" in _detail(results, "parallel_tool_calls", True)
    assert "[0, 4]" in _detail(results, "parallel_calls_of_different_tools", True)


async def test_the_different_tools_case_offers_tools_between_the_two_it_wants() -> None:
    engine = FakeEngine()

    await _run(engine, ["tools"])

    request = next(r for r in engine.requests if "Tokyo" in str(r["messages"]))
    names = [tool["function"]["name"] for tool in request["tools"]]
    assert names.index("get_time") - names.index("get_weather") > 1


# -- the other tool cases ---------------------------------------------------------


async def test_call_syntax_in_the_text_before_a_call_fails_the_narration_case() -> None:
    engine = FakeEngine()
    engine.narration_leaks_call_syntax = True

    results = await _run(engine, ["tools"])

    assert _failed(results) == {
        ("tool_call_after_narration", False),
        ("tool_call_after_narration", True),
    }


async def test_a_tool_loop_that_never_answers_in_text_fails_the_loop_case() -> None:
    engine = FakeEngine()
    engine.never_finalizes = True

    results = await _run(engine, ["tools"])

    assert _failed(results) == {("tool_loop_finalizes", False), ("tool_loop_finalizes", True)}
    assert "8 turns" in _detail(results, "tool_loop_finalizes", False)


# -- vision -----------------------------------------------------------------------


async def test_an_engine_that_does_not_see_the_image_fails_the_vision_cases() -> None:
    engine = FakeEngine()
    engine.blind = True

    results = await _run(engine, ["vision", "vision-tools"])

    assert {case for case, _streaming in _failed(results)} == {
        "color_quadrants",
        "ocr_hello_42",
        "landscape_scene",
        "animal_scene",
        "vision_tool_call",
    }


async def test_a_vision_case_sends_a_png_as_a_data_url() -> None:
    engine = FakeEngine()

    await _run(engine, ["vision"])

    part = engine.requests[0]["messages"][0]["content"][1]
    assert part["type"] == "image_url"
    assert part["image_url"]["url"].startswith("data:image/png;base64,iVBORw0KGgo")


# -- output integrity -------------------------------------------------------------


async def test_think_tags_in_content_fail_the_markup_case() -> None:
    engine = FakeEngine()
    engine.leaks_think_tags = True

    results = await _run(engine, ["integrity"])

    assert ("no_leaked_markup_in_content", False) in _failed(results)
    assert "think_open" in _detail(results, "no_leaked_markup_in_content", False)


async def test_an_answer_that_runs_to_the_token_limit_fails_the_termination_case() -> None:
    engine = FakeEngine()
    engine.runs_to_the_token_limit = True

    results = await _run(engine, ["integrity"])

    assert ("generation_terminates", False) in _failed(results)


async def test_two_effort_levels_that_render_one_prompt_fail_the_effort_case() -> None:
    engine = FakeEngine()
    engine.effort_levels_collide = True

    results = await _run(engine, ["integrity"])

    assert _failed(results) == {("reasoning_effort_levels_distinct", False)}
    assert "high and max" in _detail(results, "reasoning_effort_levels_distinct", False)


async def test_an_engine_without_reasoning_effort_is_not_applicable_not_failed() -> None:
    engine = FakeEngine()
    engine.refuses_reasoning_effort = True

    results = await _run(engine, ["integrity"])

    effort = [r for r in results if r.case == "reasoning_effort_levels_distinct"]
    assert [r.outcome for r in effort] == ["not-applicable"]
    assert "reasoning_effort is not known" in effort[0].detail


# -- embeddings -------------------------------------------------------------------


async def test_a_batch_answered_with_one_vector_fails_the_batch_case() -> None:
    engine = FakeEngine()
    engine.batch_answers_one_vector = True

    results = await _run(engine, ["embeddings"])

    assert _failed(results) == {("batch_embedding", False)}


# -- the endpoint client ----------------------------------------------------------


async def test_a_refused_request_fails_the_case_with_the_status_and_the_whole_reason() -> None:
    engine = FakeEngine()
    engine.refusal = (503, '{"error": {"message": "no replica of this model is ready"}}')

    results = await _run(engine, ["chat"])

    assert {result.outcome for result in results} == {"failed"}
    assert "HTTP 503" in results[0].detail
    assert "no replica of this model is ready" in results[0].detail


async def test_a_request_that_gets_no_answer_fails_the_case_with_the_transport_error() -> None:
    def refuse(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("connection refused", request=request)

    async with httpx.AsyncClient(transport=httpx.MockTransport(refuse)) as client:
        endpoint = OpenAiEndpoint(
            client=client,
            openai_base_url=ENDPOINT,
            api_key="___probe___key",
            model="___probe___model",
            extra_request_fields={},
        )
        results = await run_capability_tests(endpoint, ["chat"])

    assert {result.outcome for result in results} == {"failed"}
    assert "ConnectError: connection refused" in results[0].detail


async def test_every_request_carries_the_key_the_model_and_the_extra_fields() -> None:
    engine = FakeEngine()

    await _run(engine, ["chat"], {"chat_template_kwargs": {"thinking": False}})

    for request in engine.requests:
        assert request["headers"]["authorization"] == "Bearer ___probe___key"
        assert request["model"] == "___probe___model"
        assert request["chat_template_kwargs"] == {"thinking": False}


async def test_the_key_never_reaches_a_result() -> None:
    engine = FakeEngine()
    engine.refusal = (401, "the key ___probe___key is not accepted")

    results = await _run(engine, ["chat"])

    assert all("___probe___key" not in result.detail for result in results)


async def test_a_long_answer_is_cropped_in_the_detail_and_marked() -> None:
    engine = FakeEngine()
    engine.refusal = (500, "x" * 5000)

    results = await _run(engine, ["chat"])

    assert len(results[0].detail) < 1200
    assert results[0].detail.endswith("(shortened)")


# -- which suites a deployment gets -------------------------------------------------


def _capabilities(**overrides: object) -> AiDeployCapabilities:
    values: dict[str, object] = {
        "input": ["text"],
        "output": ["text"],
        "reasoning": False,
        "tool_use": False,
        "embedding": False,
        "decisions": False,
    }
    values.update(overrides)
    return AiDeployCapabilities.model_validate(values)


@pytest.mark.parametrize(
    ("capabilities", "suites"),
    [
        (_capabilities(), ["chat", "integrity"]),
        (_capabilities(tool_use=True), ["chat", "tools", "integrity"]),
        (_capabilities(input=["text", "image"]), ["chat", "vision", "integrity"]),
        (
            _capabilities(input=["text", "image"], tool_use=True),
            ["chat", "tools", "vision", "vision-tools", "integrity"],
        ),
        (_capabilities(embedding=True, output=["embedding"]), ["embeddings"]),
    ],
)
def test_the_suites_follow_what_the_deploy_profile_declares(
    capabilities: AiDeployCapabilities, suites: list[str]
) -> None:
    assert suites_of_capabilities(capabilities) == suites


# -- an endpoint without a key, and one that names its own model ------------------


async def test_an_endpoint_without_a_key_sends_no_authorization_header() -> None:
    engine = FakeEngine()
    async with httpx.AsyncClient(transport=engine.transport()) as client:
        endpoint = OpenAiEndpoint(
            client=client,
            openai_base_url=ENDPOINT,
            api_key=None,
            model="___probe___model",
            extra_request_fields={},
        )
        results = await run_capability_tests(endpoint, ["chat"])

    assert {result.outcome for result in results} == {"passed"}
    assert all("authorization" not in request["headers"] for request in engine.requests)


async def test_the_first_model_an_endpoint_serves_is_read_from_its_model_list() -> None:
    def models(request: httpx.Request) -> httpx.Response:
        assert request.url.path == "/v1/models"
        return httpx.Response(200, json={"data": [{"id": "served-name"}, {"id": "other"}]})

    async with httpx.AsyncClient(transport=httpx.MockTransport(models)) as client:
        assert await OpenAiEndpoint.first_served_model(client, ENDPOINT, "___probe___key") == (
            "served-name"
        )


async def test_a_model_list_that_is_refused_says_so_with_the_status_and_the_reason() -> None:
    def refuse(request: httpx.Request) -> httpx.Response:
        return httpx.Response(503, text="replica is not routable")

    async with httpx.AsyncClient(transport=httpx.MockTransport(refuse)) as client:
        with pytest.raises(EndpointRequestFailed, match="HTTP 503: replica is not routable"):
            await OpenAiEndpoint.first_served_model(client, ENDPOINT, "___probe___key")


# -- the run request: exactly one target -------------------------------------------


def _request(**fields: object) -> RunCapabilityTestsRequest:
    return RunCapabilityTestsRequest.model_validate(fields)


def test_a_run_names_an_inference_service_a_replica_or_an_endpoint() -> None:
    assert _request(inference_service_id="svc").inference_service_id == "svc"
    assert _request(inference_service_replica_id="rep").inference_service_replica_id == "rep"
    outside = _request(
        endpoint_base_url="https://llm.example.com/v1",
        endpoint_model="some-model",
        endpoint_api_key="___probe___key",
        suites=["tools"],
    )
    assert outside.endpoint_api_key is not None
    assert outside.endpoint_api_key.get_secret_value() == "___probe___key"
    # The key never shows in the request's own text: a log line, a trace's locals.
    assert "___probe___key" not in repr(outside)


@pytest.mark.parametrize(
    ("fields", "reason"),
    [
        ({}, "exactly one"),
        ({"inference_service_id": "svc", "inference_service_replica_id": "rep"}, "exactly one"),
        (
            {"inference_service_id": "svc", "endpoint_base_url": "https://llm.example.com/v1"},
            "exactly one",
        ),
        ({"endpoint_base_url": "https://llm.example.com/v1", "suites": ["chat"]}, "endpoint_model"),
        (
            {"endpoint_base_url": "https://llm.example.com/v1", "endpoint_model": "m"},
            "suites",
        ),
        (
            {"endpoint_base_url": "ftp://llm.example.com/v1", "endpoint_model": "m", "suites": ["chat"]},
            "http",
        ),
        ({"inference_service_id": "svc", "endpoint_api_key": "k"}, "endpoint_base_url"),
        ({"inference_service_id": "svc", "endpoint_model": "m"}, "endpoint_base_url"),
    ],
)
def test_a_run_request_that_does_not_name_one_whole_target_is_refused(
    fields: dict[str, object], reason: str
) -> None:
    with pytest.raises(ValidationError, match=reason):
        _request(**fields)


def test_an_error_report_never_keeps_the_endpoint_key_of_a_run_request() -> None:
    body = (
        '{"endpoint_base_url": "https://llm.example.com/v1", "endpoint_model": "m", '
        '"endpoint_api_key": "sk-short", "suites": ["chat"]}'
    )

    captured = _body_as_captured("/api/v1/inference-services/capability-tests/run", body)

    assert captured is not None
    assert "sk-short" not in captured
    assert "https://llm.example.com/v1" in captured
