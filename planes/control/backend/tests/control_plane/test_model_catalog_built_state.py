"""The model catalog's built state: built once per key, read without waiting.

A catalog's list, a profile's record and its stored check result come from one build
per key (``docs/proposals/model-catalog-built-state.md``). These tests import a real
fixture catalog and check what the build reads, what a list answers while it runs, and
what a failed build leaves behind.
"""

import asyncio
from pathlib import Path

import pytest
from sqlalchemy import select

from control_plane.catalog import _indexed_deploy_profiles
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.model_catalog_built_state import (
    ModelCatalogBuildKey,
    build_model_catalog,
    code_version,
    model_catalog_built_states,
)
from control_plane.models import ModelCatalogRow
from control_plane.hardware_catalog import read_hardware_catalog
from tests.control_plane.catalog_test_support import (
    CatalogDirectoryForTests,
    catalog_directory_for_tests,
    import_test_catalog,
    test_profile_compose as profile_compose,
    test_profile_marker as profile_marker,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

CATALOG_ID = "0199e1a2-0000-7000-8000-0000000b0117"
PROFILE_PATH = "rtx6k/converted"


class RecordingObjectStore(MemoryDocumentObjectStore):
    """The in-memory store, recording every object read, and holding reads at a gate
    the test opens."""

    def __init__(self) -> None:
        super().__init__()
        self.read_keys: list[str] = []
        self.gate: asyncio.Event | None = None
        self.refusal: Exception | None = None

    async def read_object(self, key: str) -> bytes:
        self.read_keys.append(key)
        if self.gate is not None:
            await self.gate.wait()
        if self.refusal is not None:
            raise self.refusal
        return await super().read_object(key)


@pytest.fixture
async def imported(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    root = tmp_path / "catalog"
    entry = root / "rtx6k" / "converted"
    (entry / "journal").mkdir(parents=True)
    (entry / "licenses").mkdir()
    (entry / "container-files").mkdir()
    (entry / "ai-deploy.yaml").write_text(profile_marker("converted"), encoding="utf-8")
    (entry / "compose.yaml").write_text(profile_compose(), encoding="utf-8")
    (entry / "README.md").write_text("# Converted\n", encoding="utf-8")
    (entry / "journal" / "2026-04-25_notes.md").write_text("# Notes\n", encoding="utf-8")
    (entry / "licenses" / "source-0-LICENSE.txt").write_text("MIT\n", encoding="utf-8")
    (entry / "container-files" / "settings.json").write_text('{"a": 1}\n', encoding="utf-8")
    monkeypatch.setattr(CatalogDirectoryForTests, "path", root)
    engine, sessions = await create_sqlite_sessions(tmp_path / "catalog.sqlite")
    object_store = RecordingObjectStore()
    await import_test_catalog(sessions, object_store, catalog_directory_for_tests(), CATALOG_ID)
    try:
        yield sessions, object_store
    finally:
        await engine.dispose()


async def _key(sessions) -> tuple[ModelCatalogBuildKey, object]:
    from control_plane.deploy_profile_checks.listing import hardware_catalog_digest

    async with sessions() as database_session:
        row = await database_session.get(ModelCatalogRow, CATALOG_ID)
        assert row is not None and row.current_model_catalog_revision_id is not None
        hardware_catalog = await read_hardware_catalog(database_session)
    key = ModelCatalogBuildKey(
        model_catalog_id=CATALOG_ID,
        model_catalog_revision_id=row.current_model_catalog_revision_id,
        code_version=code_version(),
        hardware_catalog_digest=hardware_catalog_digest(hardware_catalog),
    )
    return key, hardware_catalog


async def _list(sessions, object_store):
    async with sessions() as database_session:
        return await _indexed_deploy_profiles(database_session, None, None, object_store)


async def test_a_build_reads_only_the_files_a_summary_or_a_rule_reads(imported) -> None:
    sessions, object_store = imported
    key, hardware_catalog = await _key(sessions)
    object_store.read_keys.clear()

    built = await build_model_catalog(key, None, object_store, hardware_catalog)

    read = {key_read.rsplit(f"{PROFILE_PATH}/", 1)[-1] for key_read in object_store.read_keys}
    # The revision's checksum list gives each profile's content digest without reading
    # the profile's other files.
    checksum_reads = [key_read for key_read in object_store.read_keys if key_read.endswith("/SHA256SUMS")]
    assert len(checksum_reads) == 1
    assert read == {"ai-deploy.yaml", "compose.yaml", "container-files/settings.json", *checksum_reads}
    profile = built.deploy_profile(PROFILE_PATH)
    assert profile is not None and profile.valid
    assert profile.stored_check_result is not None
    # The rule about every file's name saw the files the build did not read.
    assert "catalog.path-length" in {result.rule_id for result in profile.stored_check_result.passed}


async def test_an_import_answers_once_its_catalog_is_listed_on_this_instance(imported) -> None:
    sessions, object_store = imported

    deploy_profiles, errors, statuses = await _list(sessions, object_store)

    assert [profile["deploy_profile_path"] for profile in deploy_profiles] == [PROFILE_PATH]
    assert errors == []
    assert [status.status for status in statuses] == ["current"]
    assert statuses[0].rows_from_revision_id is not None
    assert statuses[0].failure is None


async def test_a_list_never_waits_for_a_build_and_says_the_rows_are_updating(imported) -> None:
    sessions, object_store = imported
    model_catalog_built_states.clear()
    object_store.gate = asyncio.Event()

    deploy_profiles, _errors, statuses = await _list(sessions, object_store)

    assert deploy_profiles == []
    assert statuses[0].status == "updating"
    assert statuses[0].rows_from_revision_id is None
    assert statuses[0].updating_to_revision_id is not None

    object_store.gate.set()
    async with sessions() as database_session:
        row = await database_session.get(ModelCatalogRow, CATALOG_ID)
        assert row is not None
        built = await model_catalog_built_states.built(database_session, row, object_store)
    assert built is not None
    deploy_profiles, _errors, statuses = await _list(sessions, object_store)
    assert [profile["deploy_profile_path"] for profile in deploy_profiles] == [PROFILE_PATH]
    assert statuses[0].status == "current"


async def test_one_build_runs_for_any_number_of_readers(imported) -> None:
    sessions, object_store = imported
    model_catalog_built_states.clear()
    object_store.gate = asyncio.Event()
    object_store.read_keys.clear()

    async def read_one() -> object:
        async with sessions() as database_session:
            row = await database_session.scalar(select(ModelCatalogRow))
            assert row is not None
            return await model_catalog_built_states.built(database_session, row, object_store)

    readers = [asyncio.create_task(read_one()) for _ in range(3)]
    await _list(sessions, object_store)
    object_store.gate.set()
    results = await asyncio.gather(*readers)

    assert all(result is results[0] for result in results)
    assert sorted(object_store.read_keys) == sorted(set(object_store.read_keys))


async def test_a_failed_build_is_reported_and_the_list_says_so(
    imported, monkeypatch: pytest.MonkeyPatch
) -> None:
    sessions, object_store = imported
    model_catalog_built_states.clear()
    reported: list[str] = []

    async def record_error_report(**kwargs) -> str:
        reported.append(kwargs["error"].message)
        return "err-0000000000000000"

    monkeypatch.setattr("control_plane.error_reports.seed.record_error_report", record_error_report)
    object_store.refusal = OSError("object storage is unreachable")

    async with sessions() as database_session:
        row = await database_session.get(ModelCatalogRow, CATALOG_ID)
        assert row is not None
        built = await model_catalog_built_states.built(database_session, row, object_store)
    deploy_profiles, _errors, statuses = await _list(sessions, object_store)

    assert built is None
    assert deploy_profiles == []
    assert len(reported) == 1 and "object storage is unreachable" in reported[0]
    status = statuses[0]
    assert status.status == "failed"
    assert status.failure is not None
    assert status.failure.error_report_id == "err-0000000000000000"
    assert "object storage is unreachable" in status.failure.message
    assert "Fix:" in status.failure.message


async def test_a_starting_instance_loads_the_stored_state_instead_of_building(imported) -> None:
    sessions, object_store = imported
    model_catalog_built_states.clear()  # as a restart, or another instance, starts
    object_store.read_keys.clear()

    async with sessions() as database_session:
        row = await database_session.get(ModelCatalogRow, CATALOG_ID)
        assert row is not None
        built = await model_catalog_built_states.built(database_session, row, object_store)

    assert built is not None and built.deploy_profile(PROFILE_PATH) is not None
    assert len(object_store.read_keys) == 1
    assert f"model-catalogs/{CATALOG_ID}/built/" in object_store.read_keys[0]


async def test_a_revision_keeps_one_stored_state(imported) -> None:
    from control_plane.document_object_store import model_catalog_built_prefix

    sessions, object_store = imported
    key, _hardware_catalog = await _key(sessions)
    prefix = model_catalog_built_prefix(CATALOG_ID, key.model_catalog_revision_id)
    await object_store.write_object(f"{prefix}{'0' * 16}-{'0' * 16}.json", b"{}")
    model_catalog_built_states.clear()
    monkeypatch_code_version = "f" * 16

    import control_plane.model_catalog_built_state as built_state

    built_state._code_version = monkeypatch_code_version
    try:
        async with sessions() as database_session:
            row = await database_session.get(ModelCatalogRow, CATALOG_ID)
            assert row is not None
            await model_catalog_built_states.built(database_session, row, object_store)
    finally:
        built_state._code_version = None

    assert list(await object_store.list_keys_with_sizes(prefix)) == [
        f"{monkeypatch_code_version}-{key.hardware_catalog_digest}.json"
    ]


async def _registry_row(database_session) -> ModelCatalogRow:
    row = await database_session.get(ModelCatalogRow, CATALOG_ID)
    assert row is not None
    return row


async def _delete_stored_states(object_store) -> None:
    prefix = f"model-catalogs/{CATALOG_ID}/built/"
    for name in list(await object_store.list_keys_with_sizes(prefix)):
        await object_store.delete_prefix(prefix + name)


async def test_a_build_of_an_older_key_that_finishes_last_never_replaces_the_newer_state(
    imported,
) -> None:
    from control_plane.model_catalog_built_state import _Progress

    sessions, object_store = imported
    async with sessions() as database_session:
        newer = await model_catalog_built_states.built(
            database_session, await _registry_row(database_session), object_store
        )
    assert newer is not None
    key, hardware_catalog = await _key(sessions)
    older_key = key.model_copy(update={"code_version": "0" * 16})

    # The older key's build finishes after the newer state is held.
    finished = await model_catalog_built_states._run(
        older_key, None, object_store, hardware_catalog, _Progress()
    )

    assert finished is not None and finished.key == older_key
    held = model_catalog_built_states.held(CATALOG_ID)
    assert held is not None and held.key == key


async def test_a_build_of_a_removed_catalog_is_neither_held_nor_stored(imported) -> None:
    from control_plane.model_catalog_built_state import _Progress

    sessions, object_store = imported
    model_catalog_built_states.clear()
    key, hardware_catalog = await _key(sessions)
    await _delete_stored_states(object_store)
    model_catalog_built_states.forget(CATALOG_ID)

    await model_catalog_built_states._run(key, None, object_store, hardware_catalog, _Progress())

    assert model_catalog_built_states.held(CATALOG_ID) is None
    assert list(await object_store.list_keys_with_sizes(f"model-catalogs/{CATALOG_ID}/built/")) == []


async def test_a_build_failure_whose_report_cannot_be_written_still_stands_with_both_reasons(
    imported, monkeypatch: pytest.MonkeyPatch
) -> None:
    sessions, object_store = imported
    model_catalog_built_states.clear()

    async def record_error_report(**_kwargs) -> str:
        raise ConnectionError("the database is unreachable")

    monkeypatch.setattr("control_plane.error_reports.seed.record_error_report", record_error_report)
    object_store.refusal = OSError("object storage is unreachable")

    async with sessions() as database_session:
        built = await model_catalog_built_states.built(
            database_session, await _registry_row(database_session), object_store
        )
    _deploy_profiles, _errors, statuses = await _list(sessions, object_store)

    assert built is None
    status = statuses[0]
    assert status.status == "failed"
    assert status.failure is not None and status.failure.error_report_id is None
    assert "object storage is unreachable" in status.failure.message
    assert "the database is unreachable" in status.failure.message


async def _hold_an_earlier_revision(sessions, object_store) -> None:
    """Hold the catalog's state as if it were built from an earlier revision, with no
    stored state of the current one."""
    async with sessions() as database_session:
        built = await model_catalog_built_states.built(
            database_session, await _registry_row(database_session), object_store
        )
    assert built is not None
    earlier = built.model_copy(
        update={"key": built.key.model_copy(update={"model_catalog_revision_id": "e" * 40})}
    )
    model_catalog_built_states._held[CATALOG_ID] = earlier
    await _delete_stored_states(object_store)


async def test_a_deploy_never_answers_from_an_earlier_revision_when_the_current_one_failed(
    imported, monkeypatch: pytest.MonkeyPatch
) -> None:
    from control_plane.model_catalog_built_state import ModelCatalogBuildError

    sessions, object_store = imported
    await _hold_an_earlier_revision(sessions, object_store)

    async def record_error_report(**_kwargs) -> str:
        return "err-0000000000000001"

    monkeypatch.setattr("control_plane.error_reports.seed.record_error_report", record_error_report)
    object_store.refusal = OSError("object storage is unreachable")

    async with sessions() as database_session:
        # A read may answer from the earlier state: the list's status says the build failed.
        listed = await model_catalog_built_states.deploy_profile(
            database_session, CATALOG_ID, PROFILE_PATH, object_store
        )
        assert listed is not None
        with pytest.raises(ModelCatalogBuildError, match="err-0000000000000001"):
            await model_catalog_built_states.deploy_profile(
                database_session,
                CATALOG_ID,
                PROFILE_PATH,
                object_store,
                require_current_revision=True,
            )


async def test_a_periodic_reader_answers_from_the_held_state_without_waiting_for_a_build(
    imported,
) -> None:
    sessions, object_store = imported
    await _hold_an_earlier_revision(sessions, object_store)
    object_store.gate = asyncio.Event()  # the current revision's build cannot finish

    async with sessions() as database_session:
        profiles = await model_catalog_built_states.deploy_profiles_of(
            database_session, {CATALOG_ID}, object_store, skip_failed=True, wait_for_current=False
        )
    object_store.gate.set()

    assert (CATALOG_ID, PROFILE_PATH) in profiles
