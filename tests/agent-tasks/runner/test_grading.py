"""Run with: uv run --no-project --with pytest --with pyyaml --python 3.13 pytest tests/agent-tasks"""

import dataclasses
import inspect
import re
from pathlib import Path

import checks
import pytest
import results
import run
from grading import Names, Number, Text, about, grade, numbers_in, spanning
from machines import Machines


@pytest.mark.parametrize(
    ("answer", "number"),
    [
        ("4,776,767 tokens", 4776767),
        ("4’776’767 tokens", 4776767),
        ("4\u202f776\u202f767 tokens", 4776767),
        ("about 4.78 M tokens", 4.78e6),
        ("4.3 kWh", 4300),
        ("40 GiB per GPU", 40 * 2**30),
        ("0.5 of 95.6 GiB", 2**29),
        ("0.5 / 95.6 GiB", 2**29),
        ("five replicas", 5),
        ("it happened once", 1),
    ],
)
def test_a_number_is_read_as_people_write_it(answer: str, number: float) -> None:
    assert any(abs(found - number) < 1e-6 * number for found in numbers_in(answer))


def test_a_list_of_years_and_days_is_not_one_number() -> None:
    assert numbers_in("1, 2, 300") == {1, 2, 300}


def test_a_profile_counts_by_its_last_part_only_when_that_is_unique() -> None:
    alone = Names(["h200/model-a"], ["rtx/model-b"])
    assert grade("It is `model-a`.", [alone])[0] == "right"
    both = Names(["h200/model-a"], ["rtx/model-a"])
    assert grade("It is model-a.", [both])[0] == "wrong"


def test_a_longer_name_does_not_name_the_shorter_one() -> None:
    facts = [Names(["h200/flux-fp8"], ["h200/flux-fp8-2k"])]
    assert grade("Only h200/flux-fp8-2k.", facts)[0] == "wrong"
    assert grade("Only h200/flux-fp8.", facts)[0] == "right"


def test_an_extra_name_is_left_to_a_person() -> None:
    facts = [Names(["h200/a"], ["h200/b"])]
    assert grade("h200/a; not h200/b, it has two GPUs", facts) == ("read", ["also names h200/b"])


def test_an_id_counts_by_its_first_characters() -> None:
    first, second = "6c6a2ffb-0167-44e6-bd84-8a9959d09168", "6c6a2ffb-1167-44e6-bd84-8a9959d09168"
    assert grade("Replica 6c6a2ffb failed", [Names([first])])[0] == "right"
    assert grade("Replica 6c6a2ffb failed", [Names([first, second])])[0] == "wrong"


def test_a_fact_that_may_be_denied_is_left_to_a_person() -> None:
    facts = [Text("edited", ["edited"], ["not edited"])]
    assert grade("It was edited at deploy.", facts)[0] == "right"
    assert grade("It was not edited.", facts)[0] == "read"


def test_a_missing_number_says_which() -> None:
    assert grade("I do not know", [about("tokens", 1000)]) == ("wrong", ["tokens: no number is 990 to 1010"])
    assert grade("4 of them", [Number("services", 5, 5)])[1] == ["services: no number is 5"]


def test_a_figure_may_move_while_the_agent_works() -> None:
    before = [Number("celsius", 30, 38), Names(["gpu-a"])]
    after = [Number("celsius", 50, 58), Names(["gpu-a"])]
    assert spanning(before, after) == [Number("celsius", 30, 58), Names(["gpu-a"])]


def test_every_task_file_loads() -> None:
    assert run.load_tasks()


def test_the_page_is_written_from_the_tasks_and_the_measurements() -> None:
    assert results.PAGE.read_text() == results.page(run.load_tasks(), results.load())


def test_every_measurement_belongs_to_a_task() -> None:
    ids = {task.id for task in run.load_tasks()}
    assert {one.task for one in results.load()} <= ids


def test_a_source_in_this_repository_exists() -> None:
    root = results.HERE.parents[1]
    sources = [one for task in run.load_tasks() for one in task.source.split(", ")]
    files = [source for source in sources if source != "a user" and "://" not in source]
    assert files
    for source in files:
        path, _, scenario = source.partition("#")
        assert (root / path).is_file(), source
        assert scenario in (root / path).read_text(), source


def test_the_machines_of_a_task_have_a_state_that_is_built() -> None:
    script = (results.HERE / "machines" / "machines.sh").read_text()
    for task in run.load_tasks():
        if task.machines:
            assert re.search(rf"(?m)^#   {task.machines} ", script), task.id
            assert task.check or task.facts, task.id


def test_every_check_belongs_to_a_task_of_its_group() -> None:
    tasks = run.load_tasks()
    for file in checks.TASKS.glob("*.py"):
        module = checks.load(file.stem)
        named = {name for task in tasks if task.group == file.stem for name in (task.facts, task.check)}
        for name, function in inspect.getmembers(module, inspect.isfunction):
            if function.__module__ == f"checks_of_{file.stem}" and not name.startswith("_"):
                assert name in named, f"{file.name}: no task uses {name}"


def test_a_check_is_named_like_its_task() -> None:
    for task in run.load_tasks():
        if task.facts:
            assert task.facts == task.id.replace("-", "_")


def test_a_check_is_another_one_when_its_code_changes(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(checks, "TASKS", tmp_path)

    def written(code: str) -> str:
        (tmp_path / "group.py").write_text(code)
        return checks.check_id("group", ["check"], None)

    first = written("_LIMIT = 1\n\ndef check():\n    return _LIMIT\n")
    assert written("# Why.\n_LIMIT = 1\ndef check():\n\n    return _LIMIT  # here\n") == first
    assert written("_LIMIT = 1\n_OTHER = 3\ndef check():\n    return _LIMIT\n") == first
    assert written("_LIMIT = 2\ndef check():\n    return _LIMIT\n") != first


def test_only_the_results_of_the_last_check_are_kept(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    task = next(task for task in run.load_tasks() if task.check)
    monkeypatch.setattr(results, "DATA", tmp_path / "results.jsonl")
    one = results.Measurement("2026-01-31", "1.0.0", task.id, task.question_id, "", "model", 2, 2, 0, 0, 5, 100, 100, 10)
    results.append([dataclasses.replace(one, check_id=check) for check in ("replaced", "last", "last")])
    assert results.keep_results(task) == 2
    assert [one.check_id for one in results.load()] == ["replaced", task.check_id, task.check_id]


def test_a_check_changes_with_its_machines() -> None:
    ids = {checks.check_id("network", ["node_is_back"], state) for state in ("installed", "new-address")}
    assert len(ids) == 2


def test_a_lost_connection_to_the_machines_is_no_answer_of_an_agent() -> None:
    lost = Machines(["sh", "-c", "exit 255"], "", "installed")
    with pytest.raises(RuntimeError, match="was not reached"):
        lost.shell("control-plane", "true")
    assert lost.lost
    # The host was reached, and the script there failed.
    reached = Machines(["sh", "-c"], "/nowhere", "installed")
    assert reached.shell("control-plane", "true")[0] not in (0, 255)
    assert not reached.lost
