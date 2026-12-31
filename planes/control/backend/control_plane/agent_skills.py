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
``name``, ``description`` and ``metadata``, then the markdown body.

The ``metadata`` map (the format's own field, string keys and string values) places the
skill where an agent already is, because an agent reads a skill only when
the place it stands tells it to:

- ``task`` (required): the task in a few words, for the task map at the start of the
  MCP endpoint's instructions ("deploy, download, scale or redeploy a model").
- ``operations`` (optional): the operations the skill is the procedure for, as
  ``<area>.<operation>`` separated by spaces (``inference_services.deploy``). The MCP
  endpoint names the skill in their tools' descriptions, starts their
  ``describe_operation`` answer with it, and answers it from the area's ``how_to``.
- ``next.<area>.<operation>`` (optional, for an operation of ``operations``): the
  skill's next step, which the MCP endpoint adds to the operation's successful answer;
  ``next.<area>.<operation>.dry_run`` for an answer to a call with ``dry_run`` true. Its detail lives in the documents,
never in a ``references/`` or ``scripts/`` directory of its own: one fact has one home,
and an agent runs nothing but the control plane's commands.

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

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import require_permission
from control_plane.docs_content import (
    DOCUMENTATION_DIRECTORY,
    GROUP_README_NAME,
    PUBLISHED_GROUPS,
)
from control_plane.permissions import Permission
from control_plane.schemas import User
from control_plane.text_sections import section_numbers, section_text, table_of_contents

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


class SkillPlacement(BaseModel):
    """Where a skill stands in the MCP endpoint, from its ``metadata``: the task it is
    for, the operations it is the procedure for, and the next step after each."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    name: str
    task: str
    #: ``<area>.<operation>``, as the hierarchical view names an operation.
    operations: tuple[str, ...]
    #: ``<area>.<operation>`` (``.dry_run`` appended for a dry run's answer) -> the step.
    next_steps: dict[str, str]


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


#: The most characters of a skill's ``task``: one entry of a task map an agent reads
#: within the first lines of the MCP endpoint's instructions.
MAX_SKILL_TASK_LENGTH = 60

#: The metadata keys a skill may carry; ``next.`` keys are checked on their own.
_METADATA_KEYS = frozenset({"task", "operations"})
_NEXT_STEP_PREFIX = "next."
_DRY_RUN_SUFFIX = ".dry_run"
_OPERATION_REFERENCE_PATTERN = re.compile(r"^[a-z0-9_]+\.[a-z0-9_]+\Z")

#: The longest next step: one or two sentences added to an operation's answer.
MAX_SKILL_NEXT_STEP_LENGTH = 300


def _metadata_problems(metadata: object) -> tuple[list[str], str, tuple[str, ...], dict[str, str]]:
    """The problems of a skill's ``metadata``, and its task, operations and next steps."""
    if not isinstance(metadata, dict) or not all(
        isinstance(key, str) and isinstance(value, str) for key, value in metadata.items()
    ):
        return ["metadata is missing or not a map of strings to strings"], "", (), {}
    problems: list[str] = []
    task = " ".join(str(metadata.get("task", "")).split())
    if not task:
        problems.append("metadata.task is missing or empty")
    elif len(task) > MAX_SKILL_TASK_LENGTH:
        problems.append(f"metadata.task is longer than {MAX_SKILL_TASK_LENGTH} characters")
    operations = tuple(str(metadata.get("operations", "")).split())
    for reference in operations:
        if not _OPERATION_REFERENCE_PATTERN.match(reference):
            problems.append(f"metadata.operations entry {reference!r} is not <area>.<operation>")
    next_steps: dict[str, str] = {}
    for key, value in metadata.items():
        if key in _METADATA_KEYS:
            continue
        if not key.startswith(_NEXT_STEP_PREFIX):
            problems.append(f"metadata key {key!r} is not task, operations or next.<area>.<operation>")
            continue
        reference = key.removeprefix(_NEXT_STEP_PREFIX).removesuffix(_DRY_RUN_SUFFIX)
        if reference not in operations:
            problems.append(f"metadata key {key!r} names an operation that metadata.operations does not list")
        step = " ".join(value.split())
        if not step or len(step) > MAX_SKILL_NEXT_STEP_LENGTH:
            problems.append(f"metadata key {key!r} is empty or longer than {MAX_SKILL_NEXT_STEP_LENGTH} characters")
        next_steps[key.removeprefix(_NEXT_STEP_PREFIX)] = step
    return problems, task, operations, next_steps


def _read_skill(skill_dir: Path) -> Skill:
    return _read_skill_and_placement(skill_dir)[0]


def _read_skill_and_placement(skill_dir: Path) -> tuple[Skill, SkillPlacement]:
    fields, body = _frontmatter_and_body(skill_dir)
    name = fields.get("name")
    description = fields.get("description")
    extra = sorted(set(fields) - {"name", "description", "metadata"})
    problems: list[str] = []
    if extra:
        problems.append(
            f"frontmatter fields other than name, description and metadata: {', '.join(extra)}"
        )
    metadata_problems, task, operations, next_steps = _metadata_problems(fields.get("metadata"))
    problems.extend(metadata_problems)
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
    return (
        Skill(name=name, description=" ".join(description.split()), body=body),
        SkillPlacement(name=name, task=task, operations=operations, next_steps=next_steps),
    )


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


def list_skill_placements(skills_dir: Path = SKILLS_DIR) -> list[SkillPlacement]:
    """Every skill's place in the MCP endpoint (its ``metadata``), by name. Raises
    ``SkillAuthoringError`` for a skill that breaks a rule of the format."""
    return [_read_skill_and_placement(path)[1] for path in _skill_dirs(skills_dir)]


def read_skill(name: str, skills_dir: Path = SKILLS_DIR) -> Skill | None:
    """One skill whole; None when no skill has this name."""
    if not _SKILL_NAME_PATTERN.match(name):
        return None
    skill_dir = skills_dir / name
    if not skill_dir.is_dir():
        return None
    return _read_skill(skill_dir)


#: The platform's public repository: its source, with one Git tag per release (``v5.10.8``).
PLATFORM_REPOSITORY_URL = "https://github.com/onprem-ai/platform"

#: Where an agent reports what these tools cannot do, or what would make them cheaper to
#: use: the platform's public issue tracker.
IMPROVEMENT_ISSUES_URL = f"{PLATFORM_REPOSITORY_URL}/issues"

#: How to follow a skill, and what to do when a step seems to need more than the control
#: plane's tools, said once for every reader: the answers below and
#: the DevOps agent's prompt name it the same way.
HOW_TO_FOLLOW_A_SKILL = (
    "`<area>_read`, `<area>_change`: MCP tools, called with an operation. "
    "docs:.../<file>.md: a document, read with docs_read, operation content, file <file>.md "
    "(GET /api/docs/content?file=<file>.md), only when the step needs its detail. Before you "
    "first call an operation, look up its schema with describe_operation (area, operation): a "
    "skill names operations, not their arguments. Operations: these tools, not SSH. A document "
    "names a command for a machine: run it there; no shell = give it to the operator. "
    "No operation for a step = platform defect "
    "(missing permission is not): tell operator, search "
    f"{IMPROVEMENT_ISSUES_URL}, offer comment or issue, no names, addresses or data of this "
    "installation. Workaround only if operator agrees; report it as one."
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
    section: int | None = Field(
        default=None,
        ge=0,
        description=(
            "Optional. One section of the skill, by its number in the answer's "
            "table_of_contents; omitted, the whole skill."
        ),
    )


class AgentSkillGetResponse(BaseModel):
    model_config = ConfigDict(extra="forbid", strict=True)

    #: First, so an agent that reads only the start of a long answer sees what it holds.
    table_of_contents: str | None = Field(
        description=(
            "For a skill longer than 1500 characters: its length and its sections, each "
            "with its number and the character it starts at; null for a short skill."
        )
    )
    skill: Skill = Field(description="The skill whole: its steps, and the documents it points to.")
    how_to_follow: str = Field(description="How to run a skill's commands and read the documents it points to.")


router = APIRouter(prefix="/api/v1/agent-skills", tags=["agent skills"])


@router.get("/list", **shared_with_agents())
async def list_agent_skills(
    _user: User = Depends(require_permission(Permission.DOCUMENTATION_READ)),
) -> AgentSkillListResponse:
    """The skills for agents that operate this control plane: short steps for one kind of
    task (triage an alert, tune a model) that point to the documentation for the detail.
    Read only. The DevOps agent reads the same skills."""
    return AgentSkillListResponse(
        skills=await asyncio.to_thread(list_skills), how_to_follow=HOW_TO_FOLLOW_A_SKILL
    )


@router.post("/get", **shared_with_agents())
async def get_agent_skill(
    get_request: AgentSkillGetRequest,
    _user: User = Depends(require_permission(Permission.DOCUMENTATION_READ)),
) -> AgentSkillGetResponse:
    """One skill whole, by its name from GET /api/v1/agent-skills/list: its steps, the
    commands to run, and the documents it points to; with `section`, one section of it.
    A skill longer than 1500 characters starts with its table of contents. Reads only;
    changes nothing. An unknown name answers 404 with the names of the skills there are."""
    skill = await asyncio.to_thread(read_skill, get_request.name)
    if skill is None:
        known = ", ".join(summary.name for summary in await asyncio.to_thread(list_skills))
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"There is no skill {get_request.name!r}. The skills are: {known}. None fits "
                "your task: read its guide (docs_read, operation search) and go on."
            ),
        )
    contents = table_of_contents(skill.body)
    if get_request.section is not None:
        text = section_text(skill.body, get_request.section)
        if text is None:
            raise HTTPException(
                status_code=status.HTTP_404_NOT_FOUND,
                detail=(
                    f"The skill {skill.name!r} has no section {get_request.section}. Its "
                    f"sections are {', '.join(map(str, section_numbers(skill.body)))}."
                ),
            )
        skill = skill.model_copy(update={"body": text})
    return AgentSkillGetResponse(
        table_of_contents=contents, skill=skill, how_to_follow=HOW_TO_FOLLOW_A_SKILL
    )
