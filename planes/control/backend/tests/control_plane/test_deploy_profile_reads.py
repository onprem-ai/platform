"""The deploy profile reads (CLAUDE.md, "a list answers short rows, one record is its
own read"; docs/proposals/model-catalog-built-state.md, "The reads").

GET .../deploy-profiles/list answers one short row per profile, under the built listing
entry's own field names; GET .../deploy-profiles/get answers one profile's record; GET
.../deploy-profiles/<kind>-benchmarks/get answers one benchmark file in full. The row's
size is a budget a test holds, so a new field on the entry never makes every page's and
every agent's first read grow.
"""

import json
import shutil
from pathlib import Path

import pytest

from control_plane.catalog import _indexed_deploy_profiles
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.deploy_profile_rows import DeployProfileListRow, deploy_profile_list_row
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

#: The most characters one profile's list row may take, as the MCP endpoint answers it
#: (compact JSON). The heaviest of the 64 checked-in profiles' rows measured 2,338
#: (most of it the card's description); a profile with production-sized benchmarks
#: answers the same row: the entry grows, the row does not.
LIST_ROW_CHARACTERS_BUDGET = 2600

#: How many times longer a production-sized entry (benchmarks added) is than its row,
#: at least.
FULL_ENTRY_TO_ROW_RATIO_WITH_BENCHMARKS = 3

#: The row's fields derived from a part of the entry too long for a row, and the
#: entry's path of the file each names.
SHOWN_FILE_FIELDS = {
    "shown_benchmark_file": ("benchmarks", "shown_benchmark_path"),
    "shown_embedding_benchmark_file": ("embedding_benchmarks", "shown_embedding_benchmark_path"),
    "shown_ocr_benchmark_file": ("ocr_benchmarks", "shown_ocr_benchmark_path"),
    "shown_decision_benchmark_file": ("decision_benchmarks", "shown_decision_benchmark_path"),
}

PROFILE = "rtx6k/gpt-oss-120b"
AGENTIC_FIXTURE = (
    Path(__file__).parent.parent / "fixtures" / "agentic-benchmarks" / "2026-11-27-2122Z-agentbench-coding.yaml"
)


def _answer_of(result) -> dict:
    """The JSON an MCP tool result answers; a long answer is followed by a hint on
    selecting fields, which is not part of it."""
    answer, _end = json.JSONDecoder().raw_decode(_text_of(result))
    return answer


def _answered_size(value) -> int:
    """The characters the MCP endpoint answers for one value: compact JSON."""
    if isinstance(value, DeployProfileListRow):
        value = value.model_dump(mode="json")
    return len(json.dumps(value, separators=(",", ":"), ensure_ascii=False))


def _production_sized_benchmarks() -> list[dict]:
    """Benchmark entries of the size a production profile's entry carries: the part the
    row leaves out."""
    return [
        {
            "path": f"benchmarks/2026-11-0{index}-1200Z-___probe___.yaml",
            "measured_on": f"2026-11-0{index}T12:00:00Z",
            "subject": {"hardware": {"gpu": {"product": "nvidia-rtx-pro-6000-blackwell", "count": 1}}},
            "peak_rates": {
                "single_user_decode": {"tokens_per_second": 180.5, "workload": "chat"},
                "single_user_prefill": {"tokens_per_second": 9000.25, "workload": "rag"},
            },
            "results": [
                {
                    "workload": name,
                    "levels": [
                        {"concurrency": concurrency, "tokens_per_second": 100.0 * concurrency}
                        for concurrency in (1, 2, 4, 8, 16, 32, 64, 128)
                    ],
                }
                for name in ("chat", "rag", "mixed-load", "max-prefill")
            ],
        }
        for index in range(1, 4)
    ]


@pytest.fixture(scope="module")
def checked_in_entries(tmp_path_factory: pytest.TempPathFactory) -> list[dict]:
    """Every checked-in deploy profile, as the built state lists its entries."""
    import asyncio

    async def read() -> list[dict]:
        engine, sessions = await create_sqlite_sessions(tmp_path_factory.mktemp("rows") / "catalog.sqlite")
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


def test_a_list_row_stays_within_its_budget_while_the_entry_is_long(checked_in_entries) -> None:
    assert len(checked_in_entries) >= 60
    sizes = {entry["deploy_profile_path"]: _answered_size(deploy_profile_list_row(entry)) for entry in checked_in_entries}
    heaviest = max(sizes, key=sizes.__getitem__)
    assert sizes[heaviest] <= LIST_ROW_CHARACTERS_BUDGET, (heaviest, sizes[heaviest])

    # A production-sized entry: the heaviest checked-in one with benchmarks added.
    heaviest_entry = next(entry for entry in checked_in_entries if entry["deploy_profile_path"] == heaviest)
    with_benchmarks = {**heaviest_entry, "benchmarks": _production_sized_benchmarks()}
    row = deploy_profile_list_row(with_benchmarks)
    assert row == deploy_profile_list_row(heaviest_entry)
    assert _answered_size(row) <= LIST_ROW_CHARACTERS_BUDGET
    assert _answered_size(with_benchmarks) > FULL_ENTRY_TO_ROW_RATIO_WITH_BENCHMARKS * _answered_size(row), (
        _answered_size(with_benchmarks),
        _answered_size(row),
    )


def test_every_row_field_is_the_entrys_own_or_names_its_shown_file(checked_in_entries) -> None:
    """The row renames nothing: a field is the entry's own, with the same value, or the
    short entry of the file the entry names as shown for its kind."""
    for entry in checked_in_entries:
        row = deploy_profile_list_row(entry).model_dump(mode="json")
        for name, value in row.items():
            if name in SHOWN_FILE_FIELDS:
                array_key, shown_key = SHOWN_FILE_FIELDS[name]
                assert (value is None) == (entry.get(shown_key) is None), (entry["deploy_profile_path"], name)
                if value is not None:
                    assert value["path"] == entry[shown_key]
                    assert value["path"] in {listed["path"] for listed in entry[array_key]}
            else:
                assert name in entry, (entry["deploy_profile_path"], name)
                assert value == entry[name], (entry["deploy_profile_path"], name)


def _catalog_with_benchmarks(tmp_path: Path) -> Path:
    """Three checked-in profiles, one of them with a performance and an agentic
    benchmark file."""
    from tests.control_plane.test_replica_benchmarks import benchmark_run_from_job, finished_lines, job, target

    catalog_directory = tmp_path / "catalog"
    for name in ("gpt-oss-120b", "pp-ocrv6", "minimax-h3-fp8"):
        shutil.copytree(DEPLOY_PROFILE_FIXTURES / "rtx6k" / name, catalog_directory / "rtx6k" / name)
    benchmarks = catalog_directory / PROFILE / "benchmarks"
    benchmarks.mkdir(parents=True, exist_ok=True)
    performance = benchmark_run_from_job(job(finished_lines()), target()).benchmark_file
    assert performance is not None
    (benchmarks / "2026-11-08-1000Z-llmperfbench.yaml").write_text(performance, encoding="utf-8")
    shutil.copy(AGENTIC_FIXTURE, benchmarks / AGENTIC_FIXTURE.name)
    return catalog_directory


async def test_the_list_the_record_and_a_benchmark_file_answer_over_mcp(
    harness,  # noqa: F811
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    main, browser = harness
    import control_plane.database as database_module

    object_store = MemoryDocumentObjectStore()
    monkeypatch.setattr(main.fastapi_app.state, "document_object_store", object_store, raising=False)
    await import_test_catalog(database_module.session_factory, object_store, _catalog_with_benchmarks(tmp_path))
    control_plane_api_key = await _create_control_plane_api_key(main)

    async def call(operation: str, arguments: dict | None = None):
        return await client.call_tool(
            "model_catalog_read", {"operation": operation, **({"arguments": arguments} if arguments else {})}
        )

    async with _mcp_client(main, control_plane_api_key) as client:
        replaced = await call("deploy_profiles_list")
        searched = json.loads(_text_of(await call("deploy_profiles_search", {"query": "gpt oss"})))
        by_capabilities = json.loads(
            _text_of(await call("deploy_profiles_search", {"capabilities": ["tools", "tools"], "limit": 1}))
        )
        unknown_product = await call("deploy_profiles_search", {"gpu_product": "___probe___"})
        record = await call(
            "deploy_profiles_get", {"model_catalog_id": TEST_MODEL_CATALOG_ID, "deploy_profile_path": PROFILE}
        )
        record_answer = json.loads(_text_of(record))
        performance_entry = next(
            each for each in record_answer["benchmark_files"] if each["kind"] == "performance"
        )
        agentic_entry = next(each for each in record_answer["benchmark_files"] if each["kind"] == "agentic")
        performance = await call(
            "deploy_profiles_performance_benchmarks_get",
            {
                "model_catalog_id": TEST_MODEL_CATALOG_ID,
                "deploy_profile_path": PROFILE,
                "path": performance_entry["path"],
            },
        )
        agentic = await call(
            "deploy_profiles_agentic_benchmarks_get",
            {"model_catalog_id": TEST_MODEL_CATALOG_ID, "deploy_profile_path": PROFILE, "path": agentic_entry["path"]},
        )
        wrong_kind = await call(
            "deploy_profiles_ocr_benchmarks_get",
            {
                "model_catalog_id": TEST_MODEL_CATALOG_ID,
                "deploy_profile_path": PROFILE,
                "path": performance_entry["path"],
            },
        )
    list_path = "/api/v1/model-catalog/deploy-profiles/list"
    listed = await browser.get(list_path)
    first_page = (await browser.get(list_path, params={"limit": 2})).json()
    second_page = (
        await browser.get(list_path, params={"limit": 2, "cursor": first_page["next_cursor"]})
    ).json()
    unknown_cursor = await browser.get(list_path, params={"cursor": "___probe___"})
    document = await browser.get(
        "/api/v1/model-catalog/deploy-profiles/document/get",
        params={"model_catalog_id": TEST_MODEL_CATALOG_ID, "deploy_profile_path": PROFILE},
    )

    assert listed.status_code == 200, listed.text
    answered = listed.json()
    assert answered["total"] == 3 and answered["next_cursor"] is None
    assert [status["status"] for status in answered["catalogs"]] == ["current"]
    rows = {row["deploy_profile_path"]: row for row in answered["deploy_profiles"]}
    # The row names the file its card figures come from, never the file itself.
    assert rows[PROFILE]["shown_benchmark_file"]["path"] == performance_entry["path"]
    assert "benchmarks" not in rows[PROFILE] and "agentic_benchmarks" not in rows[PROFILE]
    # Paged: every profile on exactly one page, in the list's order, total on each.
    assert first_page["total"] == second_page["total"] == 3
    assert len(first_page["deploy_profiles"]) == 2 and first_page["next_cursor"]
    assert second_page["next_cursor"] is None
    assert first_page["deploy_profiles"] + second_page["deploy_profiles"] == answered["deploy_profiles"]
    assert unknown_cursor.status_code == 422

    # Agents search instead: the same facts, and the list names its replacement.
    assert replaced.is_error and "deploy_profiles_search" in _text_of(replaced)
    assert searched["total"] == 1 and searched["next_cursor"] is None
    assert searched["catalogs_not_current"] == {}
    assert searched["unreadable_deploy_profile_paths"] == []
    assert searched["deploy_profiles"][0]["deploy_profile_path"] == PROFILE
    assert searched["deploy_profiles"][0]["figures"]["tps_decode"] == rows[PROFILE]["tps_decode"]
    assert by_capabilities["total"] == sum("tools" in row["capabilities"] for row in rows.values())
    assert unknown_product.is_error
    assert "nvidia-rtx-pro-6000-blackwell" in _text_of(unknown_product)

    # The record: the row's fields unchanged, every file in short, the stored check.
    assert not record.is_error, _text_of(record)
    assert {name: record_answer[name] for name in rows[PROFILE]} == rows[PROFILE]
    assert {each["kind"] for each in record_answer["benchmark_files"]} == {"performance", "agentic"}
    assert record_answer["sources"] and "sources" not in rows[PROFILE]
    assert performance_entry["gpu_product"] == "nvidia-rtx-pro-6000-blackwell"
    assert record_answer["stored_check_result"]["deploy_profile_path"] == PROFILE
    assert record_answer["built_from_revision_id"] == answered["catalogs"][0]["rows_from_revision_id"]
    assert record_answer["shown_agentic_results_by_suite"]

    # One file in full: the file as written and the figures computed from it, apart.
    assert not performance.is_error, _text_of(performance)
    performance_answer = json.loads(_text_of(performance))
    assert performance_answer["path"] == performance_entry["path"]
    assert performance_answer["benchmark"]["measured_on"] == performance_entry["measured_on"]
    assert "peak_rates" not in performance_answer["benchmark"]
    assert performance_answer["computed_figures"]["single_user_decode"] is not None
    assert not agentic.is_error, _text_of(agentic)
    assert _answer_of(agentic)["benchmark"]["results"]
    # A path named under another kind answers 404 with where to look.
    assert wrong_kind.is_error
    refusal = json.loads(_text_of(wrong_kind))
    assert refusal["status"] == 404 and "benchmark_files" in refusal["detail"]

    # The profile's own document, renamed from detail.
    assert document.status_code == 200, document.text
    assert document.json()["deploy_profile"]["api"]


def test_the_reads_point_at_each_other() -> None:
    from control_plane.deploy_profile_checks.routes import check_deploy_profile
    from control_plane.deploy_profile_reads import get_deploy_profile, list_deploy_profiles

    assert "/api/v1/model-catalog/deploy-profiles/get" in (list_deploy_profiles.__doc__ or "")
    record_description = get_deploy_profile.__doc__ or ""
    assert "-benchmarks/get" in record_description
    assert "deploy-profiles/document/get" in record_description
    assert "deploy-profiles/check" in record_description
    check_description = check_deploy_profile.__doc__ or ""
    assert "stored_check_result" in check_description and "does not replace it" in check_description
