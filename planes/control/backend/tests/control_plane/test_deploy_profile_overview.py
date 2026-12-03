"""The deploy profile overview (CLAUDE.md, overview methods).

GET /api/v1/model-catalog/deploy-profiles/overview answers every deploy profile in one
short row, under the list entry's own field names; GET .../deploy-profiles/detail
answers one profile's full document. The overview's size per profile is a budget a test
holds, so a new field on the list entry never makes the agent's first answer grow.
"""

import json
import shutil
from pathlib import Path

import pytest

from control_plane.catalog import (
    DeployProfileOverview,
    _indexed_deploy_profiles,
    deploy_profile_overview_of,
)
from control_plane.document_object_store import MemoryDocumentObjectStore
from tests.control_plane.catalog_test_support import (
    DEPLOY_PROFILE_FIXTURES,
    TEST_MODEL_CATALOG_ID,
    import_test_catalog,
)
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions
from tests.control_plane.test_mcp_endpoint import (  # noqa: F401 -- the fixture by name
    _create_control_plane_api_key,
    _mcp_client,
    _text_of,
    harness,
)

#: The most characters one profile's overview row may take, as the MCP endpoint answers
#: it (compact JSON). The heaviest of the 64 checked-in profiles' rows measured
#: 652, and a profile with production-sized benchmarks answers the same row: the list
#: entry grows, the row does not.
OVERVIEW_CHARACTERS_PER_PROFILE_BUDGET = 700

#: How many times longer the full list entry is than its row, at least: the checked-in
#: profiles (which carry no benchmarks, 2,675 to 4,017 characters) measured 4.4 times
#: at their lightest; the heaviest with production-sized benchmarks added (5,992), 10 times.
FULL_ENTRY_TO_ROW_RATIO_CHECKED_IN = 4
FULL_ENTRY_TO_ROW_RATIO_WITH_BENCHMARKS = 8


def _answered_size(value) -> int:
    """The characters the MCP endpoint answers for one value: compact JSON."""
    if isinstance(value, DeployProfileOverview):
        value = value.model_dump(mode="json")
    return len(json.dumps(value, separators=(",", ":"), ensure_ascii=False))


def _production_sized_benchmarks() -> list[dict]:
    """Benchmark summaries of the size a production profile's list entry carries
    (1,500 to 2,000 characters of benchmarks): the part the overview leaves out."""
    return [
        {
            "path": f"benchmarks/2026-11-0{index}-1200Z-___probe___.yaml",
            "measured_on": f"2026-11-0{index}T12:00:00Z",
            "gpu": {"product": "nvidia-rtx-pro-6000-blackwell", "count": 1},
            "peak_rates": {
                "single_user_decode": {"tokens_per_second": 180.5, "workload": "chat"},
                "single_user_prefill": {"tokens_per_second": 9000.25, "workload": "rag"},
            },
            "workloads": [
                {"name": name, "concurrency": [1, 2, 4, 8, 16, 32]} for name in ("chat", "rag")
            ],
        }
        for index in range(1, 4)
    ]


@pytest.fixture(scope="module")
def checked_in_entries(tmp_path_factory: pytest.TempPathFactory) -> list[dict]:
    """Every checked-in deploy profile, as the list answers its entries."""
    import asyncio

    async def read() -> list[dict]:
        engine, sessions = await create_sqlite_sessions(
            tmp_path_factory.mktemp("overview") / "catalog.sqlite"
        )
        object_store = MemoryDocumentObjectStore()
        try:
            await import_test_catalog(sessions, object_store, DEPLOY_PROFILE_FIXTURES)
            async with sessions() as database_session:
                entries, errors, _catalog_statuses = await _indexed_deploy_profiles(
                    database_session, None, None, object_store
                )
        finally:
            await engine.dispose()
        assert errors == []
        return entries

    return asyncio.run(read())


def test_an_overview_row_stays_within_its_budget_while_the_full_entry_is_long(
    checked_in_entries,
) -> None:
    assert len(checked_in_entries) >= 60
    rows = [(entry, deploy_profile_overview_of(entry)) for entry in checked_in_entries]
    heaviest_row = max(_answered_size(row) for _entry, row in rows)
    assert heaviest_row <= OVERVIEW_CHARACTERS_PER_PROFILE_BUDGET, heaviest_row
    for entry, row in rows:
        assert _answered_size(entry) > FULL_ENTRY_TO_ROW_RATIO_CHECKED_IN * _answered_size(row), (
            entry["deploy_profile_path"]
        )

    # A production-sized entry: the heaviest checked-in one with benchmarks added.
    heaviest_entry = max(checked_in_entries, key=_answered_size)
    with_benchmarks = {**heaviest_entry, "benchmarks": _production_sized_benchmarks()}
    row = deploy_profile_overview_of(with_benchmarks)
    assert row == deploy_profile_overview_of(heaviest_entry)
    assert _answered_size(row) <= OVERVIEW_CHARACTERS_PER_PROFILE_BUDGET
    assert _answered_size(with_benchmarks) > FULL_ENTRY_TO_ROW_RATIO_WITH_BENCHMARKS * _answered_size(
        row
    )


def test_every_overview_field_is_the_list_entrys_field_or_names_its_path(
    checked_in_entries,
) -> None:
    """The overview renames nothing: a field is either the list entry's own, with the
    same value, or flattened from ``display`` and named after its path."""
    flattened_from_display = {"display_name", "display_subtitle", "display_maturity"}
    for entry in checked_in_entries:
        row = deploy_profile_overview_of(entry).model_dump(mode="json")
        for name, value in row.items():
            if name in flattened_from_display:
                assert value == entry["display"][name.removeprefix("display_")], name
            else:
                assert name in entry, name
                assert value == entry[name], (entry["deploy_profile_path"], name)


async def test_overview_and_list_answer_the_same_profiles_in_the_same_order_over_mcp(
    harness,  # noqa: F811
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    main, browser = harness
    import control_plane.database as database_module

    object_store = MemoryDocumentObjectStore()
    monkeypatch.setattr(main.fastapi_app.state, "document_object_store", object_store, raising=False)
    catalog_directory = tmp_path / "catalog"
    for name in ("gpt-oss-120b", "pp-ocrv6", "minimax-h3-fp8"):
        shutil.copytree(DEPLOY_PROFILE_FIXTURES / "rtx6k" / name, catalog_directory / "rtx6k" / name)
    await import_test_catalog(database_module.session_factory, object_store, catalog_directory)
    control_plane_api_key = await _create_control_plane_api_key(main)

    async with _mcp_client(main, control_plane_api_key) as client:
        overview = await client.call_tool(
            "model_catalog_read", {"operation": "deploy_profiles_overview"}
        )
        filtered = await client.call_tool(
            "model_catalog_read",
            {
                "operation": "deploy_profiles_overview",
                "arguments": {"model_catalog_id": "___probe___-unknown"},
            },
        )
        first_page = json.loads(
            _text_of(
                await client.call_tool(
                    "model_catalog_read",
                    {"operation": "deploy_profiles_overview", "arguments": {"limit": 2}},
                )
            )
        )
        second_page = json.loads(
            _text_of(
                await client.call_tool(
                    "model_catalog_read",
                    {
                        "operation": "deploy_profiles_overview",
                        "arguments": {"limit": 2, "cursor": first_page["next_cursor"]},
                    },
                )
            )
        )
        unknown_cursor = await client.call_tool(
            "model_catalog_read",
            {"operation": "deploy_profiles_overview", "arguments": {"cursor": "___probe___"}},
        )
    listed = await browser.get("/api/v1/model-catalog/deploy-profiles/list")

    assert not overview.is_error, _text_of(overview)
    answered = json.loads(_text_of(overview))
    assert listed.status_code == 200, listed.text
    entries = listed.json()["deploy_profiles"]
    assert answered["total"] == len(entries) == 3
    assert answered["errors"] == listed.json()["errors"] == []
    assert [
        (row["model_catalog_id"], row["deploy_profile_path"]) for row in answered["deploy_profiles"]
    ] == [(entry["model_catalog_id"], entry["deploy_profile_path"]) for entry in entries]
    assert {row["model_catalog_id"] for row in answered["deploy_profiles"]} == {
        TEST_MODEL_CATALOG_ID
    }
    assert answered["deploy_profiles"] == [
        deploy_profile_overview_of(entry).model_dump(mode="json") for entry in entries
    ]
    # The list's filters and refusals, unchanged.
    assert filtered.is_error
    assert json.loads(_text_of(filtered))["status"] == 404
    # Paged: every profile on exactly one page, in the list's order, total on each.
    assert answered["next_cursor"] is None
    assert first_page["total"] == second_page["total"] == 3
    assert len(first_page["deploy_profiles"]) == 2 and first_page["next_cursor"]
    assert second_page["next_cursor"] is None
    assert first_page["deploy_profiles"] + second_page["deploy_profiles"] == answered[
        "deploy_profiles"
    ]
    assert unknown_cursor.is_error
    assert json.loads(_text_of(unknown_cursor))["status"] == 422


def test_the_overview_and_the_list_point_at_each_other() -> None:
    from control_plane.catalog import list_deploy_profiles, overview_deploy_profiles

    assert "/api/v1/model-catalog/deploy-profiles/overview" in (list_deploy_profiles.__doc__ or "")
    overview_description = overview_deploy_profiles.__doc__ or ""
    # "START HERE" is the MCP endpoint's own mark on every overview (test_mcp_endpoint),
    # so the docstring names where the full profile is instead.
    assert "/api/v1/model-catalog/deploy-profiles/detail" in overview_description
