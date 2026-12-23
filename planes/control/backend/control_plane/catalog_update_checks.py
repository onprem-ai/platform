"""Checking model catalogs for updates: what each catalog's repository offers now,
recorded on the catalog without importing it, one catalog or all of them, on demand or
on a schedule; and waiting for an import to finish. Every check reads the catalog's
own repository on the catalog git server, never the network.
"""


import asyncio
import logging
from datetime import UTC, datetime, timedelta

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.log_expectations import log_expected_exception
from control_plane.config import settings
from control_plane.database import session_factory
from control_plane.atomicity import (
    try_advisory_transaction_lock,
)
from control_plane.document_object_store import (
    DocumentObjectStore,
    DocumentObjectStoreError,
)
from control_plane.models import (
    ModelCatalogRow,
)
from control_plane.redaction import redact_text

from control_plane.catalog_import import (
    ModelCatalogError,
    _announce_model_catalog_inventory,
    model_catalog_import_in_progress,
    offered_model_catalog_revision_id,
)

logger = logging.getLogger("uvicorn.error")


#: How long fetch-updates waits for the import before it answers that the import is
#: still running: below the edge proxy's 300-second read timeout for /api/, so the
#: caller always reads the control plane's own answer.
FETCH_UPDATES_WAIT_SECONDS = 240.0
#: What a caller does about an import that outlasts that wait, in every answer that says so.
WAIT_FOR_IMPORT_STEP = (
    "Wait for it with POST /api/v1/model-catalog/catalogs/wait-for-change, until progress "
    "is finished or failed; detail then says why it failed. Do not send the change again."
)


#: How often the wait reads the catalog's row.
_IMPORT_WAIT_POLL_SECONDS = 0.5


async def wait_for_model_catalog_import(model_catalog_id: str, timeout_seconds: float) -> bool:
    """Wait until no import of this catalog runs, on any control-plane backend instance;
    whether it finished within ``timeout_seconds``.

    The catalog's row is the authoritative record of a running import (its claim), and
    the import may run on another instance, so the wait reads the row. An event the
    import sets would only reach this instance's own imports; Redis carries no
    authoritative state.
    """
    loop = asyncio.get_running_loop()
    deadline = loop.time() + timeout_seconds
    while True:
        async with session_factory() as database_session:
            registry_row = await database_session.get(ModelCatalogRow, model_catalog_id)
            if registry_row is None or not model_catalog_import_in_progress(
                registry_row, datetime.now(UTC)
            ):
                return True
        if loop.time() >= deadline:
            return False
        await asyncio.sleep(_IMPORT_WAIT_POLL_SECONDS)


async def check_model_catalog_for_updates(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    registry_row: ModelCatalogRow,
) -> None:
    """Ask one catalog's source for its newest revision and record the answer.

    Imports nothing: the answer is what the catalog's card offers as an update, and
    fetch-updates applies it. A source that cannot answer records the complete reason
    as the check's outcome, which the card shows; the current revision stays as it is.
    """
    checked_at = datetime.now(UTC)
    try:
        offered = await offered_model_catalog_revision_id(registry_row)
    except (ModelCatalogError, DocumentObjectStoreError) as exc:
        registry_row.available_checked_at = checked_at
        registry_row.last_check_status = "failed"
        registry_row.last_check_reason = redact_text(
            f"Checking model catalog {registry_row.model_catalog_id!r} for updates "
            f"failed: {exc}"
        )
    else:
        registry_row.available_model_catalog_revision_id = offered
        registry_row.available_checked_at = checked_at
        registry_row.last_check_status = "ok"
        registry_row.last_check_reason = None
    await database_session.commit()


#: The advisory lock one round of update checks holds, so every control-plane backend
#: instance schedules the round and exactly one runs it.
_UPDATE_CHECK_LOCK_KEY = "model-catalog-update-check"


#: check-all-updates asks a catalog's source again only when its last check is older
#: than this: opening the Models page often never asks a git server more than once in
#: two minutes.
CHECK_ALL_UPDATES_MIN_AGE_SECONDS = 120.0


def _checked_since(registry_row: ModelCatalogRow, cutoff: datetime) -> bool:
    """Whether the catalog's last check is at or after ``cutoff``."""
    checked_at = registry_row.available_checked_at
    if checked_at is None:
        return False
    # SQLite hands timestamps back without their zone; every one is written in UTC.
    if checked_at.tzinfo is None:
        checked_at = checked_at.replace(tzinfo=UTC)
    return checked_at >= cutoff


async def check_every_model_catalog_for_updates(
    object_store: DocumentObjectStore, *, min_age_seconds: float | None = None
) -> list[str] | None:
    """One round: every enabled catalog's source asked for its newest revision.

    Runs on the instance that takes the round's lock; any other instance that tries at
    the same moment skips the round (None). Each catalog is checked in its own
    transaction, so one slow or failing source neither blocks nor hides the others.
    With ``min_age_seconds``, a catalog checked more recently than that is not asked
    again. Returns the ids of the catalogs this round asked.
    """
    checked_model_catalog_ids: list[str] = []
    async with session_factory() as lock_session:
        async with lock_session.begin():
            if not await try_advisory_transaction_lock(lock_session, _UPDATE_CHECK_LOCK_KEY):
                return None
            cutoff = (
                None
                if min_age_seconds is None
                else datetime.now(UTC) - timedelta(seconds=min_age_seconds)
            )
            model_catalog_ids = list(
                (
                    await lock_session.scalars(
                        select(ModelCatalogRow.model_catalog_id)
                        .where(ModelCatalogRow.enabled.is_(True))
                        .order_by(ModelCatalogRow.model_catalog_id)
                    )
                ).all()
            )
            for model_catalog_id in model_catalog_ids:
                async with session_factory() as database_session:
                    registry_row = await database_session.get(ModelCatalogRow, model_catalog_id)
                    if registry_row is None or not registry_row.enabled:
                        continue
                    if cutoff is not None and _checked_since(registry_row, cutoff):
                        continue
                    await check_model_catalog_for_updates(
                        database_session, object_store, registry_row
                    )
                    checked_model_catalog_ids.append(model_catalog_id)
    await _announce_model_catalog_inventory()
    return checked_model_catalog_ids


async def run_model_catalog_update_checks(object_store: DocumentObjectStore) -> None:
    """Check every catalog for updates every CATALOG_UPDATE_CHECK_INTERVAL_SECONDS,
    for as long as this control-plane backend instance runs.

    Self-guarding: a round that fails logs its complete reason and the next round runs
    on schedule; each catalog's own failure is already on its row, where its card
    shows it.
    """
    while True:
        await asyncio.sleep(settings.catalog_update_check_interval_seconds)
        try:
            await check_every_model_catalog_for_updates(object_store)
        except Exception as exc:  # noqa: BLE001 -- the round's self-guard; the reason is logged whole
            log_expected_exception(
                "Checking the model catalogs for updates failed (%s): %s; the next "
                "round runs in %s seconds.",
                type(exc).__name__,
                exc,
                settings.catalog_update_check_interval_seconds,
            )
