"""The coding workloads through the route and into a run (docs/architecture/replica-benchmarks.md).

A coding workload is a text generation workload that reads the coding prompt set, a
cached file set of content kind ``benchmarks``, exactly as an OCR run reads its page set:
the start desires the set on the replica's node, mounts it read-only into a format 7 job
and names it with ``--prompts``. Its level records are text generation level records with
figures of their own, so a coding run writes the text generation benchmark file.

The route harness is the OCR start test's (``_harness``).
"""

import json

import pytest
import yaml

from control_plane.deployment_plans import COMPOSE_PLAN_PATH, deployment_plan_prefix
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.replica_benchmarks.domain import (
    BENCHMARK_FILES_CONTAINER_PATH,
    CODING_PROMPT_SET,
    CODING_WORKLOAD_IDS,
    OCR_PAGE_SET,
    TEXT_GENERATION_FILE_SCHEMA,
    benchmark_file_schema_of,
    benchmark_file_set_of,
    default_workloads,
    fold_output,
    load_generator_command,
)
from control_plane.replica_jobs.plans import (
    JOB_DEPLOYMENT_PLAN_FORMAT_VERSION,
    JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION,
)
from tests.control_plane.test_replica_benchmark_ocr_start import StartHarness, _harness
from tests.control_plane.test_replica_benchmarks import job, target


@pytest.fixture
async def harness(tmp_path, monkeypatch):
    app, engine, built = await _harness(
        tmp_path, monkeypatch, (JOB_DEPLOYMENT_PLAN_FORMAT_VERSION, JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION)
    )
    try:
        yield built
    finally:
        await built.client.aclose()
        app.dependency_overrides.clear()
        delattr(app.state, "document_object_store")
        await engine.dispose()


@pytest.fixture
async def old_node_harness(tmp_path, monkeypatch):
    app, engine, built = await _harness(tmp_path, monkeypatch, (JOB_DEPLOYMENT_PLAN_FORMAT_VERSION,))
    try:
        yield built
    finally:
        await built.client.aclose()
        app.dependency_overrides.clear()
        delattr(app.state, "document_object_store")
        await engine.dispose()


def test_a_coding_run_is_text_generation_and_reads_the_prompt_set() -> None:
    for workload in CODING_WORKLOAD_IDS:
        assert benchmark_file_schema_of([workload]) == TEXT_GENERATION_FILE_SCHEMA
        assert benchmark_file_set_of([workload]) == CODING_PROMPT_SET
    # Text generation workloads of both sorts share one run and one file.
    assert benchmark_file_schema_of(["coding-greedy/1.0.0", "max-decode/1.1.0"]) == TEXT_GENERATION_FILE_SCHEMA
    assert benchmark_file_set_of(["max-decode/1.1.0", "coding-greedy/1.0.0"]) == CODING_PROMPT_SET
    assert benchmark_file_set_of(["max-decode/1.1.0"]) is None
    assert benchmark_file_set_of(["ocr-pages/1.0.0"]) == OCR_PAGE_SET
    assert CODING_PROMPT_SET.cached_file_set_path == "onprem-ai/onprem-ai--coding-prompts--v1"


async def test_a_coding_start_requests_the_prompt_set_and_names_it_with_prompts(harness: StartHarness) -> None:
    response = await harness.start(["coding-greedy/1.0.0", "max-decode/1.1.0"])
    assert response.status_code == 200, response.text
    assert response.json()["benchmark_file_schema"] == TEXT_GENERATION_FILE_SCHEMA

    [row] = await harness.page_set_rows()
    assert (row.provider, row.cache_key, row.repository) == ("onprem-ai", "onprem-ai--coding-prompts--v1", CODING_PROMPT_SET.repository)
    assert row.content_kind == "benchmarks" and row.retention_policy == "RETENTION_POLICY_RETAIN"
    assert harness.announced == [harness.inference_node_id]

    [command] = harness.sent
    start = command.start
    assert list(start.cached_file_set_mounts) == [CODING_PROMPT_SET.cached_file_set_path]
    assert start.deployment_plan.deployment_plan_format_version == JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION
    from control_plane.main import fastapi_app

    store: MemoryDocumentObjectStore = fastapi_app.state.document_object_store
    compose = yaml.safe_load(
        await store.read_object(deployment_plan_prefix(start.deployment_plan.deployment_plan_digest) + COMPOSE_PLAN_PATH)
    )
    [service] = compose["services"].values()
    assert service["volumes"] == [
        {"type": "volume", "source": "benchmark-files", "target": BENCHMARK_FILES_CONTAINER_PATH, "read_only": True}
    ]
    assert compose["volumes"] == {
        "benchmark-files": {"x-ai-deploy": {"cached_file_set_path": CODING_PROMPT_SET.cached_file_set_path}}
    }
    arguments = service["command"]
    assert arguments[arguments.index("--prompts") + 1] == BENCHMARK_FILES_CONTAINER_PATH
    assert "--pages" not in arguments
    assert arguments[arguments.index("--workload") + 1] == "coding-greedy/1.0.0,max-decode/1.1.0"


async def test_the_default_run_measures_the_greedy_coding_workload_with_the_others(harness: StartHarness) -> None:
    # The model card shows one benchmark file: a coding run of its own would hide the others.
    assert default_workloads(embedding_model=False) == [
        "max-prefill/1.0.0", "max-decode/1.1.0", "mixed-load/1.1.0", "coding-greedy/1.0.0",
    ]
    assert (await harness.start(None)).status_code == 200
    [command] = harness.sent
    assert list(command.start.cached_file_set_mounts) == [CODING_PROMPT_SET.cached_file_set_path]
    assert len(await harness.page_set_rows()) == 1


async def test_a_run_that_names_no_coding_workload_reads_no_prompts(harness: StartHarness) -> None:
    assert (await harness.start(["max-decode/1.1.0"])).status_code == 200
    [command] = harness.sent
    assert list(command.start.cached_file_set_mounts) == []
    assert await harness.page_set_rows() == []


async def test_a_node_without_job_mounts_is_refused_the_coding_run_in_operator_words(
    old_node_harness: StartHarness,
) -> None:
    response = await old_node_harness.start(["coding-sampled/1.0.0"])
    assert response.status_code == 409
    detail = response.json()["detail"]
    assert "___probe___-gpu-1" in detail and "coding-sampled/1.0.0" in detail and "prompts" in detail
    assert "Update it under Servers" in detail and "format" not in detail and "plan" not in detail
    assert await old_node_harness.page_set_rows() == [] and old_node_harness.sent == []


def test_a_coding_runs_records_fold_into_text_generation_results() -> None:
    level = {
        "type": "level",
        "concurrency": 1,
        "window_seconds": 12.5,
        "requests": 20,
        "requests_failed": 0,
        "decode_tokens_per_second": 142.3,
        "completion_tokens_mean": 612.0,
        "answers_truncated": 0,
        "prompts_reused": 0,
        "completion_tokens_per_stream_event": 2.41,
        "prompt_tokens_cached": 0,
        "draft_acceptance_rate": 0.47,
        "draft_acceptance_length": 2.41,
        "draft_acceptance_unavailable_reason": None,
    }
    folded = fold_output(
        job(
            [json.dumps(record) for record in [
                {"type": "start", "endpoint": "/v1/chat/completions", "workload": "coding-greedy/1.0.0", "tool_version": "5.7.0"},
                level,
                {"type": "end", "stop_reason": "plateau", "plateau_concurrency": 1},
                {"type": "not-run", "workload": "coding-sampled/1.0.0", "reason": "the model's context of 8192 tokens is below 12288"},
            ]]
        )
    )
    [result] = folded.results
    assert result.workload == "coding-greedy/1.0.0" and result.stop_reason == "plateau"
    assert result.levels.decode_tokens_per_second == [142.3]
    assert result.levels.completion_tokens_mean == [612.0]
    assert folded.ocr_results == [] and folded.embeddings_results == []
    [not_run] = folded.not_run
    assert not_run.workload == "coding-sampled/1.0.0" and "12288" in not_run.reason


def test_the_command_names_the_prompt_set_only_for_a_coding_run() -> None:
    coding = load_generator_command(target(), ["coding-greedy/1.0.0"])
    assert coding[coding.index("--prompts") + 1] == BENCHMARK_FILES_CONTAINER_PATH
    assert "--pages" not in coding
    assert "--prompts" not in load_generator_command(target(), ["max-decode/1.1.0"])
    assert "--prompts" not in load_generator_command(target(), ["ocr-pages/1.0.0"])
