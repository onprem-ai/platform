"""The agentic benchmark files of a deploy profile: read and checked against their schema,
their figures computed from the task lines (passed attempts and outcomes, the cost of a
solved task, pass rates per benchmark and per task group, the suite's radar axes, the
agents that ran at once), the check of the task lines against tasks_total and
attempts_per_task, and their place in the catalog listing next to the performance
benchmarks (the method: the onprem-ai/model-benchmarks repository, accuracy/agentic/)."""

from pathlib import Path

import pytest
import yaml

from control_plane.ai_deploy_profiles import deployment_profile_summary, parse_ai_deploy_profile
from control_plane.ai_deploy_schema import (
    AGENTIC_BENCHMARK_SCHEMA_ID,
    BENCHMARK_SCHEMA_ID,
    bundled_schema,
)
from control_plane.deploy_profile_benchmarks import (
    agentic_benchmark_figures,
    listed_agentic_benchmark_figures,
    read_agentic_benchmark_files,
    read_benchmark_files,
    read_embedding_benchmark_files,
    read_ocr_benchmark_files,
)
from tests.control_plane.test_ai_deploy_profiles import compose_document, marker_document

FIXTURE = Path(__file__).parent.parent / "fixtures" / "agentic-benchmarks" / "2026-11-27-2122Z-agentbench-coding.yaml"
PATH = f"benchmarks/{FIXTURE.name}"


def fixture_document() -> dict:
    return yaml.safe_load(FIXTURE.read_text())


def as_file(document: dict) -> bytes:
    return yaml.safe_dump(document, sort_keys=False).encode()


def test_the_agentic_benchmark_schema_is_bundled_and_takes_the_benchmark_subject() -> None:
    agentic = bundled_schema(AGENTIC_BENCHMARK_SCHEMA_ID)
    text = bundled_schema(BENCHMARK_SCHEMA_ID)
    assert agentic is not None and text is not None and agentic["$id"] == AGENTIC_BENCHMARK_SCHEMA_ID
    assert agentic["properties"]["subject"]["$ref"] == f"{BENCHMARK_SCHEMA_ID}#/properties/subject"
    for field in ("measured_by", "journal"):
        assert agentic["properties"][field]["type"] == text["properties"][field]["type"], field


def test_a_valid_file_reads_and_is_no_other_kind_of_benchmark() -> None:
    files = {PATH: FIXTURE.read_bytes()}
    benchmarks, problems = read_agentic_benchmark_files(files)
    assert problems == []
    [(path, benchmark)] = benchmarks
    assert path == PATH and benchmark.suite == "coding"
    assert [result.benchmark for result in benchmark.results] == [
        "terminal-bench-subset40/1.0.0",
        "swe-bench-verified-mini/1.0.0",
        "aider-polyglot-pass1/1.0.0",
    ]
    # An agentic file is neither a text generation, an embeddings nor an OCR benchmark,
    # and none of their readers reports it as broken.
    assert read_benchmark_files(files) == ([], [])
    assert read_embedding_benchmark_files(files) == ([], [])
    assert read_ocr_benchmark_files(files) == ([], [])


def test_a_file_that_breaks_the_schema_is_reported_with_its_path_and_reason() -> None:
    document = fixture_document()
    document["results"][0]["tasks"][0]["outcome"] = "many"
    del document["run"]["concurrency"]["replica_agents_observed_max"]
    benchmarks, problems = read_agentic_benchmark_files({PATH: as_file(document)})
    assert benchmarks == []
    [problem] = problems
    assert problem.path == PATH
    assert "results[0].tasks[0].outcome" in problem.reason and "'many'" in problem.reason
    assert "replica_agents_observed_max" in problem.reason


def test_a_file_that_writes_a_figure_derived_from_its_task_lines_is_refused() -> None:
    # The file holds the measurements only; the control plane computes the figures.
    for field, value in (("passed", 2), ("outcomes", {"passed": 2}), ("efficiency", {})):
        document = fixture_document()
        document["results"][0][field] = value
        [problem] = read_agentic_benchmark_files({PATH: as_file(document)})[1]
        assert field in problem.reason, field
    document = fixture_document()
    document["run"]["concurrency"]["agents_observed_max"] = 10
    [problem] = read_agentic_benchmark_files({PATH: as_file(document)})[1]
    assert "agents_observed_max" in problem.reason


def test_the_checker_names_a_broken_agentic_file() -> None:
    from control_plane.deploy_profile_checks.rules.marker import benchmark_files_match_their_schema

    document = fixture_document()
    document["suite"] = "kitchen"

    class Profile:
        whole_profile = True
        files = {PATH: as_file(document)}

    [problem] = benchmark_files_match_their_schema(Profile(), None)  # type: ignore[arg-type]
    assert problem.rule_id == "benchmark.file-schema" and problem.file == PATH
    assert "suite" in problem.message and "agentic-benchmark.schema.json" in (problem.next_step or "")


def test_the_figures_count_passed_attempts_per_benchmark_and_per_task_group() -> None:
    [(_path, benchmark)] = read_agentic_benchmark_files({PATH: FIXTURE.read_bytes()})[0]
    terminal, swe, aider = agentic_benchmark_figures(benchmark).results
    assert (terminal.passed, terminal.tasks_total, terminal.attempts_per_task, terminal.pass_rate) == (24, 40, 1, 0.6)
    assert terminal.grouped_by == "category"
    # Every task group of the file, by name, with its own counts.
    assert len(terminal.groups) == 13
    assert [(group.group, group.passed, group.tasks_total) for group in terminal.groups][:3] == [
        ("data-processing", 2, 2),
        ("data-querying", 1, 1),
        ("data-science", 1, 2),
    ]
    assert [(group.group, group.passed, group.tasks_total, group.pass_rate) for group in swe.groups] == [
        ("django", 3, 4, 0.75)
    ]
    assert aider.display_name == "Aider Polyglot (pass@1)"
    assert [(group.label, group.passed, group.tasks_total, group.pass_rate) for group in aider.groups] == [
        ("Aider Polyglot (pass@1): cpp", 2, 4, 0.5)
    ]


TERMINAL_BENCH_CATEGORIES = {
    "software-engineering": "Software engineering",
    "debugging": "Software engineering",
    "games": "Software engineering",
    "data-processing": "Data processing",
    "data-querying": "Data processing",
    "file-operations": "Data processing",
    "data-science": "Data science & ML",
    "model-training": "Data science & ML",
    "scientific-computing": "Science & math",
    "mathematics": "Science & math",
    "security": "Systems & security",
    "system-administration": "Systems & security",
    "personal-assistant": "Systems & security",
}


def test_terminal_bench_has_one_radar_of_its_five_groups_that_takes_every_category() -> None:
    [(_path, benchmark)] = read_agentic_benchmark_files({PATH: FIXTURE.read_bytes()})[0]
    terminal = agentic_benchmark_figures(benchmark).results[0]
    # All 13 categories of the run map into the five groups, each into exactly one.
    assert {group.group for group in terminal.groups} == set(TERMINAL_BENCH_CATEGORIES)
    axes = terminal.radar_axes
    assert [axis.group for axis in axes] == [
        "Software engineering", "Data processing", "Data science & ML", "Science & math", "Systems & security",
    ]
    for axis in axes:
        assert all(TERMINAL_BENCH_CATEGORIES[name] == axis.group for name in axis.task_groups), axis.group
    assert sorted(name for axis in axes for name in axis.task_groups) == sorted(TERMINAL_BENCH_CATEGORIES)
    # Each axis carries n: its passed attempts of its tasks, and they add up to the 40.
    assert [(axis.passed, axis.tasks_total) for axis in axes] == [(9, 15), (3, 7), (2, 4), (5, 8), (5, 6)]
    assert sum(axis.tasks_total for axis in axes) == terminal.tasks_total == 40
    assert sum(axis.passed for axis in axes) == terminal.passed == 24
    assert axes[0].label == "Terminal-Bench (40-task subset): Software engineering"


def test_a_category_outside_the_radar_groups_is_its_own_axis_and_a_check_problem() -> None:
    from control_plane.deploy_profile_checks.rules.marker import agentic_task_groups_are_in_a_radar_group

    document = fixture_document()
    document["results"][0]["tasks"][0]["group"] = "quantum-gardening"
    terminal = figures_of(document).results[0]
    # Never dropped, never "other": the category is an axis of its own beside the five.
    assert [axis.group for axis in terminal.radar_axes][-1] == "quantum-gardening"
    assert sum(axis.tasks_total for axis in terminal.radar_axes) == 40

    class Profile:
        whole_profile = True
        files = {PATH: as_file(document)}

    [problem] = agentic_task_groups_are_in_a_radar_group(Profile(), None)  # type: ignore[arg-type]
    assert problem.rule_id == "benchmark.agentic-task-groups" and problem.file == PATH
    assert "'quantum-gardening'" in problem.message and "terminal-bench-subset40/1.0.0" in problem.message

    class Clean:
        whole_profile = True
        files = {PATH: FIXTURE.read_bytes()}

    assert agentic_task_groups_are_in_a_radar_group(Clean(), None) == []  # type: ignore[arg-type]


def test_a_benchmark_without_radar_groups_has_one_axis_per_task_group_from_three_on() -> None:
    document = fixture_document()
    aider_tasks = document["results"][2]["tasks"]
    for task, language in zip(aider_tasks, ("cpp", "go", "java", "python"), strict=True):
        task["group"] = language
    aider = figures_of(document).results[2]
    assert [(axis.group, axis.task_groups, axis.passed, axis.tasks_total) for axis in aider.radar_axes] == [
        (group.group, [group.group], group.passed, 1) for group in aider.groups
    ]
    assert len(aider.radar_axes) == 4
    # With two groups a radar is a line: none, and the groups stay in the figures.
    for task, language in zip(aider_tasks, ("cpp", "cpp", "go", "go"), strict=True):
        task["group"] = language
    aider = figures_of(document).results[2]
    assert aider.radar_axes == [] and [group.group for group in aider.groups] == ["cpp", "go"]


def test_a_benchmark_without_task_groups_has_no_radar() -> None:
    document = fixture_document()
    for result in document["results"]:
        result.pop("grouped_by", None)
        for task in result["tasks"]:
            task.pop("group", None)
    figures = figures_of(document)
    assert all(result.groups == [] and result.radar_axes == [] and result.grouped_by is None for result in figures.results)


def test_the_catalog_listing_carries_the_agentic_benchmarks_and_the_shown_results_per_suite() -> None:
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={PATH: FIXTURE.read_bytes()},
    )
    [listed] = summary["agentic_benchmarks"]
    assert listed["path"] == PATH and listed["suite"] == "coding"
    assert listed["figures"]["results"][1]["pass_rate"] == 0.75
    assert len(listed["figures"]["results"][0]["radar_axes"]) == 5
    assert len(listed["results"][2]["tasks"]) == 4
    assert summary["shown_agentic_results_by_suite"] == {
        "coding": [
            {"benchmark": "terminal-bench-subset40/1.0.0", "path": PATH},
            {"benchmark": "swe-bench-verified-mini/1.0.0", "path": PATH},
            {"benchmark": "aider-polyglot-pass1/1.0.0", "path": PATH},
        ]
    }
    assert summary["benchmarks"] == [] and summary["ocr_benchmarks"] == []
    # The listing recomputes the figures from the stored files.
    stored = [{key: value for key, value in entry.items() if key != "figures"} for entry in summary["agentic_benchmarks"]]
    recomputed = listed_agentic_benchmark_figures(stored, summary["tested_on"])
    assert recomputed["agentic_benchmarks"][0]["figures"] == listed["figures"]
    assert recomputed["shown_agentic_results_by_suite"] == summary["shown_agentic_results_by_suite"]


def test_a_profile_without_agentic_benchmarks_lists_none() -> None:
    summary = deployment_profile_summary(
        "rtx6k/test-model", parse_ai_deploy_profile(marker_document()), compose_document(), profile_file_bytes={}
    )
    assert summary["agentic_benchmarks"] == [] and summary["shown_agentic_results_by_suite"] == {}


def with_four_terminal_bench_tasks(document: dict) -> dict:
    """The fixture with its Terminal-Bench result cut to its first four task lines, for
    the tests that set each line's values."""
    terminal = document["results"][0]
    terminal["tasks"] = terminal["tasks"][:4]
    terminal["tasks_total"] = 4
    return document


def figures_of(document: dict):
    [(_path, benchmark)] = read_agentic_benchmark_files({PATH: as_file(document)})[0]
    return agentic_benchmark_figures(benchmark)


def test_the_outcomes_and_the_wall_time_are_computed_from_the_task_lines() -> None:
    terminal, swe, aider = figures_of(with_four_terminal_bench_tasks(fixture_document())).results
    assert terminal.task_lines == 4
    assert terminal.outcomes.model_dump() == {
        "passed": 2, "wrong_answer": 0, "timeout": 2, "context_exceeded": 0,
        "tool_call_parse_error": 0, "compile_error": 0, "harness_error": 0,
    }
    assert (swe.outcomes.passed, swe.outcomes.wrong_answer) == (3, 1)
    assert (aider.outcomes.passed, aider.outcomes.compile_error) == (2, 2)
    # duration.finished_at minus duration.started_at.
    assert terminal.wall_seconds == 8098.0


def test_a_measurement_is_a_mean_over_the_lines_that_have_it_with_their_count() -> None:
    document = with_four_terminal_bench_tasks(fixture_document())
    tasks = document["results"][0]["tasks"]
    for task, (tokens, calls) in zip(tasks, ((1000, 10), (3000, None), (None, 30), (2000, 20)), strict=True):
        task["input_tokens"] = tokens
        task["model_calls"] = calls
        task["reasoning_tokens"] = None
        task["started_at"], task["finished_at"] = "2026-11-27T21:00:00Z", "2026-11-27T21:10:00Z"
    tasks[0]["engine_queue_seconds"] = 12.5
    efficiency = figures_of(document).results[0].efficiency
    # Two lines passed: the cost of a solved task is the total over 2.
    assert efficiency.input_tokens.model_dump() == {
        "per_task": 2000.0, "tasks_counted": 3, "passed_counted": 2, "total": 6000.0, "total_per_passed": 3000.0,
    }
    assert (efficiency.model_calls.per_task, efficiency.model_calls.tasks_counted) == (20.0, 3)
    # A value no line has is absent, never 0.
    assert efficiency.reasoning_tokens.model_dump() == {
        "per_task": None, "tasks_counted": 0, "passed_counted": 0, "total": None, "total_per_passed": None,
    }
    assert (efficiency.engine_queue_seconds.total, efficiency.engine_queue_seconds.tasks_counted) == (12.5, 1)
    # finished_at minus started_at of each attempt.
    assert (efficiency.trial_seconds.per_task, efficiency.trial_seconds.tasks_counted) == (600.0, 4)


def test_without_a_passed_attempt_the_cost_per_solved_task_is_absent() -> None:
    document = with_four_terminal_bench_tasks(fixture_document())
    for task in document["results"][0]["tasks"]:
        task["outcome"] = "timeout"
    result = figures_of(document).results[0]
    assert (result.passed, result.pass_rate) == (0, 0.0)
    assert result.efficiency.input_tokens.total is not None
    assert result.efficiency.input_tokens.total_per_passed is None
    assert result.efficiency.agent_seconds.total_per_passed is None


def test_the_agents_of_the_run_that_ran_at_once_are_counted_from_the_task_times() -> None:
    document = with_four_terminal_bench_tasks(fixture_document())
    times = [
        # Two overlapping attempts in the first benchmark...
        ("2026-11-27T21:00:00Z", "2026-11-27T21:10:00Z"),
        ("2026-11-27T21:05:00Z", "2026-11-27T21:20:00Z"),
        # ...one that starts the moment the first ends (not beside it)...
        ("2026-11-27T21:10:00Z", "2026-11-27T21:12:00Z"),
        ("2026-11-27T22:00:00Z", "2026-11-27T22:01:00Z"),
    ]
    for task, (started, finished) in zip(document["results"][0]["tasks"], times, strict=True):
        task["started_at"], task["finished_at"] = started, finished
    # ...and a whole benchmark later, apart from them.
    for result in document["results"][1:]:
        for task in result["tasks"]:
            task["started_at"], task["finished_at"] = "2026-11-28T09:00:00Z", "2026-11-28T09:30:00Z"
    # The second and third benchmark's 8 attempts ran together.
    assert figures_of(document).agents_observed_max == 8
    for result in document["results"][1:]:
        for index, task in enumerate(result["tasks"]):
            task["started_at"], task["finished_at"] = f"2026-11-28T0{index}:00:00Z", f"2026-11-28T0{index}:30:00Z"
    # Now at most two of the first benchmark's attempts overlap, or one of each later
    # benchmark at a time.
    assert figures_of(document).agents_observed_max == 2


def test_the_task_lines_are_checked_against_tasks_total_and_attempts_per_task() -> None:
    from control_plane.deploy_profile_checks.rules.marker import agentic_benchmark_results_have_one_line_per_attempt

    def problems_of(document: dict) -> list[str]:
        class Profile:
            whole_profile = True
            files = {PATH: as_file(document)}

        found = agentic_benchmark_results_have_one_line_per_attempt(Profile(), None)  # type: ignore[arg-type]
        assert all(problem.rule_id == "benchmark.agentic-task-lines" and problem.file == PATH for problem in found)
        return [problem.message for problem in found]

    assert problems_of(fixture_document()) == []
    document = with_four_terminal_bench_tasks(fixture_document())
    tasks = document["results"][0]["tasks"]
    tasks.pop()  # one task without a line
    tasks.append({**tasks[0], "attempt": 2})  # an attempt beyond attempts_per_task
    tasks.append(dict(tasks[1]))  # an attempt written twice
    messages = problems_of(document)
    assert messages == [
        "terminal-bench-subset40/1.0.0: 1 of its 4 tasks have no line",
        f"terminal-bench-subset40/1.0.0: task {tasks[0]['task']} has a line for attempt 2, beyond its 1 attempts",
        f"terminal-bench-subset40/1.0.0: task {tasks[1]['task']} has more than one line for attempt 1",
    ]
    document = fixture_document()
    document["results"][1]["tasks_total"] = 3
    assert problems_of(document) == ["swe-bench-verified-mini/1.0.0: it has lines for 4 tasks, more than its 3 tasks"]
    document = fixture_document()
    document["results"][2]["attempts_per_task"] = 2
    messages = problems_of(document)
    assert len(messages) == 4 and all("has no line for attempt 2" in message for message in messages)


def test_swe_bench_polyglot_has_a_radar_of_its_five_languages() -> None:
    document = fixture_document()
    swe = document["results"][1]
    swe["benchmark"] = "swe-bench-polyglot60/1.0.0"
    swe["grouped_by"] = "language"
    template = swe["tasks"][0]
    languages = ("python", "javascript", "rust", "go", "java")
    swe["tasks"] = [
        {**template, "task": f"{language}-{index}", "group": language, "outcome": "passed" if index < 6 else "wrong_answer"}
        for language in languages
        for index in range(12)
    ]
    swe["tasks_total"] = 60
    result = figures_of(document).results[1]
    assert result.display_name == "SWE-bench polyglot (60)"
    assert [(axis.group, axis.passed, axis.tasks_total) for axis in result.radar_axes] == [
        ("go", 6, 12), ("java", 6, 12), ("javascript", 6, 12), ("python", 6, 12), ("rust", 6, 12),
    ]
    assert (result.passed, result.pass_rate) == (30, 0.5)


def test_an_agentic_benchmark_file_is_never_reported_as_a_format_of_a_later_release() -> None:
    from control_plane.ai_deploy_profiles import benchmark_file_schema_of_a_later_release
    from control_plane.ai_deploy_schema import BENCHMARK_SCHEMA_IDS_BY_KIND, benchmark_schema_of_a_later_release
    from control_plane.deploy_profile_checks.rules.marker import (
        benchmark_files_match_their_schema,
        benchmark_files_of_a_later_release,
    )

    # This release reads the kind, so its own files are its own format.
    assert BENCHMARK_SCHEMA_IDS_BY_KIND["agentic-benchmark"] == {(1, 0, 0): AGENTIC_BENCHMARK_SCHEMA_ID}
    assert benchmark_schema_of_a_later_release(fixture_document()) is None
    assert benchmark_file_schema_of_a_later_release(FIXTURE.read_bytes()) is None

    class Profile:
        whole_profile = True
        files = {PATH: FIXTURE.read_bytes()}

    assert benchmark_files_of_a_later_release(Profile(), None) == []  # type: ignore[arg-type]
    assert benchmark_files_match_their_schema(Profile(), None) == []  # type: ignore[arg-type]
    assert read_benchmark_files(Profile.files) == ([], [])


def test_an_agentic_benchmark_file_of_a_newer_version_is_read_or_named_as_a_later_release() -> None:
    from control_plane.deploy_profile_checks.rules.marker import benchmark_files_of_a_later_release

    def checked(document: dict) -> tuple[list, list[str]]:
        class Profile:
            whole_profile = True
            files = {PATH: as_file(document)}

        problems = benchmark_files_of_a_later_release(Profile(), None)  # type: ignore[arg-type]
        return read_agentic_benchmark_files(Profile.files)[0], [problem.message for problem in problems]

    # A newer minor version is read with 1.0.0, without the field 1.0.0 does not define.
    newer_minor = fixture_document()
    newer_minor["$schema"] = AGENTIC_BENCHMARK_SCHEMA_ID.replace("v1.0.0", "v1.1.0")
    newer_minor["run"]["energy_joules"] = 12.5
    read, messages = checked(newer_minor)
    assert len(read) == 1 and read[0][1].suite == "coding"
    [message] = messages
    assert "version 1.1.0" in message and "run.energy_joules" in message

    # A newer major version cannot be read here: a hint that names it, never a warning.
    newer_major = fixture_document()
    newer_major["$schema"] = AGENTIC_BENCHMARK_SCHEMA_ID.replace("v1.0.0", "v2.0.0")
    read, messages = checked(newer_major)
    assert read == []
    [message] = messages
    assert "a format of a later release" in message and "v2.0.0/agentic-benchmark.schema.json" in message


def test_the_cost_per_solved_task_is_taken_over_the_same_lines_as_its_total() -> None:
    document = with_four_terminal_bench_tasks(fixture_document())
    tasks = document["results"][0]["tasks"]
    # The four lines: timeout, passed, timeout, passed. The first passed one lacks tokens.
    assert [task["outcome"] for task in tasks] == ["timeout", "passed", "timeout", "passed"]
    for task, tokens in zip(tasks, (1000, None, 3000, 2000), strict=True):
        task["input_tokens"] = tokens
    tokens = figures_of(document).results[0].efficiency.input_tokens
    # Counted: three lines, one of them passed. The passed line without tokens neither
    # adds to the total nor divides it: 6000 over 1 solved task, not over 2.
    assert (tokens.tasks_counted, tokens.passed_counted, tokens.total) == (3, 1, 6000.0)
    assert tokens.total_per_passed == 6000.0


def test_the_total_is_unrounded_and_the_cost_per_solved_task_is_exact() -> None:
    document = with_four_terminal_bench_tasks(fixture_document())
    for task, seconds in zip(document["results"][0]["tasks"], (100.3, 200.25, 300.1, 400.45), strict=True):
        task["agent_seconds"] = seconds
    seconds = figures_of(document).results[0].efficiency.agent_seconds
    # Not rounded to whole seconds: 1001.1, and exactly that over the 2 solved tasks.
    assert seconds.total == pytest.approx(1001.1, abs=1e-9)
    assert seconds.total_per_passed == pytest.approx(500.55, abs=1e-9)


def test_a_missing_task_line_counts_as_not_passed_and_marks_the_result_incomplete() -> None:
    document = with_four_terminal_bench_tasks(fixture_document())
    complete = figures_of(document).results[0]
    assert (complete.task_lines_expected, complete.task_lines, complete.attempts_without_line) == (4, 4, 0)
    passed_line = next(task for task in document["results"][0]["tasks"] if task["outcome"] == "passed")
    document["results"][0]["tasks"].remove(passed_line)
    terminal = figures_of(document).results[0]
    assert (terminal.task_lines_expected, terminal.task_lines, terminal.attempts_without_line) == (4, 3, 1)
    # The pass rate stays over tasks_total x attempts_per_task.
    assert (terminal.passed, terminal.pass_rate) == (1, 0.25)
    document = fixture_document()
    document["results"][2]["attempts_per_task"] = 2
    aider = figures_of(document).results[2]
    assert (aider.task_lines_expected, aider.attempts_without_line) == (8, 4)


def test_a_task_without_a_group_stays_in_the_totals_and_is_counted() -> None:
    document = fixture_document()
    document["results"][0]["tasks"][0].pop("group")
    terminal = figures_of(document).results[0]
    assert terminal.tasks_without_group == 1
    assert (terminal.tasks_total, terminal.task_lines) == (40, 40)
    assert sum(axis.tasks_total for axis in terminal.radar_axes) == 39
    assert figures_of(fixture_document()).results[0].tasks_without_group == 0


def test_the_listing_carries_the_checker_problems_beside_the_figures() -> None:
    from control_plane.deploy_profile_checks.rules.marker import (
        agentic_benchmark_results_have_one_line_per_attempt,
        agentic_task_groups_are_in_a_radar_group,
    )

    document = fixture_document()
    document["results"][0]["tasks"][0]["group"] = "quantum-gardening"
    document["results"][1]["tasks"].pop()
    checked_files = {PATH: as_file(document)}
    summary = deployment_profile_summary(
        "rtx6k/test-model", parse_ai_deploy_profile(marker_document()), compose_document(), profile_file_bytes=checked_files
    )
    listed = summary["agentic_benchmarks"][0]["figures"]["problems"]

    class Profile:
        whole_profile = True
        files = checked_files
    checked = [
        *agentic_benchmark_results_have_one_line_per_attempt(Profile(), None),  # type: ignore[arg-type]
        *agentic_task_groups_are_in_a_radar_group(Profile(), None),  # type: ignore[arg-type]
    ]
    # The same problems, in the same words, as the checker reports.
    assert sorted((problem["rule_id"], problem["message"]) for problem in listed) == sorted(
        (problem.rule_id, problem.message) for problem in checked
    )
    assert {problem["rule_id"] for problem in listed} == {"benchmark.agentic-task-lines", "benchmark.agentic-task-groups"}
    assert summary["agentic_benchmarks"][0]["figures"]["results"][1]["attempts_without_line"] == 1


LATER_PATH = "benchmarks/2026-11-29-1419Z-agentbench-coding.yaml"


def polyglot_only_document(measured_on: str = "2026-11-29T14:19:00Z") -> dict:
    """A later run of the coding suite that holds only SWE-bench polyglot, built from the
    fixture's SWE-bench Verified Mini result."""
    document = fixture_document()
    document["measured_on"] = measured_on
    swe = document["results"][1]
    swe["benchmark"] = "swe-bench-polyglot60/1.0.0"
    document["results"] = [swe]
    return document


def shown_results(files: dict[str, bytes], qualified: list[str]) -> list[dict[str, str]]:
    from control_plane.deploy_profile_benchmarks import shown_agentic_results_by_suite

    benchmarks, problems = read_agentic_benchmark_files(files)
    assert problems == []
    return shown_agentic_results_by_suite(benchmarks, qualified)["coding"]


def test_a_later_run_with_one_benchmark_keeps_the_other_benchmarks_of_the_earlier_run() -> None:
    files = {PATH: FIXTURE.read_bytes(), LATER_PATH: as_file(polyglot_only_document())}
    assert shown_results(files, ["nvidia-rtx-pro-6000-blackwell"]) == [
        {"benchmark": "swe-bench-polyglot60/1.0.0", "path": LATER_PATH},
        {"benchmark": "terminal-bench-subset40/1.0.0", "path": PATH},
        {"benchmark": "swe-bench-verified-mini/1.0.0", "path": PATH},
        {"benchmark": "aider-polyglot-pass1/1.0.0", "path": PATH},
    ]


def test_a_later_run_of_the_same_benchmark_replaces_it_also_in_a_newer_version() -> None:
    later = fixture_document()
    later["measured_on"] = "2026-11-29T14:19:00Z"
    later["results"] = [later["results"][0]]
    later["results"][0]["benchmark"] = "terminal-bench-subset40/1.1.0"
    files = {PATH: FIXTURE.read_bytes(), LATER_PATH: as_file(later)}
    assert shown_results(files, ["nvidia-rtx-pro-6000-blackwell"]) == [
        {"benchmark": "terminal-bench-subset40/1.1.0", "path": LATER_PATH},
        {"benchmark": "swe-bench-verified-mini/1.0.0", "path": PATH},
        {"benchmark": "aider-polyglot-pass1/1.0.0", "path": PATH},
    ]


def test_a_result_on_the_qualified_gpus_is_shown_before_a_newer_one_on_other_gpus() -> None:
    later = fixture_document()
    later["measured_on"] = "2026-11-29T14:19:00Z"
    later["subject"]["hardware"]["gpu"]["product"] = "nvidia-h200"
    files = {PATH: FIXTURE.read_bytes(), LATER_PATH: as_file(later)}
    assert {entry["path"] for entry in shown_results(files, ["nvidia-rtx-pro-6000-blackwell"])} == {PATH}
    # Without a result on the qualified GPUs, the newest one at all.
    assert {entry["path"] for entry in shown_results(files, ["nvidia-b200"])} == {LATER_PATH}


def test_the_listing_answers_the_shown_results_for_a_summary_stored_before_them() -> None:
    summary = deployment_profile_summary(
        "rtx6k/test-model",
        parse_ai_deploy_profile(marker_document()),
        compose_document(),
        profile_file_bytes={PATH: FIXTURE.read_bytes(), LATER_PATH: as_file(polyglot_only_document())},
    )
    stored = [{key: value for key, value in entry.items() if key != "figures"} for entry in summary["agentic_benchmarks"]]
    recomputed = listed_agentic_benchmark_figures(stored, summary["tested_on"])
    assert recomputed["shown_agentic_results_by_suite"]["coding"][0] == {
        "benchmark": "swe-bench-polyglot60/1.0.0",
        "path": LATER_PATH,
    }
    assert len(recomputed["shown_agentic_results_by_suite"]["coding"]) == 4
