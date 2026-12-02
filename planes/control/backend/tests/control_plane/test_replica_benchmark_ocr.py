"""The OCR benchmark's results: the load generator's OCR records read into a run, the
OCR benchmark file it writes, the checker on it, and its figures on the model card
(docs/architecture/replica-benchmarks.md)."""

import json

import pytest
import yaml

from control_plane.ai_deploy_profiles import deployment_profile_summary, parse_ai_deploy_profile
from control_plane.ai_deploy_schema import (
    BENCHMARK_SCHEMA_ID,
    OCR_BENCHMARK_SCHEMA_ID,
    OCR_BENCHMARK_SCHEMA_IDS_BY_VERSION,
    AiDeploySchemaError,
    bundled_schema,
    validate_ocr_benchmark_document,
)
from control_plane.deploy_profile_benchmarks import (
    OCR_LEVEL_SERIES,
    listed_ocr_benchmark_figures,
    ocr_peak_figures,
    read_benchmark_files,
    read_embedding_benchmark_files,
    read_ocr_benchmark_files,
)
from control_plane.replica_benchmarks.domain import (
    EARLIER_OCR_WORKLOAD_IDS,
    OCR_CHECKER_CONTAINER_PATH,
    OCR_FILE_SCHEMA,
    BENCHMARK_FILES_CONTAINER_PATH,
    OCR_WORKLOAD_IDS,
    benchmark_file_schema_of,
    benchmark_run_from_job,
    fold_output,
    load_generator_command,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.test_ai_deploy_profiles import compose_document, marker_document
from tests.control_plane.test_replica_benchmarks import job, target

OCR_WORKLOAD = "ocr-pages/1.1.0"
EARLIER_OCR_WORKLOAD = "ocr-pages/1.0.0"


def ocr_level(concurrency: int, pages_per_minute: float, seconds_per_page_p50: float, failed: int = 0) -> dict[str, object]:
    record: dict[str, object] = {
        "type": "level", "concurrency": concurrency, "requests": max(100, 2 * concurrency), "requests_failed": failed,
        "first_failure": "POST http://inference:8080/v1/chat/completions answered HTTP 500: engine out of memory"
        if failed else None,
    }
    for name in OCR_LEVEL_SERIES:
        record.setdefault(name, None if failed else 1.0)
    if not failed:
        record.update({
            "window_seconds": 60.0, "pages_truncated": 0, "pages_per_minute": pages_per_minute,
            "seconds_per_page_p50": seconds_per_page_p50, "seconds_per_page_p90": seconds_per_page_p50 * 1.5,
            "seconds_per_page_p95": seconds_per_page_p50 * 2, "prompt_tokens_mean": 1100.0,
            "completion_tokens_mean": 640.0,
        })
    return record


def ocr_lines(levels: list[dict[str, object]], end: dict[str, object] | None) -> list[str]:
    lines = [json.dumps({
        "type": "start", "endpoint": "/v1/chat/completions", "workload": OCR_WORKLOAD, "tool_version": "v5.6.0",
        "model": "m",
    })]
    lines += [json.dumps(entry) for entry in levels]
    if end is not None:
        lines.append(json.dumps({"type": "end", **end}))
    return lines


def ocr_finished_lines() -> list[str]:
    return ocr_lines(
        [ocr_level(1, 11.2, 5.1), ocr_level(2, 22.0, 5.2), ocr_level(4, 43.1, 5.3)],
        {"stop_reason": "plateau", "plateau_concurrency": 4},
    )


def test_an_ocr_workload_is_its_own_kind_and_names_its_pages() -> None:
    assert OCR_WORKLOAD in OCR_WORKLOAD_IDS
    assert benchmark_file_schema_of([OCR_WORKLOAD]) == OCR_FILE_SCHEMA
    # One run writes one kind of file: OCR beside text generation or embeddings is refused.
    assert benchmark_file_schema_of([OCR_WORKLOAD, "mixed-load/1.1.0"]) is None
    assert benchmark_file_schema_of([OCR_WORKLOAD, "embed-text-query/1.0.0"]) is None
    command = load_generator_command(target(), [OCR_WORKLOAD])
    assert command[command.index("--pages") + 1] == BENCHMARK_FILES_CONTAINER_PATH
    assert "--pages" not in load_generator_command(target(), ["mixed-load/1.1.0"])
    # The workload with a full pass names the checker of the OCR load generator image; the
    # earlier one, which makes none, does not (an image from before the checker has no such flag).
    assert command[command.index("--ocr-checker") + 1] == OCR_CHECKER_CONTAINER_PATH == "/opt/ocr-checker/score.py"
    assert EARLIER_OCR_WORKLOAD_IDS == (EARLIER_OCR_WORKLOAD,)
    assert benchmark_file_schema_of([EARLIER_OCR_WORKLOAD]) == OCR_FILE_SCHEMA
    earlier = load_generator_command(target(), [EARLIER_OCR_WORKLOAD])
    assert "--pages" in earlier and "--ocr-checker" not in earlier
    assert "--ocr-checker" not in load_generator_command(target(), ["decide-text/1.0.1"])


def test_the_ocr_records_fold_into_an_ocr_result() -> None:
    folded = fold_output(job(ocr_finished_lines()))
    assert folded.results == [] and folded.embeddings_results == []
    [result] = folded.ocr_results
    assert result.workload == OCR_WORKLOAD and result.stop_reason == "plateau" and result.plateau_concurrency == 4
    assert result.levels.concurrency == [1, 2, 4]
    assert result.levels.pages_per_minute == [11.2, 22.0, 43.1]
    assert result.levels.seconds_per_page_p50 == [5.1, 5.2, 5.3]
    assert result.levels.pages_truncated == [0.0, 0.0, 0.0]


def test_a_finished_ocr_run_becomes_the_agreed_ocr_benchmark_file() -> None:
    view = benchmark_run_from_job(job(ocr_finished_lines()), target(image_input=True))
    assert view.state == "succeeded" and view.benchmark_file_schema == OCR_FILE_SCHEMA
    assert view.benchmark_file_path == "benchmarks/2026-11-08-1000Z-ocrperfbench.yaml"
    document = yaml.safe_load(view.benchmark_file or "")
    assert document["$schema"] == OCR_BENCHMARK_SCHEMA_ID
    assert list(document) == ["$schema", "measured_on", "subject", "run", "results"]
    [result] = document["results"]
    assert list(result) == ["workload", "stop_reason", "plateau_concurrency", "levels"]
    assert list(result["levels"]) == ["concurrency", *OCR_LEVEL_SERIES]
    # The shape validates against its schema, and reads back as an OCR file only.
    validate_ocr_benchmark_document(document, what=view.benchmark_file_path or "")
    files = {view.benchmark_file_path or "": (view.benchmark_file or "").encode()}
    benchmarks, problems = read_ocr_benchmark_files(files)
    assert problems == [] and benchmarks[0][1].results[0].levels.pages_per_minute == [11.2, 22.0, 43.1]
    assert read_benchmark_files(files) == ([], [])
    assert read_embedding_benchmark_files(files) == ([], [])


def test_an_ocr_run_read_later_is_read_as_ocr_from_its_records() -> None:
    # The get route does not know the workloads the run was started with.
    view = benchmark_run_from_job(job(ocr_finished_lines()), target())
    assert view.benchmark_file_schema == OCR_FILE_SCHEMA
    running = benchmark_run_from_job(
        job(ocr_lines([ocr_level(1, 11.2, 5.1)], None), pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING), target()
    )
    assert running.benchmark_file_schema == OCR_FILE_SCHEMA and running.benchmark_file is None


def test_a_failed_page_fails_the_ocr_run_with_its_reason_and_keeps_the_other_levels() -> None:
    lines = ocr_lines([ocr_level(1, 11.2, 5.1), ocr_level(2, 0.0, 0.0, failed=1)], {"stop_reason": "request-failed"})
    view = benchmark_run_from_job(job(lines), target(image_input=True))
    assert view.state == "failed"
    assert "concurrency 2" in (view.failure or "") and "engine out of memory" in (view.failure or "")
    document = yaml.safe_load(view.benchmark_file or "")
    assert document["results"][0]["levels"]["concurrency"] == [1]


def test_an_ocr_benchmark_file_that_does_not_read_is_refused_with_its_reason() -> None:
    view = benchmark_run_from_job(job(ocr_finished_lines()), target(image_input=True))
    document = yaml.safe_load(view.benchmark_file or "")
    # A text generation figure is not a figure of an OCR file.
    document["results"][0]["levels"]["decode_tokens_per_second"] = [1.0, 2.0, 3.0]
    files = {"benchmarks/x-ocrperfbench.yaml": yaml.safe_dump(document, sort_keys=False).encode()}
    benchmarks, problems = read_ocr_benchmark_files(files)
    assert benchmarks == [] and "decode_tokens_per_second" in problems[0].reason
    with pytest.raises(AiDeploySchemaError):
        validate_ocr_benchmark_document(document, what="benchmarks/x-ocrperfbench.yaml")


async def test_an_ocr_benchmark_file_is_checked_by_the_checker() -> None:
    from control_plane.deploy_profile_checks.registry import check_profile

    view = benchmark_run_from_job(job(ocr_finished_lines()), target(image_input=True))
    good = view.benchmark_file or ""
    short = yaml.safe_load(good)
    short["results"][0]["levels"]["pages_per_minute"] = [11.2]
    broken = yaml.safe_load(good)
    broken["results"][0]["stop_reason"] = "time-to-first-token-limit"
    files = {
        "ai-deploy.yaml": yaml.safe_dump(marker_document(), sort_keys=False).encode(),
        "compose.yaml": yaml.safe_dump(compose_document(), sort_keys=False).encode(),
    }
    clean = await check_profile(
        {**files, "benchmarks/2026-11-08-1000Z-ocrperfbench.yaml": good.encode()}, deploy_profile_path="rtx6k/test-model"
    )
    assert [problem for problem in clean.problems if problem.rule_id.startswith("benchmark.")] == []
    report = await check_profile(
        {
            **files,
            "benchmarks/2026-11-08-1000Z-ocrperfbench.yaml": yaml.safe_dump(short, sort_keys=False).encode(),
            "benchmarks/2026-11-08-1100Z-ocrperfbench.yaml": yaml.safe_dump(broken, sort_keys=False).encode(),
        },
        deploy_profile_path="rtx6k/test-model",
    )
    findings = {problem.rule_id: problem for problem in report.problems if problem.rule_id.startswith("benchmark.")}
    assert findings["benchmark.series-length"].file == "benchmarks/2026-11-08-1000Z-ocrperfbench.yaml"
    assert "pages_per_minute has 1 values for 3 levels" in findings["benchmark.series-length"].message
    assert findings["benchmark.file-schema"].file == "benchmarks/2026-11-08-1100Z-ocrperfbench.yaml"


def test_the_ocr_benchmark_schema_is_bundled_and_shares_the_envelope() -> None:
    ocr = bundled_schema(OCR_BENCHMARK_SCHEMA_ID)
    text = bundled_schema(BENCHMARK_SCHEMA_ID)
    assert ocr is not None and text is not None and ocr["$id"] == OCR_BENCHMARK_SCHEMA_ID
    for field in ("measured_on", "measured_by", "subject", "run", "journal"):
        assert ocr["properties"][field] == text["properties"][field], field


def test_the_ocr_figures_are_one_pages_wait_and_the_highest_pages_per_minute() -> None:
    view = benchmark_run_from_job(job(ocr_finished_lines()), target(image_input=True))
    [(_path, benchmark)] = read_ocr_benchmark_files({view.benchmark_file_path or "": (view.benchmark_file or "").encode()})[0]
    figures = ocr_peak_figures(benchmark)
    assert figures.single_page is not None and figures.single_page.seconds_p50 == 5.1
    assert figures.peak_throughput is not None
    assert (figures.peak_throughput.pages_per_minute, figures.peak_throughput.concurrency) == (43.1, 4)
    # A run without concurrency 1 has no single-page figure, never a zero.
    later = ocr_lines([ocr_level(2, 22.0, 5.2)], {"stop_reason": "max-concurrency"})
    later_view = benchmark_run_from_job(job(later), target(image_input=True))
    [(_later_path, later_benchmark)] = read_ocr_benchmark_files(
        {later_view.benchmark_file_path or "": (later_view.benchmark_file or "").encode()}
    )[0]
    assert ocr_peak_figures(later_benchmark).single_page is None


def test_the_catalog_listing_carries_the_ocr_benchmarks_and_the_cards_figures() -> None:
    view = benchmark_run_from_job(job(ocr_finished_lines()), target(image_input=True))
    path = view.benchmark_file_path or ""
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={path: (view.benchmark_file or "").encode()},
    )
    assert summary["shown_ocr_benchmark_path"] == path
    assert summary["ocr_seconds_per_page"] == 5.1 and summary["ocr_pages_per_minute"] == 43.1
    figures = summary["ocr_benchmarks"][0]["peak_figures"]
    assert figures["single_page"] == {"seconds_p50": 5.1, "workload": OCR_WORKLOAD}
    assert figures["peak_throughput"] == {"pages_per_minute": 43.1, "concurrency": 4, "workload": OCR_WORKLOAD}
    # An OCR file is neither a text generation nor an embeddings benchmark.
    assert summary["benchmarks"] == [] and summary["embedding_benchmarks"] == []
    # The listing recomputes the figures from the stored benchmarks.
    stored = [{key: value for key, value in entry.items() if key != "peak_figures"} for entry in summary["ocr_benchmarks"]]
    listed = listed_ocr_benchmark_figures(stored, path)
    assert listed["ocr_pages_per_minute"] == 43.1 and listed["ocr_benchmarks"][0]["peak_figures"] == figures
    assert listed_ocr_benchmark_figures(stored, None)["ocr_seconds_per_page"] is None


def test_the_job_plan_with_a_cached_file_set_is_the_contract_fixture() -> None:
    """The control plane renders the job plan the inference node's test runs
    (contracts/deployment-plans/job-plan-with-cached-file-set.yaml)."""
    from pathlib import Path

    from control_plane.replica_jobs.plans import (
        JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION,
        ReplicaJobCachedFileSetMount,
        ReplicaJobService,
        render_replica_job_plan,
    )

    fixture = Path(__file__).resolve().parents[5] / "contracts" / "deployment-plans" / "job-plan-with-cached-file-set.yaml"
    expected = "".join(line for line in fixture.read_text().splitlines(keepends=True) if not line.startswith("#"))
    plan = render_replica_job_plan(
        "3b4eaaee-9469-44e5-b644-a604fcb7be4f",
        ReplicaJobService(
            name="load-generator",
            image="platform.registry.onprem.ai/platform/control-plane/load-generator:v5.3.0@sha256:" + "0" * 64,
            command=("--workload", "ocr-pages/1.0.0", "--pages", "/benchmark-files"),
            cached_file_set_mount=ReplicaJobCachedFileSetMount(
                cached_file_set_path="onprem-ai/onprem-ai--olmOCR-bench--pages-200dpi", container_path="/benchmark-files"
            ),
        ),
    )
    assert plan.deployment_plan_format_version == JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION
    assert plan.files["compose.yaml"].decode("utf-8") == expected


def ocr_full_pass(accuracy: bool = True, failed: int = 0) -> dict[str, object]:
    record: dict[str, object] = {
        "type": "full-pass", "concurrency": 4, "window_seconds": 186.0, "requests": 1403, "requests_failed": failed,
        "pages_truncated": 3, "pages_per_minute": 452.6, "accuracy": None, "accuracy_failure": None,
        "first_failure": "page tables/x.jpg: POST http://inference:8080/v1/chat/completions answered HTTP 500: "
        "engine out of memory" if failed else None,
    }
    if accuracy:
        record["accuracy"] = {
            "score": 0.763,
            "groups": [
                {"name": "arxiv_math", "tests": 2927, "score": 0.81},
                {"name": "baseline", "tests": 1394, "score": 0.99},
                {"name": "table_tests", "tests": 1022, "score": 0.72},
            ],
        }
    else:
        record["accuracy_failure"] = (
            "the checker /opt/ocr-checker/score.py exited with status 1: the browser could not be started"
        )
    return record


def ocr_full_pass_lines(passed: dict[str, object]) -> list[str]:
    lines = ocr_finished_lines()
    return [*lines[:-1], json.dumps(passed), lines[-1]]


def test_the_full_pass_record_folds_into_the_ocr_result_with_its_accuracy() -> None:
    [result] = fold_output(job(ocr_full_pass_lines(ocr_full_pass()))).ocr_results
    passed = result.full_pass
    assert passed is not None and (passed.concurrency, passed.requests, passed.requests_failed) == (4, 1403, 0)
    assert (passed.pages_truncated, passed.pages_per_minute) == (3, 452.6)
    assert passed.accuracy is not None and passed.accuracy.score == 0.763
    assert [(group.name, group.tests, group.score) for group in passed.accuracy.groups] == [
        ("arxiv_math", 2927, 0.81),
        ("baseline", 1394, 0.99),
        ("table_tests", 1022, 0.72),
    ]
    assert passed.accuracy_failure is None and passed.first_failure is None
    # A run of the earlier workload, and a run still in its levels, have no full pass.
    assert fold_output(job(ocr_finished_lines())).ocr_results[0].full_pass is None


def test_an_ocr_run_with_a_full_pass_writes_it_into_the_benchmark_file_with_the_accuracy_inside() -> None:
    view = benchmark_run_from_job(job(ocr_full_pass_lines(ocr_full_pass())), target(image_input=True))
    assert view.state == "succeeded" and view.benchmark_file_schema == OCR_FILE_SCHEMA
    document = yaml.safe_load(view.benchmark_file or "")
    assert document["$schema"] == OCR_BENCHMARK_SCHEMA_ID == OCR_BENCHMARK_SCHEMA_IDS_BY_VERSION[(1, 1, 0)]
    [result] = document["results"]
    assert list(result) == ["workload", "stop_reason", "plateau_concurrency", "levels", "full_pass"]
    assert list(result["full_pass"]) == [
        "concurrency", "window_seconds", "requests", "requests_failed", "pages_truncated", "pages_per_minute", "accuracy",
    ]
    assert list(result["full_pass"]["accuracy"]) == ["score", "groups"]
    assert result["full_pass"]["accuracy"]["groups"][0] == {"name": "arxiv_math", "tests": 2927, "score": 0.81}
    validate_ocr_benchmark_document(document, what=view.benchmark_file_path or "")
    [(_path, benchmark)] = read_ocr_benchmark_files(
        {view.benchmark_file_path or "": (view.benchmark_file or "").encode()}
    )[0]
    assert benchmark.results[0].full_pass is not None and benchmark.results[0].full_pass.accuracy is not None
    figures = ocr_peak_figures(benchmark)
    assert figures.accuracy is not None and (figures.accuracy.score, figures.accuracy.workload) == (0.763, OCR_WORKLOAD)


def test_a_checker_that_could_not_score_keeps_the_pass_and_its_reason_in_the_run_only() -> None:
    view = benchmark_run_from_job(job(ocr_full_pass_lines(ocr_full_pass(accuracy=False, failed=2))), target(image_input=True))
    passed = view.results[0].full_pass
    # The levels and the pass's speed stand: the run measured them.
    assert view.state == "succeeded" and passed is not None and passed.accuracy is None
    assert "exited with status 1" in (passed.accuracy_failure or "") and "browser" in (passed.accuracy_failure or "")
    assert passed.requests_failed == 2 and "engine out of memory" in (passed.first_failure or "")
    document = yaml.safe_load(view.benchmark_file or "")
    written = document["results"][0]["full_pass"]
    assert "accuracy" not in written and "accuracy_failure" not in written and "first_failure" not in written
    assert written["requests_failed"] == 2 and written["pages_per_minute"] == 452.6
    validate_ocr_benchmark_document(document, what="benchmarks/x-ocrperfbench.yaml")


def test_an_ocr_benchmark_file_of_version_1_0_0_still_reads_and_has_no_accuracy() -> None:
    view = benchmark_run_from_job(job(ocr_finished_lines()), target(image_input=True))
    document = yaml.safe_load(view.benchmark_file or "")
    document["$schema"] = OCR_BENCHMARK_SCHEMA_IDS_BY_VERSION[(1, 0, 0)]
    document["results"][0]["workload"] = EARLIER_OCR_WORKLOAD
    files = {"benchmarks/2026-11-20-0912Z-ocrperfbench.yaml": yaml.safe_dump(document, sort_keys=False).encode()}
    benchmarks, problems = read_ocr_benchmark_files(files)
    assert problems == []
    figures = ocr_peak_figures(benchmarks[0][1])
    assert figures.single_page is not None and figures.accuracy is None
    # A full pass is not a field of the earlier version.
    document["results"][0]["full_pass"] = {"concurrency": 4, "requests": 1403}
    with pytest.raises(AiDeploySchemaError):
        validate_ocr_benchmark_document(document, what="benchmarks/x-ocrperfbench.yaml")


def test_the_card_carries_the_ocr_accuracy_score_of_the_shown_benchmark() -> None:
    view = benchmark_run_from_job(job(ocr_full_pass_lines(ocr_full_pass())), target(image_input=True))
    path = view.benchmark_file_path or ""
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={path: (view.benchmark_file or "").encode()},
    )
    assert summary["ocr_accuracy_score"] == 0.763
    assert summary["ocr_benchmarks"][0]["peak_figures"]["accuracy"] == {"score": 0.763, "workload": OCR_WORKLOAD}
    stored = [{key: value for key, value in entry.items() if key != "peak_figures"} for entry in summary["ocr_benchmarks"]]
    assert listed_ocr_benchmark_figures(stored, path)["ocr_accuracy_score"] == 0.763
    assert listed_ocr_benchmark_figures(stored, None)["ocr_accuracy_score"] is None
    # A benchmark without a full pass has no score, never a zero.
    earlier = benchmark_run_from_job(job(ocr_finished_lines()), target(image_input=True))
    none = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={earlier.benchmark_file_path or "": (earlier.benchmark_file or "").encode()},
    )
    assert none["ocr_accuracy_score"] is None and none["ocr_seconds_per_page"] == 5.1


def test_a_profiles_ocr_answer_converter_is_its_text_or_none_or_a_reason() -> None:
    from control_plane.replica_benchmarks.domain import (
        MAX_OCR_ANSWER_CONVERTER_BYTES,
        OCR_ANSWER_CONVERTER_PATH,
        OcrAnswerConverterProblem,
        ocr_answer_converter_of,
    )

    assert OCR_ANSWER_CONVERTER_PATH == "benchmarks/ocr-answer-to-markdown.py"
    source = "def to_markdown(answer):\n    return answer\n"
    assert ocr_answer_converter_of({OCR_ANSWER_CONVERTER_PATH: source.encode()}) == source
    assert ocr_answer_converter_of({"benchmarks/2026-11-20-0912Z-ocrperfbench.yaml": b"x"}) is None
    for content, reason in (
        (b"#" * (MAX_OCR_ANSWER_CONVERTER_BYTES + 1), "more than the 65536"),
        (b"\xff\xfe", "not UTF-8"),
        (b"  \n", "is empty"),
    ):
        with pytest.raises(OcrAnswerConverterProblem, match=reason):
            ocr_answer_converter_of({OCR_ANSWER_CONVERTER_PATH: content})
    # The command carries the text only for a workload that makes a full pass.
    command = load_generator_command(target(), [OCR_WORKLOAD], ocr_answer_converter=source)
    assert command[command.index("--ocr-answer-converter-source") + 1] == source
    assert "--ocr-answer-converter-source" not in load_generator_command(
        target(), [EARLIER_OCR_WORKLOAD], ocr_answer_converter=source
    )


async def test_the_checker_reads_a_profiles_ocr_answer_converter() -> None:
    from control_plane.deploy_profile_checks.registry import check_profile

    files = {
        "ai-deploy.yaml": yaml.safe_dump(marker_document(), sort_keys=False).encode(),
        "compose.yaml": yaml.safe_dump(compose_document(), sort_keys=False).encode(),
    }
    path = "benchmarks/ocr-answer-to-markdown.py"

    async def findings(content: bytes | None) -> list:
        profile = dict(files) if content is None else {**files, path: content}
        report = await check_profile(profile, deploy_profile_path="rtx6k/test-model")
        return [problem for problem in report.problems if problem.rule_id == "benchmark.ocr-answer-converter"]

    assert await findings(None) == []
    assert await findings(b"import re\n\ndef to_markdown(answer: str) -> str:\n    return answer\n") == []
    [not_python] = await findings(b"def to_markdown(answer:\n")
    assert not_python.file == path and "not Python" in not_python.message and not_python.line == 1
    [no_function] = await findings(b"def convert(answer):\n    return answer\n")
    assert "defines no function to_markdown" in no_function.message and "to_markdown(answer: str)" in no_function.next_step
    [no_argument] = await findings(b"def to_markdown():\n    return ''\n")
    assert "takes no argument" in no_argument.message
    [too_large] = await findings(b"#" * 70000)
    assert "70000 bytes" in too_large.message


def test_a_profiles_ocr_prompt_is_its_text_or_none_or_a_reason() -> None:
    from control_plane.replica_benchmarks.domain import (
        MAX_OCR_PROMPT_BYTES,
        OCR_PROMPT_PATH,
        OcrPromptProblem,
        ocr_prompt_of,
    )

    assert OCR_PROMPT_PATH == "benchmarks/ocr-prompt.txt"
    prompt = "</s><s><predict_bbox><predict_classes><output_markdown>"
    # The line break at the file's end is the file's, not the prompt's; every other
    # character is sent as written.
    assert ocr_prompt_of({OCR_PROMPT_PATH: (prompt + "\n").encode()}) == prompt
    assert ocr_prompt_of({OCR_PROMPT_PATH: b"  Read the page.\nAnswer in Markdown.\r\n"}) == (
        "  Read the page.\nAnswer in Markdown."
    )
    assert ocr_prompt_of({"benchmarks/ocr-answer-to-markdown.py": b"x"}) is None
    for content, reason in (
        (b"x" * (MAX_OCR_PROMPT_BYTES + 1), "more than the 4096"),
        (b"\xff\xfe", "not UTF-8"),
        (b" \n\n", "is empty"),
        (b"OCR:\x00", "NUL character"),
    ):
        with pytest.raises(OcrPromptProblem, match=reason) as refused:
            ocr_prompt_of({OCR_PROMPT_PATH: content})
        assert "deploy the profile again" in str(refused.value)
    # The command carries the prompt only for a current workload: an earlier one runs an
    # image that does not know the flag.
    command = load_generator_command(target(), [OCR_WORKLOAD], ocr_prompt=prompt)
    assert command[command.index("--ocr-prompt") + 1] == prompt
    assert "--ocr-prompt" not in load_generator_command(target(), [EARLIER_OCR_WORKLOAD], ocr_prompt=prompt)
    assert "--ocr-prompt" not in load_generator_command(target(), [OCR_WORKLOAD])


async def test_the_checker_reads_a_profiles_ocr_prompt() -> None:
    from control_plane.deploy_profile_checks.registry import check_profile

    files = {
        "ai-deploy.yaml": yaml.safe_dump(marker_document(), sort_keys=False).encode(),
        "compose.yaml": yaml.safe_dump(compose_document(), sort_keys=False).encode(),
    }
    path = "benchmarks/ocr-prompt.txt"

    async def findings(content: bytes | None) -> list:
        profile = dict(files) if content is None else {**files, path: content}
        report = await check_profile(profile, deploy_profile_path="rtx6k/test-model")
        return [problem for problem in report.problems if problem.rule_id.startswith("benchmark.")]

    assert await findings(None) == []
    assert await findings(b"<predict_classes><output_markdown>\n") == []
    [too_long] = await findings(b"x" * 5000)
    assert too_long.rule_id == "benchmark.ocr-prompt" and too_long.severity == "warning"
    assert too_long.file == path and "5000 bytes" in too_long.message and "4 KiB" in too_long.next_step
    [empty] = await findings(b"\n")
    assert "is empty" in empty.message and "remove the file" in empty.next_step


def test_an_ocr_run_names_the_prompt_it_sent_and_the_benchmark_file_does_not() -> None:
    """The profile holds the prompt; a run answers which text it sent, so a person can see
    whether a run used the file as it is now or as it was deployed."""
    prompt = "</s><s><predict_bbox><predict_classes><output_markdown>"
    lines = ocr_finished_lines()
    start = json.loads(lines[0])
    start["prompt"] = prompt
    view = benchmark_run_from_job(job([json.dumps(start), *lines[1:]]), target(image_input=True))
    assert view.results[0].prompt == prompt
    document = yaml.safe_load(view.benchmark_file or "")
    assert "prompt" not in document["results"][0]
    validate_ocr_benchmark_document(document, what=view.benchmark_file_path or "")
    # A run that sent the page image alone names none.
    assert benchmark_run_from_job(job(ocr_finished_lines()), target(image_input=True)).results[0].prompt is None
