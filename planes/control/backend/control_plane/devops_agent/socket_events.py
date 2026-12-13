"""The DevOps agent's chat over the page's one Socket.IO connection.

The page sends three events:

- ``devops_agent_chat`` ``{message, routing_model_id, devops_agent_thread_id?,
  control_plane_api_key_id?}``: run the message on the thread; without a thread id, a
  new thread is started and its id is the first event the page receives. The message
  ``/compact`` (alone, or followed by what the summary should keep) is not sent to the
  agent: it compacts the thread (``compaction``), as ``threads/compact`` does, and the
  page receives ``compaction_started``, then ``compaction_finished`` or
  ``compaction_failed``, then ``done``.
- ``devops_agent_follow`` ``{devops_agent_thread_id}``: receive the events of the
  thread's runs, whichever connection started them. A page sends it when it shows a
  thread and again after every reconnect (a reconnect is a new connection), so a run
  keeps reaching every tab that shows its thread. Answered with ``following``
  ``{devops_agent_thread_id, running}``: whether a run of the thread is in progress on
  this control-plane backend instance.
- ``devops_agent_stop`` ``{devops_agent_thread_id?}``: stop the thread's run (without a
  thread id, the run this connection started).

and receives ``devops_agent_event`` ``{event, data}`` for each event of the run
(``runner`` lists them), the first being ``thread_id`` ``{devops_agent_thread_id}``,
the last one of ``done``, ``cancelled`` or ``error`` ``{message, error_report_id}``.
Every event carries ``devops_agent_thread_id``, so a page showing another thread
ignores it. A run's events go to its thread's room (``thread_room``), not to the
connection that started it: a page whose connection dropped and came back follows the
run on.

The run acts as the account the connection signed in as. Without a key, with its
browser session: every tool call is a route call carrying the connection's own cookie,
so a route checks it like any page request, and a session that expired or an account
that was deactivated stops the agent's calls as it stops the page's. With
``control_plane_api_key_id``, one of the account's own control plane API keys whose
copy is stored: every tool call carries that key, so the agent may do only what the
key's scopes allow, and the audit log names the key.
"""

import asyncio
import logging
import uuid
from typing import Any

import openai
from langgraph.errors import GraphRecursionError

from control_plane.control_plane_addresses import caller_origin_headers
from control_plane.control_plane_api_keys import (
    ControlPlaneApiKeyNotUsable,
    control_plane_api_key_for_agent,
)
from control_plane.devops_agent.compaction import (
    COMPACT_COMMAND,
    CompactionFailed,
    CompactionTrigger,
    parse_compact_command,
    report_compaction_failure,
)
from control_plane.devops_agent.runner import (
    RECURSION_LIMIT,
    DevopsAgentRun,
    DevopsAgentRunFailure,
    ModelCallAttemptsFailed,
)
from control_plane.devops_agent.service import (
    CompactionStopped,
    DevopsAgentNotConfigured,
    DevopsAgentService,
    ThreadRunInProgress,
    devops_agent_service,
)
from control_plane.devops_agent.threads import ThreadNotFound
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.domain import UNEXPECTED_EXCEPTION_CODE
from control_plane.error_reports.seed import record_error_report
from control_plane import database
from control_plane.feature_flags import DEVOPS_AGENT, feature_disabled_message, feature_enabled
from control_plane.permissions import Permission
from control_plane.smoke_test_failures import operator_message
from control_plane.socketio_server import (
    _socket_holds,
    report_socketio_failures,
    socketio_server,
)

logger = logging.getLogger("uvicorn.error")

EVENT = "devops_agent_event"

#: The expected failures of a run, by error code: an operator action resolves each.
_RUN_REFUSED_CODE = "devops-agent-run-refused"
_MODEL_UNAVAILABLE_CODE = "devops-agent-model-unavailable"


#: The /compact commands in progress (``devops_agent_chat``).
_compact_command_tasks: set[asyncio.Task[None]] = set()


async def _devops_agent_enabled() -> bool:
    async with database.session_factory() as database_session:
        return await feature_enabled(DEVOPS_AGENT, database_session)


def thread_room(thread_id: uuid.UUID) -> str:
    """The Socket.IO room of one thread's runs: every connection that follows the
    thread is in it."""
    return f"devops-agent-thread:{thread_id}"


async def _emit(socket_id: str, event: str, data: dict[str, Any]) -> None:
    """An answer to one connection only: a refusal before any run of a thread started."""
    await socketio_server.emit(EVENT, {"event": event, "data": data}, to=socket_id)


async def emit_to_thread(thread_id: uuid.UUID, event: str, data: dict[str, Any]) -> None:
    """A run's event, to every connection that follows its thread."""
    await socketio_server.emit(
        EVENT,
        {"event": event, "data": {**data, "devops_agent_thread_id": str(thread_id)}},
        room=thread_room(thread_id),
    )


async def _fail(
    socket_id: str,
    owner_user_id: str | None,
    *,
    code: str,
    message: str,
    exception: BaseException | None,
    thread_id: uuid.UUID | None,
    run_started: bool = False,
) -> None:
    """Answer a run that failed: log it, write its error report, and emit the message
    with the report's id: to every follower of the thread once its run started, else to
    the connection that asked."""
    logger.warning("DevOps agent run failed (%s): %s", code, message)
    error_report_id = await record_error_report(
        domain="devops-agent",
        operation="devops agent chat",
        error=ErrorDetailView(
            code=code,
            message=message,
            retryable=code != UNEXPECTED_EXCEPTION_CODE,
            context={},
        ),
        exception=exception,
        involved_object_ids=(
            {"devops_agent_thread_id": str(thread_id)} if thread_id is not None else {}
        ),
        request_capture=None,
        authenticated_user_id=owner_user_id,
        client_ip=None,
    )
    payload = {"message": message, "error_report_id": error_report_id}
    if run_started and thread_id is not None:
        await emit_to_thread(thread_id, "error", payload)
    else:
        await _emit(socket_id, "error", payload)


def _model_failure_message(routing_model_id: str, error: openai.OpenAIError) -> str:
    detail = str(error)
    if isinstance(error, openai.APIStatusError):
        return (
            f"The model {routing_model_id!r} could not answer: the API gateway answered "
            f"HTTP {error.status_code}: {detail}. Check on the Status page that the model "
            "is serving, or choose another model on the DevOps Agent page."
        )
    return (
        f"The model {routing_model_id!r} could not be reached through the API gateway "
        f"({type(error).__name__}): {detail}. Check on the Status page that the API gateway "
        "and the model are running, then send the message again."
    )


async def _run_to_end(
    socket_id: str, owner_user_id: uuid.UUID, thread_id: uuid.UUID, run: DevopsAgentRun
) -> None:
    """Run one message and emit its terminal event."""
    user_id = str(owner_user_id)
    try:
        await run.run()
    except asyncio.CancelledError:
        await emit_to_thread(thread_id, "cancelled", {})
        raise
    except DevopsAgentRunFailure as error:
        await _fail(
            socket_id, user_id, code=_RUN_REFUSED_CODE, message=str(error),
            exception=None, thread_id=thread_id, run_started=True,
        )
        return
    except ThreadNotFound:
        await _fail(
            socket_id, user_id, code=_RUN_REFUSED_CODE,
            message=(
                f"You have no DevOps agent conversation {thread_id}: it was deleted, or it "
                "belongs to another account. Start a new conversation."
            ),
            exception=None, thread_id=thread_id, run_started=True,
        )
        return
    except GraphRecursionError as error:
        await _fail(
            socket_id, user_id, code=_RUN_REFUSED_CODE,
            message=(
                f"The agent stopped after {RECURSION_LIMIT} steps without a final answer "
                f"({error}). Ask a narrower question, or split the task into steps."
            ),
            exception=None, thread_id=thread_id, run_started=True,
        )
        return
    except openai.OpenAIError as error:
        await _fail(
            socket_id, user_id, code=_MODEL_UNAVAILABLE_CODE,
            message=_model_failure_message(run.routing_model_id, error),
            exception=error, thread_id=thread_id, run_started=True,
        )
        return
    except ModelCallAttemptsFailed as error:
        # Every retry of one model call failed: the last failure, worded as above, and
        # each attempt in the message the report and the conversation carry.
        last = error.__cause__
        message = (
            _model_failure_message(run.routing_model_id, last)
            if isinstance(last, openai.OpenAIError)
            else f"The model {run.routing_model_id!r} could not be reached through the API gateway."
        )
        await _fail(
            socket_id, user_id, code=_MODEL_UNAVAILABLE_CODE,
            message=f"{message} It was tried {len(error.attempts)} times ({error}).",
            exception=error, thread_id=thread_id, run_started=True,
        )
        return
    except Exception as error:  # noqa: BLE001 -- a defect, answered with its report
        await _fail(
            socket_id, user_id, code=UNEXPECTED_EXCEPTION_CODE,
            message=(
                f"The DevOps agent failed with a defect of the control plane "
                f"({type(error).__name__}: {error}). An error report was written; send its "
                "id to support."
            ),
            exception=error, thread_id=thread_id, run_started=True,
        )
        return
    await emit_to_thread(thread_id, "done", {})


async def _compact_to_end(
    socket_id: str,
    service: DevopsAgentService,
    owner_user_id: uuid.UUID,
    thread_id: uuid.UUID,
    routing_model_id: str,
    what_to_keep: str | None,
) -> None:
    """Compact the thread for the operator's /compact message and emit the terminal
    event. The compaction's own events say what it did or why it failed."""

    async def emit(event: str, event_data: dict[str, Any]) -> None:
        await emit_to_thread(thread_id, event, event_data)

    trigger = {"trigger": CompactionTrigger.OPERATOR.value}
    await emit_to_thread(thread_id, "compaction_started", trigger)
    try:
        await service.compact_thread(
            owner_user_id=owner_user_id,
            thread_id=thread_id,
            routing_model_id=routing_model_id,
            what_to_keep=what_to_keep,
            emit=emit,
            socket_id=socket_id,
        )
    except CompactionStopped:
        await emit_to_thread(thread_id, "cancelled", {})
        return
    except ThreadNotFound as error:
        failure: Exception = CompactionFailed(
            f"you have no DevOps agent conversation {thread_id}: it was deleted, or it "
            "belongs to another account"
        )
        failure.__cause__ = error
    except ThreadRunInProgress as error:
        failure = CompactionFailed("the agent is still working in this conversation")
        failure.__cause__ = error
    except Exception as error:  # noqa: BLE001 -- reported and shown below
        failure = error
    else:
        await emit_to_thread(thread_id, "done", {})
        return
    message, error_report_id = await report_compaction_failure(
        failure,
        routing_model_id=routing_model_id,
        owner_user_id=owner_user_id,
        thread_id=thread_id,
    )
    logger.warning(
        "The /compact of DevOps agent thread %s failed (%s): %s; error report %s",
        thread_id,
        type(failure).__name__,
        failure,
        error_report_id,
    )
    await emit_to_thread(
        thread_id,
        "compaction_failed",
        {**trigger, "message": message, "error_report_id": error_report_id},
    )
    await emit_to_thread(thread_id, "done", {})


async def _refuse(socket_id: str, message: str) -> None:
    """A chat refused before it ran, for a reason the operator corrects on the page."""
    await _fail(
        socket_id, None, code=_RUN_REFUSED_CODE, message=message, exception=None, thread_id=None
    )


@socketio_server.event
@report_socketio_failures
async def devops_agent_chat(socket_id: str, data: dict | None = None) -> None:
    """Run one operator message on a DevOps agent conversation."""
    payload = data if isinstance(data, dict) else {}
    if not await _devops_agent_enabled():
        await _refuse(socket_id, feature_disabled_message(DEVOPS_AGENT))
        return
    if not await _socket_holds(socket_id, Permission.DEVOPS_AGENT_WRITE):
        await _refuse(
            socket_id,
            f"Chatting with the DevOps agent needs the permission "
            f"{Permission.DEVOPS_AGENT_WRITE.value}, which your account does not hold. An "
            "administrator gives an account a role under Configuration → Access → Users.",
        )
        return
    message = str(payload.get("message") or "").strip()
    routing_model_id = str(payload.get("routing_model_id") or "").strip()
    if not message:
        await _refuse(socket_id, "The message is empty. Type a question, then send it.")
        return
    if not routing_model_id:
        await _refuse(
            socket_id, "No model is chosen. Choose a model at the top of the DevOps Agent page."
        )
        return
    raw_thread_id = payload.get("devops_agent_thread_id")
    try:
        thread_id = uuid.UUID(str(raw_thread_id)) if raw_thread_id else uuid.uuid4()
    except ValueError:
        await _refuse(
            socket_id,
            f"{raw_thread_id!r} is not a conversation id. Open the conversation from the list, "
            "or start a new one.",
        )
        return
    try:
        service = devops_agent_service()
    except DevopsAgentNotConfigured as error:
        await _fail(
            socket_id, None, code=UNEXPECTED_EXCEPTION_CODE,
            message=f"The DevOps agent is not running in this control plane ({error}). An "
            "error report was written; send its id to support.",
            exception=error, thread_id=None,
        )
        return
    socket_session = await socketio_server.get_session(socket_id)
    owner_user_id = uuid.UUID(socket_session["user_id"])
    is_compact_command, what_to_keep = parse_compact_command(message)
    if is_compact_command:
        if not raw_thread_id:
            await _refuse(
                socket_id,
                operator_message(
                    "Nothing was compacted.",
                    ["this conversation has no messages yet"],
                    [f"Send {COMPACT_COMMAND} in a conversation that has grown long."],
                ),
            )
            return
        # The connection follows the thread, so the compaction's events reach it.
        await socketio_server.enter_room(socket_id, thread_room(thread_id))
        task = asyncio.create_task(
            _compact_to_end(
                socket_id, service, owner_user_id, thread_id, routing_model_id, what_to_keep
            ),
            name=f"devops-agent-compact-command-{thread_id}",
        )
        # The event loop holds a task only weakly: keep it until it ends.
        _compact_command_tasks.add(task)
        task.add_done_callback(_compact_command_tasks.discard)
        return
    environ = socketio_server.get_environ(socket_id) or {}
    credential_headers = {"Cookie": environ.get("HTTP_COOKIE", "")}
    raw_key_id = payload.get("control_plane_api_key_id")
    if raw_key_id:
        try:
            async with database.session_factory() as database_session:
                control_plane_api_key = await control_plane_api_key_for_agent(
                    database_session, str(raw_key_id), owner_user_id
                )
        except ControlPlaneApiKeyNotUsable as error:
            await _refuse(socket_id, str(error))
            return
        credential_headers = {"Authorization": f"Bearer {control_plane_api_key}"}
    # A second message while a run of the thread is going: the page blocks it, so this
    # is a page that lost track of the run; the old run stops first.
    await service.stop_thread_run(thread_id)
    # The browser's own address goes with every route call of the run, so a route that
    # answers an address of the control plane answers the one this browser uses.
    credential_headers.update(
        caller_origin_headers(
            environ.get("HTTP_HOST"),
            environ.get("HTTP_X_FORWARDED_PROTO") or environ.get("wsgi.url_scheme"),
        )
    )
    # The connection that sends follows the thread, so the run's events reach it.
    await socketio_server.enter_room(socket_id, thread_room(thread_id))
    if not raw_thread_id:
        await _emit(socket_id, "thread_id", {"devops_agent_thread_id": str(thread_id)})

    async def emit(event: str, event_data: dict[str, Any]) -> None:
        await emit_to_thread(thread_id, event, event_data)

    service.start_run(
        socket_id=socket_id,
        owner_user_id=owner_user_id,
        thread_id=thread_id,
        message=message,
        routing_model_id=routing_model_id,
        credential_headers=credential_headers,
        source_address=environ.get("REMOTE_ADDR"),
        emit=emit,
        run_task=lambda run: asyncio.create_task(
            _run_to_end(socket_id, owner_user_id, thread_id, run),
            name=f"devops-agent-run-{thread_id}",
        ),
    )


@socketio_server.event
@report_socketio_failures
async def devops_agent_follow(socket_id: str, data: dict | None = None) -> None:
    """Follow one thread's runs on this connection: join its room, and answer whether a
    run of it is in progress here. A thread of another account is refused as unknown."""
    payload = data if isinstance(data, dict) else {}
    if not await _socket_holds(socket_id, Permission.DEVOPS_AGENT_READ):
        return
    try:
        thread_id = uuid.UUID(str(payload.get("devops_agent_thread_id") or ""))
    except ValueError:
        return
    try:
        service = devops_agent_service()
    except DevopsAgentNotConfigured:
        return
    socket_session = await socketio_server.get_session(socket_id)
    owner_user_id = uuid.UUID(socket_session["user_id"])
    if not await service.store.owns(owner_user_id, thread_id):
        return
    await socketio_server.enter_room(socket_id, thread_room(thread_id))
    await _emit(
        socket_id,
        "following",
        {"devops_agent_thread_id": str(thread_id), "running": service.thread_is_running(thread_id)},
    )


@socketio_server.event
@report_socketio_failures
async def devops_agent_unfollow(socket_id: str, data: dict | None = None) -> None:
    """Stop following a thread's runs on this connection (the page shows another)."""
    payload = data if isinstance(data, dict) else {}
    try:
        thread_id = uuid.UUID(str(payload.get("devops_agent_thread_id") or ""))
    except ValueError:
        return
    await socketio_server.leave_room(socket_id, thread_room(thread_id))


@socketio_server.event
@report_socketio_failures
async def devops_agent_stop(socket_id: str, data: dict | None = None) -> None:
    """Stop a thread's run (``devops_agent_thread_id``; without it, the run this
    connection started). Its terminal ``cancelled`` event says it stopped; when nothing
    was running (the run ended while the stop travelled), nothing is emitted. A thread
    of another account is not stopped."""
    payload = data if isinstance(data, dict) else {}
    try:
        service = devops_agent_service()
    except DevopsAgentNotConfigured:
        # Without the service no run was ever started, so there is nothing to stop:
        # the same answer as a stop that arrives after the run ended.
        return
    raw_thread_id = payload.get("devops_agent_thread_id")
    if not raw_thread_id:
        await service.stop_run(socket_id)
        return
    try:
        thread_id = uuid.UUID(str(raw_thread_id))
    except ValueError:
        return
    socket_session = await socketio_server.get_session(socket_id)
    if not await service.store.owns(uuid.UUID(socket_session["user_id"]), thread_id):
        return
    await service.stop_thread_run(thread_id)
