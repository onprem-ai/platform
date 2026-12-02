"""Copying the stored files from Garage, at every start of the release.

Two in-process S3 stores stand for Garage and the release's object storage: the copy
runs through the same S3 client the control plane uses, request for request.
"""

from collections.abc import AsyncIterator
from datetime import UTC, datetime

import pytest

from control_plane.document_object_store import MULTIPART_THRESHOLD_BYTES, S3DocumentObjectStore
from control_plane.object_storage_copy import (
    CLOCK_MARGIN,
    COPY_MARKER_KEY,
    ObjectCopyResult,
    copy_from_garage,
)

from tests.control_plane.fake_object_storage import RunningFakeObjectStorage

BUCKET = "___probe___-bucket"
FIRST_RUN = datetime(2026, 11, 6, 12, 0, tzinfo=UTC)
#: A last-modified time after the first run, for a file written after it.
AFTER_FIRST_RUN = "2026-11-06T13:00:00.000Z"


def _store(running: RunningFakeObjectStorage) -> S3DocumentObjectStore:
    return S3DocumentObjectStore(
        endpoint_url=running.endpoint_url,
        bucket=BUCKET,
        region="us-east-1",
        access_key="___probe___access",
        secret_key="___probe___secret",
    )


@pytest.fixture
async def stores() -> AsyncIterator[tuple]:
    async with (
        RunningFakeObjectStorage(bucket=BUCKET) as garage_server,
        RunningFakeObjectStorage(bucket=BUCKET) as destination_server,
    ):
        garage = _store(garage_server)
        destination = _store(destination_server)
        try:
            yield garage_server, destination_server, garage, destination
        finally:
            await garage.aclose()
            await destination.aclose()


async def _copy(garage, destination, *, at: datetime = FIRST_RUN) -> tuple[ObjectCopyResult, list[str]]:
    said: list[str] = []
    result = await copy_from_garage(garage, destination, say=said.append, now=lambda: at)
    return result, said


async def test_the_first_start_copies_every_object_byte_for_byte_and_records_it(stores) -> None:
    garage_server, destination_server, garage, destination = stores
    large = bytes(range(256)) * ((MULTIPART_THRESHOLD_BYTES // 256) + 10)
    garage_server.storage.package_files.update(
        {
            "error-reports/a/package.tar.gz": b"___probe___ report",
            "model-catalogs/onprem-ai/revisions/tree-1/profile/ai-deploy.yaml": b"name: x\n",
            "deployment-plans/large.bin": large,
        }
    )

    result, _ = await _copy(garage, destination)

    assert result.differing_keys == []
    assert result.copied_keys == 3
    copied = {
        key: value
        for key, value in destination_server.storage.package_files.items()
        if key != COPY_MARKER_KEY
    }
    assert copied == garage_server.storage.package_files
    assert COPY_MARKER_KEY in destination_server.storage.package_files


async def test_a_later_start_copies_nothing_and_a_deleted_file_stays_deleted(stores) -> None:
    """After the copy the control plane deletes files in the new store (an evicted error
    report); a later start must not bring them back from Garage."""
    garage_server, destination_server, garage, destination = stores
    garage_server.storage.package_files["error-reports/evicted/package.tar.gz"] = b"___probe___ old"
    await _copy(garage, destination)
    del destination_server.storage.package_files["error-reports/evicted/package.tar.gz"]

    result, said = await _copy(garage, destination, at=datetime(2026, 11, 7, tzinfo=UTC))

    assert result.copied_keys == 0
    assert result.skipped_keys == 1
    assert "error-reports/evicted/package.tar.gz" not in destination_server.storage.package_files
    assert any("copied before" in line for line in said)


async def test_a_file_the_earlier_release_wrote_after_going_back_is_copied(stores) -> None:
    """An update that went back to the earlier release: it wrote new files into Garage;
    the next start of the new release copies exactly those."""
    garage_server, destination_server, garage, destination = stores
    garage_server.storage.package_files["error-reports/before/package.tar.gz"] = b"___probe___ a"
    await _copy(garage, destination)
    garage_server.storage.package_files["error-reports/after/package.tar.gz"] = b"___probe___ b"
    garage_server.storage.last_modified["error-reports/after/package.tar.gz"] = AFTER_FIRST_RUN

    result, _ = await _copy(garage, destination, at=datetime(2026, 11, 7, tzinfo=UTC))

    assert result.copied_keys == 1
    assert destination_server.storage.package_files["error-reports/after/package.tar.gz"] == b"___probe___ b"


async def test_the_marker_starts_before_the_run_so_a_file_written_during_it_is_not_missed(
    stores,
) -> None:
    _, destination_server, garage, destination = stores
    await _copy(garage, destination)

    marker = destination_server.storage.package_files[COPY_MARKER_KEY].decode()

    assert (FIRST_RUN - CLOCK_MARGIN).isoformat() in marker


async def test_an_interrupted_copy_writes_no_marker_and_the_next_start_copies_again(
    stores,
) -> None:
    garage_server, destination_server, garage, destination = stores
    garage_server.storage.package_files["k"] = b"___probe___ k"
    destination_server.storage.refuse_every_request(
        status=507, code="XMinioStorageFull", message="___probe___ the disk is full"
    )

    with pytest.raises(Exception) as raised:
        await _copy(garage, destination)

    assert "___probe___ the disk is full" in str(raised.value)
    assert "___probe___secret" not in str(raised.value)
    destination_server.storage.refuse_with = None
    result, _ = await _copy(garage, destination)
    assert result.copied_keys == 1
    assert COPY_MARKER_KEY in destination_server.storage.package_files


async def test_a_garage_that_was_never_set_up_has_nothing_to_copy(stores) -> None:
    """A machine installed with RustFS starts a Garage with no key: its answer is
    'No such key', and the run ends without writing anything."""
    garage_server, destination_server, garage, destination = stores
    garage_server.storage.refuse_every_request(
        status=403, code="AccessDenied", message="Forbidden: No such key: ___probe___access"
    )

    result, said = await _copy(garage, destination)

    assert result.source_in_use is False
    assert destination_server.storage.package_files == {}
    assert any("never set up" in line for line in said)


async def test_nothing_is_deleted_from_garage(stores) -> None:
    garage_server, _, garage, destination = stores
    garage_server.storage.package_files["k"] = b"___probe___ k"

    await _copy(garage, destination)

    assert garage_server.storage.package_files == {"k": b"___probe___ k"}
