"""The error report reads made for agents (``control_plane.error_reports.agent_reads``):
the overview counts one failure's reports as one row, the search answers single reports,
both state what the list states, and their default answers stay short.
"""

import json
import uuid
from datetime import UTC, datetime, timedelta
from typing import Any

from fastapi import status

from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.agent_reads import (
    OVERVIEW_DEFAULT_LIMIT,
    SEARCH_DEFAULT_LIMIT,
    FailureOverviewResponse,
    SearchErrorReportsResponse,
    error_report_detail,
    error_report_search_row,
    failures_of,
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
    ErrorReportFailureFacts,
    insert_error_report,
    record_package_files,
)
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.test_mcp_endpoint import (  # noqa: F401 -- the fixture by name
    MAXIMUM_DEFAULT_ANSWER_CHARACTERS,
    _mcp_client,
    _text_of,
    harness,
)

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


def _view_of(record: ErrorReportRecord) -> ErrorReportView:
    files = [ErrorReportPackageFileView(**file) for file in _HEAVY_PACKAGE_FILES]
    return ErrorReportView(**record.model_copy(update={"package_files": files}).model_dump())


def _facts(record: ErrorReportRecord, **overrides) -> ErrorReportFailureFacts:
    fields = {
        name: getattr(record, name)
        for name in ErrorReportFailureFacts.model_fields
        if name not in ("error_code", "error_message")
    }
    fields |= {"error_code": record.error.code, "error_message": record.error.message}
    return ErrorReportFailureFacts(**(fields | overrides))


def test_the_default_answers_stay_short_with_heavy_reports() -> None:
    long_message = "The inference container ___probe___ failed: " + "m" * 4000
    long_operation = "POST /api/v1/inference-services/" + "o" * 60
    heavy = _heavy_record(new_error_report_id(), operation=long_operation)
    heavy = heavy.model_copy(
        update={"error": heavy.error.model_copy(update={"message": long_message})}
    )
    search = SearchErrorReportsResponse(
        error_reports=[error_report_search_row(_view_of(heavy))] * SEARCH_DEFAULT_LIMIT,
        total=5000,
        next_cursor=uuid.UUID(int=9),
    )
    overview = FailureOverviewResponse(
        failures=failures_of([_facts(heavy)]) * OVERVIEW_DEFAULT_LIMIT,
        total=5000,
        report_count=5000,
        older_reports_not_counted=False,
    )
    assert _answered_size(overview) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS
    assert _answered_size(search) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS
    assert search.error_reports[0].error_message.endswith("…")


def test_a_search_row_states_the_facts_of_the_full_report() -> None:
    full = _view_of(_heavy_record(new_error_report_id()))
    row = error_report_search_row(full).model_dump()
    assert row.pop("error_code") == full.error.code
    assert row.pop("error_message") == full.error.message
    assert row == {name: getattr(full, name) for name in row}


def test_a_detail_states_the_facts_of_the_full_report_and_names_what_it_shortened() -> None:
    full = _view_of(_heavy_record(new_error_report_id()))
    trace = "\n".join(f"  frame {index}" for index in range(400))
    detail = error_report_detail(full, trace, None)
    answered = detail.model_dump()
    same = set(type(full).model_fields) & set(answered) - {"involved_object_ids"}
    assert {name: answered[name] for name in same} == {name: getattr(full, name) for name in same}
    assert detail.involved_object_ids.items() >= full.involved_object_ids.items()
    assert (detail.error_code, detail.retryable) == (full.error.code, full.error.retryable)
    assert detail.package_file_count == len(full.package_files)

    assert set(detail.context) == set(full.error.context)
    whole = {"error_message": full.error.message, "stack_trace": trace, **full.error.context}
    shown = {"error_message": detail.error_message, "stack_trace": detail.stack_trace, **detail.context}
    assert detail.shortened_texts == {
        name: len(text) for name, text in whole.items() if shown[name] != text
    }
    # A log and a trace keep their end, where the cause is.
    assert detail.context["log_output"].endswith(full.error.context["log_output"][-500:])
    assert detail.stack_trace is not None and detail.stack_trace.endswith("frame 399")

    for name, text in whole.items():
        asked = error_report_detail(full, trace, None, whole_text=name)
        answers = {"error_message": asked.error_message, "stack_trace": asked.stack_trace, **asked.context}
        assert answers[name] == text and name not in asked.shortened_texts
    assert detail.support_text is None
    support = error_report_detail(full, trace, None, whole_text="support_text").support_text
    assert support is not None and full.error_report_id in support


def test_a_detail_stays_short_with_every_text_at_its_longest() -> None:
    heavy = _heavy_record(new_error_report_id())
    context = {f"evidence_{index}": "e" * 2000 for index in range(20)} | {"log_output": "l" * 10_000}
    error = heavy.error.model_copy(update={"message": "m" * 5000, "context": context})
    detail = error_report_detail(_view_of(heavy.model_copy(update={"error": error})), "t" * 5000, None)
    assert _answered_size(detail) <= MAXIMUM_DEFAULT_ANSWER_CHARACTERS
    assert len(detail.shortened_texts) == 23


def test_reports_that_differ_only_in_ids_and_numbers_are_one_failure() -> None:
    record = _heavy_record(new_error_report_id())
    first, second, other = (
        _facts(
            record,
            error_report_id=new_error_report_id(),
            occurred_at=_START - timedelta(hours=index),
            last_occurred_at=_START - timedelta(hours=index) + timedelta(minutes=index),
            occurrence_count=index + 1,
            error_message=message,
        )
        for index, message in enumerate(
            (
                f"Replica {uuid.UUID(int=1)} gave no answer within 250 ms.",
                f"Replica {uuid.uuid4()} gave no answer within 900 ms.",
                "Replica ___probe___ refused the connection.",
            )
        )
    )
    failures = failures_of([first, second, other])
    assert [failure.report_count for failure in failures] == [2, 1]
    assert failures[0].occurrence_count == 3
    assert failures[0].newest_error_report_id == first.error_report_id
    assert failures[0].error_message == first.error_message
    assert failures[0].first_occurred_at == second.occurred_at
    assert failures[0].last_occurred_at == first.last_occurred_at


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


async def test_the_search_pages_every_report_the_list_answers_and_the_overview_counts_them(
    harness,  # noqa: F811
) -> None:
    _main, browser = harness
    await _seed(_seven_reports())

    async def answer(method: str, body: dict) -> dict:
        response = await browser.post(f"/api/v1/error-reports/{method}", json=body)
        assert response.status_code == status.HTTP_200_OK, response.text
        return response.json()

    for filters in (
        {},
        {"plane": CONTROL_PLANE_PLANE},
        {"domain": "inference-services"},
        {"inference_node_id": str(uuid.UUID(int=7))},
        {"error_code": "inference-service-replica-container-exited"},
        {"inference_service_id": str(uuid.UUID(int=1))},
        {"crashes_only": True},
        {
            "occurred_after": (_START - timedelta(hours=5)).isoformat(),
            "occurred_before": _START.isoformat(),
        },
    ):
        listed = (await answer("list", filters | {"page_size": 200}))["error_reports"]
        walked: list[dict] = []
        cursor = None
        while True:
            page = await answer("search", filters | {"limit": 2, "cursor": cursor})
            assert page["total"] == len(listed), filters
            assert len(page["error_reports"]) <= 2
            walked += page["error_reports"]
            cursor = page["next_cursor"]
            if cursor is None:
                break
        projected = {
            entry["error_report_id"]: error_report_search_row(
                ErrorReportView.model_validate_json(json.dumps(entry))
            ).model_dump(mode="json")
            for entry in listed
        }
        assert len(walked) == len(listed), filters
        assert {row["error_report_id"]: row for row in walked} == projected, filters

        overview = await answer("overview", filters)
        assert overview["report_count"] == len(listed), filters
        assert sum(each["report_count"] for each in overview["failures"]) == len(listed)
        assert sum(each["occurrence_count"] for each in overview["failures"]) == sum(
            entry["occurrence_count"] for entry in listed
        )
        assert overview["older_reports_not_counted"] is False

    # Three reports of the inference node, four of the control plane, one message.
    failures = (await answer("overview", {"sort_by": "occurrence_count"}))["failures"]
    assert [each["report_count"] for each in failures] == [4, 3]

    # Every word of a query, in the code, the message, the operation or the domain.
    for query, expected in (("GPU memory", 7), ("container-exited weights", 7),
                            ("gpu model-weights", 4), ("100%", 0), ("___none___", 0)):
        assert (await answer("search", {"query": query}))["total"] == expected, query
        assert (await answer("overview", {"query": query}))["report_count"] == expected, query

    unknown = await browser.post(
        "/api/v1/error-reports/search", json={"cursor": new_error_report_id()}
    )
    assert unknown.status_code == status.HTTP_422_UNPROCESSABLE_CONTENT
    assert "names no error report" in unknown.json()["detail"]


async def test_an_agent_goes_from_the_overview_to_the_reports_to_one(harness) -> None:  # noqa: F811
    main, browser = harness
    # An administrator's key: reading error reports is an administrator capability.
    created_key = await browser.post(
        "/api/v1/control-plane/api-keys/create", json={"name": "admin-agent"}
    )
    assert created_key.status_code == status.HTTP_201_CREATED, created_key.text
    await _seed(_seven_reports())

    async with _mcp_client(main, created_key.json()["key"]) as client:

        async def call(operation: str, arguments: dict) -> dict:
            result = await client.call_tool(
                "error_reports_read", {"operation": operation, "arguments": arguments}
            )
            assert not result.is_error, _text_of(result)
            return json.loads(_text_of(result))

        failure = (await call("overview", {}))["failures"][0]
        found = await call("search", {name: failure[name] for name in ("domain", "error_code")})
        one = {"error_report_id": failure["newest_error_report_id"]}
        detail = await call("detail", one)
        whole = await call("detail", one | {"whole_text": "log_output"})
        refused = await client.call_tool(
            "error_reports_read", {"operation": "detail", "arguments": one | {"whole_text": "___none___"}}
        )
        replaced = await client.call_tool("error_reports_read", {"operation": "get", "arguments": one})
        listed = await client.call_tool("error_reports_read", {"operation": "list"})

    assert found["total"] == failure["report_count"]
    assert found["error_reports"][0]["error_report_id"] == failure["newest_error_report_id"]
    assert detail["error_code"] == failure["error_code"]
    assert len(whole["context"]["log_output"]) == detail["shortened_texts"]["log_output"]
    assert "log_output" not in whole["shortened_texts"]
    assert refused.is_error and "support_text" in _text_of(refused)
    assert replaced.is_error and "detail" in _text_of(replaced)
    assert listed.is_error and "search" in _text_of(listed)
