"""The README rules: the sections the catalog's writing rule asks for, and the
checkpoint named at its revision. Both are hints."""

from __future__ import annotations

from control_plane.deploy_profile_checks import check_profile
from control_plane.deploy_profile_checks.report import CheckReport, Problem, Severity
from control_plane.deploy_profile_checks.rules.readme import WRITING_RULE_URL
from tests.control_plane.test_deployment_plans import CHAT_TEMPLATE, PAIR_COMPOSE, PAIR_MARKER

REVISION = "8b1fcd46eae2d962c3ccdab0d1dc929990ac2a07"
HF_MARKER = PAIR_MARKER.replace(
    'provider: onprem-ai\n      repository: "org--Pair-Model--model"',
    f"provider: huggingface\n      repository: org/Pair-Model\n      revision: {REVISION}",
)

SHORT_README = """# Pair Model (one GPU)

[`org/Pair-Model`](https://huggingface.co/org/Pair-Model/tree/{rev}), the model.

## The model

A story.

## License

Apache-2.0.
""".format(rev=REVISION)

MEASURED_README = """# Pair Model (one GPU)

[`org/Pair-Model`](https://huggingface.co/org/Pair-Model/tree/{rev}), the model.

## This profile

## The model

## Does it fit

## Speed on one RTX PRO 6000

## Settings that differ from the recipe

## How we deployed it

## Image

## License
""".format(rev=REVISION)


def _files(readme: str | None = None, marker: str = HF_MARKER, measured: bool = False) -> dict[str, bytes]:
    files = {
        "ai-deploy.yaml": marker.encode(),
        "compose.yaml": PAIR_COMPOSE.encode(),
        "container-files/chat_template.jinja": CHAT_TEMPLATE,
    }
    if readme is not None:
        files["README.md"] = readme.encode()
    if measured:
        files["benchmarks/2026-12-20-1044Z-llmperfbench.yaml"] = b"results: []\n"
    return files


def _problems(report: CheckReport, rule_id: str) -> list[Problem]:
    return [problem for problem in report.problems if problem.rule_id == rule_id]


def _passed(report: CheckReport) -> set[str]:
    return {result.rule_id for result in report.passed}


def _not_checked(report: CheckReport) -> set[str]:
    return {result.rule_id for result in report.not_checked}


async def test_an_unmeasured_profile_with_the_short_form_passes() -> None:
    report = await check_profile(_files(SHORT_README))
    assert {"readme.sections", "readme.checkpoint-revision"} <= _passed(report)


async def test_a_measured_profile_with_only_the_short_form_gets_a_hint_naming_the_rule() -> None:
    report = await check_profile(_files(SHORT_README, measured=True))
    (problem,) = _problems(report, "readme.sections")
    assert problem.severity is Severity.HINT
    assert problem.file == "README.md"
    for section in ("This profile", "Does it fit", "Speed on", "How we deployed it"):
        assert section in problem.message
    assert "'The model'" not in problem.message
    assert problem.next_step is not None and WRITING_RULE_URL in problem.next_step


async def test_a_measured_profile_with_every_section_passes_and_may_hold_others() -> None:
    report = await check_profile(_files(MEASURED_README, measured=True))
    assert "readme.sections" in _passed(report)


async def test_sections_out_of_order_get_a_hint() -> None:
    readme = MEASURED_README.replace("## This profile\n", "").replace(
        "## License\n", "## License\n\n## This profile\n"
    )
    report = await check_profile(_files(readme, measured=True))
    (problem,) = _problems(report, "readme.sections")
    assert "order" in problem.message


async def test_a_measured_profile_without_a_readme_gets_a_hint() -> None:
    report = await check_profile(_files(None, measured=True))
    (problem,) = _problems(report, "readme.sections")
    assert problem.severity is Severity.HINT and "no README" in problem.message


async def test_a_profile_without_readme_and_benchmark_is_not_judged() -> None:
    report = await check_profile(_files(None))
    assert {"readme.sections", "readme.checkpoint-revision"} <= _not_checked(report)


async def test_a_readme_known_only_by_name_is_not_judged() -> None:
    report = await check_profile(_files(None), other_file_names=frozenset({"README.md"}))
    assert {"readme.sections", "readme.checkpoint-revision"} <= _not_checked(report)


async def test_a_link_without_the_revision_gets_a_hint_with_the_pinned_link() -> None:
    readme = SHORT_README.replace(f"/tree/{REVISION}", "")
    report = await check_profile(_files(readme))
    (problem,) = _problems(report, "readme.checkpoint-revision")
    assert problem.severity is Severity.HINT
    assert problem.line == 3
    assert REVISION[:7] in problem.message
    assert problem.next_step is not None
    assert f"https://huggingface.co/org/Pair-Model/tree/{REVISION}" in problem.next_step


async def test_weights_from_another_provider_are_not_judged_for_the_revision() -> None:
    report = await check_profile(_files(SHORT_README, marker=PAIR_MARKER))
    assert "readme.checkpoint-revision" in _not_checked(report)
