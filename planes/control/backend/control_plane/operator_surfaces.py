"""Which operator surfaces reach each control plane operation.

The control plane offers its operations to operators through several surfaces:
the admin UI (the control plane's own pages), the HTTP API described by its
OpenAPI document, the MCP endpoint agents connect to, and a command line. This
module answers, per operation, which of them reach it -- the table the MCP access
page shows.

Every fact comes from where it already lives:

- **OpenAPI**: the application's own OpenAPI document; a route in it is callable
  over HTTP by anything holding a session or a control plane API key.
- **MCP**: the MCP endpoint's own catalog (``control_plane.mcp_endpoint``): whether
  an operation is offered, and when it is, its area, the tool that runs it in the
  hierarchical view, its name in the flat view, its description and its arguments
  -- the words an agent reads, so the table can never disagree with ``tools/list``
  or ``describe_operation``.
- **Admin UI**: the route's own declaration, ``admin_ui()`` in its decorator
  (``control_plane.admin_ui``). A
  frontend test (``operatorSurfaceAdminUi.test.ts``) fails when the pages call a
  route that does not declare it, or a route declares it and no page calls it.
- An "agents only" read (``control_plane.agent_reads``) is reached over MCP alone.
- **CLI**: every route of the HTTP API is sent by ``onprem-ai-ctl api METHOD
  PATH`` with the signed-in key, so every HTTP operation answers True; a live
  channel, a subscription rather than a route, answers False.

The WebSocket group is the live channel registry (``control_plane.live_channels``):
the pages subscribe to every channel over Socket.IO, and the snapshot channels are
also readable over HTTP and MCP.

Operator surfaces only: the inference nodes' management stream and inference API
tunnel, the API gateway's inference API, and the health probe are other planes'
connections, not operator operations, and are never listed.
"""

from typing import TYPE_CHECKING, Any, Literal

from fastapi import APIRouter, Depends, Request
from fastapi.routing import APIRoute, iter_route_contexts
from pydantic import BaseModel, ConfigDict, Field

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import require_permission
from control_plane.control_plane_addresses import browser_origin_url
from control_plane.permissions import Permission
from control_plane.admin_ui import ADMIN_UI_KEY, admin_ui
from control_plane.application import ControlPlaneApplication, is_agents_only
from control_plane.live_channels import EVENT_CHANNELS, SNAPSHOT_CHANNELS
from control_plane.schemas import User

if TYPE_CHECKING:
    from control_plane.mcp_endpoint import McpCatalog, McpOperation

_STRICT = ConfigDict(extra="forbid", strict=True)

router = APIRouter(prefix="/api/v1/operator-surfaces", tags=["operator surfaces"])

#: The paths that are not operator operations: the container health probe.
_NOT_OPERATOR_PATHS = frozenset({"/health"})


class McpArgumentView(BaseModel):
    """One argument of an MCP operation, as its input schema describes it."""

    model_config = _STRICT

    name: str
    #: The JSON Schema type in words: ``string``, ``integer``, ``array of string``,
    #: ``one of "active", "maintenance", "removed"``, ``string or null``.
    type: str
    required: bool
    description: str | None


class McpOperationView(BaseModel):
    """What an agent reads about one operation over MCP."""

    model_config = _STRICT

    #: The area, e.g. ``inference_services``.
    area: str
    #: The area in words, e.g. ``Inference services``: the table's group heading.
    area_title: str
    #: The operation's name inside its area, e.g. ``undeploy``.
    operation: str
    #: The hierarchical view's tool that runs it, e.g. ``inference_services_change``.
    tool: str
    #: The flat view's tool, e.g. ``inference_services_undeploy``.
    flat_tool: str
    only_reads: bool
    destructive: bool
    #: The complete description the agent reads.
    description: str
    arguments: list[McpArgumentView]


#: What running an operation does: it only reads, it changes state, or it takes
#: something away (a client asks before running those).
OperationEffect = Literal["read_only", "changes_state", "destructive"]

#: Each effect in words: the table's badge and its explanation.
_EFFECT_LABELS: dict[str, tuple[str, str]] = {
    "read_only": ("read-only", "Only reads; running it changes nothing."),
    "changes_state": ("changes state", "Changes the state of the platform."),
    "destructive": ("destructive", "Takes something away; an agent asks before running it."),
}

#: Why a live channel has no effect, for the table's absence marker.
_LIVE_CHANNEL_EFFECT_REASON = "A live channel is subscribed to, not run."


class OperatorSurfaceRow(BaseModel):
    """One operation and the surfaces that reach it."""

    model_config = _STRICT

    group: Literal["http", "websocket"]
    #: ``POST /api/v1/...`` for HTTP, the channel name for WebSocket.
    operation: str
    summary: str | None
    #: The same rule the MCP catalog applies, for every operation MCP offers or not;
    #: None for a live channel, which is a subscription, not an operation one runs.
    effect: OperationEffect | None
    #: The effect in words, e.g. ``destructive``; None exactly when ``effect`` is.
    effect_label: str | None
    #: What the effect means, or why a live channel has none.
    effect_explanation: str
    admin_ui: bool
    openapi: bool
    mcp: bool
    cli: bool
    #: What an agent reads about it over MCP; None exactly when ``mcp`` is False.
    mcp_operation: McpOperationView | None


class OperatorSurfaceArea(BaseModel):
    """One MCP area of a group and its operations, in the order the table draws them;
    the operations MCP does not offer form one area of their own, with no MCP area."""

    model_config = _STRICT

    #: The MCP area, e.g. ``inference_services``; None for the operations MCP does
    #: not offer.
    area: str | None
    #: The heading the table draws, e.g. ``Inference services``; None for an area the
    #: table draws without a heading (the live channels, one area of their own).
    title: str | None
    operations: list[OperatorSurfaceRow]


class OperatorSurfaceGroup(BaseModel):
    """One group of the table: the HTTP operations, or the live channels."""

    model_config = _STRICT

    group: Literal["http", "websocket"]
    #: The heading the table draws: ``HTTP`` or ``WebSocket``.
    title: str
    #: The HTTP group by MCP area; the live channels as one area with no heading.
    areas: list[OperatorSurfaceArea]


class OperatorSurfaceListResponse(BaseModel):
    """Every operation, grouped as the table draws them, and the addresses a client
    sends them to -- built from the address this very request reached the control
    plane on, so they are the ones the operator's own browser already uses. Each
    address is None when the request carried no Host header to build it from."""

    model_config = _STRICT

    groups: list[OperatorSurfaceGroup]
    http_api_base_url: str | None = Field(
        description=(
            "The scheme, host and port this request reached the control plane at (its Host "
            "header), with no path: an HTTP operation's path, e.g. /api/v1/inference-nodes/list, "
            "is appended to it as it is. The address the caller already uses, not one another "
            "network can necessarily reach. Null only when the request carried no Host header."
        )
    )
    openapi_document_url: str | None = Field(
        description=(
            "The OpenAPI document of every HTTP operation, on the same address; readable "
            "without a key. Null only when the request carried no Host header."
        )
    )
    mcp_endpoint_url: str | None = Field(
        description=(
            "The MCP endpoint agents connect to with a control plane API key, on the same "
            "address. Null only when the request carried no Host header."
        )
    )


def _admin_ui_declared(route: APIRoute) -> bool:
    return bool((route.openapi_extra or {}).get(ADMIN_UI_KEY))


def _type_in_words(schema: dict[str, Any]) -> str:
    """A JSON Schema type as a person reads it."""
    if "enum" in schema:
        return "one of " + ", ".join(repr(value).replace("'", '"') for value in schema["enum"])
    if "const" in schema:
        return repr(schema["const"]).replace("'", '"')
    for combinator in ("anyOf", "oneOf"):
        if combinator in schema:
            return " or ".join(
                dict.fromkeys(_type_in_words(option) for option in schema[combinator])
            )
    kind = schema.get("type")
    if kind == "array":
        return f"array of {_type_in_words(schema.get('items', {}))}"
    if isinstance(kind, list):
        return " or ".join(str(each) for each in kind)
    if kind is None:
        return "any"
    if kind == "string" and schema.get("format"):
        return f"string ({schema['format']})"
    return str(kind)


def _effect_of(method: str, path: str) -> OperationEffect:
    from control_plane.mcp_endpoint import operation_kind_of

    kind, destructive = operation_kind_of(method, path)
    if kind == "read":
        return "read_only"
    return "destructive" if destructive else "changes_state"


def _effect_fields(effect: OperationEffect | None) -> dict[str, Any]:
    if effect is None:
        return {
            "effect": None,
            "effect_label": None,
            "effect_explanation": _LIVE_CHANNEL_EFFECT_REASON,
        }
    label, explanation = _EFFECT_LABELS[effect]
    return {"effect": effect, "effect_label": label, "effect_explanation": explanation}


def _mcp_operation_view(operation: "McpOperation") -> McpOperationView:
    properties: dict[str, Any] = operation.input_schema.get("properties") or {}
    required = set(operation.input_schema.get("required") or [])
    return McpOperationView(
        area=operation.area,
        area_title=operation.area.replace("_", " ").capitalize(),
        operation=operation.operation,
        tool=f"{operation.area}_{operation.kind}",
        flat_tool=operation.flat_name,
        only_reads=operation.kind == "read",
        destructive=operation.destructive,
        description=operation.summary,
        arguments=[
            McpArgumentView(
                name=name,
                type=_type_in_words(schema),
                required=name in required,
                description=schema.get("description"),
            )
            for name, schema in properties.items()
        ],
    )


def _order_key(row: OperatorSurfaceRow) -> tuple[str, str, str]:
    """HTTP rows by MCP area, then operation; rows no MCP area holds last, by path."""
    if row.mcp_operation is not None:
        return ("0", row.mcp_operation.area, row.mcp_operation.operation)
    return ("1", "", row.operation.split(" ", 1)[1] + " " + row.operation)


def operator_surface_rows(
    application: ControlPlaneApplication, catalog: "McpCatalog"
) -> list[OperatorSurfaceRow]:
    """Every operator operation of the application, HTTP first, then WebSocket. The
    HTTP rows are ordered by MCP area and operation, so the table groups them the way
    an agent sees them; the operations MCP does not offer follow, in path order."""
    route_operations = {
        (operation.method, operation.path): operation
        for operation in catalog.operations
        # An alias (an area's how_to) calls another operation's route: the route's row
        # is that operation's.
        if operation.method is not None and operation.alias_of is None
    }
    channel_operations = {
        operation.channel: operation
        for operation in catalog.operations
        if operation.channel is not None
    }
    http_rows: list[OperatorSurfaceRow] = []
    for route_context in iter_route_contexts(application.router.routes):
        route = route_context.route
        if not isinstance(route, APIRoute) or not route.include_in_schema:
            continue
        path = route_context.path
        methods = route_context.methods
        if path is None or methods is None or path in _NOT_OPERATOR_PATHS:
            continue
        # A read made for agents is promised to no script: not in the OpenAPI document.
        promised_over_http = not is_agents_only(route)
        for method in sorted(methods - {"HEAD", "OPTIONS"}):
            mcp_operation = route_operations.get((method, path))
            http_rows.append(
                OperatorSurfaceRow(
                    group="http",
                    operation=f"{method} {path}",
                    summary=route.summary or route.name.replace("_", " ").capitalize(),
                    **_effect_fields(_effect_of(method, path)),
                    admin_ui=_admin_ui_declared(route),
                    openapi=promised_over_http,
                    mcp=mcp_operation is not None,
                    cli=promised_over_http,
                    mcp_operation=(
                        _mcp_operation_view(mcp_operation) if mcp_operation is not None else None
                    ),
                )
            )
    http_rows.sort(key=_order_key)

    websocket_rows = [
        OperatorSurfaceRow(
            group="websocket",
            operation=channel.name,
            summary=channel.description,
            **_effect_fields(None),
            admin_ui=True,
            openapi=True,
            mcp=channel.name in channel_operations,
            cli=False,
            mcp_operation=(
                _mcp_operation_view(channel_operations[channel.name])
                if channel.name in channel_operations
                else None
            ),
        )
        for channel in SNAPSHOT_CHANNELS.values()
    ] + [
        # An event channel carries pushes with no state to read, so only a
        # subscriber -- the pages -- receives it.
        OperatorSurfaceRow(
            group="websocket",
            operation=name,
            summary=description,
            **_effect_fields(None),
            admin_ui=True,
            openapi=False,
            mcp=False,
            cli=False,
            mcp_operation=None,
        )
        for name, description in EVENT_CHANNELS.items()
    ]
    websocket_rows.sort(key=lambda row: row.operation)
    return http_rows + websocket_rows


#: The operations MCP does not offer, as an area heading.
_NOT_OFFERED_OVER_MCP_TITLE = "Not offered over MCP"


def operator_surface_groups(rows: list[OperatorSurfaceRow]) -> list[OperatorSurfaceGroup]:
    """The rows as the table draws them: HTTP then WebSocket, the HTTP rows in one area
    per MCP area (in the rows' order) and the ones MCP does not offer last."""
    http_areas: list[OperatorSurfaceArea] = []
    for row in rows:
        if row.group != "http":
            continue
        area = row.mcp_operation.area if row.mcp_operation is not None else None
        if not http_areas or http_areas[-1].area != area:
            http_areas.append(
                OperatorSurfaceArea(
                    area=area,
                    title=(
                        row.mcp_operation.area_title
                        if row.mcp_operation is not None
                        else _NOT_OFFERED_OVER_MCP_TITLE
                    ),
                    operations=[],
                )
            )
        http_areas[-1].operations.append(row)
    websocket_rows = [row for row in rows if row.group == "websocket"]
    return [
        OperatorSurfaceGroup(group="http", title="HTTP", areas=http_areas),
        OperatorSurfaceGroup(
            group="websocket",
            title="WebSocket",
            areas=[OperatorSurfaceArea(area=None, title=None, operations=websocket_rows)],
        ),
    ]


@router.get("/list", **admin_ui(shared_with_agents()))
async def list_operator_surfaces(
    request: Request,
    _user: User = Depends(require_permission(Permission.DOCUMENTATION_READ)),
) -> OperatorSurfaceListResponse:
    """Every operator operation of the control plane, and which surfaces reach it:
    the admin UI, the HTTP API (OpenAPI), the MCP endpoint, and the command line.

    Read-only. An operation MCP offers also carries what an agent reads about it:
    its area, the tool that runs it, its complete description and its arguments --
    the same catalog the MCP endpoint serves, so the page and the agent read the
    same words. HTTP operations come in MCP area order, then the ones MCP does not
    offer; the live channels follow. The answer comes grouped as the table draws it:
    HTTP and WebSocket, the HTTP operations by MCP area. It also carries the
    addresses a client sends the operations to: the HTTP API, its OpenAPI document,
    and the MCP endpoint, on the address this request reached the control plane at.
    """
    from control_plane.main import OPENAPI_DOCUMENT_PATH
    from control_plane.mcp_endpoint import MCP_PATH, generate_mcp_catalog

    application = request.app
    return OperatorSurfaceListResponse(
        groups=operator_surface_groups(
            operator_surface_rows(application, generate_mcp_catalog(application))
        ),
        http_api_base_url=browser_origin_url(request, ""),
        openapi_document_url=browser_origin_url(request, OPENAPI_DOCUMENT_PATH),
        mcp_endpoint_url=browser_origin_url(request, MCP_PATH),
    )
