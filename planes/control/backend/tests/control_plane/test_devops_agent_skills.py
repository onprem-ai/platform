"""The DevOps agent's skills: the system prompt lists only their frontmatter, the agent
reads a skill whole with read_skill, and every skill that ships keeps the format's rules,
so a broken skill fails here and never reaches an operator."""

import re
from pathlib import Path

import pytest

from control_plane.config import settings
from control_plane.devops_agent.prompt import build_system_prompt
from control_plane.docs_content import DOCUMENTATION_DIRECTORY, GROUP_README_NAME
from control_plane.agent_skills import (
    DOCUMENT_POINTER_PATTERN,
    MAX_SKILL_BODY_CHARACTERS,
    SKILLS_DIR,
    SkillAuthoringError,
    list_skills,
    read_skill,
)
from control_plane.devops_agent.tools import (
    TOOL_RESULT_CHARACTER_LIMIT,
    DevopsAgentTools,
    tool_result_failed,
)

_BODY = "## 1. Step\n\n- Read docs:concepts/alert-coverage.md for the rule.\n"


def _write_skill(root: Path, directory: str, frontmatter: str, body: str = _BODY) -> Path:
    skill_dir = root / directory
    skill_dir.mkdir(parents=True)
    (skill_dir / "SKILL.md").write_text(f"---\n{frontmatter}\n---\n\n{body}", encoding="utf-8")
    return skill_dir


def test_every_shipped_skill_keeps_the_format_rules() -> None:
    skills = list_skills()

    assert skills, "the control plane ships at least one skill"
    for summary in skills:
        skill = read_skill(summary.name)
        assert skill is not None
        assert len(skill.body) <= MAX_SKILL_BODY_CHARACTERS < TOOL_RESULT_CHARACTER_LIMIT


def test_every_shipped_skill_points_to_documents() -> None:
    for summary in list_skills():
        skill = read_skill(summary.name)
        assert skill is not None
        assert DOCUMENT_POINTER_PATTERN.search(skill.body), (
            f"skill {summary.name!r} points to no document: a skill holds the steps and "
            "points to the detail"
        )


#: The standard line a guide names its skill with
#: (docs/architecture/writing-skills-and-guides.md, "The standard line"): the skill's
#: name, how to read the installed version, and the link to its file in the repository.
_STANDARD_SKILL_LINE = re.compile(
    r"^\*\*Agent skill:\*\* `(?P<name>[a-z0-9-]+)` .*"
    r"`agent_skills_read`, operation `get`, `name` `(?P<read_name>[a-z0-9-]+)` "
    r"\(`POST /api/v1/agent-skills/get`\)\. Source: "
    r"\[agent-skills/(?P<link_text>[a-z0-9-]+)/SKILL\.md\]"
    r"\(https://github\.com/onprem-ai/platform/blob/main/planes/control/backend/"
    r"agent-skills/(?P<link_name>[a-z0-9-]+)/SKILL\.md\)\.$",
    re.MULTILINE,
)
_ANY_SKILL_LINE = re.compile(r"^\*\*Agent skill:\*\*.*$", re.MULTILINE)


def _skills_each_guide_names() -> dict[str, set[str]]:
    """For each guide that carries standard lines, as the pointer a skill names it by
    (``docs:guides/<topic>/<file>.md``): the skills its lines name. A line that starts
    as a standard line and does not keep its form fails here, so a guide never names a
    skill in a form this test does not read."""
    guides_directory = DOCUMENTATION_DIRECTORY / "guides"
    named: dict[str, set[str]] = {}
    for guide_path in sorted(guides_directory.rglob("*.md")):
        if guide_path.name == GROUP_README_NAME:
            continue
        text = guide_path.read_text(encoding="utf-8")
        pointer = "docs:guides/" + guide_path.relative_to(guides_directory).as_posix()
        standard_lines = {found.group(0): found for found in _STANDARD_SKILL_LINE.finditer(text)}
        for line in _ANY_SKILL_LINE.findall(text):
            found = standard_lines.get(line)
            assert found is not None, (
                f"{pointer}: this line starts as the standard skill line and does not "
                f"keep its form: {line!r}"
            )
            names = {found["name"], found["read_name"], found["link_text"], found["link_name"]}
            assert len(names) == 1, f"{pointer}: one standard line names several skills: {line!r}"
            named.setdefault(pointer, set()).add(found["name"])
    return named


def _guides_a_skill_names_at_its_top(body: str) -> set[str]:
    """The guides a skill points to before its first step (its first ``##`` heading)."""
    top = re.split(r"^## ", body, maxsplit=1, flags=re.MULTILINE)[0]
    return {
        f"docs:{group}/{topic}/{file}" if topic else f"docs:{group}/{file}"
        for group, topic, file in DOCUMENT_POINTER_PATTERN.findall(top)
        if group == "guides"
    }


def test_every_shipped_skill_is_named_by_a_guide_and_names_that_guide_at_its_top() -> None:
    """A guide and its skill describe the same work, so each names the other: a skill no
    guide names is one a reader of the guides never finds, and a skill that does not
    name its guides at its top is one whose reader never finds the background."""
    skills_by_guide = _skills_each_guide_names()
    shipped = {summary.name for summary in list_skills()}

    no_such_skill = {
        guide: sorted(names - shipped) for guide, names in skills_by_guide.items() if names - shipped
    }
    assert no_such_skill == {}, "a guide's standard line names a skill that does not ship"

    for name in sorted(shipped):
        skill = read_skill(name)
        assert skill is not None
        naming_guides = {guide for guide, names in skills_by_guide.items() if name in names}
        assert naming_guides, (
            f"no guide under docs/guides/ names the skill {name!r}: add the standard line "
            "(docs/architecture/writing-skills-and-guides.md) to the guide it belongs to"
        )
        at_its_top = _guides_a_skill_names_at_its_top(skill.body)
        assert at_its_top, f"skill {name!r} names no guide before its first step"
        assert naming_guides <= at_its_top, (
            f"skill {name!r} does not name these guides before its first step, and they "
            f"name it: {sorted(naming_guides - at_its_top)}"
        )


def test_the_system_prompt_lists_each_skills_frontmatter_and_never_its_body() -> None:
    prompt = build_system_prompt()

    for summary in list_skills():
        assert f"- {summary.name}: {summary.description}" in prompt
        skill = read_skill(summary.name)
        assert skill is not None
        assert skill.body not in prompt


def test_a_folded_yaml_description_is_read_as_one_line(tmp_path: Path) -> None:
    _write_skill(tmp_path, "fold-me", "name: fold-me\ndescription: >-\n  First line,\n  second line.")

    [summary] = list_skills(tmp_path)

    assert summary.description == "First line, second line."


@pytest.mark.parametrize(
    ("directory", "frontmatter", "body", "reason"),
    [
        ("other-name", "name: wrong-name\ndescription: d", _BODY, "is not its directory's name"),
        ("Bad_Name", "name: Bad_Name\ndescription: d", _BODY, "lowercase letters and digits"),
        ("no-description", "name: no-description", _BODY, "description is missing"),
        ("extra-field", "name: extra-field\ndescription: d\nlicense: MIT", _BODY, "other than name"),
        ("long-body", "name: long-body\ndescription: d", "x" * (MAX_SKILL_BODY_CHARACTERS + 1), "move the detail"),
        ("bad-pointer", "name: bad-pointer\ndescription: d", "See docs:guides/no-such-guide.md.", "names no document"),
        (
            "bad-topic",
            "name: bad-topic\ndescription: d",
            "See docs:guides/no-such-topic/keycloak.md.",
            "docs:guides/no-such-topic/keycloak.md names no document",
        ),
        ("empty-body", "name: empty-body\ndescription: d", "", "the body is empty"),
    ],
)
def test_a_skill_that_breaks_a_rule_is_refused_with_the_reason(
    tmp_path: Path, directory: str, frontmatter: str, body: str, reason: str
) -> None:
    _write_skill(tmp_path, directory, frontmatter, body)

    with pytest.raises(SkillAuthoringError, match=reason):
        list_skills(tmp_path)


def test_a_skill_holds_only_its_skill_file(tmp_path: Path) -> None:
    skill_dir = _write_skill(tmp_path, "with-script", "name: with-script\ndescription: d")
    (skill_dir / "scripts").mkdir()

    with pytest.raises(SkillAuthoringError, match="holds scripts besides SKILL.md"):
        list_skills(tmp_path)


def test_an_unknown_or_malformed_name_reads_no_skill(tmp_path: Path) -> None:
    assert read_skill("no-such-skill") is None
    assert read_skill("../control_plane") is None


async def test_read_skill_answers_the_body_or_names_the_skills_there_are() -> None:
    name = list_skills()[0].name

    found = await DevopsAgentTools.read_skill(name)
    missing = await DevopsAgentTools.read_skill("no-such-skill")

    assert found.startswith(f"# Skill: {name}") and not tool_result_failed(found)
    assert tool_result_failed(missing)
    assert name in missing


_TOOL_AND_OPERATION = re.compile(r"`([a-z_]+)_(read|change)`,?\s+operations?\s+`([a-z_]+)`")


def test_every_command_a_skill_names_exists_with_that_kind(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A skill names a command as (`<area>_read` or `<area>_change`, operation `x`): each
    one is an operation the MCP endpoint generates, in the tool that kind lists, so a
    renamed route fails here instead of sending the agent to a wrong guess."""
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("___probe___-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane import main
    from control_plane.mcp_endpoint import generate_mcp_catalog

    catalog = generate_mcp_catalog(main.fastapi_app)
    wrong: list[str] = []
    named = 0
    for summary in list_skills():
        skill = read_skill(summary.name)
        assert skill is not None
        for area, kind, operation_name in _TOOL_AND_OPERATION.findall(skill.body):
            named += 1
            operation = catalog.by_area.get(area, {}).get(operation_name)
            if operation is None or operation.kind != kind:
                wrong.append(f"{summary.name}: {area}_{kind} operation {operation_name}")

    assert named, "the skills name their commands"
    assert wrong == []


def test_the_skills_directory_holds_skill_directories_only() -> None:
    assert all(entry.is_dir() for entry in SKILLS_DIR.iterdir() if not entry.name.startswith("_"))



def test_the_own_model_section_names_the_services_and_keeps_one_replica_serving() -> None:
    from control_plane.devops_agent.prompt import OwnModelService, own_model_section

    section = own_model_section(
        "___probe___-model",
        [
            OwnModelService(
                inference_service_id="___probe___-service",
                deploy_profile_path="___probe___-profile",
                deployed_profile_snapshot_digest="sha256:" + "0" * 64,
                inference_service_replica_ids=["___probe___-replica-a", "___probe___-replica-b"],
            )
        ],
    )
    nothing_deployed = own_model_section("___probe___-model", [])

    assert "'___probe___-model'" in section
    assert "___probe___-service" in section and "sha256:" + "0" * 64 in section
    assert "___probe___-replica-a, ___probe___-replica-b" in section
    assert "Keep at least one replica of your model serving" in section
    assert "no inference service of this model is deployed now" in nothing_deployed


def test_the_system_prompt_holds_a_confirmation_to_the_change_it_confirmed() -> None:
    """An agent once committed a second change the operator never confirmed, because a
    check after the first one asked for it, and that change raised a warning. A
    confirmation covers the proposed change only; a further one is proposed first."""
    prompt = build_system_prompt()
    assert "A confirmation covers the change you proposed, nothing more" in prompt
    assert "propose the next change, then wait" in prompt
    assert "two findings pull in opposite directions" in prompt
