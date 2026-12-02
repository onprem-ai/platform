"""The load generator image a replica benchmark runs: the installed release's own, by
digest, unless an operator set another (GET and PUT /api/config/replica-benchmark)."""

import json
import uuid
from collections.abc import AsyncIterator
from pathlib import Path
from types import SimpleNamespace

import pytest
from fastapi import FastAPI
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.models import ControlPlaneAuditLogRow
from control_plane.permissions import Role
from control_plane.replica_benchmarks.images import (
    OCR_LOAD_GENERATOR_COMPONENT,
    BenchmarkImageUnavailable,
    benchmark_image,
    release_load_generator_image,
)
from control_plane.settings_api import config_router
from tests.control_plane.accounts import account
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

PATH = "/api/config/replica-benchmark"
RELEASE_DIGEST = "sha256:" + "a" * 64
RELEASE_IMAGE = "r.example.invalid/platform/control-plane/load-generator:v9.9.9@" + RELEASE_DIGEST
OPERATOR_IMAGE = "r.example.invalid/___probe___/load-generator:dev@sha256:" + "b" * 64


def _record(tmp_path: Path, on_demand_images: list[dict[str, str]] | None) -> Path:
    path = tmp_path / "release.json"
    record: dict[str, object] = {"release": "9.9.9", "manifest_sha256": "c" * 64}
    if on_demand_images is not None:
        record["on_demand_images"] = on_demand_images
    path.write_text(json.dumps(record))
    return path


def _released(tmp_path: Path) -> Path:
    return _record(
        tmp_path,
        [
            {
                "component": "load-generator",
                "reference": "r.example.invalid/platform/control-plane/load-generator:v9.9.9",
                "digest": RELEASE_DIGEST,
            }
        ],
    )


def test_the_release_names_its_load_generator_by_digest(tmp_path: Path) -> None:
    assert release_load_generator_image(_released(tmp_path)) == RELEASE_IMAGE


def test_no_record_or_a_release_without_it_names_none(tmp_path: Path) -> None:
    assert release_load_generator_image(None) is None
    assert release_load_generator_image(tmp_path / "missing.json") is None
    assert release_load_generator_image(_record(tmp_path, None)) is None
    unreadable = tmp_path / "broken.json"
    unreadable.write_text("{")
    assert release_load_generator_image(unreadable) is None


@pytest.fixture
async def settings_api(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    database_engine, session_factory = await create_sqlite_sessions(tmp_path / "settings.sqlite")
    monkeypatch.setattr(settings, "installed_release_file", str(_released(tmp_path)))
    application = FastAPI()
    application.include_router(config_router)

    async def override_session() -> AsyncIterator[AsyncSession]:
        async with session_factory() as session:
            yield session

    state = SimpleNamespace(user=account("___probe___admin", Role.ADMINISTRATOR, user_id=uuid.uuid4()))
    application.dependency_overrides[get_session] = override_session
    application.dependency_overrides[require_user] = lambda: state.user
    async with AsyncClient(transport=ASGITransport(app=application), base_url="http://test") as client:
        yield SimpleNamespace(client=client, sessions=session_factory)
    await database_engine.dispose()


@pytest.mark.asyncio
async def test_unset_runs_the_releases_own_load_generator(settings_api) -> None:
    response = await settings_api.client.get(PATH)
    assert response.status_code == 200
    assert response.json() == {
        "replica_benchmark_image": None,
        "release_image": RELEASE_IMAGE,
        "image_in_use": RELEASE_IMAGE,
        # The release of this fixture is from before the OCR load generator.
        "replica_ocr_benchmark_image": None,
        "ocr_release_image": None,
        "ocr_image_in_use": None,
    }
    async with settings_api.sessions() as session:
        chosen = await benchmark_image(session)
    assert (chosen.image, chosen.source) == (RELEASE_IMAGE, "release")


@pytest.mark.asyncio
async def test_an_operators_image_is_used_audited_and_reset_with_null(settings_api) -> None:
    response = await settings_api.client.put(PATH, json={"replica_benchmark_image": OPERATOR_IMAGE})
    assert response.status_code == 200
    assert response.json()["image_in_use"] == OPERATOR_IMAGE
    async with settings_api.sessions() as session:
        chosen = await benchmark_image(session)
        audited = await session.scalar(
            select(ControlPlaneAuditLogRow).where(ControlPlaneAuditLogRow.action == "settings.replica-benchmark.update")
        )
    assert (chosen.image, chosen.source) == (OPERATOR_IMAGE, "setting")
    assert audited is not None

    response = await settings_api.client.put(PATH, json={"replica_benchmark_image": None})
    assert response.json() == {
        "replica_benchmark_image": None,
        "release_image": RELEASE_IMAGE,
        "image_in_use": RELEASE_IMAGE,
        # The release of this fixture is from before the OCR load generator.
        "replica_ocr_benchmark_image": None,
        "ocr_release_image": None,
        "ocr_image_in_use": None,
    }


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "image",
    [
        "r.example.invalid/load-generator:v1",
        "r.example.invalid/load-generator@sha256:" + "b" * 64,
        "r.example.invalid/load-generator:v1@sha256:short",
    ],
)
async def test_an_image_not_pinned_by_tag_and_digest_is_refused_with_the_form(settings_api, image: str) -> None:
    response = await settings_api.client.put(PATH, json={"replica_benchmark_image": image})
    assert response.status_code == 422
    text = json.dumps(response.json()["detail"])
    assert "<repository>:<tag>@sha256:<64 hex characters>" in text


@pytest.mark.asyncio
async def test_without_a_release_or_a_setting_a_benchmark_says_how_to_set_one(
    settings_api, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(settings, "installed_release_file", None)
    async with settings_api.sessions() as session:
        with pytest.raises(BenchmarkImageUnavailable, match="PUT /api/config/replica-benchmark"):
            await benchmark_image(session)


OCR_RELEASE_DIGEST = "sha256:" + "d" * 64
OCR_RELEASE_IMAGE = "r.example.invalid/platform/control-plane/load-generator-ocr:v9.9.9@" + OCR_RELEASE_DIGEST
OCR_OPERATOR_IMAGE = "r.example.invalid/___probe___/load-generator-ocr:dev@sha256:" + "e" * 64


def _released_with_ocr(tmp_path: Path) -> Path:
    return _record(
        tmp_path,
        [
            {
                "component": "load-generator",
                "reference": "r.example.invalid/platform/control-plane/load-generator:v9.9.9",
                "digest": RELEASE_DIGEST,
            },
            {
                "component": "load-generator-ocr",
                "reference": "r.example.invalid/platform/control-plane/load-generator-ocr:v9.9.9",
                "digest": OCR_RELEASE_DIGEST,
            },
        ],
    )


def test_the_release_names_its_ocr_load_generator_beside_the_load_generator(tmp_path: Path) -> None:
    record = _released_with_ocr(tmp_path)
    assert release_load_generator_image(record) == RELEASE_IMAGE
    assert release_load_generator_image(record, OCR_LOAD_GENERATOR_COMPONENT) == OCR_RELEASE_IMAGE
    # A release from before the OCR load generator names none.
    assert release_load_generator_image(_released(tmp_path), OCR_LOAD_GENERATOR_COMPONENT) is None


@pytest.mark.asyncio
async def test_an_ocr_benchmark_runs_the_ocr_load_generator_and_the_others_do_not(
    settings_api, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(settings, "installed_release_file", str(_released_with_ocr(tmp_path)))
    view = (await settings_api.client.get(PATH)).json()
    assert (view["ocr_release_image"], view["ocr_image_in_use"]) == (OCR_RELEASE_IMAGE, OCR_RELEASE_IMAGE)
    assert view["image_in_use"] == RELEASE_IMAGE
    async with settings_api.sessions() as session:
        ocr = await benchmark_image(session, ocr=True)
        other = await benchmark_image(session)
    assert (ocr.image, ocr.source) == (OCR_RELEASE_IMAGE, "release")
    assert (other.image, other.source) == (RELEASE_IMAGE, "release")


@pytest.mark.asyncio
async def test_an_operators_ocr_image_is_set_beside_the_other_and_stays_when_left_out(
    settings_api, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(settings, "installed_release_file", str(_released_with_ocr(tmp_path)))
    response = await settings_api.client.put(
        PATH, json={"replica_benchmark_image": None, "replica_ocr_benchmark_image": OCR_OPERATOR_IMAGE}
    )
    assert response.status_code == 200, response.text
    assert response.json()["ocr_image_in_use"] == OCR_OPERATOR_IMAGE
    assert response.json()["image_in_use"] == RELEASE_IMAGE
    async with settings_api.sessions() as session:
        ocr = await benchmark_image(session, ocr=True)
    assert (ocr.image, ocr.source) == (OCR_OPERATOR_IMAGE, "setting")

    # A client that sets only the load generator image changes nothing of the OCR one.
    response = await settings_api.client.put(PATH, json={"replica_benchmark_image": OPERATOR_IMAGE})
    assert response.json()["replica_ocr_benchmark_image"] == OCR_OPERATOR_IMAGE
    assert response.json()["image_in_use"] == OPERATOR_IMAGE

    # And the other way round: null returns the OCR image to the release's own, and the
    # load generator image, left out, stays the operator's.
    response = await settings_api.client.put(PATH, json={"replica_ocr_benchmark_image": None})
    assert response.status_code == 200, response.text
    assert response.json()["replica_ocr_benchmark_image"] is None
    assert response.json()["ocr_image_in_use"] == OCR_RELEASE_IMAGE
    assert response.json()["replica_benchmark_image"] == OPERATOR_IMAGE

    # An empty body changes nothing.
    response = await settings_api.client.put(PATH, json={})
    assert response.status_code == 200, response.text
    assert response.json()["replica_benchmark_image"] == OPERATOR_IMAGE
    assert response.json()["replica_ocr_benchmark_image"] is None

    refused = await settings_api.client.put(
        PATH, json={"replica_benchmark_image": None, "replica_ocr_benchmark_image": "r.example.invalid/x:v1"}
    )
    assert refused.status_code == 422


@pytest.mark.asyncio
async def test_without_an_ocr_image_an_ocr_benchmark_says_how_to_set_one(settings_api) -> None:
    # The fixture's release names the load generator only.
    async with settings_api.sessions() as session:
        with pytest.raises(BenchmarkImageUnavailable, match="replica_ocr_benchmark_image"):
            await benchmark_image(session, ocr=True)
        assert (await benchmark_image(session)).image == RELEASE_IMAGE
