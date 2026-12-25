"""The deploy profile search agents call (``control_plane.deploy_profile_search``): it
states the list's facts, finds what a filter over the list finds, and stays short."""

import json

import pytest

from control_plane.deploy_profile_rows import DeployProfileListRow, deploy_profile_list_row
from control_plane.deploy_profile_search import (
    DEPLOY_PROFILE_SEARCH_DEFAULT_LIMIT,
    DeployProfileSearchResponse,
    UnknownFilterValueError,
    deploy_profile_search_row,
    matching_deploy_profiles,
)
from tests.control_plane.test_deploy_profile_reads import checked_in_entries  # noqa: F401
from tests.control_plane.test_mcp_endpoint import MAXIMUM_DEFAULT_ANSWER_CHARACTERS


@pytest.fixture
def rows(checked_in_entries) -> list[DeployProfileListRow]:  # noqa: F811
    return [deploy_profile_list_row(entry) for entry in checked_in_entries]


def _paths(rows: list[DeployProfileListRow]) -> list[str]:
    return [row.deploy_profile_path for row in rows]


def test_a_search_row_states_the_facts_of_the_lists_row(rows) -> None:
    for row in rows:
        listed = row.model_dump(mode="json")
        found = deploy_profile_search_row(row).model_dump(mode="json")
        figures = found.pop("figures")
        assert found.pop("display_name") == listed["display"]["name"]
        assert found.pop("display_maturity") == listed["display"]["maturity"]
        assert found.pop("license_expression") == (listed["license"] or {}).get("expression")
        assert found == {name: listed[name] for name in found}
        assert figures == {name: listed[name] for name in figures}
        assert None not in figures.values()


def test_the_default_answer_stays_short_with_heavy_rows(rows) -> None:
    """Every row with a long path, a long license and every kind of model's figures that
    one profile measures."""
    heavy = [
        row.model_copy(
            update={
                "deploy_profile_path": f"nvidia-rtx-pro-6000-blackwell/{'m' * 40}-{index:03}",
                "context_length": 1_048_576,
                "tps_decode": 348.4320557491289,
                "tps_prefill": 12345.67890123456,
            }
        )
        for index, row in enumerate(rows)
    ]
    page = heavy[:DEPLOY_PROFILE_SEARCH_DEFAULT_LIMIT]
    answer = DeployProfileSearchResponse(
        deploy_profiles=[deploy_profile_search_row(row) for row in page],
        total=len(heavy),
        next_cursor=f"{page[-1].model_catalog_id}:{page[-1].deploy_profile_path}",
        catalogs_not_current={},
        unreadable_deploy_profile_paths=[],
    ).model_dump(mode="json")
    length = len(json.dumps(answer, separators=(",", ":"), ensure_ascii=False))
    assert length <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS


def test_every_filter_must_match(rows) -> None:
    assert matching_deploy_profiles(rows) == rows
    found = matching_deploy_profiles(
        rows, gpu_product="RTX PRO 6000", gpu_count=1, input_modalities=["image"], capabilities=["tools"], min_context_length=100_000
    )
    assert found and _paths(found) == [
        row.deploy_profile_path
        for row in rows
        if "nvidia-rtx-pro-6000-blackwell" in row.tested_on
        and row.gpu_count == 1
        and "tools" in row.capabilities
        and "image" in row.input_modalities
        and (row.context_length or 0) >= 100_000
    ]
    assert "rtx6k/gpt-oss-120b" in _paths(matching_deploy_profiles(rows, query="GPT OSS 120b"))
    assert matching_deploy_profiles(rows, query="___probe___") == []


def test_a_license_matches_by_its_id_not_by_a_part_of_it(rows) -> None:
    def licensed(expression: str) -> DeployProfileListRow:
        license = {"expression": expression, "name": "___probe___", "url": None}
        return DeployProfileListRow.model_validate(
            {**rows[0].model_dump(), "deploy_profile_path": expression, "license": license}
        )

    every = [licensed("MIT"), licensed("LicenseRef-Modified-MIT"), licensed("MIT AND CC-BY-4.0")]
    assert _paths(matching_deploy_profiles(every, license="mit")) == ["MIT", "MIT AND CC-BY-4.0"]


def test_a_value_no_profile_has_is_refused_with_the_known_ones(rows) -> None:
    with pytest.raises(UnknownFilterValueError, match="nvidia-rtx-pro-6000-blackwell"):
        matching_deploy_profiles(rows, gpu_product="___probe___")
    with pytest.raises(UnknownFilterValueError, match="Apache-2.0"):
        matching_deploy_profiles(rows, license="___probe___")


def test_the_best_comes_first_and_the_unmeasured_last(rows) -> None:
    def measured(name: str, decode: float | None, latency: float | None) -> DeployProfileListRow:
        return rows[0].model_copy(
            update={
                "deploy_profile_path": name,
                "tps_decode": decode,
                "embedding_query_latency_seconds": latency,
            }
        )

    every = [measured("none", None, None), measured("slow", 10.0, 0.9), measured("fast", 90.0, 0.1)]
    assert _paths(matching_deploy_profiles(every, sort_by="tps_decode")) == ["fast", "slow", "none"]
    # A latency is best when it is smallest.
    assert _paths(matching_deploy_profiles(every, sort_by="embedding_query_latency_seconds")) == ["fast", "slow", "none"]


def test_reading_images_and_making_them_are_two_filters(rows) -> None:
    def model(name: str, inputs: list[str], outputs: list[str]) -> DeployProfileListRow:
        return rows[0].model_copy(
            update={"deploy_profile_path": name, "input_modalities": inputs, "output_modalities": outputs}
        )

    every = [
        model("reads", ["text", "image"], ["text"]),
        model("makes", ["text"], ["image"]),
        model("edits", ["text", "image"], ["image"]),
    ]
    assert _paths(matching_deploy_profiles(every, input_modalities=["image"])) == ["reads", "edits"]
    assert _paths(matching_deploy_profiles(every, output_modalities=["image"])) == ["makes", "edits"]
    assert _paths(
        matching_deploy_profiles(every, input_modalities=["image"], output_modalities=["image"])
    ) == ["edits"]


def test_a_query_finds_a_capability_the_name_does_not_say(rows) -> None:
    embedder = rows[0].model_copy(
        update={"deploy_profile_path": "node-a/___probe___", "capabilities": ["embeddings"]}
    )
    assert _paths(matching_deploy_profiles([embedder, rows[0]], query="embedding")) == ["node-a/___probe___"]
