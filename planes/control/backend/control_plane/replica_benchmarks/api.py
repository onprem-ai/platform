"""Benchmarking one inference service replica, from the control plane.

``POST /api/v1/inference-services/replicas/benchmark/start`` runs the load generator
(``onprem-ai-load-generator``, planes/inference/load-generator) as a replica job on the replica's inference node, next to
the replica on its own network; ``.../benchmark/get`` reads the job and answers its
results; ``.../benchmark/cancel`` stops it. The node keeps the job's output in memory
and knows nothing of benchmarks; the control plane stores nothing of it. ``get`` answers
a finished run as a deploy profile benchmark file (``benchmark_file``), ready to commit
in the profile's ``benchmarks/``, where the figures are kept
(docs/architecture/replica-benchmarks.md). An OCR run reads its page images, and a run
of a coding workload its prompts, from a cached file set of content kind ``benchmarks``
(``OCR_PAGE_SET``, ``CODING_PROMPT_SET``, ``DECISION_CASE_SET``): the start adds it to the node's desired state
when it is not there, and the job mounts it read-only; the node downloads it once and
keeps it (docs/architecture/replica-benchmarks.md).

A failed command maps to its status as the other request/answer commands do: the node
not connected here is a 409 naming the wait, the node not answering in time a 504, the
node refusing a 409 or 404 with its complete reason.
"""

import logging
import uuid
from datetime import UTC, datetime
from typing import Annotated

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field, model_validator
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.agent_reads import shared_with_agents
from control_plane.audit import AuditTarget, AuditTrigger, UserActor, record_audit
from control_plane.audit_refusals import audited
from control_plane.auth import require_permission
from control_plane.catalog import (
    DeployProfileError,
    deployed_service_profile_reference,
    load_snapshot_profile,
)
from control_plane.deployed_profile_snapshots import DeployedProfileSnapshotError, read_deployed_profile_snapshot
from control_plane.database import get_session
from control_plane.document_object_store import DocumentObjectStore, document_object_store_of
from control_plane.error_reports.domain import ExpectedWaitRefusal
from control_plane.hardware_catalog import read_hardware_catalog
from control_plane.inference_node_requests import (
    InferenceNodeDidNotAccept,
    InferenceNodeDidNotAnswer,
    InferenceNodeReportedFailure,
    UnsupportedInferenceNodeAnswer,
)
from control_plane.inference_service_replica_ingest import READY_REPLICA_PHASE
from control_plane.replica_benchmarks.client_traffic import (
    CLIENT_TRAFFIC_WINDOW_MINUTES,
    ClientTrafficUnreadable,
    recent_client_traffic,
)
from control_plane.smoke_test_failures import operator_message
from control_plane.victoria_metrics import get_victoria_metrics_queries
from control_plane.wait_for_change import (
    Progress,
    StateNow,
    WaitedState,
    WaitForChangeRequest,
    wait_for_change,
)
from control_plane.model_weights import (
    BENCHMARKS_CONTENT_KIND,
    DEFAULT_RETENTION_POLICY,
    announce_desired_state_change,
)
from control_plane.models import (
    DesiredInferenceNodeCachedFileSetRow,
    DesiredInferenceServiceReplicaGpuAssignmentRow,
    DesiredInferenceServiceReplicaModelImageRow,
    DesiredInferenceServiceReplicaRow,
    DesiredInferenceServiceRow,
    InferenceNodeDeploymentPlanFormatVersionRow,
    InferenceNodeRow,
    ObservedInferenceServiceReplicaStatusRow,
)
from control_plane.permissions import Permission
from control_plane.replica_benchmarks.images import BenchmarkImageUnavailable, benchmark_image
from control_plane.replica_benchmarks.domain import (
    BENCHMARK_FILES_CONTAINER_PATH,
    CODING_WORKLOAD_IDS,
    EMBEDDING_WORKLOAD_IDS,
    FULL_BENCHMARK_WORKLOAD_IDS,
    EARLIER_EMBEDDING_WORKLOAD_IDS,
    EARLIER_WORKLOAD_IDS,
    LATER_WORKLOAD_IDS,
    MAX_CHOSEN_CONCURRENCY,
    MIN_CHOSEN_REQUESTS_PER_LEVEL,
    DECISION_CASE_SET,
    DECISION_IMAGE_WORKLOAD_IDS,
    DECISION_WORKLOAD_IDS,
    UNMEASURABLE_DECISION_WORKLOAD_IDS,
    DECISIONS_FILE_SCHEMA,
    EARLIER_OCR_WORKLOAD_IDS,
    OCR_ANSWER_CONVERTER_PATH,
    OCR_PROMPT_PATH,
    OcrAnswerConverterProblem,
    OcrPromptProblem,
    ocr_answer_converter_of,
    ocr_prompt_of,
    OCR_FILE_SCHEMA,
    OCR_PAGE_SET,
    OCR_WORKLOAD_IDS,
    WORKLOAD_IDS,
    BenchmarkFileSet,
    BenchmarkRunView,
    BenchmarkTarget,
    benchmark_file_schema_of,
    benchmark_file_set_of,
    benchmark_run_from_job,
    compose_sha256,
    default_workloads,
    load_generator_command,
)
from control_plane.replica_deploy_stages import ROUTE_ROUTABLE
from control_plane.replica_jobs import (
    ReplicaJobBroker,
    ReplicaJobRefused,
    ReplicaJobRequestSender,
    ReplicaJobView,
)
from control_plane.replica_jobs.plans import (
    JOB_DEPLOYMENT_PLAN_FORMAT_VERSION,
    JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION,
    ReplicaJobCachedFileSetMount,
    ReplicaJobService,
    render_replica_job_plan,
    store_replica_job_plan,
)
from control_plane.replica_placement import inference_node_gpus
from control_plane.request_identity import source_address_of
from control_plane.schemas import User
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger(__name__)
router = APIRouter(prefix="/api/v1/inference-services/replicas/benchmark", tags=["inference services"])

START_ACTION = "inference-service-replica.start-benchmark"
CANCEL_ACTION = "inference-service-replica.cancel-benchmark"

#: The job plan's one service: the load generator.
LOAD_GENERATOR_SERVICE = "load-generator"

#: The output lines one read asks the node for at a time; a long run is read in parts.
_READ_LINES_PER_ANSWER = 5_000

_REPLICA_ID_FIELD = Field(
    min_length=1,
    max_length=64,
    description=(
        "The replica: the inference_service_replica_id of a ready replica from "
        "POST /api/v1/inference-services/list."
    ),
)


class StartReplicaBenchmarkRequest(BaseModel):
    """Start the benchmark of one replica."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_replica_id: str = _REPLICA_ID_FIELD
    workloads: list[str] | None = Field(
        default=None,
        min_length=1,
        description=(
            "The versioned workloads to measure, in this order, all of one kind, because one run "
            "writes one benchmark file: text generation "
            f"({', '.join(WORKLOAD_IDS)}; the earlier {', '.join(EARLIER_WORKLOAD_IDS)} stop at 128 "
            f"requests in flight, the later {', '.join(LATER_WORKLOAD_IDS)} climb past 1024 to "
            f"{MAX_CHOSEN_CONCURRENCY} and run only when named; the coding {', '.join(CODING_WORKLOAD_IDS)} "
            "send real coding prompts answered to their natural end, for choosing speculative "
            "decoding settings, and need a context of at least 12,288 "
            "tokens; their prompts are downloaded to the replica's inference node once, before "
            f"the first run, with the platform's license key), embeddings ({', '.join(EMBEDDING_WORKLOAD_IDS)}; the earlier "
            f"{', '.join(EARLIER_EMBEDDING_WORKLOAD_IDS)} sends chunks of 512 tokens, longer than a "
            "512-token context once the model's special tokens count), or OCR "
            f"({', '.join(OCR_WORKLOAD_IDS)}: one page image per request, then every page once with "
            "the accuracy of the page texts as the olmOCR-Bench checker scores them, for a model whose "
            "deploy profile lists image in model.capabilities.input, refused for any other; the earlier "
            f"{', '.join(EARLIER_OCR_WORKLOAD_IDS)} measures the speed only; the page images "
            "are downloaded to the "
            "replica's inference node once, before the first run, and an OCR run pulls the OCR load "
            "generator image, about 1.5 GB), or decisions "
            f"({', '.join(DECISION_WORKLOAD_IDS)}: one typed decision per request to POST /v1/decisions, "
            "then every case of the workload's set once with the accuracy of the answers, for a model "
            "whose deploy profile declares model.capabilities.decisions, refused for any other; "
            f"{', '.join(DECISION_IMAGE_WORKLOAD_IDS)} also needs image in model.capabilities.input; "
            "the cases are downloaded to the replica's inference node once, before the first run). "
            "Left out or null: every embeddings workload for a model whose deploy profile declares "
            "model.capabilities.embedding, else the full benchmark: "
            f"{', '.join(FULL_BENCHMARK_WORKLOAD_IDS)}. The model card shows one file, so measure "
            "them in one run. Every other workload runs only when named. The load generator defines each one "
            "(planes/inference/load-generator/WORKLOADS.md)."
        ),
    )
    measure_while_serving_clients: bool = Field(
        default=False,
        description=(
            "A benchmark loads the replica to its limit, so clients' requests to it slow "
            "down, and their requests change the figures. A replica that clients sent requests "
            f"in the last {CLIENT_TRAFFIC_WINDOW_MINUTES} minutes is refused unless this is true; "
            "a test service nobody calls is measured with false."
        ),
    )
    concurrency_levels: list[Annotated[int, Field(ge=1, le=MAX_CHOSEN_CONCURRENCY)]] | None = Field(
        default=None,
        min_length=1,
        description=(
            "Measure exactly these concurrency levels (requests in flight) instead of each "
            "workload's own ladder: any levels, each once, lowest first, each between 1 and "
            f"{MAX_CHOSEN_CONCURRENCY} (the list need not start at 1), for example [1, 16, 64, 256] "
            "to compare engine settings quickly. Every level runs; no plateau ends a workload, "
            "whose stop_reason is requested-levels. Such a run answers its figures in results only: "
            "its benchmark_file is null (benchmark_file_unavailable_reason says why), so it offers "
            "no file to commit to the deploy profile. Left out or null: each workload's own ladder."
        ),
    )
    requests_per_level: int | None = Field(
        default=None,
        ge=MIN_CHOSEN_REQUESTS_PER_LEVEL,
        description=(
            "With concurrency_levels only: the requests each level's figures come from, at least "
            f"{MIN_CHOSEN_REQUESTS_PER_LEVEL}, instead of the workload's max(20, 2 x concurrency). "
            "Every level still keeps all its requests in flight; fewer finish a level sooner and "
            "give rougher percentiles. Left out or null: the workload's own."
        ),
    )

    @model_validator(mode="after")
    def _chosen_levels_can_run(self) -> "StartReplicaBenchmarkRequest":
        levels = self.concurrency_levels
        if levels is not None and any(later <= earlier for earlier, later in zip(levels, levels[1:])):
            raise ValueError(
                f"concurrency_levels {levels} are not strictly increasing: write each level once, lowest first"
            )
        if self.requests_per_level is not None and levels is None:
            raise ValueError(
                "requests_per_level needs concurrency_levels: a workload's own ladder always measures "
                "its own sample; name the levels to measure, or leave requests_per_level out"
            )
        return self


class ReplicaBenchmarkCommand(BaseModel):
    """Name one replica's benchmark."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_replica_id: str = _REPLICA_ID_FIELD


@router.post("/start", **audited(START_ACTION))
async def start_replica_benchmark(
    payload: StartReplicaBenchmarkRequest,
    request: Request,
    authenticated_user: Annotated[User, Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> BenchmarkRunView:
    """Start measuring one ready replica, and answer the run as it starts.

    The replica's inference node runs the load generator as a one-off job next to the
    replica, on the replica's own network, and it sends requests straight to the engine
    (not through the API gateway): chat completions for the text generation workloads,
    embeddings for the embeddings workloads, chat completions with one page image each for
    the OCR workloads, one typed decision each (POST /v1/decisions) for the decision
    workloads. For each workload it raises the concurrency 1, 2, 4, 8, 12, 16, 20,
    24, 32, then higher while the throughput still grows; with ``concurrency_levels`` it
    measures exactly those levels instead, and the run writes no benchmark file (a quick
    comparison, read from ``results``). A full benchmark takes one to three hours, chosen levels minutes;
    read it with POST .../benchmark/get. The node keeps it in memory until the replica is
    removed or the node restarts; the control plane stores nothing of it. Commit
    ``benchmark_file`` to the deploy profile to keep the figures. ``benchmark_file_schema``
    in the answer names the kind of file the run writes, and so the shape of ``results``.

    An OCR run reads its page images, a coding run its prompts, and a decision run its
    cases, from the node's cache: the first one on a node adds them to its downloads, and
    the job waits until they are downloaded (its output says so). An OCR workload named for a model whose deploy profile does not list image in
    ``model.capabilities.input`` is refused (422) with that reason.

    An OCR workload, after its levels, reads every page of its set once at its plateau
    concurrency, and the olmOCR-Bench checker scores the page texts in the same job: the
    result's ``full_pass``, with its ``accuracy``. An OCR run runs the OCR load generator
    image, which carries the checker (``replica_ocr_benchmark_image`` in
    GET /api/config/replica-benchmark); the other benchmarks run the load generator image.

    The checker reads Markdown. A model that answers a page in a format of its own (layout
    HTML, formulas in tags) is scored on its answers as they are, unless its deploy profile
    holds ``benchmarks/ocr-answer-to-markdown.py``, a Python file that defines
    ``to_markdown(answer: str) -> str``: the run hands that file to the checker, which
    converts every page's answer before it scores. A converter larger than 64 KiB, not
    UTF-8 or empty refuses the start (422) with the reason; one that fails while it runs
    leaves the pass without accuracy and its reason in ``full_pass.accuracy_failure``.

    A decision workload, after its levels, sends every case of its set once at its
    plateau concurrency and scores the answers against the cases' gold answers: the
    result's ``full_pass``, with its ``accuracy``. A decision workload named for a model
    whose deploy profile does not declare ``model.capabilities.decisions``, or an image
    decision workload for a model without image input, is refused (422) with that reason.

    Refused (409) while the replica is not ready, while clients use it (they sent it
    requests in the last 15 minutes; see ``measure_while_serving_clients``), while another job of it runs, when its node is
    not connected, and when its node runs a release too old for the run; 404 for a
    replica that is not deployed; 422 for an unknown workload, for workloads of more than
    one kind in one run, when no named workload can run on the model, and for
    ``concurrency_levels`` that are not increasing levels from 1 to 4096 (or a
    ``requests_per_level`` without them).
    """
    unmeasurable = [workload for workload in payload.workloads or [] if workload in UNMEASURABLE_DECISION_WORKLOAD_IDS]
    if unmeasurable:
        successors = [UNMEASURABLE_DECISION_WORKLOAD_IDS[workload] for workload in unmeasurable]
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_ENTITY,
            detail=(
                f"{', '.join(unmeasurable)} cannot run: the cases of this workload version were never "
                f"published. Start the benchmark again with {', '.join(successors)}, which sends the same "
                "requests, so results of the two compare."
            ),
        )
    known = (
        *WORKLOAD_IDS,
        *EARLIER_WORKLOAD_IDS,
        *LATER_WORKLOAD_IDS,
        *CODING_WORKLOAD_IDS,
        *EMBEDDING_WORKLOAD_IDS,
        *EARLIER_EMBEDDING_WORKLOAD_IDS,
        *OCR_WORKLOAD_IDS,
        *EARLIER_OCR_WORKLOAD_IDS,
        *DECISION_WORKLOAD_IDS,
    )
    unknown = [workload for workload in payload.workloads or [] if workload not in known]
    if unknown:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_ENTITY,
            detail=(
                f"The load generator this control plane pins measures {', '.join(known)}; "
                f"it has no {', '.join(unknown)}."
            ),
        )
    if payload.workloads and benchmark_file_schema_of(payload.workloads) is None:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_ENTITY,
            detail=(
                "One benchmark measures one kind of workload and writes one benchmark file of that "
                f"kind: name text generation workloads ({', '.join(WORKLOAD_IDS)}), embeddings "
                f"workloads ({', '.join(EMBEDDING_WORKLOAD_IDS)}), OCR workloads "
                f"({', '.join(OCR_WORKLOAD_IDS)}) or decision workloads ({', '.join(DECISION_WORKLOAD_IDS)}), "
                "and start a second benchmark for another kind."
            ),
        )
    try:
        # A run of OCR workloads names them: no default run is an OCR run.
        load_generator = await benchmark_image(
            database_session, ocr=benchmark_file_schema_of(payload.workloads or []) == OCR_FILE_SCHEMA
        )
    except BenchmarkImageUnavailable as unavailable:
        raise HTTPException(status_code=status.HTTP_409_CONFLICT, detail=str(unavailable)) from unavailable
    target = await _benchmark_target(
        database_session, document_object_store_of(request), payload.inference_service_replica_id
    )
    workloads = payload.workloads or default_workloads(target.embedding_model)
    benchmark_file_schema = benchmark_file_schema_of(workloads)
    if benchmark_file_schema == OCR_FILE_SCHEMA and not target.image_input:
        # No profile field says a model is an OCR model; image input is what an OCR
        # workload needs, and a profile without it cannot read a page. One run measures
        # one kind, so no other workload of the run is left to measure.
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_ENTITY,
            detail=(
                f"No named workload can run on the model {target.routing_model_id or target.inference_service_id}: "
                f"{', '.join(workloads)} send page images, and the model's deploy profile does not list "
                "image in model.capabilities.input, so it cannot read a page image. Benchmark a model "
                "whose deploy profile lists image input, or name text generation workloads."
            ),
        )
    if benchmark_file_schema == DECISIONS_FILE_SCHEMA and not target.decisions:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_ENTITY,
            detail=(
                f"No named workload can run on the model {target.routing_model_id or target.inference_service_id}: "
                f"{', '.join(workloads)} send typed decisions to POST /v1/decisions, and the model's deploy "
                "profile does not declare model.capabilities.decisions, so it answers none. Benchmark a "
                "model whose deploy profile declares decisions, or name text generation workloads."
            ),
        )
    image_decision_workloads = [workload for workload in workloads if workload in DECISION_IMAGE_WORKLOAD_IDS]
    if image_decision_workloads and not target.image_input:
        raise HTTPException(
            status_code=status.HTTP_422_UNPROCESSABLE_ENTITY,
            detail=(
                f"{', '.join(image_decision_workloads)} cannot run on the model "
                f"{target.routing_model_id or target.inference_service_id}: every case sends an image, and "
                "the model's deploy profile does not list image in model.capabilities.input. Start the "
                "benchmark again without "
                f"{', '.join(image_decision_workloads)}; the text decision workloads run on this model."
            ),
        )
    ocr_answer_converter: str | None = None
    ocr_prompt: str | None = None
    if any(workload in OCR_WORKLOAD_IDS for workload in workloads) and target.deployed_profile_snapshot_digest:
        # An OCR run takes two files from the profile as it was deployed, when the profile
        # has them: the prompt of a model that reads a page only when it is asked in its
        # own words, sent after every page image, and the converter of a model that
        # answers in a format of its own, run on every page text before the full pass is
        # scored.
        try:
            profile_files = await read_deployed_profile_snapshot(
                document_object_store_of(request), target.deployed_profile_snapshot_digest
            )
            ocr_prompt = ocr_prompt_of(profile_files)
            ocr_answer_converter = ocr_answer_converter_of(profile_files)
        except DeployedProfileSnapshotError as error:
            raise HTTPException(
                status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
                detail=(
                    f"The deployed deploy profile of replica {target.inference_service_replica_id} could not be "
                    f"read, so its OCR prompt ({OCR_PROMPT_PATH}) and its OCR answer converter "
                    f"({OCR_ANSWER_CONVERTER_PATH}) are not known: {error}"
                ),
            ) from error
        except (OcrPromptProblem, OcrAnswerConverterProblem) as problem:
            raise HTTPException(status_code=status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(problem)) from problem
    file_set = benchmark_file_set_of(workloads)
    if target.routable and not payload.measure_while_serving_clients:
        await _refuse_a_replica_clients_use(request, target)
    format_versions = await _deployment_plan_format_versions_of(database_session, target.inference_node_id)
    if JOB_DEPLOYMENT_PLAN_FORMAT_VERSION not in format_versions:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference node {target.inference_node_display_name} runs a release too old to run "
                "a benchmark next to a replica. Update it under Servers, then start the benchmark "
                "again."
            ),
        )
    if file_set is not None and JOB_MOUNTS_DEPLOYMENT_PLAN_FORMAT_VERSION not in format_versions:
        what = (
            "page images"
            if file_set == OCR_PAGE_SET
            else "decision cases"
            if file_set == DECISION_CASE_SET
            else "prompts"
        )
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference node {target.inference_node_display_name} runs a release too old to run "
                f"{', '.join(workloads)}, which read {what} the node keeps. Update it under "
                "Servers, then start the benchmark again; the other benchmarks run on it as they are."
            ),
        )
    now = datetime.now(UTC)
    file_set_added = False
    if file_set is not None:
        file_set_added = await _desire_benchmark_file_set(database_session, target, file_set, now, authenticated_user)
    plan = render_replica_job_plan(
        target.inference_service_replica_id,
        ReplicaJobService(
            name=LOAD_GENERATOR_SERVICE,
            image=load_generator.image,
            command=tuple(
                load_generator_command(
                    target,
                    workloads,
                    payload.concurrency_levels,
                    payload.requests_per_level,
                    ocr_answer_converter,
                    ocr_prompt,
                )
            ),
            cached_file_set_mount=(
                ReplicaJobCachedFileSetMount(
                    cached_file_set_path=file_set.cached_file_set_path,
                    container_path=BENCHMARK_FILES_CONTAINER_PATH,
                )
                if file_set is not None
                else None
            ),
        ),
    )
    await store_replica_job_plan(database_session, document_object_store_of(request), plan, now)
    # The plan's rows, and the file set the job reads, are written before the node is
    # asked to fetch them.
    await database_session.commit()
    if file_set_added:
        # The node learns of the file set before the job asks for it, and starts its
        # download; the job waits until it is ready.
        await announce_desired_state_change(request, target.inference_node_id)
    start = pb.StartInferenceServiceReplicaJob(
        inference_service_replica_id=target.inference_service_replica_id,
        deployment_plan=plan.reference(),
        cached_file_set_mounts=[file_set.cached_file_set_path] if file_set is not None else [],
    )
    job = await _job_command(request, target, pb.InferenceServiceReplicaJobRequest(start=start), "start the benchmark of")
    view = benchmark_run_from_job(job, target, benchmark_file_schema)
    await record_audit(
        database_session,
        action=START_ACTION,
        trigger=AuditTrigger(
            kind="api",
            context={"method": "POST", "route": "/api/v1/inference-services/replicas/benchmark/start", "request_id": str(uuid.uuid4())},
        ),
        actor=UserActor.of(authenticated_user),
        client_ip=source_address_of(request),
        inference_node_id=target.inference_node_id,
        routing_model_id=target.routing_model_id,
        targets=[
            AuditTarget(kind="inference-service", id=target.inference_service_id),
            AuditTarget(kind="inference-service-replica", id=target.inference_service_replica_id),
            AuditTarget(kind="inference-node", id=str(target.inference_node_id)),
        ],
        parameters={
            "workloads": workloads,
            "cached_file_set_mounts": [file_set.cached_file_set_path] if file_set is not None else [],
            "measure_while_serving_clients": payload.measure_while_serving_clients,
            "concurrency_levels": payload.concurrency_levels,
            "requests_per_level": payload.requests_per_level,
            "load_generator_image": load_generator.image,
            "inference_service_replica_job_id": view.inference_service_replica_job_id,
        },
        outcome="succeeded",
    )
    await database_session.commit()
    return view


@router.post("/get", **shared_with_agents())
async def get_replica_benchmark(
    payload: ReplicaBenchmarkCommand,
    request: Request,
    authenticated_user: Annotated[object, Depends(require_permission(Permission.INFERENCE_SERVICES_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> BenchmarkRunView:
    """The replica's latest benchmark as its inference node holds it now: its state, every
    finished level of every workload, why each workload stopped, and, once it ended, the
    run as a deploy profile benchmark file. 404 when the node holds no job of the replica
    (none was started, or the node restarted since)."""
    del authenticated_user
    target = await _benchmark_target(
        database_session, document_object_store_of(request), payload.inference_service_replica_id, require_ready=False
    )
    await database_session.rollback()
    job = await _read_whole_job(request, target)
    return benchmark_run_from_job(job, target)


class WaitForBenchmarkChangeRequest(WaitForChangeRequest):
    inference_service_replica_id: str = _REPLICA_ID_FIELD


_PROGRESS_OF_RUN: dict[str, Progress] = {
    "running": "running",
    "succeeded": "finished",
    "failed": "failed",
    "cancelled": "failed",
}
#: Every read asks the inference node, so a wait asks it less often than it reads a row.
_BENCHMARK_WAIT_POLL_SECONDS = 3.0


@router.post("/wait-for-change", **shared_with_agents())
async def wait_for_replica_benchmark_change(
    payload: WaitForBenchmarkChangeRequest,
    request: Request,
    _authenticated_user: Annotated[User, Depends(require_permission(Permission.INFERENCE_SERVICES_READ))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> WaitedState:
    """Wait until the replica's benchmark ends or measures its next workload, and answer
    its state in short.

    A full benchmark takes one to three hours. This answers as soon as ``state`` is another than
    ``known_state``, or after ``wait_seconds`` with the state as it still is. ``state`` is
    the run's (running, succeeded, failed, cancelled) with the number of workloads it has
    results of; ``detail`` is why it failed or was stopped. Reads only. The figures and the
    benchmark file are POST .../benchmark/get. 404 when the node holds no benchmark of
    the replica."""
    target = await _benchmark_target(
        database_session, document_object_store_of(request), payload.inference_service_replica_id, require_ready=False
    )
    # The wait asks the inference node, not the database: it holds no connection.
    await database_session.rollback()

    async def read() -> StateNow:
        run = benchmark_run_from_job(await _read_whole_job(request, target), target)
        workloads = len(run.results)
        return StateNow(
            progress=_PROGRESS_OF_RUN[run.state],
            state=f"{run.state}, results of {workloads} workload{'' if workloads == 1 else 's'}",
            detail=run.failure or (run.cancellation.message if run.cancellation is not None else None),
        )

    return await wait_for_change(
        read, payload.known_state, payload.wait_seconds, poll_seconds=_BENCHMARK_WAIT_POLL_SECONDS
    )


@router.post("/cancel", **audited(CANCEL_ACTION))
async def cancel_replica_benchmark(
    payload: ReplicaBenchmarkCommand,
    request: Request,
    authenticated_user: Annotated[User, Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> BenchmarkRunView:
    """Stop the replica's running benchmark, and answer it stopped. The levels it finished
    stay readable; a run that already ended is answered as it is."""
    target = await _benchmark_target(
        database_session, document_object_store_of(request), payload.inference_service_replica_id, require_ready=False
    )
    await database_session.rollback()
    await _job_command(
        request,
        target,
        pb.InferenceServiceReplicaJobRequest(
            cancel=pb.CancelInferenceServiceReplicaJob(inference_service_replica_id=target.inference_service_replica_id)
        ),
        "cancel the benchmark of",
        when_unreachable=_CANCEL_WHILE_UNREACHABLE,
    )
    job = await _read_whole_job(request, target)
    view = benchmark_run_from_job(job, target)
    await record_audit(
        database_session,
        action=CANCEL_ACTION,
        trigger=AuditTrigger(
            kind="api",
            context={"method": "POST", "route": "/api/v1/inference-services/replicas/benchmark/cancel", "request_id": str(uuid.uuid4())},
        ),
        actor=UserActor.of(authenticated_user),
        client_ip=source_address_of(request),
        inference_node_id=target.inference_node_id,
        routing_model_id=target.routing_model_id,
        targets=[
            AuditTarget(kind="inference-service", id=target.inference_service_id),
            AuditTarget(kind="inference-service-replica", id=target.inference_service_replica_id),
            AuditTarget(kind="inference-node", id=str(target.inference_node_id)),
        ],
        parameters={"inference_service_replica_job_id": view.inference_service_replica_job_id},
        outcome="succeeded",
    )
    await database_session.commit()
    return view


async def _refuse_a_replica_clients_use(request: Request, target: BenchmarkTarget) -> None:
    """409 when clients sent the replica requests lately, with how many and when, so the
    operator can judge it; 409 too when that cannot be read, because a benchmark that
    slows clients down is started knowingly or not at all."""
    replica = (
        f"replica {target.inference_service_replica_id} of model "
        f"{target.routing_model_id or target.inference_service_id}"
    )
    measure_anyway = "start the benchmark again with measure_while_serving_clients set to true"
    try:
        traffic = await recent_client_traffic(
            get_victoria_metrics_queries(request), target.inference_service_replica_id
        )
    except ClientTrafficUnreadable as unreadable:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=operator_message(
                "The benchmark was not started.",
                [f"it is not known whether clients use {replica}: {unreadable}"],
                [f"If no client uses it, {measure_anyway}."],
            ),
        ) from unreadable
    if traffic.requests == 0:
        return
    last = (
        f", the last one at {traffic.last_request_at.isoformat(timespec='seconds')}"
        if traffic.last_request_at is not None
        else ""
    )
    raise HTTPException(
        status_code=status.HTTP_409_CONFLICT,
        detail=operator_message(
            "The benchmark was not started.",
            [
                f"clients use {replica}: {traffic.requests} client request"
                f"{'' if traffic.requests == 1 else 's'} in the last "
                f"{CLIENT_TRAFFIC_WINDOW_MINUTES} minutes{last}. A benchmark loads the replica "
                "to its limit, so their requests would slow down and change the figures"
            ],
            [
                "Deploy a second inference service of the same deploy profile under another "
                "model name, and measure that one.",
                f"Or accept both, and {measure_anyway}.",
            ],
        ),
    )


async def _benchmark_target(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    inference_service_replica_id: str,
    *,
    require_ready: bool = True,
) -> BenchmarkTarget:
    """Everything a benchmark of the replica needs, read once: the replica, its service's
    OpenAI-compatible container and port, its node, its GPUs, and its deployed profile
    (the context length, and the compose file's digest for the benchmark file)."""
    replica = await database_session.get(DesiredInferenceServiceReplicaRow, inference_service_replica_id)
    if replica is None or replica.removal_requested_at is not None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"Inference service replica {inference_service_replica_id} is not deployed. "
                "Take the id of a running replica from POST /api/v1/inference-services/list "
                "(the replicas of an inference service)."
            ),
        )
    service = await database_session.get(DesiredInferenceServiceRow, replica.inference_service_id)
    if service is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"Inference service {replica.inference_service_id} of replica {inference_service_replica_id} is not deployed.",
        )
    if service.openai_upstream_container is None or service.openai_upstream_port is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The model {service.routing_model_id or service.inference_service_id} has no "
                "OpenAI-compatible API in its deploy profile (api.openai), and the benchmark "
                "measures chat completions or embeddings through it. Benchmark a model that "
                "declares it."
            ),
        )
    observed = (
        await database_session.execute(
            select(
                ObservedInferenceServiceReplicaStatusRow.phase,
                ObservedInferenceServiceReplicaStatusRow.inference_gateway_route_phase,
            ).where(ObservedInferenceServiceReplicaStatusRow.inference_service_replica_id == inference_service_replica_id)
        )
    ).tuples().first()
    ready = observed is not None and observed[0] == READY_REPLICA_PHASE
    if require_ready and not ready:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference service replica {inference_service_replica_id} is not ready yet, so "
                "its engine cannot answer the benchmark's requests. Wait until the Inference "
                "services page shows it running, then start the benchmark again."
            ),
        )
    node = await database_session.get(InferenceNodeRow, replica.inference_node_id)
    if node is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=f"The inference node {replica.inference_node_id} of replica {inference_service_replica_id} is not known to this control plane.",
        )
    assigned = list(
        await database_session.scalars(
            select(DesiredInferenceServiceReplicaGpuAssignmentRow.gpu_uuid)
            .where(DesiredInferenceServiceReplicaGpuAssignmentRow.inference_service_replica_id == inference_service_replica_id)
            .order_by(DesiredInferenceServiceReplicaGpuAssignmentRow.position)
        )
    )
    hardware_catalog = await read_hardware_catalog(database_session)
    gpus_by_uuid = {gpu.gpu_uuid: gpu for gpu in inference_node_gpus(node, hardware_catalog)}
    products = {
        (gpus_by_uuid[gpu_uuid].hardware_product_id or gpus_by_uuid[gpu_uuid].display_name)
        if gpu_uuid in gpus_by_uuid
        else None
        for gpu_uuid in assigned
    }
    gpu_product = next(iter(products)) if len(products) == 1 else None
    reference = deployed_service_profile_reference(service)
    model_images = list(
        await database_session.scalars(
            select(DesiredInferenceServiceReplicaModelImageRow.model_image_id)
            .where(DesiredInferenceServiceReplicaModelImageRow.inference_service_replica_id == inference_service_replica_id)
            .order_by(DesiredInferenceServiceReplicaModelImageRow.position)
        )
    )
    try:
        loaded = await load_snapshot_profile(object_store, service.deployed_profile_snapshot_digest, reference)
    except DeployProfileError as error:
        raise HTTPException(
            status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
            detail=(
                f"The deployed deploy profile of replica {inference_service_replica_id} could not "
                f"be read, so its benchmark cannot be described: {error}"
            ),
        ) from error
    max_context_length = loaded.document.model.capabilities.max_context_length
    return BenchmarkTarget(
        inference_service_replica_id=inference_service_replica_id,
        inference_service_id=service.inference_service_id,
        inference_node_id=node.inference_node_id,
        inference_node_display_name=node.display_name,
        routing_model_id=service.routing_model_id,
        container_name=service.openai_upstream_container,
        port=service.openai_upstream_port,
        routable=observed is not None and observed[1] == ROUTE_ROUTABLE,
        gpu_product=gpu_product,
        gpu_count=len(assigned),
        max_context_length=max_context_length,
        engine_image=model_images[0] if model_images else None,
        compose_sha256=compose_sha256(loaded.compose_bytes),
        embedding_model=bool(loaded.document.model.capabilities.embedding),
        image_input="image" in loaded.document.model.capabilities.input,
        decisions=bool(loaded.document.model.capabilities.decisions),
        deployed_profile_snapshot_digest=service.deployed_profile_snapshot_digest,
        model_catalog_id=service.model_catalog_id,
    )


async def _desire_benchmark_file_set(
    database_session: AsyncSession,
    target: BenchmarkTarget,
    file_set: BenchmarkFileSet,
    requested_at: datetime,
    requested_by: User,
) -> bool:
    """Add a benchmark file set to the replica's node's desired cached file sets when it is
    not there yet, kept (RETAIN) so later runs reuse it; answers whether it was added. The
    set is files for a benchmark (content kind ``benchmarks``): the node downloads and
    keeps it like any cached file set, and no replica mounts it."""
    existing = await database_session.get(
        DesiredInferenceNodeCachedFileSetRow,
        (target.inference_node_id, file_set.provider, file_set.cache_key),
    )
    if existing is not None:
        # Asked for again: a prune keeps a set asked for in the last 7 days, so the files
        # stay while this run reads them.
        existing.requested_at = requested_at
        return False
    database_session.add(
        DesiredInferenceNodeCachedFileSetRow(
            inference_node_id=target.inference_node_id,
            provider=file_set.provider,
            cache_key=file_set.cache_key,
            content_kind=BENCHMARKS_CONTENT_KIND,
            model_catalog_id=target.model_catalog_id,
            repository=file_set.repository,
            revision=None,
            files=None,
            retention_policy=DEFAULT_RETENTION_POLICY,
            requested_at=requested_at,
            requested_by_user_id=requested_by.user_id,
        )
    )
    return True


async def _deployment_plan_format_versions_of(
    database_session: AsyncSession, inference_node_id: uuid.UUID
) -> set[int]:
    """The plan formats the node's software reported it runs."""
    return set(
        await database_session.scalars(
            select(InferenceNodeDeploymentPlanFormatVersionRow.deployment_plan_format_version).where(
                InferenceNodeDeploymentPlanFormatVersionRow.inference_node_id == inference_node_id
            )
        )
    )


async def _read_whole_job(request: Request, target: BenchmarkTarget) -> ReplicaJobView:
    """The replica's job with every output line it holds, read in parts."""
    first_line = 0
    collected: ReplicaJobView | None = None
    while True:
        part = await _job_command(
            request,
            target,
            pb.InferenceServiceReplicaJobRequest(
                read=pb.ReadInferenceServiceReplicaJob(
                    inference_service_replica_id=target.inference_service_replica_id, first_output_line=first_line
                )
            ),
            "read the benchmark of",
        )
        if collected is None:
            collected = part
        else:
            collected.output_lines.extend(part.output_lines)
            collected.state, collected.finished_at = part.state, part.finished_at
            collected.exit_code, collected.failure = part.exit_code, part.failure
        if len(part.output_lines) < _READ_LINES_PER_ANSWER:
            return collected
        first_line = part.first_output_line + len(part.output_lines)


#: What a cancel that cannot reach the node tells the operator: a job lives only on its
#: node, so nothing cancels it from here, but nothing it waits for can hold the node either.
#: The benchmark's files leave the node's desired state by the cached file set
#: removal, which needs no connection; the node applies it when it connects.
_CANCEL_WHILE_UNREACHABLE = (
    "\nIn the meantime: a benchmark job lives only on its inference node, so the control plane "
    "cannot stop it from here. A job that waits for its plan or its files ends on its own when "
    "they do not arrive, and a node that restarts ends its jobs. To stop the node downloading the "
    "benchmark's files, remove the set from the node (POST "
    "/api/v1/inference-nodes/cached-file-sets/remove, with the provider and cache key from "
    "GET /api/v1/inference-nodes/model-artifacts/list); the node applies the removal when it "
    "connects, and the next benchmark that needs the files requests them again."
)


async def _job_command(
    request: Request,
    target: BenchmarkTarget,
    command: pb.InferenceServiceReplicaJobRequest,
    what: str,
    *,
    when_unreachable: str = "",
) -> ReplicaJobView:
    sender, broker = _require_command_path(request)
    try:
        job = await broker.command(sender, target.inference_node_id, command)
    except Exception as error:
        logger.warning(
            "Could not %s replica %s on inference node %s (%s) (%s): %s",
            what,
            target.inference_service_replica_id,
            target.inference_node_display_name,
            target.inference_node_id,
            type(error).__name__,
            error,
        )
        raise _answer_refusal_of(error, target, what, when_unreachable) from error
    if job is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"Inference node {target.inference_node_display_name} holds no benchmark of replica "
                f"{target.inference_service_replica_id}: none was started, or the node restarted since "
                "and its jobs ended with it. Start one with "
                "POST /api/v1/inference-services/replicas/benchmark/start."
            ),
        )
    return job


def _answer_refusal_of(
    error: Exception, target: BenchmarkTarget, what: str, when_unreachable: str = ""
) -> HTTPException:
    """The one mapping from a failed command to what the operator is told;
    ``when_unreachable`` is added when the node could not be reached."""
    node = target.inference_node_display_name
    replica = target.inference_service_replica_id
    if isinstance(error, InferenceNodeDidNotAccept):
        return ExpectedWaitRefusal(
            f"Inference node {node} is not connected to the control plane right now, so the "
            f"control plane could not {what} replica {replica}. Check under Servers that the node "
            "shows as connected, then try again." + when_unreachable
        )
    if isinstance(error, InferenceNodeDidNotAnswer):
        return HTTPException(
            status_code=status.HTTP_504_GATEWAY_TIMEOUT,
            detail=(
                f"Inference node {node} did not answer in time when asked to {what} replica "
                f"{replica}. Its connection to the control plane may have dropped, or it runs a "
                "release too old to run replica jobs. Check under Servers that it is connected "
                "and up to date, then try again." + when_unreachable
            ),
        )
    if isinstance(error, ReplicaJobRefused):
        status_code = status.HTTP_404_NOT_FOUND if error.code == "replica-job-replica-not-found" else status.HTTP_409_CONFLICT
        return HTTPException(status_code=status_code, detail=error.detail)
    if isinstance(error, (InferenceNodeReportedFailure, UnsupportedInferenceNodeAnswer)):
        return HTTPException(
            status_code=status.HTTP_502_BAD_GATEWAY,
            detail=f"Inference node {node} answered, but the control plane could not {what} replica {replica}: {error}",
        )
    raise error


def _require_command_path(request: Request) -> tuple[ReplicaJobRequestSender, ReplicaJobBroker]:
    sender = getattr(request.app.state, "inference_management_service", None)
    broker = getattr(request.app.state, "replica_job_broker", None)
    if sender is None or broker is None:
        logger.warning(
            "A replica benchmark command arrived before this control-plane backend instance "
            "could send it (inference management service present: %s, replica job broker "
            "present: %s)",
            sender is not None,
            broker is not None,
        )
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                "The control plane is still starting and cannot reach inference nodes yet, so "
                "the benchmark command was not sent. Try again in a moment."
            ),
        )
    return sender, broker
