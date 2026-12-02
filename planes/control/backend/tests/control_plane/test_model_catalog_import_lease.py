"""One import of a catalog at a time, whichever control-plane backend instance runs it.

The import in progress is a claim on the catalog's row (``import_started_at`` and
``import_lease_expires_at``), taken with one conditional UPDATE: every instance sees it,
exactly one of any number of claimants wins, and a claim whose instance died is taken
over when it expires. These tests pin the claim's rules on the row itself.
"""

import asyncio
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest

from control_plane import catalog_import
from control_plane import catalog_sources
from control_plane.catalog_import import (
    claim_model_catalog_import,
    model_catalog_import_in_progress,
)
from control_plane.models import ModelCatalogRow
from tests.control_plane.catalog_test_support import patch_catalog_modules
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

pytestmark = pytest.mark.asyncio


@pytest.fixture
async def sessions(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    engine, session_maker = await create_sqlite_sessions(tmp_path / "lease.sqlite")
    async with session_maker() as database_session:
        database_session.add(
            ModelCatalogRow(
                model_catalog_id="acme",
                source_location="https://192.0.2.10/___probe___/catalog.git",
                git_ref="main",
                retained_revisions=3,
                enabled=True,
                created_at=datetime.now(UTC),
            )
        )
        await database_session.commit()
    patch_catalog_modules(monkeypatch, "session_factory", session_maker)
    try:
        yield session_maker
    finally:
        await engine.dispose()


async def row(sessions) -> ModelCatalogRow:
    async with sessions() as database_session:
        return await database_session.get(ModelCatalogRow, "acme")


async def test_of_many_claims_at_once_exactly_one_wins(sessions) -> None:
    results = await asyncio.gather(*(claim_model_catalog_import("acme") for _ in range(5)))
    assert sorted(results) == [False, False, False, False, True]
    claimed = await row(sessions)
    assert model_catalog_import_in_progress(claimed, datetime.now(UTC))
    assert claimed.last_fetch_started_at is not None


async def test_an_expired_claim_is_taken_over(sessions) -> None:
    assert await claim_model_catalog_import("acme")
    async with sessions() as database_session:
        stalled = await database_session.get(ModelCatalogRow, "acme")
        stalled.import_lease_expires_at = datetime.now(UTC) - timedelta(seconds=1)
        await database_session.commit()
    assert not model_catalog_import_in_progress(await row(sessions), datetime.now(UTC))
    assert await claim_model_catalog_import("acme")


async def test_a_release_frees_only_its_own_claim(sessions) -> None:
    # This instance's claim, from a minute ago, stalled: its lease ran out.
    stalled_start = datetime.now(UTC) - timedelta(minutes=1)
    async with sessions() as database_session:
        stalled = await database_session.get(ModelCatalogRow, "acme")
        stalled.import_started_at = stalled_start
        stalled.import_lease_expires_at = stalled_start + timedelta(seconds=1)
        await database_session.commit()
    first = await row(sessions)
    # Another instance takes the claim over.
    assert await claim_model_catalog_import("acme")
    second = await row(sessions)
    assert second.import_started_at != first.import_started_at

    # The stalled instance finishing late does not end the claim that replaced it.
    await catalog_import._release_model_catalog_import("acme", first.import_started_at)
    assert model_catalog_import_in_progress(await row(sessions), datetime.now(UTC))
    await catalog_import._release_model_catalog_import("acme", second.import_started_at)
    released = await row(sessions)
    assert released.import_started_at is None
    assert released.import_lease_expires_at is None


async def test_the_view_shows_an_import_running_on_any_instance(sessions) -> None:
    assert await claim_model_catalog_import("acme")
    view = catalog_sources._view_of(await row(sessions), 0, 0)
    assert view["import_started_at"] is not None
    async with sessions() as database_session:
        stalled = await database_session.get(ModelCatalogRow, "acme")
        stalled.import_lease_expires_at = datetime.now(UTC) - timedelta(seconds=1)
        await database_session.commit()
    # An expired claim is no import: nobody is running it.
    assert catalog_sources._view_of(await row(sessions), 0, 0)["import_started_at"] is None
