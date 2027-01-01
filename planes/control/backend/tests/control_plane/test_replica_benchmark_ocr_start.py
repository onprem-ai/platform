"""Starting an OCR benchmark through the route (docs/architecture/replica-benchmarks.md).

An OCR run reads its page images from a cached file set of content kind ``benchmarks``:
the start adds the set to the replica's node's desired cached file sets when it is not
there, announces the desired state change, renders a format 7 job plan that mounts the
set read-only, and names the set in the job's ``cached_file_set_mounts``. A node that
runs no format 7 is refused in operator words; a model without image input does not
run an OCR workload; a run names workloads of one kind only. A decision run reads its
cases the same way, for a model whose deploy profile declares decisions.

The route's reads that need a deployed profile and a connected node's answer are
replaced at the route module's seams (``_benchmark_target``, ``benchmark_image``,
``_job_command``, ``announce_desired_state_change``); everything the route writes is
real rows in a real database.
"""

import uuid
from datetime import UTC, datetime
from typing import Any

import pytest
import yaml
from httpx import ASGITransport, AsyncClient
from sqlalchemy import select

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.stored_moments import as_utc
from control_plane.deployment_plans import COMPOSE_PLAN_PATH, deployment_plan_prefix
from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.models import DeploymentPlanRow, DesiredInferenceNodeCachedFileSetRow
from control_plane.permissions import Role
from control_plane.replica_benchmarks import api as benchmark_api
from control_plane.replica_benchmarks.domain import (
    DECISION_CASE_SET,
    DECISIONS_FILE_SCHEMA,
    OCR_FILE_SCHEMA,
    OCR_PAGE_SET,
    BENCHMARK_FILES_CONTAINER_PATH,
    TEXT_GENERATION_FILE_SCHEMA,
    BenchmarkTarget,
)
from control_plane.replica_benchmarks.images import BenchmarkImage
from control_plane.replica_jobs import ReplicaJobView
from control_plane.replica_jobs.broker import job_from_protobuf
from control_plane.replica_jobs.plans import (
    JOB_DEPLOYMENT_PLAN_FORMAT_VERSION,
    JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION,
)
from onprem_ai.platform.v1 import inference_management_pb2 as pb
from tests.control_plane.accounts import account, store_account
from tests.control_plane.model_weight_test_support import add_connected_inference_node
from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

REPLICA_ID = "___probe___-replica-ocr"
CATALOG_ID = "___probe___-catalog"
IMAGE = "platform.registry.onprem.ai/platform/control-plane/load-generator@sha256:" + "0" * 64
OCR_IMAGE = "platform.registry.onprem.ai/platform/control-plane/load-generator-ocr@sha256:" + "1" * 64
START = "/api/v1/inference-services/replicas/benchmark/start"


class StartHarness:
    def __init__(self, client: AsyncClient, sessions: Any, inference_node_id: uuid.UUID) -> None:
        self.client = client
        self.sessions = sessions
        self.inference_node_id = inference_node_id
        self.image_input = True
        self.decisions = False
        self.routable = False
        #: The files of the replica's deployed profile, as the route reads them.
        self.profile_files: dict[str, bytes] = {"ai-deploy.yaml": b"display: {}"}
        self.sent: list[pb.InferenceServiceReplicaJobRequest] = []
        self.announced: list[uuid.UUID] = []

    async def start(self, workloads: list[str] | None) -> Any:
        body: dict[str, Any] = {"inference_service_replica_id": REPLICA_ID}
        if workloads is not None:
            body["workloads"] = workloads
        return await self.client.post(START, json=body)

    async def page_set_rows(self) -> list[DesiredInferenceNodeCachedFileSetRow]:
        async with self.sessions() as session:
            return list(await session.scalars(select(DesiredInferenceNodeCachedFileSetRow)))

    async def plan_rows(self) -> list[DeploymentPlanRow]:
        async with self.sessions() as session:
            return list(await session.scalars(select(DeploymentPlanRow)))


def _running_job() -> ReplicaJobView:
    message = pb.InferenceServiceReplicaJob(
        inference_service_replica_job_id="___probe___-job-1",
        inference_service_replica_id=REPLICA_ID,
        state=pb.INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING,
        image=IMAGE,
    )
    message.started_at.FromDatetime(datetime(2026, 11, 16, 10, 0, tzinfo=UTC))
    return job_from_protobuf(message)


async def _harness(tmp_path, monkeypatch, format_versions: tuple[int, ...]):
    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane.main import fastapi_app

    engine, sessions = await create_sqlite_sessions(tmp_path / "ocr-start.sqlite")
    inference_node_id = uuid.uuid4()
    await add_connected_inference_node(
        sessions, inference_node_id, display_name="___probe___-gpu-1", deployment_plan_format_versions=format_versions
    )
    user_id = uuid.uuid4()
    async with sessions() as session:
        await store_account(
            session, "___probe___-operator", Role.OPERATOR, user_id=user_id, password_hash=None, created_at=datetime.now(UTC)
        )
        await session.commit()

    async def override_get_session():
        async with sessions() as session:
            yield session

    fastapi_app.dependency_overrides[get_session] = override_get_session
    fastapi_app.dependency_overrides[require_user] = lambda: account("___probe___-operator", Role.OPERATOR, user_id=user_id)
    fastapi_app.state.document_object_store = MemoryDocumentObjectStore()
    client = AsyncClient(transport=ASGITransport(app=fastapi_app), base_url="http://test")
    harness = StartHarness(client, sessions, inference_node_id)

    async def benchmark_target(*_args: Any, **_kwargs: Any) -> BenchmarkTarget:
        return BenchmarkTarget(
            inference_service_replica_id=REPLICA_ID,
            inference_service_id="___probe___-service",
            inference_node_id=inference_node_id,
            inference_node_display_name="___probe___-gpu-1",
            routing_model_id="___probe___-ocr-model",
            container_name="inference",
            port=8080,
            routable=harness.routable,
            gpu_product="nvidia-rtx-pro-6000-blackwell",
            gpu_count=1,
            max_context_length=16384,
            engine_image="vllm/vllm-openai:v0.27.1",
            compose_sha256="0" * 64,
            image_input=harness.image_input,
            decisions=harness.decisions,
            deployed_profile_snapshot_digest="tree-" + "2" * 64,
            model_catalog_id=CATALOG_ID,
        )

    async def image(_session: Any, *, ocr: bool = False) -> BenchmarkImage:
        return BenchmarkImage(image=OCR_IMAGE if ocr else IMAGE, source="setting")

    async def job_command(_request: Any, _target: Any, command: pb.InferenceServiceReplicaJobRequest, _what: str):
        harness.sent.append(command)
        return _running_job()

    async def announce(_request: Any, inference_node_id: uuid.UUID, **_kwargs: Any) -> None:
        harness.announced.append(inference_node_id)

    async def profile_snapshot(_store: Any, _digest: str) -> dict[str, bytes]:
        return harness.profile_files

    monkeypatch.setattr(benchmark_api, "read_deployed_profile_snapshot", profile_snapshot)
    monkeypatch.setattr(benchmark_api, "_benchmark_target", benchmark_target)
    monkeypatch.setattr(benchmark_api, "benchmark_image", image)
    monkeypatch.setattr(benchmark_api, "_job_command", job_command)
    monkeypatch.setattr(benchmark_api, "announce_desired_state_change", announce)
    return fastapi_app, engine, harness


@pytest.fixture
async def harness(tmp_path, monkeypatch):
    app, engine, built = await _harness(
        tmp_path,
        monkeypatch,
        (JOB_DEPLOYMENT_PLAN_FORMAT_VERSION, JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION),
    )
    try:
        yield built
    finally:
        await built.client.aclose()
        app.dependency_overrides.clear()
        delattr(app.state, "document_object_store")
        await engine.dispose()


@pytest.fixture
async def old_node_harness(tmp_path, monkeypatch):
    app, engine, built = await _harness(tmp_path, monkeypatch, (JOB_DEPLOYMENT_PLAN_FORMAT_VERSION,))
    try:
        yield built
    finally:
        await built.client.aclose()
        app.dependency_overrides.clear()
        delattr(app.state, "document_object_store")
        await engine.dispose()


async def test_an_ocr_start_requests_the_page_set_and_mounts_it_into_a_format_7_job(harness: StartHarness) -> None:
    response = await harness.start(["ocr-pages/1.0.0"])
    assert response.status_code == 200, response.text
    assert response.json()["benchmark_file_schema"] == OCR_FILE_SCHEMA

    # The page set is desired on the replica's node, as files for a benchmark, kept.
    [row] = await harness.page_set_rows()
    assert (row.inference_node_id, row.provider, row.cache_key) == (
        harness.inference_node_id,
        "onprem-ai",
        OCR_PAGE_SET.cache_key,
    )
    assert row.content_kind == "benchmarks"
    assert row.repository == OCR_PAGE_SET.repository and row.revision is None and row.files is None
    assert row.retention_policy == "RETENTION_POLICY_RETAIN"
    assert row.model_catalog_id == CATALOG_ID and row.requested_by_user_id is not None
    # The node learns of it before the job asks for it.
    assert harness.announced == [harness.inference_node_id]

    # The job names the set, and its plan is format 7 and mounts it read-only.
    [command] = harness.sent
    start = command.start
    assert list(start.cached_file_set_mounts) == [OCR_PAGE_SET.cached_file_set_path]
    assert start.deployment_plan.deployment_plan_format_version == JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION
    [plan_row] = await harness.plan_rows()
    assert plan_row.deployment_plan_format_version == JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION
    from control_plane.main import fastapi_app

    store: MemoryDocumentObjectStore = fastapi_app.state.document_object_store
    compose = yaml.safe_load(
        await store.read_object(deployment_plan_prefix(start.deployment_plan.deployment_plan_digest) + COMPOSE_PLAN_PATH)
    )
    [service] = compose["services"].values()
    assert service["volumes"] == [
        {"type": "volume", "source": "benchmark-files", "target": BENCHMARK_FILES_CONTAINER_PATH, "read_only": True}
    ]
    assert compose["volumes"] == {
        "benchmark-files": {"x-ai-deploy": {"cached_file_set_path": OCR_PAGE_SET.cached_file_set_path}}
    }
    assert "--pages" in service["command"]
    # The earlier workload makes no full pass, so it names no checker; it still runs the
    # OCR load generator image, as every OCR run does.
    assert "--ocr-checker" not in service["command"]
    assert service["image"] == OCR_IMAGE


async def test_a_second_ocr_start_reuses_the_page_set_and_announces_nothing(harness: StartHarness) -> None:
    assert (await harness.start(["ocr-pages/1.0.0"])).status_code == 200
    assert (await harness.start(["ocr-pages/1.0.0"])).status_code == 200
    assert len(await harness.page_set_rows()) == 1
    assert harness.announced == [harness.inference_node_id]
    assert all(list(command.start.cached_file_set_mounts) == [OCR_PAGE_SET.cached_file_set_path] for command in harness.sent)


async def test_a_second_ocr_start_marks_the_page_set_as_asked_for_now(harness: StartHarness) -> None:
    """A prune keeps what was asked for in the last 7 days: the pages stay while the
    second run reads them, however long ago the first run asked for them."""
    assert (await harness.start(["ocr-pages/1.0.0"])).status_code == 200
    [first] = await harness.page_set_rows()
    assert (await harness.start(["ocr-pages/1.0.0"])).status_code == 200
    [second] = await harness.page_set_rows()
    assert as_utc(second.requested_at) > as_utc(first.requested_at)


async def test_a_text_generation_start_mounts_nothing_and_stays_format_6(harness: StartHarness) -> None:
    response = await harness.start(["max-prefill/1.0.0", "max-decode/1.1.0", "mixed-load/1.1.0"])
    assert response.status_code == 200, response.text
    assert response.json()["benchmark_file_schema"] == TEXT_GENERATION_FILE_SCHEMA
    assert await harness.page_set_rows() == []
    assert harness.announced == []
    [command] = harness.sent
    assert list(command.start.cached_file_set_mounts) == []
    assert command.start.deployment_plan.deployment_plan_format_version == JOB_DEPLOYMENT_PLAN_FORMAT_VERSION
    # Only an OCR run runs the OCR load generator image.
    [plan_row] = await harness.plan_rows()
    from control_plane.main import fastapi_app

    store: MemoryDocumentObjectStore = fastapi_app.state.document_object_store
    compose = yaml.safe_load(
        await store.read_object(
            deployment_plan_prefix(command.start.deployment_plan.deployment_plan_digest) + COMPOSE_PLAN_PATH
        )
    )
    [service] = compose["services"].values()
    assert service["image"] == IMAGE


async def test_a_node_without_job_mounts_is_refused_the_ocr_run_in_operator_words(
    old_node_harness: StartHarness,
) -> None:
    response = await old_node_harness.start(["ocr-pages/1.0.0"])
    assert response.status_code == 409
    detail = response.json()["detail"]
    assert "___probe___-gpu-1" in detail and "Update it under Servers" in detail
    assert "format" not in detail and "plan" not in detail
    # Nothing was desired, stored or sent.
    assert await old_node_harness.page_set_rows() == []
    assert old_node_harness.sent == [] and old_node_harness.announced == []
    # The other benchmarks still run on it.
    assert (await old_node_harness.start(["mixed-load/1.1.0"])).status_code == 200


async def test_an_ocr_workload_for_a_model_without_image_input_is_refused_with_the_reason(
    harness: StartHarness,
) -> None:
    harness.image_input = False
    response = await harness.start(["ocr-pages/1.0.0"])
    assert response.status_code == 422
    detail = response.json()["detail"]
    assert "ocr-pages/1.0.0" in detail and "image" in detail and "model.capabilities.input" in detail
    assert await harness.page_set_rows() == [] and harness.sent == []


async def test_workloads_of_two_kinds_in_one_run_are_refused(harness: StartHarness) -> None:
    response = await harness.start(["ocr-pages/1.1.0", "mixed-load/1.1.0"])
    assert response.status_code == 422
    detail = response.json()["detail"]
    assert "one kind" in detail and "ocr-pages/1.1.0" in detail
    assert harness.sent == []


async def test_a_decision_start_requests_the_case_set_and_mounts_it_into_the_job(harness: StartHarness) -> None:
    harness.decisions = True
    response = await harness.start(["decide-text/1.0.1", "decide-image/1.0.1"])
    assert response.status_code == 200, response.text
    assert response.json()["benchmark_file_schema"] == DECISIONS_FILE_SCHEMA
    [row] = await harness.page_set_rows()
    assert (row.provider, row.cache_key, row.content_kind) == ("onprem-ai", DECISION_CASE_SET.cache_key, "benchmarks")
    assert row.repository == "onprem-ai--decision-cases--v1" and row.retention_policy == "RETENTION_POLICY_RETAIN"
    assert harness.announced == [harness.inference_node_id]
    [command] = harness.sent
    assert list(command.start.cached_file_set_mounts) == [DECISION_CASE_SET.cached_file_set_path]
    from control_plane.main import fastapi_app

    store: MemoryDocumentObjectStore = fastapi_app.state.document_object_store
    compose = yaml.safe_load(
        await store.read_object(
            deployment_plan_prefix(command.start.deployment_plan.deployment_plan_digest) + COMPOSE_PLAN_PATH
        )
    )
    [service] = compose["services"].values()
    arguments = service["command"]
    assert arguments[arguments.index("--cases") + 1] == BENCHMARK_FILES_CONTAINER_PATH
    assert arguments[arguments.index("--workload") + 1] == "decide-text/1.0.1,decide-image/1.0.1"
    assert "--pages" not in arguments


async def test_a_decision_workload_for_a_model_that_declares_no_decisions_is_refused_with_the_reason(
    harness: StartHarness,
) -> None:
    response = await harness.start(["decide-text/1.0.1"])
    assert response.status_code == 422
    detail = response.json()["detail"]
    assert "decide-text/1.0.1" in detail and "model.capabilities.decisions" in detail and "/v1/decisions" in detail
    assert await harness.page_set_rows() == [] and harness.sent == []


async def test_an_image_decision_workload_for_a_model_without_image_input_names_the_workload_to_leave_out(
    harness: StartHarness,
) -> None:
    harness.decisions = True
    harness.image_input = False
    response = await harness.start(["decide-text/1.0.1", "decide-image/1.0.1"])
    assert response.status_code == 422
    detail = response.json()["detail"]
    assert "decide-image/1.0.1 cannot run" in detail and "model.capabilities.input" in detail
    assert "without decide-image/1.0.1" in detail
    assert await harness.page_set_rows() == [] and harness.sent == []
    # The text workload alone runs on that model.
    assert (await harness.start(["decide-text/1.0.1"])).status_code == 200


async def test_a_node_without_job_mounts_is_refused_the_decision_run_in_operator_words(
    old_node_harness: StartHarness,
) -> None:
    old_node_harness.decisions = True
    response = await old_node_harness.start(["decide-text/1.0.1"])
    assert response.status_code == 409
    detail = response.json()["detail"]
    assert "decision cases" in detail and "Update it under Servers" in detail
    assert await old_node_harness.page_set_rows() == [] and old_node_harness.sent == []


async def test_decision_workloads_beside_another_kind_are_refused(harness: StartHarness) -> None:
    harness.decisions = True
    response = await harness.start(["decide-text/1.0.1", "mixed-load/1.1.0"])
    assert response.status_code == 422
    assert "one kind" in response.json()["detail"] and "decide-text/1.0.1" in response.json()["detail"]
    assert harness.sent == []


async def test_an_ocr_start_with_a_full_pass_runs_the_ocr_image_and_names_the_checker(harness: StartHarness) -> None:
    response = await harness.start(["ocr-pages/1.1.0"])
    assert response.status_code == 200, response.text
    assert response.json()["benchmark_file_schema"] == OCR_FILE_SCHEMA
    [command] = harness.sent
    from control_plane.main import fastapi_app

    store: MemoryDocumentObjectStore = fastapi_app.state.document_object_store
    compose = yaml.safe_load(
        await store.read_object(
            deployment_plan_prefix(command.start.deployment_plan.deployment_plan_digest) + COMPOSE_PLAN_PATH
        )
    )
    [service] = compose["services"].values()
    arguments = service["command"]
    assert service["image"] == OCR_IMAGE
    assert arguments[arguments.index("--ocr-checker") + 1] == "/opt/ocr-checker/score.py"
    assert arguments[arguments.index("--pages") + 1] == BENCHMARK_FILES_CONTAINER_PATH
    assert list(command.start.cached_file_set_mounts) == [OCR_PAGE_SET.cached_file_set_path]


async def test_a_decision_start_runs_the_load_generator_image_not_the_ocr_one(harness: StartHarness) -> None:
    harness.decisions = True
    assert (await harness.start(["decide-text/1.0.1"])).status_code == 200
    [command] = harness.sent
    from control_plane.main import fastapi_app

    store: MemoryDocumentObjectStore = fastapi_app.state.document_object_store
    compose = yaml.safe_load(
        await store.read_object(
            deployment_plan_prefix(command.start.deployment_plan.deployment_plan_digest) + COMPOSE_PLAN_PATH
        )
    )
    [service] = compose["services"].values()
    assert service["image"] == IMAGE


async def test_an_ocr_start_without_an_ocr_image_is_refused_with_the_setting_to_set(
    harness: StartHarness, monkeypatch
) -> None:
    from control_plane.replica_benchmarks.images import BenchmarkImageUnavailable

    async def no_ocr_image(_session: Any, *, ocr: bool = False) -> BenchmarkImage:
        if ocr:
            raise BenchmarkImageUnavailable(
                "This control plane has no OCR load generator image: set replica_ocr_benchmark_image."
            )
        return BenchmarkImage(image=IMAGE, source="release")

    monkeypatch.setattr(benchmark_api, "benchmark_image", no_ocr_image)
    response = await harness.start(["ocr-pages/1.1.0"])
    assert response.status_code == 409
    assert "replica_ocr_benchmark_image" in response.json()["detail"]
    assert harness.sent == []
    # The other benchmarks start as they did.
    assert (await harness.start(None)).status_code == 200


CONVERTER = "def to_markdown(answer):\n    return answer.replace('<math>', '$').replace('</math>', '$')\n"


async def _job_arguments(harness: StartHarness) -> list[str]:
    from control_plane.main import fastapi_app

    store: MemoryDocumentObjectStore = fastapi_app.state.document_object_store
    command = harness.sent[-1]
    compose = yaml.safe_load(
        await store.read_object(
            deployment_plan_prefix(command.start.deployment_plan.deployment_plan_digest) + COMPOSE_PLAN_PATH
        )
    )
    [service] = compose["services"].values()
    return service["command"]


async def test_an_ocr_start_hands_the_profiles_answer_converter_to_the_job_as_text(harness: StartHarness) -> None:
    harness.profile_files["benchmarks/ocr-answer-to-markdown.py"] = CONVERTER.encode()
    assert (await harness.start(["ocr-pages/1.1.0"])).status_code == 200
    arguments = await _job_arguments(harness)
    assert arguments[arguments.index("--ocr-answer-converter-source") + 1] == CONVERTER
    # The earlier workload makes no full pass, so nothing is scored and nothing converted.
    assert (await harness.start(["ocr-pages/1.0.0"])).status_code == 200
    assert "--ocr-answer-converter-source" not in await _job_arguments(harness)


async def test_an_ocr_start_of_a_profile_without_a_converter_names_none(harness: StartHarness) -> None:
    assert (await harness.start(["ocr-pages/1.1.0"])).status_code == 200
    arguments = await _job_arguments(harness)
    assert "--ocr-checker" in arguments and "--ocr-answer-converter-source" not in arguments


async def test_an_answer_converter_that_cannot_travel_refuses_the_start_with_the_next_step(harness: StartHarness) -> None:
    harness.profile_files["benchmarks/ocr-answer-to-markdown.py"] = b"x = 1\n" * 20000
    response = await harness.start(["ocr-pages/1.1.0"])
    assert response.status_code == 422
    detail = response.json()["detail"]
    assert "benchmarks/ocr-answer-to-markdown.py" in detail and "120000 bytes" in detail and "deploy the profile again" in detail
    assert harness.sent == []
    harness.profile_files["benchmarks/ocr-answer-to-markdown.py"] = b"\xff\xfe not text"
    response = await harness.start(["ocr-pages/1.1.0"])
    assert response.status_code == 422 and "UTF-8" in response.json()["detail"]
    # A benchmark of another kind never reads the file.
    assert (await harness.start(None)).status_code == 200


PROMPT = "</s><s><predict_bbox><predict_classes><output_markdown><predict_no_text_in_pic>"


async def test_an_ocr_start_hands_the_profiles_prompt_to_the_job(harness: StartHarness) -> None:
    harness.profile_files["benchmarks/ocr-prompt.txt"] = (PROMPT + "\n").encode()
    assert (await harness.start(["ocr-pages/1.1.0"])).status_code == 200
    arguments = await _job_arguments(harness)
    assert arguments[arguments.index("--ocr-prompt") + 1] == PROMPT
    # The earlier workload runs an image from before the flag.
    assert (await harness.start(["ocr-pages/1.0.0"])).status_code == 200
    assert "--ocr-prompt" not in await _job_arguments(harness)


async def test_an_ocr_start_of_a_profile_without_a_prompt_sends_the_page_image_alone(harness: StartHarness) -> None:
    assert (await harness.start(["ocr-pages/1.1.0"])).status_code == 200
    assert "--ocr-prompt" not in await _job_arguments(harness)


async def test_an_ocr_start_hands_both_the_prompt_and_the_converter(harness: StartHarness) -> None:
    harness.profile_files["benchmarks/ocr-prompt.txt"] = PROMPT.encode()
    harness.profile_files["benchmarks/ocr-answer-to-markdown.py"] = CONVERTER.encode()
    assert (await harness.start(["ocr-pages/1.1.0"])).status_code == 200
    arguments = await _job_arguments(harness)
    assert arguments[arguments.index("--ocr-prompt") + 1] == PROMPT
    assert arguments[arguments.index("--ocr-answer-converter-source") + 1] == CONVERTER


async def test_a_prompt_that_cannot_travel_refuses_the_start_with_the_next_step(harness: StartHarness) -> None:
    harness.profile_files["benchmarks/ocr-prompt.txt"] = b"x" * 5000
    response = await harness.start(["ocr-pages/1.1.0"])
    assert response.status_code == 422
    detail = response.json()["detail"]
    assert "benchmarks/ocr-prompt.txt" in detail and "5000 bytes" in detail and "deploy the profile again" in detail
    assert harness.sent == []
    harness.profile_files["benchmarks/ocr-prompt.txt"] = b"\n"
    response = await harness.start(["ocr-pages/1.1.0"])
    assert response.status_code == 422 and "is empty" in response.json()["detail"]
    # A benchmark of another kind never reads the file.
    assert (await harness.start(None)).status_code == 200


async def test_a_decision_workload_version_whose_cases_were_never_published_is_refused_with_its_successor(
    harness: StartHarness,
) -> None:
    """Release 5.10.0 named the decision workloads 1.0.0 and pinned case files that were
    never published. A start that names one is refused before anything is sent to the
    inference node, with the workload to start instead."""
    harness.decisions = True
    response = await harness.start(["decide-text/1.0.0"])
    assert response.status_code == 422
    detail = response.json()["detail"]
    assert "decide-text/1.0.0 cannot run" in detail and "never published" in detail
    assert "decide-text/1.0.1" in detail and "same requests" in detail
    assert harness.sent == []
    response = await harness.start(["decide-text/1.0.1", "decide-image/1.0.0"])
    assert response.status_code == 422 and "decide-image/1.0.1" in response.json()["detail"]
    assert harness.sent == []
