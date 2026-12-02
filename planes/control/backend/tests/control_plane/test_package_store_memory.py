"""`MemoryPackageStore`: the store unit tests use, and nothing else.

It exists so every flow -- collection, download, eviction -- can be tested without an
object storage server, and so the one production implementation has something to be
compared against. It is never built by `build_package_store`.
"""

from pathlib import Path

import pytest

from control_plane.package_store import (
    ERROR_REPORTS_OBJECT_STORAGE_PREFIX,
    MemoryPackageStore,
    PackageFileNotFound,
    PackageStoreError,
    package_file_key,
    package_prefix,
)

from tests.control_plane.package_store_test_support import (
    check_a_file_larger_than_one_part,
    check_a_package_file_that_is_not_there,
    check_package_store_contract,
)

ERROR_REPORT_ID = "01930f2a-6c1a-7c3f-9b0e-2b8f3d1a4c55"


@pytest.mark.asyncio
async def test_the_memory_store_satisfies_the_package_store_contract() -> None:
    store = MemoryPackageStore()

    await check_package_store_contract(store, error_report_id=ERROR_REPORT_ID)


@pytest.mark.asyncio
async def test_a_package_file_that_was_never_stored_is_not_found() -> None:
    store = MemoryPackageStore()

    await check_a_package_file_that_is_not_there(store, error_report_id=ERROR_REPORT_ID)


@pytest.mark.asyncio
async def test_a_file_larger_than_one_part_round_trips(tmp_path: Path) -> None:
    store = MemoryPackageStore()

    await check_a_file_larger_than_one_part(
        store, error_report_id=ERROR_REPORT_ID, source_directory=tmp_path
    )


def test_error_report_package_keys_have_their_own_object_storage_prefix() -> None:
    assert ERROR_REPORTS_OBJECT_STORAGE_PREFIX == "error-reports"
    assert package_prefix(ERROR_REPORT_ID) == f"error-reports/{ERROR_REPORT_ID}/"
    assert package_file_key(ERROR_REPORT_ID, "manifest.json") == (
        f"error-reports/{ERROR_REPORT_ID}/manifest.json"
    )


@pytest.mark.asyncio
async def test_one_package_never_sees_another_packages_files() -> None:
    """Two reports under the error-reports prefix may hold the same file name."""
    store = MemoryPackageStore()
    await store.put_bytes("11111111-1111-7111-8111-111111111111", "manifest.json", b"one")
    await store.put_bytes("22222222-2222-7222-8222-222222222222", "manifest.json", b"two")

    assert await store.read_text("11111111-1111-7111-8111-111111111111", "manifest.json", limit=10) == "one"
    assert await store.list_names("22222222-2222-7222-8222-222222222222") == ["manifest.json"]
    assert await store.delete_package("11111111-1111-7111-8111-111111111111") == 3
    assert await store.list_names("22222222-2222-7222-8222-222222222222") == ["manifest.json"]


@pytest.mark.asyncio
async def test_deleting_a_package_that_is_not_there_frees_nothing_and_does_not_fail() -> None:
    """Eviction runs against a row, not against a listing; a package already gone is the
    normal case after a failed collection, not an error."""
    store = MemoryPackageStore()

    assert await store.delete_package("33333333-3333-7333-8333-333333333333") == 0


@pytest.mark.asyncio
async def test_the_memory_store_is_always_reachable() -> None:
    await MemoryPackageStore().check_reachable()


@pytest.mark.asyncio
async def test_a_file_the_store_does_not_hold_cannot_be_streamed() -> None:
    store = MemoryPackageStore()

    with pytest.raises(PackageFileNotFound) as absent:
        async for _chunk in store.open_file(ERROR_REPORT_ID, "timeline.json"):
            pass

    assert "timeline.json" in str(absent.value)
    assert ERROR_REPORT_ID in str(absent.value)


class TestKeyConstructionRefusesHostileComponents:
    """The one construction point every store and presigned URL shares: the
    id must be the UUID every error report id is, and the name a plain
    package-relative path. Ids and names arrive from outside this process;
    a crafted one is refused here, not trusted at each caller."""

    def test_a_crafted_error_report_id_is_refused(self) -> None:
        for crafted in ("../../other-report", "a/b", "not-a-uuid", ""):
            with pytest.raises(PackageStoreError, match="error report id"):
                package_file_key(crafted, "manifest.json")

    def test_a_crafted_package_file_name_is_refused(self) -> None:
        report_id = "11111111-1111-7111-8111-111111111111"
        for crafted in ("../escape", "/absolute/path", "a\\b", "", ".."):
            with pytest.raises(PackageStoreError, match="package"):
                package_file_key(report_id, crafted)

    def test_a_plain_nested_package_path_is_the_one_shape_allowed(self) -> None:
        report_id = "11111111-1111-7111-8111-111111111111"
        assert (
            package_file_key(report_id, "logs/node-1/console.log")
            == f"error-reports/{report_id}/logs/node-1/console.log"
        )
