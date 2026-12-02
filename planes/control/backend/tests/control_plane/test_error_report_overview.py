"""The error report overview (CLAUDE.md, overview methods).

POST /api/v1/error-reports/overview answers one short row per report, under the full
report's own field names, a page at a time; POST /api/v1/error-reports/get answers one
report in full. The overview's size per report is a budget a test holds, so a new field
on the full report never makes the agent's first answer grow.
"""

import json
import uuid
from datetime import UTC, datetime, timedelta
from typing import Any

from fastapi import status

from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.commands import (
    ErrorReportOverview,
    error_report_overview_of,
)
from control_plane.error_reports.domain import (
    CONTROL_PLANE_PLANE,
    INFERENCE_NODE_PLANE,
    ErrorReportPackageFileView,
    ErrorReportRecord,
    ErrorReportView,
    PackageLocation,
    PackageState,
    new_error_report_id,
)
from control_plane.error_reports.store import (
    insert_error_report,
    mark_available,
    record_package_files,
)
from control_plane.error_reports.support_text import build_support_text
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.test_mcp_endpoint import (  # noqa: F401 -- the fixture by name
    _mcp_client,
    _text_of,
    harness,
)

#: The most characters one report's overview row may take, as the MCP endpoint answers
#: it (compact JSON), for a report with a long context, many involved ids, a
#: package of many files and a long support text. Measured at 742; the full report of
#: the same failure answers 8,854 and its support text 8,118.
OVERVIEW_CHARACTERS_PER_REPORT_BUDGET = 850

_START = datetime(2026, 9, 6, 10, 0, tzinfo=UTC)


def _heavy_record(error_report_id: str, **overrides) -> ErrorReportRecord:
    """A replica that crash-looped: the engine's log, its command line, a GPU table, and
    the ids of everything it touched, as a real inference node report carries them."""
    occurred_at = overrides.pop("occurred_at", _START)
    fields: dict[str, Any] = dict(
        error_report_id=error_report_id,
        occurred_at=occurred_at,
        last_occurred_at=occurred_at + timedelta(minutes=7),
        occurrence_count=14,
        plane=INFERENCE_NODE_PLANE,
        inference_node_id=uuid.UUID(int=7),
        domain="inference-services",
        operation="replica-start",
        error=ErrorDetailView(
            code="inference-service-replica-container-exited",
            message=(
                "The inference container of replica ___probe___ exited with status 1 "
                "before it answered its health check: the engine ran out of GPU memory "
                "while loading the weights. Lower the context length or deploy on more "
                "GPUs."
            ),
            retryable=True,
            context={
                "log_output": "\n".join(f"___probe___ engine log line {i} " + "l" * 80 for i in range(40)),
                "command_line": "--model /models/___probe___ " + " ".join(f"--flag-{i} v" for i in range(60)),
                "gpu_table": "\n".join(f"GPU {i}: ___probe___ 96 GB, 95 GB used" for i in range(8)),
                "exit_status": "1",
            },
        ),
        exception_class_name="",
        source_file="inference_node/replicas.py",
        source_function="watch_replica",
        source_line=812,
        involved_object_ids={
            "inference_service_id": str(uuid.UUID(int=1)),
            "inference_service_replica_id": str(uuid.UUID(int=2)),
            "model_weight_id": str(uuid.UUID(int=3)),
            "model_image_id": str(uuid.UUID(int=4)),
            "deploy_profile_id": str(uuid.UUID(int=5)),
            "inference_node_id": str(uuid.UUID(int=7)),
        },
        correlation_id="___probe___-correlation",
        package_location=PackageLocation.INFERENCE_NODE,
        package_state=PackageState.AVAILABLE,
        package_size_bytes=2_400_000,
    )
    fields.update(overrides)
    return ErrorReportRecord(**fields)


_HEAVY_PACKAGE_FILES = [
    {
        "path": f"logs/container-{index}.log",
        "byte_size": 200_000 + index,
        "description": f"Log of container {index} of the replica, stdout and stderr",
    }
    for index in range(12)
]


def _answered_size(model) -> int:
    """The characters the MCP endpoint answers for one model: compact JSON."""
    return len(json.dumps(model.model_dump(mode="json"), separators=(",", ":"), ensure_ascii=False))


def test_an_overview_row_stays_within_its_budget_while_the_full_report_is_long() -> None:
    record = _heavy_record(new_error_report_id())
    full = ErrorReportView(
        **record.model_copy(
            update={
                "package_files": [
                    ErrorReportPackageFileView(**file) for file in _HEAVY_PACKAGE_FILES
                ]
            }
        ).model_dump()
    )
    support_text, _cropped = build_support_text(full, None, "On the inference node.")

    overview = error_report_overview_of(full)

    assert overview.error_code == full.error.code
    assert overview.error_message == full.error.message
    assert overview.package_state is PackageState.AVAILABLE
    assert _answered_size(overview) <= OVERVIEW_CHARACTERS_PER_REPORT_BUDGET, _answered_size(overview)
    # The list's entry alone is many times the row; the one-report read adds the support
    # text on top of it.
    assert _answered_size(full) > 8 * _answered_size(overview)
    assert len(support_text) > 2 * _answered_size(overview)


def test_every_overview_field_is_the_full_reports_field_or_names_its_source() -> None:
    """The overview renames nothing: a field either is the full report's own, or it is
    error.code or error.message under the name of that path."""
    derived_from_error = {"error_code", "error_message"}
    for name in ErrorReportOverview.model_fields:
        assert name in ErrorReportView.model_fields or name in derived_from_error, name
    for left_out in ("involved_object_ids", "package_files", "error", "support_text"):
        assert left_out not in ErrorReportOverview.model_fields


async def _seed(reports: list[ErrorReportRecord]) -> None:
    import control_plane.database as database_module

    await add_connected_inference_node(database_module.session_factory, uuid.UUID(int=7))
    async with database_module.session_factory() as session:
        for record in reports:
            await insert_error_report(session, record)
            await record_package_files(
                session,
                record.error_report_id,
                package_size_bytes=2_400_000,
                package_files=_HEAVY_PACKAGE_FILES,
            )
        await session.commit()


def _seven_reports() -> list[ErrorReportRecord]:
    """Seven reports an hour apart, two of them at one moment, of two planes and domains."""
    reports = []
    for index in range(7):
        moment = _START - timedelta(hours=min(index, 5))  # reports 5 and 6 share a moment
        plane_fields = (
            {}
            if index % 2
            else {
                "plane": CONTROL_PLANE_PLANE,
                "inference_node_id": None,
                "domain": "model-weights",
                "package_location": PackageLocation.CONTROL_PLANE,
                "package_state": PackageState.PENDING,
            }
        )
        reports.append(
            _heavy_record(new_error_report_id(), occurred_at=moment, **plane_fields)
        )
    return reports


async def test_paging_walks_every_report_once_in_list_order_with_the_lists_filters(
    harness,  # noqa: F811
) -> None:
    _main, browser = harness
    reports = _seven_reports()
    await _seed(reports)
    import control_plane.database as database_module

    async with database_module.session_factory() as session:
        await mark_available(
            session, reports[0].error_report_id, package_size_bytes=1, package_files=[]
        )
        await session.commit()

    listed = await browser.post("/api/v1/error-reports/list", json={"page_size": 200})
    assert listed.status_code == status.HTTP_200_OK, listed.text
    listed_ids = [report["error_report_id"] for report in listed.json()["error_reports"]]

    walked: list[str] = []
    cursor = None
    pages = 0
    while True:
        body = {"limit": 2} | ({"cursor": cursor} if cursor else {})
        page = await browser.post("/api/v1/error-reports/overview", json=body)
        assert page.status_code == status.HTTP_200_OK, page.text
        answer = page.json()
        assert answer["total"] == 7
        assert len(answer["error_reports"]) <= 2
        walked += [row["error_report_id"] for row in answer["error_reports"]]
        pages += 1
        cursor = answer["next_cursor"]
        if cursor is None:
            break
    assert pages == 4
    assert len(walked) == len(set(walked)) == 7
    # The list's order is newest first; the overview breaks a tie of one moment by id.
    assert walked[:5] == listed_ids[:5]
    assert set(walked[5:]) == set(listed_ids[5:])
    assert walked[5:] == sorted(walked[5:], reverse=True)

    # Every row is the projection of the list's entry of the same report.
    first = (await browser.post("/api/v1/error-reports/overview", json={})).json()
    listed_by_id = {entry["error_report_id"]: entry for entry in listed.json()["error_reports"]}
    for row in first["error_reports"]:
        projected = error_report_overview_of(
            ErrorReportView.model_validate_json(json.dumps(listed_by_id[row["error_report_id"]]))
        )
        assert row == projected.model_dump(mode="json")

    for filters in (
        {"plane": CONTROL_PLANE_PLANE},
        {"domain": "inference-services"},
        {"inference_node_id": str(uuid.UUID(int=7))},
        {"error_code": "inference-service-replica-container-exited"},
        {"inference_service_id": str(uuid.UUID(int=1))},
        {"crashes_only": True},
        {"occurred_after": (_START - timedelta(hours=3)).isoformat()},
        {
            "occurred_after": (_START - timedelta(hours=5)).isoformat(),
            "occurred_before": _START.isoformat(),
        },
    ):
        from_list = await browser.post(
            "/api/v1/error-reports/list", json=filters | {"page_size": 200}
        )
        from_overview = await browser.post(
            "/api/v1/error-reports/overview", json=filters | {"limit": 500}
        )
        assert from_overview.status_code == status.HTTP_200_OK, from_overview.text
        list_ids = {entry["error_report_id"] for entry in from_list.json()["error_reports"]}
        overview_rows = from_overview.json()["error_reports"]
        assert {row["error_report_id"] for row in overview_rows} == list_ids, filters
        assert from_overview.json()["total"] == len(list_ids), filters
        assert from_overview.json()["next_cursor"] is None

    unknown = await browser.post(
        "/api/v1/error-reports/overview", json={"cursor": new_error_report_id()}
    )
    assert unknown.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "names no error report" in unknown.json()["detail"]
    too_many = await browser.post("/api/v1/error-reports/overview", json={"limit": 501})
    assert too_many.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT


async def test_overview_and_get_answer_the_same_report_over_mcp(harness) -> None:  # noqa: F811
    main, browser = harness
    # An administrator's key: reading error reports is an administrator capability.
    created_key = await browser.post(
        "/api/v1/control-plane/api-keys/create", json={"name": "admin-agent"}
    )
    assert created_key.status_code == status.HTTP_201_CREATED, created_key.text
    reports = _seven_reports()
    await _seed(reports)

    async with _mcp_client(main, created_key.json()["key"]) as client:
        overview = await client.call_tool(
            "error_reports_read", {"operation": "overview", "arguments": {"limit": 3}}
        )
        assert not overview.is_error, _text_of(overview)
        rows = json.loads(_text_of(overview))
        got = await client.call_tool(
            "error_reports_read",
            {
                "operation": "get",
                "arguments": {"error_report_id": rows["error_reports"][0]["error_report_id"]},
            },
        )
        older = await client.call_tool(
            "error_reports_read",
            {"operation": "overview", "arguments": {"limit": 3, "cursor": rows["next_cursor"]}},
        )

    assert rows["total"] == 7
    assert len(rows["error_reports"]) == 3
    assert rows["error_reports"][0]["error_report_id"] == reports[0].error_report_id
    assert not got.is_error, _text_of(got)
    full = json.loads(_text_of(got))
    assert full["error_report"]["error_report_id"] == reports[0].error_report_id
    assert full["error_report"]["error"]["code"] == rows["error_reports"][0]["error_code"]
    assert not older.is_error, _text_of(older)
    # Reports 5 and 6 share a moment; the later id (6, a UUIDv7) comes first.
    assert [row["error_report_id"] for row in json.loads(_text_of(older))["error_reports"]] == [
        reports[3].error_report_id,
        reports[4].error_report_id,
        reports[6].error_report_id,
    ]
