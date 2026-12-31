"""The replica benchmark: the generic replica job, the load generator's output read into
results, and the benchmark file.

The node keeps a job's output lines; the control plane reads the load generator's JSON
lines from them. A finished run becomes a deploy profile benchmark file that validates
against its schema, and that the catalog listing reads back for the model card.
"""

import json
import uuid
from pathlib import Path
from datetime import UTC, datetime

import pytest
import yaml
from google.protobuf.timestamp_pb2 import Timestamp

from control_plane.ai_deploy_profiles import deployment_profile_summary, parse_ai_deploy_profile
from control_plane.ai_deploy_schema import (
    BENCHMARK_SCHEMA_ID,
    EMBEDDING_BENCHMARK_SCHEMA_ID,
    validate_embedding_benchmark_document,
)
from control_plane.deploy_profile_benchmarks import (
    EMBEDDING_LEVEL_SERIES,
    LEVEL_SERIES,
    benchmark_file_name,
    listed_benchmark_rates,
    peak_rates,
    read_benchmark_file,
    read_benchmark_files,
    read_embedding_benchmark_files,
)
from control_plane.inference_node_requests import (
    InferenceNodeDidNotAccept,
    InferenceNodeDidNotAnswer,
    UnsupportedInferenceNodeAnswer,
)
from control_plane.replica_benchmarks import api as benchmark_api
from control_plane.replica_benchmarks.domain import (
    EMBEDDING_WORKLOAD_IDS,
    WORKLOAD_IDS,
    BenchmarkTarget,
    benchmark_run_from_job,
    compose_sha256,
    default_workloads,
    load_generator_command,
    EMBEDDINGS_FILE_SCHEMA,
    TEXT_GENERATION_FILE_SCHEMA,
    benchmark_file_schema_of,
)
from control_plane.replica_jobs import ReplicaJobBroker, ReplicaJobRefused, ReplicaJobView
from control_plane.replica_jobs.broker import job_from_protobuf
from control_plane.replica_jobs.plans import (
    JOB_DEPLOYMENT_PLAN_FORMAT_VERSION,
    ReplicaJobService,
    render_replica_job_plan,
)
from control_plane.tree_digest import tree_digest
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.test_ai_deploy_profiles import compose_document, marker_document

REPLICA_ID = "___probe___-replica-1"
NODE_ID = uuid.UUID("1982ee03-8862-44a8-9f1d-09c52a945de6")
STARTED_AT = datetime(2026, 11, 8, 10, 0, tzinfo=UTC)
FINISHED_AT = datetime(2026, 11, 8, 10, 40, tzinfo=UTC)
IMAGE = "platform.registry.onprem.ai/platform/control-plane/load-generator@sha256:" + "0" * 64
COMPOSE = b"services:\n  inference:\n    image: vllm/vllm-openai:v0.27.1\n"


def _timestamp(moment: datetime) -> Timestamp:
    timestamp = Timestamp()
    timestamp.FromDatetime(moment)
    return timestamp


def target(**fields: object) -> BenchmarkTarget:
    values: dict[str, object] = {
        "inference_service_replica_id": REPLICA_ID,
        "inference_service_id": "___probe___-service-1",
        "inference_node_id": NODE_ID,
        "inference_node_display_name": "___probe___-gpu-1",
        "routing_model_id": "___probe___-model",
        "container_name": "inference",
        "port": 8080,
        "routable": False,
        "gpu_product": "nvidia-rtx-pro-6000-blackwell",
        "gpu_count": 1,
        "max_context_length": 32768,
        "engine_image": "vllm/vllm-openai:v0.27.1",
        "compose_sha256": compose_sha256(COMPOSE),
    }
    values.update(fields)
    return BenchmarkTarget.model_validate(values)


def level(concurrency: int, decode: float, failed: int = 0) -> dict[str, object]:
    record: dict[str, object] = {"type": "level", "concurrency": concurrency, "requests": max(20, 2 * concurrency),
                                 "requests_failed": failed, "first_failure": "HTTP 500: engine crashed" if failed else None}
    for name in LEVEL_SERIES:
        record.setdefault(name, None if failed else 1.0)
    if not failed:
        record["decode_tokens_per_second"] = decode
        record["prefill_tokens_per_second"] = 2000.0 + concurrency
        record["inter_token_latency_seconds_p50"] = 0.008
    return record


def workload_lines(workload: str, levels: list[dict[str, object]], end: dict[str, object] | None) -> list[str]:
    lines = [json.dumps({"type": "start", "workload": workload, "tool_version": "v2.0.0", "model": "m"})]
    lines.append(json.dumps({"type": "calibration", "tokens_per_word": 3.8}))
    lines += [json.dumps(entry) for entry in levels]
    if end is not None:
        lines.append(json.dumps({"type": "end", **end}))
    return lines


def job(lines: list[str], state: int = pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_SUCCEEDED) -> ReplicaJobView:
    message = pb.InferenceServiceReplicaJob(
        inference_service_replica_job_id="job-1",
        inference_service_replica_id=REPLICA_ID,
        state=state,
        started_at=_timestamp(STARTED_AT),
        image=IMAGE,
        output_lines=[pb.InferenceServiceReplicaJobOutputLine(stream="stdout", text=text) for text in lines]
        + [pb.InferenceServiceReplicaJobOutputLine(stream="stderr", text="concurrency 1: progress")],
    )
    if state != pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING:
        message.finished_at.CopyFrom(_timestamp(FINISHED_AT))
        message.exit_code = 0
    return job_from_protobuf(message)


def finished_lines() -> list[str]:
    return (
        workload_lines("max-prefill/1.0.0", [level(1, 100.0), level(2, 120.0)], {"stop_reason": "plateau", "plateau_concurrency": 1})
        + workload_lines("max-decode/1.1.0", [level(1, 125.0), level(2, 240.0)], {"stop_reason": "max-concurrency", "plateau_concurrency": None})
        + workload_lines("mixed-load/1.1.0", [level(1, 120.0), level(2, 230.0)], {"stop_reason": "plateau", "plateau_concurrency": 2})
    )


# --- the load generator's command -------------------------------------------------------


def test_the_load_generator_runs_the_workloads_against_the_replica_container() -> None:
    command = " ".join(load_generator_command(target(), list(WORKLOAD_IDS)))
    assert "--base-url http://inference:8080/v1" in command
    # Exactly the flags onprem-ai-load-generator defines (planes/inference/load-generator).
    assert command.split()[::2] == ["--base-url", "--workload", "--max-context-tokens"]
    assert "--workload max-prefill/1.0.0,max-decode/1.1.0,mixed-load/1.1.0" in command
    assert "--max-context-tokens 32768" in command
    assert "--max-context-tokens" not in " ".join(load_generator_command(target(max_context_length=None), ["mixed-load/1.0.0"]))


# --- the job plan -----------------------------------------------------------------------

IMAGE_TAGGED = "platform.registry.onprem.ai/platform/control-plane/load-generator:v5.3.0@sha256:" + "0" * 64


def test_the_job_plan_is_one_service_on_the_replicas_network() -> None:
    service = ReplicaJobService(
        name="load-generator",
        image=IMAGE_TAGGED,
        command=tuple(load_generator_command(target(), ["mixed-load/1.0.0"])),
        environment={"B": "2", "A": "1"},
    )
    plan = render_replica_job_plan(REPLICA_ID, service)
    compose = yaml.safe_load(plan.files["compose.yaml"])
    assert list(plan.files) == ["compose.yaml"]
    assert compose == {
        "services": {
            "load-generator": {
                "image": IMAGE_TAGGED,
                "command": list(service.command),
                "environment": {"A": "1", "B": "2"},
                "networks": {"replica": {}},
            }
        },
        "networks": {"replica": {"external": True, "name": f"onprem-ai-replica-{REPLICA_ID}"}},
    }
    reference = plan.reference()
    assert reference.deployment_plan_format_version == JOB_DEPLOYMENT_PLAN_FORMAT_VERSION
    assert reference.deployment_plan_digest == tree_digest(plan.files)
    assert [file.relative_path for file in reference.files] == ["compose.yaml"]
    # The same job next to the same replica is the same plan; another replica is another.
    assert render_replica_job_plan(REPLICA_ID, service).deployment_plan_digest == plan.deployment_plan_digest
    assert render_replica_job_plan("___probe___-replica-2", service).deployment_plan_digest != plan.deployment_plan_digest


# --- the run and its benchmark file -----------------------------------------------------


def test_a_finished_run_becomes_the_agreed_benchmark_file() -> None:
    view = benchmark_run_from_job(job(finished_lines()), target())
    assert view.state == "succeeded"
    assert view.load_generator_version == "v2.0.0"
    assert [result.workload for result in view.results] == list(WORKLOAD_IDS)
    # Named after the UTC minute the run started, not the day it finished.
    assert view.benchmark_file_path == "benchmarks/2026-11-08-1000Z-llmperfbench.yaml"
    assert view.benchmark_file is not None
    document = yaml.safe_load(view.benchmark_file)
    assert list(document) == ["$schema", "measured_on", "subject", "run", "results"]
    # The UTC second the run started, the same moment the file name carries.
    assert document["measured_on"] == "2026-11-08T10:00:00Z"
    assert document["subject"] == {
        "hardware": {"gpu": {"product": "nvidia-rtx-pro-6000-blackwell", "count": 1}},
        "engine": {"image": "vllm/vllm-openai:v0.27.1"},
        "compose_sha256": compose_sha256(COMPOSE),
    }
    assert document["run"] == {"load_generator": {"image": IMAGE, "version": "v2.0.0"}}
    mixed = document["results"][2]
    assert mixed["workload"] == "mixed-load/1.1.0" and mixed["plateau_concurrency"] == 2
    assert mixed["levels"]["concurrency"] == [1, 2]
    assert mixed["levels"]["decode_tokens_per_second"] == [120.0, 230.0]
    assert "plateau_concurrency" not in document["results"][1]
    # The file reads back through the schema and the reading model.
    benchmark = read_benchmark_file(view.benchmark_file_path, view.benchmark_file.encode())
    mixed_load = benchmark.result("mixed-load")
    assert mixed_load is not None and mixed_load.levels.at("decode_tokens_per_second", 2) == 230.0


def test_a_running_run_answers_its_levels_and_no_file_yet() -> None:
    lines = workload_lines("max-decode/1.0.0", [level(1, 125.0)], None)
    view = benchmark_run_from_job(job(lines, pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING), target())
    assert view.state == "running" and view.finished_at is None
    assert view.results[0].stop_reason is None and view.results[0].levels.concurrency == [1]
    assert view.benchmark_file is None and view.benchmark_file_unavailable_reason is None


def test_a_failed_request_fails_the_run_with_its_reason_and_keeps_the_other_levels() -> None:
    lines = workload_lines(
        "mixed-load/1.0.0", [level(1, 120.0), level(2, 0.0, failed=1)], {"stop_reason": "request-failed", "plateau_concurrency": None}
    )
    view = benchmark_run_from_job(job(lines), target())
    assert view.state == "failed"
    assert view.failure is not None
    assert "concurrency 2" in view.failure and "HTTP 500: engine crashed" in view.failure
    document = yaml.safe_load(view.benchmark_file or "")
    assert document["results"][0]["levels"]["concurrency"] == [1]


def test_a_load_generator_error_fails_the_run_with_its_message() -> None:
    lines = [json.dumps({"type": "error", "message": "could not reach http://inference:8080/v1/models"})]
    view = benchmark_run_from_job(job(lines, pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_FAILED), target())
    assert view.state == "failed"
    assert "could not reach http://inference:8080/v1/models" in (view.failure or "")


def test_gpus_of_mixed_or_unknown_products_give_no_file_and_say_why() -> None:
    view = benchmark_run_from_job(job(finished_lines()), target(gpu_product=None))
    assert view.benchmark_file is None
    assert "not all one product" in (view.benchmark_file_unavailable_reason or "")
    assert view.results[0].levels.decode_tokens_per_second == [100.0, 120.0]


# --- the card ---------------------------------------------------------------------------


def test_the_card_shows_the_newest_benchmark_on_the_qualified_gpus() -> None:
    view = benchmark_run_from_job(job(finished_lines()), target())
    newest = view.benchmark_file or ""
    older = newest.replace("measured_on: '2026-11-08T10:00:00Z'", "measured_on: '2026-10-01T09:00:00Z'")
    assert older != newest
    elsewhere = newest.replace("nvidia-rtx-pro-6000-blackwell", "nvidia-h200")
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={
            benchmark_file_name(STARTED_AT): newest.encode(),
            benchmark_file_name(datetime(2026, 10, 1, 9, 0, tzinfo=UTC)): older.encode(),
            "benchmarks/2026-11-08-1100Z-llmperfbench-h200.yaml": elsewhere.encode(),
            "benchmarks/broken.yaml": b"measured_on: yesterday\n",
        },
    )
    # The profile is qualified on nvidia-rtx-pro-6000-blackwell.
    assert summary["shown_benchmark_path"] == "benchmarks/2026-11-08-1000Z-llmperfbench.yaml"
    assert summary["tps_decode"] == pytest.approx(1 / 0.008)
    assert summary["tps_prefill"] == 2001.0
    assert summary["plateau_concurrency"] == 2
    assert len(summary["benchmarks"]) == 3


def test_the_card_takes_the_fastest_single_request_of_any_workload() -> None:
    # mixed-load decodes one request fastest, max-prefill reads one prompt fastest:
    # each of the card's two figures comes from the workload that measured it highest.
    fast_mixed = {**level(1, 120.0), "inter_token_latency_seconds_p50": 0.002}
    fast_prefill = {**level(1, 100.0), "prefill_tokens_per_second": 9000.0}
    lines = (
        workload_lines("max-prefill/1.0.0", [fast_prefill, level(2, 120.0)], {"stop_reason": "plateau", "plateau_concurrency": 1})
        + workload_lines("max-decode/1.0.0", [level(1, 125.0), level(2, 240.0)], {"stop_reason": "max-concurrency", "plateau_concurrency": None})
        + workload_lines("mixed-load/1.0.0", [fast_mixed, level(2, 230.0)], {"stop_reason": "plateau", "plateau_concurrency": 2})
    )
    view = benchmark_run_from_job(job(lines), target())
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={benchmark_file_name(STARTED_AT): (view.benchmark_file or "").encode()},
    )
    assert summary["tps_decode"] == pytest.approx(1 / 0.002)
    assert summary["tps_prefill"] == 9000.0
    # The overview page's peaks are the same ones, from the same function.
    peaks = summary["benchmarks"][0]["peak_rates"]
    assert peaks["single_user_decode"] == {"tokens_per_second": pytest.approx(500.0), "concurrency": 1, "workload": "mixed-load/1.0.0"}
    assert peaks["single_user_prefill"] == {"tokens_per_second": 9000.0, "concurrency": 1, "workload": "max-prefill/1.0.0"}
    assert peaks["concurrent_decode"] == {"tokens_per_second": 240.0, "concurrency": 2, "workload": "max-decode/1.0.0"}
    assert peaks["concurrent_prefill"] == {"tokens_per_second": 9000.0, "concurrency": 1, "workload": "max-prefill/1.0.0"}


def test_the_listing_recomputes_the_rates_of_a_summary_stored_before_them() -> None:
    # A summary an older release stored carries its benchmarks without peak_rates and
    # card figures from an older rule; the listing answers them from the one function.
    fast_mixed = {**level(1, 120.0), "inter_token_latency_seconds_p50": 0.002}
    lines = (
        workload_lines("max-decode/1.0.0", [level(1, 125.0), level(2, 240.0)], {"stop_reason": "max-concurrency", "plateau_concurrency": None})
        + workload_lines("mixed-load/1.0.0", [fast_mixed, level(2, 230.0)], {"stop_reason": "plateau", "plateau_concurrency": 2})
    )
    view = benchmark_run_from_job(job(lines), target())
    path = benchmark_file_name(STARTED_AT)
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={path: (view.benchmark_file or "").encode()},
    )
    stored = [{key: value for key, value in benchmark.items() if key != "peak_rates"} for benchmark in summary["benchmarks"]]
    rates = listed_benchmark_rates(stored, path)
    assert rates["tps_decode"] == pytest.approx(500.0)
    assert rates["tps_prefill"] == summary["tps_prefill"]
    assert rates["benchmarks"][0]["peak_rates"] == summary["benchmarks"][0]["peak_rates"]
    # No shown benchmark: no card figures, never a zero.
    assert listed_benchmark_rates(stored, None)["tps_decode"] is None


def test_a_benchmark_without_a_figure_has_no_peak_for_it() -> None:
    view = benchmark_run_from_job(job(finished_lines()), target())
    benchmark = read_benchmark_files({benchmark_file_name(STARTED_AT): (view.benchmark_file or "").encode()})[0][0][1]
    without_prefill = benchmark.model_copy(
        update={"results": [result.model_copy(update={"levels": result.levels.model_copy(update={"prefill_tokens_per_second": None})}) for result in benchmark.results]}
    )
    peaks = peak_rates(without_prefill)
    assert peaks.single_user_prefill is None
    assert peaks.concurrent_prefill is None
    assert peaks.single_user_decode is not None


def test_two_runs_of_one_day_get_names_in_the_order_they_ran() -> None:
    """The name carries the run's UTC start minute, marked Z, so a later run of the same
    day sorts after an earlier one, and the card picks it."""
    from datetime import timedelta, timezone

    earlier = benchmark_file_name(datetime(2026, 11, 10, 1, 30, 59, tzinfo=UTC))
    # A start time in another zone is named in UTC: 05:28 at UTC+1 is 04:28Z.
    later = benchmark_file_name(datetime(2026, 11, 10, 5, 28, tzinfo=timezone(timedelta(hours=1))))
    assert earlier == "benchmarks/2026-11-10-0130Z-llmperfbench.yaml"
    assert later == "benchmarks/2026-11-10-0428Z-llmperfbench.yaml"
    view = benchmark_run_from_job(job(finished_lines()), target())
    run = view.benchmark_file or ""
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={later: run.encode(), earlier: run.encode()},
    )
    assert summary["shown_benchmark_path"] == later


def test_a_benchmark_file_with_only_a_day_still_reads_and_sorts_before_that_days_runs() -> None:
    """A file written before the run's time was recorded holds only its day; it still
    reads, and a run of the same day with its time is the newer one."""
    view = benchmark_run_from_job(job(finished_lines()), target())
    timed = view.benchmark_file or ""
    day_only = timed.replace("measured_on: '2026-11-08T10:00:00Z'", "measured_on: '2026-11-08'")
    assert day_only != timed
    assert read_benchmark_file("benchmarks/2026-11-08-llmperfbench.yaml", day_only.encode()).measured_on == "2026-11-08"
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={
            "benchmarks/2026-11-08-llmperfbench.yaml": day_only.encode(),
            benchmark_file_name(STARTED_AT): timed.encode(),
        },
    )
    assert summary["shown_benchmark_path"] == benchmark_file_name(STARTED_AT)
    assert [entry["measured_on"] for entry in summary["benchmarks"]] == ["2026-11-08T10:00:00Z", "2026-11-08"]


def test_a_benchmark_file_of_1_0_0_reads_with_its_day_and_refuses_a_time() -> None:
    """A file naming .../v1/benchmark.schema.json was written against 1.0.0, which
    control planes before 1.1.0 read: its measured_on is a day, and stays one."""
    from control_plane.ai_deploy_schema import AiDeploySchemaError, BENCHMARK_SCHEMA_IDS_BY_VERSION

    view = benchmark_run_from_job(job(finished_lines()), target())
    document = yaml.safe_load(view.benchmark_file or "")
    assert document["$schema"] == BENCHMARK_SCHEMA_IDS_BY_VERSION[(1, 1, 0)]
    document["$schema"] = BENCHMARK_SCHEMA_IDS_BY_VERSION[(1, 0, 0)]
    document["measured_on"] = "2026-11-08"
    released = read_benchmark_file("benchmarks/2026-11-08-llmperfbench.yaml", yaml.safe_dump(document).encode())
    assert released.measured_on == "2026-11-08"
    document["measured_on"] = "2026-11-08T10:00:00Z"
    with pytest.raises(AiDeploySchemaError) as refused:
        read_benchmark_file("benchmarks/x.yaml", yaml.safe_dump(document).encode())
    assert "calendar date" in str(refused.value)


def test_a_benchmark_file_naming_another_schema_is_refused_naming_the_versions_read() -> None:
    from control_plane.ai_deploy_schema import AiDeploySchemaError, BENCHMARK_SCHEMA_ID

    view = benchmark_run_from_job(job(finished_lines()), target())
    document = yaml.safe_load(view.benchmark_file or "")
    document["$schema"] = "https://schemas.onprem.ai/ai-deploy-profiles/v2.0.0/benchmark.schema.json"
    with pytest.raises(AiDeploySchemaError) as refused:
        read_benchmark_file("benchmarks/x.yaml", yaml.safe_dump(document).encode())
    reason = str(refused.value)
    assert BENCHMARK_SCHEMA_ID in reason and "1.0.0" in reason and "1.1.0" in reason and "v2.0.0" in reason


@pytest.mark.parametrize(
    "measured_on",
    ["yesterday", "2026-11-08T10:00:00", "2026-11-08T10:00:00+01:00", "2026-11-08 10:00:00Z", "2026-13-08T10:00:00Z"],
)
def test_a_measured_on_that_is_neither_a_day_nor_a_utc_time_is_refused_with_both_forms(measured_on: str) -> None:
    from control_plane.ai_deploy_schema import AiDeploySchemaError

    view = benchmark_run_from_job(job(finished_lines()), target())
    document = yaml.safe_load(view.benchmark_file or "")
    document["measured_on"] = measured_on
    with pytest.raises(AiDeploySchemaError) as refused:
        read_benchmark_file("benchmarks/x.yaml", yaml.safe_dump(document, sort_keys=False).encode())
    assert "YYYY-MM-DDTHH:MM:SSZ" in str(refused.value) and "YYYY-MM-DD," in str(refused.value)


async def test_a_benchmark_file_that_does_not_read_or_has_short_series_is_the_checkers_warning() -> None:
    from control_plane.deploy_profile_checks.registry import check_profile

    view = benchmark_run_from_job(job(finished_lines()), target())
    short = yaml.safe_load(view.benchmark_file or "")
    short["results"][0]["levels"]["decode_tokens_per_second"] = [100.0]
    marker = yaml.safe_dump(marker_document(), sort_keys=False).encode()
    compose = yaml.safe_dump(compose_document(), sort_keys=False).encode()
    report = await check_profile(
        {
            "ai-deploy.yaml": marker,
            "compose.yaml": compose,
            "benchmarks/broken.yaml": b"measured_on: yesterday\n",
            benchmark_file_name(STARTED_AT): yaml.safe_dump(short, sort_keys=False).encode(),
        },
        deploy_profile_path="rtx6k/test-model",
    )
    findings = {problem.rule_id: problem for problem in report.problems if problem.rule_id.startswith("benchmark.")}
    assert findings["benchmark.file-schema"].severity == "warning"
    assert findings["benchmark.file-schema"].file == "benchmarks/broken.yaml"
    assert findings["benchmark.series-length"].severity == "warning"
    assert "decode_tokens_per_second has 1 values for 2 levels" in findings["benchmark.series-length"].message


def test_benchmark_files_outside_the_benchmarks_directory_are_not_read() -> None:
    benchmarks, problems = read_benchmark_files({"journal/benchmarks.yaml": b"x: 1\n", "benchmarks/notes.md": b"# notes\n"})
    assert benchmarks == [] and problems == []


# --- embeddings runs and their benchmark file --------------------------------------------


def embedding_level(concurrency: int, inputs_per_second: float, failed: int = 0) -> dict[str, object]:
    record: dict[str, object] = {
        "type": "level", "concurrency": concurrency, "requests": max(20, 2 * concurrency), "requests_failed": failed,
        "first_failure": "POST http://inference:8080/v1/embeddings answered HTTP 500: engine out of memory" if failed else None,
    }
    for name in EMBEDDING_LEVEL_SERIES:
        record.setdefault(name, None if failed else 0.01)
    if not failed:
        record["window_seconds"] = 4.0
        record["inputs_per_second"] = inputs_per_second
        record["input_tokens_per_second"] = inputs_per_second * 32
    return record


def embedding_workload_lines(workload: str, levels: list[dict[str, object]], end: dict[str, object] | None) -> list[str]:
    lines = [json.dumps({"type": "start", "endpoint": "/v1/embeddings", "workload": workload, "tool_version": "v2.0.0", "model": "m"})]
    lines.append(json.dumps({"type": "calibration", "words_per_input": 29, "input_tokens": 32}))
    lines += [json.dumps(entry) for entry in levels]
    if end is not None:
        lines.append(json.dumps({"type": "end", **end}))
    return lines


def embedding_finished_lines() -> list[str]:
    return embedding_workload_lines(
        "embed-text-query/1.0.0",
        [embedding_level(1, 88.0), embedding_level(2, 170.0)],
        {"stop_reason": "plateau", "plateau_concurrency": 2, "vector_dimensions": 1024},
    ) + [
        json.dumps({
            "type": "not-run", "workload": "embed-text-indexing/1.0.0",
            "reason": "its inputs of 512 tokens are longer than the model's context of 256 tokens",
        })
    ]


def test_an_embedding_model_is_benchmarked_with_the_embeddings_workloads_by_default() -> None:
    assert default_workloads(embedding_model=True) == list(EMBEDDING_WORKLOAD_IDS)
    assert default_workloads(embedding_model=False) == [*WORKLOAD_IDS, "coding-greedy/1.0.0"]
    assert benchmark_file_schema_of(["embed-text-query/1.0.0"]) == EMBEDDINGS_FILE_SCHEMA
    assert benchmark_file_schema_of(["mixed-load/1.0.0"]) == TEXT_GENERATION_FILE_SCHEMA
    # One run measures one kind: it writes one benchmark file of that kind.
    assert benchmark_file_schema_of(["embed-text-query/1.0.0", "mixed-load/1.0.0"]) is None
    command = " ".join(load_generator_command(target(), list(EMBEDDING_WORKLOAD_IDS)))
    assert "--workload embed-text-query/1.0.0,embed-text-indexing/1.1.0" in command
    # The earlier indexing version stays measurable by name, as an embeddings workload.
    assert benchmark_file_schema_of(["embed-text-indexing/1.0.0"]) == EMBEDDINGS_FILE_SCHEMA
    assert benchmark_file_schema_of(["embed-text-indexing/1.0.0", "mixed-load/1.1.0"]) is None


def test_a_finished_embeddings_run_becomes_the_agreed_embeddings_benchmark_file() -> None:
    view = benchmark_run_from_job(job(embedding_finished_lines()), target(embedding_model=True))
    assert view.state == "succeeded" and view.benchmark_file_schema == EMBEDDINGS_FILE_SCHEMA
    assert [result.workload for result in view.results] == ["embed-text-query/1.0.0"]
    assert view.not_run[0].workload == "embed-text-indexing/1.0.0"
    assert view.benchmark_file_path == "benchmarks/2026-11-08-1000Z-embedperfbench.yaml"
    document = yaml.safe_load(view.benchmark_file or "")
    assert list(document) == ["$schema", "measured_on", "subject", "run", "results", "not_run"]
    assert document["$schema"] == EMBEDDING_BENCHMARK_SCHEMA_ID
    assert document["measured_on"] == "2026-11-08T10:00:00Z"
    query = document["results"][0]
    assert list(query) == ["workload", "vector_dimensions", "stop_reason", "plateau_concurrency", "levels"]
    assert query["vector_dimensions"] == 1024 and query["plateau_concurrency"] == 2
    assert list(query["levels"]) == ["concurrency", *EMBEDDING_LEVEL_SERIES]
    assert query["levels"]["inputs_per_second"] == [88.0, 170.0]
    assert document["not_run"] == [{
        "workload": "embed-text-indexing/1.0.0",
        "reason": "its inputs of 512 tokens are longer than the model's context of 256 tokens",
    }]
    # The file reads back through its schema and its reading model, and not as a text
    # generation benchmark: its $schema decides its kind.
    files = {view.benchmark_file_path: (view.benchmark_file or "").encode()}
    embedding_benchmarks, problems = read_embedding_benchmark_files(files)
    assert problems == [] and embedding_benchmarks[0][1].results[0].levels.inputs_per_second == [88.0, 170.0]
    # The response's shape is the one benchmark_file_schema names, in the OpenAPI document too.
    from pydantic import TypeAdapter

    from control_plane.replica_benchmarks.domain import BenchmarkRunView

    dumped = view.model_dump(mode="json")
    assert TypeAdapter(BenchmarkRunView).validate_python(dumped, strict=False).results[0].levels.inputs_per_second == [88.0, 170.0]
    schema = TypeAdapter(BenchmarkRunView).json_schema()
    assert schema["discriminator"]["propertyName"] == "benchmark_file_schema"
    assert read_benchmark_files(files) == ([], [])


def test_an_embeddings_run_read_later_is_read_as_embeddings_from_its_records() -> None:
    # The get route does not know the workloads the run was started with.
    view = benchmark_run_from_job(job(embedding_finished_lines()), target())
    assert view.benchmark_file_schema == EMBEDDINGS_FILE_SCHEMA and view.benchmark_file_path is not None
    assert view.benchmark_file_path.endswith("embedperfbench.yaml")
    # A run that wrote no record yet is the kind its profile measures by default.
    waiting = benchmark_run_from_job(job([], pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING), target(embedding_model=True))
    assert waiting.benchmark_file_schema == EMBEDDINGS_FILE_SCHEMA


def test_a_failed_embeddings_request_fails_the_run_with_its_reason_and_keeps_the_other_levels() -> None:
    lines = embedding_workload_lines(
        "embed-text-indexing/1.0.0",
        [embedding_level(1, 600.0), embedding_level(2, 0.0, failed=1)],
        {"stop_reason": "request-failed", "plateau_concurrency": None, "vector_dimensions": 1024},
    )
    view = benchmark_run_from_job(job(lines), target(embedding_model=True))
    assert view.state == "failed"
    assert "concurrency 2" in (view.failure or "") and "engine out of memory" in (view.failure or "")
    document = yaml.safe_load(view.benchmark_file or "")
    assert document["results"][0]["levels"]["concurrency"] == [1]


def test_an_embeddings_run_that_measured_nothing_has_no_file_and_says_why() -> None:
    lines = [json.dumps({"type": "not-run", "workload": "embed-text-indexing/1.0.0", "reason": "too long"})]
    view = benchmark_run_from_job(job(lines), target(embedding_model=True))
    assert view.benchmark_file_schema == EMBEDDINGS_FILE_SCHEMA and view.benchmark_file is None
    assert "no workload finished a level" in (view.benchmark_file_unavailable_reason or "")
    assert view.not_run[0].reason == "too long"


def test_an_embeddings_benchmark_file_that_does_not_read_is_the_checkers_warning() -> None:
    from control_plane.ai_deploy_schema import AiDeploySchemaError

    view = benchmark_run_from_job(job(embedding_finished_lines()), target(embedding_model=True))
    document = yaml.safe_load(view.benchmark_file or "")
    # A text generation figure is not a figure of an embeddings file.
    document["results"][0]["levels"]["decode_tokens_per_second"] = [1.0, 2.0]
    files = {"benchmarks/x-embedperfbench.yaml": yaml.safe_dump(document, sort_keys=False).encode()}
    benchmarks, problems = read_embedding_benchmark_files(files)
    assert benchmarks == [] and "decode_tokens_per_second" in problems[0].reason
    with pytest.raises(AiDeploySchemaError):
        validate_embedding_benchmark_document(document, what="benchmarks/x-embedperfbench.yaml")


async def test_an_embeddings_benchmark_file_is_checked_by_the_checker() -> None:
    from control_plane.deploy_profile_checks.registry import check_profile

    view = benchmark_run_from_job(job(embedding_finished_lines()), target(embedding_model=True))
    short = yaml.safe_load(view.benchmark_file or "")
    short["results"][0]["levels"]["inputs_per_second"] = [88.0]
    broken = yaml.safe_load(view.benchmark_file or "")
    broken["results"][0]["stop_reason"] = "time-to-first-token-limit"
    report = await check_profile(
        {
            "ai-deploy.yaml": yaml.safe_dump(marker_document(), sort_keys=False).encode(),
            "compose.yaml": yaml.safe_dump(compose_document(), sort_keys=False).encode(),
            "benchmarks/2026-11-08-1000Z-embedperfbench.yaml": yaml.safe_dump(short, sort_keys=False).encode(),
            "benchmarks/2026-11-08-1100Z-embedperfbench.yaml": yaml.safe_dump(broken, sort_keys=False).encode(),
        },
        deploy_profile_path="rtx6k/test-model",
    )
    findings = {problem.rule_id: problem for problem in report.problems if problem.rule_id.startswith("benchmark.")}
    assert findings["benchmark.series-length"].file == "benchmarks/2026-11-08-1000Z-embedperfbench.yaml"
    assert "inputs_per_second has 1 values for 2 levels" in findings["benchmark.series-length"].message
    assert findings["benchmark.file-schema"].file == "benchmarks/2026-11-08-1100Z-embedperfbench.yaml"


def test_the_released_embeddings_benchmark_schema_is_bundled_under_its_id() -> None:
    from control_plane.ai_deploy_schema import EMBEDDING_BENCHMARK_SCHEMA_IDS_BY_VERSION, bundled_schema

    for version, schema_id in EMBEDDING_BENCHMARK_SCHEMA_IDS_BY_VERSION.items():
        schema = bundled_schema(schema_id)
        assert schema is not None and schema["$id"] == schema_id, version


def test_every_benchmark_file_kind_shares_one_envelope() -> None:
    """The fields every kind of benchmark file carries are the same, in name and in
    meaning: a reader of one kind's subject or run reads the other's."""
    from control_plane.ai_deploy_schema import bundled_schema

    text = bundled_schema(BENCHMARK_SCHEMA_ID)
    embeddings = bundled_schema(EMBEDDING_BENCHMARK_SCHEMA_ID)
    assert text is not None and embeddings is not None
    for field in ("measured_on", "measured_by", "subject", "run", "journal"):
        assert embeddings["properties"][field] == text["properties"][field], field


def test_the_card_shows_an_embedding_models_query_latency_and_indexing_throughput() -> None:
    lines = embedding_workload_lines(
        "embed-text-query/1.0.0",
        [{**embedding_level(1, 88.0), "request_latency_seconds_p50": 0.011, "request_latency_seconds_p95": 0.014},
         embedding_level(2, 170.0)],
        {"stop_reason": "max-concurrency", "plateau_concurrency": None, "vector_dimensions": 1024},
    ) + embedding_workload_lines(
        "embed-text-indexing/1.0.0",
        [embedding_level(1, 610.0), embedding_level(2, 1150.0)],
        {"stop_reason": "max-concurrency", "plateau_concurrency": None, "vector_dimensions": 1024},
    )
    view = benchmark_run_from_job(job(lines), target(embedding_model=True))
    path = view.benchmark_file_path or ""
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={path: (view.benchmark_file or "").encode()},
    )
    assert summary["shown_embedding_benchmark_path"] == path
    assert summary["embedding_query_latency_seconds"] == 0.011
    assert summary["embedding_indexing_inputs_per_second"] == 1150.0
    figures = summary["embedding_benchmarks"][0]["peak_figures"]
    assert figures["query_latency"] == {"seconds_p50": 0.011, "seconds_p95": 0.014, "workload": "embed-text-query/1.0.0"}
    assert figures["query_throughput"] == {"inputs_per_second": 170.0, "concurrency": 2, "workload": "embed-text-query/1.0.0"}
    assert figures["indexing_throughput"]["concurrency"] == 2
    # An embeddings file is never a text generation benchmark: no tokens per second.
    assert summary["benchmarks"] == [] and summary["tps_decode"] is None
    # The listing recomputes the figures from the stored benchmarks, as for text.
    from control_plane.deploy_profile_benchmarks import listed_embedding_benchmark_figures

    stored = [{key: value for key, value in entry.items() if key != "peak_figures"} for entry in summary["embedding_benchmarks"]]
    listed = listed_embedding_benchmark_figures(stored, path)
    assert listed["embedding_query_latency_seconds"] == 0.011
    assert listed["embedding_benchmarks"][0]["peak_figures"] == figures
    # No shown benchmark: no figures, never a zero.
    assert listed_embedding_benchmark_figures(stored, None)["embedding_indexing_inputs_per_second"] is None


def test_an_embeddings_benchmark_without_its_workload_has_no_figure_for_it() -> None:
    view = benchmark_run_from_job(job(embedding_finished_lines()), target(embedding_model=True))
    path = view.benchmark_file_path or ""
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={path: (view.benchmark_file or "").encode()},
    )
    # The indexing workload was not run: its figure is absent, the query figure is there.
    assert summary["embedding_indexing_inputs_per_second"] is None
    assert summary["embedding_query_latency_seconds"] == 0.01


# --- the generic replica job broker -----------------------------------------------------


class FakeManagementService:
    def __init__(self, broker: ReplicaJobBroker, answer: pb.InferenceServiceReplicaJobResult | None, accepts: bool = True) -> None:
        self._broker = broker
        self._answer = answer
        self._accepts = accepts
        self.requests: list[pb.InferenceServiceReplicaJobRequest] = []

    def send_inference_service_replica_job_request(
        self, inference_node_id: uuid.UUID, inference_service_replica_job_request: pb.InferenceServiceReplicaJobRequest
    ) -> bool:
        del inference_node_id
        if not self._accepts:
            return False
        self.requests.append(inference_service_replica_job_request)
        if self._answer is not None:
            answer = pb.InferenceServiceReplicaJobResult()
            answer.CopyFrom(self._answer)
            answer.request_id = inference_service_replica_job_request.request_id
            self._broker.resolve(pb.InferenceNodeMessage(inference_service_replica_job_result=answer))
        return True


def _read() -> pb.InferenceServiceReplicaJobRequest:
    return pb.InferenceServiceReplicaJobRequest(read=pb.ReadInferenceServiceReplicaJob(inference_service_replica_id=REPLICA_ID))


def _job_message() -> pb.InferenceServiceReplicaJob:
    return pb.InferenceServiceReplicaJob(
        inference_service_replica_job_id="job-1",
        inference_service_replica_id=REPLICA_ID,
        state=pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING,
        started_at=_timestamp(STARTED_AT),
        image=IMAGE,
    )


async def test_the_broker_answers_the_job_the_node_holds() -> None:
    broker = ReplicaJobBroker()
    service = FakeManagementService(broker, pb.InferenceServiceReplicaJobResult(job=_job_message()))
    answered = await broker.command(service, NODE_ID, _read())
    assert answered is not None and answered.inference_service_replica_job_id == "job-1" and answered.state == "running"
    assert service.requests[0].request_id
    assert broker.pending_count == 0


async def test_a_node_refusal_keeps_its_code_and_complete_reason() -> None:
    broker = ReplicaJobBroker()
    reason = "A job runs next to replica ___probe___-replica-1 already (job job-1, started 2026-11-08T10:00:00Z)."
    service = FakeManagementService(
        broker, pb.InferenceServiceReplicaJobResult(error=pb.ErrorDetail(code="replica-job-already-running", message=reason))
    )
    with pytest.raises(ReplicaJobRefused) as refused:
        await broker.command(service, NODE_ID, _read())
    assert refused.value.code == "replica-job-already-running" and refused.value.detail == reason


async def test_a_node_that_holds_no_job_answers_none() -> None:
    broker = ReplicaJobBroker()
    service = FakeManagementService(broker, pb.InferenceServiceReplicaJobResult())
    assert await broker.command(service, NODE_ID, _read()) is None


async def test_a_node_held_elsewhere_is_not_accepted_and_leaves_nothing_behind() -> None:
    broker = ReplicaJobBroker()
    service = FakeManagementService(broker, None, accepts=False)
    with pytest.raises(InferenceNodeDidNotAccept):
        await broker.command(service, NODE_ID, _read())
    assert broker.pending_count == 0


def test_a_job_without_its_state_is_an_unsupported_answer() -> None:
    message = _job_message()
    message.state = pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_UNSPECIFIED
    with pytest.raises(UnsupportedInferenceNodeAnswer, match="known state"):
        job_from_protobuf(message)


def test_the_job_plan_is_the_one_the_inference_nodes_test_reads() -> None:
    """The node's job_plan_test.go reads these bytes (renderedByTheControlPlane)."""
    plan = render_replica_job_plan(
        "3b4eaaee-9469-44e5-b644-a604fcb7be4f",
        ReplicaJobService(
            name="load-generator",
            image=IMAGE_TAGGED,
            command=("--base-url", "http://inference:8080/v1", "--workload", "mixed-load/1.0.0"),
            environment={"GOMAXPROCS": "4"},
        ),
    )
    node_test = (
        Path(__file__).resolve().parents[4]
        / "inference/lifecycle-manager/internal/reconciliation/job_plan_test.go"
    ).read_text()
    rendered = node_test.split("const renderedByTheControlPlane = `", 1)[1].split("`", 1)[0]
    assert plan.files["compose.yaml"].decode() == rendered


def test_a_run_stopped_by_maintenance_says_why_and_what_to_do() -> None:
    """The node names why it stopped the job; the run carries it, so an operator does not
    read a bare cancelled."""
    message = pb.InferenceServiceReplicaJob(
        inference_service_replica_job_id="job-1",
        inference_service_replica_id=REPLICA_ID,
        state=pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_CANCELLED,
        started_at=_timestamp(STARTED_AT),
        finished_at=_timestamp(FINISHED_AT),
        image=IMAGE,
        cancellation=pb.ErrorDetail(
            code="stopped-for-maintenance",
            message="___probe___ The inference node entered maintenance. Start the job again once it ends.",
        ),
    )
    view = benchmark_run_from_job(job_from_protobuf(message), target())
    assert view.state == "cancelled" and view.failure is None
    assert view.cancellation is not None
    assert view.cancellation.code == "stopped-for-maintenance"
    assert "Start the job again" in view.cancellation.message

    finished = benchmark_run_from_job(job(finished_lines()), target())
    assert finished.cancellation is None


@pytest.mark.parametrize(
    "later_schema",
    [
        # A later version of a kind this control plane reads.
        "https://schemas.onprem.ai/ai-deploy-profiles/v2.0.0/benchmark.schema.json",
        "https://schemas.onprem.ai/ai-deploy-profiles/v1.7.0/ocr-benchmark.schema.json",
        # A kind a later release adds.
        "https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/speech-to-text-benchmark.schema.json",
    ],
)
async def test_a_benchmark_file_of_a_later_release_is_a_hint_that_names_the_update_never_a_warning(
    later_schema: str,
) -> None:
    """A catalog is read by control planes of many releases. A card that holds a benchmark
    file whose format a later release added is correct: the checker must not warn about
    it, and must not tell the operator to change the file."""
    from control_plane.deploy_profile_checks.registry import check_profile

    marker = yaml.safe_dump(marker_document(), sort_keys=False).encode()
    compose = yaml.safe_dump(compose_document(), sort_keys=False).encode()
    later = yaml.safe_dump({"$schema": later_schema, "measured_on": "2027-03-01T10:00:00Z", "results": []}).encode()
    report = await check_profile(
        {"ai-deploy.yaml": marker, "compose.yaml": compose, "benchmarks/2027-03-01-1000Z-later.yaml": later},
        deploy_profile_path="rtx6k/test-model",
    )
    findings = [problem for problem in report.problems if problem.rule_id.startswith("benchmark.")]
    assert [problem.rule_id for problem in findings] == ["benchmark.file-of-a-later-release"]
    (finding,) = findings
    assert finding.severity == "hint"
    assert finding.file == "benchmarks/2027-03-01-1000Z-later.yaml"
    assert later_schema in finding.message and "Nothing is wrong with the file" in finding.message
    assert "update the control plane" in finding.next_step and "do not change the file" in finding.next_step


async def test_a_benchmark_file_that_names_no_benchmark_schema_of_this_format_stays_a_warning() -> None:
    from control_plane.deploy_profile_checks.registry import check_profile

    marker = yaml.safe_dump(marker_document(), sort_keys=False).encode()
    compose = yaml.safe_dump(compose_document(), sort_keys=False).encode()
    report = await check_profile(
        {
            "ai-deploy.yaml": marker,
            "compose.yaml": compose,
            "benchmarks/other.yaml": b"$schema: https://example.org/some-other.schema.json\nresults: []\n",
        },
        deploy_profile_path="rtx6k/test-model",
    )
    findings = {problem.rule_id: problem for problem in report.problems if problem.rule_id.startswith("benchmark.")}
    assert findings["benchmark.file-schema"].severity == "warning"
    assert "benchmark.file-of-a-later-release" not in findings


async def test_an_ocr_benchmark_file_of_a_newer_minor_version_is_read_without_what_is_not_known() -> None:
    """A catalog is read by control planes of many releases. A benchmark file of a newer
    minor version of a kind this control plane ships is read the way a profile of a newer
    minor version is: with the newest version it ships, without the fields that version
    does not define. The card keeps its figures, and a hint names what was left out."""
    from control_plane.deploy_profile_benchmarks import read_ocr_benchmark_files
    from control_plane.deploy_profile_checks.registry import check_profile

    document = {
        "$schema": "https://schemas.onprem.ai/ai-deploy-profiles/v1.4.0/ocr-benchmark.schema.json",
        "measured_on": "2027-03-01T10:00:00Z",
        "subject": {
            "hardware": {"gpu": {"product": "nvidia-rtx-pro-6000-blackwell", "count": 1}},
            "engine": {"image": "vllm/vllm-openai:v0.33.0"},
            "compose_sha256": "0" * 64,
        },
        "run": {"load_generator": {"image": "registry.example/load-generator-ocr:v9", "version": "9.0.0"}},
        "results": [
            {
                "workload": "ocr-pages/1.1.0",
                "stop_reason": "plateau",
                "plateau_concurrency": 2,
                "levels": {
                    "concurrency": [1, 2],
                    "window_seconds": [10.0, 10.0],
                    "requests": [100, 100],
                    "requests_failed": [0, 0],
                    "pages_truncated": [0, 0],
                    "pages_per_minute": [30.0, 55.0],
                    "seconds_per_page_p50": [2.0, 2.2],
                    "seconds_per_page_p90": [3.0, 3.2],
                    "seconds_per_page_p95": [3.5, 3.6],
                    "time_to_first_token_seconds_p50": [0.1, 0.1],
                    "time_to_first_token_seconds_p95": [0.2, 0.2],
                    "prompt_tokens_mean": [1700.0, 1700.0],
                    "completion_tokens_mean": [900.0, 900.0],
                    # A series of the later version.
                    "watt_hours_per_page": [0.4, 0.3],
                },
                "full_pass": {
                    "concurrency": 2,
                    "window_seconds": 1500.0,
                    "requests": 1403,
                    "requests_failed": 0,
                    "pages_truncated": 3,
                    "pages_per_minute": 56.0,
                    "accuracy": {"score": 0.81, "groups": [{"name": "baseline", "tests": 1403, "score": 0.99}]},
                    # A figure of the later version.
                    "watt_hours": 412.0,
                },
            }
        ],
    }
    path = "benchmarks/2027-03-01-1000Z-ocrperfbench.yaml"
    data = yaml.safe_dump(document, sort_keys=False).encode()

    benchmarks, problems = read_ocr_benchmark_files({path: data})
    assert problems == []
    ((read_path, benchmark),) = benchmarks
    assert read_path == path
    assert benchmark.results[0].levels.pages_per_minute == [30.0, 55.0]
    assert benchmark.results[0].full_pass is not None
    assert benchmark.results[0].full_pass.accuracy is not None
    assert benchmark.results[0].full_pass.accuracy.score == 0.81

    marker = yaml.safe_dump(marker_document(), sort_keys=False).encode()
    compose = yaml.safe_dump(compose_document(), sort_keys=False).encode()
    report = await check_profile(
        {"ai-deploy.yaml": marker, "compose.yaml": compose, path: data}, deploy_profile_path="rtx6k/test-model"
    )
    findings = [problem for problem in report.problems if problem.rule_id.startswith("benchmark.")]
    assert [problem.rule_id for problem in findings] == ["benchmark.file-of-a-later-release"]
    (finding,) = findings
    assert finding.severity == "hint"
    assert "version 1.4.0" in finding.message and "newer than the 1.1.0 this control plane reads" in finding.message
    assert "results[0].levels.watt_hours_per_page" in finding.message
    assert "results[0].full_pass.watt_hours" in finding.message
    assert "Nothing is wrong with the file" in finding.message
    assert "do not change the file" in finding.next_step


async def test_a_newer_minor_benchmark_file_that_needs_a_value_this_version_refuses_is_left_off_as_a_hint() -> None:
    """Leaving fields out is not enough for every file: a stop reason of a later version
    is a value this control plane cannot read around. The file is left off the card, and
    it is still a hint, never a warning."""
    from control_plane.deploy_profile_checks.registry import check_profile

    view = benchmark_run_from_job(job(finished_lines()), target())
    document = yaml.safe_load(view.benchmark_file or "")
    document["$schema"] = "https://schemas.onprem.ai/ai-deploy-profiles/v1.6.0/benchmark.schema.json"
    document["results"][0]["stop_reason"] = "energy-budget"
    marker = yaml.safe_dump(marker_document(), sort_keys=False).encode()
    compose = yaml.safe_dump(compose_document(), sort_keys=False).encode()
    path = benchmark_file_name(STARTED_AT)
    report = await check_profile(
        {"ai-deploy.yaml": marker, "compose.yaml": compose, path: yaml.safe_dump(document, sort_keys=False).encode()},
        deploy_profile_path="rtx6k/test-model",
    )
    findings = [problem for problem in report.problems if problem.rule_id.startswith("benchmark.")]
    assert [(problem.rule_id, problem.severity) for problem in findings] == [("benchmark.file-of-a-later-release", "hint")]
    assert "not shown here" in findings[0].message


def test_a_benchmark_file_of_a_version_this_control_plane_ships_is_read_strictly_as_written() -> None:
    """The lenient read is for a later version only: in a file of a shipped version an
    unknown field is a mistake, and the file is refused with the reason."""
    from control_plane.ai_deploy_schema import AiDeploySchemaError

    view = benchmark_run_from_job(job(finished_lines()), target())
    document = yaml.safe_load(view.benchmark_file or "")
    document["results"][0]["levels"]["watt_hours"] = [1.0] * len(document["results"][0]["levels"]["concurrency"])
    with pytest.raises(AiDeploySchemaError):
        read_benchmark_file("benchmarks/x.yaml", yaml.safe_dump(document, sort_keys=False).encode())


def test_a_latency_series_shorter_than_its_levels_reads_as_no_latency() -> None:
    """A listed embeddings benchmark is re-read without the length check of a profile's
    file: a p50 series shorter than the levels gives no query latency, never an
    IndexError that fails the whole listing."""
    from control_plane.deploy_profile_benchmarks import (
        EMBEDDING_QUERY_WORKLOAD,
        DeployProfileEmbeddingBenchmark,
        EmbeddingBenchmarkLevels,
        EmbeddingBenchmarkResult,
        embedding_peak_figures,
    )

    levels = EmbeddingBenchmarkLevels.model_construct(
        concurrency=[2, 1],
        inputs_per_second=[170.0, 88.0],
        request_latency_seconds_p50=[0.02],
        request_latency_seconds_p95=None,
    )
    result = EmbeddingBenchmarkResult.model_construct(
        workload=EMBEDDING_QUERY_WORKLOAD, stop_reason="plateau", levels=levels
    )
    benchmark = DeployProfileEmbeddingBenchmark.model_construct(results=[result])

    figures = embedding_peak_figures(benchmark)

    assert figures.query_latency is None
    assert figures.query_throughput is not None
    assert figures.query_throughput.inputs_per_second == 170.0


@pytest.mark.parametrize("unreachable", [InferenceNodeDidNotAccept("not here"), InferenceNodeDidNotAnswer("no reply")])
def test_a_cancel_that_cannot_reach_the_node_names_the_way_out(unreachable: Exception) -> None:
    """A node that does not hear a cancel cannot be held by what its job waits for, and
    the operator learns how to take the benchmark's files out of its desired state, which
    needs no connection."""
    refusal = benchmark_api._answer_refusal_of(
        unreachable, target(), "cancel the benchmark of", benchmark_api._CANCEL_WHILE_UNREACHABLE
    )

    assert "/api/v1/inference-nodes/cached-file-sets/remove" in str(refusal.detail)
    assert "ends on its own" in str(refusal.detail)
    # Reads and starts keep their message without the cancel's way out.
    plain = benchmark_api._answer_refusal_of(unreachable, target(), "read the benchmark of")
    assert "cached-file-sets/remove" not in str(plain.detail)
