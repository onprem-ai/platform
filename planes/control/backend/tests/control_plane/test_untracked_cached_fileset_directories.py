"""The broker of untracked directory removals: an answer reaches its waiter whole, and a
node without a stream here fails at once."""

import asyncio
import uuid

import pytest

from control_plane.inference_node_requests import InferenceNodeDidNotAccept
from control_plane.untracked_cached_fileset_directories import UntrackedCachedFilesetDirectoryBroker
from onprem_ai.platform.v1 import inference_management_pb2 as pb


class _Node:
    def __init__(self, broker: UntrackedCachedFilesetDirectoryBroker, error: pb.ErrorDetail | None) -> None:
        self.broker = broker
        self.error = error
        self.sent: list[pb.RemoveUntrackedCachedFilesetDirectoryRequest] = []

    def send_remove_untracked_cached_fileset_directory_request(
        self, inference_node_id: uuid.UUID, request: pb.RemoveUntrackedCachedFilesetDirectoryRequest
    ) -> bool:
        self.sent.append(request)
        result = pb.RemoveUntrackedCachedFilesetDirectoryResult(request_id=request.request_id)
        if self.error is not None:
            result.error.CopyFrom(self.error)
        answer = pb.InferenceNodeMessage(remove_untracked_cached_fileset_directory_result=result)
        asyncio.get_running_loop().call_soon(self.broker.resolve, answer)
        return True


async def test_a_removed_directory_answers_none_and_a_refusal_answers_the_node_s_reason() -> None:
    broker = UntrackedCachedFilesetDirectoryBroker()
    node = _Node(broker, None)
    assert await broker.remove(node, uuid.uuid4(), provider="onprem-ai", directory_name="org--copied") is None
    assert (node.sent[0].provider, node.sent[0].directory_name) == ("onprem-ai", "org--copied")

    refusal = pb.ErrorDetail(code="untracked-directory-tracked", message="onprem-ai/org--a is a cached file set this node tracks now")
    answer = await broker.remove(_Node(broker, refusal), uuid.uuid4(), provider="onprem-ai", directory_name="org--a")
    assert answer is not None and (answer.code, answer.message) == (refusal.code, refusal.message)


async def test_a_node_without_a_stream_here_fails_at_once() -> None:
    class _Elsewhere:
        def send_remove_untracked_cached_fileset_directory_request(self, inference_node_id, request) -> bool:
            return False

    with pytest.raises(InferenceNodeDidNotAccept, match="kept-from-before"):
        await UntrackedCachedFilesetDirectoryBroker().remove(
            _Elsewhere(), uuid.uuid4(), provider="", directory_name="kept-from-before"
        )
