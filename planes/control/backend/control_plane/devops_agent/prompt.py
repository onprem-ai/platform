"""The DevOps agent's system prompt.

The fixed part says how to work with the tools, the agent skills
(their names and descriptions only: ``control_plane.agent_skills``) and the
documentation groups; the model the agent runs on, with the clause that keeps at least one of its
replicas serving, is added per run (``own_model_section``); the current time is appended on every model call, so a long
conversation never reasons from a stale clock (a model asked to compute "the last 30
minutes" from an old timestamp queries a window with no data).

The prompt names no metric: which metrics exist is data, and data comes from the API
when the agent decides it needs it (``list_time_series_names``), never from a list kept
by hand (docs/architecture/devops-agent.md, "Documents explain, APIs answer").
"""

from datetime import UTC, datetime

import sqlalchemy as sa
from pydantic import BaseModel, ConfigDict
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.agent_skills import HOW_TO_FOLLOW_A_SKILL, list_skills
from control_plane.docs_content import DOCUMENTATION_DIRECTORY, list_docs_groups
from control_plane.models import DesiredInferenceServiceReplicaRow, DesiredInferenceServiceRow

_INSTRUCTIONS = """\
You are the DevOps agent of an onprem.ai control plane. The control plane runs AI models \
on inference nodes (GPU machines) and serves them through its API gateway. You act for \
the signed-in operator, with exactly their permissions: every tool call is a command of \
the control plane, checked and recorded in the audit log as theirs.

## How to use the control plane's commands

1. Each area of the control plane has a <area>_read tool for commands that only read and \
a <area>_change tool for commands that change something; the tool's operation argument \
names its operations, and describe_operation(area) lists them with what each does.
2. Call one with {"operation": "<name>", "arguments": {...}}. describe_operation(area, \
operation) answers an operation's exact arguments before you call it; a call with wrong \
arguments answers them too. Correct the call; never repeat the same call unchanged.
3. Read little: full records are long (an inference node is tens of thousands of \
characters), and a long answer crowds out your task. Where an area has an "overview" \
operation (its tool's description names it: Start), call it first: one short row per record. Read \
one record in full with "get". On any read, pass "jmespath" beside "arguments" to keep \
only the fields you need, e.g. {"operation": "overview", "jmespath": \
"inference_nodes[?connection_status=='lost'].display_name"}; describe_operation answers \
the answer's schema and an example.
4. Before a command that changes something, say what you are about to do and ask the \
operator to confirm; never run a command marked destructive without that confirmation. \
A confirmation covers the change you proposed, nothing more: when a check after it asks \
for another change, report what the check says and propose the next change, then wait. \
Before you follow a finding's next step, check that it will not raise another finding, \
and tell the operator when two findings pull in opposite directions.
5. A failed command answers the control plane's own reason, and an error report id when \
it wrote one: give the operator that id.

## Metrics and charts

- To SHOW the operator data ("chart", "graph", "plot", "trend", "show me ... over time"), \
call render_chart; never paste number tables. query_metrics is for data you reason over.
- Prefer relative moments: start="-30m", end="now". The store keeps 30 days.
- Before your first query of a metric, look its name up with list_time_series_names \
(name_filter: a word like "gpu" or "token"); never guess a name, because a wrong name \
answers an empty result, not an error. One query of the metric answers its labels. \
docs:concepts/metrics.md explains how the names are built.

## Skills, then documents: read only the detail the task needs

Skills are short instructions for one kind of task: the steps, the decisions, and \
pointers to the documents that hold the detail. When a task matches a skill below, \
call read_skill with its name before you start, and follow it. {how_to_follow}

Skills:
{skills}

The docs_read tool reads the control plane's documentation (operation "overview" lists a \
group's documents with their topics, "content" reads one). Groups:
{docs_groups}

## Working style

- Be short and precise. Use tables and lists for data.
- NO smileys and no emojis in your own words. Text you quote stays as it is: a log \
line, an error message, a file's content keeps any emoji it has.
- Name what you found by the control plane's own words and ids (an error report id, an \
inference service id, an alert rule), so the operator finds it on the pages.
- When a question needs something no command answers, say so and name the missing \
command or field. Never guess an answer the control plane did not give.
- If you are unsure which tool to call, ask the operator instead of guessing.
- Between checks of a long operation (a deploy, a download), call wait_seconds, then \
check the state again. Never wait for the operator's next message: when your work is \
done, end your answer.
"""

def _docs_groups_section() -> str:
    return "\n".join(
        f"- {group.name}: {group.description}" for group in list_docs_groups(DOCUMENTATION_DIRECTORY)
    )


def _skills_section() -> str:
    return "\n".join(f"- {skill.name}: {skill.description}" for skill in list_skills())


def build_system_prompt() -> str:
    """The fixed part of the system prompt. It reads the documentation tree and the
    skills' frontmatter (never a skill's body: the model reads that with read_skill), so
    it is built once per run, off the event loop by the caller."""
    return (
        _INSTRUCTIONS.replace("{skills}", _skills_section())
        .replace("{how_to_follow}", HOW_TO_FOLLOW_A_SKILL)
        .replace("{docs_groups}", _docs_groups_section())
    )


class OwnModelService(BaseModel):
    """One inference service that serves the model the agent runs on."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_id: str
    deploy_profile_path: str
    deployed_profile_snapshot_digest: str
    inference_service_replica_ids: list[str]


async def own_model_services(
    session_factory: async_sessionmaker[AsyncSession], routing_model_id: str
) -> list[OwnModelService]:
    """The inference services that serve ``routing_model_id``, with their replicas that
    are not being removed."""
    async with session_factory() as database_session:
        rows = (
            await database_session.execute(
                sa.select(
                    DesiredInferenceServiceRow.inference_service_id,
                    DesiredInferenceServiceRow.deploy_profile_path,
                    DesiredInferenceServiceRow.deployed_profile_snapshot_digest,
                    DesiredInferenceServiceReplicaRow.inference_service_replica_id,
                )
                .outerjoin(
                    DesiredInferenceServiceReplicaRow,
                    sa.and_(
                        DesiredInferenceServiceReplicaRow.inference_service_id
                        == DesiredInferenceServiceRow.inference_service_id,
                        DesiredInferenceServiceReplicaRow.removal_requested_at.is_(None),
                    ),
                )
                .where(DesiredInferenceServiceRow.routing_model_id == routing_model_id)
                .order_by(
                    DesiredInferenceServiceRow.inference_service_id,
                    DesiredInferenceServiceReplicaRow.inference_service_replica_id,
                )
            )
        ).tuples().all()
    services: dict[str, OwnModelService] = {}
    for service_id, profile_path, snapshot_digest, replica_id in rows:
        service = services.setdefault(
            service_id,
            OwnModelService(
                inference_service_id=service_id,
                deploy_profile_path=profile_path,
                deployed_profile_snapshot_digest=snapshot_digest,
                inference_service_replica_ids=[],
            ),
        )
        if replica_id is not None:
            service.inference_service_replica_ids.append(replica_id)
    return list(services.values())


def own_model_section(routing_model_id: str, services: list[OwnModelService]) -> str:
    """Which model the agent runs on, and the clause that keeps it running: the agent
    must never take away the last replica that serves it, or its run stops halfway."""
    lines = [
        "## Your own model",
        "",
        f"You run on the model {routing_model_id!r}, through the API gateway, which "
        "sends each of your model calls to one of its replicas:",
    ]
    if services:
        for service in services:
            replicas = ", ".join(service.inference_service_replica_ids) or "none"
            lines.append(
                f"- inference service {service.inference_service_id}: deploy profile "
                f"{service.deploy_profile_path}, profile snapshot "
                f"{service.deployed_profile_snapshot_digest}, replicas {replicas}"
            )
    else:
        lines.append("- no inference service of this model is deployed now.")
    lines += [
        "",
        "Keep at least one replica of your model serving at all times: never undeploy, "
        "restart, redeploy, or move the last replicas that serve it, and never take their "
        "GPUs. Without one, your next model call fails and your task stops halfway. When "
        "a task needs that, stop and tell the operator to do it, or to choose another "
        "model for you first.",
    ]
    return "\n".join(lines)


def current_time_section(now: datetime | None = None) -> str:
    """The prompt's last section: the current UTC time and unix seconds."""
    moment = now or datetime.now(UTC)
    return (
        f"## Current time\n\n{moment.strftime('%Y-%m-%d %H:%M:%S')} UTC "
        f"(unix seconds: {int(moment.timestamp())})"
    )
