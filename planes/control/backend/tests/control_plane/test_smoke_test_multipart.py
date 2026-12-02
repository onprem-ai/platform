"""A smoke test that sends a multipart/form-data form.

- The request is built part by part from the profile's ``multipart``; the filename of a
  file part is the file's base name, and no model name is injected.
- The form is sent with httpx's multipart encoding: the profile's order, the file's
  bytes as the control plane stores them, and a Content-Type with the boundary.
- The files are read from the profile as the control plane stores it, bounded.
- A failed read fails the check unsent, with a message by its class and one error
  report per streak of failures.
"""

from datetime import UTC, datetime

import httpx
import pytest

from control_plane.ai_deploy_profiles import AiDeployApiEntry, AiDeployApis
from control_plane.catalog import (
    MAX_CONTAINER_FILE_BYTES,
    DeployProfileError,
)
from control_plane.document_object_store import DocumentObjectStoreError
from control_plane.smoke_test_reasons import REASON_REQUEST_FILE_UNREADABLE
from control_plane.smoke_tests import (
    snapshot_smoke_test_files,
    SMOKE_TEST_FILE_STORAGE_UNAVAILABLE_CODE,
    SmokeTestRunner,
    build_smoke_test_request,
    run_smoke_test,
    unsent_smoke_test_outcome,
)

_WAV = b"RIFF___probe___WAVEfmt "
_MULTIPART = [
    {"name": "file", "file": "smoke-test/hello.wav", "content_type": "audio/wav"},
    {"name": "language", "value": "en"},
    {"name": "blob", "file": "smoke-test/blob.bin"},
]


def _entry(kind: str = "passthrough", multipart=None) -> AiDeployApiEntry:
    fields: dict[str, object] = {
        "container": "inference",
        "port": 8080,
        "endpoints": ["POST /v1/audio/transcriptions"],
        "smoke_test": {
            "request": {"headers": {}, "multipart": multipart or _MULTIPART},
            "expect": {"status": 200},
        },
    }
    if kind == "passthrough":
        fields["path_prefix"] = "/{routing_model_id}"
    else:
        fields["endpoints"] = ["POST /v1/chat/completions"]
    apis = AiDeployApis.model_validate(
        {"routing_model_id": "___probe___-asr", kind: [fields] if kind == "passthrough" else fields}
    )
    (entry,) = apis.entries()
    return entry


# --- building the request ---------------------------------------------------------


def test_a_multipart_smoke_test_builds_its_parts_with_filenames_and_media_types() -> None:
    request = build_smoke_test_request(_entry(), routing_model_id="asr-probe")
    assert request is not None
    assert request.request_target == "declared:/asr-probe/v1/audio/transcriptions"
    assert request.path == "/asr-probe/v1/audio/transcriptions"
    assert request.body is None
    assert [part.model_dump() for part in request.multipart or []] == [
        {
            "name": "file",
            "value": None,
            "file": "smoke-test/hello.wav",
            "filename": "hello.wav",
            "content_type": "audio/wav",
        },
        {"name": "language", "value": "en", "file": None, "filename": None, "content_type": None},
        {
            "name": "blob",
            "value": None,
            "file": "smoke-test/blob.bin",
            "filename": "blob.bin",
            "content_type": "application/octet-stream",
        },
    ]
    assert request.multipart_file_paths() == ["smoke-test/hello.wav", "smoke-test/blob.bin"]


def test_a_multipart_form_on_a_model_routed_api_gets_no_model_injected() -> None:
    request = build_smoke_test_request(_entry("openai"), routing_model_id="asr-probe")
    assert request is not None
    assert request.body is None
    assert "model" not in [part.name for part in request.multipart or []]


# --- sending it -------------------------------------------------------------------


async def test_the_form_is_sent_as_multipart_in_the_declared_order() -> None:
    seen: list[httpx.Request] = []

    def handler(sent: httpx.Request) -> httpx.Response:
        seen.append(sent)
        return httpx.Response(200, json={"text": "as for etchings"})

    request = build_smoke_test_request(_entry(), routing_model_id="asr-probe")
    assert request is not None
    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as client:
        outcome = await run_smoke_test(
            client,
            "http://api-gateway:8080",
            "___probe___key",
            request,
            {"smoke-test/hello.wav": _WAV, "smoke-test/blob.bin": b"\x00\x01\x02"},
        )
    assert (outcome.ok, outcome.status_code, outcome.reason) == (True, 200, None)
    (sent,) = seen
    assert sent.url.path == "/asr-probe/v1/audio/transcriptions"
    assert sent.headers["Authorization"] == "Bearer ___probe___key"
    content_type = sent.headers["Content-Type"]
    assert content_type.startswith("multipart/form-data; boundary=")
    body = sent.content
    file_part = body.index(
        b'Content-Disposition: form-data; name="file"; filename="hello.wav"\r\n'
        b"Content-Type: audio/wav\r\n\r\n" + _WAV
    )
    language_part = body.index(b'Content-Disposition: form-data; name="language"\r\n\r\nen\r\n')
    blob_part = body.index(
        b'name="blob"; filename="blob.bin"\r\nContent-Type: application/octet-stream\r\n\r\n'
        b"\x00\x01\x02"
    )
    assert file_part < language_part < blob_part


async def test_a_multipart_answer_is_judged_by_its_status_like_a_json_one() -> None:
    request = build_smoke_test_request(_entry(), routing_model_id="asr-probe")
    assert request is not None

    def handler(_: httpx.Request) -> httpx.Response:
        return httpx.Response(400, json={"detail": [{"msg": "file: Field required"}]})

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as client:
        outcome = await run_smoke_test(
            client,
            "http://api-gateway:8080",
            "___probe___key",
            request,
            {"smoke-test/hello.wav": _WAV, "smoke-test/blob.bin": b""},
        )
    assert (outcome.ok, outcome.status_code) == (False, 400)
    assert "file: Field required" in (outcome.error_message or "")


# --- reading the files from the deployed profile snapshot -------------------------


def test_the_files_are_taken_from_the_deployed_profile_by_their_profile_path() -> None:
    files = snapshot_smoke_test_files(
        {"smoke-test/hello.wav": _WAV, "compose.yaml": b"services: {}"}, ["smoke-test/hello.wav"]
    )
    assert files == {"smoke-test/hello.wav": _WAV}


def test_a_file_missing_from_the_deployed_profile_is_refused_naming_it() -> None:
    with pytest.raises(DeployProfileError) as raised:
        snapshot_smoke_test_files({}, ["smoke-test/hello.wav"])
    assert "'smoke-test/hello.wav'" in str(raised.value)
    assert "is not part of the deployed profile" in str(raised.value)
    assert "marker.smoke-test-files" in str(raised.value)


def test_an_oversized_file_is_refused_with_the_limit() -> None:
    with pytest.raises(DeployProfileError, match=f"more than the {MAX_CONTAINER_FILE_BYTES}"):
        snapshot_smoke_test_files(
            {"smoke-test/hello.wav": b"x" * (MAX_CONTAINER_FILE_BYTES + 1)}, ["smoke-test/hello.wav"]
        )


# --- a read that fails: classified, reported once per streak ----------------------


@pytest.fixture
def recorded_reports(monkeypatch) -> list[dict]:
    reports: list[dict] = []

    async def record(**fields) -> str:
        reports.append(fields)
        return f"___probe___report-{len(reports)}"

    monkeypatch.setattr("control_plane.error_reports.seed.record_error_report", record)
    return reports


async def test_object_storage_that_does_not_answer_is_expected_and_names_the_wait(
    recorded_reports,
) -> None:
    runner = SmokeTestRunner(service_api_keys=None)  # type: ignore[arg-type]
    failure = await runner._report_file_read_failure(
        "svc-1", "asr-probe", "___probe___catalog", "rtx6k/asr",
        DocumentObjectStoreError("Object storage did not answer: connection refused"),
    )
    assert "The test request to model asr-probe was not sent" in failure.error_message
    assert "connection refused" in failure.error_message
    assert "runs again on its own" in failure.error_message
    assert "object storage is running" in failure.error_message
    assert "___probe___report-1" in failure.error_message
    assert "defect" not in failure.error_message
    (report,) = recorded_reports
    assert report["error"].code == SMOKE_TEST_FILE_STORAGE_UNAVAILABLE_CODE
    assert report["error"].retryable is True
    assert report["involved_object_ids"]["inference_service_id"] == "svc-1"


async def test_a_stored_file_gone_missing_is_unexpected_and_names_the_report(
    recorded_reports,
) -> None:
    runner = SmokeTestRunner(service_api_keys=None)  # type: ignore[arg-type]
    error = DeployProfileError("the smoke test's file 'smoke-test/hello.wav' is not stored")
    failure = await runner._report_file_read_failure(
        "svc-1", "asr-probe", "___probe___catalog", "rtx6k/asr", error
    )
    assert "This is a defect, not a problem with your deployment" in failure.error_message
    assert "contact support with the error report id ___probe___report-1" in (
        failure.error_message
    )
    assert "'smoke-test/hello.wav' is not stored" in failure.error_message
    (report,) = recorded_reports
    assert report["error"].code == "unexpected-exception"
    assert report["exception"] is error
    # No internal component name reaches the operator.
    for internal in ("reconciler", "outbox", "lifecycle manager", "DocumentObjectStore"):
        assert internal not in failure.error_message


async def test_one_streak_of_read_failures_writes_one_report_and_a_read_ends_it(
    recorded_reports,
) -> None:
    runner = SmokeTestRunner(service_api_keys=None)  # type: ignore[arg-type]
    for _ in range(3):
        failure = await runner._report_file_read_failure(
            "svc-1", "asr-probe", "c", "p", DocumentObjectStoreError("down")
        )
        assert failure.error_report_id == "___probe___report-1"
    assert len(recorded_reports) == 1
    runner._file_read_failure_reports.pop("svc-1", None)  # what a successful read does
    failure = await runner._report_file_read_failure(
        "svc-1", "asr-probe", "c", "p", DocumentObjectStoreError("down")
    )
    assert failure.error_report_id == "___probe___report-2"


async def test_an_unsent_check_fails_without_a_status_or_a_latency(recorded_reports) -> None:
    runner = SmokeTestRunner(service_api_keys=None)  # type: ignore[arg-type]
    failure = await runner._report_file_read_failure(
        "svc-1", "asr-probe", "c", "p", DocumentObjectStoreError("down")
    )
    outcome = unsent_smoke_test_outcome(failure)
    assert (outcome.ok, outcome.status_code, outcome.latency_ms) == (False, None, None)
    assert outcome.reason == REASON_REQUEST_FILE_UNREADABLE
    assert outcome.error_message == failure.error_message


# --- a service with no replica ready: recorded as deploying, never sent --------------


class _RecordingSeriesWriter:
    def __init__(self) -> None:
        self.payloads: list[str] = []

    async def write(self, payload: str) -> None:
        self.payloads.append(payload)

    async def flush(self) -> None:
        return None


class _ServiceApiKeys:
    def key_for(self, purpose: str) -> str:
        return f"___probe___{purpose}-key"


async def test_a_service_with_no_ready_replica_is_recorded_as_deploying_and_not_sent(
    tmp_path, monkeypatch
) -> None:
    """The deploy of a model on a fresh inference node downloads for hours. Its test
    request would get the API gateway's 503 every minute: a failure row per check,
    and a model that reads as broken. The check is recorded as ``deploying`` instead,
    with no request sent and no failure row written."""
    import uuid

    import httpx
    import sqlalchemy as sa

    from control_plane import smoke_tests
    from control_plane.models import ObservedInferenceServiceReplicaStatusRow, SmokeTestFailureRow
    from control_plane.smoke_tests import _ServiceTarget
    from tests.control_plane.model_weight_test_support import (
        add_connected_inference_node,
        add_desired_inference_service,
    )
    from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

    engine, sessions = await create_sqlite_sessions(tmp_path / "deploying.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        service, replica = await add_desired_inference_service(session, inference_node_id)
        session.add(
            ObservedInferenceServiceReplicaStatusRow(
                inference_service_replica_id=replica.inference_service_replica_id,
                inference_node_id=inference_node_id,
                inference_service_id=replica.inference_service_id,
                phase="INFERENCE_SERVICE_REPLICA_PHASE_DEPENDENCIES_LOADING",
                resource_phase=None,
                status_message="Downloading model weights",
                gpu_allocations=[],
                port_allocations=[],
                containers=[],
                error=None,
                observed_at=datetime.now(UTC),
            )
        )
        await session.commit()
    monkeypatch.setattr(smoke_tests, "session_factory", sessions)
    async with sessions() as session:
        reachable = await smoke_tests._service_ids_with_a_reachable_replica(
            session, [service.inference_service_id]
        )
    assert reachable == set()
    # A restart: the same replica prepares its new run while the old engine still
    # serves behind a ROUTABLE route. It answers, so it is tested.
    async with sessions() as session:
        observed = await session.get(
            ObservedInferenceServiceReplicaStatusRow, replica.inference_service_replica_id
        )
        assert observed is not None
        observed.inference_gateway_route_phase = "INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE"
        observed.inference_gateway_session_id = "gateway-session-1"
        await session.commit()
        assert await smoke_tests._service_ids_with_a_reachable_replica(
            session, [service.inference_service_id]
        ) == {service.inference_service_id}

    target = _ServiceTarget(
        inference_service_id=service.inference_service_id,
        routing_model_id="model-a",
        model_catalog_id="catalog",
        deploy_profile_path="profile",
        api_entries=[_entry("openai", multipart=[{"name": "language", "value": "en"}])],
        has_ready_replica=False,
    )

    async def targets(self) -> list[_ServiceTarget]:
        return [target]

    monkeypatch.setattr(smoke_tests.SmokeTestRunner, "_service_targets", targets)
    sent: list[httpx.Request] = []
    real_client = httpx.AsyncClient

    def client_factory(*args, **kwargs):
        kwargs["transport"] = httpx.MockTransport(
            lambda request: sent.append(request) or httpx.Response(503)
        )
        return real_client(*args, **kwargs)

    monkeypatch.setattr(smoke_tests.httpx, "AsyncClient", client_factory)
    writer = _RecordingSeriesWriter()
    runner = SmokeTestRunner(service_api_keys=_ServiceApiKeys(), series_writer=writer)  # type: ignore[arg-type]
    await runner._cycle_once()

    assert sent == [], "no test request is sent to a service with no replica ready"
    (payload,) = writer.payloads
    assert 'reason="deploying"' in payload
    assert payload.startswith("onprem_ai_control_plane_smoke_test_ok{")
    assert " 0 " in payload.splitlines()[0]
    assert "onprem_ai_control_plane_smoke_test_status_code" not in payload
    async with sessions() as session:
        assert (await session.scalars(sa.select(SmokeTestFailureRow))).all() == []
    await engine.dispose()


async def test_a_service_stopped_by_its_nodes_maintenance_is_recorded_as_maintenance(
    tmp_path, monkeypatch
) -> None:
    """A node in maintenance stopped its models on purpose: their checks are recorded as
    ``maintenance``, with no request sent and no failure row, until it ends."""
    import uuid

    import httpx
    import sqlalchemy as sa

    from control_plane import smoke_tests
    from control_plane.models import ObservedInferenceNodeMaintenanceRow, SmokeTestFailureRow
    from control_plane.smoke_tests import _ServiceTarget
    from tests.control_plane.model_weight_test_support import (
        add_connected_inference_node,
        add_desired_inference_service,
    )
    from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

    engine, sessions = await create_sqlite_sessions(tmp_path / "maintenance.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        service, _replica = await add_desired_inference_service(session, inference_node_id)
        await session.commit()
    async with sessions() as session:
        assert await smoke_tests._service_ids_on_a_node_in_maintenance(
            session, [service.inference_service_id]
        ) == set()
        now = datetime.now(UTC)
        session.add(
            ObservedInferenceNodeMaintenanceRow(
                inference_node_id=inference_node_id,
                phase="in-maintenance",
                reason="operator-requested",
                requester_kind="node-command-user",
                changed_at=now,
                observed_at=now,
            )
        )
        await session.commit()
        assert await smoke_tests._service_ids_on_a_node_in_maintenance(
            session, [service.inference_service_id]
        ) == {service.inference_service_id}
        # A second replica on a node that takes work: an outage there is an outage.
        other_node_id = uuid.uuid4()
        await add_connected_inference_node(sessions, other_node_id)
        from control_plane.models import DesiredInferenceServiceReplicaRow
        replica_row = await session.get(DesiredInferenceServiceReplicaRow, _replica.inference_service_replica_id)
        assert replica_row is not None
        session.add(
            DesiredInferenceServiceReplicaRow(
                **{
                    column.key: getattr(replica_row, column.key)
                    for column in DesiredInferenceServiceReplicaRow.__table__.columns
                    if column.key not in ("inference_service_replica_id", "inference_node_id")
                },
                inference_service_replica_id="___probe___-second-replica",
                inference_node_id=other_node_id,
            )
        )
        await session.commit()
        assert await smoke_tests._service_ids_on_a_node_in_maintenance(
            session, [service.inference_service_id]
        ) == set()

    monkeypatch.setattr(smoke_tests, "session_factory", sessions)
    target = _ServiceTarget(
        inference_service_id=service.inference_service_id,
        routing_model_id="model-a",
        model_catalog_id="catalog",
        deploy_profile_path="profile",
        api_entries=[_entry("openai", multipart=[{"name": "language", "value": "en"}])],
        has_ready_replica=False,
        on_a_node_in_maintenance=True,
    )

    async def targets(self) -> list[_ServiceTarget]:
        return [target]

    monkeypatch.setattr(smoke_tests.SmokeTestRunner, "_service_targets", targets)
    sent: list[httpx.Request] = []
    real_client = httpx.AsyncClient

    def client_factory(*args, **kwargs):
        kwargs["transport"] = httpx.MockTransport(lambda request: sent.append(request) or httpx.Response(503))
        return real_client(*args, **kwargs)

    monkeypatch.setattr(smoke_tests.httpx, "AsyncClient", client_factory)
    writer = _RecordingSeriesWriter()
    runner = SmokeTestRunner(service_api_keys=_ServiceApiKeys(), series_writer=writer)  # type: ignore[arg-type]
    await runner._cycle_once()

    assert sent == []
    (payload,) = writer.payloads
    assert 'reason="maintenance"' in payload
    async with sessions() as session:
        assert (await session.scalars(sa.select(SmokeTestFailureRow))).all() == []
    await engine.dispose()


async def test_every_deployed_service_is_a_target_read_from_its_snapshot(
    tmp_path, monkeypatch
) -> None:
    """The runner's own target listing, not a stand-in: a deployed service is read
    from its deployed profile snapshot with the reference its row records, and
    becomes a target. A reference built from a column the listing did not select
    raised inside the per-service guard, so every service was skipped every cycle
    and the Status page had no checks at all."""
    import uuid
    from types import SimpleNamespace

    from control_plane import catalog, document_object_store, smoke_tests
    from tests.control_plane.model_weight_test_support import (
        add_connected_inference_node,
        add_desired_inference_service,
    )
    from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

    engine, sessions = await create_sqlite_sessions(tmp_path / "targets.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(sessions, inference_node_id)
    async with sessions() as session:
        service, _replica = await add_desired_inference_service(session, inference_node_id)
        service.deploy_profile_digest = "tree-" + "1" * 64
        await session.commit()
    monkeypatch.setattr(smoke_tests, "session_factory", sessions)

    class _ObjectStore:
        async def aclose(self) -> None:
            return None

    monkeypatch.setattr(document_object_store, "build_document_object_store", _ObjectStore)
    read: list[tuple[str, catalog.DeployProfileReference]] = []

    async def load_snapshot_profile(_store, snapshot_digest, reference):
        read.append((snapshot_digest, reference))
        return SimpleNamespace(
            document=SimpleNamespace(
                api=SimpleNamespace(entries=lambda: [_entry("openai")]),
                model=SimpleNamespace(capabilities=SimpleNamespace(decisions=False)),
            ),
            profile_files={},
        )

    monkeypatch.setattr(catalog, "load_snapshot_profile", load_snapshot_profile)

    runner = SmokeTestRunner(service_api_keys=_ServiceApiKeys(), series_writer=None)  # type: ignore[arg-type]
    targets = await runner._service_targets()

    assert [target.inference_service_id for target in targets] == [service.inference_service_id]
    (snapshot_digest, reference), = read
    assert snapshot_digest == service.deployed_profile_snapshot_digest
    assert reference.deploy_profile_digest == "tree-" + "1" * 64
    assert reference.deploy_profile_path == service.deploy_profile_path
    await engine.dispose()
