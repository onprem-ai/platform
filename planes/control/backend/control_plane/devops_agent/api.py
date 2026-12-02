"""The DevOps agent's conversations, as commands.

``/api/v1/devops-agent/threads/list``, ``get`` and ``delete``: the signed-in account's
own conversations with the DevOps agent. The chat itself runs over the page's Socket.IO
connection (``socket_events``); these read and remove what it stored.
"""

import uuid
from enum import StrEnum

from fastapi import APIRouter, Depends, HTTPException, Query, Response
from pydantic import BaseModel, ConfigDict, Field

from control_plane.admin_ui import admin_ui
from control_plane.auth import require_permission
from control_plane.devops_agent.export import thread_markdown
from control_plane.devops_agent.service import devops_agent_service
from control_plane.devops_agent.threads import (
    DevopsAgentMessageView,
    DevopsAgentThreadSummary,
    ThreadNotFound,
)
from control_plane.feature_flags import DEVOPS_AGENT, require_feature
from control_plane.permissions import Permission
from control_plane.schemas import User

#: Every route refuses while the DevOps agent beta feature is switched off.
router = APIRouter(
    prefix="/api/v1/devops-agent",
    tags=["devops agent"],
    dependencies=[Depends(require_feature(DEVOPS_AGENT))],
)

_STRICT = ConfigDict(extra="forbid", strict=True)


class DevopsAgentThreadListResponse(BaseModel):
    model_config = _STRICT

    #: The account's conversations, the most recently active first.
    threads: list[DevopsAgentThreadSummary]


class DevopsAgentThreadRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")

    devops_agent_thread_id: uuid.UUID = Field(
        description="The conversation's id, from threads/list."
    )


class DevopsAgentThreadResponse(BaseModel):
    model_config = _STRICT

    thread: DevopsAgentThreadSummary
    messages: list[DevopsAgentMessageView]


def _not_found(thread_id: uuid.UUID) -> HTTPException:
    return HTTPException(
        status_code=404,
        detail=(
            f"You have no DevOps agent conversation {thread_id}. It was deleted, or it "
            "belongs to another account. threads/list answers your conversations."
        ),
    )


@router.get("/threads/list", **admin_ui())
async def list_devops_agent_threads(
    user: User = Depends(require_permission(Permission.DEVOPS_AGENT_READ)),
) -> DevopsAgentThreadListResponse:
    """List your conversations with the DevOps agent, the most recently active first,
    each with whether a run of it is in progress.

    Reads only; changes nothing. Each account sees only its own conversations.
    """
    service = devops_agent_service()
    threads = await service.store.list_threads(user.user_id)
    return DevopsAgentThreadListResponse(
        threads=[
            thread.model_copy(
                update={"running": service.thread_is_running(uuid.UUID(thread.devops_agent_thread_id))}
            )
            for thread in threads
        ]
    )


@router.post("/threads/get", **admin_ui())
async def get_devops_agent_thread(
    thread_request: DevopsAgentThreadRequest,
    user: User = Depends(require_permission(Permission.DEVOPS_AGENT_READ)),
) -> DevopsAgentThreadResponse:
    """Read one of your DevOps agent conversations with every message and tool call.

    Reads only; changes nothing. Refused (404) for a conversation that does not exist
    or belongs to another account.
    """
    return await _thread_of(user, thread_request.devops_agent_thread_id)


async def _thread_of(user: User, thread_id: uuid.UUID) -> DevopsAgentThreadResponse:
    """One of the account's conversations with every message, as threads/get answers it;
    404 when it does not exist or belongs to another account."""
    store = devops_agent_service().store
    try:
        messages = await store.message_views(user.user_id, thread_id)
    except ThreadNotFound as error:
        raise _not_found(thread_id) from error
    summary = next(
        (
            each
            for each in await store.list_threads(user.user_id)
            if each.devops_agent_thread_id == str(thread_id)
        ),
        None,
    )
    if summary is None:
        raise _not_found(thread_id)
    running = devops_agent_service().thread_is_running(thread_id)
    return DevopsAgentThreadResponse(thread=summary.model_copy(update={"running": running}), messages=messages)


class DevopsAgentThreadExportFormat(StrEnum):
    """The file a conversation is exported as."""

    #: Readable: each message with its time, each tool call with its input and output.
    MARKDOWN = "markdown"
    #: The conversation exactly as threads/get answers it, for a script.
    JSON = "json"


@router.get("/threads/download", **admin_ui())
async def export_devops_agent_thread(
    devops_agent_thread_id: uuid.UUID = Query(..., description="The conversation's id, from threads/list."),
    format: DevopsAgentThreadExportFormat = Query(  # noqa: A002 -- the query parameter's name
        ..., description="markdown (readable) or json (as threads/get answers it)."
    ),
    user: User = Depends(require_permission(Permission.DEVOPS_AGENT_READ)),
) -> Response:
    """Download one of your DevOps agent conversations as a file, made at the request:
    markdown to read or attach to a ticket, json as threads/get answers it.

    The file holds every stored message: your messages, the agent's answers, and each
    tool call with its arguments and its complete result. Results can hold what the
    agent read (log lines, settings), as the conversation shows them; read the file
    before you share it. The model's thinking is not stored, so it is not in the file.
    A conversation whose run is still going is downloaded as far as it is stored.

    Reads only; changes nothing. Refused (404) for a conversation that does not exist or
    belongs to another account: only its owner reads a conversation.
    """
    thread = await _thread_of(user, devops_agent_thread_id)
    if format is DevopsAgentThreadExportFormat.JSON:
        body = thread.model_dump_json(indent=2)
        media_type, extension = "application/json", "json"
    else:
        body = thread_markdown(thread.thread, thread.messages)
        media_type, extension = "text/markdown; charset=utf-8", "md"
    filename = f"devops-agent-{devops_agent_thread_id}.{extension}"
    return Response(
        content=body.encode("utf-8"),
        media_type=media_type,
        headers={"Content-Disposition": f'attachment; filename="{filename}"'},
    )


@router.post("/threads/delete", **admin_ui())
async def delete_devops_agent_thread(
    thread_request: DevopsAgentThreadRequest,
    user: User = Depends(require_permission(Permission.DEVOPS_AGENT_WRITE)),
) -> DevopsAgentThreadListResponse:
    """Delete one of your DevOps agent conversations with all its messages; cannot be
    undone. Answers your remaining conversations.

    Refused (404) for a conversation that does not exist or belongs to another account.
    """
    store = devops_agent_service().store
    thread_id = thread_request.devops_agent_thread_id
    try:
        await store.delete(user.user_id, thread_id)
    except ThreadNotFound as error:
        raise _not_found(thread_id) from error
    return DevopsAgentThreadListResponse(threads=await store.list_threads(user.user_id))
