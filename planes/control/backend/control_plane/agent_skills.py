"""Agent skills: short, procedure-oriented instructions for one kind of task, for every
agent that operates this control plane -- the DevOps agent, and any agent connected to
the MCP endpoint, which reads them with the same commands.

An agent reads in three levels, each one only when the task needs more detail, so its
context holds what the task needs and no more:

1. **The skill list**: each skill's ``name`` and ``description`` from its frontmatter, a
   line each. The DevOps agent has it in its system prompt; an MCP client reads it with
   ``agent_skills_read``, operation ``list``.
2. **A skill**, read when a task matches its description (``agent_skills_read``,
   operation ``get``): the steps, the decisions, the commands to use, and pointers to
   the documents that hold the detail.
3. **The documents** a skill points to (``docs:<group>/<file>``, or
   ``docs:<group>/<topic>/<file>`` for a document in a topic), read with
   ``docs_read`` (operation ``content``) only for the step that needs them: the guides
   and concepts under ``docs/``, the same pages operators read.

A skill is a directory ``agent-skills/<name>/`` holding exactly one file, ``SKILL.md``,
in the Agent Skills format (https://agentskills.io/specification): YAML frontmatter with
``name`` and ``description``, then the markdown body. Its detail lives in the documents,
never in a ``references/`` or ``scripts/`` directory of its own, and an agent runs
nothing but the control plane's commands. A skill names its guides at its top, and each
of those guides names the skill; the two may overlap and never contradict each other
(docs/architecture/writing-skills-and-guides.md).

The skills ship with the control plane, as the documentation does. Every rule below is
checked when they are read, and the test suite reads them all, so a skill that breaks
one never ships.
"""

import asyncio
import re
from pathlib import Path

import yaml
from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, ConfigDict, Field

from control_plane.auth import require_permission
from control_plane.docs_content import (
    DOCUMENTATION_DIRECTORY,
    GROUP_README_NAME,
    PUBLISHED_GROUPS,
)
from control_plane.permissions import Permission
from control_plane.schemas import User

#: Where the skills live: one directory per skill. One level up from this module:
#: control_plane/agent_skills.py -> agent-skills/.
SKILLS_DIR = Path(__file__).resolve().parents[1] / "agent-skills"

SKILL_FILE_NAME = "SKILL.md"

#: The Agent Skills format's limits on the frontmatter.
MAX_SKILL_NAME_LENGTH = 64
MAX_SKILL_DESCRIPTION_LENGTH = 1024

#: The longest skill body. A skill points to the detail; a body longer than this holds
#: detail that belongs in a document. Well below the most one tool result carries
#: (``devops_agent.tools.TOOL_RESULT_CHARACTER_LIMIT``, and the MCP endpoint's limit),
#: so a skill is never cut.
MAX_SKILL_BODY_CHARACTERS = 12_000

_SKILL_NAME_PATTERN = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*\Z")
_FRONTMATTER_PATTERN = re.compile(r"^---\r?\n([\s\S]*?)\r?\n---\r?\n?([\s\S]*)$")

#: A pointer to a document: ``docs:<group>/<file>.md``, or
#: ``docs:<group>/<topic>/<file>.md`` for a document that stands in a topic.
DOCUMENT_POINTER_PATTERN = re.compile(
    r"docs:([a-z0-9-]+)/(?:([a-z0-9-]+)/)?([A-Za-z0-9._-]+\.md)(?![A-Za-z0-9/])"
)


class SkillSummary(BaseModel):
    """One skill as a list names it: what it does and when to use it."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    name: str
    description: str


class Skill(BaseModel):
    """One skill, read whole."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    name: str
    description: str
    body: str


class SkillAuthoringError(ValueError):
    """A skill breaks a rule of the format: an authoring error, refused where it is read."""


def _frontmatter_and_body(skill_dir: Path) -> tuple[dict[str, object], str]:
    path = skill_dir / SKILL_FILE_NAME
    if not path.is_file():
        raise SkillAuthoringError(f"skill '{skill_dir.name}' has no {SKILL_FILE_NAME}")
    match = _FRONTMATTER_PATTERN.match(path.read_text(encoding="utf-8"))
    if match is None:
        raise SkillAuthoringError(
            f"skill '{skill_dir.name}' {SKILL_FILE_NAME} does not start with a YAML "
            "frontmatter block between '---' lines"
        )
    try:
        fields = yaml.safe_load(match.group(1))
    except yaml.YAMLError as error:
        raise SkillAuthoringError(
            f"skill '{skill_dir.name}' frontmatter is not valid YAML: {error}"
        ) from error
    if not isinstance(fields, dict):
        raise SkillAuthoringError(f"skill '{skill_dir.name}' frontmatter is not a mapping")
    return fields, match.group(2).strip()


def _document_pointer_problem(group: str, topic: str, file: str) -> str | None:
    pointer = f"docs:{group}/{topic}/{file}" if topic else f"docs:{group}/{file}"
    if file == GROUP_README_NAME:
        return f"{pointer} is a README, not a document"
    directory = DOCUMENTATION_DIRECTORY / group / topic if topic else DOCUMENTATION_DIRECTORY / group
    if group not in PUBLISHED_GROUPS or not (directory / file).is_file():
        return f"{pointer} names no document"
    return None


def _read_skill(skill_dir: Path) -> Skill:
    fields, body = _frontmatter_and_body(skill_dir)
    name = fields.get("name")
    description = fields.get("description")
    extra = sorted(set(fields) - {"name", "description"})
    problems: list[str] = []
    if extra:
        problems.append(f"frontmatter fields other than name and description: {', '.join(extra)}")
    if not isinstance(name, str) or not _SKILL_NAME_PATTERN.match(name):
        problems.append(
            f"name {name!r} is not lowercase letters and digits with single hyphens"
        )
    elif len(name) > MAX_SKILL_NAME_LENGTH:
        problems.append(f"name is longer than {MAX_SKILL_NAME_LENGTH} characters")
    elif name != skill_dir.name:
        problems.append(f"name {name!r} is not its directory's name {skill_dir.name!r}")
    if not isinstance(description, str) or not description.strip():
        problems.append("description is missing or empty")
    elif len(description) > MAX_SKILL_DESCRIPTION_LENGTH:
        problems.append(f"description is longer than {MAX_SKILL_DESCRIPTION_LENGTH} characters")
    if not body:
        problems.append("the body is empty")
    elif len(body) > MAX_SKILL_BODY_CHARACTERS:
        problems.append(
            f"the body is {len(body)} characters, more than {MAX_SKILL_BODY_CHARACTERS}: "
            "move the detail into a document and point to it"
        )
    other_entries = sorted(entry.name for entry in skill_dir.iterdir() if entry.name != SKILL_FILE_NAME)
    if other_entries:
        problems.append(
            f"holds {', '.join(other_entries)} besides {SKILL_FILE_NAME}: a skill's detail "
            "lives in the documents it points to"
        )
    for group, topic, file in DOCUMENT_POINTER_PATTERN.findall(body):
        problem = _document_pointer_problem(group, topic, file)
        if problem is not None:
            problems.append(problem)
    if problems:
        raise SkillAuthoringError(f"skill '{skill_dir.name}': " + "; ".join(problems))
    assert isinstance(name, str) and isinstance(description, str)  # checked above
    return Skill(name=name, description=" ".join(description.split()), body=body)


def _skill_dirs(skills_dir: Path) -> list[Path]:
    return sorted(
        path for path in skills_dir.iterdir() if path.is_dir() and not path.name.startswith(("_", "."))
    )


def list_skills(skills_dir: Path = SKILLS_DIR) -> list[SkillSummary]:
    """Every skill's name and description, by name. Raises ``SkillAuthoringError`` for a
    skill that breaks a rule of the format."""
    return [
        SkillSummary(name=skill.name, description=skill.description)
        for skill in (_read_skill(path) for path in _skill_dirs(skills_dir))
    ]


def read_skill(name: str, skills_dir: Path = SKILLS_DIR) -> Skill | None:
    """One skill whole; None when no skill has this name."""
    if not _SKILL_NAME_PATTERN.match(name):
        return None
    skill_dir = skills_dir / name
    if not skill_dir.is_dir():
        return None
    return _read_skill(skill_dir)


#: How a skill points to a document, said once for every reader: the answers below and
#: the DevOps agent's prompt name it the same way.
HOW_TO_FOLLOW_A_SKILL = (
    "A skill names the control plane commands to run as `<area>_read` or "
    "`<area>_change` with an operation, the tools the MCP endpoint offers. A pointer "
    "docs:<group>/<topic>/<file>.md is a document: read it with docs_read, operation "
    "content (GET /api/docs/content?group=<group>&topic=<topic>&file=<file>), only when "
    "the step you are on needs its detail. A pointer without a topic, "
    "docs:<group>/<file>.md, is read without the topic parameter."
)


class AgentSkillListResponse(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    skills: list[SkillSummary] = Field(
        description=(
            "Every skill, by name: what it does and when to use it. Read the skill whose "
            "description matches your task before you start it."
        )
    )
    how_to_follow: str = Field(description="How to run a skill's commands and read the documents it points to.")


class AgentSkillGetRequest(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    name: str = Field(
        min_length=1,
        max_length=MAX_SKILL_NAME_LENGTH,
        description="The skill's name, as GET /api/v1/agent-skills/list answers it.",
    )


class AgentSkillGetResponse(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    skill: Skill = Field(description="The skill whole: its steps, and the documents it points to.")
    how_to_follow: str = Field(description="How to run a skill's commands and read the documents it points to.")


router = APIRouter(prefix="/api/v1/agent-skills", tags=["agent skills"])


@router.get("/list")
async def list_agent_skills(
    _user: User = Depends(require_permission(Permission.DOCUMENTATION_READ)),
) -> AgentSkillListResponse:
    """The skills for agents that operate this control plane: short steps for one kind of
    task (triage an alert, tune a model) that point to the documentation for the detail.
    Read only. The DevOps agent reads the same skills."""
    return AgentSkillListResponse(
        skills=await asyncio.to_thread(list_skills), how_to_follow=HOW_TO_FOLLOW_A_SKILL
    )


@router.post("/get")
async def get_agent_skill(
    get_request: AgentSkillGetRequest,
    _user: User = Depends(require_permission(Permission.DOCUMENTATION_READ)),
) -> AgentSkillGetResponse:
    """One skill whole, by its name from GET /api/v1/agent-skills/list: its steps, the
    commands to run, and the documents it points to. Reads only; changes nothing. An
    unknown name answers 404 with the names of the skills there are."""
    skill = await asyncio.to_thread(read_skill, get_request.name)
    if skill is None:
        known = ", ".join(summary.name for summary in await asyncio.to_thread(list_skills))
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"There is no skill {get_request.name!r}. The skills are: {known}.",
        )
    return AgentSkillGetResponse(skill=skill, how_to_follow=HOW_TO_FOLLOW_A_SKILL)
