"""The DevOps agent's conversations, as commands.

``/api/v1/devops-agent/threads/list``, ``get``, ``compact`` and ``delete``: the
signed-in account's own conversations with the DevOps agent. The chat itself runs over
the page's Socket.IO connection (``socket_events``); these read, compact and remove
what it stored.
"""

import uuid
from enum import StrEnum

import openai
from fastapi import APIRouter, Depends, HTTPException, Query, Response
from pydantic import BaseModel, ConfigDict, Field

from control_plane.agent_reads import shared_with_agents
from control_plane.admin_ui import admin_ui
from control_plane.auth import require_permission
from control_plane.devops_agent.compaction import (
    CompactionFailed,
    CompactionResult,
    compaction_failure_message,
)
from control_plane.devops_agent.export import thread_markdown
from control_plane.devops_agent.service import (
    CompactionStopped,
    ThreadRunInProgress,
    devops_agent_service,
)
from control_plane.devops_agent.socket_events import emit_to_thread
from control_plane.devops_agent.threads import (
    DevopsAgentMessageView,
    DevopsAgentThreadSummary,
    ThreadNotFound,
)
from control_plane.feature_flags import DEVOPS_AGENT, require_feature
from control_plane.permissions import Permission
from control_plane.schemas import User
from control_plane.smoke_test_failures import operator_message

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


@router.get("/threads/list", **admin_ui(shared_with_agents()))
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


@router.post("/threads/get", **admin_ui(shared_with_agents()))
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


@router.get("/threads/download", **admin_ui(shared_with_agents()))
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


class DevopsAgentThreadCompactRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")

    devops_agent_thread_id: uuid.UUID = Field(
        description="The conversation's id, from threads/list."
    )
    routing_model_id: str = Field(
        min_length=1,
        max_length=256,
        description=(
            "The deployed model that writes the summary: a routing model id, as the "
            "DevOps Agent page's model choice lists them."
        ),
    )
    what_to_keep: str | None = Field(
        default=None,
        max_length=2000,
        description=(
            "Optional. What the summary should keep in particular, in your own words, "
            "e.g. 'the replica ids and the failed commands'. A request to the model that "
            "writes the summary, not a guarantee."
        ),
    )


@router.post("/threads/compact")
async def compact_devops_agent_thread(
    compact_request: DevopsAgentThreadCompactRequest,
    user: User = Depends(require_permission(Permission.DEVOPS_AGENT_WRITE)),
) -> CompactionResult:
    """Compact one of your DevOps agent conversations: the model writes a summary of
    its earlier messages, and from now on the agent reads the summary and the messages
    from first_kept_position on, not the summarized ones. Use it when a conversation
    has grown so long that the agent answers slowly or loses track.

    Writes one message, the summary, at summary_position. No message is deleted or
    changed: threads/get still answers all of them, and the agent still reads your own
    earlier messages word for word beside the summary. Cannot be undone: the agent no
    longer reads the summarized answers and tool results. Sends the summarized
    messages to the model named by routing_model_id. Answers when the summary is
    written, which takes one model call or more.

    outcome is "nothing-to-compact", and nothing is written, when the conversation has
    no earlier answer or tool result left to summarize; a second call right after a
    compaction answers that. The same action is the message /compact on the DevOps
    Agent page.

    Refused (404) for a conversation that does not exist or belongs to another account,
    and (409) while the agent is working in the conversation. A summary the model could
    not write answers 502 with the reason and the next step; the conversation is
    unchanged.
    """
    service = devops_agent_service()
    thread_id = compact_request.devops_agent_thread_id

    async def emit(event: str, event_data: dict) -> None:
        await emit_to_thread(thread_id, event, event_data)

    try:
        return await service.compact_thread(
            owner_user_id=user.user_id,
            thread_id=thread_id,
            routing_model_id=compact_request.routing_model_id,
            what_to_keep=compact_request.what_to_keep,
            emit=emit,
        )
    except ThreadNotFound as error:
        raise _not_found(thread_id) from error
    except ThreadRunInProgress as error:
        raise HTTPException(
            status_code=409,
            detail=operator_message(
                "The conversation was not compacted.",
                ["the agent is still working in this conversation"],
                [
                    "Wait until threads/get answers running: false, or stop the run on "
                    "the DevOps Agent page.",
                    "Call threads/compact again.",
                ],
            ),
        ) from error
    except CompactionStopped as error:
        raise HTTPException(
            status_code=409,
            detail=operator_message(
                "The conversation was not compacted.",
                ["the compaction was stopped before its summary was written"],
                ["Call threads/compact again."],
            ),
        ) from error
    except (CompactionFailed, openai.OpenAIError) as error:
        _code, message = compaction_failure_message(error, compact_request.routing_model_id)
        raise HTTPException(status_code=502, detail=message) from error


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
