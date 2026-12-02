"""`POST /api/v1/error-reports/retrieve-package` (docs/architecture/error-reports.md, "Retrieving a package")."""

import uuid
from collections.abc import AsyncIterator
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest

from control_plane.error_reports.domain import (
    PackageLocation,
    PackageState,
    new_error_report_id,
)
from control_plane.error_reports.store import (
    get_error_report_record,
    insert_error_report,
    mark_evicted,
    mark_partial,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb

from tests.control_plane.file_transfer_test_support import (
    FileTransferHarness,
    build_harness,
    node_report,
)


@pytest.fixture
async def retrieval(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[FileTransferHarness]:
    async for harness in build_harness(tmp_path, monkeypatch):
        yield harness


@pytest.fixture
async def retrieval_with_disconnected_node(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[FileTransferHarness]:
    async for harness in build_harness(tmp_path, monkeypatch, connected=False):
        yield harness


@pytest.fixture
async def retrieval_with_send_failure(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> AsyncIterator[FileTransferHarness]:
    async for harness in build_harness(tmp_path, monkeypatch, send_succeeds=False):
        yield harness


async def test_retrieve_package_moves_the_row_and_asks_the_node(
    retrieval: FileTransferHarness,
) -> None:
    response = await retrieval.client.post(
        "/api/v1/error-reports/retrieve-package",
        json={"error_report_id": retrieval.node_error_report_id},
    )

    assert response.status_code == 202
    body = response.json()
    assert uuid.UUID(body["file_transfer_id"])
    assert body["error_report_id"] == retrieval.node_error_report_id
    assert body["resource_name"] == (
        f"inference-nodes/{retrieval.inference_node_id}/error-reports/"
        f"{retrieval.node_error_report_id}/package.zip"
    )

    async with retrieval.sessions() as session:
        record = await get_error_report_record(session, retrieval.node_error_report_id)
    assert record.package_state is PackageState.RETRIEVING
    assert record.package_location is PackageLocation.INFERENCE_NODE

    inference_node_id, file_transfer_request = retrieval.management_service.sent[0]
    assert inference_node_id == retrieval.inference_node_id
    assert file_transfer_request.file_transfer_id == body["file_transfer_id"]
    assert file_transfer_request.direction == (
        pb.FILE_TRANSFER_DIRECTION_INFERENCE_NODE_TO_CONTROL_PLANE
    )
    assert file_transfer_request.resource_name == body["resource_name"]
    deadline = file_transfer_request.deadline.ToDatetime(tzinfo=UTC)
    assert timedelta(minutes=9) < deadline - datetime.now(UTC) <= timedelta(minutes=10)
    # The transfer is open, so the ByteStream server will accept exactly this upload.
    transfer = retrieval.coordinator.registry.by_resource_name(body["resource_name"])
    assert transfer is not None
    assert transfer.collected_package_state is PackageState.AVAILABLE


async def test_a_partial_node_package_may_still_be_retrieved_and_keeps_its_reason(
    retrieval: FileTransferHarness,
) -> None:
    """A partial package holds the stack trace and the log tail: most of what is needed.

    The node's reason is remembered on the transfer, so the retrieved row can carry it
    (controller ruling, 2026-09-07); the row itself keeps it while RETRIEVING.
    """
    async with retrieval.sessions() as session:
        await mark_partial(
            session, retrieval.node_error_report_id, reason="The collector was killed."
        )
        await session.commit()

    response = await retrieval.client.post(
        "/api/v1/error-reports/retrieve-package",
        json={"error_report_id": retrieval.node_error_report_id},
    )

    assert response.status_code == 202
    transfer = retrieval.coordinator.registry.by_resource_name(
        response.json()["resource_name"]
    )
    assert transfer.collected_package_state is PackageState.PARTIAL
    assert transfer.collected_package_state_reason == "The collector was killed."
    async with retrieval.sessions() as session:
        record = await get_error_report_record(session, retrieval.node_error_report_id)
    assert record.package_state is PackageState.RETRIEVING
    # RETRIEVING says what is happening; the reason still says what is in the package.
    assert record.package_state_reason == "The collector was killed."


async def test_a_control_plane_package_is_refused_with_a_sentence(
    retrieval: FileTransferHarness,
) -> None:
    response = await retrieval.client.post(
        "/api/v1/error-reports/retrieve-package",
        json={"error_report_id": retrieval.control_plane_error_report_id},
    )
    assert response.status_code == 409
    assert response.json()["detail"] == (
        "This error report package is already on the control plane; there is nothing to "
        "retrieve. Use Download package."
    )


async def test_a_package_being_retrieved_is_refused(retrieval: FileTransferHarness) -> None:
    await retrieval.client.post(
        "/api/v1/error-reports/retrieve-package",
        json={"error_report_id": retrieval.node_error_report_id},
    )
    response = await retrieval.client.post(
        "/api/v1/error-reports/retrieve-package",
        json={"error_report_id": retrieval.node_error_report_id},
    )
    assert response.status_code == 409
    assert "is already being retrieved from the inference node" in response.json()["detail"]
    assert len(retrieval.management_service.sent) == 1


async def test_an_evicted_node_package_is_refused_with_its_reason(
    retrieval: FileTransferHarness,
) -> None:
    async with retrieval.sessions() as session:
        await mark_evicted(
            session, retrieval.node_error_report_id, reason="The node needed the disk."
        )
        await session.commit()
    response = await retrieval.client.post(
        "/api/v1/error-reports/retrieve-package",
        json={"error_report_id": retrieval.node_error_report_id},
    )
    assert response.status_code == 409
    assert "The node needed the disk." in response.json()["detail"]


async def test_a_disconnected_node_is_refused_and_the_row_is_untouched(
    retrieval_with_disconnected_node: FileTransferHarness,
) -> None:
    retrieval = retrieval_with_disconnected_node
    response = await retrieval.client.post(
        "/api/v1/error-reports/retrieve-package",
        json={"error_report_id": retrieval.node_error_report_id},
    )
    assert response.status_code == 409
    assert response.json()["detail"] == (
        "The inference node that holds this error report package is not connected to "
        "this control plane, so it cannot be asked for it. Retry once the node is "
        "connected again."
    )
    async with retrieval.sessions() as session:
        record = await get_error_report_record(session, retrieval.node_error_report_id)
    assert record.package_state is PackageState.AVAILABLE
    assert retrieval.coordinator.registry.open_file_transfer_ids() == []


async def test_a_stream_that_ends_before_the_send_is_refused_and_the_row_recovers(
    retrieval_with_send_failure: FileTransferHarness,
) -> None:
    """`has_connected_stream` said yes, but the send itself failed -- a dropped stream."""
    retrieval = retrieval_with_send_failure

    response = await retrieval.client.post(
        "/api/v1/error-reports/retrieve-package",
        json={"error_report_id": retrieval.node_error_report_id},
    )

    assert response.status_code == 409
    from control_plane.error_reports.commands import NODE_STREAM_ENDED_DETAIL

    assert response.json()["detail"] == NODE_STREAM_ENDED_DETAIL
    async with retrieval.sessions() as session:
        record = await get_error_report_record(session, retrieval.node_error_report_id)
    assert record.package_state is PackageState.AVAILABLE
    assert record.package_state_reason == NODE_STREAM_ENDED_DETAIL
    assert retrieval.coordinator.registry.open_file_transfer_ids() == []
    assert list(retrieval.staging_directory.glob("*")) == []


async def test_a_failed_retrieval_of_a_partial_package_stays_partial(
    retrieval_with_send_failure: FileTransferHarness,
) -> None:
    """A failed retrieval must not erase that the node's package was PARTIAL.

    The row goes back to PARTIAL, not AVAILABLE, carrying both the node's own reason and
    what happened to this attempt (controller ruling, 2026-09-07).
    """
    retrieval = retrieval_with_send_failure
    async with retrieval.sessions() as session:
        await mark_partial(
            session, retrieval.node_error_report_id, reason="The collector was killed."
        )
        await session.commit()

    response = await retrieval.client.post(
        "/api/v1/error-reports/retrieve-package",
        json={"error_report_id": retrieval.node_error_report_id},
    )

    assert response.status_code == 409
    from control_plane.error_reports.commands import NODE_STREAM_ENDED_DETAIL

    async with retrieval.sessions() as session:
        record = await get_error_report_record(session, retrieval.node_error_report_id)
    assert record.package_state is PackageState.PARTIAL
    assert record.package_state_reason == (
        "The collector was killed. Retrieval from the inference node failed: "
        f"{NODE_STREAM_ENDED_DETAIL}"
    )


async def test_a_pending_package_is_refused_with_the_pending_sentence(
    retrieval: FileTransferHarness,
) -> None:
    pending_error_report_id = new_error_report_id()
    async with retrieval.sessions() as session:
        await insert_error_report(
            session,
            node_report(retrieval.inference_node_id, pending_error_report_id).model_copy(
                update={"package_state": PackageState.PENDING}
            ),
        )
        await session.commit()

    response = await retrieval.client.post(
        "/api/v1/error-reports/retrieve-package",
        json={"error_report_id": pending_error_report_id},
    )

    assert response.status_code == 409
    assert response.json()["detail"] == (
        "This error report package cannot be retrieved from the inference node: The "
        "inference node is still collecting it. Try again in a moment."
    )


async def test_a_report_naming_no_inference_node_is_refused(
    retrieval: FileTransferHarness,
) -> None:
    nodeless_error_report_id = new_error_report_id()
    async with retrieval.sessions() as session:
        await insert_error_report(
            session,
            node_report(retrieval.inference_node_id, nodeless_error_report_id).model_copy(
                update={"inference_node_id": None}
            ),
        )
        await session.commit()

    response = await retrieval.client.post(
        "/api/v1/error-reports/retrieve-package",
        json={"error_report_id": nodeless_error_report_id},
    )

    assert response.status_code == 409
    assert response.json()["detail"] == (
        "This error report names no inference node, so there is nowhere to retrieve "
        "its package from."
    )


async def test_a_control_plane_not_yet_serving_inference_nodes_is_refused(
    retrieval: FileTransferHarness,
) -> None:
    from control_plane.main import fastapi_app

    delattr(fastapi_app.state, "file_transfer_coordinator")
    delattr(fastapi_app.state, "inference_management_service")
    try:
        response = await retrieval.client.post(
            "/api/v1/error-reports/retrieve-package",
            json={"error_report_id": retrieval.node_error_report_id},
        )
    finally:
        fastapi_app.state.file_transfer_coordinator = retrieval.coordinator
        fastapi_app.state.inference_management_service = retrieval.management_service

    assert response.status_code == 409
    assert response.json()["detail"] == (
        "This control-plane backend instance is not serving inference node connections "
        "yet, so it cannot ask for the package; retry in a moment."
    )


async def test_a_commit_failure_after_minting_closes_the_registry_and_leaves_the_row_untouched(
    retrieval: FileTransferHarness,
) -> None:
    """The compensating close in `commands.py`: minting opened a registry entry, and the
    commit that should have made it durable failed.

    Only the one session object the route will use for this request is patched -- not
    `AsyncSession` itself -- so nothing else the harness does is disturbed. A dedicated
    client with `raise_app_exceptions=False` is needed here: `retrieval.client`'s default
    client re-raises an unhandled exception into the test process (as `test_error_report_
    http.py` documents), which is right for every other test in this module -- none of
    them means to hit the 500 path -- but here the 500 path is exactly what is under test.
    """
    from httpx import ASGITransport, AsyncClient

    from control_plane.database import get_session
    from control_plane.main import fastapi_app

    async def _session_with_failing_commit() -> AsyncIterator:
        async with retrieval.sessions() as session:
            async def _raise_commit() -> None:
                raise RuntimeError("simulated commit failure")

            session.commit = _raise_commit
            yield session

    original_override = fastapi_app.dependency_overrides[get_session]
    fastapi_app.dependency_overrides[get_session] = _session_with_failing_commit
    try:
        async with AsyncClient(
            transport=ASGITransport(app=fastapi_app, raise_app_exceptions=False),
            base_url="http://control-plane",
        ) as failing_client:
            response = await failing_client.post(
                "/api/v1/error-reports/retrieve-package",
                json={"error_report_id": retrieval.node_error_report_id},
            )
    finally:
        fastapi_app.dependency_overrides[get_session] = original_override

    # The route's own except re-raises a `RuntimeError` naming the original failure; the
    # control plane's existing unexpected-exception machinery (`register_exception_
    # handlers`) turns that into a 500 whose `detail` is the complete, redacted message --
    # this is the actual behavior, not a stand-in for it.
    assert response.status_code == 500
    detail = response.json()["detail"]
    assert "Could not commit the request to retrieve error report package" in detail
    assert "RuntimeError" in detail
    assert "simulated commit failure" in detail
    assert retrieval.coordinator.registry.open_file_transfer_ids() == []
    assert list(retrieval.staging_directory.glob("*")) == []
    async with retrieval.sessions() as session:
        record = await get_error_report_record(session, retrieval.node_error_report_id)
    assert record.package_state is PackageState.AVAILABLE
    assert record.package_location is PackageLocation.INFERENCE_NODE
