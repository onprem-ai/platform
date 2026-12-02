"""The deploy-profile listing and the profiles this repository holds.

The listing reads nothing at request time: the model catalog import writes the index
rows these tests read, and the deploy-profile list answers from them.
"""

from pathlib import Path
from types import SimpleNamespace

import pytest
from sqlalchemy import select

from control_plane import catalog
from control_plane.catalog import (
    DeployProfileLoadError,
    _indexed_deploy_profiles,
    load_deploy_profile_images,
    load_deploy_profile_sources,
)
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.model_weight_providers import OnpremAiModelWeightSource
from control_plane.models import ModelCatalogRevisionRow
from tests.control_plane.catalog_test_support import (
    DEPLOY_PROFILE_FIXTURES,
    TEST_MODEL_CATALOG_ID,
    import_test_catalog,
    test_profile_compose,
    test_profile_marker,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

_A_USER = SimpleNamespace(username="operator")
REVISION = "e9b17a517caa151279eeaf05fc973b3a11d9e0f9"
VLLM_DIGEST = "sha256:2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c"
INIT_DIGEST = "sha256:" + "1b" * 32
VLLM_IMAGE = f"vllm/vllm-openai:v0.19.1-cu130@{VLLM_DIGEST}"
INIT_IMAGE = f"nvcr.io/nvidia/cuda:12.8-base@{INIT_DIGEST}"






@pytest.fixture
def catalog_dir(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    root = tmp_path / "catalog"
    for name in ("onprem", "huggingface", "converted"):
        entry = root / "rtx6k" / name
        entry.mkdir(parents=True)
        (entry / "ai-deploy.yaml").write_text(
            test_profile_marker(name), encoding="utf-8"
        )
        (entry / "compose.yaml").write_text(
            test_profile_compose(), encoding="utf-8"
        )
    return root


@pytest.fixture
async def indexed_catalog(tmp_path: Path, catalog_dir: Path):
    """The fixture catalog imported into index rows, the way the listing reads it."""
    engine, sessions = await create_sqlite_sessions(tmp_path / "catalog.sqlite")
    object_store = MemoryDocumentObjectStore()
    await import_test_catalog(sessions, object_store, catalog_dir)
    try:
        yield sessions, object_store
    finally:
        await engine.dispose()




async def test_the_checked_in_catalog_imports_every_config(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The sweep over the catalog this repository ships, through the real import.

    Every entry must import as a valid profile (or be reported with a reason), every
    source must be identifiable, and every stable card must pin its images -- the same
    guarantees the file loader's sweep held, now proven against the path production
    takes: the import that writes the index the listing reads.
    """
    checked_in_catalog = DEPLOY_PROFILE_FIXTURES
    if not checked_in_catalog.is_dir():
        pytest.skip("the deploy profile fixtures are not present")
    engine, sessions = await create_sqlite_sessions(tmp_path / "shipped.sqlite")
    object_store = MemoryDocumentObjectStore()
    try:
        await import_test_catalog(sessions, object_store, checked_in_catalog)
        async with sessions() as database_session:
            revision = await database_session.scalar(select(ModelCatalogRevisionRow))
            assert revision is not None
            assert revision.deploy_profile_count >= 60
            assert revision.invalid_deploy_profile_count == 0
            deploy_profiles, errors = await _indexed_deploy_profiles(
                database_session, None, None, object_store
            )
        assert errors == []
        assert deploy_profiles
        for config in deploy_profiles:
            for source in config["sources"]:
                assert source["provider"] in {"onprem-ai", "huggingface"}
                assert source["model_weights_cache_key"]
            for image in config["images"]:
                assert image["model_image_id"]
                assert "@" not in image["model_image_id"]
        # Every stable card pins its images; the checked-in exceptions are non-stable cards.
        for config in deploy_profiles:
            if config["image_errors"]:
                assert config["display"]["maturity"] != "stable", (config["id"], config["image_errors"])
    finally:
        await engine.dispose()


async def test_the_deploy_profile_list_envelope_names_the_key_the_frontend_reads(
    indexed_catalog,
) -> None:
    """The envelope key is a contract with a browser, not an implementation detail.

    Renaming `configs` to `deploy_profiles` inside this file once left four call sites
    in `ModelsPage.vue`, `NodeCards.vue`, `ApisPage.vue`, and `usePlaygroundModels.ts`
    reading the old key. Each kept its HTTP 200, kept its `?? []` fallback, and
    rendered an empty catalog: the rename was correct, and it was silent, because
    nothing pinned the key on both sides. `modelCatalogDeployProfiles.test.ts` is the
    other half of this pair; change one side and one of the two fails.
    """
    sessions, object_store = indexed_catalog
    async with sessions() as database_session:
        payload = await catalog.list_deploy_profiles(
            request=SimpleNamespace(
                app=SimpleNamespace(state=SimpleNamespace(document_object_store=object_store))
            ),
            hardware=None,
            model_catalog_id=None,
            _user=_A_USER,
            database_session=database_session,
        )

    assert set(payload) == {"deploy_profiles", "errors", "filter_options"}
    # The fixture catalog holds three valid ai-deploy profiles.
    assert len(payload["deploy_profiles"]) == 3
    assert len(payload["errors"]) == 0
    # With no invalid profiles there are no error keys to assert; the shape
    # is pinned by the DeployProfileLoadError model's own test below.
    # The fixture declares no model name, and the API says so rather than inventing one from
    # the deploy profile path: a name the engine never serves is worse than no name.
    routing_model_ids = {
        profile["routing_model_id"] for profile in payload["deploy_profiles"]
    }
    assert routing_model_ids == {"onprem", "huggingface", "converted"}
    # What the checker found about each profile, as counts the cards draw from.
    for profile in payload["deploy_profiles"]:
        assert isinstance(profile["check_errors"], int)
        assert isinstance(profile["check_warnings"], int)


def test_a_deploy_profile_that_failed_to_parse_is_reported_by_the_name_the_page_renders() -> None:
    """`ModelsPage.vue` renders `error.deploy_profile_path` in its load-error banner. A field
    rename here would print `undefined:` in front of an operator's only explanation of why a
    catalog entry vanished, which is the worst place in the product to lose a name."""
    error = DeployProfileLoadError(
        deploy_profile_path="meta--llama-3.1-8b",
        file="/catalog/meta/llama-3.1-8b/inference.yaml",
        error="ValueError: routing_model_id must be a non-empty string",
    )

    assert set(error.model_dump()) == {"deploy_profile_path", "file", "error"}


async def test_an_ai_deploy_profiles_weights_and_images_load_for_downloads(
    indexed_catalog,
) -> None:
    """A converted entry's weights and images are acquirable today, through the same
    sources and pinned references the legacy format produces: converting an entry
    must not make it less downloadable while its deployability waits for the
    renderer."""
    sessions, object_store = indexed_catalog
    async with sessions() as database_session:
        sources = await load_deploy_profile_sources(
            database_session, object_store, TEST_MODEL_CATALOG_ID, "rtx6k/converted"
        )
        images = await load_deploy_profile_images(
            database_session, object_store, TEST_MODEL_CATALOG_ID, "rtx6k/converted"
        )
    assert sources == [
        OnpremAiModelWeightSource(
            repository="org--converted--model", files=["config.json", "model.safetensors"]
        )
    ]
    assert [image.model_image_id for image in images] == ["vllm/vllm-openai:v0.19.1-cu130"]
    assert [image.expected_digest for image in images] == [VLLM_DIGEST]




async def test_a_summary_stored_before_benchmark_files_lists_no_benchmark(indexed_catalog) -> None:
    """A catalog imported before profiles kept benchmark files stored "benchmarks": null;
    the listing answers an empty list until the next import rebuilds it, so the page
    reads a list for every profile."""
    from control_plane.models import ModelCatalogDeployProfileRow

    sessions, object_store = indexed_catalog
    async with sessions() as database_session:
        rows = (await database_session.scalars(select(ModelCatalogDeployProfileRow))).all()
        for row in rows:
            row.summary = {**(row.summary or {}), "benchmarks": None}
        await database_session.commit()
        deploy_profiles, _errors = await _indexed_deploy_profiles(database_session, None, None, object_store)
    assert deploy_profiles
    assert all(config["benchmarks"] == [] for config in deploy_profiles)


def _gpu_inventory(gpu_count: int, gpu_display_name: str, *, removed_mig_slice: bool = False) -> dict:
    """A node hardware inventory with ``gpu_count`` whole GPUs (and optionally a MIG
    slice of the first one, which is not a GPU of its own)."""
    from tests.control_plane.model_weight_test_support import hardware_inventory_row

    single = hardware_inventory_row(
        gpu_uuid="GPU-0", capacity_bytes=96 * 1024**3, gpu_display_name=gpu_display_name
    )
    first = single["compute_devices"][0]
    devices = [
        {**first, "compute_device_id": f"gpu-{index}", "provider_device_id": f"GPU-{index}"}
        for index in range(gpu_count)
    ]
    if removed_mig_slice:
        devices.append(
            {
                **first,
                "compute_device_id": "mig-0",
                "provider_device_id": "MIG-0",
                "parent_compute_device_id": "gpu-0",
            }
        )
    return {**single, "compute_devices": devices}


async def test_the_filter_options_name_what_the_inference_nodes_have(
    tmp_path: Path, catalog_dir: Path
) -> None:
    """The Models page preselects its GPU and hardware filters from these: a GPU count
    one inference node has enough GPUs for (a replica runs on one node), and the
    hardware products an inference node has a GPU of. A removed node counts for neither."""
    import uuid

    from control_plane.catalog import deploy_profile_filter_options
    from tests.control_plane.model_weight_test_support import (
        import_shipped_hardware_catalog,
        inference_node_row,
    )

    engine, sessions = await create_sqlite_sessions(tmp_path / "filters.sqlite")
    object_store = MemoryDocumentObjectStore()
    try:
        await import_shipped_hardware_catalog(sessions, object_store)
        listed = [
            {"gpu_count": count, "tested_on": [product]}
            for count, product in (
                (1, "nvidia-rtx-pro-6000-blackwell"),
                (2, "nvidia-rtx-pro-6000-blackwell"),
                (4, "nvidia-rtx-pro-6000-blackwell"),
                (8, "nvidia-rtx-pro-6000-blackwell"),
                (1, "nvidia-h200"),
                (1, "___probe___-not-in-the-hardware-catalog"),
            )
        ]
        async with sessions() as session:
            # Before any inference node reported its GPUs, nothing is preselected.
            options = await deploy_profile_filter_options(session, listed)
            assert options.gpu_counts == [1, 2, 4, 8]
            assert options.gpu_counts_that_fit_an_inference_node == []
            assert options.hardware_product_ids_on_inference_nodes == []
            assert [option.model_dump() for option in options.hardware_products] == [
                {"hardware_product_id": "___probe___-not-in-the-hardware-catalog", "display_name": None},
                {"hardware_product_id": "nvidia-h200", "display_name": "NVIDIA H200"},
                {
                    "hardware_product_id": "nvidia-rtx-pro-6000-blackwell",
                    "display_name": "NVIDIA RTX PRO 6000 Blackwell",
                },
            ]

            single_gpu_nodes = []
            for index in range(4):
                node = inference_node_row(uuid.uuid4(), display_name=f"___probe___-{index}")
                node.hardware_inventory = _gpu_inventory(
                    1, "NVIDIA RTX PRO 6000 Blackwell Server Edition", removed_mig_slice=True
                )
                single_gpu_nodes.append(node)
            removed = inference_node_row(
                uuid.uuid4(), display_name="___probe___-removed", administrative_state="removed"
            )
            removed.hardware_inventory = _gpu_inventory(8, "NVIDIA H200")
            session.add_all([*single_gpu_nodes, removed])
            await session.flush()

            # Four inference nodes of one GPU each: a replica fits one GPU only.
            options = await deploy_profile_filter_options(session, listed)
            assert options.gpu_counts_that_fit_an_inference_node == [1]
            assert options.hardware_product_ids_on_inference_nodes == [
                "nvidia-rtx-pro-6000-blackwell"
            ]

            # One inference node with four GPUs: 1, 2 and 4 fit, 8 does not.
            four_gpu_node = inference_node_row(uuid.uuid4(), display_name="___probe___-four")
            four_gpu_node.hardware_inventory = _gpu_inventory(
                4, "NVIDIA RTX PRO 6000 Blackwell Server Edition"
            )
            session.add(four_gpu_node)
            await session.flush()
            options = await deploy_profile_filter_options(session, listed)
            assert options.gpu_counts_that_fit_an_inference_node == [1, 2, 4]
    finally:
        await engine.dispose()


async def test_the_filter_options_name_the_official_deployment_catalog_first(
    tmp_path: Path,
) -> None:
    """The Models page shows the official deployment catalog's profiles by default: the
    filter options list every enabled catalog, the official one first, and name the ids
    that follow github.com/onprem-ai/deployment-catalog. A disabled catalog is not
    offered, and another repository of the same account is not the official catalog."""
    from datetime import UTC, datetime

    from control_plane.catalog import deploy_profile_filter_options
    from control_plane.models import ModelCatalogRow

    engine, sessions = await create_sqlite_sessions(tmp_path / "catalog-filters.sqlite")
    try:
        async with sessions() as session:
            for model_catalog_id, name, source_location, enabled in (
                ("___probe___-acme", "acme", "https://git.example.invalid/acme.git", True),
                ("___probe___-official", "onprem-ai", "https://github.com/OnPrem-AI/deployment-catalog.git/", True),
                ("___probe___-other-onprem", "other", "https://github.com/onprem-ai/other-catalog", True),
                ("___probe___-own", None, None, True),
                ("___probe___-disabled", "disabled", "https://github.com/onprem-ai/deployment-catalog", False),
            ):
                session.add(
                    ModelCatalogRow(
                        model_catalog_id=model_catalog_id,
                        name=name,
                        source_location=source_location,
                        git_ref="main",
                        retained_revisions=3,
                        enabled=enabled,
                        created_at=datetime.now(UTC),
                    )
                )
            await session.flush()

            options = await deploy_profile_filter_options(session, [])

        assert [option.model_catalog_id for option in options.model_catalogs] == [
            "___probe___-official",
            "___probe___-acme",
            "___probe___-other-onprem",
            "___probe___-own",
        ]
        assert options.official_deployment_catalog_ids == ["___probe___-official"]
    finally:
        await engine.dispose()
