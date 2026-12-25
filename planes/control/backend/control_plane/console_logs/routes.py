"""The console log window's kept logs: `/api/v1/logs/read-archive` and
`/api/v1/logs/download-archive`.

Command-oriented HTTP per ``CLAUDE.md``. They live in the logs area beside
``logs/list`` and ``logs/read`` (``control_plane.logs``): one area for every log. The
console log window shows a finished operation's output whole, so ``read-archive``
answers the end of the kept log as one text, and ``download-archive`` the whole file;
searching a log is ``logs/read``. The kept log is a document in object storage; the
registry row points at it and, when there is none, says why.
"""

import logging
import uuid
from collections.abc import AsyncIterator
from typing import NoReturn

from fastapi import APIRouter, Depends, HTTPException, Query, Request, status
from fastapi.responses import StreamingResponse
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.console_logs.registry import (
    ConsoleLogArchiveReference,
    read_console_log_archive_reference,
)
from control_plane.database import end_transaction_before_waiting, get_session
from control_plane.document_object_store import (
    DocumentObjectKeyNotFound,
    DocumentObjectStore,
    DocumentObjectStoreError,
    document_object_store_of,
)
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui

logger = logging.getLogger("uvicorn.error")

router = APIRouter(prefix="/api/v1/logs", tags=["logs"])

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The most of an archive `read-archive` answers: its end, where a failed run says why.
#: Two mebibytes is tens of thousands of lines -- more than a terminal panel scrolls
#: through -- and keeps one answer a bounded JSON body; the download has the rest.
CONSOLE_LOG_ARCHIVE_READ_MAXIMUM_BYTES = 2 * (1 << 20)


class ConsoleLogStreamArchiveRequest(BaseModel):
    model_config = _STRICT

    console_log_stream_id: uuid.UUID = Field(
        strict=False,
        description=(
            "The kept operation log to read: logs/list answers it as "
            "log.console_log_stream_id, and a replica's console_log_stream_id "
            "(inference-services/list) names its deployment log. A followed live output "
            "is never kept."
        ),
    )


class ConsoleLogArchiveText(BaseModel):
    model_config = _STRICT

    console_log_stream_id: uuid.UUID
    text: str
    # Whether the beginning was left out; the first line of ``text`` then says how much.
    truncated: bool
    archive_byte_size: int


def _no_archive(
    console_log_stream_id: uuid.UUID, reference: ConsoleLogArchiveReference | None
) -> NoReturn:
    if reference is None:
        detail = (
            f"The control plane has no record of console log {console_log_stream_id}. "
            "Open the console log from the inference service or operation it belongs "
            "to; a log that is still starting is shown live there."
        )
    elif reference.archive_unavailable_reason is not None:
        detail = (
            "The archived console log is not available: "
            f"{reference.archive_unavailable_reason}"
        )
    else:
        detail = (
            "The archived console log is not available yet: it is stored once the run "
            "finishes and the inference node has delivered it. Watch the live console "
            "log until then, and try again once the run has finished."
        )
    raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail=detail)


async def _require_archive(
    database_session: AsyncSession, console_log_stream_id: uuid.UUID
) -> tuple[str, int]:
    reference = await read_console_log_archive_reference(
        database_session, console_log_stream_id
    )
    if (
        reference is None
        or reference.archive_object_key is None
        or reference.archive_byte_size is None
    ):
        _no_archive(console_log_stream_id, reference)
    return reference.archive_object_key, reference.archive_byte_size


def _unreadable(exc: DocumentObjectStoreError) -> HTTPException:
    """Object storage refused: expected, and the store's own reason is the operator's."""
    return HTTPException(
        status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
        detail=(
            f"The archived console log could not be read from object storage: {exc} "
            "Check object storage under Configuration, then try again."
        ),
    )


def _missing_object() -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_404_NOT_FOUND,
        detail=(
            "The archived console log is not available: its file is no longer in object "
            "storage. The next run of this operation is archived as usual."
        ),
    )


@router.post("/read-archive", **admin_ui(shared_with_agents()))
async def read_console_log_archive(
    read_request: ConsoleLogStreamArchiveRequest,
    request: Request,
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_NODE_LOGS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> ConsoleLogArchiveText:
    """The end of one kept operation log as one text, at most its last 2 MiB, for the
    console log window. To search a log, or read it in parts, use logs/read."""
    object_key, archive_byte_size = await _require_archive(
        database_session, read_request.console_log_stream_id
    )
    await end_transaction_before_waiting(database_session)
    object_store = document_object_store_of(request)
    omitted_bytes = max(0, archive_byte_size - CONSOLE_LOG_ARCHIVE_READ_MAXIMUM_BYTES)
    try:
        if archive_byte_size == 0:
            data = b""
        else:
            data = await object_store.read_object_range(
                object_key, omitted_bytes, archive_byte_size - omitted_bytes
            )
    except DocumentObjectKeyNotFound as exc:
        raise _missing_object() from exc
    except DocumentObjectStoreError as exc:
        raise _unreadable(exc) from exc
    text = data.decode("utf-8", errors="replace")
    truncated = omitted_bytes > 0
    if truncated:
        # A cut through the middle of a line reads as a garbled line; start at the next.
        newline = text.find("\n")
        if newline != -1:
            text = text[newline + 1 :]
        text = (
            f"[The first {omitted_bytes} bytes of this {archive_byte_size}-byte console "
            "log are not shown here; download the console log for the whole run.]\n"
            + text
        )
    return ConsoleLogArchiveText(
        console_log_stream_id=read_request.console_log_stream_id,
        text=text,
        truncated=truncated,
        archive_byte_size=archive_byte_size,
    )


async def _close(stream: AsyncIterator[bytes]) -> None:
    """Release the object storage connection behind a stream now, not at collection."""
    aclose = getattr(stream, "aclose", None)
    if aclose is not None:
        await aclose()


@router.get("/download-archive", **admin_ui())
async def download_console_log_archive(
    request: Request,
    console_log_stream_id: uuid.UUID = Query(...),
    _authenticated_user: User = Depends(require_permission(Permission.INFERENCE_NODE_LOGS_READ)),
    database_session: AsyncSession = Depends(get_session),
) -> StreamingResponse:
    """The whole kept operation log as a text file, for the console log window's
    download. To search a log, or read it in parts, use logs/read."""
    object_key, archive_byte_size = await _require_archive(
        database_session, console_log_stream_id
    )
    # The download takes as long as the browser needs for it, and reads nothing more here.
    await end_transaction_before_waiting(database_session)
    object_store = document_object_store_of(request)
    # The first chunk is read before the response starts, so a missing object or a
    # refusing store is an HTTP error with its reason, not a download cut at 0 bytes.
    stream = object_store.open_object(object_key)
    try:
        first_chunk = await anext(stream, b"")
    except DocumentObjectKeyNotFound as exc:
        await _close(stream)
        raise _missing_object() from exc
    except DocumentObjectStoreError as exc:
        await _close(stream)
        raise _unreadable(exc) from exc

    async def _body() -> AsyncIterator[bytes]:
        sent = len(first_chunk)
        try:
            if first_chunk:
                yield first_chunk
            async for chunk in stream:
                sent += len(chunk)
                yield chunk
        finally:
            await _close(stream)
        if sent != archive_byte_size:
            logger.warning(
                "Console log archive %s streamed %d bytes, although its registry row "
                "records %d",
                object_key,
                sent,
                archive_byte_size,
            )

    return StreamingResponse(
        _body(),
        media_type="text/plain; charset=utf-8",
        headers={
            "Content-Disposition": (
                f'attachment; filename="console-log-{console_log_stream_id}.log"'
            ),
        },
    )
