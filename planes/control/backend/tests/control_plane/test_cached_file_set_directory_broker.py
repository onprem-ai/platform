"""Matching a cached file set directory change to the inference node's answer.

The answer arrives on the management stream with no request/response framing, so the
broker correlates it by `request_id`. These tests pin that an answer resolves its waiter,
that a node held by another instance fails at once, and that a node that never answers
fails at the deadline with no request left behind.
"""

import asyncio
import uuid

import pytest

from control_plane.inference_node_requests import (
    InferenceNodeDidNotAccept,
    InferenceNodeDidNotAnswer,
    UnsupportedInferenceNodeAnswer,
)
from control_plane.cached_file_set_directory.broker import CachedFileSetDirectoryBroker
from control_plane.cached_file_set_directory.domain import (
    CHANGE_DEADLINE_SECONDS,
    NOT_EMPTY_CODE,
    CachedFileSetDirectoryChangeRefused,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

NEW_DIRECTORY = "/mnt/___probe___/cached-file-sets"
OLD_DIRECTORY = "/var/lib/___probe___/cached-file-sets"


def change_answer(request_id: str, **fields) -> pb.InferenceNodeMessage:
    return pb.InferenceNodeMessage(
        change_cached_file_set_directory_result=pb.ChangeCachedFileSetDirectoryResult(
            request_id=request_id, **fields
        )
    )


class AnsweringSender:
    """Answers from inside the send, as the inbound loop does relative to the request."""

    def __init__(self, broker: CachedFileSetDirectoryBroker, *, answer=None, accepts: bool = True) -> None:
        self._broker = broker
        self._answer = answer
        self._accepts = accepts
        self.requests: list[pb.ChangeCachedFileSetDirectoryRequest] = []

    def send_change_cached_file_set_directory_request(
        self,
        inference_node_id: uuid.UUID,
        change_cached_file_set_directory_request: pb.ChangeCachedFileSetDirectoryRequest,
    ) -> bool:
        del inference_node_id
        self.requests.append(change_cached_file_set_directory_request)
        if not self._accepts:
            return False
        if self._answer is not None:
            self._broker.resolve(self._answer(change_cached_file_set_directory_request.request_id))
        return True


def test_the_deadline_allows_for_deleting_a_large_empty_tree() -> None:
    assert CHANGE_DEADLINE_SECONDS == 60.0


async def test_an_answer_resolves_the_request_that_asked() -> None:
    broker = CachedFileSetDirectoryBroker()
    sender = AnsweringSender(
        broker,
        answer=lambda request_id: change_answer(
            request_id,
            cached_file_set_directory=NEW_DIRECTORY,
            previous_directory_removal_error=f"remove {OLD_DIRECTORY}: device or resource busy",
        ),
    )

    changed = await broker.change(sender, uuid.uuid4(), cached_file_set_directory=NEW_DIRECTORY)

    (sent,) = sender.requests
    assert sent.cached_file_set_directory == NEW_DIRECTORY
    assert sent.request_id
    assert changed.cached_file_set_directory == NEW_DIRECTORY
    assert changed.previous_directory_removal_error == (
        f"remove {OLD_DIRECTORY}: device or resource busy"
    )
    assert broker.pending_count == 0


async def test_a_clean_change_carries_no_removal_error() -> None:
    broker = CachedFileSetDirectoryBroker()
    sender = AnsweringSender(
        broker,
        answer=lambda request_id: change_answer(request_id, cached_file_set_directory=NEW_DIRECTORY),
    )

    changed = await broker.change(sender, uuid.uuid4(), cached_file_set_directory=NEW_DIRECTORY)

    assert changed.previous_directory_removal_error is None


async def test_a_refusal_carries_the_code_the_reason_and_the_directory_still_in_effect() -> None:
    broker = CachedFileSetDirectoryBroker()

    def refusal(request_id: str) -> pb.InferenceNodeMessage:
        message = change_answer(request_id, cached_file_set_directory=OLD_DIRECTORY)
        message.change_cached_file_set_directory_result.error.code = NOT_EMPTY_CODE
        message.change_cached_file_set_directory_result.error.message = "found qwen3-8b/"
        return message

    with pytest.raises(CachedFileSetDirectoryChangeRefused) as raised:
        await broker.change(
            AnsweringSender(broker, answer=refusal), uuid.uuid4(), cached_file_set_directory=NEW_DIRECTORY
        )

    assert raised.value.code == NOT_EMPTY_CODE
    assert raised.value.detail == "found qwen3-8b/"
    assert raised.value.cached_file_set_directory == OLD_DIRECTORY
    assert broker.pending_count == 0


async def test_a_success_without_a_directory_is_an_unreadable_answer() -> None:
    broker = CachedFileSetDirectoryBroker()
    with pytest.raises(UnsupportedInferenceNodeAnswer):
        await broker.change(
            AnsweringSender(broker, answer=lambda request_id: change_answer(request_id)),
            uuid.uuid4(),
            cached_file_set_directory=NEW_DIRECTORY,
        )


async def test_a_node_held_by_another_instance_is_not_accepted_and_leaves_nothing_behind() -> None:
    broker = CachedFileSetDirectoryBroker()

    with pytest.raises(InferenceNodeDidNotAccept) as raised:
        await broker.change(
            AnsweringSender(broker, accepts=False), uuid.uuid4(), cached_file_set_directory=NEW_DIRECTORY
        )

    assert "holds no management stream on this control-plane backend instance" in str(raised.value)
    assert broker.pending_count == 0


async def test_a_node_that_never_answers_times_out_and_leaves_nothing_behind() -> None:
    broker = CachedFileSetDirectoryBroker()

    with pytest.raises(InferenceNodeDidNotAnswer) as raised:
        await broker.change(
            AnsweringSender(broker),
            uuid.uuid4(),
            cached_file_set_directory=NEW_DIRECTORY,
            deadline_seconds=0.01,
        )

    assert "did not answer" in str(raised.value)
    assert NEW_DIRECTORY in str(raised.value)
    assert broker.pending_count == 0


async def test_a_late_answer_after_the_timeout_resolves_nothing() -> None:
    broker = CachedFileSetDirectoryBroker()
    sender = AnsweringSender(broker)
    with pytest.raises(InferenceNodeDidNotAnswer):
        await broker.change(sender, uuid.uuid4(), cached_file_set_directory=NEW_DIRECTORY, deadline_seconds=0.01)

    (sent,) = sender.requests
    assert broker.resolve(change_answer(sent.request_id, cached_file_set_directory=NEW_DIRECTORY)) is False


async def test_an_unrelated_payload_is_not_mistaken_for_an_answer() -> None:
    broker = CachedFileSetDirectoryBroker()
    unrelated = pb.InferenceNodeMessage(
        compute_device_process_result=pb.ComputeDeviceProcessResult(request_id="req-1")
    )
    assert broker.resolve(unrelated) is False


async def test_shutting_down_with_an_open_request_tells_the_waiter_why() -> None:
    broker = CachedFileSetDirectoryBroker()
    sender = AnsweringSender(broker)
    waiting = asyncio.create_task(
        broker.change(sender, uuid.uuid4(), cached_file_set_directory=NEW_DIRECTORY)
    )
    # One loop turn: the task runs up to its await on the answer, having sent.
    await asyncio.sleep(0)
    assert sender.requests

    await broker.aclose()

    with pytest.raises(InferenceNodeDidNotAnswer) as raised:
        await waiting
    assert "shutting down" in str(raised.value)
    assert broker.pending_count == 0
