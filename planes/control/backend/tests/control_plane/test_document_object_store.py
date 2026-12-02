"""The document object store's ranged read, against the memory store and the S3 fake.

A download served in chunks reads through `read_object_range`; both stores must agree
on what a range past the end, a range over the end, and a missing key mean.
"""

from collections.abc import AsyncIterator

import pytest

from control_plane.document_object_store import (
    DocumentObjectKeyNotFound,
    DocumentObjectStore,
    MemoryDocumentObjectStore,
    S3DocumentObjectStore,
)

from tests.control_plane.fake_object_storage import RunningFakeObjectStorage

BUCKET = "onprem-ai-documents"
#: Never a real credential.
ACCESS_KEY = "___probe___access-key"
SECRET_KEY = "___probe___secret-key"
KEY = "deployment-plans/tree-abc/compose.yaml"
CONTENT = b"0123456789"


@pytest.fixture(params=["memory", "s3"])
async def document_object_store(
    request: pytest.FixtureRequest,
) -> AsyncIterator[DocumentObjectStore]:
    if request.param == "memory":
        memory_store = MemoryDocumentObjectStore()
        yield memory_store
        await memory_store.aclose()
        return
    async with RunningFakeObjectStorage(bucket=BUCKET) as running:
        s3_store = S3DocumentObjectStore(
            endpoint_url=running.endpoint_url,
            bucket=BUCKET,
            region="us-east-1",
            access_key=ACCESS_KEY,
            secret_key=SECRET_KEY,
        )
        yield s3_store
        await s3_store.aclose()


async def test_a_range_inside_the_object_reads_exactly_that_slice(
    document_object_store: DocumentObjectStore,
) -> None:
    await document_object_store.write_object(KEY, CONTENT)

    assert await document_object_store.read_object_range(KEY, 2, 3) == b"234"


async def test_a_range_over_the_end_reads_what_is_there(
    document_object_store: DocumentObjectStore,
) -> None:
    await document_object_store.write_object(KEY, CONTENT)

    assert await document_object_store.read_object_range(KEY, 8, 100) == b"89"


async def test_a_range_starting_at_the_end_reads_nothing(
    document_object_store: DocumentObjectStore,
) -> None:
    await document_object_store.write_object(KEY, CONTENT)

    assert await document_object_store.read_object_range(KEY, len(CONTENT), 4) == b""


async def test_a_range_of_a_missing_key_names_the_key(
    document_object_store: DocumentObjectStore,
) -> None:
    with pytest.raises(DocumentObjectKeyNotFound, match="deployment-plans/tree-abc/missing"):
        await document_object_store.read_object_range("deployment-plans/tree-abc/missing", 0, 4)


@pytest.mark.parametrize(("offset", "length"), [(-1, 4), (0, 0)])
async def test_a_range_no_caller_should_ask_for_is_refused(
    document_object_store: DocumentObjectStore, offset: int, length: int
) -> None:
    with pytest.raises(ValueError, match=f"got offset {offset} and length {length}"):
        await document_object_store.read_object_range(KEY, offset, length)
