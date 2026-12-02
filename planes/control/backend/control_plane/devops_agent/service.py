"""The DevOps agent of this control-plane backend instance: what a run needs, and the
runs in progress.

The lifespan configures it once (``configure_devops_agent``) with the API gateway key
the control plane holds for the agent, the hierarchical MCP server whose tools the
agent calls, and the in-process client those calls travel on. A run belongs to its
thread on this instance: its events go to every connection that follows the thread,
and a stop finds it by the thread, from whichever connection the page has now. The
conversation itself lives in PostgreSQL, where any instance reads it.
"""

import asyncio
import contextlib
import uuid
from collections.abc import Callable

from control_plane.config import settings
from control_plane.database import session_factory
from control_plane.devops_agent.runner import DevopsAgentRun, Emit
from control_plane.devops_agent.threads import DevopsAgentThreadStore
from control_plane.devops_agent.tools import DevopsAgentTools
from control_plane.mcp_endpoint import ControlPlaneMcpServer
from control_plane.outbound_http import AsyncHttpClient

#: The service key the control plane holds for the DevOps agent's model calls
#: (``control_plane.service_api_keys``).
DEVOPS_AGENT_SERVICE = "devops-agent"


class DevopsAgentNotConfigured(RuntimeError):
    """The process runs no DevOps agent: the lifespan has not configured it."""


class DevopsAgentService:
    """The agent's dependencies, and the run each Socket.IO connection has in progress.

    The model calls' client is a dependency like the others: every run sends them
    to the API gateway (``settings.api_gateway_http_url``), one of the control
    plane's own services, so main.py's lifespan builds it with
    ``internal_service_http_client`` (control_plane.outbound_http) and it never
    goes through the operator's proxy. ``aclose`` closes it.
    """

    def __init__(
        self,
        *,
        mcp_server: ControlPlaneMcpServer,
        in_process_client: AsyncHttpClient,
        api_gateway_key: Callable[[], str],
        model_client: AsyncHttpClient,
    ) -> None:
        self._mcp_server = mcp_server
        self._in_process_client = in_process_client
        self._api_gateway_key = api_gateway_key
        self._model_client = model_client
        self.store = DevopsAgentThreadStore(session_factory)
        self._runs_by_socket_id: dict[str, asyncio.Task[None]] = {}
        self._runs_by_thread_id: dict[uuid.UUID, asyncio.Task[None]] = {}

    def start_run(
        self,
        *,
        socket_id: str,
        owner_user_id: uuid.UUID,
        thread_id: uuid.UUID,
        message: str,
        routing_model_id: str,
        credential_headers: dict[str, str],
        source_address: str | None,
        emit: Emit,
        run_task: Callable[[DevopsAgentRun], asyncio.Task[None]],
    ) -> None:
        """Start one run for the connection. ``run_task`` wraps the run in the task
        that emits its terminal event."""
        tools = DevopsAgentTools(
            mcp_server=self._mcp_server,
            client=self._in_process_client,
            credential_headers=credential_headers,
            source_address=source_address,
        )
        run = DevopsAgentRun(
            store=self.store,
            owner_user_id=owner_user_id,
            thread_id=thread_id,
            message=message,
            routing_model_id=routing_model_id,
            api_gateway_base_url=settings.api_gateway_http_url,
            api_gateway_key=self._api_gateway_key(),
            tools=tools.langchain_tools(),
            emit=emit,
            http_client=self._model_client,
        )
        task = run_task(run)
        self._runs_by_socket_id[socket_id] = task
        self._runs_by_thread_id[thread_id] = task

        def forget(finished: asyncio.Task[None]) -> None:
            # Only this task: a later run of the same connection or thread keeps its entry.
            if self._runs_by_socket_id.get(socket_id) is finished:
                del self._runs_by_socket_id[socket_id]
            if self._runs_by_thread_id.get(thread_id) is finished:
                del self._runs_by_thread_id[thread_id]

        task.add_done_callback(forget)

    def is_running(self, socket_id: str) -> bool:
        return socket_id in self._runs_by_socket_id

    def thread_is_running(self, thread_id: uuid.UUID) -> bool:
        """Whether a run of the thread is in progress on this instance."""
        return thread_id in self._runs_by_thread_id

    async def stop_run(self, socket_id: str) -> bool:
        """Stop the run this connection started and wait until it stored what the
        operator saw. False when nothing was running."""
        task = self._runs_by_socket_id.get(socket_id)
        if task is None:
            return False
        return await self._stop(task)

    async def stop_thread_run(self, thread_id: uuid.UUID) -> bool:
        """Stop the thread's run, from any connection that follows it, and wait until it
        stored what the operator saw. False when nothing was running."""
        task = self._runs_by_thread_id.get(thread_id)
        if task is None:
            return False
        return await self._stop(task)

    async def _stop(self, task: asyncio.Task[None]) -> bool:
        task.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await task
        return True

    async def aclose(self) -> None:
        for socket_id in list(self._runs_by_socket_id):
            await self.stop_run(socket_id)
        await self._model_client.aclose()


_service: DevopsAgentService | None = None


def configure_devops_agent(service: DevopsAgentService | None) -> None:
    global _service
    _service = service


def devops_agent_service() -> DevopsAgentService:
    if _service is None:
        raise DevopsAgentNotConfigured(
            "The DevOps agent is not configured in this control-plane process"
        )
    return _service
