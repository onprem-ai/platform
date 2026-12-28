"""``GET /llms.txt``: how an AI agent operates this control plane programmatically.

An agent that is given only the control plane's address looks for ``/llms.txt`` first
(https://llmstxt.org). The answer is for that agent alone: the three ways in (the MCP
endpoint, the HTTP API, the command line), how to get a key, how to work efficiently, and
where the documentation of exactly this release is. It says nothing about the product, its
prices or its hardware: whoever installed this control plane has already chosen it.

Everything that changes is read when the request comes, never copied into the text: the
address from the request's Host header (``browser_origin_url``), the release from the
installed release's record (``installed_build_version``) and the skills from the skills
folder (``list_skills``). The route is open, like ``/api/version``: an agent reads it before
it holds a key, and it says nothing ``/api/version`` and the public repository do not say.
It is no MCP tool and no operation of the OpenAPI document (``include_in_schema=False``).
"""

import asyncio

from fastapi import APIRouter, Request
from fastapi.responses import PlainTextResponse

from control_plane.agent_skills import PLATFORM_REPOSITORY_URL, SkillSummary, list_skills
from control_plane.build_version import installed_build_version
from control_plane.control_plane_addresses import browser_origin_url
from control_plane.software_updates.release_version import ReleaseVersion

LLMS_TXT_PATH = "/llms.txt"

#: The website's documentation: one folder per minor release (``v5.10/``) and the newest
#: release at the root.
WEBSITE_DOCUMENTATION_URL = "https://www.onprem.ai/en/platform/docs/"

router = APIRouter()


def website_documentation_url(release: str) -> str:
    """The website's documentation index (``llms.txt``) of ``release``'s minor version, or
    of the newest release when ``release`` is no release version (a development checkout
    whose package has no version)."""
    try:
        major, minor, _patch = ReleaseVersion.model_validate(release).base_tuple
    except ValueError:
        return f"{WEBSITE_DOCUMENTATION_URL}llms.txt"
    return f"{WEBSITE_DOCUMENTATION_URL}v{major}.{minor}/llms.txt"


def llms_txt(origin: str, release: str, skills: list[SkillSummary]) -> str:
    """The text, for a control plane reached at ``origin`` (``https://10.0.4.10:3443``, or
    ``""`` for paths only) that runs ``release`` and offers ``skills``."""
    skill_lines = "\n".join(f"- `{skill.name}`: {skill.description}" for skill in skills)
    return f"""# onprem.ai control plane

> This control plane runs onprem.ai release {release}. An AI agent operates it through the MCP endpoint, the HTTP API or the command line, with a control plane API key. The three ways in have the same operations as the admin UI, and every change is recorded in the audit log under the key's name.

## Get access

1. A person creates a control plane API key in the admin UI, under Settings > MCP access ({origin}/mcp-access). The key has only the permissions that person gives it. The page also shows a client configuration to copy.
2. Send the key as a bearer token on every request: `Authorization: Bearer <key>`.
3. No key has to be created by hand: a person can copy instructions for their AI agent under Settings > MCP access and give them to you. Ask your person for them. They are not in this text, because they hold a ticket for that person's account.
4. The control plane can use a certificate from its own certificate authority. Download that root certificate under Configuration > Security > Certificates ({origin}/config/security#certificates) and give it to your client. Do not switch off certificate checks.

## Ways in

- MCP endpoint, for agents: {origin}/mcp. Each area has one tool for reads (`<area>_read`) and one for changes (`<area>_change`). `describe_operation` with only `area` lists an area's operations. Operations that remove something are marked destructive. {origin}/mcp/flat has one tool per operation, for clients that search their tools themselves.
- HTTP API: {origin}/api/v1/. Each path ends with what it does (`/api/v1/inference-services/deploy`). Requests and answers are JSON. The OpenAPI document, {origin}/api/v1/openapi.json, describes every route and can be read without a key.
- Command line: `onprem-ai-ctl`, installed on the control plane's machine at `/usr/local/bin/onprem-ai-ctl`. Run `onprem-ai-ctl login {origin.removeprefix("https://") or "<address>"}` once, then `onprem-ai-ctl api GET /api/v1/inference-nodes/list`.

## Work efficiently

- Ask `describe_operation` for an operation's exact arguments and answer before you call it. Do not guess a route or a parameter.
- Read a collection as short rows first, then `get` the one record you need in full. Most collections answer short rows in `list`; inference nodes, inference services, error reports and deploy profiles still answer full records in `list` and short rows in `overview`.
- Add `jmespath` to a read to get only the fields you need, for example `{{"operation": "list", "jmespath": "inference_nodes[].{{name: display_name, status: operator_connection_status.label}}"}}`.
- Search the OpenAPI document. Do not read all of it: it is several hundred kilobytes.
- A refusal gives the reason in `detail`, and the id of the error report in `error_report_id` when one was written. Read the report with `error_reports_read`.

## Skills

Step-by-step procedures for the most common tasks. Load the skill that matches your task before you start, and follow it. Reading a skill needs the key: over MCP with `agent_skills_read`, or with `GET /api/v1/agent-skills/list` and `POST /api/v1/agent-skills/get` (body: `{{"name": "<skill>"}}`).

{skill_lines}

## Documentation

- [On the website, as Markdown]({website_documentation_url(release)}): the documentation of this minor release, one link per page. It can be read without a key.
- Built into this control plane, for release {release} exactly. Reading it needs the key: over MCP with `docs_read`, or with `GET /api/docs/index` and `GET /api/docs/content`.
- [Source code]({PLATFORM_REPOSITORY_URL}): public, with one Git tag per release (`v<version>`). A fix is installed when the tag of the running release contains it. An inference node runs a release of its own, which can be older than the control plane's: `inference_nodes_read`, operation `overview`, field `lifecycle_manager_version`.
"""


@router.get(LLMS_TXT_PATH, include_in_schema=False, response_class=PlainTextResponse)
async def read_llms_txt(http_request: Request) -> PlainTextResponse:
    """How an agent operates this control plane, as Markdown text (``/llms.txt``)."""
    origin = browser_origin_url(http_request, "") or ""
    skills = await asyncio.to_thread(list_skills)
    return PlainTextResponse(
        llms_txt(origin, installed_build_version(), skills), media_type="text/markdown; charset=utf-8"
    )
