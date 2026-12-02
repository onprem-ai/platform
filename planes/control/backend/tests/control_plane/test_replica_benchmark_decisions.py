"""The decision benchmark's results: the load generator's decision records read into a
run, the decision benchmark file it writes (the levels, the full pass and its accuracy),
the checker on it, and its figures on the model card
(docs/architecture/replica-benchmarks.md)."""

import json

import pytest
import yaml

from control_plane.ai_deploy_profiles import deployment_profile_summary, parse_ai_deploy_profile
from control_plane.ai_deploy_schema import (
    BENCHMARK_SCHEMA_ID,
    DECISION_BENCHMARK_SCHEMA_ID,
    AiDeploySchemaError,
    bundled_schema,
    validate_decision_benchmark_document,
)
from control_plane.deploy_profile_benchmarks import (
    DECISION_LEVEL_SERIES,
    decision_peak_figures,
    listed_decision_benchmark_figures,
    read_benchmark_files,
    read_decision_benchmark_files,
    read_embedding_benchmark_files,
    read_ocr_benchmark_files,
)
from control_plane.replica_benchmarks.domain import (
    BENCHMARK_FILES_CONTAINER_PATH,
    DECISION_CASE_SET,
    DECISION_WORKLOAD_IDS,
    DECISIONS_FILE_SCHEMA,
    benchmark_file_schema_of,
    benchmark_file_set_of,
    benchmark_run_from_job,
    fold_output,
    load_generator_command,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.test_ai_deploy_profiles import compose_document, marker_document
from tests.control_plane.test_replica_benchmarks import job, target

TEXT_WORKLOAD = "decide-text/1.0.1"
IMAGE_WORKLOAD = "decide-image/1.0.1"


def decision_level(
    concurrency: int, decisions_per_second: float, seconds_per_decision_p50: float, failed: int = 0
) -> dict[str, object]:
    requests = max(200, 2 * concurrency)
    record: dict[str, object] = {
        "type": "level", "concurrency": concurrency, "requests": requests, "requests_failed": failed,
        "first_failure": "case aegis2-7-none: POST http://inference:8080/v1/decisions answered HTTP 503: "
        "the decision module is not loaded"
        if failed else None,
    }
    for name in DECISION_LEVEL_SERIES:
        record.setdefault(name, None if failed else 1.0)
    if not failed:
        record.update({
            "window_seconds": 12.5, "decisions_correct": int(requests * 0.9),
            "decisions_per_second": decisions_per_second, "seconds_per_decision_p50": seconds_per_decision_p50,
            "seconds_per_decision_p90": seconds_per_decision_p50 * 1.5,
            "seconds_per_decision_p95": seconds_per_decision_p50 * 2, "prompt_tokens_mean": 310.0,
        })
    return record


def full_pass(score: float = 0.842, failed: int = 0) -> dict[str, object]:
    return {
        "type": "full-pass", "concurrency": 4, "window_seconds": 512.4, "requests": 7516, "requests_failed": failed,
        "decisions_per_second": 14.67,
        "accuracy": {
            "score": score, "expected_calibration_error": 0.021,
            "groups": [
                {"name": "aegis2", "cases": 500, "score": 0.8},
                {"name": "banking77-16", "cases": 1000, "score": 0.884},
            ],
        },
        "first_failure": "case aegis2-9-none: the engine closed the connection" if failed else None,
    }


def decision_lines(
    levels: list[dict[str, object]],
    end: dict[str, object] | None,
    workload: str = TEXT_WORKLOAD,
    passed: dict[str, object] | None = None,
) -> list[str]:
    lines = [json.dumps({
        "type": "start", "endpoint": "/v1/decisions", "workload": workload, "tool_version": "v5.7.0", "model": "m",
    })]
    lines += [json.dumps(entry) for entry in levels]
    if passed is not None:
        lines.append(json.dumps(passed))
    if end is not None:
        lines.append(json.dumps({"type": "end", **end}))
    return lines


def decision_finished_lines() -> list[str]:
    return decision_lines(
        [decision_level(1, 11.9, 0.083), decision_level(2, 16.1, 0.12), decision_level(4, 17.0, 0.23)],
        {"stop_reason": "plateau", "plateau_concurrency": 2},
        passed=full_pass(),
    )


def decision_target(**fields: object):
    return target(decisions=True, **fields)


def test_a_decision_workload_is_its_own_kind_and_names_its_cases() -> None:
    assert DECISION_WORKLOAD_IDS == (TEXT_WORKLOAD, IMAGE_WORKLOAD)
    assert benchmark_file_schema_of([TEXT_WORKLOAD, IMAGE_WORKLOAD]) == DECISIONS_FILE_SCHEMA
    # One run writes one kind of file: decisions beside another kind are refused.
    assert benchmark_file_schema_of([TEXT_WORKLOAD, "mixed-load/1.1.0"]) is None
    assert benchmark_file_schema_of([TEXT_WORKLOAD, "ocr-pages/1.0.0"]) is None
    assert benchmark_file_schema_of([TEXT_WORKLOAD, "embed-text-query/1.0.0"]) is None
    assert benchmark_file_set_of([TEXT_WORKLOAD]) == DECISION_CASE_SET
    assert DECISION_CASE_SET.cached_file_set_path == "onprem-ai/onprem-ai--decision-cases--v1"
    command = load_generator_command(decision_target(), [TEXT_WORKLOAD])
    assert command[command.index("--cases") + 1] == BENCHMARK_FILES_CONTAINER_PATH
    assert "--cases" not in load_generator_command(target(), ["mixed-load/1.1.0"])
    assert "--pages" not in command and "--prompts" not in command


def test_the_decision_records_fold_into_a_decision_result_with_its_full_pass() -> None:
    folded = fold_output(job(decision_finished_lines()))
    assert folded.results == [] and folded.embeddings_results == [] and folded.ocr_results == []
    [result] = folded.decision_results
    assert result.workload == TEXT_WORKLOAD and result.stop_reason == "plateau" and result.plateau_concurrency == 2
    assert result.levels.concurrency == [1, 2, 4]
    assert result.levels.decisions_per_second == [11.9, 16.1, 17.0]
    assert result.levels.seconds_per_decision_p50 == [0.083, 0.12, 0.23]
    assert result.levels.decisions_correct == [180.0, 180.0, 180.0]
    assert result.full_pass is not None
    assert (result.full_pass.concurrency, result.full_pass.requests, result.full_pass.requests_failed) == (4, 7516, 0)
    assert result.full_pass.decisions_per_second == 14.67 and result.full_pass.first_failure is None
    accuracy = result.full_pass.accuracy
    assert accuracy is not None and accuracy.score == 0.842 and accuracy.expected_calibration_error == 0.021
    assert [(group.name, group.cases, group.score) for group in accuracy.groups] == [
        ("aegis2", 500, 0.8),
        ("banking77-16", 1000, 0.884),
    ]


def test_a_finished_decision_run_becomes_the_agreed_decision_benchmark_file() -> None:
    view = benchmark_run_from_job(job(decision_finished_lines()), decision_target())
    assert view.state == "succeeded" and view.benchmark_file_schema == DECISIONS_FILE_SCHEMA
    assert view.benchmark_file_path == "benchmarks/2026-11-08-1000Z-decisionperfbench.yaml"
    document = yaml.safe_load(view.benchmark_file or "")
    assert document["$schema"] == DECISION_BENCHMARK_SCHEMA_ID
    assert list(document) == ["$schema", "measured_on", "subject", "run", "results"]
    [result] = document["results"]
    assert list(result) == ["workload", "stop_reason", "plateau_concurrency", "levels", "full_pass"]
    assert list(result["levels"]) == ["concurrency", *DECISION_LEVEL_SERIES]
    # The accuracy is inside the pass it came from, and a failure's reason is not a figure.
    assert list(result["full_pass"]) == [
        "concurrency", "window_seconds", "requests", "requests_failed", "decisions_per_second", "accuracy",
    ]
    assert list(result["full_pass"]["accuracy"]) == ["score", "expected_calibration_error", "groups"]
    assert result["full_pass"]["accuracy"]["groups"][1] == {"name": "banking77-16", "cases": 1000, "score": 0.884}
    # The shape validates against its schema, and reads back as a decision file only.
    validate_decision_benchmark_document(document, what=view.benchmark_file_path or "")
    files = {view.benchmark_file_path or "": (view.benchmark_file or "").encode()}
    benchmarks, problems = read_decision_benchmark_files(files)
    assert problems == [] and benchmarks[0][1].results[0].levels.decisions_per_second == [11.9, 16.1, 17.0]
    assert benchmarks[0][1].results[0].full_pass is not None
    assert read_benchmark_files(files) == ([], [])
    assert read_embedding_benchmark_files(files) == ([], [])
    assert read_ocr_benchmark_files(files) == ([], [])


def test_a_run_whose_levels_ended_without_a_full_pass_writes_none() -> None:
    lines = decision_lines([decision_level(1, 11.9, 0.083)], {"stop_reason": "max-concurrency", "plateau_concurrency": None})
    view = benchmark_run_from_job(job(lines), decision_target())
    assert view.results[0].full_pass is None
    document = yaml.safe_load(view.benchmark_file or "")
    assert "full_pass" not in document["results"][0]
    validate_decision_benchmark_document(document, what="benchmarks/x-decisionperfbench.yaml")


def test_a_full_pass_with_failed_requests_keeps_its_count_and_the_first_reason_in_the_run() -> None:
    lines = decision_lines(
        [decision_level(1, 11.9, 0.083)], {"stop_reason": "plateau", "plateau_concurrency": 1}, passed=full_pass(failed=3)
    )
    view = benchmark_run_from_job(job(lines), decision_target())
    passed = view.results[0].full_pass
    assert view.state == "succeeded" and passed is not None and passed.requests_failed == 3
    assert passed.first_failure == "case aegis2-9-none: the engine closed the connection"
    document = yaml.safe_load(view.benchmark_file or "")
    assert document["results"][0]["full_pass"]["requests_failed"] == 3
    assert "first_failure" not in document["results"][0]["full_pass"]


def test_a_decision_run_read_later_is_read_as_decisions_from_its_records() -> None:
    # The get route does not know the workloads the run was started with.
    view = benchmark_run_from_job(job(decision_finished_lines()), target())
    assert view.benchmark_file_schema == DECISIONS_FILE_SCHEMA
    running = benchmark_run_from_job(
        job(decision_lines([decision_level(1, 11.9, 0.083)], None), pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING), target()
    )
    assert running.benchmark_file_schema == DECISIONS_FILE_SCHEMA and running.benchmark_file is None
    assert running.results[0].full_pass is None


def test_a_failed_decision_fails_the_run_with_its_case_and_reason_and_keeps_the_other_levels() -> None:
    lines = decision_lines(
        [decision_level(1, 11.9, 0.083), decision_level(2, 0.0, 0.0, failed=1)], {"stop_reason": "request-failed"}
    )
    view = benchmark_run_from_job(job(lines), decision_target())
    assert view.state == "failed"
    failure = view.failure or ""
    assert "concurrency 2" in failure and "case aegis2-7-none" in failure and "the decision module is not loaded" in failure
    document = yaml.safe_load(view.benchmark_file or "")
    assert document["results"][0]["levels"]["concurrency"] == [1]


def test_a_decision_benchmark_file_that_does_not_read_is_refused_with_its_reason() -> None:
    view = benchmark_run_from_job(job(decision_finished_lines()), decision_target())
    document = yaml.safe_load(view.benchmark_file or "")
    # A text generation figure is not a figure of a decision file.
    document["results"][0]["levels"]["decode_tokens_per_second"] = [1.0, 2.0, 3.0]
    files = {"benchmarks/x-decisionperfbench.yaml": yaml.safe_dump(document, sort_keys=False).encode()}
    benchmarks, problems = read_decision_benchmark_files(files)
    assert benchmarks == [] and "decode_tokens_per_second" in problems[0].reason
    with pytest.raises(AiDeploySchemaError):
        validate_decision_benchmark_document(document, what="benchmarks/x-decisionperfbench.yaml")
    # An accuracy is a share from 0 to 1, never a percentage.
    percent = yaml.safe_load(view.benchmark_file or "")
    percent["results"][0]["full_pass"]["accuracy"]["score"] = 84.2
    with pytest.raises(AiDeploySchemaError):
        validate_decision_benchmark_document(percent, what="benchmarks/x-decisionperfbench.yaml")


async def test_a_decision_benchmark_file_is_checked_by_the_checker() -> None:
    from control_plane.deploy_profile_checks.registry import check_profile

    view = benchmark_run_from_job(job(decision_finished_lines()), decision_target())
    good = view.benchmark_file or ""
    short = yaml.safe_load(good)
    short["results"][0]["levels"]["decisions_per_second"] = [11.9]
    broken = yaml.safe_load(good)
    broken["results"][0]["stop_reason"] = "time-to-first-token-limit"
    files = {
        "ai-deploy.yaml": yaml.safe_dump(marker_document(), sort_keys=False).encode(),
        "compose.yaml": yaml.safe_dump(compose_document(), sort_keys=False).encode(),
    }
    clean = await check_profile(
        {**files, "benchmarks/2026-11-08-1000Z-decisionperfbench.yaml": good.encode()},
        deploy_profile_path="rtx6k/test-model",
    )
    assert [problem for problem in clean.problems if problem.rule_id.startswith("benchmark.")] == []
    report = await check_profile(
        {
            **files,
            "benchmarks/2026-11-08-1000Z-decisionperfbench.yaml": yaml.safe_dump(short, sort_keys=False).encode(),
            "benchmarks/2026-11-08-1100Z-decisionperfbench.yaml": yaml.safe_dump(broken, sort_keys=False).encode(),
        },
        deploy_profile_path="rtx6k/test-model",
    )
    findings = {problem.rule_id: problem for problem in report.problems if problem.rule_id.startswith("benchmark.")}
    assert findings["benchmark.series-length"].file == "benchmarks/2026-11-08-1000Z-decisionperfbench.yaml"
    assert "decisions_per_second has 1 values for 3 levels" in findings["benchmark.series-length"].message
    assert findings["benchmark.file-schema"].file == "benchmarks/2026-11-08-1100Z-decisionperfbench.yaml"


def test_the_decision_benchmark_schema_is_bundled_and_shares_the_envelope() -> None:
    decisions = bundled_schema(DECISION_BENCHMARK_SCHEMA_ID)
    text = bundled_schema(BENCHMARK_SCHEMA_ID)
    assert decisions is not None and text is not None and decisions["$id"] == DECISION_BENCHMARK_SCHEMA_ID
    for field in ("measured_on", "measured_by", "subject", "run", "journal"):
        assert decisions["properties"][field] == text["properties"][field], field


def test_the_decision_figures_are_one_decisions_wait_the_highest_rate_and_the_first_accuracy() -> None:
    lines = decision_finished_lines() + decision_lines(
        [decision_level(1, 3.6, 0.275), decision_level(2, 4.0, 0.5)],
        {"stop_reason": "plateau", "plateau_concurrency": 1},
        workload=IMAGE_WORKLOAD,
        passed=full_pass(score=0.61),
    )
    view = benchmark_run_from_job(job(lines), decision_target(image_input=True))
    [(_path, benchmark)] = read_decision_benchmark_files(
        {view.benchmark_file_path or "": (view.benchmark_file or "").encode()}
    )[0]
    figures = decision_peak_figures(benchmark)
    assert figures.single_decision is not None
    assert (figures.single_decision.seconds_p50, figures.single_decision.workload) == (0.083, TEXT_WORKLOAD)
    assert figures.peak_throughput is not None
    assert (figures.peak_throughput.decisions_per_second, figures.peak_throughput.concurrency) == (17.0, 4)
    # The accuracy is the first workload's: the text workload ran before the image one.
    assert figures.accuracy is not None and (figures.accuracy.score, figures.accuracy.workload) == (0.842, TEXT_WORKLOAD)
    # A run without concurrency 1 or a full pass has neither figure, never a zero.
    later = decision_lines([decision_level(2, 16.1, 0.12)], {"stop_reason": "max-concurrency"})
    later_view = benchmark_run_from_job(job(later), decision_target())
    [(_later_path, later_benchmark)] = read_decision_benchmark_files(
        {later_view.benchmark_file_path or "": (later_view.benchmark_file or "").encode()}
    )[0]
    later_figures = decision_peak_figures(later_benchmark)
    assert later_figures.single_decision is None and later_figures.accuracy is None


def test_the_catalog_listing_carries_the_decision_benchmarks_and_the_cards_figures() -> None:
    view = benchmark_run_from_job(job(decision_finished_lines()), decision_target())
    path = view.benchmark_file_path or ""
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={path: (view.benchmark_file or "").encode()},
    )
    assert summary["shown_decision_benchmark_path"] == path
    assert summary["decision_seconds_per_decision"] == 0.083
    assert summary["decision_decisions_per_second"] == 17.0
    assert summary["decision_accuracy_score"] == 0.842
    figures = summary["decision_benchmarks"][0]["peak_figures"]
    assert figures["single_decision"] == {"seconds_p50": 0.083, "workload": TEXT_WORKLOAD}
    assert figures["peak_throughput"] == {"decisions_per_second": 17.0, "concurrency": 4, "workload": TEXT_WORKLOAD}
    assert figures["accuracy"] == {"score": 0.842, "workload": TEXT_WORKLOAD}
    # A decision file is no other kind of benchmark.
    assert summary["benchmarks"] == [] and summary["embedding_benchmarks"] == [] and summary["ocr_benchmarks"] == []
    # The listing recomputes the figures from the stored benchmarks.
    stored = [
        {key: value for key, value in entry.items() if key != "peak_figures"} for entry in summary["decision_benchmarks"]
    ]
    listed = listed_decision_benchmark_figures(stored, path)
    assert listed["decision_decisions_per_second"] == 17.0 and listed["decision_accuracy_score"] == 0.842
    assert listed["decision_benchmarks"][0]["peak_figures"] == figures
    absent = listed_decision_benchmark_figures(stored, None)
    assert absent["decision_seconds_per_decision"] is None and absent["decision_accuracy_score"] is None
    # A profile without a decision benchmark answers the same fields, empty.
    none = deployment_profile_summary("rtx6k/test-model", parse_ai_deploy_profile(marker_document()), compose_document())
    assert none["decision_benchmarks"] == [] and none["shown_decision_benchmark_path"] is None
    assert none["decision_seconds_per_decision"] is None
