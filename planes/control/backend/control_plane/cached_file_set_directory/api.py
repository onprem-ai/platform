"""Changing an inference node's cached file set directory from the control plane.

Command-oriented: the operator asks one inference node to keep its cached file sets
elsewhere, and the node answers with the directory in effect afterwards. The node is
authoritative for every rule -- the path's shape, that it holds no cached file set and runs
no download, that the new directory is empty and writable -- and applies them the same
way for its local CLI (`onprem-ai-node cached-file-set-dir set <path>`). This route checks only that
a path was given at all, and translates the node's answer into the operator's terms.

Every refusal the operator can resolve is answered with what to do next and where in the
control plane to do it: 409 while the node's own state (model weights, downloads, its
connection, an answer that did not arrive in time) blocks the change, 422 when the chosen
path is the problem. A failure no
operator action can fix -- the node could not record the change, or answered with
something this control plane cannot read -- is a 500 that names the error report written
for it.
"""

import logging
import uuid
from typing import Annotated, NoReturn

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.permissions import Permission
from control_plane.database import end_transaction_before_waiting, get_session
from control_plane.inference_node_requests import (
    InferenceNodeDidNotAccept,
    InferenceNodeDidNotAnswer,
)
from control_plane.cached_file_set_directory.broker import (
    CachedFileSetDirectoryBroker,
    CachedFileSetDirectoryRequestSender,
)
from control_plane.cached_file_set_directory.domain import (
    DOWNLOADS_ACTIVE_CODE,
    INVALID_CODE,
    NOT_EMPTY_CODE,
    NOT_WRITABLE_CODE,
    TARGET_NOT_EMPTY_CODE,
    ChangeCachedFileSetDirectoryRequest,
    ChangeCachedFileSetDirectoryView,
    CachedFileSetDirectoryChangeRefused,
)
from control_plane.models import InferenceNodeRow
from control_plane.schemas import User
from control_plane.admin_ui import admin_ui
from control_plane.error_reports.domain import ExpectedWaitRefusal

logger = logging.getLogger(__name__)
router = APIRouter(prefix="/api/v1/inference-nodes", tags=["cached file set directory"])

CHANGE_ROUTE = "/api/v1/inference-nodes/cached-file-set-directory/change"
AUDIT_ACTION = "inference-node.change-cached-file-set-directory"


class _InferenceNode(BaseModel):
    """What the route needs to know about the node it is asking."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    inference_node_id: uuid.UUID
    display_name: str
    # The cached file set directory the node last reported; None before it ever did.
    reported_directory: str | None


@router.post(
    "/cached-file-set-directory/change",
    summary="Change where an inference node keeps its cached file sets",
    **admin_ui(audited(AUDIT_ACTION)),
)
async def change_cached_file_set_directory(
    payload: ChangeCachedFileSetDirectoryRequest,
    request: Request,
    administrator: Annotated[User, Depends(require_permission(Permission.INFERENCE_NODES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> ChangeCachedFileSetDirectoryView:
    """Ask the inference node to keep its cached file sets in another directory.

    The node changes nothing unless it holds no cached file set and runs no download. It
    creates the new directory (or adopts an existing empty one), proves it writable,
    records it, switches to it and deletes the previous directory. A previous directory
    it could not delete is reported in `previous_directory_removal_error`; the change
    stands.
    """
    requested_directory = payload.cached_file_set_directory
    inference_node = await _require_inference_node(database_session, payload.inference_node_id)
    _require_plausible_path(requested_directory)
    sender, broker = _require_command_path(request)
    logger.info(
        "Operator %s requested changing the cached file set directory of inference node %s "
        "(%s) from %s to %s",
        administrator.username,
        inference_node.display_name,
        inference_node.inference_node_id,
        inference_node.reported_directory,
        requested_directory,
    )
    await end_transaction_before_waiting(database_session)
    try:
        changed = await broker.change(
            sender,
            inference_node.inference_node_id,
            cached_file_set_directory=requested_directory,
        )
    except Exception as error:
        logger.warning(
            "Operator %s's request to change the cached file set directory of inference node "
            "%s (%s) from %s to %s did not complete (%s): %s",
            administrator.username,
            inference_node.display_name,
            inference_node.inference_node_id,
            inference_node.reported_directory,
            requested_directory,
            type(error).__name__,
            error,
        )
        # The refused or failed attempt is audited by the error handler, after it wrote
        # the error report, so the audit record links that report (audit_refusals.py).
        _raise_for(error, inference_node, requested_directory)

    logger.info(
        "Inference node %s (%s) now keeps its cached file sets in %s (requested by operator %s, "
        "previously %s)%s",
        inference_node.display_name,
        inference_node.inference_node_id,
        changed.cached_file_set_directory,
        administrator.username,
        inference_node.reported_directory,
        (
            f"; the previous directory could not be deleted: {changed.previous_directory_removal_error}"
            if changed.previous_directory_removal_error
            else ""
        ),
    )
    await _record_change_audit(
        database_session,
        administrator,
        inference_node,
        requested_directory=requested_directory,
        outcome="succeeded",
        outcome_reason=changed.previous_directory_removal_error,
    )
    return changed


def _raise_for(error: Exception, inference_node: _InferenceNode, requested_directory: str) -> NoReturn:
    """The one mapping from a change that did not complete to what the operator is told."""
    if isinstance(error, CachedFileSetDirectoryChangeRefused):
        expected = _expected_refusal(error, inference_node, requested_directory)
        if expected is not None:
            raise expected from error
        # cached-file-set-directory-not-persisted, cached-file-set-directory-inspection-failed
        # (the node could not read its own download records or tracked model weights), or
        # a code this control plane does not know: nothing the operator does resolves it.
        raise _defect(
            "The inference node could not complete the cached file set directory change and "
            "nothing changed. This is a defect, not something you can fix from here."
        ) from error
    if isinstance(error, InferenceNodeDidNotAccept):
        raise ExpectedWaitRefusal(
            (
                f"Inference node {inference_node.display_name} is not connected to the control "
                "plane right now, so the cached file set directory was not changed. Check under "
                "Servers that the node shows as connected, then try again."
            ),
        ) from error
    if isinstance(error, InferenceNodeDidNotAnswer):
        # 409, not 504: a missing answer is resolved by the operator checking and retrying,
        # and every 5xx here is answered as a defect with an error report.
        raise ExpectedWaitRefusal(
            (
                f"Inference node {inference_node.display_name} did not confirm the model "
                f"weights directory change to {requested_directory} in time. Its connection "
                "to the control plane may have dropped, or the change may still be finishing. "
                f"Check the cached file set directory under Servers → {inference_node.display_name} "
                "→ Config, and try again if it has not changed."
            ),
        ) from error
    # An answer this control plane cannot read, or a defect in sending it: ours.
    raise _defect(
        "The control plane could not read the inference node's answer to the model weights "
        "directory change. This is a defect, not something you can fix from here."
    ) from error


def _expected_refusal(
    refusal: CachedFileSetDirectoryChangeRefused,
    inference_node: _InferenceNode,
    requested_directory: str,
) -> HTTPException | None:
    node = inference_node.display_name
    current_directory = refusal.cached_file_set_directory or inference_node.reported_directory
    current = current_directory or "its current cached file set directory"
    found = refusal.detail
    if refusal.code == NOT_EMPTY_CODE:
        return HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"This inference node still holds model weights in {current}. Remove them "
                f"under Servers → {node} → Work, then change the directory again. "
                f"The inference node found: {found}"
            ),
        )
    if refusal.code == DOWNLOADS_ACTIVE_CODE:
        return HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"This inference node is still downloading model weights into {current}. "
                f"Cancel the downloads under Servers → {node} → Work, or wait for them to "
                "finish and remove those model weights, then change the directory again. "
                f"The inference node reported: {found}"
            ),
        )
    if refusal.code == TARGET_NOT_EMPTY_CODE:
        return HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"{requested_directory} already exists on the inference node and is not empty, "
                "so it cannot become the cached file set directory. Choose a new or empty "
                "directory, or empty that one on the node, then retry. "
                f"The inference node found: {found}"
            ),
        )
    if refusal.code == INVALID_CODE:
        return HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"{requested_directory} cannot be the cached file set directory: {found}. Enter "
                f"an absolute path that is not the current directory ({current}) and is "
                "neither inside it nor contains it, then retry."
            ),
        )
    if refusal.code == NOT_WRITABLE_CODE:
        if not refusal.retryable:
            # The machine's directory preparation failed after it acted: a defect,
            # answered with a report like every other one.
            return None
        # The node's message is complete and laid out in keyword lines (what failed,
        # Cause:, Fix: with the exact commands), so it passes through as it is: a
        # sentence of the control plane's own after it would name the next step twice.
        return HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_CONTENT, detail=found)
    return None


def _defect(what_happened: str) -> HTTPException:
    """A 500 the error handler turns into an error report named in the response.

    The technical detail -- the node's code and reason, or the answer that could not be
    read -- is the chained exception, which the report package keeps with its frames.
    """
    return HTTPException(
        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
        detail=(
            f"{what_happened} An error report has been generated; contact support with the "
            "error report id in this response."
        ),
    )


async def _record_change_audit(
    database_session: AsyncSession,
    administrator: User,
    inference_node: _InferenceNode,
    *,
    requested_directory: str,
    outcome: str,
    outcome_reason: str | None,
) -> None:
    """One audit record per attempt, whatever its outcome: nothing else is written by
    this route, so the record commits on its own."""
    await record_audit(
        database_session,
        action=AUDIT_ACTION,
        trigger=AuditTrigger(
            kind="api",
            context={"method": "POST", "route": CHANGE_ROUTE, "request_id": str(uuid.uuid4())},
        ),
        actor=UserActor.of(administrator),
        inference_node_id=inference_node.inference_node_id,
        targets=[AuditTarget(kind="inference-node", id=str(inference_node.inference_node_id))],
        parameters={
            "cached_file_set_directory": requested_directory,
            "previous_cached_file_set_directory": inference_node.reported_directory,
        },
        outcome=outcome,
        outcome_reason=outcome_reason,
    )
    await database_session.commit()


def _require_plausible_path(cached_file_set_directory: str) -> None:
    """A cheap early refusal for a path that cannot be right; the node decides the rest."""
    if not cached_file_set_directory.strip():
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                "Enter the absolute path of the directory where the inference node should keep "
                "its cached file sets (model weights and benchmark files), then retry."
            ),
        )
    if not cached_file_set_directory.startswith("/"):
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_CONTENT,
            detail=(
                f"{cached_file_set_directory} is not an absolute path. Enter the full path on the "
                "inference node, starting with /, then retry."
            ),
        )


async def _require_inference_node(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> _InferenceNode:
    """Reject an unknown node before anything is sent: a mistyped id must not look like
    a node that is offline."""
    row = (
        await database_session.execute(
            select(InferenceNodeRow.display_name, InferenceNodeRow.data_directories).where(
                InferenceNodeRow.inference_node_id == inference_node_id
            )
        )
    ).tuples().one_or_none()
    if row is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"No inference node with id {inference_node_id} is known to this control plane.",
        )
    display_name, data_directories = row
    reported = data_directories.get("cached_file_set_directory") if data_directories else None
    return _InferenceNode(
        inference_node_id=inference_node_id,
        display_name=display_name,
        reported_directory=reported or None,
    )


def _require_command_path(
    request: Request,
) -> tuple[CachedFileSetDirectoryRequestSender, CachedFileSetDirectoryBroker]:
    """Both halves of the command path must exist on this control-plane backend instance;
    they are absent only while it starts."""
    sender = getattr(request.app.state, "inference_management_service", None)
    broker = getattr(request.app.state, "cached_file_set_directory_broker", None)
    if sender is None or broker is None:
        logger.warning(
            "A cached file set directory change arrived before this control-plane backend "
            "instance could send it (inference management service present: %s, model "
            "weights directory broker present: %s)",
            sender is not None,
            broker is not None,
        )
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "The control plane is still starting and cannot reach inference nodes yet, so "
                "the cached file set directory was not changed. Try again in a moment."
            ),
        )
    return sender, broker
