"""The capability tests over HTTP and MCP: run the set against one inference service.

``POST /api/v1/inference-services/capability-tests/run`` runs the suites against a
deployed model through the API gateway and answers one result per case. Nothing is
stored: the answer is the record, and a caller that wants to keep it writes it where
it keeps its findings (a deploy profile's journal). Being a JSON command route, it is
also the MCP operation an agent calls after a deploy and after every change that can
change answers (``mcp_endpoint``: every such route is one).
"""

from __future__ import annotations

from typing import Annotated, Any

from fastapi import APIRouter, Depends, HTTPException, Request, status
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.auth import Permission, User, require_permission
from control_plane.capability_tests.cases import CAPABILITY_TEST_SUITES, CapabilityTestSuite
from control_plane.capability_tests.gateway import ModelGateway
from control_plane.capability_tests.runner import (
    CapabilityTestResult,
    run_capability_tests,
    suites_of_capabilities,
)
from control_plane.catalog import (
    DeployProfileError,
    deployed_service_profile_reference,
    load_snapshot_profile,
)
from control_plane.config import settings
from control_plane.database import get_session
from control_plane.document_object_store import document_object_store_of
from control_plane.error_reports.domain import ExpectedWaitRefusal
from control_plane.models import DesiredInferenceServiceRow
from control_plane.outbound_http import internal_service_http_client
from control_plane.smoke_tests import service_ids_with_a_reachable_replica

router = APIRouter(
    prefix="/api/v1/inference-services/capability-tests", tags=["inference services"]
)

#: The service whose API gateway key the capability tests send their requests with
#: (``service_api_keys.SERVICE_API_KEYS``), so their traffic has its own key name.
CAPABILITY_TEST_SERVICE = "capability-test"

#: One request's timeout: a reasoning model may think for a while before a tool call.
CAPABILITY_TEST_REQUEST_TIMEOUT_SECONDS = 180.0


class RunCapabilityTestsRequest(BaseModel):
    """Which inference service to test, and with which suites."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_id: str = Field(
        min_length=1,
        max_length=64,
        description=(
            "The inference service to test: an inference_service_id from "
            "POST /api/v1/inference-services/list. It needs a replica that serves."
        ),
    )
    suites: list[CapabilityTestSuite] | None = Field(
        default=None,
        min_length=1,
        description=(
            "The suites to run: chat (system, developer and plain messages), tools (one "
            "and several tools, parallel calls and the order of streamed calls, a tool "
            "result used in the answer, every tool_choice, a tool loop), vision "
            "(pictures the test draws), vision-tools (a tool call whose arguments come "
            "from a picture), integrity (no parser markup in "
            "the text, answers that end, no repetition, reasoning effort levels), "
            "embeddings. Omit it to run the suites that fit what the deploy profile "
            "declares under model.capabilities. A suite named here runs whatever the "
            "profile declares, and its cases fail on a model that cannot do them. "
            "Name one suite to keep a run short."
        ),
    )
    extra_request_fields: dict[str, Any] | None = Field(
        default=None,
        description=(
            "Fields added to every chat completion request of the run, for a setting "
            "the model reads from the request. One call tests one reasoning mode: call "
            "once per mode, each with that mode's fields, for example"
            ' {"chat_template_kwargs": {"thinking": false}} for a '
            "model whose chat template takes that switch. A field a case sets itself "
            "(messages, tools, tool_choice) is not replaced."
        ),
    )


class CapabilityTestReport(BaseModel):
    """What a run found: one result per case and streaming mode."""

    model_config = ConfigDict(extra="forbid", strict=True)

    inference_service_id: str
    routing_model_id: str
    #: The suites that ran, in the order of the results.
    suites: list[CapabilityTestSuite]
    passed: int
    failed: int
    not_applicable: int
    results: list[CapabilityTestResult]


class _Target(BaseModel):
    """The deployed model a run tests."""

    model_config = ConfigDict(extra="forbid", strict=True)

    routing_model_id: str
    declared_suites: list[CapabilityTestSuite]


async def _target_of(
    request: Request, database_session: AsyncSession, inference_service_id: str
) -> _Target:
    row = await database_session.get(DesiredInferenceServiceRow, inference_service_id)
    if row is None:
        raise HTTPException(
            status_code=status.HTTP_404_NOT_FOUND,
            detail=(
                f"No inference service {inference_service_id!r}; "
                "POST /api/v1/inference-services/list lists every deployed one."
            ),
        )
    if row.routing_model_id is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Inference service {inference_service_id!r} has no model name clients "
                "reach it by, so there is nothing to send a test request to."
            ),
        )
    reachable = await service_ids_with_a_reachable_replica(database_session, [inference_service_id])
    if inference_service_id not in reachable:
        raise ExpectedWaitRefusal(
            f"No replica of model {row.routing_model_id} serves yet, so its capability "
            "tests cannot run. Wait until a replica is ready (Models shows its state), "
            "then run them again."
        )
    try:
        loaded = await load_snapshot_profile(
            document_object_store_of(request),
            row.deployed_profile_snapshot_digest,
            deployed_service_profile_reference(row),
        )
    except DeployProfileError as unreadable:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"The capability tests of model {row.routing_model_id} could not read the "
                f"deploy profile it was deployed with: {unreadable}"
            ),
        ) from unreadable
    if loaded.document.api.openai is None:
        raise HTTPException(
            status_code=status.HTTP_409_CONFLICT,
            detail=(
                f"Model {row.routing_model_id} declares no OpenAI API (api.openai in its "
                "ai-deploy.yaml), and the capability tests send OpenAI chat completion "
                "and embeddings requests. A model reached only through another API has "
                "no capability tests yet."
            ),
        )
    return _Target(
        routing_model_id=row.routing_model_id,
        declared_suites=suites_of_capabilities(loaded.document.model.capabilities),
    )


def _api_gateway_key(request: Request) -> str:
    service_api_keys = getattr(request.app.state, "service_api_keys", None)
    try:
        if service_api_keys is None:
            raise RuntimeError("the control plane has not created its service API gateway keys")
        return service_api_keys.key_for(CAPABILITY_TEST_SERVICE)
    except RuntimeError as missing:
        raise HTTPException(
            status_code=status.HTTP_503_SERVICE_UNAVAILABLE,
            detail=(
                "The capability tests have no API gateway key to send their requests "
                f"with: {missing}. The control plane creates it when it starts; restart "
                "the control plane, then run the tests again."
            ),
        ) from missing


@router.post("/run")
async def run_inference_service_capability_tests(
    run_request: RunCapabilityTestsRequest,
    request: Request,
    _user: Annotated[User, Depends(require_permission(Permission.INFERENCE_SERVICES_WRITE))],
    database_session: Annotated[AsyncSession, Depends(get_session)],
) -> CapabilityTestReport:
    """Run the capability tests of a deployed model: fixed requests, pass or fail per case.

    The requests go through the API gateway, the way a client's do, to whichever
    replica of the service the gateway routes each one to. The model answers them next
    to its clients' requests, four cases at a time, so clients may wait a little
    longer while a run lasts. They check the serving stack, not how clever the model
    is: a tool call arrives as structured tool_calls under every tool_choice (auto,
    required, a named tool, none), streamed tool calls are numbered in the order they
    arrive, a tool result is used, a tool loop ends in an answer, a picture is seen,
    the text holds no leaked template or parser tokens and stops by itself instead
    of at the token limit, embeddings come back. Every case that sends chat
    completions runs twice, streamed and not streamed.

    Each result has an outcome and a detail that quotes what the model answered:
    passed, failed, or not-applicable when the model lacks what the case compares
    (a model without reasoning effort levels). Answers vary between runs: run a case
    that failed once again before acting on it. The control plane stores no result
    and changes no setting: the answer is the whole record. The requests count in
    the usage figures like any client's, under the API gateway key
    service-capability-test. A run of every suite takes from under a minute to
    several minutes with a reasoning model; name one suite to keep a call short.

    Refusals: 404 for an inference service that does not exist; 409 while no replica
    of it serves (wait, then run again), when the files the service was deployed
    with cannot be read (the answer says why), and for a model whose deploy profile
    declares no OpenAI-compatible API.
    """
    target = await _target_of(request, database_session, run_request.inference_service_id)
    # The run takes minutes and reads nothing more: the connection goes back now.
    await database_session.close()
    wanted_suites = run_request.suites or target.declared_suites
    suites: list[CapabilityTestSuite] = [
        suite for suite in CAPABILITY_TEST_SUITES if suite in wanted_suites
    ]
    api_key = _api_gateway_key(request)
    async with await internal_service_http_client(
        timeout=CAPABILITY_TEST_REQUEST_TIMEOUT_SECONDS
    ) as client:
        gateway = ModelGateway(
            client=client,
            gateway_base_url=settings.api_gateway_http_url,
            api_key=api_key,
            routing_model_id=target.routing_model_id,
            extra_request_fields=run_request.extra_request_fields or {},
        )
        results = await run_capability_tests(gateway, suites)
    return CapabilityTestReport(
        inference_service_id=run_request.inference_service_id,
        routing_model_id=target.routing_model_id,
        suites=suites,
        passed=sum(result.outcome == "passed" for result in results),
        failed=sum(result.outcome == "failed" for result in results),
        not_applicable=sum(result.outcome == "not-applicable" for result in results),
        results=results,
    )


__all__ = ["router"]
