"""The declaration of who a read route answers: every reader, or agents apart.

MCP and the API share one core and the same writes, but a page's answer does not always
suit an agent (docs/proposals/mcp-and-api-reads.md). So no read enters the MCP catalog by
itself: each read route an agent could call declares one of four, combined with
``admin_ui`` when a page calls it::

    @router.get("/list", **admin_ui(shared_with_agents()))
    @router.get("/token-usage", **admin_ui(replaced_for_agents("usage.token_overview")))
    @router.get("/token-overview", **agents_only())
    @router.get("/layout", **admin_ui(not_for_agents("the page's column widths")))

``control_plane.mcp_endpoint`` reads the declaration and refuses to build the catalog
when one is missing or contradicts the route.

A module of its own, importing nothing from the control plane, like ``admin_ui``.
"""

from typing import Any

from pydantic import BaseModel, ConfigDict

#: The route metadata key the declaration is stored under.
AGENT_READ_KEY = "x-agent-read"


class SharedWithAgents(BaseModel):
    """One answer suits both readers: the route is an MCP operation as it is."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)


class ReplacedForAgents(BaseModel):
    """Agents have another read for the same facts; a call to this one names it."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    #: ``<area>.<operation>``, as the skills write an operation.
    replacement: str


class AgentsOnly(BaseModel):
    """Made for agents: an MCP operation, left out of the OpenAPI document. Its answer
    may change at any time."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)


class NotForAgents(BaseModel):
    """Nothing in the answer is a fact an agent needs."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    reason: str


AgentReadDeclaration = SharedWithAgents | ReplacedForAgents | AgentsOnly | NotForAgents


def _declared(kind: str, **facts: str) -> dict[str, Any]:
    return {"openapi_extra": {AGENT_READ_KEY: {"kind": kind, **facts}}}


def shared_with_agents() -> dict[str, Any]:
    """The route metadata that declares a read answers pages, scripts and agents alike."""
    return _declared("shared")


def replaced_for_agents(replacement: str) -> dict[str, Any]:
    """The route metadata that declares agents read ``replacement`` instead, an MCP
    operation written ``<area>.<operation>``."""
    return _declared("replaced", replacement=replacement)


def agents_only(*declarations: dict[str, Any]) -> dict[str, Any]:
    """The route metadata that declares a read made for agents, together with the
    route's other metadata, as ``admin_ui`` takes it."""
    declared = _declared("agents_only")
    for declaration in declarations:
        declared["openapi_extra"].update(declaration["openapi_extra"])
    return declared


def not_for_agents(reason: str) -> dict[str, Any]:
    """The route metadata that declares agents do not get this read, and why."""
    return _declared("not_for_agents", reason=reason)


def agent_read_declaration(
    openapi_extra: dict[str, Any] | None,
) -> AgentReadDeclaration | None:
    """What a route declares, from its ``openapi_extra``; None when it declares nothing."""
    declared = (openapi_extra or {}).get(AGENT_READ_KEY)
    if declared is None:
        return None
    facts = {key: value for key, value in declared.items() if key != "kind"}
    match declared["kind"]:
        case "shared":
            return SharedWithAgents(**facts)
        case "replaced":
            return ReplacedForAgents(**facts)
        case "agents_only":
            return AgentsOnly(**facts)
        case "not_for_agents":
            return NotForAgents(**facts)
        case unknown:
            raise RuntimeError(f"A route declares the unknown agent read {unknown!r}")


__all__ = [
    "AGENT_READ_KEY",
    "AgentReadDeclaration",
    "AgentsOnly",
    "NotForAgents",
    "ReplacedForAgents",
    "SharedWithAgents",
    "agent_read_declaration",
    "agents_only",
    "not_for_agents",
    "replaced_for_agents",
    "shared_with_agents",
]
