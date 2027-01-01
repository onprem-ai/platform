"""Prune: what no replica uses and nobody used in the last 7 days goes, least recently
used first, until the target; the automatic cleanup prunes a full node down to 80%."""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path
from unittest.mock import AsyncMock

import httpx
import pytest
from fastapi import HTTPException
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, async_sessionmaker

from control_plane.audit import AuditTrigger, SystemActor
from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.disk_usage_prune import AutomaticDiskCleanup, prune_machine
from control_plane.models import (
    ControlPlaneAuditLogRow,
    ControlPlaneSettingsRow,
    DesiredInferenceNodeCachedFileSetProfileRequestRow,
    DesiredInferenceNodeCachedFileSetRow,
    DesiredInferenceNodeModelImageRow,
    InferenceNodeRow,
    ObservedInferenceNodeCachedFileSetRow,
    ObservedInferenceNodeDiskUseRow,
    ObservedInferenceNodeModelImageRow,
)
from control_plane.permissions import Role
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from control_plane.settings_api import _SETTINGS_KEY
from tests.control_plane.accounts import account
from tests.control_plane.model_weight_test_support import (
    add_connected_inference_node,
    add_desired_inference_service,
    desired_model_image_row,
    desired_model_weight_row,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

GIB = 1024**3
NOW = datetime(2027, 1, 1, 12, tzinfo=UTC)
DEVICE = "/dev/nvme0n1p3"
TRIGGER = AuditTrigger(kind="internal", context={"function": "___probe___ test"})


@pytest.fixture
async def sessions(tmp_path: Path) -> AsyncIterator[async_sessionmaker[AsyncSession]]:
    engine, sessions = await create_sqlite_sessions(tmp_path / "prune.sqlite")
    yield sessions
    await engine.dispose()


async def _node(
    sessions: async_sessionmaker[AsyncSession], *, used_gib: int = 900, total_gib: int = 1000
) -> uuid.UUID:
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        node = await session.get(InferenceNodeRow, inference_node_id)
        assert node is not None
        node.storage_inventory = [
            {
                "kind": "STORAGE_KIND_MODEL_WEIGHTS",
                "storage_id": "model-weights",
                "capacity_bytes": total_gib * GIB,
                "used_bytes": used_gib * GIB,
                "available_bytes": (total_gib - used_gib) * GIB,
                "writable": True,
                "error": None,
                "device": DEVICE,
            }
        ]
        await session.commit()
    return inference_node_id


async def _fileset(
    sessions: async_sessionmaker[AsyncSession],
    inference_node_id: uuid.UUID,
    repository: str,
    *,
    size_gib: int,
    last_used_days_ago: int | None,
    requested_days_ago: int = 60,
) -> str:
    async with sessions() as session:
        desired = desired_model_weight_row(inference_node_id, repository)
        desired.requested_at = NOW - timedelta(days=requested_days_ago)
        session.add(desired)
        session.add(
            ObservedInferenceNodeCachedFileSetRow(
                inference_node_id=inference_node_id,
                provider=desired.provider,
                directory_name=desired.cache_key,
                cache_key=desired.cache_key,
                content_kind="model-weights",
                size_bytes=size_gib * GIB,
                phase="RESOURCE_PHASE_READY",
                observed_at=NOW,
                error=None,
                last_used_at=None if last_used_days_ago is None else NOW - timedelta(days=last_used_days_ago),
            )
        )
        await session.commit()
        return f"{desired.provider}/{desired.cache_key}"


async def _image(
    sessions: async_sessionmaker[AsyncSession],
    inference_node_id: uuid.UUID,
    reference: str,
    *,
    size_gib: int,
    last_used_days_ago: int | None,
    device: str = DEVICE,
) -> None:
    async with sessions() as session:
        desired = desired_model_image_row(inference_node_id, reference, "sha256:" + "a" * 64)
        desired.requested_at = NOW - timedelta(days=60)
        session.add(desired)
        session.add(
            ObservedInferenceNodeModelImageRow(
                inference_node_id=inference_node_id,
                image_reference=reference,
                model_image_id=reference,
                size_bytes=size_gib * GIB,
                phase="RESOURCE_PHASE_READY",
                observed_at=NOW,
                error=None,
                last_used_at=None if last_used_days_ago is None else NOW - timedelta(days=last_used_days_ago),
            )
        )
        if await session.get(ObservedInferenceNodeDiskUseRow, (inference_node_id, "container-images")) is None:
            session.add(
                ObservedInferenceNodeDiskUseRow(
                    inference_node_id=inference_node_id,
                    type="container-images",
                    device=device,
                    size_bytes=size_gib * GIB,
                    reclaimable_bytes=0,
                    error=None,
                    measured_at=NOW,
                )
            )
        await session.commit()


async def _prune(
    sessions: async_sessionmaker[AsyncSession],
    inference_node_id: uuid.UUID,
    *,
    dry_run: bool,
    free_bytes: int | None = None,
    until_used_percent: float | None = None,
    remove_untracked=None,
    remove_untracked_cached_fileset_directories: bool = False,
    keep_artifact_ids: frozenset[str] = frozenset(),
):
    async with sessions() as session:
        node = await session.get(InferenceNodeRow, inference_node_id)
        assert node is not None
        pruned = await prune_machine(
            session,
            machine_id=None,
            nodes=[node],
            free_bytes=free_bytes,
            until_used_percent=until_used_percent,
            dry_run=dry_run,
            actor=SystemActor(),
            trigger=TRIGGER,
            now=NOW,
            remove_untracked=remove_untracked,
            remove_untracked_cached_fileset_directories=remove_untracked_cached_fileset_directories,
            keep_artifact_ids=keep_artifact_ids,
        )
        await session.commit()
        return pruned


def _names(pruned) -> list[str]:
    return [each.model_image_id or each.cache_key for each in pruned.response.items]


async def test_least_recently_used_goes_first_and_what_is_in_use_or_recent_stays(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    node_id = await _node(sessions)
    await _fileset(sessions, node_id, "org--used-30-days-ago", size_gib=10, last_used_days_ago=30)
    await _fileset(sessions, node_id, "org--used-20-days-ago", size_gib=20, last_used_days_ago=20)
    await _fileset(sessions, node_id, "org--used-2-days-ago", size_gib=30, last_used_days_ago=2)
    # Never used, but requested 10 days ago: as new as a set used then.
    await _fileset(
        sessions, node_id, "org--never-used", size_gib=5, last_used_days_ago=None, requested_days_ago=10
    )
    # Never used and asked for yesterday: an operator is about to deploy it.
    await _fileset(
        sessions, node_id, "org--requested-yesterday", size_gib=50, last_used_days_ago=None, requested_days_ago=1
    )
    in_use = await _fileset(sessions, node_id, "org--in-use", size_gib=40, last_used_days_ago=90)
    await _image(sessions, node_id, "vllm/vllm-openai:old", size_gib=15, last_used_days_ago=40)
    async with sessions() as session:
        await add_desired_inference_service(
            session, node_id, model_weight_directory=in_use, model_image_id="vllm/vllm-openai:running"
        )
        await session.commit()

    pruned = await _prune(sessions, node_id, dry_run=True)

    response = pruned.response
    assert [each.type for each in response.items] == [
        "model-image",
        "cached-fileset",
        "cached-fileset",
        "cached-fileset",
    ]
    assert [each.expected_freed_bytes_so_far // GIB for each in response.items] == [15, 25, 45, 50]
    assert (response.kept_in_use, response.kept_recently_used) == (1, 2)
    assert response.target_freed_bytes is None and response.target_reached
    assert (response.device, response.used_percent) == (DEVICE, 90.0)
    # A dry run removes nothing and writes no audit record.
    assert pruned.changed_inference_node_ids == []
    async with sessions() as session:
        assert len((await session.scalars(select(DesiredInferenceNodeCachedFileSetRow))).all()) == 6
        assert (await session.scalars(select(ControlPlaneAuditLogRow))).all() == []


async def test_a_target_stops_at_the_item_that_reaches_it(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    node_id = await _node(sessions)
    await _fileset(sessions, node_id, "org--a", size_gib=10, last_used_days_ago=30)
    await _fileset(sessions, node_id, "org--b", size_gib=10, last_used_days_ago=20)
    await _fileset(sessions, node_id, "org--c", size_gib=10, last_used_days_ago=10)

    pruned = await _prune(sessions, node_id, dry_run=True, free_bytes=15 * GIB)

    assert len(pruned.response.items) == 2
    assert pruned.response.expected_freed_bytes == 20 * GIB
    assert pruned.response.target_reached


async def test_a_percent_target_counts_only_what_is_on_the_filesystem_of_the_cached_filesets(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    """900 of 1000 GiB used; down to 85% is 50 GiB. The image is older, but on another
    filesystem: removing it would not bring this one down."""
    node_id = await _node(sessions)
    await _image(sessions, node_id, "vllm/vllm-openai:old", size_gib=100, last_used_days_ago=90, device="/dev/sdb1")
    await _fileset(sessions, node_id, "org--a", size_gib=30, last_used_days_ago=30)
    await _fileset(sessions, node_id, "org--b", size_gib=30, last_used_days_ago=20)
    await _fileset(sessions, node_id, "org--c", size_gib=30, last_used_days_ago=10)

    pruned = await _prune(sessions, node_id, dry_run=True, until_used_percent=85)

    assert pruned.response.target_freed_bytes == 50 * GIB
    assert [each.type for each in pruned.response.items] == ["cached-fileset", "cached-fileset"]
    assert pruned.response.expected_freed_bytes == 60 * GIB


async def test_a_real_prune_takes_the_items_out_of_the_desired_state_with_one_audit_record(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    node_id = await _node(sessions)
    await _fileset(sessions, node_id, "org--a", size_gib=10, last_used_days_ago=30)
    await _fileset(sessions, node_id, "org--recent", size_gib=10, last_used_days_ago=1)
    await _image(sessions, node_id, "vllm/vllm-openai:old", size_gib=15, last_used_days_ago=40)

    pruned = await _prune(sessions, node_id, dry_run=False)

    assert pruned.changed_inference_node_ids == [node_id]
    async with sessions() as session:
        filesets = (await session.scalars(select(DesiredInferenceNodeCachedFileSetRow))).all()
        assert [each.repository for each in filesets] == ["org--recent"]
        assert (await session.scalars(select(DesiredInferenceNodeModelImageRow))).all() == []
        [record] = (await session.scalars(select(ControlPlaneAuditLogRow))).all()
        assert record.action == "disk-usage.prune"
        assert len(record.parameters["removed"]) == 2


async def _enable_cleanup(
    sessions: async_sessionmaker[AsyncSession],
    enabled: bool,
    *,
    start_at_used_percent: float = 90.0,
    until_used_percent: float = 80.0,
    untracked_cached_fileset_directories: bool = False,
) -> None:
    async with sessions() as session:
        row = (await session.scalars(select(ControlPlaneSettingsRow))).first()
        if row is None:
            row = ControlPlaneSettingsRow(singleton_key=_SETTINGS_KEY, timezone="UTC", beta_features_enabled=[])
            session.add(row)
        row.automatic_disk_cleanup_enabled = enabled
        row.automatic_disk_cleanup_start_at_used_percent = start_at_used_percent
        row.automatic_disk_cleanup_until_used_percent = until_used_percent
        row.automatic_disk_cleanup_untracked_cached_fileset_directories = untracked_cached_fileset_directories
        await session.commit()


async def _desired_filesets(sessions: async_sessionmaker[AsyncSession]) -> list[str]:
    async with sessions() as session:
        return sorted(
            each.repository for each in await session.scalars(select(DesiredInferenceNodeCachedFileSetRow))
        )


async def test_the_automatic_cleanup_is_off_by_default(sessions: async_sessionmaker[AsyncSession]) -> None:
    node_id = await _node(sessions, used_gib=950)
    await _fileset(sessions, node_id, "org--a", size_gib=200, last_used_days_ago=30)

    assert await AutomaticDiskCleanup(sessions).after_snapshot(node_id, None) is False
    assert await _desired_filesets(sessions) == ["org--a"]


async def test_the_automatic_cleanup_prunes_a_full_node_down_to_80_percent(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    """950 of 1000 GiB used is 95%; down to 80% is 150 GiB: the two oldest sets."""
    await _enable_cleanup(sessions, True)
    node_id = await _node(sessions, used_gib=950)
    await _fileset(sessions, node_id, "org--a", size_gib=100, last_used_days_ago=30)
    await _fileset(sessions, node_id, "org--b", size_gib=100, last_used_days_ago=20)
    await _fileset(sessions, node_id, "org--c", size_gib=100, last_used_days_ago=10)

    assert await AutomaticDiskCleanup(sessions).after_snapshot(node_id, None) is True

    assert await _desired_filesets(sessions) == ["org--c"]
    async with sessions() as session:
        [record] = (await session.scalars(select(ControlPlaneAuditLogRow))).all()
        assert (record.action, record.actor_kind, record.actor_user_id) == ("disk-usage.prune", "system", None)


async def test_the_automatic_cleanup_waits_below_90_percent(sessions: async_sessionmaker[AsyncSession]) -> None:
    await _enable_cleanup(sessions, True)
    node_id = await _node(sessions, used_gib=890)
    await _fileset(sessions, node_id, "org--a", size_gib=100, last_used_days_ago=30)

    assert await AutomaticDiskCleanup(sessions).after_snapshot(node_id, None) is False
    assert await _desired_filesets(sessions) == ["org--a"]


async def test_the_automatic_cleanup_waits_until_the_node_deleted_what_the_last_one_dropped(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    """The node still reports a set the desired state no longer names: its figures still
    count those files, and a second prune would remove more than 80% needs."""
    await _enable_cleanup(sessions, True)
    node_id = await _node(sessions, used_gib=950)
    await _fileset(sessions, node_id, "org--a", size_gib=100, last_used_days_ago=30)
    async with sessions() as session:
        session.add(
            ObservedInferenceNodeCachedFileSetRow(
                inference_node_id=node_id,
                provider="onprem-ai",
                directory_name="___probe___-dropped",
                cache_key="___probe___-dropped",
                content_kind="model-weights",
                size_bytes=100 * GIB,
                phase="RESOURCE_PHASE_READY",
                observed_at=NOW,
                error=None,
            )
        )
        await session.commit()

    assert await AutomaticDiskCleanup(sessions).after_snapshot(node_id, None) is False
    assert await _desired_filesets(sessions) == ["org--a"]


async def test_the_automatic_cleanup_does_not_wait_for_a_download_that_waits_for_space(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    """A node applies a revision only once every download in it is done: a download that
    needs the space the cleanup frees would hold it back forever."""
    await _enable_cleanup(sessions, True)
    node_id = await _node(sessions, used_gib=950)
    await _fileset(sessions, node_id, "org--a", size_gib=200, last_used_days_ago=30)
    async with sessions() as session:
        node = await session.get(InferenceNodeRow, node_id)
        assert node is not None
        node.desired_state_revision = node.applied_desired_state_revision + 1
        await session.commit()

    assert await AutomaticDiskCleanup(sessions).after_snapshot(node_id, None) is True


async def test_a_set_asked_for_again_this_week_stays(sessions: async_sessionmaker[AsyncSession]) -> None:
    """Its own row keeps the first request; asking again (another profile) writes a
    request row, and that counts."""
    node_id = await _node(sessions)
    key = await _fileset(sessions, node_id, "org--a", size_gib=10, last_used_days_ago=30)
    provider, cache_key = key.split("/", 1)
    async with sessions() as session:
        session.add(
            DesiredInferenceNodeCachedFileSetProfileRequestRow(
                inference_node_id=node_id,
                provider=provider,
                cache_key=cache_key,
                model_catalog_id="onprem-ai",
                deploy_profile_path="rtx6k/___probe___",
                deploy_profile_digest="tree-" + "0" * 64,
                requested_at=NOW - timedelta(days=1),
                requested_by_user_id=None,
            )
        )
        await session.commit()

    pruned = await _prune(sessions, node_id, dry_run=True)

    assert (pruned.response.items, pruned.response.kept_recently_used) == ([], 1)


async def test_a_percent_target_waits_until_the_node_deleted_what_an_earlier_prune_took_out(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    """Its figures still count those files: a second call would remove the same amount
    again. An amount in bytes says what it means and is not refused."""
    node_id = await _node(sessions)
    await _fileset(sessions, node_id, "org--a", size_gib=10, last_used_days_ago=30)
    await _fileset(sessions, node_id, "org--b", size_gib=10, last_used_days_ago=20)
    await _prune(sessions, node_id, dry_run=False, free_bytes=1)

    with pytest.raises(HTTPException) as refused:
        await _prune(sessions, node_id, dry_run=True, until_used_percent=50)
    assert refused.value.status_code == 409
    assert "free_bytes" in str(refused.value.detail)
    assert len((await _prune(sessions, node_id, dry_run=True, free_bytes=1)).response.items) == 1


@pytest.fixture
async def client(
    sessions: async_sessionmaker[AsyncSession], tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[tuple[AsyncClient, AsyncMock]]:
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane.main import fastapi_app

    async def override_get_session():
        async with sessions() as session:
            yield session

    fastapi_app.dependency_overrides[require_user] = lambda: account(
        "operator", Role.ADMINISTRATOR, user_id=uuid.uuid4()
    )
    fastapi_app.dependency_overrides[get_session] = override_get_session
    service = AsyncMock()

    async def push_that_stores_a_revision(inference_node_id, *, force_new_revision=False):
        async with sessions() as session:
            node = await session.get(InferenceNodeRow, inference_node_id)
            node.desired_state_revision = 41
            await session.commit()
        return True

    service.push_desired_state.side_effect = push_that_stores_a_revision
    fastapi_app.state.inference_management_service = service
    fastapi_app.state.control_plane_notification_bus = AsyncMock()

    def registry(request: httpx.Request) -> httpx.Response:
        """Has every image but the one of the repository org/gone."""
        return httpx.Response(404 if request.url.path.startswith("/v2/org/gone/") else 200)

    fastapi_app.state.image_registry_client = httpx.AsyncClient(transport=httpx.MockTransport(registry))
    async with AsyncClient(transport=ASGITransport(app=fastapi_app), base_url="http://test") as http:
        yield http, service
    fastapi_app.dependency_overrides.clear()
    del fastapi_app.state.inference_management_service
    del fastapi_app.state.control_plane_notification_bus
    await fastapi_app.state.image_registry_client.aclose()
    del fastapi_app.state.image_registry_client


async def test_the_route_prunes_and_answers_the_revision_without_the_items(
    sessions: async_sessionmaker[AsyncSession], client: tuple[AsyncClient, AsyncMock]
) -> None:
    http, service = client
    node_id = await _node(sessions)
    await _fileset(sessions, node_id, "org--a", size_gib=10, last_used_days_ago=30)

    previewed = await http.post(
        "/api/v1/disk-usage/prune", json={"inference_node_id": str(node_id), "dry_run": True}
    )
    assert previewed.status_code == 200, previewed.text
    assert [each["cache_key"] for each in previewed.json()["items"]] == [
        each.cache_key for each in await _desired_rows(sessions)
    ]
    service.push_desired_state.assert_not_awaited()

    pruned = await http.post("/api/v1/disk-usage/prune", json={"inference_node_id": str(node_id)})

    assert pruned.status_code == 200, pruned.text
    assert pruned.json()["desired_state_revisions"] == {str(node_id): 41}
    assert await _desired_rows(sessions) == []
    service.push_desired_state.assert_awaited_once()


async def test_a_preview_names_the_images_their_registry_no_longer_has(
    sessions: async_sessionmaker[AsyncSession], client: tuple[AsyncClient, AsyncMock]
) -> None:
    http, _service = client
    node_id = await _node(sessions)
    await _fileset(sessions, node_id, "org--a", size_gib=10, last_used_days_ago=10)
    await _image(sessions, node_id, "org/gone:nightly", size_gib=10, last_used_days_ago=30)
    await _image(sessions, node_id, "org/there:v1", size_gib=10, last_used_days_ago=20)

    previewed = await http.post(
        "/api/v1/disk-usage/prune", json={"inference_node_id": str(node_id), "dry_run": True}
    )

    assert previewed.status_code == 200, previewed.text
    gone, there, fileset = previewed.json()["items"]
    assert (gone["artifact_id"], gone["source_check"]["result"]) == ("org/gone:nightly", "not-found")
    assert "HTTP 404" in gone["source_check"]["detail"]
    assert there["source_check"] == {"result": "offered", "detail": None}
    # Nobody asked the cached fileset's source, and the answer does not pretend so.
    assert fileset["source_check"] is None


async def test_the_route_keeps_what_the_caller_names_and_refuses_an_unknown_id(
    sessions: async_sessionmaker[AsyncSession], client: tuple[AsyncClient, AsyncMock]
) -> None:
    http, _service = client
    node_id = await _node(sessions)
    kept = await _fileset(sessions, node_id, "org--kept", size_gib=10, last_used_days_ago=30)
    await _fileset(sessions, node_id, "org--gone", size_gib=10, last_used_days_ago=20)
    await _image(sessions, node_id, "org/gone:nightly", size_gib=10, last_used_days_ago=30)

    misspelled = await http.post(
        "/api/v1/disk-usage/prune",
        json={"inference_node_id": str(node_id), "keep_artifact_ids": [kept, "org/gone:nightyl"]},
    )
    assert misspelled.status_code == 422
    assert "org/gone:nightyl" in misspelled.json()["detail"]
    assert kept not in misspelled.json()["detail"]
    assert len(await _desired_rows(sessions)) == 2

    pruned = await http.post(
        "/api/v1/disk-usage/prune",
        json={"inference_node_id": str(node_id), "keep_artifact_ids": [kept, "org/gone:nightly"]},
    )
    assert pruned.status_code == 200, pruned.text
    assert pruned.json()["kept_on_request"] == 2
    assert pruned.json()["expected_freed_bytes"] == 10 * GIB
    assert [each.repository for each in await _desired_rows(sessions)] == ["org--kept"]


async def test_an_item_kept_on_request_does_not_count_toward_the_target(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    node_id = await _node(sessions)
    kept = await _fileset(sessions, node_id, "org--a", size_gib=10, last_used_days_ago=30)
    await _fileset(sessions, node_id, "org--b", size_gib=10, last_used_days_ago=20)
    recent = await _fileset(sessions, node_id, "org--c", size_gib=10, last_used_days_ago=1)

    pruned = await _prune(
        sessions, node_id, dry_run=True, free_bytes=5 * GIB, keep_artifact_ids=frozenset({kept, recent})
    )

    [item] = pruned.response.items
    assert item.artifact_id not in {kept, recent}
    # A recently used item stays for that reason, named or not.
    assert (pruned.response.kept_on_request, pruned.response.kept_recently_used) == (1, 1)


async def test_the_route_refuses_two_targets_and_an_unknown_machine(
    client: tuple[AsyncClient, AsyncMock],
) -> None:
    http, _service = client
    two = await http.post(
        "/api/v1/disk-usage/prune",
        json={"inference_node_id": str(uuid.uuid4()), "free_bytes": 1, "until_used_percent": 50},
    )
    assert two.status_code == 422
    assert "at most one target" in two.text
    unknown = await http.post("/api/v1/disk-usage/prune", json={"machine_id": "___probe___"})
    assert unknown.status_code == 404
    assert "disk_usage_read" in unknown.json()["detail"]


async def _desired_rows(sessions: async_sessionmaker[AsyncSession]) -> list[DesiredInferenceNodeCachedFileSetRow]:
    async with sessions() as session:
        return list((await session.scalars(select(DesiredInferenceNodeCachedFileSetRow))).all())


async def _untracked(
    sessions: async_sessionmaker[AsyncSession], inference_node_id: uuid.UUID, provider: str, name: str, size_gib: int
) -> None:
    async with sessions() as session:
        session.add(
            ObservedInferenceNodeCachedFileSetRow(
                inference_node_id=inference_node_id,
                provider=provider,
                directory_name=name,
                cache_key=None,
                content_kind=None,
                size_bytes=size_gib * GIB,
                phase="RESOURCE_PHASE_READY",
                observed_at=NOW,
                error=None,
            )
        )
        await session.commit()


async def test_untracked_directories_stay_listed_and_go_first_only_for_the_automatic_cleanup(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    """Nothing can use a directory the node does not track, but nothing downloads it
    again: prune lists it as kept, and only the automatic cleanup's switch removes it,
    largest first. The filesystem's
    own lost+found and a directory a desired set is about to take stay out."""
    node_id = await _node(sessions)
    await _fileset(sessions, node_id, "org--old", size_gib=10, last_used_days_ago=300)
    await _untracked(sessions, node_id, "onprem-ai", "org--copied", size_gib=5)
    await _untracked(sessions, node_id, "", "kept-from-before", size_gib=20)
    await _untracked(sessions, node_id, "", "lost+found", size_gib=1)
    async with sessions() as session:
        upcoming = desired_model_weight_row(node_id, "org--upcoming")
        session.add(upcoming)
        await session.commit()
    await _untracked(sessions, node_id, upcoming.provider, upcoming.cache_key, size_gib=7)

    kept = await _prune(sessions, node_id, dry_run=True)

    assert [(each.type, each.cache_key) for each in kept.response.items] == [("cached-fileset", "org--old")]
    assert [
        (each.provider, each.directory_name, each.size_bytes // GIB)
        for each in kept.response.kept_untracked_cached_fileset_directories
    ] == [(None, "kept-from-before", 20), ("onprem-ai", "org--copied", 5)]

    pruned = await _prune(sessions, node_id, dry_run=True, remove_untracked_cached_fileset_directories=True)

    assert [(each.type, each.provider, each.directory_name or each.cache_key) for each in pruned.response.items] == [
        ("untracked-cached-fileset-directory", None, "kept-from-before"),
        ("untracked-cached-fileset-directory", "onprem-ai", "org--copied"),
        ("cached-fileset", "onprem-ai", "org--old"),
    ]
    assert [each.expected_freed_bytes_so_far // GIB for each in pruned.response.items] == [20, 25, 35]
    assert pruned.response.kept_untracked_cached_fileset_directories == []


async def test_a_real_prune_has_the_node_delete_untracked_directories_and_keeps_what_it_refused(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    node_id = await _node(sessions)
    await _untracked(sessions, node_id, "onprem-ai", "org--copied", size_gib=20)
    await _untracked(sessions, node_id, "onprem-ai", "org--mounted", size_gib=10)
    asked: list[tuple[uuid.UUID, str, str]] = []

    async def remove(inference_node_id: uuid.UUID, provider: str, directory_name: str):
        asked.append((inference_node_id, provider, directory_name))
        if directory_name == "org--mounted":
            return pb.ErrorDetail(code="untracked-directory-in-use", message="A replica running on this node may use onprem-ai/org--mounted")
        return None

    pruned = await _prune(
        sessions,
        node_id,
        dry_run=False,
        free_bytes=25 * GIB,
        remove_untracked=remove,
        remove_untracked_cached_fileset_directories=True,
    )

    assert asked == [(node_id, "onprem-ai", "org--copied"), (node_id, "onprem-ai", "org--mounted")]
    copied, mounted = pruned.response.items
    assert (copied.error_message, copied.expected_freed_bytes_so_far) == (None, 20 * GIB)
    assert "may use onprem-ai/org--mounted" in (mounted.error_message or "")
    assert mounted.error_report_id
    assert (pruned.response.expected_freed_bytes, pruned.response.target_reached) == (20 * GIB, False)
    # Only the desired state announces; the untracked ones are gone already.
    assert pruned.changed_inference_node_ids == [] and pruned.audited
    async with sessions() as session:
        [record] = (await session.scalars(select(ControlPlaneAuditLogRow))).all()
        assert record.parameters["removed"] == [f"untracked-cached-fileset-directory {node_id} onprem-ai/org--copied"]
        assert len(record.parameters["not_removed"]) == 1


async def test_an_untracked_directory_on_a_node_not_connected_here_stays_with_the_reason(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    node_id = await _node(sessions)
    await _untracked(sessions, node_id, "", "kept-from-before", size_gib=20)

    pruned = await _prune(
        sessions, node_id, dry_run=False, remove_untracked=None, remove_untracked_cached_fileset_directories=True
    )

    [item] = pruned.response.items
    assert "not connected" in (item.error_message or "")
    assert pruned.response.expected_freed_bytes == 0


async def test_the_automatic_cleanup_follows_its_settings(sessions: async_sessionmaker[AsyncSession]) -> None:
    """At 85% full with a start at 80 and a stop at 70: 150 GiB to free. Without the
    untracked switch the copied directory stays; with it, it goes first."""
    node_id = await _node(sessions, used_gib=850)
    await _fileset(sessions, node_id, "org--a", size_gib=100, last_used_days_ago=30)
    await _fileset(sessions, node_id, "org--b", size_gib=100, last_used_days_ago=20)
    await _untracked(sessions, node_id, "", "copied-by-hand", size_gib=100)
    removed: list[str] = []

    async def remove(inference_node_id: uuid.UUID, provider: str, directory_name: str):
        removed.append(directory_name)
        return None

    await _enable_cleanup(sessions, True, start_at_used_percent=90, until_used_percent=70)
    assert await AutomaticDiskCleanup(sessions).after_snapshot(node_id, remove) is False

    await _enable_cleanup(sessions, True, start_at_used_percent=80, until_used_percent=70)
    assert await AutomaticDiskCleanup(sessions).after_snapshot(node_id, remove) is True
    assert (removed, await _desired_filesets(sessions)) == ([], [])


async def test_the_automatic_cleanup_removes_untracked_directories_only_when_switched_on(
    sessions: async_sessionmaker[AsyncSession],
) -> None:
    node_id = await _node(sessions, used_gib=950)
    await _fileset(sessions, node_id, "org--a", size_gib=100, last_used_days_ago=30)
    await _untracked(sessions, node_id, "", "copied-by-hand", size_gib=200)
    removed: list[str] = []

    async def remove(inference_node_id: uuid.UUID, provider: str, directory_name: str):
        removed.append(directory_name)
        return None

    await _enable_cleanup(sessions, True, untracked_cached_fileset_directories=True)

    await AutomaticDiskCleanup(sessions).after_snapshot(node_id, remove)

    # 950 of 1000 GiB down to 80% is 150 GiB: the untracked directory alone reaches it.
    assert removed == ["copied-by-hand"]
    assert await _desired_filesets(sessions) == ["org--a"]


async def test_the_setting_refuses_a_stop_at_or_above_its_start(
    client: tuple[AsyncClient, AsyncMock],
) -> None:
    http, _service = client
    refused = await http.put(
        "/api/config/automatic-disk-cleanup",
        json={
            "automatic_disk_cleanup_enabled": True,
            "automatic_disk_cleanup_start_at_used_percent": 80,
            "automatic_disk_cleanup_until_used_percent": 80,
            "automatic_disk_cleanup_untracked_cached_fileset_directories": False,
        },
    )
    assert refused.status_code == 422, refused.text
    assert "below" in refused.text

    current = await http.get("/api/config/automatic-disk-cleanup")
    assert current.json() == {
        "automatic_disk_cleanup_enabled": False,
        "automatic_disk_cleanup_start_at_used_percent": 90.0,
        "automatic_disk_cleanup_until_used_percent": 80.0,
        "automatic_disk_cleanup_untracked_cached_fileset_directories": False,
    }
