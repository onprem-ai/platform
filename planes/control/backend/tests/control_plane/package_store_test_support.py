"""The contract every package store satisfies, asserted once and run against each.

`MemoryPackageStore` and `S3PackageStore` are the only two implementations there will
ever be, and the whole point of the interface is that the collector,
the download and the eviction sweep cannot tell them apart. So the behaviour is written
once, here, and both test modules run it: a difference between the two shows up as a
failing assertion rather than as a bug in production.
"""

from pathlib import Path

from control_plane.package_store import PackageFileNotFound, PackageStore


async def check_package_store_contract(store: PackageStore, *, error_report_id: str) -> None:
    """Every method of `PackageStore`, on one package, in the order a collection uses them."""
    assert await store.list_names(error_report_id) == []

    manifest = b'{"errorReportId": "' + error_report_id.encode("utf-8") + b'"}'
    assert await store.put_bytes(error_report_id, "manifest.json", manifest) == len(manifest)

    assert await store.list_names(error_report_id) == ["manifest.json"]

    streamed = bytearray()
    async for chunk in store.open_file(error_report_id, "manifest.json"):
        streamed.extend(chunk)
    assert bytes(streamed) == manifest

    # The limit is a limit, not a hint: a stack trace of four megabytes must not be read
    # into a 500 response whole.
    assert await store.read_text(error_report_id, "manifest.json", limit=6) == '{"error'[:6]

    freed = await store.delete_package(error_report_id)
    assert freed == len(manifest)
    assert await store.list_names(error_report_id) == []


async def check_a_package_file_that_is_not_there(
    store: PackageStore, *, error_report_id: str
) -> None:
    """A name nothing was stored under is `PackageFileNotFound`, not an empty answer.

    An operator whose stack trace is missing is told that it is missing; a store that
    answered with zero bytes would show them an empty box (CLAUDE.md error transparency).
    """
    try:
        await store.read_text(error_report_id, "stack_trace.txt", limit=100)
    except PackageFileNotFound as absent:
        assert "stack_trace.txt" in str(absent)
        return
    raise AssertionError("A package file that was never stored must not read as empty.")


async def check_a_file_larger_than_one_part(
    store: PackageStore, *, error_report_id: str, source_directory: Path
) -> None:
    """A package file above the multipart threshold arrives whole and in order.

    Nine mebibytes: over the 8 MiB threshold, so `S3PackageStore` stores it in two parts,
    and the second part is what a reversed or dropped part would break.
    """
    from control_plane.package_store.s3 import MULTIPART_THRESHOLD_BYTES

    payload = bytes(range(256)) * ((MULTIPART_THRESHOLD_BYTES + (1 << 20)) // 256)
    source = source_directory / "metrics_history.prom"
    source.write_bytes(payload)

    assert await store.put_file(error_report_id, "metrics_history.prom", source) == len(payload)

    streamed = bytearray()
    async for chunk in store.open_file(error_report_id, "metrics_history.prom"):
        streamed.extend(chunk)
    assert bytes(streamed) == payload
    assert await store.delete_package(error_report_id) == len(payload)
