"""The control plane's FastAPI application: one that keeps the reads made for agents out
of its public OpenAPI document.

The document is a promise to scripts; an "agents only" read (``control_plane.agent_reads``)
makes none, its answer may change at any time. The MCP catalog is generated from the
complete document, which holds both.
"""

from typing import Any

from fastapi import FastAPI
from fastapi.openapi.utils import get_openapi
from fastapi.routing import APIRoute, iter_route_contexts

from control_plane.agent_reads import AgentsOnly, agent_read_declaration


def is_agents_only(route: APIRoute) -> bool:
    return isinstance(agent_read_declaration(route.openapi_extra), AgentsOnly)


class ControlPlaneApplication(FastAPI):
    """FastAPI, with two OpenAPI documents: the public one and the complete one."""

    #: The public document, and the complete one it was made from: FastAPI makes a new
    #: complete document when the routes change, and the public one follows it.
    _public_document: dict[str, Any] | None = None
    _public_document_source: dict[str, Any] | None = None

    def complete_openapi(self) -> dict[str, Any]:
        """Every route's description, the agents' reads included. Never served."""
        return super().openapi()

    def openapi(self) -> dict[str, Any]:
        """The public document, as ``/api/v1/openapi.json`` serves it."""
        complete = self.complete_openapi()
        if self._public_document is None or self._public_document_source is not complete:
            self._public_document = self._without_agents_only_routes(complete)
            self._public_document_source = complete
        return self._public_document

    def _without_agents_only_routes(self, complete: dict[str, Any]) -> dict[str, Any]:
        contexts = list(iter_route_contexts(self.router.routes))
        public = [
            context
            for context in contexts
            if not (isinstance(context.route, APIRoute) and is_agents_only(context.route))
        ]
        if len(public) == len(contexts):
            return complete
        # Generated again rather than cut, so no schema only an agents' read uses stays.
        return get_openapi(
            title=self.title,
            version=self.version,
            openapi_version=self.openapi_version,
            summary=self.summary,
            description=self.description,
            routes=public,
        )


__all__ = ["ControlPlaneApplication", "is_agents_only"]
