"""The control plane as MCP tools, generated from what already exists.

``/mcp`` and ``/mcp/flat`` speak the Model Context Protocol's streamable HTTP
transport (the official ``mcp`` SDK, stateless, JSON responses) and are gated by
the control plane API keys of ``control_plane.control_plane_api_keys``: the gate
verifies the key of every request before the protocol layer answers anything, the
tool list included, and the route call behind a tool verifies it again. Nothing here is
written per operation: one catalog is generated from the application, and two
views of it are served.

**The catalog.** One operation per command route a control plane API key may
reach -- its area from the path, its description from the route's docstring, its
input schema from the route's own request model and query parameters, whether it
only reads or takes something away from the route's verb -- plus one read-only
operation per live channel snapshot, from the channel registry
(``control_plane.live_channels``). Calling an operation calls the route in
process, through the same ASGI app, with the caller's own ``Authorization``
header, so authentication, the administrator check, validation, the audit record
and the error text are the route's, identical to what the browser gets.

**The hierarchical view, at /mcp** (the default). About 120 flat tools cost an
agent some twenty thousand tokens before it has read a word of its task, and tool
choice degrades well before that. So each area is two tools -- ``<area>_read``
for the operations that only read, ``<area>_change`` for the ones that change
state, marked destructive when any of them takes something away. One more tool,
``describe_operation``, answers an area's operations (a line each) and an operation's
complete input schema. A call names its operation and passes its arguments:
``inference_services_change {"operation": "undeploy", "arguments": {...}}``.

**Short where an agent looks first** (issue #60). Agents read the start of an answer of
unknown length (``head -c 1500``) and the start of each tool's description, so the
``initialize`` answer stays within 1500 characters, the skills rule and its task map
first; every tool's description within 100 characters (what it is, its skill, where
its operations are listed); and a long ``describe_operation`` answer starts with a table
of contents and is read one section at a time. The skills
(``control_plane.agent_skills``) stand where the agent acts: an operation's
``describe_operation`` answer starts with its skill, its area's read tool answers the
skill as operation ``how_to``, and a successful answer ends with the skill's next step.

**The flat view, at /mcp/flat.** One tool per operation, for clients that search
their tools themselves. The same catalog, the same validation, the same calls.

**Exactly these two paths, never a redirect.** Each view is one route at its exact
path, answered directly. ``/mcp/`` and ``/mcp/flat/`` are not served: they answer
404 naming the right path, because many clients do not follow a redirect for a POST
(or drop its body), and two spellings of one endpoint are two names for one thing.

**Arguments are checked against the operation's own schema** before the route is
called, in both views. A wrong or missing argument is answered as a tool error
(``isError``) naming each problem and carrying the operation's complete input
schema, so the agent corrects the call in one step instead of guessing.

**A read operation takes an optional ``jmespath`` expression** (issue #455), beside
``arguments`` in the hierarchical view and as one more argument in the flat view. It
is applied to the route's answer before it becomes the tool result, so only what the
agent asked for enters its context; the route and the HTTP API are unchanged. The
expression is checked before the route runs and applied in a limited child process
(``control_plane.jmespath_selection``). ``describe_operation`` answers an operation's
output schema, so an agent can write the expression without a blind first call.

A route stays off the catalog because of what it already declares, never because
it is written into a list here: a route that requires no signed-in user at all
(sign-in, setup, health) is not a command an agent runs; a route whose answer is not JSON (a file download) is not
a tool result, and a route whose request body is not JSON (an archive upload) is
not a tool call. Adding a command route adds its operation -- one extension, one edit.

**A read declares who it answers** (``control_plane.agent_reads``): shared with agents,
replaced by a read made for them, made for agents only, or not for agents. The catalog is
not built when a read declares nothing. A call to a replaced read is refused with the name
of its replacement.

The transport: MCP's streamable HTTP may answer with an SSE-shaped response
stream. This endpoint runs with JSON responses, and in any case MCP is a
protocol for agent clients -- not a frontend real-time transport; the frontend's
one real-time transport stays Socket.IO (CLAUDE.md, transport boundaries).
"""

import json
import logging
import re
from collections.abc import AsyncIterator, Awaitable, Callable, Mapping
from contextlib import AbstractAsyncContextManager, asynccontextmanager
from typing import Any, Literal

import httpx
import mcp_types as types
from fastapi import HTTPException, status
from fastapi.dependencies.models import Dependant
from fastapi.responses import FileResponse, StreamingResponse
from fastapi.routing import APIRoute, iter_route_contexts
from jsonschema import Draft202012Validator, FormatChecker
from mcp.server.context import ServerRequestContext
from mcp.server.lowlevel import Server
from mcp.server.streamable_http_manager import StreamableHTTPSessionManager
from mcp.server.transport_security import TransportSecuritySettings
from pydantic import BaseModel, ConfigDict, Field
from starlette.requests import Request
from starlette.routing import BaseRoute, Route
from starlette.types import ASGIApp, Message, Receive, Scope, Send

from control_plane.agent_skills import (
    IMPROVEMENT_ISSUES_URL,
    SkillPlacement,
    list_skill_placements,
    read_skill,
)
from control_plane import database
from control_plane.agent_reads import (
    AgentReadDeclaration,
    NotForAgents,
    ReplacedForAgents,
    agent_read_declaration,
)
from control_plane.application import ControlPlaneApplication
from control_plane.auth import require_user, verify_bearer_control_plane_api_key
from control_plane.build_version import installed_build_version
from control_plane.conditional_permission import CONDITIONAL_PERMISSION_KEY
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import (
    REFUSAL_CODE_HEADER,
    UNEXPECTED_EXCEPTION_CODE,
    redacted_error_message,
)
from control_plane.error_reports.seed import record_error_report
from control_plane.jmespath_selection import (
    MAXIMUM_EXPRESSION_CHARACTERS,
    JmespathSelectionError,
    compared_values_words,
    expression_problem,
    missing_fields_words,
    select,
    shape_of,
    unquoted_value_hint,
)
from control_plane.live_channels import SNAPSHOT_CHANNELS, SnapshotChannel
from control_plane.outbound_http import AsyncHttpClient
from control_plane.permissions import Permission
from control_plane.request_identity import mark_unauthenticated, mcp_tool_call
from control_plane.short_rows import SHORT_ROWS_KEY
from control_plane.text_sections import (
    LONG_ANSWER_CHARACTERS,
    section_numbers,
    section_text,
    table_of_contents,
)

logger = logging.getLogger("uvicorn.error")

#: The hierarchical view's path on the control plane, exactly (no trailing slash).
MCP_PATH = "/mcp"

#: The flat view's path on the control plane, exactly (no trailing slash).
MCP_FLAT_PATH = f"{MCP_PATH}/flat"

#: What a generated tool name may carry (MCP's own rule: letters, digits, ``_-.``).
_TOOL_NAME_UNSAFE = re.compile(r"[^A-Za-z0-9_]+")

#: The path prefixes stripped from a route path to name its operation: the
#: version segment says nothing an agent needs, and the name stays short.
_PATH_PREFIXES = ("/api/v1/", "/api/")

#: The areas large enough that their second path segment opens an area of its own:
#: ``/api/v1/inference-nodes/model-artifacts/...`` is the ``inference_nodes_model_artifacts``
#: area, so no area lists more operations than an agent reads at a glance.
_AREAS_SPLIT_BY_SECOND_SEGMENT = frozenset({"inference-nodes"})

#: The area of the live channel snapshots.
_LIVE_CHANNELS_AREA = "live_channels"

#: The largest tool result returned whole. A tool answering more than this is
#: truncated with the reason, so one oversized answer cannot exhaust the client's
#: context -- the route itself is unchanged, and a narrower query answers in full.
_MAXIMUM_RESULT_CHARACTERS = 200_000

#: The final path segments of command routes that only read. The API is
#: command-oriented, so a read may be a POST (``/get``, ``/list``); the verb in the
#: path is the route's own declaration of what it does.
_READ_ONLY_VERBS = frozenset(
    {
        "get",
        "list",
        # The short rows an agent reads first, next to a list (CLAUDE.md, overview methods).
        "overview",
        # Reads the records its filters match, with the filters in the body.
        "search",
        # One record made for agents, by an id in the body.
        "detail",
        "inspect",
        "inspect-processes",
        "propose-replica-placement",
        # Answers the file replacements for a chosen GPU memory amount; stores nothing.
        "propose-gpu-memory-edit",
        # Reads the files of the deploy profile an inference service runs.
        "get-running-deploy-profile",
        "begin-deploy",
        "read-archive",
        # logs/read: reads one log, filtered like grep, head and tail.
        "read",
        "retrieve-package",
        "plan-push",
        # Answers a state when it changes or the wait ends (control_plane.wait_for_change).
        "wait-for-change",
        # The deploy profile checker: reads a profile and answers its report.
        "check",
    }
)

#: The verbs that take something away: a client asks before running them. A push
#: replaces a catalog's content, so a file the pushed list leaves out is gone from it.
_DESTRUCTIVE_VERBS = (
    "undeploy", "remove", "revoke", "terminate", "delete", "restart", "clear", "push",
)

_OperationKind = Literal["read", "change"]


class McpOperation(BaseModel):
    """One operation of the catalog: what it is called, what it does, what it takes,
    and how to call what it stands for."""

    model_config = ConfigDict(extra="forbid", strict=True)

    #: The area the operation belongs to, e.g. ``inference_services``.
    area: str
    #: The operation's name inside its area, e.g. ``undeploy``.
    operation: str
    #: The operation's flat tool name, e.g. ``inference_services_undeploy``.
    flat_name: str
    title: str
    #: The route's own description, without the HTTP line.
    summary: str
    description: str
    input_schema: dict[str, Any]
    #: The route's success answer as JSON Schema, for an agent writing a ``jmespath``
    #: expression; None when the route declares no response model, and for a live
    #: channel snapshot.
    output_schema: dict[str, Any] | None
    kind: _OperationKind
    destructive: bool
    #: ``POST /api/v1/...`` for a route; None for a live channel snapshot.
    method: str | None
    path: str | None
    #: The channel a snapshot operation reads; None for a route.
    channel: str | None
    #: Query parameter names, for routes that read their input from the query
    #: string; a route with a request body sends the arguments as JSON instead.
    query_parameter_names: list[str]
    #: The permission every call needs; None for a route any signed-in caller may use.
    required_permission: str | None = None
    #: A second permission some calls need, with what they need it for
    #: (``control_plane.conditional_permission``).
    conditional_permission: dict[str, str] | None = None
    #: A list that answers one short row per record (``control_plane.short_rows``):
    #: where an agent starts, as with an overview.
    short_rows: bool = False
    has_body: bool
    #: Arguments the call sends when the agent leaves them out: the one skill an area's
    #: ``how_to`` answers when the area has only one.
    default_arguments: dict[str, Any] = Field(default_factory=dict)
    #: The flat name of the operation whose route this one calls under another name
    #: (an area's ``how_to`` calls ``agent_skills_get``); None for an operation of its
    #: own. A table of routes counts the route once, as the operation it is.
    alias_of: str | None = None


def _dependency_calls(dependant: Dependant) -> set[Callable[..., Any]]:
    calls: set[Callable[..., Any]] = set()
    for dependency in dependant.dependencies:
        if dependency.call is not None:
            calls.add(dependency.call)
        calls |= _dependency_calls(dependency)
    return calls


def _required_permission(calls: set[Callable[..., Any]]) -> str | None:
    """The permission a route's dependencies ask for (``auth.require_permission``)."""
    for call in calls:
        required = getattr(call, "required_permission", None)
        if required is not None:
            return str(required.value)
    return None


def _snake(text: str) -> str:
    return _TOOL_NAME_UNSAFE.sub("_", text).strip("_")


def _area_and_operation(method: str, path: str) -> tuple[str, str]:
    """The area and the operation name a route path gives: the first path segment
    after the version (the second one too for the split areas) is the area, the rest
    the operation. A method other than GET and POST joins the operation name, since
    only the configuration paths answer several methods."""
    trimmed = path
    for prefix in _PATH_PREFIXES:
        if trimmed.startswith(prefix):
            trimmed = trimmed[len(prefix):]
            break
    segments = [segment for segment in trimmed.split("/") if segment]
    area_length = 2 if segments[0] in _AREAS_SPLIT_BY_SECOND_SEGMENT and len(segments) > 2 else 1
    area = _snake("_".join(segments[:area_length]))
    operation = _snake("_".join(segments[area_length:])) or "get"
    if method not in {"GET", "POST"}:
        operation = f"{operation}_{method.lower()}" if segments[area_length:] else method.lower()
    return area, operation


def operation_kind_of(method: str, path: str) -> tuple[_OperationKind, bool]:
    """Whether a route only reads, and whether it takes something away.

    A GET, or a command whose verb only reads, only reads. Everything else changes
    state, and the ones that take something away (undeploy, remove, revoke,
    terminate, delete, restart) are destructive so a client asks before running
    them.
    """
    verb = path.rstrip("/").rsplit("/", 1)[-1]
    if method == "GET" or (method == "POST" and verb in _READ_ONLY_VERBS):
        return "read", False
    destructive = method == "DELETE" or any(word in verb for word in _DESTRUCTIVE_VERBS)
    return "change", destructive


def _resolve_references(schema: Any, definitions: dict[str, Any], seen: frozenset[str]) -> Any:
    """The route's schema with every ``$ref`` inlined, so a client needs nothing
    else to understand the input. A recursive model keeps its reference at the
    point it would recurse."""
    if isinstance(schema, dict):
        reference = schema.get("$ref")
        if isinstance(reference, str) and reference.startswith("#/components/schemas/"):
            name = reference.rsplit("/", 1)[-1]
            if name in seen or name not in definitions:
                return {"type": "object"}
            return _resolve_references(definitions[name], definitions, seen | {name})
        return {key: _resolve_references(value, definitions, seen) for key, value in schema.items()}
    if isinstance(schema, list):
        return [_resolve_references(item, definitions, seen) for item in schema]
    return schema


def _input_schema(operation: dict[str, Any], definitions: dict[str, Any]) -> dict[str, Any]:
    """The operation's input: the request body's schema, or the query parameters as
    the properties of one object -- closed either way, so an argument the route does
    not take is named as a mistake instead of being dropped."""
    body = operation.get("requestBody", {}).get("content", {}).get("application/json")
    if body is not None:
        schema = _resolve_references(body["schema"], definitions, frozenset())
        if schema.get("type") == "object":
            return schema
        return {
            "type": "object",
            "properties": {"body": schema},
            "required": ["body"],
            "additionalProperties": False,
        }
    properties: dict[str, Any] = {}
    required: list[str] = []
    for parameter in operation.get("parameters", []):
        if parameter.get("in") != "query":
            continue
        properties[parameter["name"]] = _resolve_references(
            parameter.get("schema", {}), definitions, frozenset()
        )
        if parameter.get("description"):
            properties[parameter["name"]]["description"] = parameter["description"]
        if parameter.get("required"):
            required.append(parameter["name"])
    schema: dict[str, Any] = {
        "type": "object",
        "properties": properties,
        "additionalProperties": False,
    }
    if required:
        schema["required"] = required
    return schema


def _output_schema(operation: dict[str, Any], definitions: dict[str, Any]) -> dict[str, Any] | None:
    """The schema of the operation's success answer, every ``$ref`` inlined; None when
    the route declares none (OpenAPI then says only "any JSON")."""
    for status_code, response in sorted(operation.get("responses", {}).items()):
        if not str(status_code).startswith("2"):
            continue
        schema = response.get("content", {}).get("application/json", {}).get("schema")
        if schema:
            return _resolve_references(schema, definitions, frozenset())
    return None


def _takes_json_or_nothing(operation: dict[str, Any]) -> bool:
    """Whether the operation's request body, if it has one, is JSON: an agent's tool call
    carries JSON arguments, so a route that takes an archive or a file is not a tool."""
    content = operation.get("requestBody", {}).get("content")
    return not content or "application/json" in content


def _returns_json(operation: dict[str, Any]) -> bool:
    for response in operation.get("responses", {}).values():
        content = response.get("content")
        if content and "application/json" not in content:
            return False
    return True


def _answers_a_file(route: APIRoute) -> bool:
    """Whether the route answers with a file or a stream rather than JSON, as its
    handler declares it -- OpenAPI describes such a route as JSON, so the
    declaration is the only honest source."""
    returned = route.endpoint.__annotations__.get("return")
    response_classes = [route.response_class, returned]
    return any(
        isinstance(candidate, type) and issubclass(candidate, (FileResponse, StreamingResponse))
        for candidate in response_classes
    )


def _checked_declaration(
    route: APIRoute, method: str, path: str, kind: _OperationKind
) -> AgentReadDeclaration | None:
    """What a read declares about agents; None for a change, which declares nothing."""
    declaration = agent_read_declaration(route.openapi_extra)
    if kind == "read" and declaration is None:
        raise RuntimeError(
            f"{method} {path} reads and does not declare whether agents get it: add "
            "shared_with_agents(), replaced_for_agents(), agents_only() or "
            "not_for_agents() of control_plane.agent_reads to its decorator"
        )
    if kind == "change" and declaration is not None:
        raise RuntimeError(
            f"{method} {path} changes state and declares an agent read; a change is the "
            "same for MCP and the API: remove the declaration"
        )
    return declaration


def _naming_the_replacement(value: Any, replaced_routes: Mapping[str, str]) -> Any:
    """A description, or a schema with every description in it, that names the operation
    agents have wherever it names the route of a replaced read."""
    if isinstance(value, dict):
        return {key: _naming_the_replacement(each, replaced_routes) for key, each in value.items()}
    if isinstance(value, list):
        return [_naming_the_replacement(each, replaced_routes) for each in value]
    if isinstance(value, str):
        for path, replacement in replaced_routes.items():
            value = re.sub(rf"(?:GET\s+)?{re.escape(path)}(?![\w/-])", replacement, value)
    return value


def _route_operations(
    application: ControlPlaneApplication,
) -> tuple[list[McpOperation], dict[tuple[str, str], str]]:
    """Every command route a control plane API key may reach, as an operation, and the
    replaced reads: ``(area, operation)`` -> the ``<area>.<operation>`` to call instead.

    Eligibility is read from what the route already declares -- its dependencies, its
    response type and, for a read, who it answers -- so no route is ever listed here by
    name.
    """
    specification = application.complete_openapi()
    definitions = specification.get("components", {}).get("schemas", {})
    operations: list[McpOperation] = []
    replaced: dict[tuple[str, str], str] = {}
    replaced_routes: dict[str, str] = {}
    for route_context in iter_route_contexts(application.router.routes):
        route = route_context.route
        if not isinstance(route, APIRoute) or not route.include_in_schema:
            continue
        if _answers_a_file(route):
            # A file download is not a tool result.
            continue
        calls = _dependency_calls(route.dependant)
        if require_user not in calls:
            # No signed-in user required: sign-in, setup, health -- not a
            # command an agent runs as an identity.
            continue
        path = route_context.path
        methods = route_context.methods
        if path is None or methods is None:
            # An APIRoute always has both; their absence is a broken invariant
            # in the router walk, never a route to skip quietly.
            raise RuntimeError(
                f"The route {route.name!r} has no path or methods in its route "
                f"context (path={path!r}, methods={methods!r}); the MCP catalog "
                "cannot be generated"
            )
        for method in sorted(methods - {"HEAD", "OPTIONS"}):
            specification_operation = specification["paths"].get(path, {}).get(method.lower())
            if (
                specification_operation is None
                or not _returns_json(specification_operation)
                or not _takes_json_or_nothing(specification_operation)
            ):
                continue
            area, name = _area_and_operation(method, path)
            kind, destructive = operation_kind_of(method, path)
            declaration = _checked_declaration(route, method, path, kind)
            if isinstance(declaration, NotForAgents):
                continue
            if isinstance(declaration, ReplacedForAgents):
                replaced[(area, name)] = declaration.replacement
                replaced_routes[path] = declaration.replacement
                continue
            summary = (
                specification_operation.get("description")
                or specification_operation.get("summary")
                or ""
            ).strip()
            title = specification_operation.get("summary") or name.replace("_", " ").capitalize()
            operations.append(
                McpOperation(
                    area=area,
                    operation=name,
                    flat_name=f"{area}_{name}",
                    title=title,
                    summary=summary,
                    # What it does first: a client that shows only a description's start
                    # shows the purpose, not the route.
                    description=f"{summary}\n\n{method} {path}".strip(),
                    input_schema=_input_schema(specification_operation, definitions),
                    output_schema=_output_schema(specification_operation, definitions),
                    kind=kind,
                    destructive=destructive,
                    method=method,
                    path=path,
                    channel=None,
                    query_parameter_names=[
                        parameter["name"]
                        for parameter in specification_operation.get("parameters", [])
                        if parameter.get("in") == "query"
                    ],
                    has_body="requestBody" in specification_operation,
                    required_permission=_required_permission(calls),
                    conditional_permission=(route.openapi_extra or {}).get(
                        CONDITIONAL_PERMISSION_KEY
                    ),
                    short_rows=bool((route.openapi_extra or {}).get(SHORT_ROWS_KEY)),
                )
            )
    if replaced_routes:
        operations = [
            operation.model_copy(
                update={
                    name: _naming_the_replacement(getattr(operation, name), replaced_routes)
                    for name in ("summary", "description", "input_schema", "output_schema")
                }
            )
            for operation in operations
        ]
    return operations, replaced


def _snapshot_input_schema(entry: SnapshotChannel) -> dict[str, Any]:
    """A live chart channel takes the window to read; every other snapshot, nothing."""
    if entry.window_choices is None:
        return {"type": "object", "properties": {}, "additionalProperties": False}
    return {
        "type": "object",
        "properties": {
            "window_minutes": {
                "type": "integer",
                "enum": entry.window_choices.window_minutes_choices,
                "description": (
                    "How many minutes back the charts reach; omitted, "
                    f"{entry.window_choices.default_window_minutes}."
                ),
            }
        },
        "additionalProperties": False,
    }


def _snapshot_operations() -> list[McpOperation]:
    """One read-only operation per live channel snapshot, from the channel registry."""
    return [
        McpOperation(
            area=_LIVE_CHANNELS_AREA,
            operation=f"snapshot_{entry.name}",
            flat_name=f"{_LIVE_CHANNELS_AREA}_snapshot_{entry.name}",
            title=f"Live snapshot: {entry.name}",
            summary=entry.description,
            description=(
                f"{entry.description}. The current payload of the {entry.name!r} live "
                "channel -- the same data the control plane's pages show, from the "
                "same builder. null when the channel has nothing to say right now."
            ),
            input_schema=_snapshot_input_schema(entry),
            output_schema=None,
            kind="read",
            destructive=False,
            method=None,
            path=None,
            channel=entry.name,
            query_parameter_names=[],
            has_body=False,
            required_permission=Permission.LIVE_CHANNELS_READ.value,
        )
        for entry in SNAPSHOT_CHANNELS.values()
    ]


class McpCatalog:
    """Every MCP operation of one application, by area -- the one source both views
    and the operator surface table read -- and the skills that are the procedure for
    them (``control_plane.agent_skills``, each skill's ``metadata``)."""

    def __init__(
        self,
        operations: list[McpOperation],
        skills: list[SkillPlacement] | None = None,
        replaced: Mapping[tuple[str, str], str] | None = None,
    ) -> None:
        self.operations = operations
        self.skills: list[SkillPlacement] = list(skills or [])
        self.by_flat_name: dict[str, McpOperation] = {}
        self.by_area: dict[str, dict[str, McpOperation]] = {}
        #: ``(area, operation)`` -> the skills that are its procedure.
        self.skills_by_operation: dict[tuple[str, str], list[SkillPlacement]] = {}
        for skill in self.skills:
            for reference in skill.operations:
                area, _, name = reference.partition(".")
                self.skills_by_operation.setdefault((area, name), []).append(skill)
        for operation in operations:
            if operation.flat_name in self.by_flat_name:
                raise RuntimeError(
                    f"Two operations generate the MCP tool name {operation.flat_name!r} "
                    f"({operation.path or operation.channel}); rename one route so every "
                    "operation name is unique"
                )
            self.by_flat_name[operation.flat_name] = operation
            self.by_area.setdefault(operation.area, {})[operation.operation] = operation
        unknown = sorted(
            f"{skill.name}: {area}.{name}"
            for (area, name), skills in self.skills_by_operation.items()
            for skill in skills
            if name not in self.by_area.get(area, {})
        )
        if unknown:
            raise RuntimeError(
                "These skills name, in metadata.operations, an operation the MCP catalog "
                f"does not have: {', '.join(unknown)}; correct the skill's metadata"
            )
        #: ``(area, operation)`` of a read agents no longer get -> the read to call instead.
        self.replacements: dict[tuple[str, str], McpOperation] = {}
        for (area, name), replacement in (replaced or {}).items():
            new_area, _, new_name = replacement.partition(".")
            instead = self.by_area.get(new_area, {}).get(new_name)
            if instead is None or instead.kind != "read":
                raise RuntimeError(
                    f"The read {area}.{name} declares the replacement {replacement!r}, which "
                    "is no read operation of the MCP catalog; name one as <area>.<operation>"
                )
            self.replacements[(area, name)] = instead

    def replacement_of_flat_name(self, flat_name: str) -> McpOperation | None:
        """The read to call instead of the replaced one that had this flat tool name."""
        for (area, name), instead in self.replacements.items():
            if f"{area}_{name}" == flat_name:
                return instead
        return None

    def skills_of(self, operation: McpOperation) -> list[SkillPlacement]:
        """The skills that are the procedure for one operation."""
        return self.skills_by_operation.get((operation.area, operation.operation), [])

    def skills_of_area(
        self, area: str, kind: _OperationKind | None = None
    ) -> list[SkillPlacement]:
        """The skills of an area's operations (of one kind when ``kind`` is given), by
        name, each once."""
        found: dict[str, SkillPlacement] = {}
        for operation in self.by_area.get(area, {}).values():
            if kind is None or operation.kind == kind:
                for skill in self.skills_of(operation):
                    found.setdefault(skill.name, skill)
        return [found[name] for name in sorted(found)]


#: The operation of an area's read tool that answers the skill for the area's tasks.
HOW_TO_OPERATION = "how_to"

#: The route the ``how_to`` operations call: the skill, read from its source.
_SKILL_ROUTE = "/api/v1/agent-skills/get"


def _how_to_operations(
    operations: list[McpOperation], skills: list[SkillPlacement]
) -> list[McpOperation]:
    """One ``how_to`` operation per area that has a skill: it answers the skill itself,
    through the same route as ``agent_skills_read`` ``get``, so a procedure has one home
    (its SKILL.md) and the agent finds it in the tool it already uses (issue #60, A4)."""
    areas = {operation.area for operation in operations}
    names_by_area: dict[str, list[str]] = {}
    tasks = {skill.name: skill.task for skill in skills}
    for skill in skills:
        for reference in skill.operations:
            area = reference.partition(".")[0]
            if area in areas and skill.name not in names_by_area.setdefault(area, []):
                names_by_area[area].append(skill.name)
    how_tos: list[McpOperation] = []
    for area, names in sorted(names_by_area.items()):
        names.sort()
        properties: dict[str, Any] = {
            "name": {
                "type": "string",
                "enum": names,
                "description": (
                    "The skill to read: "
                    + "; ".join(f"{name} ({tasks[name]})" for name in names)
                    + (f". Omitted, {names[0]}." if len(names) == 1 else ".")
                ),
            },
            "section": {
                "type": "integer",
                "minimum": 0,
                "description": (
                    "Optional. One section, by its number in the answer's table_of_contents."
                ),
            },
        }
        schema: dict[str, Any] = {
            "type": "object",
            "properties": properties,
            "additionalProperties": False,
        }
        if len(names) > 1:
            schema["required"] = ["name"]
        summary = (
            "The procedure for this area's tasks: the skill "
            + " or ".join(f"{name} ({tasks[name]})" for name in names)
            + ", its "
            "steps and the documents it points to, read from the skill itself. Read it "
            "before a task it is for, and follow it."
        )
        how_tos.append(
            McpOperation(
                area=area,
                operation=HOW_TO_OPERATION,
                flat_name=f"{area}_{HOW_TO_OPERATION}",
                title=f"How to: {area.replace('_', ' ')}",
                summary=summary,
                description=f"{summary}\n\nPOST {_SKILL_ROUTE}",
                input_schema=schema,
                output_schema=None,
                kind="read",
                destructive=False,
                method="POST",
                path=_SKILL_ROUTE,
                channel=None,
                query_parameter_names=[],
                has_body=True,
                required_permission=Permission.DOCUMENTATION_READ.value,
                default_arguments={"name": names[0]} if len(names) == 1 else {},
                alias_of="agent_skills_get",
            )
        )
    return how_tos


def generate_mcp_catalog(
    application: ControlPlaneApplication, skills: list[SkillPlacement] | None = None
) -> McpCatalog:
    """The catalog of one application: its route operations, its live channel
    snapshots, and a ``how_to`` per area that has a skill. ``skills`` defaults to the
    skills the control plane ships."""
    placements = list_skill_placements() if skills is None else skills
    route_operations, replaced = _route_operations(application)
    operations = route_operations + _snapshot_operations()
    return McpCatalog(
        operations + _how_to_operations(operations, placements), placements, replaced
    )


# ---------------------------------------------------------------------------
# The two views
# ---------------------------------------------------------------------------

#: The one tool that answers an operation's complete description and input schema.
DESCRIBE_OPERATION_TOOL = "describe_operation"

#: The argument a read operation takes to select part of its answer, named after the
#: language it takes so an agent never writes jq syntax into it.
JMESPATH_ARGUMENT = "jmespath"

#: The operation name of a collection's short rows (CLAUDE.md, overview methods): the
#: one an agent reads first, marked so in every listing.
OVERVIEW_OPERATION = "overview"

#: A read answer longer than this carries a second text block telling the agent how to
#: read less next time: the area's overview, and a jmespath expression built from the
#: answer's own fields. Below it an answer is cheap enough to read whole.
_LARGE_ANSWER_CHARACTERS = 20_000

#: How a read tool's ``jmespath`` argument is described to the agent; ``example`` is an
#: expression over the operation's own answer when one is known.
#: The example a read takes when its own answer's shape is not known here: placeholders,
#: never another collection's real fields.
_GENERIC_JMESPATH_EXAMPLE = "<list>[?<field>=='<value>'].{a: <field_a>, b: <field_b>}"


def _jmespath_property(
    example: str | None = None, *, of_operation: str | None = None
) -> dict[str, Any]:
    """The ``jmespath`` argument, described by one example over real field names (this
    tool's own, or for an area tool one of its operations', when known). What it does and
    what a wrong path costs is in the server instructions, once."""
    where = f" for {of_operation}" if of_operation is not None else ""
    description = f"JMESPath{where}: {example or _GENERIC_JMESPATH_EXAMPLE}"
    return {
        "type": "string",
        "maxLength": MAXIMUM_EXPRESSION_CHARACTERS,
        "description": description,
    }


#: The fields an example selects first: the ones that name a record.
_NAMING_FIELDS = ("display_name", "name", "title", "deploy_profile_path", "routing_model_id")

#: How many fields an example selects: enough to show the syntax, few enough to stay short.
_EXAMPLE_FIELDS = 3


def _example_fields(names: list[str]) -> list[str]:
    """The fields an example keeps: the record's id, then what names it, then the rest in
    order -- the fields an agent most often wants from a list."""
    ids = [name for name in names if name.endswith("_id")][:1]
    naming = [name for name in _NAMING_FIELDS if name in names and name not in ids][:1]
    rest = [name for name in names if name not in ids and name not in naming]
    return (ids + naming + rest)[:_EXAMPLE_FIELDS]


def _projection(collection: str, fields: list[str]) -> str:
    return f"{collection}[].{{" + ", ".join(f"{field}: {field}" for field in fields) + "}"


def _example_from_schema(schema: dict[str, Any] | None) -> str | None:
    """A jmespath expression over an answer of this schema: the first list of records
    projected to a few fields, or a few fields of the record itself; None when the
    schema says nothing to select by."""
    if not schema:
        return None
    if schema.get("type") == "array":
        item_properties = list((schema.get("items") or {}).get("properties") or {})
        return _projection("", _example_fields(item_properties)) if item_properties else None
    properties: dict[str, Any] = schema.get("properties") or {}
    for name, property_schema in properties.items():
        item_properties = list(
            ((property_schema or {}).get("items") or {}).get("properties") or {}
        )
        if (property_schema or {}).get("type") == "array" and item_properties:
            return _projection(name, _example_fields(item_properties))
    fields = _example_fields(list(properties))
    if not fields:
        return None
    return "{" + ", ".join(f"{field}: {field}" for field in fields) + "}"


def _example_from_answer(answer: Any) -> str | None:
    """The same kind of expression, read off an answer itself: for a long answer of an
    operation whose schema is not declared."""
    if isinstance(answer, list) and answer and isinstance(answer[0], dict):
        return _projection("", _example_fields(list(answer[0])))
    if isinstance(answer, dict):
        for name, value in answer.items():
            if isinstance(value, list) and value and isinstance(value[0], dict):
                return _projection(name, _example_fields(list(value[0])))
        fields = _example_fields(list(answer))
        if fields:
            return "{" + ", ".join(f"{field}: {field}" for field in fields) + "}"
    return None


def _area_tool_name(area: str, kind: _OperationKind) -> str:
    return f"{area}_{kind}"


def _one_line(text: str) -> str:
    first = text.strip().split("\n\n", 1)[0]
    return " ".join(first.split())


def _flat_input_schema(operation: McpOperation) -> dict[str, Any]:
    """A flat tool's input: the operation's own, plus ``jmespath`` for a read."""
    if operation.kind != "read":
        return operation.input_schema
    properties = operation.input_schema.get("properties", {})
    if JMESPATH_ARGUMENT in properties:
        raise RuntimeError(
            f"The read operation {operation.flat_name!r} has an argument named "
            f"{JMESPATH_ARGUMENT!r}, which the MCP endpoint adds to every read tool; "
            "rename the route's argument"
        )
    return {
        **operation.input_schema,
        "properties": {
            **properties,
            JMESPATH_ARGUMENT: _jmespath_property(_example_from_schema(operation.output_schema)),
        },
    }


def _is_overview(operation: McpOperation) -> bool:
    """Where an agent starts reading a collection: a list that declares short rows
    (``deploy_profiles_list`` of ``model_catalog``), or an overview beside a list that
    still answers full records (``overview`` itself, or ``<collection>_overview`` in an
    area that holds several collections)."""
    return operation.kind == "read" and (
        operation.short_rows
        or operation.operation == OVERVIEW_OPERATION
        or operation.operation.endswith(f"_{OVERVIEW_OPERATION}")
    )


def _overview_of_list(operation: McpOperation, catalog: McpCatalog) -> McpOperation | None:
    """The overview beside a list (``list`` → ``overview``, ``deploy_profiles_list`` →
    ``deploy_profiles_overview``); None for any other operation."""
    if operation.kind != "read":
        return None
    if operation.operation == "list":
        name = OVERVIEW_OPERATION
    elif operation.operation.endswith("_list"):
        name = operation.operation.removesuffix("_list") + f"_{OVERVIEW_OPERATION}"
    else:
        return None
    return catalog.by_area.get(operation.area, {}).get(name)


#: The most values of a vocabulary an answer's shape names: every value of the
#: vocabularies the overviews carry (a replica's deploy stages included), so a filter
#: never has to guess one.
_SHAPE_ENUM_VALUES = 24


def _non_null(schema: dict[str, Any] | None) -> dict[str, Any]:
    """The schema of a value that may be null (``anyOf: [X, null]``), as X."""
    schema = schema or {}
    variants = [
        each for each in schema.get("anyOf") or [] if (each or {}).get("type") != "null"
    ]
    return variants[0] if len(variants) == 1 else schema


def _rows_of(schema: dict[str, Any] | None) -> tuple[str, dict[str, Any]] | None:
    """The answer's list of records: its key and the schema of one record; None when the
    answer has none."""
    for name, property_schema in ((schema or {}).get("properties") or {}).items():
        array = _non_null(property_schema)
        items = _non_null(array.get("items"))
        if array.get("type") == "array" and items.get("properties"):
            return name, items
    return None


def _field_shape(name: str, schema: dict[str, Any] | None, *, depth: int = 1) -> str:
    """One field as an agent writes a filter against it: its name, its values when it has
    a vocabulary (``state (a|b|c)``), and one level of what it holds (``gpus[]{model,
    memory}``)."""
    value = _non_null(schema)
    enum = value.get("enum")
    if enum:
        shown = "|".join(str(each) for each in enum[:_SHAPE_ENUM_VALUES])
        more = "|..." if len(enum) > _SHAPE_ENUM_VALUES else ""
        return f"{name} ({shown}{more})"
    if value.get("type") == "boolean":
        # A flag reads as one, so `[?flag]` is the filter an agent writes.
        return f"{name} (bool)"
    if value.get("type") == "array":
        items = _non_null(value.get("items"))
        if items.get("properties") and depth > 0:
            inner = ", ".join(
                _field_shape(each, sub, depth=depth - 1)
                for each, sub in items["properties"].items()
            )
            return f"{name}[]{{{inner}}}"
        return f"{name}[]"
    if value.get("properties") and depth > 0:
        inner = ", ".join(
            _field_shape(each, sub, depth=depth - 1) for each, sub in value["properties"].items()
        )
        return f"{name}{{{inner}}}"
    return name


def _answer_shape(operation: McpOperation) -> str | None:
    """The answer of an overview as one line: its list key, the fields of one row (with
    vocabularies and one level of nesting), and its other top-level fields:
    ``{inference_nodes: [{inference_node_id, connection_status (connected|lost), ...}],
    total}``. None when the output schema declares no list of records."""
    rows = _rows_of(operation.output_schema)
    if rows is None:
        return None
    key, row = rows
    fields = ", ".join(_field_shape(name, schema) for name, schema in row["properties"].items())
    others = [
        name for name in ((operation.output_schema or {}).get("properties") or {}) if name != key
    ]
    rest = "".join(f", {name}" for name in others)
    return f"{{{key}: [{{{fields}}}]{rest}}}"


#: The most characters of an answer's shape written two levels deep; a longer one is
#: written one level deep, so the shape stays a line an agent reads at a glance.
_MAXIMUM_SHAPE_CHARACTERS = 1500


def _schema_shape(operation: McpOperation) -> str | None:
    """Any read's answer as one line, its fields two levels deep (one when that is too
    long): ``{status, components[]{name, state (ok|failed)}}``. None for a change or an
    answer the route declares no schema for."""
    if operation.kind != "read":
        return None
    answer = _non_null(operation.output_schema)
    # An answer that is a list at the top (the documentation index) is shaped by its items.
    is_list = answer.get("type") == "array"
    properties = (_non_null(answer.get("items")) if is_list else answer).get("properties")
    if not properties:
        return None
    shape = ""
    for depth in (2, 1, 0):
        shape = "{" + ", ".join(
            _field_shape(name, schema, depth=depth) for name, schema in properties.items()
        ) + "}"
        if len(shape) <= _MAXIMUM_SHAPE_CHARACTERS:
            break
    return f"[{shape}]" if is_list else shape


def _argument_names(operation: McpOperation) -> list[str]:
    """The operation's arguments: required ones bare, optional ones with ``?``."""
    properties = operation.input_schema.get("properties") or {}
    if set(properties) == {"body"}:
        properties = (operation.input_schema["properties"]["body"] or {}).get("properties") or {}
    required = set(operation.input_schema.get("required") or [])
    return [name if name in required else f"{name}?" for name in properties]


def _arguments_of(operation: McpOperation) -> str:
    """The operation's arguments as a listing names them; empty for an operation without
    arguments."""
    names = _argument_names(operation)
    return f"Arguments: {', '.join(names)}. " if names else ""


def _takes_a_list(operation: McpOperation, argument: str) -> bool:
    """Whether the operation's schema declares the argument as a list."""
    schema = (operation.input_schema.get("properties") or {}).get(argument) or {}
    return any(each.get("type") == "array" for each in (schema, *schema.get("anyOf", [])))


def _reading_order(operation: McpOperation) -> tuple[bool, bool, str]:
    """Overviews first, and of these the ones that need no argument: there a reader
    without any id can start."""
    overview = _is_overview(operation)
    return not overview, overview and bool(operation.input_schema.get("required")), operation.operation


def _overview_operations(area_operations: dict[str, McpOperation]) -> list[McpOperation]:
    """The area's overviews, in reading order."""
    return sorted(
        (each for each in area_operations.values() if _is_overview(each)), key=_reading_order
    )


def _named(operation: McpOperation, *, hierarchical: bool) -> str:
    """How an agent calls an operation in this view."""
    return f"operation `{operation.operation}`" if hierarchical else f"`{operation.flat_name}`"


def _starts_here(operation: McpOperation, catalog: McpCatalog, *, hierarchical: bool) -> str:
    """The note that steers an agent to the cheap read: an overview is where to start (with
    the fields of its rows, so the first expression needs no lookup), and a list with an
    overview beside it answers full records. Empty for any other operation."""
    if _is_overview(operation):
        shape = _answer_shape(operation)
        answers = f" Answers {shape}." if shape else ""
        return f"START HERE: short rows.{answers} "
    overview = _overview_of_list(operation, catalog)
    if overview is not None:
        return f"Full records, long: start with {_named(overview, hierarchical=hierarchical)}. "
    return ""


#: The most characters of a tool's description in tools/list (issue #60): what the tool
#: is, its skill, and where its detail is. An agent that reads only the start of each
#: description sees all of it; the detail is one ``describe_operation`` call away.
MAXIMUM_TOOL_DESCRIPTION_CHARACTERS = 100


def _skill_note(skills: list[SkillPlacement], room: int) -> str:
    """The skills a tool's description names, in at most ``room`` characters: every
    name when they fit, else the first with ``how_to`` for the rest, else ``how_to``
    alone. The first skill is the one with the most of the tool's operations."""
    if not skills:
        return ""
    names = [skill.name for skill in skills]
    label = "Skill" if len(names) == 1 else "Skills"
    for note in (
        f" {label}: {', '.join(names)}.",
        f" Skills: {names[0]}, more: {HOW_TO_OPERATION}.",
        f" Skills: {HOW_TO_OPERATION}.",
    ):
        if len(note) <= room:
            return note
    return ""


def _within_budget(*parts: str) -> str:
    """The parts that fit into the description budget, in their order of importance:
    the first always, each next one only when it still fits."""
    text = parts[0]
    for part in parts[1:]:
        if part and len(text) + len(part) <= MAXIMUM_TOOL_DESCRIPTION_CHARACTERS:
            text += part
    return text[:MAXIMUM_TOOL_DESCRIPTION_CHARACTERS]


def _first_sentence(text: str, limit: int) -> str:
    """The first sentence of a route's description, cropped at a word to ``limit``
    characters with an ellipsis; the whole text is ``describe_operation``'s answer."""
    line = _one_line(text)
    end = re.search(r"(?<=[a-z0-9)`'])[.:;](\s|$)", line)
    sentence = line[: end.start() + 1] if end else line
    if len(sentence) <= limit:
        return sentence
    cropped = sentence[: max(limit - 1, 1)].rsplit(" ", 1)[0].rstrip(",;:")
    return f"{cropped}…"


#: The shortest room a flat tool's own sentence keeps beside its skills.
_MINIMUM_SENTENCE_CHARACTERS = 40


def _flat_description(operation: McpOperation, catalog: McpCatalog) -> str:
    """A flat tool's description in at most 100 characters: where to start (START HERE
    for an overview, the overview beside a long list), the first sentence of what it
    does, and its skills."""
    overview = _overview_of_list(operation, catalog)
    if _is_overview(operation):
        start = "START HERE. "
    elif overview is not None:
        start = f"Long: start with {overview.flat_name}. "
    else:
        start = ""
    destructive = " Destructive." if operation.destructive else ""
    room = MAXIMUM_TOOL_DESCRIPTION_CHARACTERS - len(start) - len(destructive)
    skill = _skill_note(catalog.skills_of(operation), room - _MINIMUM_SENTENCE_CHARACTERS)
    sentence = _first_sentence(operation.summary or operation.title, room - len(skill))
    return _within_budget(start + sentence + skill, destructive)


def _area_description(area: str, kind: _OperationKind, catalog: McpCatalog) -> str:
    """An area tool's description in at most 100 characters: what the area is, that
    ``describe_operation`` lists its operations, its skills, and where to start."""
    verb = "Read" if kind == "read" else "Change"
    # The read tool answers every skill of the area (its how_to); the change tool names
    # the skills of its own operations.
    skills = (
        catalog.skills_of_area(area, kind) if kind == "change" else []
    ) or catalog.skills_of_area(area)
    # The skill that is the procedure for most of the area's operations comes first.
    operations = list(catalog.by_area[area].values())
    skills.sort(key=lambda skill: -sum(skill in catalog.skills_of(each) for each in operations))
    overviews = [
        each.operation
        for each in _overview_operations(catalog.by_area[area])
        if each.kind == kind
    ]
    base = f"{verb} {area.replace('_', ' ')}; list operations: {DESCRIBE_OPERATION_TOOL}."
    return _within_budget(
        base,
        _skill_note(skills, MAXIMUM_TOOL_DESCRIPTION_CHARACTERS - len(base)),
        f" Start: {overviews[0]}." if overviews else "",
    )


def _flat_tools(catalog: McpCatalog) -> list[types.Tool]:
    tools = [
        types.Tool(
            name=operation.flat_name,
            title=operation.title,
            description=_flat_description(operation, catalog),
            # No outputSchema: a client validates structured content against it, and a
            # jmespath selection is by design not the declared shape. The output schema
            # is describe_operation's answer instead.
            input_schema=_flat_input_schema(operation),
            annotations=types.ToolAnnotations(
                read_only_hint=operation.kind == "read",
                destructive_hint=None if operation.kind == "read" else operation.destructive,
                open_world_hint=False,
            ),
        )
        for operation in catalog.operations
    ]
    tools.append(
        types.Tool(
            name=DESCRIBE_OPERATION_TOOL,
            title="Describe a tool",
            description=(
                "One tool in full: its skill, what it does, its arguments, its answer's "
                "schema, a jmespath example."
            ),
            input_schema={
                "type": "object",
                "properties": {
                    "tool": {
                        "type": "string",
                        "description": "The tool's name, as tools/list names it.",
                    },
                    "section": {
                        "type": "integer",
                        "minimum": 0,
                        "description": (
                            "Optional, for a long answer: one section, by its number in the "
                            "answer's table of contents."
                        ),
                    },
                },
                "required": ["tool"],
                "additionalProperties": False,
            },
            annotations=types.ToolAnnotations(read_only_hint=True, open_world_hint=False),
        )
    )
    return tools


def _listing_line(operation: McpOperation, catalog: McpCatalog) -> str:
    """One operation as an area's listing names it: destructive or not, where to start,
    what it does, its skill, and its argument names, so a call needs no lookup first."""
    skills = catalog.skills_of(operation)
    return (
        f"- {operation.operation}"
        + (" (destructive)" if operation.destructive else "")
        + f": {_starts_here(operation, catalog, hierarchical=True)}"
        + f"{_one_line(operation.summary) or operation.title}"
        + (f" Skill: {', '.join(skill.name for skill in skills)}." if skills else "")
        + (f" {_arguments_of(operation)}".rstrip() if _arguments_of(operation) else "")
    )


def _area_listing(area: str, catalog: McpCatalog) -> str:
    """An area's operations, one section per tool (the read tool first), the overview
    first in each: what ``describe_operation`` answers for an area alone. Markdown, so a
    long listing starts with its table of contents and is read one section at a time."""
    parts: list[str] = []
    skills = catalog.skills_of_area(area)
    if skills:
        parts.append(
            "Skills, the procedure for this area's tasks (read with operation "
            f"`{HOW_TO_OPERATION}` of {_area_tool_name(area, 'read')}): "
            + "; ".join(f"{skill.name} ({skill.task})" for skill in skills)
            + "."
        )
    for kind in ("read", "change"):
        operations = [each for each in catalog.by_area[area].values() if each.kind == kind]
        if not operations:
            continue
        lines = "\n".join(
            _listing_line(operation, catalog)
            for operation in sorted(
                operations, key=_reading_order
            )
        )
        parts.append(f"## {_area_tool_name(area, kind)}\n\n{lines}")
    return "\n\n".join(parts)


def _hierarchical_tools(catalog: McpCatalog) -> list[types.Tool]:
    tools: list[types.Tool] = []
    for area in sorted(catalog.by_area):
        for kind in ("read", "change"):
            operations = [
                operation
                for operation in catalog.by_area[area].values()
                if operation.kind == kind
            ]
            if not operations:
                continue
            # What a property is stands in the instructions, once: every session pays for
            # each copy here. Only the argument names of the read to start with are named,
            # because agents call it without a lookup and guess them.
            properties: dict[str, Any] = {
                "operation": {
                    "type": "string",
                    "enum": sorted(each.operation for each in operations),
                },
                "arguments": {"type": "object"},
            }
            if kind == "read":
                starts = _overview_operations(catalog.by_area[area])
                if starts and (names := _argument_names(starts[0])):
                    properties["arguments"]["description"] = (
                        f"For {starts[0].operation}: {', '.join(names)}"
                    )
                # The example comes from this area's own answers -- its overview's when it
                # has one -- so it never shows another area's fields.
                examples = [
                    (each.operation, example)
                    for each in sorted(
                        operations, key=_reading_order
                    )
                    if (example := _example_from_schema(each.output_schema)) is not None
                ]
                properties[JMESPATH_ARGUMENT] = (
                    _jmespath_property(examples[0][1], of_operation=examples[0][0])
                    if examples
                    else _jmespath_property()
                )
            verb = "Read" if kind == "read" else "Change"
            tools.append(
                types.Tool(
                    name=_area_tool_name(area, kind),
                    title=f"{verb} {area.replace('_', ' ')}",
                    description=_area_description(area, kind, catalog),
                    input_schema={
                        "type": "object",
                        "properties": properties,
                        "required": ["operation"],
                        "additionalProperties": False,
                    },
                    annotations=types.ToolAnnotations(
                        read_only_hint=kind == "read",
                        destructive_hint=(
                            None if kind == "read" else any(each.destructive for each in operations)
                        ),
                        open_world_hint=False,
                    ),
                )
            )
    tools.append(
        types.Tool(
            name=DESCRIBE_OPERATION_TOOL,
            title="Describe an operation",
            description=(
                "An area's operations (only `area`), or one operation in full: the skill to "
                "follow, arguments, answer."
            ),
            input_schema={
                "type": "object",
                "properties": {
                    "area": {
                        "type": "string",
                        "enum": sorted(catalog.by_area),
                        "description": (
                            "The area, the prefix of its tool names. A tool's name "
                            "(model_catalog_read) names its whole area."
                        ),
                    },
                    "operation": {
                        "type": "string",
                        "description": (
                            "The operation's name; omitted, the answer lists the area's "
                            "operations."
                        ),
                    },
                    "section": {
                        "type": "integer",
                        "minimum": 0,
                        "description": (
                            "Optional, for a long answer: one section, by its number in the "
                            "answer's table of contents."
                        ),
                    },
                },
                "required": ["area"],
                "additionalProperties": False,
            },
            annotations=types.ToolAnnotations(read_only_hint=True, open_world_hint=False),
        )
    )
    return tools


def _permission_facts(operation: McpOperation, held: frozenset[str] | None) -> dict[str, Any]:
    """The permission an operation needs and, with the caller's permissions, whether the
    caller has it, so a missing one shows before the work and not at its last step."""
    facts: dict[str, Any] = {"needs_permission": operation.required_permission}
    if held is not None:
        facts["you_have_it"] = (
            operation.required_permission is None or operation.required_permission in held
        )
    if operation.conditional_permission is not None:
        also = dict(operation.conditional_permission)
        facts["some_calls_also_need"] = (
            also if held is None else {**also, "you_have_it": also["permission"] in held}
        )
    return facts


def _description_of(
    operation: McpOperation,
    *,
    hierarchical: bool,
    with_output_schema: bool = False,
    held_permissions: frozenset[str] | None = None,
) -> dict[str, Any]:
    """What ``describe_operation`` and a refused call answer about one operation. The
    output schema only on ``describe_operation`` itself: a refused call is about the
    input, and the output schema of a large answer is long."""
    description = {
        "area": operation.area,
        "operation": operation.operation,
        "tool": (
            _area_tool_name(operation.area, operation.kind) if hierarchical else operation.flat_name
        ),
        "title": operation.title,
        "only_reads": operation.kind == "read",
        "destructive": operation.destructive,
        "route": f"{operation.method} {operation.path}" if operation.method else None,
        **_permission_facts(operation, held_permissions),
        "description": operation.summary,
        "input_schema": operation.input_schema,
    }
    if with_output_schema:
        shape = (
            _answer_shape(operation) if _is_overview(operation) else _schema_shape(operation)
        )
        if shape is not None:
            # Where an agent starts: the answer's fields, to write a filter against.
            description["answer_shape"] = shape
        description["output_schema"] = operation.output_schema
        description["selects_with_jmespath"] = operation.kind == "read"
        description["jmespath_example"] = (
            _example_from_schema(operation.output_schema) if operation.kind == "read" else None
        )
    return description


#: The one format checked before a route runs: an id. Other formats (date-time and
#: the like) the routes parse more leniently than JSON Schema would, so they stay the
#: route's to judge.
_ID_FORMAT_CHECKER = FormatChecker(formats=("uuid",))


def _argument_problems(operation: McpOperation, arguments: Any) -> list[str]:
    """Every way ``arguments`` does not fit the operation's input schema, in words."""
    if not isinstance(arguments, dict):
        return [f"`arguments` must be an object, not {type(arguments).__name__}"]
    problems: list[str] = []
    properties = operation.input_schema.get("properties", {})
    for error in sorted(
        Draft202012Validator(
            operation.input_schema, format_checker=_ID_FORMAT_CHECKER
        ).iter_errors(arguments),
        key=lambda each: list(each.absolute_path),
    ):
        location = "/".join(str(part) for part in error.absolute_path)
        if error.validator == "additionalProperties" and not location:
            unknown = sorted(set(arguments) - set(properties))
            for name in unknown:
                close = [known for known in properties if name in known or known in name]
                hint = f"; did you mean {' or '.join(repr(each) for each in close)}?" if close else ""
                problems.append(f"{name!r} is not an argument of this operation{hint}")
            continue
        if error.validator == "required" and not location:
            # One error per missing argument, each carrying the whole required list.
            for name in error.validator_value:
                problem = _missing_argument_problem(name, properties)
                if name not in arguments and problem not in problems:
                    problems.append(problem)
            continue
        if error.validator == "format" and error.validator_value == "uuid":
            # A name where an id belongs: the route would refuse it with a parser's
            # words; this says what to pass and where it comes from.
            problems.append(
                f"{location}: {error.instance!r} is not an id (a UUID); a name is not "
                "accepted here. The area's overview (or list) answers each record's id."
            )
            continue
        problems.append(f"{location or 'arguments'}: {error.message}")
    return problems


def _missing_argument_problem(name: str, properties: dict[str, Any]) -> str:
    """One missing required argument, with the values it takes when it has a vocabulary."""
    vocabulary = properties.get(name, {}).get("enum")
    if vocabulary:
        return (
            f"{name!r} is required; it takes "
            f"{' or '.join(repr(each) for each in vocabulary)}"
        )
    return f"{name!r} is required"


def _text_result(payload: Any, *, is_error: bool = False) -> types.CallToolResult:
    # Compact JSON (issue #338, M2): indentation is a fifth to two fifths of an answer
    # and tells a model nothing the brackets do not.
    text = (
        payload
        if isinstance(payload, str)
        else json.dumps(payload, separators=(",", ":"), ensure_ascii=False, default=str)
    )
    if len(text) > _MAXIMUM_RESULT_CHARACTERS:
        text = (
            text[:_MAXIMUM_RESULT_CHARACTERS]
            + f"\n... truncated: the answer is {len(text)} characters, more than the "
            f"{_MAXIMUM_RESULT_CHARACTERS} one tool result carries. Narrow the query "
            f"(an id, a filter) or select the fields you need with `{JMESPATH_ARGUMENT}` "
            "for the complete answer."
        )
    return types.CallToolResult(
        content=[types.TextContent(type="text", text=text)], is_error=is_error
    )


def _compact(value: Any) -> str:
    return json.dumps(value, separators=(",", ":"), ensure_ascii=False, default=str)


def _contents_line(length: int, entries: list[str]) -> str:
    return (
        f"{length} characters, {len(entries)} sections; `section` (a number) reads one. "
        + "; ".join(entries)
    )


def _json_with_contents(payload: dict[str, Any]) -> str:
    """A JSON object as compact text; longer than ``LONG_ANSWER_CHARACTERS``, it starts
    with a ``table_of_contents``: its length and each top-level key with its number and
    the character it starts at (issue #60, B1)."""
    text = _compact(payload)
    if len(text) <= LONG_ANSWER_CHARACTERS:
        return text
    contents = ""
    pieces: list[str] = []
    for _ in range(5):
        # The positions depend on the contents' own length: repeat until they settle.
        pieces = [f'"table_of_contents":{_compact(contents)}']
        position = 1 + len(pieces[0])
        entries: list[str] = []
        for number, (key, value) in enumerate(payload.items(), start=1):
            piece = f"{_compact(key)}:{_compact(value)}"
            position += 1  # the comma before it
            entries.append(f"{number} {key} @{position}")
            pieces.append(piece)
            position += len(piece)
        settled = _contents_line(position + 1, entries)
        if settled == contents:
            break
        contents = settled
    return "{" + ",".join(pieces) + "}"


#: The most characters of an output schema ``describe_operation`` answers inline; a
#: longer one (a schema whose definitions repeat once inlined runs to tens of
#: thousands) is read as its own section, and ``answer_shape`` carries its fields.
MAXIMUM_INLINE_OUTPUT_SCHEMA_CHARACTERS = 2000


def _output_schema_by_section(payload: dict[str, Any]) -> dict[str, Any]:
    """The description with a long output schema replaced by where to read it."""
    schema = payload.get("output_schema")
    if schema is None:
        return payload
    length = len(_compact(schema))
    if length <= MAXIMUM_INLINE_OUTPUT_SCHEMA_CHARACTERS:
        return payload
    number = list(payload).index("output_schema") + 1
    return {
        **payload,
        "output_schema": (
            f"{length} characters, so not inline: answer_shape names its fields; "
            f"`section` {number} reads it whole."
        ),
    }


def _json_section(payload: dict[str, Any], section: int) -> dict[str, Any] | None:
    """One top-level key of a long JSON answer, by its number in its table of contents."""
    keys = list(payload)
    if not 1 <= section <= len(keys):
        return None
    return {keys[section - 1]: payload[keys[section - 1]]}


def _how_to_named(area: str, *, hierarchical: bool) -> str:
    return (
        f"operation `{HOW_TO_OPERATION}` of {_area_tool_name(area, 'read')}"
        if hierarchical
        else f"`{area}_{HOW_TO_OPERATION}`"
    )


def _procedure(
    operation: McpOperation, catalog: McpCatalog, *, hierarchical: bool
) -> str | None:
    """The skill an operation is part of, to follow before running it: the skill whole
    when there is one, the choice when there are several; None for an operation without
    a skill (issue #60, A1)."""
    skills = catalog.skills_of(operation)
    if not skills:
        return None
    how_to = _how_to_named(operation.area, hierarchical=hierarchical)
    if len(skills) > 1:
        choices = " or ".join(f"`{skill.name}` ({skill.task})" for skill in skills)
        return (
            f"Procedure: skill {choices}. Read the one for your task with {how_to} and "
            "follow it before you run this operation."
        )
    skill = read_skill(skills[0].name)
    if skill is None:
        raise RuntimeError(
            f"The skill {skills[0].name!r} is in the MCP catalog but cannot be read"
        )
    contents = table_of_contents(skill.body)
    head = (
        f"Procedure: skill `{skill.name}` ({skills[0].task}). Follow it before you run "
        "this operation; the operation's own description follows the skill."
    )
    if contents:
        head += f"\nThe skill: {contents} ({how_to} with `section`.)"
    return f"{head}\n\n{skill.body}"


#: The most characters of the whole ``initialize`` answer, JSON-RPC envelope included
#: (issue #60): an agent that reads only its first 1500 characters reads all of it.
MAXIMUM_INITIALIZE_CHARACTERS = 1500


def _task_map(skills: list[SkillPlacement]) -> str:
    return "; ".join(f"{skill.task}: {skill.name}" for skill in skills)


def server_instructions(skills: list[SkillPlacement], *, hierarchical: bool) -> str:
    """The MCP server's instructions, in the order an agent needs them: the skills rule
    and the task map first, then how to call and read, then where the rest is. The whole
    ``initialize`` answer stays within ``MAXIMUM_INITIALIZE_CHARACTERS``; everything else
    is one call away (issue #60)."""
    if hierarchical:
        read_skill_call = "agent_skills_read, operation get, argument name"
        docs = "docs_read operation content (group guides, topic automation, file apis-and-cli.md)"
        tools = (
            "Tools: <area>_read, <area>_change; pass operation, arguments. "
            "describe_operation: area alone = its operations; with operation = arguments, "
            "answer. Read little: overview, then get; jmespath (not jq) = only fields you "
            "need, wrong path answers the fields."
        )
    else:
        read_skill_call = "agent_skills_get, argument name"
        docs = "docs_content (group guides, topic automation, file apis-and-cli.md)"
        tools = (
            "One tool per operation. describe_operation with tool answers one (arguments, "
            "answer schema). Read little: a collection's <area>_overview first, then "
            "<area>_get; every read takes jmespath to keep only the fields you need."
        )
    return (
        "onprem.ai control plane. Before a task below or any change: read its skill, "
        f"follow it: {read_skill_call}. Tasks: {_task_map(skills)}. "
        f"{tools} Destructive operation: user confirms first. Use these tools alone, no SSH. "
        f"Step impossible or calls wasted: tell user, offer issue at {IMPROVEMENT_ISSUES_URL} "
        "(tried, got, fix; no names, addresses or data of this installation). More (live "
        f"snapshots, HTTP API, OpenAPI): {docs}."
    )


class ControlPlaneMcpServer:
    """The MCP server over one control-plane application, in one of the two views.

    The catalog is generated once, on the first request, when every router is
    included.
    """

    def __init__(
        self, application: ControlPlaneApplication, *, hierarchical: bool, client: AsyncHttpClient
    ) -> None:
        self._application = application
        self._hierarchical = hierarchical
        self._catalog: McpCatalog | None = None
        self._client = client
        self.server = Server(
            "onprem-ai-control-plane",
            version=installed_build_version(),
            title="onprem.ai control plane",
            instructions=server_instructions(list_skill_placements(), hierarchical=hierarchical),
            on_list_tools=self._list_tools,
            on_call_tool=self._call_tool,
        )

    @property
    def client(self) -> AsyncHttpClient:
        """The in-process client the tools' route calls travel on."""
        return self._client

    def catalog(self) -> McpCatalog:
        if self._catalog is None:
            self._catalog = generate_mcp_catalog(self._application)
        return self._catalog

    async def _list_tools(
        self,
        _context: ServerRequestContext[Any],
        _params: types.PaginatedRequestParams | None,
    ) -> types.ListToolsResult:
        catalog = self.catalog()
        tools = _hierarchical_tools(catalog) if self._hierarchical else _flat_tools(catalog)
        return types.ListToolsResult(tools=tools)

    async def _call_tool(
        self,
        context: ServerRequestContext[Any],
        params: types.CallToolRequestParams,
    ) -> types.CallToolResult:
        tool_arguments = params.arguments or {}
        client = getattr(context.request, "client", None)
        client_ip = getattr(client, "host", None)
        with mcp_tool_call(client_ip, through_mcp_endpoint=True):
            try:
                return await self._call_tool_as(context, params, tool_arguments)
            except Exception as error:  # noqa: BLE001 -- the endpoint's boundary: reported and answered
                # The MCP SDK would answer this with the exception's own text and the
                # code 0. A tool result reaches the agent's model, a protocol error
                # mostly does not, so the agent reads what happened and what to do.
                return await self._failed_call(params.name, tool_arguments, error, client_ip)

    async def _failed_call(
        self, tool_name: str, tool_arguments: dict[str, Any], error: Exception, client_ip: str | None
    ) -> types.CallToolResult:
        """A tool call this control plane failed to answer, through a defect of its own:
        an error report for the developers, and for the agent whether it may repeat it."""
        operation = tool_arguments.get("operation") if self._hierarchical else None
        called = f"{tool_name} {operation}" if isinstance(operation, str) else tool_name
        logger.exception("The MCP tool call %s failed (%s): %s", called, type(error).__name__, error)
        error_report_id = await record_error_report(
            domain="mcp",
            operation=f"mcp tool call: {called}",
            error=ErrorDetailView(
                code=UNEXPECTED_EXCEPTION_CODE,
                message=redacted_error_message(str(error)) or type(error).__name__,
                retryable=self._only_reads(tool_name),
                context={},
            ),
            exception=error,
            involved_object_ids={},
            request_capture=None,
            authenticated_user_id=None,
            client_ip=client_ip,
        )
        next_step = (
            "The call only reads, so nothing was changed: repeat it."
            if self._only_reads(tool_name)
            else "The change may or may not have been made: read the state before you repeat it."
        )
        return _text_result(
            {
                "error": (
                    f"The control plane failed to answer {called}. This is a defect of the "
                    f"control plane, not of your call. {next_step} If it fails again, give "
                    "the operator the error report id."
                ),
                "error_report_id": error_report_id,
            },
            is_error=True,
        )

    def _only_reads(self, tool_name: str) -> bool:
        if tool_name == DESCRIBE_OPERATION_TOOL:
            return True
        if self._hierarchical:
            return tool_name.endswith("_read")
        operation = self.catalog().by_flat_name.get(tool_name)
        return operation is not None and operation.kind == "read"

    async def _call_tool_as(
        self,
        context: ServerRequestContext[Any],
        params: types.CallToolRequestParams,
        tool_arguments: dict[str, Any],
    ) -> types.CallToolResult:
        """A tool call, with every route call it makes traced as the ``mcp`` caller's."""
        headers = getattr(context.request, "headers", None)
        authorization = headers.get("authorization") if headers is not None else None
        if authorization is None:
            return _text_result(
                "This call carries no control plane API key; the MCP endpoint "
                "only accepts calls with 'Authorization: Bearer <control plane API "
                "key>'.",
                is_error=True,
            )
        return await self.call_tool_with_credential(
            params.name, tool_arguments, {"Authorization": authorization}
        )

    def tools(self) -> list[types.Tool]:
        """Every tool this view offers, as tools/list answers them."""
        catalog = self.catalog()
        return _hierarchical_tools(catalog) if self._hierarchical else _flat_tools(catalog)

    async def call_tool_with_credential(
        self, name: str, tool_arguments: dict[str, Any], credential_headers: dict[str, str]
    ) -> types.CallToolResult:
        """Call one tool of this view, its route calls carrying ``credential_headers``.

        The credential is the caller's own -- ``Authorization: Bearer`` for an MCP
        client, the browser session's ``Cookie`` for the DevOps agent acting for the
        signed-in account -- so every route checks it the way it checks the pages'
        and the scripts' calls. The caller marks the calls as an agent's tool calls
        (``mcp_tool_call``)."""
        if not self._hierarchical:
            if name == DESCRIBE_OPERATION_TOOL:
                return self._describe_flat(
                    tool_arguments, await self._held_permissions(credential_headers)
                )
            operation = self.catalog().by_flat_name.get(name)
            if operation is None:
                instead = self.catalog().replacement_of_flat_name(name)
                if instead is not None:
                    return self._replaced(instead)
                return _text_result(
                    f"There is no tool named {name!r}; tools/list names every "
                    "tool this control plane offers.",
                    is_error=True,
                )
            arguments = dict(tool_arguments)
            expression = (
                arguments.pop(JMESPATH_ARGUMENT, None) if operation.kind == "read" else None
            )
            return await self._run(operation, arguments, credential_headers, expression)
        if name == DESCRIBE_OPERATION_TOOL:
            return self._describe(tool_arguments, await self._held_permissions(credential_headers))
        return await self._call_area_tool(name, tool_arguments, credential_headers)

    async def _held_permissions(self, credential_headers: dict[str, str]) -> frozenset[str]:
        """What the caller may do, as its account and its key's scopes give it."""
        response = await self._client.get("/api/auth/me", headers=dict(credential_headers))
        if not response.is_success:
            raise RuntimeError(
                f"the caller's permissions could not be read: HTTP {response.status_code} "
                f"{response.text[:500]}"
            )
        return frozenset(response.json()["permissions"])

    def _replaced(self, instead: McpOperation) -> types.CallToolResult:
        """The refusal of a read agents no longer get: what to call instead."""
        call = (
            f'{_area_tool_name(instead.area, instead.kind)} {{"operation": "{instead.operation}"}}'
            if self._hierarchical
            else instead.flat_name
        )
        return _text_result(f"Replaced: call {call}. Nothing was run.", is_error=True)

    def _describe_flat(
        self, tool_arguments: dict[str, Any], held: frozenset[str]
    ) -> types.CallToolResult:
        """The flat view's describe_operation: one tool, named as tools/list names it, or
        by area and operation as the hierarchical view names it."""
        section = tool_arguments.get("section")
        tool_arguments = {key: value for key, value in tool_arguments.items() if key != "section"}
        if set(tool_arguments) == {"area", "operation"}:
            area = str(self._area_named(tool_arguments["area"]))
            named = self.catalog().by_area.get(area, {}).get(
                str(tool_arguments["operation"])
            )
            if named is not None:
                return self._described(named, section, held)
        unknown = sorted(set(tool_arguments) - {"tool"})
        name = tool_arguments.get("tool")
        operation = self.catalog().by_flat_name.get(str(name)) if name is not None else None
        instead = self.catalog().replacement_of_flat_name(str(name))
        if not unknown and instead is not None:
            return self._replaced(instead)
        if unknown or operation is None:
            problems = [
                f"{each!r} is not an argument of {DESCRIBE_OPERATION_TOOL}" for each in unknown
            ]
            if name is None:
                problems.append("'tool' is required")
            elif operation is None:
                problems.append(f"there is no tool named {name!r}; tools/list names every tool")
            return _text_result(
                {
                    "error": (
                        f"{DESCRIBE_OPERATION_TOOL} takes `tool` (and `section` for one part "
                        "of a long answer); nothing was described."
                    ),
                    "problems": problems,
                },
                is_error=True,
            )
        return self._described(operation, section, held)

    def _described(
        self, operation: McpOperation, section: Any, held: frozenset[str]
    ) -> types.CallToolResult:
        """describe_operation's answer for one operation: the procedure first when the
        operation has a skill, then the description as JSON, which starts with its table
        of contents when it is long; with ``section``, one key of that JSON."""
        payload = _description_of(
            operation,
            hierarchical=self._hierarchical,
            with_output_schema=True,
            held_permissions=held,
        )
        if section is not None:
            part = _json_section(payload, section) if isinstance(section, int) else None
            if part is None:
                return _text_result(
                    {
                        "error": f"The description has no section {section!r}.",
                        "sections": list(range(1, len(payload) + 1)),
                    },
                    is_error=True,
                )
            return _text_result(part)
        blocks: list[types.ContentBlock] = []
        procedure = _procedure(operation, self.catalog(), hierarchical=self._hierarchical)
        if procedure is not None:
            blocks.append(types.TextContent(type="text", text=procedure))
        blocks.append(
            types.TextContent(type="text", text=_json_with_contents(_output_schema_by_section(payload)))
        )
        return types.CallToolResult(content=blocks, is_error=False)

    def _described_area(self, area: str, section: Any) -> types.CallToolResult:
        """describe_operation's answer for an area alone: its skills and its operations,
        one section per tool, with a table of contents when it is long."""
        listing = _area_listing(area, self.catalog())
        if section is not None:
            text = section_text(listing, section) if isinstance(section, int) else None
            if text is None:
                return _text_result(
                    {
                        "error": f"The {area} area's listing has no section {section!r}.",
                        "sections": section_numbers(listing),
                    },
                    is_error=True,
                )
            return _text_result(text)
        contents = table_of_contents(listing)
        return _text_result(f"{contents}\n\n{listing}" if contents else listing)

    def _area_named(self, name: Any) -> Any:
        """The area a caller named: the area itself, or one of its two tools. The skills
        and the tool list write `model_catalog_read`, so an agent passes that as the area
        of `model_catalog`; it is answered, not refused. Any other value is returned as it
        came, for the refusal that names the areas."""
        by_area = self.catalog().by_area
        text = str(name)
        if text in by_area:
            return text
        for suffix in ("_read", "_change"):
            if text.endswith(suffix) and text.removesuffix(suffix) in by_area:
                return text.removesuffix(suffix)
        return name

    def _describe(
        self, tool_arguments: dict[str, Any], held: frozenset[str]
    ) -> types.CallToolResult:
        section = tool_arguments.get("section")
        tool_arguments = {key: value for key, value in tool_arguments.items() if key != "section"}
        if "area" in tool_arguments:
            tool_arguments["area"] = self._area_named(tool_arguments["area"])
        # The flat view's form ({"tool": "inference_nodes_list"}) names one operation as
        # surely as area and operation do: answered, not refused (agents switch views).
        if set(tool_arguments) == {"tool"}:
            named = self.catalog().by_flat_name.get(str(tool_arguments["tool"]))
            if named is not None:
                return self._described(named, section, held)
        if set(tool_arguments) == {"area"} and str(tool_arguments["area"]) in self.catalog().by_area:
            return self._described_area(str(tool_arguments["area"]), section)
        expected = ("area", "operation")
        unknown = sorted(set(tool_arguments) - set(expected))
        missing = [each for each in expected if tool_arguments.get(each) is None]
        if unknown or missing:
            # Named before the lookup, so a misnamed argument is answered as itself
            # and never as an area named None.
            problems = [
                f"{each!r} is not an argument of {DESCRIBE_OPERATION_TOOL}" for each in unknown
            ] + [f"{each!r} is required" for each in missing]
            return _text_result(
                {
                    "error": (
                        f"{DESCRIBE_OPERATION_TOOL} takes `area`, and `operation` for one "
                        "operation (`section` for one part of a long answer); nothing was "
                        "described."
                    ),
                    "problems": problems,
                    "areas": sorted(self.catalog().by_area),
                },
                is_error=True,
            )
        area = tool_arguments["area"]
        name = tool_arguments["operation"]
        instead = self.catalog().replacements.get((str(area), str(name)))
        if instead is not None:
            return self._replaced(instead)
        area_operations = self.catalog().by_area.get(str(area))
        if area_operations is None:
            return _text_result(
                {
                    "error": f"There is no area named {area!r}.",
                    "areas": sorted(self.catalog().by_area),
                },
                is_error=True,
            )
        operation = area_operations.get(str(name))
        if operation is None:
            return _text_result(
                {
                    "error": f"The {area} area has no operation named {name!r}.",
                    "operations": sorted(area_operations),
                },
                is_error=True,
            )
        return self._described(operation, section, held)

    async def _call_area_tool(
        self, tool_name: str, tool_arguments: dict[str, Any], credential_headers: dict[str, str]
    ) -> types.CallToolResult:
        catalog = self.catalog()
        area, _, kind = tool_name.rpartition("_")
        # Before the area is looked up: its last read may be the one that was replaced.
        replacement = catalog.replacements.get((area, str(tool_arguments.get("operation"))))
        if kind == "read" and replacement is not None:
            return self._replaced(replacement)
        area_operations = catalog.by_area.get(area)
        if area_operations is None or kind not in {"read", "change"}:
            # A flat view's tool name (inference_nodes_overview) is an operation of an
            # area tool here: say which tool and operation it is.
            flat = catalog.by_flat_name.get(tool_name)
            instead = (
                f" In this view it is {_area_tool_name(flat.area, flat.kind)!r} with "
                f'{{"operation": "{flat.operation}"}}.'
                if flat is not None
                else " Tools here are <area>_read and <area>_change, each taking an "
                "`operation`."
            )
            return _text_result(
                f"There is no tool named {tool_name!r}.{instead} tools/list names every "
                "tool this control plane offers.",
                is_error=True,
            )
        accepted_keys = {"operation", "arguments"} | (
            {JMESPATH_ARGUMENT} if kind == "read" else set()
        )
        unknown_keys = sorted(set(tool_arguments) - accepted_keys)
        name = tool_arguments.get("operation")
        operation = area_operations.get(str(name))
        if operation is None or operation.kind != kind:
            offered = sorted(
                each.operation for each in area_operations.values() if each.kind == kind
            )
            elsewhere = (
                f" It is a {operation.kind} operation: call "
                f"{_area_tool_name(area, operation.kind)!r}."
                if operation is not None
                else ""
            )
            return _text_result(
                {
                    "error": f"{tool_name!r} has no operation named {name!r}.{elsewhere}",
                    "operations": offered,
                },
                is_error=True,
            )
        if unknown_keys == [JMESPATH_ARGUMENT]:
            return _text_result(
                {
                    "error": (
                        f"`{JMESPATH_ARGUMENT}` selects part of a read operation's answer; "
                        f"{tool_name!r} changes state, so nothing was run. Read the result "
                        f"with the area's read tool and select there."
                    ),
                },
                is_error=True,
            )
        if unknown_keys:
            takes = (
                f"`operation`, `arguments` and `{JMESPATH_ARGUMENT}`"
                if kind == "read"
                else "`operation` and `arguments`"
            )
            return _text_result(
                {
                    "error": (
                        f"{tool_name!r} takes only {takes}; "
                        f"{', '.join(repr(each) for each in unknown_keys)} belong inside "
                        "`arguments`."
                    ),
                    **_description_of(operation, hierarchical=True),
                },
                is_error=True,
            )
        return await self._run(
            operation,
            tool_arguments.get("arguments", {}),
            credential_headers,
            tool_arguments.get(JMESPATH_ARGUMENT),
        )

    async def _run(
        self,
        operation: McpOperation,
        arguments: Any,
        credential_headers: dict[str, str],
        expression: Any = None,
    ) -> types.CallToolResult:
        """Run one operation; with ``expression`` (a read's ``jmespath``), answer only
        the part of its answer the expression selects."""
        if operation.default_arguments and isinstance(arguments, dict):
            arguments = {**operation.default_arguments, **arguments}
        problems = _argument_problems(operation, arguments)
        if expression is not None:
            # Checked before the route runs, so a wrong expression costs nothing.
            problem = expression_problem(expression)
            if problem is not None:
                problems.append(problem)
        if problems:
            return _text_result(
                {
                    "error": "The arguments do not fit this operation; nothing was run.",
                    "problems": problems,
                    **_description_of(operation, hierarchical=self._hierarchical),
                },
                is_error=True,
            )
        request_headers = dict(credential_headers)
        if operation.channel is not None:
            # Through the live channel command, so the control plane API key is
            # checked on the same path every other call takes.
            response = await self._client.post(
                "/api/v1/live-channels/get",
                json={"channel": operation.channel, **arguments},
                headers=request_headers,
            )
            return await self._selected_result_of(response, expression, operation)
        if operation.method is None or operation.path is None:
            raise RuntimeError(
                f"The MCP operation {operation.flat_name!r} names neither a route nor a "
                "channel; the catalog is broken"
            )
        if operation.has_body:
            body = arguments["body"] if set(arguments) == {"body"} else arguments
            response = await self._client.request(
                operation.method, operation.path, json=body, headers=request_headers
            )
        else:
            query = {
                # A list goes as the argument repeated, the way the route reads a list.
                key: (
                    json.dumps(value)
                    if isinstance(value, dict)
                    or (isinstance(value, list) and not _takes_a_list(operation, key))
                    else value
                )
                for key, value in arguments.items()
                if value is not None
            }
            response = await self._client.request(
                operation.method, operation.path, params=query, headers=request_headers
            )
        result = await self._selected_result_of(response, expression, operation)
        return self._with_next_step(result, response, operation, arguments)

    def _with_next_step(
        self,
        result: types.CallToolResult,
        response: httpx.Response,
        operation: McpOperation,
        arguments: dict[str, Any],
    ) -> types.CallToolResult:
        """A successful answer of an operation a skill names a next step for, with that
        step as a last text block: the skill's own words, where the agent already is
        (issue #60, A2). A dry run gets the dry run's step when the skill has one."""
        if not response.is_success or result.is_error:
            return result
        reference = f"{operation.area}.{operation.operation}"
        for skill in self.catalog().skills_of(operation):
            # A dry run changed nothing: the step after a real run does not follow it.
            step = skill.next_steps.get(
                f"{reference}.dry_run" if arguments.get("dry_run") is True else reference
            )
            if step:
                return types.CallToolResult(
                    content=[
                        *result.content,
                        types.TextContent(type="text", text=f"Next (skill {skill.name}): {step}"),
                    ],
                    is_error=result.is_error,
                )
        return result

    def _with_reading_hint(
        self, result: types.CallToolResult, response: httpx.Response, operation: McpOperation
    ) -> types.CallToolResult:
        """A long read answer, with a second text block that says how to read less next
        time: the area's overview, when it has one and this is not it, and a jmespath
        expression over this answer's own fields. The answer's own block stays exactly
        the route's JSON."""
        text = "".join(
            block.text for block in result.content if isinstance(block, types.TextContent)
        )
        if len(text) <= _LARGE_ANSWER_CHARACTERS:
            return result
        try:
            payload: Any = response.json()
        except ValueError:
            payload = None
        example = _example_from_answer(payload) or _example_from_schema(operation.output_schema)
        ways: list[str] = []
        if (
            operation.operation != OVERVIEW_OPERATION
            and OVERVIEW_OPERATION in self.catalog().by_area.get(operation.area, {})
        ):
            ways.append(
                f"operation `{OVERVIEW_OPERATION}` of {_area_tool_name(operation.area, 'read')} "
                "answers one short row per record"
                if self._hierarchical
                else f"`{operation.area}_{OVERVIEW_OPERATION}` answers one short row per record"
            )
        if example is not None:
            ways.append(
                f"`{JMESPATH_ARGUMENT}` keeps only the fields you need, for example "
                f"{JMESPATH_ARGUMENT}: \"{example}\""
            )
        if not ways:
            return result
        hint = (
            f"This answer is {len(text):,} characters. To read less next time: "
            + "; ".join(ways)
            + "."
        )
        return types.CallToolResult(
            content=[*result.content, types.TextContent(type="text", text=hint)],
            is_error=result.is_error,
        )

    async def _selected_result_of(
        self, response: httpx.Response, expression: str | None, operation: McpOperation
    ) -> types.CallToolResult:
        """The route's answer as a tool result, reduced to what ``expression`` selects.

        A refusal is never filtered: its reason is answered whole. An expression that
        fails on the answer is a tool error naming why, with the answer's shape to write
        the next expression from -- never the unfiltered answer, which is what the agent
        asked not to receive. A selection that is empty says so, with the shape too,
        so a wrong path is not mistaken for an empty result; a field of the expression
        that no object has is named beside the selection, because its null reads as a
        fact. A long read answered whole
        says how to read less next time."""
        if not response.is_success:
            return self._result_of(response)
        if expression is None:
            result = self._result_of(response)
            if operation.kind == "read":
                return self._with_reading_hint(result, response, operation)
            return result
        try:
            payload: Any = response.json()
        except ValueError:
            return _text_result(
                {
                    "error": (
                        f"The operation ran, but its answer is not JSON, so `{JMESPATH_ARGUMENT}` "
                        "cannot select from it. Call it again without the expression."
                    ),
                },
                is_error=True,
            )
        try:
            selection = await select(
                payload, expression, maximum_characters=_MAXIMUM_RESULT_CHARACTERS
            )
        except JmespathSelectionError as error:
            return _text_result(
                {
                    "error": (
                        f"The operation ran (it only reads), but `{JMESPATH_ARGUMENT}` could not "
                        f"be applied: {error}."
                    ),
                    "answer_shape": shape_of(payload),
                },
                is_error=True,
            )
        selected = selection.selected
        missing = missing_fields_words(selection.missing_fields)
        if selected is None or selected == [] or selected == {}:
            nothing: dict[str, Any] = {
                "selected": selected,
                "note": (
                    f"`{JMESPATH_ARGUMENT}` selected nothing. "
                    + (missing or "Every field it looked up exists: no item matched.")
                    + " "
                    + compared_values_words(selection.compared_values)
                ).strip()
                + " The answer's shape is below.",
            }
            # The most common slip, named when the expression shows it.
            hint = unquoted_value_hint(expression)
            if hint is not None:
                nothing["likely_cause"] = hint
            nothing["answer_shape"] = shape_of(payload)
            return _text_result(nothing)
        result = _text_result(selected)
        if not missing:
            return result
        # The selection's own block stays exactly the selected JSON.
        note = f"{missing} Its null above = absent, not empty."
        return types.CallToolResult(
            content=[*result.content, types.TextContent(type="text", text=note)],
            is_error=result.is_error,
        )

    @staticmethod
    def _result_of(response: httpx.Response) -> types.CallToolResult:
        """The route's answer as a tool result: the JSON body on success; on a
        refusal, the status and the route's own complete reason, unchanged."""
        try:
            payload: Any = response.json()
        except ValueError:
            payload = response.text
        if response.is_success:
            return _text_result(payload)
        detail = payload.get("detail", payload) if isinstance(payload, dict) else payload
        result: dict[str, Any] = {"status": response.status_code, "detail": detail}
        # The refusal's stable code, which a route sends in the X-Refusal-Code
        # header: an agent decides on it, not on the sentence.
        refusal_code = response.headers.get(REFUSAL_CODE_HEADER)
        if refusal_code:
            result["refusal_code"] = refusal_code
        error_report_id = payload.get("error_report_id") if isinstance(payload, dict) else None
        if isinstance(error_report_id, str) and error_report_id:
            # The report the route's failure wrote, so the agent can name it.
            result["error_report_id"] = error_report_id
        return _text_result(result, is_error=True)


class _RequireControlPlaneApiKey:
    """Verifies the request's control plane API key before the MCP layer sees it.

    Every request to the endpoint -- ``initialize``, ``tools/list``, a tool call --
    passes only with a key that verifies: known, not revoked, not expired, its account
    active and allowed by the single sign-on rule (``control_plane.auth``, the check
    every route makes). Anything else is answered here with HTTP 401 (429 when the
    address presented too many wrong keys), the
    ``WWW-Authenticate`` challenge an MCP client expects and the reason, and never
    reaches the protocol layer, so the tool list is answered to nobody without a key
    that works. The route call behind a tool still verifies the key itself.

    The request is marked for the error trace policy: no Authorization header is
    unauthenticated (a browser session is not a credential this endpoint takes), a
    header that is not a key that verifies is rejected, a key that verifies is
    authenticated.
    """

    def __init__(self, app: ASGIApp) -> None:
        self._app = app

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http":
            await self._app(scope, receive, send)
            return
        request = Request(scope, receive)
        if not request.headers.get("authorization"):
            mark_unauthenticated(scope)
            await self._refuse(
                send,
                status.HTTP_401_UNAUTHORIZED,
                "The MCP endpoint requires 'Authorization: Bearer <control plane API "
                "key>'. Create a control plane API key under Settings → MCP access.",
            )
            return
        try:
            # The database the routes themselves read, looked up per request.
            await verify_bearer_control_plane_api_key(request, database.session_factory)
        except HTTPException as refused:
            await self._refuse(send, refused.status_code, refused.detail, refused.headers)
            return
        await self._app(scope, receive, send)

    @staticmethod
    async def _refuse(
        send: Send,
        status_code: int,
        detail: Any,
        headers: Mapping[str, str] | None = None,
    ) -> None:
        """Answer the refusal with its own headers (a 429's ``Retry-After``); without
        any, with the challenge a 401 needs."""
        body = json.dumps({"detail": detail}).encode("utf-8")
        refusal_headers = headers or {"WWW-Authenticate": "Bearer"}
        await send(
            {
                "type": "http.response.start",
                "status": status_code,
                "headers": [
                    (b"content-type", b"application/json"),
                    *(
                        (name.lower().encode("ascii"), value.encode("ascii"))
                        for name, value in refusal_headers.items()
                    ),
                    (b"content-length", str(len(body)).encode("ascii")),
                ],
            }
        )
        await send({"type": "http.response.body", "body": body})


class _NotServedWithTrailingSlash:
    """Answers a view's path spelled with a trailing slash: 404, naming the path
    that is served. Never a redirect -- a client that follows a redirect for a POST
    may drop its body, and the client is told the one spelling to configure."""

    def __init__(self, served_path: str, view_name: str) -> None:
        self._body = json.dumps(
            {"detail": f"The {view_name} is {served_path}, without a trailing slash."}
        ).encode("utf-8")

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        await send(
            {
                "type": "http.response.start",
                "status": 404,
                "headers": [
                    (b"content-type", b"application/json"),
                    (b"content-length", str(len(self._body)).encode("ascii")),
                ],
            }
        )
        await send({"type": "http.response.body", "body": self._body})


#: The largest failure body read back to add an error report id to it; an MCP failure
#: answer is one JSON object, far below this.
_FAILURE_BODY_MAXIMUM_BYTES = 1 << 20


class _TracedFailures:
    """Sends every failed answer of an MCP path through the error trace policy.

    A success streams through untouched. A failure (status 400 or above) is held until
    it is complete, traced with its own sentence -- the 401 of a missing credential or
    of a key that does not verify, the 404 of a trailing slash, a request the protocol layer refused -- and sent with
    ``error_report_id`` added to its JSON body when the policy wrote a report. Each
    tool call's own route call is traced where it runs, as the ``mcp`` caller's.
    """

    def __init__(self, app: ASGIApp, route_label: str) -> None:
        self._app = app
        self._route_label = route_label

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if scope["type"] != "http":
            await self._app(scope, receive, send)
            return
        held_start: Message | None = None
        held_body = bytearray()

        async def holding_send(message: Message) -> None:
            nonlocal held_start
            if message["type"] == "http.response.start" and message["status"] >= 400:
                held_start = message
                return
            if held_start is None:
                await send(message)
                return
            if message["type"] == "http.response.body":
                held_body.extend(message.get("body", b"")[: _FAILURE_BODY_MAXIMUM_BYTES])
                if not message.get("more_body", False):
                    await self._send_traced(scope, receive, send, held_start, bytes(held_body))

        await self._app(scope, receive, holding_send)

    async def _send_traced(
        self, scope: Scope, receive: Receive, send: Send, start: Message, body: bytes
    ) -> None:
        # Imported here: the error report handlers import the authentication code,
        # which this module's own imports reach first.
        from control_plane.error_reports.http import trace_refusal

        status_code = int(start["status"])
        payload: Any = None
        try:
            payload = json.loads(body) if body else None
        except ValueError:
            payload = None
        detail = payload.get("detail") if isinstance(payload, dict) else None
        if detail is None and isinstance(payload, dict):
            detail = payload.get("error")
        reason = (
            detail
            if isinstance(detail, str)
            else json.dumps(detail)
            if detail is not None
            else body.decode("utf-8", errors="replace")
        ) or f"HTTP {status_code}"
        error_report_id = await trace_refusal(
            Request(scope, receive),
            status_code=status_code,
            message=reason,
            route_label=self._route_label,
        )
        headers = list(start.get("headers") or [])
        if error_report_id is not None and isinstance(payload, dict):
            payload["error_report_id"] = error_report_id
            body = json.dumps(payload).encode("utf-8")
            headers = [
                (name, value) for name, value in headers if name.lower() != b"content-length"
            ] + [(b"content-length", str(len(body)).encode("ascii"))]
        await send({**start, "headers": headers})
        await send({"type": "http.response.body", "body": body})


def build_mcp_application(
    application: ControlPlaneApplication,
) -> tuple[
    list[BaseRoute],
    Callable[[], AbstractAsyncContextManager[None]],
    Callable[[], Awaitable[None]],
    ControlPlaneMcpServer,
]:
    """The MCP endpoint's routes, the context manager that runs its session managers,
    the close for its in-process client, and the hierarchical view's server (the
    DevOps agent calls its tools in process).

    The routes serve exactly ``/mcp`` (the hierarchical view) and ``/mcp/flat`` (the
    flat view), each a raw ASGI route at its exact path, and answer ``/mcp/`` and
    ``/mcp/flat/`` with a 404 naming the right path. The SDK's streamable HTTP
    transport reads only the request's method, headers and body, never its path, so
    it serves the exact path as it is.

    Stateless with JSON responses: every call carries its own control plane API key
    and the control plane keeps no MCP session between requests, so any
    control-plane backend instance answers any call -- the control plane stays
    stateless. DNS-rebinding protection is left to the control plane's own host
    handling: the endpoint answers only calls whose control plane API key verifies
    (``_RequireControlPlaneApiKey``), and the in-process tool calls never leave the
    process.
    """
    client = httpx.AsyncClient(  # noqa: TID251 -- in process over ASGI, never a network connection
        # raise_app_exceptions=False: a route's unexpected failure is answered by the
        # application's own handler with its 500 body (the reason and the error report
        # id), which the tool result carries; re-raised, it reached the agent as a bare
        # protocol-level "Internal server error".
        transport=httpx.ASGITransport(app=application, raise_app_exceptions=False),
        base_url="http://control-plane",
    )
    hierarchical_server = ControlPlaneMcpServer(application, hierarchical=True, client=client)
    hierarchical = _SessionManagerEndpoint(hierarchical_server.server)
    flat = _SessionManagerEndpoint(
        ControlPlaneMcpServer(application, hierarchical=False, client=client).server
    )

    @asynccontextmanager
    async def run() -> AsyncIterator[None]:
        async with hierarchical.run(), flat.run():
            yield

    routes: list[BaseRoute] = [
        Route(
            MCP_PATH,
            endpoint=_TracedFailures(_RequireControlPlaneApiKey(hierarchical), MCP_PATH),
            include_in_schema=False,
        ),
        Route(
            MCP_FLAT_PATH,
            endpoint=_TracedFailures(_RequireControlPlaneApiKey(flat), MCP_FLAT_PATH),
            include_in_schema=False,
        ),
        Route(
            f"{MCP_PATH}/",
            endpoint=_TracedFailures(
                _NotServedWithTrailingSlash(MCP_PATH, "MCP endpoint"), f"{MCP_PATH}/"
            ),
            include_in_schema=False,
        ),
        Route(
            f"{MCP_FLAT_PATH}/",
            endpoint=_TracedFailures(
                _NotServedWithTrailingSlash(MCP_FLAT_PATH, "flat view of the MCP endpoint"),
                f"{MCP_FLAT_PATH}/",
            ),
            include_in_schema=False,
        ),
    ]
    return routes, run, client.aclose, hierarchical_server


class _SessionManagerEndpoint:
    """The streamable HTTP endpoint, served by the session manager that is running.

    The SDK's session manager runs exactly once per instance, and an application
    lifespan may run more than once in one process (tests do; so would a restart
    in place). Each run therefore builds a fresh manager over the same MCP server,
    and requests go to whichever one is running -- a request outside a run is a
    wiring mistake and is answered 503 with the reason, never left to hang.
    """

    def __init__(self, server: Server[Any]) -> None:
        self._server = server
        self._running: StreamableHTTPSessionManager | None = None

    @asynccontextmanager
    async def run(self) -> AsyncIterator[None]:
        session_manager = StreamableHTTPSessionManager(
            app=self._server,
            json_response=True,
            stateless=True,
            security_settings=TransportSecuritySettings(enable_dns_rebinding_protection=False),
        )
        async with session_manager.run():
            self._running = session_manager
            try:
                yield
            finally:
                self._running = None

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        if self._running is None:
            body = json.dumps(
                {"detail": "The MCP endpoint is not running in this control-plane process."}
            ).encode("utf-8")
            await send(
                {
                    "type": "http.response.start",
                    "status": 503,
                    "headers": [
                        (b"content-type", b"application/json"),
                        (b"content-length", str(len(body)).encode("ascii")),
                    ],
                }
            )
            await send({"type": "http.response.body", "body": body})
            return
        await self._running.handle_request(scope, receive, send)
