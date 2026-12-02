"""The one production package store (docs/architecture/error-reports.md, "Storage on the control plane").

Two ways to run this module, and both matter. By default it runs against the in-process
fake of `fake_object_storage.py`, which proves the requests and the parsing of their
answers on any machine. With `ONPREMAI_RUN_OBJECT_STORAGE_TESTS=1` it runs against the
object storage the developer started with the compose stack -- RustFS -- reached at
`OBJECT_STORAGE_ENDPOINT_URL`, which proves the credentials, the signing and the store's
real behaviour. The gate is the same shape as the GPU-host gate.

The failure tests are the ones CLAUDE.md requires: every boundary surfaces the object
storage error code and its message, and no message anywhere carries a credential.
"""

import os
import uuid
from collections.abc import AsyncIterator
from pathlib import Path

import pytest

from control_plane.package_store import PackageFileNotFound, PackageStoreError
from control_plane.package_store.s3 import MULTIPART_THRESHOLD_BYTES, S3PackageStore

from tests.control_plane.fake_object_storage import RunningFakeObjectStorage
from tests.control_plane.package_store_test_support import (
    check_a_file_larger_than_one_part,
    check_a_package_file_that_is_not_there,
    check_package_store_contract,
)

BUCKET = "onprem-ai-control-plane"
#: Never a real credential, and asserted absent from every message this module provokes.
ACCESS_KEY = "GK___probe___0000000000000000"
SECRET_KEY = "a-secret-that-must-never-be-in-a-message"

RUN_AGAINST_REAL_OBJECT_STORAGE = os.environ.get("ONPREMAI_RUN_OBJECT_STORAGE_TESTS") == "1"


@pytest.fixture
async def object_storage() -> AsyncIterator[tuple[str, RunningFakeObjectStorage | None]]:
    """`(endpoint_url, the fake if this run uses one)`.

    The gated run needs no fake: the endpoint, the bucket and the credentials come from
    the environment the compose stack set, exactly as the backend reads them.
    """
    if RUN_AGAINST_REAL_OBJECT_STORAGE:
        yield os.environ["OBJECT_STORAGE_ENDPOINT_URL"], None
        return
    async with RunningFakeObjectStorage(bucket=BUCKET) as running:
        yield running.endpoint_url, running


def _store(endpoint_url: str) -> S3PackageStore:
    if RUN_AGAINST_REAL_OBJECT_STORAGE:
        from control_plane.package_store import build_package_store

        return build_package_store()
    return S3PackageStore(
        endpoint_url=endpoint_url,
        bucket=BUCKET,
        region="us-east-1",
        access_key=ACCESS_KEY,
        secret_key=SECRET_KEY,
    )


@pytest.mark.asyncio
async def test_the_s3_store_satisfies_the_package_store_contract(object_storage) -> None:
    endpoint_url, _fake = object_storage
    store = _store(endpoint_url)
    try:
        await check_package_store_contract(store, error_report_id=str(uuid.uuid4()))
    finally:
        await store.aclose()


@pytest.mark.asyncio
async def test_a_package_file_that_was_never_stored_is_not_found(object_storage) -> None:
    endpoint_url, _fake = object_storage
    store = _store(endpoint_url)
    try:
        await check_a_package_file_that_is_not_there(store, error_report_id=str(uuid.uuid4()))
    finally:
        await store.aclose()


@pytest.mark.asyncio
async def test_a_package_file_over_the_threshold_is_stored_in_parts(
    object_storage, tmp_path: Path
) -> None:
    """Above 8 MiB the store uses a multipart upload, and the file still comes back whole."""
    endpoint_url, fake = object_storage
    store = _store(endpoint_url)
    error_report_id = str(uuid.uuid4())
    try:
        await check_a_file_larger_than_one_part(
            store, error_report_id=error_report_id, source_directory=tmp_path
        )
    finally:
        await store.aclose()
    if fake is not None:
        # The fake proves the parts were assembled in order, which no round trip can.
        assert fake.storage.multipart == {}


@pytest.mark.asyncio
async def test_one_client_serves_every_call(object_storage) -> None:
    """CLAUDE.md: one reusable connection pool, not one per request."""
    endpoint_url, _fake = object_storage
    store = _store(endpoint_url)
    error_report_id = str(uuid.uuid4())
    try:
        await store.check_reachable()
        first = store._client
        await store.put_bytes(error_report_id, "manifest.json", b"{}")
        await store.list_names(error_report_id)
        assert store._client is first
        await store.delete_package(error_report_id)
    finally:
        await store.aclose()
    assert store._client is None


@pytest.mark.asyncio
@pytest.mark.skipif(
    RUN_AGAINST_REAL_OBJECT_STORAGE,
    reason="ONPREMAI_RUN_OBJECT_STORAGE_TESTS=1: the bucket the compose stack created "
    "exists, and this asserts the refusal.",
)
async def test_an_unusable_bucket_fails_the_reachability_check_with_the_reason(
    object_storage,
) -> None:
    """Startup must fail with the endpoint and the object storage error."""
    endpoint_url, _fake = object_storage
    store = S3PackageStore(
        endpoint_url=endpoint_url,
        bucket="a-bucket-nobody-created",
        region="us-east-1",
        access_key=ACCESS_KEY,
        secret_key=SECRET_KEY,
    )
    try:
        with pytest.raises(PackageStoreError) as refusal:
            await store.check_reachable()
    finally:
        await store.aclose()

    reason = str(refusal.value)
    assert endpoint_url in reason
    assert "a-bucket-nobody-created" in reason
    assert "404" in reason
    assert SECRET_KEY not in reason
    assert ACCESS_KEY not in reason


@pytest.mark.asyncio
@pytest.mark.skipif(
    RUN_AGAINST_REAL_OBJECT_STORAGE,
    reason="ONPREMAI_RUN_OBJECT_STORAGE_TESTS=1: the gated run must not break its own store.",
)
@pytest.mark.parametrize(
    "provoke",
    [
        pytest.param(
            lambda store, error_report_id: store.put_bytes(error_report_id, "a.txt", b"x"),
            id="store",
        ),
        pytest.param(
            lambda store, error_report_id: store.list_names(error_report_id), id="list"
        ),
        pytest.param(
            lambda store, error_report_id: store.check_reachable(), id="reachability"
        ),
    ],
)
async def test_every_boundary_surfaces_the_object_storage_code_and_message(
    object_storage, provoke
) -> None:
    """CLAUDE.md: a failure is never reduced to a class name, and never leaks a credential."""
    endpoint_url, fake = object_storage
    fake.storage.refuse_every_request(
        status=507, code="InsufficientStorage", message="The cluster is out of space."
    )
    store = _store(endpoint_url)
    try:
        with pytest.raises(PackageStoreError) as failure:
            await provoke(store, str(uuid.uuid4()))
    finally:
        await store.aclose()

    reason = str(failure.value)
    assert "InsufficientStorage" in reason
    assert "The cluster is out of space." in reason
    assert endpoint_url in reason
    assert BUCKET in reason
    assert SECRET_KEY not in reason
    assert ACCESS_KEY not in reason


@pytest.mark.asyncio
async def test_an_endpoint_that_refuses_the_connection_says_so_completely() -> None:
    """No HTTP answer at all is still a complete reason, not a class name."""
    store = S3PackageStore(
        endpoint_url="http://127.0.0.1:1",
        bucket=BUCKET,
        region="us-east-1",
        access_key=ACCESS_KEY,
        secret_key=SECRET_KEY,
    )
    try:
        with pytest.raises(PackageStoreError) as failure:
            await store.check_reachable()
    finally:
        await store.aclose()

    reason = str(failure.value)
    assert "http://127.0.0.1:1" in reason
    assert "EndpointConnectionError" in reason
    assert "Could not connect to the endpoint URL" in reason
    assert SECRET_KEY not in reason


@pytest.mark.asyncio
@pytest.mark.skipif(
    RUN_AGAINST_REAL_OBJECT_STORAGE,
    reason="ONPREMAI_RUN_OBJECT_STORAGE_TESTS=1: this asserts against the fake's own state.",
)
async def test_a_stream_of_a_package_file_that_is_not_there_names_it(
    object_storage,
) -> None:
    """`open_file` refuses by name, like `read_text`, rather than yielding nothing.

    A caller that iterated an empty stream would put an empty member in an operator's zip
    and call it the package file; the download decides what to leave out by catching this
    (`_add_package_file_to_zip`, Task 4), so the failure has to arrive as an exception.
    """
    endpoint_url, fake = object_storage
    store = _store(endpoint_url)
    error_report_id = str(uuid.uuid4())
    try:
        with pytest.raises(PackageFileNotFound) as absent:
            async for _chunk in store.open_file(error_report_id, "log_tail.txt"):
                pass
    finally:
        await store.aclose()

    assert f"error-reports/{error_report_id}/log_tail.txt" in str(absent.value)
    assert fake.storage.package_files == {}


@pytest.mark.asyncio
@pytest.mark.skipif(
    RUN_AGAINST_REAL_OBJECT_STORAGE,
    reason="ONPREMAI_RUN_OBJECT_STORAGE_TESTS=1: the gated run must not break its own store.",
)
async def test_a_refused_delete_request_names_the_delete_operation(object_storage) -> None:
    """The delete boundary, reached: the listing before it has to succeed first.

    Refusing every request made this assertion about `delete_package` pass on the listing
    it does first, so the delete call itself was never exercised.
    """
    endpoint_url, fake = object_storage
    store = _store(endpoint_url)
    error_report_id = str(uuid.uuid4())
    try:
        await store.put_bytes(error_report_id, "manifest.json", b"{}")
        fake.storage.refuse_the_delete_request(
            status=507, code="InsufficientStorage", message="The cluster is out of space."
        )
        with pytest.raises(PackageStoreError) as failure:
            await store.delete_package(error_report_id)
    finally:
        await store.aclose()

    reason = str(failure.value)
    assert "delete the package files of" in reason
    assert f"error-reports/{error_report_id}/" in reason
    assert "InsufficientStorage" in reason
    assert "The cluster is out of space." in reason
    assert endpoint_url in reason
    assert BUCKET in reason
    assert SECRET_KEY not in reason
    assert ACCESS_KEY not in reason


@pytest.mark.asyncio
@pytest.mark.skipif(
    RUN_AGAINST_REAL_OBJECT_STORAGE,
    reason="ONPREMAI_RUN_OBJECT_STORAGE_TESTS=1: the gated run must not break its own store.",
)
async def test_a_package_file_that_could_not_be_deleted_is_named_with_its_reason(
    object_storage,
) -> None:
    """`DeleteObjects` answers 200 and puts per-key refusals in the same document.

    Reading only the HTTP status would report a package as evicted while its bytes are
    still occupying the bucket, and the eviction sweep would subtract bytes it never
    freed. The reason names the key, its code and its message; the bytes actually freed
    are stated in the same sentence, because the call raises and cannot also return them.
    """
    endpoint_url, fake = object_storage
    store = _store(endpoint_url)
    error_report_id = str(uuid.uuid4())
    try:
        await store.put_bytes(error_report_id, "manifest.json", b"{}")
        await store.put_bytes(error_report_id, "stack_trace.txt", b"boom")
        await store.put_bytes(error_report_id, "log_tail.txt", b"tail!")
        fake.storage.fail_the_deletion_of(
            f"error-reports/{error_report_id}/stack_trace.txt",
            code="AccessDenied",
            message="This key pair may not delete that package file.",
        )
        with pytest.raises(PackageStoreError) as failure:
            await store.delete_package(error_report_id)
    finally:
        await store.aclose()

    reason = str(failure.value)
    assert f"error-reports/{error_report_id}/stack_trace.txt" in reason
    assert "AccessDenied" in reason
    assert "This key pair may not delete that package file." in reason
    # Seven bytes: the manifest and the log tail. The four bytes still in the bucket are
    # not counted as freed.
    assert "7 bytes" in reason
    assert SECRET_KEY not in reason
    assert ACCESS_KEY not in reason
    # The other two are gone; only the refused one is left.
    assert set(fake.storage.package_files) == {f"error-reports/{error_report_id}/stack_trace.txt"}


@pytest.mark.asyncio
@pytest.mark.skipif(
    RUN_AGAINST_REAL_OBJECT_STORAGE,
    reason="ONPREMAI_RUN_OBJECT_STORAGE_TESTS=1: the gated run must not break its own store.",
)
async def test_a_part_that_cannot_be_stored_abandons_the_upload_with_the_reason(
    object_storage, tmp_path: Path
) -> None:
    """A failed multipart store says why and leaves no parts behind to be charged for."""
    endpoint_url, fake = object_storage
    store = _store(endpoint_url)
    error_report_id = str(uuid.uuid4())
    source = tmp_path / "metrics_history.prom"
    source.write_bytes(b"m" * (MULTIPART_THRESHOLD_BYTES + (1 << 20)))
    fake.storage.refuse_the_upload_of_part(
        2, status=507, code="InsufficientStorage", message="The cluster is out of space."
    )
    try:
        with pytest.raises(PackageStoreError) as failure:
            await store.put_file(error_report_id, "metrics_history.prom", source)
    finally:
        await store.aclose()

    reason = str(failure.value)
    assert "InsufficientStorage" in reason
    assert "The cluster is out of space." in reason
    assert f"error-reports/{error_report_id}/metrics_history.prom" in reason
    assert SECRET_KEY not in reason
    # The upload was abandoned: no orphaned parts, and no half a package file.
    assert fake.storage.multipart == {}
    assert fake.storage.package_files == {}


@pytest.mark.asyncio
@pytest.mark.skipif(
    RUN_AGAINST_REAL_OBJECT_STORAGE,
    reason="ONPREMAI_RUN_OBJECT_STORAGE_TESTS=1: the gated run must not break its own store.",
)
async def test_an_abandonment_that_also_fails_is_logged_without_hiding_the_first_reason(
    object_storage, tmp_path: Path, caplog
) -> None:
    """Cleanup that fails is logged in full and never replaces the failure that caused it.

    The parts stay in the bucket, which costs the operator money until the store's own
    expiry rules remove them -- so the log has to carry the complete reason too.
    """
    endpoint_url, fake = object_storage
    store = _store(endpoint_url)
    error_report_id = str(uuid.uuid4())
    source = tmp_path / "metrics_history.prom"
    source.write_bytes(b"m" * (MULTIPART_THRESHOLD_BYTES + (1 << 20)))
    fake.storage.refuse_the_upload_of_part(
        2, status=507, code="InsufficientStorage", message="The cluster is out of space."
    )
    fake.storage.refuse_the_abandonment_of_parts(
        status=403, code="AccessDenied", message="This key pair may not abandon an upload."
    )
    try:
        with caplog.at_level("ERROR"):
            with pytest.raises(PackageStoreError) as failure:
                await store.put_file(error_report_id, "metrics_history.prom", source)
    finally:
        await store.aclose()

    # The raised reason is the one that stopped the store, not the one from the cleanup.
    reason = str(failure.value)
    assert "InsufficientStorage" in reason
    assert "The cluster is out of space." in reason
    assert "AccessDenied" not in reason
    # The cleanup failure is not swallowed: it is logged with its own complete reason.
    assert "AccessDenied" in caplog.text
    assert "This key pair may not abandon an upload." in caplog.text
    assert f"error-reports/{error_report_id}/metrics_history.prom" in caplog.text
    # And it says what it says because the parts really are still there.
    assert fake.storage.multipart != {}


@pytest.mark.asyncio
@pytest.mark.skipif(
    RUN_AGAINST_REAL_OBJECT_STORAGE,
    reason="ONPREMAI_RUN_OBJECT_STORAGE_TESTS=1: the gated run must not break its own store.",
)
async def test_a_download_that_dies_mid_stream_fails_with_the_complete_reason(
    object_storage,
) -> None:
    """A store that stops sending mid-body is a `PackageStoreError`, not a transport error.

    The transport under `aiobotocore` is aiohttp, and its payload errors are neither
    `ClientError` nor `BotoCoreError`; without this test one escaped `open_file` raw and
    reached the caller as `aiohttp.ClientPayloadError`.
    """
    endpoint_url, fake = object_storage
    store = _store(endpoint_url)
    error_report_id = str(uuid.uuid4())
    payload = b"p" * (2 << 20)
    try:
        await store.put_bytes(error_report_id, "log_tail.txt", payload)
        fake.storage.cut_the_download_short(f"error-reports/{error_report_id}/log_tail.txt")
        streamed = bytearray()
        with pytest.raises(PackageStoreError) as failure:
            async for chunk in store.open_file(error_report_id, "log_tail.txt"):
                streamed.extend(chunk)
    finally:
        await store.aclose()

    reason = str(failure.value)
    assert f"error-reports/{error_report_id}/log_tail.txt" in reason
    assert "ClientPayloadError" in reason
    assert "Response payload is not completed" in reason
    assert endpoint_url in reason
    assert SECRET_KEY not in reason
    assert len(streamed) < len(payload)


@pytest.mark.asyncio
async def test_the_stored_count_is_what_was_uploaded_not_what_stat_reported(
    object_storage, tmp_path: Path, monkeypatch
) -> None:
    """`put_file` returns the bytes it stored, not the size `stat` predicted.

    The row's `package_size_bytes` and the eviction cap are built from this number, so a
    file that shrank between the `stat` that chose the branch and the reads that stored it
    must not be recorded as bigger than what the store holds.
    """
    endpoint_url, fake = object_storage
    store = _store(endpoint_url)
    error_report_id = str(uuid.uuid4())
    payload = b"m" * (MULTIPART_THRESHOLD_BYTES + (1 << 20))
    source = tmp_path / "metrics_history.prom"
    source.write_bytes(payload)

    class _OverstatedSize:
        def __init__(self, byte_size: int) -> None:
            self.st_size = byte_size

    real_stat = Path.stat

    def overstating_stat(self, *args, **kwargs):
        measured = real_stat(self, *args, **kwargs)
        if self.name == "metrics_history.prom":
            return _OverstatedSize(measured.st_size + 4096)
        return measured

    monkeypatch.setattr(Path, "stat", overstating_stat)

    try:
        stored = await store.put_file(error_report_id, "metrics_history.prom", source)
        held = await store.list_names_with_sizes(error_report_id)
    finally:
        await store.aclose()

    assert stored == len(payload)
    assert held["metrics_history.prom"] == len(payload)


@pytest.mark.asyncio
async def test_a_closed_store_says_so_instead_of_opening_a_second_client(
    object_storage,
) -> None:
    """`aclose()` is final: a later call must not quietly build a second client."""
    endpoint_url, _fake = object_storage
    store = _store(endpoint_url)
    await store.check_reachable()
    await store.aclose()

    with pytest.raises(PackageStoreError) as refused:
        await store.put_bytes(str(uuid.uuid4()), "manifest.json", b"{}")

    reason = str(refused.value)
    assert "closed" in reason
    assert store.endpoint_url in reason
    assert SECRET_KEY not in reason
    assert store._client is None
