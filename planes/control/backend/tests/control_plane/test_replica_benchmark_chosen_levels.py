"""A replica benchmark at chosen concurrency levels (issue #379).

A start may name ``concurrency_levels`` (and ``requests_per_level``): the load generator
measures exactly those levels, with no plateau rule, for a quick comparison of engine
settings. Such a run is a probe, not a benchmark: it answers its figures in ``results``
and writes no benchmark file, so it never replaces a full benchmark on a model card.
The longer 1.2.0 ladders are known workloads, run only when named.
"""

import json
from typing import Any

import pytest
import yaml

from control_plane.deployment_plans import COMPOSE_PLAN_PATH, deployment_plan_prefix
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.replica_benchmarks.domain import (
    LATER_WORKLOAD_IDS,
    WORKLOAD_IDS,
    benchmark_run_from_job,
    default_workloads,
    load_generator_command,
)
from control_plane.replica_jobs.broker import job_from_protobuf
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.test_replica_benchmark_ocr_start import (  # noqa: F401 (the fixture)
    REPLICA_ID,
    START,
    StartHarness,
    harness,
)
from tests.control_plane.test_replica_benchmarks import (
    IMAGE,
    STARTED_AT,
    FINISHED_AT,
    job,
    level,
    target,
    workload_lines,
)


async def _start(harness: StartHarness, **body: Any) -> Any:  # noqa: F811
    return await harness.client.post(START, json={"inference_service_replica_id": REPLICA_ID, **body})


async def _job_command_of(harness: StartHarness) -> list[str]:  # noqa: F811
    from control_plane.main import fastapi_app

    [sent] = harness.sent
    store: MemoryDocumentObjectStore = fastapi_app.state.document_object_store
    compose = yaml.safe_load(
        await store.read_object(
            deployment_plan_prefix(sent.start.deployment_plan.deployment_plan_digest) + COMPOSE_PLAN_PATH
        )
    )
    [service] = compose["services"].values()
    return list(service["command"])


# --- the load generator's command -------------------------------------------------------


def test_chosen_levels_and_requests_per_level_are_the_load_generators_flags() -> None:
    command = load_generator_command(target(), ["mixed-load/1.1.0"], concurrency_levels=[1, 16, 64, 256], requests_per_level=8)
    assert command[command.index("--concurrency") + 1] == "1,16,64,256"
    assert command[command.index("--requests-per-level") + 1] == "8"
    plain = load_generator_command(target(), ["mixed-load/1.1.0"])
    assert "--concurrency" not in plain and "--requests-per-level" not in plain
    only_levels = load_generator_command(target(), ["mixed-load/1.1.0"], concurrency_levels=[4])
    assert "--requests-per-level" not in only_levels


# --- the start --------------------------------------------------------------------------


async def test_a_start_with_chosen_levels_runs_exactly_them(harness: StartHarness) -> None:  # noqa: F811
    response = await _start(harness, workloads=["mixed-load/1.1.0"], concurrency_levels=[1, 16, 64, 256], requests_per_level=8)
    assert response.status_code == 200, response.text
    command = await _job_command_of(harness)
    assert command[command.index("--concurrency") + 1] == "1,16,64,256"
    assert command[command.index("--requests-per-level") + 1] == "8"


@pytest.mark.parametrize(
    ("body", "saying"),
    [
        ({"concurrency_levels": []}, "concurrency_levels"),
        ({"concurrency_levels": [16, 4]}, "increasing"),
        ({"concurrency_levels": [4, 4]}, "increasing"),
        ({"concurrency_levels": [0, 4]}, "concurrency_levels"),
        ({"concurrency_levels": [1, 4097]}, "concurrency_levels"),
        ({"concurrency_levels": [1, 16], "requests_per_level": 3}, "requests_per_level"),
        ({"requests_per_level": 8}, "concurrency_levels"),
    ],
)
async def test_chosen_levels_that_cannot_run_are_refused_naming_the_field(
    harness: StartHarness,  # noqa: F811
    body: dict[str, Any],
    saying: str,
) -> None:
    response = await _start(harness, **body)
    assert response.status_code == 422, response.text
    assert saying in json.dumps(response.json())
    assert harness.sent == []


async def test_the_longer_ladders_are_known_but_never_run_by_default(harness: StartHarness) -> None:  # noqa: F811
    assert LATER_WORKLOAD_IDS == ("max-decode/1.2.0", "mixed-load/1.2.0")
    assert not set(LATER_WORKLOAD_IDS) & set(default_workloads(embedding_model=False))
    assert default_workloads(embedding_model=False) == list(WORKLOAD_IDS)
    response = await _start(harness, workloads=list(LATER_WORKLOAD_IDS))
    assert response.status_code == 200, response.text
    command = await _job_command_of(harness)
    assert command[command.index("--workload") + 1] == "max-decode/1.2.0,mixed-load/1.2.0"


# --- the run ----------------------------------------------------------------------------


def _chosen_lines() -> list[str]:
    lines = workload_lines(
        "mixed-load/1.1.0",
        [level(1, 120.0), level(16, 900.0), level(64, 2100.0)],
        {"stop_reason": "requested-levels", "plateau_concurrency": None},
    )
    start = json.loads(lines[0])
    start.update({"levels_chosen": True, "ladder": [1, 16, 64], "requests_per_level": 8})
    lines[0] = json.dumps(start)
    return lines


def test_a_run_at_chosen_levels_answers_its_figures_and_no_benchmark_file() -> None:
    view = benchmark_run_from_job(job(_chosen_lines()), target())
    assert view.state == "succeeded"
    [result] = view.results
    assert result.stop_reason == "requested-levels"
    assert result.levels.concurrency == [1, 16, 64]
    assert view.benchmark_file is None and view.benchmark_file_path is None
    reason = view.benchmark_file_unavailable_reason
    assert reason is not None and "concurrency_levels" in reason and "results" in reason


def test_a_run_of_the_workloads_own_ladders_still_writes_its_benchmark_file() -> None:
    lines = workload_lines("mixed-load/1.1.0", [level(1, 120.0), level(2, 230.0)], {"stop_reason": "plateau", "plateau_concurrency": 2})
    view = benchmark_run_from_job(job(lines), target())
    assert view.benchmark_file is not None and view.benchmark_file_unavailable_reason is None


def test_a_load_generator_from_before_chosen_levels_fails_the_run_with_the_next_step() -> None:
    message = pb.InferenceServiceReplicaJob(
        inference_service_replica_job_id="job-1",
        inference_service_replica_id=REPLICA_ID,
        state=pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_FAILED,
        image=IMAGE,
        exit_code=2,
        failure=pb.ErrorDetail(
            code="replica-job-failed",
            message="The job exited with code 2. Its last output: flag provided but not defined: -concurrency",
        ),
        output_lines=[
            pb.InferenceServiceReplicaJobOutputLine(stream="stderr", text="flag provided but not defined: -concurrency"),
            pb.InferenceServiceReplicaJobOutputLine(stream="stderr", text="Usage of onprem-ai-load-generator:"),
        ],
    )
    message.started_at.FromDatetime(STARTED_AT)
    message.finished_at.FromDatetime(FINISHED_AT)
    view = benchmark_run_from_job(job_from_protobuf(message), target())
    assert view.state == "failed"
    failure = view.failure or ""
    assert IMAGE in failure
    assert "concurrency_levels" in failure and "PUT /api/config/replica-benchmark" in failure
    assert "flag provided" not in failure
